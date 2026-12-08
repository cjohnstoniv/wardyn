// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// The window input lease across two Servers over one database (run_window_leases). Each Server is a window rig
// with its own runner end and in-memory run store; only the lease table is shared, through windowLeaseDB. Guarded
// by WARDYN_TEST_PG where a test reads the shared table; skipped cleanly when unset. Like the window tests they
// never call t.Parallel().

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/livebus"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// shortWindowLeaseTiming shortens the lease's clocks for the test. It is called before any Server is built, so its
// restore runs after the wait for the Servers' keepers that haWindowReplica registers (cleanups run last in, first out).
func shortWindowLeaseTiming(t *testing.T) {
	t.Helper()
	ttl, renew, fence, stale, call := windowLeaseTTL, windowLeaseRenewEvery, windowFenceEvery, windowFenceStale, windowLeaseCallTimeout
	t.Cleanup(func() {
		windowLeaseTTL, windowLeaseRenewEvery, windowFenceEvery, windowFenceStale, windowLeaseCallTimeout = ttl, renew, fence, stale, call
	})
	windowLeaseTTL, windowLeaseRenewEvery = 1200*time.Millisecond, 400*time.Millisecond
	windowFenceEvery, windowFenceStale = 100*time.Millisecond, 200*time.Millisecond
	windowLeaseCallTimeout = time.Second
}

// windowLeaseDB is a Server's window lease store: the shared table of pg, or with no pg a table that is always
// free. A test makes it fail.
type windowLeaseDB struct {
	pg        *store.PG
	failRead  atomic.Bool // LiveWindowLeaseRuns fails
	failRenew atomic.Bool // RenewWindowLeases fails
	claims    atomic.Int32
}

var errWindowLeaseDB = errors.New("window lease test: the database does not answer")

func (d *windowLeaseDB) ClaimWindowLease(ctx context.Context, l store.WindowLease, ttl time.Duration) (bool, error) {
	d.claims.Add(1)
	if d.pg == nil {
		return true, nil
	}
	return d.pg.ClaimWindowLease(ctx, l, ttl)
}

func (d *windowLeaseDB) RenewWindowLeases(ctx context.Context, keys []store.WindowLeaseKey, ttl time.Duration) (map[store.WindowLeaseKey]bool, error) {
	if d.failRenew.Load() {
		return nil, errWindowLeaseDB
	}
	if d.pg == nil {
		out := map[store.WindowLeaseKey]bool{}
		for _, k := range keys {
			out[k] = true
		}
		return out, nil
	}
	return d.pg.RenewWindowLeases(ctx, keys, ttl)
}

func (d *windowLeaseDB) ReleaseWindowLease(ctx context.Context, runID, grantID uuid.UUID) error {
	if d.pg == nil {
		return nil
	}
	return d.pg.ReleaseWindowLease(ctx, runID, grantID)
}

func (d *windowLeaseDB) LiveWindowLeaseRuns(ctx context.Context, runIDs []uuid.UUID) (map[uuid.UUID]bool, error) {
	if d.failRead.Load() {
		return nil, errWindowLeaseDB
	}
	if d.pg == nil {
		return map[uuid.UUID]bool{}, nil
	}
	return d.pg.LiveWindowLeaseRuns(ctx, runIDs)
}

// macLeaseStore and localLeaseStore are a window rig's store with a lease table.
type macLeaseStore struct {
	*macWindowStore
	*windowLeaseDB
}

type localLeaseStore struct {
	*localWindowStore
	*windowLeaseDB
}

// haWindowReplica turns srv into a replica of several: HA on, and a notice bus named name on pool when pool is not nil. The
// Server's base context ends with the test, which stops its keeper.
func haWindowReplica(t *testing.T, srv *Server, name string, pool *pgxpool.Pool) {
	t.Helper()
	srv.cfg.HA = true
	srv.cfg.BaseCtx = t.Context()
	t.Cleanup(srv.WaitBackground) // the keeper is a background goroutine; it ends with the context before this runs
	if pool != nil {
		bus := livebus.New(pool, name)
		srv.cfg.LiveBus = bus
		srv.registerLiveBus()
		bus.Start(t.Context())
	}
}

// windowRunRow stores the run the rigs share in the database, so a lease row can name it.
func windowRunRow(t *testing.T, pool *pgxpool.Pool, id uuid.UUID, owner string) {
	t.Helper()
	now := time.Now().UTC()
	if _, err := store.NewPG(pool).CreateRun(t.Context(), types.AgentRun{
		ID: id, CreatedAt: now, UpdatedAt: now, CreatedBy: owner, Agent: "claude-code", Task: "window lease",
		ConfinementClass: types.CC2, State: types.RunRunning, SPIFFEID: "spiffe://wardyn.test/agent-run/" + id.String(),
		RunnerTarget: "docker", SandboxRef: "sbx-1",
	}); err != nil {
		t.Fatalf("create run: %v", err)
	}
}

// shareWindowRun makes to's run the one of from, with the same policy.
func shareWindowRun(to, from *uiHarness) {
	to.t.Helper()
	to.run.ID = from.run.ID
	to.store.putRun(to.run)
	to.store.putEffectivePolicy(to.run.ID, types.RunPolicySpec{
		MinConfinementClass: types.CC2,
		UIApps:              []types.UIApp{{Name: "code", Port: uiTestPort, Path: "/ide"}},
	})
}

// macDuo is two Mac window rigs on one run and one database: a opens windows, b is the replica that serves the
// browser desktop.
type macDuo struct {
	a, b     *macWindowRig
	dbA, dbB *windowLeaseDB
	pool     *pgxpool.Pool
	run      uuid.UUID
}

// newMacDuo builds the pair. busB false leaves b without a notice bus, so only its fence can end its streams.
func newMacDuo(t *testing.T, busB bool) *macDuo {
	t.Helper()
	shortWindowLeaseTiming(t)
	pool := throwawayPGPool(t)
	pg := store.NewPG(pool)
	d := &macDuo{a: newMacWindowRig(t), b: newMacWindowRig(t), dbA: &windowLeaseDB{pg: &pg}, dbB: &windowLeaseDB{pg: &pg}, pool: pool}
	shareWindowRun(d.b.h, d.a.h)
	d.run = d.a.h.run.ID
	windowRunRow(t, pool, d.run, d.a.h.owner)
	d.a.h.srv.cfg.Store = &macLeaseStore{macWindowStore: d.a.st, windowLeaseDB: d.dbA}
	d.b.h.srv.cfg.Store = &macLeaseStore{macWindowStore: d.b.st, windowLeaseDB: d.dbB}
	haWindowReplica(t, d.a.h.srv, "replica-a", pool)
	if busB {
		haWindowReplica(t, d.b.h.srv, "replica-b", pool)
	} else {
		haWindowReplica(t, d.b.h.srv, "replica-b", nil)
	}
	return d
}

// localDuo is newMacDuo for local windows, on a Linux VM run whose browser desktop is not otherwise view only.
type localDuo struct {
	a, b     *localWindowRig
	dbA, dbB *windowLeaseDB
	pool     *pgxpool.Pool
	run      uuid.UUID
}

func newLocalDuo(t *testing.T) *localDuo {
	t.Helper()
	shortWindowLeaseTiming(t)
	pool := throwawayPGPool(t)
	pg := store.NewPG(pool)
	d := &localDuo{a: newLocalWindowRig(t), b: newLocalWindowRig(t), dbA: &windowLeaseDB{pg: &pg}, dbB: &windowLeaseDB{pg: &pg}, pool: pool}
	shareWindowRun(d.b.h, d.a.h)
	d.run = d.a.h.run.ID
	windowRunRow(t, pool, d.run, d.a.h.owner)
	d.a.h.srv.cfg.Store = &localLeaseStore{localWindowStore: d.a.st, windowLeaseDB: d.dbA}
	d.b.h.srv.cfg.Store = &localLeaseStore{localWindowStore: d.b.st, windowLeaseDB: d.dbB}
	haWindowReplica(t, d.a.h.srv, "replica-a", pool)
	haWindowReplica(t, d.b.h.srv, "replica-b", pool)
	return d
}

// trackControl registers a browser desktop stream with control of run on srv and starts its keeper, as the
// stream's handler does. The returned context ends when the stream is ended.
func trackControl(t *testing.T, srv *Server, run uuid.UUID) context.Context {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	forget := srv.desktopControl.track(run, cancel)
	t.Cleanup(forget)
	srv.startWindowKeeper()
	return ctx
}

func ended(ctx context.Context) bool { return ctx.Err() != nil }

func leaseRow(t *testing.T, pool *pgxpool.Pool, run uuid.UUID) (grant uuid.UUID, surface, replica string, found bool) {
	t.Helper()
	rows, err := pool.Query(t.Context(), `SELECT grant_id, surface, replica FROM run_window_leases WHERE run_id = $1`, run)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if rows.Next() {
		if err := rows.Scan(&grant, &surface, &replica); err != nil {
			t.Fatal(err)
		}
		found = true
	}
	return grant, surface, replica, found
}

// A Mac window opened on A ends B's browser desktop stream with control before A's open returns, and the open
// waited out the other replicas.
func TestMacWindowEndsControlOnOtherReplica_PG(t *testing.T) {
	d := newMacDuo(t, true)
	stream := trackControl(t, d.b.h.srv, d.run)
	began := time.Now()
	w := d.a.mustOpen()
	if took := time.Since(began); took < windowYieldRemote() {
		t.Errorf("the open took %s, want at least the other replicas' wait of %s", took, windowYieldRemote())
	}
	if !ended(stream) {
		t.Fatal("B's stream with control was not ended before A's open returned")
	}
	if grant, surface, replica, ok := leaseRow(t, d.pool, d.run); !ok || grant != w.grantID || surface != macWindowSurface || replica != "replica-a" {
		t.Fatalf("lease row = %s %s %s found=%v, want A's window", grant, surface, replica, ok)
	}
}

// The same for a local window.
func TestLocalWindowEndsControlOnOtherReplica_PG(t *testing.T) {
	d := newLocalDuo(t)
	stream := trackControl(t, d.b.h.srv, d.run)
	began := time.Now()
	w := d.a.mustOpen()
	if took := time.Since(began); took < windowYieldRemote() {
		t.Errorf("the open took %s, want at least the other replicas' wait of %s", took, windowYieldRemote())
	}
	if !ended(stream) {
		t.Fatal("B's stream with control was not ended before A's open returned")
	}
	if grant, surface, replica, ok := leaseRow(t, d.pool, d.run); !ok || grant != w.grantID || surface != localWindowSurface || replica != "replica-a" {
		t.Fatalf("lease row = %s %s %s found=%v, want A's local window", grant, surface, replica, ok)
	}
}

// B has no notice bus, so only its fence reads the lease: its stream still ends within windowYieldRemote of A's
// claim, which is how long A's open waits.
func TestWindowFenceEndsControlWithoutNotice_PG(t *testing.T) {
	d := newMacDuo(t, false)
	stream := trackControl(t, d.b.h.srv, d.run)
	d.a.mustOpen()
	if !ended(stream) {
		t.Fatal("B's stream with control was not ended by its fence before A's open returned")
	}
}

// A replica that cannot read the lease table ends its streams with control once its last good read is older than
// windowFenceStale, and keeps them until then.
func TestWindowFenceUnreadableEndsControl(t *testing.T) {
	shortWindowLeaseTiming(t)
	rig := newMacWindowRig(t)
	db := &windowLeaseDB{}
	rig.h.srv.cfg.Store = &macLeaseStore{macWindowStore: rig.st, windowLeaseDB: db}
	haWindowReplica(t, rig.h.srv, "replica-b", nil)
	stream := trackControl(t, rig.h.srv, rig.h.run.ID)

	time.Sleep(3 * windowFenceEvery)
	if ended(stream) {
		t.Fatal("a stream was ended while the table was readable and free")
	}
	db.failRead.Store(true)
	failed := time.Now()
	deadline := windowFenceStale + 2*windowFenceEvery + 200*time.Millisecond
	macWindowEventually(t, "the unreadable table to end the stream", func() bool { return ended(stream) })
	if took := time.Since(failed); took > deadline {
		t.Errorf("the stream ended %s after the table became unreadable, want within %s", took, deadline)
	}
}

// A browser desktop only watches while another replica's window holds the lease, controls again once it closes,
// and only watches when the lease cannot be read.
func TestDesktopViewOnlyWhileWindowOpenOnOtherReplica_PG(t *testing.T) {
	d := newLocalDuo(t)
	ctx := t.Context()
	if d.b.h.srv.desktopViewOnly(ctx, d.b.h.run) {
		t.Fatal("view only with no window open anywhere")
	}
	w := d.a.mustOpen()
	if !d.b.h.srv.desktopViewOnly(ctx, d.b.h.run) {
		t.Fatal("B's desktop has control while A's window holds the lease")
	}
	d.a.h.srv.closeLocalWindow(ctx, w, localWindowEnd{reason: macWindowClosedByPerson})
	if d.b.h.srv.desktopViewOnly(ctx, d.b.h.run) {
		t.Fatal("B's desktop is still view only after A closed its window")
	}
	d.dbB.failRead.Store(true)
	if !d.b.h.srv.desktopViewOnly(ctx, d.b.h.run) {
		t.Fatal("B's desktop has control while it cannot read the lease")
	}
}

// B's open finds A's live row: it is refused as a window already open, and B's runner is never asked.
func TestSecondWindowOnOtherReplicaRefused_PG(t *testing.T) {
	d := newMacDuo(t, true)
	w := d.a.mustOpen()
	got, rf := d.b.open(macWindowTriggerCLI)
	if got != nil || rf == nil || rf.body.Reason != reasonMacWindowOpen {
		t.Fatalf("B's open = %v, %+v, want refused as %s", got, rf, reasonMacWindowOpen)
	}
	if n := d.b.sub.openCount(); n != 0 {
		t.Errorf("B's runner was asked %d times to open a window", n)
	}
	if grant, _, _, ok := leaseRow(t, d.pool, d.run); !ok || grant != w.grantID {
		t.Errorf("the lease row = %s found=%v, want A's window's kept", grant, ok)
	}
}

// A window whose lease cannot be renewed closes within the bound, with takeover.close reason lease_lost, and
// frees its row for another replica.
func TestWindowLeaseLostClosesWindow_PG(t *testing.T) {
	d := newMacDuo(t, true)
	w := d.a.mustOpen()
	d.dbA.failRenew.Store(true)
	closed := time.Now()
	row := d.a.closeRow()
	if row["reason"] != macWindowLeaseLost {
		t.Fatalf("takeover.close = %v, want reason %s", row, macWindowLeaseLost)
	}
	if bound := windowLeaseTTL + 2*windowFenceEvery + time.Second; time.Since(closed) > bound {
		t.Errorf("the window closed %s after the renews began to fail, want within %s", time.Since(closed), bound)
	}
	macWindowEventually(t, "the window to leave the registry", func() bool { return d.a.h.srv.macWindows.open(d.run) == nil })
	if !d.a.sub.session(0).closed.Load() {
		t.Error("the runner's window session was not closed")
	}
	if grant, _, _, ok := leaseRow(t, d.pool, d.run); ok && grant == w.grantID {
		// The release is best effort and the row lapses by itself.
		macWindowEventually(t, "the lost window's row to lapse or go", func() bool {
			g, _, _, ok := leaseRow(t, d.pool, d.run)
			return !ok || g != w.grantID
		})
	}
}

// A row another window took over (the renew answers false, not an error) also closes the window.
func TestWindowLeaseTakenOverClosesWindow_PG(t *testing.T) {
	d := newMacDuo(t, true)
	d.a.mustOpen()
	if _, err := d.pool.Exec(t.Context(), `UPDATE run_window_leases SET grant_id = $2 WHERE run_id = $1`, d.run, uuid.New()); err != nil {
		t.Fatal(err)
	}
	if row := d.a.closeRow(); row["reason"] != macWindowLeaseLost {
		t.Fatalf("takeover.close = %v, want reason %s", row, macWindowLeaseLost)
	}
}

// A window's close deletes its row, and another replica may then open one.
func TestWindowLeaseReleasedOnClose_PG(t *testing.T) {
	d := newMacDuo(t, true)
	w := d.a.mustOpen()
	if _, _, _, ok := leaseRow(t, d.pool, d.run); !ok {
		t.Fatal("no lease row while the window is open")
	}
	d.a.h.srv.closeMacWindow(t.Context(), w, macWindowClosedByPerson, "")
	if _, _, _, ok := leaseRow(t, d.pool, d.run); ok {
		t.Fatal("the lease row is still there after the window closed")
	}
	again, rf := d.b.open(macWindowTriggerCLI)
	if rf != nil {
		t.Fatalf("B's open after A closed: %+v", rf)
	}
	d.b.h.srv.closeMacWindow(t.Context(), again, macWindowClosedByPerson, "")
}

// With HA off no lease is claimed or read, and the open does not wait for other replicas.
func TestWindowLeasesOffWithoutHA(t *testing.T) {
	shortWindowLeaseTiming(t)
	windowFenceEvery, windowFenceStale = time.Second, 2*time.Second // a wait of 3s would be plain
	rig := newMacWindowRig(t)
	db := &windowLeaseDB{}
	rig.h.srv.cfg.Store = &macLeaseStore{macWindowStore: rig.st, windowLeaseDB: db}
	rig.h.srv.cfg.HA = false
	began := time.Now()
	rig.mustOpen()
	if took := time.Since(began); took >= windowYieldRemote()/2 {
		t.Errorf("the open took %s with HA off, want no wait", took)
	}
	if n := db.claims.Load(); n != 0 {
		t.Errorf("%d lease claims with HA off, want none", n)
	}
	if rig.h.srv.desktopViewOnly(t.Context(), rig.h.run) != rig.h.srv.macOSDesktopViewOnly(rig.h.run) {
		t.Error("desktopViewOnly read a lease with HA off")
	}
}
