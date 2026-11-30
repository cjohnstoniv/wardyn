// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package broker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/testutil"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// These tests run a git_pat lease (an APPROVED, run-scoped credential approval) against a real Postgres, through
// the gate fixture: a lease is honoured only while its stamp is current for its own subject, a stale one is closed
// with its approval.cancel row in the same commit, and a lease that ends under a mint answers with its replacement.

// newLeasePG is a gate fixture whose one grant is an approval-gated git_pat, with the PAT in an in-memory store.
func newLeasePG(t *testing.T) (*gateFixture, uuid.UUID) {
	t.Helper()
	f := newGateFixture(t)
	sec := newMemSecrets()
	sec.m["ado-pat"] = []byte("pat-value-1234567890")
	f.b.secrets = sec
	f.spec = gitPATSpec("dev.azure.com", "ado-pat", "")
	f.spec.RequiresApproval = true
	return f, f.grant()
}

// lease stores an APPROVED credential approval decided for scope, minted or not.
func (f *gateFixture) lease(grant uuid.UUID, stamp gateStamp, scope types.ApprovalScope, minted bool) uuid.UUID {
	f.t.Helper()
	id := uuid.New()
	jti := ""
	if minted {
		jti = "jti-from-the-first-mint"
	}
	f.exec(`INSERT INTO approvals (id, run_id, grant_id, kind, requested_scope, state, policy_generation, policy_digest, policy_mcp_server,
			decided_by, decision_scope, minted_jti)
		VALUES ($1, $2, $3, 'credential', $4, 'APPROVED', $5, $6, $7, 'alice', $8, $9)`,
		id, f.runID, grant, []byte(f.spec.Scope), stamp.gen, stamp.digest, stamp.key, string(scope), jti)
	return id
}

// editGens is the run's policy generations after an in-place egress edit: generation 2 is current, and the run's
// proxy keeps its token, so its raises still pass the gate. An abandoned edit leaves generation 1 current.
func editGens(jti string, abandoned bool) string {
	return fmt.Sprintf(`[{"generation":1,"digest":"%s","token_ids":["%s"]},{"generation":2,"digest":"run-d2","token_ids":["edit-%s"],"abandoned":%t}]`,
		gateRunDigest, jti, uuid.NewString(), abandoned)
}

// editSQL is the statement that moves the run to generation 2.
const editSQL = `UPDATE agent_runs SET policy_generations = $2::jsonb, policy_digest = 'run-d2' WHERE id = $1`

// edit moves the run to generation 2 (or abandons that edit at once) and, for a live edit, records the enforced
// start of generation 2 that the raise gate asks for.
func (f *gateFixture) edit(abandoned bool) {
	f.t.Helper()
	f.exec(editSQL, f.runID, editGens(f.jti, abandoned))
	if !abandoned {
		f.exec(`INSERT INTO run_proxy_starts (run_id, generation, jti, mode, state, confirmed_at)
			VALUES ($1, 2, $2, 'expected', 'enforced', now()) ON CONFLICT (run_id, generation) DO NOTHING`, f.runID, f.jti)
	}
}

// TestPG_Lease_StaleLeaseIsClosedAndAskedAgain: after an edit, a lease, minted or not, is closed for the changed
// policy with one approval.cancel row, and the caller gets the replacement's id.
func TestPG_Lease_StaleLeaseIsClosedAndAskedAgain(t *testing.T) {
	for _, minted := range []bool{false, true} {
		t.Run(fmt.Sprintf("minted=%t", minted), func(t *testing.T) {
			f, gid := newLeasePG(t)
			old := f.lease(gid, stampRun, types.ScopeRun, minted)
			f.edit(false)
			kind, pend := f.outcome(f.proxy(), gid)
			if kind != "pending" || pend.ApprovalID == old {
				t.Fatalf("MintForGrant = %s %v, want pending with a new id", kind, pend)
			}
			if r := f.rowByID(gid, old); r.State != types.ApprovalCancelled || r.DecidedBy != "system" || r.Reason != "policy_changed" {
				t.Fatalf("the lease = %+v, want CANCELLED by the system for policy_changed", r)
			}
			if r := f.rowByID(gid, pend.ApprovalID); r.State != types.ApprovalPending || r.Gen != 2 || r.Digest != "run-d2" {
				t.Fatalf("the replacement = %+v, want PENDING stamped (2, run-d2)", r)
			}
			assertPolicyCancelRow(t, f.cancels(), f.runID, old)
			if n := f.mintAudits(); n != 0 {
				t.Fatalf("credential.mint rows = %d, want 0", n)
			}
		})
	}
}

// TestPG_Lease_CurrentLeaseMints: a current lease mints the first time and re-mints after it.
func TestPG_Lease_CurrentLeaseMints(t *testing.T) {
	f, gid := newLeasePG(t)
	lease := f.lease(gid, stampRun, types.ScopeRun, false)
	for i := range 2 {
		if err := f.mint(f.proxy(), gid); err != nil {
			t.Fatalf("mint %d: %v, want a mint", i, err)
		}
	}
	if r := f.rowByID(gid, lease); r.MintedJTI == "" || f.mintAudits() != 2 || len(f.cancels()) != 0 {
		t.Fatalf("minted_jti %q, %d credential.mint rows, %d cancel rows; want a burn, 2 rows, 0", r.MintedJTI, f.mintAudits(), len(f.cancels()))
	}
}

// TestPG_Lease_FirstMintOfAStaleLeaseIsRefused: the hinted mint of a stale lease that was never minted gives
// errLeaseEnded, burns nothing and writes no credential.mint row.
func TestPG_Lease_FirstMintOfAStaleLeaseIsRefused(t *testing.T) {
	f, gid := newLeasePG(t)
	lease := f.lease(gid, stampRun, types.ScopeRun, false)
	f.edit(false)
	_, err := f.b.mint(f.proxy(), callerFor(f.runID), gid, lease)
	if !errors.Is(err, errLeaseEnded) || !errors.Is(err, types.ErrApprovalPolicyUnknown) {
		t.Fatalf("mint = %v, want errLeaseEnded", err)
	}
	if r := f.rowByID(gid, lease); r.MintedJTI != "" || r.State != types.ApprovalApproved || f.mintAudits() != 0 {
		t.Fatalf("the lease = %+v, %d credential.mint rows; want it untouched and 0", r, f.mintAudits())
	}
}

// TestPG_Lease_PolicyChangeBetweenSnapshotAndCommit (order 1): the edit commits after the mint's snapshot, while
// the stored secret is read. The commit refuses, nothing is burnt and no credential.mint row is written.
func TestPG_Lease_PolicyChangeBetweenSnapshotAndCommit(t *testing.T) {
	f, gid := newLeasePG(t)
	lease := f.lease(gid, stampRun, types.ScopeRun, false)
	proxy := f.proxy() // built before the edit, as the proxy's own request context is
	reads := 0
	var after func()
	f.b.secrets = &preparedSecrets{Store: f.b.secrets, reads: &reads, after: &after}
	after = func() { f.edit(false) }
	_, err := f.b.mint(proxy, callerFor(f.runID), gid, lease)
	if !errors.Is(err, errLeaseEnded) {
		t.Fatalf("mint = %v, want errLeaseEnded (reads %d)", err, reads)
	}
	if r := f.rowByID(gid, lease); r.MintedJTI != "" || f.mintAudits() != 0 {
		t.Fatalf("minted_jti %q, %d credential.mint rows; want nothing burnt and 0", r.MintedJTI, f.mintAudits())
	}
	if kind, _ := f.outcome(proxy, gid); kind != "pending" {
		t.Fatalf("the next MintForGrant = %s, want pending (the lease is closed and asked again)", kind)
	}
}

// ownBroker moves the fixture's broker onto a pool of its own whose backends carry application_name tag, so a
// probe can tell this fixture's mint from any other session of the database.
func (f *gateFixture) ownBroker(tag string) {
	f.t.Helper()
	cfg := f.pool.Config().Copy()
	cfg.MaxConns = 2
	cfg.ConnConfig.RuntimeParams["application_name"] = tag
	pool, err := pgxpool.NewWithConfig(f.ctx, cfg)
	if err != nil {
		f.t.Fatalf("open the mint's own pool: %v", err)
	}
	f.t.Cleanup(pool.Close)
	f.b = New(NewPgxStore(pool), f.b.secrets, f.au, nil, f.gh)
}

// TestPG_Lease_EditWaitsForTheMint (order 2): the mint holds its subject's share lock while it waits for the audit
// chain. An edit that starts then waits for the run row, so the mint commits first, and the next raise closes the
// lease. Each wait is read from Postgres for this test's own sessions: the mint is the backend tagged with the
// test's application_name, the chain lock is held by a session of the test's, and the edit runs on a session of its
// own whose blocker must be that mint.
func TestPG_Lease_EditWaitsForTheMint(t *testing.T) {
	f, gid := newLeasePG(t)
	lease := f.lease(gid, stampRun, types.ScopeRun, true)
	tag := "lease-mint-" + uuid.NewString()
	f.ownBroker(tag)
	proxy := f.proxy()

	holder := f.hold()
	holder.exec(`SELECT pg_advisory_xact_lock($1)`, db.AuditChainLockKey)

	minted := make(chan error, 1)
	go func() { _, err := f.b.MintForGrant(proxy, callerFor(f.runID), gid); minted <- err }()
	waitFor(t, f, minted, `SELECT count(*) FROM pg_stat_activity
		WHERE datname = current_database() AND application_name = $1 AND $2 = ANY(pg_blocking_pids(pid))`, tag, holder.pid)

	editConn := testutil.PGConn(t, f.pool)
	var editPid int
	if err := editConn.QueryRow(f.ctx, `SELECT pg_backend_pid()`).Scan(&editPid); err != nil {
		t.Fatalf("read the edit's pid: %v", err)
	}
	edited := make(chan error, 1)
	go func() {
		_, err := editConn.Exec(f.ctx, editSQL, f.runID, editGens(f.jti, false))
		edited <- err
	}()
	waitFor(t, f, edited, `SELECT count(*) FROM pg_stat_activity
		WHERE datname = current_database() AND application_name = $1 AND pid = ANY(pg_blocking_pids($2))`, tag, editPid)

	holder.end(`COMMIT`)
	if err := <-minted; err != nil {
		t.Fatalf("the mint = %v, want it to commit before the edit", err)
	}
	if err := <-edited; err != nil {
		t.Fatalf("the edit: %v", err)
	}
	f.exec(`INSERT INTO run_proxy_starts (run_id, generation, jti, mode, state, confirmed_at)
		VALUES ($1, 2, $2, 'expected', 'enforced', now()) ON CONFLICT (run_id, generation) DO NOTHING`, f.runID, f.jti)
	if f.mintAudits() != 1 {
		t.Fatalf("credential.mint rows = %d, want 1", f.mintAudits())
	}
	kind, pend := f.outcome(proxy, gid)
	if kind != "pending" || pend.ApprovalID == lease || f.rowByID(gid, lease).State != types.ApprovalCancelled {
		t.Fatalf("the next MintForGrant = %s %v, lease %+v; want pending with a new id and the lease CANCELLED", kind, pend, f.rowByID(gid, lease))
	}
}

// waitFor polls count(*) of query (with args) until it is positive, failing when done reports first or after 10 s.
func waitFor(t *testing.T, f *gateFixture, done <-chan error, query string, args ...any) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var n int
		if err := f.pool.QueryRow(f.ctx, query, args...).Scan(&n); err != nil {
			t.Fatalf("poll: %v", err)
		}
		if n > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the writer never waited; the probe cannot create the ordering it needs")
		}
		select {
		case err := <-done:
			t.Fatalf("the writer finished without waiting (err = %v)", err)
		case <-time.After(20 * time.Millisecond):
		}
	}
}

// TestPG_Lease_CancelRowIsSentAsStored: the SIEM copy of a close, for the run's proxy token, is the stored row field
// by field: data (the policy stamp and the run's workload, no owner), actor, target, outcome and both chain hashes.
// A lease close and a stale PENDING close both.
func TestPG_Lease_CancelRowIsSentAsStored(t *testing.T) {
	for _, pending := range []bool{false, true} {
		t.Run(fmt.Sprintf("pending=%t", pending), func(t *testing.T) {
			f, gid := newLeasePG(t)
			sink := &recordingSink{}
			f.b.WithSIEM(sink)
			var old uuid.UUID
			if pending {
				old = f.row(gid, rowSpec{state: types.ApprovalPending, stamp: stampRun})
			} else {
				old = f.lease(gid, stampRun, types.ScopeRun, true)
			}
			f.edit(false)
			ctx := audit.WithRunIdentity(f.proxy(), "alice", "", "wl-pg")
			if kind, _ := f.outcome(ctx, gid); kind != "pending" {
				t.Fatalf("MintForGrant = %s, want pending", kind)
			}
			if r := f.rowByID(gid, old); r.State != types.ApprovalCancelled {
				t.Fatalf("the old row = %+v, want CANCELLED", r)
			}
			var d, actorType, actor, target, outcome, prev, row string
			if err := f.pool.QueryRow(f.ctx, `SELECT data::text, actor_type, actor, target, outcome, COALESCE(prev_hash, ''), COALESCE(row_hash, '')
				FROM audit_events WHERE run_id = $1 AND action = 'approval.cancel'`, f.runID).Scan(&d, &actorType, &actor, &target, &outcome, &prev, &row); err != nil {
				t.Fatalf("read the stored cancel row: %v", err)
			}
			sent, _ := sink.snapshot()
			if len(sent) != 1 {
				t.Fatalf("SIEM events = %d, want 1", len(sent))
			}
			o := sent[0]
			if string(o.ActorType) != actorType || o.Actor != actor || o.Target != target || o.Outcome != outcome {
				t.Fatalf("sent %+v, stored (%s, %s, %s, %s); want the same", o, actorType, actor, target, outcome)
			}
			if prev == "" || row == "" || o.PrevHash != prev || o.RowHash != row {
				t.Fatalf("hashes stored (%q, %q), sent (%q, %q); want both set and equal", prev, row, o.PrevHash, o.RowHash)
			}
			var sd, od map[string]any
			if err := json.Unmarshal([]byte(d), &sd); err != nil || json.Unmarshal(o.Data, &od) != nil || !reflect.DeepEqual(sd, od) {
				t.Fatalf("stored data %s, sent data %s; want them equal", d, o.Data)
			}
			if sd[audit.PolicyDigestDatum] == nil || sd[audit.RunWorkloadKey] != "wl-pg" || sd[audit.RunOwnerKey] != nil {
				t.Fatalf("data %s, want the policy stamp and the workload, and no owner", d)
			}
		})
	}
}

// TestPG_Lease_PreparedCancelRowIsStored: with a prepare func (a stand-in for the daemon's mask and seal), the stale
// PENDING close and the lease close both store the prepared row, unchanged: the sealed marker sits in audit_events and
// in the sink copy, and the policy stamp is the one the row was prepared under.
func TestPG_Lease_PreparedCancelRowIsStored(t *testing.T) {
	for _, pending := range []bool{false, true} {
		t.Run(fmt.Sprintf("pending=%t", pending), func(t *testing.T) {
			f, gid := newLeasePG(t)
			sink := &recordingSink{}
			prepares := 0
			f.b.WithSIEM(sink).WithAuditPrepare(func(_ context.Context, ev types.AuditEvent) (types.AuditEvent, error) {
				prepares++
				var m map[string]any
				if err := json.Unmarshal(ev.Data, &m); err != nil {
					return ev, err
				}
				m[audit.RunOwnerKey], m["prepared"] = "sealed:"+fmt.Sprint(m[audit.RunOwnerKey]), true
				ev.Data, _ = json.Marshal(m)
				return ev, nil
			})
			if pending {
				f.row(gid, rowSpec{state: types.ApprovalPending, stamp: stampRun})
			} else {
				f.lease(gid, stampRun, types.ScopeRun, true)
			}
			f.edit(false)
			ctx := audit.WithRunIdentity(f.proxy(), "alice", "", "wl-pg")
			if kind, _ := f.outcome(ctx, gid); kind != "pending" {
				t.Fatalf("MintForGrant = %s, want pending", kind)
			}
			var d string
			if err := f.pool.QueryRow(f.ctx, `SELECT data::text FROM audit_events WHERE run_id = $1 AND action = 'approval.cancel'`, f.runID).Scan(&d); err != nil {
				t.Fatalf("read the stored cancel row: %v", err)
			}
			var sd, od map[string]any
			sent, _ := sink.snapshot()
			if len(sent) != 1 || prepares != 1 || json.Unmarshal([]byte(d), &sd) != nil || json.Unmarshal(sent[0].Data, &od) != nil || !reflect.DeepEqual(sd, od) {
				t.Fatalf("stored %s, sent %v, %d prepares; want one prepare and equal copies", d, sent, prepares)
			}
			if sd[audit.RunOwnerKey] != "sealed:alice" || sd["prepared"] != true || sd[audit.PolicyDigestDatum] == nil {
				t.Fatalf("stored data %s, want the prepared marker, the sealed owner and the policy stamp", d)
			}
		})
	}
}

// TestPG_Lease_TwoStaleRowsBothEnd: a stable history of one grant with an older stale run lease and a newer stale PENDING
// row (the schema makes only PENDING unique). The close ends both with a prepared cancel row each, in one transaction,
// and exactly one replacement is raised: no rollback, no retry.
func TestPG_Lease_TwoStaleRowsBothEnd(t *testing.T) {
	f, gid := newLeasePG(t)
	prepares := 0
	f.b.WithAuditPrepare(func(_ context.Context, ev types.AuditEvent) (types.AuditEvent, error) {
		prepares++
		var m map[string]any
		if err := json.Unmarshal(ev.Data, &m); err != nil {
			return ev, err
		}
		m["prepared"] = true
		ev.Data, _ = json.Marshal(m)
		return ev, nil
	})
	old := f.lease(gid, stampRun, types.ScopeRun, true)
	newer := f.row(gid, rowSpec{state: types.ApprovalPending, stamp: stampRun})
	f.edit(false)
	kind, pend := f.outcome(f.proxy(), gid)
	if kind != "pending" || pend.ApprovalID == old || pend.ApprovalID == newer || prepares != 2 {
		t.Fatalf("MintForGrant = %s %v after %d prepares; want pending on a replacement after 2", kind, pend, prepares)
	}
	for _, id := range []uuid.UUID{old, newer} {
		if r := f.rowByID(gid, id); r.State != types.ApprovalCancelled {
			t.Fatalf("row %s = %+v, want CANCELLED", id, r)
		}
	}
	var n, prepared int
	if err := f.pool.QueryRow(f.ctx, `SELECT count(*), count(*) FILTER (WHERE data->>'prepared' = 'true') FROM audit_events
		WHERE run_id = $1 AND action = 'approval.cancel'`, f.runID).Scan(&n, &prepared); err != nil || n != 2 || prepared != 2 {
		t.Fatalf("cancel rows %d, prepared %d (%v); want 2 and 2", n, prepared, err)
	}
	if got := len(f.rows(gid)); got != 3 {
		t.Fatalf("%d approvals, want 3 (the two closed and one replacement)", got)
	}
}

// TestPG_Lease_StaleHistoryEndsInOneStep: a grant's history of stale rows, nothing bounding its APPROVED ones: four
// older stale run leases and a newer stale PENDING row (a longer history than the close loop has passes), alone and ahead of
// a person's denial, and five stale leases ahead of a current PENDING row (one PENDING per grant). The stale rows all end in one step with a prepared cancel row
// each, five prepares and no retry, and the older row answers as it stands: a replacement only when nothing does.
func TestPG_Lease_StaleHistoryEndsInOneStep(t *testing.T) {
	for _, c := range []struct {
		name  string
		older func(f *gateFixture, gid uuid.UUID) uuid.UUID // an older row the history stops at, or nothing
		want  string
		// leasesOnly makes all five stale rows run leases: a grant holds one PENDING credential row at a time
		// (approvals_pending_credential_uniq), so a PENDING stopper leaves no room for a stale PENDING row.
		leasesOnly bool
	}{
		{name: "nothing behind it: raised again", want: "pending"},
		{name: "a current PENDING row behind it", want: "pending", leasesOnly: true,
			older: func(f *gateFixture, gid uuid.UUID) uuid.UUID {
				return f.row(gid, rowSpec{state: types.ApprovalPending, stamp: gateStamp{2, "run-d2", ""}, age: time.Hour})
			}},
		{name: "a person's denial behind it", want: "denied",
			older: func(f *gateFixture, gid uuid.UUID) uuid.UUID {
				return f.row(gid, rowSpec{state: types.ApprovalDenied, stamp: stampRun, decidedBy: "alice", reason: "no", age: time.Hour})
			}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, gid := newLeasePG(t)
			prepares := 0
			f.b.WithAuditPrepare(func(_ context.Context, ev types.AuditEvent) (types.AuditEvent, error) {
				prepares++
				var m map[string]any
				if err := json.Unmarshal(ev.Data, &m); err != nil {
					return ev, err
				}
				m["prepared"] = true
				ev.Data, _ = json.Marshal(m)
				return ev, nil
			})
			var stale []uuid.UUID
			var stopper uuid.UUID
			if c.older != nil {
				stopper = c.older(f, gid)
			}
			for range 4 {
				stale = append(stale, f.lease(gid, stampRun, types.ScopeRun, true))
			}
			if c.leasesOnly {
				stale = append(stale, f.lease(gid, stampRun, types.ScopeRun, true))
			} else {
				stale = append(stale, f.row(gid, rowSpec{state: types.ApprovalPending, stamp: stampRun}))
			}
			f.edit(false)
			kind, pend := f.outcome(f.proxy(), gid)
			wantRows := len(stale) + 1 // the older row, or the replacement
			if kind != c.want || prepares != 5 || len(f.rows(gid)) != wantRows {
				t.Fatalf("MintForGrant = %s %v after %d prepares with %d rows; want %s after 5 with %d", kind, pend, prepares, len(f.rows(gid)), c.want, wantRows)
			}
			if c.want == "pending" && c.older != nil && pend.ApprovalID != stopper {
				t.Fatalf("pending on %s, want the older current row %s", pend.ApprovalID, stopper)
			}
			for _, id := range stale {
				if r := f.rowByID(gid, id); r.State != types.ApprovalCancelled {
					t.Fatalf("stale row %s = %+v, want CANCELLED", id, r)
				}
			}
			var n, prepared int
			if err := f.pool.QueryRow(f.ctx, `SELECT count(*), count(*) FILTER (WHERE data->>'prepared' = 'true') FROM audit_events
				WHERE run_id = $1 AND action = 'approval.cancel'`, f.runID).Scan(&n, &prepared); err != nil || n != 5 || prepared != 5 {
				t.Fatalf("cancel rows %d, prepared %d (%v); want 5 and 5", n, prepared, err)
			}
		})
	}
}

// leasePrepareMarker is a stand-in for the daemon's mask and seal: it marks the data and counts the calls, running hook,
// when set, first with the call's number.
func leasePrepareMarker(prepares *int, hook func(call int)) AuditPrepare {
	return func(_ context.Context, ev types.AuditEvent) (types.AuditEvent, error) {
		*prepares++
		if hook != nil {
			hook(*prepares)
		}
		var m map[string]any
		if err := json.Unmarshal(ev.Data, &m); err != nil {
			return ev, err
		}
		m["prepared"] = true
		ev.Data, _ = json.Marshal(m)
		return ev, nil
	}
}

// TestPG_Lease_StopperAfterPreparationKeepsTheOlderRows: an older row in the middle of the prepared rows turns current
// after they were prepared. Only the row ahead of it ends; it and the oldest lease behind it stay as they were, with no
// cancel row of their own.
func TestPG_Lease_StopperAfterPreparationKeepsTheOlderRows(t *testing.T) {
	f, gid := newLeasePG(t)
	var middle uuid.UUID
	prepares := 0
	f.b.WithAuditPrepare(leasePrepareMarker(&prepares, func(call int) {
		if call == 1 {
			f.exec(`UPDATE approvals SET policy_generation = 2, policy_digest = 'run-d2' WHERE id = $1`, middle)
		}
	}))
	oldest := f.lease(gid, stampRun, types.ScopeRun, true)
	middle = f.row(gid, rowSpec{state: types.ApprovalPending, stamp: stampRun})
	newest := f.lease(gid, stampRun, types.ScopeRun, true)
	f.edit(false)
	kind, pend := f.outcome(f.proxy(), gid)
	if kind != "pending" || pend.ApprovalID != middle || prepares != 3 {
		t.Fatalf("MintForGrant = %s %v after %d prepares; want pending on the middle row after 3", kind, pend, prepares)
	}
	for id, want := range map[uuid.UUID]types.ApprovalState{oldest: types.ApprovalApproved, middle: types.ApprovalPending, newest: types.ApprovalCancelled} {
		if r := f.rowByID(gid, id); r.State != want {
			t.Fatalf("row %s = %+v, want %s", id, r, want)
		}
	}
	var n int
	if err := f.pool.QueryRow(f.ctx, `SELECT count(*) FROM audit_events WHERE run_id = $1 AND action = 'approval.cancel'`, f.runID).Scan(&n); err != nil || n != 1 {
		t.Fatalf("cancel rows %d (%v), want 1", n, err)
	}
}

// TestPG_Lease_LongHistoryEndsABatchAtATime: more stale leases than one close ends. The first raise ends the newest
// maxStaleHistory with their cancel rows, commits, and is refused as an unknown policy with no replacement; the second ends
// the rest and raises the replacement.
func TestPG_Lease_LongHistoryEndsABatchAtATime(t *testing.T) {
	f, gid := newLeasePG(t)
	prepares := 0
	f.b.WithAuditPrepare(leasePrepareMarker(&prepares, nil))
	const total = maxStaleHistory + 3
	for range total {
		f.lease(gid, stampRun, types.ScopeRun, true)
	}
	f.edit(false)
	cancels := func() (n int) {
		if err := f.pool.QueryRow(f.ctx, `SELECT count(*) FROM audit_events WHERE run_id = $1 AND action = 'approval.cancel'`, f.runID).Scan(&n); err != nil {
			t.Fatalf("count the cancel rows: %v", err)
		}
		return n
	}
	if kind, _ := f.outcome(f.proxy(), gid); kind != "unknown" || cancels() != maxStaleHistory || len(f.rows(gid)) != total {
		t.Fatalf("first raise: %d cancel rows, %d approvals; want the retryable unknown-policy answer, %d cancel rows and %d approvals", cancels(), len(f.rows(gid)), maxStaleHistory, total)
	}
	if kind, _ := f.outcome(f.proxy(), gid); kind != "pending" || cancels() != total || len(f.rows(gid)) != total+1 || prepares != total {
		t.Fatalf("second raise: %d cancel rows, %d approvals, %d prepares; want pending, %d, %d and %d", cancels(), len(f.rows(gid)), prepares, total, total+1, total)
	}
}

// TestPG_Lease_AbandonOrder: a close before an abandon stays closed, and no APPROVED row comes back; an abandon
// before any raise leaves the lease current, so it mints and closes nothing.
func TestPG_Lease_AbandonOrder(t *testing.T) {
	t.Run("close before abandon", func(t *testing.T) {
		f, gid := newLeasePG(t)
		lease := f.lease(gid, stampRun, types.ScopeRun, true)
		proxy := f.proxy() // built first: it records generation 1's start, which the abandon makes current again
		f.edit(false)
		if kind, _ := f.outcome(proxy, gid); kind != "pending" {
			t.Fatalf("first MintForGrant = %s, want pending", kind)
		}
		f.exec(`UPDATE agent_runs SET policy_generations = jsonb_set(policy_generations, '{1,abandoned}', 'true') WHERE id = $1`, f.runID)
		kind, _ := f.outcome(proxy, gid)
		if r := f.rowByID(gid, lease); kind != "pending" || r.State != types.ApprovalCancelled {
			t.Fatalf("after the abandon: %s, lease %+v; want pending and the lease still CANCELLED", kind, r)
		}
		for _, r := range f.rows(gid) {
			if r.State == types.ApprovalApproved {
				t.Fatalf("an APPROVED row %+v came back", r)
			}
		}
	})
	t.Run("abandon before close", func(t *testing.T) {
		f, gid := newLeasePG(t)
		f.lease(gid, stampRun, types.ScopeRun, true)
		f.edit(true)
		if err := f.mint(f.proxy(), gid); err != nil || len(f.cancels()) != 0 {
			t.Fatalf("MintForGrant = %v with %d cancel rows; want a leased re-mint and 0", err, len(f.cancels()))
		}
	})
}

// TestPG_Lease_OnceDecisionIsNotAClosedLease (R1): a stale `once` (or empty-scope) APPROVED row is not a lease: it
// is not closed, and it mints once.
func TestPG_Lease_OnceDecisionIsNotAClosedLease(t *testing.T) {
	for _, scope := range []types.ApprovalScope{types.ScopeOnce, ""} {
		t.Run(fmt.Sprintf("scope=%q", scope), func(t *testing.T) {
			f, gid := newLeasePG(t)
			f.lease(gid, stampRun, scope, false)
			f.edit(false)
			if err := f.mint(f.proxy(), gid); err != nil || len(f.cancels()) != 0 || len(f.rows(gid)) != 1 {
				t.Fatalf("MintForGrant = %v, %d cancel rows, %d rows; want a mint, 0, 1", err, len(f.cancels()), len(f.rows(gid)))
			}
		})
	}
}

// TestPG_Lease_TwoContenders (h): B holds the lease from its raise, the edit commits, A closes the lease and raises
// the replacement P. B's hinted mint gives errLeaseEnded, and B's MintForGrant answers P, with one cancel row.
func TestPG_Lease_TwoContenders(t *testing.T) {
	f, gid := newLeasePG(t)
	lease := f.lease(gid, stampRun, types.ScopeRun, true)
	proxy := f.proxy()
	held, err := f.b.ensureApproval(proxy, gid, f.runID, f.spec)
	if err != nil || held.ID != lease || held.State != types.ApprovalApproved {
		t.Fatalf("B's raise = %+v, %v; want the lease", held, err)
	}
	f.edit(false)
	kind, a := f.outcome(proxy, gid)
	if kind != "pending" || a.ApprovalID == lease {
		t.Fatalf("A's MintForGrant = %s %v, want pending with the replacement", kind, a)
	}
	if _, err := f.b.mint(proxy, callerFor(f.runID), gid, lease); !errors.Is(err, errLeaseEnded) {
		t.Fatalf("B's hinted mint = %v, want errLeaseEnded", err)
	}
	kind, b := f.outcome(proxy, gid)
	if kind != "pending" || b.ApprovalID != a.ApprovalID {
		t.Fatalf("B's MintForGrant = %s %v, want the replacement %s", kind, b, a.ApprovalID)
	}
	if n := len(f.cancels()); n != 1 || len(f.rows(gid)) != 2 {
		t.Fatalf("%d cancel rows, %d approvals; want 1 and 2", n, len(f.rows(gid)))
	}
}
