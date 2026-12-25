// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// pauseCallLog is the order of the store and runtime calls a pause makes, shared by stopStore and stopRunner.
type pauseCallLog struct {
	mu    sync.Mutex
	calls []string
}

func (l *pauseCallLog) add(c string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.calls = append(l.calls, c)
}

func (l *pauseCallLog) snapshot() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.calls)
}

// has reports whether c was called.
func (l *pauseCallLog) has(c string) bool { return slices.Contains(l.snapshot(), c) }

// stopStore is reviveStore plus store.RunPauser, store.PauseSettler, and store.RunStopPauser,
// with PG's conditions on the one row. owedAt is the row's agent_stopped_at.
type stopStore struct {
	*reviveStore
	log     *pauseCallLog
	owedAt  *time.Time
	settles map[uuid.UUID]time.Time
}

var (
	_ store.RunPauser     = (*stopStore)(nil)
	_ store.PauseSettler  = (*stopStore)(nil)
	_ store.RunStopPauser = (*stopStore)(nil)
)

func microNow() time.Time { return time.Now().UTC().Truncate(time.Microsecond) }

func samePausedAt(a, b *time.Time) bool { return (a == nil) == (b == nil) && (a == nil || a.Equal(*b)) }

func (s *stopStore) ListPauseCandidates(ctx context.Context) ([]store.PauseCandidate, time.Time, error) {
	run, _ := s.GetRun(ctx, s.run.ID)
	if run.State != types.RunRunning || run.LostAt != nil {
		return nil, time.Time{}, nil
	}
	return []store.PauseCandidate{{Run: run}}, time.Time{}, nil
}

func (s *stopStore) StampRunActive(context.Context, uuid.UUID) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.run.PausedAt != nil, nil
}

func (s *stopStore) MarkRunPaused(_ context.Context, _ uuid.UUID, reason types.PauseReason, _ *time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !reason.Automatic() || s.state != types.RunRunning || s.run.LostAt != nil || s.run.PausedAt != nil {
		return false, nil
	}
	now := microNow()
	s.run.PausedAt, s.run.PausedReason = &now, reason
	return true, nil
}

func (s *stopStore) ClearRunPaused(context.Context, uuid.UUID) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	was := s.run.PausedAt != nil
	s.run.PausedAt, s.run.PausedReason = nil, ""
	return was, nil
}

func (s *stopStore) RunHasOpenRequest(context.Context, uuid.UUID) (bool, error) { return false, nil }

func (s *stopStore) NotePauseSettle(_ context.Context, id uuid.UUID, after time.Duration) (time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	due := time.Now().Add(after)
	if cur, ok := s.settles[id]; ok && !cur.Before(due) {
		due = cur.Add(time.Microsecond) // as PG moves a held record
	}
	s.settles[id] = due
	return due, nil
}

func (s *stopStore) ExtendPauseSettle(_ context.Context, id uuid.UUID, due time.Time, after time.Duration) (time.Time, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur, ok := s.settles[id]; !ok || !cur.Equal(due) {
		return time.Time{}, false, nil
	}
	if moved := time.Now().Add(after); moved.After(due) {
		due = moved
	}
	s.settles[id] = due
	return due, true, nil
}

func (s *stopStore) NotePauseIntent(_ context.Context, id uuid.UUID, after time.Duration) (time.Time, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if due, ok := s.settles[id]; ok {
		if due = due.Add(time.Microsecond); due.Before(time.Now().Add(after)) {
			due = time.Now().Add(after)
		}
		s.settles[id] = due // as PG moves a held record
		return due, false, nil
	}
	due := time.Now().Add(after)
	s.settles[id] = due
	s.log.add("intent")
	return due, true, nil
}

func (s *stopStore) PauseSettleFor(_ context.Context, id uuid.UUID) (time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.settles[id], nil
}

func (s *stopStore) DuePauseSettles(_ context.Context, _ time.Duration) ([]store.PauseSettle, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []store.PauseSettle
	for id, due := range s.settles {
		out = append(out, store.PauseSettle{RunID: id, DueAt: due, Last: true})
	}
	return out, nil
}

func (s *stopStore) ClearPauseSettle(_ context.Context, id uuid.UUID, due time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cur, ok := s.settles[id]; ok && cur.Equal(due) {
		delete(s.settles, id)
		s.log.add("clear-intent")
	}
	return nil
}

func (s *stopStore) owing() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.settles) > 0
}

func (s *stopStore) MarkRunPausedBy(_ context.Context, _ uuid.UUID, reason types.PauseReason, from *time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if reason != types.PauseManual && reason != types.PauseStopped {
		return false, errors.New("unknown reason")
	}
	if s.state != types.RunRunning || s.run.LostAt != nil || !samePausedAt(s.run.PausedAt, from) {
		return false, nil
	}
	now := microNow()
	s.run.PausedAt, s.run.PausedReason = &now, reason
	if reason == types.PauseStopped {
		s.owedAt = &now
	}
	s.log.add("mark:" + string(reason))
	return true, nil
}

func (s *stopStore) ClearRunPausedAt(_ context.Context, _ uuid.UUID, at time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.run.PausedAt == nil || !s.run.PausedAt.Equal(at) {
		return false, nil
	}
	s.run.PausedAt, s.run.PausedReason = nil, ""
	s.log.add("clear")
	return true, nil
}

func (s *stopStore) MarkRunResuming(_ context.Context, _ uuid.UUID, from time.Time, ttl time.Duration) (time.Time, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := microNow()
	if s.state != types.RunRunning || s.run.LostAt != nil || s.run.PausedAt == nil || !s.run.PausedAt.Equal(from) ||
		!(s.run.PausedReason == types.PauseStopped || (s.run.PausedReason == types.PauseResuming && from.Before(now.Add(-ttl)))) {
		return time.Time{}, false, nil
	}
	at := now
	if !at.After(from) {
		at = from.Add(time.Microsecond)
	}
	s.run.PausedAt, s.run.PausedReason = &at, types.PauseResuming
	s.log.add("resuming")
	return at, true, nil
}

func (s *stopStore) ReleaseRunResuming(_ context.Context, _ uuid.UUID, at time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.run.PausedReason != types.PauseResuming || s.run.PausedAt == nil || !s.run.PausedAt.Equal(at) {
		return false, nil
	}
	s.run.PausedReason = types.PauseStopped
	s.log.add("release")
	return true, nil
}

func (s *stopStore) ListStaleResumingRuns(_ context.Context, ttl time.Duration) ([]store.StaleResuming, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.state != types.RunRunning || s.run.LostAt != nil || s.run.PausedReason != types.PauseResuming ||
		s.owedAt != nil || !s.run.PausedAt.Before(time.Now().Add(-ttl)) {
		return nil, nil
	}
	return []store.StaleResuming{{ID: s.run.ID, PausedAt: *s.run.PausedAt}}, nil
}

func (s *stopStore) RunAgentStartOwedAt(context.Context, uuid.UUID) (*time.Time, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.owedAt == nil {
		return nil, nil
	}
	at := *s.owedAt
	return &at, nil
}

func (s *stopStore) RunAgentStopped(context.Context, uuid.UUID) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.owedAt != nil, nil
}

func (s *stopStore) ClearRunAgentStartOwed(_ context.Context, _ uuid.UUID, _ int, at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.owedAt != nil && s.owedAt.Equal(at) {
		s.owedAt = nil
	}
	return nil
}

// row is the run's pause and whether its agent's start is owed.
func (s *stopStore) row() (*time.Time, types.PauseReason, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.run.PausedAt, s.run.PausedReason, s.owedAt != nil
}

// setRow puts the run at a pause, with its agent's start owed or not.
func (s *stopStore) setRow(at *time.Time, reason types.PauseReason, owed bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.run.PausedAt, s.run.PausedReason = at, reason
	s.owedAt = nil
	if owed {
		now := microNow()
		s.owedAt = &now
	}
}

// stopRunner is startingRunner that can freeze, end and exec, logging each call. A start lands the owed start
// (store.PG's revive clears agent_stopped_at once its start lands).
type stopRunner struct {
	*startingRunner
	st       *stopStore
	log      *pauseCallLog
	freeze   map[types.ConfinementClass]bool
	freezeOK bool   // FreezeSandbox succeeds; false answers runner.ErrFreezeUnsupported
	endErr   error  // EndSandbox's answer
	execHang bool   // every exec waits for its context
	flushOut string // the stop flush's output; "" is flushedMark
	syncCode int    // the freeze flush's sync exit code
	pid1     string // /proc/1/cmdline; "" is the interactive idle
	onStart  func()
}

func (r *stopRunner) Capabilities(ctx context.Context) (runner.Capabilities, error) {
	caps, err := r.startingRunner.Capabilities(ctx)
	caps.Freeze = r.freeze
	return caps, err
}

func (r *stopRunner) FreezeSandbox(context.Context, string) error {
	if !r.freezeOK {
		r.log.add("freeze-refused")
		return runner.ErrFreezeUnsupported
	}
	r.log.add("freeze")
	return nil
}

func (r *stopRunner) ThawSandbox(context.Context, string) error {
	r.log.add("thaw")
	return nil
}

func (r *stopRunner) EndSandbox(context.Context, string) error {
	r.log.add("end")
	return r.endErr
}

func (r *stopRunner) StartSandbox(ctx context.Context, ref string) error {
	r.log.add("start")
	if r.onStart != nil {
		r.onStart()
	}
	if err := r.startingRunner.StartSandbox(ctx, ref); err != nil {
		return err
	}
	r.st.mu.Lock()
	r.st.owedAt = nil
	r.st.mu.Unlock()
	return nil
}

func (r *stopRunner) ReplaceProxy(ctx context.Context, ref string, cfg []byte) error {
	_, reason, _ := r.st.row()
	r.log.add("replace:" + string(reason))
	return r.startingRunner.ReplaceProxy(ctx, ref, cfg)
}

func (r *stopRunner) ExecStream(ctx context.Context, _ string, spec runner.ExecSpec) (*runner.ExecSession, error) {
	out := ""
	switch {
	case spec.Argv[0] == "cat":
		out = r.pid1
		if out == "" {
			out = "bash\x00/usr/local/bin/agent-run\x00--idle\x00"
		}
	case spec.Argv[0] == "sync":
		r.log.add("flush:sync")
	default:
		r.log.add("flush:stop")
		out = r.flushOut
		if out == "" {
			out = flushedMark + "\n"
		}
	}
	wait := func() (int, error) { return 0, nil }
	if spec.Argv[0] == "sync" && r.syncCode != 0 {
		wait = func() (int, error) { return r.syncCode, nil }
	}
	if r.execHang && spec.Argv[0] != "cat" {
		wait = func() (int, error) { <-ctx.Done(); return -1, ctx.Err() }
	}
	return &runner.ExecSession{Stdout: strings.NewReader(out), Wait: wait}, nil
}

// stopFixture is newReviveFixture's run live and interactive, on a runtime that can freeze CC1, end, start and exec.
type stopFixture struct {
	*reviveFixture
	ss  *stopStore
	sr  *stopRunner
	log *pauseCallLog
}

func newStopFixture(t *testing.T) *stopFixture {
	t.Helper()
	f := newReviveFixture(t)
	f.st.run.LostAt, f.st.run.LostReason = nil, ""
	f.st.run.Interactive = true
	f.ls.lapsed = false
	f.run = f.st.run
	log := &pauseCallLog{}
	ss := &stopStore{reviveStore: f.rs, log: log, settles: map[uuid.UUID]time.Time{}}
	sr := &stopRunner{startingRunner: &startingRunner{reviveRunner: f.rr}, st: ss, log: log,
		freeze: map[types.ConfinementClass]bool{types.CC1: true}, freezeOK: true}
	f.srv.cfg.Store, f.srv.cfg.Runner = ss, sr
	return &stopFixture{reviveFixture: f, ss: ss, sr: sr, log: log}
}

func (f *stopFixture) post(t *testing.T, op, body string) *httptest.ResponseRecorder {
	t.Helper()
	return do(t, f.srv, http.MethodPost, "/api/v1/runs/"+f.run.ID.String()+"/"+op, adminToken, body)
}

// stop pauses the run with its agent stopped and checks it landed.
func (f *stopFixture) stop(t *testing.T) {
	t.Helper()
	if w := f.post(t, "pause", `{"stop":true}`); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"method":"stop"`) {
		t.Fatalf("pause --stop = %d %s, want 200 method stop", w.Code, w.Body.String())
	}
	if _, reason, owed := f.ss.row(); reason != types.PauseStopped || !owed {
		t.Fatalf("after the stop: reason %q owed %v, want stopped with its start owed", reason, owed)
	}
}

// indexOf is where c sits in calls, -1 when absent.
func indexOf(calls []string, c string) int { return slices.Index(calls, c) }

// TestPauseStop_CrashAtEachStepConverges: the stop's order is intent, mark, flush, end, clear. A crash before the mark
// signalled nothing; a crash after it leaves a stopped row whose record settle converges by an end.
func TestPauseStop_CrashAtEachStepConverges(t *testing.T) {
	f := newStopFixture(t)
	f.stop(t)
	calls := f.log.snapshot()
	order := []string{"intent", "mark:stopped", "flush:stop", "end", "clear-intent"}
	for i := 1; i < len(order); i++ {
		if a, b := indexOf(calls, order[i-1]), indexOf(calls, order[i]); a < 0 || b < 0 || a > b {
			t.Fatalf("calls %v: want %v in order", calls, order)
		}
	}
	if ev := f.audit.eventsFor(f.run.ID, "run.pause"); len(ev) != 1 || leaseAuditData(t, ev[0])["method"] != "stop" ||
		leaseAuditData(t, ev[0])["flush"] != flushOK {
		t.Fatalf("run.pause rows %+v, want one stop with flush ok", ev)
	}

	// A crash after the mark: the row is stopped, its record held. Settle ends the sandbox, never freezes it.
	g := newStopFixture(t)
	at := microNow()
	g.ss.setRow(&at, types.PauseStopped, true)
	g.ss.settles[g.run.ID] = time.Now().Add(-time.Hour)
	if !g.srv.settlePause(context.Background(), g.sr, g.run.ID) {
		t.Fatal("settle of a stopped row after a crash did not settle")
	}
	if calls := g.log.snapshot(); !slices.Contains(calls, "end") || slices.Contains(calls, "freeze") {
		t.Fatalf("settle calls %v, want an end and no freeze", calls)
	}
}

// TestPauseStop_EndUnsupportedKeepsStoppedMark: an end the runtime cannot make keeps the stopped mark and the owed
// start, clears the record, answers 409 saying the agent stopped, and Resume then starts it.
func TestPauseStop_EndUnsupportedKeepsStoppedMark(t *testing.T) {
	f := newStopFixture(t)
	f.sr.endErr = runner.ErrEndUnsupported
	w := f.post(t, "pause", `{"stop":true}`)
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), reasonRunPauseUnsupported) || !strings.Contains(w.Body.String(), "has stopped") {
		t.Fatalf("pause = %d %s, want 409 run_pause_unsupported saying the agent stopped", w.Code, w.Body.String())
	}
	if _, reason, owed := f.ss.row(); reason != types.PauseStopped || !owed || f.ss.owing() {
		t.Fatalf("row %q owed %v record %v, want stopped, owed, no record", reason, owed, f.ss.owing())
	}
	if ev := f.audit.eventsFor(f.run.ID, "run.pause"); len(ev) != 1 || ev[0].Outcome != "failure" ||
		leaseAuditData(t, ev[0])["error"] != "end_unsupported_after_flush" {
		t.Fatalf("run.pause rows %+v, want one end_unsupported_after_flush failure", ev)
	}
	f.sr.endErr = nil
	if w := f.post(t, "resume", ""); w.Code != http.StatusOK {
		t.Fatalf("resume = %d %s, want 200", w.Code, w.Body.String())
	}
	if _, reason, owed := f.ss.row(); reason != "" || owed || len(f.sr.starts()) != 1 {
		t.Fatalf("after resume: reason %q owed %v starts %v, want cleared with one start", reason, owed, f.sr.starts())
	}
}

// TestPauseStop_EndUnsupportedCrashThenResume: a record a crash left after the mark on a runtime that cannot end the
// sandbox settles once the flush run again confirms the agent's exit, and the next Resume succeeds.
func TestPauseStop_EndUnsupportedCrashThenResume(t *testing.T) {
	f := newStopFixture(t)
	f.sr.endErr = runner.ErrEndUnsupported
	at := microNow()
	f.ss.setRow(&at, types.PauseStopped, true)
	f.ss.settles[f.run.ID] = time.Now().Add(time.Hour)
	if w := f.post(t, "resume", ""); w.Code != http.StatusOK {
		t.Fatalf("resume = %d %s, want 200: the flush confirms the exit the end could not", w.Code, w.Body.String())
	}
	if len(f.sr.starts()) != 1 {
		t.Fatalf("starts %v, want one", f.sr.starts())
	}
}

// TestPauseStop_WatcherLeavesStoppedRun: the live watcher never loses a stopped or resuming pause whose agent is
// stopped: its exit is the pause.
func TestPauseStop_WatcherLeavesStoppedRun(t *testing.T) {
	for _, reason := range []types.PauseReason{types.PauseStopped, types.PauseResuming} {
		f := newStopFixture(t)
		at := microNow()
		f.ss.setRow(&at, reason, true)
		run, _ := f.ss.GetRun(context.Background(), f.run.ID)
		code := 137
		if !f.srv.keepRebootedRun(context.Background(), run, runner.Status{State: types.RunStopped, ExitCode: &code}) {
			t.Fatalf("%s: keepRebootedRun = false, want the watcher to leave the run", reason)
		}
		if lostAt, _ := f.st.lost(); lostAt != nil {
			t.Fatalf("%s: run lost at %v, want kept running and paused", reason, lostAt)
		}
	}
}

// TestPauseStop_WatcherTakesBackStartedAgent: a stopped pause whose agent was started again is watched as before.
func TestPauseStop_WatcherTakesBackStartedAgent(t *testing.T) {
	f := newStopFixture(t)
	at := microNow()
	f.ss.setRow(&at, types.PauseResuming, false)
	run, _ := f.ss.GetRun(context.Background(), f.run.ID)
	code := 137
	f.srv.keepRebootedRun(context.Background(), run, runner.Status{State: types.RunStopped, ExitCode: &code})
	if lostAt, reason := f.st.lost(); lostAt == nil || reason != types.LostReboot {
		t.Fatalf("lost = %v %q, want the exited agent lost to a reboot", lostAt, reason)
	}
}

// TestPauseStop_WatcherRereadsUnderLock: a stop that lands between the watcher's read and its lock is not lost.
func TestPauseStop_WatcherRereadsUnderLock(t *testing.T) {
	f := newStopFixture(t)
	stale, _ := f.ss.GetRun(context.Background(), f.run.ID) // read before the pause
	at := microNow()
	f.ss.setRow(&at, types.PauseStopped, true)
	code := 137
	if !f.srv.keepRebootedRun(context.Background(), stale, runner.Status{State: types.RunStopped, ExitCode: &code}) {
		t.Fatal("keepRebootedRun on a stale unpaused row = false, want the fresh stopped row to hold the run")
	}
	if lostAt, _ := f.st.lost(); lostAt != nil {
		t.Fatalf("run lost at %v, want kept", lostAt)
	}
}

// TestPauseStop_KillWins: a pause that reaches a run a kill ended finds it not running and touches nothing.
func TestPauseStop_KillWins(t *testing.T) {
	for _, stop := range []bool{false, true} {
		f := newStopFixture(t)
		f.st.mu.Lock()
		f.st.state = types.RunKilled
		f.st.mu.Unlock()
		run, _ := f.ss.GetRun(context.Background(), f.run.ID)
		_, err := f.srv.pausePerson(context.Background(), run, types.ActorHuman, pauseOwner, stop)
		var refused *errResumeRefused
		if !errors.As(err, &refused) || refused.ref.reason != reasonRunPauseNotRunning {
			t.Fatalf("stop=%v: pause of a killed run = %v, want run_pause_not_running", stop, err)
		}
		if calls := f.log.snapshot(); len(calls) != 0 {
			t.Fatalf("stop=%v: calls %v, want none", stop, calls)
		}
	}
	// A stopped pause the kill ended: the store refuses the mark, so a pause converts nothing.
	f := newStopFixture(t)
	at := microNow()
	f.ss.setRow(&at, types.PauseManual, false)
	f.st.mu.Lock()
	f.st.state = types.RunKilled
	f.st.mu.Unlock()
	if ok, _ := f.ss.MarkRunPausedBy(context.Background(), f.run.ID, types.PauseStopped, &at); ok {
		t.Fatal("a killed run's pause was converted")
	}
}

// TestResumeStopped_MarksResumingBeforeRevive: Resume settles, marks the row resuming at a strictly later generation
// before the revive's first runtime call, rebuilds the proxy under it, starts the agent and clears.
func TestResumeStopped_MarksResumingBeforeRevive(t *testing.T) {
	f := newStopFixture(t)
	f.stop(t)
	before, _, _ := f.ss.row()
	gen := before.UnixMicro()
	if w := f.post(t, "resume", ""); w.Code != http.StatusOK {
		t.Fatalf("resume = %d %s, want 200", w.Code, w.Body.String())
	}
	calls := f.log.snapshot()
	r, rep, st := indexOf(calls, "resuming"), indexOf(calls, "replace:"+string(types.PauseResuming)), indexOf(calls, "start")
	if r < 0 || rep < 0 || st < 0 || r > rep || rep > st {
		t.Fatalf("calls %v: want resuming, then the replace under a resuming row, then the start", calls)
	}
	if at, reason, owed := f.ss.row(); at != nil || reason != "" || owed {
		t.Fatalf("after resume: %v %q owed %v, want cleared", at, reason, owed)
	}
	ev := f.audit.eventsFor(f.run.ID, "run.resume")
	if len(ev) != 1 || leaseAuditData(t, ev[0])["method"] != "stop" {
		t.Fatalf("run.resume rows %+v, want one with method stop", ev)
	}
	if gen == 0 {
		t.Fatal("the stop left no generation")
	}
}

// TestResumeStopped_RevivesAndFencesOnGen: the revive mints a fresh token, and the clear is fenced on the claim's
// generation, not the stop's.
func TestResumeStopped_RevivesAndFencesOnGen(t *testing.T) {
	f := newStopFixture(t)
	f.stop(t)
	stopAt, _, _ := f.ss.row()
	if w := f.post(t, "resume", ""); w.Code != http.StatusOK {
		t.Fatalf("resume = %d %s", w.Code, w.Body.String())
	}
	if cfg := f.newConfig(t); cfg.RunToken == "old-token" {
		t.Fatal("the resumed run's proxy kept the old token")
	}
	// A clear fenced on the stop's generation no longer applies to a later pause.
	later := stopAt.Add(time.Second)
	f.ss.setRow(&later, types.PauseStopped, true)
	if ok, _ := f.ss.ClearRunPausedAt(context.Background(), f.run.ID, *stopAt); ok {
		t.Fatal("a clear fenced on an older generation applied")
	}
}

// TestResumeStoppedOn_RefusesMovedGen: the destination start refuses a generation the row has moved past, a resuming
// row, and another sandbox.
func TestResumeStoppedOn_RefusesMovedGen(t *testing.T) {
	f := newStopFixture(t)
	at := microNow()
	f.ss.setRow(&at, types.PauseStopped, true)
	run, _ := f.ss.GetRun(context.Background(), f.run.ID)
	ctx := context.Background()
	for name, call := range map[string]func() error{
		"older gen":     func() error { return f.srv.resumeStoppedOn(ctx, run, run.SandboxRef, pauseGen(run)-1) },
		"other sandbox": func() error { return f.srv.resumeStoppedOn(ctx, run, "other", pauseGen(run)) },
	} {
		if err := call(); !errors.Is(err, errPauseGenMoved) {
			t.Fatalf("%s: %v, want errPauseGenMoved", name, err)
		}
	}
	f.ss.setRow(&at, types.PauseResuming, true)
	if err := f.srv.resumeStoppedOn(ctx, run, run.SandboxRef, pauseGen(run)); !errors.Is(err, errPauseGenMoved) {
		t.Fatalf("resuming row: %v, want errPauseGenMoved", err)
	}
	if calls := f.log.snapshot(); slices.Contains(calls, "start") {
		t.Fatalf("calls %v, want no start", calls)
	}
}

// TestResumeStoppedOn_StartsOnlyWhenOwed: the destination start starts the agent only while its start is owed.
func TestResumeStoppedOn_StartsOnlyWhenOwed(t *testing.T) {
	for _, owed := range []bool{true, false} {
		f := newStopFixture(t)
		at := microNow()
		f.ss.setRow(&at, types.PauseStopped, owed)
		run, _ := f.ss.GetRun(context.Background(), f.run.ID)
		if err := f.srv.resumeStoppedOn(context.Background(), run, run.SandboxRef, pauseGen(run)); err != nil {
			t.Fatalf("owed=%v: %v", owed, err)
		}
		if starts := len(f.sr.starts()); (starts == 1) != owed {
			t.Fatalf("owed=%v: %d starts", owed, starts)
		}
		if at, _, stillOwed := f.ss.row(); at != nil || stillOwed {
			t.Fatalf("owed=%v: row %v owed %v, want cleared", owed, at, stillOwed)
		}
	}
}

// TestResumeStopped_SettlesOwedRecordFirst: Resume settles an owed record before its revive, so settle never ends
// the sandbox the Resume starts.
func TestResumeStopped_SettlesOwedRecordFirst(t *testing.T) {
	f := newStopFixture(t)
	at := microNow()
	f.ss.setRow(&at, types.PauseStopped, true)
	f.ss.settles[f.run.ID] = time.Now().Add(time.Hour)
	if w := f.post(t, "resume", ""); w.Code != http.StatusOK {
		t.Fatalf("resume = %d %s", w.Code, w.Body.String())
	}
	calls := f.log.snapshot()
	if e, r := indexOf(calls, "end"), indexOf(calls, "resuming"); e < 0 || r < 0 || e > r {
		t.Fatalf("calls %v: want the owed settle's end before the claim", calls)
	}
	if strings.Count(strings.Join(calls, ","), "end") != 1 {
		t.Fatalf("calls %v: want one end", calls)
	}
	if !f.ss.owing() {
		t.Fatalf("calls %v: want the record kept for the sweep's late look", calls)
	}
}

// TestResumeStopped_CrashAfterStartOnlyClears: a resuming row whose start landed is only cleared: no revive.
func TestResumeStopped_CrashAfterStartOnlyClears(t *testing.T) {
	f := newStopFixture(t)
	at := microNow()
	f.ss.setRow(&at, types.PauseResuming, false)
	if w := f.post(t, "resume", ""); w.Code != http.StatusOK {
		t.Fatalf("resume = %d %s", w.Code, w.Body.String())
	}
	if len(f.rr.replaced) != 0 || len(f.sr.starts()) != 0 {
		t.Fatalf("replaced %d starts %v, want no revive", len(f.rr.replaced), f.sr.starts())
	}
	if at, _, _ := f.ss.row(); at != nil {
		t.Fatalf("row %v, want cleared", at)
	}
}

// TestResumeStopped_CrashBeforeStartRevives: a resuming row whose start is owed is revived again once its claim is
// older than resumeClaimTTL, and answers in progress before that.
func TestResumeStopped_CrashBeforeStartRevives(t *testing.T) {
	f := newStopFixture(t)
	at := microNow()
	f.ss.setRow(&at, types.PauseResuming, true)
	if w := f.post(t, "resume", ""); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), reasonRunResumeInProgress) {
		t.Fatalf("resume inside the claim = %d %s, want 409 run_resume_in_progress", w.Code, w.Body.String())
	}
	old := resumeClaimTTL
	resumeClaimTTL = time.Millisecond
	t.Cleanup(func() { resumeClaimTTL = old })
	time.Sleep(5 * time.Millisecond)
	if w := f.post(t, "resume", ""); w.Code != http.StatusOK {
		t.Fatalf("resume past the claim = %d %s, want 200", w.Code, w.Body.String())
	}
	if len(f.sr.starts()) != 1 {
		t.Fatalf("starts %v, want one", f.sr.starts())
	}
}

// TestResumeStopped_ConcurrentResumesReviveOnce: while one Resume's claim is fresh and its start owed, a second
// answers 409 run_resume_in_progress with no runtime call; after the first's start landed a second only clears, and
// the first still answers 200.
func TestResumeStopped_ConcurrentResumesReviveOnce(t *testing.T) {
	f := newStopFixture(t)
	f.stop(t)
	var second *httptest.ResponseRecorder
	f.sr.onStart = func() {
		if second == nil {
			second = f.post(t, "resume", "")
		}
	}
	if w := f.post(t, "resume", ""); w.Code != http.StatusOK {
		t.Fatalf("first resume = %d %s, want 200", w.Code, w.Body.String())
	}
	if second == nil || second.Code != http.StatusConflict || !strings.Contains(second.Body.String(), reasonRunResumeInProgress) {
		t.Fatalf("second resume = %v, want 409 run_resume_in_progress", second)
	}
	if n := len(f.rr.replaced); n != 1 {
		t.Fatalf("proxy replaced %d times, want 1", n)
	}

	// The first's clear after a second Resume cleared the row: 200, superseded.
	g := newStopFixture(t)
	at := microNow()
	g.ss.setRow(&at, types.PauseResuming, false)
	if w := g.post(t, "resume", ""); w.Code != http.StatusOK {
		t.Fatalf("second resume after the start = %d %s, want 200", w.Code, w.Body.String())
	}
	paused, err := g.srv.clearResumed(context.Background(), g.ss, g.run.ID, at, types.ActorHuman, pauseOwner)
	if err != nil || paused {
		t.Fatalf("first clear after the second's = %v %v, want 200 unpaused", paused, err)
	}
	ev := g.audit.eventsFor(g.run.ID, "run.resume")
	if len(ev) != 2 || leaseAuditData(t, ev[1])["clear"] != "superseded" {
		t.Fatalf("run.resume rows %+v, want the second superseded", ev)
	}
}

// TestResumeStopped_StaleStoppedReadAnswersInProgressAtOnce: a Resume that read the row stopped before another Resume
// claimed it, and finds the run's lock held by that one's revive, answers 409 run_resume_in_progress at once with no
// runtime call, never after db.LockWait.
func TestResumeStopped_StaleStoppedReadAnswersInProgressAtOnce(t *testing.T) {
	f := newStopFixture(t)
	f.stop(t)
	ctx := context.Background()
	stale, _ := f.ss.GetRun(ctx, f.run.ID)
	_, unlock, err := f.srv.lockRunOp(ctx, f.run.ID) // the first Resume's revive holds it through the agent's start
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	at := microNow()
	f.ss.setRow(&at, types.PauseResuming, true) // the first Resume's claim
	before := len(f.log.snapshot())
	start := time.Now()
	_, err = f.srv.resumeStopped(ctx, httptest.NewRequest(http.MethodPost, "/", nil), stale)
	if took := time.Since(start); took > db.LockWait/10 {
		t.Fatalf("the resume answered after %v, want well under db.LockWait (%v)", took, db.LockWait)
	}
	var refused *errResumeRefused
	if !errors.As(err, &refused) || refused.ref.status != http.StatusConflict || refused.ref.reason != reasonRunResumeInProgress {
		t.Fatalf("resume = %v, want 409 run_resume_in_progress", err)
	}
	if calls := f.log.snapshot(); len(calls) != before || len(f.rr.replaced) != 0 {
		t.Fatalf("calls %v replaced %d, want no call after the stop", calls, len(f.rr.replaced))
	}
}

// TestResumeStopped_ExpiredClaimBusyThenRecovers: a claim older than resumeClaimTTL (a Resume that stopped between its
// claim and its start) is not in progress. While another holder has the run's lock, Resume answers 503
// lock_unavailable with no runtime call; once the lock frees, it takes the claim over and revives.
func TestResumeStopped_ExpiredClaimBusyThenRecovers(t *testing.T) {
	f := newStopFixture(t)
	old := microNow().Add(-2 * resumeClaimTTL)
	f.ss.setRow(&old, types.PauseResuming, true)
	_, unlock, err := f.srv.lockRunOp(context.Background(), f.run.ID) // a settle, a lease pass or an end
	if err != nil {
		t.Fatal(err)
	}
	w := f.post(t, "resume", "")
	requireLockUnavailable(t, w.Code, w.Body.String())
	if calls := f.log.snapshot(); len(calls) != 0 || len(f.rr.replaced) != 0 {
		t.Fatalf("calls %v replaced %d while the lock was held, want none", calls, len(f.rr.replaced))
	}
	unlock()
	if w := f.post(t, "resume", ""); w.Code != http.StatusOK || len(f.sr.starts()) != 1 {
		t.Fatalf("resume once the lock freed = %d %s starts %v, want 200 and one start", w.Code, w.Body.String(), f.sr.starts())
	}
}

// TestResumeStopped_LockOrClockFailureIsNotInProgress: a lock that cannot be asked for (the pool exhausted) answers
// 503 lock_unavailable even while the row carries a fresh claim, since only a lock found held reads the claim; and a
// held lock whose claim cannot be judged (the database's clock unreadable) is busy, not in progress.
func TestResumeStopped_LockOrClockFailureIsNotInProgress(t *testing.T) {
	f := newStopFixture(t)
	at := microNow()
	f.ss.setRow(&at, types.PauseResuming, true)
	f.srv.locks.override = exhaustedPool()
	w := f.post(t, "resume", "")
	requireLockUnavailable(t, w.Code, w.Body.String())

	g := newStopFixture(t)
	g.ss.setRow(&at, types.PauseResuming, true)
	_, unlock, err := g.srv.lockRunOp(context.Background(), g.run.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	g.st.mu.Lock()
	g.st.clockErr = errors.New("database clock unreadable")
	g.st.mu.Unlock()
	w = g.post(t, "resume", "")
	requireLockUnavailable(t, w.Code, w.Body.String())
	for _, x := range []*stopFixture{f, g} {
		if calls := x.log.snapshot(); len(calls) != 0 || len(x.rr.replaced) != 0 {
			t.Fatalf("calls %v replaced %d, want none", calls, len(x.rr.replaced))
		}
	}
}

// containedStore is stopStore whose runner's local operator contained the run, or whose latch cannot be read.
type containedStore struct {
	*stopStore
	contained bool
	err       error
}

func (s containedStore) RunLocallyContained(context.Context, uuid.UUID) (bool, error) {
	return s.contained, s.err
}

// TestResumeStopped_RefusesLocallyContained: a contained run is refused before any settle, mark or runtime call and
// stays stopped; a latch that cannot be read fails closed; a store without the latch resumes as before.
func TestResumeStopped_RefusesLocallyContained(t *testing.T) {
	for _, tc := range []struct {
		name   string
		store  store.Store
		code   int
		reason string
	}{
		{"contained", nil, http.StatusConflict, reasonRunResumeLocalContained},
		{"unreadable", nil, http.StatusBadGateway, reasonRunResumeFailed},
	} {
		f := newStopFixture(t)
		rid := uuid.New()
		f.st.mu.Lock()
		f.st.run.RunnerID = &rid
		f.st.mu.Unlock()
		f.run.RunnerID = &rid
		at := microNow()
		f.ss.setRow(&at, types.PauseStopped, true)
		f.ss.settles[f.run.ID] = time.Now().Add(time.Hour)
		cs := containedStore{stopStore: f.ss, contained: tc.name == "contained"}
		if tc.name == "unreadable" {
			cs.err = errors.New("latch unreadable")
		}
		f.srv.cfg.Store = cs
		run, _ := f.ss.GetRun(context.Background(), f.run.ID)
		r := httptest.NewRequest(http.MethodPost, "/", nil)
		_, err := f.srv.resumeStopped(context.Background(), r, run)
		w := httptest.NewRecorder()
		if err != nil {
			f.srv.answerResumeStopped(w, r, run) // the same refusal, through the door's answer
		}
		if w.Code != tc.code || !strings.Contains(w.Body.String(), tc.reason) {
			t.Fatalf("%s: %d %s, want %d %s", tc.name, w.Code, w.Body.String(), tc.code, tc.reason)
		}
		if _, reason, _ := f.ss.row(); reason != types.PauseStopped || len(f.log.snapshot()) != 0 {
			t.Fatalf("%s: row %q calls %v, want stopped and untouched", tc.name, reason, f.log.snapshot())
		}
	}
	f := newStopFixture(t)
	f.stop(t)
	if w := f.post(t, "resume", ""); w.Code != http.StatusOK {
		t.Fatalf("no latch: resume = %d %s, want 200", w.Code, w.Body.String())
	}
}

// TestResumeStopped_RefusedReviveReleasesClaim: a revive refused before its claim (429 revive_live_too_soon) gives the
// claim back, so an immediate retry revives with no run_resume_in_progress, and leaves no settle record owed.
func TestResumeStopped_RefusedReviveReleasesClaim(t *testing.T) {
	f := newStopFixture(t)
	f.stop(t)
	f.ss.settles[f.run.ID] = time.Now().Add(time.Hour)
	f.srv.liveRevived.Store(f.run.ID, f.srv.cfg.Now())
	if w := f.post(t, "resume", ""); w.Code != http.StatusTooManyRequests {
		t.Fatalf("resume = %d %s, want 429", w.Code, w.Body.String())
	}
	if _, reason, owed := f.ss.row(); reason != types.PauseStopped || !owed {
		t.Fatalf("after the refusal: %q owed %v, want stopped again", reason, owed)
	}
	if run, _ := f.ss.GetRun(context.Background(), f.run.ID); f.ss.owing() || !f.srv.keptWithoutProxy(context.Background(), run) {
		t.Fatal("the run stopped again still owes the settle its Resume made: a tree's token hold would end it")
	}
	f.srv.liveRevived.Delete(f.run.ID)
	if w := f.post(t, "resume", ""); w.Code != http.StatusOK {
		t.Fatalf("retry = %d %s, want 200", w.Code, w.Body.String())
	}
}

// TestResumeStopped_ClientGoneStillClears: a client that goes away during the revive still gets the clear and its row.
func TestResumeStopped_ClientGoneStillClears(t *testing.T) {
	f := newStopFixture(t)
	f.stop(t)
	ctx, cancel := context.WithCancel(context.Background())
	f.sr.onStart = cancel
	run, _ := f.ss.GetRun(context.Background(), f.run.ID)
	r := httptest.NewRequest(http.MethodPost, "/", nil).WithContext(ctx)
	_, _ = f.srv.resumeStopped(ctx, r, run)
	if _, reason, owed := f.ss.row(); owed || reason == types.PauseResuming {
		t.Fatalf("row %q owed %v: a started agent was left under resuming", reason, owed)
	}
}

// TestResumeStopped_LostReviveClearsPause: a revive that fails after its claim puts the run back to lost and the
// Resume clears its pause, as a reboot loss does.
func TestResumeStopped_LostReviveClearsPause(t *testing.T) {
	f := newStopFixture(t)
	f.stop(t)
	f.rr.replaceErr = errors.New("replace failed")
	if w := f.post(t, "resume", ""); w.Code == http.StatusOK {
		t.Fatalf("resume = %d, want the revive's failure", w.Code)
	}
	if lostAt, _ := f.st.lost(); lostAt != nil {
		if at, _, _ := f.ss.row(); at != nil {
			t.Fatalf("lost run still paused at %v", at)
		}
		return
	}
	if _, reason, _ := f.ss.row(); reason != types.PauseStopped {
		t.Fatalf("revive kept the run live: row %q, want the claim given back", reason)
	}
}

// TestResumeStopped_SupersededLostRowAnswers409: a clear that misses on a row lost since answers 409.
func TestResumeStopped_SupersededLostRowAnswers409(t *testing.T) {
	f := newStopFixture(t)
	at := microNow()
	f.ss.setRow(&at, types.PauseResuming, false)
	now := time.Now()
	f.st.mu.Lock()
	f.st.run.LostAt, f.st.run.LostReason = &now, types.LostOutage
	f.st.mu.Unlock()
	_, err := f.srv.clearResumed(context.Background(), f.ss, f.run.ID, at.Add(time.Second), types.ActorHuman, pauseOwner)
	var refused *errResumeRefused
	if !errors.As(err, &refused) || refused.ref.status != http.StatusConflict || refused.ref.reason != reasonRunResumeNotRunning {
		t.Fatalf("clear on a lost row = %v, want 409 run_resume_not_running", err)
	}
}

// TestPauseSweep_ClearsStaleResumingStartedAgent: the sweep's backstop clears a stale resuming row whose agent runs,
// and leaves one whose agent is stopped.
func TestPauseSweep_ClearsStaleResumingStartedAgent(t *testing.T) {
	old := resumeClaimTTL
	resumeClaimTTL = time.Millisecond
	t.Cleanup(func() { resumeClaimTTL = old })
	for _, owed := range []bool{false, true} {
		f := newStopFixture(t)
		at := microNow().Add(-time.Second)
		f.ss.setRow(&at, types.PauseResuming, owed)
		f.srv.sweepStaleResumes(context.Background())
		got, _, _ := f.ss.row()
		if (got == nil) == owed {
			t.Fatalf("owed=%v: row %v after the backstop", owed, got)
		}
		if !owed {
			ev := f.audit.eventsFor(f.run.ID, "run.resume")
			if len(ev) != 1 || leaseAuditData(t, ev[0])["clear"] != "swept" || ev[0].Actor != "wardyn/pause" {
				t.Fatalf("run.resume rows %+v, want one swept by wardyn/pause", ev)
			}
		}
	}
}

// startedReaderless is stopStore whose RunAgentStopped is unsupported: settle counts the start as owed.
type startedReaderless struct{ *stopStore }

func (startedReaderless) RunAgentStopped(context.Context, uuid.UUID) (bool, error) {
	return false, errStoreUnsupported
}

// TestPauseSettle_StartedAgentNoRunnerCall: settle on a stopped row whose start already landed makes no runtime call.
func TestPauseSettle_StartedAgentNoRunnerCall(t *testing.T) {
	f := newStopFixture(t)
	at := microNow()
	f.ss.setRow(&at, types.PauseStopped, false)
	f.ss.settles[f.run.ID] = time.Now().Add(-time.Hour)
	if !f.srv.settlePause(context.Background(), f.sr, f.run.ID) {
		t.Fatal("settle did not settle")
	}
	if calls := f.log.snapshot(); len(calls) != 0 {
		t.Fatalf("calls %v, want none", calls)
	}
}

// TestPauseSettle_NoStoppedReaderCountsAsOwed: a store that cannot say whether the start landed ends the sandbox.
func TestPauseSettle_NoStoppedReaderCountsAsOwed(t *testing.T) {
	f := newStopFixture(t)
	at := microNow()
	f.ss.setRow(&at, types.PauseStopped, false)
	f.ss.settles[f.run.ID] = time.Now().Add(-time.Hour)
	st := startedReaderless{f.ss}
	f.srv.cfg.Store = st
	if !f.srv.settlePause(context.Background(), f.sr, f.run.ID) {
		t.Fatal("settle did not settle")
	}
	if !f.log.has("end") {
		t.Fatalf("calls %v, want an end", f.log.snapshot())
	}
}

// TestPauseStopped_ReviveDoorRefused: the revive door, the bulk restart and the live egress edit refuse a live
// stopped or resuming pause, before any claim or runtime call. The edit refuses it on both its paths, the in-place
// narrow and the revive, after the deployment's own refusal of an edit it cannot confirm, which a Resume would not
// change.
func TestPauseStopped_ReviveDoorRefused(t *testing.T) {
	for _, reason := range []types.PauseReason{types.PauseStopped, types.PauseResuming} {
		f := newStopFixture(t)
		at := microNow()
		f.ss.setRow(&at, reason, true)
		if w := f.post(t, "revive", ""); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), reasonRevivePausedByPerson) {
			t.Fatalf("%s: revive = %d %s, want 409 revive_run_paused", reason, w.Code, w.Body.String())
		}
		body := `{"run_ids":["` + f.run.ID.String() + `"]}`
		if w := do(t, f.srv, http.MethodPost, "/api/v1/admin/runs/restart", adminToken, body); !strings.Contains(w.Body.String(), reasonRevivePausedByPerson) {
			t.Fatalf("%s: restart = %d %s, want revive_run_paused", reason, w.Code, w.Body.String())
		}
		run, _ := f.ss.GetRun(context.Background(), f.run.ID)
		r := httptest.NewRequest(http.MethodPatch, "/", nil)
		if _, rerr := f.srv.editRunEgressOnce(r, run, liveEgressEdit{}); rerr == nil || rerr.reason != reasonEgressEditUnsupported {
			t.Fatalf("%s: egress edit = %v, want egress_edit_unsupported", reason, rerr)
		}
		if len(f.rr.replaced) != 0 || len(f.sr.starts()) != 0 {
			t.Fatalf("%s: replaced %d starts %v, want none", reason, len(f.rr.replaced), f.sr.starts())
		}
		nf, ef := newNarrowFixture(t), newEgressEditFixture(t)
		for _, rf := range []*readbackFixture{nf.readbackFixture, ef} {
			live, _ := rf.rb.GetRun(context.Background(), rf.run.ID)
			live.PausedAt, live.PausedReason = &at, reason
			if _, rerr := rf.srv.editRunEgressOnce(r, live, liveEgressEdit{}); rerr == nil || rerr.reason != reasonRevivePausedByPerson {
				t.Fatalf("%s: egress edit = %v, want revive_run_paused", reason, rerr)
			}
		}
		if probes, narrows := nf.nr.counts(); probes != 0 || narrows != 0 || len(nf.ns.begun) != 0 {
			t.Fatalf("%s: narrow probes %d narrows %d starts %v, want none", reason, probes, narrows, nf.ns.begun)
		}
		if _, begun, _ := ef.rb.ActiveProxyStart(context.Background(), ef.run.ID); begun || len(ef.rr.replaced) != 0 {
			t.Fatalf("%s: the revive path began a start (%v) or replaced %d proxies, want neither", reason, begun, len(ef.rr.replaced))
		}
	}
}

// TestPauseStopped_ResumeReachesRevive: Resume is the one door that revives a stopped pause.
func TestPauseStopped_ResumeReachesRevive(t *testing.T) {
	f := newStopFixture(t)
	f.stop(t)
	if w := f.post(t, "resume", ""); w.Code != http.StatusOK {
		t.Fatalf("resume = %d %s", w.Code, w.Body.String())
	}
	if len(f.rr.replaced) != 1 || len(f.sr.starts()) != 1 {
		t.Fatalf("replaced %d starts %v, want one each", len(f.rr.replaced), f.sr.starts())
	}
}

// unconfirmedFlushes are the stop flush's outcomes that do not show the agent exited, each set on a stopFixture.
var unconfirmedFlushes = []struct {
	want string
	set  func(*stopFixture)
}{
	{flushFailed, func(f *stopFixture) { f.sr.flushOut = "left: 5\n" }},
	{flushUnsupported, func(f *stopFixture) { f.sr.pid1 = "node\x00agent.js\x00" }},
	{flushTimeout, func(f *stopFixture) { f.sr.execHang = true }},
}

// shortFlushBound shortens the stop flush's bound for the test, so a hung flush times out at once.
func shortFlushBound(t *testing.T) {
	old := flushStopBound
	flushStopBound = 50 * time.Millisecond
	t.Cleanup(func() { flushStopBound = old })
}

// TestPauseStop_EndUnsupportedUnconfirmedKeepsIntent: an end the runtime cannot make, after a flush that failed, was
// unsupported or timed out, keeps the record pending, says the stop is not confirmed, and Resume refuses to start the
// agent until a flush confirms its exit.
func TestPauseStop_EndUnsupportedUnconfirmedKeepsIntent(t *testing.T) {
	shortFlushBound(t)
	for _, tc := range unconfirmedFlushes {
		f := newStopFixture(t)
		f.sr.endErr = runner.ErrEndUnsupported
		tc.set(f)
		w := f.post(t, "pause", `{"stop":true}`)
		if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), reasonRunPauseUnsupported) ||
			!strings.Contains(w.Body.String(), "could not be confirmed") {
			t.Fatalf("%s: pause = %d %s, want 409 saying the stop is not confirmed", tc.want, w.Code, w.Body.String())
		}
		if !f.ss.owing() {
			t.Fatalf("%s: the record was cleared with the agent's exit unconfirmed", tc.want)
		}
		ev := f.audit.eventsFor(f.run.ID, "run.pause")
		if len(ev) != 1 || ev[0].Outcome != "failure" || leaseAuditData(t, ev[0])["error"] != "end_unsupported_stop_unconfirmed" ||
			leaseAuditData(t, ev[0])["flush"] != tc.want {
			t.Fatalf("%s: run.pause rows %+v, want one end_unsupported_stop_unconfirmed failure", tc.want, ev)
		}
		if w := f.post(t, "resume", ""); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), reasonRunResumeStopUnconfirmed) {
			t.Fatalf("%s: resume = %d %s, want 409 run_resume_stop_unconfirmed", tc.want, w.Code, w.Body.String())
		}
		if f.log.has("resuming") || len(f.sr.starts()) != 0 || len(f.rr.replaced) != 0 {
			t.Fatalf("%s: calls %v starts %v: Resume started an agent whose exit is unconfirmed", tc.want, f.log.snapshot(), f.sr.starts())
		}
		f.sr.flushOut, f.sr.pid1, f.sr.execHang = "", "", false // the agent exits
		if w := f.post(t, "resume", ""); w.Code != http.StatusOK || len(f.sr.starts()) != 1 || !f.ss.owing() {
			t.Fatalf("%s: resume after the exit = %d %s starts %v owing %v, want 200, one start, the record kept for the sweep",
				tc.want, w.Code, w.Body.String(), f.sr.starts(), f.ss.owing())
		}
	}
}

// TestPauseSettle_CrashNoFlushConfirmationStaysPending: a record a crash left after the mark, with no flush outcome
// stored, on a runtime that cannot end the sandbox, settles only once a flush confirms the agent's exit.
func TestPauseSettle_CrashNoFlushConfirmationStaysPending(t *testing.T) {
	shortFlushBound(t)
	for _, tc := range unconfirmedFlushes {
		f := newStopFixture(t)
		f.sr.endErr = runner.ErrEndUnsupported
		at := microNow()
		f.ss.setRow(&at, types.PauseStopped, true)
		f.ss.settles[f.run.ID] = time.Now().Add(-time.Hour)
		tc.set(f)
		if f.srv.settlePause(context.Background(), f.sr, f.run.ID) {
			t.Fatalf("%s: settle counted an unconfirmed stop as settled", tc.want)
		}
		if !f.ss.owing() {
			t.Fatalf("%s: the record was cleared", tc.want)
		}
		f.sr.flushOut, f.sr.pid1, f.sr.execHang = "", "", false
		if !f.srv.settlePause(context.Background(), f.sr, f.run.ID) {
			t.Fatalf("%s: settle after a confirmed exit did not settle", tc.want)
		}
	}
}

// stopPoolStore is the stop fixture's store with a runner pool's members and name, as a Resume's membership check reads them.
type stopPoolStore struct {
	*stopStore
	store.RunnerPoolStore
	pool    types.RunnerPool
	members []types.RunnerPoolMember
}

func (s *stopPoolStore) ListRunnerPoolMembers(context.Context, uuid.UUID) ([]types.RunnerPoolMember, error) {
	return s.members, nil
}

func (s *stopPoolStore) GetRunnerPool(context.Context, uuid.UUID) (types.RunnerPool, error) {
	return s.pool, nil
}

// TestResumeStopped_RefusedForARunnerRemovedFromItsPool: a Resume of a stopped pause that owes an agent start, whose
// runner was removed from the run's pool since, is refused before it reconciles, thaws, claims or revives anything:
// 409 run_runner_left_pool naming the pool, one run.resume denied row and no run.revive one, the row's pause (time,
// reason and owed start) exactly as the stop left it, and no runtime call.
func TestResumeStopped_RefusedForARunnerRemovedFromItsPool(t *testing.T) {
	f := newStopFixture(t)
	f.stop(t)
	at, reason, owed := f.ss.row()
	before := f.log.snapshot()

	pool := types.RunnerPool{ID: uuid.New(), Name: "Dev machines", Scope: types.RunnerPoolUser}
	f.srv.cfg.Store = &stopPoolStore{stopStore: f.ss, pool: pool} // the runner is in no member row
	f.st.run.RunnerPoolID, f.st.run.RunnerPoolExecutor = &pool.ID, "laptop-farm"

	w := f.post(t, "resume", "")
	if w.Code != http.StatusConflict || errorReason(w) != reasonRunnerLeftPool || !strings.Contains(w.Body.String(), runnerLeftPoolMsg("Dev machines")) {
		t.Fatalf("resume = %d %s, want 409 %s naming the pool", w.Code, w.Body.String(), reasonRunnerLeftPool)
	}
	gotAt, gotReason, gotOwed := f.ss.row()
	if gotAt == nil || at == nil || !gotAt.Equal(*at) || gotReason != reason || gotOwed != owed {
		t.Errorf("pause after the refusal = %v %q owed %v; want %v %q owed %v unchanged", gotAt, gotReason, gotOwed, at, reason, owed)
	}
	if after := f.log.snapshot(); !slices.Equal(after, before) {
		t.Errorf("runtime and store calls after the refusal = %v; want none beyond %v (no thaw, claim or start)", after, before)
	}
	if rows := f.audit.eventsFor(f.run.ID, "run.resume"); len(rows) != 1 || rows[0].Outcome != "denied" || leaseAuditData(t, rows[0])["refusal"] != reasonRunnerLeftPool {
		t.Errorf("run.resume rows = %+v; want one denied with refusal %s", rows, reasonRunnerLeftPool)
	}
	if rows := f.audit.eventsFor(f.run.ID, "run.revive"); len(rows) != 0 {
		t.Errorf("run.revive rows = %+v; want none: the refusal came before the revive", rows)
	}
}
