// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package offline

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/identity"
	"github.com/cjohnstoniv/wardyn/internal/retrylog"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/substrate"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/google/uuid"
)

// Manager contains only local containment and evidence state. It cannot mint
// credentials or grant authority, and never chooses a run's terminal state.
type Manager struct {
	actionMu sync.Mutex
	lock     *os.File
	closed   bool
	replayMu sync.Mutex
	mu       sync.Mutex
	runnerID uuid.UUID
	// pendingLogged is when each held run's containment-pending warning was last logged.
	pendingLogged map[uuid.UUID]time.Time
	// retryLogs spaces out the "will retry" lines of the containment and replay loops, which tick every second.
	retryLogs retrylog.Dedupe
	// containLogs is each run's logged containment failures by error text (logContainFailure): the
	// attempts are never spaced out, only the identical lines between them.
	containLogs   map[uuid.UUID]map[string]*containLog
	dir           string
	root          *os.Root
	sub           substrate.Substrate
	expectedRef   func(uuid.UUID) string
	outputSettled func(context.Context, uuid.UUID, string) (int64, bool, error)
	eraseOutput   func(uuid.UUID) error
	releaseOutput func(uuid.UUID, string) error
	stopper       runner.ProxyStopper
	// proofTimeout bounds the engine inspect behind a lost-identity proof.
	proofTimeout  time.Duration
	clock         *Clock
	now           func() time.Time
	since         func(time.Time) time.Duration
	online        bool
	replayReady   bool
	activityEpoch uuid.UUID
	activitySeen  map[uuid.UUID]uuid.UUID
	peer          *runnerwire.Peer
	state         localState
	dirty         bool
	inflight      map[mutationKey]int
	deadlines     map[uuid.UUID]deadline
	pending       map[uuid.UUID]runnerwire.Lease
	// overtaken holds each in-flight stop a proxy replace completed during (overtakeStops); guarded by mu.
	overtaken map[mutationKey]bool
	// beforeStart holds the run each in-flight start replaced the execution of (takeBackStart); guarded by mu.
	beforeStart map[mutationKey]localRun
	// stopping counts, by run, the proxy stops CheckLapses has under way with mu released (proxyStopped); guarded by mu.
	stopping map[uuid.UUID]int
	// selfLapse is Options.ProxySelfLapses (k8s runner): each proxy closes itself at its own
	// deadline, so a restart keeps a running proxy on a provisional cleanup deadline instead of
	// containing it, and the 30 s pod list records exits.
	selfLapse    bool
	observer     runner.ProxyObserver
	lastObserved time.Time
	tick         func(context.Context)
	// ticks replaces Run's 1 s ticker, a fake-clock test seam; nil is the real ticker.
	ticks <-chan time.Time
	// replayWaits holds each run whose replay failed until its next try (replay); guarded by mu.
	replayWaits map[uuid.UUID]replayWait
	// orgSpoolV is the organisation's spool record version (SetOrgSpoolVersion), 0 until the first connect and read
	// as 1; heldLogged is each run whose held replay was logged since that connect. Both guarded by mu.
	orgSpoolV  int
	heldLogged map[uuid.UUID]bool
	// orgExitReason is whether the organisation's last AUTH_OK said it reads AgentExit.Reason (SetOrgExitReason);
	// false until the first connect. Guarded by mu.
	orgExitReason bool
	// replayTicks and replaySend replace the replay loop's 1 s ticker and the peer's EventsAck, and
	// replayTick runs at the start of each of its passes, as tick does for Run: test seams, nil in use.
	replayTicks <-chan time.Time
	replaySend  func(context.Context, []runnerwire.Event) error
	replayTick  func()
	// latch is the local containment latch's bookkeeping (contain.go); guarded by mu.
	latch latchState
}

// Options are the manager's substrate-specific behaviours.
type Options struct {
	// ProxySelfLapses: the substrate's proxies lapse themselves (design K1 §6.2); the substrate must
	// implement runner.ProxyObserver.
	ProxySelfLapses bool
	// Tick runs first on each containment tick, before lapses and retirement: the k8s runner's
	// decision sink regrants and retries loss rows there.
	Tick func(context.Context)
}

type deadline struct {
	tokenAt, endsAt     time.Time
	receipt             time.Time
	tokenLeft, endsLeft time.Duration
	// cleanupOnly marks a Docker restart's provisional deadline (ProvisionalDeadlines): it defers
	// containment until the saved LapseBy and nothing else. Every other check reads the run as lapsed
	// (expired) until the org's next lease replaces it.
	cleanupOnly bool
}

// by is when d lapses: its receipt plus the sooner of its legs.
func (d deadline) by() time.Time {
	left := d.tokenLeft
	if !d.endsAt.IsZero() {
		left = min(left, d.endsLeft)
	}
	return d.receipt.Add(left)
}

// New recovers local state. Run must start before connecting. A restart cannot reconstruct a monotonic
// deadline, so a run's proxy is contained until ProvisionalDeadlines gives it one or an authenticated
// fresh lease does.
// eraseOutput deletes one run's retained output; the manager calls it only for
// an org-erased (asserted) run's quarantined evidence at its retention ceiling.
func New(stateDir string, runnerID uuid.UUID, sub substrate.Substrate, expectedRef func(uuid.UUID) string, outputSettled func(context.Context, uuid.UUID, string) (int64, bool, error), eraseOutput func(uuid.UUID) error) (*Manager, error) {
	if runnerID == uuid.Nil || sub == nil || substrate.IsRemote(sub) || expectedRef == nil || outputSettled == nil || eraseOutput == nil {
		return nil, errors.New("offline manager requires a registered runner and local substrate")
	}
	stopper, ok := sub.(runner.ProxyStopper)
	if !ok {
		return nil, runner.ErrEndUnsupported
	}
	dir := filepath.Join(stateDir, "offline")
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	st, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !st.IsDir() || st.Mode()&os.ModeSymlink != 0 || st.Mode().Perm()&0077 != 0 {
		return nil, errors.New("offline state directory is not private")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	lock, err := root.OpenFile("daemon.lock", os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		root.Close()
		return nil, err
	}
	st, err = lock.Stat()
	link, linkErr := root.Lstat("daemon.lock")
	if err != nil || linkErr != nil || !st.Mode().IsRegular() || st.Mode().Perm() != 0600 || link.Mode()&os.ModeSymlink != 0 || !os.SameFile(st, link) {
		lock.Close()
		root.Close()
		return nil, errors.New("unsafe runner lifecycle lock")
	}
	if err := flockExclusive(lock); err != nil {
		lock.Close()
		root.Close()
		return nil, errors.New("runner lifecycle directory is already active")
	}
	m := &Manager{lock: lock, runnerID: runnerID, dir: stateDir, root: root, sub: sub, expectedRef: expectedRef, outputSettled: outputSettled, eraseOutput: eraseOutput, stopper: stopper, proofTimeout: 5 * time.Second, clock: NewClock(nil), now: time.Now, since: time.Since, deadlines: map[uuid.UUID]deadline{}, pending: map[uuid.UUID]runnerwire.Lease{}}
	if err := m.load(); err != nil {
		lock.Close()
		root.Close()
		return nil, err
	}
	m.applyContainRequests(context.Background())
	return m, nil
}

// Close releases local state handles after Run and the connection loop stop.
func (m *Manager) Close() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return nil
	}
	m.closed = true
	return errors.Join(m.root.Close(), m.lock.Close())
}

// Clock anchors a newly authenticated connection without extending deadlines
// already running on the local monotonic clock.
func (m *Manager) Clock(h runnerwire.Hello, received time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.online = false
	m.replayReady = false
	m.activityEpoch = uuid.Nil
	m.publishActivity()
	m.peer = nil
	m.clearPending()
	return m.clock.Hello(h, received)
}

// beforeReadyContainBound bounds the containment BeforeReady runs before a session is ready.
var beforeReadyContainBound = 30 * time.Second

// replayPassBound bounds each replayLoop pass, its exit observation and audit replay together.
var replayPassBound = 30 * time.Second

// BeforeReady enables admission only after pending actions and fresh replay.
// It does not write to peer; resumed peers have not started their read loop.
func (m *Manager) BeforeReady(ctx context.Context, peer *runnerwire.Peer, _ bool) error {
	m.mu.Lock()
	revoked := m.state.Revoked
	m.mu.Unlock()
	if revoked {
		return runnerwire.ErrRevoked
	}
	// A resumed session calls this before its peer starts, so no link failure ends a stop that waits on
	// a wedged engine: bound it as the containment loop bounds its own.
	contain, done := context.WithTimeout(ctx, beforeReadyContainBound)
	err := m.CheckLapses(contain)
	done()
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if m.state.Revoked {
		return runnerwire.ErrRevoked
	}
	if err := m.ensureDurable(); err != nil {
		return err
	}
	if peer == nil {
		return errors.New("offline admission requires an authenticated peer")
	}
	m.online = true
	m.replayReady = false
	m.activityEpoch = uuid.Nil
	m.publishActivity()
	m.peer = peer
	return nil
}

// Online permits new audit frames only after transport resume has replayed its
// old frames and started the peer. BeforeReady independently admits incoming RPCs.
func (m *Manager) Online(peer *runnerwire.Peer) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.online && m.peer == peer && peer != nil && !m.state.Revoked {
		m.replayReady = true
		m.activityEpoch = uuid.New()
		m.activitySeen = map[uuid.UUID]uuid.UUID{}
		m.publishActivity()
	}
}

// Offline preserves agents and files. Run independently owns the safety timer;
// the connection's already-cancelled context cannot cancel containment.
func (m *Manager) Offline(context.Context) {
	m.mu.Lock()
	m.online = false
	m.replayReady = false
	m.activityEpoch = uuid.Nil
	m.publishActivity()
	m.peer = nil
	m.clearPending()
	m.mu.Unlock()
}

// Lease is checked synchronously before a subsequent CreateSandbox CALL. The
// org must send the initial lease first; no token is parsed without verification.
func (m *Manager) Lease(ctx context.Context, l runnerwire.Lease) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if !m.online || m.state.Revoked {
		return runner.ErrRunnerOffline
	}
	if l.RunID == uuid.Nil {
		return errors.New("runner lease lacks run identity")
	}
	if m.dropLatchedLease(ctx, l) {
		return nil // dropped: no deadline is extended and the session stays up (a refusal would end it)
	}
	if r := m.state.Runs[l.RunID]; r.ContainmentOnly || r.Quarantine != nil || r.Containment != nil || (!r.LeaseAfter.IsZero() && !l.TokenRenewedAt.After(r.LeaseAfter)) {
		return errors.New("containment-only identity cannot receive a lease")
	}
	if l.OutageAllowanceS != 0 && (l.OutageAllowanceS < 1800 || l.OutageAllowanceS > 86400) {
		return errors.New("runner lease outage allowance is outside 30 minutes to 24 hours")
	}
	tokenLeft, err := m.leaseTokenLeft(l)
	if err != nil {
		return err
	}
	var endsLeft time.Duration
	if !l.EndsAt.IsZero() {
		endsLeft, err = m.clock.Remaining(l.EndsAt)
		if err != nil {
			return err
		}
	}
	if _, known := m.state.Runs[l.RunID]; !known {
		if _, exists := m.pending[l.RunID]; !exists && len(m.pending) >= 1024 {
			return errors.New("runner initial lease capacity reached")
		}
		if tokenLeft <= 0 || (!l.EndsAt.IsZero() && endsLeft <= 0) {
			return errors.New("runner initial lease is expired")
		}
		m.pending[l.RunID] = l
	}
	old, exists := m.deadlines[l.RunID]
	d := deadline{tokenAt: l.TokenRenewedAt, endsAt: l.EndsAt, receipt: m.now(), tokenLeft: tokenLeft, endsLeft: endsLeft}
	if exists && !l.TokenRenewedAt.After(old.tokenAt) {
		d.tokenAt = old.tokenAt
		d.tokenLeft = old.tokenLeft - m.since(old.receipt)
	}
	if exists && !l.EndsAt.IsZero() && l.EndsAt.Equal(old.endsAt) {
		d.endsLeft = old.endsLeft - m.since(old.receipt)
	}
	m.deadlines[l.RunID] = d
	if r, ok := m.state.Runs[l.RunID]; ok && !r.Tombstone {
		r.Lease, r.LapseBy = l, d.by()
		m.state.Runs[l.RunID] = r
		return m.save()
	}
	return nil
}

// outageRecoveryLimit is how long after its expiry a run token may still be recovered: the control plane's
// store.RecoveryLimit (24 h), kept here because the runner does not import the store.
const outageRecoveryLimit = 24 * time.Hour

// leaseTokenLeft is how long l lets the run's proxy keep its network without a newer lease (#4082). An older proxy, or
// a lease from an older server, keeps today's deadline: it cannot recover, so a longer one gains it nothing. A pausing
// proxy under strict terms stops at its allowance. Any other pausing proxy pauses by itself, so the runner keeps it to
// the last moment a recovery could succeed (expiry + outageRecoveryLimit + the stamp margin), as a backstop.
func (m *Manager) leaseTokenLeft(l runnerwire.Lease) (time.Duration, error) {
	switch {
	case !l.ProxyPauses:
		return m.clock.TokenRemaining(l.TokenRenewedAt)
	case l.OutageStrict:
		return m.clock.AllowanceRemaining(l.TokenRenewedAt, time.Duration(l.OutageAllowanceS)*time.Second)
	default:
		return m.clock.AllowanceRemaining(l.TokenRenewedAt, identity.RunTokenTTL+outageRecoveryLimit+5*time.Minute)
	}
}

// BeforeCreate commits a creation intent before any substrate side effect.
func (m *Manager) BeforeCreate(ctx context.Context, spec runner.SandboxSpec) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if !m.online || m.state.Revoked {
		return runner.ErrRunnerOffline
	}
	if err := m.ensureDurable(); err != nil {
		return err
	}
	if spec.RunID == uuid.Nil {
		return errors.New("runner create has no run id")
	}
	if _, exists := m.state.Runs[spec.RunID]; exists {
		return errors.New("runner run already has a creation intent")
	}
	if n := m.liveRuns(); spec.RunnerMaxRuns > 0 && n >= spec.RunnerMaxRuns {
		return runnerwire.Refuse("this runner already holds %d runs, its limit of runs at once (%d)", n, spec.RunnerMaxRuns)
	}
	l, ok := m.pending[spec.RunID]
	if !ok || m.expired(spec.RunID) {
		return errors.New("runner create requires a live initial lease")
	}
	ref := m.expectedRef(spec.RunID)
	if ref == "" {
		return errors.New("runner create requires a recoverable substrate reference")
	}
	m.state.Runs[spec.RunID] = localRun{RunID: spec.RunID, Ref: ref, Lease: l, LapseBy: m.deadlines[spec.RunID].by()}
	if err := m.save(); err != nil {
		// A failed directory sync may follow a successful rename. Retain the
		// intent even on error so an ambiguous durable write cannot allow retry.
		return err
	}
	delete(m.pending, spec.RunID)
	m.beginMutation(mutationKey{method: runnerwire.MethodCreateSandbox, ref: ref})
	return nil
}

// AdmitResident binds a runner_resident delivery to a run this runner may still create: online, not
// revoked, a live initial lease and no creation intent yet (the Lease and BeforeCreate predicates).
// Lock order: Resident calls this while holding its own mutex, so Resident.mu is always taken before
// m.mu. The manager never calls into Resident; the revoke hook runs Revoked, which has released m.mu,
// and only then the resident erase.
func (m *Manager) AdmitResident(runID uuid.UUID) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.online || m.state.Revoked {
		return runner.ErrRunnerOffline
	}
	if _, exists := m.state.Runs[runID]; exists {
		return errors.New("runner resident delivery after the run's creation intent")
	}
	if _, ok := m.pending[runID]; !ok || m.expired(runID) {
		return errors.New("runner resident delivery requires a live initial lease")
	}
	return nil
}

// IsRevoked reports the durable revocation latch.
func (m *Manager) IsRevoked() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.state.Revoked
}

// liveRuns counts the runs whose sandbox this runner still holds: created or being created, not failed,
// retired, quarantined, exited or stopped. It errs low, so the backstop to the control plane's count
// never refuses a run the control plane rightly placed. m.mu must be held.
func (m *Manager) liveRuns() int {
	n := 0
	for _, r := range m.state.Runs {
		if !r.Retired && !r.FailedCreation && !r.ContainmentOnly && r.Quarantine == nil && r.Exit == nil && r.ProxyStoppedAt == nil {
			n++
		}
	}
	return n
}

// Created durably binds the substrate ref before the dispatcher acknowledges
// creation. Wire cancellation cannot discard a successfully provisioned ref.
func (m *Manager) Created(ctx context.Context, spec runner.SandboxSpec, localRef string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	r, ok := m.state.Runs[spec.RunID]
	if !ok || localRef == "" || r.FailedCreation || r.ContainmentOnly || r.Quarantine != nil || r.Containment != nil || (r.Ref != "" && r.Ref != localRef) {
		return errors.New("runner creation has no matching durable intent")
	}
	r.Ref = localRef
	// The dispatcher binds the output writer before Created, so a run whose
	// create captured output says so here, before its sandbox is used.
	r.OutputCapture = spec.ExecOutput != nil
	r.MachineKind = spec.MachineKind.Normalize()
	r.CreateDone = true
	m.state.Runs[spec.RunID] = r
	m.publishActivity()
	return m.save()
}

// expired is every check but containment's: no deadline, a Docker restart's cleanup-only deadline, or one
// that has passed.
func (m *Manager) expired(id uuid.UUID) bool {
	d, ok := m.deadlines[id]
	return !ok || d.cleanupOnly || m.past(d)
}

// lapsed is CheckLapses' read: like expired, but a cleanup-only deadline holds until it passes.
func (m *Manager) lapsed(id uuid.UUID) bool {
	d, ok := m.deadlines[id]
	return !ok || m.past(d)
}

// past reports d over, timed on the monotonic clock from its receipt.
func (m *Manager) past(d deadline) bool {
	elapsed := m.since(d.receipt)
	return elapsed < 0 || elapsed >= d.tokenLeft || (!d.endsAt.IsZero() && elapsed >= d.endsLeft)
}

// stopDue reports whether CheckLapses stops the run's proxy at its next look. Callers hold m.mu.
func (m *Manager) stopDue(id uuid.UUID, r localRun) bool {
	return m.state.Revoked || r.FailedCreation || (r.Containment != nil && !r.Containment.Contained) || (r.Quarantine != nil && r.ProxyStoppedAt == nil) || (r.MutationFailure != nil && !r.MutationFailure.Contained) || (r.ProxyExited != nil && r.ProxyStoppedAt == nil) || r.LocalContain != nil || m.lapsed(id)
}

// proxyStopped reports whether the runner has stopped the run's proxy, is stopping it now or is about to, so that no
// refused replace may be answered as leaving the run its proxy. Callers hold m.mu.
func (m *Manager) proxyStopped(id uuid.UUID, r localRun) bool {
	return r.ProxyStoppedAt != nil || m.stopping[id] > 0 || m.stopDue(id, r)
}

// CheckLapses stops only proxies, never the agent or its files. It is also a
// deterministic fake-clock test seam; failed containment is retried on every tick.
func (m *Manager) CheckLapses(ctx context.Context) error {
	m.mu.Lock()
	ids := m.runIDs()
	m.mu.Unlock()
	var errs []error
	for _, id := range ids {
		m.mu.Lock()
		r := m.state.Runs[id]
		expired := m.stopDue(id, r)
		selectedBy := ""
		if expired {
			selectedBy = m.selectedBy(id, r)
		}
		if r.Retired || r.Ref == "" || !expired {
			m.mu.Unlock()
			continue
		}
		if m.stopping == nil {
			m.stopping = map[uuid.UUID]int{}
		}
		m.stopping[id]++
		m.mu.Unlock()
		err := m.stopper.StopProxy(ctx, r.Ref)
		m.mu.Lock()
		if m.stopping[id]--; m.stopping[id] == 0 {
			delete(m.stopping, id)
		}
		if err != nil {
			m.mu.Unlock()
			var pending *runner.ContainmentPendingError
			if errors.As(err, &pending) {
				// Held as containment pending: contained for READY only. No ProxyStoppedAt, no
				// receipt, no settlement; retried every tick until completion evidence (P2, R4-M2).
				if perr := m.holdPending(id, pending); perr != nil {
					errs = append(errs, perr)
				}
				if m.pendingLogDue(id) {
					slog.WarnContext(ctx, "runner containment pending", "run_id", id, "kind", pending.Kind, "error", pending.Err)
				}
				continue
			}
			errs = append(errs, errContain{run: id, err: err})
			continue
		}
		current := m.state.Runs[id]
		if !sameContainmentTarget(r, current) {
			m.mu.Unlock()
			errs = append(errs, errContainmentSuperseded{run: id, changed: changedContainmentField(r, current), selectedBy: selectedBy})
			continue
		}
		r = current
		delete(m.pendingLogged, id)
		texts, failed := m.containLogs[id]
		delete(m.containLogs, id)
		if r.ProxyStoppedAt == nil || (r.MutationFailure != nil && !r.MutationFailure.Contained) {
			before := r
			at := m.now().UTC()
			r.ProxyStoppedAt = &at
			r.ContainmentPending = nil // promoted to plain containment only on completion evidence
			if r.MutationFailure != nil {
				confirmed := *r.MutationFailure
				confirmed.Contained = true
				r.MutationFailure = &confirmed
			}
			m.state.Runs[id] = r
			if err := m.save(); err != nil {
				// Confirmation is not durable; retain the obligation independently of lease.
				m.state.Runs[id] = before
				errs = append(errs, err)
			}
		}
		m.mu.Unlock()
		if failed {
			repeated := 0
			for _, l := range texts {
				repeated += l.repeated
			}
			slog.InfoContext(ctx, "runner containment recovered", "run_id", id, "repeated", repeated)
		}
	}
	m.forgetLeftContainLogs()
	return errors.Join(errs...)
}

// Run owns containment independently of connection cancellation and replay IO.
// The caller supplies daemon lifetime, retaining it across reconnect attempts.
func (m *Manager) Run(ctx context.Context) error {
	replayCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	activityStopped := make(chan struct{})
	go func() { defer close(activityStopped); m.activityLoop(replayCtx) }()
	defer func() { cancel(); <-activityStopped }()
	stopped := make(chan struct{})
	go func() { defer close(stopped); m.replayLoop(replayCtx) }()
	defer func() { cancel(); <-stopped }()
	// Every tick runs the whole pass, whatever failed on the last: a failure adds no backoff to the
	// containment of another run, or of itself. Only the repeated ERROR line is spaced out (logRetry).
	ticks := m.ticks
	if ticks == nil {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		ticks = ticker.C
	}
	for {
		safety, done := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		m.mu.Lock()
		tick := m.tick
		m.mu.Unlock()
		if tick != nil {
			tick(safety)
		}
		m.applyContainRequests(safety)
		observed := m.observeProxiesDue(safety)
		lapses := m.CheckLapses(safety)
		m.writeContainReceipts(lapses)
		err := errors.Join(observed, lapses, m.eraseAssertedEvidence())
		done()
		if err != nil {
			m.logContainmentErrors(ctx, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticks:
		}
	}
}
func (m *Manager) replayLoop(ctx context.Context) {
	ticks := m.replayTicks
	if ticks == nil {
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		ticks = ticker.C
	}
	for {
		if m.replayTick != nil {
			m.replayTick()
		}
		observe, cancel := context.WithTimeout(ctx, replayPassBound)
		if err := m.observeExits(observe); err != nil {
			m.logRetry(ctx, slog.LevelWarn, "runner lifecycle observation will retry", err)
		}
		m.mu.Lock()
		peer, ready := m.peer, m.online && m.replayReady
		m.mu.Unlock()
		if ready && peer != nil {
			send := m.replaySend
			if send == nil {
				send = peer.EventsAck
			}
			// One line per failing run, each spaced out on its own: the runs fail apart.
			if err := m.replay(observe, send, true); err != nil {
				for _, e := range joinedErrors(err) {
					m.logRetry(ctx, slog.LevelWarn, "runner audit replay will retry", e)
				}
			}
		}
		cancel()
		select {
		case <-ctx.Done():
			return
		case <-ticks:
		}
	}
}

// Revoked latches the durable refusal before stopping every governed proxy.
// The organisation owns the pending terminal-state decision and cascade.
func (m *Manager) Revoked(ctx context.Context) error {
	m.mu.Lock()
	m.online = false
	m.replayReady = false
	m.activityEpoch = uuid.Nil
	m.publishActivity()
	m.peer = nil
	m.state.Revoked = true
	err := m.save()
	m.mu.Unlock()
	safety, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	return errors.Join(err, m.CheckLapses(safety), m.eraseAssertedEvidence())
}

func (m *Manager) clearPending() {
	for id := range m.pending {
		if _, known := m.state.Runs[id]; !known {
			delete(m.deadlines, id)
		}
	}
	m.pending = map[uuid.UUID]runnerwire.Lease{}
}

// SetOptions applies Options before Run starts. ProxySelfLapses needs a substrate that observes its
// proxies, and lets ProvisionalDeadlines give every run that has no deadline yet (a restart) a
// provisional one: a cleanup bound, never sent to the proxy, which never clears an obligation. Call
// ObserveProxies first, so a run whose proxy already exited or is still Pending past its start
// timeout gets its obligation instead (P4).
func (m *Manager) SetOptions(o Options) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.tick = o.Tick
	if !o.ProxySelfLapses {
		m.selfLapse, m.observer = false, nil
		return nil
	}
	obs, ok := m.sub.(runner.ProxyObserver)
	if !ok {
		return errors.New("proxy self-lapse requires a substrate that observes its proxies")
	}
	m.selfLapse, m.observer = true, obs
	return nil
}

// ProvisionalDeadlines gives each held run with no deadline and no obligation a provisional deadline after a
// restart. The org's next lease replaces it.
//   - Self-lapsing proxies (k8s): a cleanup bound, the sooner of restart + RunTokenTTL and the last lease's
//     LapseBy, but never before restart + restartReadyGrace.
//   - Otherwise (Docker): exactly the last lease's LapseBy, never more than RunTokenLapseAfter after the
//     restart and with no grace, so a runnerd restarting in a loop still stops each proxy at its LapseBy. It
//     defers containment only (cleanupOnly), and only for a run whose create finished and that carries no
//     containment, failure or hold; any other run, and one with no LapseBy or past it, gets none and is
//     contained at once.
//   - A pausing proxy's last lease (Lease.ProxyPauses) keeps its LapseBy uncapped by the token's lifetime: the
//     sooner bound would stop a proxy that pauses and recovers by itself an hour into an outage.
func (m *Manager) ProvisionalDeadlines() {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	for id, r := range m.state.Runs {
		if _, ok := m.deadlines[id]; ok || r.Retired || r.Ref == "" || r.ProxyExited != nil || r.ProxyStoppedAt != nil {
			continue
		}
		if !m.selfLapse {
			left := min(r.LapseBy.Sub(now), identity.RunTokenLapseAfter)
			if r.Lease.ProxyPauses {
				left = r.LapseBy.Sub(now)
			}
			if restartKeepable(r) && left > 0 {
				m.deadlines[id] = deadline{receipt: now, tokenLeft: left, cleanupOnly: true}
			}
			continue
		}
		left := identity.RunTokenTTL
		switch {
		case !r.LapseBy.IsZero() && r.Lease.ProxyPauses:
			left = max(r.LapseBy.Sub(now), restartReadyGrace)
		case !r.LapseBy.IsZero():
			left = min(left, max(r.LapseBy.Sub(now), restartReadyGrace))
		}
		m.deadlines[id] = deadline{receipt: now, tokenLeft: left}
	}
}

// restartKeepable reports whether a Docker restart may keep r's proxy until its LapseBy: a finished create
// with a saved lapse time, a lease no containment superseded, and no marker that asks for containment.
func restartKeepable(r localRun) bool {
	superseded := !r.LeaseAfter.IsZero() && !r.Lease.TokenRenewedAt.After(r.LeaseAfter)
	return r.CreateDone && !r.LapseBy.IsZero() && !superseded && !r.ContainmentOnly && !r.FailedCreation &&
		r.Quarantine == nil && r.Containment == nil && r.MutationFailure == nil && r.ContainmentPending == nil &&
		r.TeardownUnconfirmed == nil
}

// proxyObserveInterval is the k8s runner's pod-list cadence (design K1 §6.2 P1).
const proxyObserveInterval = 30 * time.Second

func (m *Manager) observeProxiesDue(ctx context.Context) error {
	m.mu.Lock()
	due := m.selfLapse && m.now().Sub(m.lastObserved) >= proxyObserveInterval
	m.mu.Unlock()
	if !due {
		return nil
	}
	return m.ObserveProxies(ctx)
}

// ObserveProxies lists every held run's proxy in one call and records a ProxyExited obligation for
// each that is Failed, Succeeded, NotFound or Pending past its start timeout. A Running proxy, or
// one Pending within its timeout, records nothing.
func (m *Manager) ObserveProxies(ctx context.Context) error {
	m.mu.Lock()
	if !m.selfLapse {
		m.mu.Unlock()
		return nil
	}
	m.lastObserved = m.now()
	// Every unretired run is listed, held ones included, so the substrate's per-tick checks (the
	// name-reuse list, identity sampling) keep covering them; only open runs take an obligation.
	var ids []uuid.UUID
	open := map[uuid.UUID]bool{}
	for _, id := range m.runIDs() {
		if r := m.state.Runs[id]; !r.Retired && r.Ref != "" {
			ids = append(ids, id)
			open[id] = r.ProxyExited == nil && r.ProxyStoppedAt == nil
		}
	}
	obs := m.observer
	m.mu.Unlock()
	if len(ids) == 0 {
		return nil
	}
	seen, err := obs.ObserveProxies(ctx, ids)
	var errs []error
	if err != nil {
		errs = append(errs, err)
	}
	for id, o := range seen {
		if open[id] && (o.Exited() || o == runner.ProxyPendingPastStart) {
			errs = append(errs, m.ProxyExited(id, string(o)))
		}
	}
	return errors.Join(errs...)
}

// ProxyExited records the durable obligation that a run's proxy will not serve again: on the
// proxy's validated lapsed frame, or an observed terminal phase or missing pod. A sink session
// ending is not evidence. CheckLapses contains the obligation; a NotFound records it but never
// ends it, since ProxyStoppedAt still needs completion evidence.
func (m *Manager) ProxyExited(runID uuid.UUID, evidence string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, ok := m.state.Runs[runID]
	if !ok || r.Retired || r.ProxyExited != nil {
		return nil
	}
	r.ProxyExited = &proxyExit{Evidence: evidence, At: m.now().UTC()}
	m.state.Runs[runID] = r
	return m.save()
}

// holdPending records (or refreshes) a run's containment-pending state.
func (m *Manager) holdPending(id uuid.UUID, p *runner.ContainmentPendingError) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.holdPendingLocked(id, p)
}

// holdPendingLocked records a run as containment pending. m.mu is held.
func (m *Manager) holdPendingLocked(id uuid.UUID, p *runner.ContainmentPendingError) error {
	r, ok := m.state.Runs[id]
	if !ok {
		return nil
	}
	next := &runnerwire.ContainmentPending{Kind: p.Kind, Since: m.now().UTC(), NameReused: p.NameReused, NoCausalAssociation: p.NoCausalAssociation, Tuple: p.Tuple}
	if old := r.ContainmentPending; old != nil {
		next.Since = old.Since
		if reflect.DeepEqual(old, next) {
			return nil
		}
	}
	r.ContainmentPending = next
	m.state.Runs[id] = r
	return m.save()
}

// logRetry logs a loop's "will retry" line. It adds no backoff to the attempts (containment is retried
// on every pass of its loop until it holds); the line is spaced out: an identical one is logged once per
// retrylog interval, 5 s growing to 5 min, saying how many times it repeated unlogged.
func (m *Manager) logRetry(ctx context.Context, level slog.Level, msg string, err error) {
	m.mu.Lock()
	log, repeated := m.retryLogs.Note(msg+": "+err.Error(), m.now())
	m.mu.Unlock()
	if log {
		slog.Log(ctx, level, msg, "error", err, "repeated", repeated)
	}
}

// joinedErrors is err's errors.Join parts, or err alone.
func joinedErrors(err error) []error {
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		return j.Unwrap()
	}
	return []error{err}
}

// pendingLogEvery bounds the containment-pending warning, which CheckLapses would otherwise repeat
// every tick, to one per run per interval.
const pendingLogEvery = time.Minute

// pendingLogDue reports whether run id's containment-pending warning is due, and if so marks it.
func (m *Manager) pendingLogDue(id uuid.UUID) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	if last, ok := m.pendingLogged[id]; ok && now.Sub(last) < pendingLogEvery {
		return false
	}
	if m.pendingLogged == nil {
		m.pendingLogged = map[uuid.UUID]time.Time{}
	}
	m.pendingLogged[id] = now
	return true
}
