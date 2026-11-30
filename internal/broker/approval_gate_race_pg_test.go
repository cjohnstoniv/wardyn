// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package broker

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/testutil"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The interleavings of ensureApproval on real Postgres (READ COMMITTED). The live read takes no row lock, so the
// close is a compare-and-set and the insert rides a partial unique index. Each test orders the other writer
// with a lock rather than a sleep: the other writer holds an open transaction on a session of its own, the
// raiser runs on a goroutine until Postgres itself reports it waiting on that session (pg_blocking_pids), and
// only then does the other writer finish. The raiser's read has by then run, and its next statement is the one
// the other writer's change overtakes.

// holder is the other writer of an interleaving: an open transaction on a session of its own.
type holder struct {
	f    *gateFixture
	conn *pgx.Conn
	pid  int
}

func (f *gateFixture) hold() *holder {
	f.t.Helper()
	h := &holder{f: f, conn: testutil.PGConn(f.t, f.pool)}
	h.exec(`BEGIN`)
	if err := h.conn.QueryRow(f.ctx, `SELECT pg_backend_pid()`).Scan(&h.pid); err != nil {
		f.t.Fatalf("read the other writer's pid: %v", err)
	}
	return h
}

func (h *holder) exec(sql string, args ...any) {
	h.f.t.Helper()
	if _, err := h.conn.Exec(h.f.ctx, sql, args...); err != nil {
		h.f.t.Fatalf("the other writer: %s: %v", sql, err)
	}
}

// insertPending is the other writer's INSERT of a PENDING credential row of the grant, stamped as stamp.
func (h *holder) insertPending(grant uuid.UUID, stamp gateStamp) uuid.UUID {
	h.f.t.Helper()
	id := uuid.New()
	h.exec(`INSERT INTO approvals (id, run_id, grant_id, kind, requested_scope, state, policy_generation, policy_digest, policy_mcp_server)
		VALUES ($1, $2, $3, 'credential', $4, 'PENDING', $5, $6, $7)`,
		id, h.f.runID, grant, []byte(h.f.spec.Scope), stamp.gen, stamp.digest, stamp.key)
	return id
}

// end commits or rolls back the other writer's transaction.
func (h *holder) end(stmt string) {
	h.f.t.Helper()
	h.exec(stmt)
}

// untilBlockedBy returns once n sessions wait behind the session with backend pid, as Postgres reports it, and gives
// up after fifteen seconds. A waiter counts when it waits on that session directly or behind another waiter: two
// updates of one row queue as a chain (the first on the holder, the second on the first's tuple lock). It asks from a session of its own: the test goroutine holds nothing from the pool.
func (f *gateFixture) untilBlockedBy(pid, n int) {
	f.t.Helper()
	watch := testutil.PGConn(f.t, f.pool)
	deadline := time.Now().Add(15 * time.Second)
	got := 0
	for time.Now().Before(deadline) {
		if err := watch.QueryRow(f.ctx, `WITH RECURSIVE w(pid) AS (
				SELECT pid FROM pg_stat_activity WHERE datname = current_database() AND $1 = ANY(pg_blocking_pids(pid))
				UNION
				SELECT a.pid FROM pg_stat_activity a JOIN w ON w.pid = ANY(pg_blocking_pids(a.pid)) WHERE a.datname = current_database())
			SELECT count(*) FROM w`, pid).Scan(&got); err != nil {
			f.t.Fatalf("count the sessions waiting on %d: %v", pid, err)
		}
		if got >= n {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	f.t.Fatalf("%d session(s) wait on the other writer, want %d: the raise never reached the statement the test orders", got, n)
}

// mintAsync runs a mint on a goroutine and delivers its error.
func (f *gateFixture) mintAsync(ctx context.Context, grant uuid.UUID) <-chan error {
	ch := make(chan error, 1)
	go func() {
		_, err := f.b.MintForGrant(ctx, callerFor(f.runID), grant)
		ch <- err
	}()
	return ch
}

func (f *gateFixture) await(ch <-chan error) error {
	f.t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(20 * time.Second):
		f.t.Fatal("the mint never returned")
		return nil
	}
}

// wantDenied demands a denied answer for approval id with reason.
func wantDenied(t *testing.T, err error, id uuid.UUID, reason string) {
	t.Helper()
	var den ErrApprovalDenied
	if !errors.As(err, &den) || den.ApprovalID != id || den.Reason != reason {
		t.Fatalf("MintForGrant = %v, want ErrApprovalDenied for %s with reason %q", err, id, reason)
	}
}

// TestPG_ApprovalGate_RunEndCancelBetweenReadAndClose (R1): the raiser read a stale PENDING row, and the run's
// end cancels it before the raiser's compare-and-set. The close changes nothing, the raiser reads again and
// is told the run ended: denied, no new PENDING row, and no approval.cancel row from the broker. A person's
// denial of a stale row cannot be raced this way: migration 0455's fence refuses it (approval_policy_changed),
// so the run-end cancel is the writer that can beat the close.
func TestPG_ApprovalGate_RunEndCancelBetweenReadAndClose(t *testing.T) {
	f := newGateFixture(t)
	gid := f.grant()
	f.sandbox("files", 0)
	stale := f.row(gid, rowSpec{state: types.ApprovalPending, stamp: stampStaleRun})
	ctx := f.proxy()
	h := f.hold()
	h.exec(`UPDATE approvals SET state = 'CANCELLED', decided_at = now(), decided_by = 'system', reason = 'run_killed' WHERE id = $1 AND state = 'PENDING'`, stale)
	done := f.mintAsync(ctx, gid)
	f.untilBlockedBy(h.pid, 1)
	h.end(`COMMIT`)
	wantDenied(t, f.await(done), stale, "run_killed")
	rows := f.rows(gid)
	if len(rows) != 1 || rows[0].State != types.ApprovalCancelled || rows[0].Reason != "run_killed" || len(f.pendingRows(gid)) != 0 {
		t.Fatalf("rows = %+v, want the one row CANCELLED by the run's end and no PENDING row", rows)
	}
	if len(f.cancels()) != 0 {
		t.Fatalf("%d approval.cancel rows from the broker, want 0: its close changed nothing", len(f.cancels()))
	}
	f.wantNoMint(gid)
}

// TestPG_ApprovalGate_ConcurrentRaisersOfOneSubjectOnAStaleRow (R2): two raisers of one subject read one stale
// PENDING row and both reach the compare-and-set, queued behind another writer's lock on the row. One closes it
// and raises again; the other's close changes nothing and it reads the winner's row. Exactly one approval.cancel,
// exactly one new PENDING, and both calls return that row's id.
func TestPG_ApprovalGate_ConcurrentRaisersOfOneSubjectOnAStaleRow(t *testing.T) {
	for _, c := range []struct {
		name   string
		raiser string // "" is the run's proxy
		stale  gateStamp
		want   gateStamp // the stamp of the row both raisers return
	}{
		{"the run's proxy", "", stampStaleRun, gateStamp{1, gateRunDigest, ""}},
		{"an MCP server", "files", stampFilesOld, gateStamp{0, gateMCPDigest, "files"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newGateFixture(t)
			gid := f.grant()
			if c.raiser == "files" {
				f.sandbox("files", 0, gid)
			} else {
				f.sandbox("files", 0)
			}
			stale := f.row(gid, rowSpec{state: types.ApprovalPending, stamp: c.stale})
			ctx := f.proxy()
			if c.raiser != "" {
				ctx = f.mcp(c.raiser)
			}
			h := f.hold()
			h.exec(`SELECT id FROM approvals WHERE id = $1 FOR UPDATE`, stale)
			first, second := f.mintAsync(ctx, gid), f.mintAsync(ctx, gid)
			f.untilBlockedBy(h.pid, 2)
			h.end(`ROLLBACK`)
			var ids [2]uuid.UUID
			for i, ch := range []<-chan error{first, second} {
				got, pend := resultOf(t, f.await(ch))
				if got != "pending" || pend.ApprovalID == stale || pend.ApprovalID == uuid.Nil {
					t.Fatalf("raiser %d: outcome %s, id %s; want pending with a new id", i, got, pend.ApprovalID)
				}
				ids[i] = pend.ApprovalID
			}
			if ids[0] != ids[1] {
				t.Fatalf("the raisers returned %s and %s, want one id", ids[0], ids[1])
			}
			f.wantClosedForPolicy(gid, stale)
			f.wantRaised(gid, ids[0], c.want)
			f.wantNoMint(gid)
			if n := len(f.rows(gid)); n != 2 {
				t.Fatalf("%d rows, want the closed one and the one raise", n)
			}
		})
	}
}

// TestPG_ApprovalGate_PolicyCloseByAnotherWriterUncoversAnOlderDenial (R3): a stale PENDING row sits over an
// older DENIED one. Another writer closes the PENDING row for its policy first, so the raiser's close changes
// nothing, and the row that close hid is the denial: the broker returns denied and inserts nothing, with no
// approval.cancel row of its own. The second case is the broker's own close uncovering the denial: the
// same answer, and its one cancel.
func TestPG_ApprovalGate_PolicyCloseByAnotherWriterUncoversAnOlderDenial(t *testing.T) {
	seed := func(f *gateFixture) (gid, denied, stale uuid.UUID) {
		gid = f.grant()
		f.sandbox("files", 0)
		denied = f.row(gid, rowSpec{state: types.ApprovalDenied, stamp: stampRun, decidedBy: "alice", reason: "not this one", age: 2 * time.Hour})
		stale = f.row(gid, rowSpec{state: types.ApprovalPending, stamp: stampStaleRun, age: time.Hour})
		return gid, denied, stale
	}
	t.Run("another writer closes it first", func(t *testing.T) {
		f := newGateFixture(t)
		gid, denied, stale := seed(f)
		ctx := f.proxy()
		h := f.hold()
		h.exec(`UPDATE approvals SET state = 'CANCELLED', decided_at = now(), decided_by = 'system', reason = 'policy_changed' WHERE id = $1 AND state = 'PENDING'`, stale)
		done := f.mintAsync(ctx, gid)
		f.untilBlockedBy(h.pid, 1)
		h.end(`COMMIT`)
		wantDenied(t, f.await(done), denied, "not this one")
		if n := len(f.rows(gid)); n != 2 || len(f.pendingRows(gid)) != 0 || len(f.cancels()) != 0 {
			t.Fatalf("%d rows, %d PENDING, %d approval.cancel rows; want the two seeded rows, none PENDING, no broker cancel", n, len(f.pendingRows(gid)), len(f.cancels()))
		}
		f.wantNoMint(gid)
	})
	t.Run("the broker's own close uncovers it", func(t *testing.T) {
		f := newGateFixture(t)
		gid, denied, stale := seed(f)
		wantDenied(t, f.mint(f.proxy(), gid), denied, "not this one")
		f.wantClosedForPolicy(gid, stale)
		if n := len(f.rows(gid)); n != 2 || len(f.pendingRows(gid)) != 0 {
			t.Fatalf("%d rows, %d PENDING; want the two seeded rows, none PENDING", n, len(f.pendingRows(gid)))
		}
		f.wantNoMint(gid)
	})
}

// TestPG_ApprovalGate_InsertLosesToAStaleWinner (R4): the raiser finds no row, and its INSERT waits on another
// writer's uncommitted PENDING row for the grant (the partial unique index approvals_pending_credential_uniq).
// That row commits stale, the INSERT does nothing, and the read after it judges the winner: an own-subject row is
// closed and raised again, and another subject's is refused and left as it is.
func TestPG_ApprovalGate_InsertLosesToAStaleWinner(t *testing.T) {
	for _, c := range []struct {
		name   string
		raiser string // "" is the run's proxy
		winner gateStamp
		want   string
		stamp  gateStamp // when raised again
	}{
		{"the run's proxy, a stale row of its own", "", stampStaleRun, "pending", gateStamp{1, gateRunDigest, ""}},
		{"an MCP server, a stale row of its own", "files", stampFilesOld, "pending", gateStamp{0, gateMCPDigest, "files"}},
		{"the run's proxy, a stale row of another server", "", stampStaleKeys, "unknown", gateStamp{}},
		{"an MCP server, a stale row of another server", "files", stampStaleKeys, "unknown", gateStamp{}},
		{"an MCP server, a stale row of the run's proxy", "files", stampStaleRun, "unknown", gateStamp{}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newGateFixture(t)
			gid := f.grant()
			if c.raiser == "files" {
				f.sandbox("files", 0, gid)
			} else {
				f.sandbox("files", 0)
			}
			ctx := f.proxy()
			if c.raiser != "" {
				ctx = f.mcp(c.raiser)
			}
			h := f.hold()
			winner := h.insertPending(gid, c.winner)
			done := f.mintAsync(ctx, gid)
			f.untilBlockedBy(h.pid, 1)
			h.end(`COMMIT`)
			got, pend := resultOf(t, f.await(done))
			if got != c.want {
				t.Fatalf("outcome %s, want %s", got, c.want)
			}
			if c.want == "unknown" {
				if pend.ApprovalID != uuid.Nil || len(f.cancels()) != 0 || len(f.rows(gid)) != 1 || f.rowByID(gid, winner).State != types.ApprovalPending {
					t.Fatalf("a refused raiser: id %s, %d cancel rows, rows %+v; want no id and the winner untouched", pend.ApprovalID, len(f.cancels()), f.rows(gid))
				}
				f.wantNoMint(gid)
				return
			}
			if pend.ApprovalID == winner || pend.ApprovalID == uuid.Nil {
				t.Fatalf("pending id %s is the winner's or none", pend.ApprovalID)
			}
			f.wantClosedForPolicy(gid, winner)
			f.wantRaised(gid, pend.ApprovalID, c.stamp)
			f.wantNoMint(gid)
			if n := len(f.rows(gid)); n != 2 {
				t.Fatalf("%d rows, want the closed winner and the one raise", n)
			}
		})
	}
}

// TestPG_ApprovalGate_DifferentSubjectsOnOneGrant (R5): two servers that both hold a grant raise it at once.
// Whichever inserts first owns the grant's one PENDING slot; the other reads that current row of another
// subject and gets ErrApprovalPolicyUnknown. Exactly one PENDING row exists, and it is the winner's. The first
// case orders it: the loser's INSERT waits on the winner's uncommitted row. The second races the two for real,
// on a fresh grant each round.
func TestPG_ApprovalGate_DifferentSubjectsOnOneGrant(t *testing.T) {
	t.Run("the insert waits on the other subject's row", func(t *testing.T) {
		f := newGateFixture(t)
		gid := f.grant()
		f.sandbox("files", 0, gid)
		f.sandbox("other", 1, gid)
		ctx := f.mcp("other")
		h := f.hold()
		winner := h.insertPending(gid, stampFiles)
		done := f.mintAsync(ctx, gid)
		f.untilBlockedBy(h.pid, 1)
		h.end(`COMMIT`)
		if got, pend := resultOf(t, f.await(done)); got != "unknown" || pend.ApprovalID != uuid.Nil {
			t.Fatalf("the loser: outcome %s, id %s; want unknown and no id", got, pend.ApprovalID)
		}
		f.wantRaised(gid, winner, stampFiles)
		f.wantNoMint(gid)
		if n := len(f.rows(gid)); n != 1 || len(f.cancels()) != 0 {
			t.Fatalf("%d rows, %d cancel rows; want the winner's row alone, untouched", n, len(f.cancels()))
		}
	})
	t.Run("two raisers racing", func(t *testing.T) {
		f := newGateFixture(t)
		f.sandbox("files", 0)
		f.sandbox("other", 1)
		ctxs := map[string]context.Context{"files": f.mcp("files"), "other": f.mcp("other")}
		for round := range 12 {
			gid := f.grant()
			f.holdBoth(gid)
			start := make(chan struct{})
			dones := map[string]<-chan error{}
			for key, ctx := range ctxs {
				ch := make(chan error, 1)
				dones[key] = ch
				go func() {
					<-start
					_, err := f.b.MintForGrant(ctx, callerFor(f.runID), gid)
					ch <- err
				}()
			}
			close(start)
			var winners []string
			var pendingID uuid.UUID
			for key, ch := range dones {
				got, pend := resultOf(t, f.await(ch))
				switch got {
				case "pending":
					winners, pendingID = append(winners, key), pend.ApprovalID
				case "unknown":
					if pend.ApprovalID != uuid.Nil {
						t.Fatalf("round %d: the loser %s got id %s", round, key, pend.ApprovalID)
					}
				default:
					t.Fatalf("round %d: %s got %s, want pending or unknown", round, key, got)
				}
			}
			p := f.pendingRows(gid)
			if len(winners) != 1 || len(p) != 1 || p[0].ID != pendingID || p[0].Key != winners[0] || len(f.rows(gid)) != 1 || len(f.cancels()) != 0 {
				t.Fatalf("round %d: winners %v, PENDING rows %+v, %d rows, %d cancel rows; want one winner and its one row", round, winners, p, len(f.rows(gid)), len(f.cancels()))
			}
			f.wantNoMint(gid)
		}
	})
}
