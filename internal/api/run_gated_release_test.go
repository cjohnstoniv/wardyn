// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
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

// gateStep is one step of a held start's release as it happened: what it was, and what held at that moment.
type gateStep struct {
	seq    int
	what   string // release, apply, await, stop, cas:<to>, row (run.create failure), runfail, where, drive
	locked bool   // the run's lock was held by someone
	onHold bool   // the step's context carries a lock hold
	state  types.RunState
	proxy  store.ProxyStart // the run's active start
}

// gateTrace is a rig's ordered record of steps, with one sequence across the runner, the store and the audit.
type gateTrace struct {
	mu    sync.Mutex
	steps []gateStep
	probe func() (bool, types.RunState, store.ProxyStart)
}

func (tr *gateTrace) add(ctx context.Context, what string) {
	var st gateStep
	if tr.probe != nil {
		st.locked, st.state, st.proxy = tr.probe()
	}
	st.what, st.onHold = what, len(db.HeldLocks(ctx)) > 0
	tr.mu.Lock()
	defer tr.mu.Unlock()
	st.seq = len(tr.steps) + 1
	tr.steps = append(tr.steps, st)
}

// all is every step named what, in order.
func (tr *gateTrace) all(what string) []gateStep {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	var out []gateStep
	for _, s := range tr.steps {
		if s.what == what {
			out = append(out, s)
		}
	}
	return out
}

// first is the first step named what; seq 0 when there is none.
func (tr *gateTrace) first(what string) gateStep {
	if s := tr.all(what); len(s) > 0 {
		return s[0]
	}
	return gateStep{}
}

// gateFake is fakeRunner as a substrate that holds an agent pod at create and releases it on ReleaseGate.
type gateFake struct {
	*fakeRunner
	tr         *gateTrace
	mu         sync.Mutex
	noGate     bool // CreateSandbox answers no GateUID
	releases   []runner.GateRelease
	awaits     int
	stops      int
	stopErrs   int // how many more stops fail
	releaseErr error
	// late makes ReleaseGate answer only once its caller's deadline passed: "confirmed" answers nil then,
	// "unknown" answers the deadline's error and "applies" just after.
	late    string
	entered chan struct{} // closed on the first ReleaseGate
	block   chan struct{} // ReleaseGate waits for it to close
	// beforeRelease runs inside ReleaseGate before it answers: after the locked reads, before the patch.
	beforeRelease func()
	awaitErr      error
}

func (f *gateFake) Capabilities(ctx context.Context) (runner.Capabilities, error) {
	c, err := f.fakeRunner.Capabilities(ctx)
	c.ExtraContainers, c.GatedStart = true, true
	return c, err
}

func (f *gateFake) CreateSandbox(ctx context.Context, spec runner.SandboxSpec) (runner.Sandbox, error) {
	sb, err := f.fakeRunner.CreateSandbox(ctx, spec)
	if err == nil && !f.noGate {
		sb.GateUID = "pod-uid-1"
	}
	return sb, err
}

func (f *gateFake) ReleaseGate(ctx context.Context, rel runner.GateRelease) error {
	f.mu.Lock()
	f.releases = append(f.releases, rel)
	first := len(f.releases) == 1
	f.mu.Unlock()
	f.tr.add(ctx, "release")
	if first && f.entered != nil {
		close(f.entered)
	}
	if f.beforeRelease != nil {
		f.beforeRelease()
	}
	if f.block != nil {
		select {
		case <-f.block:
		case <-time.After(10 * time.Second):
		}
	}
	switch f.late {
	case "confirmed":
		<-ctx.Done()
		return nil
	case "unknown":
		<-ctx.Done()
		go func() { time.Sleep(10 * time.Millisecond); f.tr.add(context.Background(), "apply") }()
		return ctx.Err()
	}
	return f.releaseErr
}

func (f *gateFake) AwaitGatedStart(ctx context.Context, rel runner.GateRelease, _ func(string)) (*runner.SandboxWhere, error) {
	f.mu.Lock()
	f.awaits++
	f.mu.Unlock()
	f.tr.add(ctx, "await")
	if f.awaitErr != nil {
		return nil, f.awaitErr
	}
	return &runner.SandboxWhere{Node: "node-a"}, nil
}

func (f *gateFake) StopSandbox(ctx context.Context, _ string) error {
	f.mu.Lock()
	f.stops++
	fail := f.stopErrs > 0
	if fail {
		f.stopErrs--
	}
	f.mu.Unlock()
	f.tr.add(ctx, "stop")
	if fail {
		return errors.New("the runner did not answer the stop")
	}
	return nil
}

func (f *gateFake) counts() (releases, awaits, stops int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.releases), f.awaits, f.stops
}

var _ runner.GateReleaser = (*gateFake)(nil)

// gateStore is the readback dispatch store with each run-state write traced, and faults a test can set.
type gateStore struct {
	*readbackDispatchStore
	tr        *gateTrace
	mu        sync.Mutex
	failEnds  int   // how many more STARTING-to-FAILED writes fail
	getErrs   int   // how many more GetRun reads fail
	startErr  error // ActiveProxyStart fails with it
	setRefErr error // SetSandboxRef fails with it
}

func (s *gateStore) SetSandboxRef(ctx context.Context, id uuid.UUID, ref string) error {
	s.mu.Lock()
	err := s.setRefErr
	s.mu.Unlock()
	if err != nil {
		return err
	}
	return s.readbackDispatchStore.SetSandboxRef(ctx, id, ref)
}

func (s *gateStore) UpdateRunStateIf(ctx context.Context, id uuid.UUID, from, to types.RunState) (bool, error) {
	s.tr.add(ctx, "cas:"+string(to))
	s.mu.Lock()
	fail := from == types.RunStarting && to == types.RunFailed && s.failEnds > 0
	if fail {
		s.failEnds--
	}
	s.mu.Unlock()
	if fail {
		return false, errors.New("database blip")
	}
	return s.readbackDispatchStore.UpdateRunStateIf(ctx, id, from, to)
}

func (s *gateStore) GetRun(ctx context.Context, id uuid.UUID) (types.AgentRun, error) {
	s.mu.Lock()
	fail := s.getErrs > 0
	if fail {
		s.getErrs--
	}
	s.mu.Unlock()
	if fail {
		return types.AgentRun{}, errors.New("database blip")
	}
	return s.readbackDispatchStore.GetRun(ctx, id)
}

func (s *gateStore) ActiveProxyStart(ctx context.Context, id uuid.UUID) (store.ProxyStart, bool, error) {
	s.mu.Lock()
	err := s.startErr
	s.mu.Unlock()
	if err != nil {
		return store.ProxyStart{}, false, err
	}
	return s.readbackDispatchStore.ActiveProxyStart(ctx, id)
}

func (s *gateStore) failGets(n int) {
	s.mu.Lock()
	s.getErrs = n
	s.mu.Unlock()
}

// gateAudit traces the rows a held start's release writes.
type gateAudit struct {
	*recRecorder
	tr *gateTrace
}

func (a *gateAudit) Record(ctx context.Context, ev types.AuditEvent) error {
	switch {
	case ev.Action == "run.create" && ev.Outcome == "failure":
		a.tr.add(ctx, "row")
	case ev.Action == "run.fail":
		a.tr.add(ctx, "runfail")
	case ev.Action == "run.sandbox.start":
		a.tr.add(ctx, "where")
	case ev.Action == "run.drive.mount":
		a.tr.add(ctx, "drive")
	}
	return a.recRecorder.Record(ctx, ev)
}

// gateLocker is the in-process locker with its Lock calls counted, a refusal, a hook, and a way to drop
// the last lock it gave out, as a lost lock connection would.
type gateLocker struct {
	*db.LocalLocker
	key     db.LockKey // the run's lock; only its Lock calls are counted, hooked or refused
	tr      *gateTrace // records each release of the run's lock as an "unlock" step
	mu      sync.Mutex
	locks   int
	refuse  bool
	onLock  func()
	release func()
}

func (l *gateLocker) Lock(ctx context.Context, k db.LockKey, wait time.Duration) (context.Context, func(), error) {
	if k != l.key {
		return l.LocalLocker.Lock(ctx, k, wait)
	}
	l.mu.Lock()
	l.locks++
	refuse, on := l.refuse, l.onLock
	l.mu.Unlock()
	if on != nil {
		on()
	}
	if refuse {
		return ctx, nil, fmt.Errorf("%w: %v", db.ErrLockBusy, k)
	}
	lctx, release, err := l.LocalLocker.Lock(ctx, k, wait)
	if err != nil {
		return lctx, release, err
	}
	l.mu.Lock()
	l.release = release
	l.mu.Unlock()
	var once sync.Once
	return lctx, func() {
		once.Do(func() {
			release()
			l.tr.add(context.Background(), "unlock")
		})
	}, nil
}

// drop releases the last lock given out, with no "unlock" step: its context is cancelled and another taker gets
// the lock.
func (l *gateLocker) drop() {
	l.mu.Lock()
	r := l.release
	l.mu.Unlock()
	if r != nil {
		r()
	}
}

func (l *gateLocker) lockCalls() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.locks
}

// gateRig is a run STARTING with a held sandbox recorded and its start at generation 1, enforced unless asked
// otherwise, ready for releaseGatedStart.
type gateRig struct {
	d            *dispatchReadback
	srv          *Server
	st           *gateStore
	rn           *gateFake
	tr           *gateTrace
	locks        *gateLocker
	sb           runner.Sandbox
	start        proxyStartRec
	createCtx    context.Context
	cancelCreate context.CancelFunc
	started      func() // releaseGatedStart's auditHeldStart; nil for most tests
}

// gateDrives is one drive, so a drive-mount row shows whether it was written.
var gateDrives = dispatchParams{Drives: []types.DriveMount{{DriveID: uuid.New(), Backend: types.DriveBackendMacDisk, ObjectName: "x", Target: runner.DrivesRoot + "/x"}}}

func newGateRig(t *testing.T, mode string, enforced bool) *gateRig {
	t.Helper()
	sha := fakeProxyConfigSHA256
	d := newDispatchReadback(t, sha, false)
	tr := &gateTrace{}
	rn := &gateFake{fakeRunner: &fakeRunner{}, tr: tr}
	gst := &gateStore{readbackDispatchStore: d.st, tr: tr}
	key := db.NewLockKey(db.RunOpLockClass, d.run.ID.String())
	locks := &gateLocker{LocalLocker: db.NewLocalLocker(), key: key, tr: tr}
	d.srv.cfg.Runner, d.srv.cfg.Store, d.srv.cfg.StartAfterReadback = rn, gst, true
	d.srv.cfg.Audit = &gateAudit{recRecorder: d.audit, tr: tr}
	d.srv.locks.override = locks
	old := startReadbackPoll
	startReadbackPoll = 5 * time.Millisecond
	t.Cleanup(func() { startReadbackPoll = old })
	tr.probe = func() (bool, types.RunState, store.ProxyStart) {
		locked := true
		if _, release, ok, err := locks.LocalLocker.TryLock(context.Background(), key); err == nil && ok {
			release()
			locked = false
		}
		p, _, _ := d.st.memProxyStarts.ActiveProxyStart(context.Background(), d.run.ID)
		return locked, d.st.State(), p
	}
	ref := "fake-" + d.run.ID.String()
	d.st.dispatchTestStore.state, d.st.dispatchTestStore.run.SandboxRef = types.RunStarting, ref
	ctx := context.Background()
	m := d.st.memProxyStarts
	if _, err := m.BeginProxyStart(ctx, d.run.ID, 1, d.jti, mode, false); err != nil {
		t.Fatal(err)
	}
	if enforced {
		_, _ = m.ReportProxyStart(ctx, d.run.ID, d.jti, sha)
		_, _ = m.AnswerProxyStart(ctx, d.run.ID, 1, sha, proxyReportGrace)
		if p := m.get(d.run.ID, 1); p.State != types.ProxyStartEnforced {
			t.Fatalf("rig start = %s, want enforced", p.State)
		}
	}
	createCtx, cancel := context.WithCancel(ctx)
	t.Cleanup(cancel)
	return &gateRig{d: d, srv: d.srv, st: gst, rn: rn, tr: tr, locks: locks, createCtx: createCtx, cancelCreate: cancel,
		sb:    runner.Sandbox{Ref: ref, Driver: "fake", GateUID: "pod-uid-1", ProxyConfigSHA256: sha},
		start: proxyStartRec{active: true, gen: 1, mode: mode}}
}

func (g *gateRig) release() bool {
	return g.srv.releaseGatedStart(context.Background(), g.createCtx, g.d.run, &g.sb, g.start, gateDrives, g.started)
}

func (g *gateRig) setState(s types.RunState) {
	g.d.st.dispatchTestStore.mu.Lock()
	g.d.st.dispatchTestStore.state = s
	g.d.st.dispatchTestStore.mu.Unlock()
}

func (g *gateRig) setStart(gen int, s types.ProxyStartState) {
	m := g.d.st.memProxyStarts
	m.pmu.Lock()
	m.starts[g.d.run.ID][gen].State = s
	m.pmu.Unlock()
}

// createRow is the run's last run.create failure row's data; nil when there is none.
func (g *gateRig) createRow(t *testing.T) map[string]any {
	t.Helper()
	ev := findAudit(g.d.audit.snapshot(), g.d.run.ID, "run.create", "failure")
	if ev == nil {
		return nil
	}
	var m map[string]any
	if err := json.Unmarshal(ev.Data, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

// wantAborted asserts a held start failed before any release: false, readback why, no release call, the
// sandbox stopped once, FAILED, and no drive-mount row.
func (g *gateRig) wantAborted(t *testing.T, ok bool, why string) {
	t.Helper()
	if ok {
		t.Fatal("releaseGatedStart = true, want false")
	}
	if row := g.createRow(t); row == nil || row["readback"] != why {
		t.Fatalf("run.create failure row = %v, want readback %s", row, why)
	}
	if hint := g.d.st.FailureHint(); hint != gateAbortHint(why, true) || strings.Contains(hint, "did not confirm the policy") {
		t.Errorf("failure hint %q, want %q, which never says the proxy did not confirm its policy", hint, gateAbortHint(why, true))
	}
	if r, a, s := g.rn.counts(); r != 0 || a != 0 || s != 1 {
		t.Errorf("releases, awaits, stops = %d, %d, %d; want 0, 0, 1", r, a, s)
	}
	if got := g.d.st.State(); got != types.RunFailed {
		t.Errorf("run state = %s, want FAILED", got)
	}
	if len(g.tr.all("drive")) != 0 {
		t.Error("a drive-mount row was written for a start that never ran")
	}
}

// wantFailedRelease asserts P12's order for a release that was sent and did not count: false, one release
// call (sent), no Await (unless awaited), the first STARTING-to-FAILED write before the run.create row (gate) before
// the one stop, the run's lock released before the row, and no RUNNING write.
func (g *gateRig) wantFailedRelease(t *testing.T, ok bool, gate string, sent, awaited int) (cas, unlock gateStep) {
	t.Helper()
	if ok {
		t.Fatal("releaseGatedStart = true, want false")
	}
	if r, a, s := g.rn.counts(); r != sent || a != awaited || s != 1 {
		t.Errorf("releases, awaits, stops = %d, %d, %d; want %d, %d, 1", r, a, s, sent, awaited)
	}
	row := g.createRow(t)
	if row == nil || row["gate"] != gate || row["sandbox_ref"] != g.sb.Ref {
		t.Fatalf("run.create failure row = %v, want gate %s and the sandbox's ref", row, gate)
	}
	cas, rowStep, stop := g.tr.first("cas:FAILED"), g.tr.first("row"), g.tr.first("stop")
	if cas.seq == 0 || cas.seq >= rowStep.seq || rowStep.seq >= stop.seq {
		t.Errorf("order: FAILED write %d, run.create row %d, stop %d; want them in that order", cas.seq, rowStep.seq, stop.seq)
	}
	if unlock = g.tr.first("unlock"); unlock.seq == 0 || unlock.seq >= rowStep.seq {
		t.Errorf("the run's lock released at step %d, the run.create row at %d; want the unlock first", unlock.seq, rowStep.seq)
	}
	if rowStep.locked || stop.locked {
		t.Error("the row or the stop ran while the run's lock was still held")
	}
	if len(g.tr.all("cas:RUNNING")) != 0 || len(g.tr.all("drive")) != 0 {
		t.Error("a failed release wrote RUNNING or a drive-mount row")
	}
	return cas, unlock
}

// P3: the runner held the agent exactly when asked. Both mismatches fail the run with its sandbox stopped
// and no drive-mount row; a held start's drive row waits for its release.
func TestGatedRelease_P3HoldMatchesTheAsk(t *testing.T) {
	for _, c := range []struct {
		ask, held, ok, driveRow bool
	}{
		{ask: true, held: true, ok: true},
		{ask: false, held: false, ok: true, driveRow: true},
		{ask: true, held: false},
		{ask: false, held: true},
	} {
		t.Run(fmt.Sprintf("ask=%t,held=%t", c.ask, c.held), func(t *testing.T) {
			g := newGateRig(t, store.ProxyStartExpected, true)
			spec := runner.SandboxSpec{GateAgent: c.ask}
			if !c.held {
				g.sb.GateUID = ""
			}
			ctx := context.Background()
			g.srv.auditCreatedDrives(ctx, g.d.run, spec, g.sb, gateDrives)
			ok := g.srv.gateHonoured(ctx, g.d.run, spec, g.sb)
			if got := len(g.tr.all("drive")) == 1; got != c.driveRow {
				t.Errorf("drive-mount row at create = %t, want %t", got, c.driveRow)
			}
			if c.ok {
				if !ok || g.d.st.State() != types.RunStarting || len(g.tr.all("stop")) != 0 {
					t.Fatalf("gateHonoured = %t, state %s, stops %d; want true, STARTING, 0", ok, g.d.st.State(), len(g.tr.all("stop")))
				}
				return
			}
			g.wantAborted(t, ok, "gate_not_honoured")
			// A pod held without being asked has started nothing, so the run says its agent never started; a pod asked
			// for and not held may have, so no such row is written.
			if got := findAudit(g.d.audit.snapshot(), g.d.run.ID, "run.complete", "failure") != nil; got != c.held {
				t.Errorf("ask=%t, held=%t: exec_started=false row written = %t, want %t", c.ask, c.held, got, c.held)
			}
			// One sentence for both directions: it names each, and a start only for the missing hold.
			hint := g.d.st.FailureHint()
			for _, want := range []string{"held a pod Wardyn did not ask it to hold", "did not hold one Wardyn asked it to hold", "only in that second case may the containers have started"} {
				if !strings.Contains(hint, want) {
					t.Errorf("ask=%t, held=%t: failure hint %q lacks %q", c.ask, c.held, hint, want)
				}
			}
		})
	}
}

// P3 through dispatch: a runner that holds a pod nobody asked to hold fails the run, with its ref recorded and
// before its readback or any release is asked for.
func TestGatedRelease_P3UnaskedHoldFailsDispatch(t *testing.T) {
	d := newDispatchReadback(t, fakeProxyConfigSHA256, false)
	d.srv.cfg.StartAfterReadback = true
	rn := &gateFake{fakeRunner: &fakeRunner{}, tr: &gateTrace{}}
	d.srv.cfg.Runner = rn
	d.dispatch()
	if rn.lastSpec.GateAgent {
		t.Fatal("a run with no extra containers asked for a held agent")
	}
	if got := d.st.State(); got != types.RunFailed {
		t.Fatalf("run state = %s, want FAILED", got)
	}
	if r, a, s := rn.counts(); r != 0 || a != 0 || s != 1 {
		t.Errorf("releases, awaits, stops = %d, %d, %d; want 0, 0, 1", r, a, s)
	}
	d.wantCreateFailure(t, "gate_not_honoured")
	if rn.execCount() != 0 {
		t.Error("the agent was started")
	}
}

// P3, both ways, with a first stop that fails: the ref is on the run before the abort, so the run is FAILED
// with its ref kept and the terminal-sandbox sweep's retry stops it. A ref that cannot be recorded is the
// created-sandbox failure it is elsewhere. Never a release, an Await or an exec.
func TestGatedRelease_P3MismatchKeepsTheRefForTheSweep(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct{ ask, held bool }{{ask: true}, {held: true}} {
		t.Run(fmt.Sprintf("ask=%t,held=%t", c.ask, c.held), func(t *testing.T) {
			g := newGateRig(t, store.ProxyStartExpected, true)
			g.d.st.dispatchTestStore.run.SandboxRef = ""
			if !c.held {
				g.sb.GateUID = ""
			}
			g.rn.stopErrs = 1
			if g.srv.gateHonoured(ctx, g.d.run, runner.SandboxSpec{GateAgent: c.ask}, g.sb) {
				t.Fatal("gateHonoured = true for a mismatch")
			}
			cur, _ := g.st.GetRun(ctx, g.d.run.ID)
			if cur.State != types.RunFailed || cur.SandboxRef != g.sb.Ref {
				t.Fatalf("after the failed stop: state %s, ref %q; want FAILED with ref %q", cur.State, cur.SandboxRef, g.sb.Ref)
			}
			if !g.srv.sweepTerminalSandboxRun(ctx, cur) {
				t.Error("the terminal-sandbox sweep did not stop the sandbox")
			}
			if r, a, s := g.rn.counts(); r != 0 || a != 0 || s != 2 || g.rn.execCount() != 0 {
				t.Errorf("releases, awaits, stops, execs = %d, %d, %d, %d; want 0, 0, 2, 0", r, a, s, g.rn.execCount())
			}
		})
	}
	t.Run("ref not recorded", func(t *testing.T) {
		g := newGateRig(t, store.ProxyStartExpected, true)
		g.st.setRefErr = errors.New("database blip")
		if g.srv.gateHonoured(ctx, g.d.run, runner.SandboxSpec{GateAgent: true}, runner.Sandbox{Ref: g.sb.Ref}) {
			t.Fatal("gateHonoured = true for a mismatch")
		}
		ev := findAudit(g.d.audit.snapshot(), g.d.run.ID, "run.create", "failure")
		if ev == nil || !strings.Contains(string(ev.Data), `"set_sandbox_ref_error"`) {
			t.Fatalf("run.create failure row = %v, want the unrecorded-ref row", ev)
		}
		if r, a, s := g.rn.counts(); r != 0 || a != 0 || s != 1 || g.d.st.State() != types.RunFailed {
			t.Errorf("releases, awaits, stops = %d, %d, %d, state %s; want 0, 0, 1, FAILED", r, a, s, g.d.st.State())
		}
	})
}

// Readback off: dispatch asks for no hold and calls no release, as before.
func TestGatedRelease_OffDispatchIsUnchanged(t *testing.T) {
	d := newDispatchReadback(t, fakeProxyConfigSHA256, false)
	rn := &gateFake{fakeRunner: &fakeRunner{}, tr: &gateTrace{}, noGate: true}
	d.srv.cfg.Runner = rn
	d.dispatch()
	if rn.lastSpec.GateAgent {
		t.Fatal("GateAgent set with the readback hold off")
	}
	if r, a, _ := rn.counts(); r != 0 || a != 0 {
		t.Errorf("releases, awaits = %d, %d; want 0, 0", r, a)
	}
	if got := d.st.State(); got == types.RunFailed || got == types.RunStarting {
		t.Errorf("run state = %s, want it started", got)
	}
}

// A run's agent is held only with the readback hold on and extra containers to hold back.
func TestGatedRelease_HoldsExtrasOnlyUnderReadback(t *testing.T) {
	extras := []runner.ExtraContainer{{Name: "db", Image: "postgres:16"}}
	for _, c := range []struct {
		on     bool
		extras []runner.ExtraContainer
		want   bool
	}{{true, extras, true}, {true, nil, false}, {false, extras, false}, {false, nil, false}} {
		srv := &Server{cfg: Config{StartAfterReadback: c.on}}
		if got := srv.holdsExtras(c.extras); got != c.want {
			t.Errorf("on=%t extras=%d: holdsExtras = %t, want %t", c.on, len(c.extras), got, c.want)
		}
	}
}

// P4 and S1b: the release is sent once, inside the lock, only when the locked reads show this sandbox's run
// STARTING with its start enforced at the start's generation; every other read sends none.
func TestGatedRelease_P4LockedReadsGateTheRelease(t *testing.T) {
	for name, c := range map[string]struct {
		set  func(g *gateRig)
		left bool   // the run is no longer STARTING: true, no release, no stop here
		why  string // the abort's readback reason
	}{
		"killed":           {set: func(g *gateRig) { g.setState(types.RunKilled) }, left: true},
		"stopped":          {set: func(g *gateRig) { g.setState(types.RunStopped) }, left: true},
		"run read error":   {set: func(g *gateRig) { g.locks.onLock = func() { g.st.failGets(1) } }, why: "gate_release_unconfirmed"},
		"ref differs":      {set: func(g *gateRig) { g.d.st.dispatchTestStore.run.SandboxRef = "other" }, why: "gate_release_unconfirmed"},
		"start read error": {set: func(g *gateRig) { g.st.startErr = errors.New("database blip") }, why: "gate_release_unconfirmed"},
		"no start":         {set: func(g *gateRig) { delete(g.d.st.memProxyStarts.starts, g.d.run.ID) }, why: "gate_release_unconfirmed"},
		"generation moved": {set: func(g *gateRig) {
			_, _ = g.d.st.BeginProxyStart(context.Background(), g.d.run.ID, 2, "j2", store.ProxyStartExpected, false)
		}, why: "gate_release_unconfirmed"},
		"pending":                {set: func(g *gateRig) { g.setStart(1, types.ProxyStartPending) }, why: "gate_release_unconfirmed"},
		"failed":                 {set: func(g *gateRig) { g.setStart(1, types.ProxyStartFailed) }, why: "gate_release_unconfirmed"},
		"unconfirmed":            {set: func(g *gateRig) { g.setStart(1, types.ProxyStartUnconfirmed) }, why: "gate_release_unconfirmed"},
		"superseded":             {set: func(g *gateRig) { g.setStart(1, types.ProxyStartSuperseded) }, why: "gate_release_unconfirmed"},
		"lock not taken in time": {set: func(g *gateRig) { g.locks.refuse = true }, why: "gate_release_busy"},
	} {
		t.Run(name, func(t *testing.T) {
			g := newGateRig(t, store.ProxyStartExpected, true)
			c.set(g)
			ok := g.release()
			if g.locks.lockCalls() != 1 {
				t.Errorf("lock calls = %d, want 1", g.locks.lockCalls())
			}
			if c.left {
				if r, a, s := g.rn.counts(); !ok || r != 0 || a != 0 || s != 0 {
					t.Fatalf("ok %t; releases, awaits, stops = %d, %d, %d; want true and 0, 0, 0", ok, r, a, s)
				}
				return
			}
			g.wantAborted(t, ok, c.why)
		})
	}
	t.Run("all hold", func(t *testing.T) {
		g := newGateRig(t, store.ProxyStartExpected, true)
		if !g.release() {
			t.Fatal("releaseGatedStart = false, want true")
		}
		want := runner.GateRelease{Ref: g.sb.Ref, PodUID: "pod-uid-1", PolicyGeneration: 1}
		if len(g.rn.releases) != 1 || g.rn.releases[0] != want {
			t.Fatalf("releases = %v, want one %v", g.rn.releases, want)
		}
		rel := g.tr.first("release")
		if !rel.locked || !rel.onHold || rel.state != types.RunStarting || rel.proxy.Generation != 1 || rel.proxy.State != types.ProxyStartEnforced {
			t.Errorf("at the release: locked %t, on the hold %t, state %s, start %d %s; want locked, STARTING, 1 enforced",
				rel.locked, rel.onHold, rel.state, rel.proxy.Generation, rel.proxy.State)
		}
		aw, where, drive := g.tr.first("await"), g.tr.first("where"), g.tr.first("drive")
		if aw.seq <= rel.seq || aw.locked || where.seq <= aw.seq || drive.seq <= where.seq {
			t.Errorf("order: release %d, await %d (locked %t), where row %d, drive row %d; want that order with the await unlocked",
				rel.seq, aw.seq, aw.locked, where.seq, drive.seq)
		}
		if g.sb.Where == nil || g.sb.Where.Node != "node-a" {
			t.Errorf("sandbox where = %v, want the Await's answer", g.sb.Where)
		}
		if len(g.tr.all("stop")) != 0 || len(g.tr.all("cas:FAILED")) != 0 {
			t.Error("a confirmed, fenced release was failed or stopped")
		}
	})
}

// P4 and S4c: a create cancelled by a kill before the fence takes no lock and sends no release; a run still
// STARTING, or a read that errors, fails with its sandbox stopped.
func TestGatedRelease_P4CancelledCreate(t *testing.T) {
	for name, c := range map[string]struct {
		set   func(g *gateRig)
		ok    bool
		locks int
	}{
		"killed before the fence": {set: func(g *gateRig) { g.setState(types.RunKilled); g.cancelCreate() }, ok: true},
		"still STARTING":          {set: func(g *gateRig) { g.cancelCreate() }},
		"read error":              {set: func(g *gateRig) { g.st.failGets(1); g.cancelCreate() }},
		"killed during the lock wait": {set: func(g *gateRig) {
			g.locks.refuse, g.locks.onLock = true, func() { g.setState(types.RunKilled); g.cancelCreate() }
		}, ok: true, locks: 1},
	} {
		t.Run(name, func(t *testing.T) {
			g := newGateRig(t, store.ProxyStartExpected, true)
			c.set(g)
			ok := g.release()
			if g.locks.lockCalls() != c.locks {
				t.Errorf("lock calls = %d, want %d", g.locks.lockCalls(), c.locks)
			}
			if c.ok {
				if r, _, s := g.rn.counts(); !ok || r != 0 || s != 0 {
					t.Fatalf("ok %t; releases %d, stops %d; want true, 0, 0", ok, r, s)
				}
				return
			}
			g.wantAborted(t, ok, "gate_release_unconfirmed")
		})
	}
}

// S1b through the hold: the release is sent only after the proxy's report enforced the start, and never for a
// start that failed, timed out, was superseded or unconfirmed, or a run killed during the hold (a read error:
// the P4 table).
func TestGatedRelease_S1bReleaseOnlyAfterTheHold(t *testing.T) {
	spec := runner.SandboxSpec{GateAgent: true}
	confirm := func(g *gateRig) <-chan bool {
		out := make(chan bool, 1)
		go func() {
			out <- g.srv.sandboxConfirmed(context.Background(), g.createCtx, g.d.run, spec, &g.sb, g.start, gateDrives, nil)
		}()
		return out
	}
	wait := func(t *testing.T, out <-chan bool) bool {
		t.Helper()
		select {
		case ok := <-out:
			return ok
		case <-time.After(5 * time.Second):
			t.Fatal("sandboxConfirmed did not return")
			return false
		}
	}
	t.Run("enforced", func(t *testing.T) {
		g := newGateRig(t, store.ProxyStartExpected, false)
		out := confirm(g)
		g.d.answered(t)
		time.Sleep(30 * time.Millisecond) // several polls of the hold
		if r, _, _ := g.rn.counts(); r != 0 {
			t.Fatalf("releases before the report = %d, want 0", r)
		}
		postLoaded(t, g.srv, g.d.run.ID, g.d.jti, fakeProxyConfigSHA256)
		if !wait(t, out) {
			t.Fatal("sandboxConfirmed = false, want true")
		}
		rel := g.tr.first("release")
		if r, a, _ := g.rn.counts(); r != 1 || a != 1 || !rel.locked || rel.proxy.State != types.ProxyStartEnforced || rel.proxy.Generation != 1 {
			t.Errorf("releases %d, awaits %d; at the release locked %t, start %d %s; want 1, 1, locked, 1 enforced",
				r, a, rel.locked, rel.proxy.Generation, rel.proxy.State)
		}
	})
	for name, during := range map[string]func(t *testing.T, g *gateRig){
		"mismatch": func(t *testing.T, g *gateRig) {
			postLoaded(t, g.srv, g.d.run.ID, g.d.jti, hashHex([]byte("other bytes")))
		},
		"superseded": func(t *testing.T, g *gateRig) {
			_, _ = g.d.st.BeginProxyStart(context.Background(), g.d.run.ID, 2, "j2", store.ProxyStartExpected, false)
		},
		"killed":  func(t *testing.T, g *gateRig) { g.setState(types.RunKilled) },
		"timeout": func(t *testing.T, g *gateRig) {},
	} {
		t.Run(name, func(t *testing.T) {
			if name == "timeout" {
				old := startReadbackWait
				startReadbackWait = 60 * time.Millisecond
				t.Cleanup(func() { startReadbackWait = old })
			}
			g := newGateRig(t, store.ProxyStartExpected, false)
			out := confirm(g)
			g.d.answered(t)
			during(t, g)
			ok := wait(t, out)
			if r, a, _ := g.rn.counts(); r != 0 || a != 0 {
				t.Errorf("releases, awaits = %d, %d; want 0, 0", r, a)
			}
			if want := name == "killed"; ok != want {
				t.Errorf("sandboxConfirmed = %t, want %t", ok, want)
			}
		})
	}
	t.Run("unconfirmed", func(t *testing.T) {
		g := newGateRig(t, store.ProxyStartLegacy, false)
		if ok := wait(t, confirm(g)); ok {
			t.Error("sandboxConfirmed = true for a start that cannot confirm")
		}
		if r, _, _ := g.rn.counts(); r != 0 {
			t.Errorf("releases = %d, want 0", r)
		}
	})
}

// S9: a writer that supersedes the start takes the same lock, so while the release is out it waits, and it
// gets the lock only after the release's failure wrote FAILED; it then reads FAILED.
func TestGatedRelease_S9SupersessionIsSerialized(t *testing.T) {
	g := newGateRig(t, store.ProxyStartExpected, true)
	g.rn.entered, g.rn.block = make(chan struct{}), make(chan struct{})
	g.rn.releaseErr = errors.New("the patch's reply was lost")
	out := make(chan bool, 1)
	go func() { out <- g.release() }()
	<-g.rn.entered
	type taken struct {
		state types.RunState
		after int // steps recorded when the lock was taken
	}
	got := make(chan taken, 1)
	go func() {
		lctx, unlock, ok := g.srv.lockRunOpWithin(context.Background(), g.d.run.ID, 5*time.Second)
		if !ok {
			got <- taken{}
			return
		}
		defer unlock()
		g.tr.mu.Lock()
		n := len(g.tr.steps)
		g.tr.mu.Unlock()
		cur, _ := g.st.GetRun(lctx, g.d.run.ID)
		got <- taken{state: cur.State, after: n}
	}()
	select {
	case <-got:
		t.Fatal("the run's lock was taken while the release was out")
	case <-time.After(50 * time.Millisecond):
	}
	close(g.rn.block)
	tk := <-got
	cas := g.tr.first("cas:FAILED")
	if tk.state != types.RunFailed || cas.seq == 0 || cas.seq > tk.after || !cas.locked || !cas.onHold {
		t.Fatalf("the superseding writer read %s after %d steps; FAILED write at %d (locked %t, on the hold %t); want FAILED written inside the lock first",
			tk.state, tk.after, cas.seq, cas.locked, cas.onHold)
	}
	if ok := <-out; ok {
		t.Fatal("releaseGatedStart = true, want false")
	}
	if row := g.createRow(t); row == nil || row["gate"] != "unknown" {
		t.Errorf("run.create failure row = %v, want gate unknown", row)
	}
	if r, a, s := g.rn.counts(); r != 1 || a != 0 || s != 1 {
		t.Errorf("releases, awaits, stops = %d, %d, %d; want 1, 0, 1", r, a, s)
	}
}

// P12 and S13: a release counts only when confirmed, in time, with the lock held throughout. Anything else
// fails the run in P12's order with the gate value of what the pod did, no Await and no RUNNING.
func TestGatedRelease_P12ReleaseCountsOnlyConfirmedAndFenced(t *testing.T) {
	for name, c := range map[string]struct {
		set    func(g *gateRig)
		lose   bool // the database answers the lock lost while the in-process hold stays live
		gate   string
		inLock bool // the FAILED write lands inside the still-held lock
		sent   int  // release calls
		awaits int
	}{
		"refused":                   {set: func(g *gateRig) { g.rn.releaseErr = fmt.Errorf("%w: pod gone", runner.ErrGateNotReleased) }, gate: "not_released", inLock: true, sent: 1},
		"refused, hold lost":        {set: func(g *gateRig) { g.rn.releaseErr = errGateHoldLost }, gate: "not_held", inLock: true, sent: 1},
		"other error":               {set: func(g *gateRig) { g.rn.releaseErr = errors.New("connection reset") }, gate: "unknown", inLock: true, sent: 1},
		"lock dropped, error":       {set: func(g *gateRig) { g.rn.beforeRelease, g.rn.releaseErr = g.locks.drop, errors.New("connection reset") }, gate: "unknown", sent: 1},
		"lock dropped, confirmed":   {set: func(g *gateRig) { g.rn.beforeRelease = g.locks.drop }, gate: "released", sent: 1},
		"loss not yet reported":     {set: func(g *gateRig) {}, lose: true, gate: "released", sent: 1},
		"await error":               {set: func(g *gateRig) { g.rn.awaitErr = errors.New("agent never ran") }, gate: "released", sent: 1, awaits: 1},
		"no releaser on the runner": {set: func(g *gateRig) { g.srv.cfg.Runner = gateNoReleaser{Runner: g.rn} }, gate: "not_released", inLock: true},
	} {
		t.Run(name, func(t *testing.T) {
			g := newGateRig(t, store.ProxyStartExpected, true)
			c.set(g)
			if c.lose {
				gateLoseHeldLocks(t)
			}
			ok := g.release()
			cas, unlock := g.wantFailedRelease(t, ok, c.gate, c.sent, c.awaits)
			if cas.onHold != c.inLock || cas.locked != c.inLock || (cas.seq < unlock.seq) != c.inLock {
				t.Errorf("FAILED write at %d (on the hold %t, locked %t), the unlock at %d; want inside the lock, before the unlock: %t",
					cas.seq, cas.onHold, cas.locked, unlock.seq, c.inLock)
			}
			if got := g.d.st.State(); got != types.RunFailed || g.d.st.FailureHint() == "" {
				t.Errorf("run state = %s, hint %q; want FAILED with a hint", got, g.d.st.FailureHint())
			}
			if n := len(g.tr.all("cas:FAILED")); n != 1 {
				t.Errorf("FAILED writes = %d, want 1 after a won first write", n)
			}
			// The pod's containers start at the release (an adopted pod's are the platform's own): the row that says
			// the agent never started is written only where the runner confirmed no release applied.
			if row := findAudit(g.d.audit.snapshot(), g.d.run.ID, "run.complete", "failure"); (row != nil) != (c.gate == "not_released") {
				t.Errorf("gate %s: run.complete row written %t, want %t", c.gate, row != nil, c.gate == "not_released")
			}
		})
	}
}

// A held start that failed at its release check gets a hint of its own cause, stopped or not, never the
// unconfirmed-proxy hint: its proxy had confirmed. Any other readback reason keeps that hint.
func TestGatedRelease_AbortHintPerReason(t *testing.T) {
	for why, cause := range map[string]string{
		"gate_not_honoured":        "did not hold the run's agent pod for the policy readback as Wardyn asked",
		"gate_release_busy":        "the run's lock stayed busy",
		"gate_release_unconfirmed": "could not confirm the run was still starting",
	} {
		for _, stopped := range []bool{true, false} {
			hint := gateAbortHint(why, stopped)
			if !strings.Contains(hint, cause) || strings.Contains(hint, "did not confirm the policy") || strings.Contains(hint, "not confirmed yet") == stopped {
				t.Errorf("%s, stopped %t: hint %q, want its cause %q and the stop's state, and no unconfirmed-proxy text", why, stopped, hint, cause)
			}
		}
	}
	for _, stopped := range []bool{true, false} {
		if got := gateAbortHint("start_superseded", stopped); got != unconfirmedHint(stopped) {
			t.Errorf("start_superseded, stopped %t: hint %q, want %q", stopped, got, unconfirmedHint(stopped))
		}
	}
}

// errGateHoldLost is the k8s driver's refusal of a release whose held pod no longer showed its hold.
var errGateHoldLost = fmt.Errorf("k8s: release gate: %w: %w (spec.nodeName)", runner.ErrGateNotReleased, runner.ErrGateHoldLost)

// A refused release whose pod no longer showed its hold records gate not_held, and the run's hint says the
// containers may have started before Wardyn checked it. A refusal with the hold intact keeps not_released and
// says nothing of a start, as does ErrGateHoldLost without ErrGateNotReleased, which is an unknown outcome.
func TestGatedRelease_HoldLostRecordsNotHeld(t *testing.T) {
	for name, c := range map[string]struct {
		err     error
		gate    string
		started bool
	}{
		"hold lost":           {err: errGateHoldLost, gate: "not_held", started: true},
		"hold intact":         {err: fmt.Errorf("k8s: release gate: %w: the held pod is not as it was created (metadata.labels)", runner.ErrGateNotReleased), gate: "not_released"},
		"hold lost, no class": {err: fmt.Errorf("release: %w", runner.ErrGateHoldLost), gate: "unknown", started: true},
	} {
		t.Run(name, func(t *testing.T) {
			g := newGateRig(t, store.ProxyStartExpected, true)
			g.rn.releaseErr = c.err
			g.wantFailedRelease(t, g.release(), c.gate, 1, 0)
			hint := g.d.st.FailureHint()
			if got := strings.Contains(hint, "the containers may have started before Wardyn checked it"); got != c.started {
				t.Errorf("failure hint %q says the containers may have started: %t, want %t", hint, got, c.started)
			}
		})
	}
}

// S13, the call's deadline: a release answered only after gateReleaseCallTimeout, confirmed or unknown, does
// not count; the FAILED write lands inside the lock, still held. Both cases wait out the real deadline, together.
func TestGatedRelease_S13CallDeadline(t *testing.T) {
	rigs := map[string]*gateRig{"confirmed": newGateRig(t, store.ProxyStartExpected, true), "unknown": newGateRig(t, store.ProxyStartExpected, true)}
	oks := map[string]bool{}
	var mu sync.Mutex
	var wg sync.WaitGroup
	for late, g := range rigs {
		g.rn.late = late
		wg.Add(1)
		go func() {
			defer wg.Done()
			ok := g.release()
			mu.Lock()
			oks[late] = ok
			mu.Unlock()
		}()
	}
	wg.Wait()
	for late, g := range rigs {
		t.Run(late, func(t *testing.T) {
			gate := map[string]string{"confirmed": "released", "unknown": "unknown"}[late]
			cas, unlock := g.wantFailedRelease(t, oks[late], gate, 1, 0)
			if !cas.onHold || !cas.locked || cas.seq >= unlock.seq {
				t.Errorf("FAILED write at %d (on the hold %t, locked %t), the unlock at %d; want inside the lock, before the unlock",
					cas.seq, cas.onHold, cas.locked, unlock.seq)
			}
			if late == "unknown" {
				time.Sleep(50 * time.Millisecond) // the release applies after its caller gave up
				if g.tr.first("apply").seq == 0 || g.d.st.State() != types.RunFailed || len(g.tr.all("cas:RUNNING")) != 0 {
					t.Errorf("after the late apply: applied %t, state %s; want FAILED with no RUNNING write", g.tr.first("apply").seq != 0, g.d.st.State())
				}
			}
		})
	}
}

// S13 and P12, the FAILED write's own failure: dispatch still writes the row and stops, then writes FAILED once
// more. One store error: the second write wins (FAILED, with its hint). Two: the run is left STARTING. A kill
// that won first: both writes lose, with no effects and no run.fail row.
func TestGatedRelease_S13FailedWriteFails(t *testing.T) {
	for name, c := range map[string]struct {
		set   func(g *gateRig)
		state types.RunState
		hint  bool
		fails int // run.fail rows
	}{
		"one store error":  {set: func(g *gateRig) { g.st.failEnds = 1 }, state: types.RunFailed, hint: true, fails: 1},
		"two store errors": {set: func(g *gateRig) { g.st.failEnds = 2 }, state: types.RunStarting, fails: 2},
		"kill won first":   {set: func(g *gateRig) { g.rn.beforeRelease = func() { g.setState(types.RunKilled) } }, state: types.RunKilled},
	} {
		t.Run(name, func(t *testing.T) {
			g := newGateRig(t, store.ProxyStartExpected, true)
			g.rn.releaseErr = errors.New("connection reset")
			c.set(g)
			g.wantFailedRelease(t, g.release(), "unknown", 1, 0)
			writes, stop := g.tr.all("cas:FAILED"), g.tr.first("stop")
			if len(writes) != 2 {
				t.Fatalf("FAILED writes = %d, want 2", len(writes))
			}
			if writes[1].seq <= stop.seq {
				t.Errorf("the second FAILED write at %d, the stop at %d; want the write after the stop", writes[1].seq, stop.seq)
			}
			if got := g.d.st.State(); got != c.state || (g.d.st.FailureHint() != "") != c.hint {
				t.Errorf("run state = %s, hint %q; want %s, hint %t", got, g.d.st.FailureHint(), c.state, c.hint)
			}
			if n := len(g.tr.all("runfail")); n != c.fails {
				t.Errorf("run.fail rows = %d, want %d", n, c.fails)
			}
		})
	}
}

// S4d: the gap after the locked read and before the patch. A kill that lands there with its cancellation lost:
// the release applies and the start is reported, then dispatch's RUNNING write loses and stops the sandbox
// once. A pod deleted there: the patch is refused, gate not_released.
func TestGatedRelease_S4dTheGapBeforeThePatch(t *testing.T) {
	t.Run("kill, release lands", func(t *testing.T) {
		g := newGateRig(t, store.ProxyStartExpected, true)
		g.rn.beforeRelease = func() { g.setState(types.RunKilled) }
		if !g.release() {
			t.Fatal("releaseGatedStart = false, want true")
		}
		// dispatchRun's next step, as it is written there: the conditional RUNNING write, and the stop when it loses.
		ctx := context.Background()
		if applied, uerr := g.srv.casRunState(ctx, g.d.run.ID, types.RunStarting, types.RunRunning); uerr != nil || !applied {
			g.srv.stopSandboxOrAudit(ctx, g.d.run.ID, g.sb.Ref, "run.dispatch")
			g.srv.auditLostStart(ctx, g.d.run.ID, g.sb.Ref, uerr)
		}
		if r, a, s := g.rn.counts(); r != 1 || a != 1 || s != 1 {
			t.Errorf("releases, awaits, stops = %d, %d, %d; want 1, 1, 1", r, a, s)
		}
		if got := g.d.st.State(); got != types.RunKilled {
			t.Errorf("run state = %s, want KILLED", got)
		}
		evs := g.d.audit.snapshot()
		if findAudit(evs, g.d.run.ID, "run.sandbox.start", "success") == nil || findAudit(evs, g.d.run.ID, "run.dispatch", "failure") == nil {
			t.Error("the rows do not show the start and the lost RUNNING write")
		}
	})
	t.Run("pod deleted", func(t *testing.T) {
		g := newGateRig(t, store.ProxyStartExpected, true)
		g.rn.beforeRelease = func() {
			g.rn.mu.Lock()
			g.rn.releaseErr = fmt.Errorf("%w: the pod is being deleted", runner.ErrGateNotReleased)
			g.rn.mu.Unlock()
		}
		g.wantFailedRelease(t, g.release(), "not_released", 1, 0)
	})
}

// gateNoReleaser is the fake seen only as a runner.Runner: a runner that cannot release a held pod.
type gateNoReleaser struct {
	runner.Runner
}

// gateLoseHeldLocks stands in a database that answers every held lock as lost, while the in-process hold and
// its context stay live: a loss the hold's watcher has not reported yet.
func gateLoseHeldLocks(t *testing.T) {
	old := lockLost
	lockLost = func(ctx context.Context) bool { return len(db.HeldLocks(ctx)) > 0 }
	t.Cleanup(func() { lockLost = old })
}

// The managed-settings row of a held pod is written once its containers have started, after AwaitGatedStart
// answered: a release that failed, or a start that never came, writes none, and a start writes exactly one.
func TestGatedRelease_HeldStartWritesItsManagedSettingsRowAfterTheStart(t *testing.T) {
	for name, c := range map[string]struct {
		set  func(g *gateRig)
		want int
	}{
		"started":                {set: func(g *gateRig) {}, want: 1},
		"release refused":        {set: func(g *gateRig) { g.rn.releaseErr = fmt.Errorf("%w: pod gone", runner.ErrGateNotReleased) }},
		"release error":          {set: func(g *gateRig) { g.rn.releaseErr = errors.New("connection reset") }},
		"containers never start": {set: func(g *gateRig) { g.rn.awaitErr = errors.New("agent never ran") }},
	} {
		t.Run(name, func(t *testing.T) {
			g := newGateRig(t, store.ProxyStartExpected, true)
			c.set(g)
			g.started = func() { g.tr.add(context.Background(), "policy-row") }
			ok := g.release()
			if ok != (c.want == 1) {
				t.Fatalf("releaseGatedStart = %t, want %t", ok, c.want == 1)
			}
			rows := g.tr.all("policy-row")
			if len(rows) != c.want {
				t.Fatalf("managed-settings rows = %d, want %d", len(rows), c.want)
			}
			if c.want == 1 {
				if await := g.tr.first("await"); await.seq == 0 || rows[0].seq <= await.seq {
					t.Errorf("row at step %d, await at step %d; want the row after the start was confirmed", rows[0].seq, await.seq)
				}
			}
		})
	}
}
