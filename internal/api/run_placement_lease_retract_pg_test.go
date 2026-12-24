// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/remote"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// withoutTable runs fn while table is renamed away, so every statement on it fails.
func (f *runnerLeaseFixture) withoutTable(t *testing.T, table string, fn func()) {
	t.Helper()
	if _, err := f.st.Pool.Exec(f.ctx, `ALTER TABLE `+table+` RENAME TO `+table+`_hidden`); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if _, err := f.st.Pool.Exec(f.ctx, `ALTER TABLE `+table+`_hidden RENAME TO `+table); err != nil {
			t.Fatal(err)
		}
	}()
	fn()
}

// revivable is a RUNNING run on the fixture's runner whose agent was started under a bound G1, with its recording
// sealed at part 3, as a run whose stopped agent's final upload landed.
func (f *runnerLeaseFixture) revivable(t *testing.T) (types.AgentRun, store.RunnerExecution) {
	t.Helper()
	run := f.localRun(t, 0)
	f.running(t, &run, nil)
	f.placed(t, &run)
	if err := sealRecordingAt(f.ctx, f.st, run.ID, 3); err != nil {
		t.Fatal(err)
	}
	return run, f.execution(t, run)
}

// startedOnce checks that a revive's Start went through after the failures before it: a new Start generation bound,
// the recording opened, one start on the runner.
func (f *runnerLeaseFixture) startedOnce(t *testing.T, run types.AgentRun, g1 store.RunnerExecution) {
	t.Helper()
	if err := f.srv.startRevivedAgent(f.ctx, f.srv.cfg.Runner.(runner.SandboxStarter), run); err != nil {
		t.Fatalf("the revive after the failure: %v", err)
	}
	if cur := f.execution(t, run); cur.Generation == g1.Generation || cur.Operation != runnerwire.MethodStart || cur.ExecID != runner.MainProcessExecID {
		t.Fatalf("execution after the revive = %+v, want a new Start generation bound", cur)
	}
	if sealed, err := recordingSealed(f.ctx, f.st, run.ID); err != nil || sealed {
		t.Fatalf("sealed after the revive = %v, %v; want the cast opened", sealed, err)
	}
	if n := f.startCalls(run.ID); n != 1 {
		t.Fatalf("start calls = %d, want 1: %v", n, f.fake.Calls)
	}
}

// A lease that cannot read the run's outage terms, or whose opening of the run's recording fails, writes no execution
// generation and starts nothing. The terms are read among the lease's checks, before the recording is opened: open
// never runs and the seal stays, so the run's output keeps its flushed mark. The recording is opened before the
// generation is written: open sees G1 still the run's, and its own failure is the lease's. The next revive of the
// same run starts its agent.
func TestPG_RunnerLease_FailedLeasePreparationLeavesTheRunStartable(t *testing.T) {
	for _, c := range []struct {
		table string
		opens bool // whether the recording's opening runs before the failure
	}{{"run_outage_terms", false}, {"run_recording_seals", true}} {
		t.Run(c.table, func(t *testing.T) {
			f := newRunnerLeaseFixture(t)
			run, g1 := f.revivable(t)
			opened, openErr := false, error(nil)
			open := func(ctx context.Context) error {
				opened = true
				if cur := f.execution(t, run); cur != g1 {
					t.Errorf("execution when the recording opens = %+v, want G1 %+v: no generation written yet", cur, g1)
				}
				openErr = f.srv.unsealRunRecording(ctx, run)
				return openErr
			}
			var err error
			f.withoutTable(t, c.table, func() {
				_, err = f.srv.leaseRunnerExecution(f.ctx, run, g1.Generation, runnerwire.MethodStart, open)
			})
			if err == nil || !strings.Contains(err.Error(), c.table) {
				t.Fatalf("lease with %s unreadable = %v, want that table's error", c.table, err)
			}
			if opened != c.opens {
				t.Fatalf("recording opened = %v, want %v", opened, c.opens)
			}
			if c.opens && (openErr == nil || !errors.Is(err, openErr)) {
				t.Fatalf("lease = %v, want the opening's own failure %v", err, openErr)
			}
			if cur := f.execution(t, run); cur != g1 {
				t.Fatalf("execution after the failed lease = %+v, want G1 %+v as it was", cur, g1)
			}
			if sealed, err := recordingSealed(f.ctx, f.st, run.ID); err != nil || !sealed {
				t.Fatalf("sealed after the failed lease = %v, %v; want the seal kept", sealed, err)
			}
			if n := f.startCalls(run.ID); n != 0 {
				t.Fatalf("start calls after the failed lease = %d, want 0", n)
			}
			f.startedOnce(t, run, g1)
		})
	}
}

// A lease the generation write would refuse (here the run marked lost again after its revive's claim) is refused by
// the same check read before the recording is opened: open never runs, the seal stays, no lease is sent and nothing
// starts.
func TestPG_RunnerLease_GenerationRefusalIsReadBeforeTheRecordingOpens(t *testing.T) {
	f := newRunnerLeaseFixture(t)
	run, g1 := f.revivable(t)
	if lost, err := f.st.MarkRunLost(f.ctx, run.ID, types.LostReboot, time.Now(), 0); err != nil || !lost {
		t.Fatalf("mark lost = %v, %v", lost, err)
	}
	frames := f.leaseFramesOf(run.ID)
	opened := false
	open := func(ctx context.Context) error {
		opened = true
		return f.srv.unsealRunRecording(ctx, run)
	}
	if _, err := f.srv.leaseRunnerExecution(f.ctx, run, g1.Generation, runnerwire.MethodStart, open); !errors.Is(err, store.ErrRunnerExecutionRefused) {
		t.Fatalf("lease of a run marked lost = %v, want the generation refused", err)
	}
	if opened {
		t.Fatal("the recording was opened for a lease its generation write refuses")
	}
	if sealed, err := recordingSealed(f.ctx, f.st, run.ID); err != nil || !sealed {
		t.Fatalf("sealed after the refused lease = %v, %v; want the seal kept", sealed, err)
	}
	if cur := f.execution(t, run); cur != g1 {
		t.Fatalf("execution after the refused lease = %+v, want G1 %+v as it was", cur, g1)
	}
	if n := f.leaseFramesOf(run.ID) - frames; n != 0 {
		t.Fatalf("%d lease frames sent for the refused lease, want 0", n)
	}
	if n := f.startCalls(run.ID); n != 0 {
		t.Fatalf("start calls after the refused lease = %d, want 0", n)
	}
}

// A revive whose lease could not be sent (a session with no replay room) wrote its generation and then took it back:
// the fresh unbound Start generation is seen while the send waits for room, and once the send has timed out G1 is
// the run's execution again with the recording opened by this attempt, and the next revive, on a session that
// answers, starts the agent.
func TestPG_RunnerLease_ConcurrentUnsentLeaseGenerationIsTakenBack(t *testing.T) {
	f := newRunnerLeaseFixture(t)
	run, g1 := f.revivable(t)
	f.mute(t)
	done := make(chan error, 1)
	go func() { done <- f.srv.startRevivedAgent(f.ctx, f.srv.cfg.Runner.(runner.SandboxStarter), run) }()
	var err error
	returned := false
	for deadline, seen := time.Now().Add(10*time.Second), false; !seen; time.Sleep(10 * time.Millisecond) {
		cur, rerr := f.st.RunnerExecutionOf(f.ctx, run.ID)
		if rerr != nil {
			t.Fatal(rerr)
		}
		seen = cur.Generation != g1.Generation && cur.Operation == runnerwire.MethodStart && cur.ExecID == ""
		select {
		case err = <-done:
			returned = true
			if !seen {
				t.Fatalf("the revive returned (%v) before its fresh generation was seen written; execution %+v", err, cur)
			}
		default:
		}
		if !seen && time.Now().After(deadline) {
			t.Fatalf("no fresh unbound Start generation while the lease waited; execution %+v", cur)
		}
	}
	if !returned {
		err = <-done
	}
	// The send's own bound ran out waiting for replay room: not a busy slot, a refused check or a refused generation.
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("revive over the mute session = %v, want its lease send timed out", err)
	}
	if cur := f.execution(t, run); cur != g1 {
		t.Fatalf("execution after the unsent lease = %+v, want G1 %+v put back", cur, g1)
	}
	if sealed, serr := recordingSealed(f.ctx, f.st, run.ID); serr != nil || sealed {
		t.Fatalf("sealed after the unsent lease = %v, %v; want the cast opened by this attempt", sealed, serr)
	}
	if n := f.startCalls(run.ID); n != 0 {
		t.Fatalf("start calls after the unsent lease = %d, want 0", n)
	}
	// A session that answers again: its READY re-lease reaching the runner shows it, not the mute one, is attached.
	f.disconnect()
	before := f.leaseFramesOf(run.ID)
	f.disconnect = f.connect(t)
	for deadline := time.Now().Add(10 * time.Second); f.leaseFramesOf(run.ID) == before; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the new session never re-leased the run")
		}
	}
	f.startedOnce(t, run, g1)
}

// startFunc is a SandboxStarter made of a func.
type startFunc func(ctx context.Context, ref string) error

func (f startFunc) StartSandbox(ctx context.Context, ref string) error { return f(ctx, ref) }

// A Start that reached the runner and whose answer was lost is not taken back: the server cannot tell it from one
// that never started the agent, so its generation stays unbound and the next revive is refused, before it opens the
// run's recording.
func TestPG_RunnerLease_StartWithAnUnknownOutcomeStaysRefused(t *testing.T) {
	f := newRunnerLeaseFixture(t)
	run, g1 := f.revivable(t)
	starter := f.srv.cfg.Runner.(runner.SandboxStarter)
	lost := errors.New("the start's answer was lost")
	answerLost := startFunc(func(ctx context.Context, ref string) error {
		if err := starter.StartSandbox(ctx, ref); err != nil {
			return err
		}
		return lost
	})
	if err := f.srv.startRevivedAgent(f.ctx, answerLost, run); !errors.Is(err, lost) {
		t.Fatalf("revive with a lost Start = %v, want %v", err, lost)
	}
	g2 := f.execution(t, run)
	if g2.Generation == g1.Generation || g2.Operation != runnerwire.MethodStart || g2.ExecID != "" {
		t.Fatalf("execution after the lost Start = %+v, want its Start generation kept unbound", g2)
	}
	if n := f.startCalls(run.ID); n != 1 {
		t.Fatalf("start calls after the lost Start = %d, want 1", n)
	}
	// That start opened the cast; a seal set since shows whether the refused revive below lifts it.
	if err := sealRecordingAt(f.ctx, f.st, run.ID, 3); err != nil {
		t.Fatal(err)
	}
	if err := f.srv.startRevivedAgent(f.ctx, starter, run); !errors.Is(err, store.ErrRunnerExecutionRefused) {
		t.Fatalf("revive after a Start with an unknown outcome = %v, want store.ErrRunnerExecutionRefused", err)
	}
	if cur := f.execution(t, run); cur != g2 {
		t.Fatalf("execution after the refused revive = %+v, want %+v", cur, g2)
	}
	if sealed, err := recordingSealed(f.ctx, f.st, run.ID); err != nil || !sealed {
		t.Fatalf("sealed after the refused revive = %v, %v; want the seal kept", sealed, err)
	}
	if n := f.startCalls(run.ID); n != 1 {
		t.Fatalf("start calls after the refused revive = %d, want still 1", n)
	}
}

// A runner that goes away after its lease was delivered and before the Start: the substrate refuses the Start before
// it asks for the generation (dispatchedGeneration), so the generation was never handed to a call and nothing carried
// it. It is taken back, and the next revive, once the runner is back, starts the agent.
func TestPG_RunnerLease_StartNeverSentIsTakenBack(t *testing.T) {
	f := newRunnerLeaseFixture(t)
	run, g1 := f.revivable(t)
	starter := f.srv.cfg.Runner.(runner.SandboxStarter)
	away := startFunc(func(ctx context.Context, ref string) error {
		f.disconnect()
		for deadline := time.Now().Add(5 * time.Second); f.srv.runnerEndpoint(f.rn.ID).link.Online(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the runner's session never ended")
			}
		}
		return starter.StartSandbox(ctx, ref)
	})
	if err := f.srv.startRevivedAgent(f.ctx, away, run); err == nil {
		t.Fatal("a Start went through with the runner away")
	}
	if cur := f.execution(t, run); cur != g1 {
		t.Fatalf("execution after the unsent Start = %+v, want G1 %+v put back", cur, g1)
	}
	if n := f.startCalls(run.ID); n != 0 {
		t.Fatalf("start calls after the unsent Start = %d, want 0", n)
	}
	f.disconnect = f.connect(t)
	f.startedOnce(t, run, g1)
}

// A Start the runner answers never started the agent is taken back on both sides: G1 is the run's execution again, its
// runner records no failed change, and the next revive starts the agent once.
func TestPG_RunnerLease_StartRefusedBeforeTheAgentRanIsTakenBack(t *testing.T) {
	f := newRunnerLeaseFixture(t)
	run, g1 := f.revivable(t)
	f.fake.StartErr = fmt.Errorf("%w: a host folder is not where it was", runner.ErrAgentNotStarted)
	if err := f.srv.startRevivedAgent(f.ctx, f.srv.cfg.Runner.(runner.SandboxStarter), run); !errors.Is(err, runner.ErrAgentNotStarted) {
		t.Fatalf("revive = %v, want runner.ErrAgentNotStarted", err)
	}
	if cur := f.execution(t, run); cur != g1 {
		t.Fatalf("execution after the refused Start = %+v, want G1 %+v put back", cur, g1)
	}
	f.fake.StartErr = nil
	f.startedOnce(t, run, g1)
}

// The lease is judged against the clock again after the run's recording is opened, which can take up to a minute,
// with or without peering: a run whose end passed meanwhile is sent no lease and no Start, and G1 stays the run's
// execution.
func TestPG_RunnerLease_EndPassedWhileTheRecordingOpensSendsNoLease(t *testing.T) {
	f := newRunnerLeaseFixture(t)
	run := f.localRun(t, 0)
	end := time.Now().Add(2 * time.Minute)
	f.running(t, &run, &end)
	f.placed(t, &run)
	g1 := f.execution(t, run)
	frames := f.leaseFramesOf(run.ID)
	open := func(context.Context) error {
		f.skew.Store(int64(3 * time.Minute)) // the opening outlasts the run's end on the server's clock
		return nil
	}
	err := f.srv.startRunOnRunner(f.ctx, f.srv.cfg.Runner.(runner.SandboxStarter), run, open)
	f.skew.Store(0)
	if !errors.Is(err, errRunnerLeaseEnded) {
		t.Fatalf("revive Start past the run's end = %v, want errRunnerLeaseEnded", err)
	}
	if n := f.leaseFramesOf(run.ID) - frames; n != 0 {
		t.Fatalf("%d lease frame(s) reached the runner past the run's end, want 0", n)
	}
	if n := f.startCalls(run.ID); n != 0 {
		t.Fatalf("start calls past the run's end = %d, want 0", n)
	}
	if cur := f.execution(t, run); cur != g1 {
		t.Fatalf("execution after the refused lease = %+v, want G1 %+v as it was", cur, g1)
	}
}

// leaseSendWaiters is how many senders hold or wait for the run's lease-send turn on the fixture's server.
func (f *runnerLeaseFixture) leaseSendWaiters(run uuid.UUID) int {
	rs := &f.srv.runnerStreams
	rs.subsMu.Lock()
	defer rs.subsMu.Unlock()
	if t, ok := rs.leaseSends[run]; ok {
		return t.n
	}
	return 0
}

// A holder's answer to a peer's lease that is held up after its checks, while its sender gives up waiting and takes
// the generation back, is refused when it gets the run's lease-send turn: it never lands after the run's newer
// lease. The retry that follows on the same session leases and starts the agent under a new generation.
func TestPG_RunnerLease_ConcurrentDelayedHolderLeaseAfterATakeBackIsRefused(t *testing.T) {
	f := newRunnerLeaseFixture(t)
	run, g1 := f.revivable(t)
	// The peer's generation, written before it asked this holder to send its lease.
	g2 := uuid.New()
	if _, err := f.st.BeginRunnerExecution(f.ctx, f.rn.ID, run.ID, g1.Generation, g2, runnerwire.MethodStart); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(peerLeaseArgs{RunID: run.ID, Generation: g2})
	if err != nil {
		t.Fatal(err)
	}
	// A send in the run's turn holds the answer up once it has passed its checks.
	release, err := f.srv.takeRunLeaseSend(f.ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	answered := make(chan error, 1)
	go func() {
		_, err := f.srv.peerHolderAnswer(f.rn.ID, remote.PeerMethodLease)(f.ctx, raw)
		answered <- err
	}()
	for deadline := time.Now().Add(10 * time.Second); f.leaseSendWaiters(run.ID) < 2; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			release()
			t.Fatal("the holder's answer never waited for the run's lease-send turn")
		}
	}
	// Its sender gave up waiting for the answer and took the generation back.
	if err := f.st.RetractRunnerExecution(f.ctx, f.rn.ID, run.ID, g2, g1); err != nil {
		release()
		t.Fatal(err)
	}
	release()
	if err := <-answered; !errors.Is(err, store.ErrRunnerExecutionRefused) {
		t.Fatalf("the held-up answer = %v, want its generation refused", err)
	}
	f.startedOnce(t, run, g1)
	f.leaseMu.Lock()
	defer f.leaseMu.Unlock()
	for _, l := range f.leaseFrames {
		if l.RunID == run.ID && l.ExecutionGeneration == g2 {
			t.Fatal("the runner was sent the taken-back generation's lease")
		}
	}
}

// lastLeaseOf is the last LEASE frame the runner received for run, once more than seen of them have arrived.
func (f *runnerLeaseFixture) lastLeaseOf(t *testing.T, run uuid.UUID, seen int) runnerwire.Lease {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); f.leaseFramesOf(run) <= seen; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the lease never reached the runner")
		}
	}
	f.leaseMu.Lock()
	defer f.leaseMu.Unlock()
	var last runnerwire.Lease
	for _, l := range f.leaseFrames {
		if l.RunID == run {
			last = l
		}
	}
	return last
}

// A lease held up with an old copy of the run (a holder's answer that read the run before a local extension of its
// end went out under the same generation) is formed in the run's lease-send turn from the run as it stands then: the
// runner is left with the extended end, not the old one.
func TestPG_RunnerLease_HeldUpLeaseCarriesTheEndAsItStandsInItsTurn(t *testing.T) {
	f := newRunnerLeaseFixture(t)
	run := f.localRun(t, 0)
	f.running(t, &run, nil)
	e := f.placed(t, &run)
	if _, err := f.st.Pool.Exec(f.ctx, "UPDATE agent_runs SET ends_at = now() + interval '1 hour', lifetime_cap_at = now() + interval '3 hours' WHERE id = $1", run.ID); err != nil {
		t.Fatal(err)
	}
	old, err := f.st.GetRun(f.ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.st.Pool.Exec(f.ctx, "UPDATE agent_runs SET ends_at = now() + interval '2 hours' WHERE id = $1", run.ID); err != nil {
		t.Fatal(err)
	}
	extended, err := f.st.GetRun(f.ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	// The local extension's lease goes out and is taken first.
	if err := f.srv.renewRunnerLease(f.ctx, extended, leaseWait); err != nil {
		t.Fatal(err)
	}
	if got := f.leaseEnd(run.ID, *extended.EndsAt); !got.Equal(*extended.EndsAt) {
		t.Fatalf("the runner's end after the extension = %v, want %v", got, *extended.EndsAt)
	}
	seen := f.leaseFramesOf(run.ID)
	// The held-up lease, of the same generation, from the copy read before the extension.
	if err := f.srv.sendRunnerLeaseHere(f.ctx, f.st, old, *old.RunnerID, e.generation); err != nil {
		t.Fatal(err)
	}
	if last := f.lastLeaseOf(t, run.ID, seen); !last.EndsAt.Equal(*extended.EndsAt) || last.ExecutionGeneration != e.generation {
		t.Fatalf("the held-up lease carried end %v generation %v, want the extended %v (not %v) and %v",
			last.EndsAt, last.ExecutionGeneration, *extended.EndsAt, *old.EndsAt, e.generation)
	}
}

// A holder's answer to a peer's lease with no generation is sent unless the run has a generation on this runner
// still waiting for its Start or Exec: none, a bound one, or a waiting one on another runner (a move's source) let
// it through.
func TestPG_RunnerLease_HolderLeaseWithNoGenerationIsRefusedOnlyOverAWaitingOne(t *testing.T) {
	for _, c := range []struct {
		name string
		edit string // the run's execution row as the answer finds it, from G1 bound; $2, when named, is another runner
		sent bool
	}{
		{"no_row", "DELETE FROM runner_executions WHERE run_id = $1", true},
		{"bound", "", true},
		{"unbound_here", "UPDATE runner_executions SET exec_id = '' WHERE run_id = $1", false},
		{"unbound_on_another_runner", "UPDATE runner_executions SET exec_id = '', runner_id = $2 WHERE run_id = $1", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newRunnerLeaseFixture(t)
			run := f.localRun(t, 0)
			f.running(t, &run, nil)
			f.placed(t, &run)
			if c.edit != "" {
				args := []any{run.ID}
				if strings.Contains(c.edit, "$2") {
					other, _ := registeredLeaseRunner(t, f.ctx, f.st)
					args = append(args, other.ID)
				}
				if _, err := f.st.Pool.Exec(f.ctx, c.edit, args...); err != nil {
					t.Fatal(err)
				}
			}
			raw, err := json.Marshal(peerLeaseArgs{RunID: run.ID})
			if err != nil {
				t.Fatal(err)
			}
			seen := f.leaseFramesOf(run.ID)
			_, err = f.srv.peerHolderAnswer(f.rn.ID, remote.PeerMethodLease)(f.ctx, raw)
			if !c.sent {
				if !errors.Is(err, store.ErrRunnerExecutionRefused) {
					t.Fatalf("answer = %v, want refused", err)
				}
				if n := f.leaseFramesOf(run.ID) - seen; n != 0 {
					t.Fatalf("%d lease frames sent for the refused answer, want 0", n)
				}
				return
			}
			if err != nil {
				t.Fatalf("answer = %v, want sent", err)
			}
			if last := f.lastLeaseOf(t, run.ID, seen); last.ExecutionGeneration != uuid.Nil {
				t.Fatalf("the lease carried generation %v, want none", last.ExecutionGeneration)
			}
		})
	}
}

// An older holder's refusal of a lease past its run's end, sent with the message as it read before, still reaches the
// caller as errRunnerLeaseEnded.
func TestRunnerLease_HolderLeaseErrMapsTheEarlierEndedMessage(t *testing.T) {
	if err := holderLeaseErr(&runnerwire.Error{Message: "the run's end passed before its lease reached its runner"}); !errors.Is(err, errRunnerLeaseEnded) {
		t.Fatalf("holderLeaseErr(earlier message) = %v, want errRunnerLeaseEnded", err)
	}
	if err := holderLeaseErr(&runnerwire.Error{Message: errRunnerLeaseEnded.Error()}); !errors.Is(err, errRunnerLeaseEnded) {
		t.Fatalf("holderLeaseErr(current message) = %v, want errRunnerLeaseEnded", err)
	}
}
