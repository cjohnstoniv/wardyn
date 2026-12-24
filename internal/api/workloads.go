// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/runnerpool"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/sweephealth"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

// Workloads (0.10): a named run request Wardyn keeps running for its owner (store_workloads.go keeps the
// rows). An apply checks the document through the template door and records it; it launches only while
// the stored spec is ahead of its run, through handleCreateRun as the owner, so every gate a POST /runs
// passes applies unchanged and a workload grants nothing. A new run replaces the old one only once it
// exists (create, then end), and one that waits in its pool's queue only once it runs (sweepWorkloadRunEnds),
// unless the old run holds a slot in that pool: then it ends at once; a refused launch is recorded and the
// running one keeps running.
//
// The two halves, normalizeWorkload with PutWorkload and launchWorkload, take no HTTP caller of their own:
// the custom-resource path records and launches through them with a request serviceLaunchRequest builds.

// The run.kill reason a workload's run ends with.
const (
	workloadKillReplaced       = store.WorkloadEndReplaced       // a newer launch of the workload replaced it
	workloadKillDeleted        = store.WorkloadEndDeleted        // the workload was deleted
	workloadKillBindingDeleted = store.WorkloadEndBindingDeleted // its namespace binding was deleted while it started
)

const workloadNotFoundMsg = "There is no workload of that name that you may reach."

func (s *Server) mountWorkloadRoutes(r, securityOps chi.Router) {
	r.Put("/workloads/{name}", s.handlePutWorkload)
	r.Post("/workloads/{name}/preview", s.handlePreviewWorkload)
	r.Get("/workloads", s.handleListWorkloads)
	r.Get("/workloads/{name}", s.handleGetWorkload)
	r.Get("/workloads/{name}/history", s.handleWorkloadHistory)
	r.Delete("/workloads/{name}", s.handleDeleteWorkload)
	r.Post("/workloads/{name}/restart", s.handleRestartWorkload)
	r.Put("/workloads/{name}/policy-pin", s.handlePutWorkloadPolicyPin)
	r.Delete("/workloads/{name}/policy-pin", s.handleDeleteWorkloadPolicyPin)
	// A binding is standing authority over a service identity: the security tier's, applied directly and
	// audited, as a token move is (workload_bindings.go).
	securityOps.Post("/workload-bindings", s.handleCreateWorkloadBinding)
	securityOps.Get("/workload-bindings", s.handleListWorkloadBindings)
	securityOps.Delete("/workload-bindings/{id}", s.handleDeleteWorkloadBinding)
}

func (s *Server) workloadStore(w http.ResponseWriter) (store.WorkloadStore, bool) {
	ws, ok := s.cfg.Store.(store.WorkloadStore)
	if !ok {
		writeErrorReason(w, http.StatusNotImplemented, reasonWorkloadsUnavailable, "workloads require the Postgres store backend")
	}
	return ws, ok
}

// workloadInvalid is the 400 workload_invalid body: the sentence, and the template door's diagnostics when
// the intent is what failed.
type workloadInvalid struct {
	errorBody
	Diagnostics []client.TemplateDiagnostic `json:"diagnostics,omitempty"`
}

func (b *workloadInvalid) write(w http.ResponseWriter) {
	writeJSON(w, http.StatusBadRequest, b)
}

func invalidWorkload(msg string, diags []client.TemplateDiagnostic) *workloadInvalid {
	return &workloadInvalid{errorBody: errorBody{Error: msg, Reason: reasonWorkloadInvalid}, Diagnostics: diags}
}

// normalizeWorkload checks a workload document and returns the record half of its apply: the header as
// written, the intent as the template door normalises a `kind: Run` document's (so a YAML and a JSON copy
// of one spec store the same bytes), and the digest of that intent, run_in and restart_key. The owner,
// the source and the writer are the caller's to set. Nothing is stored on a refusal.
func normalizeWorkload(doc client.WorkloadDocument) (store.WorkloadPut, *workloadInvalid) {
	if err := doc.Validate(); err != nil {
		return store.WorkloadPut{}, invalidWorkload(err.Error(), nil)
	}
	src, err := json.Marshal(client.TemplateDocument{APIVersion: client.TemplateDocumentVersion, Kind: client.RunDocumentKind, Intent: doc.Intent})
	if err != nil {
		return store.WorkloadPut{}, invalidWorkload("the intent cannot be written as JSON", nil)
	}
	res := validateTemplateImport(src, client.TemplateFormatJSON, client.RunDocumentKind)
	if res.Document == nil {
		return store.WorkloadPut{}, invalidWorkload("the intent is not a run document Wardyn accepts; the diagnostics say where", res.Diagnostics)
	}
	intent, err := json.Marshal(res.Document.Intent)
	if err != nil {
		return store.WorkloadPut{}, invalidWorkload("the intent cannot be written as JSON", nil)
	}
	digest, err := json.Marshal(struct {
		Intent     json.RawMessage `json:"intent"`
		RunIn      string          `json:"run_in"`
		RestartKey string          `json:"restart_key"`
	}{intent, doc.RunIn, doc.RestartKey})
	if err != nil {
		return store.WorkloadPut{}, invalidWorkload("the workload cannot be written as JSON", nil)
	}
	sum := sha256.Sum256(digest)
	return store.WorkloadPut{Name: doc.Name, Description: doc.Description, RunIn: doc.RunIn, RestartKey: doc.RestartKey,
		Intent: intent, Digest: hex.EncodeToString(sum[:])}, nil
}

// writeWorkloadPutError answers a refused PutWorkload. ok is false when err was answered.
func writeWorkloadPutError(w http.ResponseWriter, r *http.Request, err error) bool {
	if err == nil {
		return true
	}
	if ref, refused := workloadPutRefusal(err); refused {
		writeErrorReason(w, ref.Status, ref.Reason, ref.Error)
	} else {
		writeServerError(w, r, "record workload", err)
	}
	return false
}

// handlePutWorkload is PUT /workloads/{name}: apply the caller's own workload of that name. 201 when it is
// new, 200 otherwise; a refused launch is a 200 too, because the spec was stored.
func (s *Server) handlePutWorkload(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.workloadStore(w)
	if !ok {
		return
	}
	if refuseForeignApplyOwner(w, r) {
		return
	}
	var req client.WorkloadApplyRequest
	if !decodeStrict(w, r, &req) {
		return
	}
	in, invalid := normalizeWorkload(client.WorkloadDocument{APIVersion: client.TemplateDocumentVersion, Kind: client.WorkloadDocumentKind,
		Name: chi.URLParam(r, "name"), Description: req.Description, RunIn: req.RunIn, RestartKey: req.RestartKey, Intent: req.Intent})
	if invalid != nil {
		invalid.write(w)
		return
	}
	ctx := r.Context()
	owner := principalFromRequest(r)
	in.Owner, in.Source, in.By = owner, store.WorkloadSourceAPI, owner
	wl, write, err := ws.PutWorkload(ctx, in)
	if !writeWorkloadPutError(w, r, err) {
		return
	}
	if write != store.WorkloadUnchanged {
		actorType, actor := actorFromRequest(r)
		s.recordAudit(ctx, s.auditEvent(nil, actorType, actor, "workload.apply", workloadTarget(wl), "success", mustJSON(map[string]any{
			"name": wl.Name, "owner": wl.Owner, "source": wl.Source, "generation": wl.Generation, "digest": wl.Digest, "outcome": write,
		})))
	}
	launch, err := s.launchWorkload(r, ws, wl)
	if err != nil {
		writeServerError(w, r, "launch workload", err)
		return
	}
	status := http.StatusOK
	if write == store.WorkloadCreated {
		status = http.StatusCreated
	}
	s.answerWorkload(w, r, ws, wl, client.WorkloadOutcome(write), launch, status)
}

// answerWorkload writes an apply's or a restart's answer: the workload as it reads after the launch.
func (s *Server) answerWorkload(w http.ResponseWriter, r *http.Request, ws store.WorkloadStore, wl store.Workload, outcome client.WorkloadOutcome,
	launch client.WorkloadLaunch, status int,
) {
	v, err := ws.GetWorkload(r.Context(), wl.Owner, wl.Name)
	if err != nil {
		v = store.WorkloadView{Workload: wl} // deleted under the apply: answer what was recorded
	}
	writeJSON(w, status, client.WorkloadApplyResult{Workload: s.workloadReadFor(r, v), Outcome: outcome, Launch: launch})
}

// viewServiceStatus is v's run's service health as the run routes serve it at now: unknown
// while paused or stale, with the observation time kept, and Wardyn's own check beside it when the
// run has a reading of one. Nil when the run has no health yet.
func viewServiceStatus(v store.WorkloadView, now time.Time) *types.RunServiceStatus {
	if v.RunState == "" || v.ServiceHealth == "" {
		return nil
	}
	run := []types.AgentRun{{PausedAt: v.RunPausedAt, ServiceStatus: &types.RunServiceStatus{Health: types.ServiceHealthState(v.ServiceHealth), Probe: v.ServiceProbe}}}
	if v.ServiceObservedAt != nil {
		run[0].ServiceStatus.ObservedAt = *v.ServiceObservedAt
	}
	projectServiceHealth(run, now)
	return run[0].ServiceStatus
}

// viewWireRunState is v's run's state as a run read answers it: PAUSED for a paused run (wireRunState).
func viewWireRunState(v store.WorkloadView) types.RunState {
	return wireRunState(types.AgentRun{State: v.RunState, PausedAt: v.RunPausedAt, LostReason: v.RunLostReason})
}

func workloadTarget(wl store.Workload) string { return wl.Owner + "/" + wl.Name }

// workloadOut is a stored workload as the API reports it at now to a reader of tier (workloadReadTier).
func workloadOut(v store.WorkloadView, tier workspaceReadTier, now time.Time) client.Workload {
	out := client.Workload{Name: v.Name, Owner: v.Owner, Source: client.WorkloadSource(v.Source), Namespace: v.SourceNamespace,
		Description: v.Description, RunIn: v.RunIn, RestartKey: v.RestartKey, Generation: v.Generation,
		CurrentGeneration: v.CurrentGeneration, RunID: v.CurrentRunID, State: string(viewWireRunState(v)), CreatedAt: v.CreatedAt, UpdatedAt: v.UpdatedAt}
	if st := viewServiceStatus(v, now); st != nil {
		out.State += "/" + string(viewServiceHealth(v, st, now)) // the worse of the two readings, as the run list's chip
	}
	if tier == workspaceReadFull { // the digest of an intent whose host axis is withheld would let a reader test guesses at it
		out.Digest, out.PolicyPin = v.Digest, v.PolicyPin
	}
	_ = json.Unmarshal(redactWorkloadIntentForRead(v.Intent, tier), &out.Intent) //nolint:errcheck // the door wrote it; an unreadable intent reads as none
	if f := v.LastRefusal; f != nil {
		out.LastRefusal = &client.WorkloadRefusal{Generation: f.Generation, Reason: f.Reason, Message: f.Message, At: f.At}
		if tier != workspaceReadFull {
			out.LastRefusal.Message = "" // the sentence can name the image the intent's read blanks; the reason code stays
		}
	}
	return out
}

// workloadReadTier is the tier the caller of r reads owner's workloads at (helpers.go's workspace tiers):
// in full as the owner, as the sponsor of a service-identity owner, or as an operator; with the host axis
// withheld as the security tier reading anyone else's. No other caller reaches another owner's workload.
func (s *Server) workloadReadTier(r *http.Request, owner string) workspaceReadTier {
	ctx := r.Context()
	if s.isOperator(ctx) || !s.isSecurityOperator(ctx) || owner == principalFromRequest(r) || s.sponsorsWorkloadOwner(r, owner) {
		return workspaceReadFull
	}
	return workspaceReadSecurity
}

// workloadIntentImageKeys are the intent's keys that name a registry coordinate: the image the run uses,
// and the one it picks from the organisation's allowed list.
var workloadIntentImageKeys = []string{"image", "allowed_image"}

// redactWorkloadIntentForRead projects a stored workload intent down to its reader's tier, as
// redactWorkspaceForRead does a workspace: below full, the host axis goes and the egress axis stays. The
// host axis in an intent is an inline workspace mount's source (a host path), the image coordinates, and
// the secret names content inspection resolves. Like redactProfileForRead it deletes or blanks decoded
// keys, so a field a newer intent carries is kept, and it fails closed: a part that does not decode is
// withheld whole.
func redactWorkloadIntentForRead(raw json.RawMessage, tier workspaceReadTier) json.RawMessage {
	if tier == workspaceReadFull || len(raw) == 0 {
		return raw
	}
	var intent map[string]json.RawMessage
	if err := json.Unmarshal(raw, &intent); err != nil {
		return nil
	}
	for _, k := range workloadIntentImageKeys {
		if _, ok := intent[k]; ok {
			intent[k] = json.RawMessage(`""`)
		}
	}
	if pol, ok := intent["inline_policy"]; ok {
		if pol = redactWorkloadPolicyForRead(pol); pol == nil {
			delete(intent, "inline_policy")
		} else {
			intent["inline_policy"] = pol
		}
	}
	out, err := json.Marshal(intent)
	if err != nil {
		return nil
	}
	return out
}

// redactWorkloadPolicyForRead is redactWorkloadIntentForRead for the intent's inline_policy: each
// workspace mount's source blanked, content inspection's workspace_secret_names dropped. nil when the
// policy does not decode.
func redactWorkloadPolicyForRead(raw json.RawMessage) json.RawMessage {
	var pol map[string]json.RawMessage
	if err := json.Unmarshal(raw, &pol); err != nil {
		return nil
	}
	if m, ok := pol["workspace_mounts"]; ok {
		var mounts []map[string]json.RawMessage
		if err := json.Unmarshal(m, &mounts); err != nil {
			delete(pol, "workspace_mounts")
		} else {
			for _, mount := range mounts {
				if _, ok := mount["source"]; ok {
					mount["source"] = json.RawMessage(`""`)
				}
			}
			if pol["workspace_mounts"], err = json.Marshal(mounts); err != nil {
				return nil
			}
		}
	}
	if li, ok := pol["llm_inspection"]; ok {
		var spec map[string]json.RawMessage
		if err := json.Unmarshal(li, &spec); err != nil {
			delete(pol, "llm_inspection")
		} else {
			delete(spec, "workspace_secret_names")
			if pol["llm_inspection"], err = json.Marshal(spec); err != nil {
				return nil
			}
		}
	}
	out, err := json.Marshal(pol)
	if err != nil {
		return nil
	}
	return out
}

// launchWorkload launches wl's spec when a launch is owed and this replica takes the claim, as the
// identity r carries: the owner, on the apply's own request or on one serviceLaunchRequest built. The
// launch is handleCreateRun on a POST /api/v1/runs made of the stored intent, so a refusal is the create
// path's own reason and sentence. A launched run becomes the workload's and then the run it replaces is
// ended; a refused one is recorded, and the current run keeps running. An error leaves the claim to lapse.
func (s *Server) launchWorkload(r *http.Request, ws store.WorkloadStore, wl store.Workload) (client.WorkloadLaunch, error) {
	none := client.WorkloadLaunch{State: client.WorkloadNoLaunch}
	if wl.CurrentGeneration >= wl.Generation {
		return none, nil // a live or ended run of this spec stands: an ended one is restarted, never relaunched
	}
	claimed, ok, err := ws.ClaimWorkloadLaunch(r.Context(), wl.ID)
	if err != nil || !ok {
		return none, err
	}
	return s.launchClaimed(r, ws, claimed, nil)
}

// launchClaimed is launchWorkload once claimed, the workload ClaimWorkloadLaunch returned, holds the claim.
// binding is the namespace binding a custom resource's launch was authorised under, nil for any other
// launch: the run is recorded only while that binding exists (recordWorkloadRun).
func (s *Server) launchClaimed(r *http.Request, ws store.WorkloadStore, claimed store.Workload, binding *uuid.UUID) (client.WorkloadLaunch, error) {
	none := client.WorkloadLaunch{State: client.WorkloadNoLaunch}
	ctx := r.Context()
	if claimed.Source == store.WorkloadSourceK8s && claimed.SourcePoolID == nil {
		// A custom resource's runs go to its binding's pool only; with the pool gone there is nowhere to go.
		gone := &runnerpool.Refusal{Reason: runnerpool.ReasonNotFound}
		return s.refuseWorkloadLaunch(r, ws, claimed, string(gone.Reason), gone.Message(), nil)
	}
	if binding != nil {
		r = r.WithContext(withLaunchBinding(ctx, *binding)) // a run that waits in its queue starts only while it exists
	}
	pinned, pin := withPolicyPin(r.Context(), claimed.PolicyPin) // stepPolicyPin refuses a launch off it before the create answers
	cr, err := workloadCreateRequest(r.WithContext(pinned), claimed)
	if err != nil {
		return none, err
	}
	launch := &store.WorkloadLaunch{Workload: claimed.ID, Claim: claimed.ClaimToken, Generation: claimed.Generation, Binding: binding}
	cw := newQueueRefusalCapture()
	s.handleCreateRun(cw, cr.WithContext(store.WithWorkloadLaunch(cr.Context(), launch)))
	if cw.status != http.StatusCreated {
		reason, msg, _ := cw.refused()
		if reason == "" {
			reason = reasonInternalError
		}
		return s.refuseCreatedLaunch(r, ws, claimed, launch, reason, workloadRefusalMsg(reason, msg), pin)
	}
	var created createRunResponse
	if err := json.Unmarshal(cw.body, &created); err != nil {
		return none, fmt.Errorf("read the launched run: %w", err)
	}
	prev, err := s.recordWorkloadRun(r, ws, claimed, launch, created.ID)
	if err != nil {
		return s.untakenWorkloadLaunch(r, ws, claimed, created.ID, err)
	}
	actorType, actor := workloadActorOf(r)
	s.recordAudit(ctx, s.auditEvent(&created.ID, actorType, actor, "workload.launch", workloadTarget(claimed), "success", mustJSON(map[string]any{
		"name": claimed.Name, "owner": claimed.Owner, "generation": claimed.Generation, "run_id": created.ID,
	})))
	if prev != nil && *prev != created.ID {
		s.endWorkloadRun(r, *prev, claimed, workloadKillReplaced)
		s.recordAudit(ctx, s.auditEvent(&created.ID, actorType, actor, "workload.replace", workloadTarget(claimed), "success", mustJSON(map[string]any{
			"name": claimed.Name, "owner": claimed.Owner, "generation": claimed.Generation, "old_run_id": *prev, "new_run_id": created.ID,
		})))
	}
	return client.WorkloadLaunch{State: client.WorkloadLaunched, RunID: &created.ID, Warnings: created.Warnings}, nil
}

// workloadDefaultGrantHint follows a launch's placement_credential refusal of one of its policy's grants.
const workloadDefaultGrantHint = "The grant may come from the default policy, which a workload's inline_policy is laid onto: " +
	"set eligible_grants in the inline_policy, [] for none, to replace the default's grants."

// workloadRefusalMsg is the sentence a launch refused with reason and the create path's msg records. A
// credential refusal of a grant (a path under ProxyConfig.Policy.EligibleGrants, placement.Refusal.Error)
// says where such a grant often comes from, within the status message's bound.
func workloadRefusalMsg(reason, msg string) string {
	if reason != string(placement.ReasonPlacementCredential) || !strings.HasPrefix(msg, "ProxyConfig.Policy.EligibleGrants[") {
		return msg
	}
	return clipUTF8(msg+" "+workloadDefaultGrantHint, runnerwire.MaxWorkloadMessage)
}

// workloadCreateRequest is the POST /api/v1/runs a launch of wl makes on r's identity: the stored intent
// as a Run document's request (its inline_policy laid on as the overlay), named for the workload, with the
// header's description and run_in, and fenced to the binding's pool for a custom resource.
func workloadCreateRequest(r *http.Request, wl store.Workload) (*http.Request, error) {
	var intent client.TemplateIntent
	if err := json.Unmarshal(wl.Intent, &intent); err != nil {
		return nil, fmt.Errorf("read the workload intent: %w", err)
	}
	req, err := client.RunDocumentRequest(intent)
	if err != nil {
		return nil, err
	}
	req.Title, req.Description, req.RunIn = wl.Name, wl.Description, wl.RunIn
	if wl.Source == store.WorkloadSourceK8s && wl.SourcePoolID != nil {
		req.RunnerPoolID = wl.SourcePoolID.String()
	}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	cr := r.Clone(withLaunchWorkload(r.Context(), wl)) // its run is minted under wl's SPIFFE ID
	cr.Method, cr.URL, cr.RequestURI = http.MethodPost, &url.URL{Path: "/api/v1/runs"}, ""
	cr.Body, cr.ContentLength, cr.GetBody = io.NopCloser(bytes.NewReader(body)), int64(len(body)), nil
	cr.Header.Set("Content-Type", "application/json")
	cr.Header.Del(idempotencyKeyHeader) // a launch calls handleCreateRun, never the keyed route; this keeps it so
	return cr, nil
}

// refuseWorkloadLaunch records the claimed launch's refusal, which leaves the current run running, and
// answers it, with a pin mismatch's two digests in its audit row. A claim that lapsed and was taken by another launch records nothing.
func (s *Server) refuseWorkloadLaunch(r *http.Request, ws store.WorkloadStore, wl store.Workload, reason, msg string, pin *policyPinCheck) (client.WorkloadLaunch, error) {
	ctx := r.Context()
	err := ws.RecordWorkloadRefusal(ctx, wl.ID, wl.ClaimToken, store.WorkloadRefusal{Generation: wl.Generation, Reason: reason, Message: msg, At: s.cfg.Now().UTC()})
	switch {
	case errors.Is(err, store.ErrWorkloadSuperseded) || errors.Is(err, store.ErrNotFound):
		return client.WorkloadLaunch{State: client.WorkloadNoLaunch}, nil
	case err != nil:
		return client.WorkloadLaunch{}, err
	}
	actorType, actor := workloadActorOf(r)
	data := map[string]any{"name": wl.Name, "owner": wl.Owner, "generation": wl.Generation, "reason": reason}
	if pin != nil && reason == reasonWorkloadPolicyPinMismatch {
		// The pin the launch was held to and the digest its policy resolved to (stepPolicyPin).
		data["policy_pin"] = pin.want
		data["policy_digest"] = pin.got
	}
	s.recordAudit(ctx, s.auditEvent(nil, actorType, actor, "workload.launch_refused", workloadTarget(wl), "denied", mustJSON(data)))
	return client.WorkloadLaunch{State: client.WorkloadRefused, Reason: reason, Message: msg}, nil
}

// endWorkloadRun ends runID, a run that is no longer wl's own, as the caller of r: the run a newer launch
// replaced, the current run of a deleted workload, or a run whose record another launch won. The run.kill
// row says why. A run that has ended already is left as it is. The run is owed its end in
// workload_run_ends, written with the delete or the record that let it go, and the end works detached from
// r: a caller who goes away does not cut it short, and an end that does not finish here is finished by
// sweepWorkloadRunEnds.
func (s *Server) endWorkloadRun(r *http.Request, runID uuid.UUID, wl store.Workload, why string) {
	killerType, killer := workloadActorOf(r)
	s.endOwedWorkloadRun(r.Context(), store.WorkloadRunEnd{RunID: runID, Owner: wl.Owner, Name: wl.Name, Generation: wl.Generation, Reason: why},
		killerType, killer)
}

// endUntakenWorkloadRun ends runID, a run a launch of wl started that the workload did not take. Nothing
// else remembers that run, so it is recorded as owed its end first.
func (s *Server) endUntakenWorkloadRun(r *http.Request, ws store.WorkloadStore, runID uuid.UUID, wl store.Workload, why string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), killCascadeTimeout)
	defer cancel()
	if err := ws.OweWorkloadRunEnd(ctx, store.WorkloadRunEnd{RunID: runID, Owner: wl.Owner, Name: wl.Name, Generation: wl.Generation, Reason: why}); err != nil {
		slog.ErrorContext(ctx, "wardynd: record a workload's run as owed its end", slog.String("run_id", runID.String()),
			slog.String("workload", workloadTarget(wl)), slog.Any("err", err))
	}
	s.endWorkloadRun(r, runID, wl, why)
}

// endOwedWorkloadRun ends e's run as killer and then drops what was owed, and reports whether the run is
// ended. The reads and the kill run on a context detached from ctx and bounded, as killRunCascade's own
// are. Once the KILLED transition is won the end is durable: a teardown cut short is the sandbox sweep's to
// finish (recoverAbandonedKillTail). A run that is not ended here stays owed.
func (s *Server) endOwedWorkloadRun(ctx context.Context, e store.WorkloadRunEnd, killerType types.ActorType, killer string) bool {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), killCascadeTimeout)
	defer cancel()
	extra := map[string]any{"reason": e.Reason, "workload": e.Name, "generation": e.Generation}
	run, err := s.cfg.Store.GetRun(ctx, e.RunID)
	ended := err == nil && isTerminalRunState(run.State)
	// A lost CAS is a move between live states (a dispatch claim, the sandbox coming up): re-read and kill
	// from the state the run now holds, as killLiveRun does.
	for attempt := 1; err == nil && !ended; attempt++ {
		applied, killData, kerr := s.killRunCascade(ctx, run, killerType, killer, extra)
		if kerr != nil || applied || attempt == killCASAttempts {
			ended = applied
			if err = kerr; err == nil && len(killData) > 0 {
				err = fmt.Errorf("teardown steps failed: %v", killData)
			}
			break
		}
		run, err = s.cfg.Store.GetRun(ctx, e.RunID)
		ended = err == nil && isTerminalRunState(run.State)
	}
	if errors.Is(err, store.ErrNotFound) {
		ended, err = true, nil // the run row is gone, and its owed end with it
	}
	target := e.Owner + "/" + e.Name
	if err != nil {
		slog.ErrorContext(ctx, "wardynd: end a workload's run", slog.String("run_id", e.RunID.String()), slog.String("workload", target), slog.Any("err", err))
	}
	ws, ok := s.cfg.Store.(store.WorkloadStore)
	if !ended || !ok {
		return ended
	}
	if err := ws.DropWorkloadRunEnd(ctx, e.RunID); err != nil {
		slog.ErrorContext(ctx, "wardynd: drop a workload run's owed end", slog.String("run_id", e.RunID.String()), slog.String("workload", target), slog.Any("err", err))
	}
	return true
}

// workloadRunEndGrace is how old an owed end must be before the sweep takes it: longer than an end in
// flight takes (its reads share one killCascadeTimeout and its won kill has its own), so the sweep does not
// race the request that let the run go.
const workloadRunEndGrace = 2*killCascadeTimeout + 30*time.Second

// workloadRunEndBatch bounds the owed ends one sweep pass takes; the rest wait for the next pass.
const workloadRunEndBatch = 100

// sweepWorkloadRunEnds ends the runs that workloads let go of and whose end was cut short: the request
// went away, a read failed, or the process died first. It runs on the workload status sweeper's cadence,
// on one replica, as system/wardynd. No other sweep reaches such a run: the sandbox sweep takes terminal
// runs only, and the lease sweep only a run past its end or its lifetime cap.
//
// It also settles a replacement that waited in its pool's queue (SetWorkloadRun): once the new run is
// running the old one ends and the replacement is recorded; when the new run ends before it ran (the
// start refused it, or it was ended while it waited) the workload takes the old run back and records the
// refusal. Until then the old run keeps running, and its owed end takes no place in a pass
// (store.WorkloadStore.ListDueWorkloadRunEnds), so ends that wait never hold back one that is due. A pass
// starts after the last end a full pass read, so ends that keep failing never hold back the ones behind them.
func (s *Server) sweepWorkloadRunEnds(ctx context.Context) error {
	ws, ok := s.cfg.Store.(store.WorkloadStore)
	if !ok {
		return nil
	}
	ctx, end, ok := s.beginLeaderSweep(ctx)
	if !ok {
		sweephealth.NotOwner(ctx) // a follower's empty pass is not the leader's success on the shared row
		return nil
	}
	defer end()
	owed, next, err := ws.ListDueWorkloadRunEnds(ctx, workloadRunEndGrace, s.workloadEndsFrom.Load(), workloadRunEndBatch)
	if err != nil {
		return err
	}
	s.workloadEndsFrom.Store(next)
	for _, e := range owed {
		if ctx.Err() != nil {
			return ctx.Err() // the rest wait for the next pass
		}
		switch {
		case e.AfterRunID == nil:
			s.endOwedWorkloadRunUnlessHeld(ctx, ws, e)
		case e.AfterState == types.RunRunning || e.AfterState == types.RunWaiting, isTerminalRunState(e.AfterState) && e.AfterRan:
			s.takeOverWorkloadRun(ctx, e)
		case isTerminalRunState(e.AfterState):
			s.restoreWorkloadRun(ctx, ws, e)
		}
	}
	return nil
}

// takeOverWorkloadRun ends e's run now that e.AfterRunID, the queued run that replaces it, is running (or
// ran, and has ended since: a normal end of the run that replaced it), and records the replacement.
func (s *Server) takeOverWorkloadRun(ctx context.Context, e store.WorkloadRunEnd) {
	if !s.endOwedWorkloadRun(ctx, e, types.ActorSystem, "wardynd") {
		return
	}
	s.recordAudit(ctx, s.auditEvent(e.AfterRunID, types.ActorSystem, "wardynd", "workload.replace", e.Owner+"/"+e.Name, "success", mustJSON(map[string]any{
		"name": e.Name, "owner": e.Owner, "generation": e.Generation, "old_run_id": e.RunID, "new_run_id": *e.AfterRunID,
	})))
}

// workloadReplacementEndedMsg is the refusal a workload records when its queued replacement ended before
// it ran.
const workloadReplacementEndedMsg = "The new run ended before it started, so the run it was to replace keeps running."

// restoreWorkloadRun gives the workload back e's run, because e.AfterRunID, the queued run that was to
// replace it, ended before it ran, and records why as the launch's refusal: the queue's reason when the
// start refused it, else the state it ended in.
func (s *Server) restoreWorkloadRun(ctx context.Context, ws store.WorkloadStore, e store.WorkloadRunEnd) {
	reason := queueToken(e.AfterDetail)
	if reason == "" {
		reason = strings.ToLower(string(e.AfterState))
	}
	restored, err := ws.RestoreWorkloadRun(ctx, e, store.WorkloadRefusal{Generation: e.Generation, Reason: reason, Message: workloadReplacementEndedMsg,
		At: s.cfg.Now().UTC()})
	if err != nil {
		slog.ErrorContext(ctx, "wardynd: give a workload back its run", slog.String("run_id", e.RunID.String()), slog.String("workload", e.Owner+"/"+e.Name), slog.Any("err", err))
		return
	}
	if restored {
		s.recordAudit(ctx, s.auditEvent(e.AfterRunID, types.ActorSystem, "wardynd", "workload.launch_refused", e.Owner+"/"+e.Name, "denied", mustJSON(map[string]any{
			"name": e.Name, "owner": e.Owner, "generation": e.Generation, "reason": reason,
		})))
	}
}

// workloadOwnerOf is the owner a workload route acts for: ?owner= when given, else the caller. ok is false
// when the caller may not reach that owner's workloads for what the route does. Reading and stopping are
// the reach a run's read and stop have (ownsRunOrSponsorOrAdmin): the owner, the current sponsor of a
// service-identity owner, and the security tier. A restart, or any action that launches as the service
// identity, is narrower (launches): only the owner, the service's sponsor, or an operator (isOperator, a
// super admin). A security_admin may stop a workload as a containment power, but may not launch as the
// service.
func (s *Server) workloadOwnerOf(r *http.Request, launches bool) (string, bool) {
	caller := principalFromRequest(r)
	owner := r.URL.Query().Get("owner")
	if owner == "" || owner == caller {
		return caller, caller != ""
	}
	return owner, s.mayReachWorkloadsOf(r, owner, launches)
}

// mayReachWorkloadsOf reports whether the caller of r, who is not owner, may reach owner's workloads for
// what workloadOwnerOf's launches says.
func (s *Server) mayReachWorkloadsOf(r *http.Request, owner string, launches bool) bool {
	if launches {
		return s.isOperator(r.Context()) || s.sponsorsWorkloadOwner(r, owner)
	}
	return s.isSecurityOperator(r.Context()) || s.sponsorsWorkloadOwner(r, owner)
}

// workloadReadFor is a stored workload as the API reports it to the caller of r: at the caller's read tier,
// with whether the caller may restart it (the rule POST /workloads/{name}/restart enforces).
func (s *Server) workloadReadFor(r *http.Request, v store.WorkloadView) client.Workload {
	out := workloadOut(v, s.workloadReadTier(r, v.Owner), s.cfg.Now())
	out.CanRestart = s.canRestartWorkload(r, v.Owner)
	return out
}

// canRestartWorkload is workloadOwnerOf's rule for a restart, for a workload of owner.
func (s *Server) canRestartWorkload(r *http.Request, owner string) bool {
	if caller := principalFromRequest(r); owner == caller {
		return caller != ""
	}
	return s.mayReachWorkloadsOf(r, owner, true)
}

// sponsorsWorkloadOwner reports whether the caller of r is a current sponsor (the sponsor or a co-sponsor) of the
// service identity owner names. A service and a portal's delegated token never are, as for a run (sponsorsRun).
func (s *Server) sponsorsWorkloadOwner(r *http.Request, owner string) bool {
	name, ok := strings.CutPrefix(owner, types.ServicePrincipalPrefix)
	caller := principalFromRequest(r)
	if !ok || caller == "" || isServicePrincipal(caller) || delegatedRequest(r.Context()) {
		return false
	}
	si, err := s.serviceRecord(r.Context(), name)
	_, sponsors := si.SponsorshipOf(caller)
	return err == nil && sponsors
}

// workloadFor reads the workload a {name} route names, for the owner workloadOwnerOf resolves (launches as
// it says there). A missing workload and one the caller may not reach get the same 404.
func (s *Server) workloadFor(w http.ResponseWriter, r *http.Request, ws store.WorkloadStore, launches bool) (store.WorkloadView, bool) {
	var v store.WorkloadView
	err := store.ErrNotFound
	if owner, ok := s.workloadOwnerOf(r, launches); ok {
		v, err = ws.GetWorkload(r.Context(), owner, chi.URLParam(r, "name"))
	}
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeErrorReason(w, http.StatusNotFound, reasonWorkloadNotFound, workloadNotFoundMsg)
		return v, false
	case err != nil:
		writeServerError(w, r, "read workload", err)
		return v, false
	}
	return v, true
}

// handleGetWorkload is GET /workloads/{name}[?owner=]: the normalised document with its run's state.
func (s *Server) handleGetWorkload(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.workloadStore(w)
	if !ok {
		return
	}
	if v, ok := s.workloadFor(w, r, ws, false); ok {
		writeJSON(w, http.StatusOK, s.workloadReadFor(r, v))
	}
}

// handleListWorkloads is GET /workloads[?owner=][&run_id=]: the caller's own and those of the service
// identities they sponsor; every owner's for the security tier; one owner's with ?owner=, or none when the
// caller may not reach that owner. With ?run_id= it lists only the workload whose current run that is, if
// the caller may read it.
func (s *Server) handleListWorkloads(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.workloadStore(w)
	if !ok {
		return
	}
	page, ok := parseListPage(w, r, defaultListLimit)
	if !ok {
		return
	}
	var byRun *uuid.UUID
	if q := r.URL.Query().Get("run_id"); q != "" {
		id, err := uuid.Parse(q)
		if err != nil {
			writeErrorReason(w, http.StatusBadRequest, reasonInvalidRunIDParam, "invalid run_id")
			return
		}
		byRun = &id
	}
	ctx := r.Context()
	owners, all, err := s.workloadListOwners(r)
	if err != nil {
		writeServerError(w, r, "list workloads", err)
		return
	}
	servePage(w, r, page, func(p store.Page) ([]client.Workload, error) {
		var rows []store.WorkloadView
		var lerr error
		switch {
		case byRun != nil:
			rows, lerr = workloadOfRun(ctx, ws, *byRun, owners, all)
		case all:
			rows, lerr = ws.ListWorkloads(ctx, p)
		default:
			rows, lerr = ws.ListWorkloadsOf(ctx, owners, p)
		}
		out := make([]client.Workload, 0, len(rows))
		type reach struct {
			tier workspaceReadTier
			may  bool
		}
		reaches := map[string]reach{} // one sponsor read per owner, not per row
		for _, v := range rows {
			rc, ok := reaches[v.Owner]
			if !ok {
				rc = reach{s.workloadReadTier(r, v.Owner), s.canRestartWorkload(r, v.Owner)}
				reaches[v.Owner] = rc
			}
			row := workloadOut(v, rc.tier, s.cfg.Now())
			row.CanRestart = rc.may
			out = append(out, row)
		}
		return out, lerr
	}, nil)
}

// workloadOfRun is the workload whose current run is runID, as a list of one, or none when no workload has
// it or its owner is not among the owners the caller lists (all: every owner).
func workloadOfRun(ctx context.Context, ws store.WorkloadStore, runID uuid.UUID, owners []string, all bool) ([]store.WorkloadView, error) {
	v, err := ws.GetWorkloadByRun(ctx, runID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return nil, nil
	case err != nil:
		return nil, err
	case !all && !slices.Contains(owners, v.Owner):
		return nil, nil
	}
	return []store.WorkloadView{v}, nil
}

// workloadListOwners is whose workloads GET /workloads lists: all, or the owners named.
func (s *Server) workloadListOwners(r *http.Request) (owners []string, all bool, err error) {
	ctx := r.Context()
	if r.URL.Query().Get("owner") != "" {
		if owner, ok := s.workloadOwnerOf(r, false); ok {
			return []string{owner}, false, nil
		}
		return nil, false, nil
	}
	if s.isSecurityOperator(ctx) {
		return nil, true, nil
	}
	caller := principalFromRequest(r)
	owners = []string{caller}
	ss, ok := s.cfg.Store.(store.ServiceIdentityStore)
	if !ok || isServicePrincipal(caller) || delegatedRequest(ctx) {
		return owners, false, nil
	}
	sponsored, err := ss.ListServiceIdentities(ctx, caller, store.Page{})
	for _, si := range sponsored {
		owners = append(owners, types.ServicePrincipalPrefix+si.Name)
	}
	return owners, false, err
}

// handleDeleteWorkload is DELETE /workloads/{name}[?owner=]: the row goes, then its run is ended. A custom
// resource's workload is deleted in Git; through the API only the security tier may, and the resource
// writes it back unless it is gone too.
func (s *Server) handleDeleteWorkload(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.workloadStore(w)
	if !ok {
		return
	}
	v, ok := s.workloadFor(w, r, ws, false)
	if !ok {
		return
	}
	ctx := r.Context()
	if v.Source == store.WorkloadSourceK8s && !s.isSecurityOperator(ctx) {
		writeErrorReason(w, http.StatusConflict, reasonWorkloadManagedByK8s,
			"This workload belongs to its custom resource: delete the resource in Git, or ask an admin.")
		return
	}
	removed, err := ws.DeleteWorkload(ctx, v.Owner, v.Name)
	switch {
	case errors.Is(err, store.ErrNotFound):
		writeErrorReason(w, http.StatusNotFound, reasonWorkloadNotFound, workloadNotFoundMsg)
		return
	case err != nil:
		writeServerError(w, r, "delete workload", err)
		return
	}
	data := map[string]any{"name": removed.Name, "owner": removed.Owner, "source": removed.Source, "via": "api"}
	if removed.PolicyPin != "" {
		data["policy_pin"] = removed.PolicyPin // the pin the delete drops: an apply of the same name starts unpinned
	}
	if id := removed.CurrentRunID; id != nil {
		s.endWorkloadRun(r, *id, removed, workloadKillDeleted)
		data["ended_run_id"] = *id
	}
	actorType, actor := actorFromRequest(r)
	s.recordAudit(ctx, s.auditEvent(removed.CurrentRunID, actorType, actor, "workload.delete", workloadTarget(removed), "success", mustJSON(data)))
	w.WriteHeader(http.StatusNoContent)
}

// handleRestartWorkload is POST /workloads/{name}/restart[?owner=]: a fresh run of the same spec, then the
// old one ends; a refused one leaves the old one running. Only the owner, the service's sponsor or an
// operator may restart; a security_admin may delete but not restart (workloadOwnerOf). The launch is the
// owner's: the owner's own request, or for a service identity's workload its authority as its token would carry it. A person's
// workload restarted by someone else is recorded and starts at the owner's next apply, because nothing
// launches as a person without their session.
func (s *Server) handleRestartWorkload(w http.ResponseWriter, r *http.Request) {
	ws, ok := s.workloadStore(w)
	if !ok {
		return
	}
	v, ok := s.workloadFor(w, r, ws, true)
	if !ok {
		return
	}
	ctx := r.Context()
	var wl store.Workload
	by, err := s.restartRequester(r, v.Owner)
	if err == nil {
		wl, err = ws.RestartWorkload(ctx, v.ID, by)
	}
	switch {
	case errors.Is(err, store.ErrNotFound), errors.Is(err, store.ErrIdentityDeactivated):
		writeErrorReason(w, http.StatusNotFound, reasonWorkloadNotFound, workloadNotFoundMsg)
		return
	case err != nil:
		writeServerError(w, r, "restart workload", err)
		return
	}
	actorType, actor := actorFromRequest(r)
	s.recordAudit(ctx, s.auditEvent(nil, actorType, actor, "workload.restart", workloadTarget(wl), "success", mustJSON(map[string]any{
		"name": wl.Name, "owner": wl.Owner, "generation": wl.Generation,
	})))
	launch, err := s.restartLaunch(r, ws, wl, by)
	if err != nil {
		writeServerError(w, r, "launch workload", err)
		return
	}
	s.answerWorkload(w, r, ws, wl, client.WorkloadUnchanged, launch, http.StatusOK)
}

// restartRequester is the sponsorship through which the caller of r reaches the workloads of owner, a service
// identity: the restart and its launch hold to it, since the caller's reach rests on it (mayReachWorkloadsOf). The
// owner and an operator reach them on their own standing, and get the zero value. ErrNotFound when the caller holds
// no sponsorship of the identity any more.
func (s *Server) restartRequester(r *http.Request, owner string) (store.ServiceRequester, error) {
	name, ok := strings.CutPrefix(owner, types.ServicePrincipalPrefix)
	caller := principalFromRequest(r)
	if !ok || caller == owner || s.isOperator(r.Context()) {
		return store.ServiceRequester{}, nil
	}
	si, err := s.serviceRecord(r.Context(), name)
	if err != nil {
		return store.ServiceRequester{}, err
	}
	since, held := si.SponsorshipOf(caller)
	if !held {
		return store.ServiceRequester{}, store.ErrNotFound
	}
	return store.ServiceRequester{Service: name, Person: caller, Since: since}, nil
}

// restartLaunch launches a restarted workload as its owner (handleRestartWorkload says who that can be). A
// custom resource's workload launches, whoever asks, as a report of its resource would: under the namespace
// binding that holds now (launchUnderBinding), so a binding deleted since sends nothing to its pool.
func (s *Server) restartLaunch(r *http.Request, ws store.WorkloadStore, wl store.Workload, by store.ServiceRequester) (client.WorkloadLaunch, error) {
	k8s := wl.Source == store.WorkloadSourceK8s
	if principalFromRequest(r) == wl.Owner && !k8s {
		return s.launchWorkload(r, ws, wl)
	}
	name, ok := strings.CutPrefix(wl.Owner, types.ServicePrincipalPrefix)
	if !ok {
		return client.WorkloadLaunch{State: client.WorkloadNoLaunch, Message: "The restart is recorded: the owner's next apply starts the new run."}, nil
	}
	ctx := r.Context()
	si, err := s.serviceRecord(ctx, name)
	inactive := client.WorkloadLaunch{State: client.WorkloadRefused, Reason: reasonServiceIdentityInactive,
		Message: "The service identity is suspended or retired, or its sponsor's session is not live, so nothing launches as it."}
	switch {
	case errors.Is(err, store.ErrNotFound):
		return inactive, nil
	case err != nil:
		return client.WorkloadLaunch{}, err
	}
	// The launch speaks for the sponsor of a service token's request, else for si's sponsor.
	sponsor := si.Sponsor
	if tokenName, tokenSponsor, ok := serviceIdentityFromContext(ctx); ok && tokenName == si.Name {
		sponsor = tokenSponsor
	}
	var b store.WorkloadBinding
	var found bool
	if k8s {
		bindings, err := ws.ListWorkloadBindings(ctx, store.Page{})
		if err != nil {
			return client.WorkloadLaunch{}, err
		}
		if b, found = workloadBindingOf(bindings, wl); found {
			sponsor = b.Sponsor
		}
	}
	sr, cancel, err := serviceLaunchRequest(si, sponsor)
	if err != nil {
		return client.WorkloadLaunch{}, err
	}
	defer cancel()
	// The run is the service's; the workload rows and the replaced run's run.kill name who asked.
	actorType, actor := actorFromRequest(r)
	sr = sr.WithContext(withServiceRequester(withActor(sr.Context(), actorType, actor), by))
	if k8s {
		return s.launchUnderBinding(sr, ws, b, found, si, wl)
	}
	// The service's standing as of the spec's last write, the authority that recorded it, as a binding's
	// launch is judged as of the binding's making: usable, not re-sponsored since, the sponsor still a sponsor, and
	// the sponsor's access not revoked since (a sign-out that keeps tokens does not count). The sponsor is the
	// launch's own, falling back to si's sponsor when they were removed (serviceLaunchRequest).
	if live, err := s.serviceAuthorityLive(sr.Context(), si, sponsor, wl.UpdatedAt); err != nil || !live {
		return inactive, err
	}
	return s.launchWorkload(sr, ws, wl)
}

// workloadActorOf is who a launch's workload rows and the run.kill of the run it replaces name: the actor
// restartLaunch attached for the person who asked a service's launch (withActor), else the caller of r.
func workloadActorOf(r *http.Request) (types.ActorType, string) {
	if a, ok := r.Context().Value(auditActorCtxKey{}).(auditActor); ok {
		return a.actorType, a.name
	}
	return actorFromRequest(r)
}

// serviceAuthority is the authority a launch acting as service identity si under sponsor binds: the
// identity a token of si carries (serviceTokenAuth), at member reach with no groups and si's user type. It is
// the identity's own authority, not one token's, so its standing is judged in identity mode (queueOwnerLive).
func serviceAuthority(si types.ServiceIdentity, sponsor string) queueAuthority {
	return queueAuthority{Sub: types.ServicePrincipalPrefix + si.Name, Role: oidc.RoleUser, UserType: si.UserType, Groups: []string{},
		Service: si.Name, Sponsor: sponsor, identityMode: true}
}

// serviceLaunchRequest is the request a launch acting as si under sponsor is made on: si's authority bound
// (bindAuthority) on a fresh context that carries nothing of whoever asked, so the create path resolves the
// ceiling, the capability rows and the pool for the service alone. The context also carries si's sponsor_since as admitted (withServiceAdmitted), so the run insert locks si's row FOR SHARE and a suspension that lands after the launch's liveness check either ends the run or refuses it. cancel releases it.
// The launch speaks for sponsor while they hold a current sponsorship of si, else for si's sponsor (a binding's
// sponsor who was removed), and the run insert re-checks that sponsorship. It never refuses on this: a teardown
// must still end a deleted resource's run.
func serviceLaunchRequest(si types.ServiceIdentity, sponsor string) (*http.Request, context.CancelFunc, error) {
	ctx, cancel := context.WithTimeout(context.Background(), queueStartPrepTimeout)
	since, ok := si.SponsorshipOf(sponsor)
	if !ok {
		sponsor = si.Sponsor
		since, _ = si.SponsorshipOf(sponsor)
	}
	ctx = withServiceAdmitted(bindAuthority(ctx, serviceAuthority(si, sponsor), contextChoice{}), types.ServiceIdentity{Name: si.Name, SponsorSince: si.SponsorSince}, sponsor, since)
	r, err := http.NewRequestWithContext(ctx, http.MethodPost, "/api/v1/runs", http.NoBody)
	if err != nil {
		cancel()
		return nil, nil, err
	}
	return r, cancel, nil
}
