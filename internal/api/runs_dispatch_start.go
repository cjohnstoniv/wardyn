// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/internal/vm/guestagent"
)

// startAgentOrIdle is dispatch's final phase, after the run is RUNNING.
//
// Interactive mode: skip the agent Exec AND the completion watcher. The sandbox is RUNNING and idle (the container
// holds open), ready for a human to `wardyn attach`. There is no agent process, so there is nothing for the watcher
// to Wait on — starting it would have it observe an immediate Wait failure (no tracked agent exec) and could
// prematurely terminate the run. BYOI runtime preflight: a wrapped arbitrary base is guaranteed to carry the runner
// tools (the wrap COPYs them), but may still lack a shell or the harness CLI. Run `agent-run --selftest` and observe
// its exit — for a batch run, fail CLOSED on nonzero (honest FAILED + audit, never a hang or a silent bad run); for
// an interactive/login box, warn-only (a login box legitimately lacks repo wiring and the human sees the shell
// regardless). Keyed off the wardyn-byoi/ image tag so convention/devcontainer runs are unaffected. Extracted
// verbatim from dispatchRun.
const mainProcessExecID = runner.MainProcessExecID

// onAgentStarted, when non-nil, runs once the agent's Exec has succeeded: on an
// exec-less runner that is the moment its container — and the managed files
// delivered into it — first exists.
func (s *Server) startAgentOrIdle(ctx context.Context, run types.AgentRun, ref, image string, interactive bool, execution runnerExecution, onAgentStarted func()) {
	s.startAgentsOrIdle(ctx, run, nil, ref, image, interactive, execution, onAgentStarted, nil)
}

// startAgentsOrIdle is startAgentOrIdle for a run whose harnesses may run tasks of their
// own (several agents in one run): the task exec then starts every agent (agentTaskArgv).
// onPrepared, when non-nil, runs once an interactive macOS VM run's prep has recorded done, and never when the
// prep failed: the run's attended window can open from then on.
func (s *Server) startAgentsOrIdle(ctx context.Context, run types.AgentRun, harnesses []types.RunHarness, ref, image string, interactive bool, execution runnerExecution, onAgentStarted, onPrepared func()) {
	if run.PodAdoption != nil { // the platform's own containers started at release: nothing to launch, only the pod to follow
		s.startAdopted(ctx, run, ref, onAgentStarted)
		return
	}
	byoi := strings.HasPrefix(image, "wardyn-byoi/")

	if interactive {
		if byoi {
			s.byoiSelftest(ctx, run, ref, execution, false /* warn-only */)
		}
		data := map[string]any{
			"sandbox_ref": ref,
			"note":        "interactive run: no agent task exec'd; awaiting attach",
		}
		if run.MachineKind.IsMacOSVM() {
			if !s.prepareMacOSInteractive(ctx, run, ref) {
				return
			}
			data["prepared"] = true
			if onPrepared != nil {
				onPrepared()
			}
		}
		s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.interactive.start",
			run.ID.String(), "success", mustJSON(data)))
		return
	}

	// When a task is provided, launch the agent process inside the now-running
	// sandbox. The driver wraps the argv with wardyn-rec (recording) when
	// configured. Exec failure: audit + stop the sandbox + mark FAILED.
	if run.Task != "" {
		// A local folder holds the agent until its first sync lands (run_local_folder.go).
		if !s.holdForLocalFolder(ctx, run, ref) {
			return
		}
		// BYOI: gate the task exec on a passing selftest (fail closed) — but
		// refuse UP FRONT, before even attempting the selftest, on an
		// exec-less (krun) substrate: see byoiExecLessRefused.
		if byoi {
			if s.byoiExecLessRefused(ctx, run, ref) {
				return
			}
			if passed, refusal := s.byoiSelftest(ctx, run, ref, execution, true /* fail-closed */); !passed {
				s.stopSandboxOrAudit(ctx, run.ID, ref, "run.selftest")
				hint := "the BYOI image failed its agent-run --selftest (missing shell/harness binary, or a nonzero selftest exit)"
				if refusal != "" {
					// The runner refused the selftest itself: its sentence says what to do (upgrade it), not the image.
					hint = "the BYOI selftest could not run: " + refusal
				}
				s.failAndRevokeNeverStarted(ctx, run.ID, types.RunRunning, hint)
				return
			}
		}
		if !s.stageRunInputs(ctx, run, ref, execution) {
			return
		}
		// The selftest's and any earlier exec's recorder may have sealed the run's recording; the task's recorder starts
		// a new cast. Not started without the unseal: a stale seal could read the selftest's output as final.
		if err := s.unsealRunRecording(ctx, run); err != nil {
			s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.exec",
				run.ID.String(), "failure", mustJSON(map[string]any{
					"error": auditStep(ctx, auditStepStartAgentExec, err, slog.String("run_id", run.ID.String())), "reason": "agent_start"})))
			s.stopSandboxOrAudit(ctx, run.ID, ref, "run.exec")
			s.failAndRevokeNeverStarted(ctx, run.ID, types.RunRunning, agentStartFailedHint)
			return
		}
		argv := agentTaskArgv(run, harnesses)
		execID, xerr := s.cfg.Runner.Exec(recordingOnlyCall(execution.bind(ctx), run), ref, argv)
		step, reason, hint := auditStepStartAgentExec, "agent_start", agentStartUnknownHint
		if xerr == nil {
			// The exec was created: a failure from here on is a started agent the control plane cannot track.
			xerr = s.bindRunnerExecution(ctx, execution, execID)
			step, reason, hint = auditStepPersistExecID, "agent_track", agentTrackFailedHint
		}
		if xerr != nil {
			s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.exec",
				run.ID.String(), "failure", mustJSON(map[string]any{"error": auditStep(ctx, step, xerr, slog.String("run_id", run.ID.String())), "reason": reason})))
			s.stopSandboxOrAudit(ctx, run.ID, ref, "run.exec")
			// Conditional: a concurrent kill may have moved RUNNING->KILLED; don't
			// clobber it with FAILED.
			// No never-started row: a failed Exec is not proof. A remote call that timed out or lost its link, a
			// Kubernetes ephemeral-container update that timed out, and a Docker attach that failed after the exec
			// was created can all follow an agent that started. The cause is in the server log (auditStep), not
			// in the hint the run's owner reads.
			s.failAndRevoke(ctx, run.ID, types.RunRunning, hint)
			return
		}
		if onAgentStarted != nil {
			onAgentStarted()
		}
		// Persist the agent exec id so the boot reconciler can observe AGENT liveness
		// (ExecInspect) across a wardynd restart: an idle-container exec run whose
		// agent already exited must finalize + revoke, not strand RUNNING.
		// Best-effort like SetSandboxRef. execID=="" (no error) is the exec-less
		// substrate (container==agent) — persist the mainProcessExecID sentinel
		// instead of the bare "" reconcile.go's strand guard reserves for a run
		// that never got this far (see mainProcessExecID's doc comment).
		persistExecID := execID
		if persistExecID == "" {
			persistExecID = mainProcessExecID
		}
		// NOT best-effort, whatever the comment above once said. reconcile.go's
		// strand guard reserves "" for "SetRunAgentExecID was never called", so a
		// LOST write leaves a healthy, running agent looking exactly like a run
		// whose dispatcher died mid-dispatch — the next boot finalizes it FAILED
		// and tears the sandbox down, while this audit row said the exec
		// succeeded. One retry (the write is idempotent and the common failure is
		// a transient connection blip), then fail the run HERE, visibly, rather
		// than hand the reconciler a lie to misread hours later.
		xerr = s.cfg.Store.SetRunAgentExecID(ctx, run.ID, persistExecID)
		if xerr != nil {
			// One retry: the write is idempotent and the failure this actually
			// sees is a transient pool/connection blip, not a rejected value.
			xerr = s.cfg.Store.SetRunAgentExecID(ctx, run.ID, persistExecID)
		}
		if xerr != nil {
			slog.ErrorContext(ctx, "wardynd: could not persist the agent exec id; failing the run",
				slog.String("run_id", run.ID.String()), slog.Any("err", xerr))
			s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.exec",
				run.ID.String(), "failure", mustJSON(map[string]any{"argv": argv, "error": auditStepPersistExecID})))
			// The agent IS running; stop it, the same order the Exec-failure arm
			// above uses, so a FAILED run never leaves a live agent behind.
			s.stopSandboxOrAudit(ctx, run.ID, ref, "run.exec")
			s.failAndRevoke(ctx, run.ID, types.RunRunning,
				"the agent started but its exec id could not be persisted, so the run could not be tracked")
			return
		}
		s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.exec",
			run.ID.String(), "success", mustJSON(map[string]any{"argv": argv})))

		// Completion tracking: watch the agent process to exit and propagate its
		// outcome. The watcher runs on a DETACHED context (NOT ctx — that is the
		// request context, cancelled when the create-run handler returns, which
		// would kill the watcher immediately). See startCompletionWatcher. Passed
		// the RAW execID, not the sentinel: this local value only ever reaches
		// AgentStatus via reconcileWatch's Wait-error fallback (runs_lifecycle.go),
		// where "" already means "use container Status" — the sentinel only
		// matters for a value that gets persisted and re-read after a restart.
		s.startCompletionWatcher(run.ID, ref, execID)
		s.startMCPSandboxWatcher(run.ID)
	}
}

// The failure hints of an agent start the run's owner reads: fixed sentences, the cause stays in the server log.
const (
	agentStartFailedHint  = "The agent process could not be started in the sandbox, so the run was stopped. Start the run again."
	agentStartUnknownHint = "Wardyn could not confirm that the agent process started, so the run was stopped. Check what the run did before you start it again."
	agentTrackFailedHint  = "The agent process started but could not be tracked, so the run was stopped. Check what the run did before you start it again."
)

// statusDetailMacPrepDone is the run's status_detail once a macOS VM's interactive prep has succeeded: the
// control plane's own stage line, as statusDetailBuilding is, in the "<stage>: <word>" shape. The projection
// that serves a run blanks it for a RUNNING run, so it is read off the stored row (macPrepDone) and never
// reaches a client.
const statusDetailMacPrepDone = "prep: done"

// statusDetailMacPrepRunning is written before the prep starts, so a restart of the control plane during it
// leaves a mark: sweepRunWatchers fails a run adopted with it (failInterruptedMacPrep) instead of leaving it
// RUNNING with its window refused for good. macPrepDone stays an equality check on statusDetailMacPrepDone.
const statusDetailMacPrepRunning = types.RunStatusDetailMacPrepRunning

// macPrepInterruptedMsg is the sentence of a run whose prep a restart of the control plane cut short.
const macPrepInterruptedMsg = "This run's setup was interrupted when the server restarted. Start a new run."

// macPrepDone says an interactive macOS VM run's prep (repo clone and harness setup) has finished. It is
// written only after `agent-run --prepare` exits 0, and reads the stored row: a run read back through the
// serving projection is never done. The attended window must not open before it is true.
func macPrepDone(run types.AgentRun) bool { return run.StatusDetail == statusDetailMacPrepDone }

// macOSPrepRunning is GET /runs/{id}'s macos_preparing: a RUNNING interactive macOS VM run, not kept, whose prep
// has not recorded done. It is its own field because mac_window answers its earlier rows (the site switch, the
// profile) before preparing, so a run with windows off would never say its setup is still going. stored is the
// stored row (macPrepDone).
func macOSPrepRunning(stored types.AgentRun) bool {
	return stored.State == types.RunRunning && !runIsKept(stored) && macRunPreparing(stored)
}

// macPrepareTimeout bounds `agent-run --prepare`: a shallow clone of each repo and the harness setup.
// A variable so a test can shorten it. It also bounds the two stage writes that frame the launcher.
var macPrepareTimeout = 20 * time.Minute

// macPrepCleanupTimeout bounds a failed prep's audit, sandbox stop and run failure, which run on a context
// of their own so they still run once the prep's budget has expired.
const macPrepCleanupTimeout = 2 * time.Minute

// The sentences a failed prep ends the start with. Each is fixed: what the guest printed or a transport said
// goes to the server log, never to the run's audit row or the hint its owner reads.
const (
	macPrepUnreachedMsg = "The machine could not be reached to prepare it, so the run was not started."
	macPrepEndedMsg     = "The machine's preparation ended before it finished, so the run was not started."
	macPrepRefusedMsg   = "The machine can't serve this run's setup in this release, so the run was not started."
)

// macPrepareArgv is the guest launcher's prep-only mode (macos_agentrun.go, prepareOnly).
var macPrepareArgv = []string{"/usr/local/bin/agent-run", "--prepare"}

// launcherSentenceMax bounds the tail of the launcher output kept to read its sentence from.
const launcherSentenceMax = 64 << 10

// prepareMacOSInteractive gives an interactive macOS VM run the prep a task run gets before the person
// reaches it: the repo clone and the harness setup, from the same guest env Init gave every exec (the grants'
// brokers, never a token). It runs `agent-run --prepare` over ExecStream, never Exec: Exec registers the guest's
// agent process, which the completion watcher waits on, so a prep that exits would end the run
// (startCompletionWatcher, runs_lifecycle.go). On success it records macPrepDone and reports true. On a
// failure it audits run.exec as a failed task start does, stops the sandbox, fails the run with the launcher's
// sentence and reports false.
func (s *Server) prepareMacOSInteractive(ctx context.Context, run types.AgentRun, ref string) bool {
	pctx, cancel := context.WithTimeout(ctx, macPrepareTimeout)
	defer cancel()
	exit := 0
	sentence := s.recordMacPrepStage(pctx, run.ID, statusDetailMacPrepRunning)
	if sentence == "" {
		exit, sentence = s.runMacPrepare(pctx, run.ID, ref)
	}
	if sentence == "" {
		sentence = s.recordMacPrepStage(pctx, run.ID, statusDetailMacPrepDone)
	}
	if sentence != "" {
		// The prep's budget may be spent: the failure's own steps get a context that outlives it.
		cctx, ccancel := context.WithTimeout(context.WithoutCancel(ctx), macPrepCleanupTimeout)
		defer ccancel()
		s.recordAudit(cctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.exec",
			run.ID.String(), "failure", mustJSON(map[string]any{
				"argv": macPrepareArgv, "error": sentence, "exit_code": exit, "reason": "interactive_prepare"})))
		s.stopSandboxOrAudit(cctx, run.ID, ref, "run.exec")
		s.failAndRevokeNeverStarted(cctx, run.ID, types.RunRunning, sentence)
		s.macWindowForgetPending(cctx, run) // a window asked for at start is asked only after a prep that succeeded
		return false
	}
	s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.exec",
		run.ID.String(), "success", mustJSON(map[string]any{"argv": macPrepareArgv, "reason": "interactive_prepare"})))
	return true
}

// runMacPrepare runs the prep launcher to its exit and returns the sentence the start fails with: empty when
// it exited 0, else a fixed account of how it ended. What the guest printed and what the transport said are
// logged for the operator and never returned.
func (s *Server) runMacPrepare(ctx context.Context, runID uuid.UUID, ref string) (exit int, sentence string) {
	sess, err := s.cfg.Runner.ExecStream(ctx, ref, runner.ExecSpec{Argv: macPrepareArgv, NoStdin: true})
	if err != nil {
		slog.ErrorContext(ctx, "wardynd: could not open the macOS VM prep exec",
			slog.String("run_id", runID.String()), slog.Any("err", err))
		return -1, macPrepUnreachedMsg
	}
	defer func() { _ = sess.Close() }()
	stop := context.AfterFunc(ctx, func() { _ = sess.Close() })
	defer stop()
	if sess.Stdin != nil {
		_ = sess.Stdin.Close()
	}
	var out, errOut tailBuffer
	var wg sync.WaitGroup
	for _, d := range []struct {
		r   io.Reader
		dst *tailBuffer
	}{{sess.Stdout, &out}, {sess.Stderr, &errOut}} {
		if d.r == nil {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = io.Copy(d.dst, d.r) // drained to the end: an undrained stream blocks the exec's Wait
		}()
	}
	wg.Wait()
	exit, werr := sess.Wait()
	switch {
	case ctx.Err() != nil:
		return -1, "the machine's preparation did not finish in time, so the run was not started."
	case werr != nil:
		slog.ErrorContext(ctx, "wardynd: the macOS VM prep exec did not report an exit",
			slog.String("run_id", runID.String()), slog.Any("err", werr))
		return -1, macPrepEndedMsg
	case exit == 0:
		return 0, ""
	}
	if line := launcherSentence(string(errOut.b) + "\n" + string(out.b)); line != "" {
		slog.WarnContext(ctx, "wardynd: the macOS VM launcher refused or failed the prep",
			slog.String("run_id", runID.String()), slog.Int("exit", exit), slog.String("guest_output", line))
	}
	if exit == guestagent.AgentRunRefused {
		return exit, macPrepRefusedMsg
	}
	return exit, "the machine's preparation failed (agent-run --prepare exited " + strconv.Itoa(exit) + "), so the run was not started."
}

// tailBuffer keeps the last launcherSentenceMax bytes written to it: the launcher's sentence is its last line.
type tailBuffer struct{ b []byte }

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.b = append(t.b, p...)
	if len(t.b) > launcherSentenceMax {
		t.b = append(t.b[:0], t.b[len(t.b)-launcherSentenceMax:]...)
	}
	return len(p), nil
}

// launcherSentence is the last "agent-run: <sentence>" line of the launcher's output, without its prefix.
func launcherSentence(output string) string {
	sentence := ""
	for _, line := range strings.Split(output, "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "agent-run: "); ok && rest != "" {
			sentence = rest
		}
	}
	return sentence
}

// recordMacPrepStage writes detail (a prep stage) to the run's status_detail, once more on a failed write, and
// returns the sentence the start fails with when it cannot: a prep that is not on record would keep the window
// closed for good (done) or leave a restart nothing to find (running).
func (s *Server) recordMacPrepStage(ctx context.Context, runID uuid.UUID, detail string) string {
	err := errStoreUnsupported
	if s.cfg.Store != nil {
		err = s.cfg.Store.SetRunStatusDetail(ctx, runID, detail)
	}
	if errors.Is(err, errStoreUnsupported) {
		return "the machine's preparation can't be recorded in this store, so the run was not started."
	}
	if err != nil {
		err = s.cfg.Store.SetRunStatusDetail(ctx, runID, detail)
	}
	if err != nil {
		slog.ErrorContext(ctx, "wardynd: could not record a macOS VM's prep stage; failing the run",
			slog.String("run_id", runID.String()), slog.String("stage", detail), slog.Any("err", err))
		return "the machine's preparation could not be recorded, so the run was not started."
	}
	return ""
}

// macPrepInterrupted says a run adopted after a restart was an interactive macOS VM run whose prep was
// under way when the control plane stopped.
func macPrepInterrupted(run types.AgentRun) bool {
	return run.Interactive && run.MachineKind.IsMacOSVM() && run.State == types.RunRunning &&
		run.StatusDetail == statusDetailMacPrepRunning
}

// failInterruptedMacPreps hands each run of runs that macPrepInterrupted names to endLostStart and returns the
// rest. The sweep that adopts runs calls it first: left adopted, an interrupted run would stay RUNNING with its
// window refused as "preparing" for good. The dispatch that runs a prep holds the run's lease throughout, so one
// still alive stamps it again within claim's grace and keeps its run.
func (s *Server) failInterruptedMacPreps(runs []types.AgentRun, claim watcherClaim) []types.AgentRun {
	rest := make([]types.AgentRun, 0, len(runs))
	for _, run := range runs {
		if macPrepInterrupted(run) {
			s.endLostStart(run.ID, claim, func(ctx context.Context) bool {
				return s.failInterruptedMacPrep(ctx, run, claim.stamp)
			})
			continue
		}
		rest = append(rest, run)
	}
	return rest
}

// failInterruptedMacPrep ends a run macPrepInterrupted names, as reconcileFinalize ends a stranded one: the
// RUNNING -> FAILED transition, the sentence as its failure hint, then the shared terminal tail (run.reconcile
// audit, revoke cascade, sandbox teardown). reconcileFinalize itself leaves a run its runner holds to the
// runner, and an interactive macOS VM run has no execution row to receive an exit from, so this ends it here.
// claimed is the heartbeat the sweep's claim wrote; the run is read again under its lock, since its lifetime may have
// ended in the grace and left it kept for its files (runIsKept). It reports whether it ended the run.
func (s *Server) failInterruptedMacPrep(ctx context.Context, run types.AgentRun, claimed time.Time) bool {
	ctx, unlock, locked := s.lockRunEnd(ctx, run.ID, endHoldSweep) // through the tail's computer folder pass
	if !locked {
		return false
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(ctx, reconcileFinalizeTimeout)
	defer cancel()
	cur, err := s.cfg.Store.GetRun(ctx, run.ID)
	if err != nil {
		slog.ErrorContext(ctx, "wardynd: reconcile get run failed",
			slog.String("run_id", run.ID.String()), slog.Any("err", err))
		return false
	}
	if !macPrepInterrupted(cur) || runIsKept(cur) {
		return false
	}
	applied, err := s.casRunStatePrepRunning(ctx, run.ID, claimed)
	if err != nil {
		slog.ErrorContext(ctx, "wardynd: reconcile finalize failed",
			slog.String("run_id", run.ID.String()), slog.Any("err", err))
		return false
	}
	if !applied {
		return false // the prep recorded done, its dispatch stamped the lease, the run is kept, or someone else ended it
	}
	if herr := s.cfg.Store.SetRunFailureHint(ctx, run.ID, macPrepInterruptedMsg); herr != nil {
		slog.WarnContext(ctx, "wardynd: could not persist reconciled run failure hint",
			slog.String("run_id", run.ID.String()), slog.Any("err", herr))
	}
	s.finalizeRunTail(ctx, run.ID, run.SandboxRef, "run.reconcile", "success",
		map[string]any{"to": string(types.RunFailed), "reason": macPrepInterruptedMsg})
	return true
}

// runStateDetailEnder is the store's RUNNING-to-terminal move that also requires the stored status_detail and the
// watcher heartbeat a claim wrote.
type runStateDetailEnder interface {
	UpdateRunStateIfDetail(ctx context.Context, id uuid.UUID, from, to types.RunState, detail string, claimed time.Time) (bool, error)
}

// casRunStatePrepRunning moves a run from RUNNING to FAILED only while its stored row still says its prep is
// running, its lease still carries claimed and it is not kept: a prep that has since recorded done, or whose dispatch
// has since stamped the lease, is not ended. The end holds the run's start lock around the write, as casRunState does. A
// store without the conditional write ends on the state alone.
func (s *Server) casRunStatePrepRunning(ctx context.Context, runID uuid.UUID, claimed time.Time) (bool, error) {
	ender, ok := s.cfg.Store.(runStateDetailEnder)
	if !ok {
		return s.casRunState(ctx, runID, types.RunRunning, types.RunFailed)
	}
	release := s.FenceRunStarts(ctx, runID)
	applied, err := ender.UpdateRunStateIfDetail(ctx, runID, types.RunRunning, types.RunFailed, statusDetailMacPrepRunning, claimed)
	release()
	s.runStateMoved(runID, types.RunRunning, types.RunFailed, applied)
	return applied, err
}

// runResources is the runner's reservation for run: the settled policy limits, the soft-disk mark
// settleMainDrive returned, the run's GPU, and a pod deadline that follows the run's own cap.
func (s *Server) runResources(ctx context.Context, run types.AgentRun, rl *types.ResourceLimits, diskSoft bool) runner.Resources {
	resources := resourceLimitsToRunner(rl)
	resources.DiskMiBSoft = diskSoft
	resources.GPU = run.GPU
	if run.LifetimeCapAt != nil {
		// The run pods' deadline follows this run's own cap, not a driver-wide one (podLifetimeCap).
		resources.LifetimeCap = s.podLifetimeCap(ctx, *run.LifetimeCapAt)
	}
	return resources
}
