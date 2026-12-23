// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A person's kill on Kubernetes, in process or on a Kubernetes runner (whose answer crosses the wire as
// teardown_confirming), can find the sandbox's pods already terminating when its wait runs out
// (runner.ErrTeardownConfirming). That is not a failure: the run is KILLED, the
// revocations ran, and the kill answers 202 with `teardown: confirming`. startKillConfirm then re-runs the
// idempotent sandbox kill in the background until the pods are gone or killConfirmWindow from the kill's
// start has passed, and writes one run.kill.confirm row either way. A ref the confirm leaves held is
// followed up by the orphan label sweep (the Secret and the NetworkPolicies, once the pods are gone), the
// boot pass (reconcileOrphanedSandbox clears the ref) and a repeat of the kill. The terminal sandbox sweep
// does not retry it: the kill's success row settles that sweep.

// killConfirmWindow is how long after the kill's start the background confirm keeps trying; killConfirmRetry
// is its wait between tries. Variables so a test can shorten them.
var (
	killConfirmWindow = 60 * time.Second
	killConfirmRetry  = 2 * time.Second
)

// killConfirms holds the run ids whose confirm is running in this process: a second kill of such a run
// answers the same 202 and starts nothing.
var killConfirms sync.Map

// errKillConfirmBusy is a confirm try that did not get the run's lock: someone else is working the run.
var errKillConfirmBusy = errors.New("the run's lock is held")

// killConfirm rides the kill cascade's context from handleKillRun to killTeardownTail and back: the
// tail marks it when the sandbox stop is confirmed or still being confirmed, and the handler reads it for its
// answer and for the kill's time (wardyn_revocation_seconds, kind kill).
// A context value rather than a return value, because killTeardownTail and killRunCascade have many
// other callers and a key in the tail's error map would read as a failure to each of them.
type killConfirm struct {
	start      time.Time
	confirming atomic.Bool
	stopped    atomic.Bool // the runner answered the sandbox stop with nil: the sandbox and its proxy are gone
	queued     atomic.Bool // the run's or a descendant's stop was queued on its runner: the tree is not confirmed stopped
	repeat     bool        // the run was already KILLED when the request arrived
}

type killConfirmKey struct{}

// withKillConfirm marks the kill as starting now, for handleKillRun. repeat says the run was already KILLED
// when the request arrived: a repeat of a kill takes no access away that the first did not, so its time is
// not recorded.
func withKillConfirm(ctx context.Context, repeat bool) context.Context {
	return context.WithValue(ctx, killConfirmKey{}, &killConfirm{start: time.Now(), repeat: repeat})
}

// killElapsedInto adds the kill's elapsed_ms, from the request to this row, to a run.kill row's data when the
// cascade's caller asked for a confirm (withKillConfirm).
func killElapsedInto(ctx context.Context, data map[string]any) {
	if kc, ok := ctx.Value(killConfirmKey{}).(*killConfirm); ok {
		data["elapsed_ms"] = time.Since(kc.start).Milliseconds()
	}
}

// markKillConfirming is killTeardownTail's note that the sandbox stop is not yet confirmed. It reports
// whether the cascade's caller asked for a confirm (withKillConfirm): only a person's kill does, and any
// other kill keeps treating the unconfirmed stop as the failed step it was.
func markKillConfirming(ctx context.Context) bool {
	kc, ok := ctx.Value(killConfirmKey{}).(*killConfirm)
	if ok {
		kc.confirming.Store(true)
	}
	return ok
}

// markKillStopped is killTeardownTail's note that the runner confirmed the sandbox stopped, which takes the
// sandbox's proxy with it. It reports whether the cascade's caller asked for a confirm (withKillConfirm).
func markKillStopped(ctx context.Context) bool {
	kc, ok := ctx.Value(killConfirmKey{}).(*killConfirm)
	if ok {
		kc.stopped.Store(true)
	}
	return ok
}

// markKillQueued is killTeardownTail's note that the runner queued the sandbox stop (an offline runner, or a
// stop call that timed out). It changes no answer; it keeps the 202 from timing this kill or its parent's.
func markKillQueued(ctx context.Context) {
	if kc, ok := ctx.Value(killConfirmKey{}).(*killConfirm); ok {
		kc.queued.Store(true)
	}
}

// writeKillAccepted is handleKillRun's 202: a kill whose sandbox stop is still being confirmed says so and
// starts the background confirm. A kill whose stop is already confirmed is timed here, the cascade having
// finished without a failed step and with no stop queued in the tree; a first kill is timed at its confirm instead
// when the stop was confirming (that confirm waits for every descendant's held sandbox, confirmDescendantsGone).
func (s *Server) writeKillAccepted(ctx context.Context, w http.ResponseWriter, run types.AgentRun) {
	body := map[string]any{"id": run.ID, "state": types.RunKilled}
	if kc, ok := ctx.Value(killConfirmKey{}).(*killConfirm); ok {
		if kc.confirming.Load() {
			body["teardown"] = "confirming"
			s.startKillConfirm(run, kc.start, !kc.repeat)
		} else if kc.stopped.Load() && !kc.queued.Load() && !kc.repeat {
			s.metrics.killConfirmed(time.Since(kc.start))
		}
	}
	writeJSON(w, http.StatusAccepted, body)
}

// startKillConfirm runs the run's confirm on a tracked goroutine, once per run per process. timed says the
// confirm's success is the kill's time to record (a first kill, not a repeat).
func (s *Server) startKillConfirm(run types.AgentRun, start time.Time, timed bool) {
	if _, running := killConfirms.LoadOrStore(run.ID, struct{}{}); running {
		return
	}
	window, retry := killConfirmWindow, killConfirmRetry
	s.goBackground(func() {
		defer killConfirms.Delete(run.ID)
		s.confirmKillStop(run, start, window, retry, timed)
	})
}

// confirmKillStop retries the run's sandbox kill until it answers nil (success), a failure, or the window
// from start ends (failure). A daemon shutdown ends it with no row: the run still holds its ref and the
// next boot pass (reconcileOrphanedSandbox) finds it.
func (s *Server) confirmKillStop(run types.AgentRun, start time.Time, window, retry time.Duration, timed bool) {
	ctx, cancel := context.WithDeadline(s.cfg.BaseCtx, start.Add(window))
	defer cancel()
	for {
		err := s.tryKillConfirm(ctx, run)
		if s.cfg.BaseCtx.Err() != nil {
			return
		}
		pending := errors.Is(err, runner.ErrTeardownConfirming) || errors.Is(err, errKillConfirmBusy)
		if err == nil || !pending || ctx.Err() != nil {
			s.recordKillConfirm(run, start, err, timed)
			return
		}
		select {
		case <-ctx.Done():
			if s.cfg.BaseCtx.Err() == nil {
				s.recordKillConfirm(run, start, err, timed)
			}
			return
		case <-time.After(retry):
		}
	}
}

// tryKillConfirm is one try, under the run's lock. nil means the sandbox is gone (or another path already
// cleared the ref); the ref is cleared here, as the kill tail clears it, only after a confirmed stop.
func (s *Server) tryKillConfirm(ctx context.Context, run types.AgentRun) error {
	lctx, unlock, ok := s.tryLockRunOp(ctx, run.ID)
	if !ok {
		return errKillConfirmBusy
	}
	defer unlock()
	cur, err := s.cfg.Store.GetRun(lctx, run.ID)
	if err != nil {
		return fmt.Errorf("%w: read the run: %w", errKillConfirmBusy, err) // not read: try again, never on the pre-cascade copy's ref
	}
	if err := s.confirmMCPSandboxesGone(lctx, cur); err != nil {
		return err // containment waits for every MCP sandbox too, also once the agent's is gone
	}
	if err := s.confirmDescendantsGone(lctx, cur); err != nil {
		return err
	}
	if cur.SandboxRef == "" {
		return nil // a second kill or the boot pass confirmed it first
	}
	kerr := s.cfg.Runner.KillSandbox(lctx, cur.SandboxRef)
	if kerr == nil {
		if c, ok := s.cfg.Store.(sandboxRefRetainingClearer); ok {
			if c.ClearSandboxRefRetaining(lctx, run.ID) == nil {
				s.reclaimRunImageAfterTeardown(lctx, run.ID)
			}
		}
	}
	return kerr
}

// recordKillConfirm writes the confirm's one row, on a context that outlives the window. A confirmed stop of a
// timed kill is also its time in wardyn_revocation_seconds: the confirm only starts once the cascade has
// finished, so the stop's confirmation bounds both.
func (s *Server) recordKillConfirm(run types.AgentRun, start time.Time, err error, timed bool) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(s.cfg.BaseCtx), killRevokeTimeout)
	defer cancel()
	data := map[string]any{"waited_ms": time.Since(start).Milliseconds()}
	outcome := "success"
	if err == nil && timed {
		s.metrics.killConfirmed(time.Since(start))
	}
	if err != nil {
		outcome = "failure"
		data["step"] = "kill_sandbox"
		data["reason"] = auditStep(ctx, auditStepKillSandbox, err, slog.String("run_id", run.ID.String()))
	}
	s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.kill.confirm",
		run.ID.String(), outcome, mustJSON(data)))
}
