// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/identity"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

var (
	_ store.RunLeaser     = (*leaseStore)(nil)
	_ store.ForcedStopper = (*leaseStore)(nil)
)

// leaseStore is dispatchTestStore plus store.RunLeaser, with the PG
// conditions of MarkRunEnded and MarkRunEndingSoon.
type leaseStore struct {
	*dispatchTestStore
	warnFor *time.Time
	warnSec int
	// The owner re-check's reads (run_owner_authority.go): capability rows and
	// switches, the site config and the run's credential grants.
	caps       []types.CapabilityGrant
	enf        map[string]bool
	site       types.SiteConfig
	siteErr    error
	credGrants []types.CredentialGrant
	// credGrantsErr, when set, fails ListGrantsByRun with it.
	credGrantsErr error
	casErr        error // returned once by UpdateRunStateIf or StopKeptRunIf
	grantsErr     error // ListCapabilityGrants fails closed with this, never an implicit allow
	restricted    map[string]map[string]bool
	// beforeSetEnd, when set, runs at the top of SetRunEndAndWait.
	beforeSetEnd func()
	// agentStopped is what MarkRunAgentStopped recorded (agent_stopped_at).
	agentStopped bool
	// forcedAt is the forced stop's mark (forced_stop_at), zero while unmarked.
	forcedAt time.Time
}

func (s *leaseStore) ListCapabilityRestrictions(context.Context) (map[string]map[string]bool, error) {
	if s.restricted == nil {
		return map[string]map[string]bool{}, nil
	}
	return s.restricted, nil
}

func (s *leaseStore) ListCapabilityGrants(context.Context) ([]types.CapabilityGrant, error) {
	if s.grantsErr != nil {
		return nil, s.grantsErr
	}
	return slices.Clone(s.caps), nil
}

func (s *leaseStore) ListCapabilityGrantsFor(ctx context.Context, users, groups []string, userType string) ([]types.CapabilityGrant, error) {
	return (&capStore{grants: s.caps}).ListCapabilityGrantsFor(ctx, users, groups, userType)
}

func (s *leaseStore) ListGroupDenyGrants(ctx context.Context, kind string) ([]types.CapabilityGrant, error) {
	return (&capStore{grants: s.caps}).ListGroupDenyGrants(ctx, kind)
}

func (s *leaseStore) GetCapabilityEnforcement(context.Context) (map[string]bool, error) {
	return maps.Clone(s.enf), nil
}

func (s *leaseStore) GetSiteConfig(context.Context) (types.SiteConfig, error) {
	return s.site, s.siteErr
}

func (s *leaseStore) ListGrantsByRun(context.Context, uuid.UUID) ([]types.CredentialGrant, error) {
	return s.credGrants, s.credGrantsErr
}

// UpdateRunStateIf's own casErr branch is currently unexercised: the one test
// that sets casErr (TestRunLease_AFailedEndIsRevokedOnReassert) drives it
// through stopKeptRun, which now calls StopKeptRunIf (F04), not this method.
// Left in place, one-shot and shared with StopKeptRunIf's own check below, for
// a future test that fails a kill or completion-watcher CAS on this fixture.
func (s *leaseStore) UpdateRunStateIf(ctx context.Context, id uuid.UUID, from, to types.RunState) (bool, error) {
	s.mu.Lock()
	err := s.casErr
	s.casErr = nil
	s.mu.Unlock()
	if err != nil {
		return false, err
	}
	return s.dispatchTestStore.UpdateRunStateIf(ctx, id, from, to)
}

func (s *leaseStore) ListLeasedRuns(ctx context.Context) ([]types.AgentRun, error) {
	run, _ := s.GetRun(ctx, s.run.ID)
	if run.State != types.RunRunning || (run.EndsAt == nil && run.LostAt == nil) {
		return nil, nil
	}
	return []types.AgentRun{run}, nil
}

func (s *leaseStore) MarkRunEnded(_ context.Context, _ uuid.UUID, now time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != types.RunRunning || s.run.LostAt != nil || s.run.EndsAt == nil || s.run.EndsAt.After(now) {
		return false, nil
	}
	s.run.LostAt, s.run.LostReason = &now, types.LostEnded
	return true, nil
}

func (s *leaseStore) MarkRunEndingSoon(_ context.Context, _ uuid.UUID, endsAt time.Time, sec int) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.run.EndsAt == nil || !s.run.EndsAt.Equal(endsAt) || s.run.LostAt != nil {
		return false, nil
	}
	if s.warnFor != nil && s.warnFor.Equal(endsAt) && s.warnSec <= sec {
		return false, nil
	}
	s.warnFor, s.warnSec = &endsAt, sec
	return true, nil
}

// SetRunEndAndWait mirrors the PG predicate, EndedKept and the limits compare
// included. beforeSetEnd runs first, outside the lock: what lands between the
// handler's decision and this write.
func (s *leaseStore) SetRunEndAndWait(_ context.Context, _ uuid.UUID, fromLimits types.RunLimits, fromEnd *time.Time, fromWait int, toEnd *time.Time, toWait int, ended *store.EndedKept) (bool, error) {
	if s.beforeSetEnd != nil {
		s.beforeSetEnd()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	keptOK := s.run.LostReason != types.LostEnded
	if ended != nil {
		keptOK = !keptOK && s.run.LostAt.Equal(ended.LostAt) && s.run.LostAt.After(ended.KeptAfter)
	}
	if !sameEnd(fromEnd, s.run.EndsAt) || fromWait != s.run.WaitBudgetSec || fromLimits != s.run.RunLimits ||
		!keptOK || s.state.IsTerminal() {
		return false, nil
	}
	if !sameEnd(toEnd, s.run.EndsAt) {
		s.run.EndTightenedAt = nil
	}
	s.run.EndsAt, s.run.WaitBudgetSec = toEnd, toWait
	return true, nil
}

// StopKeptRunIf mirrors the PG predicate (F04): RUNNING plus the EXACT
// lostAt/lostReason/endsAt the caller read, all compared together. A stale
// sweep row whose mark or deadline no longer matches the row's current one
// must no-op, never win the destructive terminal transition.
func (s *leaseStore) StopKeptRunIf(_ context.Context, _ uuid.UUID, to types.RunState, lostAt *time.Time, lostReason types.LostReason, endsAt *time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.casErr; err != nil {
		s.casErr = nil
		return false, err
	}
	sameLostAt := (lostAt == nil) == (s.run.LostAt == nil) && (lostAt == nil || lostAt.Equal(*s.run.LostAt))
	sameEndsAt := (endsAt == nil) == (s.run.EndsAt == nil) && (endsAt == nil || endsAt.Equal(*s.run.EndsAt))
	if s.state != types.RunRunning || !sameLostAt || s.run.LostReason != lostReason || !sameEndsAt {
		return false, nil
	}
	s.state = to
	return true, nil
}

// StopKeptRunForcedIf is StopKeptRunIf that also records the forced stop's mark, in the same step
// (store.ForcedStopper), held off on the fake database's clock as the statement is; ListForcedStops and
// ClearForcedStop read and clear it.
func (s *leaseStore) StopKeptRunForcedIf(ctx context.Context, id uuid.UUID, to types.RunState, lostAt *time.Time, lostReason types.LostReason, endsAt *time.Time, fromLostAt bool, after time.Duration) (time.Time, bool, error) {
	s.mu.Lock()
	past := keptHoldOffPassedAt(s.run, fromLostAt, after, s.clockNow())
	s.mu.Unlock()
	if !past {
		return time.Time{}, false, nil
	}
	applied, err := s.StopKeptRunIf(ctx, id, to, lostAt, lostReason, endsAt)
	if err != nil || !applied {
		return time.Time{}, false, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.forcedAt = time.Now()
	return s.forcedAt, true, nil
}

func (s *leaseStore) ListForcedStops(context.Context) ([]store.ForcedStop, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.forcedAt.IsZero() {
		return nil, nil
	}
	return []store.ForcedStop{{RunID: s.run.ID, At: s.forcedAt}}, nil
}

func (s *leaseStore) ClearForcedStop(_ context.Context, _ uuid.UUID, stamp time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.forcedAt.Equal(stamp) {
		return false, nil
	}
	s.forcedAt = time.Time{}
	return true, nil
}

// SetRunContainmentError / ClearRunContainmentError mirror the PG conditions
// (#1060): set only on a RUNNING kept run, keeping the first failure's time;
// clear reports whether it cleared a recorded error.
func (s *leaseStore) SetRunContainmentError(_ context.Context, _ uuid.UUID, msg string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != types.RunRunning || s.run.LostAt == nil {
		return nil
	}
	s.run.ContainmentError = msg
	if s.run.ContainmentErrorAt == nil {
		now := s.clockNow() // the statement stamps the database's now()
		s.run.ContainmentErrorAt = &now
	}
	return nil
}

// MarkRunAgentStopped mirrors the PG condition: a RUNNING run still carrying that outage mark.
func (s *leaseStore) MarkRunAgentStopped(_ context.Context, _ uuid.UUID, lostAt time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state == types.RunRunning && s.run.LostAt != nil && s.run.LostAt.Equal(lostAt) && s.run.LostReason == types.LostOutage {
		s.agentStopped = true
	}
	return nil
}

func (s *leaseStore) ClearRunContainmentError(context.Context, uuid.UUID) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.run.ContainmentError == "" {
		return false, nil
	}
	s.run.ContainmentError, s.run.ContainmentErrorAt = "", nil
	return true, nil
}

func (s *leaseStore) containmentError() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.run.ContainmentError
}

func (s *leaseStore) setEnd(endsAt time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.run.EndsAt = &endsAt
}

func (s *leaseStore) lost() (*time.Time, types.LostReason) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.run.LostAt, s.run.LostReason
}

// leaseRunner is finalizeTailRunner that can also keep an ended sandbox.
type leaseRunner struct {
	*finalizeTailRunner
	endErr error
	ends   []string
}

func (r *leaseRunner) EndSandbox(_ context.Context, ref string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ends = append(r.ends, ref)
	return r.endErr
}

func (r *leaseRunner) endCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.ends)
}

// countingIdentity counts run-identity revocations: the end keeps the run
// identity, every teardown revokes it.
type countingIdentity struct {
	identity.Provider
	mu      sync.Mutex
	revokes int
}

func (c *countingIdentity) RevokeRun(ctx context.Context, runID uuid.UUID) error {
	c.mu.Lock()
	c.revokes++
	c.mu.Unlock()
	return c.Provider.RevokeRun(ctx, runID)
}

// RevokeJTI forwards to the wrapped provider (O2): countingIdentity embeds
// identity.Provider, whose four-method interface does not carry RevokeJTI, so
// without this passthrough a revive under this fixture would silently skip
// revoking the retiring token — the jtiRevoker assertion in run_revive_tokens.go
// would just fail closed-but-quiet, not error.
func (c *countingIdentity) RevokeJTI(ctx context.Context, jti string, runID uuid.UUID) error {
	jr, ok := c.Provider.(jtiRevoker)
	if !ok {
		return nil
	}
	return jr.RevokeJTI(ctx, jti, runID)
}

func (c *countingIdentity) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.revokes
}

func (b *raceBroker) count(runID uuid.UUID) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.n[runID]
}

type leaseFixture struct {
	srv   *Server
	st    *leaseStore
	rn    *leaseRunner
	brk   *raceBroker
	idp   *countingIdentity
	fa    *fakeApprovals
	audit *syncAudit
	run   types.AgentRun
	now   time.Time
}

// newLeaseFixture is one RUNNING run with a sandbox, created 30 days ago, whose
// end is endsIn from the fixture's clock, and one PENDING approval.
func newLeaseFixture(t *testing.T, endsIn time.Duration) *leaseFixture {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Second)
	run := newFinalizeRun()
	run.SandboxRef = "ref-lease"
	run.CreatedAt = now.Add(-30 * 24 * time.Hour)
	endsAt := now.Add(endsIn)
	run.EndsAt = &endsAt
	f := &leaseFixture{
		st:    &leaseStore{dispatchTestStore: &dispatchTestStore{run: run, state: types.RunRunning}},
		rn:    &leaseRunner{finalizeTailRunner: &finalizeTailRunner{fakeRunner: &fakeRunner{}}},
		brk:   &raceBroker{},
		fa:    newFakeApprovals(),
		audit: &syncAudit{},
		run:   run,
		now:   now,
	}
	f.srv = newFinalizeTailServer(t, f.st.dispatchTestStore, f.brk, f.rn, f.audit)
	f.srv.cfg.Store = f.st
	f.srv.cfg.Approvals = f.fa
	f.srv.cfg.EndedRunGrace = 7 * 24 * time.Hour
	f.srv.cfg.Now = func() time.Time { return f.now }
	f.st.dbNow = func() time.Time { return f.now } // the fake database keeps the time the fixture sets unless a test skews it
	f.idp = &countingIdentity{Provider: f.srv.cfg.Identity}
	f.srv.cfg.Identity = f.idp
	seedPendingApproval(t, f.fa, run.ID)
	return f
}

func (f *leaseFixture) sweep(t *testing.T) {
	t.Helper()
	if err := f.srv.sweepRunLeases(context.Background()); err != nil {
		t.Fatalf("sweepRunLeases: %v", err)
	}
}

func leaseAuditData(t *testing.T, ev types.AuditEvent) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(ev.Data, &m); err != nil {
		t.Fatalf("audit data: %v", err)
	}
	return m
}

// TestRunLease_EndStopsAndKeepsTheRun: at its end a run is marked ended, its
// PENDING approvals cancelled as run_ended, its broker credentials revoked and
// its sandbox ended (agent stopped, proxy removed) — but it is NOT torn down,
// stays RUNNING, and keeps its run identity. run.ended is audited once; a
// second pass only re-asserts the stop.
func TestRunLease_EndStopsAndKeepsTheRun(t *testing.T) {
	f := newLeaseFixture(t, -time.Minute)
	f.sweep(t)

	if lostAt, reason := f.st.lost(); lostAt == nil || reason != types.LostEnded {
		t.Fatalf("lost = %v %q, want the run marked ended", lostAt, reason)
	}
	if got := f.st.State(); got != types.RunRunning {
		t.Errorf("state = %s, want RUNNING — an ended run is kept, not terminal", got)
	}
	if f.rn.endCount() != 1 || f.rn.stopCount() != 0 {
		t.Errorf("EndSandbox = %d, StopSandbox = %d; want 1 and 0 — the files must survive the end",
			f.rn.endCount(), f.rn.stopCount())
	}
	if f.brk.count(f.run.ID) != 1 {
		t.Errorf("broker revocations = %d, want 1", f.brk.count(f.run.ID))
	}
	if f.idp.count() != 0 {
		t.Errorf("identity revocations = %d, want 0 — a kept run keeps its identity for revive", f.idp.count())
	}
	calls := f.fa.cancelledCalls()
	if len(calls) != 1 || calls[0].Reason != "run_ended" {
		t.Errorf("approval cancels = %+v, want one with reason run_ended", calls)
	}
	ended := f.audit.eventsFor(f.run.ID, "run.ended")
	if len(ended) != 1 || ended[0].Outcome != "success" || leaseAuditData(t, ended[0])["kept"] != true {
		t.Fatalf("run.ended events = %+v, want one success with kept:true", ended)
	}

	f.now = f.now.Add(time.Minute)
	f.sweep(t)
	if len(f.audit.eventsFor(f.run.ID, "run.ended")) != 1 {
		t.Error("a second pass audited run.ended again")
	}
	if f.rn.endCount() != 2 || f.rn.stopCount() != 0 || f.st.State() != types.RunRunning {
		t.Errorf("second pass: EndSandbox = %d, StopSandbox = %d, state %s; want the stop re-asserted and the run still kept",
			f.rn.endCount(), f.rn.stopCount(), f.st.State())
	}
	if f.brk.count(f.run.ID) != 1 {
		t.Errorf("second pass: broker revocations = %d, want still 1", f.brk.count(f.run.ID))
	}
}

// A kept end whose AWS cache wipe failed is still a kept end, with its containment resolved, and
// its run.ended row says the wipe failed and why. A re-assert that hits the same answer stays quiet.
func TestRunLease_AFailedAWSCacheWipeIsRecordedOnTheEnd(t *testing.T) {
	f := newLeaseFixture(t, -time.Minute)
	f.rn.endErr = fmt.Errorf("%w: container is paused", runner.ErrAWSCacheWipeFailed)
	f.sweep(t)

	if got := f.st.State(); got != types.RunRunning || f.rn.stopCount() != 0 {
		t.Fatalf("state %s, StopSandbox = %d; want the run kept: the end itself succeeded", got, f.rn.stopCount())
	}
	ended := f.audit.eventsFor(f.run.ID, "run.ended")
	if len(ended) != 1 || ended[0].Outcome != "success" {
		t.Fatalf("run.ended events = %+v, want one success", ended)
	}
	data := leaseAuditData(t, ended[0])
	if data["aws_cache_wipe"] != "failed" || !strings.Contains(fmt.Sprint(data["aws_cache_wipe_reason"]), "container is paused") ||
		data["kept"] != true || data["containment"] != nil || data["end_error"] != nil {
		t.Fatalf("run.ended data = %v, want kept with aws_cache_wipe failed and its reason, containment resolved", data)
	}
	if msg := f.st.containmentError(); msg != "" {
		t.Fatalf("containment error %q, want none", msg)
	}

	f.now = f.now.Add(time.Minute)
	f.sweep(t)
	if len(f.audit.eventsFor(f.run.ID, "run.ended")) != 1 || f.st.containmentError() != "" || f.st.State() != types.RunRunning {
		t.Error("a re-assert answered the same wipe failure and changed the kept run")
	}
}

// TestRunLease_EndFailsClosed: when the substrate cannot keep an ended sandbox
// (ErrEndUnsupported), the run is stopped and torn down outright, with the
// full revoke cascade — never left running past its end with its proxy up. Any
// other end error keeps the run (TestRunLease_ATransientEndErrorKeepsTheRun).
func TestRunLease_EndFailsClosed(t *testing.T) {
	f := newLeaseFixture(t, -time.Minute)
	f.rn.endErr = runner.ErrEndUnsupported
	f.sweep(t)

	if got := f.st.State(); got != types.RunStopped {
		t.Fatalf("state = %s, want STOPPED — a run whose end failed must not keep running", got)
	}
	if f.rn.stopCount() != 1 {
		t.Errorf("StopSandbox = %d, want 1 (the full teardown)", f.rn.stopCount())
	}
	if f.idp.count() == 0 {
		t.Error("the run identity was not revoked on the fail-closed teardown")
	}
	ended := f.audit.eventsFor(f.run.ID, "run.ended")
	if len(ended) != 1 || leaseAuditData(t, ended[0])["kept"] != false || leaseAuditData(t, ended[0])["end_error"] == nil {
		t.Errorf("run.ended events = %+v, want one with kept:false and end_error", ended)
	}
}

// A router whose target for the run is known not to keep an ended sandbox (a Kubernetes executor or
// runner) is never asked for the end: on an offline runner that end would be queued, refused, and the
// run audited kept. The run is stopped and audited kept:false, as when the end itself is refused.
func TestRunLease_EndOnATargetThatCannotKeepIsNeverAsked(t *testing.T) {
	f := newLeaseFixture(t, -time.Minute)
	f.srv.cfg.Runner = leaseRouter{leaseRunner: f.rn, keeps: []bool{false}}
	f.sweep(t)

	if f.rn.endCount() != 0 {
		t.Fatalf("EndSandbox = %d, want 0 — the target cannot keep an ended sandbox", f.rn.endCount())
	}
	if f.st.State() != types.RunStopped || f.rn.stopCount() != 1 {
		t.Fatalf("state %s, StopSandbox %d; want STOPPED, 1", f.st.State(), f.rn.stopCount())
	}
	ended := f.audit.eventsFor(f.run.ID, "run.ended")
	if len(ended) != 1 {
		t.Fatalf("run.ended events = %+v, want one", ended)
	}
	if d := leaseAuditData(t, ended[0]); d["kept"] != false || d["kept_until"] != nil || d["end_error"] != runner.ErrEndUnsupported.Error() {
		t.Errorf("run.ended data = %v, want kept:false, no kept_until, end_error %q", d, runner.ErrEndUnsupported)
	}
}

// TestRunLease_AFailedEndIsRevokedOnReassert: an end that fails and whose
// fail-closed stop fails too (the same daemon down, or the pass out of time)
// leaves the run claimed and RUNNING with its broker credentials live. The next
// pass must revoke them; it must not read the failed end as already revoked.
func TestRunLease_AFailedEndIsRevokedOnReassert(t *testing.T) {
	f := newLeaseFixture(t, -time.Minute)
	f.rn.endErr = runner.ErrEndUnsupported
	f.st.casErr = context.DeadlineExceeded
	f.sweep(t)
	if f.st.State() != types.RunRunning || f.brk.count(f.run.ID) != 0 {
		t.Fatalf("first pass: state %s, broker revocations %d; want RUNNING, 0 (end and stop both failed)",
			f.st.State(), f.brk.count(f.run.ID))
	}

	f.rn.endErr = nil
	f.now = f.now.Add(time.Minute)
	f.sweep(t)
	if f.brk.count(f.run.ID) != 1 {
		t.Errorf("re-assert pass: broker revocations = %d, want 1 — the failed end's credentials were never revoked",
			f.brk.count(f.run.ID))
	}
}

// TestRunLease_AFailedBrokerRevokeIsRetried: a kept run whose broker revoke
// failed is tried again on the next passes until it lands, and no more than
// leaseRevokeTries times when it never does.
func TestRunLease_AFailedBrokerRevokeIsRetried(t *testing.T) {
	for _, tc := range []struct {
		name       string
		fail, want int
	}{
		{"lands on the third try", 2, 3},
		{"never lands", 100, leaseRevokeTries},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newLeaseFixture(t, -time.Minute)
			brk := newFlakyBroker(tc.fail)
			f.srv.cfg.Broker = brk
			for range leaseRevokeTries + 3 {
				f.sweep(t)
			}
			if got := brk.callsFor(f.run.ID); got != tc.want {
				t.Errorf("broker revokes = %d, want %d", got, tc.want)
			}
			if got := len(f.audit.eventsFor(f.run.ID, "run.revoke")); got != min(tc.fail, tc.want) {
				t.Errorf("run.revoke failure rows = %d, want %d", got, min(tc.fail, tc.want))
			}
		})
	}
}

// TestRunLease_TornDownAtTheEndWhenItCannotBeKept: no grace, or a runner that
// cannot keep a stopped sandbox (Kubernetes), stops the run at its end.
func TestRunLease_TornDownAtTheEndWhenItCannotBeKept(t *testing.T) {
	t.Run("grace 0", func(t *testing.T) {
		f := newLeaseFixture(t, -time.Minute)
		f.srv.cfg.EndedRunGrace = 0
		f.sweep(t)
		if f.st.State() != types.RunStopped || f.rn.stopCount() != 1 || f.rn.endCount() != 0 {
			t.Errorf("state %s, StopSandbox %d, EndSandbox %d; want STOPPED, 1, 0",
				f.st.State(), f.rn.stopCount(), f.rn.endCount())
		}
	})
	t.Run("a runner that cannot keep a sandbox", func(t *testing.T) {
		f := newLeaseFixture(t, -time.Minute)
		plain := f.rn.finalizeTailRunner
		f.srv.cfg.Runner = plain
		f.sweep(t)
		if f.st.State() != types.RunStopped || plain.stopCount() != 1 {
			t.Errorf("state %s, StopSandbox %d; want STOPPED, 1", f.st.State(), plain.stopCount())
		}
		if calls := f.fa.cancelledCalls(); len(calls) != 1 || calls[0].Reason != "run_ended" {
			t.Errorf("approval cancels = %+v, want one with reason run_ended", calls)
		}
	})
	// A runner that IS a SandboxEnder at the type level (canKeep true) but
	// whose EndSandbox call itself answers ErrEndUnsupported for this run
	// (a Kubernetes Orchestrator, always): the kept branch must not revoke
	// the broker before falling through to stopEndedRun's own full cascade,
	// or the broker gets revoked twice (a row per credential) on every
	// substrate that hits this arm.
	t.Run("SandboxEnder that answers ErrEndUnsupported", func(t *testing.T) {
		f := newLeaseFixture(t, -time.Minute)
		f.rn.endErr = runner.ErrEndUnsupported
		f.sweep(t)
		if f.st.State() != types.RunStopped || f.rn.stopCount() != 1 {
			t.Errorf("state %s, StopSandbox %d; want STOPPED, 1", f.st.State(), f.rn.stopCount())
		}
		if f.brk.count(f.run.ID) != 1 {
			t.Errorf("broker revocations = %d, want 1 — the kept branch and the teardown cascade must not both revoke", f.brk.count(f.run.ID))
		}
	})
}

// TestRunLease_ACrashAfterTheClaimStillEndsTheRun: a crash between the claim
// and the end leaves a run marked kept with its sandbox and broker credentials
// up. The next pass revokes the credentials (once) and re-asserts the end; a
// substrate that cannot keep a sandbox says so for good, so the run is torn
// down rather than kept for the whole grace with nothing ever stopping it.
func TestRunLease_ACrashAfterTheClaimStillEndsTheRun(t *testing.T) {
	claim := func(t *testing.T, f *leaseFixture) {
		t.Helper()
		if applied, err := f.st.MarkRunEnded(context.Background(), f.run.ID, f.now); err != nil || !applied {
			t.Fatalf("MarkRunEnded = %v, %v; want the claim to land", applied, err)
		}
	}
	t.Run("a substrate that cannot keep a sandbox", func(t *testing.T) {
		f := newLeaseFixture(t, -time.Minute)
		claim(t, f)
		f.rn.endErr = runner.ErrEndUnsupported
		f.sweep(t)
		if f.st.State() != types.RunStopped || f.rn.stopCount() != 1 {
			t.Fatalf("state %s, StopSandbox %d; want STOPPED, 1", f.st.State(), f.rn.stopCount())
		}
		if f.brk.count(f.run.ID) == 0 || f.idp.count() == 0 {
			t.Errorf("broker revocations %d, identity revocations %d; want both revoked",
				f.brk.count(f.run.ID), f.idp.count())
		}
		ended := f.audit.eventsFor(f.run.ID, "run.ended")
		if len(ended) != 1 || leaseAuditData(t, ended[0])["kept"] != false || leaseAuditData(t, ended[0])["end_error"] == nil {
			t.Errorf("run.ended events = %+v, want one with kept:false and end_error", ended)
		}
	})
	t.Run("a substrate that can keep one", func(t *testing.T) {
		f := newLeaseFixture(t, -time.Minute)
		claim(t, f)
		f.sweep(t)
		f.sweep(t)
		if f.st.State() != types.RunRunning || f.rn.endCount() != 2 || f.rn.stopCount() != 0 {
			t.Fatalf("state %s, EndSandbox %d, StopSandbox %d; want RUNNING, 2, 0",
				f.st.State(), f.rn.endCount(), f.rn.stopCount())
		}
		if f.brk.count(f.run.ID) != 1 {
			t.Errorf("broker revocations = %d, want 1: revoked once, not on every pass", f.brk.count(f.run.ID))
		}
	})
}

// TestRunLease_GraceExpiryTearsDown: a kept run past the ended-run grace is
// stopped and torn down; one inside it is not.
func TestRunLease_GraceExpiryTearsDown(t *testing.T) {
	f := newLeaseFixture(t, -time.Minute)
	f.sweep(t)
	f.now = f.now.Add(7*24*time.Hour - time.Minute)
	f.sweep(t)
	if f.st.State() != types.RunRunning || f.rn.stopCount() != 0 {
		t.Fatalf("inside the grace: state %s, StopSandbox %d; want RUNNING, 0", f.st.State(), f.rn.stopCount())
	}

	f.now = f.now.Add(2 * time.Minute)
	f.sweep(t)
	if f.st.State() != types.RunStopped || f.rn.stopCount() != 1 {
		t.Fatalf("past the grace: state %s, StopSandbox %d; want STOPPED, 1", f.st.State(), f.rn.stopCount())
	}
	if f.idp.count() == 0 {
		t.Error("the grace teardown did not revoke the run identity")
	}
	if len(f.audit.eventsFor(f.run.ID, "run.ended.expired")) != 1 {
		t.Error("no run.ended.expired audit row")
	}
}

// TestRunLease_EndingSoonWarnings: run.ending_soon goes out once per threshold
// per end, only the closest one when a pass finds a run inside several, never
// the 24-hour one on a lease of two days or less, and again after the end moves.
func TestRunLease_EndingSoonWarnings(t *testing.T) {
	warned := func(f *leaseFixture) []float64 {
		var out []float64
		for _, ev := range f.audit.eventsFor(f.run.ID, "run.ending_soon") {
			out = append(out, leaseAuditData(t, ev)["threshold_sec"].(float64))
		}
		return out
	}
	f := newLeaseFixture(t, 30*time.Hour)
	f.sweep(t)
	if got := warned(f); len(got) != 0 {
		t.Fatalf("30 h out: warnings %v, want none", got)
	}
	f.now = f.now.Add(7 * time.Hour) // 23 h left
	f.sweep(t)
	f.sweep(t)
	if got := warned(f); len(got) != 1 || got[0] != 86400 {
		t.Fatalf("23 h out: warnings %v, want one at 86400", got)
	}
	f.now = f.now.Add(22*time.Hour + 55*time.Minute) // 5 min left: inside both 1 h and 10 min
	f.sweep(t)
	f.sweep(t)
	if got := warned(f); len(got) != 2 || got[1] != 600 {
		t.Fatalf("5 min out: warnings %v, want the 10-minute one only, once", got)
	}

	f.st.setEnd(f.now.Add(50 * time.Minute)) // extended: the warnings re-arm
	f.sweep(t)
	if got := warned(f); len(got) != 3 || got[2] != 3600 {
		t.Fatalf("after the end moved: warnings %v, want a fresh 1-hour one", got)
	}

	short := newLeaseFixture(t, 20*time.Hour)
	short.st.run.CreatedAt = short.now.Add(-4 * time.Hour) // a 24 h lease
	short.sweep(t)
	if got := warned(short); len(got) != 0 {
		t.Errorf("24 h lease, 20 h out: warnings %v, want none", got)
	}
}

// TestCompletionWatcher_LeavesAKeptRunAlone: ending a run stops its agent,
// which returns the completion watcher's Wait. The watcher must see the run is
// kept and not finalize it — finalizing tears down the files it is kept for.
func TestCompletionWatcher_LeavesAKeptRunAlone(t *testing.T) {
	f := newLeaseFixture(t, -time.Minute)
	f.sweep(t) // kept

	f.srv.startCompletionWatcher(f.run.ID, f.run.SandboxRef, "exec-lease")
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if f.st.State() != types.RunRunning || f.rn.stopCount() != 0 {
			t.Fatalf("the watcher finalized a kept run: state %s, StopSandbox %d", f.st.State(), f.rn.stopCount())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// unreadableAfterStore serves its first ok reads of a run, then fails every read: a pool exhausted
// between the watcher's start and the agent's exit.
type unreadableAfterStore struct {
	*leaseStore
	mu sync.Mutex
	ok int
}

func (s *unreadableAfterStore) GetRun(ctx context.Context, id uuid.UUID) (types.AgentRun, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ok == 0 {
		return types.AgentRun{}, errors.New("pool exhausted")
	}
	s.ok--
	return s.leaseStore.GetRun(ctx, id)
}

// The kept check fails closed: a watcher that cannot read its run when the agent exits leaves it to
// the lease sweep, never finalizing what may be a kept run's files.
func TestCompletionWatcher_UnreadableRunIsNotFinalized(t *testing.T) {
	f := newLeaseFixture(t, -time.Minute)
	f.sweep(t) // kept
	f.srv.cfg.Store = &unreadableAfterStore{leaseStore: f.st, ok: 1}

	f.srv.startCompletionWatcher(f.run.ID, f.run.SandboxRef, "exec-lease")
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if f.st.State() != types.RunRunning || f.rn.stopCount() != 0 {
			t.Fatalf("the watcher finalized a run it could not read: state %s, StopSandbox %d", f.st.State(), f.rn.stopCount())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestReconcileFinalize_LeavesAKeptRunAlone is the reconciler's side of the
// same rule: an adopted watcher probing the stopped agent must not finalize.
func TestReconcileFinalize_LeavesAKeptRunAlone(t *testing.T) {
	f := newLeaseFixture(t, -time.Minute)
	f.sweep(t)
	f.srv.reconcileFinalize(context.Background(), f.run.ID, types.RunFailed, f.run.SandboxRef, "reconciled exit")
	if f.st.State() != types.RunRunning || f.rn.stopCount() != 0 {
		t.Errorf("state %s, StopSandbox %d; want the kept run left alone", f.st.State(), f.rn.stopCount())
	}
}

// TestReviewLeaseExpiryHonoursSuccessfulExtension is F04's red test from the
// 0.8 independent review (verify-080 lifecycle.md, finding F04): a run lost to
// an outage is listed by a stale sweep pass, then extended and revived before
// that pass resumes. The resumed pass must see its own snapshot is stale (the
// mark it read no longer matches the row) and leave the revived run alone,
// never tear it down. Before StopKeptRunIf this used a plain state CAS
// (RUNNING->terminal) with no comparison against the mark or the end the sweep
// actually read, so the stale pass won and destroyed the revived run's files.
func TestReviewLeaseExpiryHonoursSuccessfulExtension(t *testing.T) {
	f := newReviveFixture(t)
	ctx := context.Background()
	oldEnd := f.now.Add(-f.srv.cfg.EndedRunGrace - time.Minute)
	f.st.setEnd(oldEnd)
	listed, err := f.rs.ListLeasedRuns(ctx)
	if err != nil || len(listed) != 1 {
		t.Fatalf("list: %v %v", listed, err)
	}
	nextEnd := f.now.Add(24 * time.Hour)
	w := do(t, f.srv, http.MethodPatch, "/api/v1/runs/"+f.run.ID.String(), adminToken, endsAtBody(nextEnd))
	if w.Code != http.StatusOK {
		t.Fatalf("extension failed: %d %s", w.Code, w.Body.String())
	}
	if code := f.revive(t); code != http.StatusOK {
		t.Fatalf("revive after extension: %d", code)
	}
	f.srv.leaseRun(ctx, f.rs, listed[0])
	if f.st.State() != types.RunRunning || f.rn.stopCount() != 0 {
		t.Fatalf("successful extension+revive followed by stale expiry: state=%s teardown=%d, want RUNNING and no teardown", f.st.State(), f.rn.stopCount())
	}
}

// TestReviewLeaseExpiryWinsFirstThenRevisionsRefuse is F04 CHECK (b), the
// opposite-winner case: when the resumed stale-expiry sweep runs FIRST — before
// any extension or revive lands — its snapshot still matches the row, so
// StopKeptRunIf applies and the run is correctly torn down exactly once. A
// PATCH extension or a revive that lands after that must then refuse with 409,
// the same as for any other terminal run, and must cause no second teardown.
func TestReviewLeaseExpiryWinsFirstThenRevisionsRefuse(t *testing.T) {
	f := newReviveFixture(t)
	ctx := context.Background()
	oldEnd := f.now.Add(-f.srv.cfg.EndedRunGrace - time.Minute)
	f.st.setEnd(oldEnd)
	listed, err := f.rs.ListLeasedRuns(ctx)
	if err != nil || len(listed) != 1 {
		t.Fatalf("list: %v %v", listed, err)
	}

	// The resumed expiry sweep runs on the row exactly as it read it, and wins.
	f.srv.leaseRun(ctx, f.rs, listed[0])
	if f.st.State() != types.RunStopped || f.rn.stopCount() != 1 {
		t.Fatalf("expiry sweep: state=%s teardown=%d, want STOPPED and one teardown", f.st.State(), f.rn.stopCount())
	}

	nextEnd := f.now.Add(24 * time.Hour)
	w := do(t, f.srv, http.MethodPatch, "/api/v1/runs/"+f.run.ID.String(), adminToken, endsAtBody(nextEnd))
	if w.Code != http.StatusConflict {
		t.Fatalf("extend after expiry = %d %s, want 409", w.Code, w.Body.String())
	}
	if code := f.revive(t); code != http.StatusConflict {
		t.Fatalf("revive after expiry = %d, want 409", code)
	}
	if f.rn.stopCount() != 1 {
		t.Fatalf("stopCount = %d after the refused revisions, want 1 (no second teardown)", f.rn.stopCount())
	}
}

// runsTerminalCount reads the wardyn_runs_total{state=...} counter directly
// (same-package access, like the fakes' own unexported reads), under the
// metrics struct's own lock.
func runsTerminalCount(srv *Server, st types.RunState) int64 {
	srv.metrics.mu.Lock()
	defer srv.metrics.mu.Unlock()
	return srv.metrics.runs[st]
}

// TestStopKeptRun_CountsTheTerminalTransitionItself is the pin for PR #1080: stopKeptRun stopped routing through casRunState when it
// moved to StopKeptRunIf, so casRunState's own runTerminal(to) call no longer
// counts a kept run's stop. Deleting stopKeptRun's own s.metrics.runTerminal
// call would silently stop counting every ended/lost run that gets torn down
// — with nothing failing except the /metrics gauge going quiet. This pins
// BOTH halves: the counter moves on an applying CAS, and it does NOT move on
// a no-op one (the run already terminal from the first call).
func TestStopKeptRun_CountsTheTerminalTransitionItself(t *testing.T) {
	f := newLeaseFixture(t, -time.Minute)
	f.srv.cfg.EndedRunGrace = 0 // fails closed: stopKeptRun runs, not the keep branch
	before := runsTerminalCount(f.srv, types.RunStopped)

	f.sweep(t) // applies: RUNNING -> STOPPED via stopKeptRun
	if f.st.State() != types.RunStopped || f.rn.stopCount() != 1 {
		t.Fatalf("state %s, StopSandbox %d; want STOPPED, 1", f.st.State(), f.rn.stopCount())
	}
	if got := runsTerminalCount(f.srv, types.RunStopped); got != before+1 {
		t.Fatalf("wardyn_runs_total{state=STOPPED} = %d, want %d (one applying stopKeptRun)", got, before+1)
	}

	// A second stopKeptRun on the same (now-stale, pre-transition) run value:
	// the row is already STOPPED, so state='RUNNING' fails and StopKeptRunIf
	// no-ops. The counter must NOT move again.
	f.srv.stopKeptRun(context.Background(), f.st, f.run, types.RunStopped, "test.reassert", nil)
	if got := runsTerminalCount(f.srv, types.RunStopped); got != before+1 {
		t.Fatalf("wardyn_runs_total{state=STOPPED} = %d after a no-op CAS, want unchanged at %d", got, before+1)
	}
}

// TestRunLease_ATransientEndErrorKeepsTheRun is endRun's side of #1060 (0.8
// review F06): an end that fails with anything but ErrEndUnsupported keeps the
// run (its approvals cancelled and broker credentials revoked all the same),
// with its containment unresolved — never a teardown on the same failing
// daemon. Every pass retries the end; a restarted process audits a failure it
// finds once; the pass that lands the end clears containment_error and audits
// the resolution once.
func TestRunLease_ATransientEndErrorKeepsTheRun(t *testing.T) {
	f := newLeaseFixture(t, -time.Minute)
	f.rn.endErr = errors.New("docker: stop agent: context deadline exceeded")
	f.sweep(t)

	if f.st.State() != types.RunRunning || f.rn.stopCount() != 0 {
		t.Fatalf("state %s, StopSandbox %d; want RUNNING, 0 — a transient end error must not tear the run down",
			f.st.State(), f.rn.stopCount())
	}
	if lostAt, reason := f.st.lost(); lostAt == nil || reason != types.LostEnded {
		t.Fatalf("lost = %v %q, want the kept mark kept", lostAt, reason)
	}
	ended := f.audit.eventsFor(f.run.ID, "run.ended")
	if len(ended) != 1 {
		t.Fatalf("run.ended events = %+v, want one", ended)
	}
	if d := leaseAuditData(t, ended[0]); d["kept"] != true || d["containment"] != "unresolved" || d["end_error"] == nil {
		t.Errorf("run.ended data = %v, want kept:true, containment:unresolved and end_error", d)
	}
	if f.st.containmentError() == "" {
		t.Error("containment_error not set on a run whose end failed")
	}
	if f.brk.count(f.run.ID) != 1 || f.idp.count() != 0 {
		t.Errorf("broker revocations %d, identity revocations %d; want 1 and 0", f.brk.count(f.run.ID), f.idp.count())
	}
	if calls := f.fa.cancelledCalls(); len(calls) != 1 || calls[0].Reason != "run_ended" {
		t.Errorf("approval cancels = %+v, want one with reason run_ended", calls)
	}

	for range 3 {
		f.now = f.now.Add(time.Minute)
		f.sweep(t)
	}
	if f.st.State() != types.RunRunning || f.rn.stopCount() != 0 || f.rn.endCount() != 4 || f.st.containmentError() == "" {
		t.Fatalf("a persistent error: state %s, StopSandbox %d, EndSandbox %d, containment_error %q; want RUNNING, 0, 4, still set",
			f.st.State(), f.rn.stopCount(), f.rn.endCount(), f.st.containmentError())
	}
	if got := f.audit.eventsFor(f.run.ID, "run.containment.reassert"); len(got) != 0 {
		t.Errorf("run.containment.reassert events = %+v; want none — run.ended already audited this failure", got)
	}

	f.srv.containmentFailed.Delete(f.run.ID) // a restarted process
	f.sweep(t)
	f.sweep(t)
	failed := f.audit.eventsFor(f.run.ID, "run.containment.reassert")
	if len(failed) != 1 || failed[0].Outcome != "failure" || leaseAuditData(t, failed[0])["containment"] != "unresolved" {
		t.Fatalf("after a restart: run.containment.reassert events = %+v, want one failure with containment:unresolved", failed)
	}

	f.rn.endErr = nil
	f.sweep(t)
	f.sweep(t)
	if f.st.containmentError() != "" || f.st.State() != types.RunRunning || f.rn.stopCount() != 0 {
		t.Fatalf("containment_error %q, state %s, StopSandbox %d; want cleared, RUNNING, 0",
			f.st.containmentError(), f.st.State(), f.rn.stopCount())
	}
	var resolved []types.AuditEvent
	for _, ev := range f.audit.eventsFor(f.run.ID, "run.containment.reassert") {
		if ev.Outcome == "success" {
			resolved = append(resolved, ev)
		}
	}
	if len(resolved) != 1 || leaseAuditData(t, resolved[0])["containment"] != "resolved" {
		t.Errorf("resolution rows = %+v, want one with containment:resolved", resolved)
	}
	if f.brk.count(f.run.ID) != 1 {
		t.Errorf("broker revocations = %d, want still 1", f.brk.count(f.run.ID))
	}
}

// A kept run whose runner is offline has its stop queued (#3703): the re-assert
// still runs every pass and still records the failure, but warns once, not
// every pass; a different error warns every pass; reaching the runner again
// logs once.
func TestRunLease_AStopQueuedOnAnOfflineRunnerWarnsOnce(t *testing.T) {
	const warn = "wardynd: re-asserting a kept run's stop failed"
	const back = "wardynd: re-asserting a kept run's stop succeeded after its runner reconnected"
	logs := leaseCovCaptureLogs(t)
	f := newLeaseFixture(t, -time.Minute)
	queued := fmt.Errorf("remote: %w", runner.ErrPendingOnRunner)
	f.rn.endErr = queued
	f.sweep(t) // the end itself
	for range 5 {
		f.now = f.now.Add(time.Minute)
		f.sweep(t)
	}
	if got := logs.with(warn); len(got) != 1 {
		t.Fatalf("%d %q warnings over 5 queued passes, want 1", len(got), warn)
	}
	if f.st.containmentError() != queued.Error() {
		t.Fatalf("containment_error %q, want the queued answer still recorded", f.st.containmentError())
	}

	f.rn.endErr = errors.New("docker: stop agent: context deadline exceeded")
	f.sweep(t)
	f.sweep(t)
	if got := logs.with(warn); len(got) != 3 {
		t.Fatalf("%d %q warnings, want 3 — a different error after a queued one warns every pass", len(got), warn)
	}

	f.rn.endErr = queued
	for range 3 {
		f.sweep(t)
	}
	if got := logs.with(warn); len(got) != 4 {
		t.Fatalf("%d %q warnings, want 4 — queued again warns once", len(got), warn)
	}

	f.rn.endErr = nil
	f.sweep(t)
	f.sweep(t)
	if got := logs.with(back); len(got) != 1 {
		t.Fatalf("%d %q records, want 1", len(got), back)
	}
	if f.st.containmentError() != "" || f.st.State() != types.RunRunning || f.rn.stopCount() != 0 || f.rn.endCount() != 13 {
		t.Fatalf("containment_error %q, state %s, StopSandbox %d, EndSandbox %d; want cleared, RUNNING, 0, 13 — one re-assert every pass",
			f.st.containmentError(), f.st.State(), f.rn.stopCount(), f.rn.endCount())
	}
	if got := logs.with(warn); len(got) != 4 {
		t.Fatalf("%d %q warnings after recovery, want still 4", len(got), warn)
	}
}

// The idle reaper's RUNNING -> STOPPED does not go through casRunState; its one call into the server counts it.
func TestCancelTerminalRunApprovals_CountsTheIdleStop(t *testing.T) {
	srv := newHarness(t).srv
	before := runsTerminalCount(srv, types.RunStopped)
	srv.CancelTerminalRunApprovals(context.Background(), uuid.New())
	if got := runsTerminalCount(srv, types.RunStopped); got != before+1 {
		t.Fatalf("wardyn_runs_total{state=STOPPED} = %d, want %d", got, before+1)
	}
}

// TestRunLease_EndingSoonFilesKeptOnlyForAKeptRun: run.ending_soon says the files
// are kept for the grace only when the end keeps the run. A Background run is
// killed at its end with nothing kept, so it reports 0 (#2792); so does a run
// endRun tears down at once: no sandbox recorded, a runner that cannot keep one,
// or no grace (#3510).
func TestRunLease_EndingSoonFilesKeptOnlyForAKeptRun(t *testing.T) {
	keptSec := func(exp types.RunExperience, tweaks ...func(*leaseFixture)) float64 {
		f := newLeaseFixture(t, 30*time.Minute)
		f.srv.cfg.EndedRunGrace = 7 * 24 * time.Hour
		f.st.run.Experience = exp
		for _, tweak := range tweaks {
			tweak(f)
		}
		f.sweep(t)
		evs := f.audit.eventsFor(f.run.ID, "run.ending_soon")
		if len(evs) != 1 {
			t.Fatalf("%q: ending_soon rows = %d, want 1", exp, len(evs))
		}
		return leaseAuditData(t, evs[0])["files_kept_sec"].(float64)
	}
	if got := keptSec(types.ExperienceInteractive); got != float64(7*24*3600) {
		t.Errorf("interactive run files_kept_sec = %v, want the grace", got)
	}
	if got := keptSec(types.ExperienceBackground); got != 0 {
		t.Errorf("background run files_kept_sec = %v, want 0 (nothing is kept)", got)
	}
	for name, tweak := range map[string]func(*leaseFixture){
		"no sandbox":           func(f *leaseFixture) { f.st.run.SandboxRef = "" },
		"a runner that cannot": func(f *leaseFixture) { f.srv.cfg.Runner = f.rn.finalizeTailRunner },
		"no grace":             func(f *leaseFixture) { f.srv.cfg.EndedRunGrace = 0 },
	} {
		if got := keptSec(types.ExperienceInteractive, tweak); got != 0 {
			t.Errorf("%s: interactive run files_kept_sec = %v, want 0 (the end tears it down)", name, got)
		}
	}
	// A router is always a SandboxEnder: its executor's fact decides (#3510).
	router := func(keeps ...bool) func(*leaseFixture) {
		return func(f *leaseFixture) { f.srv.cfg.Runner = leaseRouter{leaseRunner: f.rn, keeps: keeps} }
	}
	if got := keptSec(types.ExperienceInteractive, router(false)); got != 0 {
		t.Errorf("a router over a substrate that cannot keep: files_kept_sec = %v, want 0", got)
	}
	if got := keptSec(types.ExperienceInteractive, router(true)); got != float64(7*24*3600) {
		t.Errorf("a router over a substrate that keeps: files_kept_sec = %v, want the grace", got)
	}
	f := newLeaseFixture(t, 30*time.Minute)
	f.srv.cfg.EndedRunGrace = 7 * 24 * time.Hour
	f.st.run.Experience = types.ExperienceInteractive
	router(true, false)(f)
	f.sweep(t)
	evs := f.audit.eventsFor(f.run.ID, "run.ending_soon")
	if len(evs) != 1 {
		t.Fatalf("ending_soon rows = %d, want 1", len(evs))
	}
	if got, said := leaseAuditData(t, evs[0])["files_kept_sec"]; said {
		t.Errorf("executors that disagree: files_kept_sec = %v, want it left out (neither answer is known)", got)
	}
}

// leaseRouter is a router over one executor per keeps entry, each keeping an
// ended sandbox or not; like runner/orchestrator it is a SandboxEnder whatever
// its executors are.
type leaseRouter struct {
	*leaseRunner
	keeps []bool
}

func (r leaseRouter) Executors() []string {
	names := make([]string, len(r.keeps))
	for i := range r.keeps {
		names[i] = fmt.Sprintf("exec-%d", i)
	}
	return names
}

func (r leaseRouter) RunnerFacts(string) (runner.TargetFacts, bool) {
	return runner.TargetFacts{}, false
}

func (r leaseRouter) ExecutorFacts(_ context.Context, name string) (runner.TargetFacts, bool) {
	i := slices.Index(r.Executors(), name)
	if i < 0 {
		return runner.TargetFacts{}, false
	}
	return runner.TargetFacts{KeepsEnded: r.keeps[i]}, true
}
