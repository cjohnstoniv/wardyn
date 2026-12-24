// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"mime"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/identity"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/tracectx"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The decision door also takes a batch of records (#4063): a post of proxy.DecisionBatchContentType carries
// {"records": [...]}, at most proxy.MaxDecisionBatch of them, and the door appends the batch's rows under one
// take of the audit chain lock. Every answer of the door, once internalAuth has read the run token, says so
// (advertiseDecisionBatch): a proxy posts a batch only after reading that, never from a status.
const (
	// maxDecisionBatchBody caps a batch post, and so each record in it, at what one decision posted alone may
	// be. A proxy keeps a batch under 960 KiB (maxBatchBody) and posts a larger record alone.
	maxDecisionBatchBody = maxJSONBody
	// A batch row's time is the proxy's queue time when it is at most decisionBatchPast before the post's
	// arrival and at most decisionBatchSkew after it, else the arrival time. A retry finds the row by its run
	// and id, so a restamped row is not stored twice.
	decisionBatchPast = 10 * time.Minute
	decisionBatchSkew = 5 * time.Minute
	// A replay from the proxy's spool (proxy.DecisionReplayHeader) keeps each record's own time back to this
	// long before the post's arrival, or the run's start when that is later: the longest outage the spool's
	// 50,000 records span.
	//
	// It is also the window of the dedupe, and a different thing: a decision's rows are found again by (run,
	// id) among the rows the database recorded within this long, measured from the first one's recorded_at,
	// the first database append, and never from a time the proxy sent. A retried decision is stored once if it
	// arrives within 24 hours of the first time the control plane stored it; a later delivery can still store a
	// second row (store.WithDecisionReplay).
	decisionReplayPast = 24 * time.Hour
)

// advertiseDecisionBatch says on an answer of the decision door that it takes batches, and how many records.
func advertiseDecisionBatch(w http.ResponseWriter) {
	w.Header().Set(proxy.DecisionBatchHeader, strconv.Itoa(proxy.MaxDecisionBatch))
}

// decisionBatchPost reports whether r is a batch post: its media type is proxy.DecisionBatchContentType.
func decisionBatchPost(r *http.Request) bool {
	mt, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return err == nil && mt == proxy.DecisionBatchContentType
}

// decisionPostRetried reports whether the proxy will send r again: a batch post without the final mark. Its
// retryable 503 is not a lost report; the attempt that carries the mark is.
func decisionPostRetried(r *http.Request) bool {
	return decisionBatchPost(r) && r.Header.Get(proxy.DecisionFinalHeader) != "1"
}

// decisionRequest reads, once per request, whether the post's decisions are relayed: a via_org engine's post
// marks a relayed flow with DecisionRelayedHeader. Only the engine's in-process call for a VM run is trusted
// with it; anyone else's copy is dropped. Every record of a relayed batch keeps the mark.
func (s *Server) decisionRequest(r *http.Request) (relayed bool) {
	mark := r.Header.Get(proxy.DecisionRelayedHeader) == "1"
	r.Header.Del(proxy.DecisionRelayedHeader)
	if !mark || !viaOrgCall(r.Context()) {
		return false
	}
	run, ok := liveRunFromContext(r.Context())
	return ok && run.MachineKind.IsVM()
}

// identifySingleDecision gives the rows of a single decision post the identity its headers carry, when the post
// is a batch record the proxy fell back to posting alone (proxy.DecisionIDHeader and proxy.DecisionTimeHeader):
// the primary row takes the record's id, each derived row the id the batch path derives from it, and all take
// the decided time by the batch path's rule. Headers that are missing or do not both parse leave the rows as
// they were (a fresh id, no replay): an older proxy sends none. The run is the token's, never a header's.
func (s *Server) identifySingleDecision(r *http.Request, primary *types.AuditEvent, extra []types.AuditEvent) bool {
	id, decided, ok := decisionIdentity(r)
	if !ok {
		return false
	}
	now := s.cfg.Now().UTC()
	at := decisionStoredTime(decided, now, decisionOldest(r, now))
	primary.ID, primary.Time = id, at
	if ageS, lost := decisionContact(r); lost {
		primary.Data = withContactLost(primary.Data, ageS)
	}
	for i := range extra {
		extra[i].ID, extra[i].Time = llmScanEventID(id), at
	}
	return true
}

// decisionContact reads the outage marker a proxy sets on a batch record it posts alone
// (proxy.DecisionContactHeader and proxy.DecisionContactAgeHeader): lost only when the label is exactly
// proxy.DecisionContactLost, as a batch record's cp_contact must be, and the age, in seconds, is absent (0) or an
// integer. Any other label, or an age that is not an integer, is read as no marker, so the row is stored as it
// would be from a proxy that sent none. An older proxy sends neither header.
func decisionContact(r *http.Request) (ageS int64, lost bool) {
	if r.Header.Get(proxy.DecisionContactHeader) != proxy.DecisionContactLost {
		return 0, false
	}
	age := r.Header.Get(proxy.DecisionContactAgeHeader)
	if age == "" {
		return 0, true
	}
	n, err := strconv.ParseInt(age, 10, 64)
	if err != nil {
		return 0, false
	}
	return n, true
}

// decisionIdentity reads a single post's record id and decided time from its headers; ok only when both parse.
func decisionIdentity(r *http.Request) (id uuid.UUID, decided time.Time, ok bool) {
	id, err := uuid.Parse(r.Header.Get(proxy.DecisionIDHeader))
	if err != nil || id == uuid.Nil {
		return uuid.Nil, time.Time{}, false
	}
	decided, err = time.Parse(time.RFC3339Nano, r.Header.Get(proxy.DecisionTimeHeader))
	if err != nil {
		return uuid.Nil, time.Time{}, false
	}
	return id, decided, true
}

// decisionOldest is the earliest queue time a post's rows keep: decisionBatchPast before the post's arrival,
// or, for a replay from the proxy's spool, decisionReplayPast before it or the run's start when that is later.
func decisionOldest(r *http.Request, now time.Time) time.Time {
	oldest := now.Add(-decisionBatchPast)
	if r.Header.Get(proxy.DecisionReplayHeader) == "1" {
		oldest = now.Add(-decisionReplayPast)
		if run, ok := liveRunFromContext(r.Context()); ok && run.CreatedAt.After(oldest) {
			oldest = run.CreatedAt.UTC()
		}
	}
	return oldest
}

// decisionStoredTime is the time a decision's rows take: its decided time when that lies in [oldest, now+skew],
// else the arrival time.
func decisionStoredTime(decided, now, oldest time.Time) time.Time {
	if !decided.Before(oldest) && !decided.After(now.Add(decisionBatchSkew)) {
		return decided.UTC()
	}
	return now
}

// decisionRecord normalises one decision log and sets the request's relayed mark (Relayed is not serialised).
func decisionRecord(dl *egress.DecisionLog, relayed bool) {
	normalizeN1Decision(dl)
	if relayed {
		dl.Request.Relayed = true
	}
}

// decisionDurable reports whether dl's row is the post's durable egress row, answered 503 when it was not
// kept. A DNS query's row and a scan bypass's row are best-effort.
func decisionDurable(dl egress.DecisionLog) bool {
	return dl.DNS == nil && (dl.Scan == nil || dl.Scan.Action != "bypass")
}

// decisionTouch moves the run's idle clock and the pause's presence clock for one decision. Not called for a DNS
// query: a run that only asks names idles out.
//
// An egress decision means the agent did something, so it resets the idle clock the reaper reads
// (agent_runs.updated_at). Best-effort: a nil Store (test harness) and an unknown run id are both non-events.
// ponytail: only runs that make egress calls stay alive — a pure-local-compute
// run is still wall-clocked. Runner-reported liveness is the upgrade path.
// Debounced to one touch per touchDebounce per run (the reaper thresholds are minutes). An allowed request is
// activity, a refused one is not (egress.CountsAsActivity); the run's kind comes from the liveness gate's read, for
// the macOS boot hosts. A run that is over reaches this door only inside its tail grace (terminalGraceRoutes): its
// decisions are kept on its trail but are not activity. An MCP proxy's decision moves neither clock (mcpSandboxCaller)
// and is judged ahead of shouldTouch, so it never takes the agent's debounce slot.
func (s *Server) decisionTouch(ctx context.Context, runID uuid.UUID, kind types.MachineKind, isOver func() bool, dl egress.DecisionLog) {
	if s.cfg.Store != nil && !mcpSandboxCaller(ctx) && s.shouldTouch(runID, kind, dl) && !isOver() {
		_ = s.cfg.Store.TouchRun(ctx, runID)
	}
	// The same decision moves the pause's presence clock (run_pause.go).
	if !mcpSandboxCaller(ctx) && decisionIsActivity(kind, dl) && s.pause.stampDue(false, runID, s.cfg.Now()) && !isOver() {
		s.noteAgentActive(ctx, runID)
	}
}

// decisionFault sets the run's hint for a Bedrock data-plane refusal the proxy relayed
// (bedrock_dataplane_fault.go). A run that is over takes its hint on a write that leaves updated_at, which the
// terminal tail grace is counted from, so a post kept inside the grace cannot open it again.
//
// at is the decision row's time. The hint follows the run's latest fault or recovery by row time, not by arrival:
// a row that reaches the store after a later one (a spooled post's drain, or the retry of a post whose answer was
// lost) leaves the hint alone. A store without that read writes the hint in arrival order; one whose read fails
// leaves it for the next report.
func (s *Server) decisionFault(ctx context.Context, runID uuid.UUID, dl egress.DecisionLog, at time.Time) {
	if dl.DNS != nil || (dl.Scan != nil && dl.Scan.Action == "bypass") || dl.UpstreamFault == "" {
		return
	}
	if order, ok := s.cfg.Store.(upstreamFaultOrder); ok {
		if later, err := order.LaterUpstreamFault(ctx, runID, at, at.Add(-decisionBatchSkew)); err != nil || later {
			return
		}
	}
	s.noteBedrockDataPlaneFault(ctx, runID, dl.UpstreamFault)
}

// upstreamFaultOrder is the store's read of a run's later fault or recovery row (store.PG.LaterUpstreamFault). since
// is at less decisionBatchSkew, the furthest ahead of its recording the decision door stores a row's time.
type upstreamFaultOrder interface {
	LaterUpstreamFault(ctx context.Context, runID uuid.UUID, at, since time.Time) (bool, error)
}

var _ upstreamFaultOrder = store.PG{}

// decisionNewEffects is what a decision with an identity does to its run, and only when its row is new: the
// idle clock and the pause's presence clock (decisionTouch) and the failure hint (decisionFault, ordered by at,
// the row's time). A delivery that finds the row already stored, a delayed duplicate or a fault delivered again
// after a recovery, changes nothing about the run.
func (s *Server) decisionNewEffects(ctx context.Context, runID uuid.UUID, kind types.MachineKind, isOver func() bool, dl egress.DecisionLog, at time.Time) {
	if dl.DNS == nil {
		s.decisionTouch(ctx, runID, kind, isOver, dl)
	}
	s.decisionFault(ctx, runID, dl, at)
}

// decisionEvents builds, without recording them, the rows one decision writes: the DNS query's row, the scan
// bypass's row, or the egress.<decision> row and, when the decision carries a scan summary, its llm.scan.*
// row in extra.
func (s *Server) decisionEvents(ctx context.Context, claims *identity.Claims, sourceIP string, dl egress.DecisionLog) (primary *types.AuditEvent, extra []types.AuditEvent) {
	runID := claims.RunID
	run, _ := liveRunFromContext(ctx)
	dl = withoutRunSpan(dl, tracectx.RunSpanID(run.TraceID, runID))
	// A DNS query the run's sandbox asked (internal/egress/proxy/dns_audit.go) is its own row, not an
	// egress decision.
	if dl.DNS != nil {
		fields := map[string]any{}
		dl.DNS.AuditFields(fields)
		data, _ := json.Marshal(fields)
		ev := s.auditEvent(&runID, types.ActorAgent, claims.SPIFFEID, egress.DNSQueryAction, dl.DNS.Name, dl.DNS.AuditOutcome(), data)
		ev.SourceIP = sourceIP
		return &ev, nil
	}
	// A brokered git request's byte counts (egress.GitTransfer) are its own row, written once the answer was
	// relayed: never a decision, and the request's allow row came before it.
	if dl.GitTransfer != nil {
		fields := map[string]any{
			"host":        dl.Request.Host,
			"port":        dl.Request.Port,
			"method":      dl.Request.Method,
			"path":        dl.Request.Path,
			"rule_source": dl.RuleSource,
		}
		dl.GitTransfer.AuditFields(fields)
		if tracectx.ValidSpanID(dl.SpanID) {
			fields["span_id"], fields["evidence_source"] = dl.SpanID, decisionOrigin(ctx)
		}
		data, _ := json.Marshal(fields)
		ev := s.auditEvent(&runID, types.ActorAgent, claims.SPIFFEID, egress.GitTransferAction, dl.Request.Host, dl.GitTransfer.AuditOutcome(), data)
		ev.SourceIP = sourceIP
		return &ev, nil
	}
	// A call-end record (egress.CallEnd) is its own row: how a call the proxy sent went, never a decision.
	if dl.Decision == egress.CallEnded {
		call := dl.Call
		if s.cfg.ModelUsageOff && call != nil { // WARDYN_MODEL_USAGE=off: no count and no model, whatever the proxy sent
			c := *call
			c.Usage, c.RequestModel = nil, ""
			call = &c
		}
		fields := map[string]any{"evidence_source": decisionOrigin(ctx)}
		if dl.Request.Host != "" {
			fields["host"] = dl.Request.Host
		}
		if dl.Request.Port != 0 {
			fields["port"] = dl.Request.Port
		}
		if dl.Request.Method != "" {
			fields["method"] = dl.Request.Method
		}
		if dl.RuleSource != "" {
			fields["rule_source"] = dl.RuleSource
		}
		now := s.cfg.Now()
		call.AuditFields(fields, now) // a nil or invalid record writes call_invalid: true
		data, _ := json.Marshal(fields)
		ev := s.auditEvent(&runID, types.ActorAgent, claims.SPIFFEID, egress.CallEndAction, dl.Request.Host, call.AuditOutcome(now), data)
		ev.SourceIP = sourceIP
		return &ev, nil
	}
	// A synthetic "bypass" decision is PURELY an LLM-inspection coverage signal
	// (an opaque CONNECT to a model host that could not be inspected). Emit only
	// the llm.scan.bypass degradation event — not a duplicate egress.allow for
	// the tunnel, which the real CONNECT decision already recorded.
	if dl.Scan != nil && dl.Scan.Action == "bypass" {
		ev := s.llmScanAuditEvent(runID, claims.SPIFFEID, sourceIP, dl.Scan, dl.Request.Host)
		return &ev, nil
	}

	// This row is also what a spooled decision's effects on the run are rebuilt from, by the drain that first
	// appends it (landedDecision): its action carries the decision; host, rule_source, upstream_fault, relayed
	// and mcp_sandbox carry every other field the deny count, the re-auth timeout count, the clocks and the fault
	// hint read; its time is the time they apply at. A field one of them comes to read must be written here too.
	fields := map[string]any{
		"host":        dl.Request.Host,
		"port":        dl.Request.Port,
		"method":      dl.Request.Method,
		"path":        dl.Request.Path,
		"rule_source": dl.RuleSource,
		"approval_id": dl.ApprovalID,
	}
	// A VM guest's flow that came in on the relay lane (egress.Request.Relayed), which is never run activity.
	if dl.Request.Relayed {
		fields["relayed"] = true
	}
	// Streak-summary only: an ordinary decision's data column stays as it was.
	if dl.Repeat > 0 {
		fields["repeat"] = dl.Repeat
	}
	// Cause/Via ride a dial- or tunnel-shaped failure only (egress.DecisionLog's
	// own doc comments) — absent on every ordinary decision, same as repeat above.
	if dl.Cause != "" {
		fields["cause"] = dl.Cause
	}
	if dl.Via != "" {
		fields["via"] = dl.Via
	}
	// The allow of an opaque CONNECT to a model host; counted by RunOpaqueTunnels.
	if dl.ModelTunnel {
		fields["model_tunnel"] = true
	}
	// A desktop VM's relay flow id, and the port rule's dry-run mark.
	if dl.Flow != "" {
		fields["flow"] = dl.Flow
	}
	if dl.PortRule != "" {
		fields["port_rule"] = dl.PortRule
	}
	// The engine and bundle of a proxy running OPA; absent on a builtin proxy's rows.
	if dl.PolicyVersion != "" {
		fields["policy_version"] = dl.PolicyVersion
	}
	// The unit's candidate allowlist's revision and this allow's verdict (egress.DecisionLog.Candidate); absent on
	// a run whose unit has none, and on every row that is not an allow.
	if dl.Candidate != nil {
		fields["candidate_rev"], fields["candidate_verdict"] = dl.Candidate.Rev, dl.Candidate.Verdict
	}
	// The egress.reserve row the send was reserved under; absent on a send that was not reserved.
	if dl.Reservation != nil {
		fields["reservation"] = dl.Reservation
	}
	// The id the gateway's access log shares with this row; absent on a run with no gateway route.
	if dl.GatewayCallID != "" {
		fields["gateway_call_id"] = dl.GatewayCallID
	}
	// The call span the request was sent under (a traced run only), with who can attest it.
	if tracectx.ValidSpanID(dl.SpanID) {
		fields["span_id"], fields["evidence_source"] = dl.SpanID, decisionOrigin(ctx)
	}
	// The id the gateway or its provider assigned to the attempt; absent where none was read.
	if dl.GatewayRequestID != "" {
		fields["gateway_request_id"] = dl.GatewayRequestID
	}
	// Whose refusal a deny was ("refusal", egress.Refusal); absent on an unclassified row.
	dl.Refusal.AuditFields(fields)
	// The key-exchange group of each leg of the request's connections; absent on a row about none.
	dl.TLSAuditFields(fields)
	// A macOS VM run's refusal of one of Apple's own service hosts names that destination; the run's kind is the
	// liveness gate's read.
	dl.DestCategoryFields(fields, systemServiceHosts(run.MachineKind))
	if dl.MatchedRule != "" {
		fields["matched_rule"] = dl.MatchedRule // the tool_rules key behind a policy:tool-* row
	}
	// A Bedrock data-plane refusal the proxy relayed; the run's hint is set by decisionFault, once the post
	// knows the row is new.
	if dl.UpstreamFault != "" {
		fields["upstream_fault"] = dl.UpstreamFault
	}
	data, _ := json.Marshal(fields)
	ev := s.auditEvent(&runID, types.ActorAgent, claims.SPIFFEID,
		"egress."+string(dl.Decision), dl.Request.Host, decisionOutcome(dl.Decision), data)
	ev.SourceIP = sourceIP
	// Optional outbound content-inspection summary rides the same decision. When
	// present it becomes a SEPARATE, content-free llm.scan.* audit event so the
	// model-channel inspection is independently visible/queryable in the log.
	if dl.Scan != nil {
		extra = append(extra, s.llmScanAuditEvent(runID, claims.SPIFFEID, sourceIP, dl.Scan, dl.Request.Host))
	}
	return &ev, extra
}

// withoutRunSpan is dl with runSpan, the run span's own id ("" for an untraced run), left out: a call span is never
// the run span, and the export would carry two spans with one id. As for a runner's spooled rows
// (store.runnerDecisionEvents), a row naming it gets no span_id and a call record naming it is call_invalid.
func withoutRunSpan(dl egress.DecisionLog, runSpan string) egress.DecisionLog {
	if runSpan == "" {
		return dl
	}
	if dl.SpanID == runSpan {
		dl.SpanID = ""
	}
	if dl.Call != nil && dl.Call.SpanID == runSpan {
		dl.Call = nil // written as call_invalid: true
	}
	return dl
}

// llmScanAuditEvent is the llm.scan.* row of a scan summary: the content-free payload and finding cap runner
// replay shares; no matched bytes or reversible hashes enter either path.
func (s *Server) llmScanAuditEvent(runID uuid.UUID, actor, sourceIP string, sc *egress.ScanSummary, host string) types.AuditEvent {
	action, outcome, data := egress.ScanAudit(sc, host)
	ev := s.auditEvent(&runID, types.ActorAgent, actor, action, host, outcome, data)
	ev.SourceIP = sourceIP
	return ev
}

// decisionAfter counts one recorded egress decision. kept is whether its row was written or kept in the audit
// spool: the latency histogram counts only such a row (metrics_latency.go).
//
// wardyn_egress_denies_total is exposed as "denied by policy", and it
// is the only egress counter Wardyn has. Some rows arrive here as
// egress.Deny without being a denial by policy; isPolicyDeny (metrics.go)
// lists every one and says why. Counting them would page operators for
// policy denials that never happened and make the true deny rate unreadable
// off the series. Each still records its egress.deny AUDIT row unchanged —
// only the counter is scoped. llm_routes.go's gatewayTarget GUARD refusal
// has its own rule_source, so it counts here like any other guard denial.
func (s *Server) decisionAfter(ctx context.Context, dl egress.DecisionLog, kept bool) {
	if dl.Decision == egress.CallEnded || dl.GitTransfer != nil { // a call record or a git transfer's counts are no decision: no metric, no deny count
		return
	}
	if dl.Decision == egress.Deny && isPolicyDeny(dl.RuleSource) {
		s.metrics.egressDenied()
	}
	// From the proxy taking the request to this row's durable acceptance (metrics_latency.go): a row not accepted is
	// answered 503 and not timed.
	s.metrics.decisionRecorded(kept, dl.Decision, dl.Request.Time, s.cfg.Now())
	s.countReauthTimeout(ctx, dl)
}

// consistentDecision is false for a git transfer row that is not an allow or that also carries a call, usage, DNS or
// scan, and for a call-end record that carries anything a decision carries beyond what the proxy
// writes into one (the decision "call.end", the request's run, host, port, method and time, the rule source, the span
// id and the call), and for a call on any other decision. A call-end post then has one route, one durability and no side effect, whichever
// door (single, identified single or batch) it comes through: the sibling fields that would route it elsewhere (usage,
// DNS, scan, upstream fault) are refused, as is any field a later release adds to the record.
func consistentDecision(dl egress.DecisionLog) bool {
	if dl.GitTransfer != nil {
		// A git transfer is an allow with its counts and nothing a DNS, usage, scan or call row carries, or
		// the DNS branch of decisionEvents would route it as another row.
		return dl.Decision == egress.Allow && dl.Call == nil && dl.Usage == nil && dl.DNS == nil && dl.Scan == nil
	}
	if dl.Decision != egress.CallEnded {
		return dl.Call == nil
	}
	rest := dl
	rest.Request.RunID, rest.Request.Host, rest.Request.Port, rest.Request.Method, rest.Request.Time = uuid.Nil, "", 0, "", time.Time{}
	rest.Decision, rest.RuleSource, rest.SpanID, rest.Call = "", "", "", nil
	return reflect.DeepEqual(rest, egress.DecisionLog{})
}

// validDecisionBatch refuses a batch the proxy never sends: no records, a record without an id or with one
// another record has, a usage record (posted alone), an inconsistent call-end envelope (consistentDecision), or a
// contact label other than "lost".
func validDecisionBatch(b proxy.DecisionBatch) bool {
	if len(b.Records) == 0 {
		return false
	}
	seen := make(map[uuid.UUID]bool, len(b.Records))
	for _, rec := range b.Records {
		if rec.ID == uuid.Nil || seen[rec.ID] || rec.Decision.Usage != nil || !consistentDecision(rec.Decision) || (rec.CPContact != "" && rec.CPContact != proxy.DecisionContactLost) {
			return false
		}
		seen[rec.ID] = true
	}
	return true
}

// handlePostDecisionBatch records a batch of decisions as handlePostDecision records each, and appends the
// rows in one call through the audit chain (audit.RecordBatch), under one take of the chain lock.
//
// Each record's rows take the record's id (its llm.scan.* row an id derived from it) and, inside the window
// (wider for a replay from the proxy's spool), its queue time, and are recorded as decision replays
// (store.WithDecisionReplay): a row an earlier attempt stored, found by its run and id, is held, not stored
// or counted again. The answer is a 202 once every durable egress row, and the llm.scan row of one
// that carries a scan, was appended, held or spooled, else the retryable 503. A decision is counted, and its
// rows sent to the sinks, by the delivery that first appended its row: this door, or for a spooled row the
// spool's drain (landedDecisionEffects), so a row spooled on several attempts or replicas, or spooled and then
// retried directly, does each once.
func (s *Server) handlePostDecisionBatch(w http.ResponseWriter, r *http.Request, claims *identity.Claims) {
	var b proxy.DecisionBatch
	if err := types.DecodeOneJSONRows(http.MaxBytesReader(w, r.Body, maxDecisionBatchBody), &b, false, "records", proxy.MaxDecisionBatch); err != nil || !validDecisionBatch(b) {
		s.refuseDecisionLog(w, r, claims.RunID)
		return
	}
	ctx := r.Context()
	runID := claims.RunID // every record's: the body's run id is advisory, as on a single post
	relayed := s.decisionRequest(r)
	now := s.cfg.Now().UTC()
	oldest := decisionOldest(r, now)
	var recs []decisionRow
	evs := make([]types.AuditEvent, 0, len(b.Records)+1)
	for i := range b.Records {
		rec := &b.Records[i]
		decisionRecord(&rec.Decision, relayed)
		dl := rec.Decision
		primary, extra := s.decisionEvents(ctx, claims, r.RemoteAddr, dl)
		at := decisionStoredTime(rec.Time, now, oldest)
		primary.ID, primary.Time = rec.ID, at
		if rec.CPContact == proxy.DecisionContactLost {
			primary.Data = withContactLost(primary.Data, rec.ContactAgeS)
		}
		evs = append(evs, s.stampAuditEvent(ctx, *primary))
		for _, ev := range extra {
			ev.ID, ev.Time = llmScanEventID(rec.ID), at
			evs = append(evs, s.stampAuditEvent(ctx, ev))
		}
		recs = append(recs, decisionRow{rec.ID, at, dl, decisionDurable(dl)})
	}

	kept, release := s.recordDecisionRows(ctx, runID, evs, recs, r.Header.Get(proxy.DecisionFinalHeader) == "1")
	answerDecisionPost(w, kept)
	release()
}

// decisionRow is one decision of a post with identity: the id and time of its primary row, and whether that row
// is the post's durable egress row.
type decisionRow struct {
	id      uuid.UUID
	at      time.Time
	dl      egress.DecisionLog
	durable bool
}

// requiredIDs are the ids of the rows a durable decision must see stored, held or spooled: its primary row and,
// when the decision carries a scan summary, the llm.scan row derived from it (decisionEvents).
func (d decisionRow) requiredIDs() []uuid.UUID {
	if d.dl.Scan == nil {
		return []uuid.UUID{d.id}
	}
	return []uuid.UUID{d.id, llmScanEventID(d.id)}
}

// recordDecisionRows records evs, the rows of one decision post, as decision replays (store.WithDecisionReplay)
// and settles each decision by what became of its row. A row that was appended on this attempt is new: its
// decision is counted if durable and its effects on the run apply (decisionNewEffects). A row already stored is
// held, and a spooled row waits for the drain that first appends it (landedDecisionEffects): neither does either
// here, except that a kept post's spooled activity moves the run's clocks (spooledClocks). kept is whether every durable row was appended, held or spooled. The sinks' emits of rows that reached
// neither the store nor the spool wait for release, which sends them when the attempt was kept or is the last
// (final); a held row emits nothing, and a spooled row's emit is the drain's (audit.BatchOutcome.ReleaseLanded).
func (s *Server) recordDecisionRows(ctx context.Context, runID uuid.UUID, evs []types.AuditEvent, recs []decisionRow, final bool) (kept bool, release func()) {
	rctx, out := audit.WithBatchOutcome(store.WithDecisionReplay(ctx, decisionReplayPast))
	if s.cfg.Audit == nil {
		// No recorder keeps no row. A post that waits on a durable row is unrecorded whole: it is answered the
		// retryable 503 and none of its decisions applies. A post of best-effort rows only (a DNS query, a scan
		// bypass) waits on none, and its decisions apply as appended.
		if !slices.ContainsFunc(recs, func(d decisionRow) bool { return d.durable }) {
			for _, ev := range evs {
				audit.NoteBatch(rctx, ev.ID, audit.BatchAppended)
			}
		}
	} else if err := audit.RecordBatch(rctx, s.cfg.Audit, evs); err != nil {
		slog.WarnContext(ctx, "api: a decision post was not wholly stored", slog.Int("rows", len(evs)), slog.Any("err", err))
	}
	kept = true
	for _, d := range recs {
		if !d.durable {
			continue
		}
		// The inspection row is a separate row of a durable decision, so the post is kept only when it too was
		// appended, held or spooled; the counters and run effects below read the primary row alone.
		for _, id := range d.requiredIDs() {
			switch out.Status(id) {
			case audit.BatchAppended, audit.BatchHeld, audit.BatchSpooled:
			default:
				kept = false
			}
		}
	}
	kind, isOver := s.decisionRunOver(ctx) // the run is read once however many decisions are new
	var spooledActive time.Time
	for _, d := range recs {
		switch out.Status(d.id) {
		case audit.BatchAppended:
			if d.durable {
				s.decisionAfter(ctx, d.dl, true)
			}
			s.decisionNewEffects(ctx, runID, kind, isOver, d.dl, d.at)
		case audit.BatchSpooled:
			if kept && d.dl.DNS == nil && decisionIsActivity(kind, d.dl) && d.at.After(spooledActive) {
				spooledActive = d.at
			}
		}
	}
	s.spooledClocks(ctx, runID, isOver, spooledActive)
	return kept, func() { out.ReleaseLanded(rctx, kept || final) }
}

// spooledClocks moves the run's idle and presence clocks to at, the time of the latest activity among the
// decisions a kept post spooled, so the idle reaper and the pause sweep see a working run while its rows wait in
// the spool. Neither clock moves back, so the first append's writes repeat these harmlessly; the counts, the
// fault hint and the sink copy wait for that append. The debounces and the run-over and MCP rules are
// decisionTouch's. A zero at writes nothing.
func (s *Server) spooledClocks(ctx context.Context, runID uuid.UUID, isOver func() bool, at time.Time) {
	clocks, ok := s.cfg.Store.(landedRunClocks)
	if at.IsZero() || !ok || mcpSandboxCaller(ctx) || isOver() {
		return
	}
	if s.touchDue(runID) {
		_ = clocks.TouchRunAt(ctx, runID, at)
	}
	if now := s.cfg.Now(); s.pause.stampDue(false, runID, now) && clocks.StampRunActiveAt(ctx, runID, at) == nil {
		s.pause.stamped(false, runID, now)
	}
}

// recordIdentifiedDecision records the rows of a single decision post that carries a batch record's identity
// as a batch of that one record is recorded: the primary row and each derived row are one call, a row already
// stored is held, and the decision is counted and its rows sent to the sinks only for what this post appended.
// A single post is not sent again by the proxy, so a row that reached neither the store nor the spool is released
// to the sinks at once, as every single post's is; a spooled row is counted and sent by the drain.
func (s *Server) recordIdentifiedDecision(ctx context.Context, w http.ResponseWriter, runID uuid.UUID, dl egress.DecisionLog, primary *types.AuditEvent, extra []types.AuditEvent) {
	evs := []types.AuditEvent{s.stampAuditEvent(ctx, *primary)}
	for _, ev := range extra {
		evs = append(evs, s.stampAuditEvent(ctx, ev))
	}
	kept, release := s.recordDecisionRows(ctx, runID, evs, []decisionRow{{primary.ID, primary.Time, dl, decisionDurable(dl)}}, true)
	if !decisionDurable(dl) {
		writeJSON(w, http.StatusAccepted, nil) // a DNS query's or a scan bypass's row is best-effort
	} else {
		answerDecisionPost(w, kept)
	}
	release()
}

// withContactLost adds the proxy's statement that it decided while it could not reach the control plane, and
// for how many seconds it had not.
func withContactLost(data json.RawMessage, ageS int64) json.RawMessage {
	m := map[string]json.RawMessage{}
	if err := json.Unmarshal(data, &m); err != nil {
		return data
	}
	m["cp_contact"] = json.RawMessage(`"lost"`)
	m["contact_age_s"] = json.RawMessage(strconv.FormatInt(max(0, ageS), 10))
	// A map of RawMessage cannot fail to marshal.
	out, _ := json.Marshal(m)
	return out
}
