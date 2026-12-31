// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/identity"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/remote"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A run on a runner is created and executed only under a lease the organisation sent it (design H3 slice 2
// §9). Dispatch persists the run's next execution generation (BeginRunnerExecution), sends the runner a
// LEASE that carries it, and only then asks for the sandbox; the runner refuses a create with no live lease.
// The Exec or Start that follows carries that same generation from its own context, and its correlated
// result is what binds the execution handle. A token renewal sends a fresh lease, so the runner's lapse
// containment follows the organisation's own stamp.

type runnerExecutionKey struct{}

// runnerExecution is the generation one dispatch or revive issued for a run on a runner. Its Exec or Start
// carries exactly this generation (bind), never one read back from the latest row.
type runnerExecution struct {
	runnerID, runID, generation uuid.UUID
	operation                   string
	// prior is the run's execution this generation replaced, what a retraction puts back (retractRunnerExecution).
	prior store.RunnerExecution
	// handed, when set, is marked once dispatchedGeneration hands this generation to a call: the substrate puts a
	// generation on a Start only from there, so a Start that failed with it unmarked was never sent (startRunOnRunner).
	handed *atomic.Bool
}

func (e runnerExecution) bind(ctx context.Context) context.Context {
	if e.generation == uuid.Nil {
		return ctx
	}
	return context.WithValue(ctx, runnerExecutionKey{}, e)
}

// selftest is e's BYOI selftest: it rides the task's issued Exec generation without spending it, and
// carries an operation of its own, so it authorizes the selftest call only and never the task's Exec.
func (e runnerExecution) selftest() runnerExecution {
	if e.operation != runnerwire.MethodExec {
		return runnerExecution{}
	}
	e.operation = runnerwire.MethodSelftest
	return e
}

// stageInputs is e's run-input staging: it rides the task's issued Exec generation without spending it, and carries
// an operation of its own, so it authorizes the staging call only and never the task's Exec.
func (e runnerExecution) stageInputs() runnerExecution {
	if e.operation != runnerwire.MethodExec {
		return runnerExecution{}
	}
	e.operation = runnerwire.MethodStageInputs
	return e
}

var (
	errRunnerExecutionUnbound = runnerwire.Refuse("this call carries no execution generation the organisation issued")
	// errRunnerContained: the runner contained the run while it was offline and refuses it a lease until a
	// revive's recovery (reviveRecoverContainment) has been applied.
	errRunnerContained   = errors.New("the run was contained on its runner while it was offline and cannot be leased again")
	errRunnerLeaseLapsed = errors.New("the run's token lapsed before its lease reached its runner")
	errRunnerLeaseEnded  = errors.New("the run's end has passed or is too close for its lease to reach its runner in time")
	errRunnerNotReady    = errors.New("the run's runner is not connected")
	// errRunnerLeaseTerminal: the run is already in a terminal state, so no lease is sent for it.
	errRunnerLeaseTerminal = errors.New("the run has ended, so its lease is not sent")
	// errRunnerLeaseBusy: the run's lock, or its owner's one LEASE-send slot, is held by a sender of a
	// lease of its own. A renewal answers 503 only when it meets the owner's slot before anything is
	// minted, and the run's proxy retries it a minute later (renewRetry), well inside the 65 minutes the
	// runner's current lease still gives the run. After the stamp landed it answers 200 and the lease is
	// sent once the lock frees (deferRenewedLease).
	errRunnerLeaseBusy = errors.New("the run's lease is being sent by another holder")
)

// leaseSendTimeout bounds one LEASE send's wait for room on the runner link under the run's lock; a send
// already stalled on the wire is ended by the link's own keepalive, not by this. leaseWait is how long a sender that must not
// lose to a stale renewal (an end change, a READY re-lease, a revive) waits for the owner's slot and the
// run's lock: one send's worth. A holder keeps the slot for its checks, at most one generation write and one send;
// a revive opens the run's recording before it takes the slot, and a generation is taken back after the slot is given
// back (leaseRunnerExecution).
const (
	leaseSendTimeout = 5 * time.Second
	leaseWait        = leaseSendTimeout + time.Second
)

// reviveRunnerTimeout bounds what a revive does under the run's lock before its claim, on any run, and its
// runner calls after it, on a run on a runner, so a substrate that stops answering cannot hold the lock or a
// lock connection past it.
var reviveRunnerTimeout = 3 * time.Minute

// withRunnerDeadline bounds ctx by deadline for a run on a runner; any other run is left as it is.
func withRunnerDeadline(ctx context.Context, run types.AgentRun, deadline time.Time) (context.Context, context.CancelFunc) {
	if run.RunnerID == nil {
		return ctx, func() {}
	}
	return context.WithDeadline(ctx, deadline)
}

// lockRunOpWithin takes the run's lock, waiting at most wait (0: only if it is free now).
func (s *Server) lockRunOpWithin(ctx context.Context, id uuid.UUID, wait time.Duration) (context.Context, func(), bool) {
	if wait <= 0 {
		return s.tryLockRunOp(ctx, id)
	}
	lctx, unlock, err := s.locker().Lock(ctx, db.NewLockKey(db.RunOpLockClass, id.String()), wait)
	if err != nil {
		return ctx, nil, false
	}
	return lctx, unlock, true
}

// leaseSkew is how far inside the runner's own refusal the organisation stops sending a lease: the two
// clocks agree only to the session's handshake.
const leaseSkew = 5 * time.Second

// runnerExecutionStore is the Postgres store: runs on runners exist only there.
func (s *Server) runnerExecutionStore() (store.PG, error) {
	st, ok := s.cfg.Store.(store.PG)
	if !ok {
		return store.PG{}, store.ErrRunnerExecutionRefused
	}
	return st, nil
}

// leaseRunnerExecution issues the run's next execution generation for operation (Exec at dispatch, Start
// at revive), after previous, and sends the runner the lease that carries it. operation "" issues none:
// a run that execs nothing is leased with no generation. Both happen before the call the lease authorizes,
// under the run's lock, so a renewal never sends an older generation after this one.
//
// Everything that can refuse the lease without writing comes first (leaseChecks): the run and its deadline, whether
// its runner would take a lease now, the outage terms the lease carries, and every refusal of the generation write
// (store.PG.RunnerExecutionAdmits). open, when set (a revive's opening of the run's recording), runs only after those
// passed once without the owner's slot, and outside it: a lease they refuse leaves what open changes as it was, a
// failed open leaves no generation behind, and the opening's wait never holds up the owner's other lease senders.
// Then, under the slot and the run's lock, the checks run again, on the run as it stands after open, and only then
// is the generation written and the lease sent; a refusal there, after open, is left as it is. A generation whose
// lease could not be sent, which no Exec or Start was then sent for, is taken back (retractRunnerExecution), after
// the slot is given back.
func (s *Server) leaseRunnerExecution(ctx context.Context, run types.AgentRun, previous uuid.UUID, operation string, open func(context.Context) error) (runnerExecution, error) {
	st, err := s.runnerExecutionStore()
	if err != nil || run.RunnerID == nil {
		return runnerExecution{}, cmp.Or(err, store.ErrRunnerExecutionRefused)
	}
	if open != nil {
		if err := s.leasePreflight(ctx, st, run, previous, operation); err != nil {
			return runnerExecution{}, err
		}
		if err := open(ctx); err != nil {
			return runnerExecution{}, err
		}
	}
	taken, ok := s.runnerOwnerSlots(run.CreatedBy).acquireLease(ctx, leaseWait)
	if !ok {
		return runnerExecution{}, errRunnerLeaseBusy
	}
	release := sync.OnceFunc(taken)
	defer release()
	ctx, unlock, err := s.lockRunOp(ctx, run.ID)
	if err != nil {
		return runnerExecution{}, err
	}
	defer unlock()
	run, row, prior, err := s.leaseChecks(ctx, st, run, previous, operation)
	if err != nil {
		return runnerExecution{}, err
	}
	e := runnerExecution{runnerID: *run.RunnerID, runID: run.ID, operation: operation, prior: prior}
	if operation != "" {
		e.generation = uuid.New()
		if _, err := heldWrite(ctx, func(ctx context.Context) (store.RunnerExecution, error) {
			return st.BeginRunnerExecution(ctx, e.runnerID, run.ID, previous, e.generation, operation)
		}); err != nil {
			if errors.Is(err, store.ErrRunWriteUnsettled) {
				release()
				s.retractRunnerExecution(ctx, st, e) // its COMMIT may have landed
			}
			return runnerExecution{}, err
		}
	}
	if err := s.sendRunnerLease(ctx, st, run, row, e.generation); err != nil {
		release()
		s.retractRunnerExecution(ctx, st, e)
		return runnerExecution{}, err
	}
	return e, nil
}

// leasePreflight is leaseChecks under the run's lock and outside the owner's slot, writing nothing: whether the
// lease would be refused before open runs.
func (s *Server) leasePreflight(ctx context.Context, st store.PG, run types.AgentRun, previous uuid.UUID, operation string) error {
	ctx, unlock, err := s.lockRunOp(ctx, run.ID)
	if err != nil {
		return err
	}
	defer unlock()
	_, _, _, err = s.leaseChecks(ctx, st, run, previous, operation)
	return err
}

// leaseChecks reads, under the run's lock, everything that refuses the run's lease before anything is written. It
// returns the run with its state and deadlines as they stand now, the runner its row names (uuid.Nil for none), which
// the lease's send checks again (sendRunnerLeaseHere), and, for an operation, the run's current execution: what a
// retraction puts back.
func (s *Server) leaseChecks(ctx context.Context, st store.PG, run types.AgentRun, previous uuid.UUID, operation string) (types.AgentRun, uuid.UUID, store.RunnerExecution, error) {
	var none store.RunnerExecution
	var row uuid.UUID
	if operation == runnerwire.MethodStart {
		// A Start is sent only on the run's deadline as it stands when this runs, on the database's clock
		// (reviveDeadlineHolds), and this runs again after the slot and lock waits: an end shortened since the
		// revive read the run, or a cap or end that passed while this waited, starts nothing, and the lease carries
		// the current end.
		fresh, err := heldRead(ctx, func(ctx context.Context) (types.AgentRun, error) { return s.reviveDeadlineHolds(ctx, run.ID) })
		if err != nil {
			return run, uuid.Nil, none, err
		}
		if fresh.RunnerID == nil || *fresh.RunnerID != *run.RunnerID {
			return run, uuid.Nil, none, store.ErrRunnerExecutionRefused // the run left this runner while the start waited
		}
		run, row = fresh, *fresh.RunnerID
	} else {
		// The caller's copy may be older than a cancel or an end change, and a move's names the destination
		// runner, which the row does not yet: the state and both deadlines are read again under the lock, so a
		// run that ended since is never leased and the lease carries the end as it stands. Only the runner binding
		// stays the caller's.
		cur, err := heldRead(ctx, func(ctx context.Context) (types.AgentRun, error) { return st.GetRun(ctx, run.ID) })
		if err != nil {
			return run, uuid.Nil, none, err
		}
		run.State, run.EndsAt, run.LifetimeCapAt = cur.State, cur.EndsAt, cur.LifetimeCapAt
		row = rowRunner(cur)
	}
	if _, err := heldRead(ctx, func(ctx context.Context) (time.Time, error) { return s.leaseSendable(ctx, st, run) }); err != nil {
		return run, uuid.Nil, none, err
	}
	// Read here so a failed read refuses the lease before its generation is written; the send reads them again.
	if _, err := heldRead(ctx, func(ctx context.Context) (types.OutageTerms, error) { return s.runOutageTerms(ctx, run.ID) }); err != nil {
		return run, uuid.Nil, none, err
	}
	if operation == "" {
		return run, row, none, nil
	}
	// Each refusal BeginRunnerExecution would make, read with the same predicate: the runner, the run's state and
	// lost mark, an unsettled runner action, a current generation other than previous or never bound (a Start whose
	// outcome is unknown), and an exit whose tail is not complete.
	prior, err := heldRead(ctx, func(ctx context.Context) (store.RunnerExecution, error) {
		return st.RunnerExecutionAdmits(ctx, *run.RunnerID, run.ID, previous)
	})
	if err != nil {
		return run, uuid.Nil, none, err
	}
	return run, row, prior, nil
}

// rowRunner is the runner run's row names, uuid.Nil for none.
func rowRunner(run types.AgentRun) uuid.UUID {
	if run.RunnerID == nil {
		return uuid.Nil
	}
	return *run.RunnerID
}

// retractRunnerExecution takes back e's generation, which no Exec or Start carried, putting e.prior back
// (store.PG.RetractRunnerExecution), so the run's next lease is not refused for a generation never used. The lease
// may have reached the runner, but no Exec or Start is sent under a generation the organisation no longer holds
// (dispatchedGeneration), and the run's next lease carries prior's. It runs on its own bound, whatever became of ctx.
// A failure is logged with its error, and whether anything changed is then not known: a COMMIT sent and not answered
// may still have landed (store.ErrRunWriteUnsettled), and a Begin left unsettled may never have written the generation.
// If the generation stayed, the run's next lease is refused, as after a Start whose outcome is unknown.
func (s *Server) retractRunnerExecution(ctx context.Context, st store.PG, e runnerExecution) {
	if e.generation == uuid.Nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), db.LockWait+heldWriteBound)
	defer cancel()
	if err := st.RetractRunnerExecution(ctx, e.runnerID, e.runID, e.generation, e.prior); err != nil {
		slog.WarnContext(ctx, "wardynd: taking back a run's unused execution generation could not be confirmed; its next start on its runner may be refused",
			slog.String("run_id", e.runID.String()), slog.Any("err", err))
	}
}

// leaseSendable is the run's token stamp when the runner would accept its lease now, else why not. The
// runner ends its whole session on a LEASE it refuses, dropping every other run on it, so the organisation
// never sends one: not for a run the runner holds contained, nor one whose token stamp or end is past, nor
// to a session that is not READY. A run in a terminal state when this reads it is not leased; an end that commits
// after this read does not wait for the send, so the lease can still reach the runner after the run has ended.
//
// The stamp and the end are judged on this server's clock, not the database's, though the database stamps
// both: the runner counts them from the time this server sent in the session's hello
// (runnerwire.AuthenticateRunner, srvclock.Clock), and only the server holding that session sends its lease,
// so this clock is the one that predicts the runner's answer. A replica whose runner's session another replica
// holds judges neither: its clock may differ from the holder's by more than leaseSkew, so it checks only the
// stored state here and the holder judges the stamp and the end on its own clock (peerHolderAnswer).
func (s *Server) leaseSendable(ctx context.Context, st store.PG, run types.AgentRun) (time.Time, error) {
	if run.State.IsTerminal() {
		return time.Time{}, errRunnerLeaseTerminal
	}
	switch held, err := st.RunHeldContainedOnRunner(ctx, run.ID); {
	case err != nil:
		return time.Time{}, err
	case held:
		return time.Time{}, errRunnerContained
	}
	renewed, err := st.RunTokenRenewedAt(ctx, run.ID)
	if err != nil {
		return time.Time{}, err
	}
	link := s.runnerEndpoint(*run.RunnerID).link
	if s.runnerPeering() != nil && !link.HeldHere() && link.Online() {
		return renewed, nil // held by another replica: sendRunnerLease asks it
	}
	if err := s.leaseInTime(run, renewed); err != nil {
		return time.Time{}, err
	}
	if !link.HeldHere() && !link.Online() {
		return time.Time{}, errRunnerNotReady // held nowhere
	}
	return renewed, nil
}

// leaseInTime is nil when the runner would accept a lease with the stamp renewed and the run's end now, on this
// server's clock, else why not. Only the replica that sends the lease, the session's holder, asks.
func (s *Server) leaseInTime(run types.AgentRun, renewed time.Time) error {
	now := s.cfg.Now()
	end := leaseEnd(run)
	switch {
	case now.Sub(renewed) >= identity.RunTokenLapseAfter-leaseSkew:
		return errRunnerLeaseLapsed
	case end != nil && !end.After(now.Add(leaseSkew)):
		return errRunnerLeaseEnded
	}
	return nil
}

// leaseEnd is the deadline a run's lease carries: the earlier of its stored end and its lifetime cap, nil
// for neither. A run with no end can still have a cap, and the runner lapses a run at its lease's end.
func leaseEnd(run types.AgentRun) *time.Time {
	switch {
	case run.EndsAt == nil:
		return run.LifetimeCapAt
	case run.LifetimeCapAt != nil && run.LifetimeCapAt.Before(*run.EndsAt):
		return run.LifetimeCapAt
	}
	return run.EndsAt
}

// sendRunnerLease sends the run's lease, carrying generation, to the runner run names, by the replica holding that
// runner's session (sendRunnerLeaseHere). row is the runner the caller read in the run's row. A LEASE is processed
// before any later call on the session.
func (s *Server) sendRunnerLease(ctx context.Context, st store.PG, run types.AgentRun, row, generation uuid.UUID) error {
	if p := s.runnerPeering(); p != nil && !s.runnerHeldHere(*run.RunnerID) {
		// Only the holder sends a lease: it reads the stamp and the outage terms itself and judges the stamp on its own
		// clock (peerLease).
		ctx, cancel := context.WithTimeout(ctx, leaseSendTimeout)
		defer cancel()
		return holderLeaseErr(p.trans.CallHolder(ctx, *run.RunnerID, remote.PeerMethodLease, peerLeaseArgs{RunID: run.ID, Generation: generation}, nil))
	}
	return s.sendRunnerLeaseHere(ctx, st, run, row, generation)
}

// holderLeaseErr maps the holder's refusal of a lease back to this package's sentinel, which reaches the caller as
// a reply message, so a caller here can tell a lapsed or contained run from a failed call.
func holderLeaseErr(err error) error {
	var we *runnerwire.Error
	if !errors.As(err, &we) {
		return err
	}
	for _, sentinel := range []error{errRunnerContained, errRunnerLeaseLapsed, errRunnerLeaseEnded, errRunnerNotReady, errRunnerLeaseTerminal} {
		if we.Message == sentinel.Error() {
			return sentinel
		}
	}
	// errRunnerLeaseEnded's message before it was reworded, still the answer of a holder on an older version.
	if we.Message == "the run's end passed before its lease reached its runner" {
		return errRunnerLeaseEnded
	}
	return err
}

// sendRunnerLeaseHere sends the run's lease on this replica's session for the runner run names, never through
// another. Every lease this replica sends for the run, its own or one a peer asked for (peerHolderAnswer), takes the
// run's turn (takeRunLeaseSend), and only inside it is the lease formed, from the run as it stands then: its state,
// end and lifetime cap (leaseEnd, the earlier; zero for neither), its token stamp, the one the organisation's
// lapsed-token sweep reads, and its outage terms (runOutageTerms), judged as leaseSendable judges them on this
// server's clock, with generation judged by leaseGenerationCurrent. A sender held up behind a newer lease, or past a
// take-back of its generation, so never replaces that lease with an older end or generation. The run's row must
// still name row, the runner the caller read there; the lease goes to the runner run names, which for a move's
// destination the row does not name yet.
func (s *Server) sendRunnerLeaseHere(ctx context.Context, st store.PG, run types.AgentRun, row, generation uuid.UUID) error {
	turnCtx, cancel := context.WithTimeout(ctx, leaseSendTimeout)
	defer cancel()
	release, err := s.takeRunLeaseSend(turnCtx, run.ID)
	if err != nil {
		return err
	}
	defer release()
	cur, err := heldRead(ctx, func(ctx context.Context) (types.AgentRun, error) { return st.GetRun(ctx, run.ID) })
	if err != nil {
		return err
	}
	if rowRunner(cur) != row {
		return errRunnerNotReady // the run left the runner it was read on: its lease is never sent there
	}
	cur.RunnerID = run.RunnerID
	renewed, err := heldRead(ctx, func(ctx context.Context) (time.Time, error) { return s.leaseSendable(ctx, st, cur) })
	if err != nil {
		return err
	}
	terms, err := heldRead(ctx, func(ctx context.Context) (types.OutageTerms, error) { return s.runOutageTerms(ctx, run.ID) })
	if err != nil {
		return err
	}
	if err := s.leaseGenerationCurrent(ctx, st, cur, generation); err != nil {
		return err
	}
	l := runnerwire.Lease{RunID: run.ID, ExecutionGeneration: generation, TokenRenewedAt: renewed}
	if end := leaseEnd(cur); end != nil {
		l.EndsAt = *end
	}
	if !terms.IsDefault() {
		l.OutageAllowanceS, l.OutageStrict = terms.AllowanceSec, terms.Strict
	}
	l.ProxyPauses = terms.ProxyPauses // sent for default terms too: a pausing proxy recovers under them
	payload, err := runnerwire.Marshal(l)
	if err != nil {
		return err
	}
	sendCtx, cancelSend := context.WithTimeout(ctx, leaseSendTimeout)
	defer cancelSend()
	return s.runnerEndpoint(*run.RunnerID).link.Send(sendCtx, runnerwire.Frame{Type: runnerwire.TypeLease, Payload: payload})
}

// runLeaseSend is one run's lease-send turn on this replica. The send holds it until the link has written the frame
// or will not (remote.Link.Send), so two leases for the run reach the runner in the order their turns were taken.
type runLeaseSend struct {
	turn chan struct{} // capacity 1
	n    int           // senders holding or waiting for the turn, under runnerStreams.subsMu
}

// takeRunLeaseSend waits, at most as long as ctx, for the run's lease-send turn on this replica.
func (s *Server) takeRunLeaseSend(ctx context.Context, runID uuid.UUID) (release func(), err error) {
	rs := &s.runnerStreams
	rs.subsMu.Lock()
	t, ok := rs.leaseSends[runID]
	if !ok {
		if rs.leaseSends == nil {
			rs.leaseSends = map[uuid.UUID]*runLeaseSend{}
		}
		t = &runLeaseSend{turn: make(chan struct{}, 1)}
		rs.leaseSends[runID] = t
	}
	t.n++
	rs.subsMu.Unlock()
	leave := func() {
		rs.subsMu.Lock()
		if t.n--; t.n == 0 {
			delete(rs.leaseSends, runID)
		}
		rs.subsMu.Unlock()
	}
	select {
	case t.turn <- struct{}{}:
		return func() { <-t.turn; leave() }, nil
	case <-ctx.Done():
		leave()
		return nil, ctx.Err()
	}
}

// leaseGenerationCurrent is nil when a lease carrying generation may be sent now: generation is the run's current
// one, or, for a lease with none, the run has no generation on this runner still waiting for its Exec or Start. A
// lease that carries none while the run has an older generation, or one on another runner (a move's destination), is
// sent as before.
func (s *Server) leaseGenerationCurrent(ctx context.Context, st store.PG, run types.AgentRun, generation uuid.UUID) error {
	var cur store.RunnerExecution
	switch got, err := heldRead(ctx, func(ctx context.Context) (store.RunnerExecution, error) { return st.RunnerExecutionOf(ctx, run.ID) }); {
	case err == nil:
		cur = got
	case !errors.Is(err, store.ErrNotFound):
		return err
	}
	switch {
	case generation != uuid.Nil && cur.Generation != generation:
		return store.ErrRunnerExecutionRefused
	case generation == uuid.Nil && cur.Generation != uuid.Nil && cur.ExecID == "" && cur.RunnerID == *run.RunnerID:
		return store.ErrRunnerExecutionRefused
	}
	return nil
}

// renewRunnerLease re-sends a run's lease with the generation already issued: after its token was renewed
// or its end changed, on a new runner session, and at revive. It takes the runner owner's LEASE-send slot, then
// the run's lock, waiting at most wait for each (a token renewal waits for neither: errRunnerLeaseBusy), and
// re-reads the run and the generation under the lock, so it never lands after a revive's newer lease nor
// puts back an end that has changed.
func (s *Server) renewRunnerLease(ctx context.Context, run types.AgentRun, wait time.Duration) error {
	if run.Placement != types.PlacementLocal || run.RunnerID == nil {
		return nil
	}
	st, err := s.runnerExecutionStore()
	if err != nil {
		return err
	}
	release, ok := s.runnerOwnerSlots(run.CreatedBy).acquireLease(ctx, wait)
	if !ok {
		return errRunnerLeaseBusy
	}
	defer release()
	return s.renewRunnerLeaseHeld(ctx, st, run, wait)
}

// renewalLeaseSlot takes, for a token renewal of a run on a runner, its owner's LEASE-send slot before
// anything is minted or stamped, so a renewal that meets another sender changes nothing. busy says the slot
// is taken; a run on no runner has none to take.
func (s *Server) renewalLeaseSlot(ctx context.Context, run types.AgentRun) (release func(), busy bool) {
	if run.Placement != types.PlacementLocal || run.RunnerID == nil {
		return func() {}, false
	}
	release, ok := s.runnerOwnerSlots(run.CreatedBy).acquireLease(ctx, 0)
	return release, !ok
}

// sendRenewedLease is a token renewal's lease, sent with the owner's LEASE-send slot already taken
// (renewalLeaseSlot); it never waits for the run's lock.
func (s *Server) sendRenewedLease(ctx context.Context, run types.AgentRun) error {
	if run.Placement != types.PlacementLocal || run.RunnerID == nil {
		return nil
	}
	st, err := s.runnerExecutionStore()
	if err != nil {
		return err
	}
	return s.renewRunnerLeaseHeld(ctx, st, run, 0)
}

// renewRunnerLeaseHeld is renewRunnerLease for a caller that already holds the owner's LEASE-send slot.
func (s *Server) renewRunnerLeaseHeld(ctx context.Context, st store.PG, run types.AgentRun, wait time.Duration) error {
	ctx, unlock, ok := s.lockRunOpWithin(ctx, run.ID, wait)
	if !ok {
		return errRunnerLeaseBusy
	}
	defer unlock()
	run, err := heldRead(ctx, func(ctx context.Context) (types.AgentRun, error) { return st.GetRun(ctx, run.ID) })
	if err != nil {
		return err
	}
	if run.Placement != types.PlacementLocal || run.RunnerID == nil {
		return nil
	}
	if _, err := heldRead(ctx, func(ctx context.Context) (time.Time, error) { return s.leaseSendable(ctx, st, run) }); err != nil {
		return err
	}
	var generation uuid.UUID
	switch cur, err := heldRead(ctx, func(ctx context.Context) (store.RunnerExecution, error) { return st.RunnerExecutionOf(ctx, run.ID) }); {
	case err == nil:
		generation = cur.Generation
	case !errors.Is(err, store.ErrNotFound):
		return err
	}
	return s.sendRunnerLease(ctx, st, run, *run.RunnerID, generation)
}

// releaseRunnerLeases re-leases every live run of a runner whose session just became READY. A runner keeps
// its leases' deadlines in memory only, and a run's renewals come from its own proxy, which a lapse stops:
// without this, a runner whose session was replaced while a renewal could not reach it contains the run.
func (s *Server) releaseRunnerLeases(ctx context.Context, runnerID uuid.UUID) {
	st, err := s.runnerExecutionStore()
	if err != nil {
		return
	}
	runs, err := st.ListLiveRunnerRuns(ctx, runnerID)
	if err != nil {
		slog.WarnContext(ctx, "wardynd: listing a runner's live runs to lease them failed", slog.String("runner_id", runnerID.String()), slog.Any("err", err))
		return
	}
	for _, run := range runs {
		if err := s.renewRunnerLease(ctx, run, leaseWait); err != nil {
			slog.WarnContext(ctx, "wardynd: re-leasing a run on its runner's new session failed",
				slog.String("run_id", run.ID.String()), slog.Any("err", err))
		}
	}
}

// renewLeaseAfterEndChange re-sends a run's lease once its end changed, with the end it now has: the
// runner contains a run at the end its lease carries. It runs to completion whatever becomes of the request
// that changed the end, whose write is already committed. A failure is logged, not answered: the end is
// committed and enforced by the organisation itself, a runner that is asleep cannot take a lease, and the
// next renewal (at most 30 minutes away) or the runner's next READY carries the new end.
func (s *Server) renewLeaseAfterEndChange(ctx context.Context, runID uuid.UUID) {
	ctx = context.WithoutCancel(ctx)
	run, err := s.cfg.Store.GetRun(ctx, runID)
	if err == nil {
		err = s.renewRunnerLease(ctx, run, leaseWait)
	}
	if err != nil {
		slog.WarnContext(ctx, "wardynd: re-leasing a run whose end changed failed", slog.String("run_id", runID.String()), slog.Any("err", err))
	}
}

// renewedLeaseRetry is the proxy's own retry gap (renewRetry). A var so tests can shorten it.
var renewedLeaseRetry = time.Minute

// renewedLeaseWindow is how long a deferred lease keeps trying: a token stamp's lapse. A var so tests can
// shorten it.
var renewedLeaseWindow = identity.RunTokenLapseAfter

// leaseDeferral is a run's one pending deferred lease send (deferRenewedLease), kept per run id in
// Server.leaseDeferred so many renewals that meet one held run lock schedule one send. The callback that
// owns it keeps the run's key until it stops for good, and a renewal that finds the key held sets again
// instead of starting a timer of its own.
type leaseDeferral struct {
	deadline time.Time   // when the retries stop: fixed when the deferral is first scheduled
	again    atomic.Bool // a renewal stamped a newer token since the owner's last try began
}

// deferRenewedLease sends the lease of a renewal whose stamp landed while the run's lock was held by another holder. A 200 for
// that renewal never means the lease was delivered: the send is retried every renewedLeaseRetry until it succeeds, the run has
// ended or is kept, the stamp has lapsed, or the deadline passes. The deadline is renewedLeaseWindow (the stamp's lapse,
// identity.RunTokenLapseAfter) after the clock now, read at the renewal; leaseSendable still refuses a lapsed stamp under the
// lock. It bounds when work starts and the work that takes a context: a try that finds it passed does nothing, no timer is armed
// past it, and a running try's store reads and its wait for room on the runner link end at it. One deferral is pending per run: a
// renewal that arrives while one is pending marks it to send once more after its current try, since that try may have read the
// stamp before the renewal wrote the newer one; a stop that finds the mark set schedules a new deferral with a deadline of its
// own. Each try re-reads the run, the stamp and the generation under the run's lock (renewRunnerLeaseHeld), and leaseSendable
// refuses a stamp or end that has passed, so it sends what the organisation holds now. If this process exits before the deferred
// send, the deferral is lost: the runner keeps its last lease, which ends short of the organisation's deadline and never after
// it, until the next renewal, a reconnect of the runner, or an end change sends a newer one.
func (s *Server) deferRenewedLease(runID uuid.UUID) {
	for s.renewedLeaseCtx().Err() == nil {
		v, held := s.leaseDeferred.Load(runID)
		if !held {
			d := &leaseDeferral{deadline: s.cfg.Now().Add(renewedLeaseWindow)}
			if v, held = s.leaseDeferred.LoadOrStore(runID, d); !held {
				s.armRenewedLease(runID, d)
				return
			}
		}
		d := v.(*leaseDeferral)
		d.again.Store(true)
		// If the owner stopped between the load and the mark, its final check may have missed the mark:
		// start over, which finds no key and schedules afresh. If the key is still d, the owner has not
		// deleted it yet and its check after the delete sees the mark.
		if cur, ok := s.leaseDeferred.Load(runID); ok && cur == v {
			return
		}
	}
}

// renewedLeaseCtx is the context a deferred lease send runs under: the process's, not a request's.
func (s *Server) renewedLeaseCtx() context.Context {
	if s.cfg.BaseCtx != nil {
		return s.cfg.BaseCtx
	}
	return context.Background()
}

// armRenewedLease starts the owner's next try of d, renewedLeaseRetry from now or at d's deadline if that
// comes first. Once the process's context is done it arms nothing and clears the key; at the deadline it
// stops the deferral.
func (s *Server) armRenewedLease(runID uuid.UUID, d *leaseDeferral) {
	if s.renewedLeaseCtx().Err() != nil {
		s.leaseDeferred.CompareAndDelete(runID, d)
		return
	}
	wait := min(renewedLeaseRetry, d.deadline.Sub(s.cfg.Now()))
	if wait <= 0 {
		s.endLeaseDeferral(runID, d)
		return
	}
	time.AfterFunc(wait, func() { s.tryDeferredLease(runID, d) })
}

// tryDeferredLease is one try of the owner of d. It keeps the run's key through every reschedule and
// removes it only when it stops for good (endLeaseDeferral).
func (s *Server) tryDeferredLease(runID uuid.UUID, d *leaseDeferral) {
	base := s.renewedLeaseCtx()
	if base.Err() != nil { // shutting down: no successor
		s.leaseDeferred.CompareAndDelete(runID, d)
		return
	}
	if !s.cfg.Now().Before(d.deadline) { // the deadline passed before the timer ran: no work
		s.endLeaseDeferral(runID, d)
		return
	}
	ctx, cancel := context.WithDeadline(base, d.deadline)
	defer cancel()
	d.again.Store(false) // a renewal from here on may postdate the stamp this try reads
	run, err := s.cfg.Store.GetRun(ctx, runID)
	// The state and lost mark are checked here, before the lock, as an early exit; the locked re-read is the guarantee.
	if err == nil && (isTerminalRunState(run.State) || runIsKept(run)) {
		s.endLeaseDeferral(runID, d)
		return
	}
	if err == nil {
		// A send stalled on the wire is not ended by the deadline: the runner link's own keepalive ends it.
		err = s.renewRunnerLease(ctx, run, 0)
	}
	switch {
	case err == nil:
		if s.cfg.Now().Before(d.deadline) && d.again.CompareAndSwap(true, false) {
			s.armRenewedLease(runID, d) // a renewal landed during the send: send once more
			return
		}
	case errors.Is(err, errRunnerLeaseLapsed):
	// Any other failure before the deadline is retried, the lock held or not.
	case s.cfg.Now().Before(d.deadline):
		s.armRenewedLease(runID, d)
		return
	default:
		slog.WarnContext(base, "wardynd: a renewed run's deferred runner lease gave up", slog.String("run_id", runID.String()), slog.Any("err", err))
	}
	s.endLeaseDeferral(runID, d)
}

// endLeaseDeferral removes d's key, then looks once more for a renewal that marked d while it was
// stopping: a mark set before the delete is seen here, and one set after it finds no key and schedules
// afresh (deferRenewedLease). A mark found here starts a new deferral with its own deadline; d's is
// never stretched.
func (s *Server) endLeaseDeferral(runID uuid.UUID, d *leaseDeferral) {
	s.leaseDeferred.CompareAndDelete(runID, d)
	if d.again.Load() && s.renewedLeaseCtx().Err() == nil {
		s.deferRenewedLease(runID)
	}
}

// bindRunnerExecution binds the handle of the Exec or Start that e authorized, from that call's own
// result; an exec-less runtime's empty handle is the main process.
func (s *Server) bindRunnerExecution(ctx context.Context, e runnerExecution, execID string) error {
	if e.generation == uuid.Nil {
		return nil
	}
	st, err := s.runnerExecutionStore()
	if err != nil {
		return err
	}
	// The bind takes the run's lock (up to db.LockWait) and writes under it in one transaction; its caller's context
	// may have no deadline (dispatch detaches it from the request), so the two get one bound past the write's own
	// limit. Its callers answer a bind that fails or is cut as a start that failed, never retried: dispatch stops the
	// sandbox and fails the run, a revive marks the run lost again and stops what it started. A cut bind that
	// commits late binds a run that is ending or lost.
	ctx, cancel := context.WithTimeout(ctx, db.LockWait+heldWriteBound)
	defer cancel()
	return st.BindRunnerExecution(ctx, e.runnerID, e.runID, e.generation, cmp.Or(execID, runner.MainProcessExecID))
}

// dispatchedGeneration is runner runnerID's remote.Options.ExecutionGeneration: the generation the calling
// dispatch or revive bound to its context, still the run's persisted, unattempted intent for this method
// on this runner and this sandbox. Anything else refuses before the call reaches the runner. A BYOI
// selftest checks the task's unattempted Exec intent and binds nothing: it is not that execution.
//
// The task's Exec stamps the run's heartbeat before the run is read, so it never crosses a sweep's end of the run
// (runnerNeverGivenTask): an end that lands first is read here and refuses the Exec, and one that comes later finds a
// heartbeat its claim did not write.
func (s *Server) dispatchedGeneration(ctx context.Context, runnerID uuid.UUID, method, ref string) (uuid.UUID, error) {
	e, ok := ctx.Value(runnerExecutionKey{}).(runnerExecution)
	if !ok || e.runnerID != runnerID || e.operation != method {
		return uuid.Nil, errRunnerExecutionUnbound
	}
	if method == runnerwire.MethodSelftest || method == runnerwire.MethodStageInputs {
		method = runnerwire.MethodExec
	}
	st, err := s.runnerExecutionStore()
	if err != nil {
		return uuid.Nil, err
	}
	cur, err := st.RunnerExecutionOf(ctx, e.runID)
	if err != nil {
		return uuid.Nil, err
	}
	if e.operation == runnerwire.MethodExec {
		if err := st.HeartbeatRunWatcher(ctx, e.runID, s.leaseOwner()); err != nil {
			return uuid.Nil, err
		}
	}
	run, err := st.GetRun(ctx, e.runID)
	if err != nil {
		return uuid.Nil, err
	}
	if e.operation == runnerwire.MethodExec && run.State.IsTerminal() {
		return uuid.Nil, errRunnerExecutionUnbound
	}
	if cur.RunnerID != runnerID || cur.Generation != e.generation || cur.Operation != method || cur.ExecID != "" || run.SandboxRef != ref {
		return uuid.Nil, errRunnerExecutionUnbound
	}
	if e.handed != nil {
		e.handed.Store(true)
	}
	return e.generation, nil
}

// leaseRunOnRunner is dispatch's lease for a run bound to a runner, before its sandbox is asked for: a
// task run is issued its first generation, for the Exec that starts its agent. An interactive run's task is
// its boot seed, which no Exec starts (startAgentsOrIdle), so it is issued none: a generation it never spent
// would refuse every later one, its revive's included. A run on the organisation's own executors is not leased.
func (s *Server) leaseRunOnRunner(ctx context.Context, run types.AgentRun) (runnerExecution, error) {
	if run.RunnerID == nil {
		return runnerExecution{}, nil
	}
	operation := ""
	if run.Task != "" && !run.Interactive {
		operation = runnerwire.MethodExec
	}
	e, err := s.leaseRunnerExecution(ctx, run, uuid.Nil, operation, nil)
	if err != nil {
		return runnerExecution{}, fmt.Errorf("lease the run to its runner: %w", err)
	}
	return e, nil
}

// startRunOnRunner is revive's Start of a stopped agent on a runner: a fresh generation after the run's
// current one, sent in a lease first, carried by the Start, and bound from its result. open runs once the lease's
// checks have passed, outside the owner's slot, and before the generation is written (leaseRunnerExecution). Only a Start that failed before its
// generation was handed to the call, or that the runner answered never started the agent (runner.ErrAgentNotStarted), is
// taken back. Any other is not: it may have reached the runner, and the server cannot tell it from one refused before
// its send, so the generation stays unbound and the run's next Start is refused.
func (s *Server) startRunOnRunner(ctx context.Context, starter runner.SandboxStarter, run types.AgentRun, open func(context.Context) error) error {
	st, err := s.runnerExecutionStore()
	if err != nil {
		return err
	}
	var previous uuid.UUID
	switch cur, err := st.RunnerExecutionOf(ctx, run.ID); {
	case err == nil:
		previous = cur.Generation
	case !errors.Is(err, store.ErrNotFound):
		return err
	}
	e, err := s.leaseRunnerExecution(ctx, run, previous, runnerwire.MethodStart, open)
	if err != nil {
		return err
	}
	e.handed = new(atomic.Bool)
	if err := starter.StartSandbox(e.bind(ctx), run.SandboxRef); err != nil {
		if !e.handed.Load() || errors.Is(err, runner.ErrAgentNotStarted) {
			// dispatchedGeneration never handed the generation to the call (the runner was not connected, the ref
			// is not the run's, or the generation is no longer the run's), or the runner took the attempt back: no
			// agent runs under it, so it is taken back as an unsent lease's is.
			s.retractRunnerExecution(ctx, st, e)
		}
		return err
	}
	return s.bindRunnerExecution(ctx, e, "")
}

// replaceRevivedProxy is revive's proxy replacement. A run on a runner is re-leased first, on the claim's
// fresh token stamp: its runner refuses to replace the proxy of a run whose lease has lapsed.
func (s *Server) replaceRevivedProxy(ctx context.Context, rv runner.ProxyReviver, run types.AgentRun, cfgJSON []byte) error {
	if run.RunnerID == nil {
		return rv.ReplaceProxy(ctx, run.SandboxRef, cfgJSON)
	}
	if err := s.renewRunnerLease(ctx, run, leaseWait); err != nil {
		return err
	}
	return rv.ReplaceProxy(ctx, run.SandboxRef, cfgJSON)
}

// startRevivedAgent starts a revived run's stopped agent: on a runner under a fresh generation.
func (s *Server) startRevivedAgent(ctx context.Context, starter runner.SandboxStarter, run types.AgentRun) error {
	ctx, err := s.recordingOnlyRestart(ctx, run)
	if err != nil {
		return err
	}
	// The started agent's recorder begins a new cast: the stopped agent's seal must not stand for it. On a runner the
	// cast is opened by the lease once the checks that can refuse it before then have passed, so a lease they refuse
	// leaves the seal.
	unseal := func(ctx context.Context) error { return s.unsealRunRecording(ctx, run) }
	if run.RunnerID != nil {
		return s.startRunOnRunner(ctx, starter, run, unseal)
	}
	if err := unseal(ctx); err != nil {
		return err
	}
	return starter.StartSandbox(ctx, run.SandboxRef)
}
