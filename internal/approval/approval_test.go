// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package approval_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/approval"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// In-memory fake store

type fakeStore struct {
	mu      sync.Mutex
	records []types.ApprovalRequest
	audit   []types.AuditEvent
	// decideErrOn fails the Nth DecideApproval call (1-based) with decideErr,
	// which is how a test reaches a PARTLY applied cascade — some rows durably
	// moved, then the store refused.
	decideCalls int
	decideErrOn int
	decideErr   error
	// listAllCalls counts fleet-wide ListApprovals reads; rowsRead counts the
	// rows the run-scoped read handed back. A raise or cancel for one run must
	// leave listAllCalls at zero and read none of another run's rows.
	listAllCalls int
	rowsRead     int
	pageSizes    []int // rows each ListExpiredPendingApprovals page returned
}

func (f *fakeStore) CreateApproval(_ context.Context, a types.ApprovalRequest) (types.ApprovalRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if a.RequestedAt.IsZero() {
		a.RequestedAt = time.Now().UTC() // the database's default, as the PG store stamps it
	}
	f.records = append(f.records, a)
	return a, nil
}

func (f *fakeStore) GetApproval(_ context.Context, id uuid.UUID) (types.ApprovalRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, a := range f.records {
		if a.ID == id {
			return a, nil
		}
	}
	return types.ApprovalRequest{}, approval.ErrAlreadyDecided // sentinel not ideal, but unused in current tests
}

func (f *fakeStore) ListPendingApprovalsForRuns(_ context.Context, runIDs []uuid.UUID) ([]types.ApprovalRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []types.ApprovalRequest
	for _, a := range f.records {
		if a.State != types.ApprovalPending {
			continue
		}
		for _, id := range runIDs {
			if a.RunID == id {
				out = append(out, a)
				break
			}
		}
	}
	f.rowsRead += len(out)
	return out, nil
}

func (f *fakeStore) ListApprovals(_ context.Context, stateFilter types.ApprovalState) ([]types.ApprovalRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listAllCalls++
	var out []types.ApprovalRequest
	for _, a := range f.records {
		if stateFilter == "" || a.State == stateFilter {
			out = append(out, a)
		}
	}
	return out, nil
}

// ListExpiredPendingApprovals filters in memory the way the store's SQL does: keyset by id, PENDING
// only, requested at or before the cutoff or past its own expiry. pageSizes records each page read.
func (f *fakeStore) ListExpiredPendingApprovals(_ context.Context, now, cutoff time.Time, afterID uuid.UUID, limit int) ([]types.ApprovalRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []types.ApprovalRequest
	for _, a := range f.records {
		runBound := a.ExpiresAt != nil && !a.ExpiresAt.After(now)
		if a.State == types.ApprovalPending && bytes.Compare(a.ID[:], afterID[:]) > 0 && (!a.RequestedAt.After(cutoff) || runBound) {
			out = append(out, a)
		}
	}
	slices.SortFunc(out, func(x, y types.ApprovalRequest) int { return bytes.Compare(x.ID[:], y.ID[:]) })
	out = out[:min(len(out), limit)]
	f.pageSizes = append(f.pageSizes, len(out))
	return out, nil
}

func (f *fakeStore) DecideApproval(_ context.Context, id uuid.UUID, decision types.ApprovalDecision) (types.ApprovalRequest, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.decideCalls++
	if f.decideErrOn != 0 && f.decideCalls == f.decideErrOn {
		return types.ApprovalRequest{}, f.decideErr
	}
	for i, a := range f.records {
		if a.ID == id {
			if a.State != types.ApprovalPending {
				return types.ApprovalRequest{}, approval.ErrAlreadyDecided
			}
			now := time.Now().UTC()
			f.records[i].State = decision.State
			f.records[i].DecidedAt = &now
			f.records[i].DecidedBy = decision.DecidedBy
			f.records[i].Reason = decision.Reason
			f.records[i].DecisionScope = decision.Scope
			f.records[i].DecisionExpiresAt = decision.ExpiresAt
			return f.records[i], nil
		}
	}
	return types.ApprovalRequest{}, approval.ErrAlreadyDecided
}

func (f *fakeStore) Record(_ context.Context, ev types.AuditEvent) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.audit = append(f.audit, ev)
	return nil
}

// Helpers

func newReq(runID uuid.UUID, kind types.ApprovalKind, scope json.RawMessage) types.ApprovalRequest {
	return types.ApprovalRequest{
		RunID:          runID,
		Kind:           kind,
		RequestedScope: scope,
	}
}

// Tests

func TestRequestApproval_Creates(t *testing.T) {
	ctx := context.Background()
	st := &fakeStore{}
	runID := uuid.New()
	scope := json.RawMessage(`{"host":"api.github.com"}`)

	got, err := approval.RequestApproval(ctx, st, newReq(runID, types.ApprovalEgressDomain, scope))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got.ID == uuid.Nil {
		t.Error("expected non-nil ID")
	}
	if got.State != types.ApprovalPending {
		t.Errorf("want PENDING, got %s", got.State)
	}
	if len(st.records) != 1 {
		t.Errorf("expected 1 record, got %d", len(st.records))
	}
}

func TestRequestApproval_Dedup(t *testing.T) {
	ctx := context.Background()
	st := &fakeStore{}
	runID := uuid.New()
	scope := json.RawMessage(`{"host":"api.github.com"}`)

	first, err := approval.RequestApproval(ctx, st, newReq(runID, types.ApprovalEgressDomain, scope))
	if err != nil {
		t.Fatalf("first request: %v", err)
	}
	// Same run+kind+scope: must return the existing pending approval.
	second, err := approval.RequestApproval(ctx, st, newReq(runID, types.ApprovalEgressDomain, scope))
	if err != nil {
		t.Fatalf("second request: %v", err)
	}
	if first.ID != second.ID {
		t.Errorf("dedup failed: got two different IDs %s vs %s", first.ID, second.ID)
	}
	if len(st.records) != 1 {
		t.Errorf("expected exactly 1 record after dedup, got %d", len(st.records))
	}
}

// rejoinStore is fakeStore with the optional rejoin stamp.
type rejoinStore struct{ *fakeStore }

func (r rejoinStore) StampApprovalRejoin(_ context.Context, id, runID uuid.UUID, kind types.ApprovalKind) (types.ApprovalRequest, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for i, a := range r.records {
		if a.ID == id && a.RunID == runID && a.Kind == kind && a.State == types.ApprovalPending {
			at := time.Now().UTC()
			r.records[i].LastRejoinedAt = &at
			return r.records[i], true, nil
		}
	}
	return types.ApprovalRequest{}, false, nil
}

// requestedAtRecorder records the RequestedAt its CreateApproval was handed.
type requestedAtRecorder struct {
	*fakeStore
	got time.Time
}

func (r *requestedAtRecorder) CreateApproval(ctx context.Context, a types.ApprovalRequest) (types.ApprovalRequest, error) {
	r.got = a.RequestedAt
	return r.fakeStore.CreateApproval(ctx, a)
}

// RequestApproval hands the store a zero RequestedAt, so the store's own clock stamps the row and a
// caller-supplied time never survives.
func TestRequestApproval_LeavesRequestedAtToTheStore(t *testing.T) {
	st := &requestedAtRecorder{fakeStore: &fakeStore{}}
	req := newReq(uuid.New(), types.ApprovalEgressDomain, json.RawMessage(`{"host":"api.github.com"}`))
	req.RequestedAt = time.Now().Add(time.Hour)
	if _, err := approval.RequestApproval(context.Background(), st, req); err != nil {
		t.Fatalf("raise: %v", err)
	}
	if !st.got.IsZero() {
		t.Fatalf("CreateApproval was handed RequestedAt %v, want the zero time", st.got)
	}
}

// A raise that deduplicates onto a PENDING row is a held request re-entering
// the hold: the row is stamped, so Hold measures the new hold from it.
func TestRequestApproval_DedupStampsTheRejoin(t *testing.T) {
	ctx := context.Background()
	st := rejoinStore{&fakeStore{}}
	runID := uuid.New()
	scope := json.RawMessage(`{"host":"api.github.com","mode":"wait_for_review"}`)
	first, err := approval.RequestApproval(ctx, st, newReq(runID, types.ApprovalEgressDomain, scope))
	if err != nil || first.LastRejoinedAt != nil {
		t.Fatalf("first raise: %+v, %v (a fresh row has no rejoin)", first, err)
	}
	second, err := approval.RequestApproval(ctx, st, newReq(runID, types.ApprovalEgressDomain, scope))
	if err != nil {
		t.Fatalf("second raise: %v", err)
	}
	if second.ID != first.ID || second.LastRejoinedAt == nil || second.LastRejoinedAt.Before(first.RequestedAt) {
		t.Fatalf("dedup hit = %+v, want the same row stamped with a rejoin", second)
	}
	if _, ok, _ := approval.Rejoin(ctx, st, first.ID, uuid.New(), types.ApprovalEgressDomain); ok {
		t.Fatal("a rejoin naming another run stamped the row")
	}
}

func TestRequestApproval_DifferentScopes_BothCreated(t *testing.T) {
	ctx := context.Background()
	st := &fakeStore{}
	runID := uuid.New()

	scopeA := json.RawMessage(`{"host":"api.github.com"}`)
	scopeB := json.RawMessage(`{"host":"registry.npmjs.org"}`)

	a, err := approval.RequestApproval(ctx, st, newReq(runID, types.ApprovalEgressDomain, scopeA))
	if err != nil {
		t.Fatalf("first: %v", err)
	}
	b, err := approval.RequestApproval(ctx, st, newReq(runID, types.ApprovalEgressDomain, scopeB))
	if err != nil {
		t.Fatalf("second: %v", err)
	}
	if a.ID == b.ID {
		t.Error("different scopes should produce different approvals")
	}
	if len(st.records) != 2 {
		t.Errorf("expected 2 records, got %d", len(st.records))
	}
}

func TestDecide_Approve(t *testing.T) {
	ctx := context.Background()
	st := &fakeStore{}
	runID := uuid.New()

	ap, _ := approval.RequestApproval(ctx, st, newReq(runID, types.ApprovalCredential, json.RawMessage(`{}`)))
	result, err := approval.Decide(ctx, st, ap.ID, types.ActorHuman, types.ApprovalDecision{
		State: types.ApprovalApproved, DecidedBy: "alice@example.com", Reason: "looks good",
	})
	if err != nil {
		t.Fatalf("decide: %v", err)
	}
	if result.State != types.ApprovalApproved {
		t.Errorf("want APPROVED, got %s", result.State)
	}
	if result.DecidedBy != "alice@example.com" {
		t.Errorf("want decided_by=alice@example.com, got %s", result.DecidedBy)
	}
	// Audit event must have been emitted.
	if len(st.audit) == 0 {
		t.Error("expected at least one audit event")
	}
	if st.audit[0].ActorType != types.ActorHuman {
		t.Errorf("want actor_type=human, got %s", st.audit[0].ActorType)
	}
	if st.audit[0].Action != "approval.decide" {
		t.Errorf("want action=approval.decide, got %s", st.audit[0].Action)
	}
}

// TestDecide_AdminTokenRecordsAsSystem proves the FIX #10 completion: when the
// decider is a bare admin-token caller (ActorSystem, "admin-token"), the
// approval.decide audit event records actor_type=system — NOT human. Auditing a
// tokened decision as a named human would break attribution honesty (invariant
// 4/6): "who approved this credential" must not claim a person when only the
// shared token acted.
func TestDecide_AdminTokenRecordsAsSystem(t *testing.T) {
	ctx := context.Background()
	st := &fakeStore{}
	runID := uuid.New()

	ap, _ := approval.RequestApproval(ctx, st, newReq(runID, types.ApprovalCredential, json.RawMessage(`{}`)))
	if _, err := approval.Decide(ctx, st, ap.ID, types.ActorSystem, types.ApprovalDecision{
		State: types.ApprovalApproved, DecidedBy: "admin-token", Reason: "ok",
	}); err != nil {
		t.Fatalf("decide: %v", err)
	}
	if len(st.audit) == 0 {
		t.Fatal("expected an audit event")
	}
	if st.audit[0].ActorType != types.ActorSystem {
		t.Errorf("want actor_type=system for an admin-token decision, got %s", st.audit[0].ActorType)
	}
	if st.audit[0].Actor != "admin-token" {
		t.Errorf("want actor=admin-token, got %s", st.audit[0].Actor)
	}
}

// TestDecide_AuditDataIncludesRequestedScopeHost: approval.Decide's audit
// event surfaces the approval's own requested_scope host at the top level
// (when it has one), so a SIEM consumer can join "who decided this" straight
// to "which host" without parsing the nested requested_scope JSON itself.
func TestDecide_AuditDataIncludesRequestedScopeHost(t *testing.T) {
	ctx := context.Background()
	st := &fakeStore{}
	runID := uuid.New()

	scope := json.RawMessage(`{"host":"api.github.com","mode":"deny_with_review"}`)
	ap, _ := approval.RequestApproval(ctx, st, newReq(runID, types.ApprovalEgressDomain, scope))
	if _, err := approval.Decide(ctx, st, ap.ID, types.ActorHuman, types.ApprovalDecision{
		State: types.ApprovalApproved, DecidedBy: "alice@example.com", Reason: "ok",
	}); err != nil {
		t.Fatalf("decide: %v", err)
	}
	if len(st.audit) == 0 {
		t.Fatal("expected an audit event")
	}
	var data struct {
		Host string `json:"host"`
	}
	if err := json.Unmarshal(st.audit[0].Data, &data); err != nil {
		t.Fatalf("decode audit data: %v (%s)", err, st.audit[0].Data)
	}
	if data.Host != "api.github.com" {
		t.Errorf("audit data host = %q, want api.github.com", data.Host)
	}
}

// TestDecide_AuditDataOmitsHostWhenScopeHasNone proves the host surfacing is
// best-effort: a kind whose scope carries no "host" key (e.g. a bare
// credential scope) must not inject a spurious empty field.
func TestDecide_AuditDataOmitsHostWhenScopeHasNone(t *testing.T) {
	ctx := context.Background()
	st := &fakeStore{}
	runID := uuid.New()

	ap, _ := approval.RequestApproval(ctx, st, newReq(runID, types.ApprovalCredential, json.RawMessage(`{}`)))
	if _, err := approval.Decide(ctx, st, ap.ID, types.ActorHuman, types.ApprovalDecision{
		State: types.ApprovalApproved, DecidedBy: "alice", Reason: "ok",
	}); err != nil {
		t.Fatalf("decide: %v", err)
	}
	var data map[string]any
	if err := json.Unmarshal(st.audit[0].Data, &data); err != nil {
		t.Fatalf("decode audit data: %v", err)
	}
	if _, ok := data["host"]; ok {
		t.Errorf("audit data must not carry an empty host key when the scope has none: %s", st.audit[0].Data)
	}
}

func TestDecide_Deny(t *testing.T) {
	ctx := context.Background()
	st := &fakeStore{}
	runID := uuid.New()

	ap, _ := approval.RequestApproval(ctx, st, newReq(runID, types.ApprovalCredential, json.RawMessage(`{}`)))
	result, err := approval.Decide(ctx, st, ap.ID, types.ActorHuman, types.ApprovalDecision{
		State: types.ApprovalDenied, DecidedBy: "bob@example.com", Reason: "too risky",
	})
	if err != nil {
		t.Fatalf("decide: %v", err)
	}
	if result.State != types.ApprovalDenied {
		t.Errorf("want DENIED, got %s", result.State)
	}
}

func TestDecide_AlreadyDecided(t *testing.T) {
	ctx := context.Background()
	st := &fakeStore{}
	runID := uuid.New()

	ap, _ := approval.RequestApproval(ctx, st, newReq(runID, types.ApprovalCredential, json.RawMessage(`{}`)))
	_, _ = approval.Decide(ctx, st, ap.ID, types.ActorHuman, types.ApprovalDecision{
		State: types.ApprovalApproved, DecidedBy: "alice", Reason: "ok",
	})
	// Second decision on the same approval must fail.
	_, err := approval.Decide(ctx, st, ap.ID, types.ActorHuman, types.ApprovalDecision{
		State: types.ApprovalDenied, DecidedBy: "bob", Reason: "changed my mind",
	})
	if !isAlreadyDecided(err) {
		t.Errorf("expected ErrAlreadyDecided, got %v", err)
	}
}

func TestExpireStale(t *testing.T) {
	ctx := context.Background()
	st := &fakeStore{}
	runID := uuid.New()

	// Create two approvals: one old, one recent.
	old, _ := approval.RequestApproval(ctx, st, newReq(runID, types.ApprovalEgressDomain, json.RawMessage(`{"host":"old.example.com"}`)))
	// Back-date the old approval by manually setting its requested_at.
	for i, r := range st.records {
		if r.ID == old.ID {
			st.records[i].RequestedAt = time.Now().UTC().Add(-10 * time.Hour)
		}
	}

	_, _ = approval.RequestApproval(ctx, st, newReq(runID, types.ApprovalEgressDomain, json.RawMessage(`{"host":"new.example.com"}`)))

	expired, err := approval.ExpireStale(ctx, st, 5*time.Hour)
	if err != nil {
		t.Fatalf("expire stale: %v", err)
	}
	if expired != 1 {
		t.Errorf("expected 1 expired, got %d", expired)
	}

	// Check the audit log.
	var expireEvents int
	for _, ev := range st.audit {
		if ev.Action == "approval.expire" {
			expireEvents++
		}
	}
	if expireEvents != 1 {
		t.Errorf("expected 1 expire audit event, got %d", expireEvents)
	}
}

// TestExpireStaleByKind_TalliesByTallyKeyNotBareKind pins #971: a
// credential_reauth row is either an Azure DevOps sign-in/consent or an AWS
// SSO re-auth, and the sweep's tally must split them the same way
// CancelForRun's own tally already does (approval.TallyKey), so a caller
// counting only the AWS SSO population (cmd/wardynd's sweeper, and
// wardyn_credential_reauth_total's HELP) does not fold the Azure DevOps row
// into it.
func TestExpireStaleByKind_TalliesByTallyKeyNotBareKind(t *testing.T) {
	ctx := context.Background()
	st := &fakeStore{}
	runID := uuid.New()

	aws, _ := approval.RequestApproval(ctx, st, newReq(runID, types.ApprovalCredentialReauth,
		json.RawMessage(`{"mechanism":"bedrock_sso","credential_source":"per_user","owner":"alice"}`)))
	adoSignIn, _ := approval.RequestApproval(ctx, st, newReq(runID, types.ApprovalCredentialReauth,
		json.RawMessage(`{"lane":"azure_devops","mechanism":"entra_signin","owner":"bob","provider_id":"p"}`)))

	// Back-date both past the cutoff.
	for i, r := range st.records {
		if r.ID == aws.ID || r.ID == adoSignIn.ID {
			st.records[i].RequestedAt = time.Now().UTC().Add(-10 * time.Hour)
		}
	}

	expired, byKind, err := approval.ExpireStaleByKind(ctx, st, 5*time.Hour)
	if err != nil {
		t.Fatalf("expire stale by kind: %v", err)
	}
	if expired != 2 {
		t.Fatalf("expired = %d, want 2 (both rows are stale credential_reauth workflows)", expired)
	}
	if got := byKind[approval.TallyReauthAWSSSO]; got != 1 {
		t.Errorf("byKind[%q] = %d, want 1 (the AWS SSO row)", approval.TallyReauthAWSSSO, got)
	}
	if got := byKind[approval.TallyReauthADOSignIn]; got != 1 {
		t.Errorf("byKind[%q] = %d, want 1 (the Azure DevOps sign-in row)", approval.TallyReauthADOSignIn, got)
	}
	if got := byKind[string(types.ApprovalCredentialReauth)]; got != 0 {
		t.Errorf("byKind[%q] = %d, want 0 — both rows have their own tally key, so the bare kind must "+
			"stay empty (folding them together is exactly the #971 bug)", string(types.ApprovalCredentialReauth), got)
	}
}

func TestExpireStale_AlreadyDecidedRace(t *testing.T) {
	// If a concurrent Decide wins, ExpireStale should not error.
	ctx := context.Background()
	st := &fakeStore{}
	runID := uuid.New()

	ap, _ := approval.RequestApproval(ctx, st, newReq(runID, types.ApprovalEgressDomain, json.RawMessage(`{"host":"x.com"}`)))
	// Back-date.
	for i := range st.records {
		st.records[i].RequestedAt = time.Now().UTC().Add(-10 * time.Hour)
	}
	// Approve concurrently.
	_, _ = approval.Decide(ctx, st, ap.ID, types.ActorHuman, types.ApprovalDecision{
		State: types.ApprovalApproved, DecidedBy: "human", Reason: "ok",
	})

	// ExpireStale should skip the already-decided record gracefully.
	expired, err := approval.ExpireStale(ctx, st, 5*time.Hour)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	// Zero expired because the approval was already decided.
	if expired != 0 {
		t.Errorf("expected 0 expired, got %d", expired)
	}
}

// ExpireOne (#811: the client that raised the row closes it itself)

// TestExpireOne_MovesPendingToExpired is the happy path: a PENDING row is
// EXPIRED immediately, with no age check (unlike ExpireStale), and the same
// approval.expire audit action the periodic sweep emits, attributed to the
// run's agent that withdrew it — nothing ties the call to a deadline, so it
// must not read as a system event.
func TestExpireOne_MovesPendingToExpired(t *testing.T) {
	ctx := context.Background()
	st := &fakeStore{}
	runID := uuid.New()

	ap, _ := approval.RequestApproval(ctx, st, newReq(runID, types.ApprovalToolCall, json.RawMessage(`{"tool":"Bash"}`)))
	// Freshly raised — proves the transition is NOT age-gated the way
	// ExpireStale's is.
	if err := approval.ExpireOne(ctx, st, ap.ID, "spiffe://wardyn/run/x", "client_withdrawn"); err != nil {
		t.Fatalf("expire one: %v", err)
	}

	got, err := st.GetApproval(ctx, ap.ID)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	if got.State != types.ApprovalExpired {
		t.Errorf("want EXPIRED, got %s", got.State)
	}
	if got.DecidedBy != "system" {
		t.Errorf("want decided_by=system, got %s", got.DecidedBy)
	}

	var expireEvents int
	for _, ev := range st.audit {
		if ev.Action == "approval.expire" {
			expireEvents++
			if ev.ActorType != types.ActorAgent || ev.Actor != "spiffe://wardyn/run/x" {
				t.Errorf("want actor agent spiffe://wardyn/run/x, got %s %s", ev.ActorType, ev.Actor)
			}
			if !strings.Contains(string(ev.Data), `"reason":"client_withdrawn"`) {
				t.Errorf("want reason client_withdrawn in data, got %s", ev.Data)
			}
		}
	}
	if expireEvents != 1 {
		t.Errorf("expected 1 expire audit event, got %d", expireEvents)
	}
}

// TestExpireOne_AlreadyDecidedSaysSo proves the race handling: a row a human (or
// the periodic sweep, or another end) already decided is left as it is, emits no
// second, contradicting audit row, and answers ErrAlreadyDecided, so a caller
// counts only the end that moved the row.
func TestExpireOne_AlreadyDecidedSaysSo(t *testing.T) {
	ctx := context.Background()
	st := &fakeStore{}
	runID := uuid.New()

	ap, _ := approval.RequestApproval(ctx, st, newReq(runID, types.ApprovalToolCall, json.RawMessage(`{"tool":"Bash"}`)))
	if _, err := approval.Decide(ctx, st, ap.ID, types.ActorHuman, types.ApprovalDecision{
		State: types.ApprovalApproved, DecidedBy: "alice@example.com", Reason: "ok",
	}); err != nil {
		t.Fatalf("decide: %v", err)
	}
	before := len(st.audit)

	if err := approval.ExpireOne(ctx, st, ap.ID, "spiffe://wardyn/run/x", "client_withdrawn"); err != approval.ErrAlreadyDecided {
		t.Fatalf("expire one on an already-decided row = %v, want ErrAlreadyDecided", err)
	}
	got, _ := st.GetApproval(ctx, ap.ID)
	if got.State != types.ApprovalApproved {
		t.Errorf("an already-decided row must not be overwritten, got state %s", got.State)
	}
	if len(st.audit) != before {
		t.Errorf("expected no new audit event for a no-op race, got %d new", len(st.audit)-before)
	}
}

// TestExpireOne_AServerEndIsTheSystems: a row the server ends because it can no longer be
// answered (an AWS sign-in request whose provider now signs in elsewhere) is recorded as the
// system's, never as an agent's.
func TestExpireOne_AServerEndIsTheSystems(t *testing.T) {
	ctx := context.Background()
	st := &fakeStore{}
	ap, _ := approval.RequestApproval(ctx, st, newReq(uuid.New(), types.ApprovalCredentialReauth, json.RawMessage(`{"owner":"alice"}`)))
	if err := approval.ExpireOne(ctx, st, ap.ID, "wardynd", "provider_sign_in_changed"); err != nil {
		t.Fatalf("expire one: %v", err)
	}
	if got, _ := st.GetApproval(ctx, ap.ID); got.State != types.ApprovalExpired {
		t.Errorf("want EXPIRED, got %s", got.State)
	}
	n := 0
	for _, ev := range st.audit {
		if ev.Action != "approval.expire" {
			continue
		}
		n++
		if ev.ActorType != types.ActorSystem || ev.Actor != "wardynd" {
			t.Errorf("want actor system wardynd, got %s %s", ev.ActorType, ev.Actor)
		}
		if !strings.Contains(string(ev.Data), `"reason":"provider_sign_in_changed"`) {
			t.Errorf("want reason provider_sign_in_changed in data, got %s", ev.Data)
		}
	}
	if n != 1 {
		t.Errorf("expected 1 expire audit event, got %d", n)
	}
}

// CancelForRun (B4: a run's terminal transition ends its open questions)

// cancelForRunTotal is CancelForRun summed across kinds, for the cases that
// assert only how many rows moved.
func cancelForRunTotal(ctx context.Context, st approval.Store, runID uuid.UUID, reason string) (int, error) {
	byKind, err := approval.CancelForRun(ctx, st, runID, reason)
	n := 0
	for _, c := range byKind {
		n += c
	}
	return n, err
}

// TestCancelForRun_MovesOnlyThisRunsPending is the whole contract in one drive:
// only PENDING rows move, only this run's, they land on CANCELLED with
// decided_by=system and the transition as the reason, and the batch emits ONE
// approval.cancel audit row carrying the count.
func TestCancelForRun_MovesOnlyThisRunsPending(t *testing.T) {
	ctx := context.Background()
	st := &fakeStore{}
	killed, other := uuid.New(), uuid.New()

	a1, _ := approval.RequestApproval(ctx, st, newReq(killed, types.ApprovalEgressDomain, json.RawMessage(`{"host":"a.example.com"}`)))
	a2, _ := approval.RequestApproval(ctx, st, newReq(killed, types.ApprovalToolCall, json.RawMessage(`{"tool":"Bash"}`)))
	decided, _ := approval.RequestApproval(ctx, st, newReq(killed, types.ApprovalEgressDomain, json.RawMessage(`{"host":"decided.example.com"}`)))
	foreign, _ := approval.RequestApproval(ctx, st, newReq(other, types.ApprovalEgressDomain, json.RawMessage(`{"host":"b.example.com"}`)))
	if _, err := approval.Decide(ctx, st, decided.ID, types.ActorHuman, types.ApprovalDecision{
		State: types.ApprovalApproved, DecidedBy: "human", Reason: "ok",
	}); err != nil {
		t.Fatalf("seed decide: %v", err)
	}

	n, err := cancelForRunTotal(ctx, st, killed, "run_killed")
	if err != nil {
		t.Fatalf("cancel for run: %v", err)
	}
	if n != 2 {
		t.Fatalf("cancelled = %d, want 2 (the run's two PENDING rows)", n)
	}
	byID := map[uuid.UUID]types.ApprovalRequest{}
	for _, r := range st.records {
		byID[r.ID] = r
	}
	for _, id := range []uuid.UUID{a1.ID, a2.ID} {
		got := byID[id]
		if got.State != types.ApprovalCancelled {
			t.Errorf("approval %s state = %q, want CANCELLED", id, got.State)
		}
		if got.DecidedBy != "system" {
			t.Errorf("approval %s decided_by = %q, want system — nobody decided it", id, got.DecidedBy)
		}
		if got.Reason != "run_killed" {
			t.Errorf("approval %s reason = %q, want run_killed", id, got.Reason)
		}
		if got.DecisionScope != "" {
			t.Errorf("approval %s decision_scope = %q; a cancellation authorizes nothing", id, got.DecisionScope)
		}
	}
	if got := byID[decided.ID].State; got != types.ApprovalApproved {
		t.Errorf("an already-APPROVED row became %q — a decision must never be overwritten", got)
	}
	if got := byID[foreign.ID].State; got != types.ApprovalPending {
		t.Errorf("another run's PENDING row became %q — cancellation is run-scoped", got)
	}

	var evs []types.AuditEvent
	for _, ev := range st.audit {
		if ev.Action == "approval.cancel" {
			evs = append(evs, ev)
		}
	}
	if len(evs) != 1 {
		t.Fatalf("approval.cancel rows = %d, want exactly 1 for the batch", len(evs))
	}
	if evs[0].ActorType != types.ActorSystem {
		t.Errorf("actor_type = %q, want system", evs[0].ActorType)
	}
	if evs[0].RunID == nil || *evs[0].RunID != killed {
		t.Errorf("the row must be keyed to the run so it lands in its evidence rail; run_id = %v", evs[0].RunID)
	}
	var data struct {
		RunID  string `json:"run_id"`
		Reason string `json:"reason"`
		Count  int    `json:"count"`
	}
	if err := json.Unmarshal(evs[0].Data, &data); err != nil {
		t.Fatalf("decode audit data: %v", err)
	}
	if data.Count != 2 || data.Reason != "run_killed" || data.RunID != killed.String() {
		t.Errorf("audit data = %+v, want {run_id:%s reason:run_killed count:2}", data, killed)
	}
}

// TestCancelForRun_IdempotentAndSilentWithNothingPending pins the re-kill path:
// a second cancellation finds nothing PENDING, moves nothing and — the part
// that matters for the append-only log — writes NO audit row at all.
func TestCancelForRun_IdempotentAndSilentWithNothingPending(t *testing.T) {
	ctx := context.Background()
	st := &fakeStore{}
	runID := uuid.New()
	_, _ = approval.RequestApproval(ctx, st, newReq(runID, types.ApprovalEgressDomain, json.RawMessage(`{"host":"a.example.com"}`)))

	if n, err := cancelForRunTotal(ctx, st, runID, "run_killed"); err != nil || n != 1 {
		t.Fatalf("first cancel = (%d, %v), want (1, nil)", n, err)
	}
	before := len(st.audit)
	n, err := cancelForRunTotal(ctx, st, runID, "run_killed")
	if err != nil {
		t.Fatalf("second cancel: %v", err)
	}
	if n != 0 {
		t.Errorf("second cancel moved %d rows, want 0 — a re-kill must be a no-op", n)
	}
	if len(st.audit) != before {
		t.Errorf("second cancel wrote %d new audit rows, want 0", len(st.audit)-before)
	}
}

// TestCancelForRun_PartialFailureStillRecordsWhatMoved is the trail's half of the
// cascade. A store error part-way through leaves the approvals it already moved
// durably CANCELLED — the operator's queue empties — so returning the error
// before the audit block meant exactly the unexplained emptying this row exists
// to explain. The row goes out with the PARTIAL count, outcome=failure and the
// error, and the caller still gets the failure.
func TestCancelForRun_PartialFailureStillRecordsWhatMoved(t *testing.T) {
	ctx := context.Background()
	st := &fakeStore{decideErrOn: 2, decideErr: errors.New("store: connection reset")}
	runID := uuid.New()
	for i := range 3 {
		_, _ = approval.RequestApproval(ctx, st, newReq(runID, types.ApprovalEgressDomain,
			json.RawMessage(`{"host":"h`+strconv.Itoa(i)+`.example.com"}`)))
	}

	n, err := cancelForRunTotal(ctx, st, runID, "run_killed")
	if err == nil {
		t.Fatal("a refused DecideApproval must be surfaced, not swallowed")
	}
	if n != 1 {
		t.Fatalf("cancelled = %d, want 1 (the row that moved before the store refused)", n)
	}
	var evs []types.AuditEvent
	for _, ev := range st.audit {
		if ev.Action == "approval.cancel" {
			evs = append(evs, ev)
		}
	}
	if len(evs) != 1 {
		t.Fatalf("approval.cancel rows = %d, want 1 — one approval is durably CANCELLED, so the trail must "+
			"say who emptied it", len(evs))
	}
	if evs[0].Outcome != "failure" {
		t.Errorf("outcome = %q, want failure — the count is partial and the row must say so", evs[0].Outcome)
	}
	var data struct {
		Count int    `json:"count"`
		Error string `json:"error"`
	}
	if uerr := json.Unmarshal(evs[0].Data, &data); uerr != nil {
		t.Fatalf("decode audit data: %v", uerr)
	}
	if data.Count != 1 {
		t.Errorf("audit count = %d, want 1 (what actually moved)", data.Count)
	}
	if data.Error == "" {
		t.Error("the failure row carries no error field; the partial count alone reads as a bug rather than an " +
			"interrupted cascade")
	}
}

// TestCancelForRun_AFailureBeforeAnythingMovedRecordsNothing: the other side of
// the same rule. Nothing moved, so there is no state change to explain — a row
// here would claim a cancellation that never happened.
func TestCancelForRun_AFailureBeforeAnythingMovedRecordsNothing(t *testing.T) {
	ctx := context.Background()
	st := &fakeStore{decideErrOn: 1, decideErr: errors.New("store: connection reset")}
	runID := uuid.New()
	_, _ = approval.RequestApproval(ctx, st, newReq(runID, types.ApprovalEgressDomain, json.RawMessage(`{"host":"h.example.com"}`)))

	n, err := cancelForRunTotal(ctx, st, runID, "run_killed")
	if err == nil || n != 0 {
		t.Fatalf("CancelForRun = (%d, %v), want (0, an error)", n, err)
	}
	for _, ev := range st.audit {
		if ev.Action == "approval.cancel" {
			t.Errorf("a cascade that moved nothing emitted %+v", ev)
		}
	}
}

// TestExpireStale_LeavesCancelledAlone: the stale sweeper reads PENDING only, so
// a cancelled row is out of its reach by construction. Pinned because the
// alternative — a sweeper that re-decides a terminal row — would rewrite the
// reason an operator reads on the queue AND emit an approval.expire row for a
// question the run's own end had already closed.
func TestExpireStale_LeavesCancelledAlone(t *testing.T) {
	ctx := context.Background()
	st := &fakeStore{}
	runID := uuid.New()
	ap, _ := approval.RequestApproval(ctx, st, newReq(runID, types.ApprovalEgressDomain, json.RawMessage(`{"host":"a.example.com"}`)))
	for i := range st.records {
		st.records[i].RequestedAt = time.Now().UTC().Add(-10 * time.Hour)
	}
	if _, err := approval.CancelForRun(ctx, st, runID, "run_completed"); err != nil {
		t.Fatalf("cancel: %v", err)
	}

	expired, err := approval.ExpireStale(ctx, st, 5*time.Hour)
	if err != nil {
		t.Fatalf("expire stale: %v", err)
	}
	if expired != 0 {
		t.Errorf("expired = %d, want 0 — a CANCELLED row is not PENDING", expired)
	}
	for _, r := range st.records {
		if r.ID == ap.ID && (r.State != types.ApprovalCancelled || r.Reason != "run_completed") {
			t.Errorf("the sweeper rewrote a cancelled row: state=%q reason=%q", r.State, r.Reason)
		}
	}
	for _, ev := range st.audit {
		if ev.Action == "approval.expire" {
			t.Error("the sweeper emitted approval.expire over an already-cancelled approval")
		}
	}
}

// Helper

func isAlreadyDecided(err error) bool {
	return err != nil && err == approval.ErrAlreadyDecided
}

// The unique index's loser

// racyDupStore is the TOCTOU window itself, made deterministic.
//
// RequestApproval dedups by LISTING open rows and then INSERTING, and the two
// are not one operation. This store hides the open row from the FIRST list —
// which is exactly what a concurrent raise sees when it lists a microsecond
// before the winner's insert commits — and then enforces the partial unique
// index on the insert (migration 0022's approvals_pending_noncred_uniq,
// `(run_id, kind, requested_scope) WHERE state='PENDING' AND kind <> 'credential'`,
// which 0064 notes covers credential_reauth too). store.PG.CreateApproval maps
// that 23505 to ErrDuplicatePending.
//
// The rejection key is the index's key, not a looser one: a store that refused
// two raises differing in SCOPE would be refusing what the database allows, and
// the re-read below would then be asked to find a row that does not exist.
type racyDupStore struct {
	*fakeStore
	hidden bool // the first list pretends the winner's row is not visible yet
}

func (d *racyDupStore) ListPendingApprovalsForRuns(ctx context.Context, runIDs []uuid.UUID) ([]types.ApprovalRequest, error) {
	if !d.hidden {
		d.hidden = true
		return nil, nil
	}
	return d.fakeStore.ListPendingApprovalsForRuns(ctx, runIDs)
}

func (d *racyDupStore) CreateApproval(ctx context.Context, a types.ApprovalRequest) (types.ApprovalRequest, error) {
	d.fakeStore.mu.Lock()
	for _, existing := range d.fakeStore.records {
		if existing.State == types.ApprovalPending && existing.RunID == a.RunID &&
			existing.Kind == a.Kind && string(existing.RequestedScope) == string(a.RequestedScope) {
			d.fakeStore.mu.Unlock()
			return types.ApprovalRequest{}, types.ErrDuplicatePendingApproval
		}
	}
	d.fakeStore.mu.Unlock()
	return d.fakeStore.CreateApproval(ctx, a)
}

// TestRequestApproval_DuplicatePendingReturnsTheWinner is the half of the dedup
// nothing drove until now, and the half that only exists under CONCURRENCY: the
// pre-insert list runs BEFORE the insert, so a raise that slips into that window
// reaches CreateApproval and is rejected by the index. What RequestApproval must
// do then is re-read and hand back the WINNER'S ROW — and specifically not an error.
//
// The proxy is why the distinction is load-bearing. A follower whose raise loses
// the race gets whatever this returns: the winner's row means a 423 naming the
// approval id, which is what the hold waits on; an error means a 503, which the
// sidecar reads as "the credential could not be refreshed" — the one non-423
// answer that ENDS the run's model call instead of parking it, for a run whose
// owner is at that moment being asked to sign in.
func TestRequestApproval_DuplicatePendingReturnsTheWinner(t *testing.T) {
	for _, kind := range []types.ApprovalKind{types.ApprovalCredentialReauth, types.ApprovalEgressDomain} {
		t.Run(string(kind), func(t *testing.T) {
			ctx := context.Background()
			base := &fakeStore{}
			runID := uuid.New()
			scope := json.RawMessage(`{"owner":"alice@corp.example"}`)
			req := types.ApprovalRequest{RunID: runID, Kind: kind, RequestedScope: scope}

			// The winner, through an ordinary store.
			winner, err := approval.RequestApproval(ctx, base, req)
			if err != nil {
				t.Fatalf("the first raise: %v", err)
			}

			// The loser: same run, same kind, same scope — the index's exact key —
			// listing inside the window and inserting after it closed.
			loser, err := approval.RequestApproval(ctx, &racyDupStore{fakeStore: base}, req)
			if err != nil {
				t.Fatalf("a raise the unique index rejected surfaced as an ERROR (%v); the proxy reads that "+
					"as a 503 and ends the model call instead of parking it on the open request", err)
			}
			if loser.ID != winner.ID {
				t.Errorf("the loser got approval %s, want the winner's %s — two callers, one question",
					loser.ID, winner.ID)
			}
			if loser.State != types.ApprovalPending {
				t.Errorf("the winner's row came back %q, want PENDING", loser.State)
			}
			if n := len(base.records); n != 1 {
				t.Errorf("rows persisted = %d, want exactly 1", n)
			}
		})
	}
}

// …and a rejection with NOTHING to dedup to is still an error. A store that
// refuses the insert while no open row exists is a store fault, not a race, and
// swallowing it would hand the caller a zero-valued approval whose id names no
// row — a 423 pointing at nothing, which the hold would poll until its budget ran out.
func TestRequestApproval_DuplicatePendingWithNoWinnerIsAnError(t *testing.T) {
	ctx := context.Background()
	st := alwaysDupStore{fakeStore: &fakeStore{}}
	_, err := approval.RequestApproval(ctx, st, types.ApprovalRequest{
		RunID: uuid.New(), Kind: types.ApprovalCredentialReauth,
		RequestedScope: json.RawMessage(`{"owner":"alice@corp.example"}`),
	})
	if err == nil {
		t.Fatal("a rejected insert with no open row to dedup to returned no error")
	}
	if !errors.Is(err, types.ErrDuplicatePendingApproval) {
		t.Errorf("err = %v, want it to carry ErrDuplicatePendingApproval", err)
	}
}

// alwaysDupStore rejects every insert and persists nothing.
type alwaysDupStore struct{ *fakeStore }

func (d alwaysDupStore) CreateApproval(context.Context, types.ApprovalRequest) (types.ApprovalRequest, error) {
	return types.ApprovalRequest{}, types.ErrDuplicatePendingApproval
}

// TestDecide_AuditDataCarriesDecisionExpiresAt: a time-bounded ("until")
// approval's expiry is part of its audit provenance — the approval.decide row
// alone must say when the grant lapses. An unbounded decision carries no key.
func TestDecide_AuditDataCarriesDecisionExpiresAt(t *testing.T) {
	ctx := context.Background()
	st := &fakeStore{}
	runID := uuid.New()
	until := time.Now().Add(24 * time.Hour).Truncate(time.Second).In(time.FixedZone("x", 3600))

	bounded, _ := approval.RequestApproval(ctx, st, newReq(runID, types.ApprovalEgressDomain, json.RawMessage(`{"host":"a.example.com"}`)))
	if _, err := approval.Decide(ctx, st, bounded.ID, types.ActorHuman, types.ApprovalDecision{
		State: types.ApprovalApproved, DecidedBy: "alice", Scope: types.ScopeUntil, ExpiresAt: &until,
	}); err != nil {
		t.Fatalf("decide: %v", err)
	}
	unbounded, _ := approval.RequestApproval(ctx, st, newReq(runID, types.ApprovalEgressDomain, json.RawMessage(`{"host":"b.example.com"}`)))
	if _, err := approval.Decide(ctx, st, unbounded.ID, types.ActorHuman, types.ApprovalDecision{
		State: types.ApprovalApproved, DecidedBy: "alice", Scope: types.ScopeRun,
	}); err != nil {
		t.Fatalf("decide: %v", err)
	}
	if len(st.audit) != 2 {
		t.Fatalf("audit rows = %d, want 2", len(st.audit))
	}

	var data map[string]any
	if err := json.Unmarshal(st.audit[0].Data, &data); err != nil {
		t.Fatalf("decode audit data: %v", err)
	}
	if got, want := data["decision_expires_at"], until.UTC().Format(time.RFC3339); got != want {
		t.Errorf("decision_expires_at = %v, want %q (UTC)", got, want)
	}
	if got := data["decision_scope"]; got != string(types.ScopeUntil) {
		t.Errorf("decision_scope = %v, want until", got)
	}
	data = nil
	if err := json.Unmarshal(st.audit[1].Data, &data); err != nil {
		t.Fatalf("decode audit data: %v", err)
	}
	if _, ok := data["decision_expires_at"]; ok {
		t.Errorf("an unbounded decision carries decision_expires_at: %s", st.audit[1].Data)
	}
}

// TestCancelForRun_AlreadyDecidedRaceIsNotAFailure: a human deciding a row
// between CancelForRun's list and its CAS wins. The cascade skips that row and
// carries on — it is neither an error nor counted as cancelled.
func TestCancelForRun_AlreadyDecidedRaceIsNotAFailure(t *testing.T) {
	ctx := context.Background()
	st := &fakeStore{decideErrOn: 1, decideErr: approval.ErrAlreadyDecided}
	runID := uuid.New()
	for i := range 2 {
		_, _ = approval.RequestApproval(ctx, st, newReq(runID, types.ApprovalEgressDomain,
			json.RawMessage(`{"host":"h`+strconv.Itoa(i)+`.example.com"}`)))
	}

	n, err := cancelForRunTotal(ctx, st, runID, "run_killed")
	if err != nil {
		t.Fatalf("CancelForRun = %v; a row a human already decided must be skipped, not fail the cascade", err)
	}
	if n != 1 {
		t.Fatalf("cancelled = %d, want 1 (the raced row is the human's, not a cancellation)", n)
	}
	var evs []types.AuditEvent
	for _, ev := range st.audit {
		if ev.Action == "approval.cancel" {
			evs = append(evs, ev)
		}
	}
	if len(evs) != 1 || evs[0].Outcome != "success" {
		t.Fatalf("approval.cancel rows = %+v, want one success row", evs)
	}
	var data struct {
		Count int `json:"count"`
	}
	if err := json.Unmarshal(evs[0].Data, &data); err != nil || data.Count != 1 {
		t.Errorf("audit count = %d (%v), want 1", data.Count, err)
	}
}

// TestCancelForRun_CountsMovedRowsByKind (#151): the tally is what the CAS
// actually moved, and the ONE summary row carries it beside the sum — split
// where one kind carries two meanings (the owner's ruling on #151): a hook
// tool_call apart from an Azure DevOps escalation (the tool_call row with a
// grant_id), and an AWS SSO credential_reauth apart from an Azure DevOps
// sign-in or consent request. The keys are the ones docs/AUDIT-ACTIONS.md
// documents on the approval.cancel row.
func TestCancelForRun_CountsMovedRowsByKind(t *testing.T) {
	ctx := context.Background()
	st := &fakeStore{}
	runID, grantID := uuid.New(), uuid.New()
	adoEscalation := newReq(runID, types.ApprovalToolCall, json.RawMessage(
		`{"lane":"azure_devops","grant_id":"`+grantID.String()+`","capability":"code_write","tool":"azure_devops","cmd":"x"}`))
	adoEscalation.GrantID = &grantID
	for _, r := range []types.ApprovalRequest{
		newReq(runID, types.ApprovalEgressDomain, json.RawMessage(`{"host":"a.example.com"}`)),
		newReq(runID, types.ApprovalEgressDomain, json.RawMessage(`{"host":"b.example.com"}`)),
		newReq(runID, types.ApprovalToolCall, json.RawMessage(`{"tool":"Bash","cmd":"ls"}`)),
		adoEscalation,
		newReq(runID, types.ApprovalCredentialReauth, json.RawMessage(
			`{"mechanism":"bedrock_sso","credential_source":"per_user","owner":"alice"}`)),
		newReq(runID, types.ApprovalCredentialReauth, json.RawMessage(
			`{"lane":"azure_devops","mechanism":"entra_signin","reason":"signed_out","owner":"alice","provider_id":"p"}`)),
		newReq(runID, types.ApprovalCredentialReauth, json.RawMessage(
			`{"lane":"azure_devops","mechanism":"entra_consent","owner":"alice","provider_id":"p","scopes":["s"]}`)),
	} {
		if _, err := approval.RequestApproval(ctx, st, r); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}
	want := map[string]int{
		"egress_domain":                          2,
		"tool_call":                              1,
		"tool_call:azure_devops":                 1,
		"credential_reauth:aws_sso":              1,
		"credential_reauth:azure_devops_signin":  1,
		"credential_reauth:azure_devops_consent": 1,
	}

	byKind, err := approval.CancelForRun(ctx, st, runID, "run_killed")
	if err != nil {
		t.Fatalf("cancel for run: %v", err)
	}
	if len(byKind) != len(want) {
		t.Errorf("tally = %v, want %v", byKind, want)
	}
	for k, n := range byKind {
		if want[string(k)] != n {
			t.Errorf("tally[%s] = %d, want %d (tally %v)", k, n, want[string(k)], byKind)
		}
	}
	var evs []types.AuditEvent
	for _, ev := range st.audit {
		if ev.Action == "approval.cancel" {
			evs = append(evs, ev)
		}
	}
	if len(evs) != 1 {
		t.Fatalf("approval.cancel rows = %d, want exactly 1", len(evs))
	}
	var data struct {
		Count  int            `json:"count"`
		ByKind map[string]int `json:"by_kind"`
	}
	if uerr := json.Unmarshal(evs[0].Data, &data); uerr != nil {
		t.Fatalf("decode audit data: %v", uerr)
	}
	if data.Count != 7 {
		t.Errorf("audit count = %d, want 7 (the sum)", data.Count)
	}
	if !maps.Equal(data.ByKind, want) {
		t.Errorf("audit by_kind = %v, want %v", data.ByKind, want)
	}
}

// A raise or cancel for one run reads that run's own PENDING rows only: the
// fleet-wide list is never called and none of another run's rows is read, however
// many it holds. The match semantics are unchanged: the duplicate is still found
// and the cancel still moves exactly this run's rows.
func TestRequestApprovalAndCancelForRun_ReadOnlyTheRunsOwnPending(t *testing.T) {
	ctx := context.Background()
	st := &fakeStore{}
	runA, runB := uuid.New(), uuid.New()
	for i := 0; i < 50; i++ {
		scope := json.RawMessage(`{"host":"b` + strconv.Itoa(i) + `.example.com"}`)
		if _, err := approval.RequestApproval(ctx, st, newReq(runB, types.ApprovalEgressDomain, scope)); err != nil {
			t.Fatalf("seed run B: %v", err)
		}
	}
	st.rowsRead, st.listAllCalls = 0, 0
	scopeA := json.RawMessage(`{"host":"a.example.com"}`)
	first, err := approval.RequestApproval(ctx, st, newReq(runA, types.ApprovalEgressDomain, scopeA))
	if err != nil {
		t.Fatalf("raise A: %v", err)
	}
	again, err := approval.RequestApproval(ctx, st, newReq(runA, types.ApprovalEgressDomain, scopeA))
	if err != nil {
		t.Fatalf("re-raise A: %v", err)
	}
	if again.ID != first.ID {
		t.Fatalf("duplicate raise for run A returned %s, want the existing %s", again.ID, first.ID)
	}
	n, err := cancelForRunTotal(ctx, st, runA, "run_killed")
	if err != nil {
		t.Fatalf("cancel A: %v", err)
	}
	if n != 1 {
		t.Fatalf("cancel moved %d rows, want exactly run A's 1", n)
	}
	if st.listAllCalls != 0 {
		t.Fatalf("fleet-wide ListApprovals called %d times, want 0", st.listAllCalls)
	}
	// Run A's two raises read 0 then 1 row and the cancel read 1: none of B's 50.
	if st.rowsRead != 2 {
		t.Fatalf("rows read = %d, want 2 (run A's own only)", st.rowsRead)
	}
}

// TestDecide_ApprovalRuleRidesTheDecideRow: an approval rule's decision carries the rule id, version, digest and what
// matched in data.policy, and a person's decision carries no policy key at all.
func TestDecide_ApprovalRuleRidesTheDecideRow(t *testing.T) {
	ctx := context.Background()
	st := &fakeStore{}
	runID := uuid.New()
	ruleID := uuid.New()
	ap, _ := approval.RequestApproval(ctx, st, newReq(runID, types.ApprovalToolCall, json.RawMessage(`{"tool":"t"}`)))
	pm := &types.ApprovalPolicyMatch{RuleID: ruleID, RuleName: "ci-review", RuleVersion: 3, RuleDigest: "d",
		Matched: map[string]string{"repo": "org/repo", "tool": "t"}}
	if _, err := approval.Decide(ctx, st, ap.ID, types.ActorSystem, types.ApprovalDecision{
		State: types.ApprovalApproved, DecidedBy: "policy:" + ruleID.String(), Reason: "approval rule ci-review v3", Policy: pm,
	}); err != nil {
		t.Fatalf("decide: %v", err)
	}
	var data struct {
		Policy *types.ApprovalPolicyMatch `json:"policy"`
	}
	if err := json.Unmarshal(st.audit[0].Data, &data); err != nil || data.Policy == nil {
		t.Fatalf("approval.decide data %s carries no policy: %v", st.audit[0].Data, err)
	}
	if data.Policy.RuleID != ruleID || data.Policy.RuleVersion != 3 || data.Policy.Matched["tool"] != "t" {
		t.Fatalf("data.policy = %+v", data.Policy)
	}

	other, _ := approval.RequestApproval(ctx, st, newReq(runID, types.ApprovalToolCall, json.RawMessage(`{"tool":"u"}`)))
	if _, err := approval.Decide(ctx, st, other.ID, types.ActorHuman, types.ApprovalDecision{State: types.ApprovalApproved, DecidedBy: "alice"}); err != nil {
		t.Fatalf("decide: %v", err)
	}
	if strings.Contains(string(st.audit[1].Data), `"policy"`) {
		t.Fatalf("a person's decision carries a policy key: %s", st.audit[1].Data)
	}
}

// indexStore refuses a second PENDING row for one run, kind and stored scope bytes, as the pending
// index (migration 0213) does: jsonb_send keeps a number's spelling, so the key is the bytes.
type indexStore struct{ *fakeStore }

func (d indexStore) CreateApproval(ctx context.Context, a types.ApprovalRequest) (types.ApprovalRequest, error) {
	// The check and the append hold one lock, as the index makes them one step: two raises that both
	// checked before either appended would otherwise both land.
	d.mu.Lock()
	defer d.mu.Unlock()
	for _, existing := range d.records {
		if existing.State == types.ApprovalPending && existing.RunID == a.RunID &&
			existing.Kind == a.Kind && string(existing.RequestedScope) == string(a.RequestedScope) {
			return types.ApprovalRequest{}, types.ErrDuplicatePendingApproval
		}
	}
	if a.RequestedAt.IsZero() {
		a.RequestedAt = time.Now().UTC()
	}
	d.records = append(d.records, a)
	return a, nil
}

// barrierStore holds each raise's dedup read until every raise has read, so all of them reach the
// insert having seen no pending row.
type barrierStore struct {
	indexStore
	read   *sync.WaitGroup
	waited bool
}

func (b *barrierStore) ListPendingApprovalsForRuns(ctx context.Context, runIDs []uuid.UUID) ([]types.ApprovalRequest, error) {
	out, err := b.fakeStore.ListPendingApprovalsForRuns(ctx, runIDs)
	if !b.waited {
		b.waited = true
		b.read.Done()
		b.read.Wait()
	}
	return out, err
}

// Value-equal scopes that spell a number differently, raised together, leave one PENDING row: the
// insert carries one spelling per value, so the index refuses every raise but the first.
func TestRequestApproval_ValueEqualSpellingsRaceToOneRow(t *testing.T) {
	spellings := []string{"443", "443.0", "4.43e2", "4430e-1", "443.00", "44300E-2"}
	base := &fakeStore{}
	runID := uuid.New()
	var read sync.WaitGroup
	read.Add(len(spellings))
	ids := make([]uuid.UUID, len(spellings))
	errs := make([]error, len(spellings))
	var done sync.WaitGroup
	for i, n := range spellings {
		done.Add(1)
		go func() {
			defer done.Done()
			st := &barrierStore{indexStore: indexStore{base}, read: &read}
			scope := json.RawMessage(`{"host":"example.com","port":` + n + `}`)
			got, err := approval.RequestApproval(context.Background(), st, newReq(runID, types.ApprovalEgressDomain, scope))
			ids[i], errs[i] = got.ID, err
		}()
	}
	done.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("raise %d (%s): %v", i, spellings[i], err)
		}
		if ids[i] != ids[0] {
			t.Errorf("raise %d (%s) got approval %s, want %s: one question, one row", i, spellings[i], ids[i], ids[0])
		}
	}
	if n := len(base.records); n != 1 {
		t.Errorf("rows persisted = %d, want 1", n)
	}
	if got := string(base.records[0].RequestedScope); got != `{"host":"example.com","port":443}` {
		t.Errorf("stored scope = %s, want the canonical spelling", got)
	}
}

// A PENDING row stored before inserts were canonical still dedups a value-equal raise.
func TestRequestApproval_OldSpellingRowStillDedups(t *testing.T) {
	runID := uuid.New()
	old := types.ApprovalRequest{ID: uuid.New(), RunID: runID, Kind: types.ApprovalEgressDomain, State: types.ApprovalPending,
		RequestedScope: json.RawMessage(`{"port": 443.0, "host": "example.com"}`)}
	st := &fakeStore{records: []types.ApprovalRequest{old}}
	got, err := approval.RequestApproval(context.Background(), st,
		newReq(runID, types.ApprovalEgressDomain, json.RawMessage(`{"host":"example.com","port":443}`)))
	if err != nil {
		t.Fatalf("raise: %v", err)
	}
	if got.ID != old.ID || len(st.records) != 1 {
		t.Errorf("got %s with %d rows, want the old row %s and no new one", got.ID, len(st.records), old.ID)
	}
}

// Numbers that differ past float64's precision are different scopes: neither dedups to the other.
func TestRequestApproval_NumbersAreNotRoundedThroughFloat(t *testing.T) {
	st := &fakeStore{}
	runID := uuid.New()
	a, err := approval.RequestApproval(context.Background(), st,
		newReq(runID, types.ApprovalToolCall, json.RawMessage(`{"n":9007199254740993}`)))
	if err != nil {
		t.Fatalf("first raise: %v", err)
	}
	b, err := approval.RequestApproval(context.Background(), st,
		newReq(runID, types.ApprovalToolCall, json.RawMessage(`{"n":9007199254740992}`)))
	if err != nil {
		t.Fatalf("second raise: %v", err)
	}
	if a.ID == b.ID || len(st.records) != 2 {
		t.Errorf("two scopes one apart past float64 precision gave ids %s and %s and %d rows, want two of each", a.ID, b.ID, len(st.records))
	}
}

// Only numbers are respelled: a string that looks like one, and its escapes, are stored as written.
func TestRequestApproval_StoresOneSpellingPerNumber(t *testing.T) {
	for in, want := range map[string]string{
		`{"cmd":"echo 1.0 \"2.50\"","n":1.50}`:   `{"cmd":"echo 1.0 \"2.50\"","n":1.5}`,
		`[-0.0, 1e2, 0.0010, -12.5E1, 1e21]`:     `[0, 100, 0.001, -125, 1e21]`,
		`{"a":1E-25,"b":1000e-3}`:                `{"a":1e-25,"b":1}`,
		`{"big":123456789012345678901234567890}`: `{"big":123456789012345678901234567890}`,
	} {
		st := &fakeStore{}
		got, err := approval.RequestApproval(context.Background(), st, newReq(uuid.New(), types.ApprovalToolCall, json.RawMessage(in)))
		if err != nil {
			t.Fatalf("%s: %v", in, err)
		}
		if string(got.RequestedScope) != want {
			t.Errorf("%s stored as %s, want %s", in, got.RequestedScope, want)
		}
	}
}

// TestDecideAuditCarriesCallFields: a decision on an MCP call row names the
// tool, the server and the call hash at the top level of the audit row, so the
// chain from the request to the forwarded call joins without parsing the scope.
func TestDecideAuditCarriesCallFields(t *testing.T) {
	ctx := context.Background()
	st := &fakeStore{}
	scope := json.RawMessage(`{"tool":"mcp__jira__delete_issue","mcp_server":"jira","arguments":{"id":1},"call_sha256":"abc123"}`)
	ap, err := approval.RequestApproval(ctx, st, newReq(uuid.New(), types.ApprovalToolCall, scope))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := approval.Decide(ctx, st, ap.ID, types.ActorHuman, types.ApprovalDecision{
		State: types.ApprovalApproved, DecidedBy: "alice@example.com", Scope: types.ScopeOnce,
	}); err != nil {
		t.Fatalf("decide: %v", err)
	}
	var data map[string]any
	if err := json.Unmarshal(st.audit[0].Data, &data); err != nil {
		t.Fatalf("decode audit data: %v", err)
	}
	for k, want := range map[string]string{"tool": "mcp__jira__delete_issue", "mcp_server": "jira", "call_sha256": "abc123", "decision_scope": "once"} {
		if data[k] != want {
			t.Errorf("approval.decide data[%q] = %v, want %q", k, data[k], want)
		}
	}
	// A tool_call that is not an MCP call row gains none of the fields.
	ap2, _ := approval.RequestApproval(ctx, st, newReq(uuid.New(), types.ApprovalToolCall, json.RawMessage(`{"tool":"Bash","cmd":"ls"}`)))
	if _, err := approval.Decide(ctx, st, ap2.ID, types.ActorHuman, types.ApprovalDecision{State: types.ApprovalApproved, DecidedBy: "alice@example.com"}); err != nil {
		t.Fatal(err)
	}
	var data2 map[string]any
	_ = json.Unmarshal(st.audit[1].Data, &data2)
	for _, k := range []string{"tool", "mcp_server", "call_sha256"} {
		if _, has := data2[k]; has {
			t.Errorf("a plain tool_call decision carries %q", k)
		}
	}
}

// policyStore is a fake store with the three optional policy methods the raise gate and the poll use. It
// mirrors what the PG store answers: CreateApproval writes the raiser's stamp, the rejoin gates on stamp, state
// and policy_changed, and a stale row is closed (CANCELLED) and returned with the refusal.
type policyStore struct {
	*fakeStore
	stamp      types.ApprovalPolicyStamp // what the raiser in ctx enforces now
	stampErr   error                     // the gate's refusal, when set
	beforeJoin func(*policyStore)        // runs between the dedup list and the rejoin
	dupFirst   *types.ApprovalRequest    // a concurrent raiser's row, inserted just before the first create fails with 23505
	closed     int                       // rows ReconcilePolicyStale closed
	reconcile  bool                      // ReconcilePolicyStale closes a PolicyChanged row
}

func (p *policyStore) ApprovalPolicyStamp(context.Context, uuid.UUID, types.ApprovalKind) (types.ApprovalPolicyStamp, error) {
	return p.stamp, p.stampErr
}

func (p *policyStore) CreateApproval(ctx context.Context, a types.ApprovalRequest) (types.ApprovalRequest, error) {
	if p.dupFirst != nil {
		w := *p.dupFirst
		p.dupFirst = nil
		p.fakeStore.records = append(p.fakeStore.records, w)
		return types.ApprovalRequest{}, types.ErrDuplicatePendingApproval
	}
	a.PolicyGeneration, a.PolicyDigest, a.PolicyMCPServer = p.stamp.Generation, p.stamp.Digest, p.stamp.MCPServer
	return p.fakeStore.CreateApproval(ctx, a)
}

func (p *policyStore) ListPendingApprovalsForRuns(ctx context.Context, runIDs []uuid.UUID) ([]types.ApprovalRequest, error) {
	rows, err := p.fakeStore.ListPendingApprovalsForRuns(ctx, runIDs)
	if p.beforeJoin != nil && len(rows) > 0 {
		hook := p.beforeJoin
		p.beforeJoin = nil
		defer hook(p) // after the list has been read, before the rejoin
	}
	return rows, err
}

func (p *policyStore) StampApprovalRejoin(_ context.Context, id, runID uuid.UUID, kind types.ApprovalKind) (types.ApprovalRequest, bool, error) {
	if p.stampErr != nil {
		return types.ApprovalRequest{}, false, p.stampErr
	}
	for i, a := range p.records {
		if a.ID != id || a.RunID != runID || a.Kind != kind || a.State != types.ApprovalPending {
			continue
		}
		raised := types.ApprovalPolicyStamp{Generation: a.PolicyGeneration, Digest: a.PolicyDigest, MCPServer: a.PolicyMCPServer}
		if a.PolicyChanged {
			p.records[i].State, p.records[i].Reason = types.ApprovalCancelled, "policy_changed"
			return p.records[i], false, &types.ApprovalPolicyChangedError{RaisedGeneration: a.PolicyGeneration, CurrentGeneration: p.stamp.Generation}
		}
		if raised != p.stamp {
			return types.ApprovalRequest{}, false, nil
		}
		at := time.Now().UTC()
		p.records[i].LastRejoinedAt = &at
		return p.records[i], true, nil
	}
	return types.ApprovalRequest{}, false, nil
}

func (p *policyStore) ReconcilePolicyStale(_ context.Context, id, runID uuid.UUID, kind types.ApprovalKind) (types.ApprovalRequest, bool, error) {
	if p.stampErr != nil {
		return types.ApprovalRequest{}, false, p.stampErr
	}
	for i, a := range p.records {
		if a.ID == id && a.RunID == runID && a.Kind == kind {
			if p.reconcile && a.State == types.ApprovalPending && a.PolicyChanged {
				p.records[i].State, p.records[i].Reason = types.ApprovalCancelled, "policy_changed"
				p.closed++
				return p.records[i], true, nil
			}
			return a, false, nil
		}
	}
	return types.ApprovalRequest{}, false, types.ErrApprovalPolicyUnknown
}

var (
	_ approval.PolicyStamper    = (*policyStore)(nil)
	_ approval.RejoinStamper    = (*policyStore)(nil)
	_ approval.PolicyReconciler = (*policyStore)(nil)
)

// pendingRow puts a PENDING row of runID, stamped s, into st and returns it.
func pendingRow(st *fakeStore, runID uuid.UUID, scope json.RawMessage, s types.ApprovalPolicyStamp) types.ApprovalRequest {
	row := types.ApprovalRequest{
		ID: uuid.New(), RunID: runID, Kind: types.ApprovalEgressDomain, State: types.ApprovalPending, RequestedScope: scope,
		PolicyGeneration: s.Generation, PolicyDigest: s.Digest, PolicyMCPServer: s.MCPServer, RequestedAt: time.Now().UTC(),
	}
	st.records = append(st.records, row)
	return row
}

func cancelRows(st *fakeStore) []types.AuditEvent {
	var out []types.AuditEvent
	for _, ev := range st.audit {
		if ev.Action == "approval.cancel" {
			out = append(out, ev)
		}
	}
	return out
}

// P4: a raise joins a PENDING row only when its run, kind, scope and whole stamp match, the row is not stale, and the
// store's rejoin agrees. Every row of the design's table is a case.
func TestRequestApproval_PolicyStampDedup(t *testing.T) {
	scope := json.RawMessage(`{"host":"api.github.com","mode":"wait_for_review"}`)
	d1 := types.ApprovalPolicyStamp{Generation: 1, Digest: "d1"}
	d2 := types.ApprovalPolicyStamp{Generation: 2, Digest: "d2"}
	cases := []struct {
		name       string
		row        types.ApprovalPolicyStamp // the PENDING row's stamp
		changed    bool                      // the row is stale
		raiser     types.ApprovalPolicyStamp
		wantJoined bool // the answer is the existing row
		wantRows   int  // rows in the store afterwards
	}{
		{"same stamp, current", d1, false, d1, true, 1},
		{"stale row, raiser at a new generation", d1, true, d2, false, 2},
		{"stale row flagged policy_changed, same stamp", d1, true, d1, false, 2},
		{"mcp server A vs server B", types.ApprovalPolicyStamp{Digest: "m1", MCPServer: "srvA"}, false, types.ApprovalPolicyStamp{Digest: "m1", MCPServer: "srvB"}, false, 2},
		{"run stamp vs mcp stamp with equal digests", d1, false, types.ApprovalPolicyStamp{Digest: "d1", MCPServer: "srvA"}, false, 2},
		{"mcp stamp vs run stamp with equal digests", types.ApprovalPolicyStamp{Digest: "d1", MCPServer: "srvA"}, false, d1, false, 2},
		{"unstamped row, stamped raiser", types.ApprovalPolicyStamp{}, false, d1, false, 2},
		{"same digest, other generation", d1, false, types.ApprovalPolicyStamp{Generation: 2, Digest: "d1"}, false, 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := &policyStore{fakeStore: &fakeStore{}, stamp: tc.raiser}
			runID := uuid.New()
			row := pendingRow(st.fakeStore, runID, scope, tc.row)
			st.records[0].PolicyChanged = tc.changed
			got, err := approval.RequestApproval(context.Background(), st, newReq(runID, types.ApprovalEgressDomain, scope))
			if err != nil {
				t.Fatalf("raise: %v", err)
			}
			if (got.ID == row.ID) != tc.wantJoined {
				t.Fatalf("joined = %v, want %v (got %s, existing %s)", got.ID == row.ID, tc.wantJoined, got.ID, row.ID)
			}
			if len(st.records) != tc.wantRows {
				t.Fatalf("rows = %d, want %d", len(st.records), tc.wantRows)
			}
			if tc.wantJoined && got.LastRejoinedAt == nil {
				t.Fatal("a joined row was not rejoined through the store")
			}
			if !tc.wantJoined {
				want := types.ApprovalPolicyStamp{Generation: got.PolicyGeneration, Digest: got.PolicyDigest, MCPServer: got.PolicyMCPServer}
				if want != tc.raiser {
					t.Fatalf("new row stamp = %+v, want the raiser's %+v", want, tc.raiser)
				}
			}
		})
	}
}

// A caller's own stamp fields never survive: the store names the policy.
func TestRequestApproval_CallerStampIsIgnored(t *testing.T) {
	st := &policyStore{fakeStore: &fakeStore{}, stamp: types.ApprovalPolicyStamp{Generation: 3, Digest: "real"}}
	req := newReq(uuid.New(), types.ApprovalEgressDomain, json.RawMessage(`{"host":"a.example"}`))
	req.PolicyGeneration, req.PolicyDigest, req.PolicyMCPServer, req.PolicyChanged = 9, "forged", "srv", true
	got, err := approval.RequestApproval(context.Background(), st, req)
	if err != nil {
		t.Fatal(err)
	}
	if got.PolicyGeneration != 3 || got.PolicyDigest != "real" || got.PolicyMCPServer != "" || got.PolicyChanged {
		t.Fatalf("stamp = %d %q %q changed=%v, want the store's", got.PolicyGeneration, got.PolicyDigest, got.PolicyMCPServer, got.PolicyChanged)
	}
}

// A raiser that fails the gate joins nothing and inserts nothing, and the row it matches is untouched.
func TestRequestApproval_GateRefusalJoinsAndInsertsNothing(t *testing.T) {
	scope := json.RawMessage(`{"host":"api.github.com"}`)
	d1 := types.ApprovalPolicyStamp{Generation: 1, Digest: "d1"}
	st := &policyStore{fakeStore: &fakeStore{}, stamp: d1, stampErr: types.ErrApprovalPolicyUnknown}
	runID := uuid.New()
	row := pendingRow(st.fakeStore, runID, scope, d1)
	_, err := approval.RequestApproval(context.Background(), st, newReq(runID, types.ApprovalEgressDomain, scope))
	if !errors.Is(err, types.ErrApprovalPolicyUnknown) {
		t.Fatalf("err = %v, want ErrApprovalPolicyUnknown", err)
	}
	if len(st.records) != 1 || st.records[0].LastRejoinedAt != nil || st.records[0].State != types.ApprovalPending || st.records[0].ID != row.ID {
		t.Fatalf("the matching row was touched or a row was added: %+v", st.records)
	}
}

// An advance that lands between the list and the rejoin: the rejoin closes the row (one cancel row), and the raise
// inserts a new row under the new stamp.
func TestRequestApproval_AdvanceBetweenListAndRejoin(t *testing.T) {
	scope := json.RawMessage(`{"host":"api.github.com"}`)
	d1 := types.ApprovalPolicyStamp{Generation: 1, Digest: "d1"}
	d2 := types.ApprovalPolicyStamp{Generation: 2, Digest: "d2"}
	st := &policyStore{fakeStore: &fakeStore{}, stamp: d1}
	runID := uuid.New()
	old := pendingRow(st.fakeStore, runID, scope, d1)
	st.beforeJoin = func(p *policyStore) { p.stamp = d2; p.records[0].PolicyChanged = true }
	got, err := approval.RequestApproval(context.Background(), st, newReq(runID, types.ApprovalEgressDomain, scope))
	if err != nil {
		t.Fatalf("raise: %v", err)
	}
	if got.ID == old.ID || got.PolicyGeneration != 2 || got.PolicyDigest != "d2" || got.State != types.ApprovalPending {
		t.Fatalf("raise = %+v, want a new PENDING row under (2, d2)", got)
	}
	if st.records[0].State != types.ApprovalCancelled {
		t.Fatalf("old row state = %s, want CANCELLED", st.records[0].State)
	}
	cancels := cancelRows(st.fakeStore)
	if len(cancels) != 1 || cancels[0].Target != old.ID.String() || cancels[0].ActorType != types.ActorSystem {
		t.Fatalf("cancel rows = %+v, want exactly one for the old row", cancels)
	}
	var data map[string]any
	_ = json.Unmarshal(cancels[0].Data, &data)
	if data["reason"] != "policy_changed" || data["count"] != float64(1) || data["approval_id"] != old.ID.String() {
		t.Fatalf("cancel data = %v", data)
	}
	if byKind, _ := data["by_kind"].(map[string]any); byKind[string(types.ApprovalEgressDomain)] != float64(1) {
		t.Fatalf("by_kind = %v", data["by_kind"])
	}
}

// A row decided between the list and the rejoin is no longer PENDING: the raise inserts a fresh row.
func TestRequestApproval_DecidedBetweenListAndRejoin(t *testing.T) {
	scope := json.RawMessage(`{"host":"api.github.com"}`)
	d1 := types.ApprovalPolicyStamp{Generation: 1, Digest: "d1"}
	st := &policyStore{fakeStore: &fakeStore{}, stamp: d1}
	runID := uuid.New()
	old := pendingRow(st.fakeStore, runID, scope, d1)
	st.beforeJoin = func(p *policyStore) { p.records[0].State = types.ApprovalApproved }
	got, err := approval.RequestApproval(context.Background(), st, newReq(runID, types.ApprovalEgressDomain, scope))
	if err != nil {
		t.Fatalf("raise: %v", err)
	}
	if got.ID == old.ID || got.State != types.ApprovalPending || len(st.records) != 2 {
		t.Fatalf("raise = %+v with %d rows, want a new PENDING row", got, len(st.records))
	}
	if n := len(cancelRows(st.fakeStore)); n != 0 {
		t.Fatalf("a decided row wrote %d cancel rows", n)
	}
}

// A concurrent raise wins the insert (23505): the winner is joined through the rejoin. When the rejoin closes the
// winner as stale, the raise returns the create error, as today.
func TestRequestApproval_RacedInsertJoinsThroughTheRejoin(t *testing.T) {
	scope := json.RawMessage(`{"host":"api.github.com"}`)
	d1 := types.ApprovalPolicyStamp{Generation: 1, Digest: "d1"}
	for _, stale := range []bool{false, true} {
		st := &policyStore{fakeStore: &fakeStore{}, stamp: d1}
		runID := uuid.New()
		winner := types.ApprovalRequest{
			ID: uuid.New(), RunID: runID, Kind: types.ApprovalEgressDomain, State: types.ApprovalPending,
			RequestedScope: scope, PolicyGeneration: 1, PolicyDigest: "d1",
		}
		st.dupFirst = &winner
		if stale { // current when the re-read lists it, stale by the time the rejoin runs
			st.beforeJoin = func(p *policyStore) { p.records[0].PolicyChanged = true }
		}
		got, err := approval.RequestApproval(context.Background(), st, newReq(runID, types.ApprovalEgressDomain, scope))
		if !stale {
			if err != nil || got.ID != winner.ID || got.LastRejoinedAt == nil {
				t.Fatalf("current winner: %+v, %v; want the winner, rejoined", got, err)
			}
			continue
		}
		if err == nil || !errors.Is(err, types.ErrDuplicatePendingApproval) || got.ID != uuid.Nil {
			t.Fatalf("stale winner: %+v, %v; want the create error", got, err)
		}
		if n := len(cancelRows(st.fakeStore)); n != 1 {
			t.Fatalf("stale winner wrote %d cancel rows, want 1", n)
		}
	}
}

// A store with the rejoin but no gate (an older fake) dedups on the zero stamp, and one with neither as today.
func TestRequestApproval_StoreWithoutPolicyMethodsDedupsAsToday(t *testing.T) {
	scope := json.RawMessage(`{"host":"api.github.com"}`)
	for _, st := range []approval.Store{&fakeStore{}, rejoinStore{&fakeStore{}}} {
		runID := uuid.New()
		first, err := approval.RequestApproval(context.Background(), st, newReq(runID, types.ApprovalEgressDomain, scope))
		if err != nil {
			t.Fatal(err)
		}
		second, err := approval.RequestApproval(context.Background(), st, newReq(runID, types.ApprovalEgressDomain, scope))
		if err != nil || second.ID != first.ID {
			t.Fatalf("second raise = %+v, %v; want the first row", second, err)
		}
	}
}

// Rejoin returns the store's error with the row, and a policy_changed close writes the cancel row.
func TestRejoin_PolicyErrors(t *testing.T) {
	scope := json.RawMessage(`{"host":"api.github.com"}`)
	d1 := types.ApprovalPolicyStamp{Generation: 1, Digest: "d1"}
	ctx := context.Background()
	runID := uuid.New()

	st := &policyStore{fakeStore: &fakeStore{}, stamp: types.ApprovalPolicyStamp{Generation: 2, Digest: "d2"}}
	row := pendingRow(st.fakeStore, runID, scope, d1)
	st.records[0].PolicyChanged = true
	got, ok, err := approval.Rejoin(ctx, st, row.ID, runID, types.ApprovalEgressDomain)
	if ok || !errors.Is(err, types.ErrApprovalPolicyChanged) || got.ID != row.ID || got.State != types.ApprovalCancelled {
		t.Fatalf("Rejoin = %+v, %v, %v; want the closed row, false, ErrApprovalPolicyChanged", got, ok, err)
	}
	var changed *types.ApprovalPolicyChangedError
	if !errors.As(err, &changed) {
		t.Fatal("the refusal does not unwrap to *ApprovalPolicyChangedError")
	}
	if n := len(cancelRows(st.fakeStore)); n != 1 {
		t.Fatalf("cancel rows = %d, want 1", n)
	}

	st2 := &policyStore{fakeStore: &fakeStore{}, stamp: d1, stampErr: types.ErrApprovalPolicyUnknown}
	row2 := pendingRow(st2.fakeStore, runID, scope, d1)
	if _, ok, err := approval.Rejoin(ctx, st2, row2.ID, runID, types.ApprovalEgressDomain); ok || !errors.Is(err, types.ErrApprovalPolicyUnknown) {
		t.Fatalf("Rejoin = %v, %v; want false, ErrApprovalPolicyUnknown", ok, err)
	}
	if n := len(cancelRows(st2.fakeStore)); n != 0 {
		t.Fatalf("a gate refusal wrote %d cancel rows", n)
	}
}

// ReconcilePolicyStale: a close writes one cancel row; a row an abandon made current again writes none; the gate's
// error is returned; a store without the method gives the row back.
func TestReconcilePolicyStale(t *testing.T) {
	scope := json.RawMessage(`{"host":"api.github.com"}`)
	d1 := types.ApprovalPolicyStamp{Generation: 1, Digest: "d1"}
	ctx := context.Background()
	runID := uuid.New()

	st := &policyStore{fakeStore: &fakeStore{}, stamp: d1, reconcile: true}
	row := pendingRow(st.fakeStore, runID, scope, d1)
	st.records[0].PolicyChanged = true
	got, err := approval.ReconcilePolicyStale(ctx, st, row)
	if err != nil || got.State != types.ApprovalCancelled || got.ID != row.ID || st.closed != 1 {
		t.Fatalf("close = %+v, %v (closed %d)", got, err, st.closed)
	}
	if n := len(cancelRows(st.fakeStore)); n != 1 {
		t.Fatalf("cancel rows = %d, want 1", n)
	}

	st2 := &policyStore{fakeStore: &fakeStore{}, stamp: d1, reconcile: true}
	row2 := pendingRow(st2.fakeStore, runID, scope, d1) // current again: PolicyChanged false
	got, err = approval.ReconcilePolicyStale(ctx, st2, row2)
	if err != nil || got.State != types.ApprovalPending || len(cancelRows(st2.fakeStore)) != 0 {
		t.Fatalf("an open row: %+v, %v, %d cancel rows", got, err, len(cancelRows(st2.fakeStore)))
	}

	st3 := &policyStore{fakeStore: &fakeStore{}, stamp: d1, stampErr: types.ErrApprovalPolicyUnknown, reconcile: true}
	row3 := pendingRow(st3.fakeStore, runID, scope, d1)
	if _, err := approval.ReconcilePolicyStale(ctx, st3, row3); !errors.Is(err, types.ErrApprovalPolicyUnknown) {
		t.Fatalf("err = %v, want ErrApprovalPolicyUnknown", err)
	}

	plain := &fakeStore{}
	if got, err := approval.ReconcilePolicyStale(ctx, plain, row); err != nil || got.ID != row.ID || len(plain.audit) != 0 {
		t.Fatalf("a store without the method: %+v, %v", got, err)
	}
}

// decideData decides ap APPROVED through st and returns the decide row's data.
func decideData(t *testing.T, st *fakeStore, ap types.ApprovalRequest) map[string]any {
	t.Helper()
	if _, err := approval.Decide(context.Background(), st, ap.ID, types.ActorHuman, types.ApprovalDecision{State: types.ApprovalApproved, DecidedBy: "alice"}); err != nil {
		t.Fatalf("decide: %v", err)
	}
	var data map[string]any
	if err := json.Unmarshal(st.audit[len(st.audit)-1].Data, &data); err != nil {
		t.Fatal(err)
	}
	return data
}

// The decide row names the policy the row was raised under: a run stamp, an MCP stamp, and nothing for an
// unstamped or exempt row.
func TestDecide_RaisedPolicyKeys(t *testing.T) {
	scope := json.RawMessage(`{"host":"api.github.com"}`)
	cases := []struct {
		name      string
		stamp     types.ApprovalPolicyStamp
		wantKeys  bool
		wantGen   float64
		wantDig   string
		wantMCP   string
		wantMCPIn bool
	}{
		{"run stamp", types.ApprovalPolicyStamp{Generation: 2, Digest: "d2"}, true, 2, "d2", "", false},
		{"mcp stamp", types.ApprovalPolicyStamp{Digest: "m1", MCPServer: "srvA"}, true, 0, "m1", "srvA", true},
		{"unstamped", types.ApprovalPolicyStamp{}, false, 0, "", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := &fakeStore{}
			ap := pendingRow(st, uuid.New(), scope, tc.stamp)
			data := decideData(t, st, ap)
			gen, hasGen := data["raised_policy_generation"]
			dig, hasDig := data["raised_policy_digest"]
			srv, hasSrv := data["raised_policy_mcp_server"]
			if hasGen != tc.wantKeys || hasDig != tc.wantKeys || hasSrv != tc.wantMCPIn {
				t.Fatalf("keys gen=%v digest=%v mcp=%v in %v", hasGen, hasDig, hasSrv, data)
			}
			if tc.wantKeys && (gen != tc.wantGen || dig != tc.wantDig) {
				t.Fatalf("raised = %v %v, want %v %q", gen, dig, tc.wantGen, tc.wantDig)
			}
			if tc.wantMCPIn && srv != tc.wantMCP {
				t.Fatalf("raised_policy_mcp_server = %v", srv)
			}
		})
	}
}

// The host arm names every Exact field of an approve_each hold, and none on an ordinary hold.
func TestDecide_HostCallAuditNamesTheExactRequest(t *testing.T) {
	exact := &types.HostExactCall{
		Scheme: "https", Port: 443, Instance: strings.Repeat("a", 32), QuerySHA256: "q", QueryBytes: 3, MediaType: "application/json",
		ContentTypeSHA256: "ct", ContentTypeBytes: 16, ContentEncoding: "gzip", BodySHA256: "b", BodyBytes: 7,
	}
	for _, withExact := range []bool{true, false} {
		scope := types.HostCallScope{Host: "api.example.com", Method: "POST", Path: "/v1", CallSHA256: "abc"}
		if withExact {
			scope.Exact = exact
		}
		raw, _ := json.Marshal(scope)
		st := &fakeStore{}
		ap := pendingRow(st, uuid.New(), raw, types.ApprovalPolicyStamp{Generation: 1, Digest: "d1"})
		st.records[0].Kind = types.ApprovalToolCall
		data := decideData(t, st, ap)
		want := map[string]any{
			"scheme": "https", "port": float64(443), "instance": exact.Instance, "query_sha256": "q", "query_bytes": float64(3),
			"media_type": "application/json", "content_type_sha256": "ct", "content_type_bytes": float64(16),
			"content_encoding": "gzip", "body_sha256": "b", "body_bytes": float64(7),
		}
		for k, v := range want {
			got, has := data[k]
			if has != withExact || (withExact && got != v) {
				t.Errorf("exact=%v: data[%q] = %v (present %v), want %v", withExact, k, got, has, v)
			}
		}
		if data["host"] != "api.example.com" || data["call_sha256"] != "abc" {
			t.Errorf("host fields lost: %v", data)
		}
	}
}

// A decision the store refuses for a changed policy writes the failure row and the cancel row, and returns the error.
// The raised server key comes from the row's own stamp: a legacy labelled MCP hold never recorded one.
func TestDecide_PolicyChangedWritesFailureAndCancelRows(t *testing.T) {
	scope := json.RawMessage(`{"host":"api.github.com"}`)
	cases := []struct {
		name       string
		stamp      types.ApprovalPolicyStamp // the row's stamp
		mcp        string                    // the refusal's subject
		wantRaised bool                      // raised_policy_mcp_server present
		wantCur    string                    // current_policy_mcp_server, "" for absent
	}{
		{"run", types.ApprovalPolicyStamp{Generation: 1, Digest: "d1"}, "", false, ""},
		{"stamped mcp", types.ApprovalPolicyStamp{Digest: "m1", MCPServer: "srvA"}, "srvA", true, "srvA"},
		{"legacy labelled mcp hold", types.ApprovalPolicyStamp{}, "files", false, "files"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := &fakeStore{}
			row := pendingRow(st, uuid.New(), scope, tc.stamp)
			closed := row
			closed.State = types.ApprovalCancelled
			refusal := &types.ApprovalPolicyChangedError{
				RaisedGeneration: tc.stamp.Generation, RaisedDigest: tc.stamp.Digest, MCPServer: tc.mcp, CurrentDigest: "now",
			}
			if tc.mcp == "" {
				refusal.CurrentGeneration = 2
			}
			dec := &decideRefuser{fakeStore: st, row: closed, err: refusal}
			_, err := approval.Decide(context.Background(), dec, row.ID, types.ActorHuman, types.ApprovalDecision{State: types.ApprovalApproved, DecidedBy: "alice"})
			var got *types.ApprovalPolicyChangedError
			if !errors.Is(err, types.ErrApprovalPolicyChanged) || !errors.As(err, &got) || got != refusal {
				t.Fatalf("err = %v, want the refusal", err)
			}
			if len(st.audit) != 2 || st.audit[0].Action != "approval.decide" || st.audit[0].Outcome != "failure" || st.audit[1].Action != "approval.cancel" {
				t.Fatalf("audit rows = %+v, want a decide failure then exactly one cancel", st.audit)
			}
			var data map[string]any
			_ = json.Unmarshal(st.audit[0].Data, &data)
			for k, want := range map[string]any{
				"approval_id": row.ID.String(), "decision": "APPROVED", "error": "approval_policy_changed",
				"raised_policy_generation": float64(tc.stamp.Generation), "raised_policy_digest": tc.stamp.Digest,
				"current_policy_generation": float64(refusal.CurrentGeneration), "current_policy_digest": "now",
			} {
				if data[k] != want {
					t.Errorf("failure data[%q] = %v, want %v", k, data[k], want)
				}
			}
			raised, hasRaised := data["raised_policy_mcp_server"]
			cur, hasCur := data["current_policy_mcp_server"]
			if hasRaised != tc.wantRaised || (hasRaised && raised != tc.stamp.MCPServer) {
				t.Errorf("raised_policy_mcp_server = %v (present %v), want present %v", raised, hasRaised, tc.wantRaised)
			}
			if hasCur != (tc.wantCur != "") || (hasCur && cur != tc.wantCur) {
				t.Errorf("current_policy_mcp_server = %v (present %v), want %q", cur, hasCur, tc.wantCur)
			}
			if st.audit[0].Actor != "alice" || st.audit[0].ActorType != types.ActorHuman || st.audit[1].Target != row.ID.String() {
				t.Errorf("rows = %+v", st.audit)
			}
			if n := len(cancelRows(st)); n != 1 {
				t.Errorf("cancel rows = %d, want 1", n)
			}
		})
	}
}

// decideRefuser answers every decision with the fence's refusal and the closed row.
type decideRefuser struct {
	*fakeStore
	row types.ApprovalRequest
	err error
}

func (d *decideRefuser) DecideApproval(context.Context, uuid.UUID, types.ApprovalDecision) (types.ApprovalRequest, error) {
	return d.row, d.err
}

// stampOnlyStore has the gate but no rejoin, so the dedup's own stamp match is the only thing that can refuse a join.
type stampOnlyStore struct {
	*fakeStore
	stamp types.ApprovalPolicyStamp
}

func (s stampOnlyStore) ApprovalPolicyStamp(context.Context, uuid.UUID, types.ApprovalKind) (types.ApprovalPolicyStamp, error) {
	return s.stamp, nil
}

func (s stampOnlyStore) CreateApproval(ctx context.Context, a types.ApprovalRequest) (types.ApprovalRequest, error) {
	a.PolicyGeneration, a.PolicyDigest, a.PolicyMCPServer = s.stamp.Generation, s.stamp.Digest, s.stamp.MCPServer
	return s.fakeStore.CreateApproval(ctx, a)
}

// findPendingDup's own predicate: run, kind, scope, not stale, and each of the three stamp fields. Each row changes
// one field from a matching pair, so a missing comparison fails exactly its row.
func TestRequestApproval_DedupComparesEveryStampField(t *testing.T) {
	scope := json.RawMessage(`{"host":"api.github.com"}`)
	base := types.ApprovalPolicyStamp{Generation: 1, Digest: "d1", MCPServer: "srvA"}
	cases := []struct {
		name    string
		row     types.ApprovalPolicyStamp
		changed bool
		want    bool // joined
	}{
		{"identical", base, false, true},
		{"generation differs", types.ApprovalPolicyStamp{Generation: 2, Digest: "d1", MCPServer: "srvA"}, false, false},
		{"digest differs", types.ApprovalPolicyStamp{Generation: 1, Digest: "d2", MCPServer: "srvA"}, false, false},
		{"mcp server differs", types.ApprovalPolicyStamp{Generation: 1, Digest: "d1", MCPServer: "srvB"}, false, false},
		{"mcp server absent on the row", types.ApprovalPolicyStamp{Generation: 1, Digest: "d1"}, false, false},
		{"identical but stale", base, true, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := stampOnlyStore{fakeStore: &fakeStore{}, stamp: base}
			runID := uuid.New()
			row := pendingRow(st.fakeStore, runID, scope, tc.row)
			st.records[0].PolicyChanged = tc.changed
			got, err := approval.RequestApproval(context.Background(), st, newReq(runID, types.ApprovalEgressDomain, scope))
			if err != nil {
				t.Fatal(err)
			}
			if joined := got.ID == row.ID; joined != tc.want {
				t.Fatalf("joined = %v, want %v", joined, tc.want)
			}
		})
	}
}
