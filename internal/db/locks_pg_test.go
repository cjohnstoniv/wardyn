// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package db

// The PG-backed Locker against a real server: nothing in Go models a
// session-level lock, a lost connection or a full pool. Two pools are two
// unrelated sessions, i.e. two replicas.
//
// Guarded by WARDYN_TEST_PG: skipped cleanly when unset, must PASS when set.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func twoReplicas(t *testing.T) (*PGLocker, *PGLocker, *pgxpool.Pool) {
	t.Helper()
	a, b := pgPool(t), pgPool(t)
	return NewPGLocker(a, 4), NewPGLocker(b, 4), b
}

func TestPGLocker_SerializesAcrossReplicas(t *testing.T) {
	a, b, _ := twoReplicas(t)
	requireSerializes(t, a, b)
}

func TestPGLocker_EveryDocumentedNestingIsOrdered(t *testing.T) {
	a, _, _ := twoReplicas(t)
	requireOrderEnforced(t, a)
}

func TestPGLocker_ReleaseEndsTheContext(t *testing.T) {
	a, _, _ := twoReplicas(t)
	requireReleaseEndsTheContext(t, a)
}

func TestPGLocker_NestingSemantics(t *testing.T) {
	a, _, _ := twoReplicas(t)
	requireNestingSemantics(t, a)
}

func TestPGLocker_CredentialKeysAscend(t *testing.T) {
	a, _, _ := twoReplicas(t)
	requireKeysAscend(t, a, AWSSSOCredentialLockClass)
	requireKeysAscend(t, a, RunStartLockClass)
}

// A nested lock reuses its caller's connection: with ONE slot, a hold that
// nests three more locks still fits, and a second outer hold does not.
func TestPGLocker_NestedLocksShareTheCallersConnection(t *testing.T) {
	pool := pgPool(t)
	l := NewPGLocker(pool, 1)
	ctx := context.Background()
	old := LockPoolAcquireWait
	LockPoolAcquireWait = 100 * time.Millisecond
	t.Cleanup(func() { LockPoolAcquireWait = old })

	octx, release, err := l.Lock(ctx, testKey(t, RunOpLockClass), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	cur := octx
	for _, class := range []int32{AWSSSOLockClass, ADOSignInLockClass, SiteConfigLockClass} {
		nctx, nrelease, err := l.Lock(cur, testKey(t, class), time.Second)
		if err != nil {
			t.Fatalf("nested lock %#x on a one-connection pool: %v", uint32(class), err)
		}
		defer nrelease()
		cur = nctx
	}
	if _, _, err := l.Lock(ctx, testKey(t, CapEnforcementLockClass), time.Second); !errors.Is(err, ErrLockNoCapacity) {
		t.Errorf("a second outer hold on a full pool = %v, want ErrLockNoCapacity", err)
	}
}

// Pool exhaustion refuses rather than proceeding unlocked: the refused caller
// holds nothing, and the key it asked for is not taken.
func TestPGLocker_ExhaustedPoolRefusesAndTakesNothing(t *testing.T) {
	pool := pgPool(t)
	l := NewPGLocker(pool, 1)
	old := LockPoolAcquireWait
	LockPoolAcquireWait = 100 * time.Millisecond
	t.Cleanup(func() { LockPoolAcquireWait = old })
	ctx := context.Background()

	_, release, err := l.Lock(ctx, testKey(t, RunOpLockClass), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	want := NewLockKey(AWSSSOLockClass, t.Name(), "wanted")
	if _, rel, err := l.Lock(ctx, want, time.Second); !errors.Is(err, ErrLockNoCapacity) {
		if err == nil {
			rel()
		}
		t.Fatalf("Lock on an exhausted pool = %v, want ErrLockNoCapacity", err)
	}
	if _, rel, ok, err := l.TryLock(ctx, want); !errors.Is(err, ErrLockNoCapacity) || ok {
		if ok {
			rel()
		}
		t.Fatalf("TryLock on an exhausted pool = ok %v, err %v, want ErrLockNoCapacity", ok, err)
	}
	release()
	// The slot is free again, and the key was never held.
	other := NewPGLocker(pool, 1)
	_, rel, ok, err := other.TryLock(ctx, want)
	if err != nil || !ok {
		t.Fatalf("the refused key was left held: ok %v, err %v", ok, err)
	}
	rel()
}

// A lock lost with its connection (a failover, an operator's
// pg_terminate_backend) cancels the context the guarded work holds, with
// ErrLockLost as the cause.
func TestPGLocker_LostConnectionCancelsTheGuardedContext(t *testing.T) {
	pool := pgPool(t)
	l := NewPGLocker(pool, 2)
	old := LockWatchInterval
	LockWatchInterval = 20 * time.Millisecond
	t.Cleanup(func() { LockWatchInterval = old })
	ctx := context.Background()
	k := testKey(t, AWSSSOLockClass)

	hctx, release, err := l.Lock(ctx, k, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	// A nested lock is verified too.
	nctx, nrelease, err := l.Lock(hctx, testKey(t, SiteConfigLockClass), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer nrelease()

	var killed int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM (
		SELECT pg_terminate_backend(pid) FROM pg_locks
		WHERE locktype = 'advisory' AND objsubid = 2 AND classid::bigint = $1 AND objid::bigint = $2
		AND database = (SELECT oid FROM pg_database WHERE datname = current_database())) t`,
		int64(uint32(k.Class)), int64(uint32(k.Obj))).Scan(&killed); err != nil {
		t.Fatal(err)
	}
	if killed != 1 {
		t.Fatalf("terminated %d backends holding the lock, want 1", killed)
	}
	for _, c := range []context.Context{hctx, nctx} {
		select {
		case <-c.Done():
		case <-time.After(5 * time.Second):
			t.Fatal("the guarded context was not cancelled after the lock's connection was lost")
		}
		if cause := context.Cause(c); !errors.Is(cause, ErrLockLost) {
			t.Errorf("cause = %v, want ErrLockLost", cause)
		}
	}
	// The lock really is gone: another replica takes it.
	_, rel, ok, err := NewPGLocker(pool, 1).TryLock(ctx, k)
	if err != nil || !ok {
		t.Fatalf("a lost lock could not be taken by another session: ok %v, err %v", ok, err)
	}
	rel()
}

// LockHeld asks the session, not the context: a hold whose parent context ended
// first is still held, and reads as lost once its session is gone, though its
// context's cause stays context.Canceled for good.
func TestPGLocker_LockHeldAsksTheSessionNotTheContext(t *testing.T) {
	pool := pgPool(t)
	l := NewPGLocker(pool, 2)
	parent, cancel := context.WithCancel(context.Background())
	k := testKey(t, RunOpLockClass)
	hctx, release, err := l.Lock(parent, k, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	cancel()
	<-hctx.Done()
	if err := LockHeld(hctx); err != nil {
		t.Fatalf("a lock still held reads as lost once its parent context ended: %v", err)
	}
	if _, err := pool.Exec(context.Background(), `SELECT pg_terminate_backend(pid) FROM pg_locks
		WHERE locktype = 'advisory' AND objsubid = 2 AND classid::bigint = $1 AND objid::bigint = $2
		AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`,
		int64(uint32(k.Class)), int64(uint32(k.Obj))); err != nil {
		t.Fatal(err)
	}
	if err := LockHeld(hctx); !errors.Is(err, ErrLockLost) {
		t.Errorf("LockHeld after the session was terminated = %v, want ErrLockLost", err)
	}
	if cause := context.Cause(hctx); !errors.Is(cause, context.Canceled) {
		t.Errorf("cause = %v, want context.Canceled: the parent's cancellation fixed it first", cause)
	}
	if err := LockHeld(context.Background()); !errors.Is(err, ErrLockLost) {
		t.Errorf("LockHeld with no hold = %v, want ErrLockLost", err)
	}
}

// Releasing frees the lock at once, and a hold that is never lost never has its
// context cancelled by the watcher.
func TestPGLocker_ReleaseFreesTheLockAtOnce(t *testing.T) {
	a, b, _ := twoReplicas(t)
	ctx := context.Background()
	k := testKey(t, SiteConfigLockClass)
	hctx, release, err := a.Lock(ctx, k, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * LockWatchInterval / 2)
	if hctx.Err() != nil {
		t.Fatalf("a healthy hold's context ended: %v", context.Cause(hctx))
	}
	release()
	_, rel, ok, err := b.TryLock(ctx, k)
	if err != nil || !ok {
		t.Fatalf("the lock was not free the moment release returned: ok %v, err %v", ok, err)
	}
	rel()
}

// A nested lock waiting for a lock another session holds keeps the hold's
// connection busy for its whole budget; LockHeld must not wait that long.
func TestPGLocker_LockHeldIsBoundedWhileANestedLockWaits(t *testing.T) {
	a, b, _ := twoReplicas(t)
	ctx := context.Background()
	outer, nested := testKey(t, RunOpLockClass), testKey(t, SiteConfigLockClass)

	_, relB, ok, err := b.TryLock(ctx, nested)
	if err != nil || !ok {
		t.Fatalf("the other session could not take the nested key: ok %v, err %v", ok, err)
	}
	defer relB()
	hctx, release, err := a.Lock(ctx, outer, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer release()

	nestedDone := make(chan error, 1)
	go func() {
		_, nrel, err := a.Lock(hctx, nested, 10*time.Second)
		if err == nil {
			nrel()
		}
		nestedDone <- err
	}()
	time.Sleep(300 * time.Millisecond)

	start := time.Now()
	err = LockHeld(hctx)
	elapsed := time.Since(start)
	if !errors.Is(err, ErrLockLost) {
		t.Errorf("LockHeld while a nested lock waits = %v, want ErrLockLost", err)
	}
	if bound := 2*LockWatchInterval + 2*time.Second; elapsed > bound {
		t.Errorf("LockHeld took %v, want at most %v", elapsed, bound)
	}
	relB()
	if err := <-nestedDone; err != nil {
		t.Errorf("the nested lock, once the key was freed: %v", err)
	}
}

// Work derived to outlive its caller's deadline still stops when the lock is
// lost: the caller's context ended first, so its own cause never shows the
// loss, yet the derived one ends with ErrLockLost (#3480).
func TestPGLocker_LostConnectionEndsTheFencedContextAfterTheCallerEnded(t *testing.T) {
	pool := pgPool(t)
	l := NewPGLocker(pool, 2)
	old := LockWatchInterval
	LockWatchInterval = 20 * time.Millisecond
	t.Cleanup(func() { LockWatchInterval = old })
	ctx := context.Background()
	k := testKey(t, RunOpLockClass)

	hctx, release, err := l.Lock(ctx, k, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	caller, cancelCaller := context.WithCancel(hctx)
	fenced, frelease := WithoutCancelUnlessLost(caller)
	defer frelease()
	cancelCaller()
	if err := fenced.Err(); err != nil {
		t.Fatalf("the caller's cancel reached the fenced context: %v", err)
	}
	if _, err := pool.Exec(ctx, `SELECT pg_terminate_backend(pid) FROM pg_locks
		WHERE locktype = 'advisory' AND objsubid = 2 AND classid::bigint = $1 AND objid::bigint = $2
		AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`,
		int64(uint32(k.Class)), int64(uint32(k.Obj))); err != nil {
		t.Fatal(err)
	}
	select {
	case <-fenced.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the fenced context was not ended after the lock's connection was lost")
	}
	if cause := context.Cause(fenced); !errors.Is(cause, ErrLockLost) {
		t.Errorf("cause = %v, want ErrLockLost", cause)
	}
}

// Siblings that share an outer hold's context exclude each other on a nested key: the session's own advisory lock is
// re-entrant, so the connection's gate is what keeps the second one out until the first releases.
func TestPGLocker_SiblingsOfOneHoldExcludeOnANestedKey(t *testing.T) {
	l := NewPGLocker(pgPool(t), 2)
	octx, release, err := l.Lock(context.Background(), testKey(t, RunOpLockClass), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	k := testKey(t, SiteConfigLockClass)
	actx, arelease, ok, err := l.TryLock(octx, k)
	if err != nil || !ok {
		t.Fatalf("first sibling TryLock = %v, %v; want true, nil", ok, err)
	}
	if _, _, ok, err := l.TryLock(octx, k); ok || err != nil {
		t.Fatalf("second sibling TryLock of an occupied nested key = %v, %v; want false, nil", ok, err)
	}
	if _, _, err := l.Lock(octx, k, 100*time.Millisecond); !errors.Is(err, ErrLockBusy) {
		t.Fatalf("second sibling Lock of an occupied nested key = %v; want ErrLockBusy", err)
	}
	if rctx, rrelease, ok, err := l.TryLock(actx, k); err != nil || !ok {
		t.Fatalf("re-entry through the owning hold = %v, %v; want true, nil", ok, err)
	} else {
		rrelease()
		if rctx.Err() != nil {
			t.Fatal("re-entry's release ended the owning hold's context")
		}
	}
	type result struct {
		release func()
		err     error
	}
	got := make(chan result, 1)
	go func() {
		_, r, err := l.Lock(octx, k, 5*time.Second)
		got <- result{r, err}
	}()
	time.Sleep(200 * time.Millisecond)
	arelease()
	res := <-got
	if res.err != nil {
		t.Fatalf("waiting sibling after release: %v", res.err)
	}
	res.release()
}

// A released nested lock ends its context: the context cannot re-enter the key or confirm it to LockHeld, not even
// once the same session holds the key again, while the outer hold still confirms its own.
func TestPGLocker_ReleasedNestedLockCannotAuthorizeReentry(t *testing.T) {
	l := NewPGLocker(pgPool(t), 2)
	octx, release, err := l.Lock(context.Background(), testKey(t, RunOpLockClass), time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	k := testKey(t, SiteConfigLockClass)
	cctx, crelease, err := l.Lock(octx, k, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	crelease()
	if cctx.Err() == nil {
		t.Error("the nested lock's context outlived its release")
	}
	_, again, err := l.Lock(octx, k, time.Second)
	if err != nil {
		t.Fatalf("the same session taking the key again: %v", err)
	}
	defer again()
	if _, _, ok, _ := l.TryLock(cctx, k); ok {
		t.Error("a released nested lock's context re-entered its key")
	}
	if err := LockHeld(cctx); !errors.Is(err, ErrLockLost) {
		t.Errorf("LockHeld on a released nested lock's context = %v, want ErrLockLost", err)
	}
	if err := LockHeld(octx); err != nil {
		t.Errorf("LockHeld on the outer hold = %v, want nil", err)
	}
}
