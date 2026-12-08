// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// The window input lease. A Mac or local window holds the run's input: while it is open the run's browser
// desktop only watches. Each replica keeps its own registry of the windows it opened and of the browser desktop
// streams that carry input, so with several replicas the window must be recorded where every replica can read
// it: a lease row per run in Postgres (run_window_leases), modelled on the attach writer slot (attach_lease.go).
// It exists only with WARDYN_HA; one replica keeps its in-process behaviour and reads and writes nothing.
//
//   - Opening a window claims the row, tells the other replicas (livebus.KindWindowOpen) and waits until each of
//     them has had time to end its browser desktop streams with control of the run (windowYieldRemote). A claim
//     that finds another window's live row refuses the open, so two replicas never both ask the runner.
//   - The notice is a hint. The keeper on every replica with a control stream reads which of its streams' runs
//     have a live row once a second and ends those streams, and ends them all when it cannot read the table for
//     windowFenceStale. A stream the notice missed is ended by the fence, within windowYieldRemote of the claim.
//   - The keeper renews the lease of each window this replica opened. A window whose lease was lost, or that
//     could not be renewed for windowLeaseTTL less one renew interval, is closed (macWindowLeaseLost): a replica
//     that cannot prove it still holds the input does not keep a window open. A dead replica's row lapses after
//     windowLeaseTTL.
//   - A browser desktop opened while a lease is live only watches (desktopViewOnly).
//
// A store with no lease table (a test double), or HA off, skips all of this.

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/livebus"
	"github.com/cjohnstoniv/wardyn/internal/store"
)

// These are variables so a test can shorten them.
var (
	// windowLeaseTTL is how long a lease lives unrenewed.
	windowLeaseTTL = 6 * time.Second
	// windowLeaseRenewEvery is how often the keeper renews this replica's windows.
	windowLeaseRenewEvery = 2 * time.Second
	// windowFenceEvery is the keeper's tick, and so how often it reads the leases of its control streams' runs.
	windowFenceEvery = time.Second
	// windowFenceStale is how long the keeper goes without a successful read before it ends every control stream.
	windowFenceStale = 2 * time.Second
	// windowLeaseCallTimeout bounds one lease statement.
	windowLeaseCallTimeout = time.Second
)

// windowYieldRemote is how long an open waits, after it claimed the lease, for the other replicas: by then each
// has either seen the lease and ended its control streams, or failed to read it and ended them.
func windowYieldRemote() time.Duration { return windowFenceEvery + windowFenceStale }

// windowLeaseStore is the store's lease record, nil when it keeps none.
func (s *Server) windowLeaseStore() store.WindowLeaseStore {
	st, _ := s.cfg.Store.(store.WindowLeaseStore)
	return st
}

// windowLeasesOn is whether windows are leased: several replicas serve the database and the store keeps leases.
func (s *Server) windowLeasesOn() bool {
	return s.cfg.HA && s.windowLeaseStore() != nil
}

// windowLeaseLive reports whether runID has a live window lease. A read that fails or times out says true: the
// desktop then only watches.
func (s *Server) windowLeaseLive(ctx context.Context, runID uuid.UUID) bool {
	st := s.windowLeaseStore()
	if st == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, windowLeaseCallTimeout)
	defer cancel()
	live, err := st.LiveWindowLeaseRuns(ctx, []uuid.UUID{runID})
	if err != nil {
		return true
	}
	return live[runID]
}

// heldWindowLease is the lease of a window this replica opened, until the window closes.
type heldWindowLease struct {
	key store.WindowLeaseKey
	// good is when the last renew that succeeded began, or the claim began: the lease is known to have been live
	// from then.
	good time.Time
	// lost: the lease was found lost or unrenewable. closeFn, once the window is open, closes it.
	lost    bool
	closeFn func()
}

// windowLeaseSet is the leases of the windows this replica has claimed, by run. Zero value is ready.
type windowLeaseSet struct {
	mu   sync.Mutex
	held map[uuid.UUID]*heldWindowLease
}

// claimWindowLease takes runID's lease for the window grantID about to open and tells the other replicas. held
// is false when another window's live row has it. Off, it takes nothing and says held. claimed is when the claim
// returned, for windowLeaseWaitRemote.
func (s *Server) claimWindowLease(ctx context.Context, runID, grantID uuid.UUID, surface string) (claimed time.Time, held bool, err error) {
	if !s.windowLeasesOn() {
		return time.Time{}, true, nil
	}
	start := time.Now()
	cctx, cancel := context.WithTimeout(ctx, windowLeaseCallTimeout)
	defer cancel()
	ok, err := s.windowLeaseStore().ClaimWindowLease(cctx, store.WindowLease{
		RunID: runID, GrantID: grantID, Surface: surface, Replica: s.replicaName()}, windowLeaseTTL)
	if err != nil || !ok {
		return time.Time{}, false, err
	}
	s.windowLeases.mu.Lock()
	if s.windowLeases.held == nil {
		s.windowLeases.held = map[uuid.UUID]*heldWindowLease{}
	}
	s.windowLeases.held[runID] = &heldWindowLease{key: store.WindowLeaseKey{RunID: runID, GrantID: grantID}, good: start}
	s.windowLeases.mu.Unlock()
	s.startWindowKeeper()
	s.publishNotice(livebus.KindWindowOpen, runID, nil)
	return time.Now(), true, nil
}

// windowLeaseWaitRemote waits until windowYieldRemote has passed since claimed, false when ctx ends first. A zero
// claimed (leases off) does not wait.
func (s *Server) windowLeaseWaitRemote(ctx context.Context, claimed time.Time) bool {
	if claimed.IsZero() {
		return true
	}
	t := time.NewTimer(time.Until(claimed.Add(windowYieldRemote())))
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// armWindowLease gives the window's lease the func that closes it, once the window is open. False says the lease
// was lost before then, and the window must not open. Without a lease it does nothing and says true.
func (s *Server) armWindowLease(runID, grantID uuid.UUID, closeFn func()) bool {
	s.windowLeases.mu.Lock()
	defer s.windowLeases.mu.Unlock()
	h := s.windowLeases.held[runID]
	if h == nil || h.key.GrantID != grantID {
		return true
	}
	if h.lost {
		return false
	}
	h.closeFn = closeFn
	return true
}

// releaseWindowLease forgets the window's lease and deletes its row, best effort: a delete that fails leaves a row
// that lapses after windowLeaseTTL. Nothing happens for a window that took none.
func (s *Server) releaseWindowLease(ctx context.Context, runID, grantID uuid.UUID) {
	s.windowLeases.mu.Lock()
	h := s.windowLeases.held[runID]
	if h == nil || h.key.GrantID != grantID {
		s.windowLeases.mu.Unlock()
		return
	}
	delete(s.windowLeases.held, runID)
	s.windowLeases.mu.Unlock()
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), windowLeaseCallTimeout)
	defer cancel()
	if err := s.windowLeaseStore().ReleaseWindowLease(rctx, runID, grantID); err != nil {
		slog.WarnContext(ctx, "wardynd: could not delete a window's lease; it lapses by itself",
			slog.String("run_id", runID.String()), slog.Any("err", err))
	}
}

// startWindowKeeper starts the keeper once.
func (s *Server) startWindowKeeper() {
	s.windowKeeperOnce.Do(func() { s.goBackground(func() { s.windowKeeper(s.cfg.BaseCtx) }) })
}

// windowKeeperState is what the keeper remembers between ticks.
type windowKeeperState struct {
	// renewed is when the last renew began; fenceOK when the last successful fence read began (or the last tick
	// that had no control stream to read for).
	renewed, fenceOK time.Time
	erring           bool
}

// windowKeeper ticks every windowFenceEvery until ctx ends.
func (s *Server) windowKeeper(ctx context.Context) {
	t := time.NewTicker(windowFenceEvery)
	defer t.Stop()
	k := windowKeeperState{fenceOK: time.Now()}
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.windowKeeperTick(ctx, &k)
		}
	}
}

// windowKeeperTick renews this replica's windows' leases and closes any that is lost, then fences the browser
// desktop streams with control.
func (s *Server) windowKeeperTick(ctx context.Context, k *windowKeeperState) {
	st := s.windowLeaseStore()
	if st == nil {
		return
	}
	now := time.Now()
	if now.Sub(k.renewed) >= windowLeaseRenewEvery-windowFenceEvery/2 {
		k.renewed = now
		s.renewWindowLeases(ctx, st, k)
	}
	s.closeUnconfirmedWindows(time.Now(), nil, nil)
	s.fenceDesktopControl(ctx, st, k)
}

// renewWindowLeases extends every lease this replica holds in one statement. A key the store leaves out was lost.
func (s *Server) renewWindowLeases(ctx context.Context, st store.WindowLeaseStore, k *windowKeeperState) {
	s.windowLeases.mu.Lock()
	keys := make([]store.WindowLeaseKey, 0, len(s.windowLeases.held))
	for _, h := range s.windowLeases.held {
		if !h.lost {
			keys = append(keys, h.key)
		}
	}
	s.windowLeases.mu.Unlock()
	if len(keys) == 0 {
		return
	}
	start := time.Now()
	rctx, cancel := context.WithTimeout(ctx, windowLeaseCallTimeout)
	defer cancel()
	renewed, err := st.RenewWindowLeases(rctx, keys, windowLeaseTTL)
	if err != nil {
		if !k.erring {
			slog.WarnContext(ctx, "wardynd: could not renew the window leases; a window closes if it stays unrenewed", slog.Any("err", err))
		}
		k.erring = true
		return
	}
	k.erring = false
	s.closeUnconfirmedWindows(start, keys, renewed)
}

// closeUnconfirmedWindows settles the held leases after a renew that began at start for keys and was answered
// with renewed (both nil: no renew, only the age check). A lease in keys that renewed is good from start. One
// that did not, or that was last good more than windowLeaseTTL less one renew interval before now, is lost, and
// its window closes.
func (s *Server) closeUnconfirmedWindows(start time.Time, keys []store.WindowLeaseKey, renewed map[store.WindowLeaseKey]bool) {
	asked := make(map[store.WindowLeaseKey]bool, len(keys))
	for _, key := range keys {
		asked[key] = true
	}
	var closes []func()
	s.windowLeases.mu.Lock()
	for _, h := range s.windowLeases.held {
		if h.lost {
			continue
		}
		switch {
		case renewed[h.key]:
			h.good = start
		case asked[h.key] || time.Since(h.good) > windowLeaseTTL-windowLeaseRenewEvery:
			h.lost = true
			if h.closeFn != nil {
				closes = append(closes, h.closeFn)
			}
		}
	}
	s.windowLeases.mu.Unlock()
	for _, fn := range closes {
		s.goBackground(fn)
	}
}

// fenceDesktopControl ends the browser desktop streams with control of a run whose window lease is live, whatever
// replica holds the window. A read that fails ends nothing until the last successful one began more than
// windowFenceStale ago, and then ends every stream.
func (s *Server) fenceDesktopControl(ctx context.Context, st store.WindowLeaseStore, k *windowKeeperState) {
	runs := s.desktopControl.runs()
	if len(runs) == 0 {
		k.fenceOK = time.Now()
		return
	}
	start := time.Now()
	rctx, cancel := context.WithTimeout(ctx, windowLeaseCallTimeout)
	defer cancel()
	live, err := st.LiveWindowLeaseRuns(rctx, runs)
	if err != nil {
		if time.Since(k.fenceOK) > windowFenceStale {
			for _, run := range runs {
				s.desktopControl.end(run)
			}
		}
		return
	}
	k.fenceOK = start
	for run := range live {
		s.desktopControl.end(run)
	}
}

// onWindowOpenNotice ends this replica's browser desktop streams with control of a run another replica opened a
// window on. It returns at once: the bus's handlers share one goroutine.
func (s *Server) onWindowOpenNotice(m livebus.Message) {
	if b := s.cfg.LiveBus; b == nil || m.Origin == b.Origin() {
		return
	}
	s.desktopControl.end(m.Run)
}
