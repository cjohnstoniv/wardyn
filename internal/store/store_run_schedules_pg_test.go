// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/store"
)

// runScheduleRow is a daily schedule of owner's, next due at next.
func runScheduleRow(owner string, next time.Time) store.RunSchedule {
	return store.RunSchedule{ID: uuid.New(), Owner: owner, Every: "daily", LocalTime: "09:00", TimeZone: "Europe/London",
		Request: json.RawMessage(`{"agent":"claude-code"}`), Authority: json.RawMessage(`{"sub":"` + owner + `","groups":null}`),
		AuthorityAt: next.Add(-time.Hour), NextAt: next}
}

// The schedule limit counts one owner's rows only: an owner at the limit is refused with
// ErrRunScheduleLimit and nothing is written, while another owner still creates.
func TestRunSchedules_LimitIsPerOwner_PG(t *testing.T) {
	pg := store.NewPG(runsPGPoolIsolated(t))
	ctx := t.Context()
	next := time.Now().UTC().Add(time.Hour).Truncate(time.Microsecond)
	for range 2 {
		if err := pg.CreateRunSchedule(ctx, runScheduleRow("sub-a", next), 2); err != nil {
			t.Fatal(err)
		}
	}
	if err := pg.CreateRunSchedule(ctx, runScheduleRow("sub-a", next), 2); !errors.Is(err, store.ErrRunScheduleLimit) {
		t.Fatalf("a third schedule at a limit of 2 = %v, want ErrRunScheduleLimit", err)
	}
	if got, err := pg.ListRunSchedules(ctx, "sub-a", store.Page{}); err != nil || len(got) != 2 {
		t.Fatalf("sub-a's schedules = %d, %v; want 2", len(got), err)
	}
	if err := pg.CreateRunSchedule(ctx, runScheduleRow("sub-b", next), 2); err != nil {
		t.Fatalf("another owner's schedule = %v, want it created", err)
	}
	if all, err := pg.ListRunSchedules(ctx, "", store.Page{}); err != nil || len(all) != 3 {
		t.Fatalf("every schedule = %d, %v; want 3", len(all), err)
	}
}

// A page of the list is a window of the next_at, id order: the pages together are every row once, in that order.
func TestRunSchedules_ListPages_PG(t *testing.T) {
	pg := store.NewPG(runsPGPoolIsolated(t))
	ctx := t.Context()
	next := time.Now().UTC().Add(time.Hour).Truncate(time.Microsecond)
	for i := range 5 {
		if err := pg.CreateRunSchedule(ctx, runScheduleRow("sub-"+string(rune('a'+i%2)), next.Add(time.Duration(i/2)*time.Minute)), 20); err != nil {
			t.Fatal(err)
		}
	}
	all, err := pg.ListRunSchedules(ctx, "", store.Page{})
	if err != nil || len(all) != 5 {
		t.Fatalf("every schedule = %d, %v; want 5", len(all), err)
	}
	var paged []store.RunSchedule
	for offset := 0; offset < 5; offset += 2 {
		got, err := pg.ListRunSchedules(ctx, "", store.Page{Limit: 2, Offset: offset})
		if err != nil {
			t.Fatal(err)
		}
		paged = append(paged, got...)
	}
	if len(paged) != len(all) {
		t.Fatalf("pages of 2 read %d schedules, want %d", len(paged), len(all))
	}
	for i := range all {
		if paged[i].ID != all[i].ID {
			t.Errorf("row %d of the pages is %s, want %s", i, paged[i].ID, all[i].ID)
		}
	}
}

// The id-ordered read continues after an id, and a schedule's next_at moving between two pages does not make it
// skip or repeat a row.
func TestRunSchedules_ListAfterIDSurvivesAdvance_PG(t *testing.T) {
	pg := store.NewPG(runsPGPoolIsolated(t))
	ctx := t.Context()
	next := time.Now().UTC().Add(time.Hour).Truncate(time.Microsecond)
	for i := range 5 {
		if err := pg.CreateRunSchedule(ctx, runScheduleRow("sub-a", next.Add(time.Duration(i)*time.Minute)), 20); err != nil {
			t.Fatal(err)
		}
	}
	first, err := pg.ListRunSchedulesAfter(ctx, "", uuid.Nil, 2)
	if err != nil || len(first) != 2 {
		t.Fatalf("first page = %d, %v; want 2", len(first), err)
	}
	for _, sc := range first {
		if _, err := pg.Pool.Exec(ctx, `UPDATE run_schedules SET next_at = next_at + interval '1 day' WHERE id = $1`, sc.ID); err != nil {
			t.Fatal(err)
		}
	}
	seen := map[uuid.UUID]int{first[0].ID: 1, first[1].ID: 1}
	after := first[1].ID
	for {
		page, err := pg.ListRunSchedulesAfter(ctx, "", after, 2)
		if err != nil {
			t.Fatal(err)
		}
		for _, sc := range page {
			seen[sc.ID]++
			after = sc.ID
		}
		if len(page) < 2 {
			break
		}
	}
	if len(seen) != 5 {
		t.Errorf("the walk read %d schedules, want 5", len(seen))
	}
	for id, n := range seen {
		if n != 1 {
			t.Errorf("schedule %s read %d times", id, n)
		}
	}
}

// The due read skips a paused schedule and one not yet due; the advance is a compare-and-set on next_at.
func TestRunSchedules_DueSkipsPaused_PG(t *testing.T) {
	pg := store.NewPG(runsPGPoolIsolated(t))
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Microsecond)
	due, paused, later := runScheduleRow("sub-a", now.Add(-time.Minute)), runScheduleRow("sub-a", now.Add(-time.Minute)), runScheduleRow("sub-a", now.Add(time.Hour))
	for _, sc := range []store.RunSchedule{due, paused, later} {
		if err := pg.CreateRunSchedule(ctx, sc, 20); err != nil {
			t.Fatal(err)
		}
	}
	if ok, err := pg.PauseRunSchedule(ctx, paused.ID, "by_owner", now); err != nil || !ok {
		t.Fatalf("pause = %v %v", ok, err)
	}
	got, err := pg.DueRunSchedules(ctx, now, time.Time{}, uuid.Nil, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ID != due.ID {
		t.Fatalf("due schedules = %+v; want only %s", got, due.ID)
	}
	next := due.NextAt.Add(24 * time.Hour)
	if ok, err := pg.AdvanceRunSchedule(ctx, due.ID, due.NextAt, next, nil, "missed"); err != nil || !ok {
		t.Fatalf("advance = %v %v", ok, err)
	}
	if ok, err := pg.AdvanceRunSchedule(ctx, due.ID, due.NextAt, next, nil, "missed"); err != nil || ok {
		t.Fatalf("a second advance of the same occurrence = %v %v; want false", ok, err)
	}
	if got, err := pg.DueRunSchedules(ctx, now, time.Time{}, uuid.Nil, 50); err != nil || len(got) != 0 {
		t.Fatalf("due after the advance = %d, %v; want none", len(got), err)
	}
}

// DueRunSchedules pages by keyset: each page continues after the last row of the one before in (next_at, id) order,
// so schedules that share one start time (a common booking minute) are walked whole, none repeated and none skipped.
func TestRunSchedules_DueKeysetPagesAlignedStarts_PG(t *testing.T) {
	pg := store.NewPG(runsPGPoolIsolated(t))
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Microsecond)
	want := map[uuid.UUID]bool{}
	for i := range 7 {
		// Six rows at one start time, then one later: the page boundary falls inside the tied rows.
		next := now.Add(-time.Minute)
		if i == 6 {
			next = now.Add(-30 * time.Second)
		}
		sc := runScheduleRow("sub-"+strconv.Itoa(i), next)
		if err := pg.CreateRunSchedule(ctx, sc, 20); err != nil {
			t.Fatal(err)
		}
		want[sc.ID] = true
	}
	var seen []store.RunSchedule
	afterAt, afterID := time.Time{}, uuid.Nil
	for pages := 0; pages < 10; pages++ {
		page, err := pg.DueRunSchedules(ctx, now, afterAt, afterID, 4)
		if err != nil {
			t.Fatal(err)
		}
		seen = append(seen, page...)
		if len(page) < 4 {
			break
		}
		afterAt, afterID = page[len(page)-1].NextAt, page[len(page)-1].ID
	}
	if len(seen) != 7 {
		t.Fatalf("pages of 4 read %d schedules; want all 7", len(seen))
	}
	for i, sc := range seen {
		if !want[sc.ID] {
			t.Errorf("row %d (%s) repeated or unknown", i, sc.ID)
		}
		delete(want, sc.ID)
		if i > 0 && (seen[i-1].NextAt.After(sc.NextAt) || (seen[i-1].NextAt.Equal(sc.NextAt) && bytes.Compare(seen[i-1].ID[:], sc.ID[:]) >= 0)) {
			t.Errorf("row %d is out of (next_at, id) order", i)
		}
	}
}

// DueRunSchedulesWithFresh answers, ahead of the due schedules after the key, the due schedules at or before it made
// or resumed at or after since, all in (next_at, id) order; an older one at or before the key, a paused one and one not
// yet due are left out.
func TestRunSchedules_DueWithFreshTakesNewRowsBehindTheKey_PG(t *testing.T) {
	pg := store.NewPG(runsPGPoolIsolated(t))
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Microsecond)
	since := now.Add(-3 * time.Minute)
	row := func(owner string, next, authorityAt time.Time) store.RunSchedule {
		sc := runScheduleRow(owner, next)
		sc.AuthorityAt = authorityAt
		if err := pg.CreateRunSchedule(ctx, sc, 20); err != nil {
			t.Fatal(err)
		}
		return sc
	}
	oldBehind := row("sub-old", now.Add(-time.Minute), now.Add(-time.Hour))
	freshBehind := row("sub-fresh", now.Add(30*time.Second), now)
	key := row("sub-key", now.Add(time.Minute), now.Add(-time.Hour)) // the reader's position
	ahead := row("sub-ahead", now.Add(90*time.Second), now.Add(-time.Hour))
	row("sub-late", now.Add(time.Hour), now) // fresh, but not due
	paused := row("sub-paused", now.Add(20*time.Second), now)
	if _, err := pg.PauseRunSchedule(ctx, paused.ID, "by_owner", now); err != nil {
		t.Fatal(err)
	}
	got, err := pg.DueRunSchedulesWithFresh(ctx, now.Add(2*time.Minute), key.NextAt, key.ID, since, 50)
	if err != nil {
		t.Fatal(err)
	}
	var ids []uuid.UUID
	for _, sc := range got {
		ids = append(ids, sc.ID)
	}
	if want := []uuid.UUID{freshBehind.ID, ahead.ID}; !slices.Equal(ids, want) {
		t.Fatalf("the page = %v; want the fresh one behind the key, then the one after it (%v), not %s", ids, want, oldBehind.ID)
	}
}

// AdvanceRunScheduleAndPause records the occurrence and pauses an active schedule in one write; a schedule already
// paused keeps its own pause and reason, and an advance that lost its compare-and-set writes nothing.
func TestRunSchedules_AdvanceAndPauseIsOneWrite_PG(t *testing.T) {
	pg := store.NewPG(runsPGPoolIsolated(t))
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Microsecond)
	runID := uuid.New()
	active, paused := runScheduleRow("sub-a", now.Add(time.Minute)), runScheduleRow("sub-b", now.Add(time.Minute))
	for _, sc := range []store.RunSchedule{active, paused} {
		if err := pg.CreateRunSchedule(ctx, sc, 20); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := pg.PauseRunSchedule(ctx, paused.ID, "by_owner", now.Add(-time.Hour)); err != nil {
		t.Fatal(err)
	}
	next := now.Add(24 * time.Hour)
	for _, tc := range []struct {
		sc                 store.RunSchedule
		wasNext            time.Time
		won, wrote         bool
		wantReason, wantOf string
	}{
		{active, now.Add(time.Hour), false, false, "", ""}, // a lost compare-and-set
		{active, active.NextAt, true, true, "identity_inactive", "cancel_pending:identity_inactive"},
		{paused, paused.NextAt, true, false, "by_owner", "cancel_pending:identity_inactive"},
	} {
		won, wrote, err := pg.AdvanceRunScheduleAndPause(ctx, tc.sc.ID, tc.wasNext, next, &runID, "cancel_pending:identity_inactive", "identity_inactive", now)
		if err != nil || won != tc.won || wrote != tc.wrote {
			t.Fatalf("%s from %v: won %v, paused %v, %v; want %v, %v", tc.sc.Owner, tc.wasNext, won, wrote, err, tc.won, tc.wrote)
		}
		got, err := pg.GetRunSchedule(ctx, tc.sc.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.PausedReason != tc.wantReason || got.LastOutcome != tc.wantOf || (tc.won && (!got.NextAt.Equal(next) || got.LastRunID == nil || *got.LastRunID != runID)) {
			t.Errorf("%s after the write: %+v; want paused %q, outcome %q", tc.sc.Owner, got, tc.wantReason, tc.wantOf)
		}
	}
}

// PendingRunScheduleCancels pages by keyset as DueRunSchedules does: each page continues after the last row of the one
// before in (next_at, id) order, through rows that share one next_at, and a schedule whose last outcome is not a
// pending cancel is never listed.
func TestRunSchedules_PendingCancelsPageByKeyset_PG(t *testing.T) {
	pg := store.NewPG(runsPGPoolIsolated(t))
	ctx := t.Context()
	at := time.Now().UTC().Add(time.Hour).Truncate(time.Microsecond)
	want := map[uuid.UUID]bool{}
	for i := range 4 {
		sc := runScheduleRow("sub-"+strconv.Itoa(i), at)
		if err := pg.CreateRunSchedule(ctx, sc, 20); err != nil {
			t.Fatal(err)
		}
		outcome := "cancel_pending:schedule_paused"
		if i == 3 {
			outcome = "booked"
		} else {
			want[sc.ID] = true
		}
		runID := uuid.New()
		if ok, err := pg.AdvanceRunSchedule(ctx, sc.ID, at, at.Add(24*time.Hour), &runID, outcome); err != nil || !ok {
			t.Fatalf("advance: %v %v", ok, err)
		}
	}
	afterAt, afterID := time.Time{}, uuid.Nil
	for range 3 {
		page, err := pg.PendingRunScheduleCancels(ctx, "cancel_pending:", afterAt, afterID, 1)
		if err != nil || len(page) != 1 || !want[page[0].ID] {
			t.Fatalf("a page of 1 after %s = %v, %v; want one pending cancel not read before", afterID, page, err)
		}
		delete(want, page[0].ID)
		afterAt, afterID = page[0].NextAt, page[0].ID
	}
	if page, err := pg.PendingRunScheduleCancels(ctx, "cancel_pending:", afterAt, afterID, 1); err != nil || len(page) != 0 {
		t.Fatalf("the page after the last pending cancel = %v, %v; want none", page, err)
	}
}

// The erasure's delete fails for a role without the grant, leaving the schedule in place, and goes through for a
// role holding SELECT and DELETE without INSERT: INSERT never decides it.
func TestRunSchedules_EraseFailsWithoutTheGrant_PG(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	ctx := t.Context()
	if err := pg.CreateRunSchedule(ctx, runScheduleRow("sub-a", time.Now().UTC().Add(time.Hour)), 20); err != nil {
		t.Fatal(err)
	}
	role := "wardyn_nosched_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	if _, err := pool.Exec(ctx, `CREATE ROLE `+role+` NOLOGIN`); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DROP OWNED BY `+role+`; DROP ROLE IF EXISTS `+role) })
	cfg := pool.Config()
	cfg.ConnConfig.RuntimeParams["role"] = role // every connection of this pool runs as the role
	restricted, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(restricted.Close)
	count := func() int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM run_schedules WHERE owner = 'sub-a'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n, err := store.NewPG(restricted).DeleteRunSchedulesOf(ctx, "sub-a"); err == nil {
		t.Fatalf("erase without the grant = %d, nil; want an error", n)
	}
	if n := count(); n != 1 {
		t.Fatalf("schedules after the refused erase = %d, want 1", n)
	}
	if _, err := pool.Exec(ctx, `GRANT SELECT, DELETE ON run_schedules TO `+role); err != nil {
		t.Fatal(err)
	}
	if n, err := store.NewPG(restricted).DeleteRunSchedulesOf(ctx, "sub-a"); err != nil || n != 1 {
		t.Fatalf("erase with SELECT and DELETE but no INSERT = %d, %v; want 1", n, err)
	}
	if n := count(); n != 0 {
		t.Fatalf("schedules after the erase = %d, want 0", n)
	}
	if err := pg.CreateRunSchedule(ctx, runScheduleRow("sub-a", time.Now().UTC().Add(time.Hour)), 20); err != nil {
		t.Fatal(err)
	}
	if n, err := pg.DeleteRunSchedulesOf(ctx, "sub-a"); err != nil || n != 1 {
		t.Fatalf("erase as the owner role = %d, %v; want 1", n, err)
	}
}
