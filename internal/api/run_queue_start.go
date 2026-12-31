// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/runnerpool"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The start of a promoted run (pool-queue.md section 7). The run left the queue holding nothing; the
// start acts as its owner, with the authority the owner held at launch (queueAuthority), and re-checks
// everything that can have changed while it waited before it mints an identity or builds anything.
// It replays the create fold on the stored request, marked promoted so the capacity steps (already
// applied by the promotion) stand down, and then does what create does after its mint.

// queueStartPrepTimeout bounds the start's work before dispatch: the replay, the renewal, the mint and
// the grant writes. The image build and the dispatch that follow run on their own long deadlines.
const queueStartPrepTimeout = 2 * time.Minute

// queueTokenStartFailed marks a start that could not finish for a reason of ours, not the owner's: a
// store or provider that would not answer. The run is failed with a sentence and no queue reason.
const (
	queueStartFailedHint    = "This run left the queue, but could not be started. Start it again."
	queueStartRefusedToken  = "queue_start_refused"
	queueStartFailedLogName = "wardynd: queue start"
	// queueStartClockUnreadable is the run.queue.start failure row's reason when the cap check could not read
	// the database's clock and the requeue that answer asks for could not be written either.
	queueStartClockUnreadable = "database_clock_unreadable"
)

// promotedStartCtxKey marks a request context as the queue's start replaying a promoted run. Its value
// is the run and the runner the promotion bound it to, nil when it bound none.
type promotedStartCtxKey struct{}

type promotedStart struct {
	run    uuid.UUID
	runner *uuid.UUID
	remote string
	// noLocal is the launch's NoLocal: the start keeps the run off the person's own runners too.
	noLocal bool
}

func withPromotedStart(ctx context.Context, run uuid.UUID, runner *uuid.UUID, remote string, noLocal bool) context.Context {
	return context.WithValue(ctx, promotedStartCtxKey{}, promotedStart{run: run, runner: runner, remote: remote, noLocal: noLocal})
}

// promotedNoLocal reports whether ctx is the start of a promoted run that cannot run on the person's own
// runners (queuedLaunch.NoLocal).
func promotedNoLocal(ctx context.Context) bool {
	v, _ := ctx.Value(promotedStartCtxKey{}).(promotedStart)
	return v.noLocal
}

// promotedTarget is the target id of the runner, either kind, a promoted run's start finds the run bound
// to; "" outside a promoted start or when the promotion bound none.
func promotedTarget(ctx context.Context) string {
	v, _ := ctx.Value(promotedStartCtxKey{}).(promotedStart)
	if v.runner != nil {
		return v.runner.String()
	}
	return v.remote
}

// promotedRun is the run a promoted start replays, uuid.Nil outside one: what it holds on its runner is
// its own, never counted against it.
func promotedRun(ctx context.Context) uuid.UUID {
	v, _ := ctx.Value(promotedStartCtxKey{}).(promotedStart)
	return v.run
}

// startingPromoted reports whether ctx is a promoted run's start, whose capacity was admitted by the
// promotion; the fold reads it as runFold.promoted.
func startingPromoted(ctx context.Context) bool {
	_, ok := ctx.Value(promotedStartCtxKey{}).(promotedStart)
	return ok
}

// promotedRunner is the runner a promoted run's start finds the run already holding a place on: the one
// its promotion bound it to. nil outside a promoted start, or when the promotion bound no runner.
func promotedRunner(ctx context.Context) *uuid.UUID {
	v, _ := ctx.Value(promotedStartCtxKey{}).(promotedStart)
	return v.runner
}

// queueEnd is how a start that cannot go on ends the run: the queue reason (the status_detail token,
// "" for none), the sentence under the FAILED badge, and what the run.queue.start failure row adds.
// wait, when set, puts the run back in its queue with that reason instead of ending it.
type queueEnd struct {
	token string
	hint  string
	extra map[string]any
	wait  runnerpool.WaitReason
	// wallPreset is what the run's wall preset had become, when its change ended the run; it is kept on
	// the run (types.WallPresetOnRun.Changed).
	wallPreset *types.WallPresetChange
	// quiet requeues (wait) without kicking the queue: the run is promoted again on the queue's own sweep
	// tick, so a cause that persists (an unreadable database clock) is retried at that pace, not in a loop.
	quiet bool
}

// queuedStart is one promoted run's start: the run and its queue row, the owner's identity, and the
// two contexts it works on. ctx is the owner's and a kill cancels it; base survives a kill, so the
// ending write and the audit rows still land.
type queuedStart struct {
	run    types.AgentRun
	entry  store.RunQueueEntry
	auth   queueAuthority
	launch queuedLaunch
	base   context.Context
	ctx    context.Context
	r      *http.Request
	cw     *queueRefusalCapture
	// daemon and prep are base and ctx before the owner's identity is put on them, so the start can put
	// a narrower one on in its place (queueCurrentRole).
	daemon, prep context.Context
	// f is the replayed fold, set once it has run.
	f runFold
	// classRaised: the organisation raised its default barrier while the run waited and the start took it.
	classRaised bool
}

// startQueuedRun starts one promoted run, in the process that promoted it, detached. It holds the
// run's watcher lease until dispatch takes its own, and registers the run with creates.track so a
// kill reaches it.
func (s *Server) startQueuedRun(base context.Context, p store.PromotedRun) {
	run := p.Run
	defer func() {
		if rec := recover(); rec != nil {
			slog.ErrorContext(base, "wardynd: queue start panicked", slog.String("run_id", run.ID.String()), slog.Any("panic", rec))
			s.failAndRevoke(base, run.ID, types.RunPending, createRunInternalError)
		}
	}()
	stopLease := s.holdRunWatcherLease(base, run.ID)
	defer stopLease()
	tracked, untrack := s.creates.track(base, run.ID)
	defer untrack()

	prep, cancel := context.WithTimeout(tracked, queueStartPrepTimeout)
	defer cancel()
	st, err := newQueuedStart(base, prep, p)
	if err != nil {
		s.endPromoted(st, &queueEnd{hint: queueStartFailedHint})
		return
	}
	if end := s.runQueuedStart(st); end != nil {
		s.endPromoted(st, end)
	}
}

// newQueuedStart reads the promoted run's queue row and builds the owner's context and the synthetic
// request the replayed gates read: the owner's identity with the ceiling and capability memos a request
// carries, so every read of the fold sees one answer. base survives a kill; prep is the context the
// replay and the mint work on. On an unreadable row or authority it still returns the start, so the caller can end
// the run.
func newQueuedStart(base, prep context.Context, p store.PromotedRun) (*queuedStart, error) {
	st := &queuedStart{run: p.Run, entry: p.Entry, base: base, daemon: base, prep: prep, cw: newQueueRefusalCapture()}
	if err := json.Unmarshal(p.Entry.Launch, &st.launch); err != nil {
		return st, err
	}
	var auth queueAuthority
	// An unreadable authority is the zero one, which the owner checks read as the admin token: end the run.
	if err := json.Unmarshal(p.Entry.Authority, &auth); err != nil {
		return st, err
	}
	return st, st.bind(auth)
}

// bind makes a the identity the start acts as: on its contexts and on the request the gates read.
func (st *queuedStart) bind(a queueAuthority) error {
	st.auth = a
	st.base = a.context(st.daemon)
	st.ctx = withPortalDriveModes(withPromotedStart(withFrozenPoolUnit(bindAuthority(st.prep, a, st.launch.contextChoice()), st.launch.UnitID), st.run.ID, st.run.RunnerID, st.run.RunnerPoolExecutor, st.launch.NoLocal), st.launch.DriveModes)
	r, err := http.NewRequestWithContext(st.ctx, http.MethodPost, "/api/v1/runs", nil)
	if err != nil {
		return err
	}
	st.r = r
	return nil
}

// bindAuthority puts a on ctx with the memos a request carries, so a launch made without the owner's
// session resolves the ceiling, the capability rows and the pool catalogue for a as a request of theirs
// would. ctx must carry no other caller's identity. The queue start binds its stored authority with it,
// and a workload launch acting as a service identity binds that identity's (serviceLaunchRequest).
func bindAuthority(ctx context.Context, a queueAuthority, choice contextChoice) context.Context {
	return withCeilingMemo(withCapBatch(withContextChoice(a.context(ctx), choice)))
}

// runQueuedStart is the table of section 7: the owner's standing, the profile, the doors, the policy,
// the pool and the fold, then the mint and the launch. It returns the end for the first refusal, nil
// when the run was handed to dispatch or was already taken by a kill.
func (s *Server) runQueuedStart(st *queuedStart) *queueEnd {
	// A run booked for later starts only while scheduled runs are on: switching them off binds the runs
	// already booked, not only new requests.
	if st.entry.StartAt != nil && !envEnabled(envScheduledRuns) {
		return &queueEnd{token: string(types.RunEndScheduledRunsOff), hint: types.RunEndScheduledRunsOff.Sentence()}
	}
	if end := s.queueOwnerStanding(st); end != nil {
		return end
	}
	if end := queuePortalRunScope(st.run, st.auth); end != nil {
		return end
	}
	if end := s.queueCurrentRole(st); end != nil {
		return end
	}
	req, err := st.request()
	if err != nil {
		return &queueEnd{hint: queueStartFailedHint}
	}
	ceiling, end := s.queueGovernance(st, req)
	if end != nil {
		return end
	}
	if end := s.queueScheduleDoor(st, ceiling); end != nil {
		return end
	}
	if end := s.queuePolicyUnchanged(st, req, nil); end != nil {
		return end
	}
	s.queueRaceAt(queueRaceStartAfterPrecheck)
	if end := s.queuedRecordingUnreadEnd(st.ctx, st.run); end != nil {
		return end
	}
	reqCC, refusal := runRequestEnums(req)
	if refusal.write(s, st.cw, st.r) {
		return st.refusalEnd()
	}
	var f runFold
	var ok bool
	if st.launch.ConfinementDefault != "" {
		// The launch named no class: it keeps the one the create resolved, not a fresh pick of the
		// organisation's default, unless the organisation has since raised its default to a class the
		// pool offers. The fold still holds the class to the floor and to what the pool offers.
		reqCC = st.run.ConfinementClass
		var end *queueEnd
		if f, req, ok, end = s.foldRaisedDefault(st, req, ceiling); end != nil {
			return end
		}
	}
	if !ok {
		if f, ok = s.foldRunRequest(st.cw, st.r, foldCreate, &req, ceiling, reqCC); !ok {
			return s.signInEnd(st, st.refusalEnd())
		}
	}
	st.f = f
	// The fold read the wall preset again: it starts with the copy it froze only if that is the one the
	// run was reviewed under, checked before anything is minted or written.
	if end := s.queuePolicyUnchanged(st, req, f.source.wallPreset); end != nil {
		return end
	}
	if end := s.queueNarrowOnly(st); end != nil {
		return end
	}
	return s.queueLaunch(st, req, ceiling)
}

// request is the launch's request as the start folds it afresh: the pool and the provider the run was
// admitted with, never the current defaults.
func (st *queuedStart) request() (createRunRequest, error) {
	var req createRunRequest
	if err := json.Unmarshal(st.launch.Request, &req); err != nil {
		return req, err
	}
	req.RunnerPoolID = st.run.RunnerPoolID.String()
	// A scheduled run's time has come: the replay is a start now.
	req.StartAt, req.StartTimeZone = "", ""
	if req.ModelProvider == "" {
		req.ModelProvider = st.launch.ProviderID
	}
	return req, nil
}

// foldRaisedDefault is the start of a run whose create chose its class by default: when the
// organisation's default barrier is now stronger than the class the run holds, the fold is tried with
// that class, which it holds to the floor and to what the pool offers. ok is false, with no end, when
// the default is not stronger or the pool does not offer it, and the caller folds the stored class. A
// class only ever rises here, so the replay can still never weaken what the run was reviewed under.
func (s *Server) foldRaisedDefault(st *queuedStart, req createRunRequest, ceiling governanceCeiling) (runFold, createRunRequest, bool, *queueEnd) {
	ps, hasPools := s.cfg.Store.(store.RunnerPoolStore)
	if !hasPools {
		return runFold{}, req, false, nil
	}
	org, err := ps.GetRunnerPoolOrgDefaults(st.ctx)
	if err != nil {
		slog.ErrorContext(st.base, queueStartFailedLogName+": read the organisation defaults", slog.String("run_id", st.run.ID.String()), slog.Any("err", err))
		return runFold{}, req, false, &queueEnd{hint: queueStartFailedHint}
	}
	if org.Barrier.Rank() <= st.run.ConfinementClass.Rank() {
		return runFold{}, req, false, nil
	}
	raised, err := st.request()
	if err != nil {
		return runFold{}, req, false, &queueEnd{hint: queueStartFailedHint}
	}
	cw := newQueueRefusalCapture()
	f, ok := s.foldRunRequest(cw, st.r, foldCreate, &raised, ceiling, org.Barrier)
	if !ok {
		return runFold{}, req, false, nil
	}
	st.cw, st.classRaised = cw, true
	return f, raised, true, nil
}

// queuedLifetimeEnd is the end of a promoted run whose cap passed while it waited, judged on the database's
// clock (the cap counts from admitted_at, a database time); nil when it may start. A failed read is not an end:
// the run goes back to its queue with the wait every queued run carries until a slot frees (WaitAtCapacity), and
// the queue's next sweep tick, not a kick, promotes it again (quiet), so a clock that stays unreadable is retried
// at that pace. Only if that requeue cannot be written either does endPromoted fail the run, with hint, and its
// failure row then names the clock read (queueStartClockUnreadable).
func (s *Server) queuedLifetimeEnd(ctx context.Context, anchor types.AgentRun) *queueEnd {
	now, err := s.dbNow(ctx)
	if err != nil {
		return &queueEnd{hint: queueStartFailedHint, wait: runnerpool.WaitAtCapacity, quiet: true,
			extra: map[string]any{"reason": queueStartClockUnreadable}}
	}
	return lifetimePassedEnd(anchor, now)
}

// queuedRecordingUnreadEnd puts a promoted run back in its queue when recording is required and its runner's facts
// cannot be read now, as while it reconnects: dispatch would fail the run (applyRunRecording). It goes back quietly, as
// a failed clock read does, and the next pass finds a runner for it as it did for this one. nil when it may start, a run
// bound to no runner included.
func (s *Server) queuedRecordingUnreadEnd(ctx context.Context, run types.AgentRun) *queueEnd {
	if s.cfg.RecordingStore == nil || (run.RunnerID == nil && run.RunnerPoolExecutor == "") {
		return nil
	}
	if _, known := s.targetRecords(ctx, run); known {
		return nil
	}
	if _, required, _ := s.recordingRequired(ctx, run); !runnerRecordingDemand(required, run.MachineKind) {
		return nil
	}
	return &queueEnd{hint: recordingFactsUnreadMsg, wait: runnerpool.WaitNoRunnerFree, quiet: true,
		extra: map[string]any{"reason": string(placement.ReasonRunnerRecordingOff)}}
}

// signInEnd is end, or for a scheduled run whose start found its owner's model sign-in refused (the
// renewal at the start needs them to sign in again, llmRefusalAuditReason), the owner_sign_in wait the
// docs promise: the booking goes back to its queue, within its deadline, for them to sign in again. A
// policy or any other refusal still ends it, and an unscheduled queued run fails as it always has.
// It goes back only when the queue would hold it now (queueOwnerSignIn): a refusal the admit's status
// read cannot see (a spent mark on a pair still stored) would promote it again at once, so that one ends
// the run as before instead of looping.
func (s *Server) signInEnd(st *queuedStart, end *queueEnd) *queueEnd {
	if st.entry.StartAt != nil && end.token == llmRefusalAuditReason && s.queueOwnerSignIn(st.base, st.entry, st.launch) != "" {
		end.wait = runnerpool.WaitOwnerSignIn
	}
	return end
}

// refusalEnd turns the answer a replayed gate wrote into the run's end: the gate's reason is the token
// and its sentence is the hint, so the person reads what a refusal at create would have said.
func (st *queuedStart) refusalEnd() *queueEnd {
	reason, msg, _ := st.cw.refused()
	end := &queueEnd{token: reason, hint: msg}
	if reason == "" || queueToken(statusDetailQueuePrefix+reason) == "" {
		end.token = queueStartRefusedToken
	}
	if msg == "" {
		end.hint = queueStartFailedHint
	}
	return end
}

// queueOwnerStanding is step 1: the owner may still act as they did when the run was queued
// (queueOwnerLive), and a portal launch's portal is still registered. The portal is read from its row
// (delegates.revoked_at), never from the delegated token, whose ten-minute expiry says nothing about a
// run that waited longer. A check the store could not answer is asked again before the start gives up.
func (s *Server) queueOwnerStanding(st *queuedStart) *queueEnd {
	live, err := s.queueOwnerLive(st.ctx, st.auth, st.entry.QueuedAt)
	for try := 1; err != nil && try < queueOwnerCheckTries; try++ {
		select {
		case <-st.ctx.Done():
			return &queueEnd{hint: queueStartFailedHint}
		case <-time.After(time.Duration(try) * queueOwnerCheckBackoff):
		}
		live, err = s.queueOwnerLive(st.ctx, st.auth, st.entry.QueuedAt)
	}
	switch {
	case err != nil:
		slog.ErrorContext(st.base, queueStartFailedLogName+": check the owner", slog.String("run_id", st.run.ID.String()), slog.Any("err", err))
		return &queueEnd{hint: queueStartFailedHint}
	case !live:
		return &queueEnd{token: string(types.RunEndIdentityDeactivated), hint: types.RunEndIdentityDeactivated.Sentence()}
	}
	via, ok := st.auth.via()
	if !ok {
		return nil
	}
	dr, ok := s.cfg.Store.(store.DelegateReader)
	if !ok {
		return &queueEnd{hint: queueStartFailedHint}
	}
	d, err := dr.GetDelegateByID(st.ctx, via.Delegate)
	switch {
	case errors.Is(err, store.ErrNotFound), err == nil && d.RevokedAt != nil:
		return &queueEnd{token: string(types.RunEndQueuePortalRevoked), hint: types.RunEndQueuePortalRevoked.Sentence()}
	case err != nil:
		return &queueEnd{hint: queueStartFailedHint}
	}
	return nil
}

// queueGovernance is steps 2 and 3: the profile the owner resolves to now is the one they launched
// under, and the launch doors the run went through are still open to them. The owner's pool, run
// type and barrier are the fold's.
func (s *Server) queueGovernance(st *queuedStart, req createRunRequest) (governanceCeiling, *queueEnd) {
	if end := s.queueRepin(st, req); end != nil {
		return governanceCeiling{}, end
	}
	cur, err := s.effectiveCeiling(st.ctx)
	if err != nil {
		ceilingRunRefusal(err).write(s, st.cw, st.r)
		return governanceCeiling{}, st.refusalEnd()
	}
	if !sameUnit(cur, st.launch.UnitID) {
		return governanceCeiling{}, &queueEnd{token: string(types.RunEndQueueProfileChanged), hint: types.RunEndQueueProfileChanged.Sentence()}
	}
	ceiling, refusal := s.runRequestGovernance(st.r, req)
	if refusal.write(s, st.cw, st.r) {
		return governanceCeiling{}, st.refusalEnd()
	}
	if refusal := s.runGovernancePosture(st.r, req, ceiling, true); refusal.write(s, st.cw, st.r) {
		return governanceCeiling{}, st.refusalEnd()
	}
	if refusal := s.runGovernanceSupervision(st.r, req, ceiling); refusal.write(s, st.cw, st.r) {
		return governanceCeiling{}, st.refusalEnd()
	}
	ref, err := s.ownerCapabilityRefusal(st.ctx, st.run, true, st.launch.Repos)
	if err != nil {
		return governanceCeiling{}, &queueEnd{hint: queueStartFailedHint}
	}
	if ref != nil {
		return governanceCeiling{}, &queueEnd{token: ref.reason, hint: ref.msg}
	}
	return ceiling, nil
}

// queueRepin reads the pins of the workspaces and components the launch attaches again, as they stand now
// (owningUnitFromRequest), and binds them on the start, so a pin set, moved or made strict while the run waited is
// judged as a new launch would judge it: refused, or a different unit that ends the run queue_profile_changed. RunIn
// stays the one the launch resolved to an id.
func (s *Server) queueRepin(st *queuedStart, req createRunRequest) *queueEnd {
	owning, strict, err := s.owningUnitFromRequest(st.ctx, req)
	if err != nil {
		slog.ErrorContext(st.base, queueStartFailedLogName+": read the launch's pins", slog.String("run_id", st.run.ID.String()), slog.Any("err", err))
		return &queueEnd{hint: queueStartFailedHint}
	}
	st.launch.OwningUnits, st.launch.StrictPins = owning, strict
	if err := st.bind(st.auth); err != nil {
		return &queueEnd{hint: queueStartFailedHint}
	}
	return nil
}

// sameUnit reports whether ceiling resolved to the profile the launch recorded (nil for none).
// A run the restrictions alone put in the Default unit counts as none, so a restriction added or
// removed while the run waited is not a changed profile (the restrictions are re-read at start).
func sameUnit(ceiling governanceCeiling, recorded *uuid.UUID) bool {
	if recorded != nil && *recorded == store.DefaultUnitID {
		recorded = nil
	}
	if restrictionDefaultUnit(ceiling.Unit) {
		ceiling.Unit = nil
	}
	if ceiling.Unit == nil || recorded == nil {
		return ceiling.Unit == nil && recorded == nil
	}
	return ceiling.Unit.ID == *recorded
}

// queuePolicyUnchanged is step 5 (Q7-A): the stored policy, launch preset or wall preset the run was
// reviewed under is the one it would start under. An edit fails the run, so nothing starts that nobody
// reviewed. frozen is the wall preset the start's fold froze (queuePolicyRef), nil before the fold, when
// a preset the owner can no longer read counts as gone.
func (s *Server) queuePolicyUnchanged(st *queuedStart, req createRunRequest, frozen *types.WallPresetOnRun) *queueEnd {
	now, err := s.queuePolicyRef(st.ctx, st.r, req, frozen)
	if err != nil {
		return &queueEnd{hint: queueStartFailedHint}
	}
	if !jsonEqual(now, st.entry.PolicyRef) {
		end := &queueEnd{token: string(types.RunEndQueuePolicyChanged), hint: types.RunEndQueuePolicyChanged.Sentence()}
		if queued, c := queueWallPresetChange(st.entry.PolicyRef, now); c != nil {
			end.wallPreset = c
			end.extra = map[string]any{"wall_preset": map[string]any{"queued_version": queued, "version": c.Version, "gone": c.Gone}}
		}
		return end
	}
	return nil
}

// queueWallPresetChange is what the run's wall preset became between the reference recorded at enqueue
// and the one read now, with the version it was queued under; nil when that part did not change.
func queueWallPresetChange(recorded, now json.RawMessage) (queued int, change *types.WallPresetChange) {
	type part struct {
		ID      string `json:"wall_preset"`
		Version int    `json:"wall_preset_version"`
		Gone    bool   `json:"wall_preset_gone"`
	}
	var was, is part
	if json.Unmarshal(recorded, &was) != nil || json.Unmarshal(now, &is) != nil || was.ID == "" || was == is {
		return 0, nil
	}
	if is.Gone || is.ID != was.ID {
		return was.Version, &types.WallPresetChange{Gone: true}
	}
	return was.Version, &types.WallPresetChange{Version: is.Version}
}

func jsonEqual(a, b json.RawMessage) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	ax, _ := json.Marshal(x) //nolint:errcheck // a value just unmarshalled marshals
	by, _ := json.Marshal(y) //nolint:errcheck // a value just unmarshalled marshals
	return string(ax) == string(by)
}

// queueNarrowOnly is invariant 4: the start only narrows. The replay may not choose a different model
// provider than the launch did, nor enforce a weaker barrier; either is the policy having changed.
func (s *Server) queueNarrowOnly(st *queuedStart) *queueEnd {
	if f := st.f; f.mpChoice.provider.ID != st.run.ModelProviderID || f.enforced.Rank() < st.run.ConfinementClass.Rank() {
		return &queueEnd{token: string(types.RunEndQueuePolicyChanged), hint: types.RunEndQueuePolicyChanged.Sentence()}
	}
	return nil
}

// queueLaunch is steps 6 to 9: bind a runner, recompute the end and its cap from the moment of
// admission, mint the identity, write what the QUEUED row left empty, wire the grants and hand the run
// to the launch tail create uses. After the mint it re-reads the state and revokes if a kill won.
func (s *Server) queueLaunch(st *queuedStart, req createRunRequest, ceiling governanceCeiling) *queueEnd {
	// Create's local_folder refusal again: the deployment may have lost what holds the agent for the
	// folder (its SSH gateway, a store that keeps the seed) while the run waited.
	if s.localFolderRefusal(st.r.Context(), &req).write(s, st.cw, st.r) {
		return st.refusalEnd()
	}
	f := st.f
	qs, _ := s.queueStore()
	run := st.run
	// The promotion bound the run to a runner of either kind it found room on; the start keeps it while
	// it can still take the run, and otherwise the store picks another of the run's runners that has room.
	placed := types.AgentRun{ID: run.ID, RunnerID: run.RunnerID, RunnerPoolExecutor: run.RunnerPoolExecutor}
	if ref := f.place.apply(&placed, f.enforced); ref.write(s, st.cw, st.r) {
		return st.refusalEnd()
	}
	// The end counts from admission, not from the launch: a run that waited an hour has its whole span.
	anchor := run
	anchor.CreatedAt = *run.AdmittedAt
	s.captureRunLimits(&anchor, ceiling, &f.end)
	// A run whose cap passed while it waited (a cap set by an elevation that ended, say) ends here,
	// before anything is minted, rather than starting for the seconds until the sweep kills it.
	if end := s.queuedLifetimeEnd(st.ctx, anchor); end != nil {
		return end
	}

	// Asked again on the runner the start chose, before anything is minted: from here on the run cannot go back.
	placed.MachineKind = run.MachineKind
	if end := s.queuedRecordingUnreadEnd(st.ctx, placed); end != nil {
		return end
	}

	id, err := s.mintRunIdentity(st.ctx, run.ID, st.auth.workload(), runIdentitySubject(st.ctx, run.CreatedBy), requestSponsor(st.ctx, run.CreatedBy), run.OperatorOwned)
	if err != nil {
		slog.ErrorContext(st.base, queueStartFailedLogName+": mint run identity", slog.String("run_id", run.ID.String()), slog.Any("err", err))
		return &queueEnd{hint: queueStartFailedHint}
	}
	imageInput := createDigestInput(req, f.carriedImage) // what this start's fold held to the digest rule, for a revive
	// The start's own ceiling (queueGovernance) decides, not the enqueue's record.
	governed := !ceiling.Operator
	started, ok, err := qs.StartQueuedRun(st.ctx, run.ID, store.QueueStart{
		SPIFFEID: id.SPIFFEID, TokenJTI: id.JTI, ConfinementClass: f.enforced, ModelProviderID: f.mpChoice.provider.ID, AutonomyLevel: f.autonomy.Level, InnerWalls: f.innerWalls,
		EndsAt: anchor.EndsAt, WaitBudgetSec: anchor.WaitBudgetSec, RunLimits: anchor.RunLimits, UnitID: anchor.UnitID, RestrictionIDs: anchor.RestrictionIDs,
		LifetimeCapAt: anchor.LifetimeCapAt, LifetimeCapSource: anchor.LifetimeCapSource,
		Placement: placed.Placement, PlacementFilled: placed.PlacementFilled, RunnerID: placed.RunnerID,
		EvidenceSource: placed.EvidenceSource, RunnerPoolExecutor: placed.RunnerPoolExecutor, RunnerFallbacks: f.place.otherRunners(f.enforced, placed.RunnerID),
		RemoteFallbacks: f.place.otherRemotes(f.enforced, placed.RunnerPoolExecutor), Reserved: f.place.reserved(f.mainDrive),
		ImageInput:     &imageInput,
		LaunchGoverned: &governed,
		ImageAdmission: f.admission,  // the start checked the image again; it dispatches under this verdict
		Containers:     f.containers, // the start checked each extra's image again; it dispatches under these verdicts
		WallPreset:     f.source.wallPreset,
		Binding:        st.auth.Binding,
	})
	switch {
	case errors.Is(err, store.ErrWorkloadBindingGone):
		// A custom resource's run whose namespace binding was deleted while it waited never starts.
		return &queueEnd{token: reasonWorkloadBindingInactive, hint: workloadBindingGoneMsg}
	case errors.Is(err, store.ErrRunnerAtCapacity):
		// Every runner the run could start on filled between the promotion and this start.
		return &queueEnd{token: string(placement.ReasonRunnerAtCapacity), hint: runnerpool.RunnerAtCapacityMsg(f.place.pool.Name)}
	case errors.Is(err, store.ErrRunnerDraining):
		// Every runner the run could start on but the one it was promoted to was drained, and that one is gone.
		return &queueEnd{token: string(placement.ReasonRunnerDraining), hint: "Every runner this run could start on in " + f.place.pool.Name + " was drained for maintenance before it started."}
	case errors.Is(err, store.ErrRunTasksErased):
		// The owner's run_tasks erasure marked the run after its promotion and this start holds the erased
		// task: it ends with the reason that erasure gives the runs it cancels (eraseRunTasks).
		return &queueEnd{token: "person_erased", hint: queueStartFailedHint}
	case err != nil:
		slog.ErrorContext(st.base, queueStartFailedLogName+": write start columns", slog.String("run_id", run.ID.String()), slog.Any("err", err))
		return &queueEnd{hint: queueStartFailedHint}
	case !ok:
		s.revokeKilledStart(st)
		return nil
	}
	gw, _, ok := s.wireRunGrants(st.ctx, st.cw, st.r, started, s.cfg.Now().UTC(), f.spec, req, f.comps, f.localDelivery)
	if !ok {
		return &queueEnd{hint: createRunGrantAbortHint}
	}
	// Only a state read as changed means a kill won. A read that failed says nothing about the run, so it
	// ends through the failure CAS: it fails the run if it is still PENDING, frees its slot and revokes, and
	// leaves a kill that already moved it as that kill left it. The failure CAS revokes only when it wins,
	// so what this start minted and wired is revoked here for the run a kill may have moved first.
	cur, gerr := s.readStartedRun(st)
	if gerr != nil {
		slog.ErrorContext(st.base, queueStartFailedLogName+": read the run before dispatch", slog.String("run_id", run.ID.String()), slog.Any("err", gerr))
		s.revokeKilledStart(st)
		return &queueEnd{hint: queueStartFailedHint}
	}
	if cur.State != types.RunPending {
		s.revokeKilledStart(st)
		return nil
	}
	s.auditQueueStart(st, started, anchor, id.JTI)
	spec := f.spec
	s.unionRunEgress(st.base, run.ID, &spec, gw, f.wsRefs, req.Repo, f.scmSite, f.directGitHubAdded, f.comps, f.ceiling.Spec.AllowedDomains)
	s.metrics.queueWait(queueOutcomeStarted, run.AdmittedAt.Sub(st.entry.QueuedAt))
	s.finishCreateRunLaunch(st.base, f.launch(req, spec, ceiling, gw, id.Token, started))
	return nil
}

// readStartedRun reads the run on the start's daemon context, which survives a kill, within the deadline the
// preparation holds.
func (s *Server) readStartedRun(st *queuedStart) (types.AgentRun, error) {
	ctx := st.base
	if d, ok := st.prep.Deadline(); ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, d)
		defer cancel()
	}
	return s.cfg.Store.GetRun(ctx, st.run.ID)
}

// revokeKilledStart revokes what the start minted when a kill won the run first: the identity and
// anything the grants wired. The kill's own cascade ran before the mint, so it could not.
func (s *Server) revokeKilledStart(st *queuedStart) {
	if err := s.revokeRunCascade(st.base, st.run.ID); err != nil {
		slog.WarnContext(st.base, queueStartFailedLogName+": revoke after a kill", slog.String("run_id", st.run.ID.String()), slog.Any("err", err))
	}
}

// auditQueueStart is the run.queue.start success row: how long the run waited, the pool's slots, the
// limits it started under, the CPU and memory it got as the replayed placement applied them against the
// limits as they stand at the start (resources_applied, run.create's shape), the service advisory as the
// start left it (warnings), and the jti of its identity; a portal launch's row carries via.
func (s *Server) auditQueueStart(st *queuedStart, started, anchor types.AgentRun, jti string) {
	data := map[string]any{
		"waited_sec": int(started.AdmittedAt.Sub(st.entry.QueuedAt).Seconds()), "pool_id": st.entry.PoolID, "jti": jti,
		"limits":            map[string]any{"ends_at": anchor.EndsAt, "lifetime_cap_at": anchor.LifetimeCapAt, "run_limits": anchor.RunLimits},
		"resources_applied": st.f.place.applied,
		// The class the run started under: the one its create resolved, whoever chose it then, and what enforces it.
		"confinement_class": started.ConfinementClass, "confinement_boundary": confinementBoundary(started.MachineKind),
	}
	// The service advisory as the start left the run: the 201's was read before its limits were captured,
	// and a profile can change while the run waits.
	if w := serviceCreateWarnings(anchor); len(w) > 0 {
		data["warnings"] = w
	}
	if st.launch.ConfinementDefault != "" {
		data["confinement_default"] = st.launch.ConfinementDefault
	}
	if st.classRaised {
		// The organisation raised its default while the run waited: the run starts under the stronger class,
		// chosen by the organisation.
		data["confinement_default"], data["confinement_default_raised"] = runnerpool.BarrierDefaultOrganisation, true
	}
	if c, ok := s.cfg.Store.(interface {
		CountRunnerPoolSlotHolders(ctx context.Context, poolID uuid.UUID) (int, error)
	}); ok {
		if n, err := c.CountRunnerPoolSlotHolders(st.base, st.entry.PoolID); err == nil {
			data["slots"] = map[string]any{"used": n}
		}
	}
	s.stampRunnerLabels(st.base, started, data)
	s.recordAudit(st.base, s.auditEvent(&started.ID, types.ActorSystem, "wardynd", "run.queue.start", started.ID.String(), "success", mustJSON(data)))
}

// endPromoted fails a promoted run whose start cannot go on: the reason lands in status_detail before
// the transition, the sentence in failure_hint, the identity (if any was minted) is revoked, the
// failure is audited and the metric counted. The slot it held frees, and casRunState kicks the queue.
func (s *Server) endPromoted(st *queuedStart, end *queueEnd) {
	run := st.run
	if end.wait != "" && s.requeuePromoted(st, end.wait, !end.quiet) {
		return
	}
	if end.token != "" {
		if qs, ok := s.queueStore(); ok {
			if err := qs.SetPromotedStatusDetail(st.base, run.ID, statusDetailQueuePrefix+end.token); err != nil {
				slog.WarnContext(st.base, queueStartFailedLogName+": record end reason", slog.String("run_id", run.ID.String()), slog.Any("err", err))
			}
		}
	}
	if end.wallPreset != nil {
		if ws, ok := s.cfg.Store.(interface {
			SetRunWallPresetChange(ctx context.Context, id uuid.UUID, c types.WallPresetChange) error
		}); ok {
			if err := ws.SetRunWallPresetChange(st.base, run.ID, *end.wallPreset); err != nil {
				slog.WarnContext(st.base, queueStartFailedLogName+": record the wall preset change", slog.String("run_id", run.ID.String()), slog.Any("err", err))
			}
		}
	}
	if !s.failAndRevoke(st.base, run.ID, types.RunPending, end.hint) {
		return // a kill or another start's end moved the run first, and wrote its own rows
	}
	data := map[string]any{"reason": end.token, "pool_id": st.entry.PoolID}
	for k, v := range end.extra {
		data[k] = v
	}
	if data["reason"] == "" { // no end token and no reason of its own in extra
		data["reason"] = queueStartRefusedToken
	}
	s.metrics.queueWait(queueOutcomeRefused, run.AdmittedAt.Sub(st.entry.QueuedAt))
	s.recordAudit(st.base, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.queue.start", run.ID.String(), "failure", mustJSON(data)))
}

// requeuePromoted puts a promoted run back in its queue row as it was promoted (owner, authority,
// provider, deadline), waiting for reason, and kicks the queue for the slot it freed unless kick is false (the
// queue's sweep tick then promotes it). false when the run
// had already moved (a kill won, and wrote its own rows) or the store could not do it; the caller then
// ends it as before, which a moved run ignores. A run whose pool was deleted since its promotion has no
// queue to go back to: it is ended runner_pool_removed, as the delete ended the runs it found waiting,
// and true is returned.
func (s *Server) requeuePromoted(st *queuedStart, reason runnerpool.WaitReason, kick bool) bool {
	qs, ok := s.queueStore()
	if !ok {
		return false
	}
	moved, err := qs.RequeuePromotedRun(st.base, st.entry, statusDetailQueuePrefix+string(reason))
	if errors.Is(err, store.ErrNotFound) {
		s.endPromoted(st, &queueEnd{token: string(types.RunEndRunnerPoolRemoved), hint: types.RunEndRunnerPoolRemoved.Sentence()})
		return true
	}
	if err != nil {
		slog.WarnContext(st.base, queueStartFailedLogName+": return the run to its queue", slog.String("run_id", st.run.ID.String()), slog.Any("err", err))
		return false
	}
	if moved && kick {
		s.kickQueue()
	}
	return moved
}
