// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// The Postgres halves of ending an Azure DevOps escalation raised under a policy no longer in force
// (EndPolicyStaleEscalation) and of spending a `once` one only past the raise gate (SpendApprovalOnce). Guarded by
// WARDYN_TEST_PG; skipped cleanly when unset.
package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/approval"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// escRun is a one-generation run (digest d1) whose proxy, on token T1, raises escalations against one grant of the
// run: ctx is the context that proxy raises, ends and spends under.
type escRun struct {
	pool  *pgxpool.Pool
	pg    store.PG
	runID uuid.UUID
	grant uuid.UUID
	ctx   context.Context
	n     int
}

func newEscRun(t *testing.T, pool *pgxpool.Pool) *escRun {
	t.Helper()
	ctx := context.Background()
	runID, raise := apInPlaceRun(t, ctx, pool)
	pg := store.NewPG(pool)
	grant := uuid.New()
	if _, err := pg.CreateGrant(ctx, types.CredentialGrant{
		ID: grant, RunID: runID, CreatedAt: time.Now().UTC(),
		Spec: types.GrantSpec{Kind: types.GrantAPIKey, Scope: json.RawMessage(`{"host":"dev.azure.com"}`), TTLSeconds: 60},
	}); err != nil {
		t.Fatalf("create grant: %v", err)
	}
	return &escRun{pool: pool, pg: pg, runID: runID, grant: grant, ctx: raise}
}

// raise is a PENDING row of kind, stamped (1, d1) by the gate; withGrant sets the row's grant.
func (r *escRun) raise(t *testing.T, kind types.ApprovalKind, withGrant bool) types.ApprovalRequest {
	t.Helper()
	r.n++
	scope := json.RawMessage(`{"lane":"azure_devops","capability":"pr","repo":"app` + strconv.Itoa(r.n) + `"}`)
	req := types.ApprovalRequest{ID: uuid.New(), RunID: r.runID, Kind: kind, State: types.ApprovalPending, RequestedScope: scope}
	if kind == types.ApprovalFileDownload {
		req.RequestedScope, _ = json.Marshal(fdScope("report.csv", fdSum, 17))
	}
	if withGrant {
		req.GrantID = &r.grant
	}
	ap, err := r.pg.CreateApproval(r.ctx, req)
	if err != nil {
		t.Fatalf("raise %s: %v", kind, err)
	}
	return ap
}

// set writes the row's decision columns directly, as a decision under the stamp's own policy leaves them.
func (r *escRun) set(t *testing.T, id uuid.UUID, state types.ApprovalState, scope types.ApprovalScope, minted string) {
	t.Helper()
	if _, err := r.pool.Exec(context.Background(), `UPDATE approvals SET state = $2, decision_scope = $3, minted_jti = $4,
		decided_by = 'u', decided_at = now() WHERE id = $1`, id, string(state), string(scope), minted); err != nil {
		t.Fatalf("set the decision: %v", err)
	}
}

// cancelRows is how many approval.cancel rows target the approval.
func (r *escRun) cancelRows(t *testing.T, id uuid.UUID) int {
	t.Helper()
	var n int
	if err := r.pool.QueryRow(context.Background(), `SELECT count(*) FROM audit_events WHERE action = 'approval.cancel' AND target = $1`,
		id.String()).Scan(&n); err != nil {
		t.Fatalf("count cancel rows: %v", err)
	}
	return n
}

// escCase is one row of the F4-P5 and F4-P6 value lists: the row's kind, grant, state, scope and spend, whether the
// run's policy moved on after the raise (a stale row), and whether the row stamps another subject's key.
type escCase struct {
	name     string
	kind     types.ApprovalKind
	noGrant  bool
	state    types.ApprovalState
	scope    types.ApprovalScope
	minted   string
	stale    bool
	otherKey bool
	want     bool
}

func (c escCase) seed(t *testing.T, pool *pgxpool.Pool) (*escRun, types.ApprovalRequest) {
	t.Helper()
	r := newEscRun(t, pool)
	kind := c.kind
	if kind == "" {
		kind = types.ApprovalToolCall
	}
	ap := r.raise(t, kind, !c.noGrant)
	state := c.state
	if state == "" {
		state = types.ApprovalApproved
	}
	r.set(t, ap.ID, state, c.scope, c.minted)
	if c.otherKey {
		if _, err := pool.Exec(context.Background(), `UPDATE approvals SET policy_mcp_server = 'srvA' WHERE id = $1`, ap.ID); err != nil {
			t.Fatalf("stamp another key: %v", err)
		}
	}
	if c.stale {
		apEditInPlace(t, context.Background(), pool, r.runID)
	}
	return r, ap
}

// TestPG_EndPolicyStaleEscalation_ValueTable is F4-P6: which rows end, and the one approval.cancel row and the one SIEM
// copy an ended row has. Everything else writes and emits nothing.
func TestPG_EndPolicyStaleEscalation_ValueTable(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	for _, c := range []escCase{
		{name: "run, stale", scope: types.ScopeRun, stale: true, want: true},
		{name: "once unspent, stale", scope: types.ScopeOnce, stale: true, want: true},
		{name: "once spent, stale", scope: types.ScopeOnce, minted: "jti-x", stale: true},
		{name: "run, current", scope: types.ScopeRun},
		{name: "once unspent, current", scope: types.ScopeOnce},
		{name: "empty scope, stale", scope: "", stale: true},
		{name: "run, stale, another key", scope: types.ScopeRun, stale: true, otherKey: true},
		{name: "run, stale, no grant", scope: types.ScopeRun, stale: true, noGrant: true},
		{name: "pending, stale", state: types.ApprovalPending, stale: true},
		{name: "denied, stale", state: types.ApprovalDenied, scope: types.ScopeRun, stale: true},
		{name: "cancelled, stale", state: types.ApprovalCancelled, scope: types.ScopeRun, stale: true},
		{name: "expired, stale", state: types.ApprovalExpired, scope: types.ScopeRun, stale: true},
		{name: "credential, stale", kind: types.ApprovalCredential, scope: types.ScopeRun, stale: true},
		{name: "file_download, stale", kind: types.ApprovalFileDownload, scope: types.ScopeOnce, noGrant: true, stale: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, ap := c.seed(t, pool)
			sink := &captureSink{}
			pg := r.pg
			pg.SIEM = sink
			ev := approval.PolicyCancelEvent(ap)
			ended, err := pg.EndPolicyStaleEscalation(r.ctx, ap.ID, r.runID, ev)
			if err != nil || ended != c.want {
				t.Fatalf("EndPolicyStaleEscalation = (%v, %v), want (%v, nil)", ended, err, c.want)
			}
			got := sink.take()
			rows := r.cancelRows(t, ap.ID)
			after := apRead(t, ctx, pg, ap.ID)
			if !c.want {
				if len(got) != 0 || rows != 0 || after.DecidedBy == "system" {
					t.Fatalf("a row that does not end wrote: %d emissions, %d cancel rows, decided_by %q", len(got), rows, after.DecidedBy)
				}
				return
			}
			if rows != 1 || after.State != types.ApprovalCancelled || after.DecidedBy != "system" || after.Reason != "policy_changed" {
				t.Fatalf("ended row = %s/%s/%s with %d cancel rows, want CANCELLED/system/policy_changed with 1", after.State, after.DecidedBy, after.Reason, rows)
			}
			assertSentAsCommitted(t, pool, got, ev.ID)
		})
	}
}

// assertSentAsCommitted checks the sink got exactly one event, the committed row: its hashes are the stored ones.
func assertSentAsCommitted(t *testing.T, pool *pgxpool.Pool, got []types.AuditEvent, id uuid.UUID) {
	t.Helper()
	if len(got) != 1 || got[0].ID != id {
		t.Fatalf("the sink received %+v, want exactly the one committed row %s", got, id)
	}
	var prev, hash string
	if err := pool.QueryRow(context.Background(), `SELECT COALESCE(prev_hash,''), COALESCE(row_hash,'') FROM audit_events WHERE id = $1`,
		id).Scan(&prev, &hash); err != nil {
		t.Fatalf("read the committed row: %v", err)
	}
	if hash == "" || got[0].RowHash != hash || got[0].PrevHash != prev {
		t.Errorf("the sink's hashes %q/%q differ from the committed %q/%q", got[0].PrevHash, got[0].RowHash, prev, hash)
	}
}

// TestPG_EndPolicyStaleEscalation_RefusalsWriteAndEmitNothing: a gate refusal and an event that fails before the
// database leave the row open, write no cancel row and send nothing to the SIEM. The failure inside the audit
// insert is TestPG_EndPolicyStaleEscalation_AuditAppendFailureRollsBack.
func TestPG_EndPolicyStaleEscalation_RefusalsWriteAndEmitNothing(t *testing.T) {
	pool := runsPGPool(t)
	for name, c := range map[string]struct {
		ctx func(*escRun) context.Context
		ev  func(types.ApprovalRequest) types.AuditEvent
		is  error
	}{
		"gate refusal": {
			ctx: func(*escRun) context.Context { return context.Background() },
			ev:  approval.PolicyCancelEvent, is: types.ErrApprovalPolicyUnknown,
		},
		"an event that cannot be serialised": {
			ctx: func(r *escRun) context.Context { return r.ctx },
			ev: func(ap types.ApprovalRequest) types.AuditEvent {
				ev := approval.PolicyCancelEvent(ap)
				ev.Data = json.RawMessage(`{`) // not JSON: the append fails after the UPDATE, so the end rolls back
				return ev
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, ap := escCase{scope: types.ScopeRun, stale: true}.seed(t, pool)
			sink := &captureSink{}
			pg := r.pg
			pg.SIEM = sink
			ended, err := pg.EndPolicyStaleEscalation(c.ctx(r), ap.ID, r.runID, c.ev(ap))
			if ended || err == nil || (c.is != nil && !errors.Is(err, c.is)) {
				t.Fatalf("EndPolicyStaleEscalation = (%v, %v), want (false, an error matching %v)", ended, err, c.is)
			}
			after := apRead(t, context.Background(), pg, ap.ID)
			if after.State != types.ApprovalApproved || r.cancelRows(t, ap.ID) != 0 || len(sink.take()) != 0 {
				t.Fatalf("a refused end changed the row or emitted: state %s", after.State)
			}
		})
	}
}

// TestPG_EndPolicyStaleEscalation_AbandonOrder: an abandon of generation 2 that holds the run row first makes the row
// current again, so the end waits, then answers (false, nil) and writes nothing; an end that commits first stays
// ended through a later abandon.
func TestPG_EndPolicyStaleEscalation_AbandonOrder(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()

	t.Run("abandon before end", func(t *testing.T) {
		r, ap := escCase{scope: types.ScopeRun, stale: true}.seed(t, pool)
		st, _, err := r.pg.RunPolicyState(ctx, r.runID)
		if err != nil {
			t.Fatalf("read the run's state: %v", err)
		}
		abandoned := st.Abandon(2)
		out, _ := json.Marshal(abandoned.Generations)
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `SELECT 1 FROM agent_runs WHERE id = $1 FOR UPDATE`, r.runID); err != nil {
			t.Fatalf("lock the run row: %v", err)
		}
		var ended bool
		var eerr error
		done := make(chan struct{})
		go func() {
			defer close(done)
			ended, eerr = r.pg.EndPolicyStaleEscalation(r.ctx, ap.ID, r.runID, approval.PolicyCancelEvent(ap))
		}()
		apAwaitBlocked(t, ctx, tx, done, "the end")
		if _, err := tx.Exec(ctx, `UPDATE agent_runs SET policy_digest = $2, policy_generations = $3 WHERE id = $1`,
			r.runID, abandoned.Digest, out); err != nil {
			t.Fatalf("abandon generation 2: %v", err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("commit the abandon: %v", err)
		}
		<-done
		// Generation 1 is current again and T1's lineage is its own, so the gate names (1, d1): the row is current.
		if eerr != nil || ended {
			t.Fatalf("the end after the abandon = (%v, %v), want (false, nil)", ended, eerr)
		}
		if after := apRead(t, ctx, r.pg, ap.ID); after.State != types.ApprovalApproved || r.cancelRows(t, ap.ID) != 0 {
			t.Fatalf("the row after the abandon: %s with %d cancel rows, want APPROVED with 0", after.State, r.cancelRows(t, ap.ID))
		}
	})

	t.Run("end before abandon", func(t *testing.T) {
		r, ap := escCase{scope: types.ScopeRun, stale: true}.seed(t, pool)
		if ended, err := r.pg.EndPolicyStaleEscalation(r.ctx, ap.ID, r.runID, approval.PolicyCancelEvent(ap)); err != nil || !ended {
			t.Fatalf("the end = (%v, %v), want (true, nil)", ended, err)
		}
		if err := r.pg.AbandonRunPolicyGeneration(ctx, r.runID, 2, nil); err != nil {
			t.Fatalf("abandon: %v", err)
		}
		if after := apRead(t, ctx, r.pg, ap.ID); after.State != types.ApprovalCancelled || r.cancelRows(t, ap.ID) != 1 {
			t.Fatalf("after the abandon: %s with %d cancel rows, want CANCELLED with 1", after.State, r.cancelRows(t, ap.ID))
		}
	})
}

// TestPG_SpendApprovalOnce_ValueTable is F4-P5: a `once` row is spent only by its own run's raiser, on the policy
// in force, for its own subject; a refused gate is an error and writes nothing.
func TestPG_SpendApprovalOnce_ValueTable(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	for _, c := range []escCase{
		{name: "once unspent, current", scope: types.ScopeOnce, want: true},
		{name: "once unspent, stale", scope: types.ScopeOnce, stale: true},
		{name: "once unspent, another key", scope: types.ScopeOnce, otherKey: true},
		{name: "once spent", scope: types.ScopeOnce, minted: "jti-x"},
		{name: "run scope", scope: types.ScopeRun},
		{name: "empty scope", scope: ""},
		{name: "no grant", scope: types.ScopeOnce, noGrant: true},
		{name: "pending", state: types.ApprovalPending},
		{name: "file_download", kind: types.ApprovalFileDownload, scope: types.ScopeOnce, noGrant: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, ap := c.seed(t, pool)
			spent, err := r.pg.SpendApprovalOnce(r.ctx, ap.ID, r.runID, "jti-new")
			if err != nil || spent != c.want {
				t.Fatalf("SpendApprovalOnce = (%v, %v), want (%v, nil)", spent, err, c.want)
			}
			want := c.minted
			if c.want {
				want = "jti-new"
			}
			if got := apRead(t, ctx, r.pg, ap.ID); got.MintedJTI != want {
				t.Fatalf("minted_jti = %q, want %q", got.MintedJTI, want)
			}
		})
	}

	t.Run("another run's id", func(t *testing.T) {
		r, ap := escCase{scope: types.ScopeOnce}.seed(t, pool)
		other := newEscRun(t, pool)
		if spent, err := r.pg.SpendApprovalOnce(other.ctx, ap.ID, other.runID, "jti-new"); err != nil || spent {
			t.Fatalf("another run's spend = (%v, %v), want (false, nil)", spent, err)
		}
	})
	t.Run("gate refusal", func(t *testing.T) {
		r, ap := escCase{scope: types.ScopeOnce}.seed(t, pool)
		spent, err := r.pg.SpendApprovalOnce(ctx, ap.ID, r.runID, "jti-new")
		if spent || !errors.Is(err, types.ErrApprovalPolicyUnknown) {
			t.Fatalf("a spend with no run token = (%v, %v), want (false, ErrApprovalPolicyUnknown)", spent, err)
		}
		if got := apRead(t, ctx, r.pg, ap.ID); got.MintedJTI != "" {
			t.Fatalf("a refused spend wrote minted_jti %q", got.MintedJTI)
		}
	})
}

// TestPG_EndPolicyStaleEscalation_AuditAppendFailureRollsBack: a valid, serialisable event that the insert inside
// audit_append refuses, an actor type outside audit_events_actor_type_check (SQLSTATE 23514), rolls the end back: the
// row is still APPROVED, no approval.cancel row exists and the SIEM got nothing.
func TestPG_EndPolicyStaleEscalation_AuditAppendFailureRollsBack(t *testing.T) {
	pool := runsPGPool(t)
	r, ap := escCase{scope: types.ScopeRun, stale: true}.seed(t, pool)
	sink := &captureSink{}
	pg := r.pg
	pg.SIEM = sink
	ev := approval.PolicyCancelEvent(ap)
	ev.ActorType = types.ActorType("not_an_actor")
	if b, err := json.Marshal(ev); err != nil || len(b) == 0 {
		t.Fatalf("the event must serialise: %v", err)
	}

	ended, err := pg.EndPolicyStaleEscalation(r.ctx, ap.ID, r.runID, ev)
	var pgErr *pgconn.PgError
	if ended || !errors.As(err, &pgErr) || pgErr.Code != "23514" || pgErr.ConstraintName != "audit_events_actor_type_check" {
		t.Fatalf("EndPolicyStaleEscalation = (%v, %v), want (false, check_violation 23514 on audit_events_actor_type_check)", ended, err)
	}
	if after := apRead(t, context.Background(), pg, ap.ID); after.State != types.ApprovalApproved || after.DecidedBy == "system" {
		t.Fatalf("the row is %s decided by %q after a failed append, want APPROVED and untouched", after.State, after.DecidedBy)
	}
	if n := r.cancelRows(t, ap.ID); n != 0 || len(sink.take()) != 0 {
		t.Fatalf("a failed append left %d cancel rows or emitted", n)
	}
}

// TestPG_RunApprovalsUnderPolicy_PagesWithoutOmissionOrRepeat: the read pages by keyset on its one locked transaction,
// so a run with exactly a page of approvals, and one with a page and one more, return every tool_call and
// credential_reauth row once, newest first, and none of another kind.
func TestPG_RunApprovalsUnderPolicy_PagesWithoutOmissionOrRepeat(t *testing.T) {
	pool := runsPGPool(t)
	for _, n := range []int{200, 201} {
		r := newEscRun(t, pool)
		want := map[uuid.UUID]bool{}
		for i := 0; i < n; i++ {
			want[r.raise(t, types.ApprovalToolCall, true).ID] = true
		}
		apMustCreate(t, r.ctx, r.pg, r.runID, types.ApprovalEgressDomain, "other.example.com") // never read
		rows, _, err := r.pg.RunApprovalsUnderPolicy(r.ctx, r.runID)
		if err != nil || len(rows) != n {
			t.Fatalf("n=%d: read %d rows (%v), want %d", n, len(rows), err, n)
		}
		seen := map[uuid.UUID]bool{}
		for i, ap := range rows {
			if seen[ap.ID] || !want[ap.ID] {
				t.Fatalf("n=%d: row %s is a repeat or not one raised", n, ap.ID)
			}
			if i > 0 && ap.RequestedAt.After(rows[i-1].RequestedAt) {
				t.Fatalf("n=%d: row %d is newer than the one before it", n, i)
			}
			seen[ap.ID] = true
		}
	}
}

// TestPG_RunApprovalsUnderPolicy: the rows and the policy come from one read. An approval ended before an abandon of
// generation 2 reads CANCELLED under the restored generation 1, so nothing reads as a standing APPROVED row; a read
// that meets an abandon in flight waits for it and returns the stamp it leaves, with rows that agree; and a raiser the
// store cannot name gets ErrApprovalPolicyUnknown and no rows.
func TestPG_RunApprovalsUnderPolicy(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	find := func(rows []types.ApprovalRequest, id uuid.UUID) types.ApprovalRequest {
		t.Helper()
		for _, ap := range rows {
			if ap.ID == id {
				return ap
			}
		}
		t.Fatalf("approval %s is not in the %d rows read", id, len(rows))
		return types.ApprovalRequest{}
	}

	t.Run("end before abandon", func(t *testing.T) {
		r, ap := escCase{scope: types.ScopeRun, stale: true}.seed(t, pool)
		rows, stamp, err := r.pg.RunApprovalsUnderPolicy(r.ctx, r.runID)
		if got := find(rows, ap.ID); err != nil || stamp.Generation != 2 || got.State != types.ApprovalApproved || got.PolicyGeneration != 1 {
			t.Fatalf("under generation 2: (%+v, %v) row %s gen %d, want stamp generation 2 and the generation-1 row APPROVED", stamp, err, got.State, got.PolicyGeneration)
		}
		if ended, err := r.pg.EndPolicyStaleEscalation(r.ctx, ap.ID, r.runID, approval.PolicyCancelEvent(ap)); err != nil || !ended {
			t.Fatalf("the end = (%v, %v), want (true, nil)", ended, err)
		}
		if err := r.pg.AbandonRunPolicyGeneration(ctx, r.runID, 2, nil); err != nil {
			t.Fatalf("abandon: %v", err)
		}
		rows, stamp, err = r.pg.RunApprovalsUnderPolicy(r.ctx, r.runID)
		if got := find(rows, ap.ID); err != nil || stamp.Generation != 1 || got.State != types.ApprovalCancelled {
			t.Fatalf("after the abandon: (%+v, %v) row %s, want stamp generation 1 and the ended row CANCELLED", stamp, err, got.State)
		}
	})

	t.Run("an abandon in flight", func(t *testing.T) {
		r, ap := escCase{scope: types.ScopeRun, stale: true}.seed(t, pool)
		st, _, err := r.pg.RunPolicyState(ctx, r.runID)
		if err != nil {
			t.Fatalf("read the run's state: %v", err)
		}
		abandoned := st.Abandon(2)
		out, _ := json.Marshal(abandoned.Generations)
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatalf("begin: %v", err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `SELECT 1 FROM agent_runs WHERE id = $1 FOR UPDATE`, r.runID); err != nil {
			t.Fatalf("lock the run row: %v", err)
		}
		var (
			rows  []types.ApprovalRequest
			stamp types.ApprovalPolicyStamp
			rerr  error
		)
		done := make(chan struct{})
		go func() {
			defer close(done)
			rows, stamp, rerr = r.pg.RunApprovalsUnderPolicy(r.ctx, r.runID)
		}()
		apAwaitBlocked(t, ctx, tx, done, "the read")
		if _, err := tx.Exec(ctx, `UPDATE agent_runs SET policy_digest = $2, policy_generations = $3 WHERE id = $1`,
			r.runID, abandoned.Digest, out); err != nil {
			t.Fatalf("abandon generation 2: %v", err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatalf("commit the abandon: %v", err)
		}
		<-done
		if got := find(rows, ap.ID); rerr != nil || stamp.Generation != 1 || got.PolicyGeneration != stamp.Generation {
			t.Fatalf("the read after the abandon: (%+v, %v) row generation %d, want the stamp and the row to agree on generation 1", stamp, rerr, got.PolicyGeneration)
		}
	})

	t.Run("an unnamed raiser", func(t *testing.T) {
		r, _ := escCase{scope: types.ScopeRun}.seed(t, pool)
		rows, _, err := r.pg.RunApprovalsUnderPolicy(ctx, r.runID)
		if !errors.Is(err, types.ErrApprovalPolicyUnknown) || len(rows) != 0 {
			t.Fatalf("with no run token: (%d rows, %v), want ErrApprovalPolicyUnknown and no rows", len(rows), err)
		}
	})
}
