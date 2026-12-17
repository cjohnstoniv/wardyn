// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A service registration's check worker, its fences, its ledger and its reaper against a real Postgres and a fake
// cluster (runWork, runServicePrewrappedCheck, startServicePrewrappedReaper). Guarded by WARDYN_TEST_PG.
// The fake keeps a per-attempt model of the objects the check leaves behind, so each test reads what a cluster
// would hold. Nothing here starts a goroutine of its own: the worker, its watch and the reaper are the code's.

const (
	// cwPrefix is the prewrapped prefix these tests grant.
	cwPrefix = "registry.example.com/team/*"
	// cwNS is the namespace the fake checks in unless a test serves another.
	cwNS = "checks"
)

// The log lines the worker and the reaper write.
const (
	cwMsgStopped      = "wardynd: service image check stopped"
	cwMsgLate         = "wardynd: service image check not started: its deadline passed"
	cwMsgBound        = "wardynd: service image check bound passed; nothing published"
	cwMsgNotPublished = "wardynd: service image check not published"
	cwMsgNotReaped    = "wardynd: service image check not yet reaped; another pass retries"
	cwMsgNotServed    = "wardynd: service image check is in a namespace this server does not serve; its slot stays"
	cwMsgBeat         = "wardynd: service image check heartbeat not renewed"
)

// ---- the log ----

type cwRec struct {
	level slog.Level
	msg   string
	attrs map[string]string
}

// cwLog is every record the default logger took while a test ran.
type cwLog struct {
	mu   sync.Mutex
	recs []cwRec
}

// count is how many records carry msg and every key/value pair in kv.
func (l *cwLog) count(msg string, kv ...string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, r := range l.recs {
		if r.msg != msg {
			continue
		}
		match := true
		for i := 0; i+1 < len(kv); i += 2 {
			if r.attrs[kv[i]] != kv[i+1] {
				match = false
			}
		}
		if match {
			n++
		}
	}
	return n
}

type cwHandler struct {
	log   *cwLog
	attrs []slog.Attr
}

func (h *cwHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *cwHandler) Handle(_ context.Context, r slog.Record) error {
	rec := cwRec{level: r.Level, msg: r.Message, attrs: map[string]string{}}
	for _, a := range h.attrs {
		rec.attrs[a.Key] = a.Value.String()
	}
	r.Attrs(func(a slog.Attr) bool {
		rec.attrs[a.Key] = a.Value.String()
		return true
	})
	h.log.mu.Lock()
	h.log.recs = append(h.log.recs, rec)
	h.log.mu.Unlock()
	return nil
}

func (h *cwHandler) WithAttrs(as []slog.Attr) slog.Handler {
	return &cwHandler{log: h.log, attrs: append(slices.Clone(h.attrs), as...)}
}

func (h *cwHandler) WithGroup(string) slog.Handler { return h }

// ---- the timings ----

// cwTimes shortens the worker's package vars for one test; a zero field takes the default below. The defaults are
// the spec's, except where a bound that a loaded box could miss decides nothing: the liveness read is 3 s, and the
// start-by is 2 s.
type cwTimes struct {
	poll, read, stale, startBy, bound, fence time.Duration
	hook                                     func() // servicePrewrappedBeforeInvoke
}

// cwSetup sets the vars and captures the log. It registers the restore first, so it runs last: every server a test
// builds afterwards has joined its background work (WaitBackground) before a var changes back.
func cwSetup(t *testing.T, tm cwTimes) *cwLog {
	t.Helper()
	pick := func(v, def time.Duration) time.Duration {
		if v > 0 {
			return v
		}
		return def
	}
	oldPoll, oldRead, oldStale, oldEvery := servicePrewrappedLivePoll, servicePrewrappedLiveRead, servicePrewrappedWorkStale, servicePrewrappedReapEvery
	oldFence, oldStartBy, oldBound, oldAge := servicePrewrappedCreateFence, servicePrewrappedStartBy, servicePrewrappedCheckBound, servicePrewrappedFenceAge
	oldHook, oldLog := servicePrewrappedBeforeInvoke, slog.Default()
	t.Cleanup(func() {
		servicePrewrappedLivePoll, servicePrewrappedLiveRead, servicePrewrappedWorkStale, servicePrewrappedReapEvery = oldPoll, oldRead, oldStale, oldEvery
		servicePrewrappedCreateFence, servicePrewrappedStartBy, servicePrewrappedCheckBound, servicePrewrappedFenceAge = oldFence, oldStartBy, oldBound, oldAge
		servicePrewrappedBeforeInvoke = oldHook
		slog.SetDefault(oldLog)
	})
	servicePrewrappedLivePoll = pick(tm.poll, 50*time.Millisecond)
	servicePrewrappedLiveRead = pick(tm.read, 3*time.Second)
	servicePrewrappedWorkStale = pick(tm.stale, 300*time.Millisecond)
	servicePrewrappedReapEvery = 100 * time.Millisecond
	servicePrewrappedCreateFence = pick(tm.fence, 200*time.Millisecond)
	servicePrewrappedStartBy = pick(tm.startBy, 2*time.Second)
	servicePrewrappedCheckBound = pick(tm.bound, servicePrewrappedCheckBound)
	servicePrewrappedFenceAge = servicePrewrappedStartBy + servicePrewrappedCheckBound + servicePrewrappedCreateFence
	servicePrewrappedBeforeInvoke = tm.hook
	log := &cwLog{}
	slog.SetDefault(slog.New(&cwHandler{log: log}))
	return log
}

// cwDelay is a BeforeInvoke hook that records when it was entered and then pauses for a set time.
type cwDelay struct {
	mu      sync.Mutex
	pause   time.Duration
	entered time.Time
}

func (d *cwDelay) set(pause time.Duration) {
	d.mu.Lock()
	d.pause = pause
	d.mu.Unlock()
}

func (d *cwDelay) enteredAt() time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.entered
}

func (d *cwDelay) run() {
	d.mu.Lock()
	d.entered = time.Now()
	pause := d.pause
	d.mu.Unlock()
	time.Sleep(pause)
}

// ---- the fake cluster and its runner ----

// cwKey names one attempt's objects in one namespace.
type cwKey struct {
	attempt uuid.UUID
	ns      string
}

// cwCluster is what the fake holds for one attempt in one namespace.
type cwCluster struct {
	pods   int  // the check's own pods
	late   int  // pods a create that landed late left behind
	policy bool // the deny-all NetworkPolicy
	stuck  bool // a reap answers an error and the pods stay listed
	events []string
}

// cwLate stands in for a create that lands after an empty list: the first containment or reap that runs at or after
// after, once it has emptied the list, leaves a pod behind. onReap limits that to a reap.
type cwLate struct {
	after    time.Time
	onReap   bool
	appeared bool
}

// cwCall is one containment or reap the runner was asked for.
type cwCall struct {
	kind    string // contain or reap
	attempt uuid.UUID
	ns      string
	at      time.Time
	err     error
	acted   bool // the namespace was served, so the call touched the model
}

// cwCheckRec is one keep-policy check call: the context it got and what that context said when it returned.
type cwCheckRec struct {
	attempt        uuid.UUID
	ref            string
	ctx            context.Context
	deadline       time.Time
	hasDeadline    bool
	at             time.Time
	returned       bool
	returnedAt     time.Time
	ctxErrAtReturn error
}

const (
	cwGated         = iota // waits for a release or for a containment of its attempt
	cwImmediate            // answers at once
	cwUntilDeadline        // waits for its context to end
)

// ctxPrewrapRunner is a fenced prewrapped image checker over a fake cluster. Its keep-policy check waits for its
// gate, for a containment of its attempt (then it answers failed, as the k8s checker does once its pod is gone), or,
// wedged, for a release or the test's end only.
type ctxPrewrapRunner struct {
	*fakeRunner
	mu        sync.Mutex
	served    []string
	verdicts  []runner.ImageArchVerdict
	mode      int
	wedged    bool
	stuckAll  bool
	late      cwLate
	cluster   map[cwKey]*cwCluster
	calls     []cwCall
	checks    []*cwCheckRec
	contained map[uuid.UUID]chan struct{}
	admin     []uuid.UUID
	gate      chan struct{}
	adminGate chan struct{}
	done      chan struct{}
	once      sync.Once
}

var _ runner.FencedPrewrappedImageChecker = (*ctxPrewrapRunner)(nil)

func newCtxPrewrapRunner(served ...string) *ctxPrewrapRunner {
	if len(served) == 0 {
		served = []string{cwNS}
	}
	return &ctxPrewrapRunner{
		fakeRunner: &fakeRunner{}, served: served,
		verdicts: []runner.ImageArchVerdict{{Arch: "amd64", Code: runner.ImageCheckPassed}, {Arch: "arm64", Code: runner.ImageCheckPlatformMissing}},
		cluster:  map[cwKey]*cwCluster{}, contained: map[uuid.UUID]chan struct{}{},
		gate: make(chan struct{}, 64), adminGate: make(chan struct{}, 64), done: make(chan struct{}),
	}
}

// finish ends every wait the runner holds. Register it after the server's own cleanup, so it runs first.
func (r *ctxPrewrapRunner) finish() { r.once.Do(func() { close(r.done) }) }

func (r *ctxPrewrapRunner) clusterLocked(attempt uuid.UUID, ns string) *cwCluster {
	k := cwKey{attempt, ns}
	cl := r.cluster[k]
	if cl == nil {
		cl = &cwCluster{stuck: r.stuckAll}
		r.cluster[k] = cl
	}
	return cl
}

func (r *ctxPrewrapRunner) containedLocked(attempt uuid.UUID) chan struct{} {
	c := r.contained[attempt]
	if c == nil {
		c = make(chan struct{})
		r.contained[attempt] = c
	}
	return c
}

// lateLocked leaves the late pod behind when it is due: after a containment or a reap has emptied the list.
func (r *ctxPrewrapRunner) lateLocked(cl *cwCluster, reap bool) {
	if r.late.after.IsZero() || r.late.appeared || time.Now().Before(r.late.after) || (r.late.onReap && !reap) {
		return
	}
	r.late.appeared = true
	cl.late++
	cl.events = append(cl.events, "late-pod")
}

func (r *ctxPrewrapRunner) PrewrappedCheckUnavailable() string { return "" }

func (r *ctxPrewrapRunner) PrewrappedCheckNamespace() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.served[0]
}

// CheckPrewrappedImage is the admin path's check: it waits for one token on adminGate, then answers the verdicts.
func (r *ctxPrewrapRunner) CheckPrewrappedImage(_ context.Context, attempt uuid.UUID, _ string) []runner.ImageArchVerdict {
	r.mu.Lock()
	r.admin = append(r.admin, attempt)
	v := slices.Clone(r.verdicts)
	r.mu.Unlock()
	select {
	case <-r.adminGate:
	case <-r.done:
	}
	return v
}

func cwFailedVerdicts() []runner.ImageArchVerdict {
	return []runner.ImageArchVerdict{{Arch: "amd64", Code: runner.ImageCheckFailed, Detail: "pod gone"}, {Arch: "arm64", Code: runner.ImageCheckFailed, Detail: "pod gone"}}
}

func (r *ctxPrewrapRunner) CheckPrewrappedImageKeepingPolicy(ctx context.Context, attempt uuid.UUID, ref string) []runner.ImageArchVerdict {
	r.mu.Lock()
	rec := &cwCheckRec{attempt: attempt, ref: ref, ctx: ctx, at: time.Now()}
	rec.deadline, rec.hasDeadline = ctx.Deadline()
	r.checks = append(r.checks, rec)
	cl := r.clusterLocked(attempt, r.served[0])
	cl.policy, cl.pods = true, len(runner.PrewrappedCandidateArches)
	cl.events = append(cl.events, "check-start")
	mode, wedged, verdicts := r.mode, r.wedged, slices.Clone(r.verdicts)
	contained := r.containedLocked(attempt)
	r.mu.Unlock()

	switch {
	case mode == cwImmediate:
	case mode == cwUntilDeadline:
		select {
		case <-ctx.Done():
		case <-r.done:
		}
	case wedged:
		select {
		case <-r.gate:
		case <-r.done:
		}
	default:
		select {
		case <-r.gate:
		case <-contained:
			verdicts = cwFailedVerdicts()
		case <-r.done:
			verdicts = cwFailedVerdicts()
		}
	}

	r.mu.Lock()
	rec.returnedAt, rec.ctxErrAtReturn, rec.returned = time.Now(), ctx.Err(), true
	if !cl.stuck {
		cl.pods = 0 // each pod is deleted once its verdict is read; the policy stays
	}
	cl.events = append(cl.events, "check-returned")
	r.mu.Unlock()
	return verdicts
}

func (r *ctxPrewrapRunner) ContainPrewrappedImageCheck(_ context.Context, attempt uuid.UUID, ns string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	call := cwCall{kind: "contain", attempt: attempt, ns: ns, at: time.Now()}
	if !slices.Contains(r.served, ns) {
		call.err = runner.ErrPlacementNotServed
		r.calls = append(r.calls, call)
		return call.err
	}
	call.acted = true
	cl := r.clusterLocked(attempt, ns)
	cl.events = append(cl.events, fmt.Sprintf("contain:pods=%d,late=%d", cl.pods, cl.late))
	if !cl.stuck {
		cl.pods, cl.late = 0, 0
	}
	r.lateLocked(cl, false)
	if c := r.containedLocked(attempt); !isClosed(c) {
		close(c)
	}
	r.calls = append(r.calls, call)
	return nil
}

func (r *ctxPrewrapRunner) ReapPrewrappedImageCheck(_ context.Context, attempt uuid.UUID, ns string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	call := cwCall{kind: "reap", attempt: attempt, ns: ns, at: time.Now()}
	if !slices.Contains(r.served, ns) {
		call.err = runner.ErrPlacementNotServed
		r.calls = append(r.calls, call)
		return call.err
	}
	call.acted = true
	cl := r.clusterLocked(attempt, ns)
	if cl.stuck {
		call.err = errors.New("a pod of the attempt is stuck terminating")
		cl.events = append(cl.events, fmt.Sprintf("reap-refused:pods=%d,late=%d", cl.pods, cl.late))
		r.calls = append(r.calls, call)
		return call.err
	}
	cl.events = append(cl.events, fmt.Sprintf("reap-pods:pods=%d,late=%d", cl.pods, cl.late))
	cl.pods, cl.late = 0, 0
	cl.events = append(cl.events, "reap-policy")
	cl.policy = false
	r.lateLocked(cl, true)
	r.calls = append(r.calls, call)
	return nil
}

func isClosed(c chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

// release lets n gated or wedged keep-policy checks answer their verdicts.
func (r *ctxPrewrapRunner) release(n int) {
	for range n {
		r.gate <- struct{}{}
	}
}

// releaseAdmin lets n admin-path checks answer.
func (r *ctxPrewrapRunner) releaseAdmin(n int) {
	for range n {
		r.adminGate <- struct{}{}
	}
}

func (r *ctxPrewrapRunner) setMode(m int) { r.mu.Lock(); r.mode = m; r.mu.Unlock() }

func (r *ctxPrewrapRunner) setWedged(v bool) { r.mu.Lock(); r.wedged = v; r.mu.Unlock() }

func (r *ctxPrewrapRunner) setVerdicts(vs ...runner.ImageArchVerdict) {
	r.mu.Lock()
	r.verdicts = vs
	r.mu.Unlock()
}

func (r *ctxPrewrapRunner) setServed(ns ...string) { r.mu.Lock(); r.served = ns; r.mu.Unlock() }

func (r *ctxPrewrapRunner) setLate(after time.Time, onReap bool) {
	r.mu.Lock()
	r.late = cwLate{after: after, onReap: onReap}
	r.mu.Unlock()
}

// setStuckAll marks every attempt's pods, those the model already holds and those it will, stuck or not.
func (r *ctxPrewrapRunner) setStuckAll(v bool) {
	r.mu.Lock()
	r.stuckAll = v
	for _, cl := range r.cluster {
		cl.stuck = v
	}
	r.mu.Unlock()
}

func (r *ctxPrewrapRunner) setStuck(attempt uuid.UUID, ns string, v bool) {
	r.mu.Lock()
	r.clusterLocked(attempt, ns).stuck = v
	r.mu.Unlock()
}

// seed puts objects in the model for an attempt whose check this runner never ran.
func (r *ctxPrewrapRunner) seed(attempt uuid.UUID, ns string, pods int, policy, stuck bool) {
	r.mu.Lock()
	cl := r.clusterLocked(attempt, ns)
	cl.pods, cl.policy, cl.stuck = pods, policy, stuck
	r.mu.Unlock()
}

// state is a copy of what the model holds for an attempt in a namespace.
func (r *ctxPrewrapRunner) state(attempt uuid.UUID, ns string) cwCluster {
	r.mu.Lock()
	defer r.mu.Unlock()
	cl := *r.clusterLocked(attempt, ns)
	cl.events = slices.Clone(cl.events)
	return cl
}

func (r *ctxPrewrapRunner) checkRec(attempt uuid.UUID) (cwCheckRec, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.checks {
		if c.attempt == attempt {
			return *c, true
		}
	}
	return cwCheckRec{}, false
}

func (r *ctxPrewrapRunner) callsFor(kind string, attempt uuid.UUID) []cwCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []cwCall
	for _, c := range r.calls {
		if c.kind == kind && c.attempt == attempt {
			out = append(out, c)
		}
	}
	return out
}

func (r *ctxPrewrapRunner) allCalls() []cwCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.calls)
}

func (r *ctxPrewrapRunner) adminAttempts() []uuid.UUID {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.admin)
}

// ---- the fault stores ----

// The modes of liveFaultStore and faultRevocations.
const (
	cwPass int32 = iota
	cwFail
	cwHang
)

// liveFaultStore is the store with a liveness test that can fail or hang. In pass mode it calls the store and, after
// each call that returns without error, sends the time it completed. A failing store also refuses a release.
type liveFaultStore struct {
	PG   store.PG
	mode atomic.Int32
	done chan time.Time
}

var _ store.ServicePrewrappedStore = overPG(&liveFaultStore{})

func (s *liveFaultStore) ServiceImageCheckLive(ctx context.Context, c store.ServiceImageCheck, startBy time.Duration) (bool, error) {
	switch s.mode.Load() {
	case cwFail:
		return false, errors.New("the service image check store is unavailable")
	case cwHang:
		<-ctx.Done()
		return false, ctx.Err()
	}
	live, err := s.PG.ServiceImageCheckLive(ctx, c, startBy)
	if err == nil {
		select {
		case s.done <- time.Now():
		default: // nobody is reading: the buffer is only for the test that does
		}
	}
	return live, err
}

func (s *liveFaultStore) ReleaseServiceImageCheckWork(ctx context.Context, attempt uuid.UUID) error {
	if s.mode.Load() == cwFail {
		return errors.New("the service image check store is unavailable")
	}
	return s.PG.ReleaseServiceImageCheckWork(ctx, attempt)
}

// faultRevocations is the harness's revocation store with a session read that can fail or hang.
type faultRevocations struct {
	*pgTestRevocations
	mode atomic.Int32
}

var _ oidc.SessionRevocations = (*faultRevocations)(nil)

func (f *faultRevocations) fault(ctx context.Context) error {
	switch f.mode.Load() {
	case cwFail:
		return errors.New("the revocation store is unavailable")
	case cwHang:
		<-ctx.Done()
		return ctx.Err()
	}
	return nil
}

func (f *faultRevocations) SessionStatus(ctx context.Context, sub, email string, issue oidc.Issue, epoch int64) (oidc.SessionStatus, error) {
	if err := f.fault(ctx); err != nil {
		return oidc.SessionLive, err
	}
	return f.pgTestRevocations.SessionStatus(ctx, sub, email, issue, epoch)
}

func (f *faultRevocations) IsSessionRevoked(ctx context.Context, sub, email string, issuedAt time.Time) (bool, error) {
	if err := f.fault(ctx); err != nil {
		return false, err
	}
	return f.pgTestRevocations.IsSessionRevoked(ctx, sub, email, issuedAt)
}

func (f *faultRevocations) IsSessionRevokedSeq(ctx context.Context, sub, email string, seq int64) (bool, error) {
	if err := f.fault(ctx); err != nil {
		return false, err
	}
	return f.pgTestRevocations.IsSessionRevokedSeq(ctx, sub, email, seq)
}

// ---- the waits ----

// cwWaitFor polls cond every 10 ms until it holds, failing the test after d.
func cwWaitFor(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out after %s waiting for %s", d, what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// cwWait is cwWaitFor with the ceiling the waits that are not themselves the assertion share.
func cwWait(t *testing.T, what string, cond func() bool) {
	t.Helper()
	cwWaitFor(t, 10*time.Second, what, cond)
}

// cwHoldsUntil fails the test when cond is false at any poll before until.
func cwHoldsUntil(t *testing.T, until time.Time, what string, cond func() bool) {
	t.Helper()
	for time.Now().Before(until) {
		if !cond() {
			t.Fatalf("%s: it did not hold until %s", what, until.Format(time.RFC3339Nano))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// cwImage is the n-th digest-pinned image under cwPrefix.
func cwImage(n int) string {
	return fmt.Sprintf("registry.example.com/team/app%d@sha256:%064x", n, n)
}

func cwBody(n int) string {
	return fmt.Sprintf(`{"kind":"prewrapped","name":"app%d","image":"%s"}`, n, cwImage(n))
}

func cwPrepare(_ context.Context, ev types.AuditEvent) (types.AuditEvent, error) { return ev, nil }

// ---- the environment ----

// cwEnv is a service identity holding cwPrefix, with a token, on a server whose runner is a ctxPrewrapRunner, whose
// store is a liveFaultStore and whose revocation store is a faultRevocations.
type cwEnv struct {
	svcGovEnv
	srv *Server
	rn  *ctxPrewrapRunner
	fs  *liveFaultStore
	fr  *faultRevocations
	log *cwLog
	tok string
}

func newCWEnv(t *testing.T, tm cwTimes) *cwEnv {
	t.Helper()
	log := cwSetup(t, tm)
	e := &cwEnv{svcGovEnv: newSvcGovEnv(t), log: log}
	e.srv = e.h.srv
	e.rn = newCtxPrewrapRunner()
	t.Cleanup(e.rn.finish)
	e.fs = &liveFaultStore{PG: e.st, done: make(chan time.Time, 4096)}
	e.fr = &faultRevocations{pgTestRevocations: e.rev}
	e.srv.cfg.Runner = e.rn
	e.srv.cfg.RunnerAuditPrepare = cwPrepare
	e.srv.cfg.Store = overPG(e.fs)
	e.srv.cfg.SessionRevocations = e.fr
	e.srv.router = e.srv.routes()

	e.mustCreate(t, svcName, svcSponsor)
	e.tok = e.mustMint(t, e.sponsor, svcName).Token // ages the sponsorship, so the grant below binds to the aged one
	if w := e.patch(t, e.sec, svcName, `{"prewrapped_prefix":"`+cwPrefix+`"}`); w.Code != http.StatusOK {
		t.Fatalf("grant the prefix: %d %s, want 200", w.Code, w.Body.String())
	}
	return e
}

// cwReplica is a second server on the same database with a runner of its own.
type cwReplica struct {
	srv    *Server
	rn     *ctxPrewrapRunner
	cancel context.CancelFunc
	stop   func() // cancel the base context and join the background work
}

// replica builds a server over the same pool and stores whose runner serves the namespaces named.
func (e *cwEnv) replica(t *testing.T, served ...string) *cwReplica {
	t.Helper()
	cfg := e.srv.cfg
	rn := newCtxPrewrapRunner(served...)
	ctx, cancel := context.WithCancel(context.Background())
	cfg.Runner, cfg.BaseCtx = rn, ctx
	srv := New(cfg)
	r := &cwReplica{srv: srv, rn: rn, cancel: cancel, stop: sync.OnceFunc(func() { cancel(); srv.WaitBackground() })}
	t.Cleanup(r.stop)
	t.Cleanup(rn.finish)
	return r
}

// grantPrefix writes the identity's prefix at the store: a change, so it ends the checks a prefix change ends.
func (e *cwEnv) grantPrefix(t *testing.T, prefix string) store.ServiceIdentityChanged {
	t.Helper()
	ch, err := e.st.UpdateServiceIdentity(context.Background(), svcName, store.ServiceIdentityChange{PrewrappedPrefix: &prefix, By: "test"})
	if err != nil {
		t.Fatalf("set the prefix to %q: %v", prefix, err)
	}
	return ch
}

func (e *cwEnv) clearPrefix(t *testing.T) store.ServiceIdentityChanged {
	t.Helper()
	return e.grantPrefix(t, "")
}

// register has the identity's token register the n-th image through the door: the check starts at once.
func (e *cwEnv) register(t *testing.T, n int) (id, attempt uuid.UUID) {
	t.Helper()
	return e.registerOn(t, e.srv, n)
}

func (e *cwEnv) registerOn(t *testing.T, srv *Server, n int) (id, attempt uuid.UUID) {
	t.Helper()
	w := do(t, srv, http.MethodPost, "/api/v1/base-images", e.tok, cwBody(n))
	if w.Code != http.StatusCreated {
		t.Fatalf("register image %d: %d %s, want 201", n, w.Code, w.Body.String())
	}
	var rc servicePrewrappedReceipt
	if err := json.Unmarshal(w.Body.Bytes(), &rc); err != nil || !rc.Created {
		t.Fatalf("receipt %s (%v), want a created row", w.Body.String(), err)
	}
	return rc.ID, e.base(t, rc.ID).Check.Attempt
}

// registerStore commits the n-th image's registration at the store with namespace ns and no worker, as a server
// that died after the commit leaves it, and returns the work a worker would be given.
func (e *cwEnv) registerStore(t *testing.T, n int, ns string) servicePrewrappedWork {
	t.Helper()
	ctx := context.Background()
	si := e.stored(t, svcName)
	auth := store.ServicePrewrappedAuthority{Name: svcName, Since: si.SponsorSince, Prefix: si.PrewrappedPrefix}
	now := time.Now().UTC()
	id, attempt, img := uuid.New(), uuid.New(), cwImage(n)
	entry := types.BaseImageEntry{ID: id, Kind: types.BaseImageKindPrewrapped, Name: fmt.Sprintf("app%d", n), Image: img,
		CreatedAt: now, UpdatedAt: now, Check: &types.BaseImageCheck{Attempt: attempt}}
	ev := e.srv.auditEvent(nil, types.ActorService, svcPrin, "base_image.write", id.String(), "success",
		mustJSON(map[string]any{"image": img, "created": true, "attempt": attempt.String()}))
	got, err := e.st.RegisterServicePrewrappedImage(ctx, store.ServicePrewrappedRegistration{
		ServicePrewrappedAuthority: auth, MaxChecking: servicePrewrappedChecksMax, Entry: entry, Namespace: ns, Audit: &ev})
	if err != nil || got.ID != id {
		t.Fatalf("register image %d at the store: %v (row %s, want %s)", n, err, got.ID, id)
	}
	seq, err := e.rev.RevocationSeq(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return servicePrewrappedWork{
		check: store.ServiceImageCheck{ID: id, Attempt: attempt, Namespace: ns, ServicePrewrappedAuthority: auth},
		image: img, sponsor: svcSponsor, issue: oidc.Issue{At: time.Now(), Seq: seq}, actorType: types.ActorService, principal: svcPrin,
	}
}

// runWork runs the worker for w on this goroutine, to its return.
func (e *cwEnv) runWork(w servicePrewrappedWork) {
	e.srv.runServicePrewrappedCheck(context.Background(), e.rn, w)
}

func (e *cwEnv) base(t *testing.T, id uuid.UUID) types.BaseImageEntry {
	t.Helper()
	b, err := e.st.GetBaseImage(context.Background(), id)
	if err != nil {
		t.Fatalf("read base image %s: %v", id, err)
	}
	return b
}

func (e *cwEnv) dbNow(t *testing.T) time.Time {
	t.Helper()
	var now time.Time
	if err := e.pool.QueryRow(context.Background(), `SELECT clock_timestamp()`).Scan(&now); err != nil {
		t.Fatal(err)
	}
	return now
}

// interrupted reports whether the row reads refused with check_interrupted, as the API serves it.
func (e *cwEnv) interrupted(t *testing.T, id uuid.UUID) bool {
	t.Helper()
	v := prewrappedView(e.base(t, id), e.dbNow(t))
	return v.Check != nil && v.Check.Status == types.BaseImageCheckRefused && v.Check.Reason == imageCheckInterrupted
}

func (e *cwEnv) workRows(t *testing.T) int {
	t.Helper()
	var n int
	if err := e.pool.QueryRow(context.Background(), `SELECT count(*) FROM service_image_check_work WHERE registered_by = $1`, svcPrin).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (e *cwEnv) workExists(t *testing.T, attempt uuid.UUID) bool {
	t.Helper()
	var n int
	if err := e.pool.QueryRow(context.Background(), `SELECT count(*) FROM service_image_check_work WHERE attempt = $1`, attempt).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n > 0
}

func (e *cwEnv) workTime(t *testing.T, col string, attempt uuid.UUID) time.Time {
	t.Helper()
	var at time.Time
	if err := e.pool.QueryRow(context.Background(), `SELECT `+col+` FROM service_image_check_work WHERE attempt = $1`, attempt).Scan(&at); err != nil {
		t.Fatalf("read %s of %s: %v", col, attempt, err)
	}
	return at
}

func (e *cwEnv) heartbeat(t *testing.T, attempt uuid.UUID) time.Time {
	t.Helper()
	return e.workTime(t, "heartbeat_at", attempt)
}

func (e *cwEnv) created(t *testing.T, attempt uuid.UUID) time.Time {
	t.Helper()
	return e.workTime(t, "created_at", attempt)
}

// age is how old the work row is on the database clock.
func (e *cwEnv) age(t *testing.T, attempt uuid.UUID) time.Duration {
	t.Helper()
	return e.dbNow(t).Sub(e.created(t, attempt))
}

// ageWork moves the work row's created_at an hour back: it is then past the creation fence by any bound.
func (e *cwEnv) ageWork(t *testing.T, attempt uuid.UUID) {
	t.Helper()
	if _, err := e.pool.Exec(context.Background(), `UPDATE service_image_check_work SET created_at = created_at - interval '1 hour' WHERE attempt = $1`, attempt); err != nil {
		t.Fatal(err)
	}
}

// admitRows are the base_image.admit rows the audit chain holds for the row id.
func (e *cwEnv) admitRows(t *testing.T, id uuid.UUID) []map[string]any {
	t.Helper()
	rows, err := e.pool.Query(context.Background(), `SELECT data FROM audit_events WHERE action = 'base_image.admit' AND target = $1`, id.String())
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []map[string]any
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var d map[string]any
		if err := json.Unmarshal(raw, &d); err != nil {
			t.Fatalf("admit row data %s: %v", raw, err)
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// noAdmit fails the test when a verdict row exists for id, and when the row's check was written at all.
func (e *cwEnv) noAdmit(t *testing.T, id uuid.UUID) {
	t.Helper()
	if n := len(e.admitRows(t, id)); n != 0 {
		t.Errorf("%d base_image.admit rows for %s, want none", n, id)
	}
	if b := e.base(t, id); b.Check == nil || b.Check.Status != types.BaseImageCheckChecking || b.Check.CheckedAt != nil {
		t.Errorf("row %s reads %+v, want a check still checking and never finished", id, b.Check)
	}
}

// invoked waits for the keep-policy check of attempt on rn to have been called.
func (e *cwEnv) invoked(t *testing.T, rn *ctxPrewrapRunner, attempt uuid.UUID) cwCheckRec {
	t.Helper()
	var rec cwCheckRec
	cwWait(t, "the checker to hold attempt "+attempt.String(), func() bool {
		var ok bool
		rec, ok = rn.checkRec(attempt)
		return ok
	})
	return rec
}

// waitCall waits for the first call of kind for attempt on rn.
func (e *cwEnv) waitCall(t *testing.T, rn *ctxPrewrapRunner, kind string, attempt uuid.UUID) cwCall {
	t.Helper()
	var got cwCall
	cwWait(t, "a "+kind+" of "+attempt.String(), func() bool {
		cs := rn.callsFor(kind, attempt)
		if len(cs) == 0 {
			return false
		}
		got = cs[0]
		return true
	})
	return got
}

// stoppedWithin waits d for the worker to have stopped the check: a containment of attempt in its recorded
// namespace made since.
func (e *cwEnv) stoppedWithin(t *testing.T, rn *ctxPrewrapRunner, attempt uuid.UUID, d time.Duration, since time.Time) {
	t.Helper()
	var got cwCall
	cwWaitFor(t, d, "the check to be stopped: a containment of its attempt", func() bool {
		for _, c := range rn.callsFor("contain", attempt) {
			if !c.at.Before(since) {
				got = c
				return true
			}
		}
		return false
	})
	if got.ns != cwNS || !got.acted {
		t.Errorf("containment = %+v, want one that acted in %s", got, cwNS)
	}
}

// workGone waits for the attempt's work row to be released.
func (e *cwEnv) workGone(t *testing.T, attempt uuid.UUID) {
	t.Helper()
	cwWait(t, "the work row of "+attempt.String()+" to be released", func() bool { return !e.workExists(t, attempt) })
}

// releaseByReaper makes the row of attempt fenced and runs a reaper on another server until it releases it.
func (e *cwEnv) releaseByReaper(t *testing.T, attempt uuid.UUID) {
	t.Helper()
	e.ageWork(t, attempt)
	r := e.replica(t, cwNS)
	r.srv.startServicePrewrappedReaper()
	e.workGone(t, attempt)
	r.stop()
	if cs := r.rn.callsFor("reap", attempt); len(cs) == 0 || cs[len(cs)-1].err != nil {
		t.Errorf("reaper calls %+v, want a reap that answered nil", cs)
	}
}

// reapOnSelf makes the row of attempt fenced and runs this server's own reaper, over the runner whose pods the test
// marked, until it releases the row.
func (e *cwEnv) reapOnSelf(t *testing.T, attempt uuid.UUID) {
	t.Helper()
	e.ageWork(t, attempt)
	e.srv.startServicePrewrappedReaper()
	e.workGone(t, attempt)
	if cs := e.rn.callsFor("reap", attempt); len(cs) == 0 || cs[len(cs)-1].err != nil {
		t.Errorf("reaper calls %+v, want a reap that answered nil", cs)
	}
}

// expectBusy posts the n-th image and wants the 409 an identity at its cap gets.
func (e *cwEnv) expectBusy(t *testing.T, n int) {
	t.Helper()
	if w := e.as(t, e.tok, http.MethodPost, "/api/v1/base-images", cwBody(n)); w.Code != http.StatusConflict || respReason(w) != "service_image_checks_busy" {
		t.Fatalf("image %d at the cap = %d %s, want 409 service_image_checks_busy", n, w.Code, w.Body.String())
	}
}

// reapsAfterFence checks that the reap of attempt on rn came no sooner than the fence after the checker's return.
func (e *cwEnv) reapsAfterFence(t *testing.T, rn *ctxPrewrapRunner, attempt uuid.UUID) {
	t.Helper()
	rec, ok := rn.checkRec(attempt)
	cs := rn.callsFor("reap", attempt)
	if !ok || !rec.returned || len(cs) == 0 {
		t.Fatalf("check %+v (ok %v) and reaps %+v, want a returned check and a reap", rec, ok, cs)
	}
	if got := cs[0].at.Sub(rec.returnedAt); got < servicePrewrappedCreateFence {
		t.Errorf("the reap ran %s after the checker returned, want at least the fence %s", got, servicePrewrappedCreateFence)
	}
	if cs[0].ns != cwNS || !cs[0].acted {
		t.Errorf("reap %+v, want one that acted in %s", cs[0], cwNS)
	}
}

// ---- stopping a check (fail closed) ----

func TestPG_ServicePrewrapped_RevokeBeforeWorkerStart(t *testing.T) {
	e := newCWEnv(t, cwTimes{fence: 3 * time.Second})
	for _, c := range []struct {
		name   string
		n      int
		revoke func(t *testing.T)
	}{
		{"prefix cleared", 1, func(t *testing.T) { e.clearPrefix(t) }},
		{"sponsor revoked", 2, func(t *testing.T) {
			if err := e.rev.RevokeSub(context.Background(), svcSponsor); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		if c.n == 2 {
			e.grantPrefix(t, cwPrefix)
		}
		w := e.registerStore(t, c.n, cwNS)
		a := w.check.Attempt
		c.revoke(t)

		start := time.Now()
		e.runWork(w)
		elapsed := time.Since(start)

		if rec, ok := e.rn.checkRec(a); ok {
			t.Errorf("%s: the checker was called: %+v", c.name, rec)
		}
		e.noAdmit(t, w.check.ID)
		if c.n == 1 && !e.interrupted(t, w.check.ID) {
			t.Errorf("%s: the row does not read interrupted", c.name)
		}
		if reaps := e.rn.callsFor("reap", a); len(reaps) != 1 || reaps[0].ns != cwNS || reaps[0].err != nil {
			t.Errorf("%s: reaps %+v, want one in %s answering nil", c.name, reaps, cwNS)
		}
		if elapsed >= servicePrewrappedCreateFence {
			t.Errorf("%s: the worker took %s, so it waited out a fence (%s) it had no call to wait for", c.name, elapsed, servicePrewrappedCreateFence)
		}
		if e.workExists(t, a) {
			t.Errorf("%s: the work row was not released", c.name)
		}
		if e.log.count(cwMsgStopped, "base_image", w.check.ID.String(), "cause", "revoked") == 0 {
			t.Errorf("%s: no %q line with cause revoked", c.name, cwMsgStopped)
		}
	}
}

func TestPG_ServicePrewrapped_StartFenceRefusesLateStart(t *testing.T) {
	e := newCWEnv(t, cwTimes{startBy: 500 * time.Millisecond})

	// A work row older than the start-by: the checker is never called, and the slot is freed at once.
	w := e.registerStore(t, 1, cwNS)
	a := w.check.Attempt
	cwWait(t, "the work row to be older than the start-by", func() bool { return e.age(t, a) > servicePrewrappedStartBy+100*time.Millisecond })
	e.runWork(w)
	if rec, ok := e.rn.checkRec(a); ok {
		t.Errorf("a late start called the checker: %+v", rec)
	}
	if reaps := e.rn.callsFor("reap", a); len(reaps) != 1 || reaps[0].ns != cwNS || reaps[0].err != nil {
		t.Errorf("reaps %+v, want one in %s answering nil", reaps, cwNS)
	}
	if e.workExists(t, a) {
		t.Error("the late row's work row was not released")
	}
	e.noAdmit(t, w.check.ID)

	// A fresh row, but a runner whose checks now run in another namespace: the checker is never called, and the
	// reap runs only in the recorded one.
	e.rn.setServed("other", cwNS)
	w2 := e.registerStore(t, 2, cwNS)
	e.runWork(w2)
	a2 := w2.check.Attempt
	if rec, ok := e.rn.checkRec(a2); ok {
		t.Errorf("a changed namespace called the checker: %+v", rec)
	}
	for _, c := range e.rn.allCalls() {
		if c.acted && c.ns != cwNS {
			t.Errorf("a call acted in %q: %+v", c.ns, c)
		}
	}
	if reaps := e.rn.callsFor("reap", a2); len(reaps) != 1 || reaps[0].ns != cwNS || reaps[0].err != nil {
		t.Errorf("reaps %+v, want one in %s answering nil", reaps, cwNS)
	}
	if e.workExists(t, a2) {
		t.Error("the work row was not released")
	}
	e.noAdmit(t, w2.check.ID)
}

func TestPG_ServicePrewrapped_RevokeOnAnotherReplica(t *testing.T) {
	e := newCWEnv(t, cwTimes{})
	b := e.replica(t, cwNS)
	patch := func(body string) {
		t.Helper()
		if w := doSSO(t, b.srv, http.MethodPatch, "/api/v1/service-identities/"+svcName, e.sec, body); w.Code != http.StatusOK {
			t.Fatalf("PATCH through the other server: %d %s, want 200", w.Code, w.Body.String())
		}
	}

	// The revoke is a PATCH on another server: it reaches the worker only through the database.
	id, a := e.register(t, 1)
	rec := e.invoked(t, e.rn, a)
	since := time.Now()
	patch(`{"prewrapped_prefix":""}`)
	e.stoppedWithin(t, e.rn, a, 2*time.Second, since)
	if err := rec.ctx.Err(); err != nil {
		t.Errorf("the checker's context ended (%v); a stop never cuts it short", err)
	}
	if !e.interrupted(t, id) {
		t.Error("the row does not read interrupted")
	}
	e.workGone(t, a)
	e.noAdmit(t, id)
	if cs := b.rn.allCalls(); len(cs) != 0 {
		t.Errorf("the other server's runner was called: %+v", cs)
	}

	// The base writer's sponsor move names no prefix column and ends no attempt in the database; the watch still stops it.
	patch(`{"prewrapped_prefix":"` + cwPrefix + `"}`)
	id2, a2 := e.register(t, 2)
	e.invoked(t, e.rn, a2)
	since = time.Now()
	if _, err := e.pool.Exec(context.Background(), `UPDATE service_identities SET sponsor = $2, sponsor_since = clock_timestamp() WHERE name = $1`, svcName, svcSponsor2); err != nil {
		t.Fatal(err)
	}
	e.stoppedWithin(t, e.rn, a2, 2*time.Second, since)
	if e.interrupted(t, id2) || !e.base(t, id2).Check.Deadline.After(e.dbNow(t)) {
		t.Error("the old writer's sponsor move ended the attempt in the database; it must not")
	}
	e.workGone(t, a2)
	e.noAdmit(t, id2)
}

func TestPG_ServicePrewrapped_SponsorCutStopsCheck(t *testing.T) {
	e := newCWEnv(t, cwTimes{})
	ctx := context.Background()

	// A browser-only cut leaves the check running to its verdict, which publishes.
	id, a := e.register(t, 1)
	e.invoked(t, e.rn, a)
	if err := e.rev.CutSessions(ctx, svcSponsor); err != nil {
		t.Fatal(err)
	}
	e.rn.release(1)
	cwWait(t, "the verdict of a check a browser cut did not touch", func() bool { return e.base(t, id).Check.Status == types.BaseImageCheckReady })
	if n := len(e.admitRows(t, id)); n != 1 {
		t.Errorf("%d admit rows after a browser-only cut, want 1", n)
	}
	e.workGone(t, a)

	// A full revoke of the sponsor stops it, and the identity's next POST is 401.
	id2, a2 := e.register(t, 2)
	e.invoked(t, e.rn, a2)
	since := time.Now()
	if err := e.rev.RevokeSub(ctx, svcSponsor); err != nil {
		t.Fatal(err)
	}
	e.stoppedWithin(t, e.rn, a2, 2*time.Second, since)
	e.workGone(t, a2)
	e.noAdmit(t, id2)
	if w := e.as(t, e.tok, http.MethodPost, "/api/v1/base-images", cwBody(3)); w.Code != http.StatusUnauthorized {
		t.Errorf("the identity's next POST after the sponsor's revoke = %d, want 401", w.Code)
	}
	if e.log.count(cwMsgStopped, "base_image", id2.String(), "cause", "revoked") == 0 {
		t.Errorf("no %q line with cause revoked", cwMsgStopped)
	}
}

func TestPG_ServicePrewrapped_UnreadableStoreCancelsCheck(t *testing.T) {
	e := newCWEnv(t, cwTimes{read: 400 * time.Millisecond})

	// A store that fails: the check is stopped, the worker's reap runs, and the store refuses the release.
	id, a := e.register(t, 1)
	e.invoked(t, e.rn, a)
	since := time.Now()
	e.fs.mode.Store(cwFail)
	e.stoppedWithin(t, e.rn, a, 2*time.Second, since)
	cwWait(t, "the stop's cause in the log", func() bool {
		return e.log.count(cwMsgStopped, "base_image", id.String(), "cause", "store_unreadable") > 0
	})
	cwWait(t, "the worker's reap and its refused release", func() bool {
		return len(e.rn.callsFor("reap", a)) > 0 && e.log.count(cwMsgNotReaped, "attempt", a.String()) > 0
	})
	e.noAdmit(t, id)
	if !e.workExists(t, a) || e.workRows(t) != 1 {
		t.Errorf("work rows = %d (exists %v), want the one row, still counted", e.workRows(t), e.workExists(t, a))
	}
	e.fs.mode.Store(cwPass)
	e.releaseByReaper(t, a)

	// A store that hangs: the stop comes from the read bound.
	id2, a2 := e.register(t, 2)
	e.invoked(t, e.rn, a2)
	since = time.Now()
	e.fs.mode.Store(cwHang)
	e.stoppedWithin(t, e.rn, a2, 2*time.Second, since)
	cwWait(t, "the timeout cause in the log", func() bool {
		return e.log.count(cwMsgStopped, "base_image", id2.String(), "cause", "timeout") > 0
	})
	e.workGone(t, a2)
	e.fs.mode.Store(cwPass)
	e.noAdmit(t, id2)

	// A store failing from the start: the start fence refuses, the checker is never called, the release waits for the store.
	e.fs.mode.Store(cwFail)
	id3, a3 := e.register(t, 3)
	cwWait(t, "the reap and the refused release of an attempt that never started", func() bool {
		return len(e.rn.callsFor("reap", a3)) > 0 && e.log.count(cwMsgNotReaped, "attempt", a3.String()) > 0
	})
	if rec, ok := e.rn.checkRec(a3); ok {
		t.Errorf("the checker was called with the store failing: %+v", rec)
	}
	if !e.workExists(t, a3) {
		t.Error("the row was released through a failing store")
	}
	e.fs.mode.Store(cwPass)
	e.releaseByReaper(t, a3)
	e.noAdmit(t, id3)
	if e.log.count(cwMsgStopped, "base_image", id3.String(), "cause", "store_unreadable") == 0 {
		t.Errorf("no %q line with cause store_unreadable for the late start", cwMsgStopped)
	}
}

func TestPG_ServicePrewrapped_UnreadableRevocationStoreCancelsCheck(t *testing.T) {
	e := newCWEnv(t, cwTimes{read: 400 * time.Millisecond})

	for _, c := range []struct {
		name  string
		mode  int32
		cause string
	}{{"fail", cwFail, "session_unreadable"}, {"hang", cwHang, "timeout"}} {
		n := 1
		if c.mode == cwHang {
			n = 2
		}
		id, a := e.register(t, n)
		e.invoked(t, e.rn, a)
		since := time.Now()
		e.fr.mode.Store(c.mode)
		e.stoppedWithin(t, e.rn, a, 2*time.Second, since)
		cwWait(t, c.name+": the stop's cause in the log", func() bool {
			return e.log.count(cwMsgStopped, "base_image", id.String(), "cause", c.cause) > 0
		})
		e.fr.mode.Store(cwPass)
		e.workGone(t, a) // the store is healthy: the fenced reap releases
		e.noAdmit(t, id)
	}

	// No revocation store at all, after the registration: the start fence refuses.
	w := e.registerStore(t, 3, cwNS)
	e.srv.cfg.SessionRevocations = nil
	start := time.Now()
	e.runWork(w)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("the worker took %s to stop with no revocation store, want under 2s", elapsed)
	}
	if rec, ok := e.rn.checkRec(w.check.Attempt); ok {
		t.Errorf("the checker was called with no revocation store: %+v", rec)
	}
	e.noAdmit(t, w.check.ID)
	if e.log.count(cwMsgStopped, "base_image", w.check.ID.String(), "cause", "session_unreadable") == 0 {
		t.Errorf("no %q line with cause session_unreadable", cwMsgStopped)
	}
	if e.workExists(t, w.check.Attempt) {
		t.Error("the work row was not released")
	}
}

func TestPG_ServicePrewrapped_ShutdownPublishesNothing(t *testing.T) {
	// The poll is long, so the one containment the shutdown makes is not followed by a second tick before the call returns.
	e := newCWEnv(t, cwTimes{poll: 300 * time.Millisecond})
	b := e.replica(t, cwNS)
	id, a := e.registerOn(t, b.srv, 1)
	e.invoked(t, b.rn, a)

	b.cancel()
	e.waitCall(t, b.rn, "contain", a)
	b.stop() // joins the worker: it has returned

	if cs := b.rn.callsFor("contain", a); len(cs) != 1 || cs[0].ns != cwNS {
		t.Errorf("containments %+v, want exactly one in %s", cs, cwNS)
	}
	if cs := b.rn.callsFor("reap", a); len(cs) != 0 {
		t.Errorf("reaps %+v after a shutdown, want none", cs)
	}
	e.noAdmit(t, id)
	if !e.workExists(t, a) {
		t.Error("the work row was released by a worker that was shut down; it is the reaper's")
	}
	if e.log.count(cwMsgNotPublished, "attempt", a.String()) == 0 {
		t.Errorf("no %q line", cwMsgNotPublished)
	}
}

// ---- the checker's outcome and its deadline ----

func TestPG_ServicePrewrapped_SuccessfulCheckPublishes(t *testing.T) {
	const bound = 20 * time.Second
	e := newCWEnv(t, cwTimes{bound: bound})
	e.rn.setMode(cwImmediate)
	e.rn.setVerdicts(runner.ImageArchVerdict{Arch: "amd64", Code: runner.ImageCheckPassed}, runner.ImageArchVerdict{Arch: "arm64", Code: runner.ImageCheckPassed})

	tLow := time.Now()
	id, a := e.register(t, 1)
	cwWait(t, "the row to leave checking", func() bool { return e.base(t, id).Check.Status != types.BaseImageCheckChecking })
	row := e.base(t, id)
	admits := e.admitRows(t, id) // read at once: the verdict and its row commit together
	if row.Check.Status != types.BaseImageCheckReady || !slices.Equal(row.Check.AcceptedArches, []string{"amd64", "arm64"}) {
		t.Fatalf("verdict %+v, want ready on both architectures", row.Check)
	}
	if len(admits) != 1 || admits[0]["attempt"] != a.String() || admits[0]["status"] != types.BaseImageCheckReady || admits[0]["sponsor"] != svcSponsor {
		t.Fatalf("admit rows %v, want one for attempt %s with status ready and sponsor %s", admits, a, svcSponsor)
	}

	rec, _ := e.rn.checkRec(a)
	if rec.ctxErrAtReturn != nil {
		t.Errorf("the checker's context had ended (%v) when it returned", rec.ctxErrAtReturn)
	}
	if !rec.hasDeadline || rec.deadline.Before(tLow.Add(bound)) || rec.deadline.After(rec.at.Add(bound)) {
		t.Errorf("the checker's deadline %s is outside [%s, %s]: it was not fixed before the start fence", rec.deadline, tLow.Add(bound), rec.at.Add(bound))
	}

	e.workGone(t, a)
	e.reapsAfterFence(t, e.rn, a)
	if st := e.rn.state(a, cwNS); st.policy || st.pods != 0 {
		t.Errorf("the model after the reap holds %+v, want nothing", st)
	}
	if entry, refusal := e.srv.prewrappedRunImage(context.Background(), cwImage(1)); refusal != nil || entry == nil || entry.ID != id {
		t.Errorf("a run naming the image: entry %v, refusal %v, want the ready row admitted", entry, refusal)
	}
}

func TestPG_ServicePrewrapped_DeadlineExpiryPublishesNothing(t *testing.T) {
	e := newCWEnv(t, cwTimes{bound: 500 * time.Millisecond})
	e.rn.setMode(cwUntilDeadline)
	e.rn.setVerdicts(runner.ImageArchVerdict{Arch: "amd64", Code: runner.ImageCheckPassed}, runner.ImageArchVerdict{Arch: "arm64", Code: runner.ImageCheckPassed})

	id, a := e.register(t, 1)
	e.workGone(t, a)
	e.noAdmit(t, id)
	rec, _ := e.rn.checkRec(a)
	if !errors.Is(rec.ctxErrAtReturn, context.DeadlineExceeded) {
		t.Errorf("the checker's context said %v when it returned, want the deadline", rec.ctxErrAtReturn)
	}
	if e.log.count(cwMsgBound, "attempt", a.String()) != 1 {
		t.Errorf("want one %q line", cwMsgBound)
	}
	// The row stays checking, and reads interrupted once its database deadline passes.
	if _, err := e.pool.Exec(context.Background(), `UPDATE base_images SET check_deadline = clock_timestamp() - interval '1 second' WHERE id = $1`, id); err != nil {
		t.Fatal(err)
	}
	if !e.interrupted(t, id) {
		t.Error("the row does not read interrupted past its deadline")
	}
	e.reapsAfterFence(t, e.rn, a)
}

func TestPG_ServicePrewrapped_DelayBetweenAdmissionAndInvocation(t *testing.T) {
	const bound = time.Second
	h := &cwDelay{}
	e := newCWEnv(t, cwTimes{bound: bound, fence: 3 * time.Second, hook: h.run})
	e.rn.setMode(cwImmediate)

	// A pause between the start fence and the call: the deadline was fixed before it, not at the call.
	h.set(100 * time.Millisecond)
	w := e.registerStore(t, 1, cwNS)
	tLow := time.Now()
	e.runWork(w)
	tHigh := h.enteredAt()
	rec, ok := e.rn.checkRec(w.check.Attempt)
	if !ok || !rec.hasDeadline {
		t.Fatalf("the checker was not invoked with a deadline: %+v (%v)", rec, ok)
	}
	if rec.deadline.Before(tLow.Add(bound)) || rec.deadline.After(tHigh.Add(bound)) {
		t.Errorf("deadline %s, want within [%s, %s]: fixed before the pause", rec.deadline, tLow.Add(bound), tHigh.Add(bound))
	}

	// A pause past the deadline: the checker is never invoked, nothing is created, and there is no fence to wait out.
	h.set(1300 * time.Millisecond)
	w2 := e.registerStore(t, 2, cwNS)
	start := time.Now()
	e.runWork(w2)
	elapsed := time.Since(start)
	a2 := w2.check.Attempt
	if rec, ok := e.rn.checkRec(a2); ok {
		t.Errorf("the checker was invoked past its deadline: %+v", rec)
	}
	// Nothing was created, and the only thing the cluster saw is the final reap of the empty attempt.
	if st := e.rn.state(a2, cwNS); st.policy || st.pods != 0 || !slices.Equal(st.events, []string{"reap-pods:pods=0,late=0", "reap-policy"}) {
		t.Errorf("the model holds %+v for an attempt whose check never ran", st)
	}
	if e.log.count(cwMsgLate, "attempt", a2.String()) != 1 {
		t.Errorf("want one %q line", cwMsgLate)
	}
	e.noAdmit(t, w2.check.ID)
	if reaps := e.rn.callsFor("reap", a2); len(reaps) != 1 || reaps[0].ns != cwNS || reaps[0].err != nil {
		t.Errorf("reaps %+v, want one in %s answering nil", reaps, cwNS)
	}
	if elapsed >= servicePrewrappedCreateFence {
		t.Errorf("the worker took %s, so it waited out a fence (%s) for a call it never made", elapsed, servicePrewrappedCreateFence)
	}
	if e.workExists(t, a2) {
		t.Error("the work row was not released")
	}
}

func TestPG_ServicePrewrapped_StoppedUnresolvedKeepsHeartbeat(t *testing.T) {
	const stale = 400 * time.Millisecond
	e := newCWEnv(t, cwTimes{stale: stale})
	e.rn.setWedged(true)
	id, a := e.register(t, 1)
	e.invoked(t, e.rn, a)

	// Stop the check: the call stays unresolved, and the watch contains on every tick.
	since := time.Now()
	e.clearPrefix(t)
	e.stoppedWithin(t, e.rn, a, 2*time.Second, since)
	b := e.replica(t, cwNS)
	b.srv.startServicePrewrappedReaper()
drain:
	for {
		select {
		case <-e.fs.done:
		default:
			break drain
		}
	}

	// Three stale periods, synchronised to completed renewals: after each one the heartbeat has moved. A read can land
	// between a renewal's write and the signal that it completed, so one repeat of the previous value is tolerated.
	t0 := time.Now()
	prev, misses := e.heartbeat(t, a), 0
	var done []time.Time
	for time.Since(t0) < 3*stale {
		select {
		case at := <-e.fs.done:
			done = append(done, at)
		case <-time.After(5 * time.Second):
			t.Fatal("no renewal completed in 5s: the heartbeat is not kept")
		}
		hb := e.heartbeat(t, a)
		if hb.After(prev) {
			misses = 0
		} else if misses++; misses >= 2 {
			t.Fatalf("the heartbeat did not move across two completed renewals: %s", hb)
		}
		prev = hb
	}
	for i := range 3 {
		lo := done[0].Add(time.Duration(i) * stale)
		if !slices.ContainsFunc(done, func(at time.Time) bool { return !at.Before(lo) && at.Before(lo.Add(stale)) }) {
			t.Errorf("no renewal completed in stale window %d [%s, +%s)", i, lo, stale)
		}
	}
	contains := e.rn.callsFor("contain", a)
	for _, at := range done[:len(done)-1] {
		if !slices.ContainsFunc(contains, func(c cwCall) bool { return !c.at.Before(at) }) {
			t.Errorf("no containment after the renewal completed at %s", at)
		}
	}
	if cs := b.rn.allCalls(); len(cs) != 0 {
		t.Errorf("a reaper on another server acted on a row its creator renews: %+v", cs)
	}

	// One failed bare renewal logs a warning and changes nothing else; the next tick renews again.
	e.fs.mode.Store(cwFail)
	cwWait(t, "the warning of a renewal that failed", func() bool { return e.log.count(cwMsgBeat, "attempt", a.String()) > 0 })
	switched := time.Now()
	e.fs.mode.Store(cwPass)
	cwWait(t, "a renewal after the failed one", func() bool {
		for {
			select {
			case at := <-e.fs.done:
				if at.After(switched) {
					return true
				}
			default:
				return false
			}
		}
	})
	if cur, _ := e.rn.checkRec(a); cur.returned {
		t.Error("the wedged call returned on its own")
	}
	if cs := e.rn.callsFor("reap", a); len(cs) != 0 {
		t.Errorf("reaps %+v while the call is unresolved, want none", cs)
	}

	// Release the call: renewals go on through the fence, then the reap and the release run. Nothing is published.
	e.rn.release(1)
	e.workGone(t, a)
	fin, _ := e.rn.checkRec(a)
	reaps := e.rn.callsFor("reap", a)
	if !fin.returned || len(reaps) == 0 {
		t.Fatalf("check %+v, reaps %+v, want a returned call and a reap", fin, reaps)
	}
	renewed := false
	for {
		select {
		case at := <-e.fs.done:
			renewed = renewed || (!at.Before(fin.returnedAt) && at.Before(reaps[0].at))
			continue
		default:
		}
		break
	}
	if !renewed {
		t.Error("no renewal completed between the call's return and the reap")
	}
	e.reapsAfterFence(t, e.rn, a)
	e.noAdmit(t, id)
}

// ---- the creation fence and the ledger ----

func TestPG_ServicePrewrapped_UnresolvedCreateKeepsSlot(t *testing.T) {
	const stale = 600 * time.Millisecond
	e := newCWEnv(t, cwTimes{bound: 500 * time.Millisecond, stale: stale})
	e.rn.setWedged(true)
	b := e.replica(t, cwNS)
	b.srv.startServicePrewrappedReaper()
	id, a := e.register(t, 1)
	rec := e.invoked(t, e.rn, a)

	// The checker's context ends at the bound, and every tick after that contains.
	cwWait(t, "the checker's context to reach its bound", func() bool { return rec.ctx.Err() != nil })
	if err := rec.ctx.Err(); !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("the checker's context ended with %v, want the deadline", err)
	}
	cwWait(t, "containments after the bound", func() bool {
		n := 0
		for _, c := range e.rn.callsFor("contain", a) {
			if !c.at.Before(rec.deadline) {
				n++
			}
		}
		return n >= 3
	})

	// Ten stale periods: the heartbeat keeps moving, nothing is reaped, the row counts, and another server's reaper claims nothing.
	t0 := time.Now()
	for time.Since(t0) < 10*stale {
		prev := e.heartbeat(t, a)
		cwWait(t, "the heartbeat to move", func() bool { return e.heartbeat(t, a).After(prev) })
		if cs := e.rn.callsFor("reap", a); len(cs) != 0 {
			t.Fatalf("a reap while its call is unresolved: %+v", cs)
		}
		if !e.workExists(t, a) || e.workRows(t) != 1 {
			t.Fatal("the work row stopped counting while its call is unresolved")
		}
		if cs := b.rn.allCalls(); len(cs) != 0 {
			t.Fatalf("a reaper on another server acted on a renewed row: %+v", cs)
		}
	}

	// Release the call: the reap comes a fence after its return, then the release. Nothing is published.
	e.rn.release(1)
	e.workGone(t, a)
	e.reapsAfterFence(t, e.rn, a)
	e.noAdmit(t, id)
	if e.log.count(cwMsgBound, "attempt", a.String()) != 1 {
		t.Errorf("want one %q line", cwMsgBound)
	}
}

func TestPG_ServicePrewrapped_LateCreateAfterEmptyList(t *testing.T) {
	for _, c := range []struct {
		name   string
		onReap bool
	}{{"AppearsBeforeTheFinalReap", false}, {"AppearsAfterTheFinalReap", true}} {
		t.Run(c.name, func(t *testing.T) {
			// A long poll: the one containment that stops the check is the only one before the call returns.
			e := newCWEnv(t, cwTimes{poll: 500 * time.Millisecond})
			e.rn.setLate(time.Now(), c.onReap)
			id, a := e.register(t, 1)
			e.invoked(t, e.rn, a)
			e.clearPrefix(t)
			e.workGone(t, a)
			e.noAdmit(t, id)
			st := e.rn.state(a, cwNS)
			last := st.events[len(st.events)-1]
			if c.onReap {
				// The late pod lands after the final reap: the row is released, and the model shows the pod with no policy.
				if st.late != 1 || st.policy || last != "late-pod" {
					t.Errorf("model %+v, want the late pod left with no policy", st)
				}
				if e.workRows(t) != 0 {
					t.Error("the cap still counts the released attempt")
				}
				return
			}
			// The late pod lands after an empty list, before the fence passes: the policy was kept, and the final reap
			// deletes the pod and only then the policy.
			if st.late != 0 || st.pods != 0 || st.policy || last != "reap-policy" {
				t.Errorf("model %+v, want nothing left and the policy deleted last", st)
			}
			iLate, iReap := slices.Index(st.events, "late-pod"), slices.IndexFunc(st.events, func(s string) bool { return s == "reap-pods:pods=0,late=1" })
			if iLate < 0 || iReap < iLate {
				t.Errorf("events %v, want the late pod seen by the final reap", st.events)
			}
			if n := slices.Index(st.events, "reap-policy"); n != len(st.events)-1 || n < iReap {
				t.Errorf("events %v, want the policy deleted once, by the final reap, after its pods", st.events)
			}
		})
	}
}

func TestPG_ServicePrewrapped_ReaperWaitsCreationFence(t *testing.T) {
	const stale, startBy, bound, fence = 300 * time.Millisecond, 500 * time.Millisecond, 600 * time.Millisecond, 200 * time.Millisecond
	fenceAge := startBy + bound + fence
	e := newCWEnv(t, cwTimes{stale: stale, startBy: startBy, bound: bound, fence: fence})

	// A registration whose server died: pods left, and a late pod due before the fence age.
	w := e.registerStore(t, 1, cwNS)
	a := w.check.Attempt
	e.rn.seed(a, cwNS, 2, true, false)
	hb0, created := e.heartbeat(t, a), e.created(t, a)
	e.rn.setLate(created.Add(700*time.Millisecond), false)
	e.srv.startServicePrewrappedReaper()

	cwHoldsUntil(t, hb0.Add(stale-100*time.Millisecond), "no reaper action before the heartbeat is stale", func() bool { return len(e.rn.allCalls()) == 0 })
	first := e.waitCall(t, e.rn, "contain", a)
	if first.at.Before(hb0.Add(stale - 50*time.Millisecond)) {
		t.Errorf("first containment at %s, before the heartbeat (%s) was stale for %s", first.at, hb0, stale)
	}
	var reap cwCall
	cwWait(t, "the final reap once the row is fenced", func() bool {
		if cs := e.rn.callsFor("reap", a); len(cs) > 0 {
			reap = cs[0]
			return true
		}
		if !e.workExists(t, a) {
			// The reaper records the reap and then releases the row, so a release
			// seen here may follow a reap the first read missed: read again.
			if cs := e.rn.callsFor("reap", a); len(cs) > 0 {
				reap = cs[0]
				return true
			}
			t.Fatal("the work row was released before any reap")
		}
		return false
	})
	if reap.at.Before(created.Add(fenceAge - 50*time.Millisecond)) {
		t.Errorf("final reap at %s, before the fence age %s after created_at %s", reap.at, fenceAge, created)
	}
	e.workGone(t, a)
	st := e.rn.state(a, cwNS)
	iReap := slices.IndexFunc(st.events, func(s string) bool { return strings.HasPrefix(s, "reap-") })
	if len(st.events) < 3 || st.events[0] != "contain:pods=2,late=0" || iReap < 0 || slices.Index(st.events, "late-pod") < 0 || slices.Index(st.events, "late-pod") > iReap {
		t.Fatalf("events %v, want containments (the first emptying two pods), the late pod, then the reap that deletes the policy", st.events)
	}
	if iPolicy := slices.Index(st.events, "reap-policy"); iPolicy < iReap {
		t.Errorf("events %v: the policy went before the final reap", st.events)
	}
	if st.pods != 0 || st.late != 0 || st.policy {
		t.Errorf("model %+v after the reap, want nothing left", st)
	}

	// A heartbeat moved by SQL changes when the reaper acts, never when it may reap: that runs on created_at.
	w2 := e.registerStore(t, 2, cwNS)
	a2 := w2.check.Attempt
	e.rn.seed(a2, cwNS, 1, true, false)
	if _, err := e.pool.Exec(context.Background(), `UPDATE service_image_check_work SET heartbeat_at = heartbeat_at - interval '1 hour' WHERE attempt = $1`, a2); err != nil {
		t.Fatal(err)
	}
	created2 := e.created(t, a2)
	if first2 := e.waitCall(t, e.rn, "contain", a2); first2.at.After(created2.Add(fenceAge)) {
		t.Errorf("the first containment came %s after registration, past the fence age %s", first2.at.Sub(created2), fenceAge)
	}
	var reap2 cwCall
	cwWait(t, "the second row's final reap", func() bool {
		if cs := e.rn.callsFor("reap", a2); len(cs) > 0 {
			reap2 = cs[0]
			return true
		}
		return false
	})
	if reap2.at.Before(created2.Add(fenceAge - 50*time.Millisecond)) {
		t.Errorf("second row reaped at %s, before the fence age %s after created_at %s", reap2.at, fenceAge, created2)
	}
	e.workGone(t, a2)
}

func TestPG_ServicePrewrapped_WrongNamespaceKeepsSlot(t *testing.T) {
	e := newCWEnv(t, cwTimes{})
	b := e.replica(t, "checks-b")

	// Four registrations in checks-a whose server died, their rows past the fence, with objects in both namespaces.
	var attempts []uuid.UUID
	for i := 1; i <= 4; i++ {
		w := e.registerStore(t, i, "checks-a")
		a := w.check.Attempt
		attempts = append(attempts, a)
		e.ageWork(t, a)
		b.rn.seed(a, "checks-a", 1, true, false)
		b.rn.seed(a, "checks-b", 1, true, false)
	}

	// A server that serves only checks-b touches nothing, and the slots stay.
	b.srv.startServicePrewrappedReaper()
	for _, a := range attempts {
		e.waitCall(t, b.rn, "reap", a)
	}
	for _, c := range b.rn.allCalls() {
		if c.acted || !errors.Is(c.err, runner.ErrPlacementNotServed) {
			t.Errorf("call %+v, want one that touched nothing and answered ErrPlacementNotServed", c)
		}
	}
	for _, a := range attempts {
		for _, ns := range []string{"checks-a", "checks-b"} {
			if st := b.rn.state(a, ns); st.pods != 1 || !st.policy {
				t.Errorf("%s in %s holds %+v, want it untouched", a, ns, st)
			}
		}
	}
	if n := e.workRows(t); n != 4 {
		t.Errorf("%d work rows, want 4 still counted", n)
	}
	if e.log.count(cwMsgNotServed, "namespace", "checks-a") == 0 {
		t.Errorf("no %q line naming checks-a", cwMsgNotServed)
	}
	if w := do(t, b.srv, http.MethodPost, "/api/v1/base-images", e.tok, cwBody(5)); w.Code != http.StatusConflict || respReason(w) != "service_image_checks_busy" {
		t.Errorf("a fifth registration through the server = %d %s, want 409 service_image_checks_busy", w.Code, w.Body.String())
	}
	b.stop()

	// A server serving both reaps in checks-a only and releases the rows.
	c := e.replica(t, "checks-b", "checks-a")
	for _, a := range attempts {
		c.rn.seed(a, "checks-a", 1, true, false)
		c.rn.seed(a, "checks-b", 1, true, false)
	}
	c.srv.startServicePrewrappedReaper()
	cwWait(t, "the rows to be released", func() bool { return e.workRows(t) == 0 })
	for _, call := range c.rn.allCalls() {
		if call.ns != "checks-a" || !call.acted {
			t.Errorf("call %+v, want one that acted in checks-a", call)
		}
	}
	for _, a := range attempts {
		if st := c.rn.state(a, "checks-b"); st.pods != 1 || !st.policy {
			t.Errorf("%s in checks-b holds %+v, want it untouched", a, st)
		}
		if st := c.rn.state(a, "checks-a"); st.pods != 0 || st.policy {
			t.Errorf("%s in checks-a holds %+v, want it reaped", a, st)
		}
	}
}

func TestPG_ServicePrewrapped_MovedDeadlineFreesNothing(t *testing.T) {
	e := newCWEnv(t, cwTimes{})
	e.rn.setStuckAll(true)
	var ids, attempts []uuid.UUID
	for n := 1; n <= 4; n++ {
		id, a := e.register(t, n)
		e.invoked(t, e.rn, a)
		ids, attempts = append(ids, id), append(attempts, a)
	}

	// Clear the prefix and set it again: the four checks end, and the cap still counts them.
	if got := e.clearPrefix(t).ChecksEnded; got != 4 {
		t.Fatalf("clearing the prefix ended %d checks, want 4", got)
	}
	e.grantPrefix(t, cwPrefix)
	e.expectBusy(t, 5)
	for _, move := range []string{
		`check_deadline = clock_timestamp() - interval '1 year'`,
		`check_deadline = clock_timestamp() + interval '1 year'`,
		`check_status = 'refused'`,
	} {
		if _, err := e.pool.Exec(context.Background(), `UPDATE base_images SET `+move+` WHERE registered_by = $1`, svcPrin); err != nil {
			t.Fatalf("%s: %v", move, err)
		}
		e.expectBusy(t, 5)
	}

	// Each worker's fenced reap answered an error: the four rows stay.
	for _, a := range attempts {
		cwWait(t, "the reap of "+a.String()+" to answer an error", func() bool {
			cs := e.rn.callsFor("reap", a)
			return len(cs) > 0 && cs[0].err != nil
		})
	}
	if n := e.workRows(t); n != 4 {
		t.Errorf("%d work rows after the failed reaps, want 4", n)
	}
	for _, id := range ids {
		if n := len(e.admitRows(t, id)); n != 0 {
			t.Errorf("%d admit rows for %s, want none", n, id)
		}
	}

	// The pods go: once the rows are fenced and stale, one reaper pass releases them, and the fifth is admitted.
	e.rn.setStuckAll(false)
	for _, a := range attempts {
		e.ageWork(t, a)
	}
	e.srv.startServicePrewrappedReaper()
	cwWait(t, "the reaper to release the four rows", func() bool { return e.workRows(t) == 0 })
	e.register(t, 5)
	if n := e.workRows(t); n != 1 {
		t.Errorf("%d work rows after the fifth registration, want 1", n)
	}
}

func TestPG_ServicePrewrapped_DeleteDuringUnwind(t *testing.T) {
	e := newCWEnv(t, cwTimes{})
	e.rn.setStuckAll(true)
	id, a := e.register(t, 1)
	e.invoked(t, e.rn, a)

	since := time.Now()
	if w := doSSO(t, e.srv, http.MethodDelete, "/api/v1/base-images/"+id.String(), e.sec, ""); w.Code != http.StatusNoContent {
		t.Fatalf("DELETE the base image: %d %s, want 204", w.Code, w.Body.String())
	}
	e.stoppedWithin(t, e.rn, a, 2*time.Second, since)

	// The final reap runs for the deleted row's attempt, after the fence, and errors while the pods are stuck.
	reap := e.waitCall(t, e.rn, "reap", a)
	if reap.ns != cwNS || reap.err == nil {
		t.Errorf("reap %+v, want one in %s that errored", reap, cwNS)
	}
	e.reapsAfterFence(t, e.rn, a)
	if !e.workExists(t, a) || e.workRows(t) != 1 {
		t.Error("the work row stopped counting while its reap errors")
	}

	e.rn.setStuckAll(false)
	e.reapOnSelf(t, a)
	if n := len(e.admitRows(t, id)); n != 0 {
		t.Errorf("%d admit rows for the deleted row, want none", n)
	}
	if _, err := e.st.GetBaseImage(context.Background(), id); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("the deleted row reads %v, want not found", err)
	}
}

func TestPG_ServicePrewrapped_RecheckDuringUnwind(t *testing.T) {
	e := newCWEnv(t, cwTimes{})
	e.rn.setStuckAll(true)
	id, a := e.register(t, 1)
	e.invoked(t, e.rn, a)

	// Ending the attempt (a prefix change) and an admin's "Check again": a new attempt, with no work row.
	since := time.Now()
	e.clearPrefix(t)
	if w := doSSO(t, e.srv, http.MethodPost, "/api/v1/base-images/"+id.String()+"/check", e.sec, ""); w.Code != http.StatusAccepted {
		t.Fatalf("Check again: %d %s, want 202", w.Code, w.Body.String())
	}
	fresh := e.base(t, id).Check.Attempt
	if fresh == a {
		t.Fatal("Check again kept the old attempt")
	}
	e.stoppedWithin(t, e.rn, a, 2*time.Second, since)
	cwWait(t, "the old attempt's reap to answer an error", func() bool {
		cs := e.rn.callsFor("reap", a)
		return len(cs) > 0 && cs[0].err != nil
	})
	if !e.workExists(t, a) || e.workExists(t, fresh) || e.workRows(t) != 1 {
		t.Errorf("work rows %d (old %v, new %v), want only the old attempt's, counted", e.workRows(t), e.workExists(t, a), e.workExists(t, fresh))
	}
	for _, kind := range []string{"contain", "reap"} {
		if cs := e.rn.callsFor(kind, fresh); len(cs) != 0 {
			t.Errorf("%s calls for the admin's attempt: %+v, want none", kind, cs)
		}
		for _, c := range e.rn.callsFor(kind, a) {
			if c.ns != cwNS {
				t.Errorf("%s call %+v, want the recorded namespace %s", kind, c, cwNS)
			}
		}
	}

	// The admin's verdict publishes through FinishImageCheck, as at base; the old worker published nothing.
	cwWait(t, "the admin's check to start", func() bool { return slices.Contains(e.rn.adminAttempts(), fresh) })
	e.rn.releaseAdmin(1)
	cwWait(t, "the admin's verdict", func() bool { return e.base(t, id).Check.Status == types.BaseImageCheckReady })
	if got := e.base(t, id).Check.Attempt; got != fresh {
		t.Errorf("the published attempt is %s, want the admin's %s", got, fresh)
	}
	if n := len(e.admitRows(t, id)); n != 0 {
		t.Errorf("%d service admit rows, want none: the old worker publishes nothing", n)
	}

	// The count is 1 while the old pods are stuck, then 0.
	e.rn.setStuckAll(false)
	e.reapOnSelf(t, a)
	if n := e.workRows(t); n != 0 {
		t.Errorf("%d work rows after the pods went, want 0", n)
	}
}

func TestPG_ServicePrewrapped_ReplicaGoneReapedElsewhere(t *testing.T) {
	const stale, startBy, bound, fence = 300 * time.Millisecond, 500 * time.Millisecond, 600 * time.Millisecond, 200 * time.Millisecond
	fenceAge := startBy + bound + fence
	e := newCWEnv(t, cwTimes{stale: stale, startBy: startBy, bound: bound, fence: fence})

	// A registration whose server died between the commit and the worker: its pods are stuck, as a Pending pod the
	// cluster may still schedule, and its deadline column says it is long over.
	w := e.registerStore(t, 1, cwNS)
	a := w.check.Attempt
	if _, err := e.pool.Exec(context.Background(), `UPDATE base_images SET check_deadline = clock_timestamp() - interval '1 year' WHERE id = $1`, w.check.ID); err != nil {
		t.Fatal(err)
	}
	b1, b2 := e.replica(t, cwNS), e.replica(t, cwNS)
	b1.rn.seed(a, cwNS, 2, true, true)
	b2.rn.seed(a, cwNS, 2, true, true)
	hb0, created := e.heartbeat(t, a), e.created(t, a)
	b1.srv.startServicePrewrappedReaper()
	b2.srv.startServicePrewrappedReaper()

	acts := func(kind string) []cwCall {
		out := append(b1.rn.callsFor(kind, a), b2.rn.callsFor(kind, a)...)
		slices.SortFunc(out, func(x, y cwCall) int { return x.at.Compare(y.at) })
		return out
	}
	cwHoldsUntil(t, hb0.Add(stale-100*time.Millisecond), "no reaper touches the attempt before its heartbeat is stale",
		func() bool { return len(acts("contain"))+len(acts("reap")) == 0 })
	cwWait(t, "a containment", func() bool { return len(acts("contain")) > 0 })
	firstContain := acts("contain")[0].at

	// After the fence age the reaper reaps; the reap errors, and the row stays and counts.
	cwWait(t, "a final reap", func() bool { return len(acts("reap")) > 0 })
	reap := acts("reap")[0]
	if reap.at.Before(created.Add(fenceAge - 50*time.Millisecond)) {
		t.Errorf("final reap at %s, before the fence age %s after created_at %s", reap.at, fenceAge, created)
	}
	if reap.err == nil || !e.workExists(t, a) || e.workRows(t) != 1 {
		t.Errorf("reap %+v with work rows %d, want an error and the row still counted", reap, e.workRows(t))
	}

	// Two reapers at once never act on one attempt in one window: the claim renews the heartbeat, so the containments
	// in the window are spaced by the stale period, not by the two reapers' passes.
	window := reap.at.Sub(firstContain)
	if n, most := len(acts("contain")), int(window/stale)+2; n > most {
		t.Errorf("%d containments in %s with a stale period of %s, want at most %d: two reapers acted on one attempt", n, window, stale, most)
	}

	// The pods go: the next pass releases the row.
	b1.rn.setStuck(a, cwNS, false)
	b2.rn.setStuck(a, cwNS, false)
	e.workGone(t, a)
}

// cwSweepRunner is the substrate side of the general sandbox sweep: it asks isOrphan about each id it was given, as
// the k8s driver does for every old policy-only or pod candidate, and records the answers.
type cwSweepRunner struct {
	*ctxPrewrapRunner
	ids     []uuid.UUID
	answers map[uuid.UUID]bool
}

func (r *cwSweepRunner) SweepOrphanedSandboxes(_ context.Context, _ time.Duration, isOrphan func(uuid.UUID) bool) (int, error) {
	r.answers = map[uuid.UUID]bool{}
	for _, id := range r.ids {
		r.answers[id] = isOrphan(id)
	}
	return 0, nil
}

// The general boot and periodic sandbox sweep reserves every attempt a work row still names: whatever the base-image
// row says (past its deadline, or gone), its policy and pods are the service reaper's until it releases the row. After
// the release the same attempt is an orphan again, so late leftovers are still reclaimed.
func TestPG_ServicePrewrapped_GeneralSweepSparesLedgerAttempts(t *testing.T) {
	e := newCWEnv(t, cwTimes{})
	expired := e.registerStore(t, 1, cwNS).check.Attempt // its row is past the check deadline
	gone := e.registerStore(t, 2, cwNS).check
	if _, err := e.pool.Exec(context.Background(), `UPDATE base_images SET check_deadline = clock_timestamp() - interval '1 second' WHERE check_attempt = $1`, expired); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(context.Background(), `DELETE FROM base_images WHERE id = $1`, gone.ID); err != nil {
		t.Fatal(err)
	}
	stranger := uuid.New() // an attempt no row of any kind names: a real orphan
	sw := &cwSweepRunner{ctxPrewrapRunner: e.rn, ids: []uuid.UUID{expired, gone.Attempt, stranger}}
	e.srv.cfg.Runner = sw

	if err := e.srv.sweepOrphanedSandboxes(context.Background()); err != nil {
		t.Fatalf("the sweep: %v", err)
	}
	if sw.answers[expired] || sw.answers[gone.Attempt] || !sw.answers[stranger] {
		t.Fatalf("isOrphan = %v (expired %s, row gone %s, stranger %s), want the two ledger attempts spared and the stranger an orphan",
			sw.answers, expired, gone.Attempt, stranger)
	}

	for _, a := range []uuid.UUID{expired, gone.Attempt} {
		if err := e.fs.PG.ReleaseServiceImageCheckWork(context.Background(), a); err != nil {
			t.Fatalf("release %s: %v", a, err)
		}
	}
	if err := e.srv.sweepOrphanedSandboxes(context.Background()); err != nil {
		t.Fatalf("the sweep after the release: %v", err)
	}
	if !sw.answers[expired] || !sw.answers[gone.Attempt] || !sw.answers[stranger] {
		t.Fatalf("isOrphan after the release = %v, want every attempt an orphan again", sw.answers)
	}
}

// A runner's reconnect sweep reads the same reservation: an attempt a work row names is no orphan (its base-image row
// expired or gone), and once the row is released it is one again. A stranger with no row of any kind is an orphan
// throughout.
func TestPG_ServicePrewrapped_ReconnectSweepSparesLedgerAttempts(t *testing.T) {
	e := newCWEnv(t, cwTimes{})
	expired := e.registerStore(t, 1, cwNS).check.Attempt
	gone := e.registerStore(t, 2, cwNS).check
	if _, err := e.pool.Exec(context.Background(), `UPDATE base_images SET check_deadline = clock_timestamp() - interval '1 second' WHERE check_attempt = $1`, expired); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(context.Background(), `DELETE FROM base_images WHERE id = $1`, gone.ID); err != nil {
		t.Fatal(err)
	}
	stranger := uuid.New()
	sw := &cwSweepRunner{ctxPrewrapRunner: e.rn, ids: []uuid.UUID{expired, gone.Attempt, stranger}}

	e.srv.sweepRunnerOrphansOnce(context.Background(), uuid.New(), sw, 1)
	if sw.answers[expired] || sw.answers[gone.Attempt] || !sw.answers[stranger] {
		t.Fatalf("reconnect isOrphan = %v (expired %s, row gone %s, stranger %s), want the two ledger attempts spared and the stranger an orphan",
			sw.answers, expired, gone.Attempt, stranger)
	}

	for _, a := range []uuid.UUID{expired, gone.Attempt} {
		if err := e.fs.PG.ReleaseServiceImageCheckWork(context.Background(), a); err != nil {
			t.Fatalf("release %s: %v", a, err)
		}
	}
	e.srv.sweepRunnerOrphansOnce(context.Background(), uuid.New(), sw, 1)
	if !sw.answers[expired] || !sw.answers[gone.Attempt] || !sw.answers[stranger] {
		t.Fatalf("reconnect isOrphan after the release = %v, want every attempt an orphan again", sw.answers)
	}
}
