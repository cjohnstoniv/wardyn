// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package broker

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"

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

// TestPG_Lease_EditWaitsForTheMint (order 2): the mint holds its subject's share lock while it waits for the audit
// chain. An edit that starts then waits for the run row, so the mint commits first, and the next raise closes the
// lease.
func TestPG_Lease_EditWaitsForTheMint(t *testing.T) {
	f, gid := newLeasePG(t)
	lease := f.lease(gid, stampRun, types.ScopeRun, true)
	proxy := f.proxy()

	blocker := testutil.PGConn(t, f.pool)
	btx, err := blocker.Begin(f.ctx)
	if err != nil {
		t.Fatalf("begin the chain-lock holder: %v", err)
	}
	defer btx.Rollback(f.ctx) //nolint:errcheck // committed below on the happy path
	if _, err := btx.Exec(f.ctx, `SELECT pg_advisory_xact_lock($1)`, db.AuditChainLockKey); err != nil {
		t.Fatalf("take the chain lock: %v", err)
	}

	minted := make(chan error, 1)
	go func() { _, err := f.b.MintForGrant(proxy, callerFor(f.runID), gid); minted <- err }()
	waitFor(t, f, minted, `SELECT count(*) FROM pg_locks
		WHERE locktype = 'advisory' AND NOT granted AND objsubid = 1
		  AND classid::bigint = $1::bigint >> 32 AND objid::bigint = $1::bigint & 4294967295
		  AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`, db.AuditChainLockKey)

	edited := make(chan error, 1)
	go func() {
		_, err := f.pool.Exec(f.ctx, editSQL, f.runID, editGens(f.jti, false))
		edited <- err
	}()
	waitFor(t, f, edited, `SELECT count(*) FROM pg_stat_activity
		WHERE datname = current_database() AND wait_event_type = 'Lock' AND query LIKE 'UPDATE agent_runs SET policy_generations%'`)

	if err := btx.Commit(f.ctx); err != nil {
		t.Fatalf("release the chain lock: %v", err)
	}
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
