// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// pauseReceipt is what a person's pause did: the pause generation it left (pauseGen), how the agent is held, the
// flush's outcome, and for a stopped pause the conversation its harness recorded and its credential revoke.
type pauseReceipt struct {
	Gen     int64
	Kind    types.PauseKind
	Flushed bool
	Flush   string
	Harness harnessResume
	Revoke  revokeReceipt
}

// pauseGen is a pause's generation: its paused_at, which a Resume of a stopped pause moves strictly later
// (store.RunStopPauser.MarkRunResuming). 0 for a run that is not paused.
func pauseGen(run types.AgentRun) int64 {
	if run.PausedAt == nil {
		return 0
	}
	return run.PausedAt.UnixMicro()
}

// pauseReceiptOf is run's receipt, read after its pause landed, with the flush's outcome.
func pauseReceiptOf(run types.AgentRun, flush string) pauseReceipt {
	return pauseReceipt{Gen: pauseGen(run), Kind: run.PausedReason.Kind(), Flushed: flush == flushOK, Flush: flush}
}

// resumeClaimTTL is how long a Resume's claim of a stopped pause (MarkRunResuming) holds the run: the revive's start
// bound, its claimed part's bound, and a minute for clock skew between wardynd and the database. A variable only so a
// test can shorten it.
var resumeClaimTTL = leaseWait + reviveRunnerTimeout + reviveClaimedTimeout + time.Minute

// errPauseGenMoved is resumeStoppedOn's refusal of a run whose stopped pause is not the generation the caller holds.
var errPauseGenMoved = errors.New("the run's pause moved on since its generation was read")

// errResumeStopUnwired answers a Resume of a stopped pause on a store that cannot record one; no runtime call is made.
var errResumeStopUnwired = errors.New("the run store cannot resume a stopped pause")

// errResumeInProgress answers a Resume of a stopped pause that another Resume has claimed and is still starting.
var errResumeInProgress = pauseRefused(http.StatusConflict, reasonRunResumeInProgress,
	"A resume of this run is already in progress; check the run again in a minute.")

// resumeClaimReadBound bounds the read a Resume makes, when its run's lock is held, to tell another Resume's claim from
// any other holder. A read that cannot answer in time tells nothing, and the Resume answers busy.
const resumeClaimReadBound = 2 * time.Second

// pauseStop is the stop method for run, read under its lock held on ctx. The order is the invariant: the intent, then
// the stopped mark (so a crash after it leaves a row settle converges by an end), the thaw of a frozen sandbox, the
// flush that asks the agent to exit, the end that keeps the sandbox, the end of the run's MCP servers (each proxy
// drained first, whatever the agent's end returned), the credential revoke (whatever the ends returned, so the proxies'
// last uploads land before their tokens stop working), and only then the record's clear, once the revoke completed, and
// the row. A revoke that did not complete keeps the record, so the pause sweep revokes again (settleStopped). While an MCP
// server is not confirmed gone the record stays and the answer says so (reasonRunPauseStopUnconfirmed): settle ends
// the servers again, and Resume settles first (reconcileStoppedResume), so it starts nothing until they are gone.
// reason is the audit reason: manual for a person's pause.
func (s *Server) pauseStop(ctx context.Context, run types.AgentRun, actorType types.ActorType, principal, reason string) (pauseReceipt, error) {
	sp, ok := s.cfg.Store.(store.RunStopPauser)
	if !ok {
		return pauseReceipt{}, pauseRefused(http.StatusConflict, reasonRunPauseUnsupported, pauseNoStopPauserMsg)
	}
	intent, wrote, ok := s.notePauseIntent(ctx, run.ID)
	if !ok {
		return pauseReceipt{}, errPauseIntentUnwritten
	}
	clearIntent := func() {
		if wrote {
			heldCall(ctx, heldStoreCallBound, func(ctx context.Context) { s.clearPauseSettle(ctx, run.ID, intent) })
		}
	}
	applied, err := heldWrite(ctx, func(ctx context.Context) (bool, error) {
		return sp.MarkRunPausedBy(ctx, run.ID, types.PauseStopped, run.PausedAt)
	})
	if err != nil {
		return pauseReceipt{}, err // the mark may have landed: the record stays for settle
	}
	if !applied {
		clearIntent()
		return pauseReceipt{}, errResumeRunNotLive
	}
	cur, err := s.getRunHeld(ctx, run.ID)
	if err != nil {
		return pauseReceipt{}, err
	}
	if run.PausedAt != nil {
		s.thawForStop(ctx, cur) // an exec into a frozen sandbox is refused; the end thaws again
	}
	flush, exited := s.flushAgent(ctx, cur, flushStop)
	rec := pauseReceiptOf(cur, flush)
	data := map[string]any{"reason": reason, "paused_reason": types.PauseStopped, "method": "stop", "flush": rec.Flush, "gen": rec.Gen}
	if exited { // the agent is gone, so its conversation is complete on disk
		var atPause string
		rec.Harness, atPause = s.harnessAtPause(ctx, cur)
		data["harness"] = harnessAudit(rec.Harness, atPause)
	} else {
		data["harness"] = harnessAudit(harnessResume{}, atPauseNotRun)
	}
	wipeFailed, err := s.endStoppedSandbox(ctx, cur)
	mcpLeft := []string{mcpRowsUnread} // until the end answers
	heldCall(ctx, mcpSandboxEndTimeout, func(ctx context.Context) { mcpLeft = s.endRunMCPSandboxes(ctx, run.ID, mcpEndPaused) })
	mcpGone := len(mcpLeft) == 0
	unsupportedExited := errors.Is(err, runner.ErrEndUnsupported) && exited
	var rerr error
	if rec.Revoke, rerr = s.revokeAtPause(ctx, run.ID, rec.Gen); rerr != nil {
		slog.WarnContext(ctx, "wardynd: a stopped pause's credential revoke failed; its record stays, so settle revokes again",
			slog.String("run_id", run.ID.String()), slog.Any("err", rerr))
	}
	data["revoke"] = revokeAudit(rec.Revoke, rerr)
	if unsupportedExited && mcpGone && rerr == nil {
		clearIntent() // the record is done once the revoke is; the failure row below still says the sandbox runs
	}
	switch {
	case errors.Is(err, runner.ErrEndUnsupported) && !exited:
		// Neither the flush nor the runtime shows the agent stopped: the record stays, so settle checks again, and
		// Resume confirms the stop before it starts the agent.
		data["error"] = "end_unsupported_stop_unconfirmed"
		s.recordAuditHeld(ctx, s.auditEvent(&run.ID, actorType, principal, "run.pause", run.ID.String(), "failure", mustJSON(data)))
		return pauseReceipt{}, pauseRefused(http.StatusConflict, reasonRunPauseUnsupported, pauseStopUnconfirmedMsg)
	case err != nil && !unsupportedExited:
		return pauseReceipt{}, err // the record stays: settle ends the sandbox of a stopped row
	case !mcpGone:
		// An MCP server's sandbox may still run: the record stays, so settle ends the servers again, and Resume
		// confirms they are gone before it starts the agent.
		data["error"], data["mcp_unconfirmed"] = "mcp_servers_unconfirmed", mcpLeft
		slog.WarnContext(ctx, "wardynd: a stopped pause could not confirm its MCP servers are gone; it stays pending",
			slog.String("run_id", run.ID.String()), slog.Any("servers", mcpLeft))
		s.recordAuditHeld(ctx, s.auditEvent(&run.ID, actorType, principal, "run.pause", run.ID.String(), "failure", mustJSON(data)))
		return pauseReceipt{}, pauseRefused(http.StatusConflict, reasonRunPauseStopUnconfirmed, pauseMCPUnconfirmedMsg)
	case unsupportedExited:
		// The flush saw every process but PID 1 exit (whether or not its sync did), so the row keeps its stopped mark and its owed start, and
		// the record is done.
		data["error"] = "end_unsupported_after_flush"
		s.recordAuditHeld(ctx, s.auditEvent(&run.ID, actorType, principal, "run.pause", run.ID.String(), "failure", mustJSON(data)))
		return pauseReceipt{}, pauseRefused(http.StatusConflict, reasonRunPauseUnsupported,
			"The agent was asked to exit and has stopped, but this runtime could not stop the sandbox. The run stays paused; Resume starts the agent again.")
	}
	if wipeFailed != "" {
		data["wipe_failed"] = wipeFailed
	}
	if rerr == nil { // a revoke that did not complete keeps the record, so the pause sweep revokes again
		clearIntent()
	}
	s.recordAuditHeld(ctx, s.auditEvent(&run.ID, actorType, principal, "run.pause", run.ID.String(), "success", mustJSON(data)))
	return rec, nil
}

// thawForStop thaws run's sandbox before the stop's flush, on the runtime call bound. A failure is left to the flush,
// which then records it, and to the end, which thaws again.
func (s *Server) thawForStop(ctx context.Context, run types.AgentRun) {
	f, ok := s.cfg.Runner.(runner.Freezer)
	if !ok {
		return
	}
	tctx, cancel := context.WithTimeout(ctx, pauseRuntimeCallTimeout)
	defer cancel()
	if err := f.ThawSandbox(tctx, run.SandboxRef); err != nil && !errors.Is(err, runner.ErrFreezeUnsupported) {
		slog.WarnContext(ctx, "wardynd: thawing a run before its stop failed", slog.String("run_id", run.ID.String()), slog.Any("err", err))
	}
}

// endStoppedSandbox moves a stopped pause's sandbox to its row: thawed (a frozen container does not stop), then ended
// and kept (endSandbox), on the runtime call bound. runner.ErrEndUnsupported is the caller's to answer.
func (s *Server) endStoppedSandbox(ctx context.Context, run types.AgentRun) (wipeFailed string, err error) {
	ctx, cancel := context.WithTimeout(ctx, pauseRuntimeCallTimeout)
	defer cancel()
	if f, ok := s.cfg.Runner.(runner.Freezer); ok {
		if err := f.ThawSandbox(ctx, run.SandboxRef); err != nil && !errors.Is(err, runner.ErrFreezeUnsupported) {
			return "", err
		}
	}
	return s.endSandbox(ctx, run)
}

// revivePausedRefusal is the revive door's, the bulk restart's and the live egress edit's answer for a run a person
// paused with its agent stopped: only Resume starts it again.
func revivePausedRefusal() *reviveError {
	return reviveRefused(http.StatusConflict, reasonRevivePausedByPerson, "run was paused by a person; resume it from the run's page")
}

// agentStartOwed reports whether run id's agent start is still owed (agent_stopped_at set). A store that cannot say
// counts as owed.
func (s *Server) agentStartOwed(ctx context.Context, id uuid.UUID) (bool, error) {
	if s.cfg.Store == nil {
		return true, nil
	}
	owed, err := heldRead(ctx, func(ctx context.Context) (bool, error) { return s.cfg.Store.RunAgentStopped(ctx, id) })
	if errors.Is(err, errStoreUnsupported) {
		return true, nil
	}
	return owed, err
}

// pauseStopUnconfirmedMsg is the answer for a stop whose agent's exit neither the flush nor the runtime confirmed.
const pauseStopUnconfirmedMsg = "This runtime could not stop the sandbox, and the agent's exit could not be confirmed. " +
	"The run is marked paused while Wardyn checks again; Resume confirms the stop before it starts the agent."

// pauseMCPUnconfirmedMsg is the answer for a stop whose run's MCP servers are not all confirmed gone.
const pauseMCPUnconfirmedMsg = "The agent was stopped, but not every MCP server of the run could be confirmed stopped. " +
	"The run is marked paused while Wardyn stops them again; Resume confirms they are stopped before it starts the agent. " +
	"End the run to give up on it."

// errStopUnconfirmed is Resume's answer for a stopped pause whose agent's exit is still not confirmed. Ending the run
// gives up on it: a settle of a run that is no longer running is done (settlePauseHeld).
var errStopUnconfirmed = pauseRefused(http.StatusConflict, reasonRunResumeStopUnconfirmed,
	"The agent's stop is not confirmed yet, so it is not started again; try again in a minute, or end the run to give up on it.")

// errPauseRevokeUnfinished is Resume's answer for a stopped pause whose credential revoke did not complete.
var errPauseRevokeUnfinished = pauseRefused(http.StatusServiceUnavailable, reasonRunPauseRevokeFailed,
	"The run's credentials from before the pause could not all be revoked, so the agent is not started again; try again in a minute.")

// stopMCPUnconfirmed is Resume's answer for a stopped pause whose MCP servers in left are not confirmed gone: each
// entry names a server, or is a sentence (mcpRowsUnread, mcpUnkillable) that stands on its own.
func stopMCPUnconfirmed(left []string) error {
	var names, said []string
	for _, l := range left {
		if l == mcpRowsUnread || l == mcpUnkillable {
			said = append(said, l+".")
		} else {
			names = append(names, l)
		}
	}
	if len(names) > 0 {
		said = append(said, "These MCP servers of the run are not confirmed stopped yet: "+strings.Join(names, ", ")+".")
	}
	return pauseRefused(http.StatusConflict, reasonRunResumeStopUnconfirmed, strings.Join(said, " ")+
		" The agent is not started again; try again in a minute, or end the run to give up on it.")
}

// stopSettle is what settleStopped left: settled, else which parts are still owed. agentOpen is an agent whose
// sandbox's end or exit is not confirmed, mcpLeft the MCP servers not confirmed gone (endRunMCPSandboxes), and
// revokeOwed a credential revoke that did not complete.
type stopSettle struct {
	settled    bool
	agentOpen  bool
	mcpLeft    []string
	revokeOwed bool
}

// settleStopped is settlePauseHeld for a stopped pause, with the lock held on lctx and mctx the runtime call's bound:
// while the agent's start is owed, its sandbox and its MCP servers are ended; once a start has landed, nothing is owed. Where the runtime
// cannot end the sandbox, the stop's flush runs again. The credential revoke runs after those attempts whatever they
// answered, since it does not need them to succeed, and it is settled only once the agent's stop, every MCP server's
// end and the revoke are all confirmed.
func (s *Server) settleStopped(ctx, lctx, mctx context.Context, cur types.AgentRun) stopSettle {
	owed, err := s.agentStartOwed(lctx, cur.ID)
	if err != nil {
		slog.WarnContext(ctx, "wardynd: settling a stopped pause could not read its agent's start", slog.String("run_id", cur.ID.String()), slog.Any("err", err))
		return stopSettle{agentOpen: true}
	}
	if !owed {
		return stopSettle{settled: db.LockHeld(lctx) == nil}
	}
	_, err = s.endStoppedSandbox(mctx, cur)
	var out stopSettle
	out.mcpLeft = []string{mcpRowsUnread} // until the end answers
	heldCall(lctx, mcpSandboxEndTimeout, func(ctx context.Context) { out.mcpLeft = s.endRunMCPSandboxes(ctx, cur.ID, mcpEndPaused) })
	switch {
	case errors.Is(err, runner.ErrEndUnsupported):
		if flush, exited := s.flushAgent(lctx, cur, flushStop); !exited {
			slog.WarnContext(ctx, "wardynd: a stopped pause's runtime cannot end its sandbox and its agent's exit is not confirmed",
				slog.String("run_id", cur.ID.String()), slog.String("flush", flush))
			out.agentOpen = true
		}
	case err != nil:
		slog.WarnContext(ctx, "wardynd: settling a stopped pause could not end its sandbox", slog.String("run_id", cur.ID.String()), slog.Any("err", err))
		out.agentOpen = true
	}
	out.revokeOwed = !s.settleRevoke(ctx, lctx, cur) // whatever the ends answered: the revoke does not need them
	if len(out.mcpLeft) > 0 {
		slog.WarnContext(ctx, "wardynd: settling a stopped pause could not confirm its MCP servers are gone",
			slog.String("run_id", cur.ID.String()), slog.Any("servers", out.mcpLeft))
	}
	out.settled = !out.agentOpen && len(out.mcpLeft) == 0 && !out.revokeOwed && db.LockHeld(lctx) == nil
	return out
}

// answerResumeStopped is handleResumeRun for a stopped pause (resumeStopped).
func (s *Server) answerResumeStopped(w http.ResponseWriter, r *http.Request, run types.AgentRun) {
	paused, err := s.resumeStopped(r.Context(), r, run)
	var refused *errResumeRefused
	var rerr *reviveError
	switch {
	case err == nil:
		writeJSON(w, http.StatusOK, map[string]any{"id": run.ID, "paused": paused})
	case errors.As(err, &refused):
		writeErrorReason(w, refused.ref.status, refused.ref.reason, refused.ref.msg)
	case errors.As(err, &rerr):
		writeErrorReason(w, rerr.status, rerr.reason, rerr.msg)
	case db.LockRefused(err):
		writeLockRefused(w, r, err)
	default:
		writeErrorReason(w, http.StatusBadGateway, reasonRunResumeFailed, "resuming the run failed; try again")
	}
}

// resumeStopped resumes a stopped pause (the order is the invariant): the move check, then under the run's lock, tried
// and never waited for (lockStoppedResume), the re-read, the local containment check, an owed settle, and the claim
// (MarkRunResuming) that moves the row to resuming at a new generation before any runtime call; then, with the lock
// released, the revive that rebuilds the proxy under a fresh token and starts the agent; then the clear, fenced on the
// claim's generation. paused is the row's pause after it.
func (s *Server) resumeStopped(ctx context.Context, r *http.Request, run types.AgentRun) (paused bool, err error) {
	if err := s.refuseMoveInFlight(ctx, run.ID); err != nil {
		return false, err
	}
	sp, ok := s.cfg.Store.(store.RunStopPauser)
	if !ok {
		return false, errResumeStopUnwired
	}
	actorType, principal := actorFromRequest(r)
	lctx, unlock, err := s.lockStoppedResume(ctx, run.ID)
	if err != nil {
		return false, err
	}
	cur, resumeAt, settled, done, err := s.claimStoppedResume(lctx, sp, run.ID, actorType, principal)
	unlock()
	if err != nil || done {
		return false, err
	}
	rctx, cancel := context.WithDeadline(withPauseResume(r.Context()), resumeAt.Add(leaseWait+reviveRunnerTimeout))
	defer cancel()
	_, rerr := s.reviveFromRequest(r.WithContext(rctx), cur, true)
	// The clear outlives a client that went away during the revive: a running agent is never left under resuming.
	ctx8, cancel8 := context.WithTimeout(context.WithoutCancel(r.Context()), heldStoreCallBound+db.LockWait)
	defer cancel8()
	if rerr != nil {
		s.releaseFailedResume(ctx8, sp, run.ID, resumeAt, settled, rerr.lost)
		return false, rerr
	}
	return s.clearResumed(ctx8, sp, run.ID, resumeAt, actorType, principal)
}

// lockStoppedResume tries run id's lock for resumeStopped and never waits for it: a revive holds that lock through the
// agent's start (lockRevive), and a settle, a lease pass and an end take it too, so a wait could run out db.LockWait on
// a lock connection. A held lock alone says nothing about who holds it. It answers errResumeInProgress only when the
// row, read again without the lock, carries a fresh Resume claim, and is otherwise busy (db.ErrLockBusy). A lock that
// cannot be asked for is that refusal. An expired claim stays busy until the lock frees, and claimStoppedResume then
// takes it over under the lock.
func (s *Server) lockStoppedResume(ctx context.Context, id uuid.UUID) (context.Context, func(), error) {
	lctx, unlock, ok, err := s.locker().TryLock(ctx, db.NewLockKey(db.RunOpLockClass, id.String()))
	switch {
	case err != nil:
		return ctx, nil, err
	case ok:
		return lctx, unlock, nil
	case s.resumeClaimFresh(ctx, id):
		return ctx, nil, errResumeInProgress
	}
	return ctx, nil, db.ErrLockBusy
}

// resumeClaimFresh reports whether run id, read without its lock, is live and claimed by a Resume less than
// resumeClaimTTL ago by the database's clock, the age MarkRunResuming judges a claim by. A read that fails says no.
func (s *Server) resumeClaimFresh(ctx context.Context, id uuid.UUID) bool {
	ctx, cancel := context.WithTimeout(ctx, resumeClaimReadBound)
	defer cancel()
	cur, err := s.cfg.Store.GetRun(ctx, id)
	if err != nil || !runLive(cur) || cur.PausedReason != types.PauseResuming || cur.PausedAt == nil {
		return false
	}
	now, err := s.dbNow(ctx)
	return err == nil && cur.PausedAt.Add(resumeClaimTTL).After(now)
}

// claimStoppedResume is resumeStopped's part under the run's lock held on ctx. done is true when no start was owed and
// the pause was only cleared; otherwise cur is the claimed row, resumeAt its new generation and settled the due time of the
// settle record it settled, zero when none was held.
func (s *Server) claimStoppedResume(ctx context.Context, sp store.RunStopPauser, id uuid.UUID, actorType types.ActorType, principal string) (cur types.AgentRun, resumeAt, settled time.Time, done bool, err error) {
	if cur, err = s.getRunHeld(ctx, id); err != nil {
		return cur, resumeAt, settled, false, err
	}
	switch {
	case !runLive(cur) || cur.SandboxRef == "":
		return cur, resumeAt, settled, false, pauseRefused(http.StatusConflict, reasonRunResumeNotRunning, "run is not running; there is nothing to resume (state="+string(cur.State)+")")
	case cur.PausedReason.Kind() != types.PauseStop:
		return cur, resumeAt, settled, false, pauseRefused(http.StatusConflict, reasonRunPauseChanged, "The run's pause changed while Resume was starting; resume it again.")
	}
	if err = s.refuseLocalContained(ctx, cur); err != nil {
		return cur, resumeAt, settled, false, err
	}
	// Whether the start is still owed is read ahead of the reconcile (which leaves it as it was), so a Resume that
	// owes a start is refused for a runner that left its pool before it settles, thaws or claims anything. One
	// that owes none only clears a completed transition, and is not asked.
	owed, err := s.agentStartOwed(ctx, id)
	if err != nil {
		return cur, resumeAt, settled, false, err
	}
	if owed {
		if err = s.stoppedResumePoolRefusal(ctx, cur, actorType, principal); err != nil {
			return cur, resumeAt, settled, false, err
		}
	}
	if settled, err = s.reconcileStoppedResume(ctx, cur); err != nil {
		return cur, resumeAt, settled, false, err
	}
	if owed && cur.PausedReason == types.PauseStopped {
		// A mint committed after the pause's own revoke is revoked before the claim, and a revoke the pause left
		// unfinished is finished; the row stays stopped when it fails.
		if _, err = s.revokeAtPause(ctx, id, pauseGen(cur)); err != nil {
			slog.WarnContext(ctx, "wardynd: a stopped pause's credential revoke failed before its Resume", slog.String("run_id", id.String()), slog.Any("err", err))
			return cur, resumeAt, settled, false, errPauseRevokeUnfinished
		}
	}
	if !owed { // a Resume's start landed before its clear: only the clear is left
		if _, err = heldWrite(ctx, func(ctx context.Context) (bool, error) { return sp.ClearRunPausedAt(ctx, id, *cur.PausedAt) }); err != nil {
			return cur, resumeAt, settled, false, err
		}
		s.pause.dropDenial(id)
		s.recordAuditHeld(ctx, s.auditEvent(&id, actorType, principal, "run.resume", id.String(), "success",
			mustJSON(map[string]any{"reason": "resume", "method": "stop", "paused_reason": cur.PausedReason})))
		return cur, resumeAt, settled, true, nil
	}
	type claim struct {
		at time.Time
		ok bool
	}
	c, err := heldWrite(ctx, func(ctx context.Context) (claim, error) {
		at, ok, err := sp.MarkRunResuming(ctx, id, *cur.PausedAt, resumeClaimTTL)
		return claim{at, ok}, err
	})
	switch {
	case err != nil:
		return cur, resumeAt, settled, false, err
	case !c.ok && cur.PausedReason == types.PauseResuming:
		return cur, resumeAt, settled, false, errResumeInProgress
	case !c.ok:
		return cur, resumeAt, settled, false, pauseRefused(http.StatusConflict, reasonRunPauseChanged, "The run's pause changed while Resume was starting; resume it again.")
	}
	cur.PausedAt, cur.PausedReason = &c.at, types.PauseResuming
	return cur, c.at, settled, false, nil
}

// reconcileStoppedResume settles a stopped pause's owed record before Resume claims it, under the run's lock held on
// ctx and on any runtime: a stop whose agent's exit was never confirmed is confirmed (settleStopped) before Resume starts
// the agent, and errStopUnconfirmed, or stopMCPUnconfirmed naming the servers, answers one it still cannot confirm;
// errPauseRevokeUnfinished answers one whose stop is confirmed but whose revoke is not. A settled record stays: a
// runtime call cut before this can still land, and the pause sweep looks again before it deletes the record. It answers that record's due time, zero when none was held.
func (s *Server) reconcileStoppedResume(ctx context.Context, cur types.AgentRun) (time.Time, error) {
	st, ok := s.cfg.Store.(store.PauseSettler)
	if !ok {
		return time.Time{}, nil
	}
	due, err := heldRead(ctx, func(ctx context.Context) (time.Time, error) { return st.PauseSettleFor(ctx, cur.ID) })
	if err != nil || due.IsZero() {
		return time.Time{}, err
	}
	mctx, cancel := context.WithTimeout(ctx, pauseRuntimeCallTimeout)
	defer cancel()
	switch left := s.settleStopped(ctx, ctx, mctx, cur); {
	case left.settled:
	case left.agentOpen:
		return time.Time{}, errStopUnconfirmed
	case len(left.mcpLeft) > 0:
		return time.Time{}, stopMCPUnconfirmed(left.mcpLeft)
	case left.revokeOwed:
		return time.Time{}, errPauseRevokeUnfinished
	default:
		return time.Time{}, errStopUnconfirmed
	}
	return due, nil
}

// releaseFailedResume answers a revive that failed after resumeStopped's claim at resumeAt, under the run's lock: a
// revive refused before its own claim gives the claim back (the row reads stopped again, so a retry revives at once);
// one that put the run back to lost clears the pause, as a reboot loss does, and the lost machinery owns the run. A run
// that reads stopped again has the record its claim settled (due at settled) deleted: while one is held, the run is not
// taken to be without a proxy (keptWithoutProxy), and a tree's token hold it cannot confirm would end it.
func (s *Server) releaseFailedResume(ctx context.Context, sp store.RunStopPauser, id uuid.UUID, resumeAt, settled time.Time, lost bool) {
	lctx, unlock, err := s.lockRunOp(ctx, id)
	if err != nil {
		slog.WarnContext(ctx, "wardynd: a failed resume could not take its run's lock to give its claim back",
			slog.String("run_id", id.String()), slog.Any("err", err))
		return
	}
	defer unlock()
	write := sp.ReleaseRunResuming
	if lost {
		write = sp.ClearRunPausedAt
	}
	ok, err := heldWrite(lctx, func(ctx context.Context) (bool, error) { return write(ctx, id, resumeAt) })
	if err != nil {
		slog.WarnContext(ctx, "wardynd: a failed resume could not give its claim back", slog.String("run_id", id.String()),
			slog.Bool("lost", lost), slog.Any("err", err))
	}
	if ok && !lost {
		heldCall(lctx, heldStoreCallBound, func(ctx context.Context) { s.clearPauseSettle(ctx, id, settled) })
	}
}

// clearResumed is resumeStopped's clear after its revive worked, fenced on the claim's generation resumeAt. A clear
// that does not apply re-reads the row: a run no longer live is refused, and any other was cleared by a later Resume
// or paused again since, so this Resume still answers that it worked.
func (s *Server) clearResumed(ctx context.Context, sp store.RunStopPauser, id uuid.UUID, resumeAt time.Time, actorType types.ActorType, principal string) (bool, error) {
	lctx, unlock, err := s.lockRunOp(ctx, id)
	if err != nil {
		return false, err
	}
	defer unlock()
	data := map[string]any{"reason": "resume", "method": "stop", "paused_reason": types.PauseResuming}
	cleared, err := heldWrite(lctx, func(ctx context.Context) (bool, error) { return sp.ClearRunPausedAt(ctx, id, resumeAt) })
	if err != nil {
		return false, err
	}
	paused := false
	if !cleared {
		cur, err := s.getRunHeld(lctx, id)
		switch {
		case err != nil:
			return false, err
		case cur.State != types.RunRunning || cur.LostAt != nil:
			return false, pauseRefused(http.StatusConflict, reasonRunResumeNotRunning, "run is not running; there is nothing to resume (state="+string(cur.State)+")")
		}
		paused, data["clear"] = cur.PausedAt != nil, "superseded"
	}
	s.pause.dropDenial(id)
	s.recordAuditHeld(lctx, s.auditEvent(&id, actorType, principal, "run.resume", id.String(), "success", mustJSON(data)))
	return paused, nil
}

// resumeStoppedOn starts the agent of run's stopped pause at generation gen on sandboxRef, for a move whose destination
// already holds it, and clears the pause. It refuses errPauseGenMoved unless the row is still that stopped pause on
// that sandbox; the agent is started only while its start is still owed. Before a move may reach it (moveReachable is
// false today), it must pass the settle check Resume makes (reconcileStoppedResume), so it starts nothing while the
// stop's MCP servers are not confirmed gone.
func (s *Server) resumeStoppedOn(ctx context.Context, run types.AgentRun, sandboxRef string, gen int64) error {
	sp, ok := s.cfg.Store.(store.RunStopPauser)
	if !ok {
		return errResumeStopUnwired
	}
	ctx, unlock, err := s.lockRunOp(ctx, run.ID)
	if err != nil {
		return err
	}
	defer unlock()
	cur, err := s.getRunHeld(ctx, run.ID)
	switch {
	case err != nil:
		return err
	case cur.PausedReason != types.PauseStopped || pauseGen(cur) != gen || cur.SandboxRef != sandboxRef:
		return errPauseGenMoved
	}
	owedAt, err := heldRead(ctx, func(ctx context.Context) (*time.Time, error) { return sp.RunAgentStartOwedAt(ctx, run.ID) })
	if err != nil {
		return err
	}
	if owedAt != nil {
		if err := s.startOwedAgent(ctx, cur, *owedAt); err != nil {
			return err
		}
	}
	_, err = heldWrite(ctx, func(ctx context.Context) (bool, error) { return sp.ClearRunPausedAt(ctx, run.ID, *cur.PausedAt) })
	return err
}

// startOwedAgent starts cur's stopped agent (startRevivedAgent) and clears the owed start it was stopped at.
func (s *Server) startOwedAgent(ctx context.Context, cur types.AgentRun, owedAt time.Time) error {
	starter, ok := s.cfg.Runner.(runner.SandboxStarter)
	cl, cok := s.cfg.Store.(interface {
		ClearRunAgentStartOwed(ctx context.Context, id uuid.UUID, gen int, owedAt time.Time) error
	})
	if !ok || !cok {
		return errResumeStopUnwired
	}
	if err := s.startRevivedAgent(ctx, starter, cur); err != nil {
		return err
	}
	_, err := heldWrite(ctx, func(ctx context.Context) (bool, error) {
		return true, cl.ClearRunAgentStartOwed(ctx, cur.ID, 0, owedAt)
	})
	return err
}

// sweepStaleResumes is the pause sweep's backstop for a Resume that died after its agent's start landed and before its
// clear: a resuming row whose claim is stale and whose agent runs is cleared. One whose agent is still stopped is left
// for a person's Resume. A store that cannot record a person's pause has none.
func (s *Server) sweepStaleResumes(ctx context.Context) {
	sp, ok := s.cfg.Store.(store.RunStopPauser)
	if !ok {
		return
	}
	rows, err := sp.ListStaleResumingRuns(ctx, resumeClaimTTL)
	if err != nil {
		slog.WarnContext(ctx, "wardynd: listing stale resumes failed", slog.Any("err", err))
		return
	}
	for _, row := range rows {
		s.clearStaleResume(ctx, sp, row)
	}
}

// clearStaleResume is sweepStaleResumes for one listed row, under the run's lock taken without waiting.
func (s *Server) clearStaleResume(ctx context.Context, sp store.RunStopPauser, row store.StaleResuming) {
	lctx, unlock, ok := s.tryLockRunOp(ctx, row.ID)
	if !ok {
		return
	}
	defer unlock()
	cur, err := s.getRunHeld(lctx, row.ID)
	if err != nil || cur.PausedReason != types.PauseResuming || cur.PausedAt == nil || !cur.PausedAt.Equal(row.PausedAt) {
		return
	}
	if owed, err := s.agentStartOwed(lctx, row.ID); err != nil || owed {
		return
	}
	cleared, err := heldWrite(lctx, func(ctx context.Context) (bool, error) { return sp.ClearRunPausedAt(ctx, row.ID, row.PausedAt) })
	if err != nil || !cleared {
		return
	}
	s.pause.dropDenial(row.ID)
	s.recordAuditHeld(lctx, s.auditEvent(&row.ID, types.ActorSystem, "wardyn/pause", "run.resume", row.ID.String(), "success",
		mustJSON(map[string]any{"reason": "resume", "method": "stop", "clear": "swept"})))
}

// stoppedPauseHolds reports whether run is a stopped pause whose agent is still stopped, so the live watcher leaves it:
// its agent's exit is the pause. A start that cannot be read holds it too; the next sweep decides.
func (s *Server) stoppedPauseHolds(ctx context.Context, run types.AgentRun) bool {
	if run.PausedReason.Kind() != types.PauseStop {
		return false
	}
	owed, err := s.agentStartOwed(ctx, run.ID)
	return err != nil || owed
}
