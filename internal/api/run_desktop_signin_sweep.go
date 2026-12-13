// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/sweephealth"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// signinSweepPage is how many open sign-ins one read of the sweep lists, and signinSweepWorkers how many it
// ends at once: a sandbox whose teardown is slow holds one worker, never the pass, and the pass holds at most a
// page of rows beside the ones its workers are on.
const (
	signinSweepPage    = 100
	signinSweepWorkers = 8
)

// sweepDesktopSignins ends every sign-in whose run ended, whose window
// passed, or whose end could not finish before. One pass of the reconciler:
// it reads the open sign-ins a page at a time, oldest first, so those whose window passed first are reached
// first, and ends them under signinSweepWorkers at a time, each under its own claim (claimSigninEnd).
// A killed run's sandbox it still cannot tear down is in its error, so the tick is not counted healthy.
func (s *Server) sweepDesktopSignins(ctx context.Context) error {
	st, on := s.desktopSigninStore()
	if !on {
		return nil
	}
	ctx, end, ok := s.beginLeaderSweep(ctx)
	if !ok {
		sweephealth.NotOwner(ctx)
		return nil
	}
	defer end()
	var (
		mu      sync.Mutex
		owed    []error
		wg      sync.WaitGroup
		slots   = make(chan struct{}, signinSweepWorkers)
		after   time.Time
		afterID uuid.UUID
	)
	for {
		page, err := st.ListOpenDesktopSignins(ctx, after, afterID, signinSweepPage)
		if err != nil {
			wg.Wait()
			return errors.Join(append(owed, err)...)
		}
		for _, si := range page {
			slots <- struct{}{}
			wg.Add(1)
			go func() {
				defer func() { <-slots; wg.Done() }()
				err := s.sweepOneDesktopSignin(ctx, st, si)
				if err != nil {
					mu.Lock()
					owed = append(owed, err)
					mu.Unlock()
				}
			}()
		}
		if len(page) < signinSweepPage {
			break
		}
		after, afterID = page[len(page)-1].BeganAt, page[len(page)-1].ID
	}
	wg.Wait()
	return errors.Join(owed...)
}

// sweepOneDesktopSignin is one sign-in of the sweep: nil when it ended it, left it for a later pass or found
// nothing owed, an error when a killed run's sandbox is still not torn down. A panic is its error, not the process's.
func (s *Server) sweepOneDesktopSignin(ctx context.Context, st store.DesktopSigninStore, si types.DesktopSignin) (owed error) {
	defer func() {
		if r := recover(); r != nil {
			slog.ErrorContext(ctx, "wardynd: PANIC in the desktop sign-in sweep (contained)", "run_id", si.RunID, slog.Any("panic", r))
			owed = fmt.Errorf("desktop sign-in of run %s: the sweep panicked: %v", si.RunID, r)
		}
	}()
	run, err := s.cfg.Store.GetRun(ctx, si.RunID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err == nil && run.State == types.RunKilled && run.SandboxRef != "" && s.cfg.Runner != nil && signinKillOwed(si.EndStage) {
		// A stuck sign-in's kill that left the sandbox: the row closes once the person's display,
		// in that sandbox, is gone.
		// A teardown queued on an offline runner counts as done, as the kill's own does (killTeardownTail).
		kctx, cancel := context.WithTimeout(ctx, killCascadeTimeout)
		kerr := s.cfg.Runner.KillSandbox(kctx, run.SandboxRef)
		cancel()
		if kerr != nil && !errors.Is(kerr, runner.ErrPendingOnRunner) {
			slog.WarnContext(ctx, "wardynd: desktop sign-in's killed sandbox is not torn down", "run_id", run.ID, "err", kerr)
			return fmt.Errorf("desktop sign-in of run %s: the killed sandbox is not torn down: %w", run.ID, kerr)
		}
		_ = s.closeDesktopSignin(ctx, st, run, si, si.EndRequested, types.ActorSystem, "wardynd", false)
		return nil
	}
	if err != nil || run.State != types.RunRunning || run.SandboxRef == "" || runIsKept(run) {
		_ = s.closeDesktopSignin(ctx, st, run, si, signinEndRunEnded, types.ActorSystem, "wardynd", false)
		return nil
	}
	reason := si.EndRequested
	if reason == "" && !s.cfg.Now().Before(si.ExpiresAt) {
		reason = signinEndExpired
	}
	if reason == "" {
		reason = s.signinGovernanceEnd(ctx, run)
	}
	if reason != "" {
		_ = s.finishDesktopSignin(ctx, run, si, reason, types.ActorSystem, "wardynd")
	}
	return nil
}

// signinGovernanceEnd is signinEndGovernance when the profile run was launched under now closes a desktop sign-in, as
// its door would (interactiveDeniedBy, the harness sign-in run exempt), or when that profile is a composition nothing
// satisfies; "" otherwise. A profile that cannot be read ends nothing this pass: the next pass asks again, and the
// display's own limit watch closes an open display meanwhile.
func (s *Server) signinGovernanceEnd(ctx context.Context, run types.AgentRun) string {
	p, err := s.interactiveDeniedBy(ctx, run)
	switch {
	case err != nil && !unitReadFailed(err):
		return signinEndGovernance
	case err != nil:
		slog.WarnContext(ctx, "wardynd: desktop sign-in sweep could not read the run's governance profile", "run_id", run.ID, "err", err)
		return ""
	case p != nil:
		return signinEndGovernance
	}
	return ""
}

// inDesktopSignin reports whether the run has an open sign-in, reading the
// set once per sweep into *cache. An unreadable set counts every run in one.
func (s *Server) inDesktopSignin(ctx context.Context, cache *map[uuid.UUID]bool, runID uuid.UUID) bool {
	st, on := s.desktopSigninStore()
	if !on {
		return false
	}
	if *cache == nil {
		m, err := st.RunsWithOpenDesktopSignin(ctx)
		if err != nil {
			slog.WarnContext(ctx, "wardynd: open desktop sign-ins unreadable; no run is frozen this pass", "err", err)
			return true
		}
		*cache = m
	}
	return (*cache)[runID]
}
