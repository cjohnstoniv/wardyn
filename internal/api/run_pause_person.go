// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A person pauses a run (#2992) by one of two methods, chosen per run. A freeze holds the agent in place where the
// runtime can freeze its class; a stop asks the agent to exit, ends the sandbox and keeps it, its drive and the
// harness's state, and Resume starts the agent again through the revive path. Only Resume resumes a person's pause:
// presence, a closed request and the sweep's backstop resume only the sweep's own pauses (PauseReason.Automatic).

// errRunPausedByPerson is a presence door's answer for a run a person paused: only Resume resumes it.
var errRunPausedByPerson = pauseRefused(http.StatusConflict, reasonRunPausedByPerson, "The run was paused by a person; resume it first.")

// pauseNoStopPauserMsg answers a person's pause on a store that cannot record one (store.RunStopPauser).
const pauseNoStopPauserMsg = "This server cannot record a person's pause."

// pauseRefused is a pause or resume refusal in the words and status the door answers with.
func pauseRefused(status int, reason, msg string) error {
	return &errResumeRefused{&ownerRefusal{status: status, reason: reason, msg: msg}}
}

// personPauseRefusal is a presence door's answer for run, read under its lock: a stopped pause is never thawed (a
// Resume that reached it is told to try again, and is routed to resumeStopped), and a person's freeze is thawed only by
// Resume. nil for a run the door may resume.
func personPauseRefusal(run types.AgentRun, reason string) error {
	switch {
	case run.PausedAt == nil:
		return nil
	case run.PausedReason.Kind() == types.PauseStop && reason == "resume":
		return pauseRefused(http.StatusConflict, reasonRunPauseChanged, "The run's pause changed while Resume was starting; resume it again.")
	case run.PausedReason.Kind() == types.PauseStop, !run.PausedReason.Automatic() && reason != "resume":
		return errRunPausedByPerson
	}
	return nil
}

type pauseRunRequest struct {
	Stop bool `json:"stop"`
}

// handlePauseRun serves POST /runs/{id}/pause: a person pauses the run. Owner or super admin, as Resume.
func (s *Server) handlePauseRun(w http.ResponseWriter, r *http.Request) {
	id, ok := parseIDParam(w, r, "id", "run")
	if !ok {
		return
	}
	run, ok := s.getRunForAccess(w, r, id, s.ownsRunOrSuperAdmin)
	if !ok || s.adoptedRunDoorRefusal(r.Context(), run, "pause").write(s, w, r) {
		return
	}
	var req pauseRunRequest
	if r.ContentLength != 0 && !decodeStrict(w, r, &req) {
		return
	}
	// Every step below runs on the lock's context, which ends if the lock is lost.
	ctx, unlock, err := s.lockRunOp(r.Context(), run.ID)
	if err != nil {
		writeLockRefused(w, r, err)
		return
	}
	defer unlock()
	actorType, principal := actorFromRequest(r)
	if run, err = s.getRunHeld(ctx, run.ID); err == nil {
		var rec pauseReceipt
		if rec, err = s.pausePerson(ctx, run, actorType, principal, req.Stop); err == nil {
			method := "freeze"
			if rec.Kind == types.PauseStop {
				method = "stop"
			}
			writeJSON(w, http.StatusOK, map[string]any{"id": run.ID, "paused": true, "method": method, "flush": rec.Flush})
			return
		}
	}
	var refused *errResumeRefused
	switch {
	case errors.Is(err, errResumeRunNotLive):
		writeErrorReason(w, http.StatusConflict, reasonRunPauseNotRunning, "The run is no longer running, so there is nothing to pause.")
	case errors.As(err, &refused):
		writeErrorReason(w, refused.ref.status, refused.ref.reason, refused.ref.msg)
	default:
		s.recordAuditHeld(ctx, s.auditEvent(&run.ID, actorType, principal, "run.pause", run.ID.String(), "failure",
			mustJSON(map[string]any{"reason": types.PauseManual, "stop": req.Stop, "error": loggedMsg(ctx, "pause the run", err)})))
		writeErrorReason(w, http.StatusBadGateway, reasonRunPauseFailed, "Pausing the run failed; try again.")
	}
}

// pausePerson pauses run, read under its lock held on ctx, for a person: a freeze when stop is false and the runtime
// can freeze the run's class, else a stop. Every refusal comes before any call into the sandbox.
func (s *Server) pausePerson(ctx context.Context, run types.AgentRun, actorType types.ActorType, principal string, stop bool) (pauseReceipt, error) {
	sp, ok := s.cfg.Store.(store.RunStopPauser)
	var signins map[uuid.UUID]bool
	switch {
	case !ok:
		return pauseReceipt{}, pauseRefused(http.StatusConflict, reasonRunPauseUnsupported, pauseNoStopPauserMsg)
	case !runLive(run) || run.SandboxRef == "":
		return pauseReceipt{}, pauseRefused(http.StatusConflict, reasonRunPauseNotRunning, "The run is not running, so there is nothing to pause.")
	case run.MachineKind.IsMacOSVM():
		return pauseReceipt{}, pauseRefused(http.StatusConflict, reasonRunPauseUnsupported,
			"A macOS VM run cannot be paused; keep its machine when it ends instead.")
	case run.MachineKind == types.MachineWindowsVM:
		// A freeze stops the QEMU container under a person who may be at its desktop; the idle sweep skips it too.
		return pauseReceipt{}, pauseRefused(http.StatusConflict, reasonRunPauseUnsupported, "A Windows VM run cannot be paused.")
	case s.inDesktopSignin(ctx, &signins, run.ID):
		return pauseReceipt{}, pauseRefused(http.StatusConflict, reasonRunPauseInSignin,
			"A desktop sign-in is in progress in this run; finish or end it, then pause the run.")
	case run.PausedReason.Kind() == types.PauseStop:
		return pauseReceipt{}, pauseRefused(http.StatusConflict, reasonRunPauseAlreadyStopped, "The run is already paused with its agent stopped.")
	}
	if !stop && (run.PausedAt != nil || s.runFreezable(ctx, run)) {
		rec, err := s.pauseFreeze(ctx, sp, run, actorType, principal)
		if !errors.Is(err, runner.ErrFreezeUnsupported) {
			return rec, err
		}
	}
	if why := s.pauseStopRefusal(ctx, run); why != "" {
		return pauseReceipt{}, pauseRefused(http.StatusConflict, reasonRunPauseUnsupported, why)
	}
	return s.pauseStop(ctx, run, actorType, principal, string(types.PauseManual))
}

// runFreezable is the pause's check for run: the freeze of the target the run is on, verified for the class it is
// recorded at. A capability read that fails is not freezable.
func (s *Server) runFreezable(ctx context.Context, run types.AgentRun) bool {
	if _, ok := s.cfg.Runner.(runner.Freezer); !ok {
		return false
	}
	if freeze, remote := s.targetFreeze(ctx, run); remote {
		return freeze[run.ConfinementClass]
	}
	caps, err := s.cfg.Runner.Capabilities(ctx)
	return err == nil && caps.Freeze[run.ConfinementClass]
}

// targetFreeze is the freeze map of the target run's row names when that is not the deployment's own runtime: a
// registered runner's or a pool's executor's. The deployment's map is another target's, so a run placed elsewhere never
// reads it (a registered runner's substrate cannot freeze: its facts carry none, and nothing is frozen there). remote
// is false when the row names neither, and the deployment's own map is the one to read.
func (s *Server) targetFreeze(ctx context.Context, run types.AgentRun) (freeze map[types.ConfinementClass]bool, remote bool) {
	switch {
	case run.RunnerID != nil:
		facts, _ := s.runnerFacts(*run.RunnerID)
		return facts.Freeze, true
	case run.RunnerPoolExecutor != "":
		facts, _ := s.executorFacts(ctx, run.RunnerPoolExecutor)
		return facts.Freeze, true
	}
	return nil, false
}

// pauseFreeze is a person's freeze of run: a run the sweep already froze is converted to the person's pause with no
// runtime call; any other is frozen by freezeAndMark. A runtime that cannot freeze it answers
// runner.ErrFreezeUnsupported with the intent this call wrote cleared, so the caller can take the stop.
func (s *Server) pauseFreeze(ctx context.Context, sp store.RunStopPauser, run types.AgentRun, actorType types.ActorType, principal string) (pauseReceipt, error) {
	mark := func(ctx context.Context) (bool, error) {
		return sp.MarkRunPausedBy(ctx, run.ID, types.PauseManual, run.PausedAt)
	}
	flush := ""
	switch {
	case run.PausedReason == types.PauseManual:
		return pauseReceiptOf(run, ""), nil
	case run.PausedAt != nil:
		applied, err := heldWrite(ctx, mark)
		if err != nil || !applied {
			return pauseReceipt{}, notLiveIfUnapplied(err)
		}
		s.recordAuditHeld(ctx, s.auditEvent(&run.ID, actorType, principal, "run.pause", run.ID.String(), "success",
			mustJSON(map[string]any{"reason": types.PauseManual, "method": "freeze", "from": run.PausedReason})))
	default:
		out, err := s.freezeAndMark(ctx, ctx, run, freezeMark{reason: types.PauseManual, actorType: actorType, principal: principal, mark: mark})
		if errors.Is(err, runner.ErrFreezeUnsupported) && out.wrote {
			heldCall(ctx, heldStoreCallBound, func(ctx context.Context) { s.clearPauseSettle(ctx, run.ID, out.intent) })
		}
		if err != nil {
			return pauseReceipt{}, err
		}
		flush = out.flush
	}
	// The pause has landed: a row that cannot be read again only costs the receipt its generation.
	if cur, err := s.getRunHeld(ctx, run.ID); err == nil {
		run = cur
	}
	return pauseReceiptOf(run, flush), nil
}

// notLiveIfUnapplied is err, or errResumeRunNotLive for a conditional write that did not apply.
func notLiveIfUnapplied(err error) error {
	if err == nil {
		return errResumeRunNotLive
	}
	return err
}

// pauseStopRefusal is "" when the stop method keeps run and can start its agent again, else the sentence saying why
// not. It reads facts only and calls nothing in the sandbox, so a move can ask it too.
func (s *Server) pauseStopRefusal(ctx context.Context, run types.AgentRun) string {
	_, ender := s.cfg.Runner.(runner.SandboxEnder)
	_, starter := s.cfg.Runner.(runner.SandboxStarter)
	switch {
	case !s.storeStopPauses():
		return pauseNoStopPauserMsg
	case !run.Interactive:
		return "A task run can be paused only where its runtime can freeze it: stopping its agent ends its task."
	case run.MachineKind.IsVM():
		return "A virtual machine run can be paused only where its runtime can freeze it."
	case !ender || !starter:
		return "This runtime cannot stop a run's agent and start it again."
	}
	if _, _, _, _, rerr := s.reviveSupported(withPauseResume(ctx), run, true); rerr != nil {
		return "This run's agent could not be started again after a stop, so it cannot be paused that way: " + rerr.msg + "."
	}
	if keeps, known := s.targetKeepsEnded(ctx, run); !keeps || !known {
		return "The runtime holding this run does not keep a stopped sandbox, so its agent could not be started again."
	}
	return s.kubernetesKeepRefusal(ctx, run)
}

// storeStopPauses reports whether the store records a person's pause (store.RunStopPauser).
func (s *Server) storeStopPauses() bool {
	_, ok := s.cfg.Store.(store.RunStopPauser)
	return ok
}

// targetKeepsEnded is endKeepsRunTarget without its files grace: whether the target holding run keeps an ended
// sandbox, which it then starts again (runner.SandboxStarter), and whether any fact settles it.
func (s *Server) targetKeepsEnded(ctx context.Context, run types.AgentRun) (keeps, known bool) {
	if _, router := s.targetInspector(); !router {
		return true, true
	}
	switch {
	case run.RunnerID != nil:
		f, ok := s.runnerFacts(*run.RunnerID)
		return f.KeepsEnded, ok
	case run.RunnerPoolExecutor != "":
		f, ok := s.executorFacts(ctx, run.RunnerPoolExecutor)
		return f.KeepsEnded, ok
	}
	ex, ok := s.cfg.Runner.(interface{ Executors() []string })
	if !ok {
		return false, false
	}
	names := ex.Executors()
	for i, name := range names {
		f, ok := s.executorFacts(ctx, name)
		if !ok || (i > 0 && f.KeepsEnded != keeps) {
			return false, false
		}
		keeps = f.KeepsEnded
	}
	return keeps, len(names) > 0
}

// kubernetesReviveHarnesses are the agents Kubernetes keeps and revives (the k8s driver's own list).
var kubernetesReviveHarnesses = []string{"claude-code", "codex-cli"}

// kubernetesKeepRefusal is "" unless run is on Kubernetes and the driver would not keep it at an end: its harness has
// no revive mode there, or its work folder is not on a drive (the recorded sandbox spec's drives).
func (s *Server) kubernetesKeepRefusal(ctx context.Context, run types.AgentRun) string {
	onK8s := run.RunnerTarget == "k8s"
	if run.RunnerID != nil {
		pc, err := s.runnerStreamCapabilities(ctx, *run.RunnerID)
		if err != nil {
			return "The run's runner is not connected, so whether it keeps a stopped run cannot be read; try again."
		}
		onK8s = pc.Capabilities.Driver == "k8s"
	}
	if !onK8s {
		return ""
	}
	if !slices.Contains(kubernetesReviveHarnesses, run.Agent) {
		return "On Kubernetes only claude-code and codex-cli runs can be paused with their agent stopped."
	}
	rec, err := s.loadRunSandboxSpec(ctx, run.ID)
	if err != nil {
		slog.WarnContext(ctx, "wardynd: reading a run's sandbox spec for its pause failed",
			slog.String("run_id", run.ID.String()), slog.Any("err", err))
		return "The run's work folder could not be read, so its pause cannot be judged; try again."
	}
	if !slices.ContainsFunc(rec.Drives, func(m types.DriveMount) bool { return m.Target == runner.ScratchWorkPath }) {
		return "On Kubernetes a run can be paused with its agent stopped only when its work folder is on a drive."
	}
	return ""
}

// runMoveInFlightReader is the store's read of whether a move holds a run (store.RunMoveStore's RunMoveInFlight).
type runMoveInFlightReader interface {
	RunMoveInFlight(ctx context.Context, runID uuid.UUID) (bool, error)
}

// refuseMoveInFlight refuses a resume while a move holds the run: it resumes at its destination. A store that keeps no
// moves allows it.
func (s *Server) refuseMoveInFlight(ctx context.Context, runID uuid.UUID) error {
	rd, ok := s.cfg.Store.(runMoveInFlightReader)
	if !ok {
		return nil
	}
	held, err := heldRead(ctx, func(ctx context.Context) (bool, error) { return rd.RunMoveInFlight(ctx, runID) })
	switch {
	case err != nil:
		slog.WarnContext(ctx, "wardynd: reading whether a move holds a run failed", slog.String("run_id", runID.String()), slog.Any("err", err))
		return pauseRefused(http.StatusServiceUnavailable, reasonRunResumeMoveUnreadable, "Whether a move holds the run could not be read; try again.")
	case held:
		return pauseRefused(http.StatusConflict, reasonResumeMoveInFlight, "The run is being moved; it resumes at its destination.")
	}
	return nil
}

// runLocallyContainedReader is the store's read of whether a local operator contained a run on its runner.
type runLocallyContainedReader interface {
	RunLocallyContained(ctx context.Context, runID uuid.UUID) (bool, error)
}

// refuseLocalContained refuses the Resume of a stopped pause whose runner's operator contained the run there: its
// revive is refused too. A read error is returned as it is (the Resume answers it as a failure, the row unchanged);
// a store that keeps no such latch, or a run on no runner, resumes as before.
func (s *Server) refuseLocalContained(ctx context.Context, run types.AgentRun) error {
	rd, ok := s.cfg.Store.(runLocallyContainedReader)
	if !ok || run.RunnerID == nil {
		return nil
	}
	held, err := heldRead(ctx, func(ctx context.Context) (bool, error) { return rd.RunLocallyContained(ctx, run.ID) })
	if err != nil {
		return err
	}
	if held {
		return pauseRefused(http.StatusConflict, reasonRunResumeLocalContained,
			"A local operator contained this run on its runner. End the run and start a new one.")
	}
	return nil
}

type pauseResumeKey struct{}

// withPauseResume marks ctx as a Resume of a stopped pause, the one revive reviveEligible lets through for it.
func withPauseResume(ctx context.Context) context.Context {
	return context.WithValue(ctx, pauseResumeKey{}, true)
}

// fromPauseResume reports whether ctx carries withPauseResume's mark.
func fromPauseResume(ctx context.Context) bool {
	v, _ := ctx.Value(pauseResumeKey{}).(bool)
	return v
}
