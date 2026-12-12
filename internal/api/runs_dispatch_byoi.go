// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/remote"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// byoiExecLessRefused refuses a BYOI image outright, before it can even
// ATTEMPT the selftest, on an exec-less (krun microVM) substrate.
// runAsMainProcess (internal/runner/docker/driver.go) makes the
// sandbox's container process ITSELF the agent on that substrate — there is
// no separate exec slot — so byoiSelftest's own Exec would consume the
// sandbox's one process, guaranteeing the task Exec that follows it fails
// against an already-exited container (Exec would be called twice: once for
// the selftest, once for the task). Refuses up front (audit + teardown +
// FAILED) instead of wasting the slot finding that out the hard way.
// Capabilities().Resolved[cc] carries an "oci/krun" runtime label on that
// substrate (Kata/CC3 stays exec-capable: its Resolved label carries no such
// prefix). Reports whether it refused; the caller must return immediately.
func (s *Server) byoiExecLessRefused(ctx context.Context, run types.AgentRun, ref string) bool {
	caps, cerr := s.runCapabilities(ctx, run)
	if cerr != nil || !strings.HasPrefix(caps.Resolved[run.ConfinementClass], "oci/krun") {
		return false
	}
	s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.selftest",
		run.ID.String(), "failure", mustJSON(map[string]any{
			"confinement_class": run.ConfinementClass,
			"detail": "BYOI images are refused on an exec-less (krun) runtime: the selftest's own exec " +
				"would consume the sandbox's only process, guaranteeing the task exec that follows it fails",
		})))
	s.stopSandboxOrAudit(ctx, run.ID, ref, "run.selftest")
	s.failAndRevokeNeverStarted(ctx, run.ID, types.RunRunning,
		"BYOI images are not supported on this exec-less (krun) runtime")
	return true
}

// byoiSelftest runs `agent-run --selftest` inside a BYOI sandbox and waits for
// its exit, auditing the outcome. It relies on the runner's "latest Exec wins"
// contract: this exec is tracked and Wait'd BEFORE the real task exec replaces
// it, so the subsequent task's completion watcher is unaffected. Returns true
// when the selftest passed (exit 0). failClosed only governs the audit tone —
// the caller decides what to do with a false (fail the batch run, or warn-only
// for interactive). A selftest that cannot even start (missing shell/binary,
// exit 127) surfaces as a non-nil Exec/Wait error → returns false.
// byoiSelftestTimeout bounds the fail-closed BYOI selftest gate so a hostile or
// broken base image whose agent-run --selftest hangs cannot block the dispatch
// goroutine forever — on timeout the gate fails closed (returns false).
const byoiSelftestTimeout = 2 * time.Minute

// byoiSelftest of a run on a runner is the runner's own selftest call
// (runner.Selftester), under execution's generation, which it does not spend. refusal is the runner's refusal
// sentence when it is too old to run one (selftestUnsupported), else "".
func (s *Server) byoiSelftest(ctx context.Context, run types.AgentRun, ref string, execution runnerExecution, failClosed bool) (passed bool, refusal string) {
	ctx, cancel := context.WithTimeout(ctx, byoiSelftestTimeout)
	defer cancel()
	if run.RunnerID != nil {
		// A warn-only run, which is an interactive one, holds no generation for this call (leaseRunOnRunner), and it gets
		// none: a lease's unattempted generation would admit an Exec for as long as the run lives. So the
		// check does not run, and the row says so; the outcome CHECK has no value for a check not run.
		if !failClosed && execution.operation == "" {
			s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.selftest",
				run.ID.String(), "success", mustJSON(map[string]any{"ran": false, "detail": "not run: interactive"})))
			return false, ""
		}
		st, ok := s.cfg.Runner.(runner.Selftester)
		if !ok {
			return s.byoiSelftestExit(ctx, run, 0, runner.ErrSelftestUnsupported, failClosed)
		}
		code, err := st.Selftest(recordingOnlyCall(execution.selftest().bind(ctx), run), ref)
		return s.byoiSelftestExit(ctx, run, code, err, failClosed)
	}
	if _, xerr := s.cfg.Runner.Exec(ctx, ref, runner.SelftestArgv()); xerr != nil {
		s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.selftest",
			run.ID.String(), "failure", mustJSON(map[string]any{
				"error": auditStep(ctx, auditStepSelftestExec, xerr, slog.String("run_id", run.ID.String())), "fail_closed": failClosed,
				"detail": "BYOI image could not run agent-run --selftest (missing shell or harness binary?)",
			})))
		return false, ""
	}
	code, werr := s.cfg.Runner.Wait(ctx, ref)
	return s.byoiSelftestExit(ctx, run, code, werr, failClosed)
}

// byoiSelftestExit audits a selftest's outcome and reports whether it passed, and a runner's refusal of it.
func (s *Server) byoiSelftestExit(ctx context.Context, run types.AgentRun, code int, werr error, failClosed bool) (bool, string) {
	if werr != nil {
		s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.selftest",
			run.ID.String(), "failure", mustJSON(map[string]any{
				"error": selftestWaitError(ctx, run.ID.String(), werr), "fail_closed": failClosed,
			})))
		if selftestUnsupported(werr) {
			return false, remote.SelftestUnsupportedMsg
		}
		return false, ""
	}
	if code != 0 {
		s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.selftest",
			run.ID.String(), "failure", mustJSON(map[string]any{
				"exit_code": code, "fail_closed": failClosed,
				"detail": "BYOI image failed the agent-run contract selftest",
			})))
		return false, ""
	}
	s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.selftest",
		run.ID.String(), "success", mustJSON(map[string]any{"exit_code": 0})))
	return true, ""
}

// selftestWaitError is a failed selftest's audit `error`: a too-old runner's own sentence, else the step.
func selftestWaitError(ctx context.Context, runID string, werr error) string {
	step := auditStep(ctx, auditStepSelftestWait, werr, slog.String("run_id", runID))
	if selftestUnsupported(werr) {
		return remote.SelftestUnsupportedMsg
	}
	return step
}
