// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package remote

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/federation"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

func eventually(t *testing.T, cond func() bool, within time.Duration, msg string) {
	t.Helper()
	deadline := time.Now().Add(within)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal(msg)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func check(t *testing.T, ok bool, msg string) {
	t.Helper()
	if !ok {
		t.Fatal(msg)
	}
}

func sameIDs(t *testing.T, want, got []uuid.UUID, msg string) {
	t.Helper()
	w, g := slices.Clone(want), slices.Clone(got)
	cmp := func(a, b uuid.UUID) int { return bytes.Compare(a[:], b[:]) }
	slices.SortFunc(w, cmp)
	slices.SortFunc(g, cmp)
	if !slices.Equal(w, g) {
		t.Fatalf("%s: want %v, got %v", msg, w, g)
	}
}

// liveFixture is one session the stored-row recheck covers, built as hub_recheck_test.go builds one.
type liveFixture struct {
	row   types.Runner
	link  *Link
	peer  *runnerwire.Peer
	local *runnerwire.LoopConn
	s     *hubSession
}

func personRunner(owner string) types.Runner {
	return types.Runner{ID: uuid.New(), Owner: owner, State: types.RunnerClaimed}
}

// setRecheckEvery sets storedRowRecheck for the Hub that NewHub builds next, and restores it after the test.
func setRecheckEvery(t *testing.T, d time.Duration) {
	t.Helper()
	old := storedRowRecheck
	storedRowRecheck = d
	t.Cleanup(func() { storedRowRecheck = old })
}

// addLiveSession puts a ready session for row into hub.sessions and registers it with addLive. wrap, when set,
// wraps the org end of the link.
func addLiveSession(t *testing.T, hub *Hub, row types.Runner, wrap func(runnerwire.Conn) runnerwire.Conn) *liveFixture {
	t.Helper()
	org, local := runnerwire.Loopback()
	var orgEnd runnerwire.Conn = org
	if wrap != nil {
		orgEnd = wrap(org)
	}
	t.Cleanup(func() { _ = local.Close() })
	link := &Link{}
	peer := link.AttachSession(orgEnd, runnerwire.PeerConfig{})
	if err := link.Ready(peer); err != nil {
		t.Fatal(err)
	}
	s := &hubSession{id: "session-" + row.ID.String(), peer: peer, link: link}
	id := s.id
	s.readyID.Store(&id)
	pr := perRunOf(row)
	s.perRun.Store(&pr)
	hub.mu.Lock()
	hub.sessions[row.ID] = s
	hub.mu.Unlock()
	hub.addLive(row.ID, s, link, peer, hub.clock.Now())
	return &liveFixture{row: row, link: link, peer: peer, local: local, s: s}
}

// waitRecheckIdle waits until no stored-row action is running.
func waitRecheckIdle(t *testing.T, hub *Hub) {
	t.Helper()
	eventually(t, func() bool {
		hub.mu.Lock()
		defer hub.mu.Unlock()
		return len(hub.rechecking) == 0
	}, 2*time.Second, "a stored-row action is still running")
}

func requireOffline(t *testing.T, fx *liveFixture) {
	t.Helper()
	eventually(t, func() bool { return !fx.link.Online() && !fx.peer.Online() }, 2*time.Second, "the session is still online")
}

func requireOnline(t *testing.T, fx *liveFixture) {
	t.Helper()
	check(t, fx.link.Online() && fx.peer.Online(), "the session ended")
}

// rowsOf serves a fixed set of rows by id, counting each call that read them.
type rowsOf struct {
	mu      sync.Mutex
	rows    map[uuid.UUID]types.Runner
	many    [][]uuid.UUID
	singles []uuid.UUID
}

func (r *rowsOf) set(row types.Runner) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rows[row.ID] = row
}

func (r *rowsOf) lookupMany(_ context.Context, ids []uuid.UUID) ([]types.Runner, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.many = append(r.many, slices.Clone(ids))
	var out []types.Runner
	for _, id := range ids {
		if row, ok := r.rows[id]; ok {
			out = append(out, row)
		}
	}
	return out, nil
}

func (r *rowsOf) lookup(_ context.Context, id uuid.UUID) (types.Runner, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.singles = append(r.singles, id)
	row, ok := r.rows[id]
	if !ok {
		return types.Runner{}, errors.New("not found")
	}
	return row, nil
}

func newRows(rows ...types.Runner) *rowsOf {
	r := &rowsOf{rows: map[uuid.UUID]types.Runner{}}
	for _, row := range rows {
		r.rows[row.ID] = row
	}
	return r
}

func TestHubRecheckAllReadsEachThingOncePerTick(t *testing.T) {
	setRecheckEvery(t, time.Hour)
	a, b := personRunner("alice"), personRunner("alice")
	c := personRunner("org")
	c.OwnerKind = types.RunnerOwnerOrg
	rows := newRows(a, b, c)
	var disabled, inactive atomic.Int32
	hub := NewHub(t.Context(), HubConfig{
		Lookup:     rows.lookup,
		LookupMany: rows.lookupMany,
		Disabled:   func(context.Context) bool { disabled.Add(1); return false },
		Inactive:   func(context.Context, types.Runner) (bool, error) { inactive.Add(1); return false, nil },
	})
	t.Cleanup(hub.Close)
	fa, fb, fc := addLiveSession(t, hub, a, nil), addLiveSession(t, hub, b, nil), addLiveSession(t, hub, c, nil)

	check(t, hub.recheckAll(t.Context()), "recheckAll reported a closed Hub")
	waitRecheckIdle(t, hub)

	rows.mu.Lock()
	defer rows.mu.Unlock()
	check(t, len(rows.many) == 1, "LookupMany must be called once")
	sameIDs(t, []uuid.UUID{a.ID, b.ID, c.ID}, rows.many[0], "LookupMany ids")
	check(t, len(rows.singles) == 0, "Lookup must not be called")
	check(t, disabled.Load() == 1, "Disabled must be read once")
	check(t, inactive.Load() == 2, "Inactive must be asked once for alice and once for the organisation runner")
	for _, fx := range []*liveFixture{fa, fb, fc} {
		requireOnline(t, fx)
	}
}

func TestHubRecheckAllEndsEachSessionAsItsRowSays(t *testing.T) {
	setRecheckEvery(t, time.Hour)
	a := personRunner("alice")
	a.State = types.RunnerRevoked
	b := personRunner("bob")
	c := personRunner("carol")
	c.Limits = &types.RunnerLimits{RunsAtOnce: 1, PerRun: types.RunnerAmounts{CPUMillis: 4000, MemoryMiB: 8192}}
	d := personRunner("dave")
	rows := newRows(a, b, c, d)
	var mu sync.Mutex
	var asked []uuid.UUID
	hub := NewHub(t.Context(), HubConfig{
		LookupMany: rows.lookupMany,
		Inactive: func(_ context.Context, rn types.Runner) (bool, error) {
			mu.Lock()
			asked = append(asked, rn.ID)
			mu.Unlock()
			return rn.Owner == "bob", nil
		},
	})
	t.Cleanup(hub.Close)
	fa, fb, fd := addLiveSession(t, hub, a, nil), addLiveSession(t, hub, b, nil), addLiveSession(t, hub, d, nil)
	fc := addLiveSession(t, hub, c, nil)
	stale := perRunLimits{cpuMillis: 2000, memoryMiB: 4096}
	fc.s.perRun.Store(&stale)

	check(t, hub.recheckAll(t.Context()), "recheckAll reported a closed Hub")
	waitRecheckIdle(t, hub)

	requireOffline(t, fa)
	requireOffline(t, fb)
	requireOffline(t, fc)
	requireOnline(t, fd)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	for {
		f, err := fa.local.ReadFrame(ctx)
		if err != nil {
			t.Fatalf("no REVOKED frame reached the revoked runner: %v", err)
		}
		if f.Type == runnerwire.TypeRevoked {
			break
		}
	}
	mu.Lock()
	defer mu.Unlock()
	check(t, !slices.Contains(asked, a.ID), "Inactive was asked about a revoked row")
}

// A tick whose read fails moves nothing: the sessions stay up, and a revoked row is revoked once read, but only until
// the deadline the last confirming read set. Past it an unread session ends with the retryable reset, not REVOKED.
func TestHubRecheckAllSkipsATickItCannotRead(t *testing.T) {
	setRecheckEvery(t, time.Hour)
	a, b := personRunner("alice"), personRunner("bob")
	a.State, b.State = types.RunnerRevoked, types.RunnerRevoked
	var mode atomic.Int32
	var disabled atomic.Int32
	hub, clk := clockedHub(t, HubConfig{
		LookupMany: func(_ context.Context, ids []uuid.UUID) ([]types.Runner, error) {
			if mode.Load() == 1 {
				return []types.Runner{b}, nil
			}
			return nil, errors.New("store down")
		},
		Disabled: func(context.Context) bool { disabled.Add(1); return false },
	})
	fa, fb := addLiveSession(t, hub, a, nil), addLiveSession(t, hub, b, nil)

	check(t, hub.recheckAll(t.Context()), "recheckAll reported a closed Hub")
	clk.Advance(maxUnconfirmedAuthority - time.Nanosecond)
	requireAuthorized(t, hub, fa)
	requireAuthorized(t, hub, fb)
	check(t, disabled.Load() == 0, "Disabled was read although no row was")

	mode.Store(1)
	check(t, hub.recheckAll(t.Context()), "recheckAll reported a closed Hub")
	requireControl(t, fb, runnerwire.TypeRevoked, "runner_revoked")
	requireAuthorized(t, hub, fa)

	mode.Store(0)
	check(t, hub.recheckAll(t.Context()), "recheckAll reported a closed Hub")
	clk.Advance(time.Nanosecond)
	requireFenced(t, hub, fa)
	requireAuthorityReset(t, fa)
}

// A healthy row read with a failing owner check renews no authority for that owner's sessions, nor does a confirmed
// deactivation whose GOAWAY has not run: they end by the deadline their last confirmed read set, while another owner
// whose check answered active stays online.
func TestHubRecheckAllRenewsOnlySessionsWhoseOwnerCheckAnswered(t *testing.T) {
	setRecheckEvery(t, time.Hour)
	a, b, c := personRunner("alice"), personRunner("bob"), personRunner("carol")
	rows := newRows(a, b, c)
	var aliceDown atomic.Bool
	hub, clk := clockedHub(t, HubConfig{
		LookupMany: rows.lookupMany,
		Inactive: func(_ context.Context, rn types.Runner) (bool, error) {
			if rn.Owner == "alice" && aliceDown.Load() {
				return false, errors.New("owner store down")
			}
			return rn.Owner == "carol", nil
		},
	})
	fa, fb, fc := addLiveSession(t, hub, a, nil), addLiveSession(t, hub, b, nil), addLiveSession(t, hub, c, nil)
	// carol's stored-row action is still running, so her GOAWAY does not end the session in this tick.
	check(t, hub.claimRecheck(fc.peer), "carol's session was already being rechecked")
	carolDeadline, _ := authorityOf(hub, fc.peer)

	clk.Advance(maxUnconfirmedAuthority / 2)
	aliceDown.Store(true)
	check(t, hub.recheckAll(t.Context()), "recheckAll reported a closed Hub")
	requireOnline(t, fa)
	requireOnline(t, fb)
	got, _ := authorityOf(hub, fc.peer)
	check(t, got.Equal(carolDeadline), "an inactive owner's deadline moved")

	clk.Advance(maxUnconfirmedAuthority/2 + time.Nanosecond)
	requireFenced(t, hub, fa)
	requireAuthorityReset(t, fa)
	requireFenced(t, hub, fc)
	requireAuthorized(t, hub, fb)
}

func TestHubRecheckAllFallsBackToLookup(t *testing.T) {
	setRecheckEvery(t, time.Hour)
	a, b := personRunner("alice"), personRunner("bob")
	a.State = types.RunnerRevoked
	rows := newRows(a, b)
	hub := NewHub(t.Context(), HubConfig{Lookup: rows.lookup})
	t.Cleanup(hub.Close)
	fa, fb := addLiveSession(t, hub, a, nil), addLiveSession(t, hub, b, nil)

	check(t, hub.recheckAll(t.Context()), "recheckAll reported a closed Hub")
	requireOffline(t, fa)
	waitRecheckIdle(t, hub)
	requireOnline(t, fb)

	rows.mu.Lock()
	defer rows.mu.Unlock()
	sameIDs(t, []uuid.UUID{a.ID, b.ID}, rows.singles, "Lookup is called once per live runner")
}

func TestHubRecheckAllEndsStalledSessionsTogether(t *testing.T) {
	setRecheckEvery(t, time.Hour)
	a, b := personRunner("alice"), personRunner("bob")
	a.State, b.State = types.RunnerRevoked, types.RunnerRevoked
	rows := newRows(a, b)
	hub := NewHub(t.Context(), HubConfig{LookupMany: rows.lookupMany})
	t.Cleanup(hub.Close)
	var stalls []*stallConn
	wrap := func(c runnerwire.Conn) runnerwire.Conn {
		sc := &stallConn{Conn: c, blocked: make(chan struct{}), closed: make(chan struct{})}
		stalls = append(stalls, sc)
		return sc
	}
	fa, fb := addLiveSession(t, hub, a, wrap), addLiveSession(t, hub, b, wrap)
	for _, sc := range stalls {
		sc.stalled.Store(true)
	}

	start := time.Now()
	check(t, hub.recheckAll(t.Context()), "recheckAll reported a closed Hub")
	check(t, time.Since(start) < 500*time.Millisecond, "recheckAll waited for the stalled links")
	// Each Revoke waits out its own 1 s bound, so calls run one after another would take 2 s or more.
	eventually(t, func() bool { return !fa.peer.Online() && !fb.peer.Online() }, 1800*time.Millisecond, "the stalled links did not end together")
	requireOffline(t, fa)
	requireOffline(t, fb)
}

func TestHubRecheckAllDoesNotWaitOnAHeldSlot(t *testing.T) {
	const every = 100 * time.Millisecond
	setRecheckEvery(t, every)
	a, b := personRunner("alice"), personRunner("bob")
	a.Limits = &types.RunnerLimits{RunsAtOnce: 1, PerRun: types.RunnerAmounts{CPUMillis: 4000, MemoryMiB: 8192}}
	rows := newRows(a, b)
	hub := NewHub(t.Context(), HubConfig{LookupMany: rows.lookupMany})
	t.Cleanup(hub.Close)
	fa, fb := addLiveSession(t, hub, a, nil), addLiveSession(t, hub, b, nil)
	stale := perRunLimits{cpuMillis: 2000, memoryMiB: 4096}
	fa.s.perRun.Store(&stale)

	// An admission in flight holds the runner's slot: A's action waits on it.
	fa.s.mu.Lock()
	var release sync.Once
	unlock := func() { release.Do(fa.s.mu.Unlock) }
	t.Cleanup(unlock)
	eventually(t, func() bool {
		hub.mu.Lock()
		defer hub.mu.Unlock()
		return hub.rechecking[fa.peer]
	}, 2*time.Second, "the first tick did not start A's action")

	b.State = types.RunnerRevoked
	rows.set(b)
	within := 2*every + 300*time.Millisecond // two periods, and a scheduling allowance for -race
	eventually(t, func() bool { return !fb.link.Online() }, within, "B's revocation waited on A's held slot")
	check(t, fa.link.Online(), "A ended while its slot was held")

	unlock()
	requireOffline(t, fa)
}

// Two live peers of one runner (a reconnect before the old session's entry is gone) are rechecked on their own: the
// old one's action still running does not skip the new one.
func TestHubRecheckAllClaimsEachPeerOfARunner(t *testing.T) {
	setRecheckEvery(t, time.Hour)
	a := personRunner("alice")
	a.State = types.RunnerRevoked
	rows := newRows(a)
	hub := NewHub(t.Context(), HubConfig{LookupMany: rows.lookupMany})
	t.Cleanup(hub.Close)
	fx := addLiveSession(t, hub, a, nil)
	orgNew, localNew := runnerwire.Loopback()
	t.Cleanup(func() { _ = localNew.Close() })
	newPeer := fx.link.AttachSession(orgNew, runnerwire.PeerConfig{})
	if err := fx.link.Ready(newPeer); err != nil {
		t.Fatal(err)
	}
	fx.s.mu.Lock()
	fx.s.peer = newPeer
	fx.s.mu.Unlock()
	hub.addLive(a.ID, fx.s, fx.link, newPeer, hub.clock.Now())
	check(t, hub.claimRecheck(fx.peer), "the old session's action could not be marked running")

	check(t, hub.recheckAll(t.Context()), "recheckAll reported a closed Hub")
	eventually(t, func() bool { return !newPeer.Online() }, 2*time.Second, "the new session was skipped")
	hub.releaseRecheck(fx.peer)
	waitRecheckIdle(t, hub)
}

// fakeClock is a controlled hubClock: time moves only in Advance, which runs each due timer itself.
type fakeClock struct {
	mu     sync.Mutex
	now    time.Time
	timers []*fakeTimer
	// armed is closed and replaced whenever a timer is armed, for waitArmed.
	armed chan struct{}
}

type fakeTimer struct {
	at   time.Time
	f    func()
	done bool
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) AfterFunc(d time.Duration, f func()) func() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	tm := &fakeTimer{at: c.now.Add(d), f: f}
	c.timers = append(c.timers, tm)
	close(c.armed)
	c.armed = make(chan struct{})
	return func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		was := !tm.done
		tm.done = true
		return was
	}
}

// Advance moves the clock on by d. Each timer due on the way runs in deadline order, in the caller's goroutine, with
// the clock reading its own instant, so a test sees its effect once Advance returns.
func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	target := c.now.Add(d)
	for {
		var next *fakeTimer
		for _, tm := range c.timers {
			if !tm.done && !tm.at.After(target) && (next == nil || tm.at.Before(next.at)) {
				next = tm
			}
		}
		if next == nil {
			break
		}
		next.done = true
		if next.at.After(c.now) {
			c.now = next.at
		}
		c.mu.Unlock()
		next.f()
		c.mu.Lock()
	}
	c.now = target
	c.timers = slices.DeleteFunc(c.timers, func(tm *fakeTimer) bool { return tm.done })
	c.mu.Unlock()
}

// Skip moves the clock on by d without running any timer, as when a timer's callback runs late. Advance(0) then
// runs those that are due.
func (c *fakeClock) Skip(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// waitArmed waits until a timer is armed d from now.
func (c *fakeClock) waitArmed(t *testing.T, ctx context.Context, d time.Duration) {
	t.Helper()
	for {
		c.mu.Lock()
		armed := c.armed
		found := slices.ContainsFunc(c.timers, func(tm *fakeTimer) bool { return !tm.done && tm.at.Equal(c.now.Add(d)) })
		c.mu.Unlock()
		if found {
			return
		}
		select {
		case <-armed:
		case <-ctx.Done():
			t.Fatalf("no timer was armed %v from now: %v", d, ctx.Err())
		}
	}
}

// clockedHub is NewHub on a controlled clock, closed after the test.
func clockedHub(t *testing.T, cfg HubConfig) (*Hub, *fakeClock) {
	t.Helper()
	hub := NewHub(t.Context(), cfg)
	clk := &fakeClock{now: time.Unix(1_800_000_000, 0), armed: make(chan struct{})}
	hub.clock = clk
	t.Cleanup(hub.Close)
	return hub, clk
}

// requireAuthorized checks that fx's session still admits work, on its link and in Hub.Online.
func requireAuthorized(t *testing.T, hub *Hub, fx *liveFixture) {
	t.Helper()
	check(t, fx.link.Online() && fx.peer.Online() && hub.Online(fx.row.ID), "the session stopped admitting work")
}

// requireFenced checks, with no wait, that fx's session admits no work: its expiry fences before any write.
func requireFenced(t *testing.T, hub *Hub, fx *liveFixture) {
	t.Helper()
	check(t, !fx.link.Online(), "the expired session's link still admits work")
	check(t, !hub.Online(fx.row.ID), "the expired session still reads online")
}

// requireControl reads fx's runner end to its first control frame, requires it to be kind with reason, and waits for
// the org to close the peer.
func requireControl(t *testing.T, fx *liveFixture, kind runnerwire.Type, reason string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	for {
		f, err := fx.local.ReadFrame(ctx)
		if err != nil {
			t.Fatalf("no %s frame reached the runner: %v", kind, err)
		}
		if f.Type != runnerwire.TypeRevoked && f.Type != runnerwire.TypeGoaway {
			continue
		}
		var r runnerwire.Reason
		if f.Type != kind || runnerwire.Unmarshal(f.Payload, &r) != nil || r.Reason != reason {
			t.Fatalf("the runner was sent %s %q, want %s %q", f.Type, r.Reason, kind, reason)
		}
		break
	}
	select {
	case <-fx.peer.Done():
	case <-ctx.Done():
		t.Fatal("the org did not close the ended peer")
	}
}

// requireAuthorityReset requires the retryable fresh-session reset of an unconfirmed session, never REVOKED.
func requireAuthorityReset(t *testing.T, fx *liveFixture) {
	t.Helper()
	requireControl(t, fx, runnerwire.TypeGoaway, runnerwire.ReasonAuthorityUnconfirmed)
}

func authorityOf(hub *Hub, peer *runnerwire.Peer) (deadline time.Time, expired bool) {
	hub.mu.Lock()
	defer hub.mu.Unlock()
	a := hub.live[peer].auth
	return a.deadline, a.expired
}

// Repeated failed reads leave the deadline where admission set it: the session admits work up to it and is fenced and
// reset exactly at it.
func TestHubAuthorityRepeatedReadFailuresResetAtTheDeadline(t *testing.T) {
	setRecheckEvery(t, time.Hour)
	a := personRunner("alice")
	var reads atomic.Int32
	hub, clk := clockedHub(t, HubConfig{LookupMany: func(context.Context, []uuid.UUID) ([]types.Runner, error) {
		reads.Add(1)
		return nil, errors.New("store down")
	}})
	fx := addLiveSession(t, hub, a, nil)
	want := clk.Now().Add(maxUnconfirmedAuthority)
	for range 2 {
		clk.Advance(authorityRefresh)
		check(t, hub.recheckAll(t.Context()), "recheckAll reported a closed Hub")
		requireAuthorized(t, hub, fx)
	}
	clk.Advance(authorityRefresh - time.Nanosecond)
	requireAuthorized(t, hub, fx)
	deadline, expired := authorityOf(hub, fx.peer)
	check(t, deadline.Equal(want) && !expired, "a failed read moved the deadline")

	clk.Advance(time.Nanosecond)
	check(t, clk.Now().Equal(want), "the clock is not at the deadline")
	requireFenced(t, hub, fx)
	requireAuthorityReset(t, fx)
	check(t, reads.Load() == 2, "the recheck did not read twice")
}

// A partial answer refreshes only the runners it names: the one left out is reset at its own deadline, alone.
func TestHubAuthorityPartialReadResetsOnlyTheMissingPeer(t *testing.T) {
	setRecheckEvery(t, time.Hour)
	a, b := personRunner("alice"), personRunner("bob")
	hub, clk := clockedHub(t, HubConfig{LookupMany: func(context.Context, []uuid.UUID) ([]types.Runner, error) {
		return []types.Runner{b}, nil
	}})
	fa, fb := addLiveSession(t, hub, a, nil), addLiveSession(t, hub, b, nil)
	for range 2 {
		clk.Advance(authorityRefresh)
		check(t, hub.recheckAll(t.Context()), "recheckAll reported a closed Hub")
	}
	clk.Advance(authorityRefresh - time.Nanosecond)
	requireAuthorized(t, hub, fa)
	clk.Advance(time.Nanosecond)
	requireFenced(t, hub, fa)
	requireAuthorized(t, hub, fb)
	requireAuthorityReset(t, fa)
	requireAuthorized(t, hub, fb)

	// b's deadline is its last read's start, at 2 refreshes, plus the bound.
	clk.Advance(2*authorityRefresh - time.Nanosecond)
	requireAuthorized(t, hub, fb)
	clk.Advance(time.Nanosecond)
	requireFenced(t, hub, fb)
	requireAuthorityReset(t, fb)
}

// A read that lands before the deadline after failed ones moves it, to that read's start plus the bound.
func TestHubAuthorityRecoveryBeforeTheDeadlineKeepsTheSession(t *testing.T) {
	setRecheckEvery(t, time.Hour)
	a := personRunner("alice")
	var up atomic.Bool
	hub, clk := clockedHub(t, HubConfig{LookupMany: func(context.Context, []uuid.UUID) ([]types.Runner, error) {
		if up.Load() {
			return []types.Runner{a}, nil
		}
		return nil, errors.New("store down")
	}})
	fx := addLiveSession(t, hub, a, nil)
	for range 2 {
		clk.Advance(authorityRefresh)
		check(t, hub.recheckAll(t.Context()), "recheckAll reported a closed Hub")
	}
	clk.Advance(authorityRefresh - time.Second)
	up.Store(true)
	readAt := clk.Now()
	check(t, hub.recheckAll(t.Context()), "recheckAll reported a closed Hub")
	clk.Advance(time.Second)
	requireAuthorized(t, hub, fx)
	deadline, _ := authorityOf(hub, fx.peer)
	check(t, deadline.Equal(readAt.Add(maxUnconfirmedAuthority)), "the recovered read did not move the deadline to its start plus the bound")

	up.Store(false)
	clk.Advance(deadline.Sub(clk.Now()) - time.Nanosecond)
	requireAuthorized(t, hub, fx)
	clk.Advance(time.Nanosecond)
	requireFenced(t, hub, fx)
	requireAuthorityReset(t, fx)
}

// A read still in flight at the deadline does not hold the session up, and its late answer does not revive it.
func TestHubAuthorityLateLookupDoesNotReviveAnExpiredPeer(t *testing.T) {
	setRecheckEvery(t, time.Hour)
	a := personRunner("alice")
	started, release := make(chan struct{}), make(chan struct{})
	hub, clk := clockedHub(t, HubConfig{LookupMany: func(context.Context, []uuid.UUID) ([]types.Runner, error) {
		close(started)
		<-release
		return []types.Runner{a}, nil
	}})
	fx := addLiveSession(t, hub, a, nil)
	clk.Advance(2 * authorityRefresh)
	done := make(chan bool, 1)
	go func() { done <- hub.recheckAll(t.Context()) }()
	<-started

	clk.Advance(authorityRefresh)
	requireFenced(t, hub, fx)
	deadline, expired := authorityOf(hub, fx.peer)
	check(t, expired, "the deadline passed with the read in flight, and the peer did not expire")

	close(release)
	check(t, <-done, "recheckAll reported a closed Hub")
	requireFenced(t, hub, fx)
	after, stillExpired := authorityOf(hub, fx.peer)
	check(t, stillExpired && after.Equal(deadline), "the late answer re-armed the expired peer")
	requireAuthorityReset(t, fx)
}

// A reset frame stuck behind a stalled write does not delay the fence, and the peer closes at the frame's own bound.
func TestHubAuthorityExpiryDoesNotWaitOnAStalledLink(t *testing.T) {
	setRecheckEvery(t, time.Hour)
	a := personRunner("alice")
	hub, clk := clockedHub(t, HubConfig{LookupMany: func(context.Context, []uuid.UUID) ([]types.Runner, error) { return nil, nil }})
	var sc *stallConn
	fx := addLiveSession(t, hub, a, func(c runnerwire.Conn) runnerwire.Conn {
		sc = &stallConn{Conn: c, blocked: make(chan struct{}), closed: make(chan struct{})}
		return sc
	})
	sc.stalled.Store(true)
	clk.Advance(maxUnconfirmedAuthority)
	requireFenced(t, hub, fx)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	select {
	case <-sc.blocked: // the reset's write is stuck, and its bound is armed before it
	case <-ctx.Done():
		t.Fatal("the reset frame was never written")
	}
	check(t, fx.peer.Online(), "the stalled peer closed before its bound")
	clk.Advance(authorityResetBound)
	select {
	case <-fx.peer.Done():
	case <-ctx.Done():
		t.Fatal("the stalled peer was not closed at the reset's bound")
	}
}

// The expiry of a replaced peer touches that peer alone: its replacement stays connected until its own deadline.
func TestHubAuthorityExpiryLeavesTheReplacementConnected(t *testing.T) {
	setRecheckEvery(t, time.Hour)
	a := personRunner("alice")
	hub, clk := clockedHub(t, HubConfig{LookupMany: func(context.Context, []uuid.UUID) ([]types.Runner, error) { return nil, nil }})
	old := addLiveSession(t, hub, a, nil)
	clk.Advance(2 * authorityRefresh)

	// A reconnect: the session's new peer is live while the old peer's entry and timer are still there.
	org, local := runnerwire.Loopback()
	t.Cleanup(func() { _ = local.Close() })
	link := &Link{}
	peer := link.AttachSession(org, runnerwire.PeerConfig{})
	if err := link.Ready(peer); err != nil {
		t.Fatal(err)
	}
	old.s.mu.Lock()
	old.s.peer, old.s.link = peer, link
	old.s.mu.Unlock()
	hub.addLive(a.ID, old.s, link, peer, clk.Now())
	replacement := &liveFixture{row: a, link: link, peer: peer, local: local, s: old.s}

	clk.Advance(authorityRefresh)
	check(t, !old.link.Online(), "the old peer's link still admits work")
	requireAuthorityReset(t, old)
	requireAuthorized(t, hub, replacement)

	clk.Advance(2*authorityRefresh - time.Nanosecond)
	requireAuthorized(t, hub, replacement)
	clk.Advance(time.Nanosecond)
	requireFenced(t, hub, replacement)
	requireAuthorityReset(t, replacement)
}

// The recheck loop itself, on a controlled clock, with each healthy read taking a second: the session survives every
// cycle, many bounds long.
func TestHubAuthorityHealthySessionSurvivesManyRecheckCycles(t *testing.T) {
	setRecheckEvery(t, authorityRefresh)
	a := personRunner("alice")
	calls, proceed := make(chan struct{}), make(chan struct{})
	hub, clk := clockedHub(t, HubConfig{LookupMany: func(ctx context.Context, _ []uuid.UUID) ([]types.Runner, error) {
		select {
		case calls <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		select {
		case <-proceed:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		return []types.Runner{a}, nil
	}})
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	fx := addLiveSession(t, hub, a, nil)
	clk.waitArmed(t, ctx, authorityRefresh) // the loop's first tick
	const cycles = 12
	clk.Advance(authorityRefresh)
	for i := range cycles {
		select {
		case <-calls: // the loop is reading: the last cycle's read has been applied
		case <-ctx.Done():
			t.Fatalf("cycle %d: the recheck loop did not read", i)
		}
		clk.Advance(time.Second)
		proceed <- struct{}{}
		clk.Advance(authorityRefresh - time.Second)
		requireAuthorized(t, hub, fx)
		_, expired := authorityOf(hub, fx.peer)
		check(t, !expired, "a healthy session expired")
	}
	check(t, clk.Now().Sub(time.Unix(1_800_000_000, 0)) > 4*maxUnconfirmedAuthority, "the cycles did not span several bounds")
}

// End to end with a real runner client: an unconfirmed session is reset, not revoked. The runner's revocation latch
// stays clear, its reconnect while the store is down is refused, and the next one is admitted as a fresh session.
func TestHubAuthorityResetReconnectsAFreshSession(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	pub, key, _ := ed25519.GenerateKey(rand.Reader)
	row := types.Runner{ID: uuid.New(), PublicKey: pub, State: types.RunnerClaimed, OrgURLSHA256: federation.OrgURLSHA256("https://org.example")}
	var down atomic.Bool
	link := &Link{}
	sub := New(row.ID.String(), link, Options{})
	hub, clk := clockedHub(t, HubConfig{OrgURL: "https://org.example",
		Lookup: func(context.Context, uuid.UUID) (types.Runner, error) {
			if down.Load() {
				return types.Runner{}, errors.New("store down")
			}
			return row, nil
		},
		Admit: func(context.Context, types.Runner) (Admission, error) {
			return Admission{Substrate: sub, Link: link,
				Pending:        func(context.Context) ([]runnerwire.PendingAction, error) { return nil, nil },
				BeginInventory: func(context.Context, string) error { return nil },
				StatePage:      func(context.Context, string, runnerwire.StatePage) error { return nil },
				Event:          func(context.Context, runnerwire.Event) error { return nil },
			}, nil
		},
	})
	online, resumed := make(chan *runnerwire.Peer, 4), make(chan bool, 4)
	hooks := sessionHooks(online, resumed)
	var revoked, dials atomic.Int32
	hooks.Revoked = func(context.Context) error { revoked.Add(1); return nil }
	served := make(chan error, 4)
	client, err := runnerwire.NewClient(runnerwire.ClientConfig{OrgURL: "https://org.example", RunnerID: row.ID.String(), PrivateKey: key, Hooks: hooks,
		Dial: func(context.Context) (runnerwire.Conn, error) {
			if dials.Add(1) == 3 {
				down.Store(false)
			}
			org, run := runnerwire.Loopback()
			go func() { served <- hub.Serve(ctx, org, row.ID) }()
			return run, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- client.Run(ctx) }()
	check(t, !awaitValue(t, ctx, resumed), "the first session resumed")
	awaitValue(t, ctx, online)
	clk.waitArmed(t, ctx, maxUnconfirmedAuthority) // the session is live, its deadline armed

	down.Store(true)
	clk.Advance(maxUnconfirmedAuthority)
	check(t, !link.Online(), "the unconfirmed session still admits work")
	awaitValue(t, ctx, served) // the reset session's Serve returns
	if err := awaitValue(t, ctx, served); !errors.Is(err, runnerwire.ErrAuth) {
		t.Fatalf("a reconnect while the store is down: %v, want refused", err)
	}
	check(t, !awaitValue(t, ctx, resumed), "the session after the reset resumed")
	awaitValue(t, ctx, online)
	check(t, revoked.Load() == 0, "the runner's revocation latch was set")
	check(t, dials.Load() == 3, "the runner did not redial after the reset")
	select {
	case err := <-done:
		t.Fatalf("the runner stopped: %v", err)
	default:
	}
}

// A deadline already reached when admission would register the peer is refused, and nothing is registered.
func TestHubAuthorityAdmissionRefusesAnElapsedDeadline(t *testing.T) {
	hub, clk := clockedHub(t, HubConfig{})
	org, local := runnerwire.Loopback()
	t.Cleanup(func() { _ = local.Close() })
	link := &Link{}
	peer := link.AttachSession(org, runnerwire.PeerConfig{})
	err := hub.addLive(uuid.New(), &hubSession{}, link, peer, clk.Now().Add(-maxUnconfirmedAuthority))
	check(t, errors.Is(err, errAuthorityLapsed), "an elapsed deadline was not refused")
	hub.mu.Lock()
	defer hub.mu.Unlock()
	check(t, len(hub.live) == 0, "a refused peer was registered")
}

// A resumed session whose post-resume Pending read is held across the bound is never made READY: its link refuses
// dispatch while the read is held, at the deadline and after the read returns, and the session is not admitted.
func TestHubAuthorityResumeHeldPendingReadIsNeverReady(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	pub, key, _ := ed25519.GenerateKey(rand.Reader)
	row := types.Runner{ID: uuid.New(), PublicKey: pub, State: types.RunnerClaimed, OrgURLSHA256: federation.OrgURLSHA256("https://org.example")}
	link := &Link{}
	sub := New(row.ID.String(), link, Options{})
	var hold, down atomic.Bool
	var heldCalls, readies atomic.Int32
	held, release := make(chan struct{}), make(chan struct{})
	hub, clk := clockedHub(t, HubConfig{OrgURL: "https://org.example",
		Lookup: func(context.Context, uuid.UUID) (types.Runner, error) {
			if down.Load() {
				return types.Runner{}, errors.New("store down")
			}
			return row, nil
		},
		Admit: func(context.Context, types.Runner) (Admission, error) {
			return Admission{Substrate: sub, Link: link,
				Pending: func(ctx context.Context) ([]runnerwire.PendingAction, error) {
					// Under hold, the resume's first read (before AUTH_OK) answers; its post-resume read is held,
					// with the store down from then on so no recheck confirms the session meanwhile.
					if hold.Load() && heldCalls.Add(1) == 2 {
						down.Store(true)
						close(held)
						select {
						case <-release:
						case <-ctx.Done():
							return nil, ctx.Err()
						}
					}
					return nil, nil
				},
				BeginInventory: func(context.Context, string) error { return nil },
				StatePage:      func(context.Context, string, runnerwire.StatePage) error { return nil },
				Event:          func(context.Context, runnerwire.Event) error { return nil },
				Ready:          func() { readies.Add(1) },
			}, nil
		},
	})
	online, resumed := make(chan *runnerwire.Peer, 4), make(chan bool, 4)
	connections := make(chan *lostEvent, 4)
	served := make(chan error, 4)
	client, err := runnerwire.NewClient(runnerwire.ClientConfig{OrgURL: "https://org.example", RunnerID: row.ID.String(), PrivateKey: key,
		Hooks: sessionHooks(online, resumed),
		Dial: func(context.Context) (runnerwire.Conn, error) {
			org, run := runnerwire.Loopback()
			go func() { served <- hub.Serve(ctx, org, row.ID) }()
			fault := &lostEvent{Conn: run}
			connections <- fault
			return fault, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 2)
	go func() { done <- client.Connect(ctx) }()
	check(t, !awaitValue(t, ctx, resumed), "the first session resumed")
	p := awaitValue(t, ctx, online)
	for !hub.Online(row.ID) { // the hub has taken the first session's READY, so it can be resumed
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(time.Millisecond):
		}
	}
	fault := awaitValue(t, ctx, connections)
	fault.lose.Store(true)
	if err := p.Event(ctx, runnerwire.Event{Kind: runnerwire.EventSpool}); err == nil {
		t.Fatal("event fault did not fire")
	}
	awaitValue(t, ctx, done)
	awaitValue(t, ctx, served)

	hold.Store(true)
	go func() { done <- client.Connect(ctx) }()
	select {
	case <-held:
	case <-ctx.Done():
		t.Fatal("the reconnect never reached a resumed session's post-resume Pending read")
	}
	refused := func(when string) {
		t.Helper()
		check(t, !link.Online(), when+": the link admits dispatch")
		if err := link.Call(ctx, "probe", nil, nil); !errors.Is(err, runner.ErrRunnerOffline) {
			t.Fatalf("%s: a call on the link: %v, want refused offline", when, err)
		}
		check(t, !hub.Online(row.ID), when+": the runner reads online")
	}
	refused("with the read held")
	link.mu.Lock()
	heldPeer := link.peer
	link.mu.Unlock()
	clk.Advance(maxUnconfirmedAuthority)
	refused("at the deadline")
	awaitValue(t, ctx, heldPeer.Done()) // the expiry's reset closes the peer before the read returns
	close(release)
	if err := awaitValue(t, ctx, served); !errors.Is(err, errAuthorityLapsed) {
		t.Fatalf("the held resume ended with %v, want its authority lapsed", err)
	}
	refused("after the read returned")
	check(t, readies.Load() == 1, "the held resume was made READY")
	awaitValue(t, ctx, done)
}

// A current-activity check whose row lookup outlasts the peer's bound moves no idle clock; before the bound it does.
func TestHubAuthorityFencedPeerMovesNoIdleClock(t *testing.T) {
	setRecheckEvery(t, time.Hour)
	a := personRunner("alice")
	var block atomic.Bool
	started, release := make(chan struct{}), make(chan struct{})
	hub, clk := clockedHub(t, HubConfig{Lookup: func(context.Context, uuid.UUID) (types.Runner, error) {
		if block.Load() {
			close(started)
			<-release
		}
		return a, nil
	}})
	fx := addLiveSession(t, hub, a, nil)
	var activity atomic.Int32
	adm := Admission{Activity: func(context.Context, uuid.UUID) error { activity.Add(1); return nil }}

	check(t, hub.currentActivity(t.Context(), a, adm, fx.s, fx.peer, uuid.New()) == nil, "an authorized peer's activity was refused")
	check(t, activity.Load() == 1, "an authorized peer's activity did not reach the store")

	block.Store(true)
	got := make(chan error, 1)
	go func() { got <- hub.currentActivity(t.Context(), a, adm, fx.s, fx.peer, uuid.New()) }()
	<-started
	clk.Advance(maxUnconfirmedAuthority)
	check(t, !hub.Online(a.ID), "the fenced peer reads online while its activity check holds the slot")
	block.Store(false)
	close(release)
	check(t, errors.Is(<-got, runnerwire.ErrNotReady), "a fenced peer's delayed activity check was not refused")
	check(t, activity.Load() == 1, "a fenced peer moved the idle clock")
	check(t, errors.Is(hub.currentActivity(t.Context(), a, adm, fx.s, fx.peer, uuid.New()), runnerwire.ErrNotReady), "a fenced peer's new activity check was not refused")
	check(t, activity.Load() == 1, "a fenced peer moved the idle clock")
}

// freshReadyFixture is a fresh session through configureAdmission, past its final STATE page and waiting on READY,
// the current session of runner id in hub, tracked with its deadline armed from now.
type freshReadyFixture struct {
	id      uuid.UUID
	link    *Link
	peer    *runnerwire.Peer
	s       *hubSession
	ready   func() error
	readies atomic.Int32
}

func newFreshReady(t *testing.T, hub *Hub, clk *fakeClock) *freshReadyFixture {
	t.Helper()
	org, local := runnerwire.Loopback()
	t.Cleanup(func() { _ = local.Close() })
	fx := &freshReadyFixture{id: uuid.New(), link: &Link{}}
	fx.s = &hubSession{hub: hub, id: "session-" + fx.id.String()}
	a := Admission{Link: fx.link,
		StatePage: func(context.Context, string, runnerwire.StatePage) error { return nil },
		Event:     func(context.Context, runnerwire.Event) error { return nil },
		Ready:     func() { fx.readies.Add(1) },
	}
	var cfg runnerwire.PeerConfig
	configureAdmission(t.Context(), &cfg, false, nil, a, fx.s, fx.s.id, func() *runnerwire.Peer { return fx.peer })
	fx.peer = fx.link.AttachSession(org, cfg)
	fx.s.peer, fx.s.link = fx.peer, fx.link
	hub.mu.Lock()
	hub.sessions[fx.id] = fx.s
	hub.mu.Unlock()
	if err := hub.addLive(fx.id, fx.s, fx.link, fx.peer, clk.Now()); err != nil {
		t.Fatal(err)
	}
	page, err := runnerwire.Marshal(runnerwire.StatePage{InventoryID: uuid.New(), Final: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.OnControlChecked(runnerwire.Frame{Type: runnerwire.TypeState, Payload: page}); err != nil {
		t.Fatal(err)
	}
	fx.ready = func() error { return cfg.OnControlChecked(runnerwire.Frame{Type: runnerwire.TypeReady}) }
	return fx
}

// The deadline is decided on the clock at the moment, never on whether its expiry callback has run. A session READY
// before its deadline reads online up to it and offline exactly at it, with its expiry still pending. A fresh
// session's READY with the clock exactly at its deadline is refused: the gate never opens, no READY is published and
// no call is dispatched. Once the late expiries run, nothing changes.
func TestHubAuthorityFreshReadyAtTheDeadlineWithALateTimer(t *testing.T) {
	setRecheckEvery(t, time.Hour)
	hub, clk := clockedHub(t, HubConfig{})

	before := newFreshReady(t, hub, clk)
	clk.Skip(maxUnconfirmedAuthority - time.Nanosecond)
	check(t, before.ready() == nil, "a READY before the deadline was refused")
	check(t, before.link.Online() && before.s.readyID.Load() != nil && before.readies.Load() == 1, "a READY before the deadline was not admitted")
	check(t, hub.Online(before.id), "a session READY before its deadline reads offline")
	if _, err := before.link.pinSession(t.Context()); err != nil {
		t.Fatalf("a pin before the deadline: %v", err)
	}

	fx := newFreshReady(t, hub, clk)
	clk.Skip(time.Nanosecond) // exactly at before's deadline; its expiry callback has not run
	_, expired := authorityOf(hub, before.peer)
	check(t, !expired && !hub.Online(before.id), "a session at its deadline reads online while its expiry is late")
	requireLinkRefuses(t, before.link, "at its deadline with its expiry late")

	clk.Skip(maxUnconfirmedAuthority - time.Nanosecond) // exactly at fx's deadline; no expiry has run
	deadline, expired := authorityOf(hub, fx.peer)
	check(t, clk.Now().Equal(deadline) && !expired, "the fixture is not at its deadline with the expiry pending")
	if err := fx.ready(); !errors.Is(err, errAuthorityLapsed) {
		t.Fatalf("READY at the deadline: %v, want refused for lapsed authority", err)
	}
	check(t, !fx.link.Online() && !hub.Online(fx.id), "the gate opened at the deadline")
	check(t, fx.s.readyID.Load() == nil && fx.readies.Load() == 0, "READY was published at the deadline")
	if err := fx.link.Call(t.Context(), "probe", nil, nil); !errors.Is(err, runner.ErrRunnerOffline) {
		t.Fatalf("a call at the deadline: %v, want refused offline", err)
	}
	check(t, !hub.Online(before.id), "a session past its deadline reads online while its expiry is late")

	clk.Advance(0) // the late expiries now run
	_, expired = authorityOf(hub, fx.peer)
	check(t, expired && !fx.link.Online() && fx.s.readyID.Load() == nil && !hub.Online(fx.id), "the late expiry reopened the refused session")
	_, expired = authorityOf(hub, before.peer)
	check(t, expired && !before.link.Online() && !hub.Online(before.id), "the late expiry left the earlier session online")
	requireLinkRefuses(t, before.link, "after its late expiry")
}

// requireLinkRefuses checks that link admits no work: it reads offline, and a call, a control frame and a new pin
// are each refused offline.
func requireLinkRefuses(t *testing.T, link *Link, when string) {
	t.Helper()
	check(t, !link.Online(), when+": the link reads online")
	if err := link.Call(t.Context(), "probe", nil, nil); !errors.Is(err, runner.ErrRunnerOffline) {
		t.Fatalf("%s: a call: %v, want refused offline", when, err)
	}
	if err := link.Send(t.Context(), runnerwire.Frame{Type: runnerwire.TypeLease}); !errors.Is(err, runner.ErrRunnerOffline) {
		t.Fatalf("%s: a send: %v, want refused offline", when, err)
	}
	if _, err := link.pinSession(t.Context()); !errors.Is(err, runner.ErrRunnerOffline) {
		t.Fatalf("%s: a new pin: %v, want refused offline", when, err)
	}
}
