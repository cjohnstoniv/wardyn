// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/testutil"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// acceptAnyWorkspace is the accepting check for test setup and teardown only; production code always passes a real one.
func acceptAnyWorkspace(types.Workspace) error { return nil }

var errWorkspaceDeleteRefused = errors.New("refused")

// aliceOnly refuses unless sub-alice still owns the row.
func aliceOnly(cur types.Workspace) error {
	if cur.OwnedBy != "sub-alice" {
		return errWorkspaceDeleteRefused
	}
	return nil
}

// idle refuses while a run holds the row.
func idle(cur types.Workspace) error {
	if cur.ActiveRunID != nil {
		return errWorkspaceDeleteRefused
	}
	return nil
}

// wsChange is one write that can commit between a caller's read and its delete.
type wsChange struct {
	name  string
	stmt  string                                                    // the statement the writer waits in, as a LIKE pattern
	check func(types.Workspace) error                               // the delete's check that this write must trip
	inTx  func(ctx context.Context, tx pgx.Tx, id uuid.UUID) error  // the write, inside the holder's transaction
	via   func(ctx context.Context, s store.PG, id uuid.UUID) error // the write, through the store
	seen  func(ws types.Workspace) bool                             // whether a row shows the write
}

func wsChanges() []wsChange {
	runID := uuid.New()
	return []wsChange{
		{
			name: "handover", stmt: "%UPDATE workspaces SET owned_by=%", check: aliceOnly,
			inTx: func(ctx context.Context, tx pgx.Tx, id uuid.UUID) error {
				_, err := tx.Exec(ctx, `UPDATE workspaces SET owned_by='sub-bob' WHERE id=$1`, id)
				return err
			},
			via: func(ctx context.Context, s store.PG, id uuid.UUID) error {
				_, err := s.SetWorkspaceOwner(ctx, id, "sub-bob")
				return err
			},
			seen: func(ws types.Workspace) bool { return ws.OwnedBy == "sub-bob" },
		},
		{
			name: "claim", stmt: "%UPDATE workspaces SET active_run_id=%", check: idle,
			inTx: func(ctx context.Context, tx pgx.Tx, id uuid.UUID) error {
				_, err := tx.Exec(ctx, `UPDATE workspaces SET active_run_id=$2 WHERE id=$1`, id, runID)
				return err
			},
			via: func(ctx context.Context, s store.PG, id uuid.UUID) error {
				_, _, err := s.ClaimWorkspaceActiveRun(ctx, id, runID, nil)
				return err
			},
			seen: func(ws types.Workspace) bool { return ws.ActiveRunID != nil && *ws.ActiveRunID == runID },
		},
	}
}

// onePool is a pool of exactly one connection, so every statement on it runs in the one backend whose pid it returns.
func onePool(t *testing.T, pool *pgxpool.Pool) (*pgxpool.Pool, int32) {
	t.Helper()
	cfg, err := pgxpool.ParseConfig(pool.Config().ConnString())
	if err != nil {
		t.Fatal(err)
	}
	cfg.MaxConns, cfg.MinConns = 1, 1
	p, err := pgxpool.NewWithConfig(context.Background(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p, backendPID(t, p)
}

func backendPID(t *testing.T, p *pgxpool.Pool) int32 {
	t.Helper()
	var pid int32
	if err := p.QueryRow(context.Background(), `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}
	return pid
}

// recv reads a worker's result, failing the test instead of waiting for ever.
func recv[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(10 * time.Second):
		t.Fatalf("%s did not finish", what)
		var zero T
		return zero
	}
}

type deleteOut struct {
	ws  types.Workspace
	err error
}

// lockEnv is one subtest's fixture: a seeded workspace, one single-connection pool per session, a watch session,
// and a cleanup that frees, cancels and joins everything before any pool closes or any fixture row goes.
type lockEnv struct {
	t       *testing.T
	st      store.PG
	id      uuid.UUID
	unit    *types.GovernanceUnit
	ctx     context.Context
	watch   *pgx.Conn
	dst     store.PG // the delete's session
	wst     store.PG // the competing writer's session
	pools   map[*pgxpool.Pool]int32
	delPID  int32
	wrPID   int32
	holdPID int32
	hold    *pgxpool.Pool
	tx      pgx.Tx
	wg      sync.WaitGroup
	release chan struct{}
	once    sync.Once
}

func newLockEnv(t *testing.T, pool *pgxpool.Pool, st store.PG, pinned, withHold bool) *lockEnv {
	t.Helper()
	e := &lockEnv{t: t, st: st, pools: map[*pgxpool.Pool]int32{}, release: make(chan struct{})}
	del, delPID := onePool(t, pool)
	wr, wrPID := onePool(t, pool)
	e.dst, e.wst, e.delPID, e.wrPID = store.NewPG(del), store.NewPG(wr), delPID, wrPID
	e.pools[del], e.pools[wr] = delPID, wrPID
	if withHold {
		e.hold, e.holdPID = onePool(t, pool)
		e.pools[e.hold] = e.holdPID
	}
	e.watch = testutil.PGConn(t, pool)
	e.seed(pinned)
	var cancel context.CancelFunc
	e.ctx, cancel = context.WithTimeout(context.Background(), time.Minute)
	// Registered after every pool, connection and seed above, so it runs first: the workers are released,
	// cancelled and joined and the holder is rolled back before any pool closes or any fixture row is deleted.
	t.Cleanup(func() {
		e.free()
		cancel()
		if e.tx != nil {
			_ = e.tx.Rollback(context.Background())
		}
		e.wg.Wait()
	})
	return e
}

func (e *lockEnv) free() { e.once.Do(func() { close(e.release) }) }

func (e *lockEnv) seed(pinned bool) {
	t := e.t
	t.Helper()
	var unit types.GovernanceUnit
	if pinned {
		unit = seedGovernanceUnit(t, e.st, "test-profile-"+uuid.NewString())
		e.unit = &unit
	}
	now := time.Now().UTC()
	ws, err := e.st.CreateWorkspace(context.Background(), types.Workspace{
		ID: uuid.New(), Name: "ws-del-" + uuid.NewString(), OwnedBy: "sub-alice", Status: types.WorkspaceScanned,
		Sources:   []types.WorkspaceSource{{Type: types.WorkspaceSourceTypeEphemeral, Target: "/home/agent/work"}},
		CreatedAt: now, UpdatedAt: now,
	})
	if err != nil {
		t.Fatalf("create workspace: %v", err)
	}
	e.id = ws.ID
	t.Cleanup(func() { _, _ = e.st.DeleteWorkspace(context.Background(), ws.ID, acceptAnyWorkspace) })
	if pinned {
		if _, err := e.st.SetWorkspaceOwningUnit(context.Background(), ws.ID, &unit.ID); err != nil {
			t.Fatalf("pin workspace: %v", err)
		}
	}
}

// pinOK requires a returned row to carry the owning unit the seed gave it (or none), which only holds when the
// locked read ran the same column list the unlocked reads do.
func (e *lockEnv) pinOK(cur types.Workspace) {
	e.t.Helper()
	if e.unit != nil {
		if cur.OwningUnitID == nil || *cur.OwningUnitID != e.unit.ID || cur.OwningUnitName != e.unit.Name {
			e.t.Errorf("owning unit = %v %q, want %v %q", cur.OwningUnitID, cur.OwningUnitName, e.unit.ID, e.unit.Name)
		}
		return
	}
	if cur.OwningUnitID != nil || cur.OwningUnitName != "" {
		e.t.Errorf("owning unit = %v %q, want none", cur.OwningUnitID, cur.OwningUnitName)
	}
}

// waitPair waits until the session waiter runs a statement matching stmt while blocked on a lock the session
// blocker holds, and fails the test if that never happens.
func (e *lockEnv) waitPair(waiter, blocker int32, stmt string) {
	e.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var ok bool
		if err := e.watch.QueryRow(e.ctx, `SELECT EXISTS(SELECT 1 FROM pg_stat_activity WHERE datname = current_database() AND pid = $1
			AND wait_event_type = 'Lock' AND $2 = ANY(pg_blocking_pids(pid)) AND query LIKE $3)`, waiter, blocker, stmt).Scan(&ok); err != nil {
			e.t.Fatal(err)
		}
		if ok {
			return
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("session %d never waited on session %d in a statement like %q", waiter, blocker, stmt)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// samePIDs requires every session to still be the backend it was at the start.
func (e *lockEnv) samePIDs() {
	e.t.Helper()
	for p, want := range e.pools {
		if got := backendPID(e.t, p); got != want {
			e.t.Errorf("backend pid = %d, want %d", got, want)
		}
	}
}

func (e *lockEnv) startDelete(check func(types.Workspace) error) <-chan deleteOut {
	out := make(chan deleteOut, 1)
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		ws, err := e.dst.DeleteWorkspace(e.ctx, e.id, check)
		out <- deleteOut{ws, err}
	}()
	return out
}

func (e *lockEnv) gone() bool {
	_, err := e.st.GetWorkspace(context.Background(), e.id)
	return errors.Is(err, store.ErrNotFound)
}

// TestPG_DeleteWorkspace_ReChecksUnderTheRowLock: a delete judges the row it removes, under that row's lock, so
// an owner change or a run claim that commits after the caller's read is seen by the check (or waits for the
// delete and then finds no row), for a workspace with no owning unit and for one pinned to a unit.
func TestPG_DeleteWorkspace_ReChecksUnderTheRowLock(t *testing.T) {
	pool := runsPGPool(t)
	st := store.NewPG(pool)
	for _, pin := range []string{"null pin", "pinned"} {
		pinned := pin == "pinned"
		t.Run(pin, func(t *testing.T) {
			t.Run("a nil check refuses", func(t *testing.T) {
				e := newLockEnv(t, pool, st, pinned, false)
				if _, err := e.dst.DeleteWorkspace(e.ctx, e.id, nil); !errors.Is(err, store.ErrWorkspaceDeleteUnchecked) {
					t.Fatalf("err = %v, want ErrWorkspaceDeleteUnchecked", err)
				}
				if e.gone() {
					t.Error("a nil check deleted the row")
				}
				e.samePIDs()
			})
			for _, c := range wsChanges() {
				t.Run("the change holds the row first/"+c.name+"/commit", func(t *testing.T) {
					e := newLockEnv(t, pool, st, pinned, true)
					var err error
					if e.tx, err = e.hold.Begin(e.ctx); err != nil {
						t.Fatal(err)
					}
					if err := c.inTx(e.ctx, e.tx, e.id); err != nil {
						t.Fatal(err)
					}
					out := e.startDelete(c.check)
					e.waitPair(e.delPID, e.holdPID, "%FROM workspaces WHERE id=$1 FOR UPDATE OF workspaces%")
					tx := e.tx
					e.tx = nil
					if err := tx.Commit(e.ctx); err != nil {
						t.Fatal(err)
					}
					got := recv(t, out, "the delete")
					if !errors.Is(got.err, errWorkspaceDeleteRefused) {
						t.Errorf("delete err = %v, want the check's refusal", got.err)
					}
					if !c.seen(got.ws) {
						t.Errorf("the returned row does not show the %s: %+v", c.name, got.ws)
					}
					e.pinOK(got.ws)
					if e.gone() {
						t.Error("the refused delete removed the row")
					}
					e.samePIDs()
				})
				t.Run("the change holds the row first/"+c.name+"/rollback", func(t *testing.T) {
					e := newLockEnv(t, pool, st, pinned, true)
					var err error
					if e.tx, err = e.hold.Begin(e.ctx); err != nil {
						t.Fatal(err)
					}
					if err := c.inTx(e.ctx, e.tx, e.id); err != nil {
						t.Fatal(err)
					}
					out := e.startDelete(c.check)
					e.waitPair(e.delPID, e.holdPID, "%FROM workspaces WHERE id=$1 FOR UPDATE OF workspaces%")
					tx := e.tx
					e.tx = nil
					if err := tx.Rollback(e.ctx); err != nil {
						t.Fatal(err)
					}
					got := recv(t, out, "the delete")
					if got.err != nil {
						t.Errorf("delete err = %v, want nil", got.err)
					}
					if got.ws.OwnedBy != "sub-alice" {
						t.Errorf("returned owner = %q, want sub-alice", got.ws.OwnedBy)
					}
					e.pinOK(got.ws)
					if !e.gone() {
						t.Error("the row is still there")
					}
					e.samePIDs()
				})
			}
			for _, c := range wsChanges() {
				t.Run("the delete holds the row first/"+c.name, func(t *testing.T) {
					e := newLockEnv(t, pool, st, pinned, false)
					locked := make(chan struct{})
					out := e.startDelete(func(cur types.Workspace) error {
						close(locked)
						select {
						case <-e.release:
						case <-e.ctx.Done():
							return e.ctx.Err()
						}
						return c.check(cur)
					})
					select {
					case <-locked:
					case <-time.After(10 * time.Second):
						t.Fatal("the delete never reached its check")
					}
					werr := make(chan error, 1)
					e.wg.Add(1)
					go func() {
						defer e.wg.Done()
						werr <- c.via(e.ctx, e.wst, e.id)
					}()
					e.waitPair(e.wrPID, e.delPID, c.stmt)
					e.free()
					got := recv(t, out, "the delete")
					if got.err != nil {
						t.Errorf("delete err = %v, want nil", got.err)
					}
					if got.ws.OwnedBy != "sub-alice" {
						t.Errorf("returned owner = %q, want sub-alice", got.ws.OwnedBy)
					}
					e.pinOK(got.ws)
					if err := recv(t, werr, "the competing write"); !errors.Is(err, store.ErrNotFound) {
						t.Errorf("competing write err = %v, want ErrNotFound", err)
					}
					if !e.gone() {
						t.Error("the row is still there")
					}
					e.samePIDs()
				})
			}
		})
	}
}
