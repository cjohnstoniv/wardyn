// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"runtime/debug"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/secretmask"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/sweephealth"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The sweeps that live in this package return an error, so a tick that did not
// finish cleanly is an attempt without a success.

// failListStore fails the one read SweepRunSecrets makes.
type failListStore struct{ unsupportedRunStore }

func (failListStore) ListRuns(context.Context) ([]types.AgentRun, error) {
	return nil, errors.New("store down")
}

func TestSweepRunSecrets_ReturnsTheRunListingError(t *testing.T) {
	h := newHarness(t)
	reg := secretmask.NewRegistry()
	reg.Add(uuid.New(), []byte("held-secret"))
	cfg := baseTestConfig(h, failListStore{})
	cfg.MaskRegistry = reg
	srv := New(cfg)

	if n, err := srv.SweepRunSecrets(context.Background()); err == nil || n != 0 {
		t.Fatalf("SweepRunSecrets = %d, %v, want 0 and the listing error", n, err)
	}
}

func TestSweepExpiredCredentials_ReturnsTheStoreError(t *testing.T) {
	h := newHarness(t)
	boom := errors.New("pg secretstore: expired select: connection reset")
	h.srv.cfg.Secrets = &sweepSecrets{memSecrets: &memSecrets{m: map[string][]byte{}}, err: boom}
	if _, err := h.srv.SweepExpiredCredentials(context.Background()); !errors.Is(err, boom) {
		t.Fatalf("SweepExpiredCredentials error = %v, want the store's", err)
	}

	// A store that cannot sweep at all is a deployment fact the sweep announces
	// once at Error; it is not a failed tick.
	h.srv.cfg.Secrets = &sweepSecrets{memSecrets: &memSecrets{m: map[string][]byte{}}, err: secretstore.ErrNoExpirySweep}
	if n, err := h.srv.SweepExpiredCredentials(context.Background()); err != nil || n != 0 {
		t.Fatalf("a store with no expiry sweep: %d, %v, want 0 and no error", n, err)
	}
}

// leaseFailStore fails the run watcher's claim, the first sub-pass of the tick.
type leaseFailStore struct{ unsupportedRunStore }

func (leaseFailStore) ClaimStaleRunWatchers(context.Context, string, time.Duration, []uuid.UUID) ([]types.AgentRun, time.Time, error) {
	return nil, time.Time{}, errors.New("claim failed")
}
func (leaseFailStore) HeartbeatRunWatcher(context.Context, uuid.UUID, string) error { return nil }
func (leaseFailStore) RunWatcherFresh(context.Context, uuid.UUID, time.Duration) (bool, error) {
	return false, nil
}

// The run watcher tick returns the first sub-pass error and still runs the
// rest, and its health record keeps the success where it was.
func TestRunWatcherTick_ReturnsTheFirstSubPassError(t *testing.T) {
	ticks := sweephealth.NewMemStore()
	tracker := sweephealth.New(ticks, "r1", nil)
	srv := &Server{cfg: Config{Store: leaseFailStore{}, Runner: &fakeRunner{}, SweepHealth: tracker, Now: time.Now}}
	recent := time.Now() // inside the undispatched pass's slow cadence: skip it

	err := tracker.Tick(context.Background(), sweephealth.RunWatcher, func(ctx context.Context) error {
		return srv.runWatcherTick(ctx, &recent)
	})
	if err == nil || err.Error() != "claim failed" {
		t.Fatalf("runWatcherTick = %v, want the claim error", err)
	}
	got, _ := ticks.Ticks(context.Background())
	if tk := got[sweephealth.RunWatcher]; tk.AttemptedAt.IsZero() || !tk.SucceededAt.IsZero() {
		t.Fatalf("health record %+v, want an attempt and no success", tk)
	}
}

// slowPassStore counts two of the slow passes: the stranded claim release (second) and the terminal proxy
// config purge (a late one), which fails while purgeErr is set. Every other read fails as failListStore's does.
type slowPassStore struct {
	unsupportedRunStore
	undispatched, releases, purges int
	undispatchedErr, purgeErr      error
	purgePanicOnce                 bool
}

func (*slowPassStore) ListRuns(context.Context) ([]types.AgentRun, error) {
	return nil, errors.New("store down")
}
func (st *slowPassStore) ListUndispatchedRuns(context.Context) ([]types.AgentRun, error) {
	st.undispatched++
	return nil, st.undispatchedErr
}
func (*slowPassStore) ListTerminalRunsWithSandbox(context.Context) ([]types.AgentRun, error) {
	return nil, nil
}
func (*slowPassStore) ListLiveRuns(context.Context) ([]types.AgentRun, error) { return nil, nil }
func (*slowPassStore) GetRunsByID(context.Context, []uuid.UUID) ([]types.AgentRun, error) {
	return nil, nil
}
func (st *slowPassStore) ReleaseStrandedRunClaims(context.Context, time.Duration) ([]store.StrandedRunClaim, error) {
	st.releases++
	return nil, nil
}
func (*slowPassStore) PutRunProxyConfig(context.Context, uuid.UUID, []byte) error   { return nil }
func (*slowPassStore) GetRunProxyConfig(context.Context, uuid.UUID) ([]byte, error) { return nil, nil }
func (*slowPassStore) DeleteRunProxyConfig(context.Context, uuid.UUID) error        { return nil }
func (st *slowPassStore) PurgeTerminalRunProxyConfigs(context.Context) (int64, error) {
	st.purges++
	if st.purgePanicOnce {
		st.purgePanicOnce = false
		panic("purge panicked")
	}
	return 0, st.purgeErr
}

// A late slow pass that fails is retried on each following tick, alone: the passes that succeeded wait for the
// cadence. Once the retry succeeds it stops.
func TestRunWatcherTick_FailedSlowPassAloneIsRetried(t *testing.T) {
	st := &slowPassStore{purgeErr: errors.New("purge failed")}
	srv := &Server{cfg: Config{Store: st, Runner: &fakeRunner{}, Now: time.Now}}
	var last time.Time // zero: the slow passes are due
	tick := func() { _ = srv.runWatcherTick(context.Background(), &last) }

	tick()
	if last.IsZero() || st.releases != 1 || st.purges != 1 {
		t.Fatalf("due tick: stamp %v, releases %d, purges %d; want a stamp and each pass once", last, st.releases, st.purges)
	}
	tick() // inside the cadence: only the failed purge runs again
	if st.releases != 1 || st.purges != 2 {
		t.Fatalf("retry tick: releases %d, purges %d; want 1 and 2", st.releases, st.purges)
	}
	st.purgeErr = nil
	tick() // the retry succeeds
	tick() // and is not run again inside the cadence
	if st.releases != 1 || st.purges != 3 {
		t.Fatalf("after the retry succeeded: releases %d, purges %d; want 1 and 3", st.releases, st.purges)
	}
}

// A panic in a slow pass on a due tick, after one pass failed and one succeeded, leaves the failed pass, the
// panicking one and those after it owed: the next tick, though not due, runs them, and not the one that succeeded.
func TestRunWatcherTick_PanicLeavesTheUnfinishedSlowPassesOwed(t *testing.T) {
	st := &slowPassStore{undispatchedErr: errors.New("undispatched read failed"), purgePanicOnce: true}
	srv := &Server{cfg: Config{Store: st, Runner: &fakeRunner{}, Now: time.Now}}
	var last time.Time // zero: the slow passes are due
	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("the purge's panic did not reach the tick's caller")
			}
		}()
		_ = srv.runWatcherTick(context.Background(), &last)
	}()
	if st.undispatched != 1 || st.releases != 1 || st.purges != 1 {
		t.Fatalf("panicking tick: undispatched %d, releases %d, purges %d; want each once", st.undispatched, st.releases, st.purges)
	}
	st.undispatchedErr = nil
	_ = srv.runWatcherTick(context.Background(), &last) // inside the cadence
	if st.undispatched != 2 || st.releases != 1 || st.purges != 2 {
		t.Fatalf("next tick: undispatched %d, releases %d, purges %d; want 2, 1, 2", st.undispatched, st.releases, st.purges)
	}
	if got := srv.slowPassRetry.Load(); got != 0 {
		t.Fatalf("retry mask = %b after every owed pass succeeded, want 0", got)
	}
}

// failingSweepBuilder is a sweepableImageBuilder whose sweep errors.
type failingSweepBuilder struct{ sweepableImageBuilder }

func (*failingSweepBuilder) SweepOrphanedBuilds(context.Context) error {
	return errors.New("docker unreachable")
}

// The orphaned build sweeper records every tick, and an erroring one is an
// attempt without a success.
func TestOrphanedBuildSweeper_RecordsAnErroringTickAsAnAttempt(t *testing.T) {
	ticks := sweephealth.NewMemStore()
	srv := &Server{cfg: Config{ImageBuilder: &failingSweepBuilder{}, SweepHealth: sweephealth.New(ticks, "r1", nil)}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer func() {
			if r := recover(); r != nil {
				t.Errorf("panic: %v\n%s", r, debug.Stack())
			}
		}()
		srv.orphanedBuildSweeper(ctx, 5*time.Millisecond)
	}()

	deadline := time.Now().Add(5 * time.Second)
	for {
		got, _ := ticks.Ticks(context.Background())
		if !got[sweephealth.OrphanedBuild].AttemptedAt.IsZero() {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the sweeper never recorded an attempt")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	got, _ := ticks.Ticks(context.Background())
	if tk := got[sweephealth.OrphanedBuild]; !tk.SucceededAt.IsZero() {
		t.Fatalf("an erroring sweep recorded a success at %s", tk.SucceededAt)
	}
}
