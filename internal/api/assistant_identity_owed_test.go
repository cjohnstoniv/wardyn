// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/sweephealth"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// assistantOwedRow is one owed identity revoke in assistantOwedStore, with when it is next due.
type assistantOwedRow struct {
	p   store.PendingIdentityRevoke
	due time.Time
}

// assistantOwedStore keeps the owed identity revokes in memory on its own clock. While refuse is set, its run
// insert refuses a run that carries a limit of one at the person's limit and fails any other run as unexpected.
// While crash is set it ends its goroutine before the insert, as a server that stops there does. While lostAck is
// set it stores the run and then answers an error, as an insert whose commit landed with its reply lost does;
// readBack, when set, then fails the read of that run. addErr fails every record, and the first delFail deletes fail.
type assistantOwedStore struct {
	*govEscapeStore
	mu       sync.Mutex
	rows     map[uuid.UUID]assistantOwedRow
	now      time.Time
	refuse   bool
	crash    bool
	addErr   error
	delFail  int
	lostAck  bool
	readBack error
	// lost is the run the last lostAck insert stored.
	lost uuid.UUID
	// onAdd runs under the lock after each record is written.
	onAdd func(o *assistantOwedStore)
}

var _ store.PendingIdentityRevokes = (*assistantOwedStore)(nil)

func newAssistantOwedStore(st *govEscapeStore) *assistantOwedStore {
	return &assistantOwedStore{govEscapeStore: st, rows: map[uuid.UUID]assistantOwedRow{}, now: time.Now()}
}

func (o *assistantOwedStore) CreateRun(ctx context.Context, run types.AgentRun) (types.AgentRun, error) {
	o.mu.Lock()
	refuse, crash, lostAck := o.refuse, o.crash, o.lostAck
	o.mu.Unlock()
	if crash {
		runtime.Goexit()
	}
	if refuse {
		if run.ConcurrentRunLimit != 1 {
			return types.AgentRun{}, fmt.Errorf("unexpected insert of run %s with limit %d", run.ID, run.ConcurrentRunLimit)
		}
		return types.AgentRun{}, &store.ConcurrentRunLimitError{Limit: run.ConcurrentRunLimit, Active: 1}
	}
	if lostAck {
		if _, err := o.govEscapeStore.CreateRun(ctx, run); err != nil {
			return types.AgentRun{}, err
		}
		o.set(func(o *assistantOwedStore) { o.lost = run.ID })
		return types.AgentRun{}, errors.New("conn closed: unexpected EOF")
	}
	return o.govEscapeStore.CreateRun(ctx, run)
}

func (o *assistantOwedStore) GetRun(ctx context.Context, id uuid.UUID) (types.AgentRun, error) {
	o.mu.Lock()
	readBack := o.readBack
	if id != o.lost {
		readBack = nil
	}
	o.mu.Unlock()
	if readBack != nil {
		return types.AgentRun{}, readBack
	}
	return o.govEscapeStore.GetRun(ctx, id)
}

// CountActiveRunsBy is the count before the insert: it sees none going, so a refusing insert is the one that loses
// at the person's limit.
func (o *assistantOwedStore) CountActiveRunsBy(context.Context, string) (int, error) { return 0, nil }

func (o *assistantOwedStore) AddPendingIdentityRevoke(_ context.Context, id uuid.UUID, grace time.Duration) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.addErr != nil {
		return o.addErr
	}
	if _, ok := o.rows[id]; !ok {
		o.rows[id] = assistantOwedRow{p: store.PendingIdentityRevoke{RunID: id}, due: o.now.Add(grace)}
	}
	if o.onAdd != nil {
		o.onAdd(o)
	}
	return nil
}

// clock is the store's own clock, for a server that reads the same one.
func (o *assistantOwedStore) clock() time.Time {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.now
}

func (o *assistantOwedStore) DuePendingIdentityRevoke(_ context.Context, id uuid.UUID, spiffeID string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if r, ok := o.rows[id]; ok {
		r.p.SPIFFEID, r.due = spiffeID, o.now
		o.rows[id] = r
	}
	return nil
}

func (o *assistantOwedStore) ClaimPendingIdentityRevokes(ctx context.Context, limit int) ([]store.PendingIdentityRevoke, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	var out []store.PendingIdentityRevoke
	for id, r := range o.rows {
		if len(out) == limit {
			break
		}
		if r.due.After(o.now) {
			continue
		}
		_, err := o.govEscapeStore.GetRun(ctx, id)
		r.p.Attempts++
		r.p.RunStored = err == nil
		r.due = o.now.Add(30 * time.Second)
		o.rows[id] = r
		out = append(out, r.p)
	}
	return out, nil
}

func (o *assistantOwedStore) DeletePendingIdentityRevoke(_ context.Context, id uuid.UUID) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.delFail > 0 {
		o.delFail--
		return errors.New("database unreachable")
	}
	delete(o.rows, id)
	return nil
}

func (o *assistantOwedStore) holds(id uuid.UUID) bool {
	o.mu.Lock()
	defer o.mu.Unlock()
	_, ok := o.rows[id]
	return ok
}

// owed is a copy of the rows held now.
func (o *assistantOwedStore) owed() map[uuid.UUID]assistantOwedRow {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := make(map[uuid.UUID]assistantOwedRow, len(o.rows))
	for id, r := range o.rows {
		out[id] = r
	}
	return out
}

func (o *assistantOwedStore) set(f func(o *assistantOwedStore)) {
	o.mu.Lock()
	defer o.mu.Unlock()
	f(o)
}

// assistantOwedFixture is the assistant launch fixture over an assistantOwedStore and a revoke spy.
func assistantOwedFixture(t *testing.T) (*Server, *assistantOwedStore, *assistantRevokeSpy) {
	t.Helper()
	return assistantOwedFixtureWith(t, &capStore{})
}

// assistantOwedFixtureWith is assistantOwedFixture over cs's governance answers.
func assistantOwedFixtureWith(t *testing.T, cs *capStore) (*Server, *assistantOwedStore, *assistantRevokeSpy) {
	t.Helper()
	srv, st, _ := govEscapeFixture(t, cs)
	srv.cfg.Runner = &fakeRunner{}
	owed := newAssistantOwedStore(st)
	srv.cfg.Store = owed
	spy := &assistantRevokeSpy{Provider: srv.cfg.Identity, owed: owed.holds}
	srv.cfg.Identity = spy
	return srv, owed, spy
}

func assistantOwedStart(srv *Server) (assistantLaunch, error) {
	return srv.assistantNewRun(govMemberCtx([]string{"eng"}, false), "bob@corp.example",
		types.AssistantBinding{ProviderID: "a", ProviderUID: "uid-a", Model: "m1"})
}

// The revoke of an assistant run's identity is owed before the identity exists. A start whose record cannot be
// written is refused and mints nothing. A server that stops after the mint and before the run insert leaves the
// record, which waits out its grace and is then revoked and deleted. A run whose row was stored owns its identity:
// its record is deleted at the insert, or, when that delete failed, by the run watcher without a revoke.
func TestAssistantStartOwesItsRevokeBeforeTheMint(t *testing.T) {
	srv, owed, spy := assistantOwedFixture(t)
	down := errors.New("database unreachable")
	owed.set(func(o *assistantOwedStore) { o.addErr = down })
	if _, err := assistantOwedStart(srv); !errors.Is(err, down) {
		t.Fatalf("a start with no record = %v, want it refused with the record's error", err)
	}
	if spy.mints != 0 || len(owed.owed()) != 0 || len(spy.releases()) != 0 {
		t.Fatalf("a refused start minted %d, left %v, released %v; want nothing", spy.mints, owed.owed(), spy.releases())
	}

	owed.set(func(o *assistantOwedStore) { o.addErr, o.crash = nil, true })
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = assistantOwedStart(srv) //nolint:errcheck // the insert ends this goroutine before the start returns
	}()
	<-done
	rows := owed.owed()
	if spy.mints != 1 || len(rows) != 1 || len(spy.releases()) != 0 {
		t.Fatalf("a start stopped before its insert minted %d, left %v, released %v; want one mint, one row, no release",
			spy.mints, rows, spy.releases())
	}
	var minted uuid.UUID
	for id := range rows {
		minted = id
	}
	if err := srv.sweepPendingIdentityRevokes(context.Background()); err != nil || len(spy.releases()) != 0 || !owed.holds(minted) {
		t.Fatalf("a sweep inside the grace: %v, released %v; want nothing released and the row kept", err, spy.releases())
	}
	owed.set(func(o *assistantOwedStore) { o.now = o.now.Add(assistantMintGrace + time.Second); o.crash = false })
	if err := srv.sweepPendingIdentityRevokes(context.Background()); err != nil {
		t.Fatalf("the sweep past the grace: %v", err)
	}
	if got := spy.releases(); len(got) != 1 || got[0] != minted || owed.holds(minted) {
		t.Fatalf("past the grace the sweep released %v, row kept %v; want run %s released and its row gone", got, owed.holds(minted), minted)
	}

	launch, err := assistantOwedStart(srv)
	if err != nil || owed.holds(launch.run.ID) || len(spy.releases()) != 1 {
		t.Fatalf("a stored run: %v, row kept %v, releases %v; want its row deleted at the insert and no release",
			err, owed.holds(launch.run.ID), spy.releases())
	}
	owed.set(func(o *assistantOwedStore) { o.delFail = 1 })
	launch, err = assistantOwedStart(srv)
	if err != nil || !owed.holds(launch.run.ID) {
		t.Fatalf("a stored run whose delete failed: %v, row kept %v; want the row kept", err, owed.holds(launch.run.ID))
	}
	owed.set(func(o *assistantOwedStore) { o.now = o.now.Add(assistantMintGrace + time.Second) })
	if err := srv.sweepPendingIdentityRevokes(context.Background()); err != nil {
		t.Fatalf("the sweep of a stored run's row: %v", err)
	}
	if owed.holds(launch.run.ID) || len(spy.releases()) != 1 {
		t.Fatalf("a stored run's row kept %v, releases %v; want the row deleted and its identity left to the run",
			owed.holds(launch.run.ID), spy.releases())
	}
}

// A start whose clock passes its deadline after its owed revoke is written and before the mint, as a replica
// suspended there would, is refused without minting: past the record's grace the run watcher may already have
// taken it. The record it wrote is then revoked and deleted as any other. The deadline is shorter than the grace.
func TestAssistantStartPastItsDeadlineAtTheMintMintsNothing(t *testing.T) {
	if assistantMintAndInsertWithin >= assistantMintGrace {
		t.Fatalf("the start deadline %v is not shorter than the grace %v", assistantMintAndInsertWithin, assistantMintGrace)
	}
	srv, owed, spy := assistantOwedFixture(t)
	srv.cfg.Now = owed.clock
	owed.set(func(o *assistantOwedStore) {
		o.onAdd = func(o *assistantOwedStore) { o.now = o.now.Add(assistantMintGrace + time.Second) }
	})
	if _, err := assistantOwedStart(srv); !errors.Is(err, errStepRunMintLate) {
		t.Fatalf("a start past its deadline at the mint = %v, want %v", err, errStepRunMintLate)
	}
	rows := owed.owed()
	if spy.mints != 0 || len(rows) != 1 || len(spy.releases()) != 0 {
		t.Fatalf("a late start minted %d, left %v, released %v; want no mint, its record kept, no release", spy.mints, rows, spy.releases())
	}
	owed.set(func(o *assistantOwedStore) { o.onAdd = nil })
	if err := srv.sweepPendingIdentityRevokes(context.Background()); err != nil {
		t.Fatalf("the sweep: %v", err)
	}
	for id := range rows {
		if got := spy.releases(); len(got) != 1 || got[0] != id || owed.holds(id) {
			t.Fatalf("the sweep released %v, row kept %v; want run %s released and its row gone", got, owed.holds(id), id)
		}
	}
}

// A refused assistant start makes its owed revoke due. A revoke that succeeds deletes the row; one that fails
// leaves it, and the run watcher's retry revokes the same run again, bounded, and deletes it.
func TestAssistantRefusedStartsRevokeIsRetriedUntilItSucceeds(t *testing.T) {
	// The insert counts only a run that carries its creator's limit, which a step run does only under a profile
	// that sets max_concurrent_runs: the person's profile holds them to one run.
	srv, owed, spy := assistantOwedFixtureWith(t, assignedStore(limitsProfile("one-at-a-time", types.GovernanceLimits{MaxConcurrentRuns: 1})))
	owed.set(func(o *assistantOwedStore) { o.refuse = true })
	start := func() {
		t.Helper()
		_, err := assistantOwedStart(srv)
		if ref := srv.assistantLaunchRefusal(err); ref.status != http.StatusConflict || ref.reason != reasonAssistantAtRunLimit {
			t.Fatalf("the losing start = %v (%d %s), want 409 %s", err, ref.status, ref.reason, reasonAssistantAtRunLimit)
		}
	}

	start()
	if len(spy.revoked) != 1 || !spy.owedAt[0] || len(owed.owed()) != 0 {
		t.Fatalf("a release that succeeds: releases %v, owed at each %v, rows left %v; want one release of an owed revoke and nothing left",
			spy.revoked, spy.owedAt, owed.owed())
	}

	spy.fail = 1
	start()
	if len(spy.revoked) != 2 || !spy.owedAt[1] {
		t.Fatalf("releases %v, owed at each %v, want a second release of an owed revoke", spy.revoked, spy.owedAt)
	}
	failed := spy.revoked[1]
	rows := owed.owed()
	if r, ok := rows[failed]; len(rows) != 1 || !ok || r.p.SPIFFEID == "" || r.due.After(owed.now) {
		t.Fatalf("after a failed release the rows are %v, want run %s owed with its SPIFFE id and due now", rows, failed)
	}
	if err := srv.sweepPendingIdentityRevokes(context.Background()); err != nil {
		t.Fatalf("the retry: %v", err)
	}
	if len(spy.revoked) != 3 || spy.revoked[2] != failed || !spy.bounded[2] || spy.ctxErrs[2] != nil || len(owed.owed()) != 0 {
		t.Fatalf("the retry released %v (bounded %v, context errors %v), rows left %v; want run %s again, bounded, and nothing left",
			spy.revoked, spy.bounded, spy.ctxErrs, owed.owed(), failed)
	}
	if err := srv.sweepPendingIdentityRevokes(context.Background()); err != nil || len(spy.revoked) != 3 {
		t.Fatalf("a retry with nothing owed: %v, releases %v, want none", err, spy.revoked)
	}
}

// assistantTickOwedStore is leaseFailStore with owed identity revokes, every row due once, and an elevation sweep that
// records when the watcher reached it, a pass after the owed revokes.
type assistantTickOwedStore struct {
	leaseFailStore
	mu         sync.Mutex
	tried      map[uuid.UUID]bool
	elevatedAt time.Time
}

var (
	_ store.PendingIdentityRevokes = (*assistantTickOwedStore)(nil)
	_ store.ElevationSweeper       = (*assistantTickOwedStore)(nil)
)

func (*assistantTickOwedStore) AddPendingIdentityRevoke(context.Context, uuid.UUID, time.Duration) error {
	return nil
}
func (*assistantTickOwedStore) DuePendingIdentityRevoke(context.Context, uuid.UUID, string) error {
	return nil
}
func (*assistantTickOwedStore) DeletePendingIdentityRevoke(context.Context, uuid.UUID) error {
	return nil
}

func (s *assistantTickOwedStore) ClaimPendingIdentityRevokes(_ context.Context, limit int) ([]store.PendingIdentityRevoke, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.PendingIdentityRevoke
	for id, tried := range s.tried {
		if len(out) == limit {
			break
		}
		if !tried {
			s.tried[id] = true
			out = append(out, store.PendingIdentityRevoke{RunID: id, Attempts: 1})
		}
	}
	return out, nil
}

func (s *assistantTickOwedStore) SweepExpiredMemberships(context.Context, time.Time, int) ([]types.GovernanceMembership, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.elevatedAt.IsZero() {
		s.elevatedAt = time.Now()
	}
	return nil, nil
}

// With a provider that never answers, the owed revoke pass of a watcher tick claims one batch, gives every row it
// claimed its own bounded try, and ends within its bound, so the passes after it still run on that tick; the rows
// it did not claim stay for the next.
func TestRunWatcherTickBoundsTheOwedRevokePass(t *testing.T) {
	st := &assistantTickOwedStore{tried: map[uuid.UUID]bool{}}
	for range pendingRevokeBatch + 2 {
		st.tried[uuid.New()] = false
	}
	spy := &assistantRevokeSpy{block: true}
	ticks := sweephealth.NewMemStore()
	tracker := sweephealth.New(ticks, "r1", nil)
	srv := &Server{cfg: Config{Store: st, Runner: &fakeRunner{}, Identity: spy, SweepHealth: tracker, Now: time.Now}}
	recent := time.Now() // inside the undispatched pass's slow cadence: skip it

	began := time.Now()
	_ = tracker.Tick(context.Background(), sweephealth.RunWatcher, func(ctx context.Context) error { //nolint:errcheck // leaseFailStore fails the first pass by design
		return srv.runWatcherTick(ctx, &recent)
	})
	took := time.Since(began)
	st.mu.Lock()
	elevatedAt := st.elevatedAt
	left := 0
	for _, tried := range st.tried {
		if !tried {
			left++
		}
	}
	st.mu.Unlock()
	if elevatedAt.IsZero() || elevatedAt.Sub(began) > pendingRevokePassWithin || took > pendingRevokePassWithin+time.Second {
		t.Fatalf("the tick took %v and reached the elevation sweep at %v; want it reached within %v", took, elevatedAt.Sub(began), pendingRevokePassWithin)
	}
	got := spy.releases()
	if len(got) != pendingRevokeBatch || left != 2 {
		t.Fatalf("the pass tried %d rows and left %d unclaimed; want %d tried and 2 left", len(got), left, pendingRevokeBatch)
	}
	spy.mu.Lock()
	defer spy.mu.Unlock()
	for i, b := range spy.bounded {
		if !b {
			t.Errorf("release %d had no bound of its own", i)
		}
	}
}

// A run insert can answer an error for a commit that landed. The start reads the run back. A stored run is failed
// with its revoke cascade and its owed revoke deleted, so no pending run is left without a session. A run that cannot
// be read back keeps its identity and its owed revoke, due now; the run watcher then deletes that row without a
// revoke, the stored run owning its identity until the undispatched sweep ends it.
func TestAssistantStartWhoseStoredRunWasNotAcknowledged(t *testing.T) {
	srv, owed, spy := assistantOwedFixture(t)
	owed.set(func(o *assistantOwedStore) { o.lostAck = true })
	if _, err := assistantOwedStart(srv); err == nil {
		t.Fatal("a start whose insert answered an error succeeded")
	}
	var stored uuid.UUID
	owed.set(func(o *assistantOwedStore) { stored = o.lost })
	run, err := owed.govEscapeStore.GetRun(context.Background(), stored)
	if got := spy.releases(); len(got) != 1 || got[0] != stored || err != nil || run.State != types.RunFailed || owed.holds(stored) {
		t.Fatalf("a stored run's start: releases %v, run %s %v, row kept %v; want run %s revoked once, FAILED, and its row deleted",
			got, run.State, err, owed.holds(stored), stored)
	}

	owed.set(func(o *assistantOwedStore) { o.readBack = errors.New("database unreachable") })
	if _, err := assistantOwedStart(srv); err == nil {
		t.Fatal("a start whose insert answered an error succeeded")
	}
	var unread uuid.UUID
	owed.set(func(o *assistantOwedStore) { unread = o.lost })
	rows := owed.owed()
	if r, ok := rows[unread]; unread == stored || len(spy.releases()) != 1 || !ok || r.due.After(owed.clock()) {
		t.Fatalf("a run not read back: releases %v, rows %v; want no new release and run %s owed, due now", spy.releases(), rows, unread)
	}
	if err := srv.sweepPendingIdentityRevokes(context.Background()); err != nil {
		t.Fatalf("the sweep: %v", err)
	}
	run, err = owed.govEscapeStore.GetRun(context.Background(), unread)
	if len(spy.releases()) != 1 || owed.holds(unread) || err != nil || run.State != types.RunPending {
		t.Fatalf("after the sweep: releases %v, row kept %v, run %s %v; want no new release, the row deleted and the run left PENDING",
			spy.releases(), owed.holds(unread), run.State, err)
	}
}
