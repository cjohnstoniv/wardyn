// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package broker

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/testutil/approvaltest"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The approval gate on real tables. broker_test.go's TestEnsureApproval_* pin the branch order of
// ensureApproval against a fake; these pin the SQL under it (run_mcp_sandboxes.grant_ids, the policy-currency
// function, the stamped columns) and the answer the broker gives for each pairing of caller and stored row.
// The interleavings are in approval_gate_race_pg_test.go. The branch order, as A3a wrote it:
//
//  1. read the newest live row
//  2. DENIED or CANCELLED is returned to every raiser
//  3. the raiser must be the grant's subject (checkGrantSubject), once
//  4. an APPROVED row, or a current PENDING one, stamped for another subject is refused
//  5. a non-PENDING or current row is returned
//  6. a stale PENDING row is closed by compare-and-set, then read again
//  7. with no row, INSERT, then read again

const (
	gateRunDigest = "run-d1" // the digest of the run's one generation, which is generation 1
	gateMCPDigest = "mcp-d1" // the sealed policy digest of every sandbox row the tests insert
)

// gateStamp is the (generation, digest, MCP key) a stored row carries.
type gateStamp struct {
	gen         int
	digest, key string
}

var (
	stampRun       = gateStamp{1, gateRunDigest, ""} // the run's proxy, current
	stampRunBare   = gateStamp{1, "", ""}            // the run's proxy, as the pre-stamp tests seed it
	stampFiles     = gateStamp{0, gateMCPDigest, "files"}
	stampFilesOld  = gateStamp{0, "mcp-d0", "files"} // `files` under a digest its sandbox no longer has
	stampOther     = gateStamp{0, gateMCPDigest, "other"}
	stampLegacy    = gateStamp{}                       // a row from before stamps: no generation, digest or key
	stampStaleRun  = gateStamp{7, gateRunDigest, ""}   // a generation the run never had
	stampStaleKeys = gateStamp{0, "mcp-gone", "other"} // `other` has no sandbox row, so its stamp is never current
)

// gateRow is one stored credential approval of a grant.
type gateRow struct {
	ID                                        uuid.UUID
	State                                     types.ApprovalState
	Gen                                       int
	Digest, Key, MintedJTI, Reason, DecidedBy string
}

// gateFixture is one run with its gated github grants, its sandboxes and a broker on the real pool.
type gateFixture struct {
	t     *testing.T
	pool  *pgxpool.Pool
	ctx   context.Context
	runID uuid.UUID
	jti   string // the run token's id: agent_runs.token_jti, and every sandbox row's cp_token_jti
	spec  types.GrantSpec
	au    *fakeAudit
	gh    *FakeGitHubMinter
	b     *Broker
	raise context.Context // the proxy's request context, built once, before any concurrent writer
}

func newGateFixture(t *testing.T) *gateFixture {
	t.Helper()
	pool := pgPool(t)
	ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
	t.Cleanup(cancel)
	f := &gateFixture{t: t, pool: pool, ctx: ctx, runID: uuid.New(), au: &fakeAudit{}, gh: &FakeGitHubMinter{Token: "ghs_gate"}}
	f.jti = "gate-" + f.runID.String()
	f.spec = types.GrantSpec{Kind: types.GrantGitHubToken, Scope: pgGithubScope(t), RequiresApproval: true, TTLSeconds: 600}
	seedRun(ctx, t, pool, f.runID)
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM agent_runs WHERE id=$1`, f.runID) })
	f.exec(`UPDATE agent_runs SET token_jti=$2, policy_digest=$3 WHERE id=$1`, f.runID, f.jti, gateRunDigest)
	f.b = New(NewPgxStore(pool), nil, f.au, nil, f.gh)
	return f
}

func (f *gateFixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(f.ctx, sql, args...); err != nil {
		f.t.Fatalf("%s: %v", sql, err)
	}
}

// revive makes generation 2 the run's current one, under a token of its own, before the proxy's context is built.
func (f *gateFixture) revive() {
	f.t.Helper()
	if f.raise != nil {
		f.t.Fatal("revive after the proxy's context was built")
	}
	gens := fmt.Sprintf(`[{"generation":1,"digest":"run-d0","token_ids":["old-%s"]},{"generation":2,"digest":"run-d2","token_ids":["%s"]}]`, f.jti, f.jti)
	f.exec(`UPDATE agent_runs SET policy_generations=$2::jsonb, policy_digest='run-d2' WHERE id=$1`, f.runID, gens)
}

// proxy is the run's own proxy's request context.
func (f *gateFixture) proxy() context.Context {
	f.t.Helper()
	if f.raise == nil {
		f.raise = approvaltest.RaiseCtx(f.ctx, f.t, f.pool, f.runID)
	}
	return f.raise
}

// mcp is the request context of the MCP server key's proxy: the run's token and the server's key.
func (f *gateFixture) mcp(key string) context.Context { return audit.WithMCPSandbox(f.proxy(), key) }

func (f *gateFixture) grant() uuid.UUID {
	f.t.Helper()
	return pgSeedGrant(f.ctx, f.t, f.pool, f.runID, f.spec)
}

// sandbox inserts a ready sandbox row of server key whose stored grant ids are grants.
func (f *gateFixture) sandbox(key string, ordinal int, grants ...uuid.UUID) {
	f.t.Helper()
	ids := make([]string, len(grants))
	for i, g := range grants {
		ids[i] = g.String()
	}
	f.exec(`INSERT INTO run_mcp_sandboxes (run_id, ordinal, server_key, state, policy_digest, cp_token_jti, grant_ids)
		VALUES ($1, $2, $3, 'ready', $4, $5, $6::text[]::uuid[])`, f.runID, ordinal, key, gateMCPDigest, f.jti, ids)
}

// holdBoth adds grant to the stored grant ids of every sandbox row of the run.
func (f *gateFixture) holdBoth(grant uuid.UUID) {
	f.t.Helper()
	f.exec(`UPDATE run_mcp_sandboxes SET grant_ids = array_append(grant_ids, $2::uuid) WHERE run_id = $1`, f.runID, grant)
}

// rowSpec is a stored approval to seed. age places it that long before now, so the order of two rows is explicit.
type rowSpec struct {
	state             types.ApprovalState
	stamp             gateStamp
	decidedBy, reason string
	age               time.Duration
}

func (f *gateFixture) row(grant uuid.UUID, s rowSpec) uuid.UUID {
	f.t.Helper()
	id := uuid.New()
	f.exec(`INSERT INTO approvals (id, run_id, grant_id, kind, requested_scope, state, policy_generation, policy_digest, policy_mcp_server,
			decided_by, reason, requested_at)
		VALUES ($1, $2, $3, 'credential', $4, $5, $6, $7, $8, $9, $10, now() - make_interval(secs => $11))`,
		id, f.runID, grant, []byte(f.spec.Scope), string(s.state), s.stamp.gen, s.stamp.digest, s.stamp.key, s.decidedBy, s.reason, s.age.Seconds())
	return id
}

// rows reads the credential approvals of grant, oldest first.
func (f *gateFixture) rows(grant uuid.UUID) []gateRow {
	f.t.Helper()
	q, err := f.pool.Query(f.ctx, `SELECT id, state, policy_generation, policy_digest, policy_mcp_server, minted_jti, reason, decided_by
		FROM approvals WHERE grant_id = $1 AND kind = 'credential' ORDER BY requested_at, id`, grant)
	if err != nil {
		f.t.Fatalf("read the approvals: %v", err)
	}
	defer q.Close()
	var out []gateRow
	for q.Next() {
		var r gateRow
		if err := q.Scan(&r.ID, &r.State, &r.Gen, &r.Digest, &r.Key, &r.MintedJTI, &r.Reason, &r.DecidedBy); err != nil {
			f.t.Fatalf("scan an approval: %v", err)
		}
		out = append(out, r)
	}
	if err := q.Err(); err != nil {
		f.t.Fatal(err)
	}
	return out
}

func (f *gateFixture) rowByID(grant, id uuid.UUID) gateRow {
	f.t.Helper()
	for _, r := range f.rows(grant) {
		if r.ID == id {
			return r
		}
	}
	f.t.Fatalf("approval %s is gone", id)
	return gateRow{}
}

func (f *gateFixture) pendingRows(grant uuid.UUID) []gateRow {
	f.t.Helper()
	var out []gateRow
	for _, r := range f.rows(grant) {
		if r.State == types.ApprovalPending {
			out = append(out, r)
		}
	}
	return out
}

// mintAudits counts the run's credential.mint rows of any outcome in audit_events.
func (f *gateFixture) mintAudits() int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(f.ctx, `SELECT count(*) FROM audit_events WHERE run_id = $1 AND action = 'credential.mint'`, f.runID).Scan(&n); err != nil {
		f.t.Fatalf("count the mint audits: %v", err)
	}
	return n
}

// cancels reads the run's approval.cancel rows from audit_events, oldest first: the broker writes them in the
// close's own transaction, so they are not on the fake recorder.
func (f *gateFixture) cancels() []types.AuditEvent {
	f.t.Helper()
	rows, err := f.pool.Query(f.ctx, `SELECT actor_type, actor, target, outcome, data FROM audit_events
		WHERE run_id = $1 AND action = 'approval.cancel' ORDER BY seq`, f.runID)
	if err != nil {
		f.t.Fatalf("read the approval.cancel rows: %v", err)
	}
	defer rows.Close()
	var out []types.AuditEvent
	for rows.Next() {
		ev := types.AuditEvent{Action: "approval.cancel", RunID: &f.runID}
		var actorType string
		if err := rows.Scan(&actorType, &ev.Actor, &ev.Target, &ev.Outcome, &ev.Data); err != nil {
			f.t.Fatalf("scan an approval.cancel row: %v", err)
		}
		ev.ActorType = types.ActorType(actorType)
		out = append(out, ev)
	}
	if err := rows.Err(); err != nil {
		f.t.Fatalf("read the approval.cancel rows: %v", err)
	}
	return out
}

func (f *gateFixture) mint(ctx context.Context, grant uuid.UUID) error {
	_, err := f.b.MintForGrant(ctx, callerFor(f.runID), grant)
	return err
}

// outcome runs a mint and names what it meant for the approval (minted, pending, denied or unknown).
func (f *gateFixture) outcome(ctx context.Context, grant uuid.UUID) (string, ErrApprovalPending) {
	f.t.Helper()
	return resultOf(f.t, f.mint(ctx, grant))
}

// wantNoMint fails unless nothing minted: no token call, no single-use burn, no credential.mint row anywhere.
func (f *gateFixture) wantNoMint(grant uuid.UUID) {
	f.t.Helper()
	for _, r := range f.rows(grant) {
		if r.MintedJTI != "" {
			f.t.Fatalf("approval %s was burned (minted_jti %q)", r.ID, r.MintedJTI)
		}
	}
	if f.gh.Calls != 0 || f.mintAudits() != 0 || len(f.au.byAction("credential.mint")) != 0 {
		f.t.Fatalf("a refused raiser minted: %d token calls, %d credential.mint rows, %d denied rows",
			f.gh.Calls, f.mintAudits(), len(f.au.byAction("credential.mint")))
	}
}

// wantMinted checks one mint of approval id: its burn, one success row, one token call.
func (f *gateFixture) wantMinted(grant, id uuid.UUID, err error) {
	f.t.Helper()
	if err != nil {
		f.t.Fatalf("MintForGrant: %v, want a mint", err)
	}
	r := f.rowByID(grant, id)
	if r.MintedJTI == "" || f.gh.Calls != 1 || f.mintAudits() != 1 {
		f.t.Fatalf("minted_jti %q, %d token calls, %d credential.mint rows; want the burn, one call, one row", r.MintedJTI, f.gh.Calls, f.mintAudits())
	}
	if n := countMintAudits(f.ctx, f.t, f.pool, f.runID, "success"); n != 1 {
		f.t.Fatalf("success mint rows = %d, want 1", n)
	}
}

// wantUntouched fails unless the grant holds exactly the rows it did: the count, every state, no cancel row.
func (f *gateFixture) wantUntouched(grant uuid.UUID, before []gateRow) {
	f.t.Helper()
	after := f.rows(grant)
	if len(after) != len(before) || len(f.cancels()) != 0 {
		f.t.Fatalf("rows %d -> %d, %d approval.cancel rows; want neither a row nor a close", len(before), len(after), len(f.cancels()))
	}
	for i := range after {
		if after[i] != before[i] {
			f.t.Fatalf("row %d changed: %+v -> %+v", i, before[i], after[i])
		}
	}
}

// wantUnknown runs a mint and demands types.ErrApprovalPolicyUnknown, no id, no mint and nothing written.
func (f *gateFixture) wantUnknown(ctx context.Context, grant uuid.UUID) {
	f.t.Helper()
	before := f.rows(grant)
	got, pend := f.outcome(ctx, grant)
	if got != "unknown" || pend.ApprovalID != uuid.Nil {
		f.t.Fatalf("outcome = %s (id %s), want unknown with no id", got, pend.ApprovalID)
	}
	f.wantUntouched(grant, before)
	f.wantNoMint(grant)
}

// TestPG_ApprovalGate_GrantHeldBySandbox_RunTokenRefused (G1): a sandbox of the run holds the grant, so the run's
// proxy is not its subject. It meets an APPROVED row, nothing, and a PENDING one, and gets no answer from any.
func TestPG_ApprovalGate_GrantHeldBySandbox_RunTokenRefused(t *testing.T) {
	for name, seed := range map[string]*rowSpec{
		"an APPROVED row": {state: types.ApprovalApproved, stamp: stampRunBare},
		"a PENDING row":   {state: types.ApprovalPending, stamp: stampRun},
		"no row":          nil,
	} {
		t.Run(name, func(t *testing.T) {
			f := newGateFixture(t)
			gid := f.grant()
			f.sandbox("files", 0, gid)
			if seed != nil {
				f.row(gid, *seed)
			}
			f.wantUnknown(f.proxy(), gid)
		})
	}
}

// TestPG_ApprovalGate_MCPCallerNotHoldingTheGrant (G2): an MCP caller whose server holds another grant, and one
// for a grant no server holds, are refused and no PENDING row is inserted.
func TestPG_ApprovalGate_MCPCallerNotHoldingTheGrant(t *testing.T) {
	for _, c := range []struct {
		name      string
		heldBy    string // the server whose sandbox row stores the grant; "" none
		callerOwn bool   // the caller's sandbox row stores another grant
	}{
		{"the caller's server holds another grant, a second server holds this one", "other", true},
		{"the caller's server holds another grant, no server holds this one", "", true},
		{"no server holds the grant and the caller's holds none", "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newGateFixture(t)
			gid, elsewhere := f.grant(), f.grant()
			if c.callerOwn {
				f.sandbox("files", 0, elsewhere)
			} else {
				f.sandbox("files", 0)
			}
			if c.heldBy == "other" {
				f.sandbox("other", 1, gid)
			} else {
				f.sandbox("other", 1)
			}
			f.wantUnknown(f.mcp("files"), gid)
			if n := len(f.pendingRows(gid)); n != 0 {
				t.Fatalf("%d PENDING rows inserted for a refused caller", n)
			}
		})
	}
}

// TestPG_ApprovalGate_GrantSubjectTable (G3): the `$3::uuid = ANY(grant_ids)` read with
// `($2::text = ” OR server_key = $2)`, on one run with several sandbox rows (one server with two, each with
// several grants) and several grants. Every caller against every grant: the read itself, then the mint's answer.
func TestPG_ApprovalGate_GrantSubjectTable(t *testing.T) {
	f := newGateFixture(t)
	byFiles0, byFiles1, byOther, byNone, unrelated := f.grant(), f.grant(), f.grant(), f.grant(), f.grant()
	f.sandbox("files", 0, byFiles0, unrelated)
	f.sandbox("files", 1, byFiles1)
	f.sandbox("other", 2, byOther, unrelated)
	f.sandbox("idle", 3)
	holder := map[uuid.UUID]string{byFiles0: "files", byFiles1: "files", byOther: "other", byNone: ""}
	for _, caller := range []string{"", "files", "other", "idle"} { // "" is the run's proxy
		for gid, held := range holder {
			name := fmt.Sprintf("caller %q, grant held by %q", caller, held)
			var anyHolds, callerHolds bool
			if err := f.pool.QueryRow(f.ctx, mcpHoldsGrantSQL, f.runID, "", gid).Scan(&anyHolds); err != nil {
				t.Fatalf("%s: read any server: %v", name, err)
			}
			if err := f.pool.QueryRow(f.ctx, mcpHoldsGrantSQL, f.runID, caller, gid).Scan(&callerHolds); err != nil {
				t.Fatalf("%s: read the caller's server: %v", name, err)
			}
			if anyHolds != (held != "") || callerHolds != (held != "" && (caller == "" || held == caller)) {
				t.Fatalf("%s: mcpHoldsGrantSQL any=%v caller=%v, want any=%v", name, anyHolds, callerHolds, held != "")
			}
			own := (caller == "" && held == "") || (caller != "" && held == caller)
			ctx := f.proxy()
			if caller != "" {
				ctx = f.mcp(caller)
			}
			f.exec(`DELETE FROM approvals WHERE grant_id = $1`, gid)
			got, pend := f.outcome(ctx, gid)
			rows := f.rows(gid)
			switch {
			case own && (got != "pending" || len(rows) != 1 || rows[0].ID != pend.ApprovalID || rows[0].Key != caller):
				t.Fatalf("%s: outcome %s, rows %+v; want one PENDING row of the caller", name, got, rows)
			case !own && (got != "unknown" || len(rows) != 0):
				t.Fatalf("%s: outcome %s, %d rows; want unknown and no row", name, got, len(rows))
			}
			f.wantNoMint(gid)
		}
	}
}

// TestPG_ApprovalGate_RunStampedApprovedMeetsOwningServer (S1): an APPROVED row stamped for the run's proxy
// (generation 1, key ”) meets the MCP server that holds the grant. It is refused, with no mint and no burn.
func TestPG_ApprovalGate_RunStampedApprovedMeetsOwningServer(t *testing.T) {
	f := newGateFixture(t)
	gid := f.grant()
	f.sandbox("files", 0, gid)
	f.row(gid, rowSpec{state: types.ApprovalApproved, stamp: stampRunBare})
	f.wantUnknown(f.mcp("files"), gid)
}

// TestPG_ApprovalGate_FilesStampedApprovedRefusedToOthers (S2): an APPROVED row stamped for `files` meets the
// run's proxy (no sandbox holds the grant) and then another server that holds it. Both are refused.
func TestPG_ApprovalGate_FilesStampedApprovedRefusedToOthers(t *testing.T) {
	t.Run("the run's proxy", func(t *testing.T) {
		f := newGateFixture(t)
		gid := f.grant()
		f.sandbox("files", 0)
		f.row(gid, rowSpec{state: types.ApprovalApproved, stamp: stampFiles})
		f.wantUnknown(f.proxy(), gid)
	})
	t.Run("another server that holds the grant", func(t *testing.T) {
		f := newGateFixture(t)
		gid := f.grant()
		f.sandbox("files", 0)
		f.sandbox("other", 1, gid)
		f.row(gid, rowSpec{state: types.ApprovalApproved, stamp: stampFiles})
		f.wantUnknown(f.mcp("other"), gid)
	})
}

// TestPG_ApprovalGate_CurrentPendingRowOfAnotherSubject (S3): a current PENDING row, in every pairing of the run's
// proxy, `files` and `other`. A raiser's own row comes back with its id. Another subject's row is never returned
// or closed: no id, and the row is as it was.
func TestPG_ApprovalGate_CurrentPendingRowOfAnotherSubject(t *testing.T) {
	for _, c := range []struct {
		name   string
		raiser string // "" is the run's proxy
		row    gateStamp
		want   string
	}{
		{"run vs run", "", stampRun, "pending"},
		{"run vs files", "", stampFiles, "unknown"},
		{"run vs other", "", stampOther, "unknown"},
		{"files vs files", "files", stampFiles, "pending"},
		{"files vs run", "files", stampRun, "unknown"},
		{"files vs other", "files", stampOther, "unknown"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newGateFixture(t)
			gid := f.grant()
			if c.raiser == "files" {
				f.sandbox("files", 0, gid)
			} else {
				f.sandbox("files", 0)
			}
			f.sandbox("other", 1)
			existing := f.row(gid, rowSpec{state: types.ApprovalPending, stamp: c.row})
			ctx := f.proxy()
			if c.raiser != "" {
				ctx = f.mcp(c.raiser)
			}
			if c.want == "unknown" {
				f.wantUnknown(ctx, gid)
				return
			}
			before := f.rows(gid)
			got, pend := f.outcome(ctx, gid)
			if got != "pending" || pend.ApprovalID != existing {
				t.Fatalf("outcome %s, id %s; want pending with the row's id %s", got, pend.ApprovalID, existing)
			}
			f.wantUntouched(gid, before)
		})
	}
}

// TestPG_ApprovalGate_OwnersApprovedRowMints (P1): the owning server meets its own APPROVED row, including one
// stamped under a digest its sandbox no longer has, and mints it.
func TestPG_ApprovalGate_OwnersApprovedRowMints(t *testing.T) {
	for name, stamp := range map[string]gateStamp{"its own digest": stampFiles, "an older digest": stampFilesOld} {
		t.Run(name, func(t *testing.T) {
			f := newGateFixture(t)
			gid := f.grant()
			f.sandbox("files", 0, gid)
			id := f.row(gid, rowSpec{state: types.ApprovalApproved, stamp: stamp})
			minted, err := f.b.MintForGrant(f.mcp("files"), callerFor(f.runID), gid)
			f.wantMinted(gid, id, err)
			if minted.ApprovalID != id || f.rowByID(gid, id).MintedJTI != minted.JTI {
				t.Fatalf("minted approval %s jti %q; stored %q, want approval %s", minted.ApprovalID, minted.JTI, f.rowByID(gid, id).MintedJTI, id)
			}
			f.wantOnlyRow(gid)
		})
	}
}

// TestPG_ApprovalGate_RunProxyApprovedBeforeReviveMints (P2): the run revived to generation 2 after its proxy's
// approval, which is stamped generation 1. The same proxy mints it: an APPROVED row is the proxy's answer
// whatever generation it was raised under.
func TestPG_ApprovalGate_RunProxyApprovedBeforeReviveMints(t *testing.T) {
	f := newGateFixture(t)
	f.revive()
	gid := f.grant()
	id := f.row(gid, rowSpec{state: types.ApprovalApproved, stamp: gateStamp{1, "run-d0", ""}})
	_, err := f.b.MintForGrant(f.proxy(), callerFor(f.runID), gid)
	f.wantMinted(gid, id, err)
	f.wantOnlyRow(gid)
}

// TestPG_ApprovalGate_UnstampedApprovedRowMints (P3): a wholly unstamped legacy APPROVED row has no subject on
// it, so grant ownership alone decides: the run's proxy mints it when no sandbox holds the grant, and the owning
// server mints it when its sandbox does.
func TestPG_ApprovalGate_UnstampedApprovedRowMints(t *testing.T) {
	t.Run("the run's proxy, no sandbox holds the grant", func(t *testing.T) {
		f := newGateFixture(t)
		gid := f.grant()
		f.sandbox("files", 0)
		id := f.row(gid, rowSpec{state: types.ApprovalApproved, stamp: stampLegacy})
		_, err := f.b.MintForGrant(f.proxy(), callerFor(f.runID), gid)
		f.wantMinted(gid, id, err)
		f.wantOnlyRow(gid)
	})
	t.Run("the owning server", func(t *testing.T) {
		f := newGateFixture(t)
		gid := f.grant()
		f.sandbox("files", 0, gid)
		id := f.row(gid, rowSpec{state: types.ApprovalApproved, stamp: stampLegacy})
		_, err := f.b.MintForGrant(f.mcp("files"), callerFor(f.runID), gid)
		f.wantMinted(gid, id, err)
		f.wantOnlyRow(gid)
	})
}

// TestPG_ApprovalGate_RefusalIsDecisiveForEveryRaiser (P4): a caller that is not the grant's subject meets a
// DENIED row or a run-end CANCELLED one and is told so, with the row's id and reason. Step 2 comes before step 3.
func TestPG_ApprovalGate_RefusalIsDecisiveForEveryRaiser(t *testing.T) {
	denied := rowSpec{state: types.ApprovalDenied, stamp: stampRun, decidedBy: "alice", reason: "not today"}
	killed := rowSpec{state: types.ApprovalCancelled, stamp: stampRun, decidedBy: "system", reason: "run_killed"}
	for _, c := range []struct {
		name   string
		heldBy string // "" no sandbox holds the grant, else the holding server
		raiser string // "" is the run's proxy
		row    rowSpec
	}{
		{"DENIED, the run's proxy while a server holds the grant", "files", "", denied},
		{"DENIED, an MCP server while no sandbox holds the grant", "", "files", denied},
		{"DENIED, an MCP server while another holds the grant", "other", "files", denied},
		{"CANCELLED by the run's end, the run's proxy while a server holds the grant", "files", "", killed},
		{"CANCELLED by the run's end, an MCP server while no sandbox holds the grant", "", "files", killed},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newGateFixture(t)
			gid := f.grant()
			f.sandbox("files", 0)
			f.sandbox("other", 1)
			if c.heldBy != "" {
				f.exec(`UPDATE run_mcp_sandboxes SET grant_ids = ARRAY[$3::uuid] WHERE run_id = $1 AND server_key = $2`, f.runID, c.heldBy, gid)
			}
			id := f.row(gid, c.row)
			ctx := f.proxy()
			if c.raiser != "" {
				ctx = f.mcp(c.raiser)
			}
			before := f.rows(gid)
			err := f.mint(ctx, gid)
			var den ErrApprovalDenied
			if !errors.As(err, &den) || den.ApprovalID != id || den.Reason != c.row.reason {
				t.Fatalf("MintForGrant = %v, want ErrApprovalDenied for %s with reason %q", err, id, c.row.reason)
			}
			f.wantUntouched(gid, before)
			f.wantNoMint(gid)
		})
	}
}

// TestPG_ApprovalGate_LegacyPendingRowWhereASandboxHoldsTheGrant (L1): a PENDING row from before stamps
// (generation 0, digest ”, key ”), the grant held by `files`. The owning server closes it and raises again,
// stamped for itself; the run's proxy is refused and the row is untouched.
func TestPG_ApprovalGate_LegacyPendingRowWhereASandboxHoldsTheGrant(t *testing.T) {
	t.Run("the owning MCP server", func(t *testing.T) {
		f := newGateFixture(t)
		gid := f.grant()
		f.sandbox("files", 0, gid)
		legacy := f.row(gid, rowSpec{state: types.ApprovalPending, stamp: stampLegacy, age: time.Minute})
		got, pend := f.outcome(f.mcp("files"), gid)
		if got != "pending" || pend.ApprovalID == legacy || pend.ApprovalID == uuid.Nil {
			t.Fatalf("outcome %s, id %s (the legacy row's %s); want a new pending id", got, pend.ApprovalID, legacy)
		}
		f.wantClosedForPolicy(gid, legacy)
		f.wantRaised(gid, pend.ApprovalID, gateStamp{0, gateMCPDigest, "files"})
		f.wantNoMint(gid)
	})
	t.Run("the run's proxy", func(t *testing.T) {
		f := newGateFixture(t)
		gid := f.grant()
		f.sandbox("files", 0, gid)
		f.row(gid, rowSpec{state: types.ApprovalPending, stamp: stampLegacy})
		f.wantUnknown(f.proxy(), gid)
	})
}

// TestPG_ApprovalGate_LegacyPendingRowWhereNoSandboxHoldsTheGrant (L2): the same row with no sandbox holding
// the grant. The run's proxy closes it and raises again, with one cancel; an MCP caller is refused.
func TestPG_ApprovalGate_LegacyPendingRowWhereNoSandboxHoldsTheGrant(t *testing.T) {
	t.Run("the run's proxy", func(t *testing.T) {
		f := newGateFixture(t)
		gid := f.grant()
		f.sandbox("files", 0)
		legacy := f.row(gid, rowSpec{state: types.ApprovalPending, stamp: stampLegacy, age: time.Minute})
		got, pend := f.outcome(f.proxy(), gid)
		if got != "pending" || pend.ApprovalID == legacy || pend.ApprovalID == uuid.Nil {
			t.Fatalf("outcome %s, id %s (the legacy row's %s); want a new pending id", got, pend.ApprovalID, legacy)
		}
		f.wantClosedForPolicy(gid, legacy)
		f.wantRaised(gid, pend.ApprovalID, gateStamp{1, gateRunDigest, ""})
		f.wantNoMint(gid)
	})
	t.Run("an MCP caller", func(t *testing.T) {
		f := newGateFixture(t)
		gid := f.grant()
		f.sandbox("files", 0)
		f.row(gid, rowSpec{state: types.ApprovalPending, stamp: stampLegacy})
		f.wantUnknown(f.mcp("files"), gid)
	})
}

// wantClosedForPolicy checks the broker's close of row id: CANCELLED by the system for policy_changed, with the
// one approval.cancel row of that close.
func (f *gateFixture) wantClosedForPolicy(grant, id uuid.UUID) {
	f.t.Helper()
	r := f.rowByID(grant, id)
	if r.State != types.ApprovalCancelled || r.DecidedBy != "system" || r.Reason != "policy_changed" {
		f.t.Fatalf("row %s = %+v, want CANCELLED by the system for policy_changed", id, r)
	}
	assertPolicyCancelRow(f.t, f.cancels(), f.runID, id)
}

// wantRaised checks the grant's one PENDING row: id, stamped as want.
func (f *gateFixture) wantRaised(grant, id uuid.UUID, want gateStamp) {
	f.t.Helper()
	p := f.pendingRows(grant)
	if len(p) != 1 || p[0].ID != id || (gateStamp{p[0].Gen, p[0].Digest, p[0].Key}) != want {
		f.t.Fatalf("PENDING rows = %+v, want one: %s stamped %+v", p, id, want)
	}
}

// wantOnlyRow checks that a mint of an APPROVED row left the one row: none raised, none closed.
func (f *gateFixture) wantOnlyRow(grant uuid.UUID) {
	f.t.Helper()
	if n := len(f.rows(grant)); n != 1 || len(f.cancels()) != 0 {
		f.t.Fatalf("%d rows, %d approval.cancel rows; want the one approved row and no close", n, len(f.cancels()))
	}
}
