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
	if row, ok, err := pg.PauseRunSchedule(ctx, paused.ID, "by_owner", now); err != nil || !ok || row.ID != paused.ID || row.PausedAt == nil || row.PausedReason != "by_owner" {
		t.Fatalf("pause = %+v %v %v, want the paused row", row, ok, err)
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
	if _, _, err := pg.PauseRunSchedule(ctx, paused.ID, "by_owner", now); err != nil {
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

// RecordRunSchedule and PauseRunScheduleAsRead write only to the schedule as the sweep read it. A schedule paused and
// resumed since, with exactly the same next_at (a resume before the slot), refuses a record and a pause read under its
// old authority, except an owed cancel, which is recorded without its pause; the same writes under the new authority
// apply. Two resumes at one clock reading are still two generations, and a resume by an older server, which drops the
// generation and takes a fresh authority time, still replaces the authority read. The pause applies to an active
// schedule only, and paused says whether this write paused it, even for a schedule already paused at the same time
// with the same reason.
func TestRunSchedules_RecordIsFencedOnTheAuthorityRead_PG(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	pg := store.NewPG(pool)
	ctx := t.Context()
	now := time.Now().UTC().Truncate(time.Microsecond)
	slot, next := now.Add(time.Minute), now.Add(24*time.Hour)
	runID := uuid.New()
	mk := func(owner string) store.RunSchedule {
		sc := runScheduleRow(owner, slot)
		if err := pg.CreateRunSchedule(ctx, sc, 20); err != nil {
			t.Fatal(err)
		}
		got, err := pg.GetRunSchedule(ctx, sc.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got // its authority time as stored
	}
	pause := func(sc store.RunSchedule, reason string, at time.Time) {
		if _, ok, err := pg.PauseRunSchedule(ctx, sc.ID, reason, at); err != nil || !ok {
			t.Fatalf("pause %s: %v, %v", sc.Owner, ok, err)
		}
	}
	active, byOwner, same := mk("sub-active"), mk("sub-by-owner"), mk("sub-same")
	pause(byOwner, "by_owner", now.Add(-time.Hour))
	pause(same, "identity_inactive", now) // already paused at the write's own time, with its reason
	resumed, owedResumed, twice := mk("sub-resumed"), mk("sub-owed"), mk("sub-twice")
	newAuthority := now.Add(-time.Second)
	resume := func(sc store.RunSchedule) {
		pause(sc, "by_owner", now.Add(-time.Minute))
		got, ok, err := pg.ResumeRunSchedule(ctx, sc.ID, sc.Authority, newAuthority, func(store.RunSchedule) time.Time { return slot })
		if err != nil || !ok || got.PausedAt != nil || !got.NextAt.Equal(slot) || !got.AuthorityAt.Equal(newAuthority) {
			t.Fatalf("resume %s: %+v, %v, %v", sc.Owner, got, ok, err)
		}
	}
	for _, sc := range []store.RunSchedule{resumed, owedResumed, twice, twice} {
		resume(sc)
	}
	if got, err := pg.GetRunSchedule(ctx, twice.ID); err != nil || got.Generation != 2 || !got.AuthorityAt.Equal(newAuthority) {
		t.Fatalf("resumed twice at one clock reading: %+v, %v; want generation 2", got, err)
	}
	// older is resumed by a server older than the generation: its authority without one, taken at olderAt.
	older, olderAt := mk("sub-older"), now.Add(-2*time.Second)
	oldResume := func(sc store.RunSchedule) {
		if _, err := pool.Exec(ctx, `UPDATE run_schedules SET authority = authority - 'schedule_generation', authority_at = $2
			WHERE id = $1`, sc.ID, olderAt); err != nil {
			t.Fatal(err)
		}
	}
	oldResume(older)
	// rec is a record read at generation and the authority time of sc as created, or newAuthority once resumed.
	rec := func(sc store.RunSchedule, wasNext time.Time, generation int64, pause string, owed bool) store.RunScheduleRecord {
		at := sc.AuthorityAt
		if generation > 0 {
			at = newAuthority
		}
		return store.RunScheduleRecord{ID: sc.ID, WasNext: wasNext, Generation: generation, AuthorityAt: at, Next: next, RunID: &runID,
			Outcome: "cancel_pending:identity_inactive", Pause: pause, PausedAt: now, Owed: owed}
	}
	underOlder := rec(older, slot, 0, "groups_changed", false)
	underOlder.AuthorityAt = olderAt
	for _, tc := range []struct {
		name              string
		r                 store.RunScheduleRecord
		won, paused       bool
		reason, outcome   string
		active, nextMoved bool
	}{
		{"lost compare-and-set on next_at", rec(active, slot.Add(time.Hour), 0, "identity_inactive", false), false, false, "", "", true, false},
		{"resumed: decision under the old authority", rec(resumed, slot, 0, "groups_changed", false), false, false, "", "", true, false},
		{"resumed: owed cancel under the old authority", rec(owedResumed, slot, 0, "identity_inactive", true), true, false, "", "cancel_pending:identity_inactive", true, true},
		{"active, the authority read", rec(active, slot, 0, "identity_inactive", false), true, true, "identity_inactive", "cancel_pending:identity_inactive", false, true},
		{"resumed: decision under the new authority", rec(resumed, slot, 1, "groups_changed", false), true, true, "groups_changed", "cancel_pending:identity_inactive", false, true},
		{"resumed twice at one clock reading: decision under the first", rec(twice, slot, 1, "groups_changed", false), false, false, "", "", true, false},
		{"resumed twice at one clock reading: decision under the second", rec(twice, slot, 2, "groups_changed", false), true, true, "groups_changed", "cancel_pending:identity_inactive", false, true},
		{"paused by its owner", rec(byOwner, slot, 0, "identity_inactive", false), true, false, "by_owner", "cancel_pending:identity_inactive", false, true},
		{"paused at the same time, same reason", rec(same, slot, 0, "identity_inactive", false), true, false, "identity_inactive", "cancel_pending:identity_inactive", false, true},
		{"resumed by an older server: decision under the authority before it", rec(older, slot, 0, "groups_changed", false), false, false, "", "", true, false},
		{"resumed by an older server: decision under its authority", underOlder, true, true, "groups_changed", "cancel_pending:identity_inactive", false, true},
	} {
		won, paused, err := pg.RecordRunSchedule(ctx, tc.r)
		if err != nil || won != tc.won || paused != tc.paused {
			t.Fatalf("%s: won %v, paused %v, %v; want %v, %v", tc.name, won, paused, err, tc.won, tc.paused)
		}
		got, err := pg.GetRunSchedule(ctx, tc.r.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.PausedReason != tc.reason || (got.PausedAt == nil) != tc.active || got.LastOutcome != tc.outcome || got.NextAt.Equal(next) != tc.nextMoved {
			t.Errorf("%s: schedule %+v; want paused %q (active %v), outcome %q, moved %v", tc.name, got, tc.reason, tc.active, tc.outcome, tc.nextMoved)
		}
	}
	// The same pause alone: refused under the authority a resume replaced, applied under the new one, from this server
	// or an older one.
	other, otherOld := mk("sub-other"), mk("sub-other-older")
	resume(other)
	oldResume(otherOld)
	for _, tc := range []struct {
		sc         store.RunSchedule
		generation int64
		at         time.Time
		want       bool
	}{{other, 0, other.AuthorityAt, false}, {other, 1, newAuthority, true}, {otherOld, 0, otherOld.AuthorityAt, false}, {otherOld, 0, olderAt, true}} {
		if ok, err := pg.PauseRunScheduleAsRead(ctx, tc.sc.ID, tc.generation, tc.at, "groups_changed", now); err != nil || ok != tc.want {
			t.Fatalf("pause of %s read at generation %d, %s: %v, %v; want %v", tc.sc.Owner, tc.generation, tc.at, ok, err, tc.want)
		}
	}
}

// An owed record with NextFrom computes its next start from the row under the write's lock: a resume after the read,
// with a newer authority time, is the one the next start follows, and the owed outcome is still written without its
// pause. A record without NextFrom writes the Next it was given.
func TestRunSchedules_OwedRecordTakesItsNextFromTheLockedRow_PG(t *testing.T) {
	pg := store.NewPG(runsPGPoolIsolated(t))
	ctx := t.Context()
	slot := time.Now().UTC().Add(-72 * time.Hour).Truncate(time.Microsecond)
	sc := runScheduleRow("sub-owed-next", slot)
	if err := pg.CreateRunSchedule(ctx, sc, 20); err != nil {
		t.Fatal(err)
	}
	read, err := pg.GetRunSchedule(ctx, sc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok, err := pg.PauseRunSchedule(ctx, sc.ID, "by_owner", slot); err != nil || !ok {
		t.Fatalf("pause: %v, %v", ok, err)
	}
	resumedAt := time.Now().UTC().Truncate(time.Microsecond)
	if _, ok, err := pg.ResumeRunSchedule(ctx, sc.ID, read.Authority, resumedAt, func(cur store.RunSchedule) time.Time { return cur.NextAt }); err != nil || !ok {
		t.Fatalf("resume: %v, %v", ok, err)
	}
	runID := uuid.New()
	var from time.Time
	won, paused, err := pg.RecordRunSchedule(ctx, store.RunScheduleRecord{ID: sc.ID, WasNext: slot, Generation: read.Generation,
		AuthorityAt: read.AuthorityAt, RunID: &runID, Outcome: "cancel_pending:identity_inactive", Pause: "identity_inactive",
		PausedAt: resumedAt, Owed: true, NextFrom: func(cur store.RunSchedule) time.Time {
			from = cur.AuthorityAt
			return cur.AuthorityAt.Add(24 * time.Hour)
		}})
	if err != nil || !won || paused {
		t.Fatalf("owed record: won %v, paused %v, %v; want won, not paused", won, paused, err)
	}
	got, err := pg.GetRunSchedule(ctx, sc.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !from.Equal(resumedAt) || !got.NextAt.Equal(resumedAt.Add(24*time.Hour)) || got.PausedAt != nil || got.LastOutcome != "cancel_pending:identity_inactive" {
		t.Errorf("NextFrom read authority %s; schedule %+v; want %s, next %s, active, the owed outcome", from, got, resumedAt, resumedAt.Add(24*time.Hour))
	}
}

// DeleteRunSchedule keeps a schedule whose booked run's cancel is still owed and refuses with
// ErrRunScheduleCancelOwed; once that cancel is settled the schedule is deleted and the row it removed returned, and a
// schedule that is not there is not deleted, with no row and no error.
func TestRunSchedules_DeleteKeepsAnOwedCancel_PG(t *testing.T) {
	pg := store.NewPG(runsPGPoolIsolated(t))
	ctx := t.Context()
	at := time.Now().UTC().Add(time.Hour).Truncate(time.Microsecond)
	sc := runScheduleRow("sub-owed-delete", at)
	if err := pg.CreateRunSchedule(ctx, sc, 20); err != nil {
		t.Fatal(err)
	}
	runID := uuid.New()
	pending := store.RunScheduleCancelPending + "identity_inactive"
	if ok, err := pg.AdvanceRunSchedule(ctx, sc.ID, at, at.Add(24*time.Hour), &runID, pending); err != nil || !ok {
		t.Fatalf("advance: %v %v", ok, err)
	}
	if deleted, err := pg.DeleteRunSchedule(ctx, sc.ID); deleted != nil || !errors.Is(err, store.ErrRunScheduleCancelOwed) {
		t.Fatalf("delete with the cancel owed = %v, %v; want refused with ErrRunScheduleCancelOwed", deleted, err)
	}
	if _, err := pg.GetRunSchedule(ctx, sc.ID); err != nil {
		t.Fatalf("the schedule after the refused delete: %v", err)
	}
	if ok, err := pg.SettleRunScheduleCancel(ctx, sc.ID, runID, pending, "cancelled:identity_inactive"); err != nil || !ok {
		t.Fatalf("settle: %v, %v", ok, err)
	}
	if deleted, err := pg.DeleteRunSchedule(ctx, sc.ID); err != nil || deleted == nil || deleted.LastOutcome != "cancelled:identity_inactive" ||
		deleted.LastRunID == nil || *deleted.LastRunID != runID {
		t.Fatalf("delete once settled = %+v, %v; want the deleted row, its cancel settled for run %s", deleted, err, runID)
	}
	if deleted, err := pg.DeleteRunSchedule(ctx, sc.ID); deleted != nil || err != nil {
		t.Fatalf("delete of a schedule not there = %v, %v; want false, no error", deleted, err)
	}
}

// PausedRunScheduleHolds lists a paused schedule that holds a booking of its slot, paged by keyset, and never an active
// one that holds a booking, a paused one whose booking is recorded and moved on, or a paused one with a pending cancel.
func TestRunSchedules_PausedHoldsListOnlyHeldPausedRows_PG(t *testing.T) {
	pg := store.NewPG(runsPGPoolIsolated(t))
	ctx := t.Context()
	at := time.Now().UTC().Add(time.Hour).Truncate(time.Microsecond)
	want := map[uuid.UUID]bool{}
	for i, tc := range []struct {
		paused  bool
		next    time.Time
		outcome string
		listed  bool
	}{
		{true, at, store.RunScheduleBooked, true},
		{true, at, store.RunScheduleBooked, true},
		{false, at, store.RunScheduleBooked, false},
		{true, at.Add(24 * time.Hour), store.RunScheduleBooked, false},
		{true, at, "cancel_pending:identity_inactive", false},
	} {
		sc := runScheduleRow("sub-held-"+strconv.Itoa(i), at)
		if err := pg.CreateRunSchedule(ctx, sc, 20); err != nil {
			t.Fatal(err)
		}
		runID := uuid.New()
		if ok, err := pg.AdvanceRunSchedule(ctx, sc.ID, at, tc.next, &runID, tc.outcome); err != nil || !ok {
			t.Fatalf("advance: %v %v", ok, err)
		}
		if tc.paused {
			if _, ok, err := pg.PauseRunSchedule(ctx, sc.ID, "by_owner", at); err != nil || !ok {
				t.Fatalf("pause: %v %v", ok, err)
			}
		}
		if tc.listed {
			want[sc.ID] = true
		}
	}
	afterAt, afterID := time.Time{}, uuid.Nil
	for range 2 {
		page, err := pg.PausedRunScheduleHolds(ctx, afterAt, afterID, 1)
		if err != nil || len(page) != 1 || !want[page[0].ID] {
			t.Fatalf("a page of 1 after %s = %v, %v; want one paused held booking not read before", afterID, page, err)
		}
		delete(want, page[0].ID)
		afterAt, afterID = page[0].NextAt, page[0].ID
	}
	if page, err := pg.PausedRunScheduleHolds(ctx, afterAt, afterID, 1); err != nil || len(page) != 0 {
		t.Fatalf("the page after the last paused held booking = %v, %v; want none", page, err)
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
