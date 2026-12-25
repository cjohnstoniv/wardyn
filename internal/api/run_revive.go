// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/identity"
	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerpool"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/internal/version"
)

// Revive and restart with current limits. A run lost to a control-plane outage keeps its agent but loses its proxy
// (run_lost.go); revive builds a new proxy from the run's stored config (run_proxy_config.go) with a fresh run token and
// the owner's CURRENT profile denies unioned over the frozen policy. The same path restarts a live run's proxy.
// A run lost to a reboot (or an outage run whose end passed, probed from the agent's own status, lost_reason stays outage)
// also has its agent stopped: after the new proxy it is started again (runner.SandboxStarter), never before, so its first
// byte out uses the rewritten config; agent-run --revive resumes rather than re-seeds. Only the run's own page does this;
// the admin bulk restart is proxy-only. The proxy image is pulled before the claim, so the window a watcher sweep must
// leave the run alone covers only create+start; keepRebootedRun (run_lost.go) is the guard that leaves it alone.
// Authority is the OWNER's, never the caller's: an admin's own ceiling is empty (effectiveCeiling's operator short-circuit),
// so the caller's click would strip a member's limits. The ceiling comes from the profile captured on the run at create (a
// run whose profile no longer exists is refused); the policy is never re-resolved. The old config comes from the stored row,
// never the proxy container, and its per-run MITM CA is carried over so a running agent keeps trusting its proxy.

// reviveBulkMax bounds one admin restart request.
const reviveBulkMax = 100

// reviveClaimedTimeout bounds a revive from its claim on, as the kill cascade is bounded. It is a variable so
// a test can let it run out; a step that must still work after it runs out takes a fresh bound of its own.
var reviveClaimedTimeout = killCascadeTimeout

// reviveLiveEvery bounds how often a live run's proxy is replaced: each revive
// of a running run removes and recreates its sidecar, and a run that is lost
// is never bounded (#1005).
// ponytail: per process; a stamp on the run row if replicas ever multiply it.
const reviveLiveEvery = time.Minute

// jtiRevoker is an OPTIONAL identity.Provider capability: revoke a single
// token by its own jti, without revoking the whole run (O2, least-privilege
// credentials, owner law 2026-09-24). A revive mints a fresh run token; this
// is how it retires the OLD one on the spot rather than leaving it to lapse
// on its own TTL. The embedded provider's RevocationStore already carries
// RevokeJTI (cmd/wardynd/adapters.go); this is the narrow seam that reaches
// it without widening identity.Provider for every implementation.
type jtiRevoker interface {
	RevokeJTI(ctx context.Context, jti string, runID uuid.UUID) error
}

// reviveResult is what a revive or restart reports.
type reviveResult struct {
	RunID        uuid.UUID `json:"run_id"`
	DeniedAdded  []string  `json:"denied_added"`
	ProxyRelease string    `json:"proxy_release"`
	AgentStarted bool      `json:"agent_started,omitempty"`
	generation   int       // the policy generation the new proxy enforces, for an egress edit's answer
	stored       bool      // a failed revive stored its edited config before it failed
}

// handleReviveRun is POST /api/v1/runs/{id}/revive: the owner (or a super
// admin, acting with the owner's authority) gives a lost or live run a new
// proxy, and starts a rebooted run's agent again behind it.
func (s *Server) handleReviveRun(w http.ResponseWriter, r *http.Request) {
	id, ok := parseIDParam(w, r, "id", "run")
	if !ok {
		return
	}
	run, ok := s.getRunForAccess(w, r, id, s.ownsRunOrSuperAdmin)
	if !ok {
		return
	}
	res, err := s.reviveFromRequest(r, run, true)
	if err != nil {
		writeErrorReason(w, err.status, err.reason, err.msg)
		return
	}
	writeJSON(w, http.StatusOK, res)
}

// reviveFromRequest refuses a Windows VM run and applies the local-mode rule, then revives run. startAgent
// allows a run lost to a reboot, whose agent must be started again. edits are an egress edit's (run_egress_edit.go).
func (s *Server) reviveFromRequest(r *http.Request, run types.AgentRun, startAgent bool, edits ...liveEgressEdit) (reviveResult, *reviveError) {
	if rf := firstRefusal(windowsVMDoorRefusal(run, "revive"), s.adoptedRunDoorRefusal(r.Context(), run, "revive")); rf != nil {
		return reviveResult{}, reviveRefused(rf.status, rf.body.Reason, rf.body.Error)
	}
	actorType, actor := actorFromRequest(r)
	// Local mode mints for the host operator (runIdentitySubject), not for the
	// run's owner, so only the principal that created the run may revive it.
	if localPrincipalFromContext(r.Context()) != "" && actor != run.CreatedBy {
		// O4: audited like every other revive refusal, never silent.
		s.recordAudit(r.Context(), s.auditEvent(&run.ID, actorType, actor, "run.revive", run.ID.String(),
			"denied", mustJSON(map[string]any{"subject": run.CreatedBy, "reason": reasonReviveLocalModeNotOwner})))
		return reviveResult{}, reviveRefused(http.StatusForbidden, reasonReviveLocalModeNotOwner, "in local mode only the run's owner can revive it")
	}
	return s.reviveRunProxy(r.Context(), run, actorType, actor, startAgent, edits...)
}

// reviveSupported is what reviveRunProxy needs from this deployment, and whether run's agent must be
// started (rebooted), or the refusal that leaves the run as it was.
func (s *Server) reviveSupported(ctx context.Context, run types.AgentRun, startAgent bool) (store.RunReviver, runner.ProxyReviver, runner.SandboxStarter, bool, *reviveError) {
	reviver, ok := s.cfg.Store.(store.RunReviver)
	if !ok || s.cfg.Runner == nil {
		return nil, nil, nil, false, reviveRefused(http.StatusNotImplemented, reasonReviveUnsupportedDeployment, "this deployment cannot revive a run")
	}
	rv, ok := s.cfg.Runner.(runner.ProxyReviver)
	if !ok {
		return nil, nil, nil, false, reviveUnsupported()
	}
	if run.GPU != types.GPUNone && (run.LostReason == types.LostReboot || run.LostReason == types.LostEnded) {
		return nil, nil, nil, false, reviveRefused(http.StatusConflict, reasonReviveGPUAgentStart, "run has a GPU, so its stopped agent is not started again; start a new run")
	}
	if rerr := s.reviveEligible(ctx, run, startAgent); rerr != nil {
		return nil, nil, nil, false, rerr
	}
	rebooted, rerr := s.reviveNeedsAgentStart(ctx, run)
	if rerr != nil {
		return nil, nil, nil, false, rerr
	}
	starter, canStart := s.cfg.Runner.(runner.SandboxStarter)
	if rebooted && !canStart {
		return nil, nil, nil, false, reviveUnsupported()
	}
	if rebooted && run.GPU != types.GPUNone {
		return nil, nil, nil, false, reviveRefused(http.StatusConflict, reasonReviveGPUAgentStart, "run has a GPU, so its stopped agent is not started again; start a new run")
	}
	if rebooted && !startAgent {
		return nil, nil, nil, false, reviveRefused(http.StatusConflict, reasonReviveBulkCannotStartAgent,
			"run's agent is stopped and a bulk restart cannot start it; revive it from the run's page")
	}
	if rerr := s.reviveReadbackSupported(ctx, run, rv); rerr != nil {
		return nil, nil, nil, false, rerr
	}
	return reviver, rv, starter, rebooted, nil
}

// reviveRunProxy replaces run's proxy with its own config under a fresh token
// and the owner's current denies, then, for a run lost to a reboot, starts its
// agent. Every refusal before the claim leaves the run as it was, and so does
// a failure before a live run's old proxy is touched. Otherwise a proxy that
// cannot be replaced, or an agent that cannot be started, puts the run back to
// lost with its proxy and agent stopped, so it never runs without the proxy it
// was promised. edits, from a live egress edit only, narrow the config at the ceiling's re-assertion.
func (s *Server) reviveRunProxy(ctx context.Context, run types.AgentRun, actorType types.ActorType, actor string, startAgent bool, edits ...liveEgressEdit) (reviveResult, *reviveError) {
	// The one function that replaces a run's proxy, so a pod the platform created never reaches it, whatever door
	// called (reviveFromRequest refuses it first, with the local-mode rule's order).
	if rerr := s.adoptedReviveRefusal(ctx, run); rerr != nil {
		return reviveResult{}, rerr
	}
	reviver, rv, starter, rebooted, rerr := s.reviveSupported(ctx, run, startAgent)
	if rerr != nil {
		return reviveResult{}, rerr
	}
	if rerr := s.reviveDrainRefusal(ctx, run, actorType, actor); rerr != nil {
		return reviveResult{}, rerr
	}
	if rerr := s.markReviving(run); rerr != nil {
		return reviveResult{}, rerr
	}
	defer s.reviving.Delete(run.ID)
	// The run's lock (locks.go) is held from here to the settle, so a lease
	// pass that read the run's lost mark before the claim cannot stop the proxy
	// this revive starts. It is released after the settle, and after the
	// compensation of a failed one.
	ctx, unlockRun, rerr := s.lockRevive(ctx, run)
	if rerr != nil {
		return reviveResult{}, rerr
	}
	defer unlockRun()
	// One deadline bounds every call the revive makes while it holds the run's lock before its claim, the proxy
	// image pull and the reads among them, for a hosted run as for a run on a runner, so a substrate or a store that
	// stops answering cannot hold the lock, or a lock connection, past it. After the claim the runner calls stay
	// under it (runnerCtx).
	runnerDeadline := time.Now().Add(reviveRunnerTimeout)
	ctx, endRunnerCalls := context.WithDeadline(ctx, runnerDeadline)
	defer endRunnerCalls()
	if rerr := s.editInProgressRefusal(ctx, run, edits); rerr != nil {
		return reviveResult{}, rerr
	}

	c, rerr := s.reviveCeilingAdmittingFor(ctx, run, actorType, actor, narrowingFallbackOf(edits))
	if rerr != nil {
		return reviveResult{}, rerr
	}
	// The restrictions the revive holds the run to are the run's from here: the seal and the mint read them.
	capturedRestrictions := run.RestrictionIDs
	run.RestrictionIDs = c.restrictionIDs
	// The run's newest policy generation, read once and before its source config: the advance lands only
	// while it is still the newest, so the revive never applies a config derived from an older source.
	expected, rerr := s.reviveExpectedGeneration(ctx, run.ID)
	if rerr != nil {
		return reviveResult{}, rerr
	}
	cfg, source, rerr := s.reviveSourceConfig(ctx, rv, run, actorType, actor, keepsStoredScrub(edits))
	if rerr != nil {
		return reviveResult{}, rerr
	}
	if rerr := s.reviveCarryRecordedRules(ctx, run.ID, &cfg.Policy); rerr != nil {
		return reviveResult{}, rerr
	}
	corpus := inspectionCorpusOf(cfg.Policy) // the organisation's, before a laptop copy drops it
	// The final seal, as dispatch's (run_policy_seal.go), then the ceiling's re-assertion over the
	// layers it read, so a credential the boundary withholds goes as one the profile denies does.
	layers := s.sealRunPolicy(ctx, run, &cfg.Policy, nil)
	sealPerEntryRules(cfg, layers) // the restriction's push and tool rules, in the form the config carries
	// A restriction can add review paths to a run stored without any, so the removal hold is raised here and
	// the runner's settings are checked again for it, before the claim. It is never lowered.
	if rerr := s.reviveHoldOrBudgetRefusal(ctx, run, cfg, actorType, actor); rerr != nil {
		return reviveResult{}, rerr
	}
	reassertDenyAllPushes(cfg, layers) // before revivePATNarrowing reads it
	re, rerr := reassertProxyCeiling(run, cfg, c, layers, edits...)
	if rerr != nil {
		s.auditReviveCeilingRefusal(ctx, run, rerr, actorType, actor)
		return reviveResult{}, rerr
	}
	// adoGate: the organisation's, after the ceiling kept or withdrew the lane and before a laptop copy drops it.
	// pqFloor: the post-quantum floor the revive sealed, copied out so the MCP phase is handed no part of the sealed config.
	adoGate, pqFloor := cfg.ADOGrant, cfg.TLSPostQuantum
	imageMark, rerr := s.reviveImageRefusals(ctx, run, c.requiredImageSigners, actorType, actor)
	if rerr != nil {
		return reviveResult{}, rerr
	}
	if rerr := s.reviveOwnerRecheck(ctx, run, cfg, actorType, actor); rerr != nil {
		return reviveResult{}, rerr
	}
	fence, rerr := s.reviveMCPSandboxRefusal(ctx, run, rebooted, len(edits) > 0, actorType, actor) // the MCP rows, read before success
	if rerr != nil {
		return reviveResult{}, rerr
	}
	if rerr := s.reviveCapAndContainment(ctx, run, rebooted, actorType, actor); rerr != nil {
		return reviveResult{}, rerr
	}
	retiring := cfg.RunToken
	id, rerr := s.reviveMintIdentity(ctx, run)
	if rerr != nil {
		return reviveResult{}, rerr
	}
	cfg.RunToken = id.Token

	// A slow first pull of the proxy image belongs BEFORE
	// the claim below, never after — the claim is what makes a watcher sweep
	// leave this run alone (keepRebootedRun's busy check only helps once the
	// run IS claimed), so the window it opens must cover only a fast
	// docker create+start, not an image pull.
	if err := rv.EnsureProxyImage(ctx); err != nil {
		return reviveResult{}, reviveRefused(http.StatusBadGateway, reasonRevivePullImageFailed, loggedMsg(ctx, "pull the proxy image", err))
	}
	cfgJSON, rerr := s.encodeReseededConfig(ctx, run, cfg, actorType, actor)
	if rerr != nil {
		return reviveResult{}, rerr
	}
	storedJSON, rerr := revivedStoredConfig(ctx, run, cfg, corpus, adoGate, cfgJSON)
	if rerr != nil {
		return reviveResult{}, rerr
	}

	// The claim comes BEFORE the new proxy starts: once the run is no longer
	// lost, the lease sweep stops re-asserting the old proxy's stop, and the
	// fresh token stamp keeps the lapsed-token sweep off it. It lands only on
	// the row as read here, so a run read live still had its old proxy running.
	// It also refreshes the watcher lease, so the watcher sweep does not find
	// a rebooted agent not yet started and lose the run again.
	//
	// The restrictions are saved before it: they only tighten the run, and a write that fails refuses the revive
	// with the run as it was.
	if rerr := s.saveRevivedRestrictions(ctx, run, capturedRestrictions); rerr != nil {
		return reviveResult{}, rerr
	}
	// A lost run's fate as the claim is about to clear it, which a revive that loses its lock before its
	// replace puts back (reviveLostHoldRestore).
	fate, rerr := s.reviveLostFate(ctx, run)
	if rerr != nil {
		return reviveResult{}, rerr
	}
	owedAt, rerr := s.claimReviveOwing(ctx, reviver, run, rebooted, expected, actorType, actor)
	if rerr != nil {
		return reviveResult{}, rerr
	}
	// From the claim on, the revive finishes or compensates whatever becomes of
	// the request: a person closing the tab stops waiting for the answer, not
	// the consistency work. The context keeps the request's values (the audit
	// delegation) and loses its cancellation, bounded as the kill cascade is.
	// This is also what bounds how long the run's lock is held. lockCtx carries the run lock's hold, which the
	// replace below is checked and bound against (whileLockHeld watches the hold itself, so a request that
	// ended first cannot hide a later loss): a lost hold is a lock another replica may take.
	lockCtx := ctx
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), reviveClaimedTimeout)
	defer cancel()
	// The runner calls below stay under the revive's one runner deadline; the compensation does not.
	runnerCtx, endClaimedRunnerCalls := withRunnerDeadline(ctx, run, runnerDeadline)
	defer endClaimedRunnerCalls()
	data := map[string]any{
		"subject":                 run.CreatedBy,
		"unit_id":                 run.UnitID,
		"unit":                    c.profile,
		"from":                    reviveFrom(run),
		"denied_added":            re.added,
		"denies_added":            len(re.added),
		"dropped_injection_hosts": re.droppedInjection,
		"dropped_broker_lanes":    re.droppedLane,
		"proxy_release":           version.Version,
	}
	maps.Copy(data, reviveRowMarks(imageMark, edits))
	s.stampLiveRevive(run)
	// The old proxy's renewed token ids are read before the new proxy starts, in the same statement
	// that makes the fresh token the only one a renewal may present: a renewal by the old proxy after
	// it is refused, so it can mint no token this list misses, and the new one renews at once.
	renewed := s.retireRunTokenLineage(ctx, run.ID, id.JTI)
	gen, start, rerr := s.reviveAdvanceHeld(ctx, lockCtx, run, fate, data, actorType, actor, corpus.restoredOn(cfg.Policy), retiring, renewed, id.JTI, expected, storedJSON, source)
	if rerr != nil {
		return reviveResult{}, rerr
	}
	// Only an admitted revive moves the run's secret facts to its token, and before the new proxy can hand one out.
	heldCall(ctx, heldStoreCallBound, func(ctx context.Context) { s.recordRevivedSecretFacts(ctx, run, cfg, id.JTI) })
	replaceCtx, endReplace := whileLockHeld(runnerCtx, lockCtx)
	proxyHash, err := s.replaceRevivedProxyHashed(replaceCtx, rv, run, cfgJSON, start) // abandons start on an error
	endReplace()
	if err != nil {
		return s.reviveReplaceFailed(ctx, run, data, actorType, actor, gen, source, retiring, id.JTI, renewed, err)
	}
	// The new proxy is up behind the fresh token: the retiring one is no
	// longer needed (O2), and only NOW is it safe to revoke (F4) — every
	// return above this point leaves the old proxy running unrevoked.
	stored, rerr := s.storeAndSettleRevived(ctx, run, data, actorType, actor, gen, start, proxyHash, retiring, renewed, id.JTI, storedJSON)
	if rerr != nil {
		return reviveResult{generation: gen, stored: stored}, rerr // the start an edit waits on for its containment
	}
	if rebooted {
		if rerr := s.reviveStartAgent(ctx, runnerCtx, starter, run, gen, owedAt, data, actorType, actor); rerr != nil {
			return reviveResult{}, rerr
		}
	}
	s.reviveSucceeded(ctx, lockCtx, reviver, run, gen, rebooted, len(edits) > 0, pqFloor, fence, data, actorType, actor)
	return reviveResult{RunID: run.ID, DeniedAdded: nonNilStrings(re.added), ProxyRelease: version.Version, AgentStarted: rebooted, generation: gen}, nil
}

// reviveRowMarks is the run.revive row's image admission marks, with the walls a narrowing edit's fallback revive
// skipped (narrowingAdmissionWalls), so the record shows what that edit was not held to.
func reviveRowMarks(image map[string]any, edits []liveEgressEdit) map[string]any {
	out := map[string]any{}
	maps.Copy(out, image)
	if narrowingFallbackOf(edits) {
		out["admission_walls_skipped"] = narrowingAdmissionWalls
	}
	return out
}

// reviveSucceeded is a successful revive's last steps, in this order: this replica's lease-ended mark and
// lost cut cleared, the proxy release recorded, the run.revive success row, then the run's MCP servers under the floor it sealed.
func (s *Server) reviveSucceeded(ctx, lockCtx context.Context, reviver store.RunReviver, run types.AgentRun, gen int,
	rebooted, edit bool, pq string, fence mcpFence, data map[string]any, actorType types.ActorType, actor string) {
	s.leaseEnded.Delete(run.ID)
	s.lostCuts.Delete(run.ID) // only a revive that succeeded clears this replica's cut
	if err := reviver.SetRunProxyRelease(ctx, run.ID, version.Version); err != nil {
		// The row keeps the old release, so the proxy-window listing may name
		// this run again: a second restart, never a missed one.
		slog.WarnContext(ctx, "wardynd: recording a revived run's proxy release failed",
			slog.String("run_id", run.ID.String()), slog.Any("err", err))
	}
	s.recordAudit(ctx, s.auditEvent(&run.ID, actorType, actor, "run.revive", run.ID.String(), "success", mustJSON(data)))
	// The seed read the tree before the claim: a usage row stored since then held the tree while this run was still
	// kept, and skipped it (keptWithoutProxy), so the tree's hold is asked again for the new proxy.
	s.holdTreeIfSpent(run.ID)
	// The run's MCP servers last, on a bound of their own: nothing of theirs changes the revive's answer.
	mcpCtx, endMCP := reviveMCPContext(ctx, lockCtx)
	s.reviveMCPSandboxes(mcpCtx, run, gen, rebooted, edit, pq, fence) // pq: the floor the revive sealed
	endMCP()
}

// claimRevive is reviveRunProxy's claim (store.RunReviver.MarkRunRevived). A
// revive that starts the run's stopped agent (startsAgent, reviveNeedsAgentStart)
// takes a slot under its pool's cap, WARDYN_MAX_CONCURRENT_RUNS and its runner's
// max_runs, pool lock first, then the cap's lock, then the runner's, and at any of
// them is refused as a create is, the run left kept. A live run whose start is owed
// already holds its slot and takes none.
//
// expected is the policy slot the revive read before its source config: the claim lands only while it is
// still the run's newest (store.RunReviverAtSlot), so a stale revive whose slot a newer one moved (that
// one claimed, advanced, failed and lost the run again) clears nothing it wrote and answers that the run
// changed. A zero slot binds nothing.
func (s *Server) claimRevive(ctx context.Context, reviver store.RunReviver, run types.AgentRun, startsAgent bool, expected store.PolicySlot, actorType types.ActorType, actor string) *reviveError {
	_, rerr := s.claimReviveOwing(ctx, reviver, run, startsAgent, expected, actorType, actor)
	return rerr
}

// claimReviveOwing is claimRevive, and the stamp of the agent-start-owed mark the claim of a revive that
// starts the agent left on the live row (store.RunAgentStartOwed; zero for any other claim or store). The
// stamp is the claim's own: the clear of the mark (reviveStartAgent) matches it, so it never erases the mark
// a newer claim set.
func (s *Server) claimReviveOwing(ctx context.Context, reviver store.RunReviver, run types.AgentRun, startsAgent bool, expected store.PolicySlot, actorType types.ActorType, actor string) (time.Time, *reviveError) {
	if rerr := s.reviveExpiryDue(ctx, run.ID); rerr != nil {
		return time.Time{}, rerr
	}
	var claimed bool
	var owedAt time.Time
	now, err := s.dbNow(ctx) // the claim compares endedKept with lost_at and ends_at, database times
	if err != nil {
		return time.Time{}, reviveRefused(http.StatusServiceUnavailable, reasonReviveClaimFailed, loggedMsg(ctx, "read the database's clock", err))
	}
	kept := s.endedKept(run, now)
	if ow, ok := reviver.(store.RunAgentStartOwed); ok && startsAgent {
		owedAt, claimed, err = ow.MarkRunRevivedOwingStart(ctx, run.ID, run.LostReason, kept, s.cfg.MaxConcurrentRuns, expected)
	} else if at, ok := reviver.(store.RunReviverAtSlot); ok && expected.Generation > 0 {
		claimed, err = at.MarkRunRevivedAtSlot(ctx, run.ID, run.LostReason, kept, s.cfg.MaxConcurrentRuns, startsAgent, expected)
	} else {
		claimed, err = reviver.MarkRunRevived(ctx, run.ID, run.LostReason, kept, s.cfg.MaxConcurrentRuns, startsAgent)
	}
	if errors.Is(err, store.ErrRunCapReached) {
		return time.Time{}, reviveRefused(http.StatusUnprocessableEntity, string(authz.ReasonRunQuota), runCapMsg)
	}
	// A revive takes a pool slot only when nobody waits (Q10-A): a waiting run is first in line.
	var full *store.RunnerPoolFullError
	if errors.As(err, &full) {
		s.recordAudit(ctx, s.auditEvent(&run.ID, actorType, actor, "run.revive", run.ID.String(), "denied",
			mustJSON(map[string]any{"subject": run.CreatedBy, "reason": string(runnerpool.ReasonFull), "pool_id": run.RunnerPoolID})))
		return time.Time{}, reviveRefused(runnerpool.ReasonFull.Status(), string(runnerpool.ReasonFull), runnerpool.FullMsg(full.Pool, full.Max))
	}
	var atMax *store.RunnerAtCapacityError
	if errors.As(err, &atMax) {
		s.recordAudit(ctx, s.auditEvent(&run.ID, actorType, actor, "run.revive", run.ID.String(), "denied",
			mustJSON(map[string]any{"subject": run.CreatedBy, "reason": string(placement.ReasonRunnerAtCapacity), "runner_id": run.RunnerID})))
		return time.Time{}, reviveRefused(placement.ReasonRunnerAtCapacity.Status(), string(placement.ReasonRunnerAtCapacity),
			fmt.Sprintf("%s is at its limit, so this run cannot start there now. Try again when a run there finishes, or raise the runner's limits.", atMax.Runner))
	}
	if err != nil {
		return time.Time{}, s.reviveClaimError(ctx, run, err, actorType, actor)
	}
	if !claimed {
		return time.Time{}, reviveRefused(http.StatusConflict, reasonReviveRunChanged, "the run changed while it was being revived (it ended, was lost or was revived); try again")
	}
	return owedAt, nil
}

// reviveCapAndContainment is the revive's last refusals before its identity mint, in order: the cap precheck,
// a local run's containment, then a lost run's recovered containment.
func (s *Server) reviveCapAndContainment(ctx context.Context, run types.AgentRun, rebooted bool, actorType types.ActorType, actor string) *reviveError {
	if rerr := s.reviveCapPrecheck(ctx, run, rebooted); rerr != nil {
		return rerr
	}
	if rerr := s.reviveLocalContained(ctx, run); rerr != nil {
		return rerr
	}
	return s.reviveRecoverContainment(ctx, run, actorType, actor)
}

// reviveCapPrecheck refuses, before an identity is minted or the proxy image pulled, a revive that
// would start an agent while the deployment is at its cap. Lock-free and advisory: claimRevive's
// count under the cap lock stays the authority on a race. run is never counted, since an
// outage-kept run whose agent stopped can still read as holding a slot itself.
func (s *Server) reviveCapPrecheck(ctx context.Context, run types.AgentRun, startsAgent bool) *reviveError {
	c, ok := s.cfg.Store.(runCounter)
	if !startsAgent || run.LostAt == nil || s.cfg.MaxConcurrentRuns <= 0 || !ok {
		return nil // a live run whose start is owed already holds its slot, as the claim's cap path knows
	}
	n, err := c.CountNonTerminalRuns(ctx, run.ID)
	if err != nil {
		return reviveRefused(http.StatusServiceUnavailable, reasonReviveClaimFailed, loggedMsg(ctx, "count active runs", err))
	}
	if n >= s.cfg.MaxConcurrentRuns {
		return reviveRefused(http.StatusUnprocessableEntity, string(authz.ReasonRunQuota), runCapMsg)
	}
	return nil
}

// reviveRecoverContainment is a revive's answer for a run its runner holds contained after a settled end
// or stop_proxy (an outage loss contained on reconnect): with the owner and policy re-checked above, it
// queues the runner's recover_containment, ends the runner's session on this replica so its next fresh
// session applies it, and refuses this revive; the next revive, once the runner applied it, leases the run.
// A run held any other way (a kill, a quarantine, a hold pending a node record) is not recovered, and the
// revive goes on to the lease refusal it met before.
// reviveLocalContained refuses a run a local operator contained on its runner (wardyn-runnerd contain): the runner
// refuses recover_containment for it, so no recovery is queued. A read error answers nil; the run is still refused
// further on, since RunHeldContainedOnRunner includes the latch and the runner drops its leases.
func (s *Server) reviveLocalContained(ctx context.Context, run types.AgentRun) *reviveError {
	if run.RunnerID == nil {
		return nil
	}
	st, err := s.runnerExecutionStore()
	if err != nil {
		return nil
	}
	if held, err := st.RunLocallyContained(ctx, run.ID); err != nil || !held {
		return nil
	}
	return reviveRefused(http.StatusConflict, reasonReviveLocalContained,
		"A local operator contained this run on its runner. End the run and start a new one.")
}

func (s *Server) reviveRecoverContainment(ctx context.Context, run types.AgentRun, actorType types.ActorType, actor string) *reviveError {
	if run.RunnerID == nil {
		return nil
	}
	st, err := s.runnerExecutionStore()
	if err != nil {
		return nil
	}
	if held, err := st.RunHeldContainedOnRunner(ctx, run.ID); err != nil || !held {
		return nil
	}
	a, queued, err := st.QueueRunnerContainmentRecovery(ctx, *run.RunnerID, run.ID)
	if err != nil {
		if !errors.Is(err, store.ErrRunnerActionRefused) && !errors.Is(err, store.ErrNotFound) {
			slog.WarnContext(ctx, "wardynd: queueing a contained run's recovery failed", slog.String("run_id", run.ID.String()), slog.Any("err", err))
		}
		return nil
	}
	if queued {
		// Its receipt is runner.action.apply or runner.action.refuse.
		s.recordAudit(ctx, s.auditEvent(&run.ID, actorType, actor, placement.ActionRunnerRecoveryRequest, a.ID.String(), "success",
			mustJSON(map[string]any{"subject": run.CreatedBy, "runner_id": a.RunnerID, "operation": a.Recovery.Operation, "marker_id": a.Recovery.ID})))
	}
	// Also for a recovery already queued: the session an earlier revive ended may have been on another
	// replica, or its end may have failed. A runner on another replica, or offline, reads it on its next session.
	if err := s.runnerHub(st).Goaway(ctx, *run.RunnerID); err != nil {
		slog.WarnContext(ctx, "wardynd: a contained run's recovery waits for its runner's next session", slog.String("run_id", run.ID.String()), slog.Any("err", err))
	}
	s.announceRunnerGoaway(*run.RunnerID)
	return reviveRefused(http.StatusConflict, reasonReviveContainmentRecovering,
		"the run's runner holds it contained since it was offline; a recovery is queued and the runner applies it when it next connects; revive the run again once it has")
}

// reviveSourceConfig is the config a revive starts from: the run's stored
// one (run_proxy_config.go), never the proxy container's (#1176), once the
// run's substrate says it can replace a proxy at all. source is that stored
// config exactly as read, before any change, which a revive that leaves the
// old proxy untouched stores back (abandonRunPolicyGeneration).
func (s *Server) reviveSourceConfig(ctx context.Context, rv runner.ProxyReviver, run types.AgentRun, actorType types.ActorType, actor string,
	keepScrub bool,
) (*proxy.Config, []byte, *reviveError) {
	// A macOS VM's proxy is never replaced. The control plane refuses it itself, before the token mint, as a
	// substrate that cannot replace a proxy, rather than trusting the runner to still recognise the VM.
	if run.MachineKind.IsMacOSVM() {
		return nil, nil, reviveUnsupported()
	}
	if err := rv.CanReplaceProxy(ctx, run.SandboxRef); err != nil {
		if errors.Is(err, runner.ErrReviveUnsupported) {
			return nil, nil, reviveUnsupported()
		}
		if errors.Is(err, runner.ErrAgentNotStarted) {
			return nil, nil, reviveRefused(http.StatusBadGateway, reasonReviveSubstrateUnreadable, loggedMsg(ctx,
				"the run's agent cannot be started now: a host folder mounted in it has moved since the run was created, or its recorded details could not be read. If the folder moved, put it back, then revive the run again; otherwise see the server log for the cause", err))
		}
		return nil, nil, reviveRefused(http.StatusBadGateway, reasonReviveSubstrateUnreadable, loggedMsg(ctx, "resolve the run's substrate", err))
	}
	old, err := s.loadRunProxyConfig(ctx, run.ID)
	switch {
	case errors.Is(err, store.ErrNotFound), errors.Is(err, errRunProxyConfigNotKept):
		return nil, nil, reviveRefused(http.StatusConflict, reasonReviveConfigNotStored,
			"the run's proxy config is not stored (it started before this release, or this deployment keeps none); start a new run")
	case err != nil:
		return nil, nil, reviveRefused(http.StatusServiceUnavailable, reasonReviveConfigUnreadable, loggedMsg(ctx, "read the run's proxy config", err))
	}
	cfg, err := s.loadRenderedProxyConfig(old, run)
	if err != nil {
		return nil, nil, reviveRefused(http.StatusConflict, reasonReviveConfigDoesNotLoad, "the run's proxy config does not load: "+err.Error())
	}
	grants, err := s.cfg.Store.ListGrantsByRun(ctx, run.ID)
	if err != nil {
		return nil, nil, reviveRefused(http.StatusServiceUnavailable, reasonReviveOwnerAuthorityUnreadable,
			loggedMsg(ctx, "read the run's git_pat grants", err))
	}
	if rerr := s.revivePATNarrowing(ctx, run, cfg, grants, actorType, actor); rerr != nil {
		return nil, nil, rerr
	}
	// A config rendered under 0.8.5 has no brokered_pat_grant_ids, so the set is
	// recomputed rather than trusted, whatever the stored value says.
	cfg.BrokeredPATGrantIDs = brokeredPATGrantIDs(grants, !s.cfg.DisableGitPATBroker)
	// Likewise the narrowing: a run dispatched under 0.8.5 stored its allowlist without repos, access,
	// forge or api, and its grant row may carry them (0.8.5 ignored them). The revived proxy gets what
	// dispatch would give it. A grant whose row is gone has no scope to apply and revives as stored.
	if err := rescopeRevivedPATGrants(cfg.PATGrants, grants); err != nil {
		return nil, nil, reviveRefused(http.StatusConflict, reasonReviveConfigDoesNotLoad,
			"a git_pat grant's scope could not be read, so what it is narrowed to is unknown: "+err.Error())
	}
	if rerr := s.reviveMCPBindings(ctx, run, cfg); rerr != nil {
		return nil, nil, rerr
	}
	if !keepScrub { // an egress edit's fallback revive keeps the stored setting (liveEgressEdit.keepStoredScrub)
		s.raiseRevivedScrub(run, cfg, grants) // before the runner check below, which refuses a raised scrub on an old runner
	}
	return cfg, old, s.reviveEgressPosture(ctx, run, s.reviveADOSignIn(run, cfg)) // raises the post-quantum floor first
}

// rescopeRevivedPATGrants is scopePATGrants over the allowlist entries whose grant row still exists.
func rescopeRevivedPATGrants(allow map[string]proxy.PATGrant, rows []types.CredentialGrant) error {
	withRow := map[string]proxy.PATGrant{}
	for host, g := range allow {
		if slices.ContainsFunc(rows, func(r types.CredentialGrant) bool { return r.ID == g.GrantID && r.Spec.Kind == types.GrantGitPAT }) {
			withRow[host] = g
		}
	}
	if err := scopePATGrants(withRow, rows); err != nil {
		return err
	}
	maps.Copy(allow, withRow)
	return nil
}

// revivePATNarrowing asks dispatch's narrowing refusals (patNarrowingRefusal)
// again under the deployment as it is now. A narrowed git_pat grant revived
// after the PAT broker was turned off would keep its narrowed lane but lose the
// raw-mint refusal, so the PAT would reach the sandbox unnarrowed; the revive is
// refused and audited instead. A run with no git_pat grant reads nothing more.
func (s *Server) revivePATNarrowing(ctx context.Context, run types.AgentRun, cfg *proxy.Config,
	grants []types.CredentialGrant, actorType types.ActorType, actor string,
) *reviveError {
	denyAll := refusesEveryPush(cfg.Policy, cfg.PushRuleBase, cfg.PushRuleSets)
	if reason, detail := pushDenyAllRefusal(denyAll, patGrantSpecs(grants), !s.cfg.DisableGitPATBroker, len(cfg.GitGrants) > 0); reason != "" {
		return s.refuseRevive(ctx, run, actorType, actor, reason, detail)
	}
	if len(patGrantIDsOf(grants)) == 0 {
		return nil
	}
	site, err := s.cfg.Store.GetSiteConfig(ctx)
	if err != nil {
		return reviveRefused(http.StatusServiceUnavailable, reasonReviveOwnerAuthorityUnreadable,
			loggedMsg(ctx, "re-check the run's git_pat narrowing: read site config", err))
	}
	// The lane's hosts are the ones dispatch stored on the grant, which the
	// revived proxy carries: no repository is re-resolved, so revive cannot
	// disagree with dispatch about the lane.
	// The operator bit is not kept on the run: the owner's own revive asks their role now, as dispatch does
	// (runUngoverned); anyone else's reads OperatorOwned (the admin token, local mode) alone.
	operator := run.OperatorOwned || (actor != "" && actor == run.CreatedBy && s.runUngoverned(ctx))
	env := s.patNarrowingEnvOf(!s.cfg.DisableGitPATBroker, operator, cfg.GitGrants, site, adoEntraRun{}, false)
	if cfg.ADOGrant != nil {
		env.adoHosts = slices.Clone(cfg.ADOGrant.Hosts)
	}
	reason, detail := brokerOffPATRefusal(brokeredLaneSpecs(grants), env)
	if reason == "" {
		reason, detail = patNarrowingRefusal(patGrantSpecs(grants), env)
	}
	if reason == "" {
		return nil
	}
	return s.refuseRevive(ctx, run, actorType, actor, reason, detail)
}

// refuseRevive is revivePATNarrowing's refusal: audited on run.revive, answered 409.
func (s *Server) refuseRevive(ctx context.Context, run types.AgentRun, actorType types.ActorType, actor, reason, detail string) *reviveError {
	detail = "the run cannot be revived as it was dispatched: " + detail
	s.recordAudit(ctx, s.auditEvent(&run.ID, actorType, actor, "run.revive", run.ID.String(), "failure",
		mustJSON(map[string]any{"subject": run.CreatedBy, "reason": reason, "error": detail})))
	return reviveRefused(http.StatusConflict, reason, detail)
}

// stripRevivedModelInjections is dispatch's strip (dropLegacyModelInjections) over a stored proxy config (#548). A
// revive or admin restart replays the config the run was dispatched with, so a run dispatched before 0.8.2 can still
// carry a model credential no provider authored: a policy's api_key grant reading the operator's key, or a managed or
// subscription sentinel. Every injection the strip would drop goes, audited as run.injection.drop, unless its grant's
// snapshot names the UID of a provider the run was launched with for any harness of its set (runHarnessPairs), or an AWS
// CLI row the run carries (its portal grant names the AWS SSO sentinel without being a model credential). A run left with
// no model credential revives without one, never with a fallback to the operator's. A site config or grant list that
// cannot be read refuses the revive.
func (s *Server) stripRevivedModelInjections(ctx context.Context, run types.AgentRun, cfg *proxy.Config) *reviveError {
	if len(cfg.Injection) == 0 {
		return nil
	}
	unreadable := func(what string, err error) *reviveError {
		return reviveRefused(http.StatusServiceUnavailable, reasonReviveOwnerAuthorityUnreadable,
			loggedMsg(ctx, "re-check the run's model credentials: read "+what, err))
	}
	siteCfg, err := s.cfg.Store.GetSiteConfig(ctx)
	if err != nil {
		return unreadable("site config", err)
	}
	grants, err := s.cfg.Store.ListGrantsByRun(ctx, run.ID)
	if err != nil {
		return unreadable("the run's grants", err)
	}
	pairs, err := s.runHarnessPairs(ctx, run)
	if err != nil {
		return reviveRefused(http.StatusServiceUnavailable, reasonReviveOwnerAuthorityUnreadable, loggedMsg(ctx, "re-check the run's model credentials", err))
	}
	var uids []string
	for _, h := range pairs {
		if p, ok := modelProviderByID(siteCfg.ModelProviders, h.ModelProviderID); ok && h.ModelProviderID != "" && p.UID != "" {
			uids = append(uids, p.UID)
		}
	}
	cliRows, err := s.runAWSCLIRows(ctx, run.ID)
	if err != nil {
		return unreadable("the run's components", err)
	}
	authored, cliGrants := map[uuid.UUID]bool{}, map[uuid.UUID]bool{}
	for _, g := range grants {
		var sc struct {
			Snapshot struct {
				ProviderUID string `json:"provider_uid"`
				ComponentID string `json:"component_id"`
				Mechanism   string `json:"mechanism"`
			} `json:"snapshot"`
		}
		if json.Unmarshal(g.Spec.Scope, &sc) != nil {
			continue
		}
		switch {
		case sc.Snapshot.Mechanism == cliAWSMechanism && cliRows[sc.Snapshot.ComponentID]:
			cliGrants[g.ID] = true
		case sc.Snapshot.ProviderUID != "" && slices.Contains(uids, sc.Snapshot.ProviderUID):
			authored[g.ID] = true
		}
	}
	model := s.modelCredentialInjection(nil, s.modelServingHosts(siteCfg))
	cfg.Injection = slices.DeleteFunc(cfg.Injection, func(in proxy.InjectionConfig) bool {
		// An AWS CLI row's portal grant is that lane's own, not a model
		// credential: the sentinel on a grant whose snapshot names an AWS CLI row
		// the run carries. Every resolve re-checks the row, the run and the owner
		// (cliSSOScopeAt).
		cli := cliGrants[in.GrantID] && in.SecretName == types.AWSSSOAccessTokenSecret
		if authored[in.GrantID] || cli || !model(in.InjectionRule) {
			return false
		}
		s.auditDroppedInjection(ctx, run, runner.InjectionGrant{GrantID: in.GrantID, Rule: in.InjectionRule}, "model_credential_not_provider_authored")
		return true
	})
	return nil
}

// errReviveLifetimeEnded is the cause a revive records when the run's cap or end passed after its claim.
var errReviveLifetimeEnded = errors.New("api: the run reached its lifetime cap or its end during the revive")

// reviveLifetimeEnded reports whether run reached its lifetime cap or its end by now, the database's clock.
func reviveLifetimeEnded(run types.AgentRun, now time.Time) bool {
	return pastLifetimeCap(run, now) || (run.EndsAt != nil && !now.Before(*run.EndsAt))
}

// reviveDeadlineHolds is a revive's check of the run's deadline before its agent starts: it reads the run's row as
// it stands now, then the database's clock, so an end the owner or a re-clamp shortened after the revive read the
// run, or a cap or end that passed during the proxy's replacement or a lease slot's wait, keeps the agent stopped.
// A row or a clock it cannot read keeps it stopped too. The row is read before the clock, so the clock is never
// earlier than the row. It returns that row: what starts the agent, and the lease a runner gets, use it.
func (s *Server) reviveDeadlineHolds(ctx context.Context, runID uuid.UUID) (types.AgentRun, error) {
	cur, err := s.cfg.Store.GetRun(ctx, runID)
	if err != nil {
		return types.AgentRun{}, fmt.Errorf("api: read the run before starting its agent: %w", err)
	}
	now, err := s.dbNow(ctx)
	if err != nil {
		return types.AgentRun{}, fmt.Errorf("api: read the database's clock before starting the agent: %w", err)
	}
	if reviveLifetimeEnded(cur, now) {
		return types.AgentRun{}, errReviveLifetimeEnded
	}
	return cur, nil
}

// reviveEligible: a RUNNING run with a sandbox, inside its lease, that is live,
// lost to an outage, or (startAgent) lost to a reboot, or an interactive run
// its own end stopped, extended since and still inside its files grace (#1061).
// The bulk restart never starts a stopped agent. The claim re-checks the grace
// and the end (store.EndedKept); this is the answer a person can act on.
func (s *Server) reviveEligible(ctx context.Context, run types.AgentRun, startAgent bool) *reviveError {
	now, err := s.dbNow(ctx)
	if err != nil {
		return reviveRefused(http.StatusServiceUnavailable, reasonReviveClaimFailed, loggedMsg(ctx, "read the database's clock", err))
	}
	ended := run.LostReason == types.LostEnded
	switch {
	case run.State != types.RunRunning || run.SandboxRef == "":
		return reviveRefused(http.StatusConflict, reasonReviveNotRunning, "run is not running (state="+string(run.State)+")")
	case ended && !s.endedFilesKept(run, now):
		return reviveRefused(http.StatusConflict, reasonReviveEndedFilesGone, "run has ended and its files are no longer kept; start a new run")
	case pastLifetimeCap(run, now):
		// Before the end: an extension, which the end's answer asks for, is refused at the cap.
		return reviveRefused(http.StatusConflict, reasonReviveMaxAge, "this run has reached its maximum age, so it can't be revived; start a new run")
	case run.EndsAt != nil && !now.Before(*run.EndsAt):
		return reviveRefused(http.StatusConflict, reasonRevivePastEnd, "run has passed its end; extend it first")
	case ended && !run.Interactive:
		// A task run's agent is the task, started once by dispatch: starting
		// its container again brings back the files and no agent.
		return reviveRefused(http.StatusConflict, reasonReviveEndedTaskRun, "run has ended and a task run's agent cannot be started again; start a new run")
	case run.LostAt == nil && run.PausedReason.Kind() == types.PauseStop && !fromPauseResume(ctx):
		return revivePausedRefusal()
	case run.LostAt == nil, run.LostReason == types.LostOutage:
	case (run.LostReason == types.LostReboot || ended) && startAgent:
	case run.LostReason == types.LostReboot:
		return reviveRefused(http.StatusConflict, reasonReviveRebootAgentStopped, "run was lost to a reboot and its agent is stopped; revive it from the run's page")
	case ended:
		return reviveRefused(http.StatusConflict, reasonReviveEndedAgentStopped, "run has ended and its agent is stopped; revive it from the run's page")
	default:
		return reviveRefused(http.StatusConflict, reasonReviveUnknownLostReason, "run was lost ("+string(run.LostReason)+") and cannot be revived")
	}
	if refused := s.reviveUnderEndedAncestor(ctx, run); refused != nil {
		return refused
	}
	return s.reviveStrictSpent(ctx, run)
}

// markReviving takes run's reviving mark. It refuses a second revive of the
// run in flight, and a revive of a live run whose proxy this process started
// replacing less than reviveLiveEvery ago (#1005). Only an attempt that
// reaches the proxy is stamped (stampLiveRevive), so a refusal before it
// changes nothing; the mark keeps the check and the stamp from interleaving
// with another revive of the same run.
func (s *Server) markReviving(run types.AgentRun) *reviveError {
	if _, busy := s.reviving.LoadOrStore(run.ID, struct{}{}); busy {
		return reviveRefused(http.StatusConflict, reasonReviveAlreadyInProgress, "a revive of this run is already in progress")
	}
	if last, ok := s.liveRevived.Load(run.ID); ok && run.LostAt == nil && s.cfg.Now().Before(last.(time.Time).Add(reviveLiveEvery)) {
		s.reviving.Delete(run.ID)
		return reviveRefused(http.StatusTooManyRequests, reasonReviveLiveTooSoon,
			"this run's proxy was replaced less than a minute ago; try again in a minute")
	}
	return nil
}

// stampLiveRevive records that a live run's proxy is being replaced now; the
// entry drops itself once it has lapsed.
func (s *Server) stampLiveRevive(run types.AgentRun) {
	if run.LostAt != nil {
		return
	}
	now := s.cfg.Now()
	s.liveRevived.Store(run.ID, now)
	time.AfterFunc(reviveLiveEvery, func() { s.liveRevived.CompareAndDelete(run.ID, now) })
}

// reviveNeedsAgentStart reports whether a revive must start run's agent again, behind its new proxy, before it can be
// called live: always true for a reboot or an end (both stop the agent), and true for an outage run only when the agent
// itself is not running.
// stopLostSandbox (run_lost.go) stops an outage run's agent too, once its end passes while it is still lost, but leaves
// lost_reason=outage: relabeling it there would add a second writer racing the sweeps that already set it. Trusting the
// agent's OWN status instead of the label is safer: a probe is read-only and cannot drift, where a relabel CAS could land
// wrong and stay wrong.
// A probe error refuses (503) rather than answering false: treating "could not observe" as "confirmed running" would let a
// proxy-only revive of an outage run whose agent is stopped report success while the agent stays dead behind a proxy that
// claims it is live.
func (s *Server) reviveNeedsAgentStart(ctx context.Context, run types.AgentRun) (bool, *reviveError) {
	if run.LostReason == types.LostReboot || run.LostReason == types.LostEnded {
		return true, nil
	}
	if run.LostAt == nil {
		// A claim that starts the agent leaves its stop mark on the live row until the start lands
		// (store.RunAgentStartOwed): a revive that reads the run live after one whose start never ran
		// starts the agent itself, or a bulk restart or edit refuses (reasonReviveBulkCannotStartAgent).
		// Only this mark and a person's stopped pause (MarkRunPausedBy) set agent_stopped_at on a live row.
		if s.cfg.Store == nil {
			return false, nil
		}
		owed, err := s.cfg.Store.RunAgentStopped(ctx, run.ID)
		if errors.Is(err, errStoreUnsupported) {
			return false, nil
		}
		if err != nil {
			return false, reviveRefused(http.StatusServiceUnavailable, reasonReviveAgentStatusUnreadable, loggedMsg(ctx, "read whether the run's agent start is still owed", err))
		}
		return owed, nil
	}
	if run.LostReason != types.LostOutage {
		return false, nil
	}
	st, err := s.cfg.Runner.Status(ctx, run.SandboxRef)
	if err != nil {
		return false, reviveRefused(http.StatusServiceUnavailable, reasonReviveAgentStatusUnreadable, loggedMsg(ctx, "check the run's agent status", err))
	}
	return st.State != types.RunRunning, nil
}

func reviveFrom(run types.AgentRun) string {
	if run.LostAt == nil {
		return "live"
	}
	return string(run.LostReason)
}

// adminRestartRequest is POST /api/v1/admin/runs/restart's body.
type adminRestartRequest struct {
	RunIDs []uuid.UUID `json:"run_ids"`
}

// adminRestartResult is one run's outcome in a bulk restart.
type adminRestartResult struct {
	RunID       uuid.UUID `json:"run_id"`
	OK          bool      `json:"ok"`
	Error       string    `json:"error,omitempty"`
	Reason      string    `json:"reason,omitempty"` // the single-run revive's errorBody.Reason for the same refusal
	LostAgain   bool      `json:"lost_again,omitempty"`
	DeniedAdded []string  `json:"denied_added,omitempty"`
}

// handleAdminRestartRuns is POST /api/v1/admin/runs/restart, the bulk
// "Restart with current limits": each named run gets a new proxy on the
// current release under its OWNER's current denies, one at a time, each
// audited as run.revive.
func (s *Server) handleAdminRestartRuns(w http.ResponseWriter, r *http.Request) {
	var req adminRestartRequest
	if !decodeStrict(w, r, &req) {
		return
	}
	if len(req.RunIDs) == 0 || len(req.RunIDs) > reviveBulkMax {
		writeErrorReason(w, http.StatusBadRequest, reasonReviveAdminRestartCountInvalid, "run_ids must name 1 to "+strconv.Itoa(reviveBulkMax)+" runs")
		return
	}
	results := make([]adminRestartResult, 0, len(req.RunIDs))
	for _, id := range req.RunIDs {
		res := adminRestartResult{RunID: id}
		if r.Context().Err() != nil {
			// A cancelled request settles the run in flight (reviveRunProxy) and
			// refuses the rest before their claim.
			res.Error = "the request was cancelled before this run was restarted"
			results = append(results, res)
			continue
		}
		run, err := s.cfg.Store.GetRun(r.Context(), id)
		switch {
		case errors.Is(err, store.ErrNotFound):
			res.Error = "run not found"
		case err != nil:
			res.Error = "read run: " + err.Error()
		default:
			out, rerr := s.reviveFromRequest(r, run, false)
			if rerr != nil {
				res.Error, res.Reason, res.LostAgain = rerr.msg, rerr.reason, rerr.fate == relostLost
			} else {
				res.OK, res.DeniedAdded = true, out.DeniedAdded
			}
		}
		results = append(results, res)
	}
	writeJSON(w, http.StatusOK, map[string]any{"results": results})
}

// handleAdminProxyWindow is GET /api/v1/admin/runs/proxy-window: every live
// run whose proxy was started by a release outside the supported window
// (wardynd N and N-1, the window the internal-API contract test pins), or by
// a release it cannot place. These are the runs to restart.
func (s *Server) handleAdminProxyWindow(w http.ResponseWriter, r *http.Request) {
	reviver, ok := s.cfg.Store.(store.RunReviver)
	if !ok {
		writeErrorReason(w, http.StatusNotImplemented, reasonReviveProxyWindowStoreUnavailable, "this store cannot list proxy releases")
		return
	}
	runs, err := reviver.ListRunProxyReleases(r.Context())
	if err != nil {
		writeServerError(w, r, "list run proxy releases", err)
		return
	}
	outside := make([]store.RunProxyRelease, 0)
	for _, run := range runs {
		if !inProxyWindow(version.Version, run.Release) {
			outside = append(outside, run)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"release": version.Version,
		"window":  proxyWindow(version.Version),
		"outside": outside,
	})
}

// reviveMintIdentity mints the revived run's new identity. A service run's sponsor is read from the identity's
// row; a run of a retired or suspended identity, or one that started under an earlier sponsor, is refused
// (liveRunSponsor).
func (s *Server) reviveMintIdentity(ctx context.Context, run types.AgentRun) (identity.RunIdentity, *reviveError) {
	sponsor, err := s.liveRunSponsor(ctx, run)
	if _, msg, refused := serviceRunRefusal(err); refused {
		return identity.RunIdentity{}, reviveRefused(http.StatusConflict, reasonServiceIdentityInactive, msg)
	}
	if err != nil {
		return identity.RunIdentity{}, reviveRefused(http.StatusInternalServerError, reasonReviveMintIdentityFailed, loggedMsg(ctx, "read run sponsor", err))
	}
	id, err := s.mintRunIdentity(ctx, run.ID, runWorkloadOf(run.SPIFFEID, run.ID), runIdentitySubject(ctx, run.CreatedBy), sponsor, run.OperatorOwned)
	if err != nil {
		return identity.RunIdentity{}, reviveRefused(http.StatusInternalServerError, reasonReviveMintIdentityFailed, loggedMsg(ctx, "mint run identity", err))
	}
	return id, nil
}
