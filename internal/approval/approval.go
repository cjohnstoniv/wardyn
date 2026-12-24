// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Package approval implements the ApprovalRequest FSM service.
//
// States: PENDING -> APPROVED | DENIED | EXPIRED | CANCELLED
//
// Transitions are single-direction and fail-closed: deciding an
// already-decided approval returns ErrAlreadyDecided. Every state change
// emits an audit event, actor_type=human for decisions or system for
// expirations/CancelForRun.
package approval

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// policyChangedReason is the reason of a row the store closed because the policy it was raised under is no longer in force.
const policyChangedReason = "policy_changed"

// ErrAlreadyDecided re-exports the store's sentinel (defined in internal/types)
// so errors.Is matches whichever layer raised it.
var ErrAlreadyDecided = types.ErrApprovalAlreadyDecided

// Store is the narrow persistence interface the approval FSM needs.
type Store interface {
	// CreateApproval persists a new approval. A zero RequestedAt means the store stamps it with its own
	// clock (the database's, for the PG store); RequestApproval always passes zero.
	CreateApproval(ctx context.Context, a types.ApprovalRequest) (types.ApprovalRequest, error)
	GetApproval(ctx context.Context, id uuid.UUID) (types.ApprovalRequest, error)
	// ListExpiredPendingApprovals returns up to limit PENDING approvals whose id sorts after afterID
	// (keyset order) and that the sweep would expire: requested at or before cutoff, or past their
	// own expires_at at now. The expiry sweep pages it so it never reads the fleet's pending set.
	ListExpiredPendingApprovals(ctx context.Context, now, cutoff time.Time, afterID uuid.UUID, limit int) ([]types.ApprovalRequest, error)
	// ListPendingApprovalsForRuns returns the PENDING approvals of the given
	// runs only, so a per-run dedup or cancel never reads the fleet.
	ListPendingApprovalsForRuns(ctx context.Context, runIDs []uuid.UUID) ([]types.ApprovalRequest, error)
	// DecideApproval transitions PENDING to decision.State; returns
	// ErrAlreadyDecided if not PENDING.
	DecideApproval(ctx context.Context, id uuid.UUID, decision types.ApprovalDecision) (types.ApprovalRequest, error)
	Record(ctx context.Context, ev types.AuditEvent) error
}

// PolicyStamper is the optional store method behind the raise gate: the policy the raiser in ctx enforces, or
// types.ErrApprovalPolicyUnknown when the request names none. A store without it (a test fake) gives the zero stamp,
// so it dedups as it did before the stamp.
type PolicyStamper interface {
	ApprovalPolicyStamp(ctx context.Context, runID uuid.UUID, kind types.ApprovalKind) (types.ApprovalPolicyStamp, error)
}

// policyStampOf is the stamp the raiser in ctx would be given now, read without locks. The zero stamp is the answer
// of a store that cannot name one.
func policyStampOf(ctx context.Context, st Store, runID uuid.UUID, kind types.ApprovalKind) (types.ApprovalPolicyStamp, error) {
	ps, can := st.(PolicyStamper)
	if !can {
		return types.ApprovalPolicyStamp{}, nil
	}
	stamp, err := ps.ApprovalPolicyStamp(ctx, runID, kind)
	if err != nil {
		return types.ApprovalPolicyStamp{}, fmt.Errorf("approval: policy stamp: %w", err)
	}
	return stamp, nil
}

// RequestApproval creates a new PENDING approval, or returns the existing PENDING approval when one already
// exists for the same run, kind, scope hash and policy stamp (deduplication guard).
func RequestApproval(ctx context.Context, st Store, req types.ApprovalRequest) (types.ApprovalRequest, error) {
	// The insert carries the canonical spelling, so the pending index, which hashes the stored bytes,
	// refuses a value-equal raise that races past the dedup read below.
	req.RequestedScope = canonicalScope(req.RequestedScope)
	// The store names the policy the raiser enforces (store_approval_policy.go); a caller's is never kept.
	req.PolicyGeneration, req.PolicyDigest, req.PolicyMCPServer, req.PolicyChanged = 0, "", "", false
	stamp, err := policyStampOf(ctx, st, req.RunID, req.Kind)
	if err != nil {
		return types.ApprovalRequest{}, err // ErrApprovalPolicyUnknown: this raiser joins nothing and inserts nothing
	}
	// Dedup: join any existing PENDING approval for the same run+kind+scope+stamp.
	hash := scopeHash(req.RunID, req.Kind, req.RequestedScope)
	if ap, joined, err := joinPending(ctx, st, req, hash, stamp); err != nil || joined {
		return ap, err
	}

	// Normalise fields before persisting.
	if req.ID == uuid.Nil {
		req.ID = uuid.New()
	}
	req.State = types.ApprovalPending
	// Zero, so the store stamps requested_at from the database clock (the rejoin stamp is the
	// database's too), and so a caller-supplied value never survives.
	req.RequestedAt = time.Time{}
	req.DecidedAt = nil
	req.DecidedBy = ""
	req.MintedJTI = ""
	req.Reason = ""
	// SECURITY: a fresh approval has no decision, so it has no scope either —
	// this zeroing, not the caller's decoding, is what guarantees a compromised
	// sidecar cannot pre-seed the scope.
	req.DecisionScope = ""
	req.DecisionExpiresAt = nil

	created, err := st.CreateApproval(ctx, req)
	if err != nil {
		// The list-then-create dedup has a race window: a concurrent raise can
		// slip in between list and insert. The partial unique index (migrations
		// 0022/0002) rejects the loser as ErrDuplicatePendingApproval; tolerate
		// it as a dedup signal and re-read the winner's row.
		if errors.Is(err, types.ErrDuplicatePendingApproval) {
			if ap, joined, jerr := joinPending(ctx, st, req, hash, stamp); jerr != nil || joined {
				return ap, jerr
			}
		}
		return types.ApprovalRequest{}, fmt.Errorf("approval: create: %w", err)
	}
	return created, nil
}

// joinPending joins the PENDING row this raise matches: same run, kind, scope and stamp (P4). joined is false when
// there is none, or the store would not rejoin it; the caller then inserts, which the store gates again.
func joinPending(ctx context.Context, st Store, req types.ApprovalRequest, hash string, stamp types.ApprovalPolicyStamp) (types.ApprovalRequest, bool, error) {
	existing, found, err := findPendingDup(ctx, st, req, hash, stamp)
	if err != nil || !found {
		return types.ApprovalRequest{}, false, err
	}
	if _, can := st.(RejoinStamper); !can {
		return existing, true, nil // a store with no rejoin stamp: today's answer
	}
	rejoined, ok, err := Rejoin(ctx, st, existing.ID, existing.RunID, existing.Kind)
	switch {
	case errors.Is(err, types.ErrApprovalPolicyChanged):
		return types.ApprovalRequest{}, false, nil // Rejoin closed it and wrote its cancel row; insert under the new stamp
	case err != nil:
		return types.ApprovalRequest{}, false, err // ErrApprovalPolicyUnknown above all
	}
	return rejoined, ok, nil
}

// RejoinStamper is the optional store method behind Rejoin. A store without it
// leaves every bounded hold measured from requested_at.
type RejoinStamper interface {
	StampApprovalRejoin(ctx context.Context, id, runID uuid.UUID, kind types.ApprovalKind) (types.ApprovalRequest, bool, error)
}

// Rejoin records that a held request re-entered the hold on approval id, which
// must be a PENDING row of runID and kind, so Hold measures the bounded hold
// from the store's clock. ok is false when there is no such row, or the store cannot stamp one.
//
// The store's gate runs first: its error is returned with the row the store gave (types.ErrApprovalPolicyUnknown
// when the raiser's policy cannot be named). A row the store closed because its policy changed comes back with a
// *types.ApprovalPolicyChangedError, and Rejoin writes that close's approval.cancel row before it returns.
func Rejoin(ctx context.Context, st Store, id, runID uuid.UUID, kind types.ApprovalKind) (types.ApprovalRequest, bool, error) {
	rs, can := st.(RejoinStamper)
	if !can {
		return types.ApprovalRequest{}, false, nil
	}
	ap, ok, err := rs.StampApprovalRejoin(ctx, id, runID, kind)
	if err != nil {
		var changed *types.ApprovalPolicyChangedError
		if errors.As(err, &changed) {
			recordPolicyCancel(ctx, st, ap)
		}
		return ap, false, fmt.Errorf("approval: stamp rejoin: %w", err)
	}
	return ap, ok, nil
}

// PolicyReconciler is the optional store method behind ReconcilePolicyStale. A store without it never closes a row
// for a changed policy on a poll.
type PolicyReconciler interface {
	ReconcilePolicyStale(ctx context.Context, id, runID uuid.UUID, kind types.ApprovalKind) (types.ApprovalRequest, bool, error)
}

// ReconcilePolicyStale is the poll's close: it asks the store to close ap, a PENDING row whose policy is no longer in
// force, under the raiser's gate and the subject's lock, and writes the approval.cancel row when it closed one. The
// row returned replaces ap: the CANCELLED row, or the row as the store read it when an abandon made it current
// again. The gate's error (types.ErrApprovalPolicyUnknown) is returned. A store without PolicyReconciler gives ap back.
func ReconcilePolicyStale(ctx context.Context, st Store, ap types.ApprovalRequest) (types.ApprovalRequest, error) {
	pr, can := st.(PolicyReconciler)
	if !can {
		return ap, nil
	}
	row, closed, err := pr.ReconcilePolicyStale(ctx, ap.ID, ap.RunID, ap.Kind)
	if err != nil {
		return types.ApprovalRequest{}, fmt.Errorf("approval: reconcile policy: %w", err)
	}
	if closed {
		recordPolicyCancel(ctx, st, row)
	}
	return row, nil
}

// RunPolicyCloser is the optional store method behind ClosePolicyStaleForRun. A store without it closes nothing when a
// run's policy generation takes effect.
type RunPolicyCloser interface {
	ClosePolicyStaleForRun(ctx context.Context, runID uuid.UUID, gen int) ([]types.ApprovalRequest, error)
}

// policyCancelRecordBudget bounds the background write of a run close's approval.cancel rows (ClosePolicyStaleForRun).
const policyCancelRecordBudget = 30 * time.Second

// ClosePolicyStaleForRun is the close when a run's policy generation gen takes effect: the store closes every PENDING
// row of runID that the run's current proxy would close at its next poll, on ctx, and each closed row gets its one
// approval.cancel row, as a refused decision's close does. It returns how many it closed.
//
// The rows are written in the background, never on ctx: the caller may hold a run lock under an edit's deadline, and
// each row's sink work can take seconds. They go as one audit batch (audit.RecordBatch) under its own batch outcome,
// so the sinks' emits wait until the store or the spool has answered for every row, and a slow sink cannot spend
// the budget the spool's fallback needs. policyCancelRecordBudget bounds that store-or-spool write only, detached from
// ctx's end; the sinks then run detached, and a process that exits first loses what was not yet written, so the
// return promises no row is durable. recorded closes when the write and the sinks are done.
func ClosePolicyStaleForRun(ctx context.Context, st Store, runID uuid.UUID, gen int) (n int, recorded <-chan struct{}, err error) {
	done := make(chan struct{})
	pc, can := st.(RunPolicyCloser)
	if !can {
		close(done)
		return 0, done, nil
	}
	closed, err := pc.ClosePolicyStaleForRun(ctx, runID, gen)
	if err != nil || len(closed) == 0 {
		close(done)
		if err != nil {
			return 0, done, fmt.Errorf("approval: close a run's approvals raised under an earlier policy: %w", err)
		}
		return 0, done, nil
	}
	evs := make([]types.AuditEvent, len(closed))
	for i, row := range closed {
		evs[i] = PolicyCancelEvent(row)
	}
	octx, out := audit.WithBatchOutcome(context.WithoutCancel(ctx))
	rctx, cancel := context.WithTimeout(octx, policyCancelRecordBudget)
	go func() {
		defer close(done)
		err := audit.RecordBatch(rctx, st, evs)
		cancel()
		if err != nil {
			for _, ev := range evs {
				audit.LogWriteFailure(octx, ev, err)
			}
		}
		out.Release(octx, true) // the held sink emits, after the store or spool answered; this is the only attempt
	}()
	return len(closed), done, nil
}

// StaleCloser is the optional store method behind CloseStale.
type StaleCloser interface {
	CloseApprovalPolicyStale(ctx context.Context, id uuid.UUID) (types.ApprovalRequest, error)
}

// CloseStale is a person's Close on approval id, raised under a policy that is no longer in force: the store
// closes it as a refused decision would, never deciding it, and the close gets its one approval.cancel row. The row's
// actor is the closer (byType and by), written as any person's row is, so a full seal and an erasure cover it, and
// its comment is the reason they typed, absent when they typed none; it
// stays a cancel with reason policy_changed, not a decision. An approval
// current again answers types.ErrApprovalPolicyCurrent and stays PENDING; one already decided answers
// ErrAlreadyDecided. A store without the method answers types.ErrApprovalPolicyCurrent, closing nothing.
func CloseStale(ctx context.Context, st Store, id uuid.UUID, byType types.ActorType, by, comment string) (types.ApprovalRequest, error) {
	sc, can := st.(StaleCloser)
	if !can {
		return types.ApprovalRequest{}, types.ErrApprovalPolicyCurrent
	}
	closed, err := sc.CloseApprovalPolicyStale(ctx, id)
	if err != nil {
		return types.ApprovalRequest{}, fmt.Errorf("approval: close a stale approval: %w", err)
	}
	ev := PolicyCancelEvent(closed)
	ev.ActorType, ev.Actor = byType, by
	if comment != "" {
		var data map[string]any
		_ = json.Unmarshal(ev.Data, &data) // PolicyCancelEvent's own object
		data["comment"] = comment
		ev.Data, _ = json.Marshal(data)
	}
	if err := st.Record(ctx, ev); err != nil {
		audit.LogWriteFailure(ctx, ev, err)
	}
	return closed, nil
}

// recordPolicyCancel writes the one approval.cancel row of a row the store closed as policy_changed, in
// CancelForRun's shape. Log-loud on a failed write, like the other FSM rows.
func recordPolicyCancel(ctx context.Context, st Store, closed types.ApprovalRequest) {
	ev := PolicyCancelEvent(closed)
	if err := st.Record(ctx, ev); err != nil {
		audit.LogWriteFailure(ctx, ev, err)
	}
}

// PolicyCancelEvent is the approval.cancel row of one approval closed as policy_changed, in CancelForRun's data shape;
// the target is the approval's id, not the run's. A caller that ends a row itself writes it with the end.
func PolicyCancelEvent(closed types.ApprovalRequest) types.AuditEvent {
	data, _ := json.Marshal(map[string]any{
		"approval_id": closed.ID,
		"run_id":      closed.RunID,
		"reason":      policyChangedReason,
		"count":       1,
		"by_kind":     map[string]int{TallyKey(closed): 1},
	})
	return types.AuditEvent{
		ID:        uuid.New(),
		Time:      time.Now().UTC(),
		RunID:     &closed.RunID,
		ActorType: types.ActorSystem,
		Actor:     "wardyn/approval-cancel",
		Action:    "approval.cancel",
		Target:    closed.ID.String(),
		Outcome:   "success",
		Data:      json.RawMessage(data),
	}
}

// findPendingDup returns the existing PENDING approval matching req's run+kind+scope hash and the raiser's stamp,
// if any: a row whose policy has changed, or that another stamp raised, is not a match (P4). Shared by the
// pre-insert dedup scan and the post-unique-violation re-read.
func findPendingDup(ctx context.Context, st Store, req types.ApprovalRequest, hash string, stamp types.ApprovalPolicyStamp) (types.ApprovalRequest, bool, error) {
	pending, err := st.ListPendingApprovalsForRuns(ctx, []uuid.UUID{req.RunID})
	if err != nil {
		return types.ApprovalRequest{}, false, fmt.Errorf("approval: list pending for dedup: %w", err)
	}
	for _, existing := range pending {
		if existing.RunID == req.RunID && existing.Kind == req.Kind && !existing.PolicyChanged &&
			existing.PolicyGeneration == stamp.Generation && existing.PolicyDigest == stamp.Digest &&
			existing.PolicyMCPServer == stamp.MCPServer &&
			scopeHash(existing.RunID, existing.Kind, existing.RequestedScope) == hash {
			return existing, true, nil
		}
	}
	return types.ApprovalRequest{}, false, nil
}

// Decide transitions an approval to decision.State (APPROVED or DENIED;
// ExpireStale bypasses Decide for EXPIRED, since a sweep is not a decision).
// decidedByType is human (OIDC session or LocalMode operator) or system (bare
// admin-token caller); the audit event records that exact type so an
// admin-token decision is never mislabelled as a human approval (attribution
// honesty invariant).
func Decide(ctx context.Context, st Store, id uuid.UUID, decidedByType types.ActorType, decision types.ApprovalDecision) (types.ApprovalRequest, error) {
	result, err := st.DecideApproval(ctx, id, decision)
	if err != nil {
		// Return the bare sentinel so callers only need to import this package.
		if errors.Is(err, ErrAlreadyDecided) {
			return types.ApprovalRequest{}, ErrAlreadyDecided
		}
		// The store refused the decision for a changed policy and closed the row: the failure row and the
		// cancel row, then the refusal itself.
		var changed *types.ApprovalPolicyChangedError
		if errors.As(err, &changed) {
			recordPolicyDecideFailure(ctx, st, id, decidedByType, decision, result, changed)
		}
		return types.ApprovalRequest{}, fmt.Errorf("approval: decide: %w", err)
	}

	data := map[string]any{
		"approval_id": id,
		"decision":    string(decision.State),
		"reason":      decision.Reason,
	}
	// Surface the requested-scope host at the top level so a SIEM consumer
	// never has to parse nested JSON; best-effort, omitted when the kind's
	// scope carries no "host".
	if host := requestedScopeHost(result.RequestedScope); host != "" {
		data["host"] = host
	}
	// SECURITY: decision_scope is the decision's blast radius, emitted raw
	// (never Normalize()d) and unconditionally, so a permanent grant is
	// readable from the audit stream alone — "" means no scope recorded, never
	// inferred as `run`.
	data["decision_scope"] = string(decision.Scope)
	// An MCP call row names its tool, server and call hash beside the decision, so the chain from
	// the request to the forwarded call joins on the audit row alone.
	if TallyKey(result) == TallyToolCallMCP {
		var call struct {
			Tool       string `json:"tool"`
			MCPServer  string `json:"mcp_server"`
			CallSHA256 string `json:"call_sha256"`
		}
		if json.Unmarshal(result.RequestedScope, &call) == nil {
			data["tool"], data["mcp_server"], data["call_sha256"] = call.Tool, call.MCPServer, call.CallSHA256
		}
	}
	// A kubectl write names its cluster, namespace, method, path and call hash the same way.
	if TallyKey(result) == TallyToolCallKube {
		var call types.KubeCallScope
		if json.Unmarshal(result.RequestedScope, &call) == nil {
			data["cluster"], data["namespace"], data["method"], data["path"] = call.Cluster, call.Namespace, call.Method, call.Path
			data["call_sha256"] = call.CallSHA256
		}
	}
	// A host rule hold names its host, method, path and call hash.
	if TallyKey(result) == TallyToolCallHost {
		var call types.HostCallScope
		if json.Unmarshal(result.RequestedScope, &call) == nil {
			data["host"], data["method"], data["path"], data["call_sha256"] = call.Host, call.Method, call.Path, call.CallSHA256
			if e := call.Exact; e != nil { // an approve_each hold names the one request a person decided
				data["scheme"], data["port"], data["instance"] = e.Scheme, e.Port, e.Instance
				data["query_sha256"], data["query_bytes"] = e.QuerySHA256, e.QueryBytes
				data["media_type"], data["content_type_sha256"], data["content_type_bytes"] = e.MediaType, e.ContentTypeSHA256, e.ContentTypeBytes
				data["content_encoding"], data["body_sha256"], data["body_bytes"] = e.ContentEncoding, e.BodySHA256, e.BodyBytes
			}
		}
	}
	addRaisedPolicy(data, result)
	if decision.ExpiresAt != nil {
		data["decision_expires_at"] = decision.ExpiresAt.UTC()
	}
	// The approval rule that decided, with the version and digest it matched (actor system, policy:<rule_id>).
	if decision.Policy != nil {
		data["policy"] = decision.Policy
	}
	// How the decider decided under a unit's deciders rule, and the rule. Absent with no rule.
	if decision.Basis != "" {
		data["basis"] = decision.Basis
	}
	if decision.Rule != nil {
		data["rule"] = decision.Rule
	}
	if decision.DecidersUnreadable { // a security caller decided while the deciders could not be read
		data["deciders_unreadable"] = true
	}
	auditData, _ := json.Marshal(data)
	ev := types.AuditEvent{
		ID:        uuid.New(),
		Time:      time.Now().UTC(),
		RunID:     &result.RunID,
		ActorType: decidedByType,
		Actor:     decision.DecidedBy,
		Action:    "approval.decide",
		Target:    id.String(),
		Outcome:   "success",
		Data:      json.RawMessage(auditData),
	}
	// Audit log is the system of record: log-loud on a failed write instead of
	// swallowing it. Doesn't shadow the return value — the decision itself
	// already succeeded and is durable.
	if err := st.Record(ctx, ev); err != nil {
		audit.LogWriteFailure(ctx, ev, err)
	}

	return result, nil
}

// policyStamped reports whether ap carries a policy stamp: a generation of 1 or more, or a digest. An exempt kind
// and a row raised before the stamp carry none.
func policyStamped(ap types.ApprovalRequest) bool {
	return ap.PolicyGeneration >= 1 || ap.PolicyDigest != ""
}

// addRaisedPolicy adds the policy a decision's row was raised under. The store's fence checked, under the subject's
// lock, that it was in force when the decision committed, so these keys name the policy the decision was made under.
func addRaisedPolicy(data map[string]any, ap types.ApprovalRequest) {
	if !policyStamped(ap) {
		return
	}
	data["raised_policy_generation"], data["raised_policy_digest"] = ap.PolicyGeneration, ap.PolicyDigest
	if ap.PolicyMCPServer != "" {
		data["raised_policy_mcp_server"] = ap.PolicyMCPServer
	}
}

// recordPolicyDecideFailure writes the approval.decide failure row of a decision the fence refused, then the
// approval.cancel row of the close that came with it. closed is the CANCELLED row the store returned.
func recordPolicyDecideFailure(ctx context.Context, st Store, id uuid.UUID, decidedByType types.ActorType,
	decision types.ApprovalDecision, closed types.ApprovalRequest, changed *types.ApprovalPolicyChangedError) {
	if closed.ID == uuid.Nil {
		closed.ID = id
	}
	data := map[string]any{
		"approval_id":               id,
		"decision":                  string(decision.State),
		"error":                     "approval_policy_changed",
		"raised_policy_generation":  changed.RaisedGeneration,
		"raised_policy_digest":      changed.RaisedDigest,
		"current_policy_generation": changed.CurrentGeneration,
		"current_policy_digest":     changed.CurrentDigest,
	}
	// A stamped MCP row recorded its server; a legacy labelled hold never did, so no raised key is invented for
	// it. The current digest is the sandbox's own, so the current server is named whenever the error names one.
	if closed.PolicyMCPServer != "" {
		data["raised_policy_mcp_server"] = closed.PolicyMCPServer
	}
	if changed.MCPServer != "" {
		data["current_policy_mcp_server"] = changed.MCPServer
	}
	auditData, _ := json.Marshal(data)
	ev := types.AuditEvent{
		ID:        uuid.New(),
		Time:      time.Now().UTC(),
		RunID:     &closed.RunID,
		ActorType: decidedByType,
		Actor:     decision.DecidedBy,
		Action:    "approval.decide",
		Target:    id.String(),
		Outcome:   "failure",
		Data:      json.RawMessage(auditData),
	}
	if err := st.Record(ctx, ev); err != nil {
		audit.LogWriteFailure(ctx, ev, err)
	}
	recordPolicyCancel(ctx, st, closed)
}

// requestedScopeHost best-effort-extracts "host" from RequestedScope JSON;
// present on egress_domain and some api_key credential scopes, absent
// (returns "") on a tool_call scope or malformed/empty JSON.
func requestedScopeHost(scope json.RawMessage) string {
	var s struct {
		Host string `json:"host"`
	}
	if err := json.Unmarshal(scope, &s); err != nil {
		return ""
	}
	return s.Host
}

// ExpireStale transitions to EXPIRED every PENDING approval requested before
// the cutoff, or whose own ExpiresAt has passed, emitting one audit event per
// expiration. Returns the count expired. The cutoff is the deployment's
// ceiling and binds every row regardless of its run's wait.
//
// Kept without a production caller: the sweeper takes ExpireStaleByKind, and this is the count-only form the sweep's
// tests (expire_sweep_test.go, approval_test.go) pin its contract through.
func ExpireStale(ctx context.Context, st Store, olderThan time.Duration) (int, error) {
	n, _, err := ExpireStaleByKind(ctx, st, olderThan)
	return n, err
}

// ExpireStaleByKind is ExpireStale plus a tally of what it moved, keyed by
// TallyKey rather than the bare Kind: a credential_reauth row is either an
// Azure DevOps sign-in/consent or an AWS SSO re-auth, and keying on the bare
// Kind would fold both into one bucket, silently miscounting a metric whose
// HELP promises the AWS SSO population alone.
//
// Tallied HERE, where the state actually changes, not at a later resolve that
// happens to meet a terminal row — that would count retries, not outcomes.
// Kept as a separate function so every existing caller's signature is unchanged.
//
// A sweep that read every page and could not expire some of the rows returns *ExpireRowsError; any other
// error is a sweep that did not finish.
func ExpireStaleByKind(ctx context.Context, st Store, olderThan time.Duration) (int, map[string]int, error) {
	now, err := sweepNow(ctx, st)
	if err != nil {
		return 0, map[string]int{}, err
	}
	cutoff := now.Add(-olderThan)

	expired := 0
	byKind := map[string]int{}
	// Collected, not returned on the first failure: the keyset order is the same every tick, so
	// returning early would strand every row sorted after the first failure. Expire what can be,
	// report the rest — same shape FSStore.Sweep uses.
	var failures []error
	var after uuid.UUID
	for {
		batch, err := st.ListExpiredPendingApprovals(ctx, now, cutoff, after, expireBatch)
		if err != nil {
			return expired, byKind, errors.Join(append(failures, fmt.Errorf("approval: list for expiry: %w", err))...)
		}
		for _, ap := range batch {
			if expireOne(ctx, st, ap, cutoff, &failures) {
				expired++
				byKind[TallyKey(ap)]++
			}
		}
		if len(batch) < expireBatch {
			if len(failures) > 0 {
				expireRowFailures.Add(uint64(len(failures)))
				return expired, byKind, &ExpireRowsError{failures}
			}
			return expired, byKind, nil
		}
		after = batch[len(batch)-1].ID
	}
}

// ExpireRowsError is a finished sweep's rows that could not be expired; every other stale row was.
type ExpireRowsError struct{ failures []error }

func (e *ExpireRowsError) Error() string   { return errors.Join(e.failures...).Error() }
func (e *ExpireRowsError) Unwrap() []error { return e.failures }

// expireRowFailures counts the rows of every *ExpireRowsError.
var expireRowFailures atomic.Uint64

// ExpireRowFailures is how many times a finished expiry sweep left a stale approval it could not expire since the
// process started (the /metrics series wardyn_approval_expiry_row_failures_total).
func ExpireRowFailures() uint64 { return expireRowFailures.Load() }

// databaseClock is the optional read of the database's clock a store offers (store.PG's DatabaseNow).
type databaseClock interface {
	DatabaseNow(ctx context.Context) (time.Time, error)
}

// sweepNow is the expiry sweep's now: the database's clock where the store reads it, since the database stamps
// requested_at and the run times expires_at is computed from, so the cutoff and the rows are read on one clock. A store
// without the read, or one that answers zero (the tests' fakes), has this process's clock stand in. A failed read is
// returned: the sweep expires nothing this tick, and the next tick reads the clock again.
func sweepNow(ctx context.Context, st Store) (time.Time, error) {
	c, ok := st.(databaseClock)
	if !ok {
		return time.Now().UTC(), nil
	}
	at, err := c.DatabaseNow(ctx)
	if err != nil {
		return time.Time{}, fmt.Errorf("approval: read the database clock for expiry: %w", err)
	}
	if at.IsZero() {
		return time.Now().UTC(), nil
	}
	return at.UTC(), nil
}

// expireBatch is how many pending rows one sweep page reads.
const expireBatch = 256

// expireOne moves one stale approval to EXPIRED and records the audit row, reporting whether it did.
// A failure is appended to failures; a lost race with a concurrent decide is not one.
func expireOne(ctx context.Context, st Store, ap types.ApprovalRequest, cutoff time.Time, failures *[]error) bool {
	// Scope left at zero value (not ScopeRun): an expiry is a sweep nobody
	// decided, not a decision.
	if _, err := st.DecideApproval(ctx, ap.ID, types.ApprovalDecision{
		State: types.ApprovalExpired, DecidedBy: "system", Reason: "stale",
	}); err != nil {
		// A race with a concurrent Decide is not a failure to report.
		if !errors.Is(err, ErrAlreadyDecided) {
			*failures = append(*failures, fmt.Errorf("approval: expire %s: %w", ap.ID, err))
		}
		return false
	}
	auditData, _ := json.Marshal(map[string]any{
		"approval_id": ap.ID,
		"cutoff":      cutoff,
		"expires_at":  ap.ExpiresAt,
	})
	ev := types.AuditEvent{
		ID:        uuid.New(),
		Time:      time.Now().UTC(),
		RunID:     &ap.RunID,
		ActorType: types.ActorSystem,
		Actor:     "wardyn/approval-sweeper",
		Action:    "approval.expire",
		Target:    ap.ID.String(),
		Outcome:   "success",
		Data:      json.RawMessage(auditData),
	}
	// Log-loud instead of swallowing — a dropped approval.expire audit must
	// be visible.
	if err := st.Record(ctx, ev); err != nil {
		audit.LogWriteFailure(ctx, ev, err)
	}
	return true
}

// ExpireOne transitions a single PENDING approval straight to EXPIRED,
// regardless of age — the same terminal state ExpireStaleByKind's sweep would
// eventually give it, but raised eagerly by the client giving up on it
// (wardyn-toolgate at its own -deadline). Without this, a row the gate already
// treats as denied stays PENDING and approvable for up to one sweep interval
// (#811).
//
// A row already decided (human, concurrent sweep or another end) is left
// untouched and writes no audit row: ErrAlreadyDecided, as Decide answers, so a
// caller counts only the end that moved the row. Callers that only need the
// row ended treat it as done.
//
// Attributed to the run's agent, not the system: the sandbox can call this at
// any time, so nothing ties it to a deadline. An actor that is not a SPIFFE ID
// is the server ending a row that can no longer be answered (an AWS sign-in
// request whose provider now signs in elsewhere or is gone), recorded as the
// system.
func ExpireOne(ctx context.Context, st Store, id uuid.UUID, actor, reason string) error {
	result, err := st.DecideApproval(ctx, id, types.ApprovalDecision{
		State: types.ApprovalExpired, DecidedBy: "system", Reason: reason,
	})
	if err != nil {
		if errors.Is(err, ErrAlreadyDecided) {
			return ErrAlreadyDecided
		}
		return fmt.Errorf("approval: expire %s: %w", id, err)
	}
	auditData, _ := json.Marshal(map[string]any{"approval_id": id, "reason": reason})
	actorType := types.ActorAgent
	if !strings.HasPrefix(actor, "spiffe://") {
		actorType = types.ActorSystem
	}
	ev := types.AuditEvent{
		ID:        uuid.New(),
		Time:      time.Now().UTC(),
		RunID:     &result.RunID,
		ActorType: actorType,
		Actor:     actor,
		Action:    "approval.expire",
		Target:    id.String(),
		Outcome:   "success",
		Data:      json.RawMessage(auditData),
	}
	if err := st.Record(ctx, ev); err != nil {
		audit.LogWriteFailure(ctx, ev, err)
	}
	return nil
}

// Tally keys for the rows one kind carries with two meanings (#151). Every
// other row is tallied under its bare kind. Documented on
// docs/AUDIT-ACTIONS.md's approval.cancel row.
const (
	// TallyToolCallADO is an Azure DevOps capability escalation.
	TallyToolCallADO = "tool_call:azure_devops"
	// TallyToolCallMCP is one MCP call a person approves with its exact arguments (an
	// approve_each rule): a tool_call known by call_sha256, with no grant.
	TallyToolCallMCP = "tool_call:mcp_call"
	// TallyToolCallKube is one kubectl write a person approves with its exact request (a
	// kubectl row's approve_each): a tool_call known by call_sha256 and cluster, with no grant.
	TallyToolCallKube = "tool_call:kube_call"
	// TallyToolCallHost is one host rule hold a person decides (a host rule with effect hold):
	// a tool_call known by call_sha256 and host, with no grant.
	TallyToolCallHost = "tool_call:host_call"
	// TallyReauthAWSSSO is a lapsed captured AWS SSO session's re-auth.
	TallyReauthAWSSSO = "credential_reauth:aws_sso"
	// TallyReauthADOSignIn is an Azure DevOps sign-in request.
	TallyReauthADOSignIn = "credential_reauth:azure_devops_signin"
	// TallyReauthADOConsent is an Azure DevOps consent request.
	TallyReauthADOConsent = "credential_reauth:azure_devops_consent"
)

// TallyKey is the key CancelForRun counts ap under, read off the stored row
// alone; restates internal/api's own lane-detection logic, and
// TestApprovalTallyKeyAgreesWithTheLanes pins that they agree.
func TallyKey(ap types.ApprovalRequest) string {
	var sc struct {
		Lane             string    `json:"lane"`
		Mechanism        string    `json:"mechanism"`
		CredentialSource string    `json:"credential_source"`
		GrantID          uuid.UUID `json:"grant_id"`
		CallSHA256       string    `json:"call_sha256"`
	}
	if json.Unmarshal(ap.RequestedScope, &sc) != nil {
		return string(ap.Kind)
	}
	switch ap.Kind {
	case types.ApprovalToolCall:
		if ap.GrantID != nil && *ap.GrantID != uuid.Nil && sc.Lane == "azure_devops" && sc.GrantID == *ap.GrantID {
			return TallyToolCallADO
		}
		if sc.CallSHA256 != "" && (ap.GrantID == nil || *ap.GrantID == uuid.Nil) {
			if types.IsKubeCallScope(ap.RequestedScope) {
				return TallyToolCallKube
			}
			if types.IsHostCallScope(ap.RequestedScope) {
				return TallyToolCallHost
			}
			return TallyToolCallMCP
		}
	case types.ApprovalCredentialReauth:
		switch {
		case sc.Lane == "azure_devops" && sc.Mechanism == "entra_signin":
			return TallyReauthADOSignIn
		case sc.Lane == "azure_devops" && sc.Mechanism == "entra_consent":
			return TallyReauthADOConsent
		case sc.Lane == "" && sc.CredentialSource != "":
			return TallyReauthAWSSSO
		}
	}
	return string(ap.Kind)
}

// CancelForRun transitions every still-PENDING approval for runID to
// CANCELLED, returning how many moved per TallyKey (counted where the CAS
// lands, so a row a human decided first is excluded). reason is the run's
// ending transition, recorded on each row and on the one audit event emitted.
//
// Mirrors ExpireStale's shape: list PENDING, move each row with the same CAS
// primitive (DecideApproval's WHERE state='PENDING' IS the FSM guard) so a
// concurrent human decision wins and ErrAlreadyDecided is treated as a race,
// not an error. DecidedBy is "system": nobody decided this, the run ended.
//
// ONE audit row for the whole batch (count + by_kind), not one per approval:
// these all belong to a single run transition an operator reads as one fact,
// keyed to the run so it lands in that run's evidence rail. Nothing pending
// means nothing emitted, keeping a re-kill idempotent in the audit log too.
//
// Emitted on the failure path too, with however many rows DID move plus the
// error, so a partial cancel never leaves CANCELLED rows with no trail.
func CancelForRun(ctx context.Context, st Store, runID uuid.UUID, reason string) (map[string]int, error) {
	pending, err := st.ListPendingApprovalsForRuns(ctx, []uuid.UUID{runID})
	if err != nil {
		return nil, fmt.Errorf("approval: list for cancel: %w", err)
	}
	cancelled := 0
	byKind := map[string]int{}
	// recordCancelled writes the one summary row for whatever actually moved;
	// a call that moved nothing writes nothing.
	recordCancelled := func(failure error) {
		if cancelled == 0 {
			return
		}
		data := map[string]any{
			"run_id":  runID,
			"reason":  reason,
			"count":   cancelled,
			"by_kind": byKind,
		}
		outcome := "success"
		if failure != nil {
			// A partial count, and saying so is the point: an operator must be
			// able to tell a bug from an interrupted cascade.
			outcome = "failure"
			data["error"] = failure.Error()
		}
		auditData, _ := json.Marshal(data)
		ev := types.AuditEvent{
			ID:        uuid.New(),
			Time:      time.Now().UTC(),
			RunID:     &runID,
			ActorType: types.ActorSystem,
			Actor:     "wardyn/approval-cancel",
			Action:    "approval.cancel",
			Target:    runID.String(),
			Outcome:   outcome,
			Data:      json.RawMessage(auditData),
		}
		// Log-loud, same rule as the expiry sweep.
		if rerr := st.Record(ctx, ev); rerr != nil {
			audit.LogWriteFailure(ctx, ev, rerr)
		}
	}
	for _, ap := range pending {
		if ap.RunID != runID {
			continue
		}
		// Scope left at zero value, as an expiry does: a cancellation is not a
		// decision and authorizes nothing.
		if _, derr := st.DecideApproval(ctx, ap.ID, types.ApprovalDecision{
			State: types.ApprovalCancelled, DecidedBy: "system", Reason: reason,
		}); derr != nil {
			if errors.Is(derr, ErrAlreadyDecided) {
				// A human decided it between the list and the CAS — stands.
				continue
			}
			cerr := fmt.Errorf("approval: cancel %s: %w", ap.ID, derr)
			recordCancelled(cerr)
			return byKind, cerr
		}
		cancelled++
		byKind[TallyKey(ap)]++
	}
	recordCancelled(nil)
	return byKind, nil
}

// scopeHash produces a stable content hash over (runID, kind, scope) for
// deduplication. The scope JSON is re-encoded to normalise key ordering, and
// its numbers to types.CanonicalNumber's spelling: a row stored before the insert
// was canonical still matches, and no number is rounded through float64.
func scopeHash(runID uuid.UUID, kind types.ApprovalKind, scope json.RawMessage) string {
	var raw any
	dec := json.NewDecoder(bytes.NewReader(scope))
	dec.UseNumber()
	if !json.Valid(scope) || dec.Decode(&raw) != nil {
		raw = string(scope) // not valid JSON: hash the raw bytes
	} else {
		raw = canonicalNumbers(raw)
	}
	norm, _ := json.Marshal(raw)

	h := sha256.New()
	h.Write([]byte(runID.String()))
	h.Write([]byte("|"))
	h.Write([]byte(kind))
	h.Write([]byte("|"))
	h.Write(norm)
	return hex.EncodeToString(h.Sum(nil))
}

// canonicalScope is scope with each number rewritten to types.CanonicalNumber's spelling and every other
// byte as written. The pending index (migration 0213) hashes jsonb_send bytes, which normalise keys,
// spacing and escapes but keep a number's scale, so 1.0 and 1 hash apart unless the insert carries
// one spelling. Scope that is not JSON is returned as it came.
func canonicalScope(scope json.RawMessage) json.RawMessage {
	if !json.Valid(scope) {
		return scope
	}
	out := make([]byte, 0, len(scope))
	for i := 0; i < len(scope); {
		switch c := scope[i]; {
		case c == '"': // copied whole: a string holds no number to rewrite
			j := i + 1
			for scope[j] != '"' {
				if scope[j] == '\\' {
					j++
				}
				j++
			}
			out = append(out, scope[i:j+1]...)
			i = j + 1
		case c == '-' || '0' <= c && c <= '9':
			j := i
			for j < len(scope) && strings.IndexByte("+-.eE0123456789", scope[j]) >= 0 {
				j++
			}
			out = append(out, types.CanonicalNumber(string(scope[i:j]))...)
			i = j
		default:
			out = append(out, c)
			i++
		}
	}
	return out
}

// canonicalNumbers is types.CanonicalNumber over every json.Number in a value decoded with UseNumber.
func canonicalNumbers(v any) any {
	switch t := v.(type) {
	case json.Number:
		return json.Number(types.CanonicalNumber(string(t)))
	case map[string]any:
		for k, e := range t {
			t[k] = canonicalNumbers(e)
		}
	case []any:
		for i, e := range t {
			t[i] = canonicalNumbers(e)
		}
	}
	return v
}
