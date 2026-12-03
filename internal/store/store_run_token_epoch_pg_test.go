// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestPG_RunTokenEpoch_RenewRefusedAfterCut: the renewal stamp's own clause accepts no presenter on a cut lineage,
// also for a stamp that waited on the cut's row lock; an unbound run with an empty lineage still accepts any
// presenter; after the revive's retire the fresh jti stamps. The cut itself happens once per generation.
func TestPG_RunTokenEpoch_RenewRefusedAfterCut(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPool(t)
	pg := store.NewPG(pool)

	empty := srRun(t, pool, time.Minute, "")
	if ok, err := pg.StampRunTokenRenewed(ctx, empty.ID, uuid.NewString(), uuid.NewString()); err != nil || !ok {
		t.Fatalf("stamp on an empty lineage = %v, %v; want accepted", ok, err)
	}
	if bound, _, _, err := pg.RunTokenLineage(ctx, empty.ID); err != nil || bound {
		t.Fatalf("RunTokenLineage of a never-stopped run = bound %v, %v; want unbound", bound, err)
	}

	old := uuid.NewString()
	run := srRun(t, pool, time.Minute, old)
	const gen = int64(1700000000000001)
	c, err := pg.CutRunTokenLineage(ctx, run.ID, gen)
	if err != nil || !c.Cut || c.JTI != old || c.Prev != "" || c.Revoked != "" {
		t.Fatalf("first cut = %+v %v; want the old jti, cut, its revoke owed", c, err)
	}
	bound, cur, curPrev, err := pg.RunTokenLineage(ctx, run.ID)
	if err != nil || !bound || cur != store.TokenCutPrefix+strconv.FormatInt(gen, 10) || curPrev != "" {
		t.Fatalf("lineage after the cut = %v %q %q %v; want bound on the sentinel", bound, cur, curPrev, err)
	}
	// A second cut changes nothing and hands back the stored ids while their revoke is owed, then the disposition.
	if again, err := pg.CutRunTokenLineage(ctx, run.ID, gen); err != nil || again.Cut || again.JTI != old || again.Revoked != "" {
		t.Fatalf("second cut of the same generation = %+v, %v; want no change and the stored ids", again, err)
	}
	if err := pg.RecordLineageRevoked(ctx, run.ID, gen, "revoked"); err != nil {
		t.Fatal(err)
	}
	if again, err := pg.CutRunTokenLineage(ctx, run.ID, gen); err != nil || again.Cut || again.Revoked != "revoked" {
		t.Fatalf("cut after the revoke = %+v, %v; want the disposition", again, err)
	}
	if _, cur2, _, _ := pg.RunTokenLineage(ctx, run.ID); cur2 != store.TokenCutPrefix+strconv.FormatInt(gen, 10) {
		t.Fatalf("lineage after the repeated cuts = %q; want the sentinel unchanged", cur2)
	}
	if ok, _ := pg.PauseGenCut(ctx, run.ID, gen); !ok {
		t.Fatal("PauseGenCut after the cut = false")
	}
	if ok, _ := pg.PauseGenCut(ctx, run.ID, gen+1); ok {
		t.Fatal("PauseGenCut of another generation = true")
	}
	// Refused as any token outside the run's lineage is: no stamp, and ErrRunTokenLineage, which the renew door answers with no token.
	for _, presenter := range []string{old, uuid.NewString()} {
		if ok, err := pg.StampRunTokenRenewed(ctx, run.ID, uuid.NewString(), presenter); !errors.Is(err, store.ErrRunTokenLineage) || ok {
			t.Fatalf("stamp on a cut lineage with presenter %q = %v, %v; want refused with ErrRunTokenLineage", presenter, ok, err)
		}
	}

	// A stamp that waits on the row while another connection cuts it re-reads the row and is refused.
	waiter := srRun(t, pool, time.Minute, old)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `UPDATE agent_runs SET token_jti = $2, token_prev_jti = NULL WHERE id = $1`,
		waiter.ID, store.TokenCutPrefix+"9"); err != nil {
		t.Fatal(err)
	}
	done := make(chan bool, 1)
	go func() {
		ok, _ := pg.StampRunTokenRenewed(ctx, waiter.ID, uuid.NewString(), old)
		done <- ok
	}()
	select {
	case ok := <-done:
		t.Fatalf("the stamp did not wait on the cut's row lock (ok=%v)", ok)
	case <-time.After(300 * time.Millisecond):
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if ok := <-done; ok {
		t.Fatal("a stamp that waited on the cut was accepted")
	}

	fresh := uuid.NewString()
	if _, _, err := pg.RetireRunTokenLineage(ctx, run.ID, fresh); err != nil {
		t.Fatal(err)
	}
	if ok, err := pg.StampRunTokenRenewed(ctx, run.ID, uuid.NewString(), fresh); err != nil || !ok {
		t.Fatalf("stamp by the fresh jti after the retire = %v, %v; want accepted", ok, err)
	}

	// The receipt completes once, with its counts.
	if _, complete, _ := pg.PauseRevokeFor(ctx, run.ID, gen); complete {
		t.Fatal("receipt complete before RecordPauseRevoke")
	}
	// The credential counts are the generation's revoked rows whose event was accepted, the queued ones GitHub's.
	ins := `INSERT INTO run_pause_revoked_jtis (run_id, jti, pause_gen, kind, target_revoke, event_id, event_time, audited)
		VALUES ($1, $2, $3, 'github_token', $4, gen_random_uuid(), now(), $5)`
	for i, target := range []string{"queued", ""} {
		srExec(t, pool, ins, run.ID, "jti-"+strconv.Itoa(i), gen, target, true)
	}
	srExec(t, pool, ins, run.ID, "claimed-not-audited", gen, "queued", false)
	srExec(t, pool, ins, run.ID, "other-gen", gen+7, "", true)
	if err := pg.RecordPauseRevoke(ctx, run.ID, gen, "revoked"); err != nil {
		t.Fatal(err)
	}
	if r, complete, err := pg.PauseRevokeFor(ctx, run.ID, gen); err != nil || !complete || !r.Cut || r.Credentials != 2 ||
		r.GitHubQueued != 1 || r.ADO != "revoked" || r.JTIRevoke != "revoked" {
		t.Fatalf("receipt = %+v complete %v %v", r, complete, err)
	}
	if err := pg.RecordPauseRevoke(ctx, run.ID, gen+1, ""); err == nil {
		t.Fatal("RecordPauseRevoke of a generation never cut succeeded")
	}
}

// TestPG_EndRunCredentialLeases_ReapprovalAsked: a stopped pause ends the run's run-scoped credential approvals
// (APPROVED to EXPIRED, the decision kept), so the lease no longer covers a mint and the live lookup skips the row;
// another run's lease and a single-use approval are untouched.
func TestPG_EndRunCredentialLeases_ReapprovalAsked(t *testing.T) {
	ctx := context.Background()
	pool := runsPGPool(t)
	pg := store.NewPG(pool)
	run := srRun(t, pool, time.Minute, "")
	other := srRun(t, pool, time.Minute, "")
	insert := func(runID uuid.UUID, scope string) uuid.UUID {
		id := uuid.New()
		srExec(t, pool, `INSERT INTO approvals (id, run_id, kind, requested_scope, state, decided_by, reason, decision_scope, policy_generation)
			VALUES ($1, $2, 'credential', '{}'::jsonb, 'APPROVED', 'bob@example.com', 'ok for the run', $3, 1)`, id, runID, scope)
		return id
	}
	lease := insert(run.ID, string(types.ScopeRun))
	single := insert(run.ID, "once")
	otherLease := insert(other.ID, string(types.ScopeRun))

	const gen = int64(42)
	if _, err := pg.CutRunTokenLineage(ctx, run.ID, gen); err != nil {
		t.Fatal(err)
	}
	ended, err := pg.EndRunCredentialLeases(ctx, run.ID, gen)
	if err != nil || len(ended) != 1 || ended[0] != lease {
		t.Fatalf("EndRunCredentialLeases = %v, %v; want only the run's lease", ended, err)
	}
	state := func(id uuid.UUID) (st, by, reason string) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT state, decided_by, reason FROM approvals WHERE id = $1`, id).Scan(&st, &by, &reason); err != nil {
			t.Fatal(err)
		}
		return st, by, reason
	}
	if st, by, reason := state(lease); st != "EXPIRED" || by != "bob@example.com" || reason != "ok for the run" {
		t.Fatalf("the ended lease reads %q by %q reason %q; want EXPIRED with its decision kept", st, by, reason)
	}
	for _, id := range []uuid.UUID{single, otherLease} {
		if st, _, _ := state(id); st != "APPROVED" {
			t.Fatalf("approval %s reads %q; want APPROVED untouched", id, st)
		}
	}
	// The same statement owed the lease's approval.expire event, with a fixed id, until it is marked written.
	owed, err := pg.OwedPauseEvents(ctx, run.ID)
	if err != nil || len(owed) != 1 || owed[0].ApprovalID != lease || owed[0].Gen != gen || owed[0].EventID == uuid.Nil {
		t.Fatalf("owed events = %+v, %v; want one for the ended lease", owed, err)
	}
	if again, _ := pg.OwedPauseEvents(ctx, run.ID); len(again) != 1 || again[0].EventID != owed[0].EventID || !again[0].EventTime.Equal(owed[0].EventTime) {
		t.Fatalf("owed events on a second read = %+v; want the same id and time", again)
	}
	if err := pg.MarkPauseEventWritten(ctx, run.ID, lease); err != nil {
		t.Fatal(err)
	}
	if left, err := pg.OwedPauseEvents(ctx, run.ID); err != nil || len(left) != 0 {
		t.Fatalf("owed events after the write = %+v, %v; want none", left, err)
	}
	// A retry finds nothing left to end and keeps the first pass's count, written with the expiration.
	if again, err := pg.EndRunCredentialLeases(ctx, run.ID, gen); err != nil || len(again) != 0 {
		t.Fatalf("a second end = %v, %v; want nothing", again, err)
	}
	if r, _, err := pg.PauseRevokeFor(ctx, run.ID, gen); err != nil || r.LeasesEnded != 1 {
		t.Fatalf("receipt after the retry = %+v, %v; want one lease ended", r, err)
	}
}
