// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestPG_RunLease pins migration 0073 through the lease surface: which runs the
// sweep lists, the end's claim (once, only at or past the end, only RUNNING),
// lost_at/lost_reason reading back on the run, and a kept run never being
// claimed by the stale-watcher sweep.
func TestPG_RunLease(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	now := time.Now().UTC().Truncate(time.Microsecond)
	at := func(d time.Duration) *time.Time { v := now.Add(d); return &v }

	due := newRun(types.RunRunning)
	due.EndsAt, due.SandboxRef = at(-time.Minute), "ref-due"
	notYet := newRun(types.RunRunning)
	notYet.EndsAt = at(time.Hour)
	noEnd := newRun(types.RunRunning)
	finished := newRun(types.RunCompleted)
	finished.EndsAt = at(-time.Minute)
	for _, r := range []types.AgentRun{due, notYet, noEnd, finished} {
		persistRun(t, ctx, pool, r)
	}

	listed, err := pg.ListLeasedRuns(ctx)
	if err != nil {
		t.Fatalf("ListLeasedRuns: %v", err)
	}
	has := func(id uuid.UUID) bool {
		return slices.ContainsFunc(listed, func(r types.AgentRun) bool { return r.ID == id })
	}
	if !has(due.ID) || !has(notYet.ID) || has(noEnd.ID) || has(finished.ID) {
		t.Errorf("listed due=%v notYet=%v noEnd=%v finished=%v; want only the two RUNNING runs with an end",
			has(due.ID), has(notYet.ID), has(noEnd.ID), has(finished.ID))
	}

	for _, tc := range []struct {
		name string
		id   uuid.UUID
		want bool
	}{
		{"before its end", notYet.ID, false},
		{"a terminal run", finished.ID, false},
		{"at its end", due.ID, true},
		{"already ended", due.ID, false},
	} {
		got, err := pg.MarkRunEnded(ctx, tc.id, now)
		if err != nil || got != tc.want {
			t.Errorf("MarkRunEnded(%s) = %v, %v; want %v", tc.name, got, err, tc.want)
		}
	}
	ended, err := pg.GetRun(ctx, due.ID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if ended.LostAt == nil || !ended.LostAt.Equal(now) || ended.LostReason != types.LostEnded || ended.State != types.RunRunning {
		t.Errorf("ended run = lost %v %q state %s; want lost at %v, ended, still RUNNING",
			ended.LostAt, ended.LostReason, ended.State, now)
	}

	// A stale lease on the kept run must not hand it to a watcher.
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET watcher_heartbeat = now() - interval '1 hour' WHERE id=$1`, due.ID); err != nil {
		t.Fatalf("age the lease: %v", err)
	}
	claimed, _, err := pg.ClaimStaleRunWatchers(ctx, "lease-test", time.Minute, nil)
	if err != nil {
		t.Fatalf("ClaimStaleRunWatchers: %v", err)
	}
	if slices.ContainsFunc(claimed, func(r types.AgentRun) bool { return r.ID == due.ID }) {
		t.Error("the stale-watcher sweep claimed a kept run; its watcher would finalize and tear it down")
	}
}

// TestPG_MarkRunEndingSoon pins the warning bookkeeping: once per threshold per
// end, a closer threshold after a wider one but not the reverse, and a moved
// end re-arming everything.
func TestPG_MarkRunEndingSoon(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	end := time.Now().UTC().Add(50 * time.Minute).Truncate(time.Microsecond)
	r := newRun(types.RunRunning)
	r.EndsAt = &end
	end = *persistRun(t, ctx, pool, r).EndsAt // the end as stored (stampRunTimes)

	later := end.Add(time.Hour)
	for _, tc := range []struct {
		name   string
		endsAt time.Time
		sec    int
		want   bool
	}{
		{"1 h, first", end, 3600, true},
		{"1 h, again", end, 3600, false},
		{"24 h after 1 h", end, 86400, false},
		{"10 min", end, 600, true},
		{"a stale end", later, 3600, false},
	} {
		got, err := pg.MarkRunEndingSoon(ctx, r.ID, tc.endsAt, tc.sec)
		if err != nil || got != tc.want {
			t.Errorf("%s: MarkRunEndingSoon = %v, %v; want %v", tc.name, got, err, tc.want)
		}
	}
	if _, err := pool.Exec(ctx, `UPDATE agent_runs SET ends_at=$1 WHERE id=$2`, later, r.ID); err != nil {
		t.Fatalf("move the end: %v", err)
	}
	if got, err := pg.MarkRunEndingSoon(ctx, r.ID, later, 3600); err != nil || !got {
		t.Errorf("after the end moved: MarkRunEndingSoon = %v, %v; want true", got, err)
	}
}

// TestPG_SetRunEndAndWait pins the change a PATCH lands: only against the end
// and wait the caller read, never on a kept or terminal run, and No end as NULL.
func TestPG_SetRunEndAndWait(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	end := time.Now().UTC().Add(time.Hour).Truncate(time.Microsecond)
	later := end.Add(24 * time.Hour)
	live := newRun(types.RunRunning)
	live.EndsAt, live.WaitBudgetSec = &end, 600
	kept := newRun(types.RunRunning)
	kept.EndsAt = &end
	finished := newRun(types.RunCompleted)
	finished.EndsAt = &end
	rebootLost := newRun(types.RunRunning)
	rebootLost.EndsAt, rebootLost.WaitBudgetSec = &end, 600
	for _, r := range []*types.AgentRun{&live, &kept, &finished, &rebootLost} {
		*r = persistRun(t, ctx, pool, *r)
	}
	if _, err := pg.MarkRunEnded(ctx, kept.ID, end); err != nil {
		t.Fatalf("MarkRunEnded: %v", err)
	}
	// A run lost to a reboot can still move its end — extending it is how it
	// becomes revivable again (F1, long-holds design rev 4 §2.3). Only
	// LostEnded (MarkRunEnded, above) blocks the write.
	if _, err := pg.MarkRunLost(ctx, rebootLost.ID, types.LostReboot, time.Now().UTC(), 0); err != nil {
		t.Fatalf("MarkRunLost: %v", err)
	}

	for _, tc := range []struct {
		name       string
		id         uuid.UUID
		fromLimits types.RunLimits
		fromEnd    *time.Time
		fromWait   int
		want       bool
	}{
		{"a stale end", live.ID, types.RunLimits{}, &later, 600, false},
		{"a stale wait", live.ID, types.RunLimits{}, live.EndsAt, 60, false},
		// The gate was read from limits a re-clamp has since tightened.
		{"stale limits", live.ID, types.RunLimits{UserChangesLimits: true}, live.EndsAt, 600, false},
		{"a kept run", kept.ID, types.RunLimits{}, kept.EndsAt, 0, false},
		{"a terminal run", finished.ID, types.RunLimits{}, finished.EndsAt, 0, false},
		{"a reboot-lost run", rebootLost.ID, types.RunLimits{}, rebootLost.EndsAt, 600, true},
		{"the values read", live.ID, types.RunLimits{}, live.EndsAt, 600, true},
		{"the same values again", live.ID, types.RunLimits{}, live.EndsAt, 600, false},
	} {
		got, err := pg.SetRunEndAndWait(ctx, tc.id, tc.fromLimits, tc.fromEnd, tc.fromWait, &later, 1200, nil)
		if err != nil || got != tc.want {
			t.Errorf("%s: SetRunEndAndWait = %v, %v; want %v", tc.name, got, err, tc.want)
		}
	}
	moved, err := pg.GetRun(ctx, live.ID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if moved.EndsAt == nil || !moved.EndsAt.Equal(later) || moved.WaitBudgetSec != 1200 {
		t.Errorf("run = ends %v wait %d; want %v and 1200", moved.EndsAt, moved.WaitBudgetSec, later)
	}
	if got, err := pg.SetRunEndAndWait(ctx, live.ID, types.RunLimits{}, &later, 1200, nil, 1200, nil); err != nil || !got {
		t.Fatalf("to No end: %v, %v; want true", got, err)
	}
	if moved, _ := pg.GetRun(ctx, live.ID); moved.EndsAt != nil {
		t.Errorf("ends_at = %v, want NULL (no end)", moved.EndsAt)
	}
	if got, err := pg.SetRunEndAndWait(ctx, live.ID, types.RunLimits{}, nil, 1200, &end, 1200, nil); err != nil || !got {
		t.Errorf("from No end: %v, %v; want true — a NULL end compares as the value read", got, err)
	}
}

// TestPG_KeptRunsStillCountQuota pins CountActiveRunsBy (the governance
// quota's one read) against a KEPT run: a run whose lease ended stays
// state=RUNNING — MarkRunEnded stamps lost_at/lost_reason but deliberately
// never moves state (TestPG_RunLease) — and CountActiveRunsBy's predicate is
// `state = ANY(NonTerminalRunStates)`, which never looks at lost_at at all.
// A member's kept run must keep occupying their MaxConcurrentRuns slot: files
// and credentials it holds are held BY that slot, and a quota that stopped
// counting it the moment it was kept would let the same member launch a
// replacement on top of it.
func TestPG_KeptRunsStillCountQuota(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	me := "kept-quota-" + uuid.NewString() + "@example.com"
	now := time.Now().UTC().Truncate(time.Microsecond)
	past := now.Add(-time.Minute)

	live := newRun(types.RunRunning)
	live.CreatedBy = me
	kept := newRun(types.RunRunning)
	kept.CreatedBy, kept.EndsAt = me, &past
	persistRun(t, ctx, pool, live)
	persistRun(t, ctx, pool, kept)

	if got, err := pg.CountActiveRunsBy(ctx, me); err != nil || got != 2 {
		t.Fatalf("before the lease ends: count = %d, %v; want 2", got, err)
	}

	ended, err := pg.MarkRunEnded(ctx, kept.ID, now)
	if err != nil || !ended {
		t.Fatalf("MarkRunEnded: %v, %v; want true", ended, err)
	}
	row, err := pg.GetRun(ctx, kept.ID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if row.State != types.RunRunning || row.LostAt == nil || row.LostReason != types.LostEnded {
		t.Fatalf("kept run = state %s lost %v %q; want still RUNNING, marked ended", row.State, row.LostAt, row.LostReason)
	}

	if got, err := pg.CountActiveRunsBy(ctx, me); err != nil || got != 2 {
		t.Errorf("after the lease ended (kept): count = %d, %v; want still 2 — a kept run still holds its quota slot", got, err)
	}
}

// endedRun persists a RUNNING run whose end passed an hour ago and which the
// lease ended a minute ago; it returns the run and when it ended.
func endedRun(t *testing.T, ctx context.Context, pg store.PG, now time.Time) (types.AgentRun, time.Time) {
	t.Helper()
	end := now.Add(-time.Hour)
	r := newRun(types.RunRunning)
	r.EndsAt = &end
	r = persistRun(t, ctx, pg.Pool, r) // the row as stored: the create re-anchors its end on the database's clock (stampRunTimes)
	endedAt := now.Add(-time.Minute)
	if ok, err := pg.MarkRunEnded(ctx, r.ID, endedAt); err != nil || !ok {
		t.Fatalf("MarkRunEnded = %v, %v", ok, err)
	}
	return r, endedAt
}

const testEndedGrace = 7 * 24 * time.Hour

// keptAt is the ended condition for the mark lostAt, decided at at.
func keptAt(lostAt, at time.Time) *store.EndedKept {
	return &store.EndedKept{LostAt: lostAt, KeptAfter: at.Add(-testEndedGrace), Now: at}
}

// TestPG_EndedRunExtensionHonorsTheKeptMark pins #1061's extension write: a
// run its own end stopped moves its end only under the ended condition, only
// for the exact mark the caller read, and only while its files grace is live
// as of the write; the mark itself stays, so the grace is not renewed. The
// ended condition never lets a run that is not ended move.
func TestPG_EndedRunExtensionHonorsTheKeptMark(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	now := time.Now().UTC().Truncate(time.Microsecond)
	r, endedAt := endedRun(t, ctx, pg, now)
	later := now.Add(24 * time.Hour)

	for _, tc := range []struct {
		name  string
		ended *store.EndedKept
		want  bool
	}{
		{"without the ended condition", nil, false},
		{"another mark", keptAt(endedAt.Add(time.Second), now), false},
		{"the grace has run out", keptAt(endedAt, endedAt.Add(testEndedGrace)), false},
		{"the mark read, inside the grace", keptAt(endedAt, now), true},
	} {
		got, err := pg.SetRunEndAndWait(ctx, r.ID, r.RunLimits, r.EndsAt, r.WaitBudgetSec, &later, r.WaitBudgetSec, tc.ended)
		if err != nil || got != tc.want {
			t.Errorf("%s: SetRunEndAndWait = %v, %v; want %v", tc.name, got, err, tc.want)
		}
	}
	got, err := pg.GetRun(ctx, r.ID)
	if err != nil {
		t.Fatalf("GetRun: %v", err)
	}
	if got.EndsAt == nil || !got.EndsAt.Equal(later) || got.LostAt == nil || !got.LostAt.Equal(endedAt) ||
		got.LostReason != types.LostEnded || got.State != types.RunRunning {
		t.Errorf("run = ends %v lost %v %q state %s; want the new end and the SAME ended mark %v, still RUNNING",
			got.EndsAt, got.LostAt, got.LostReason, got.State, endedAt)
	}

	live := newRun(types.RunRunning)
	live.EndsAt = &later
	persistRun(t, ctx, pool, live)
	if ok, err := pg.SetRunEndAndWait(ctx, live.ID, live.RunLimits, &later, live.WaitBudgetSec, &now, live.WaitBudgetSec, keptAt(endedAt, now)); err != nil || ok {
		t.Errorf("a live run under the ended condition = %v, %v; want false", ok, err)
	}
}

// TestPG_RunContainmentError pins migration 0088 (#1060): the error is set only
// on a RUNNING kept run, refreshed with the first failure's time kept, read
// back on the run, and cleared once — only the clear that found it set says so,
// so the resolution is audited once. A revive's claim clears it too.
func TestPG_RunContainmentError(t *testing.T) {
	pool := runsPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	now := time.Now().UTC().Truncate(time.Microsecond)
	end := now.Add(-time.Minute)
	kept := newRun(types.RunRunning)
	kept.EndsAt = &end
	live := newRun(types.RunRunning)
	for _, r := range []types.AgentRun{kept, live} {
		persistRun(t, ctx, pool, r)
	}
	if _, err := pg.MarkRunEnded(ctx, kept.ID, now); err != nil {
		t.Fatalf("MarkRunEnded: %v", err)
	}
	read := func(id uuid.UUID) types.AgentRun {
		t.Helper()
		r, err := pg.GetRun(ctx, id)
		if err != nil {
			t.Fatalf("GetRun: %v", err)
		}
		return r
	}

	before, err := pg.DatabaseNow(ctx)
	if err != nil {
		t.Fatalf("DatabaseNow: %v", err)
	}
	var first *time.Time
	for _, msg := range []string{"first", "second"} {
		if err := pg.SetRunContainmentError(ctx, kept.ID, msg); err != nil {
			t.Fatalf("SetRunContainmentError(%s): %v", msg, err)
		}
		if err := pg.SetRunContainmentError(ctx, live.ID, msg); err != nil {
			t.Fatalf("SetRunContainmentError(live): %v", err)
		}
		if first == nil {
			first = read(kept.ID).ContainmentErrorAt
		}
	}
	after, err := pg.DatabaseNow(ctx)
	if err != nil {
		t.Fatalf("DatabaseNow: %v", err)
	}
	// The stamp is the database's now() at the first failure, kept by the second.
	if r := read(kept.ID); r.ContainmentError != "second" || r.ContainmentErrorAt == nil || first == nil ||
		!r.ContainmentErrorAt.Equal(*first) || r.ContainmentErrorAt.Before(before) || r.ContainmentErrorAt.After(after) {
		t.Errorf("kept run = %q at %v; want the latest error at the first failure's time %v, inside [%v, %v] on the database's clock",
			r.ContainmentError, r.ContainmentErrorAt, first, before, after)
	}
	if r := read(live.ID); r.ContainmentError != "" || r.ContainmentErrorAt != nil {
		t.Errorf("live run = %q at %v; want nothing — only a kept run's containment is unresolved", r.ContainmentError, r.ContainmentErrorAt)
	}

	for i, want := range []bool{true, false} {
		if got, err := pg.ClearRunContainmentError(ctx, kept.ID); err != nil || got != want {
			t.Errorf("ClearRunContainmentError #%d = %v, %v; want %v", i+1, got, err, want)
		}
	}
	if r := read(kept.ID); r.ContainmentError != "" || r.ContainmentErrorAt != nil {
		t.Errorf("after the clear = %q at %v; want both NULL", r.ContainmentError, r.ContainmentErrorAt)
	}

	lost := newRun(types.RunRunning)
	persistRun(t, ctx, pool, lost)
	if _, err := pg.MarkRunLost(ctx, lost.ID, types.LostOutage, now, 0); err != nil {
		t.Fatalf("MarkRunLost: %v", err)
	}
	if err := pg.SetRunContainmentError(ctx, lost.ID, "boom"); err != nil {
		t.Fatalf("SetRunContainmentError(lost): %v", err)
	}
	if got, err := pg.MarkRunRevived(ctx, lost.ID, types.LostOutage, nil, 0, false); err != nil || !got {
		t.Fatalf("MarkRunRevived = %v, %v; want true", got, err)
	}
	if r := read(lost.ID); r.ContainmentError != "" || r.ContainmentErrorAt != nil {
		t.Errorf("after a revive = %q at %v; want both NULL — the new proxy replaces the one it was about", r.ContainmentError, r.ContainmentErrorAt)
	}
}
