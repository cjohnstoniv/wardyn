// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Postgres-backed tests for the approval policy stamp (migrations 0454 and 0455, store_approval_policy.go): the
// SQL rule approval_policy_current and its parity with Go, the decide fence, the raise gate in both of its modes,
// the poll and rejoin closes, the stamp-keyed PENDING index, and what an older writer can still do. The commit
// orders and the concurrent cases are in approval_policy_order_pg_test.go. Guarded by WARDYN_TEST_PG; skipped
// cleanly when unset.
package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

var (
	apApprove = types.ApprovalDecision{State: types.ApprovalApproved, DecidedBy: "u"}
	apDeny    = types.ApprovalDecision{State: types.ApprovalDenied, DecidedBy: "u"}
)

// apHostScope is an egress hold's scope for host.
func apHostScope(host string) json.RawMessage {
	return json.RawMessage(`{"host":"` + host + `","mode":"wait_for_review"}`)
}

// apGens is a policy_generations value from compact specs "N[:tok,tok][!]": generation N with digest dN and the
// listed token ids, abandoned when the spec ends in "!". No specs is a run never revived ([]).
func apGens(specs ...string) string {
	gens := make([]types.PolicyGeneration, 0, len(specs))
	for _, s := range specs {
		abandoned := strings.HasSuffix(s, "!")
		num, toks, _ := strings.Cut(strings.TrimSuffix(s, "!"), ":")
		n, err := strconv.Atoi(num)
		if err != nil {
			panic("apGens: " + s)
		}
		g := types.PolicyGeneration{Generation: n, Digest: "d" + num, Abandoned: abandoned}
		if toks != "" {
			g.TokenIDs = strings.Split(toks, ",")
		}
		gens = append(gens, g)
	}
	out, _ := json.Marshal(gens)
	return string(out)
}

// apRun is a RUNNING run whose policy_digest is d1, with policy generations gens (apGens) and live token liveJTI
// (agent_runs.token_jti; NULL when ""). starts are its proxy start rows, "N:state" each.
func apRun(t *testing.T, ctx context.Context, pool *pgxpool.Pool, gens, liveJTI string, starts ...string) uuid.UUID {
	t.Helper()
	runID := persistRun(t, ctx, pool, newRun(types.RunRunning)).ID
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET policy_digest = 'd1', policy_generations = $2::jsonb,
		token_jti = NULLIF($3, '') WHERE id = $1`, runID, gens, liveJTI); err != nil {
		t.Fatalf("seed run policy: %v", err)
	}
	for _, s := range starts {
		num, state, _ := strings.Cut(s, ":")
		gen, err := strconv.Atoi(num)
		if err != nil {
			t.Fatalf("start %q: %v", s, err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO run_proxy_starts (run_id, generation, jti, mode, state)
			VALUES ($1, $2, 'start-jti', 'expected', $3)`, runID, gen, state); err != nil {
			t.Fatalf("seed start %q: %v", s, err)
		}
	}
	return runID
}

// apInPlaceRun is a one-generation run (digest d1) whose proxy, on token T1, confirmed its start, and the context
// that proxy raises under. Its raises stamp (1, d1).
func apInPlaceRun(t *testing.T, ctx context.Context, pool *pgxpool.Pool) (uuid.UUID, context.Context) {
	t.Helper()
	runID := apRun(t, ctx, pool, apGens(), "T1", "1:enforced")
	return runID, audit.WithPolicyToken(ctx, runID, "T1")
}

// apEditInPlace advances runID to generation 2 (digest d2) as an in-place egress edit does: the same proxy, T1,
// enforces it, and its start is confirmed. T1's raises then stamp (2, d2), and a (1, d1) row is stale.
func apEditInPlace(t *testing.T, ctx context.Context, pool *pgxpool.Pool, runID uuid.UUID) {
	t.Helper()
	gen, err := store.NewPG(pool).AdvanceRunPolicyGeneration(ctx, runID, store.PolicySlot{Generation: 1}, "d2",
		[]string{"T1"}, types.InPlaceEditMarkerPrefix+"a", nil)
	if err != nil || gen != 2 {
		t.Fatalf("advance: %d, %v; want generation 2", gen, err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO run_proxy_starts (run_id, generation, jti, mode, state)
		VALUES ($1, 2, 'edit-a', 'expected', 'enforced')`, runID); err != nil {
		t.Fatalf("seed the edit's start: %v", err)
	}
}

// apSandbox seeds one MCP sandbox row of runID for server key.
func apSandbox(t *testing.T, ctx context.Context, pool *pgxpool.Pool, runID uuid.UUID, ordinal int, key, state, digest, jti, prev string) {
	t.Helper()
	if _, err := pool.Exec(ctx, `INSERT INTO run_mcp_sandboxes (run_id, ordinal, server_key, state, policy_digest, cp_token_jti,
		prev_cp_token_jti) VALUES ($1, $2, $3, $4, $5, $6, NULLIF($7, ''))`, runID, ordinal, key, state, digest, jti, prev); err != nil {
		t.Fatalf("seed sandbox %s/%d: %v", key, ordinal, err)
	}
}

// apMCP is the context server key's proxy raises under, as the MCP door builds it: the run token jti, then the key.
func apMCP(ctx context.Context, runID uuid.UUID, key, jti string) context.Context {
	return audit.WithMCPSandbox(audit.WithPolicyToken(ctx, runID, jti), key)
}

func apCreate(ctx context.Context, pg store.PG, runID uuid.UUID, kind types.ApprovalKind, host string) (types.ApprovalRequest, error) {
	return pg.CreateApproval(ctx, types.ApprovalRequest{ID: uuid.New(), RunID: runID, Kind: kind,
		State: types.ApprovalPending, RequestedScope: apHostScope(host)})
}

func apMustCreate(t *testing.T, ctx context.Context, pg store.PG, runID uuid.UUID, kind types.ApprovalKind, host string) types.ApprovalRequest {
	t.Helper()
	ap, err := apCreate(ctx, pg, runID, kind, host)
	if err != nil {
		t.Fatalf("raise %s %s: %v", kind, host, err)
	}
	return ap
}

func apStampOf(ap types.ApprovalRequest) types.ApprovalPolicyStamp {
	return types.ApprovalPolicyStamp{Generation: ap.PolicyGeneration, Digest: ap.PolicyDigest, MCPServer: ap.PolicyMCPServer}
}

func apSQLState(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}

// apCount is how many approval rows runID has.
func apCount(t *testing.T, ctx context.Context, pool *pgxpool.Pool, runID uuid.UUID) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM approvals WHERE run_id = $1`, runID).Scan(&n); err != nil {
		t.Fatalf("count approvals: %v", err)
	}
	return n
}

func apRead(t *testing.T, ctx context.Context, pg store.PG, id uuid.UUID) types.ApprovalRequest {
	t.Helper()
	ap, err := pg.GetApproval(ctx, id)
	if err != nil {
		t.Fatalf("read approval %s: %v", id, err)
	}
	return ap
}

// TestPG_ApprovalPolicyCurrentTable: approval_policy_current over the design's value list (P1), run and MCP rows
// and the exempt kinds.
func TestPG_ApprovalPolicyCurrentTable(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	sandboxes := func(key string, digests ...string) uuid.UUID {
		runID := apRun(t, ctx, pool, apGens(), "")
		for i, d := range digests {
			apSandbox(t, ctx, pool, runID, i, key, "ready", d, fmt.Sprintf("jti-%d", i), "")
		}
		return runID
	}
	runs := map[string]uuid.UUID{
		"none": apRun(t, ctx, pool, apGens(), ""), "[1,2]": apRun(t, ctx, pool, apGens("1", "2"), ""),
		"[1,2 abandoned]": apRun(t, ctx, pool, apGens("1", "2!"), ""), "[1,2,3]": apRun(t, ctx, pool, apGens("1", "2", "3"), ""),
		"run row missing": uuid.New(), "srvA m1": sandboxes("srvA", "m1"), "srvA m2": sandboxes("srvA", "m2"),
		"no srvA row": sandboxes("srvB", "m1"), "srvA m1 and m2": sandboxes("srvA", "m1", "m2"), "srvA no digest": sandboxes("srvA", ""),
	}
	egress, tool, cred := types.ApprovalEgressDomain, types.ApprovalToolCall, types.ApprovalCredential
	for _, r := range []struct {
		kind        types.ApprovalKind
		gen         int
		digest, mcp string
		fixture     string
		want        bool
	}{
		{egress, 1, "d1", "", "none", true},
		{egress, 1, "d1", "", "[1,2]", false},
		{tool, 2, "d2", "", "[1,2 abandoned]", false},
		{tool, 1, "d1", "", "[1,2 abandoned]", true},
		{types.ApprovalPushContent, 0, "", "", "none", false},
		{cred, 3, "d3", "", "[1,2,3]", true},
		{cred, 2, "d2", "", "[1,2,3]", false},
		{tool, 1, "d1", "", "run row missing", false},
		{egress, 0, "m1", "srvA", "srvA m1", true},
		{egress, 0, "m1", "srvA", "srvA m2", false},
		{egress, 0, "m1", "srvA", "no srvA row", false},
		{egress, 0, "m1", "srvA", "srvA m1 and m2", false},
		{egress, 0, "", "srvA", "srvA no digest", false},
		{types.ApprovalCredentialReauth, 0, "", "", "run row missing", true},
		{types.ApprovalHumanTakeover, 0, "", "", "[1,2]", true},
		{types.ApprovalFileDownload, 0, "", "", "[1,2]", true},
	} {
		var got bool
		if err := pool.QueryRow(ctx, `SELECT approval_policy_current($1, $2, $3, $4, $5)`,
			runs[r.fixture], string(r.kind), r.gen, r.digest, r.mcp).Scan(&got); err != nil {
			t.Fatalf("%s (%d, %q, %q) on %s: %v", r.kind, r.gen, r.digest, r.mcp, r.fixture, err)
		}
		if got != r.want {
			t.Errorf("%s (%d, %q, %q) on %s: current = %v, want %v", r.kind, r.gen, r.digest, r.mcp, r.fixture, got, r.want)
		}
	}
}

// TestPG_ApprovalPolicyParityWithGo: for every generations fixture the tables use, the one generation SQL calls
// current is Go's CurrentGeneration; and approval_policy_exempt agrees with types.PolicyExemptKind on every kind.
func TestPG_ApprovalPolicyParityWithGo(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	for _, specs := range [][]string{
		{}, {"1", "2"}, {"1", "2!"}, {"1", "2", "3"}, {"1:T1", "2:T2", "3:edit-a"}, {"1", "2:edit-a"},
		{"1:T1", "2:T2", "3:edit-a,T2", "4:T4"}, {"1:T1", "2:T2", "3:edit-a,T2", "4:T4!"}, {"1", "2:edit-a,T1", "3:T3"},
		{"1", "2!", "3!"}, {"1!", "2!"},
	} {
		runID := apRun(t, ctx, pool, apGens(specs...), "")
		st, found, err := store.RunPolicyStateOf(ctx, pool, runID)
		if err != nil || !found {
			t.Fatalf("%v: read state: %v, found=%v", specs, err, found)
		}
		want := st.CurrentGeneration()
		for g := 0; g <= len(specs)+1; g++ {
			var cur bool
			if err := pool.QueryRow(ctx, `SELECT approval_policy_current($1, 'tool_call', $2, 'x', '')`, runID, g).Scan(&cur); err != nil {
				t.Fatalf("%v: generation %d: %v", specs, g, err)
			}
			if cur != (g == want) {
				t.Errorf("%v: SQL calls generation %d current = %v; Go's CurrentGeneration is %d", specs, g, cur, want)
			}
		}
	}
	for _, k := range types.ApprovalKinds {
		var exempt bool
		if err := pool.QueryRow(ctx, `SELECT approval_policy_exempt($1)`, string(k)).Scan(&exempt); err != nil {
			t.Fatalf("%s: %v", k, err)
		}
		if exempt != types.PolicyExemptKind(k) {
			t.Errorf("%s: SQL exempt = %v, Go %v", k, exempt, types.PolicyExemptKind(k))
		}
	}
}

// TestPG_ApprovalPolicyFenceFiresOnlyOnADecision (P1t): on a stale row the fence refuses PENDING to APPROVED or
// DENIED (WA001, the row stays PENDING) and lets every other write pass: the sweep's EXPIRED, a CANCELLED, a
// rejoin stamp, and APPROVED to APPROVED (a takeover's holder change).
func TestPG_ApprovalPolicyFenceFiresOnlyOnADecision(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	runID, raise := apInPlaceRun(t, ctx, pool)
	ids := map[string]uuid.UUID{}
	for _, name := range []string{"approved", "denied", "expired", "cancelled", "rejoined"} {
		ids[name] = apMustCreate(t, raise, pg, runID, types.ApprovalEgressDomain, name+".example.com").ID
	}
	held := apMustCreate(t, raise, pg, runID, types.ApprovalEgressDomain, "held.example.com")
	if _, err := pg.DecideApproval(ctx, held.ID, apApprove); err != nil {
		t.Fatalf("decide while current: %v", err)
	}
	apEditInPlace(t, ctx, pool, runID)
	for _, c := range []struct {
		name, set string
		fires     bool
	}{
		{"approved", `state = 'APPROVED', decided_by = 'u', decided_at = now()`, true},
		{"denied", `state = 'DENIED', decided_by = 'u', decided_at = now()`, true},
		{"expired", `state = 'EXPIRED', decided_by = 'system', decided_at = now()`, false},
		{"cancelled", `state = 'CANCELLED', decided_by = 'system', decided_at = now()`, false},
		{"rejoined", `last_rejoined_at = now()`, false},
	} {
		_, err := pool.Exec(ctx, `UPDATE approvals SET `+c.set+` WHERE id = $1`, ids[c.name])
		switch {
		case c.fires && apSQLState(err) != "WA001":
			t.Errorf("%s: %v; want the fence's WA001", c.name, err)
		case c.fires && apRead(t, ctx, pg, ids[c.name]).State != types.ApprovalPending:
			t.Errorf("%s: the refused row left PENDING", c.name)
		case !c.fires && err != nil:
			t.Errorf("%s: %v; want the write to pass the fence", c.name, err)
		}
	}
	if _, err := pool.Exec(ctx, `UPDATE approvals SET state = 'APPROVED', decided_by = 'u2' WHERE id = $1`, held.ID); err != nil {
		t.Errorf("APPROVED to APPROVED on a row now stale: %v; want no fence", err)
	}
}

// TestPG_ApprovalRaiseGateRunProxy (P2g, the run's proxy): the gate over P2's rows, each a run of its own, in both
// of its modes: the plain read (ApprovalPolicyStamp) and the locked one inside CreateApproval. A row that passes
// stamps the current generation and its digest; one that does not is ErrApprovalPolicyUnknown, and nothing is
// written. The rows that differ under decision 9 read types.StampAssignedUnconfirmed.
func TestPG_ApprovalRaiseGateRunProxy(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	one, two := []string{}, []string{"1:T1", "2:T2"}
	edit3 := []string{"1:T1", "2:T2", "3:edit-a"}
	split4 := []string{"1:T1", "2:T2", "3:edit-a,T2", "4:T4"}
	split4a := []string{"1:T1", "2:T2", "3:edit-a,T2", "4:T4!"}
	unconfirmed := types.StampAssignedUnconfirmed // decision 9: (ii) true stamps the one assigned generation
	for _, r := range []struct {
		name   string
		gens   []string
		starts []string
		live   string
		token  string
		cur    int
		want   bool
	}{
		{"[] enforced", one, []string{"1:enforced"}, "", "T1", 1, true},
		{"[] pending", one, []string{"1:pending"}, "", "T1", 1, false},
		{"[] failed", one, []string{"1:failed"}, "", "T1", 1, false},
		{"[] superseded", one, []string{"1:superseded"}, "", "T1", 1, false},
		{"[] no start at all", one, nil, "", "T1", 1, unconfirmed},
		{"[] unconfirmed", one, []string{"1:unconfirmed"}, "", "T1", 1, unconfirmed},
		{"[1,2] enforced, T2", two, []string{"1:superseded", "2:enforced"}, "", "T2", 2, true},
		{"[1,2] enforced, T1", two, []string{"1:superseded", "2:enforced"}, "", "T1", 2, false},
		{"[1,2] pending, T2", two, []string{"1:superseded", "2:pending"}, "", "T2", 2, false},
		{"[1,2] failed, T2", two, []string{"1:superseded", "2:failed"}, "", "T2", 2, false},
		{"[1,2] no start for 2, 1 enforced", two, []string{"1:enforced"}, "", "T2", 2, false},
		{"[1,2] no start at all", two, nil, "", "T2", 2, false},
		{"[1,2] unconfirmed (legacy revive)", two, []string{"1:superseded", "2:unconfirmed"}, "", "T2", 2, false},
		{"[1,2] enforced, T3 live", two, []string{"1:superseded", "2:enforced"}, "T3", "T3", 2, true},
		{"[1,2] enforced, T9", two, []string{"1:superseded", "2:enforced"}, "", "T9", 2, false},
		{"[1,2,3 edit] enforced, T2", edit3, []string{"2:superseded", "3:enforced"}, "", "T2", 3, true},
		{"[1,2,3 edit] pending, T2", edit3, []string{"2:superseded", "3:pending"}, "", "T2", 3, false},
		{"[1,2,3 edit] enforced, T1", edit3, []string{"2:superseded", "3:enforced"}, "", "T1", 3, false},
		{"[1,2 edit] enforced, T1 live", []string{"1", "2:edit-a"}, []string{"1:superseded", "2:enforced"}, "T1", "T1", 2, true},
		{"[1,2 edit] enforced, T1 not live", []string{"1", "2:edit-a"}, []string{"1:superseded", "2:enforced"}, "", "T1", 2, false},
		{"[1,2,3 edit+T2,4] enforced, T2", split4, []string{"3:superseded", "4:enforced"}, "", "T2", 4, false},
		{"[1,2,3 edit+T2,4] enforced, T4", split4, []string{"3:superseded", "4:enforced"}, "", "T4", 4, true},
		{"[1,2,3 edit+T2,4 abandoned] (3) enforced, T2", split4a, []string{"3:enforced", "4:abandoned"}, "", "T2", 3, true},
		{"[1,2,3 edit+T2,4 abandoned] (3) enforced, T4", split4a, []string{"3:enforced", "4:abandoned"}, "", "T4", 3, false},
		{"[1,2 edit+T1,3] enforced, T1", []string{"1", "2:edit-a,T1", "3:T3"}, []string{"2:superseded", "3:enforced"}, "", "T1", 3, false},
		{"[1,2 edit+T1,3] enforced, T3", []string{"1", "2:edit-a,T1", "3:T3"}, []string{"2:superseded", "3:enforced"}, "", "T3", 3, true},
		{"[1,2 abandoned] (1) enforced, 2 failed", []string{"1:T1", "2:T2!"}, []string{"1:enforced", "2:failed"}, "", "T1", 1, true},
		{"[1,2 abandoned] (1) superseded", []string{"1:T1", "2:T2!"}, []string{"1:superseded", "2:abandoned"}, "", "T1", 1, false},
		{"[1,2] enforced, no token id", two, []string{"1:superseded", "2:enforced"}, "", "", 2, false},
		{"[1,2] enforced, a marker token", two, []string{"1:superseded", "2:enforced"}, "", "edit-a", 2, false},
		{"[1,2 abandoned] (1) no start", []string{"1:T1", "2:T2!"}, []string{"2:abandoned"}, "", "T1", 1, false},
		{"[1,2 abandoned] (1) unconfirmed", []string{"1:T1", "2:T2!"}, []string{"1:unconfirmed", "2:abandoned"}, "", "T1", 1, false},
	} {
		runID := apRun(t, ctx, pool, apGens(r.gens...), r.live, r.starts...)
		raise := audit.WithPolicyToken(ctx, runID, r.token)
		want := types.ApprovalPolicyStamp{Generation: r.cur, Digest: "d" + strconv.Itoa(r.cur)}
		got, err := pg.ApprovalPolicyStamp(raise, runID, types.ApprovalEgressDomain)
		created, cerr := apCreate(raise, pg, runID, types.ApprovalEgressDomain, "gate.example.com")
		switch {
		case r.want && (err != nil || got != want):
			t.Errorf("%s: plain stamp %+v, %v; want %+v", r.name, got, err, want)
		case r.want && (cerr != nil || apStampOf(created) != want):
			t.Errorf("%s: raise %+v, %v; want stamped %+v", r.name, apStampOf(created), cerr, want)
		case !r.want && (!errors.Is(err, types.ErrApprovalPolicyUnknown) || !errors.Is(cerr, types.ErrApprovalPolicyUnknown)):
			t.Errorf("%s: plain %+v, %v; raise %v; want ErrApprovalPolicyUnknown from both", r.name, got, err, cerr)
		case !r.want && apCount(t, ctx, pool, runID) != 0:
			t.Errorf("%s: a refused raise wrote a row", r.name)
		}
	}
}

// TestPG_ApprovalRaiseGateMCP (P2g, an MCP server's proxy): the MCP arm stamps (0, digest, key) only when every row
// of the key is ready with a digest and the presenting token is its current one. Each run also has a confirmed
// one-generation start, so the run's own arm passes for the very same token: the answer is the MCP arm's (D1).
func TestPG_ApprovalRaiseGateMCP(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	tool := types.ApprovalToolCall
	for _, c := range []struct {
		name, key, state, digest, cp, prev string
		want                               bool
	}{
		{"ready, the current token", "srvA", "ready", "m1", "jti-a", "", true},
		{"ready, the previous token", "srvA", "ready", "m1", "jti-b", "jti-a", false},
		{"starting", "srvA", "starting", "m1", "jti-a", "", false},
		{"restarting", "srvA", "restarting", "m1", "jti-a", "", false},
		{"failed", "srvA", "failed", "m1", "jti-a", "", false},
		{"stopped", "srvA", "stopped", "m1", "jti-a", "", false},
		{"ready, no digest", "srvA", "ready", "", "jti-a", "", false},
		{"no row for the key", "srvB", "ready", "m1", "jti-a", "", false},
	} {
		runID := apRun(t, ctx, pool, apGens(), "jti-a", "1:enforced")
		apSandbox(t, ctx, pool, runID, 0, c.key, c.state, c.digest, c.cp, c.prev)
		runOnly := types.ApprovalPolicyStamp{Generation: 1, Digest: "d1"}
		if got, err := pg.ApprovalPolicyStamp(audit.WithPolicyToken(ctx, runID, "jti-a"), runID, tool); err != nil || got != runOnly {
			t.Fatalf("%s: the run arm alone: %+v, %v; want %+v", c.name, got, err, runOnly)
		}
		raise := apMCP(ctx, runID, "srvA", "jti-a")
		want := types.ApprovalPolicyStamp{Digest: "m1", MCPServer: "srvA"}
		got, err := pg.ApprovalPolicyStamp(raise, runID, tool)
		created, cerr := apCreate(raise, pg, runID, tool, "mcp.example.com")
		switch {
		case c.want && (err != nil || got != want || cerr != nil || apStampOf(created) != want):
			t.Errorf("%s: plain %+v, %v; raise %+v, %v; want %+v from both", c.name, got, err, apStampOf(created), cerr, want)
		case !c.want && (!errors.Is(err, types.ErrApprovalPolicyUnknown) || !errors.Is(cerr, types.ErrApprovalPolicyUnknown)):
			t.Errorf("%s: plain %+v, %v; raise %v; want ErrApprovalPolicyUnknown from both", c.name, got, err, cerr)
		case !c.want && apCount(t, ctx, pool, runID) != 0:
			t.Errorf("%s: a refused raise wrote a row", c.name)
		}
	}
}

// TestPG_ApprovalRaiseGateAttribution (P2g): a bound raise needs this run's token or an MCP key with a token;
// another run's token, no token, or a key with no token is refused for every bound kind on a run whose own proxy
// would pass. The exempt kinds stamp nothing under any context, a pending start included, and are never refused.
func TestPG_ApprovalRaiseGateAttribution(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	runID := apRun(t, ctx, pool, apGens(), "T1", "1:enforced")
	apSandbox(t, ctx, pool, runID, 0, "srvA", "ready", "m1", "T1", "")
	other := apRun(t, ctx, pool, apGens(), "T1", "1:enforced")
	refused := map[string]context.Context{
		"another run's token": audit.WithPolicyToken(ctx, other, "T1"),
		"no token":            ctx,
		"a key with no token": audit.WithMCPSandbox(ctx, "srvA"),
	}
	for name, raise := range refused {
		for _, kind := range []types.ApprovalKind{types.ApprovalToolCall, types.ApprovalEgressDomain, types.ApprovalPushContent} {
			_, err := pg.ApprovalPolicyStamp(raise, runID, kind)
			_, cerr := apCreate(raise, pg, runID, kind, "who.example.com")
			if !errors.Is(err, types.ErrApprovalPolicyUnknown) || !errors.Is(cerr, types.ErrApprovalPolicyUnknown) {
				t.Errorf("%s, %s: plain %v, raise %v; want ErrApprovalPolicyUnknown from both", name, kind, err, cerr)
			}
		}
	}
	if n := apCount(t, ctx, pool, runID); n != 0 {
		t.Fatalf("refused raises wrote %d rows", n)
	}
	pending := apRun(t, ctx, pool, apGens("1:T1", "2:T2"), "T2", "1:superseded", "2:pending")
	for name, raise := range map[string]context.Context{"its own token": audit.WithPolicyToken(ctx, pending, "T2"),
		"another run's token": audit.WithPolicyToken(ctx, other, "T1"), "no token": ctx} {
		for _, kind := range []types.ApprovalKind{types.ApprovalCredentialReauth, types.ApprovalHumanTakeover, types.ApprovalFileDownload} {
			got, err := pg.ApprovalPolicyStamp(raise, pending, kind)
			created, cerr := apCreate(raise, pg, pending, kind, name+".example.com")
			if err != nil || got != (types.ApprovalPolicyStamp{}) || cerr != nil || apStampOf(created) != (types.ApprovalPolicyStamp{}) {
				t.Errorf("%s, %s: plain %+v, %v; raise %+v, %v; want no stamp and no refusal", name, kind, got, err, apStampOf(created), cerr)
			}
		}
	}
}

// TestPG_ApprovalRaiseGateRefusesTheOutgoingProxy (P2g, N1): after a confirmed revive the outgoing proxy (T1)
// raises the scope the new proxy (T2) already has pending. It fails the gate in every mode: no stamp, no join (the
// new row's last_rejoined_at stays unset) and no insert.
func TestPG_ApprovalRaiseGateRefusesTheOutgoingProxy(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	runID := apRun(t, ctx, pool, apGens("1:T1", "2:T2"), "T2", "1:superseded", "2:enforced")
	fresh := apMustCreate(t, audit.WithPolicyToken(ctx, runID, "T2"), pg, runID, types.ApprovalToolCall, "api.example.com")
	if apStampOf(fresh) != (types.ApprovalPolicyStamp{Generation: 2, Digest: "d2"}) {
		t.Fatalf("the new proxy's row: %+v; want (2, d2)", apStampOf(fresh))
	}
	old := audit.WithPolicyToken(ctx, runID, "T1")
	if _, err := pg.ApprovalPolicyStamp(old, runID, types.ApprovalToolCall); !errors.Is(err, types.ErrApprovalPolicyUnknown) {
		t.Errorf("plain stamp: %v; want ErrApprovalPolicyUnknown", err)
	}
	if _, ok, err := pg.StampApprovalRejoin(old, fresh.ID, runID, types.ApprovalToolCall); ok || !errors.Is(err, types.ErrApprovalPolicyUnknown) {
		t.Errorf("rejoin: ok=%v, %v; want not joined and ErrApprovalPolicyUnknown", ok, err)
	}
	if _, err := apCreate(old, pg, runID, types.ApprovalToolCall, "api.example.com"); !errors.Is(err, types.ErrApprovalPolicyUnknown) {
		t.Errorf("raise: %v; want ErrApprovalPolicyUnknown", err)
	}
	if got := apRead(t, ctx, pg, fresh.ID); got.LastRejoinedAt != nil || got.State != types.ApprovalPending {
		t.Errorf("the new proxy's row after the old proxy's raise: %+v; want PENDING and never rejoined", got)
	}
	if n := apCount(t, ctx, pool, runID); n != 1 {
		t.Errorf("rows = %d, want only the new proxy's", n)
	}
}

// TestPG_ApprovalPollRejoinOwnRows (P3): for a raiser that passes the gate, its own PENDING current row stays open
// on a poll and is joined on a rejoin; its own stale row closes on a poll and on a rejoin (with the refusal), once;
// its own decided row is returned to the poll as it is and never joined.
func TestPG_ApprovalPollRejoinOwnRows(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	egress := types.ApprovalEgressDomain

	runID, raise := apInPlaceRun(t, ctx, pool)
	current := apMustCreate(t, raise, pg, runID, egress, "current.example.com")
	if got, closed, err := pg.ReconcilePolicyStale(raise, current.ID, runID, egress); err != nil || closed || got.State != types.ApprovalPending {
		t.Errorf("poll, current: %+v, closed=%v, %v; want the row, open", got, closed, err)
	}
	if got, ok, err := pg.StampApprovalRejoin(raise, current.ID, runID, egress); err != nil || !ok || got.LastRejoinedAt == nil {
		t.Errorf("rejoin, current: %+v, ok=%v, %v; want joined", got, ok, err)
	}

	runID, raise = apInPlaceRun(t, ctx, pool)
	polled := apMustCreate(t, raise, pg, runID, egress, "polled.example.com")
	rejoined := apMustCreate(t, raise, pg, runID, egress, "rejoined.example.com")
	decided := apMustCreate(t, raise, pg, runID, egress, "decided.example.com")
	if _, err := pg.DecideApproval(ctx, decided.ID, apApprove); err != nil {
		t.Fatalf("decide while current: %v", err)
	}
	apEditInPlace(t, ctx, pool, runID)
	if !apRead(t, ctx, pg, polled.ID).PolicyChanged {
		t.Fatal("a (1, d1) row after the edit reads current; want policy_changed")
	}
	got, closed, err := pg.ReconcilePolicyStale(raise, polled.ID, runID, egress)
	if err != nil || !closed || got.State != types.ApprovalCancelled || got.Reason != "policy_changed" {
		t.Errorf("poll, stale: %+v, closed=%v, %v; want closed as policy_changed", got, closed, err)
	}
	got, ok, err := pg.StampApprovalRejoin(raise, rejoined.ID, runID, egress)
	refusal := asPolicyChanged(t, err)
	if ok || got.State != types.ApprovalCancelled || refusal.RaisedGeneration != 1 || refusal.RaisedDigest != "d1" ||
		refusal.CurrentGeneration != 2 || refusal.CurrentDigest != "d2" || refusal.MCPServer != "" {
		t.Errorf("rejoin, stale: %+v, ok=%v, %+v; want closed with (1, d1) raised and (2, d2) current", got, ok, refusal)
	}
	if _, ok, err := pg.StampApprovalRejoin(raise, rejoined.ID, runID, egress); ok || err != nil {
		t.Errorf("rejoin after the close: ok=%v, %v; want not joined, so the proxy raises again", ok, err)
	}
	for _, id := range []uuid.UUID{polled.ID, rejoined.ID} {
		if n := policyCloses(t, ctx, pool, id); n != 1 {
			t.Errorf("closes of %s = %d, want 1", id, n)
		}
	}
	if got, closed, err := pg.ReconcilePolicyStale(raise, decided.ID, runID, egress); err != nil || closed || got.State != types.ApprovalApproved {
		t.Errorf("poll, decided: %+v, closed=%v, %v; want the APPROVED row as it is", got, closed, err)
	}
	if _, ok, err := pg.StampApprovalRejoin(raise, decided.ID, runID, egress); ok || err != nil {
		t.Errorf("rejoin, decided: ok=%v, %v; want not joined", ok, err)
	}
}

// TestPG_ApprovalPollRejoinRefusedAndExempt (P3): a raiser that fails the gate gets ErrApprovalPolicyUnknown from
// the plain read, the poll's close and the rejoin, and the row stays open; a poll whose plain read passed and whose
// locked read then fails (a revive in between) is refused too. An exempt row is today's: current whatever the run's
// generations, joined and decided with no token.
func TestPG_ApprovalPollRejoinRefusedAndExempt(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	egress := types.ApprovalEgressDomain

	runID, raise := apInPlaceRun(t, ctx, pool)
	row := apMustCreate(t, raise, pg, runID, egress, "refused.example.com")
	apEditInPlace(t, ctx, pool, runID)
	for name, c := range map[string]context.Context{"T9, not the run's": audit.WithPolicyToken(ctx, runID, "T9"), "no token": ctx} {
		_, err := pg.ApprovalPolicyStamp(c, runID, egress)
		_, closed, perr := pg.ReconcilePolicyStale(c, row.ID, runID, egress)
		_, ok, rerr := pg.StampApprovalRejoin(c, row.ID, runID, egress)
		for _, e := range []error{err, perr, rerr} {
			if !errors.Is(e, types.ErrApprovalPolicyUnknown) {
				t.Errorf("%s: plain %v, poll %v, rejoin %v; want ErrApprovalPolicyUnknown from each", name, err, perr, rerr)
				break
			}
		}
		if closed || ok {
			t.Errorf("%s: closed=%v, joined=%v; want neither", name, closed, ok)
		}
	}
	if got := apRead(t, ctx, pg, row.ID); got.State != types.ApprovalPending {
		t.Errorf("after refused polls: %s, want PENDING", got.State)
	}

	runID, raise = apInPlaceRun(t, ctx, pool)
	row = apMustCreate(t, raise, pg, runID, egress, "revived.example.com")
	if _, err := pg.ApprovalPolicyStamp(raise, runID, egress); err != nil {
		t.Fatalf("plain read before the revive: %v", err)
	}
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET policy_generations = $2::jsonb, token_jti = 'T2' WHERE id = $1`,
		runID, apGens("1:T1", "2:T2")); err != nil {
		t.Fatalf("revive: %v", err)
	}
	if _, err := pool.Exec(ctx, `INSERT INTO run_proxy_starts (run_id, generation, jti, mode, state)
		VALUES ($1, 2, 'T2', 'expected', 'enforced')`, runID); err != nil {
		t.Fatalf("revive start: %v", err)
	}
	if _, closed, err := pg.ReconcilePolicyStale(raise, row.ID, runID, egress); closed || !errors.Is(err, types.ErrApprovalPolicyUnknown) {
		t.Errorf("poll after the revive: closed=%v, %v; want ErrApprovalPolicyUnknown from the locked gate", closed, err)
	}
	if got := apRead(t, ctx, pg, row.ID); got.State != types.ApprovalPending {
		t.Errorf("after the refused close: %s, want PENDING", got.State)
	}

	runID, _ = apInPlaceRun(t, ctx, pool)
	takeover := apMustCreate(t, ctx, pg, runID, types.ApprovalHumanTakeover, "desk.example.com")
	apEditInPlace(t, ctx, pool, runID)
	if got := apRead(t, ctx, pg, takeover.ID); got.PolicyChanged {
		t.Error("an exempt row reads policy_changed after the edit")
	}
	if _, closed, err := pg.ReconcilePolicyStale(ctx, takeover.ID, runID, types.ApprovalHumanTakeover); err != nil || closed {
		t.Errorf("exempt poll: closed=%v, %v; want open", closed, err)
	}
	if _, ok, err := pg.StampApprovalRejoin(ctx, takeover.ID, runID, types.ApprovalHumanTakeover); err != nil || !ok {
		t.Errorf("exempt rejoin with no token: ok=%v, %v; want joined", ok, err)
	}
	if got, err := pg.DecideApproval(ctx, takeover.ID, apApprove); err != nil || got.State != types.ApprovalApproved {
		t.Errorf("exempt decide: %+v, %v; want APPROVED", got, err)
	}
}

// TestPG_ApprovalPollRejoinAnotherSubjectsStampedRow (P3): a stamped row is closed and joined only by its own
// subject. The run's proxy leaves a stale MCP-stamped row alone, and the MCP server's proxy a stale run-stamped
// row, though each passes the gate; each row's own subject then closes it, once.
func TestPG_ApprovalPollRejoinAnotherSubjectsStampedRow(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	egress := types.ApprovalEgressDomain
	runID, run := apInPlaceRun(t, ctx, pool)
	apSandbox(t, ctx, pool, runID, 0, "srvA", "ready", "m1", "jti-a", "")
	mcp := apMCP(ctx, runID, "srvA", "jti-a")
	runRow := apMustCreate(t, run, pg, runID, egress, "agent.example.com")
	mcpRow := apMustCreate(t, mcp, pg, runID, egress, "server.example.com")
	apEditInPlace(t, ctx, pool, runID)
	if _, err := pool.Exec(ctx, `UPDATE run_mcp_sandboxes SET policy_digest = 'm2' WHERE run_id = $1`, runID); err != nil {
		t.Fatalf("move the server's digest: %v", err)
	}
	for _, c := range []struct {
		name   string
		raiser context.Context
		row    uuid.UUID
	}{{"the run's proxy on the server's row", run, mcpRow.ID}, {"the server's proxy on the run's row", mcp, runRow.ID}} {
		if got, closed, err := pg.ReconcilePolicyStale(c.raiser, c.row, runID, egress); err != nil || closed || got.State != types.ApprovalPending {
			t.Errorf("%s: poll %+v, closed=%v, %v; want left open", c.name, got, closed, err)
		}
		if _, ok, err := pg.StampApprovalRejoin(c.raiser, c.row, runID, egress); err != nil || ok {
			t.Errorf("%s: rejoin ok=%v, %v; want not joined and no error", c.name, ok, err)
		}
		if n := policyCloses(t, ctx, pool, c.row); n != 0 {
			t.Errorf("%s: closes = %d, want 0", c.name, n)
		}
	}
	for _, c := range []struct {
		raiser context.Context
		row    uuid.UUID
	}{{run, runRow.ID}, {mcp, mcpRow.ID}} {
		if _, closed, err := pg.ReconcilePolicyStale(c.raiser, c.row, runID, egress); err != nil || !closed {
			t.Errorf("own subject's poll on %s: closed=%v, %v; want closed", c.row, closed, err)
		}
	}
}

// TestPG_ApprovalTwoGenerationsPendingCoexist (P4 and the index): a (1, d1) row made stale by an in-place edit and
// the same proxy's fresh raise of the same scope under (2, d2) are two PENDING rows; the index admits both, the new
// one is current and joins, and the old one reads policy_changed.
func TestPG_ApprovalTwoGenerationsPendingCoexist(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	runID, raise := apInPlaceRun(t, ctx, pool)
	old := apMustCreate(t, raise, pg, runID, types.ApprovalEgressDomain, "same.example.com")
	apEditInPlace(t, ctx, pool, runID)
	fresh := apMustCreate(t, raise, pg, runID, types.ApprovalEgressDomain, "same.example.com")
	if fresh.ID == old.ID || apStampOf(fresh) != (types.ApprovalPolicyStamp{Generation: 2, Digest: "d2"}) || fresh.PolicyChanged {
		t.Fatalf("raise after the edit: %+v; want a new current row stamped (2, d2)", fresh)
	}
	if got := apRead(t, ctx, pg, old.ID); got.State != types.ApprovalPending || !got.PolicyChanged {
		t.Errorf("the (1, d1) row: %s, policy_changed=%v; want PENDING and policy_changed", got.State, got.PolicyChanged)
	}
	if _, ok, err := pg.StampApprovalRejoin(raise, fresh.ID, runID, types.ApprovalEgressDomain); err != nil || !ok {
		t.Errorf("rejoin of the (2, d2) row: ok=%v, %v; want joined", ok, err)
	}
}

// TestPG_ApprovalAbandonRestoresTheRow: an abandon of the edit's generation makes a (1, d1) row current again, and
// a decision after it lands. A row the poll closed before the abandon stays closed: the abandon reopens nothing.
func TestPG_ApprovalAbandonRestoresTheRow(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	runID, raise := apInPlaceRun(t, ctx, pool)
	restored := apMustCreate(t, raise, pg, runID, types.ApprovalEgressDomain, "restored.example.com")
	closedFirst := apMustCreate(t, raise, pg, runID, types.ApprovalEgressDomain, "closed.example.com")
	apEditInPlace(t, ctx, pool, runID)
	if _, closed, err := pg.ReconcilePolicyStale(raise, closedFirst.ID, runID, types.ApprovalEgressDomain); err != nil || !closed {
		t.Fatalf("close before the abandon: closed=%v, %v", closed, err)
	}
	if err := pg.AbandonRunPolicyGeneration(ctx, runID, 2, nil); err != nil {
		t.Fatalf("abandon: %v", err)
	}
	if got := apRead(t, ctx, pg, restored.ID); got.PolicyChanged {
		t.Fatal("the (1, d1) row after the abandon still reads policy_changed")
	}
	if got, err := pg.DecideApproval(ctx, restored.ID, apApprove); err != nil || got.State != types.ApprovalApproved {
		t.Errorf("decide after the abandon: %+v, %v; want APPROVED", got, err)
	}
	if got := apRead(t, ctx, pg, closedFirst.ID); got.State != types.ApprovalCancelled {
		t.Errorf("the row closed before the abandon: %s, want CANCELLED", got.State)
	}
	if _, err := pg.DecideApproval(ctx, closedFirst.ID, apApprove); !errors.Is(err, store.ErrAlreadyDecided) {
		t.Errorf("decide of the closed row: %v; want ErrAlreadyDecided", err)
	}
}

// apR1DecideSQL is DecideApproval's UPDATE as a wardynd from before the policy stamp ran it (an older replica, or a
// break-glass downgrade), verbatim but for RETURNING: one statement, no subject lock, no savepoint.
const apR1DecideSQL = `
		UPDATE approvals
		SET state=$1, decided_at=$2, decided_by=$3, reason=$4, decision_scope=$5, decision_expires_at=$6,
		    decision_basis=NULLIF($8, ''), decision_rule_unit=$9
		WHERE id=$7 AND state='PENDING'
		  AND (($1 IN ('EXPIRED', 'CANCELLED') AND $3 = 'system') OR COALESCE((SELECT LEAST(approvals.requested_at + make_interval(secs => NULLIF(r.wait_budget_sec, 0)), r.ends_at)
		FROM agent_runs r WHERE r.id = approvals.run_id) > $2, true))
		RETURNING id`

// apR1InsertSQL is CreateApproval's INSERT from before the policy stamp: it names none of the stamp's columns.
const apR1InsertSQL = `
		INSERT INTO approvals (id, run_id, grant_id, kind, requested_scope, state, requested_at, decided_at, decided_by, minted_jti, reason)
		VALUES ($1,$2,$3,$4,$5,$6,COALESCE(NULLIF($7::timestamptz, '0001-01-01 00:00:00+00'::timestamptz), now()),$8,$9,$10,$11)`

func apR1Decide(ctx context.Context, pool *pgxpool.Pool, id uuid.UUID) error {
	var got uuid.UUID
	return pool.QueryRow(ctx, apR1DecideSQL, string(types.ApprovalApproved), time.Now().UTC(), "u", "", "",
		(*time.Time)(nil), id, "", (*uuid.UUID)(nil)).Scan(&got)
}

func apR1Insert(t *testing.T, ctx context.Context, pool *pgxpool.Pool, runID uuid.UUID, kind types.ApprovalKind) uuid.UUID {
	t.Helper()
	id := uuid.New()
	if _, err := pool.Exec(ctx, apR1InsertSQL, id, runID, (*uuid.UUID)(nil), string(kind), apHostScope("old.example.com"),
		string(types.ApprovalPending), time.Time{}, (*time.Time)(nil), "", "", ""); err != nil {
		t.Fatalf("old insert of %s: %v", kind, err)
	}
	return id
}

// TestPG_ApprovalOldWriterIsFenced: an older wardynd's decide on a stale run row, and on an MCP row whose sandbox
// digest moved, raises WA001 and the row stays PENDING. Its insert carries generation 0, which is never current: its
// decide is refused, and today's decide closes the row. An exempt kind it inserts stays decidable.
func TestPG_ApprovalOldWriterIsFenced(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	runID, raise := apInPlaceRun(t, ctx, pool)
	apSandbox(t, ctx, pool, runID, 0, "srvA", "ready", "m1", "jti-a", "")
	runRow := apMustCreate(t, raise, pg, runID, types.ApprovalEgressDomain, "agent.example.com")
	mcpRow := apMustCreate(t, apMCP(ctx, runID, "srvA", "jti-a"), pg, runID, types.ApprovalToolCall, "server.example.com")
	apEditInPlace(t, ctx, pool, runID)
	if _, err := pool.Exec(ctx, `UPDATE run_mcp_sandboxes SET policy_digest = 'm2' WHERE run_id = $1`, runID); err != nil {
		t.Fatalf("move the server's digest: %v", err)
	}
	for name, id := range map[string]uuid.UUID{"stale run row": runRow.ID, "MCP row, digest moved": mcpRow.ID} {
		if err := apR1Decide(ctx, pool, id); apSQLState(err) != "WA001" {
			t.Errorf("%s: old decide %v; want WA001", name, err)
		}
		if got := apRead(t, ctx, pg, id); got.State != types.ApprovalPending {
			t.Errorf("%s: %s after the old decide, want PENDING", name, got.State)
		}
	}

	current := apRun(t, ctx, pool, apGens(), "T1", "1:enforced")
	old := apR1Insert(t, ctx, pool, current, types.ApprovalEgressDomain)
	got := apRead(t, ctx, pg, old)
	if apStampOf(got) != (types.ApprovalPolicyStamp{}) || !got.PolicyChanged {
		t.Fatalf("old insert: %+v, policy_changed=%v; want generation 0 and never current", apStampOf(got), got.PolicyChanged)
	}
	if err := apR1Decide(ctx, pool, old); apSQLState(err) != "WA001" {
		t.Errorf("old decide of the old insert: %v; want WA001", err)
	}
	closed, err := pg.DecideApproval(ctx, old, apApprove)
	refusal := asPolicyChanged(t, err)
	if closed.State != types.ApprovalCancelled || refusal.RaisedGeneration != 0 || refusal.CurrentGeneration != 1 || refusal.CurrentDigest != "d1" {
		t.Errorf("decide of the old insert: %+v, %+v; want closed, generation 0 raised and (1, d1) current", closed, refusal)
	}
	exempt := apR1Insert(t, ctx, pool, current, types.ApprovalHumanTakeover)
	if err := apR1Decide(ctx, pool, exempt); err != nil {
		t.Errorf("old decide of an exempt row the old writer inserted: %v; want it to land", err)
	}
}

// TestPG_ApprovalDecideWithoutClaimsClosesStaleRows (P8, store half): a decision with no run claims and no MCP key
// in its context (a person, the admin token, an approval rule) on a stale run row and on an MCP row whose sandbox
// took a new digest returns the CANCELLED row and the refusal: the run's generations, or the sandbox's digest and
// key. Each row closes once; a second decision finds it decided.
func TestPG_ApprovalDecideWithoutClaimsClosesStaleRows(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	runID, raise := apInPlaceRun(t, ctx, pool)
	apSandbox(t, ctx, pool, runID, 0, "srvA", "ready", "m1", "jti-a", "")
	runRow := apMustCreate(t, raise, pg, runID, types.ApprovalEgressDomain, "agent.example.com")
	mcpRow := apMustCreate(t, apMCP(ctx, runID, "srvA", "jti-a"), pg, runID, types.ApprovalToolCall, "server.example.com")
	apEditInPlace(t, ctx, pool, runID)
	if _, err := pool.Exec(ctx, `UPDATE run_mcp_sandboxes SET state = 'restarting' WHERE run_id = $1`, runID); err != nil {
		t.Fatalf("restart the sandbox: %v", err)
	}
	if ok, err := pg.RecordMCPSandboxCreated(ctx, runID, 0, store.MCPSandboxCreated{PolicyDigest: "m2"}); err != nil || !ok {
		t.Fatalf("record the restarted sandbox: %v, %v", ok, err)
	}
	got, err := pg.DecideApproval(ctx, runRow.ID, apApprove)
	refusal := asPolicyChanged(t, err)
	if got.State != types.ApprovalCancelled || got.Reason != "policy_changed" || refusal.RaisedGeneration != 1 ||
		refusal.RaisedDigest != "d1" || refusal.CurrentGeneration != 2 || refusal.CurrentDigest != "d2" || refusal.MCPServer != "" {
		t.Errorf("approve, run row: %+v, %+v; want closed with (1, d1) raised and (2, d2) current", got, refusal)
	}
	got, err = pg.DecideApproval(ctx, mcpRow.ID, apDeny)
	refusal = asPolicyChanged(t, err)
	if got.State != types.ApprovalCancelled || refusal.MCPServer != "srvA" || refusal.RaisedDigest != "m1" ||
		refusal.CurrentDigest != "m2" || refusal.RaisedGeneration != 0 || refusal.CurrentGeneration != 0 {
		t.Errorf("deny, MCP row: %+v, %+v; want closed with the sandbox's m2 and key srvA", got, refusal)
	}
	for _, id := range []uuid.UUID{runRow.ID, mcpRow.ID} {
		if _, err := pg.DecideApproval(ctx, id, apApprove); !errors.Is(err, store.ErrAlreadyDecided) {
			t.Errorf("second decide of %s: %v; want ErrAlreadyDecided", id, err)
		}
		if n := policyCloses(t, ctx, pool, id); n != 1 {
			t.Errorf("closes of %s = %d, want 1", id, n)
		}
	}
}
