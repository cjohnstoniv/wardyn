// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package db

// Cross-replica locks for work that must not run twice: redeeming a rotating
// refresh token, a revive of one run, a read-modify-write of one document.
//
// Unlike AdvisoryLockKeyed (kept for the sign-in supersede lock, whose
// documented fail-open behaviour is unchanged), these locks
//
//   - never proceed unlocked: no connection to hold the lock on, or a database
//     that cannot be asked, is a refusal (the caller answers 503 and the work
//     is retried), never a pass-through;
//   - are ordered: a hold taken while another is held must rank after it in
//     LockOrder, or the call fails with ErrLockOrder, so two replicas can never
//     each hold what the other waits for;
//   - nest on ONE connection: a lock taken while the context already carries a
//     hold reuses that hold's connection, so nesting never pins a second one;
//   - watch their connection: a session-level lock dies with its connection (a
//     failover, an idle-timeout, an operator's pg_terminate_backend), and the
//     context the guarded work receives is cancelled with ErrLockLost when that
//     happens.
//
// Each hold dials its own connection rather than borrowing from the request
// pool: a pooled connection that ever returned still holding a session lock
// would hand the lock to an unrelated request, and borrowing from the request
// pool let slow guarded work starve the queries it guards. The number of
// concurrent holds is bounded by LockPoolMaxConns (docs/ENV.md).
//
// A run's start lock (RunStartLockClass) taken with no hold on its context is
// the exception: it takes the fence path (locks_fence.go), whose holds share
// LockFenceConns connections per locker, take no LockPoolMaxConns slot and only
// ever try, polling while the key is held elsewhere. A writer that ends a run
// takes the same key with LockQueued, which queues in Postgres on a connection
// of its own, so a stream of starts cannot starve it.

import (
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"log/slog"
	"net"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The classid half of each ordered lock's two-argument key. Distinct from every
// other class in this package (LoginSupersedeLockClass, SecretRowLockClass,
// PushPathListLockClass) and from the one-argument keys, which carry a
// different objsubid.
const (
	// TakeoverLockClass orders one take over request's audit rows: a take over holds it from its write of the
	// row until its rows are recorded, and a hand back waits for it before recording its own. obj = the
	// approval id. Taken with nothing held, and nothing is taken under it.
	TakeoverLockClass int32 = 0x57544B4F // ASCII "WTKO"
	// RunOpLockClass serializes the operations that act on one run's proxy and
	// broker credentials from a row they read earlier (a revive, the lease
	// sweep's stop). obj = the run id.
	RunOpLockClass int32 = 0x57524F50 // ASCII "WROP"
	// ADORunTokenLockClass serializes the mint and revoke of one run's Azure
	// DevOps run token. Reserved for ha-l2.4, which takes it; named here so the
	// order below is one list.
	ADORunTokenLockClass int32 = 0x57415254 // ASCII "WART"
	// AWSSSOLockClass is one person's AWS SSO capture and whole-person erase
	// lock: obj = the secret-store namespace the credentials live in.
	AWSSSOLockClass int32 = 0x57415753 // ASCII "WAWS"
	// AWSSSOCredentialLockClass is one AWS SSO credential's renewal
	// single-flight: obj = the namespace and the credential's secret name. One
	// of the two classes several keys of which may be held at once (manyKeys),
	// taken in ascending Obj (the whole-person erase takes every credential's).
	AWSSSOCredentialLockClass int32 = 0x57415343 // ASCII "WASC"
	// ADOSignInLockClass is the Entra sign-in refresh single-flight (Azure
	// DevOps and Azure AI Foundry): obj = person and provider row.
	ADOSignInLockClass int32 = 0x5741444F // ASCII "WADO"
	// GatewayAudienceLockClass serializes every writer of a gateway identity
	// audience (a model provider save with identity, an organisation MCP server
	// save with an audience) across its audience check and write: the two
	// live in two tables, so no row lock spans them.
	GatewayAudienceLockClass int32 = 0x57474155 // ASCII "WGAU"
	// ComponentKeyLockClass serializes organisation MCP server saves across
	// their server-key check and write, so two names that give one key cannot
	// both be saved.
	ComponentKeyLockClass int32 = 0x57434B59 // ASCII "WCKY"
	// SiteConfigLockClass serializes the read-modify-write writers of the one
	// site-config document.
	SiteConfigLockClass int32 = 0x57534346 // ASCII "WSCF"
	// CapEnforcementLockClass serializes writers of the capability-enforcement
	// document.
	CapEnforcementLockClass int32 = 0x57434150 // ASCII "WCAP"
	// AuditSweepLockClass admits one audit-chain verify sweep at a time. It is
	// taken last and only ever tried, never waited for.
	AuditSweepLockClass int32 = 0x57415357 // ASCII "WASW"
	// AuditCheckpointLockClass admits one audit checkpoint signer at a time
	// across replicas. It is only ever tried, never waited for, and the signer
	// holds no other lock.
	AuditCheckpointLockClass int32 = 0x5741434B // ASCII "WACK"
	// RunStartLockClass fences one run's command starts against the writes that
	// end it: a start holds it from its last read of the run until the runner
	// has started the command, and each terminal or kept-mark writer holds it
	// around its state write alone. obj = the run id. Taken last, under any
	// other lock, and nothing is taken while it is held; a bulk writer takes
	// several keys at once, in ascending Obj.
	RunStartLockClass int32 = 0x57525354 // ASCII "WRST"
)

// LockOrder is the one documented order. A lock may be taken while holding
// others only if its class appears LATER in this list than every class already
// held (the same key again is re-entrant and always allowed).
//
//	a take over request's rows, then run operation, then the Azure DevOps run-token mint/revoke, then the AWS
//	SSO person lock, then the AWS SSO credential locks (in ascending Obj), then
//	the Azure DevOps sign-in refresh (the order the credential erase takes
//	them), then the gateway audience lock (held around a provider save's
//	document lock and a component save's key and row locks), then the
//	organisation MCP server key lock (held around a component save's row
//	lock), then the document locks, then the audit sweep, and the audit
//	checkpoint signer, then a run's start lock last.
var LockOrder = []int32{
	TakeoverLockClass,
	RunOpLockClass,
	ADORunTokenLockClass,
	AWSSSOLockClass,
	AWSSSOCredentialLockClass,
	ADOSignInLockClass,
	GatewayAudienceLockClass,
	ComponentKeyLockClass,
	SiteConfigLockClass,
	CapEnforcementLockClass,
	AuditSweepLockClass,
	AuditCheckpointLockClass,
	RunStartLockClass,
}

// Lock failures. A refusal (ErrLockBusy, ErrLockNoCapacity, ErrLockUnavailable)
// means the guarded work did not run and may be retried; ErrLockOrder is a
// programming error.
var (
	// ErrLockBusy: the lock is held elsewhere and the wait budget ran out (or,
	// for TryLock's caller, ok is false and this is not returned).
	ErrLockBusy = errors.New("db: the lock is held elsewhere")
	// ErrLockNoCapacity: every connection the lock pool may hold is in use.
	ErrLockNoCapacity = errors.New("db: the lock pool has no free connection")
	// ErrLockUnavailable: the database could not be asked.
	ErrLockUnavailable = errors.New("db: the lock could not be taken")
	// ErrLockOrder: a lock was taken out of LockOrder.
	ErrLockOrder = errors.New("db: lock taken out of order")
	// ErrLockLost is the cause of the context a hold hands out, once the
	// connection holding the lock is gone.
	ErrLockLost = errors.New("db: the lock was lost with its connection")
)

// LockRefused reports whether err is a refusal the caller answers with a
// retry rather than a fault of its own.
func LockRefused(err error) bool {
	return errors.Is(err, ErrLockBusy) || errors.Is(err, ErrLockNoCapacity) || errors.Is(err, ErrLockUnavailable)
}

// LockWait is the TOTAL budget a blocking lock waits before it refuses.
// Generous: a refresh holder's own worst case is two token calls and a retry
// delay, about 21 seconds, and a caller whose token already expired has
// nothing else to do but wait for it.
var LockWait = 30 * time.Second

// LockPoolMaxConns bounds the connections one process holds for locks at once;
// a lock beyond it waits LockPoolAcquireWait and is then refused. Nested locks
// share their caller's connection, so this bounds concurrent guarded
// operations, not locks. Set once at boot from WARDYN_LOCK_POOL_MAX_CONNS, before the first LockerFor; default 8.
// A run's start lock on the fence path takes no slot (LockFenceConns).
var LockPoolMaxConns = 8

// LockPoolAcquireWait bounds the wait for one of the LockPoolMaxConns slots.
var LockPoolAcquireWait = 2 * time.Second

// LockWatchInterval is how often a hold checks that its connection still holds
// every lock it is meant to.
var LockWatchInterval = time.Second

// lockTimeoutMargin is how far a lock statement's context outlives the
// server-side lock_timeout it carries.
const lockTimeoutMargin = 2 * time.Second

// LockKey names one lock: its class (one of the *LockClass constants) and the
// object it guards, folded to 32 bits.
type LockKey struct{ Class, Obj int32 }

// NewLockKey keys class to parts, which are joined unambiguously and folded
// with crc32. A collision is harmless: it only serializes two unrelated
// objects. No parts is the class's single document lock.
func NewLockKey(class int32, parts ...string) LockKey {
	if len(parts) == 0 {
		return LockKey{Class: class}
	}
	return LockKey{Class: class, Obj: int32(crc32.ChecksumIEEE([]byte(strings.Join(parts, "\x00"))))}
}

func (k LockKey) String() string { return fmt.Sprintf("(%#x,%d)", uint32(k.Class), k.Obj) }

// Locker takes the ordered locks. PG-backed lockers serialize across replicas;
// the local one serializes within a process (a store with no database).
type Locker interface {
	// Lock waits up to wait for k. The returned context is ctx's, carrying the
	// hold, and is cancelled when the lock is lost or released; the guarded
	// work must use it.
	Lock(ctx context.Context, k LockKey, wait time.Duration) (context.Context, func(), error)
	// TryLock takes k only if it is free: ok is false, with a nil error, when
	// it is held elsewhere.
	TryLock(ctx context.Context, k LockKey) (context.Context, func(), bool, error)
}

func lockRank(class int32) int { return slices.Index(LockOrder, class) }

// holds is the set of locks a context carries. Immutable: nesting makes a new
// one, so goroutines sharing a parent context never see each other's holds.
type holds struct {
	keys []LockKey
	acqs []*acq    // each key's acquisition, parallel to keys; nil for the local locker's
	conn *lockConn // nil for the local locker
}

// acq is the lifetime of one acquisition. Its holder ends it at release, so a context that outlives the release
// cannot pass for the hold: not as a re-entry, and not as proof of the key to LockHeld, even when the same
// session has taken the key again since.
type acq struct{ ended atomic.Bool }

// live is h without the keys their holders released: h itself when none was, nil when none is left.
func (h *holds) live() *holds {
	if h == nil || !h.released() {
		return h
	}
	out := &holds{conn: h.conn}
	for i, a := range h.acqs {
		if !a.ended.Load() {
			out.keys, out.acqs = append(out.keys, h.keys[i]), append(out.acqs, a)
		}
	}
	if len(out.keys) == 0 {
		return nil
	}
	return out
}

// released reports whether any key h carries was released by its holder.
func (h *holds) released() bool {
	return slices.ContainsFunc(h.acqs, func(a *acq) bool { return a.ended.Load() })
}

type holdsKey struct{}

func heldFrom(ctx context.Context) *holds {
	h, _ := ctx.Value(holdsKey{}).(*holds)
	return h
}

// HeldLocks lists the locks ctx carries, outermost first (tests, diagnostics).
func HeldLocks(ctx context.Context) []LockKey {
	if h := heldFrom(ctx); h != nil {
		return slices.Clone(h.keys)
	}
	return nil
}

// checkLockOrder reports whether k may be taken while held is held:
// reentrant=true means k is already held (nothing more to take).
func checkLockOrder(held []LockKey, k LockKey) (reentrant bool, err error) {
	if slices.Contains(held, k) {
		return true, nil
	}
	rank := lockRank(k.Class)
	if rank < 0 {
		return false, fmt.Errorf("%w: class %#x is not in LockOrder", ErrLockOrder, uint32(k.Class))
	}
	for _, h := range held {
		r := lockRank(h.Class)
		if r > rank || r == rank && (!manyKeys(k.Class) || h.Obj >= k.Obj) {
			return false, fmt.Errorf("%w: %v taken while holding %v", ErrLockOrder, k, h)
		}
	}
	return false, nil
}

// manyKeys reports whether several keys of class may be held at once (in
// ascending Obj).
func manyKeys(class int32) bool {
	return class == AWSSSOCredentialLockClass || class == RunStartLockClass
}

func withHolds(ctx context.Context, h *holds) context.Context {
	return context.WithValue(ctx, holdsKey{}, h)
}

// WithoutCancelUnlessLost is ctx's values with none of its cancellation but
// one: the loss of a Postgres lock ctx holds, which ends it with ErrLockLost as
// its cause even when ctx ended first and so can no longer show the loss. Work
// that must outlive its caller's deadline, yet never act once another replica
// may hold the lock, runs on it. A ctx holding no lock, or only local ones
// (which cannot be lost), gets plain context.WithoutCancel. release frees it.
func WithoutCancelUnlessLost(ctx context.Context) (_ context.Context, release context.CancelFunc) {
	out, cancel := context.WithCancelCause(context.WithoutCancel(ctx))
	h := heldFrom(ctx)
	if h == nil || h.conn == nil {
		return out, func() { cancel(context.Canceled) }
	}
	lost := h.conn.lost
	if lost.Err() != nil {
		// AfterFunc on a done context runs in a new goroutine: end it here, so
		// it is never handed back live over a lost lock.
		cancel(context.Cause(lost))
		return out, func() { cancel(context.Canceled) }
	}
	stop := context.AfterFunc(lost, func() { cancel(context.Cause(lost)) })
	return out, func() { stop(); cancel(context.Canceled) }
}

// LockHoldLimit is how long a run's lock may be held before the watchdog logs and counts the hold
// (LongLockHolds). It is past the longest hold the daemon is built to take: a dedicated end hold
// (3 min), a macOS VM's stop on top of it (90 s), and a pass back still running past both (up to
// 2 min). The watchdog never frees a hold or cancels its work: every call a holder makes has a bound
// of its own, so a hold past this limit is a call without one, and freeing the lock under it would
// let a second holder act while the first one's work may still land. A variable only so a test can
// shorten it.
var LockHoldLimit = 10 * time.Minute

// longLockHolds counts the holds of a run's lock that ran past LockHoldLimit.
var longLockHolds atomic.Uint64

// LongLockHolds is how many holds of a run's lock have run past LockHoldLimit since the process
// started (the /metrics series wardyn_lock_holds_over_limit_total).
func LongLockHolds() uint64 { return longLockHolds.Load() }

// watchHold starts the watchdog on a new hold of k and returns its stop, which the hold's release
// calls. Only a run's lock is watched: a holder keeps it across many runtime and store calls. A
// start keeps the run's start lock (RunStartLockClass) across its last read of the run and one
// runtime call, each cut at a bound that also ends the hold, so that lock is not watched.
// Past LockHoldLimit the watchdog counts the hold once and logs it with the functions that took it;
// at release it logs how long such a hold lasted. It frees nothing and cancels nothing.
func watchHold(k LockKey) (stop func()) {
	if k.Class != RunOpLockClass {
		return func() {}
	}
	start, limit := time.Now(), LockHoldLimit
	pcs := make([]uintptr, 12)
	pcs = pcs[:runtime.Callers(3, pcs)]
	var over atomic.Bool
	t := time.AfterFunc(limit, func() {
		over.Store(true)
		longLockHolds.Add(1)
		slog.Warn("db: a run's lock has been held past its limit; the watchdog does not free it, and the holder keeps it until its work returns",
			slog.String("lock", k.String()), slog.Duration("limit", limit), slog.String("taken_by", callerNames(pcs)))
	})
	return func() {
		if !t.Stop() && over.Load() {
			slog.Warn("db: a run's lock held past its limit was released",
				slog.String("lock", k.String()), slog.Duration("held", time.Since(start)))
		}
	}
}

// callerNames is pcs as "fn <- fn <- ...", innermost first, without the runtime's own frames.
func callerNames(pcs []uintptr) string {
	var names []string
	frames := runtime.CallersFrames(pcs)
	for {
		f, more := frames.Next()
		if f.Function != "" && !strings.HasPrefix(f.Function, "runtime.") {
			names = append(names, f.Function)
		}
		if !more {
			return strings.Join(names, " <- ")
		}
	}
}

// PGLocker is the Postgres-backed Locker.
type PGLocker struct {
	cfg   *pgx.ConnConfig
	sem   chan struct{}
	fence fenceSet // run start locks (locks_fence.go)
}

var pgLockers sync.Map // *pgxpool.Pool -> *PGLocker

// LockerFor returns the process's one PGLocker for pool, created on first use
// from the pool's own connection settings. Every store.PG over one pool shares
// it, so LockPoolMaxConns bounds the process, not each copy of the store.
func LockerFor(pool *pgxpool.Pool) *PGLocker {
	if l, ok := pgLockers.Load(pool); ok {
		return l.(*PGLocker)
	}
	l, _ := pgLockers.LoadOrStore(pool, NewPGLocker(pool, LockPoolMaxConns))
	return l.(*PGLocker)
}

// NewPGLocker is a locker of its own with size connection slots (tests).
func NewPGLocker(pool *pgxpool.Pool, size int) *PGLocker {
	l := &PGLocker{cfg: lockConnConfig(pool.Config().ConnConfig), sem: make(chan struct{}, size)}
	l.fence.cfg = l.cfg
	return l
}

// Keepalives on a lock connection free a session lock whose holder vanished without closing its socket
// (a lost host, a partition) in about a minute, not after the operating system's default of about 2 hours
// 11 minutes. The server gives up on a silent client after 30 s idle and 3 probes 10 s apart, and at 60 s
// once data it sent stays unacknowledged (tcp_user_timeout, PostgreSQL 12 and later): the lock is free on
// the server within about 60 s. They need a dead peer: a slow but live holder or server still acknowledges
// at the TCP layer, so no lock is lost to slowness. The old holder learns of the loss first, within about
// 4 s: its watcher's check (watch) has a 3 s deadline every LockWatchInterval, and ends the hold's
// context with ErrLockLost. The client's dialer probes on the server's schedule too.
var lockKeepalives = []struct{ name, value string }{
	{"tcp_keepalives_idle", "30"}, {"tcp_keepalives_interval", "10"}, {"tcp_keepalives_count", "3"}, {"tcp_user_timeout", "60000"},
}

// lockConnConfig is the pool's connection settings with the client's TCP keepalives on lockKeepalives'
// schedule; the pool's own settings are left as they are.
func lockConnConfig(pool *pgx.ConnConfig) *pgx.ConnConfig {
	cfg := pool.Copy()
	dialer := &net.Dialer{Timeout: cfg.ConnectTimeout, KeepAliveConfig: net.KeepAliveConfig{
		Enable: true, Idle: 30 * time.Second, Interval: 10 * time.Second, Count: 3,
	}}
	cfg.DialFunc = dialer.DialContext
	return cfg
}

// setLockKeepalives sets lockKeepalives on a new lock connection, each by its own SET after connect rather
// than in the startup packet, where a parameter the server does not know fails the connection. A setting
// the server refuses (a managed service, an older release) is logged once per process and skipped: it
// never fails the lock or boot.
func setLockKeepalives(ctx context.Context, exec func(context.Context, string) error) {
	for _, p := range lockKeepalives {
		if err := exec(ctx, "SET "+p.name+" = "+p.value); err != nil {
			if _, warned := keepaliveRefused.LoadOrStore(p.name, true); !warned {
				slog.WarnContext(ctx, "db: the server refused a lock connection's keepalive setting; a lost holder's lock may outlive it longer",
					slog.String("setting", p.name), slog.Any("err", err))
			}
		}
	}
}

var keepaliveRefused sync.Map // setting name -> true, once logged

// lockConn is one dedicated connection and the locks it holds.
type lockConn struct {
	mu     sync.Mutex // serializes statements; the watcher only ever tries it
	conn   *pgx.Conn
	keys   []LockKey
	gate   keyGate // the nested keys taken on this connection, one holder each (nestDedicated)
	closed bool
	// lost ends, with ErrLockLost as its cause, once the watcher finds the
	// session no longer holds what it took. A release never ends it.
	lost context.Context
	lose context.CancelCauseFunc
	// fence: a shared connection of the fence path, whose statements are stmts and whose watcher starts once.
	fence     bool
	stmts     fenceStmts
	watchOnce sync.Once
}

// keyGate admits one holder of a key at a time within the process: a session's advisory lock is re-entrant, so the
// session cannot tell two holders of one key apart.
type keyGate struct {
	mu sync.Mutex
	m  map[LockKey]*gateEntry
}

// gateEntry is one key's turn in the gate: ch holds the holder's token, and refs counts the takes waiting for it or
// holding it, so the entry is dropped when the last one leaves.
type gateEntry struct {
	ch   chan struct{}
	refs int
}

// enter waits for k's turn until deadline (not at all for try), honouring ctx. ok is false, with a nil error, for a
// try that found k held in this process.
func (g *keyGate) enter(ctx context.Context, k LockKey, deadline time.Time, try bool) (_ *gateEntry, ok bool, _ error) {
	g.mu.Lock()
	if g.m == nil {
		g.m = map[LockKey]*gateEntry{}
	}
	e := g.m[k]
	if e == nil {
		e = &gateEntry{ch: make(chan struct{}, 1)}
		g.m[k] = e
	}
	e.refs++
	g.mu.Unlock()
	if try {
		select {
		case e.ch <- struct{}{}:
			return e, true, nil
		default:
			g.leave(k, e, false)
			return nil, false, nil
		}
	}
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case e.ch <- struct{}{}:
		return e, true, nil
	case <-timer.C:
		g.leave(k, e, false)
		return nil, false, fmt.Errorf("%w: %v", ErrLockBusy, k)
	case <-ctx.Done():
		g.leave(k, e, false)
		return nil, false, fmt.Errorf("%w: waiting for %v: %w", ErrLockBusy, k, ctx.Err())
	}
}

// leave gives k's turn back (when held) and drops the entry once no take waits for it or holds it.
func (g *keyGate) leave(k LockKey, e *gateEntry, held bool) {
	if held {
		<-e.ch
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if e.refs--; e.refs == 0 {
		delete(g.m, k)
	}
}

func (c *lockConn) close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	c.closed = true
	if c.conn == nil { // a test's fake fence connection
		return
	}
	bg, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	// Unlock first so the lock is free the moment the call returns, not when
	// the server notices the socket is gone.
	c.conn.Exec(bg, `SELECT pg_advisory_unlock_all()`) //nolint:errcheck // best-effort; closing the session drops them anyway
	c.conn.Close(bg)                                   //nolint:errcheck // best-effort
}

// lockUntil takes mu, giving up when ctx ends; it reports whether mu is held.
func (c *lockConn) lockUntil(ctx context.Context) bool {
	t := time.NewTicker(10 * time.Millisecond)
	defer t.Stop()
	for !c.mu.TryLock() {
		select {
		case <-ctx.Done():
			return false
		case <-t.C:
		}
	}
	return true
}

func (c *lockConn) isClosed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closed
}

// take runs the lock statement on the connection, mu held by the caller.
func (c *lockConn) take(ctx context.Context, k LockKey, try bool, wait time.Duration) (bool, error) {
	if try {
		var got bool
		if err := c.conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1, $2)`, k.Class, k.Obj).Scan(&got); err != nil {
			return false, fmt.Errorf("%w: %w", ErrLockUnavailable, err)
		}
		return got, nil
	}
	// SET takes no bind parameters; the value is an integer derived from wait.
	if _, err := c.conn.Exec(ctx, fmt.Sprintf(`SET lock_timeout = '%dms'`, max(wait.Milliseconds(), 1))); err != nil {
		return false, fmt.Errorf("%w: set lock timeout: %w", ErrLockUnavailable, err)
	}
	if _, err := c.conn.Exec(ctx, `SELECT pg_advisory_lock($1, $2)`, k.Class, k.Obj); err != nil {
		var pe interface{ SQLState() string }
		switch {
		case errors.As(err, &pe) && pe.SQLState() == "55P03": // lock_not_available: lock_timeout fired
			return false, fmt.Errorf("%w: %v", ErrLockBusy, k)
		case ctx.Err() != nil:
			return false, fmt.Errorf("%w: waiting for %v: %w", ErrLockBusy, k, ctx.Err())
		}
		return false, fmt.Errorf("%w: %w", ErrLockUnavailable, err)
	}
	return true, nil
}

// errKeyNotHeld is verify's answer when its query ran and a key was not among the session's locks.
var errKeyNotHeld = errors.New("session no longer holds")

// verify reports whether the session still holds every one of keys.
func (c *lockConn) verify(ctx context.Context, keys []LockKey) error {
	rows, err := c.conn.Query(ctx, `SELECT classid::bigint, objid::bigint FROM pg_locks
		WHERE locktype = 'advisory' AND pid = pg_backend_pid() AND objsubid = 2 AND granted`)
	if err != nil {
		return err
	}
	type pair struct{ class, obj int64 }
	got, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (pair, error) {
		var p pair
		return p, r.Scan(&p.class, &p.obj)
	})
	if err != nil {
		return err
	}
	for _, k := range keys {
		if !slices.Contains(got, pair{int64(uint32(k.Class)), int64(uint32(k.Obj))}) {
			return fmt.Errorf("%w %v", errKeyNotHeld, k)
		}
	}
	return nil
}

// LockHeld asks the database, on the hold's own connection, whether every lock
// ctx carries is still held: nil only when it is, ErrLockLost when it is not
// or the session cannot be asked. It answers whether or not ctx has ended, and
// that is its use: a hold's context ended first by its parent keeps that cause
// for good, so a lock lost afterwards never shows in it. Work that must not
// act once another replica may hold the lock asks here immediately before and
// after acting. A session-level lock lost with its session is never held by
// that session again, so a nil after acting means the lock was held
// throughout. A local hold cannot be lost and is always held.
func LockHeld(ctx context.Context) error {
	h := heldFrom(ctx)
	if h == nil {
		return fmt.Errorf("%w: the context carries no lock", ErrLockLost)
	}
	if h.conn == nil {
		return nil
	}
	if h.released() {
		return fmt.Errorf("%w: the hold was released", ErrLockLost)
	}
	c := h.conn
	if c.fence {
		return c.fenceHeld(h.keys)
	}
	// The wait for the connection shares the verify query's deadline, taken
	// from a context that ignores cancellation: a nested lock waiting on this
	// connection holds mu for its whole budget, and a caller must not wait that
	// long to hear the answer. A busy connection reads as lost (fail closed).
	qctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*LockWatchInterval+time.Second)
	defer cancel()
	if !c.lockUntil(qctx) {
		return fmt.Errorf("%w: the lock's connection is busy", ErrLockLost)
	}
	defer c.mu.Unlock()
	if c.closed {
		return fmt.Errorf("%w: the hold was released", ErrLockLost)
	}
	if err := c.verify(qctx, h.keys); err != nil {
		return fmt.Errorf("%w: %w", ErrLockLost, err)
	}
	return nil
}

func (l *PGLocker) Lock(ctx context.Context, k LockKey, wait time.Duration) (context.Context, func(), error) {
	lctx, release, _, err := l.lock(ctx, k, wait, false, false)
	return lctx, release, err
}

func (l *PGLocker) TryLock(ctx context.Context, k LockKey) (context.Context, func(), bool, error) {
	return l.lock(ctx, k, 0, true, false)
}

// LockQueued is Lock for a writer that ends a run: it queues in Postgres (a blocking pg_advisory_lock on its own
// connection, or nested on ctx's hold), never the fence's try-and-poll, so a stream of starts cannot starve it.
// A Locker without a queued path takes k with Lock.
func LockQueued(ctx context.Context, l Locker, k LockKey, wait time.Duration) (context.Context, func(), error) {
	if q, ok := l.(interface {
		LockQueued(context.Context, LockKey, time.Duration) (context.Context, func(), error)
	}); ok {
		return q.LockQueued(ctx, k, wait)
	}
	return l.Lock(ctx, k, wait)
}

// LockQueued is the dialled path for k even when k is a run's start lock: with a live hold on ctx it nests on that
// hold's connection (the fence path on a fence hold, as Lock), otherwise it takes a LockPoolMaxConns slot, dials a
// connection and waits in Postgres's queue for k. A queued writer is ahead of every later try of k, so it gets k at
// the next release.
func (l *PGLocker) LockQueued(ctx context.Context, k LockKey, wait time.Duration) (context.Context, func(), error) {
	lctx, release, _, err := l.lock(ctx, k, wait, false, true)
	return lctx, release, err
}

// lock takes k: nested on ctx's live hold, on the fence path for a run's start lock that is not queued, or on a
// connection of its own.
func (l *PGLocker) lock(ctx context.Context, k LockKey, wait time.Duration, try, queued bool) (context.Context, func(), bool, error) {
	if h := heldFrom(ctx).live(); h != nil && h.conn != nil && !h.conn.isClosed() {
		return l.nest(ctx, h, k, wait, try)
	}
	// A hold whose connection is gone, or the local locker's, is not a hold
	// of this locker: start from nothing.
	if _, err := checkLockOrder(nil, k); err != nil {
		return ctx, nil, false, err
	}
	if k.Class == RunStartLockClass && !queued {
		return l.fence.take(ctx, k, wait, try)
	}

	acquire := time.NewTimer(LockPoolAcquireWait)
	defer acquire.Stop()
	select {
	case l.sem <- struct{}{}:
	case <-acquire.C:
		return ctx, nil, false, fmt.Errorf("%w (%d in use)", ErrLockNoCapacity, cap(l.sem))
	case <-ctx.Done():
		return ctx, nil, false, fmt.Errorf("%w: waiting for a lock connection: %w", ErrLockUnavailable, ctx.Err())
	}
	free := func() { <-l.sem }

	budget := wait
	if try || budget <= 0 {
		budget = 10 * time.Second
	}
	// The context outlives lock_timeout by a margin, so the server's own
	// refusal (a healthy connection) is what ends a wait, not a cancelled
	// statement.
	dctx, cancel := context.WithTimeout(ctx, budget+lockTimeoutMargin)
	defer cancel()
	conn, err := pgx.ConnectConfig(dctx, l.cfg)
	if err != nil {
		free()
		return ctx, nil, false, fmt.Errorf("%w: connect: %w", ErrLockUnavailable, err)
	}
	setLockKeepalives(dctx, func(ctx context.Context, sql string) error { _, err := conn.Exec(ctx, sql); return err })
	lc := &lockConn{conn: conn}
	lc.lost, lc.lose = context.WithCancelCause(context.Background())
	lc.mu.Lock()
	got, err := lc.take(dctx, k, try, budget)
	if err == nil && got {
		lc.keys = []LockKey{k}
	}
	lc.mu.Unlock()
	if err != nil || !got {
		lc.close()
		free()
		return ctx, nil, false, err
	}

	a := &acq{}
	hctx, hcancel := context.WithCancelCause(withHolds(ctx, &holds{keys: []LockKey{k}, acqs: []*acq{a}, conn: lc}))
	stop := make(chan struct{})
	go lc.watch(hcancel, stop, LockWatchInterval)
	endWatch := watchHold(k)
	var once sync.Once
	release := func() {
		once.Do(func() {
			a.ended.Store(true)
			endWatch()
			close(stop)
			lc.close()
			free()
			hcancel(context.Canceled)
		})
	}
	return hctx, release, true, nil
}

// nest takes k on the caller's own connection. On a fence hold only a further start lock may be taken, on the fence
// path; any other class is out of order.
func (l *PGLocker) nest(ctx context.Context, h *holds, k LockKey, wait time.Duration, try bool) (context.Context, func(), bool, error) {
	if h.conn.fence && k.Class != RunStartLockClass {
		return ctx, nil, false, fmt.Errorf("%w: %v taken while holding a run's start lock", ErrLockOrder, k)
	}
	reentrant, err := checkLockOrder(h.keys, k)
	if err != nil {
		return ctx, nil, false, err
	}
	if reentrant {
		return ctx, func() {}, true, nil
	}
	if h.conn.fence {
		return l.fence.nest(ctx, h, k, wait, try)
	}
	return l.nestDedicated(ctx, h, k, wait, try)
}

// nestDedicated takes k on h's dedicated connection. A session's advisory lock is re-entrant, so the connection's
// gate admits one acquisition of k at a time until its release: a sibling that shares the parent's context waits
// for it, or is refused, as it would on another session. The returned context ends at release.
func (l *PGLocker) nestDedicated(ctx context.Context, h *holds, k LockKey, wait time.Duration, try bool) (context.Context, func(), bool, error) {
	budget := wait
	if try || budget <= 0 {
		budget = 10 * time.Second
	}
	lc := h.conn
	deadline := time.Now().Add(budget)
	e, ok, err := lc.gate.enter(ctx, k, deadline, try)
	if err != nil || !ok {
		return ctx, nil, false, err
	}
	left := max(time.Until(deadline), time.Millisecond)
	sctx, cancel := context.WithTimeout(ctx, left+lockTimeoutMargin)
	defer cancel()
	lc.mu.Lock()
	defer lc.mu.Unlock()
	if lc.closed {
		lc.gate.leave(k, e, true)
		return ctx, nil, false, fmt.Errorf("%w: the enclosing lock was released or lost", ErrLockUnavailable)
	}
	got, err := lc.take(sctx, k, try, left)
	if err != nil || !got {
		// A statement that failed for any reason but the wait means the
		// session is suspect; the watcher confirms and cancels.
		lc.gate.leave(k, e, true)
		return ctx, nil, false, err
	}
	lc.keys = append(lc.keys, k)
	a := &acq{}
	nctx, ncancel := context.WithCancelCause(withHolds(ctx, &holds{
		keys: append(slices.Clone(h.keys), k), acqs: append(slices.Clone(h.acqs), a), conn: lc,
	}))
	var once sync.Once
	release := func() {
		once.Do(func() {
			a.ended.Store(true)
			lc.release(k)
			lc.gate.leave(k, e, true)
			ncancel(context.Canceled)
		})
	}
	return nctx, release, true, nil
}

// release unlocks the nested k and drops it from the keys the watcher verifies.
func (c *lockConn) release(k LockKey) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	bg, bcancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer bcancel()
	c.conn.Exec(bg, `SELECT pg_advisory_unlock($1, $2)`, k.Class, k.Obj) //nolint:errcheck // best-effort; the session ending drops it
	if i := slices.Index(c.keys, k); i >= 0 {
		c.keys = slices.Delete(c.keys, i, i+1)
	}
}

// watch cancels the hold's context, and ends c.lost, with ErrLockLost when the
// session stops holding what it took. A statement already in flight on the connection (a
// nested lock waiting) is skipped: its own error reports a dead session, and
// the next beat looks again.
func (c *lockConn) watch(cancel context.CancelCauseFunc, stop <-chan struct{}, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
		}
		if !c.mu.TryLock() {
			continue
		}
		if c.closed {
			c.mu.Unlock()
			return
		}
		wait := 2*every + time.Second
		if c.fence { // the bound of every statement on a shared fence connection
			wait = fenceStmtWait
		}
		bg, bcancel := context.WithTimeout(context.Background(), wait)
		err := c.verify(bg, c.keys)
		bcancel()
		c.mu.Unlock()
		if err != nil {
			lost := fmt.Errorf("%w: %w", ErrLockLost, err)
			c.lose(lost)
			cancel(lost)
			return
		}
	}
}

// LocalLocker is the in-process Locker for a store with no database: the same
// order, nesting and refusal rules, serializing within one process only.
type LocalLocker struct {
	mu sync.Mutex
	m  map[LockKey]*localEntry
}

type localEntry struct {
	ch   chan struct{}
	refs int
}

// NewLocalLocker returns an empty LocalLocker.
func NewLocalLocker() *LocalLocker { return &LocalLocker{m: map[LockKey]*localEntry{}} }

func (l *LocalLocker) entry(k LockKey) *localEntry {
	l.mu.Lock()
	defer l.mu.Unlock()
	e := l.m[k]
	if e == nil {
		e = &localEntry{ch: make(chan struct{}, 1)}
		l.m[k] = e
	}
	e.refs++
	return e
}

func (l *LocalLocker) drop(k LockKey, e *localEntry) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if e.refs--; e.refs == 0 {
		delete(l.m, k)
	}
}

func (l *LocalLocker) Lock(ctx context.Context, k LockKey, wait time.Duration) (context.Context, func(), error) {
	lctx, release, _, err := l.lock(ctx, k, wait, false)
	return lctx, release, err
}

func (l *LocalLocker) TryLock(ctx context.Context, k LockKey) (context.Context, func(), bool, error) {
	return l.lock(ctx, k, 0, true)
}

func (l *LocalLocker) lock(ctx context.Context, k LockKey, wait time.Duration, try bool) (context.Context, func(), bool, error) {
	var held []LockKey
	if h := heldFrom(ctx); h != nil && h.conn == nil {
		held = h.keys
	}
	reentrant, err := checkLockOrder(held, k)
	if err != nil {
		return ctx, nil, false, err
	}
	if reentrant {
		return ctx, func() {}, true, nil
	}
	e := l.entry(k)
	if try {
		select {
		case e.ch <- struct{}{}:
		default:
			l.drop(k, e)
			return ctx, nil, false, nil
		}
	} else {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case e.ch <- struct{}{}:
		case <-timer.C:
			l.drop(k, e)
			return ctx, nil, false, fmt.Errorf("%w: %v", ErrLockBusy, k)
		case <-ctx.Done():
			l.drop(k, e)
			return ctx, nil, false, fmt.Errorf("%w: waiting for %v: %w", ErrLockBusy, k, ctx.Err())
		}
	}
	// Cancelled at release, as the PG locker's is: a caller that keeps using
	// the context after unlocking must fail here, in a test, as it would there.
	hctx, hcancel := context.WithCancelCause(withHolds(ctx, &holds{keys: append(slices.Clone(held), k)}))
	endWatch := watchHold(k)
	var once sync.Once
	release := func() {
		once.Do(func() {
			endWatch()
			<-e.ch
			l.drop(k, e)
			hcancel(context.Canceled)
		})
	}
	return hctx, release, true, nil
}
