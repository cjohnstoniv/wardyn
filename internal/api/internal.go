// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/groundtruth"
	"github.com/cjohnstoniv/wardyn/internal/secretmask"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// handlePostDecision ingests an egress decision log from the proxy and persists
// it as an append-only audit event. The action is egress.<decision> with
// actor_type=agent (the proxy acts on behalf of the run). The run id is taken
// from the verified token claims, NOT from the body (the body is advisory).
// A post of the batch media type is a batch of records (handlePostDecisionBatch);
// every answer says this door takes batches (advertiseDecisionBatch).
func (s *Server) handlePostDecision(w http.ResponseWriter, r *http.Request) {
	advertiseDecisionBatch(w)
	claims, err := claimsFromContext(r)
	if err != nil {
		writeErrorReason(w, http.StatusUnauthorized, reasonMissingRunClaims, "missing run claims")
		return
	}
	if decisionBatchPost(r) {
		s.handlePostDecisionBatch(w, r, claims)
		return
	}
	var dl egress.DecisionLog
	// Capped generously (maxJSONBody, 1 MiB): a decision log is a host/port/path
	// plus an optional scan summary, so nothing legitimate comes near it, and a
	// too-tight cap here would DROP an egress audit record behind a 413.
	if err := types.DecodeOneJSON(http.MaxBytesReader(w, r.Body, maxJSONBody), &dl, false); err != nil || !consistentDecision(dl) {
		s.refuseDecisionLog(w, r, claims.RunID)
		return
	}
	decisionRecord(&dl, s.decisionRequest(r))
	runID := claims.RunID
	ctx := r.Context()

	// A model call's token counts (rule source llm:usage) are a count and not an egress decision: they are
	// stored as usage and write no egress row, so a metered call is one decision row plus one usage row.
	// Nor are they agent activity, so they do not touch the idle clock.
	if dl.Usage != nil {
		s.ingestModelUsage(w, r, runID, dl.Usage, dl.Request.Path)
		return
	}
	// A batch record posted alone carries its identity, and is then recorded as a batch of one record is
	// (recordIdentifiedDecision): stored once however often it is posted, a row already stored is held and
	// neither emitted nor counted again, and only a row that is new touches the run's clocks or hint. Any
	// other single post stores a row each time and does all of that each time.
	_, _, identified := decisionIdentity(r)
	if !identified && dl.DNS == nil {
		kind, isOver := s.decisionRunOver(ctx)
		s.decisionTouch(ctx, runID, kind, isOver, dl)
	}
	primary, extra := s.decisionEvents(ctx, claims, r.RemoteAddr, dl)
	if identified {
		s.identifySingleDecision(r, primary, extra)
		s.recordIdentifiedDecision(ctx, w, runID, dl, primary, extra)
		return
	}
	s.decisionFault(ctx, runID, dl)
	if !decisionDurable(dl) {
		s.recordAudit(ctx, *primary)
		writeJSON(w, http.StatusAccepted, nil)
		return
	}
	kept := s.recordAuditDurably(ctx, *primary)
	s.decisionAfter(ctx, dl, kept)
	for _, ev := range extra {
		s.recordAudit(ctx, ev)
	}
	answerDecisionPost(w, kept)
}

// decisionRunOver is the liveness gate's run's machine kind, and a check of whether that run is over, read on the
// database's clock (runIsOverNow) the first time it is asked and not again, so a chatty agent's posts add no read and
// a decision that needs no touch or stamp reads none. A clock that cannot be read counts as over: neither write is
// made, and the next due decision reads it again. Without a run from the gate nothing is over.
func (s *Server) decisionRunOver(ctx context.Context) (types.MachineKind, func() bool) {
	run, live := liveRunFromContext(ctx)
	var kind types.MachineKind
	if live {
		kind = run.MachineKind
	}
	read, over := false, false
	return kind, func() bool {
		if live && !read {
			o, err := s.runIsOverNow(ctx, run)
			read, over = true, o || err != nil
		}
		return over
	}
}

// groundtruthBatch is the POST /api/v1/internal/groundtruth body: a batch of
// kernel-derived audit events from the host eBPF sensor (wardyn-tetragon-ingest).
type groundtruthBatch struct {
	Events []types.AuditEvent `json:"events"`
}

// maxGroundtruthBatchBytes caps the sensor's batch POST, and maxSidecarBody the
// two small sidecar-authored bodies (an approval's requested_scope, mint). All
// three are DoS ceilings on a compromised sidecar/sensor, not shape checks —
// the real bounds are maxBatch below and the request structs themselves.
// maxApprovalRaiseBody is a raise with a push's path list beside its scope:
// the list's bytes, each JSON-escapable to six ("\u00XX"), plus three per
// quoted, comma-separated entry.
const (
	maxGroundtruthBatchBytes = 8 << 20  // 8 MiB
	maxSidecarBody           = 64 << 10 // 64 KiB
	maxApprovalRaiseBody     = maxSidecarBody + 6*types.PushPathListMaxBytes + 3*types.PushPathListMaxPaths
)

// handleGroundtruthEvents ingests a batch of eBPF/Tetragon kernel events from
// the host-scoped sensor and persists each as an append-only audit event — the
// SECOND audit stream. Because it routes through s.recordAudit, every event
// lands in Postgres AND fans to every configured SIEM sink with ZERO new fanout
// code, keyed on run_id and discriminated by the kernel.* action prefix +
// data.stream="ebpf".
//
// Security model (deliberate deviation, commented):
//   - Unlike handlePostDecision, the run_id is taken from the BODY, not from
//     token claims. This is the one intentional deviation from the
//     token-derived pattern: the sensor is HOST-scoped, not per-run, so it has
//     no single run identity to bind. Each kernel event names its own run (or
//     NULL for unmapped/heartbeat events). RESIDUAL: a compromised host sensor
//     could therefore MIS-ATTRIBUTE an event to the wrong run. This is mitigated
//     by (a) FORCING actor_type=system + actor="wardyn-tetragon-ingest" on every
//     event server-side (the sensor can never impersonate a human or an agent
//     run), (b) the audit-write-only token scope (aud=wardyn-groundtruth cannot
//     mint or approve), and (c) validating any non-NULL run_id against
//     agent_runs: a run_id naming no real run (stale/orphaned after a DB
//     reset/re-point or a run-row purge, or a forged id) is DOWNGRADED to
//     unmapped — run_id cleared, data.correlation="unmapped",
//     data.reason="run_id_not_found" — rather than rejected, so one bad
//     correlation costs only that event's attribution, never the rest of the
//     batch (see handleGroundtruthEvents below). The residual is published,
//     not hidden.
//   - Every event's action MUST carry the "kernel." prefix; anything else is
//     rejected (the sensor cannot forge an egress./credential./identity. event).
//   - run_id NULL is allowed (unmapped events + heartbeat + blind events).
func (s *Server) handleGroundtruthEvents(w http.ResponseWriter, r *http.Request) {
	// arrived is when the batch reached this server. An exec's raw arguments
	// in it are split only against a corpus read after this moment.
	arrived := time.Now()
	var batch groundtruthBatch
	// Byte ceiling under maxBatch below: 1000 kernel events legitimately exceed
	// maxJSONBody, so this stream gets its own larger cap rather than 413ing a
	// full sensor batch.
	// The events are counted before any is decoded, so an oversized batch costs its bytes only.
	const maxBatch = 1000
	err := types.DecodeOneJSONRows(http.MaxBytesReader(w, r.Body, maxGroundtruthBatchBytes), &batch, false, "events", maxBatch)
	var tooMany *types.TooManyJSONRowsError
	if errors.As(err, &tooMany) {
		writeErrorReason(w, http.StatusRequestEntityTooLarge, reasonGroundtruthBatchTooLarge, "batch too large")
		return
	}
	if err != nil {
		writeErrorReason(w, http.StatusBadRequest, reasonGroundtruthBatchInvalid, "invalid ground-truth batch")
		return
	}
	if len(batch.Events) == 0 {
		writeJSON(w, http.StatusAccepted, map[string]any{"accepted": 0})
		return
	}

	// Phase 1 — validate the whole batch before committing any event.
	//
	// FINDING (medium, fixed): the old loop validated-and-committed interleaved,
	// so a single bad event (non-kernel action or a run_id naming no real run)
	// AFTER one or more good events left the good ones already persisted while the
	// response was a 4xx — silently LOSING events AND miscounting (the caller saw
	// a reject and could not know what landed). We now validate every event first;
	// a single bad event rejects the whole batch atomically with nothing
	// committed, so good events are never half-dropped behind a 4xx. Validation is
	// read-only (kernel-prefix check + run_id existence), so doing it up front is
	// cheap and side-effect-free.
	var ownNamespaces []string // the control plane's own runs namespace, resolved on the first Kubernetes event
	// corpusFresh reports whether this server has read every masking value any
	// server committed before the batch arrived. It is asked once, by the first
	// exec that carries raw arguments: a value another replica registered a
	// moment ago is not in this one's cache until it reads it.
	var fresh *bool
	corpusFresh := func() bool {
		if fresh == nil {
			ok := s.cfg.MaskRegistry.Fresh(arrived)
			fresh = &ok
		}
		return *fresh
	}
	// runCovered reports whether this server holds run's complete masking
	// manifest, asked once per run in the batch. The values a run was started
	// with are committed to its manifest, not to the shared registry, so a
	// server that did not dispatch the run holds them only once Covered has
	// loaded them. With no manifests kept, or no run, there is nothing to prove.
	covered := map[uuid.UUID]bool{}
	runCovered := func(run uuid.UUID) bool {
		m := s.cfg.MaskManifests
		if m == nil || run == uuid.Nil {
			return true
		}
		ok, asked := covered[run]
		if !asked {
			ctx, cancel := context.WithTimeout(r.Context(), maskCheckTimeout)
			ok = m.Covered(ctx, run)
			cancel()
			covered[run] = ok
		}
		return ok
	}
	for i := range batch.Events {
		ev := &batch.Events[i]
		// Enforce the kernel.* namespace (fail closed): the host sensor may only
		// write kernel-prefixed events. This prevents a compromised sensor from
		// forging egress./credential./identity./policy. events.
		if !strings.HasPrefix(ev.Action, groundtruth.KernelActionPrefix) || groundtruth.UnknownGvisorAction(ev) {
			writeErrorReason(w, http.StatusBadRequest, reasonGroundtruthActionNotKernel, "action must be a kernel. action the sender may write")
			return
		}
		if reduceGvisorRow(ev) { // a gVisor stream's rows: operator-level, no sender text
			continue
		}
		// Validate a non-NULL run_id against agent_runs. NULL is allowed for
		// unmapped events, the sensor heartbeat, and blind events. A run_id
		// that names no real run (stale/orphaned after a DB reset/re-point or
		// a run-row purge, or a forged id) is DOWNGRADED to unmapped rather
		// than rejecting the whole batch: this stream's own rule is that
		// blindness must stay visible, never that a good event gets dropped
		// behind someone else's bad one. One stale correlation now costs only
		// that event's attribution instead of every co-batched event (and any
		// heartbeat) behind it. Only a genuine store failure stays a hard
		// error (fail closed).
		//
		// maskRun is the run whose secrets the event is masked with: the run it
		// names, once that run is found, even when the event then loses it, so
		// a late event's secrets stay hidden on its unmapped row. An event
		// naming no run masks with the process-wide values only, as any
		// run-less row does; an unknown id never reaches the registry.
		maskRun := uuid.Nil
		if ev.RunID != nil {
			run, err := s.cfg.Store.GetRun(r.Context(), *ev.RunID)
			switch {
			case errors.Is(err, store.ErrNotFound):
				ev.RunID = nil
				ev.Data = downgradeToUnmapped(ev.Data, "run_id_not_found")
			case err != nil:
				writeServerError(w, r, "validate run_id", err)
				return
			default:
				maskRun = *ev.RunID
				// A Kubernetes event (data.pod set) is held to where and when the
				// run's pod could exist. Downgrades, never rejects, as above.
				if pod := groundtruthEventPod(ev.Data); pod != "" {
					if ownNamespaces == nil && run.RunnerID == nil && run.RunnerPoolExecutor == "" {
						ownNamespaces = groundtruthRunsNamespaces()
					}
					reason, err := s.groundtruthPodRefusal(r.Context(), run, pod, ownNamespaces)
					if err != nil {
						writeServerError(w, r, "read the database's clock", err)
						return
					}
					if reason != "" {
						ev.RunID = nil
						ev.Data = downgradeToUnmapped(ev.Data, reason)
					}
				}
			}
		}
		// A heartbeat carries counts and a node name, never a run's data. It
		// stays as the sensor sent it for the health write in phase 2; the
		// masking recorder masks its row.
		if ev.Action != groundtruth.ActionSensorHeartbeat && !reduceGvisorRow(ev) { // again: a downgrade may have cleared its run
			s.maskGroundtruthEvent(ev, maskRun, func() bool { return corpusFresh() && runCovered(maskRun) })
		}
	}

	// Phase 2 — commit. Every event in the batch is now known-valid.
	//
	// FINDING (medium, fixed): a write failure on this "tamper-proof" stream used
	// to be SWALLOWED (recordAudit ignores the Recorder error) yet the endpoint
	// still reported the events accepted — so a Postgres blip silently dropped
	// ground-truth events with no chance to recover. We now record through the
	// Recorder directly and, on ANY write failure, fail CLOSED with a 502 so the
	// sender retries the batch (durability over a false 202). The whole batch is
	// retried, which is safe: audit_events are append-only and the stream is a
	// detection feed, so a rare duplicate on retry is acceptable; silent loss is
	// not.
	accepted := 0
	for _, ev := range batch.Events {
		// FORCE attribution server-side: the sensor can never set actor_type or
		// actor to anything but the fixed system sensor identity.
		ev.ActorType = types.ActorSystem
		ev.Actor = groundtruth.SensorActor
		ev.SourceIP = r.RemoteAddr
		// FORCE the event time server-side too. /healthz keys ebpf_groundtruth
		// health off Now().Sub(latest heartbeat Time) <= TTL, so a supplied future
		// Time would make the diff negative and pin "healthy" forever even after
		// the sensor dies. The sensor sends zero Time on the normal path, so
		// clamping to our own clock costs nothing and keeps honest degradation.
		ev.Time = s.cfg.Now().UTC()
		// Each node sensor's latest beat, for /healthz's per-node health. A
		// failed write is logged, not retried: the audit row below is the
		// record, and a node whose row stops moving reads as degraded, which
		// is the honest direction. Failing the batch instead would stop every
		// kernel event on, say, a split-role install missing the table grant.
		if ev.Action == groundtruth.ActionSensorHeartbeat {
			if err := s.upsertGroundtruthSensor(r.Context(), ev); err != nil {
				_ = loggedMsg(r.Context(), "record ground-truth sensor health", err)
			}
		}
		if err := s.recordGroundtruthAudit(r.Context(), ev); err != nil {
			// Propagate as a non-2xx so the sender retries (fail-closed
			// durability). accepted so far is not reported as success: the caller
			// re-sends the whole batch.
			writeErrorReason(w, http.StatusBadGateway, reasonGroundtruthWriteFailed, loggedMsg(r.Context(), "record ground-truth event", err))
			return
		}
		accepted++
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"accepted": accepted})
}

// groundtruthLateEvents is how long after a run ends its pod's kernel events
// are still taken: the same retention the Docker correlator keeps an ended
// container's mapping for (cmd/wardyn-tetragon-ingest, correlator.go).
const groundtruthLateEvents = 15 * time.Minute

// groundtruthEventPod is a kernel event's data.pod ("namespace/name"), set
// only by a sensor on Kubernetes.
func groundtruthEventPod(data json.RawMessage) string {
	var d struct {
		Pod string `json:"pod"`
	}
	_ = json.Unmarshal(data, &d)
	return d.Pod
}

// groundtruthPodRefusal is why a Kubernetes kernel event must lose its run,
// or "" when it keeps it:
//
//	namespace_not_runs — the pod is not in a namespace the run's cluster
//	                     places runs in, so it is not a run's pod whatever
//	                     its name says (see groundtruthRunNamespaces);
//	run_ended          — the run's pod has been gone for more than
//	                     groundtruthLateEvents on the database's clock,
//	                     which stamps those times, so a pod re-created under
//	                     the same name after teardown cannot write into it.
//	                     Gone from the terminal transition (EndedAt, which
//	                     later writes to the run do not move; UpdatedAt only
//	                     on a row without it), or from when its lease ended
//	                     (LostAt with LostReason ended): such a run stays
//	                     RUNNING until the ended-run grace, without a pod.
//
// ownNamespaces is the control plane's own runs namespace, used for a run on
// the in-process driver. An error is the database's clock not answering: the
// caller refuses the batch, as it does a run it cannot read.
func (s *Server) groundtruthPodRefusal(ctx context.Context, run types.AgentRun, pod string, ownNamespaces []string) (string, error) {
	ns, _, ok := strings.Cut(pod, "/")
	if namespaces, known := s.groundtruthRunNamespaces(run, ownNamespaces); known && (!ok || ns == "" || !slices.Contains(namespaces, ns)) {
		return "namespace_not_runs", nil
	}
	var gone *time.Time
	switch {
	case run.State.IsTerminal() && run.EndedAt != nil:
		gone = run.EndedAt
	case run.State.IsTerminal():
		gone = &run.UpdatedAt
	case run.LostReason == types.LostEnded && run.LostAt != nil:
		gone = run.LostAt
	}
	if gone == nil {
		return "", nil
	}
	now, err := s.dbNow(ctx)
	if err != nil {
		return "", err
	}
	if now.Sub(*gone) > groundtruthLateEvents {
		return "run_ended", nil
	}
	return "", nil
}

// groundtruthRunNamespaces is the namespaces run's pod may be in, and whether
// the control plane knows them. A run on the in-process driver is in the
// control plane's own cluster: ownNamespaces. A run on a self-hosted runner is
// in that runner's cluster: the namespaces the runner advertised with its
// capabilities (TargetFacts.RunsNamespaces). Unknown, so not checked, when
// that runner is offline or advertises none (an older runner), and for a run
// on a remote-hosted runner, whose cluster this control plane has no source
// for. An unknown answer keeps the event's run, as before the check existed:
// the sensor token cannot name the cluster it runs in, so refusing would
// downgrade every event from a cluster the control plane cannot see into.
func (s *Server) groundtruthRunNamespaces(run types.AgentRun, ownNamespaces []string) ([]string, bool) {
	switch {
	case run.RunnerID != nil:
		facts, ok := s.runnerFacts(*run.RunnerID)
		if !ok || len(facts.RunsNamespaces) == 0 {
			return nil, false
		}
		return facts.RunsNamespaces, true
	case run.RunnerPoolExecutor != "":
		return nil, false
	default:
		return ownNamespaces, true
	}
}

// groundtruthServiceAccountNamespace is where the kubelet projects a pod's
// own namespace.
const groundtruthServiceAccountNamespace = "/var/run/secrets/kubernetes.io/serviceaccount/namespace"

// groundtruthRunsNamespaces is the namespace the in-process Kubernetes driver
// places run pods in, resolved as that driver resolves it (its config.go is
// built only under the k8s tag): WARDYN_K8S_NAMESPACE, else this pod's own
// namespace, else "default".
func groundtruthRunsNamespaces() []string {
	if ns := strings.TrimSpace(os.Getenv("WARDYN_K8S_NAMESPACE")); ns != "" {
		return []string{ns}
	}
	if b, err := os.ReadFile(groundtruthServiceAccountNamespace); err == nil {
		if ns := strings.TrimSpace(string(b)); ns != "" {
			return []string{ns}
		}
	}
	return []string{"default"}
}

// groundtruthNodeMax is a DNS name's length limit: a longer node name is no node's, and keys no row.
const groundtruthNodeMax = 253

// upsertGroundtruthSensor writes a heartbeat's node row: its data.node (""
// for the Compose sensor), the server-forced time, and the beat's counts. A
// store without per-node rows writes nothing.
func (s *Server) upsertGroundtruthSensor(ctx context.Context, ev types.AuditEvent) error {
	gs, ok := s.cfg.Store.(store.GroundtruthSensorStore)
	if !ok {
		return nil
	}
	var hb struct {
		Node string `json:"node"`
		groundtruthBeat
	}
	_ = json.Unmarshal(ev.Data, &hb)
	if len(hb.Node) > groundtruthNodeMax {
		return errors.New("sensor node name is over the 253-byte limit")
	}
	return gs.UpsertGroundtruthSensor(ctx, store.GroundtruthSensor{Node: hb.Node, LastBeat: ev.Time,
		ObservedTotal: hb.ObservedTotal, DroppedTotal: hb.DroppedTotal, DroppedUnmapped: hb.DroppedUnmapped,
		ObservedByKind: hb.ObservedByKind})
}

// downgradeToUnmapped marks a kernel event's data unmapped with reason,
// preserving every other field the sensor already set (subtype, cgroup_id,
// container_id, argv/dst/path, loader, ...). Used when a sensor-supplied
// run_id fails validation (see the Phase 1 loop above): the event is still
// recorded — blindness must stay visible, per this stream's own rule —
// just without the stale/forged run attribution.
func downgradeToUnmapped(data json.RawMessage, reason string) json.RawMessage {
	var ed groundtruth.EventData
	_ = json.Unmarshal(data, &ed) // best-effort; missing/invalid data still gets marked
	ed.Correlation = groundtruth.CorrelationUnmapped
	ed.Reason = reason
	out, err := json.Marshal(ed)
	if err != nil {
		return data
	}
	return out
}

// maskGroundtruthEvent masks ev's data and target with maskRun's secrets
// (uuid.Nil: the process-wide values only) and finishes its argv: an exec's raw
// arguments are masked whole before they are split (groundtruth.MaskData). The
// split is the one step no later masking can repair, so it waits on vouched: a
// read of every value committed to the shared registry before the batch
// arrived, and the named run's complete manifest held here. When either fails
// the arguments are stored as the placeholder, as a chunk that cannot be
// vouched for is. The masking recorder masks the row again with the run it is
// recorded under; this pass is what keeps the named run's masking on an event
// that lost it.
func (s *Server) maskGroundtruthEvent(ev *types.AuditEvent, maskRun uuid.UUID, vouched func() bool) {
	// Looked up on each use: the reads behind vouched may have just added values.
	mask := func(b []byte) []byte { return s.cfg.MaskRegistry.JSONVariantMasker(maskRun).Mask(b) }
	ev.Data = groundtruth.MaskData(ev.Data, mask, func(args []byte) []byte {
		if !vouched() {
			return secretmask.Placeholder()
		}
		return mask(args)
	})
	ev.Target = string(mask([]byte(ev.Target)))
}

// recordGroundtruthAudit records a ground-truth event and RETURNS the Recorder
// error (unlike s.recordAudit, which deliberately swallows it for best-effort
// control-plane events). The ground-truth stream is the "tamper-proof"
// counterpart to the agent self-report, so a durability failure must be
// surfaced to the sender (a non-2xx) for retry, not silently dropped. It mirrors
// recordAudit's ID/Time defaulting so the stored event is well-formed. A nil
// Recorder is treated as success (no store wired — nothing to persist to).
func (s *Server) recordGroundtruthAudit(ctx context.Context, ev types.AuditEvent) error {
	if s.cfg.Audit == nil {
		return nil
	}
	if ev.ID == uuid.Nil {
		ev.ID = uuid.New()
	}
	if ev.Time.IsZero() {
		ev.Time = s.cfg.Now().UTC()
	}
	return s.cfg.Audit.Record(ctx, ev)
}

// maxApprovalsPerRun caps how many approvals ONE run may ever raise, in any
// state. The sandbox chooses the hosts and tools it asks about, so the row count
// a single run can create was bounded by nothing at all: the dedup guard
// collapses repeats of the SAME scope, and a thousand DIFFERENT unknown hosts is
// a thousand rows plus a thousand queue entries in front of a human. 4096 is
// deliberately far above any legitimate run (the `always_deny` and
// already-approved paths raise nothing, and a real run asks about a handful of
// hosts) and low enough to bound one run's share of the approvals table.
//
// Past it the raise answers 429 and writes NO audit action of its own: the
// refusal is a rate bound, not a security event — the 4096 rows it already
// raised are the trail, and inventing an action here would mean a run that
// hits the cap floods the audit log with the refusal instead, which is the same
// mistake one wave over. An MCP server's holds are not counted here; each server
// has its own cap (maxMCPHoldsPerServer).
const maxApprovalsPerRun = 4096

// internalApprovalRequest is the proxy's POST /internal/approvals body.
//
// RequestedScope is stored VERBATIM and is what the approver is shown, so its
// shape is a contract with the console rather than an internal detail — see
// docs/AUDIT-ACTIONS.md and the per-kind scopes in internal/egress/proxy
// (egressScope) and the toolgate. For an `egress_domain` scope specifically:
// the host it carries is a BARE host and the decision it records is
// HOST-WIDE, reaching every port of that host for
// whatever span its decision_scope names. The sidecar guarantees the bare host
// (approvalHostKey, which is also what it keys its own approval cache on), and
// hostrules.ValidApprovedHost refuses a port by construction on the durable
// always-write. Port scoping is a planned change that moves all three of those
// at once; it is deliberately NOT a field added here alone.
type internalApprovalRequest struct {
	Kind           types.ApprovalKind `json:"kind"`
	RequestedScope json.RawMessage    `json:"requested_scope"`
	// PathList is a push_content raise's complete path list; a previous-release
	// sidecar sends none. Refused on any other kind.
	PathList *types.PushPathList `json:"path_list"`
	// RejoinID names the PENDING approval a held request is re-entering the hold on; the raise then
	// stamps that row (approval.Rejoin) instead of creating or deduplicating one. A previous-release
	// sidecar sends none.
	RejoinID *uuid.UUID `json:"rejoin_id"`
	// AcceptsOnce says the raising proxy spends a "once" answer to a host rule hold on the one held request;
	// the row's scope then carries accepts_once (hostCallAcceptingOnce). It sits outside requested_scope, whose
	// keys a previous-release control plane checks exactly, because that one ignores an unknown key here. A
	// previous-release proxy sends none. Refused on any other raise.
	AcceptsOnce bool `json:"accepts_once"`
}

// The two answers of the approval policy stamp (the design's UI text, read by proxies and the console).
const (
	approvalPolicyChangedBody = "Wardyn closed this request because it could not verify a current policy match. A later attempt needs a new approval."
	approvalPolicyDryRunBody  = "This rule would skip the request because Wardyn could not verify a current policy match."
	approvalPolicyUnknownBody = "Wardyn could not verify this proxy's policy for the request. No approval was raised. Retry in a moment."
)

// approvalPolicyGate is the optional ApprovalService method that names the policy the caller in ctx enforces for a
// raise of kind on runID, with plain reads. types.ErrApprovalPolicyUnknown means it cannot be named.
type approvalPolicyGate interface {
	ApprovalPolicyStamp(ctx context.Context, runID uuid.UUID, kind types.ApprovalKind) (types.ApprovalPolicyStamp, error)
}

// approvalPolicyReconciler is the optional ApprovalService method that closes a PENDING row raised under a policy
// that is no longer in force, under the raiser's own gate, and returns the row as it stands.
type approvalPolicyReconciler interface {
	ReconcilePolicyStale(ctx context.Context, ap types.ApprovalRequest) (types.ApprovalRequest, error)
}

// approvalPolicyRunCloser is the optional ApprovalService method that closes a run's PENDING rows raised under an
// earlier policy of its proxy once generation gen has taken effect. recorded closes once their approval.cancel rows,
// written in the background, are done.
type approvalPolicyRunCloser interface {
	ClosePolicyStaleForRun(ctx context.Context, runID uuid.UUID, gen int) (n int, recorded <-chan struct{}, err error)
}

// approvalRejoiner is the optional ApprovalService method behind a raise's rejoin_id.
type approvalRejoiner interface {
	Rejoin(ctx context.Context, id, runID uuid.UUID, kind types.ApprovalKind) (types.ApprovalRequest, bool, error)
}

// decodeInternalApprovalRaise reads and checks a raise body. On false it has already answered: a bad call scope
// with its own reason, anything else with 400 internal_approval_request_invalid.
func (s *Server) decodeInternalApprovalRaise(w http.ResponseWriter, r *http.Request) (internalApprovalRequest, bool) {
	var body internalApprovalRequest
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxApprovalRaiseBody))
	if err == nil {
		err = json.NewDecoder(bytes.NewReader(raw)).Decode(&body) // the first value
	}
	if err == nil {
		var refused bool // one MCP call: its key is recomputed, and the row stores the validated scope
		if body.RequestedScope, refused = s.refuseBadCallScope(w, r, body.Kind, body.RequestedScope); refused {
			return body, false
		}
		// After the call scope's own readers, which answer a bad call scope with their own reason and
		// auth.fail row, also when text follows it: then one value, with no key written twice.
		err = types.DecodeOneJSON(bytes.NewReader(raw), new(internalApprovalRequest), false)
	}
	stamped := true // accepts_once is refused on any raise but a host rule hold's
	if err == nil && body.AcceptsOnce {
		body.RequestedScope, stamped = hostCallAcceptingOnce(body.RequestedScope)
	}
	if err != nil || !stamped || len(body.RequestedScope) > maxSidecarBody || (body.PathList != nil && body.Kind != types.ApprovalPushContent) {
		writeErrorReason(w, http.StatusBadRequest, reasonInternalApprovalRequestInvalid, "invalid approval request")
		return body, false
	}
	return body, true
}

// handleInternalRequestApproval raises (or dedups to an existing) approval on
// behalf of a run — the first-use egress approval flow. The run id is bound from
// the verified token, never the body.
func (s *Server) handleInternalRequestApproval(w http.ResponseWriter, r *http.Request) {
	claims, err := claimsFromContext(r)
	if err != nil {
		writeErrorReason(w, http.StatusUnauthorized, reasonMissingRunClaims, "missing run claims")
		return
	}
	body, ok := s.decodeInternalApprovalRaise(w, r)
	if !ok {
		return
	}
	switch body.Kind {
	case types.ApprovalEgressDomain, types.ApprovalToolCall, types.ApprovalPushContent, types.ApprovalHumanTakeover:
		// Sidecars may only raise egress/tool/held-push approvals. credential
		// approvals are created by the broker mint path, never by an untrusted
		// sidecar.
	default:
		// Recorded: this refusal is the forgery the case above exists to
		// stop — a sidecar asking Wardyn to raise a `credential` approval. Same
		// rate-bound auth.fail row, limiter and suppressed counter as every
		// other refusal; the KIND is a closed enum of our own types, never
		// echoed from the body. The SAME string is now the wire reason too.
		s.auditAuthFailedAs(r, internalApprovalActor, reasonUnsupportedInternalApprovalKind)
		writeErrorReason(w, http.StatusBadRequest, reasonUnsupportedInternalApprovalKind, "unsupported approval kind for internal request")
		return
	}
	if len(body.RequestedScope) == 0 {
		s.auditAuthFailedAs(r, internalApprovalActor, reasonMissingRequestedScope)
		writeErrorReason(w, http.StatusBadRequest, reasonMissingRequestedScope, "requested_scope is required")
		return
	}
	// `lane` names a control-plane-raised escalation (the Azure DevOps
	// capability hold). Decidability does not key off it — it keys off
	// grant_id, which this route never sets — but a sidecar that tries to
	// write it is probing that boundary, so it is refused and recorded.
	if scopeNamesLane(body.RequestedScope) {
		s.auditAuthFailedAs(r, internalApprovalActor, reasonReservedScopeKey)
		writeErrorReason(w, http.StatusBadRequest, reasonReservedScopeKey, "requested_scope may not name a lane")
		return
	}
	if !s.mcpSandboxScope(w, r, &body) {
		return
	}
	if body.RejoinID != nil {
		// A rejoin creates nothing, so neither the push admission nor the per-run cap applies; only a
		// PENDING row of this run and kind is stamped.
		rj, can := s.cfg.Approvals.(approvalRejoiner)
		if !can {
			writeErrorReason(w, http.StatusNotFound, reasonApprovalNotFound, "no pending approval to rejoin")
			return
		}
		ap, found, err := rj.Rejoin(r.Context(), *body.RejoinID, claims.RunID, body.Kind)
		switch {
		case errors.Is(err, types.ErrApprovalPolicyUnknown):
			writeErrorReason(w, http.StatusServiceUnavailable, reasonApprovalPolicyUnknown, approvalPolicyUnknownBody)
			return
		case errors.Is(err, types.ErrApprovalPolicyChanged):
			// The row was raised under an earlier policy and is closed now (the FSM wrote the cancel row): the
			// proxy raises again.
			writeErrorReason(w, http.StatusNotFound, reasonApprovalNotFound, "no pending approval to rejoin")
			return
		case err != nil:
			writeServerError(w, r, "rejoin approval", err)
			return
		}
		if !found {
			writeErrorReason(w, http.StatusNotFound, reasonApprovalNotFound, "no pending approval to rejoin")
			return
		}
		writeJSON(w, http.StatusOK, ap)
		return
	}
	if body.Kind == types.ApprovalHumanTakeover {
		var ok bool
		if body.RequestedScope, ok = takeoverScopeOf(body.RequestedScope); !ok {
			writeErrorReason(w, http.StatusBadRequest, reasonInternalApprovalRequestInvalid, "invalid approval request")
			return
		}
		if s.refuseBackgroundTakeoverRaise(w, r, claims.RunID) {
			return
		}
	}
	if body.Kind == types.ApprovalPushContent {
		var ok bool
		if body.RequestedScope, ok = s.admitPushContentRaise(w, r, claims, body.RequestedScope, body.PathList); !ok {
			return
		}
	}

	// Per-run cap, checked BEFORE the raise. Fail CLOSED on a count
	// error: an unbounded raise path is the thing being bounded, so "we could not
	// tell how many this run has" must not read as "allow another one". The raise
	// counts again under the run's cap lock in its own transaction, so two raises
	// that both read the last free slot cannot both land. An MCP proxy's hold is
	// held to its server's own cap instead (approvalRaiseCap).
	capped, ok := s.approvalRaiseCap(w, r, claims.RunID)
	if !ok {
		return
	}

	req := types.ApprovalRequest{
		ID:             uuid.New(), // a fresh row keeps this id; a dedup or rejoin returns another, and no rule decides it
		RunID:          claims.RunID,
		Kind:           body.Kind,
		RequestedScope: body.RequestedScope,
	}
	created, err := s.cfg.Approvals.Request(capped, req)
	if errors.Is(err, types.ErrApprovalPolicyUnknown) {
		writeErrorReason(w, http.StatusServiceUnavailable, reasonApprovalPolicyUnknown, approvalPolicyUnknownBody)
		return
	}
	if err != nil {
		writeServerError(w, r, "request approval", err)
		return
	}
	if body.PathList != nil && !s.recordPushPathList(w, r, claims, created, *body.PathList) {
		return
	}
	if created.Kind == types.ApprovalHumanTakeover && created.LastRejoinedAt == nil {
		s.auditTakeoverRequest(r.Context(), claims.SPIFFEID, created)
	}
	if created.ID == req.ID {
		s.runApprovalRules(created)
	}
	writeJSON(w, http.StatusCreated, created)
}

// scopeNamesLane reports whether a top-level `lane` key, in any letter case
// (encoding/json matches keys case-insensitively), is present.
func scopeNamesLane(scope json.RawMessage) bool {
	var top map[string]json.RawMessage
	if json.Unmarshal(scope, &top) != nil {
		return false
	}
	for k := range top {
		if strings.EqualFold(k, "lane") {
			return true
		}
	}
	return false
}

// handleInternalGetApproval lets a sidecar poll the state of an approval it
// raised. It may only read approvals belonging to its own run (fail closed).
func (s *Server) handleInternalGetApproval(w http.ResponseWriter, r *http.Request) {
	claims, err := claimsFromContext(r)
	if err != nil {
		writeErrorReason(w, http.StatusUnauthorized, reasonMissingRunClaims, "missing run claims")
		return
	}
	id, ok := parseIDParam(w, r, "id", "approval")
	if !ok {
		return
	}
	ap, err := s.cfg.Approvals.Get(r.Context(), id)
	if notFoundIf(w, err, "approval", reasonApprovalNotFound) {
		return
	}
	if err != nil {
		writeServerError(w, r, "get approval", err)
		return
	}
	visible := ap.RunID == claims.RunID
	if visible {
		if visible, err = s.approvalSubjectIs(r.Context(), ap, audit.MCPSandboxOf(r.Context())); err != nil {
			writeServerError(w, r, "read the approval's subject", err)
			return
		}
	}
	if !visible {
		// Do not confirm existence of another run's approval.
		writeErrorReason(w, http.StatusNotFound, reasonApprovalNotFound, "approval not found")
		return
	}
	ap, ok = s.pollPolicyStamp(w, r, claims.RunID, ap)
	if !ok {
		return
	}
	// Reconcile-on-read for a mid-run credential re-auth: a PENDING row whose
	// owner's stored credential was captured by a login run created after the
	// raise IS resolved, it just has not been written down yet (the capture and
	// the resolution are two writes, and a crash between them would otherwise
	// strand a valid credential behind a PENDING row until the hold's budget
	// ended, with no second human action able to repair it). Idempotent,
	// derivable from capture provenance, and gated on exactly what the eager
	// path checks. A no-op for every other kind and state.
	ap = s.reconcileReauthOnRead(r.Context(), ap)
	// The same repair for an Azure DevOps consent or sign-in request: the
	// person's new sign-in is the resolution (injection_ado_signin.go).
	ap = s.reconcileADOReauthOnRead(r.Context(), ap)
	ap = s.reconcileAzureReauthOnRead(r.Context(), ap)
	writeJSON(w, http.StatusOK, sandboxApprovalView(ap))
}

// pollPolicyStamp is the poll's policy steps for a bound row: the raiser's gate with plain reads, whatever the
// row's state; a stamped row of another subject is not found; a PENDING row raised under a policy no longer in
// force is closed under the raiser's own gate. On false it has answered. A service without the optional methods
// answers as before.
func (s *Server) pollPolicyStamp(w http.ResponseWriter, r *http.Request, runID uuid.UUID, ap types.ApprovalRequest) (types.ApprovalRequest, bool) {
	if _, can := s.cfg.Approvals.(approvalPolicyGate); !can || types.PolicyExemptKind(ap.Kind) {
		return ap, true
	}
	if !s.approvalPolicyServable(w, r, runID, ap) {
		return ap, false
	}
	rec, can := s.cfg.Approvals.(approvalPolicyReconciler)
	if !can || ap.State != types.ApprovalPending || !ap.PolicyChanged {
		return ap, true
	}
	closed, err := rec.ReconcilePolicyStale(r.Context(), ap)
	if errors.Is(err, types.ErrApprovalPolicyUnknown) {
		writeErrorReason(w, http.StatusServiceUnavailable, reasonApprovalPolicyUnknown, approvalPolicyUnknownBody)
		return ap, false
	}
	if err != nil {
		writeServerError(w, r, "close an approval raised under an earlier policy", err)
		return ap, false
	}
	return closed, true
}

// approvalSubjectIs reports whether caller, an MCP server's key or "" for the run's proxy, is the subject of the
// approval. The row's own record decides, in this order: an egress hold's mcp_sandbox label, which the server's own
// request writes (a stamp that also names a key must agree), then its stamp's key. No other kind is labelled by
// its scope, and a credential's scope is the grant's own, so a member shaped like the label names no subject. A
// credential row with neither label nor stamp, raised before stamps, belongs to the server whose own sandbox holds
// its grant, as the broker rules, and to the run's proxy only when no sandbox of the run holds it; the caller's
// sandbox decides, never the order of the run's sandboxes. Any other row is the run's proxy's.
func (s *Server) approvalSubjectIs(ctx context.Context, ap types.ApprovalRequest, caller string) (bool, error) {
	label := ""
	if ap.Kind == types.ApprovalEgressDomain { // only an MCP proxy's egress hold is labelled by its server; any other kind's scope is not ours
		label = mcpSandboxKeyOf(ap)
	}
	stamped := ap.PolicyGeneration >= 1 || ap.PolicyDigest != "" || ap.PolicyMCPServer != ""
	switch {
	case label != "":
		return label == caller && (!stamped || ap.PolicyMCPServer == caller), nil
	case stamped:
		return ap.PolicyMCPServer == caller, nil
	case ap.Kind != types.ApprovalCredential || ap.GrantID == nil:
		return caller == "", nil
	}
	rows, err := s.mcpSandboxRowsOf(ctx, ap.RunID)
	if err != nil {
		return false, err
	}
	held := slices.ContainsFunc(rows, func(row store.RunMCPSandbox) bool {
		return (caller == "" || row.ServerKey == caller) && slices.Contains(row.GrantIDs, *ap.GrantID)
	})
	return held == (caller != ""), nil
}

// sandboxApproval is the approval as the sandbox reads it: only what the sidecar and
// wardyn-toolgate consume. The stored row also names the deciding human, the note they typed and
// a takeover's holder, which an untrusted process must not read. HandedBackAt is when a takeover was
// handed back: `wardyn needs-you` returns on it.
type sandboxApproval struct {
	ID                uuid.UUID           `json:"id"`
	Kind              types.ApprovalKind  `json:"kind"`
	State             types.ApprovalState `json:"state"`
	DecisionScope     types.ApprovalScope `json:"decision_scope,omitempty"`
	DecisionExpiresAt *time.Time          `json:"decision_expires_at,omitempty"`
	ExpiresAt         *time.Time          `json:"expires_at,omitempty"`
	Held              bool                `json:"held,omitempty"`
	HeldUntil         *time.Time          `json:"held_until,omitempty"`
	HandedBackAt      *time.Time          `json:"handed_back_at,omitempty"`
	// PolicyClosed: a credential approval the system cancelled for a changed policy (a bare flag; no identity or reason).
	PolicyClosed bool `json:"policy_closed,omitempty"`
}

func sandboxApprovalView(ap types.ApprovalRequest) sandboxApproval {
	return sandboxApproval{ID: ap.ID, Kind: ap.Kind, State: ap.State, DecisionScope: ap.DecisionScope,
		DecisionExpiresAt: ap.DecisionExpiresAt, ExpiresAt: ap.ExpiresAt, Held: ap.Held, HeldUntil: ap.HeldUntil,
		HandedBackAt: ap.HandedBackAt,
		PolicyClosed: ap.Kind == types.ApprovalCredential && ap.State == types.ApprovalCancelled && ap.DecidedBy == "system" && ap.Reason == "policy_changed"}
}

// handleInternalExpireApproval lets wardyn-toolgate close its OWN tool_call
// approval the moment it gives up waiting for one (its -deadline reached, or
// its poll loop otherwise exhausted), instead of leaving the row PENDING for
// the periodic sweep (approval-expiry-after/-interval) to catch up to — up to
// one sweep interval later. In that window an operator could still approve a
// call the gate has already answered deny for (#811).
//
// Scoped exactly like handleInternalGetApproval (own run only, 404 on any
// mismatch so existence is never confirmed for another run's row) plus one
// more restriction: only a tool_call approval the SANDBOX raised
// (handleBrokerCreateApproval) may be expired here — a grant_id marks a row
// the control plane raised (an Azure DevOps escalation, adoEscalationScope),
// which is the operator's to decide, not the sandbox's to withdraw. The
// transition itself is idempotent — an approval a human or the sweep already
// decided is left untouched — and the answer is the row's FINAL state, so a
// gate whose expire lost the race to an approval honours that approval.
func (s *Server) handleInternalExpireApproval(w http.ResponseWriter, r *http.Request) {
	claims, err := claimsFromContext(r)
	if err != nil {
		writeErrorReason(w, http.StatusUnauthorized, reasonMissingRunClaims, "missing run claims")
		return
	}
	id, ok := parseIDParam(w, r, "id", "approval")
	if !ok {
		return
	}
	ap, err := s.cfg.Approvals.Get(r.Context(), id)
	if notFoundIf(w, err, "approval", reasonApprovalNotFound) {
		return
	}
	if err != nil {
		writeServerError(w, r, "get approval", err)
		return
	}
	if ap.RunID != claims.RunID || (ap.Kind != types.ApprovalToolCall && ap.Kind != types.ApprovalHumanTakeover) || ap.GrantID != nil {
		// Do not confirm existence of another run's approval, or of an
		// approval this route was never meant to touch.
		writeErrorReason(w, http.StatusNotFound, reasonApprovalNotFound, "approval not found")
		return
	}
	// The poll's gate and subject steps, before the row moves and again before its state is answered: a caller
	// the poll would not serve, such as a proxy outgoing after a revive, gets the poll's answer and no state, and
	// a PENDING row is left to the sweep.
	if !s.approvalPolicyServable(w, r, claims.RunID, ap) {
		return
	}
	if err := s.cfg.Approvals.ExpireOne(r.Context(), id, claims.SPIFFEID, "client_withdrawn"); err != nil && !errors.Is(err, types.ErrApprovalAlreadyDecided) {
		writeServerError(w, r, "expire approval", err)
		return
	}
	if ap, err = s.cfg.Approvals.Get(r.Context(), id); err != nil {
		writeServerError(w, r, "get approval", err)
		return
	}
	if !s.approvalPolicyServable(w, r, claims.RunID, ap) {
		return
	}
	writeJSON(w, http.StatusOK, sandboxApprovalView(ap))
}

// mintRequest is the in-sandbox credential helper's mint body.
type mintRequest struct {
	GrantID uuid.UUID `json:"grant_id"`
}

// mintResponse mirrors the documented success shape:
// 200 {"kind","token","jti","expires_at"}. For api_key grants the secret value
// is never returned; the injection rule is included so the proxy can wire it.
// For git_pat the stored PAT value is returned in Token plus the resolved git
// Username (ADO=pat, GitLab=oauth2, or an explicit override).
type mintResponse struct {
	Kind      types.GrantKind       `json:"kind"`
	Token     string                `json:"token,omitempty"`
	Username  string                `json:"username,omitempty"`
	JTI       string                `json:"jti"`
	ExpiresAt string                `json:"expires_at"`
	Injection *egress.InjectionRule `json:"injection,omitempty"`
	// KnownHosts carries operator-supplied OpenSSH known_hosts material for an
	// ssh_key grant (empty otherwise; agent-run falls back to the image-baked
	// /etc/ssh/ssh_known_hosts). Public host-key data, not a secret.
	KnownHosts string `json:"known_hosts,omitempty"`
	// Host is an ssh_key grant's SSH host, which the proxy's ssh agent signs
	// in to only (empty otherwise).
	Host string `json:"host,omitempty"`
}
