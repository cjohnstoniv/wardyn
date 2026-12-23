// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/internal/vm/guestagent"
)

// vmSignInTestStore is the UI gateway's memory store plus VM sign-in rows and a site config.
type vmSignInTestStore struct {
	*uiMemStore
	vmu  sync.Mutex
	rows map[uuid.UUID]store.DesktopVMSignIns
	sc   types.SiteConfig
	// markErr fails PauseDesktopVMAgent; readErr fails DesktopVMSignIns; nextErr fails
	// NextDesktopVMPauseGeneration.
	markErr error
	readErr error
	nextErr error
	// beginResumeErr fails BeginDesktopVMAgentResume; clearErr fails ResumeDesktopVMAgent.
	beginResumeErr error
	clearErr       error
	// onRead, when set, runs as each DesktopVMSignIns begins, with the read's context, and what it
	// returns runs once that read has taken its answer, before the answer is returned: writes landing
	// just before and just after.
	onRead func(ctx context.Context) (after func())
	// takeovers holds the run's take overs (the takeoverApprovals CAS's rows), read as Postgres reads
	// the approvals table; takeoverErr fails OpenTakeovers.
	takeovers   *authzApprovals
	takeoverErr error
	// stops is each run's recorded agent stop (agent_runs.agent_stopped_at) with the outage mark it was
	// recorded under, as MarkRunAgentStopped fences it; revive clears it with the mark.
	stops map[uuid.UUID]vmAgentStop
}

type vmAgentStop struct{ lostAt, at time.Time }

// markAgentStopped records run id's agent stopped at at under its current outage mark, as
// MarkRunAgentStopped does: only on a RUNNING run that carries one.
func (s *vmSignInTestStore) markAgentStopped(t *testing.T, id uuid.UUID, at time.Time) {
	t.Helper()
	run, err := s.GetRun(context.Background(), id)
	if err != nil || run.State != types.RunRunning || run.LostAt == nil || run.LostReason != types.LostOutage {
		t.Fatalf("record the agent stopped on %+v: %v", run, err)
	}
	s.vmu.Lock()
	defer s.vmu.Unlock()
	if s.stops == nil {
		s.stops = map[uuid.UUID]vmAgentStop{}
	}
	s.stops[id] = vmAgentStop{lostAt: *run.LostAt, at: at}
}

// revive clears run's outage mark and its recorded stop together, as MarkRunRevived does.
func (s *vmSignInTestStore) revive(run *types.AgentRun) {
	s.vmu.Lock()
	defer s.vmu.Unlock()
	delete(s.stops, run.ID)
	run.LostAt, run.LostReason = nil, ""
	s.putRun(*run)
}

func (s *vmSignInTestStore) RunAgentStopped(_ context.Context, id uuid.UUID) (bool, error) {
	s.vmu.Lock()
	defer s.vmu.Unlock()
	_, ok := s.stops[id]
	return ok, nil
}

func (s *vmSignInTestStore) setTakeovers(a *authzApprovals, err error) {
	s.vmu.Lock()
	defer s.vmu.Unlock()
	s.takeovers, s.takeoverErr = a, err
}

var _ store.OpenTakeoverStore = (*vmSignInTestStore)(nil)

func (s *vmSignInTestStore) OpenTakeovers(_ context.Context, runID uuid.UUID) ([]uuid.UUID, error) {
	s.vmu.Lock()
	a, err := s.takeovers, s.takeoverErr
	s.vmu.Unlock()
	if err != nil || a == nil {
		return nil, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	var open []uuid.UUID
	for id, ap := range a.byID {
		if ap.RunID == runID && ap.Kind == types.ApprovalHumanTakeover && ap.State == types.ApprovalApproved && ap.HandedBackAt == nil {
			open = append(open, id)
		}
	}
	return open, nil
}

func (s *vmSignInTestStore) setReadErr(err error) {
	s.vmu.Lock()
	defer s.vmu.Unlock()
	s.readErr = err
}

func (s *vmSignInTestStore) setOnRead(f func(context.Context) func()) {
	s.vmu.Lock()
	defer s.vmu.Unlock()
	s.onRead = f
}

var _ store.DesktopVMSignInStore = (*vmSignInTestStore)(nil)

func (s *vmSignInTestStore) GetSiteConfig(context.Context) (types.SiteConfig, error) {
	return s.sc, nil
}

func (s *vmSignInTestStore) RecordDesktopVMSignIns(_ context.Context, runID uuid.UUID, st string) error {
	s.vmu.Lock()
	defer s.vmu.Unlock()
	s.rows[runID] = store.DesktopVMSignIns{Store: st, PauseGeneration: s.rows[runID].PauseGeneration}
	return nil
}

func (s *vmSignInTestStore) DesktopVMSignIns(ctx context.Context, runID uuid.UUID) (store.DesktopVMSignIns, bool, error) {
	s.vmu.Lock()
	onRead := s.onRead
	s.vmu.Unlock()
	var after func()
	if onRead != nil {
		after = onRead(ctx)
	}
	s.vmu.Lock()
	row, ok := s.rows[runID]
	err := s.readErr
	s.vmu.Unlock()
	if after != nil {
		after()
	}
	if err != nil {
		return store.DesktopVMSignIns{}, false, err
	}
	return row, ok, nil
}

func (s *vmSignInTestStore) NextDesktopVMPauseGeneration(_ context.Context, runID uuid.UUID) (int64, error) {
	s.vmu.Lock()
	defer s.vmu.Unlock()
	row, ok := s.rows[runID]
	if !ok || s.nextErr != nil {
		return 0, errors.Join(errors.New("store: next pause generation"), s.nextErr)
	}
	row.PauseGeneration++
	s.rows[runID] = row
	return row.PauseGeneration, nil
}

func (s *vmSignInTestStore) PauseDesktopVMAgent(_ context.Context, runID uuid.UUID, by string, at time.Time, gen int64) (bool, error) {
	s.vmu.Lock()
	defer s.vmu.Unlock()
	if s.markErr != nil {
		return false, s.markErr
	}
	row, ok := s.rows[runID]
	if !ok || !signInsKept(row.Store) || row.PausedAt != nil && row.ResumingAt == nil || row.PauseGeneration != gen { // as the store's SQL: memory or run_disk
		return false, nil
	}
	row.PausedBy, row.PausedAt, row.ResumingAt = by, &at, nil
	s.rows[runID] = row
	return true, nil
}

func (s *vmSignInTestStore) BeginDesktopVMAgentResume(_ context.Context, runID uuid.UUID, pausedAt time.Time, gen int64) (bool, error) {
	s.vmu.Lock()
	defer s.vmu.Unlock()
	row, ok := s.rows[runID]
	if !ok || s.beginResumeErr != nil || row.PausedAt == nil || !row.PausedAt.Equal(pausedAt) || row.PauseGeneration != gen {
		return false, s.beginResumeErr
	}
	now := time.Now()
	row.ResumingAt = &now
	s.rows[runID] = row
	return true, nil
}

func (s *vmSignInTestStore) ResumeDesktopVMAgent(_ context.Context, runID uuid.UUID, pausedAt time.Time, gen int64) (string, time.Time, bool, error) {
	s.vmu.Lock()
	defer s.vmu.Unlock()
	row, ok := s.rows[runID]
	if s.clearErr != nil {
		return "", time.Time{}, false, s.clearErr
	}
	if !ok || row.PausedAt == nil || !row.PausedAt.Equal(pausedAt) || row.PauseGeneration != gen {
		return "", time.Time{}, false, nil
	}
	by, at := row.PausedBy, *row.PausedAt
	row.PausedBy, row.PausedAt, row.ResumingAt = "", nil, nil
	s.rows[runID] = row
	return by, at, true, nil
}

// EndStoppedDesktopVMAgentPause mirrors the store's one transaction: under vmu, the run must still carry
// the outage mark at lostAt with a stop recorded under it, and the row the pause at pausedAt with gen.
func (s *vmSignInTestStore) EndStoppedDesktopVMAgentPause(ctx context.Context, runID uuid.UUID, lostAt, pausedAt time.Time, gen int64) (string, time.Time, time.Time, bool, error) {
	s.vmu.Lock()
	defer s.vmu.Unlock()
	run, err := s.GetRun(ctx, runID)
	stop, stopped := s.stops[runID]
	if err != nil || run.LostAt == nil || !run.LostAt.Equal(lostAt) || run.LostReason != types.LostOutage || !stopped || !stop.lostAt.Equal(lostAt) {
		return "", time.Time{}, time.Time{}, false, nil
	}
	row, ok := s.rows[runID]
	if !ok || row.PausedAt == nil || !row.PausedAt.Equal(pausedAt) || row.PauseGeneration != gen {
		return "", time.Time{}, time.Time{}, false, nil
	}
	by, at := row.PausedBy, *row.PausedAt
	row.PausedBy, row.PausedAt, row.ResumingAt = "", nil, nil
	s.rows[runID] = row
	return by, at, stop.at, true, nil
}

func (s *vmSignInTestStore) PausedDesktopVMAgents(context.Context) ([]store.PausedDesktopVMAgent, error) {
	s.vmu.Lock()
	defer s.vmu.Unlock()
	var out []store.PausedDesktopVMAgent
	for id, row := range s.rows {
		if row.PausedAt != nil {
			out = append(out, store.PausedDesktopVMAgent{RunID: id, PausedBy: row.PausedBy, PausedAt: *row.PausedAt,
				PauseGeneration: row.PauseGeneration})
		}
	}
	return out, nil
}

// pauseFakeRunner is the guest agent behind runner.AgentPauser: it records each call, its generation
// and whether the agent is stopped. A pause's stop lands even when it answers pauseErr, or the call's
// context has ended, as one whose answer was lost. Each stop and continue lands through the guest
// agent's own guestagent.PauseFence, as a current guest image orders them.
type pauseFakeRunner struct {
	*sshFakeRunner
	pmu      sync.Mutex
	calls    []string
	gens     []int64
	pauseErr error
	// resumeErr is what each ResumeAgent answers once its continue has landed, as a lost answer.
	resumeErr error
	stopped   bool
	// unfenced is a runner or guest image that predates the pause generation: each stop and continue
	// lands as it arrives, and each answer says fenced false.
	unfenced bool
	fence    guestagent.PauseFence
	// lateResume, when set, is handed the next ResumeAgent's continue to land later, as one the guest
	// agent has received and signals only after what reaches it next.
	lateResume func(land func())
	// hold, when set, keeps each PauseAgent inside the call until it is closed, after telling inPause.
	inPause chan struct{}
	hold    chan struct{}
	// during, when set, runs inside each call ("pause" or "resume"): before a pause's stop lands, after
	// a resume's continue has.
	during func(ctx context.Context, call string)
}

var _ runner.AgentPauser = (*pauseFakeRunner)(nil)

func (f *pauseFakeRunner) PauseAgent(ctx context.Context, ref string, gen int64) (bool, error) {
	f.pmu.Lock()
	f.calls, f.gens = append(f.calls, "pause "+ref), append(f.gens, gen)
	f.pmu.Unlock()
	if f.hold != nil {
		f.inPause <- struct{}{}
		<-f.hold
	}
	if f.during != nil {
		f.during(ctx, "pause")
	}
	landed := f.signal(gen, true)
	f.pmu.Lock()
	defer f.pmu.Unlock()
	switch {
	case f.pauseErr != nil:
		return !f.unfenced, f.pauseErr
	case !landed:
		return !f.unfenced, errGuestDropped
	}
	return !f.unfenced, ctx.Err()
}

func (f *pauseFakeRunner) ResumeAgent(ctx context.Context, ref string, gen int64) (bool, error) {
	f.pmu.Lock()
	f.calls, f.gens = append(f.calls, "resume "+ref), append(f.gens, gen)
	late := f.lateResume
	f.lateResume = nil
	f.pmu.Unlock()
	landed := true
	if late != nil {
		late(func() { f.signal(gen, false) })
	} else {
		landed = f.signal(gen, false)
	}
	if f.during != nil {
		f.during(ctx, "resume")
	}
	f.pmu.Lock()
	defer f.pmu.Unlock()
	if f.resumeErr == nil && !landed {
		return !f.unfenced, errGuestDropped
	}
	return !f.unfenced, f.resumeErr
}

// errGuestDropped is the guest agent's answer to a stop or continue older than the newest it has seen.
var errGuestDropped = errors.New("guestagent: 409 Conflict: \"a newer pause or resume has reached the agent\"")

// signal lands one stop or continue through the guest agent's fence, under one lock; false when it
// was dropped.
func (f *pauseFakeRunner) signal(gen int64, stop bool) bool {
	f.pmu.Lock()
	defer f.pmu.Unlock()
	if f.unfenced {
		gen = 0
	}
	if !f.fence.Admit(gen, !stop) {
		return false
	}
	f.stopped = stop
	return true
}

func (f *pauseFakeRunner) seenGens() []int64 {
	f.pmu.Lock()
	defer f.pmu.Unlock()
	return slices.Clone(f.gens)
}

func (f *pauseFakeRunner) seen() []string {
	f.pmu.Lock()
	defer f.pmu.Unlock()
	return slices.Clone(f.calls)
}

func (f *pauseFakeRunner) agentStopped() bool {
	f.pmu.Lock()
	defer f.pmu.Unlock()
	return f.stopped
}

// runLockWaits tells waits as each take of a run's operation lock begins, so a test knows a request
// has reached the lock another holds.
type runLockWaits struct {
	db.Locker
	waits chan struct{}
}

func (l runLockWaits) Lock(ctx context.Context, k db.LockKey, wait time.Duration) (context.Context, func(), error) {
	if k.Class == db.RunOpLockClass {
		l.waits <- struct{}{}
	}
	return l.Locker.Lock(ctx, k, wait)
}

// droppingLocker is the in-process locker with a run lock a test can lose, as a Postgres session's lock
// is lost with its connection: drop ends the first hold of a run's lock taken through it with
// db.ErrLockLost, as the Postgres lock's watch does, then releases it, so another request takes the
// lock, and from then on lockHeld answers ErrLockLost for it. The end comes first: the in-process
// release ends the context with context.Canceled, a cause it would then keep. refuse makes every later
// take of a run's lock refuse at once.
type droppingLocker struct {
	db.Locker
	mu     sync.Mutex
	drop   func()
	refuse atomic.Bool
}

type lostHoldKey struct{}

func (l *droppingLocker) Lock(ctx context.Context, k db.LockKey, wait time.Duration) (context.Context, func(), error) {
	if k.Class == db.RunOpLockClass && l.refuse.Load() {
		return nil, nil, db.ErrLockBusy
	}
	lctx, unlock, err := l.Locker.Lock(ctx, k, wait)
	l.mu.Lock()
	defer l.mu.Unlock()
	if err != nil || k.Class != db.RunOpLockClass || l.drop != nil {
		return lctx, unlock, err
	}
	lost := new(atomic.Bool)
	cctx, cancel := context.WithCancelCause(context.WithValue(lctx, lostHoldKey{}, lost))
	release := sync.OnceFunc(unlock)
	l.drop = func() { lost.Store(true); cancel(db.ErrLockLost); release() }
	return cctx, release, nil
}

// loseLocks gives f's server a droppingLocker: drop loses the next run lock a request takes, and with
// refuse, no request takes it again.
func (f *vmSignInFixture) loseLocks() (drop func(refuse bool)) {
	l := &droppingLocker{Locker: db.NewLocalLocker()}
	f.srv.locks.override = l
	f.srv.locks.held = func(ctx context.Context) error {
		if lost, _ := ctx.Value(lostHoldKey{}).(*atomic.Bool); lost != nil && lost.Load() {
			return db.ErrLockLost
		}
		return db.LockHeld(ctx)
	}
	return func(refuse bool) {
		l.refuse.Store(refuse)
		l.mu.Lock()
		d := l.drop
		l.mu.Unlock()
		d()
	}
}

type vmSignInFixture struct {
	srv    *Server
	h      *harness
	st     *vmSignInTestStore
	rn     *pauseFakeRunner
	run    types.AgentRun
	cookie *http.Cookie
	// lockWaits is told of each request that reaches the run's lock, once pauseInFlight is called.
	lockWaits chan struct{}
}

func newVMSignInFixture(t *testing.T, kept string) *vmSignInFixture {
	t.Helper()
	h := newHarness(t)
	run := types.AgentRun{ID: uuid.New(), CreatedBy: signinOwner, Agent: "claude-code", State: types.RunRunning, SandboxRef: "vm-1",
		MachineKind: types.MachineLinuxVM}
	st := &vmSignInTestStore{uiMemStore: newUIMemStore(), rows: map[uuid.UUID]store.DesktopVMSignIns{run.ID: {Store: kept}}}
	st.putRun(run)
	rn := &pauseFakeRunner{sshFakeRunner: &sshFakeRunner{}}
	f := &vmSignInFixture{h: h, st: st, rn: rn, run: run, cookie: ssoSession(t, signinOwner, "owner@corp.example", oidc.RoleUser)}
	f.restart()
	return f
}

// restart is a new wardynd over the same database and runner: nothing the old one held in memory, its
// locks included, carries over.
func (f *vmSignInFixture) restart() {
	cfg := baseTestConfig(f.h, f.st)
	cfg.Runner, cfg.OIDC = f.rn, &oidc.Authenticator{}
	f.srv = New(cfg)
}

func (f *vmSignInFixture) do(t *testing.T, method, path string) (int, desktopSignInsView, string) {
	t.Helper()
	w := doSSO(t, f.srv, method, "/api/v1/runs/"+f.run.ID.String()+"/desktop/sign-ins"+path, f.cookie, "")
	var v desktopSignInsView
	_ = json.Unmarshal(w.Body.Bytes(), &v)
	return w.Code, v, w.Body.String()
}

type vmSignInAnswer struct {
	code int
	v    desktopSignInsView
	body string
}

// goDo is do on a goroutine of its own: its answer arrives on the channel.
func (f *vmSignInFixture) goDo(t *testing.T, method, path string) <-chan vmSignInAnswer {
	ch := make(chan vmSignInAnswer, 1)
	go func() {
		code, v, body := f.do(t, method, path)
		ch <- vmSignInAnswer{code, v, body}
	}()
	return ch
}

// pauseInFlight starts a pause and returns once the runner holds it inside PauseAgent, with the run's
// lock taken: release lets the runner answer, and the pause's answer arrives on the channel.
func (f *vmSignInFixture) pauseInFlight(t *testing.T) (release func(), answer <-chan vmSignInAnswer) {
	t.Helper()
	f.lockWaits = make(chan struct{}, 4)
	f.srv.locks.override = runLockWaits{Locker: f.srv.locker(), waits: f.lockWaits}
	f.rn.inPause, f.rn.hold = make(chan struct{}), make(chan struct{})
	answer = f.goDo(t, http.MethodPost, "/pause")
	recvSlotEvent(t, f.lockWaits, "the pause taking the run's lock")
	recvSlotEvent(t, f.rn.inPause, "the pause reaching the runner")
	release = sync.OnceFunc(func() { close(f.rn.hold) })
	t.Cleanup(release)
	return release, answer
}

func (f *vmSignInFixture) recordDesktop(t *testing.T) {
	t.Helper()
	f.srv.cfg.RecordingStore = fsRecordingStore(t)
	f.run.RecordingLevel = types.RecordingScreenActions
	f.st.putRun(f.run)
}

func (f *vmSignInFixture) signInRows() []types.AuditEvent {
	var out []types.AuditEvent
	for _, ev := range f.h.audit.snapshot() {
		if ev.Action == auditDesktopSignIn {
			out = append(out, ev)
		}
	}
	return out
}

// The policy knob's default is Allowed: no roster, a row without the field, and the zero value all
// allow sign-ins, and the field is absent from a row that never set it. An unreadable roster keeps
// none.
func TestDesktopSignIns_DefaultIsAllowed(t *testing.T) {
	var zero types.AgentProvider
	if zero.DesktopSignInsOff {
		t.Fatal("the zero agent row is Not allowed")
	}
	b, _ := json.Marshal(types.AgentProvider{ID: "claude-code"})
	if strings.Contains(string(b), "desktop_sign_ins_off") {
		t.Fatalf("an untouched row carries the knob: %s", b)
	}
	roster := types.SiteConfig{AgentProviders: &types.AgentProviders{Agents: []types.AgentProvider{{ID: "claude-code"}}}}
	for name, sc := range map[string]types.SiteConfig{"no roster": {}, "a row without the field": roster} {
		if desktopSignInsOff(sc, nil, "claude-code") {
			t.Errorf("%s: sign-ins are off", name)
		}
	}
	if !desktopSignInsOff(types.SiteConfig{}, errors.New("pool closed"), "claude-code") {
		t.Error("an unreadable roster allowed sign-ins")
	}
	f := newVMSignInFixture(t, "memory")
	code, v, body := f.do(t, http.MethodGet, "")
	if code != http.StatusOK || v.Store != "memory" || !v.CanPause || v.Paused || v.Agent != "Claude Code" {
		t.Fatalf("GET = %d %s, want memory, can pause, agent Claude Code", code, body)
	}
}

// "Pause the agent to sign in" stops the agent through the runner's guest agent (never the run's
// freeze), and the resume continues it and writes the session's one audit row.
func TestDesktopSignIns_PauseStopsTheAgentAndResumeAuditsTheSession(t *testing.T) {
	f := newVMSignInFixture(t, "memory")
	if code, v, body := f.do(t, http.MethodPost, "/pause"); code != http.StatusOK || !v.Paused || v.PausedAt == nil {
		t.Fatalf("pause = %d %s", code, body)
	}
	if got := f.rn.seen(); !slices.Equal(got, []string{"pause vm-1"}) {
		t.Fatalf("runner calls after pause = %v", got)
	}
	if _, v, _ := f.do(t, http.MethodGet, ""); !v.Paused {
		t.Fatal("GET after pause does not say paused")
	}
	if len(f.signInRows()) != 0 {
		t.Fatal("the pause wrote the session's row before the resume")
	}
	if code, v, body := f.do(t, http.MethodPost, "/resume"); code != http.StatusOK || v.Paused {
		t.Fatalf("resume = %d %s", code, body)
	}
	if got := f.rn.seen(); !slices.Equal(got, []string{"pause vm-1", "resume vm-1"}) {
		t.Fatalf("runner calls after resume = %v", got)
	}
	rows := f.signInRows()
	if len(rows) != 1 || rows[0].Outcome != "success" || rows[0].Actor != signinOwner || rows[0].Target != f.run.ID.String() {
		t.Fatalf("desktop.sign_in.pause rows = %+v, want one success by the owner", rows)
	}
	var d map[string]any
	if err := json.Unmarshal(rows[0].Data, &d); err != nil || d["paused_by"] != signinOwner || d["paused_at"] == nil || d["resumed_at"] == nil ||
		d["fenced"] != true {
		t.Fatalf("row data = %s, %v", rows[0].Data, err)
	}
	if got := f.rn.seenGens(); !slices.Equal(got, []int64{1, 1}) {
		t.Fatalf("generations = %v, want the first pause's, 1, on its stop and its continue", got)
	}
	if code, _, _ := f.do(t, http.MethodPost, "/resume"); code != http.StatusOK || len(f.signInRows()) != 1 || len(f.rn.seen()) != 2 {
		t.Fatalf("a second resume = %d, rows %d, calls %v: want no call and no second row", code, len(f.signInRows()), f.rn.seen())
	}
}

// On a run whose desktop screen is recorded, the pause holds the recording paused while the person
// signs in, so no frame of what they type is kept, and the resume releases it.
func TestDesktopSignIns_PauseHoldsTheDesktopRecordingUntilTheResume(t *testing.T) {
	f := newVMSignInFixture(t, "memory")
	f.recordDesktop(t)
	if code, _, body := f.do(t, http.MethodPost, "/pause"); code != http.StatusOK {
		t.Fatalf("pause = %d %s", code, body)
	}
	if !signInHeld(f.srv, f.run.ID) {
		t.Fatal("the desktop recording is not held paused while the sign-in is open")
	}
	if p, r := desktopRows(f.h.audit); p != 1 || r != 0 {
		t.Fatalf("after the pause: %d desktop.recording.pause and %d .resume rows, want 1 and 0", p, r)
	}
	if code, _, body := f.do(t, http.MethodPost, "/resume"); code != http.StatusOK {
		t.Fatalf("resume = %d %s", code, body)
	}
	if signInHeld(f.srv, f.run.ID) {
		t.Fatal("the resume left the desktop recording paused")
	}
	if p, r := desktopRows(f.h.audit); p != 1 || r != 1 {
		t.Fatalf("after the resume: %d desktop.recording.pause and %d .resume rows, want 1 and 1", p, r)
	}
}

// A macOS VM's desktop is recorded at Screen and actions as a Linux VM's is, so its sign-in pause holds the
// desktop recording and its pause and resume each write a desktop.recording row.
func TestDesktopSignIns_MacOSVMPauseHoldsTheDesktopRecording(t *testing.T) {
	for _, tc := range []struct {
		kind types.MachineKind
		held bool
	}{{types.MachineMacOSVM, true}, {types.MachineLinuxVM, true}} {
		t.Run(string(tc.kind), func(t *testing.T) {
			f := newVMSignInFixture(t, "memory")
			f.run.MachineKind = tc.kind
			f.recordDesktop(t)
			if code, _, body := f.do(t, http.MethodPost, "/pause"); code != http.StatusOK {
				t.Fatalf("pause = %d %s", code, body)
			}
			if got := signInHeld(f.srv, f.run.ID); got != tc.held {
				t.Errorf("desktop recording held while the sign-in is open = %v, want %v", got, tc.held)
			}
			if code, _, body := f.do(t, http.MethodPost, "/resume"); code != http.StatusOK {
				t.Fatalf("resume = %d %s", code, body)
			}
			if signInHeld(f.srv, f.run.ID) {
				t.Error("the resume left the desktop recording held")
			}
			wantRows := 0
			if tc.held {
				wantRows = 1
			}
			if p, r := desktopRows(f.h.audit); p != wantRows || r != wantRows {
				t.Errorf("desktop.recording rows: %d pause, %d resume, want %d and %d", p, r, wantRows, wantRows)
			}
		})
	}
}

// Not allowed is refused at the server, not only hidden: on a run whose desktop keeps none, and on
// one the admin turned off after it started. Nothing reaches the runner.
func TestDesktopSignIns_OffIsRefusedServerSide(t *testing.T) {
	t.Run("store none", func(t *testing.T) {
		f := newVMSignInFixture(t, "none")
		if _, v, _ := f.do(t, http.MethodGet, ""); v.CanPause || v.Store != "none" {
			t.Fatalf("GET = %+v, want none and no pause", v)
		}
		if code, _, body := f.do(t, http.MethodPost, "/pause"); code != http.StatusForbidden || !strings.Contains(body, reasonDesktopSignInsOff) {
			t.Fatalf("pause = %d %s, want 403 %s", code, body, reasonDesktopSignInsOff)
		}
		if len(f.rn.seen()) != 0 {
			t.Fatalf("the refused pause reached the runner: %v", f.rn.seen())
		}
	})
	t.Run("admin set Not allowed", func(t *testing.T) {
		f := newVMSignInFixture(t, "memory")
		f.st.sc = types.SiteConfig{AgentProviders: &types.AgentProviders{Agents: []types.AgentProvider{{ID: "claude-code", DesktopSignInsOff: true}}}}
		if _, v, _ := f.do(t, http.MethodGet, ""); v.CanPause {
			t.Fatal("GET offers the pause on an agent set Not allowed")
		}
		if code, _, body := f.do(t, http.MethodPost, "/pause"); code != http.StatusForbidden || !strings.Contains(body, reasonDesktopSignInsOff) {
			t.Fatalf("pause = %d %s, want 403 %s", code, body, reasonDesktopSignInsOff)
		}
		if len(f.rn.seen()) != 0 {
			t.Fatalf("the refused pause reached the runner: %v", f.rn.seen())
		}
	})
}

// A pause the guest agent could not make leaves the agent running and unmarked, and is audited.
func TestDesktopSignIns_FailedPauseResumesAndLeavesNoMark(t *testing.T) {
	f := newVMSignInFixture(t, "memory")
	f.rn.pauseErr = errors.New("guestagent: 404 Not Found")
	if code, _, body := f.do(t, http.MethodPost, "/pause"); code != http.StatusBadGateway || !strings.Contains(body, reasonDesktopSignInsPauseFailed) {
		t.Fatalf("pause = %d %s", code, body)
	}
	if got := f.rn.seen(); !slices.Equal(got, []string{"pause vm-1", "resume vm-1"}) {
		t.Fatalf("runner calls = %v, want the pause then a resume", got)
	}
	if _, v, _ := f.do(t, http.MethodGet, ""); v.Paused {
		t.Fatal("a failed pause left the agent marked paused")
	}
	if rows := f.signInRows(); len(rows) != 1 || rows[0].Outcome != "failure" {
		t.Fatalf("rows = %+v, want one failure", rows)
	}
}

// A pause whose generation could not be taken asks the runner nothing: the agent runs on, the row
// stays unmarked, and the failure is audited.
func TestDesktopSignIns_APauseWithNoGenerationSendsNothing(t *testing.T) {
	f := newVMSignInFixture(t, "memory")
	f.st.nextErr = errors.New("store: pool closed")
	if code, _, body := f.do(t, http.MethodPost, "/pause"); code != http.StatusConflict || !strings.Contains(body, reasonDesktopSignInsPauseFailed) {
		t.Fatalf("pause = %d %s", code, body)
	}
	if got := f.rn.seen(); len(got) != 0 || f.rn.agentStopped() {
		t.Fatalf("runner calls = %v, want none", got)
	}
	if _, v, _ := f.do(t, http.MethodGet, ""); v.Paused {
		t.Fatal("a pause with no generation marked the row")
	}
	rows := f.signInRows()
	var d map[string]any
	if len(rows) != 1 || rows[0].Outcome != "failure" || json.Unmarshal(rows[0].Data, &d) != nil || d["stage"] != "record" {
		t.Fatalf("rows = %+v, want one record failure", rows)
	}
}

// While the runner has not answered a pause, the run is not paused: the GET says so and the desktop
// recording is not held. Both change only once the runner has stopped the agent.
func TestDesktopSignIns_GETSaysPausedOnlyOnceTheRunnerAnswers(t *testing.T) {
	f := newVMSignInFixture(t, "memory")
	f.recordDesktop(t)
	release, paused := f.pauseInFlight(t)
	if code, v, body := f.do(t, http.MethodGet, ""); code != http.StatusOK || v.Paused || v.PausedAt != nil {
		t.Fatalf("GET while the runner has not answered the pause = %d %s, want not paused", code, body)
	}
	if signInHeld(f.srv, f.run.ID) {
		t.Fatal("the desktop recording was held before the runner stopped the agent")
	}
	release()
	if a := recvSlotEvent(t, paused, "the pause's answer"); a.code != http.StatusOK || !a.v.Paused {
		t.Fatalf("pause = %d %s", a.code, a.body)
	}
	if _, v, _ := f.do(t, http.MethodGet, ""); !v.Paused {
		t.Fatal("GET after the runner's answer does not say paused")
	}
	if !signInHeld(f.srv, f.run.ID) {
		t.Fatal("the desktop recording is not held once the agent is paused")
	}
}

// A second pause while the first's runner call is open waits for that call, then answers paused
// without a second call: it never says paused before the runner has.
func TestDesktopSignIns_SecondPauseWaitsForTheFirst(t *testing.T) {
	f := newVMSignInFixture(t, "memory")
	release, first := f.pauseInFlight(t)
	second := f.goDo(t, http.MethodPost, "/pause")
	recvSlotEvent(t, f.lockWaits, "the second pause reaching the run's lock")
	select {
	case a := <-second:
		t.Fatalf("the second pause answered %d %s while the first's runner call was open", a.code, a.body)
	default:
	}
	release()
	for name, ch := range map[string]<-chan vmSignInAnswer{"first": first, "second": second} {
		if a := recvSlotEvent(t, ch, "the "+name+" pause's answer"); a.code != http.StatusOK || !a.v.Paused {
			t.Fatalf("%s pause = %d %s", name, a.code, a.body)
		}
	}
	if got := f.rn.seen(); !slices.Equal(got, []string{"pause vm-1"}) {
		t.Fatalf("runner calls = %v, want one pause", got)
	}
}

// A resume from another tab while a pause's runner call is open waits for it and then continues the
// agent that pause stopped: it never overtakes the pause and leaves the agent stopped with no mark.
func TestDesktopSignIns_ResumeWaitsForAnInFlightPause(t *testing.T) {
	f := newVMSignInFixture(t, "memory")
	release, paused := f.pauseInFlight(t)
	resumed := f.goDo(t, http.MethodPost, "/resume")
	recvSlotEvent(t, f.lockWaits, "the resume reaching the run's lock")
	release()
	if a := recvSlotEvent(t, paused, "the pause's answer"); a.code != http.StatusOK || !a.v.Paused {
		t.Fatalf("pause = %d %s", a.code, a.body)
	}
	if a := recvSlotEvent(t, resumed, "the resume's answer"); a.code != http.StatusOK || a.v.Paused {
		t.Fatalf("resume = %d %s", a.code, a.body)
	}
	if got := f.rn.seen(); !slices.Equal(got, []string{"pause vm-1", "resume vm-1"}) {
		t.Fatalf("runner calls = %v, want the pause then the resume", got)
	}
	if f.rn.agentStopped() {
		t.Fatal("the agent is left stopped after the resume")
	}
	if _, v, _ := f.do(t, http.MethodGet, ""); v.Paused {
		t.Fatal("GET after the resume says paused")
	}
	if rows := f.signInRows(); len(rows) != 1 || rows[0].Outcome != "success" {
		t.Fatalf("rows = %+v, want the session's one success", rows)
	}
}

// A pause whose runner call fails leaves no mark at any point: the GET and a resume queued behind it
// see none, the agent is continued, and no desktop recording hold is left.
func TestDesktopSignIns_FailedPauseInFlightLeavesTheAgentRunning(t *testing.T) {
	f := newVMSignInFixture(t, "memory")
	f.recordDesktop(t)
	f.rn.pauseErr = errors.New("guestagent: context deadline exceeded")
	release, paused := f.pauseInFlight(t)
	if _, v, _ := f.do(t, http.MethodGet, ""); v.Paused {
		t.Fatal("GET says paused while the pause's runner call is open")
	}
	resumed := f.goDo(t, http.MethodPost, "/resume")
	recvSlotEvent(t, f.lockWaits, "the resume reaching the run's lock")
	release()
	if a := recvSlotEvent(t, paused, "the pause's answer"); a.code != http.StatusBadGateway || !strings.Contains(a.body, reasonDesktopSignInsPauseFailed) {
		t.Fatalf("pause = %d %s", a.code, a.body)
	}
	if a := recvSlotEvent(t, resumed, "the resume's answer"); a.code != http.StatusOK || a.v.Paused {
		t.Fatalf("resume = %d %s", a.code, a.body)
	}
	if got := f.rn.seen(); !slices.Equal(got, []string{"pause vm-1", "resume vm-1"}) {
		t.Fatalf("runner calls = %v, want the failed pause's own continue and nothing from the resume", got)
	}
	if f.rn.agentStopped() {
		t.Fatal("the failed pause left the agent stopped")
	}
	if _, v, _ := f.do(t, http.MethodGet, ""); v.Paused {
		t.Fatal("a failed pause left the agent marked paused")
	}
	if signInHeld(f.srv, f.run.ID) {
		t.Fatal("a failed pause left the desktop recording held")
	}
	if rows := f.signInRows(); len(rows) != 1 || rows[0].Outcome != "failure" {
		t.Fatalf("rows = %+v, want one failure", rows)
	}
}

// A pause the runner made but the row could not record is undone: the agent is continued, so nothing
// is left stopped that no resume would continue.
func TestDesktopSignIns_UnrecordedPauseContinuesTheAgent(t *testing.T) {
	f := newVMSignInFixture(t, "memory")
	f.recordDesktop(t)
	f.st.markErr = errors.New("store: pool closed")
	if code, _, body := f.do(t, http.MethodPost, "/pause"); code != http.StatusConflict || !strings.Contains(body, reasonDesktopSignInsPauseFailed) {
		t.Fatalf("pause = %d %s", code, body)
	}
	if got := f.rn.seen(); !slices.Equal(got, []string{"pause vm-1", "resume vm-1"}) {
		t.Fatalf("runner calls = %v, want the pause then a continue", got)
	}
	if f.rn.agentStopped() {
		t.Fatal("an unrecorded pause left the agent stopped")
	}
	if signInHeld(f.srv, f.run.ID) {
		t.Fatal("an unrecorded pause left the desktop recording held")
	}
	if rows := f.signInRows(); len(rows) != 1 || rows[0].Outcome != "failure" {
		t.Fatalf("rows = %+v, want one failure", rows)
	}
}

// A mark that changes nothing means another pause marked the row first. That pause owns the stopped
// agent, so this one does not continue it, and answers with that pause's row.
func TestDesktopSignIns_APauseMarkedFirstElsewhereIsNotContinued(t *testing.T) {
	f := newVMSignInFixture(t, "memory")
	other := time.Now().UTC().Add(-time.Second).Truncate(time.Microsecond)
	f.rn.during = func(_ context.Context, call string) {
		if call != "pause" {
			return
		}
		// Another pause takes the next generation and commits its mark while this one's runner call is
		// open.
		gen, err := f.st.NextDesktopVMPauseGeneration(context.Background(), f.run.ID)
		if err != nil {
			t.Error(err)
		}
		if ok, err := f.st.PauseDesktopVMAgent(context.Background(), f.run.ID, "someone-else", other, gen); err != nil || !ok {
			t.Errorf("the other pause's mark = %v %v", ok, err)
		}
	}
	code, v, body := f.do(t, http.MethodPost, "/pause")
	if code != http.StatusOK || !v.Paused || v.PausedAt == nil || !v.PausedAt.Equal(other) {
		t.Fatalf("pause = %d %s, want the other pause's mark", code, body)
	}
	if got := f.rn.seen(); !slices.Equal(got, []string{"pause vm-1"}) || !f.rn.agentStopped() {
		t.Fatalf("runner calls = %v, want the pause and no continue", got)
	}
	if row, _, _ := f.st.DesktopVMSignIns(context.Background(), f.run.ID); row.PausedAt == nil || !row.PausedAt.Equal(other) || row.PausedBy != "someone-else" {
		t.Fatalf("row = %+v, want the other pause's mark", row)
	}
	rows := f.signInRows()
	if len(rows) != 1 {
		t.Fatalf("rows = %+v, want only this pause's failure", rows)
	}
	wantSuperseded(t, rows, other)
}

// The pause is the row, not this process's memory: after a restart the GET still says paused, and
// the resume continues the agent and writes the session's row.
func TestDesktopSignIns_PauseSurvivesARestart(t *testing.T) {
	f := newVMSignInFixture(t, "memory")
	if code, _, body := f.do(t, http.MethodPost, "/pause"); code != http.StatusOK {
		t.Fatalf("pause = %d %s", code, body)
	}
	f.restart()
	if _, v, _ := f.do(t, http.MethodGet, ""); !v.Paused || v.PausedAt == nil {
		t.Fatal("after a restart, GET does not say paused")
	}
	if code, v, body := f.do(t, http.MethodPost, "/resume"); code != http.StatusOK || v.Paused {
		t.Fatalf("resume after a restart = %d %s", code, body)
	}
	if got := f.rn.seen(); !slices.Equal(got, []string{"pause vm-1", "resume vm-1"}) {
		t.Fatalf("runner calls = %v, want the pause then the resume", got)
	}
	if f.rn.agentStopped() {
		t.Fatal("the agent is left stopped after the resume")
	}
	if rows := f.signInRows(); len(rows) != 1 || rows[0].Outcome != "success" {
		t.Fatalf("rows = %+v, want the session's one success", rows)
	}
}

// A pause that loses the run's lock during its runner call, as one whose database session died does,
// acts on the agent no more: another pause took the lock, stopped the agent and marked the row, and
// that agent is its to continue. The first takes the lock again, finds the newer mark and sends
// nothing, so the agent stays stopped under the mark its resume will clear. Its failure row names the
// pause that superseded it.
func TestDesktopSignIns_PauseThatLostItsLockLeavesANewerPauseAlone(t *testing.T) {
	f := newVMSignInFixture(t, "memory")
	drop := f.loseLocks()
	var first atomic.Bool
	var newer vmSignInAnswer
	f.rn.during = func(_ context.Context, call string) {
		if call == "pause" && first.CompareAndSwap(false, true) {
			drop(false)
			newer.code, newer.v, newer.body = f.do(t, http.MethodPost, "/pause")
		}
	}
	code, v, body := f.do(t, http.MethodPost, "/pause")
	if newer.code != http.StatusOK || !newer.v.Paused || newer.v.PausedAt == nil {
		t.Fatalf("the newer pause = %d %s", newer.code, newer.body)
	}
	if code != http.StatusOK || !v.Paused || v.PausedAt == nil || !v.PausedAt.Equal(*newer.v.PausedAt) {
		t.Fatalf("the pause that lost its lock = %d %s, want the newer pause's mark", code, body)
	}
	if got := f.rn.seen(); !slices.Equal(got, []string{"pause vm-1", "pause vm-1"}) {
		t.Fatalf("runner calls = %v, want the two pauses and no continue", got)
	}
	if !f.rn.agentStopped() {
		t.Fatal("the pause that lost its lock continued the newer pause's agent")
	}
	if row, _, _ := f.st.DesktopVMSignIns(context.Background(), f.run.ID); row.PausedAt == nil || !row.PausedAt.Equal(*newer.v.PausedAt) {
		t.Fatalf("row = %+v, want the newer pause's mark", row)
	}
	rows := f.signInRows()
	if len(rows) != 1 {
		t.Fatalf("rows = %+v, want only the superseded pause's failure until the resume", rows)
	}
	wantSuperseded(t, rows, *newer.v.PausedAt)
}

// A continue the guest agent received before the run's lock was lost, and signals only after a newer
// pause's stop and the stop again (lock loss plus a delayed delivery), carries the older generation, so
// the guest agent drops it: the newer pause's agent stays stopped under its mark, and only that pause's
// resume, at its own generation, runs it again.
func TestDesktopSignIns_ALateContinueNeverRunsANewerPausesAgent(t *testing.T) {
	f := newVMSignInFixture(t, "memory")
	drop := f.loseLocks()
	f.rn.pauseErr = errors.New("guestagent: 502 Bad Gateway")
	var land func()
	f.rn.lateResume = func(l func()) { land = l }
	var first atomic.Bool
	var newer vmSignInAnswer
	f.rn.during = func(ctx context.Context, call string) {
		if call != "resume" || !first.CompareAndSwap(false, true) {
			return
		}
		drop(false)
		select {
		case <-ctx.Done():
		case <-time.After(5 * time.Second):
		}
		f.rn.pmu.Lock()
		f.rn.pauseErr = nil
		f.rn.pmu.Unlock()
		newer.code, newer.v, newer.body = f.do(t, http.MethodPost, "/pause")
	}
	code, v, body := f.do(t, http.MethodPost, "/pause")
	if newer.code != http.StatusOK || !newer.v.Paused || newer.v.PausedAt == nil {
		t.Fatalf("the newer pause = %d %s", newer.code, newer.body)
	}
	if code != http.StatusOK || v.PausedAt == nil || !v.PausedAt.Equal(*newer.v.PausedAt) {
		t.Fatalf("the failed pause = %d %s, want the newer pause's mark", code, body)
	}
	if land == nil {
		t.Fatal("the failed pause sent no continue")
	}
	land() // the failed pause's continue reaches the agent now
	if !f.rn.agentStopped() {
		t.Fatal("a continue delivered after the newer pause's stop ran the agent while the run says paused")
	}
	// The failed pause's stop and continue, the newer pause's stop, and the stop again under its mark,
	// at a generation of its own.
	if got := f.rn.seenGens(); !slices.Equal(got, []int64{1, 1, 2, 3}) {
		t.Fatalf("generations = %v, want 1, 1, 2, 3", got)
	}
	if code, rv, body := f.do(t, http.MethodPost, "/resume"); code != http.StatusOK || rv.Paused {
		t.Fatalf("the newer pause's resume = %d %s", code, body)
	}
	if got := f.rn.seenGens(); got[len(got)-1] != 3 || f.rn.agentStopped() {
		t.Fatalf("generations = %v, stopped = %v: want the resume at 3 to run the agent", got, f.rn.agentStopped())
	}
}

// A runner or guest image older than the pause generation is never refused: the pause and resume work
// as before, and the session's audit row says fenced false, the case the docs name as unordered.
func TestDesktopSignIns_AnUnfencedRunnerPausesAsBeforeAndAuditsIt(t *testing.T) {
	f := newVMSignInFixture(t, "memory")
	f.rn.unfenced = true
	if code, v, body := f.do(t, http.MethodPost, "/pause"); code != http.StatusOK || !v.Paused || !f.rn.agentStopped() {
		t.Fatalf("pause = %d %s", code, body)
	}
	if code, v, body := f.do(t, http.MethodPost, "/resume"); code != http.StatusOK || v.Paused || f.rn.agentStopped() {
		t.Fatalf("resume = %d %s", code, body)
	}
	rows := f.signInRows()
	var d map[string]any
	if len(rows) != 1 || rows[0].Outcome != "success" || json.Unmarshal(rows[0].Data, &d) != nil || d["fenced"] != false {
		t.Fatalf("rows = %+v, want one success with fenced false", rows)
	}
}

// The generation is the row's, not this process's: a restarted wardynd resumes the pause at the
// generation it took, and its next pause takes the one after.
func TestDesktopSignIns_PauseGenerationSurvivesARestart(t *testing.T) {
	f := newVMSignInFixture(t, "memory")
	if code, _, body := f.do(t, http.MethodPost, "/pause"); code != http.StatusOK {
		t.Fatalf("pause = %d %s", code, body)
	}
	f.restart()
	if code, _, body := f.do(t, http.MethodPost, "/resume"); code != http.StatusOK {
		t.Fatalf("resume after a restart = %d %s", code, body)
	}
	f.restart()
	if code, _, body := f.do(t, http.MethodPost, "/pause"); code != http.StatusOK {
		t.Fatalf("pause after a second restart = %d %s", code, body)
	}
	if got := f.rn.seenGens(); !slices.Equal(got, []int64{1, 1, 2}) {
		t.Fatalf("generations = %v, want 1, 1, then 2", got)
	}
	if row, _, _ := f.st.DesktopVMSignIns(context.Background(), f.run.ID); row.PauseGeneration != 2 || row.PausedAt == nil {
		t.Fatalf("row = %+v, want the second pause's mark at generation 2", row)
	}
}

// wantSuperseded fails t unless rows hold one failure, stage lock_lost, superseded by the pause at at.
func wantSuperseded(t *testing.T, rows []types.AuditEvent, at time.Time) {
	t.Helper()
	n := 0
	for _, ev := range rows {
		var d struct {
			Stage        string     `json:"stage"`
			SupersededBy *time.Time `json:"superseded_by"`
		}
		if ev.Outcome == "failure" && json.Unmarshal(ev.Data, &d) == nil && d.Stage == "lock_lost" && d.SupersededBy != nil && d.SupersededBy.Equal(at) {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("desktop.sign_in.pause rows = %+v, want one lock_lost failure superseded by the pause at %v", rows, at)
	}
}

// A pause that loses the run's lock during its runner call and cannot take it again sends nothing:
// the agent may be left stopped with no mark (docs/operations/linux-vm-sandboxes.md says how to
// recover it), the failure is audited as lock_lost, and the answer is the lock's 503.
func TestDesktopSignIns_PauseThatCannotRetakeItsLockSendsNothing(t *testing.T) {
	f := newVMSignInFixture(t, "memory")
	drop := f.loseLocks()
	f.rn.during = func(_ context.Context, call string) {
		if call == "pause" {
			drop(true)
		}
	}
	code, _, body := f.do(t, http.MethodPost, "/pause")
	if code != http.StatusServiceUnavailable || !strings.Contains(body, reasonLockUnavailable) {
		t.Fatalf("pause = %d %s, want 503 %s", code, body, reasonLockUnavailable)
	}
	if got := f.rn.seen(); !slices.Equal(got, []string{"pause vm-1"}) || !f.rn.agentStopped() {
		t.Fatalf("runner calls = %v, want the pause and no continue", got)
	}
	if row, _, _ := f.st.DesktopVMSignIns(context.Background(), f.run.ID); row.PausedAt != nil {
		t.Fatalf("row = %+v, want no mark", row)
	}
	rows := f.signInRows()
	var d map[string]any
	if len(rows) != 1 || rows[0].Outcome != "failure" || json.Unmarshal(rows[0].Data, &d) != nil || d["stage"] != "lock_lost" {
		t.Fatalf("rows = %+v, want one lock_lost failure", rows)
	}
}

// A failed pause's continue is cancelled when the run's lock is lost during it: another pause may take
// the lock and stop the agent, and a continue landing after that would run the agent under its mark.
// The first pause takes the lock again and finds that newer mark. As its continue was sent, it stops
// the agent once more, under the lock it holds again, and sends nothing else, so the newer pause's
// agent stays stopped under its mark.
func TestDesktopSignIns_AContinueThatLosesItsLockIsCancelled(t *testing.T) {
	f := newVMSignInFixture(t, "memory")
	drop := f.loseLocks()
	f.rn.pauseErr = errors.New("guestagent: 502 Bad Gateway")
	var first atomic.Bool
	var cause, restopLock error
	var newer vmSignInAnswer
	newerDone, restops := false, 0
	f.rn.during = func(ctx context.Context, call string) {
		if call == "pause" && newerDone { // the first pause's stop, once the newer pause has answered
			restops++
			restopLock = f.srv.lockHeld(ctx)
			return
		}
		if call != "resume" || !first.CompareAndSwap(false, true) {
			return
		}
		drop(false)
		select {
		case <-ctx.Done():
			cause = context.Cause(ctx)
		case <-time.After(5 * time.Second):
		}
		f.rn.pmu.Lock()
		f.rn.pauseErr = nil
		f.rn.pmu.Unlock()
		newer.code, newer.v, newer.body = f.do(t, http.MethodPost, "/pause")
		newerDone = true
	}
	code, v, body := f.do(t, http.MethodPost, "/pause")
	if !errors.Is(cause, db.ErrLockLost) {
		t.Fatalf("the continue's context ended with %v, want it cancelled with the lost lock", cause)
	}
	if newer.code != http.StatusOK || !newer.v.Paused || newer.v.PausedAt == nil {
		t.Fatalf("the newer pause = %d %s", newer.code, newer.body)
	}
	if code != http.StatusOK || v.PausedAt == nil || !v.PausedAt.Equal(*newer.v.PausedAt) {
		t.Fatalf("the failed pause = %d %s, want the newer pause's mark", code, body)
	}
	if got := f.rn.seen(); !slices.Equal(got, []string{"pause vm-1", "resume vm-1", "pause vm-1", "pause vm-1"}) {
		t.Fatalf("runner calls = %v, want the failed pause, its cancelled continue, the newer pause and one stop again", got)
	}
	if restops != 1 || restopLock != nil {
		t.Fatalf("stops after the newer pause = %d, run lock %v: want one, sent under the lock taken again", restops, restopLock)
	}
	if !f.rn.agentStopped() {
		t.Fatal("the newer pause's agent is not stopped")
	}
	if row, _, _ := f.st.DesktopVMSignIns(context.Background(), f.run.ID); row.PausedAt == nil || !row.PausedAt.Equal(*newer.v.PausedAt) {
		t.Fatalf("row = %+v, want the newer pause's mark intact", row)
	}
	rows := f.signInRows()
	if len(rows) != 1 {
		t.Fatalf("rows = %+v, want only the failed pause's row", rows)
	}
	wantSuperseded(t, rows, *newer.v.PausedAt)
}

// A resume that loses the run's lock after its runner call clears no mark but its own: the session was
// resumed from another tab and a newer pause has marked the row since, so that mark stays for its own
// resume, and the newer pause's agent stays stopped. Its failure row names the pause that superseded it.
func TestDesktopSignIns_ResumeThatLostItsLockLeavesANewerPauseAlone(t *testing.T) {
	f := newVMSignInFixture(t, "memory")
	if code, _, body := f.do(t, http.MethodPost, "/pause"); code != http.StatusOK {
		t.Fatalf("pause = %d %s", code, body)
	}
	drop := f.loseLocks()
	var first atomic.Bool
	var newer vmSignInAnswer
	f.rn.during = func(_ context.Context, call string) {
		if call == "resume" && first.CompareAndSwap(false, true) {
			drop(false)
			if code, _, body := f.do(t, http.MethodPost, "/resume"); code != http.StatusOK {
				t.Errorf("the other tab's resume = %d %s", code, body)
			}
			newer.code, newer.v, newer.body = f.do(t, http.MethodPost, "/pause")
		}
	}
	code, v, body := f.do(t, http.MethodPost, "/resume")
	if newer.code != http.StatusOK || !newer.v.Paused || newer.v.PausedAt == nil {
		t.Fatalf("the newer pause = %d %s", newer.code, newer.body)
	}
	if code != http.StatusOK || !v.Paused || v.PausedAt == nil || !v.PausedAt.Equal(*newer.v.PausedAt) {
		t.Fatalf("the resume that lost its lock = %d %s, want the newer pause's mark", code, body)
	}
	if row, _, _ := f.st.DesktopVMSignIns(context.Background(), f.run.ID); row.PausedAt == nil || !row.PausedAt.Equal(*newer.v.PausedAt) {
		t.Fatalf("row = %+v, want the newer pause's mark", row)
	}
	if !f.rn.agentStopped() {
		t.Fatal("the newer pause's agent is not stopped")
	}
	rows := f.signInRows()
	if len(rows) != 2 || rows[0].Outcome != "success" {
		t.Fatalf("rows = %+v, want the other tab's success and this resume's failure", rows)
	}
	wantSuperseded(t, rows, *newer.v.PausedAt)
}

// A stop again that fails is answered as a failed pause, never with the newer pause's paused view: the
// agent may run under that mark. The failure row names the failed step and both pauses' times, the
// stop's error is in the server log, and the newer mark stays.
func TestDesktopSignIns_AFailedStopAgainIsNotAnsweredPaused(t *testing.T) {
	logs := captureSlog(t)
	f := newVMSignInFixture(t, "memory")
	drop := f.loseLocks()
	f.rn.pauseErr = errors.New("guestagent: 502 Bad Gateway")
	var first atomic.Bool
	var newer vmSignInAnswer
	f.rn.during = func(_ context.Context, call string) {
		if call != "resume" || !first.CompareAndSwap(false, true) {
			return
		}
		drop(false)
		f.rn.pmu.Lock()
		f.rn.pauseErr = nil
		f.rn.pmu.Unlock()
		newer.code, newer.v, newer.body = f.do(t, http.MethodPost, "/pause")
		f.rn.pmu.Lock()
		f.rn.pauseErr = errors.New("guestagent: no route to host") // the stop again fails
		f.rn.pmu.Unlock()
	}
	code, _, body := f.do(t, http.MethodPost, "/pause")
	if newer.code != http.StatusOK || newer.v.PausedAt == nil {
		t.Fatalf("the newer pause = %d %s", newer.code, newer.body)
	}
	if code != http.StatusBadGateway || !strings.Contains(body, reasonDesktopSignInsPauseFailed) {
		t.Fatalf("pause = %d %s, want the failed pause's 502, not a paused view", code, body)
	}
	if got := f.rn.seen(); !slices.Equal(got, []string{"pause vm-1", "resume vm-1", "pause vm-1", "pause vm-1"}) {
		t.Fatalf("runner calls = %v, want the failed pause, its continue, the newer pause and the failed stop again", got)
	}
	if row, _, _ := f.st.DesktopVMSignIns(context.Background(), f.run.ID); row.PausedAt == nil || !row.PausedAt.Equal(*newer.v.PausedAt) {
		t.Fatalf("row = %+v, want the newer pause's mark intact", row)
	}
	rows := f.signInRows()
	var d struct {
		Stage        string     `json:"stage"`
		Error        string     `json:"error"`
		PausedAt     *time.Time `json:"paused_at"`
		SupersededBy *time.Time `json:"superseded_by"`
	}
	if len(rows) != 1 || rows[0].Outcome != "failure" || json.Unmarshal(rows[0].Data, &d) != nil || d.Stage != "restop" ||
		d.Error != auditStepStopAgain || d.PausedAt == nil || d.SupersededBy == nil || !d.SupersededBy.Equal(*newer.v.PausedAt) {
		t.Fatalf("rows = %+v, want one restop failure naming both pauses and the failed step", rows)
	}
	if !strings.Contains(logs.String(), "no route to host") {
		t.Errorf("log = %q, want the stop again's error", logs.String())
	}
}

// A failed pause's continue is cancelled when the run's lock is lost even after the person's tab has
// closed: the lock's context then keeps the tab's cause, so the lock itself is asked. Holding the lock
// again with the row unmarked, the pause sends the continue once more.
func TestDesktopSignIns_AContinueIsCancelledOnALockLostAfterTheTabClosed(t *testing.T) {
	f := newVMSignInFixture(t, "memory")
	drop := f.loseLocks()
	f.rn.pauseErr = errors.New("guestagent: 502 Bad Gateway")
	tab, closeTab := context.WithCancel(context.Background())
	defer closeTab()
	var first atomic.Bool
	var cause error
	f.rn.during = func(ctx context.Context, call string) {
		if call != "resume" || !first.CompareAndSwap(false, true) {
			return
		}
		closeTab()
		drop(false)
		select {
		case <-ctx.Done():
			cause = context.Cause(ctx)
		case <-time.After(5 * time.Second):
		}
	}
	w := doSSOCtx(t, f.srv, tab, http.MethodPost, "/api/v1/runs/"+f.run.ID.String()+"/desktop/sign-ins/pause", f.cookie, "")
	if !errors.Is(cause, db.ErrLockLost) {
		t.Fatalf("the continue's context ended with %v, want it cancelled with the lost lock", cause)
	}
	if w.Code != http.StatusBadGateway || !strings.Contains(w.Body.String(), reasonDesktopSignInsPauseFailed) {
		t.Fatalf("pause = %d %s, want the failed pause's 502", w.Code, w.Body.String())
	}
	if got := f.rn.seen(); !slices.Equal(got, []string{"pause vm-1", "resume vm-1", "resume vm-1"}) || f.rn.agentStopped() {
		t.Fatalf("runner calls = %v, want the failed pause, its cancelled continue and one under the lock taken again", got)
	}
}

// A resume whose continue answers an error, with the run's lock lost during it, is reconciled as one
// that answered: a newer pause has marked the row since, and the continue may have landed after its
// stop. The resume takes the lock again, stops the agent once more under it, and leaves that pause's
// mark.
func TestDesktopSignIns_AFailedResumeThatLostItsLockStopsTheAgentAgain(t *testing.T) {
	f := newVMSignInFixture(t, "memory")
	if code, _, body := f.do(t, http.MethodPost, "/pause"); code != http.StatusOK {
		t.Fatalf("pause = %d %s", code, body)
	}
	drop := f.loseLocks()
	var first atomic.Bool
	var restopLock error
	var newer vmSignInAnswer
	newerDone, restops := false, 0
	f.rn.during = func(ctx context.Context, call string) {
		if call == "pause" && newerDone { // the resume's stop, once the newer pause has answered
			restops++
			restopLock = f.srv.lockHeld(ctx)
			return
		}
		if call != "resume" || !first.CompareAndSwap(false, true) {
			return
		}
		drop(false)
		if code, _, body := f.do(t, http.MethodPost, "/resume"); code != http.StatusOK {
			t.Errorf("the other tab's resume = %d %s", code, body)
		}
		newer.code, newer.v, newer.body = f.do(t, http.MethodPost, "/pause")
		newerDone = true
		f.rn.pmu.Lock()
		f.rn.resumeErr = errors.New("guestagent: connection reset by peer") // this resume's answer is lost
		f.rn.pmu.Unlock()
	}
	code, v, body := f.do(t, http.MethodPost, "/resume")
	if newer.code != http.StatusOK || !newer.v.Paused || newer.v.PausedAt == nil {
		t.Fatalf("the newer pause = %d %s", newer.code, newer.body)
	}
	if code != http.StatusOK || v.PausedAt == nil || !v.PausedAt.Equal(*newer.v.PausedAt) {
		t.Fatalf("the failed resume = %d %s, want the newer pause's mark", code, body)
	}
	if restops != 1 || restopLock != nil {
		t.Fatalf("stops after the newer pause = %d, run lock %v: want one, sent under the lock taken again", restops, restopLock)
	}
	if !f.rn.agentStopped() {
		t.Fatal("the newer pause's agent is not stopped")
	}
	if row, _, _ := f.st.DesktopVMSignIns(context.Background(), f.run.ID); row.PausedAt == nil || !row.PausedAt.Equal(*newer.v.PausedAt) {
		t.Fatalf("row = %+v, want the newer pause's mark intact", row)
	}
	rows := f.signInRows()
	if len(rows) != 2 || rows[0].Outcome != "success" {
		t.Fatalf("rows = %+v, want the other tab's success and this resume's failure", rows)
	}
	wantSuperseded(t, rows, *newer.v.PausedAt)
}

// A resume that loses the run's lock after its runner call and cannot take it again clears nothing:
// the mark stays for a resume that can record it, the failure is audited as lock_lost, and the answer
// is 503.
func TestDesktopSignIns_ResumeThatCannotRetakeItsLockLeavesTheMark(t *testing.T) {
	f := newVMSignInFixture(t, "memory")
	code, paused, body := f.do(t, http.MethodPost, "/pause")
	if code != http.StatusOK || paused.PausedAt == nil {
		t.Fatalf("pause = %d %s", code, body)
	}
	drop := f.loseLocks()
	f.rn.during = func(_ context.Context, call string) {
		if call == "resume" {
			drop(true)
		}
	}
	code, _, body = f.do(t, http.MethodPost, "/resume")
	if code != http.StatusServiceUnavailable || !strings.Contains(body, reasonDesktopSignInsResumeFailed) {
		t.Fatalf("resume = %d %s, want 503 %s", code, body, reasonDesktopSignInsResumeFailed)
	}
	if row, _, _ := f.st.DesktopVMSignIns(context.Background(), f.run.ID); row.PausedAt == nil || !row.PausedAt.Equal(*paused.PausedAt) {
		t.Fatalf("row = %+v, want the pause's mark intact", row)
	}
	rows := f.signInRows()
	var d map[string]any
	if len(rows) != 1 || rows[0].Outcome != "failure" || json.Unmarshal(rows[0].Data, &d) != nil || d["stage"] != "lock_lost" {
		t.Fatalf("rows = %+v, want one lock_lost failure", rows)
	}
}

// vmSignInDesktopStore is the desktop harness's store with VM sign-in rows; vmSignInDesktopRunner is its
// runner with a guest agent that stops and continues the agent.
type vmSignInDesktopStore struct {
	*desktopClosedStore
	store.DesktopVMSignInStore
	store.OpenTakeoverStore
}

type vmSignInDesktopRunner struct {
	*desktopFakeRunner
	runner.AgentPauser
}

// vmSignInDesktop is vmDesktopRun with the run's sign-in row and a guest agent that stops it. The open
// stream re-reads the row only when the test sends on recheck.
type vmSignInDesktop struct {
	h       *uiHarness
	dr      *desktopFakeRunner
	send    chan []byte
	st      *vmSignInTestStore
	guest   *pauseFakeRunner
	recheck chan chan struct{}
}

func newVMSignInDesktop(t *testing.T, row store.DesktopVMSignIns) *vmSignInDesktop {
	t.Helper()
	h, dr, send, _ := vmDesktopRun(t)
	d := &vmSignInDesktop{h: h, dr: dr, send: send, recheck: make(chan chan struct{}),
		st:    &vmSignInTestStore{uiMemStore: h.store, rows: map[uuid.UUID]store.DesktopVMSignIns{h.run.ID: row}},
		guest: &pauseFakeRunner{sshFakeRunner: h.runner, stopped: row.PausedAt != nil}}
	h.srv.cfg.Store = vmSignInDesktopStore{desktopClosedStore: h.srv.cfg.Store.(*desktopClosedStore), DesktopVMSignInStore: d.st,
		OpenTakeoverStore: d.st}
	h.srv.cfg.Runner = vmSignInDesktopRunner{desktopFakeRunner: dr, AgentPauser: d.guest}
	h.srv.vmSignInTick = d.recheck
	return d
}

// signIn answers POST .../desktop/sign-ins/<action> ("pause" or "resume") on srv as the run's owner,
// called past the router: the UI harness serves no SSO routes.
func (d *vmSignInDesktop) signIn(srv *Server, action string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/api/v1/runs/"+d.h.run.ID.String()+"/desktop/sign-ins/"+action, nil)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("id", d.h.run.ID.String())
	w := httptest.NewRecorder()
	answer := srv.handleResumeDesktopAgent
	if action == "pause" {
		answer = srv.handlePauseDesktopAgent
	}
	answer(w, r.WithContext(context.WithValue(withOIDCHuman(r.Context(), d.h.owner), chi.RouteCtxKey, rctx)))
	return w
}

// startReread has the open stream recheck the row once, as its vmSignInRecheck ticker does: done is
// closed once that read has answered, or at once when one was still in flight.
func (d *vmSignInDesktop) startReread(t *testing.T) (done chan struct{}) {
	t.Helper()
	done = make(chan struct{})
	select {
	case d.recheck <- done:
	case <-time.After(5 * time.Second):
		t.Fatal("no desktop stream took the re-read")
	}
	return done
}

// reread is startReread, waiting for its answer.
func (d *vmSignInDesktop) reread(t *testing.T) {
	t.Helper()
	recvSlotEvent(t, d.startReread(t), "the stream's re-read")
}

// signInHeld reports whether srv holds run's desktop recording paused for a sign-in or an unread mark.
func signInHeld(srv *Server, run uuid.UUID) bool {
	return len(srv.desktopRecs.heldWith(run, "vm-sign-in")) > 0
}

// A pause's hold on the desktop recording is one process's memory; the row's mark is not. A server that
// never saw the pause, as after a restart, holds a desktop that connects while the row says paused: what
// the VM sends is not recorded until the resume, and is recorded again after it.
func TestDesktopSignIns_RestartedServerHoldsANewDesktopUntilTheResume(t *testing.T) {
	at := time.Now().UTC()
	d := newVMSignInDesktop(t, store.DesktopVMSignIns{Store: "memory", PausedBy: "someone", PausedAt: &at})
	h := d.h
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	v := openVMDesktop(t, ctx, h, d.dr)
	if !signInHeld(h.srv, h.run.ID) {
		t.Fatal("a desktop that connected while the row says paused is not held")
	}
	d.send <- vmFBU // sent while the sign-in pause is open: the viewer sees it, the recording does not
	v.read(len(vmFBU))
	if w := d.signIn(h.srv, "resume"); w.Code != http.StatusOK {
		t.Fatalf("resume = %d %s", w.Code, w.Body.String())
	}
	if d.guest.agentStopped() || signInHeld(h.srv, h.run.ID) {
		t.Fatal("the resume left the agent stopped or the desktop recording held")
	}
	d.send <- []byte("\x02\x02") // two Bells, after the resume
	v.read(2)
	endVMDesktop(t, h, v, d.send)

	_, pb, kept := storedVMRecording(t, h)
	if want := vmHandshake() + "\x02\x02"; kept != want {
		t.Errorf("recorded frames = %q, want the handshake and the Bells after the resume %q", kept, want)
	}
	if len(pb.Gaps) != 1 || pb.Gaps[0].Reason != desktopPauseSignin || pb.Gaps[0].EndMS == 0 {
		t.Errorf("playback gaps = %+v, want one closed %q gap", pb.Gaps, desktopPauseSignin)
	}
}

// A pause answered on another replica reaches a desktop already open on this one at the stream's next
// re-read of the row (every vmSignInRecheck), and so does the resume: nothing the VM sends in between
// is recorded, and what it sends before and after is.
func TestDesktopSignIns_APauseOnAnotherReplicaHoldsAnOpenDesktop(t *testing.T) {
	d := newVMSignInDesktop(t, store.DesktopVMSignIns{Store: "memory"})
	h := d.h
	other := New(h.srv.cfg) // another replica over the same database and runner
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	v := openVMDesktop(t, ctx, h, d.dr)
	d.send <- []byte("\x02") // a Bell before the pause
	v.read(1)
	if w := d.signIn(other, "pause"); w.Code != http.StatusOK {
		t.Fatalf("pause on the other replica = %d %s", w.Code, w.Body.String())
	}
	d.reread(t)
	if !signInHeld(h.srv, h.run.ID) {
		t.Fatal("a pause answered on another replica did not hold this replica's open desktop at its re-read")
	}
	d.send <- vmFBU // sent while the pause is open
	v.read(len(vmFBU))
	if w := d.signIn(other, "resume"); w.Code != http.StatusOK {
		t.Fatalf("resume on the other replica = %d %s", w.Code, w.Body.String())
	}
	d.reread(t)
	if signInHeld(h.srv, h.run.ID) {
		t.Fatal("the resume on another replica left this replica's desktop recording held after its re-read")
	}
	d.send <- []byte("\x02\x02") // two Bells after the resume
	v.read(2)
	endVMDesktop(t, h, v, d.send)

	_, pb, kept := storedVMRecording(t, h)
	if want := vmHandshake() + "\x02" + "\x02\x02"; kept != want {
		t.Errorf("recorded frames = %q, want the handshake and the Bells either side of the pause %q", kept, want)
	}
	if len(pb.Gaps) != 1 || pb.Gaps[0].Reason != desktopPauseSignin || pb.Gaps[0].EndMS == 0 {
		t.Errorf("playback gaps = %+v, want one closed %q gap", pb.Gaps, desktopPauseSignin)
	}
}

// A recorded VM desktop whose sign-in mark cannot be read is refused with 503 before the runner is
// dialled: it is never recorded on a state nobody read.
func TestDesktopSignIns_AnUnreadableMarkRefusesTheDesktop(t *testing.T) {
	d := newVMSignInDesktop(t, store.DesktopVMSignIns{Store: "memory"})
	h := d.h
	srv := httptest.NewServer(h.gateway)
	t.Cleanup(srv.Close)
	c := desktopCookie(t, h.enterDesktop(h.ticket(h.run.ID, h.owner, oidc.RoleUser)))
	d.st.setReadErr(errors.New("store: pool closed"))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, resp, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+desktopPath(h, uiDesktopRFB),
		&websocket.DialOptions{HTTPHeader: http.Header{"Cookie": {c.Name + "=" + c.Value}}})
	if err == nil || resp == nil || resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("dial = %v %v, want a 503 refusal", resp, err)
	}
	if body, _ := io.ReadAll(resp.Body); !strings.Contains(string(body), reasonDesktopSignInsUnavailable) || !strings.Contains(string(body), desktopSignInsUnreadableMsg) {
		t.Fatalf("refusal = %s, want %s", body, reasonDesktopSignInsUnavailable)
	}
	select {
	case ref := <-d.dr.dialled:
		t.Fatalf("dialled %q with the sign-in mark unreadable", ref)
	default:
	}
}

// A Linux VM run's declared noVNC app shows the same screen as its display and is admitted as the
// display is: a server that never saw the pause, as after a restart, holds the app relay's recording
// from the first frame while the row marks one, so nothing the desktop sends then is recorded.
func TestDesktopSignIns_AVMsNoVNCAppHoldsAPersistedPause(t *testing.T) {
	offered, pasted := make(chan string, 1), make(chan []byte, 1)
	h := desktopHarness(t, rfbDesktopBackend(t, offered, pasted, false), nil)
	h.run.MachineKind, h.run.RecordingLevel = types.MachineLinuxVM, types.RecordingScreenActions
	h.store.putRun(h.run)
	h.srv.cfg.RecordingStore = fsRecordingStore(t)
	at := time.Now().UTC()
	h.srv.cfg.Store = &vmSignInTestStore{uiMemStore: h.store,
		rows: map[uuid.UUID]store.DesktopVMSignIns{h.run.ID: {Store: "memory", PausedBy: "someone", PausedAt: &at}}}
	ds := openDesktop(t, h, desktopApp)
	if ds.resp.StatusCode != http.StatusSwitchingProtocols {
		body, _ := io.ReadAll(ds.resp.Body)
		t.Fatalf("upgrade = %d %s, want 101", ds.resp.StatusCode, body)
	}
	<-offered
	if next, err := readWSFrame(ds.br); err != nil || string(next) != "\x02" {
		t.Fatalf("after ServerInit the browser got %q (err %v), want the Bell", next, err)
	}
	_ = ds.conn.Close()
	_, pb, kept := storedVMRecording(t, h)
	if kept != vmHandshake() {
		t.Errorf("recorded frames = %q, want only the handshake: the Bell came while the pause was open", kept)
	}
	if len(pb.Gaps) != 1 || pb.Gaps[0].Reason != desktopPauseSignin {
		t.Errorf("playback gaps = %+v, want one %q gap", pb.Gaps, desktopPauseSignin)
	}
}

// A Linux VM run's noVNC app whose sign-in mark cannot be read is refused with the display's 503
// before any exec: neither the app's launcher probe (uiEnsureApp) nor the relay's dial runs on a mark
// nobody read.
func TestDesktopSignIns_AnUnreadableMarkRefusesAVMsNoVNCApp(t *testing.T) {
	offered, pasted := make(chan string, 1), make(chan []byte, 1)
	h := desktopHarness(t, rfbDesktopBackend(t, offered, pasted, false), nil)
	h.run.MachineKind, h.run.RecordingLevel = types.MachineLinuxVM, types.RecordingScreenActions
	h.store.putRun(h.run)
	h.srv.cfg.RecordingStore = fsRecordingStore(t)
	st := &vmSignInTestStore{uiMemStore: h.store, rows: map[uuid.UUID]store.DesktopVMSignIns{h.run.ID: {Store: "memory"}}}
	h.srv.cfg.Store = st
	cookie := h.openAppSession(desktopApp)
	var execs atomic.Int32
	h.runner.mu.Lock()
	next := h.runner.execFn
	h.runner.execFn = func(spec runner.ExecSpec) (*runner.ExecSession, error) {
		execs.Add(1)
		return next(spec)
	}
	h.runner.mu.Unlock()
	st.setReadErr(errors.New("store: pool closed"))
	ds := upgradeAppWith(t, h, desktopApp, cookie)
	body, _ := io.ReadAll(ds.resp.Body)
	if ds.resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(body), reasonDesktopSignInsUnavailable) {
		t.Fatalf("upgrade = %d %s, want 503 %s", ds.resp.StatusCode, body, reasonDesktopSignInsUnavailable)
	}
	if n := execs.Load(); n != 0 {
		t.Fatalf("%d exec(s) issued with the sign-in mark unreadable, want none", n)
	}
	select {
	case got := <-offered:
		t.Fatalf("the desktop saw an upgrade (offer %q) with the sign-in mark unreadable", got)
	default:
	}
}

// rfbAppBackend is rfbDesktopBackend's desktop with nothing after ServerInit until the test sends it:
// each message on send is one server frame, and the desktop closes when send does.
func rfbAppBackend(t *testing.T, send <-chan []byte) http.Handler {
	t.Helper()
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, _, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Errorf("backend hijack: %v", err)
			return
		}
		defer conn.Close()
		if _, err := io.WriteString(conn, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n"); err != nil {
			return
		}
		br := bufio.NewReader(conn)
		for _, msg := range [][]byte{[]byte("RFB 003.008\n"), {1, 1}, {0, 0, 0, 0}} {
			if _, err := conn.Write(wsFrame(msg, false)); err != nil {
				return
			}
			if _, err := readWSFrame(br); err != nil {
				return
			}
		}
		if _, err := conn.Write(wsFrame(rfbServerInit(), false)); err != nil {
			return
		}
		for m := range send {
			if _, err := conn.Write(wsFrame(m, false)); err != nil {
				return
			}
		}
	})
}

// A Linux VM run's noVNC app opened unpaused is held by a pause answered on another replica at the
// relay's next re-read of the row, as the display is: what the desktop sends before the pause is
// recorded, and what it sends after the re-read is not.
func TestDesktopSignIns_APauseOnAnotherReplicaHoldsAnOpenVMNoVNCApp(t *testing.T) {
	send := make(chan []byte, 4)
	h := desktopHarness(t, rfbAppBackend(t, send), nil)
	h.run.MachineKind, h.run.RecordingLevel = types.MachineLinuxVM, types.RecordingScreenActions
	h.store.putRun(h.run)
	h.srv.cfg.RecordingStore = fsRecordingStore(t)
	d := &vmSignInDesktop{h: h, recheck: make(chan chan struct{}),
		st:    &vmSignInTestStore{uiMemStore: h.store, rows: map[uuid.UUID]store.DesktopVMSignIns{h.run.ID: {Store: "memory"}}},
		guest: &pauseFakeRunner{sshFakeRunner: h.runner}}
	h.srv.cfg.Store, h.srv.cfg.Runner = d.st, d.guest
	h.srv.vmSignInTick = d.recheck
	other := New(h.srv.cfg) // another replica over the same database and runner
	ds := openDesktop(t, h, desktopApp)
	if ds.resp.StatusCode != http.StatusSwitchingProtocols {
		body, _ := io.ReadAll(ds.resp.Body)
		t.Fatalf("upgrade = %d %s, want 101", ds.resp.StatusCode, body)
	}
	send <- []byte{2} // a Bell before the pause
	if next, err := readWSFrame(ds.br); err != nil || string(next) != "\x02" {
		t.Fatalf("before the pause the browser got %q (err %v), want the Bell", next, err)
	}
	if w := d.signIn(other, "pause"); w.Code != http.StatusOK {
		t.Fatalf("pause on the other replica = %d %s", w.Code, w.Body.String())
	}
	d.reread(t)
	if !signInHeld(h.srv, h.run.ID) {
		t.Fatal("a pause answered on another replica did not hold this replica's open noVNC app at its re-read")
	}
	send <- vmFBU // sent after the re-read: the viewer sees it, the recording does not
	if next, err := readWSFrame(ds.br); err != nil || string(next) != string(vmFBU) {
		t.Fatalf("after the re-read the browser got %q (err %v), want the FramebufferUpdate", next, err)
	}
	close(send)
	_ = ds.conn.Close()
	_, pb, kept := storedVMRecording(t, h)
	if want := vmHandshake() + "\x02"; kept != want {
		t.Errorf("recorded frames = %q, want the handshake and the Bell before the pause %q", kept, want)
	}
	if len(pb.Gaps) != 1 || pb.Gaps[0].Reason != desktopPauseSignin {
		t.Errorf("playback gaps = %+v, want one %q gap", pb.Gaps, desktopPauseSignin)
	}
}

// An open stream whose re-read of the row fails keeps no frames until a re-read answers: it never
// records on a state nobody read.
func TestDesktopSignIns_AnUnreadableMarkMidStreamHoldsTheRecording(t *testing.T) {
	d := newVMSignInDesktop(t, store.DesktopVMSignIns{Store: "memory"})
	h := d.h
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	v := openVMDesktop(t, ctx, h, d.dr)
	d.st.setReadErr(errors.New("store: pool closed"))
	d.reread(t)
	if !signInHeld(h.srv, h.run.ID) {
		t.Fatal("a stream whose re-read failed kept recording")
	}
	d.send <- vmFBU // sent while the mark cannot be read
	v.read(len(vmFBU))
	d.st.setReadErr(nil)
	d.reread(t)
	if signInHeld(h.srv, h.run.ID) {
		t.Fatal("a re-read that answered left the recording held")
	}
	d.send <- []byte("\x02\x02")
	v.read(2)
	endVMDesktop(t, h, v, d.send)
	_, pb, kept := storedVMRecording(t, h)
	if kept != vmHandshake()+"\x02\x02" {
		t.Errorf("recorded frames = %q, want only the handshake and the Bells once the mark was read", kept)
	}
	if want := "Wardyn could not read whether you had taken over"; len(pb.Gaps) != 1 || pb.Gaps[0].Reason != want {
		t.Errorf("playback gaps = %+v, want one %q gap", pb.Gaps, want)
	}
}

// A re-read that stalls never keeps the stream recording: at the next recheck, with it still
// unanswered, the mark is unknown, so nothing the VM sends is kept until a re-read answers, and once
// one answers unpaused the frames are kept again.
func TestDesktopSignIns_AStalledReReadHoldsTheRecording(t *testing.T) {
	d := newVMSignInDesktop(t, store.DesktopVMSignIns{Store: "memory"})
	h := d.h
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	v := openVMDesktop(t, ctx, h, d.dr)
	entered, release := make(chan struct{}), make(chan struct{})
	d.st.setOnRead(func(context.Context) func() {
		d.st.setOnRead(nil)
		close(entered)
		<-release // a read that ignores its deadline, as a wedged pool might
		return nil
	})
	unstall := sync.OnceFunc(func() { close(release) })
	t.Cleanup(unstall)
	stalled := d.startReread(t)
	recvSlotEvent(t, entered, "the re-read reaching the store")
	d.reread(t) // the next recheck finds it unanswered
	if !signInHeld(h.srv, h.run.ID) {
		t.Fatal("a stream whose re-read stalled kept recording")
	}
	d.send <- vmFBU // sent while the mark is unknown
	v.read(len(vmFBU))
	unstall()
	recvSlotEvent(t, stalled, "the stalled re-read's answer")
	if signInHeld(h.srv, h.run.ID) {
		t.Fatal("a re-read that answered unpaused left the recording held")
	}
	d.send <- []byte("\x02\x02")
	v.read(2)
	endVMDesktop(t, h, v, d.send)
	if _, _, kept := storedVMRecording(t, h); kept != vmHandshake()+"\x02\x02" {
		t.Errorf("recorded frames = %q, want only the handshake and the Bells once a re-read answered", kept)
	}
}

// resumeGateRecorder passes every audit row to its recorder, except that once armed the next
// desktop.recording.resume row waits for gate, after closing entered.
type resumeGateRecorder struct {
	audit.Recorder
	mu            sync.Mutex
	entered, gate chan struct{}
}

func (g *resumeGateRecorder) Record(ctx context.Context, ev types.AuditEvent) error {
	g.mu.Lock()
	entered, gate := g.entered, g.gate
	if ev.Action == "desktop.recording.resume" {
		g.entered, g.gate = nil, nil
	} else {
		entered, gate = nil, nil
	}
	g.mu.Unlock()
	if entered != nil {
		close(entered)
		<-gate
	}
	return g.Recorder.Record(ctx, ev)
}

// A recheck that finds a re-read in flight just after that read answered unpaused, its release still
// being written, does not hold the recording again on it: the hold is applied after the answer.
func TestDesktopSignIns_AStalledHoldAfterTheAnswerIsNotReapplied(t *testing.T) {
	d := newVMSignInDesktop(t, store.DesktopVMSignIns{Store: "memory"})
	h := d.h
	g := &resumeGateRecorder{Recorder: h.srv.cfg.Audit}
	h.srv.cfg.Audit = g
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	v := openVMDesktop(t, ctx, h, d.dr)
	entered, release := make(chan struct{}), make(chan struct{})
	d.st.setOnRead(func(context.Context) func() {
		d.st.setOnRead(nil)
		close(entered)
		<-release
		return nil
	})
	unstall := sync.OnceFunc(func() { close(release) })
	t.Cleanup(unstall)
	stalled := d.startReread(t)
	recvSlotEvent(t, entered, "the re-read reaching the store")
	d.reread(t) // the next recheck finds it unanswered and holds
	if !signInHeld(h.srv, h.run.ID) {
		t.Fatal("a stream whose re-read stalled kept recording")
	}
	resuming, gate := make(chan struct{}), make(chan struct{})
	open := sync.OnceFunc(func() { close(gate) })
	t.Cleanup(open)
	g.mu.Lock()
	g.entered, g.gate = resuming, gate
	g.mu.Unlock()
	unstall()
	recvSlotEvent(t, resuming, "the answer's release writing its row")
	late := d.startReread(t) // the read is still in flight: its release has not returned
	open()
	recvSlotEvent(t, stalled, "the stalled re-read's answer")
	recvSlotEvent(t, late, "the late recheck")
	if signInHeld(h.srv, h.run.ID) {
		t.Fatal("a recheck decided before the answer held the recording again after it")
	}
	endVMDesktop(t, h, v, d.send)
}

// A re-read the store answers only after its deadline counts as unread, whatever it says: a pause may
// have marked the row since. The recording stays held until a re-read answers in time.
func TestDesktopSignIns_AReReadAnsweredPastItsDeadlineHoldsTheRecording(t *testing.T) {
	d := newVMSignInDesktop(t, store.DesktopVMSignIns{Store: "memory"})
	h := d.h
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	v := openVMDesktop(t, ctx, h, d.dr)
	d.st.setOnRead(func(rctx context.Context) func() {
		d.st.setOnRead(nil)
		<-rctx.Done() // released only once the read's own deadline has passed; it then answers unpaused
		return nil
	})
	d.reread(t)
	if !signInHeld(h.srv, h.run.ID) {
		t.Fatal("a re-read answered past its deadline let the stream keep recording")
	}
	d.send <- vmFBU // sent while the mark is unknown
	v.read(len(vmFBU))
	d.reread(t) // answers in time, unpaused
	if signInHeld(h.srv, h.run.ID) {
		t.Fatal("a re-read that answered in time left the recording held")
	}
	d.send <- []byte("\x02\x02")
	v.read(2)
	endVMDesktop(t, h, v, d.send)
	if _, _, kept := storedVMRecording(t, h); kept != vmHandshake()+"\x02\x02" {
		t.Errorf("recorded frames = %q, want only the handshake and the Bells once a re-read answered in time", kept)
	}
}

// A resume that clears the mark between the stream's first read of it and the hold that read takes
// leaves the stream unheld: the second read ends the hold of the pause that is over.
func TestDesktopSignIns_AResumeRacingTheOpeningHoldEndsUnheld(t *testing.T) {
	at := time.Now().UTC()
	d := newVMSignInDesktop(t, store.DesktopVMSignIns{Store: "memory", PausedBy: "someone", PausedAt: &at})
	h := d.h
	reads := 0
	d.st.setOnRead(func(context.Context) func() {
		if reads++; reads != 1 {
			return nil
		}
		return func() { // the first read has answered paused: the resume lands before its hold is taken
			if w := d.signIn(h.srv, "resume"); w.Code != http.StatusOK {
				t.Errorf("resume = %d %s", w.Code, w.Body.String())
			}
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	v := openVMDesktop(t, ctx, h, d.dr)
	d.st.setOnRead(nil)
	if signInHeld(h.srv, h.run.ID) {
		t.Fatal("a resume that raced the opening hold left the desktop recording held")
	}
	d.send <- []byte("\x02\x02")
	v.read(2)
	endVMDesktop(t, h, v, d.send)
	if _, _, kept := storedVMRecording(t, h); kept != vmHandshake()+"\x02\x02" {
		t.Errorf("recorded frames = %q, want the handshake and the Bells", kept)
	}
}

// A read of the row that is stale by the time it acts ends only the hold of the pause it saw over,
// never a newer pause's. The stream's first read takes the open pause's hold; a resume ends it before
// the second read, and a new pause marks the row and takes its own hold just after that read has
// answered unpaused. The second read's release must leave the new pause's hold, so nothing the VM
// sends during it is recorded.
func TestDesktopSignIns_AStaleReadNeverEndsANewerPausesHold(t *testing.T) {
	at := time.Now().UTC().Add(-time.Minute)
	d := newVMSignInDesktop(t, store.DesktopVMSignIns{Store: "memory", PausedBy: "someone", PausedAt: &at})
	h := d.h
	reads := 0
	d.st.setOnRead(func(context.Context) func() {
		if reads++; reads != 2 {
			return nil
		}
		d.st.setOnRead(nil)
		if w := d.signIn(h.srv, "resume"); w.Code != http.StatusOK { // before the second read
			t.Errorf("resume = %d %s", w.Code, w.Body.String())
		}
		return func() { // the second read has answered unpaused: a new pause lands before it acts
			if w := d.signIn(h.srv, "pause"); w.Code != http.StatusOK {
				t.Errorf("new pause = %d %s", w.Code, w.Body.String())
			}
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	v := openVMDesktop(t, ctx, h, d.dr)
	if row, _, _ := d.st.DesktopVMSignIns(ctx, h.run.ID); row.PausedAt == nil || row.PausedAt.Equal(at) {
		t.Fatalf("row = %+v, want the new pause's mark", row)
	}
	if !signInHeld(h.srv, h.run.ID) {
		t.Fatal("the stream's stale read ended the new pause's hold on the desktop recording")
	}
	d.send <- vmFBU // sent during the new pause
	v.read(len(vmFBU))
	if w := d.signIn(h.srv, "resume"); w.Code != http.StatusOK {
		t.Fatalf("resume = %d %s", w.Code, w.Body.String())
	}
	d.send <- []byte("\x02\x02")
	v.read(2)
	endVMDesktop(t, h, v, d.send)
	if _, _, kept := storedVMRecording(t, h); kept != vmHandshake()+"\x02\x02" {
		t.Errorf("recorded frames = %q, want the handshake and the Bells after the new pause's resume", kept)
	}
}

// openWatch opens a recorded desktop stream's watch on d's run as serveDesktopRFB does, its own two
// reads first, and waits until it is one of want streams at the run's shared re-read. end closes it as
// the stream's close does; the test's cleanup closes it too.
func (d *vmSignInDesktop) openWatch(t *testing.T, want int) (w *vmSignInWatch, end func()) {
	t.Helper()
	w, err := d.h.srv.watchVMSignIn(context.Background(), d.h.run.ID)
	if err != nil || w == nil {
		t.Fatalf("watch: %v (none: %t), want one", err, w == nil)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go w.watch(ctx)
	waitVMSignInStreams(t, d.h.srv, d.h.run.ID, want)
	end = sync.OnceFunc(func() { cancel(); w.stop() })
	t.Cleanup(end)
	return w, end
}

// waitVMSignInStreams waits until srv's shared re-read of run has n open streams (0: no reader).
func waitVMSignInStreams(t *testing.T, srv *Server, run uuid.UUID, n int) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		srv.vmSignInMu.Lock()
		got := 0
		if r := srv.vmSignInReaders[run]; r != nil {
			got = len(r.streams)
		}
		srv.vmSignInMu.Unlock()
		if got == n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the run's shared re-read has %d streams, want %d", got, n)
		}
	}
}

// Two recorded streams open on one run share its re-read: each makes its own two reads as it opens,
// and after that each recheck reads the run once, not once per stream. A re-read that fails holds
// both streams' recordings, and the next one that answers ends both holds.
func TestDesktopSignIns_StreamsOnOneRunShareEachReRead(t *testing.T) {
	d := newVMSignInDesktop(t, store.DesktopVMSignIns{Store: "memory"})
	h := d.h
	var reads atomic.Int64
	d.st.setOnRead(func(context.Context) func() { reads.Add(1); return nil })
	a, _ := d.openWatch(t, 1)
	b, _ := d.openWatch(t, 2)
	if n := reads.Load(); n != 4 {
		t.Fatalf("reads as the two streams opened = %d, want each stream's own two (4)", n)
	}
	d.reread(t)
	d.reread(t)
	if n := reads.Load(); n != 6 {
		t.Fatalf("reads after two rechecks = %d, want one per recheck for both streams (6)", n)
	}
	d.st.setReadErr(errors.New("store: pool closed"))
	d.reread(t)
	if !h.srv.desktopRecs.holds(h.run.ID, a.unread) || !h.srv.desktopRecs.holds(h.run.ID, b.unread) {
		t.Fatalf("holds after a failed re-read = %v, want each stream's own", h.srv.desktopRecs.heldWith(h.run.ID, ""))
	}
	d.st.setReadErr(nil)
	d.reread(t)
	if held := h.srv.desktopRecs.heldWith(h.run.ID, ""); len(held) != 0 {
		t.Fatalf("holds after a re-read answered = %v, want none", held)
	}
	if n := reads.Load(); n != 8 {
		t.Fatalf("reads after four rechecks = %d, want 8", n)
	}
}

// A stream that closes leaves the run's re-read to the streams still open: the next recheck still
// reads for them, and a failed read holds only them. Once the last one closes, the reads stop.
func TestDesktopSignIns_TheRunsReReadStopsWithItsLastStream(t *testing.T) {
	d := newVMSignInDesktop(t, store.DesktopVMSignIns{Store: "memory"})
	h := d.h
	var reads atomic.Int64
	d.st.setOnRead(func(context.Context) func() { reads.Add(1); return nil })
	a, endA := d.openWatch(t, 1)
	b, endB := d.openWatch(t, 2)
	d.st.setReadErr(errors.New("store: pool closed"))
	d.reread(t)
	endA()
	waitVMSignInStreams(t, h.srv, h.run.ID, 1)
	if h.srv.desktopRecs.holds(h.run.ID, a.unread) || !h.srv.desktopRecs.holds(h.run.ID, b.unread) {
		t.Fatalf("holds once a held stream closed = %v, want only the open stream's own", h.srv.desktopRecs.heldWith(h.run.ID, ""))
	}
	d.st.setReadErr(errors.New("store: pool closed"))
	before := reads.Load()
	d.reread(t)
	if n := reads.Load(); n != before+1 {
		t.Fatalf("reads at the recheck after a stream closed = %d, want %d", n, before+1)
	}
	if h.srv.desktopRecs.holds(h.run.ID, a.unread) || !h.srv.desktopRecs.holds(h.run.ID, b.unread) {
		t.Fatalf("holds after a failed re-read = %v, want only the open stream's own", h.srv.desktopRecs.heldWith(h.run.ID, ""))
	}
	d.st.setReadErr(nil)
	d.reread(t)
	if held := h.srv.desktopRecs.heldWith(h.run.ID, ""); len(held) != 0 {
		t.Fatalf("holds after a re-read answered = %v, want none", held)
	}
	endB()
	waitVMSignInStreams(t, h.srv, h.run.ID, 0)
	before = reads.Load()
	done := make(chan struct{})
	select {
	case d.recheck <- done: // a reader still stopping may take it: it reads nothing
		recvSlotEvent(t, done, "the stopped re-read's recheck")
	case <-time.After(200 * time.Millisecond):
	}
	if n := reads.Load(); n != before {
		t.Fatalf("reads after the last stream closed = %d, want none past %d", n, before)
	}
}

// A stream that opens while the run's re-read is in flight reads the run for itself before its first
// frame, and that older read never ends its hold. The in-flight read has read the row unpaused and
// stalls; another replica then marks a pause, its notice lost; the new stream's first read takes the
// pause's hold and its second fails. The stalled read, answering unpaused, ends neither hold: it began
// before the stream joined. The next re-read ends the stream's own hold and keeps the pause's.
func TestDesktopSignIns_AStreamOpenedMidReReadReadsForItself(t *testing.T) {
	d := newVMSignInDesktop(t, store.DesktopVMSignIns{Store: "memory"})
	h := d.h
	h.srv.vmSignInWait = time.Hour
	a, _ := d.openWatch(t, 1)
	entered, release := make(chan struct{}), make(chan struct{})
	d.st.setOnRead(func(context.Context) func() {
		d.st.setOnRead(nil)
		return func() { // the row was read unpaused; the answer stalls
			close(entered)
			<-release
		}
	})
	unstall := sync.OnceFunc(func() { close(release) })
	t.Cleanup(unstall)
	stalled := d.startReread(t)
	recvSlotEvent(t, entered, "the re-read reaching the store")
	at := time.Now().UTC().Truncate(time.Microsecond)
	d.st.vmu.Lock()
	row := d.st.rows[h.run.ID]
	row.PausedBy, row.PausedAt = "someone", &at
	d.st.rows[h.run.ID] = row
	d.st.vmu.Unlock()
	reads := 0
	d.st.setOnRead(func(context.Context) func() {
		if reads++; reads != 2 {
			return nil
		}
		d.st.setReadErr(errors.New("store: pool closed"))
		return func() { d.st.setReadErr(nil) }
	})
	b, _ := d.openWatch(t, 2)
	d.st.setOnRead(nil)
	select {
	case <-stalled:
		t.Fatal("the in-flight re-read answered before the new stream had read for itself")
	default:
	}
	pause := vmSignInHold(h.run.ID, at)
	if reads != 2 || !h.srv.desktopRecs.holds(h.run.ID, pause) || !h.srv.desktopRecs.holds(h.run.ID, b.unread) {
		t.Fatalf("after %d reads of its own the new stream's holds = %v, want the pause's and its own", reads, h.srv.desktopRecs.heldWith(h.run.ID, ""))
	}
	unstall()
	recvSlotEvent(t, stalled, "the stalled re-read's answer")
	if h.srv.desktopRecs.holds(h.run.ID, a.unread) {
		t.Fatal("the older read answered as a failure: it proved nothing of a read begun before the stream joined")
	}
	if !h.srv.desktopRecs.holds(h.run.ID, pause) || !h.srv.desktopRecs.holds(h.run.ID, b.unread) {
		t.Fatalf("holds after the older read answered = %v, want the pause's and the new stream's own", h.srv.desktopRecs.heldWith(h.run.ID, ""))
	}
	d.reread(t)
	if held := h.srv.desktopRecs.heldWith(h.run.ID, ""); len(held) != 1 || held[0] != pause {
		t.Fatalf("holds after a re-read begun since the stream joined = %v, want only the pause's %s", held, pause)
	}
}

// vmSignInCountStore counts the desktop sign-in reads; the run has no open sign-in.
type vmSignInCountStore struct {
	store.DesktopSigninStore
	opens atomic.Int64
}

func (s *vmSignInCountStore) OpenDesktopSignin(context.Context, uuid.UUID) (types.DesktopSignin, error) {
	s.opens.Add(1)
	return types.DesktopSignin{}, store.ErrNotFound
}

// A stream that also reads desktop sign-ins becomes the one the run's re-read uses, and one that joins
// after it reading less does not take its place: the shared read checks what every open stream needs.
func TestDesktopSignIns_TheRunsReReadNeverNarrowsAsStreamsJoin(t *testing.T) {
	d := newVMSignInDesktop(t, store.DesktopVMSignIns{Store: "memory"})
	h := d.h
	first, _ := d.openWatch(t, 1)
	if first.sg != nil {
		t.Fatal("a VM's watch reads desktop sign-ins, want none")
	}
	src := func() *vmSignInWatch {
		h.srv.vmSignInMu.Lock()
		defer h.srv.vmSignInMu.Unlock()
		return h.srv.vmSignInReaders[h.run.ID].src
	}
	join := func(sg store.DesktopSigninStore) *vmSignInWatch {
		w := &vmSignInWatch{s: h.srv, run: first.run, st: first.st, tk: first.tk, sg: sg,
			unread: "vm-sign-in-unread:" + h.run.ID.String() + ":" + uuid.NewString(), unreadReason: first.unreadReason}
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(func() { cancel(); w.stop() })
		w.watch(ctx)
		return w
	}
	sg := &vmSignInCountStore{}
	second := join(sg)
	if src() != second {
		t.Fatal("the re-read does not use the stream that also reads desktop sign-ins")
	}
	join(nil)
	if src() != second {
		t.Fatal("a stream that reads no desktop sign-ins took the re-read from one that does")
	}
	d.reread(t)
	if n := sg.opens.Load(); n != 1 {
		t.Fatalf("desktop sign-in reads at one recheck = %d, want 1", n)
	}
}

// Another person may not pause someone else's run's agent.
func TestDesktopSignIns_OnlyThePersonWhoMayEnter(t *testing.T) {
	f := newVMSignInFixture(t, "memory")
	f.cookie = ssoSession(t, "sub-someone-else", "else@corp.example", oidc.RoleUser)
	if code, _, _ := f.do(t, http.MethodPost, "/pause"); code != http.StatusNotFound {
		t.Fatalf("a stranger's pause = %d, want 404", code)
	}
	if len(f.rn.seen()) != 0 {
		t.Fatalf("a stranger's pause reached the runner: %v", f.rn.seen())
	}
}

// A macOS VM's guest keeps its sign-ins on the run's own disk: its report becomes the run's row, and
// the run page offers the pause on it, unless the agent's admin has since set Not allowed.
func TestDesktopSignIns_AMacOSVMKeepsThemOnTheRunDisk(t *testing.T) {
	f := newVMSignInFixture(t, "run_disk")
	ctx := context.Background()
	mac := types.AgentRun{ID: uuid.New(), MachineKind: types.MachineMacOSVM}
	f.srv.recordDesktopVMSignIns(ctx, mac, runner.Sandbox{SignIns: "run_disk"})
	if row, ok, _ := f.st.DesktopVMSignIns(ctx, mac.ID); !ok || row.Store != "run_disk" {
		t.Fatalf("macOS VM row = %+v %v, want run_disk", row, ok)
	}
	if code, v, body := f.do(t, http.MethodGet, ""); code != http.StatusOK || v.Store != "run_disk" || !v.CanPause {
		t.Fatalf("GET = %d %s, want run_disk and can pause", code, body)
	}
	f.st.sc = types.SiteConfig{AgentProviders: &types.AgentProviders{Agents: []types.AgentProvider{{ID: "claude-code", DesktopSignInsOff: true}}}}
	if code, v, body := f.do(t, http.MethodGet, ""); code != http.StatusOK || v.CanPause {
		t.Fatalf("GET with Not allowed = %d %s, want no pause", code, body)
	}
}

// A VM's guest report becomes the run's row; a container, and a guest that reported nothing, get none,
// so the run page claims nothing for them.
func TestDesktopSignIns_RecordedOnlyFromTheGuestsReport(t *testing.T) {
	f := newVMSignInFixture(t, "memory")
	ctx := context.Background()
	vm := types.AgentRun{ID: uuid.New(), MachineKind: types.MachineLinuxVM}
	f.srv.recordDesktopVMSignIns(ctx, vm, runner.Sandbox{SignIns: "none"})
	if row, ok, _ := f.st.DesktopVMSignIns(ctx, vm.ID); !ok || row.Store != "none" {
		t.Fatalf("VM row = %+v %v, want none", row, ok)
	}
	for _, c := range []struct {
		run types.AgentRun
		sb  runner.Sandbox
	}{
		{types.AgentRun{ID: uuid.New(), MachineKind: types.MachineLinuxVM}, runner.Sandbox{}},
		{types.AgentRun{ID: uuid.New()}, runner.Sandbox{SignIns: "memory"}},
	} {
		f.srv.recordDesktopVMSignIns(ctx, c.run, c.sb)
		if _, ok, _ := f.st.DesktopVMSignIns(ctx, c.run.ID); ok {
			t.Fatalf("run %+v with sandbox %+v got a row", c.run.MachineKind, c.sb)
		}
	}
}

// A run that ends while its agent is paused is never resumed, and a resume is refused once the run is
// not running, so the reconciler writes the pause's one row: success, ended_paused, the run's own end
// time and no resumed_at, and clears the mark so it writes once.
func TestDesktopSignIns_ARunThatEndsPausedWritesItsOneRow(t *testing.T) {
	for name, end := range map[string]func(*types.AgentRun, time.Time){
		"killed": func(r *types.AgentRun, at time.Time) { r.State, r.EndedAt = types.RunKilled, &at },
		"kept":   func(r *types.AgentRun, at time.Time) { r.LostAt, r.LostReason = &at, types.LostEnded },
		"reboot": func(r *types.AgentRun, at time.Time) { r.LostAt, r.LostReason = &at, types.LostReboot },
	} {
		t.Run(name, func(t *testing.T) {
			f := newVMSignInFixture(t, "memory")
			if code, v, body := f.do(t, http.MethodPost, "/pause"); code != http.StatusOK || !v.Paused {
				t.Fatalf("pause = %d %s", code, body)
			}
			if err := f.srv.sweepEndedDesktopVMPauses(context.Background()); err != nil || len(f.signInRows()) != 0 {
				t.Fatalf("a live paused run: sweep = %v, rows %d, want no row", err, len(f.signInRows()))
			}
			endedAt := time.Now().UTC().Add(time.Minute).Truncate(time.Second)
			end(&f.run, endedAt)
			f.st.putRun(f.run)
			for range 2 {
				if err := f.srv.sweepEndedDesktopVMPauses(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			rows := f.signInRows()
			if len(rows) != 1 || rows[0].Outcome != "success" || rows[0].Target != f.run.ID.String() {
				t.Fatalf("desktop.sign_in.pause rows = %+v, want one success", rows)
			}
			var d map[string]any
			if err := json.Unmarshal(rows[0].Data, &d); err != nil {
				t.Fatal(err)
			}
			got, _ := time.Parse(time.RFC3339Nano, d["ended_at"].(string))
			if d["paused_by"] != signinOwner || d["paused_at"] == nil || d["ended_paused"] != true || !got.Equal(endedAt) {
				t.Fatalf("row data = %s, want paused_by, paused_at, ended_paused and ended_at %v", rows[0].Data, endedAt)
			}
			if _, resumed := d["resumed_at"]; resumed {
				t.Fatalf("row data = %s: the agent was never resumed", rows[0].Data)
			}
			if row, _, _ := f.st.DesktopVMSignIns(context.Background(), f.run.ID); row.PausedAt != nil {
				t.Fatalf("the mark stands after the run ended: %+v", row)
			}
			if got := f.rn.seen(); !slices.Equal(got, []string{"pause vm-1"}) {
				t.Fatalf("runner calls = %v, want the pause alone", got)
			}
		})
	}
}

// A recorded run that ends with its agent paused to sign in, after the person's desktop closed (#3583),
// has the pause's recording hold dropped and one desktop.recording.resume row, end_reason run_ended,
// whichever of the reconciler's two passes meets it first and however often they run. A kept run whose
// lease ended or whose container exited is over too, and one lost to an outage whose agent's stop is
// recorded (#3629); one lost to an outage with no stop recorded keeps its hold and gets no row.
func TestDesktopSignIns_ARunThatEndsPausedEndsItsRecordingHoldOnce(t *testing.T) {
	ends := []struct {
		name string
		end  func(*types.AgentRun, time.Time)
		over bool
		// stopped records the agent's stop under the run's outage mark (#3629).
		stopped bool
	}{
		{"killed", func(r *types.AgentRun, at time.Time) { r.State, r.EndedAt = types.RunKilled, &at }, true, false},
		{"kept", func(r *types.AgentRun, at time.Time) { r.LostAt, r.LostReason = &at, types.LostEnded }, true, false},
		{"reboot", func(r *types.AgentRun, at time.Time) { r.LostAt, r.LostReason = &at, types.LostReboot }, true, false},
		{"outage", func(r *types.AgentRun, at time.Time) { r.LostAt, r.LostReason = &at, types.LostOutage }, false, false},
		{"outage, agent stopped", func(r *types.AgentRun, at time.Time) { r.LostAt, r.LostReason = &at, types.LostOutage }, true, true},
	}
	passOrders := map[string][]func(*Server, context.Context) error{
		"sign-in pass first":   {(*Server).sweepEndedDesktopVMPauses, (*Server).sweepEndedDesktopRecordingPauses},
		"recording pass first": {(*Server).sweepEndedDesktopRecordingPauses, (*Server).sweepEndedDesktopVMPauses},
	}
	for _, e := range ends {
		for order, passes := range passOrders {
			t.Run(e.name+"/"+order, func(t *testing.T) {
				f := newVMSignInFixture(t, "memory")
				f.recordDesktop(t)
				if code, _, body := f.do(t, http.MethodPost, "/pause"); code != http.StatusOK {
					t.Fatalf("pause = %d %s", code, body)
				}
				e.end(&f.run, time.Now().UTC())
				f.st.putRun(f.run)
				if e.stopped {
					f.st.markAgentStopped(t, f.run.ID, time.Now().UTC())
				}
				for range 2 {
					for _, pass := range passes {
						if err := pass(f.srv, context.Background()); err != nil {
							t.Fatal(err)
						}
					}
				}
				var resumes []map[string]any
				for _, ev := range f.h.audit.snapshot() {
					if ev.Action == "desktop.recording.resume" {
						resumes = append(resumes, auditData(t, ev))
					}
				}
				held, rows := signInHeld(f.srv, f.run.ID), len(f.signInRows())
				if !e.over {
					if !held || len(resumes) != 0 || rows != 0 {
						t.Fatalf("held %v, resume rows %v, sign-in rows %d: want the hold standing and no row", held, resumes, rows)
					}
					return
				}
				if held {
					t.Fatal("an ended run's sign-in still holds the desktop recording")
				}
				if len(resumes) != 1 || resumes[0]["reason"] != desktopPauseSignin || resumes[0]["end_reason"] != signinEndRunEnded {
					t.Fatalf("desktop.recording.resume rows = %v, want one naming %q with end_reason %q", resumes, desktopPauseSignin, signinEndRunEnded)
				}
				if rows != 1 {
					t.Fatalf("desktop.sign_in.pause rows = %d, want one", rows)
				}
			})
		}
	}
}

// The sign-in sweep ends the recording hold of the pause it closes (#3628), by itself: the recording
// pass would drop the entry too, so this runs the sign-in pass alone. A pause it leaves standing, a
// run lost to an outage with no stop of its agent recorded, keeps its hold.
func TestDesktopSignIns_TheSweepEndsTheRecordingHoldOfThePauseItCloses(t *testing.T) {
	ends := []struct {
		name string
		end  func(*types.AgentRun, time.Time)
		over bool
		// stopped records the agent's stop under the run's outage mark (#3629).
		stopped bool
	}{
		{"killed", func(r *types.AgentRun, at time.Time) { r.State, r.EndedAt = types.RunKilled, &at }, true, false},
		{"kept", func(r *types.AgentRun, at time.Time) { r.LostAt, r.LostReason = &at, types.LostEnded }, true, false},
		{"reboot", func(r *types.AgentRun, at time.Time) { r.LostAt, r.LostReason = &at, types.LostReboot }, true, false},
		{"outage", func(r *types.AgentRun, at time.Time) { r.LostAt, r.LostReason = &at, types.LostOutage }, false, false},
		{"outage, agent stopped", func(r *types.AgentRun, at time.Time) { r.LostAt, r.LostReason = &at, types.LostOutage }, true, true},
	}
	for _, e := range ends {
		t.Run(e.name, func(t *testing.T) {
			f := newVMSignInFixture(t, "memory")
			f.recordDesktop(t)
			if code, _, body := f.do(t, http.MethodPost, "/pause"); code != http.StatusOK {
				t.Fatalf("pause = %d %s", code, body)
			}
			if !signInHeld(f.srv, f.run.ID) {
				t.Fatal("the pause took no recording hold")
			}
			e.end(&f.run, time.Now().UTC())
			f.st.putRun(f.run)
			if e.stopped {
				f.st.markAgentStopped(t, f.run.ID, time.Now().UTC())
			}
			if err := f.srv.sweepEndedDesktopVMPauses(context.Background()); err != nil {
				t.Fatal(err)
			}
			if held := signInHeld(f.srv, f.run.ID); held == e.over {
				t.Fatalf("after the sign-in sweep alone: held = %v, want %v", held, !e.over)
			}
		})
	}
}

// A run lost to an outage keeps its agent running and can be revived, so its pause is not over: the
// sweep writes no row and leaves the mark.
func TestDesktopSignIns_AnOutageLostRunKeepsItsPause(t *testing.T) {
	f := newVMSignInFixture(t, "memory")
	if code, v, body := f.do(t, http.MethodPost, "/pause"); code != http.StatusOK || !v.Paused {
		t.Fatalf("pause = %d %s", code, body)
	}
	lostAt := time.Now().UTC().Add(time.Minute)
	f.run.LostAt, f.run.LostReason = &lostAt, types.LostOutage
	f.st.putRun(f.run)
	if err := f.srv.sweepEndedDesktopVMPauses(context.Background()); err != nil || len(f.signInRows()) != 0 {
		t.Fatalf("sweep = %v, rows %d, want no row", err, len(f.signInRows()))
	}
	if row, _, _ := f.st.DesktopVMSignIns(context.Background(), f.run.ID); row.PausedAt == nil {
		t.Fatalf("the mark was cleared for a run that can be revived: %+v", row)
	}
}

// A run lost to an outage whose agent's stop is recorded for that outage (#3629) is over for its pause:
// the sweep writes the one desktop.sign_in.pause row, ended at the stop (at the pause's start for a stop
// recorded before it), and drops that pause's recording hold, however often it runs, with no continue
// sent. An extension of the run's end since the stop does not undo it, and another hold on the
// recording stays.
func TestDesktopSignIns_AnOutageLostRunWhoseAgentStoppedEndsItsPauseOnce(t *testing.T) {
	for name, tc := range map[string]struct {
		stopAfter time.Duration // the stop's time, from the pause's start
		extend    bool
	}{
		"stopped after the pause":  {stopAfter: time.Minute},
		"stopped before the pause": {stopAfter: -time.Minute},
		"extended since the stop":  {stopAfter: time.Minute, extend: true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newVMSignInFixture(t, "memory")
			f.recordDesktop(t)
			if code, v, body := f.do(t, http.MethodPost, "/pause"); code != http.StatusOK || !v.Paused {
				t.Fatalf("pause = %d %s", code, body)
			}
			row, _, _ := f.st.DesktopVMSignIns(context.Background(), f.run.ID)
			pausedAt := *row.PausedAt
			own, other := vmSignInHold(f.run.ID, pausedAt), vmSignInHold(f.run.ID, pausedAt.Add(-time.Hour))
			f.srv.PauseDesktopRecording(context.Background(), f.run, desktopPauseSignin, other)
			stopAt := pausedAt.Add(tc.stopAfter).UTC()
			lostAt := stopAt.Add(-time.Second)
			f.run.LostAt, f.run.LostReason = &lostAt, types.LostOutage
			f.st.putRun(f.run)
			f.st.markAgentStopped(t, f.run.ID, stopAt)
			if tc.extend {
				later := time.Now().Add(48 * time.Hour)
				f.run.EndsAt = &later
				f.st.putRun(f.run)
			}
			for range 2 {
				if err := f.srv.sweepEndedDesktopVMPauses(context.Background()); err != nil {
					t.Fatal(err)
				}
			}
			rows := f.signInRows()
			if len(rows) != 1 || rows[0].Outcome != "success" {
				t.Fatalf("desktop.sign_in.pause rows = %+v, want one success", rows)
			}
			d := auditData(t, rows[0])
			want := stopAt
			if tc.stopAfter < 0 {
				want = pausedAt
			}
			got, _ := time.Parse(time.RFC3339Nano, d["ended_at"].(string))
			if d["ended_paused"] != true || !got.Equal(want) {
				t.Fatalf("row data = %s, want ended_paused and ended_at %v", rows[0].Data, want)
			}
			if _, resumed := d["resumed_at"]; resumed {
				t.Fatalf("row data = %s: the agent was never resumed", rows[0].Data)
			}
			if row, _, _ := f.st.DesktopVMSignIns(context.Background(), f.run.ID); row.PausedAt != nil {
				t.Fatalf("the mark stands after the agent's stop was confirmed: %+v", row)
			}
			if f.srv.desktopRecs.holds(f.run.ID, own) || !f.srv.desktopRecs.holds(f.run.ID, other) {
				t.Fatalf("holds: the pause's own %v, another %v; want only the other's",
					f.srv.desktopRecs.holds(f.run.ID, own), f.srv.desktopRecs.holds(f.run.ID, other))
			}
			if got := f.rn.seen(); !slices.Equal(got, []string{"pause vm-1"}) {
				t.Fatalf("runner calls = %v, want the pause alone", got)
			}
		})
	}
}

// A run lost to an outage whose agent's stop is not recorded keeps its pause, its mark and its recording
// hold, however long ago it was lost (#3629): a stop that failed, or one due once its lease ran out and
// not yet made. So does one revived before the sweep, which clears the stop with the outage mark.
func TestDesktopSignIns_AnOutageLostRunWithNoRecordedStopKeepsItsPause(t *testing.T) {
	for name, lose := range map[string]func(*testing.T, *vmSignInFixture){
		"stop failed past its end": func(_ *testing.T, f *vmSignInFixture) {
			lostAt, endsAt := time.Now().UTC().Add(-48*time.Hour), time.Now().UTC().Add(-24*time.Hour)
			f.run.LostAt, f.run.LostReason, f.run.EndsAt = &lostAt, types.LostOutage, &endsAt
			f.st.putRun(f.run)
		},
		"revived": func(t *testing.T, f *vmSignInFixture) {
			lostAt := time.Now().UTC()
			f.run.LostAt, f.run.LostReason = &lostAt, types.LostOutage
			f.st.putRun(f.run)
			f.st.markAgentStopped(t, f.run.ID, lostAt.Add(time.Second))
			f.st.revive(&f.run)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newVMSignInFixture(t, "memory")
			f.recordDesktop(t)
			if code, v, body := f.do(t, http.MethodPost, "/pause"); code != http.StatusOK || !v.Paused {
				t.Fatalf("pause = %d %s", code, body)
			}
			lose(t, f)
			for range 2 {
				for _, pass := range []func(*Server, context.Context) error{(*Server).sweepEndedDesktopVMPauses, (*Server).sweepEndedDesktopRecordingPauses} {
					if err := pass(f.srv, context.Background()); err != nil {
						t.Fatal(err)
					}
				}
			}
			if rows := f.signInRows(); len(rows) != 0 {
				t.Fatalf("desktop.sign_in.pause rows = %+v, want none", rows)
			}
			if row, _, _ := f.st.DesktopVMSignIns(context.Background(), f.run.ID); row.PausedAt == nil {
				t.Fatalf("the mark was cleared with no stop of the agent recorded: %+v", row)
			}
			if !signInHeld(f.srv, f.run.ID) {
				t.Fatal("the pause's recording hold was dropped with no stop of the agent recorded")
			}
		})
	}
}

// A pause that was resumed before its run ended has its row already: the end writes no second one.
func TestDesktopSignIns_AResumedPauseIsNotClosedAgainWhenItsRunEnds(t *testing.T) {
	f := newVMSignInFixture(t, "memory")
	f.do(t, http.MethodPost, "/pause")
	f.do(t, http.MethodPost, "/resume")
	endedAt := time.Now().UTC().Add(time.Minute)
	f.run.State, f.run.EndedAt = types.RunKilled, &endedAt
	f.st.putRun(f.run)
	if err := f.srv.sweepEndedDesktopVMPauses(context.Background()); err != nil || len(f.signInRows()) != 1 {
		t.Fatalf("sweep = %v, rows %d, want the resume's one row", err, len(f.signInRows()))
	}
}
