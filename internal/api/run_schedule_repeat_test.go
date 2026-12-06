// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/keysetwalk"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

func mustZone(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	return loc
}

func TestRunScheduleNextOccurrence_Daily(t *testing.T) {
	london := mustZone(t, "Europe/London")
	r := scheduleRule{Every: scheduleEveryDaily, Hour: 9, Min: 0, Zone: london}
	before := time.Date(2026, 11, 24, 8, 0, 0, 0, london)
	if got, want := r.nextOccurrence(before), time.Date(2026, 11, 24, 9, 0, 0, 0, london); !got.Equal(want) {
		t.Errorf("before the time = %s, want %s", got, want)
	}
	at := time.Date(2026, 11, 24, 9, 0, 0, 0, london)
	if got, want := r.nextOccurrence(at), time.Date(2026, 11, 25, 9, 0, 0, 0, london); !got.Equal(want) {
		t.Errorf("at the time = %s, want the next day's %s (strictly after)", got, want)
	}
}

func TestRunScheduleNextOccurrence_Weekdays(t *testing.T) {
	london := mustZone(t, "Europe/London")
	r := scheduleRule{Every: scheduleEveryWeekdays, Hour: 9, Min: 0, Zone: london}
	fri := time.Date(2026, 11, 27, 9, 0, 0, 0, london) // a Friday
	if fri.Weekday() != time.Friday {
		t.Fatalf("fixture is a %s", fri.Weekday())
	}
	if got, want := r.nextOccurrence(fri), time.Date(2026, 11, 30, 9, 0, 0, 0, london); !got.Equal(want) || got.Weekday() != time.Monday {
		t.Errorf("Fri 09:00 = %s (%s), want Mon %s", got, got.Weekday(), want)
	}
}

func TestRunScheduleNextOccurrence_Weekly(t *testing.T) {
	london := mustZone(t, "Europe/London")
	r := scheduleRule{Every: scheduleEveryWeekly, Weekday: time.Tuesday, Hour: 9, Min: 0, Zone: london}
	tue := time.Date(2026, 11, 24, 9, 0, 0, 0, london) // a Tuesday
	if got, want := r.nextOccurrence(tue), time.Date(2026, 12, 1, 9, 0, 0, 0, london); !got.Equal(want) {
		t.Errorf("Tue 09:00 = %s, want the next Tuesday %s", got, want)
	}
	if got, want := r.nextOccurrence(tue.Add(-time.Hour)), tue; !got.Equal(want) {
		t.Errorf("Tue 08:00 = %s, want %s", got, want)
	}
}

// 01:30 on the spring-forward Sunday does not exist in Europe/London: the start is the instant time.Date gives,
// on that date and within one hour of 01:30.
func TestRunScheduleNextOccurrence_ClockChange(t *testing.T) {
	london := mustZone(t, "Europe/London")
	r := scheduleRule{Every: scheduleEveryDaily, Hour: 1, Min: 30, Zone: london}
	got := r.nextOccurrence(time.Date(2027, 3, 27, 12, 0, 0, 0, london)).In(london)
	if y, m, d := got.Date(); y != 2027 || m != time.March || d != 28 {
		t.Fatalf("the spring-forward start is %s, want on 2027-03-28", got)
	}
	wall := time.Date(2027, 3, 28, 1, 30, 0, 0, time.UTC)
	shown := time.Date(2027, 3, 28, got.Hour(), got.Minute(), 0, 0, time.UTC)
	if d := shown.Sub(wall); d < -time.Hour || d > time.Hour {
		t.Errorf("the spring-forward start reads %s in the zone, more than an hour from 01:30", got.Format("15:04"))
	}
}

// A weekly schedule made at 09:01 for 09:00 first starts the next day, and repeats on that weekday.
func TestRunScheduleFirstSlot_WeeklyWeekdayFromFirstSlot(t *testing.T) {
	london := mustZone(t, "Europe/London")
	mon := time.Date(2026, 11, 30, 9, 1, 0, 0, london)
	if mon.Weekday() != time.Monday {
		t.Fatalf("fixture is a %s", mon.Weekday())
	}
	r, ok := parseScheduleRule(scheduleEveryWeekly, "09:00", "Europe/London")
	if !ok {
		t.Fatal("rule refused")
	}
	first := r.firstSlot(mon)
	if want := time.Date(2026, 12, 1, 9, 0, 0, 0, london); !first.Equal(want) || r.Weekday != time.Tuesday {
		t.Errorf("first slot %s, weekday %s; want %s, Tuesday", first, r.Weekday, want)
	}
}

func TestNarrowScheduleGroups_DropsAndReportsGains(t *testing.T) {
	for _, tc := range []struct {
		name          string
		stored        []string
		storedTrunc   bool
		rec           store.PrincipalGroups
		kept          []string
		truncated     bool
		gained        bool
		wantNilResult bool
	}{
		{name: "a dropped group narrows", stored: []string{"a", "b"}, rec: store.PrincipalGroups{Groups: []string{"b"}}, kept: []string{"b"}},
		{name: "a gained group is reported", stored: []string{"b"}, rec: store.PrincipalGroups{Groups: []string{"b", "c"}}, kept: []string{"b"}, gained: true},
		{name: "no stored list, empty sign-in", rec: store.PrincipalGroups{Groups: []string{}}, wantNilResult: true},
		{name: "no stored list, a group at sign-in", rec: store.PrincipalGroups{Groups: []string{"a"}}, wantNilResult: true, gained: true},
		{name: "a near-match counts as gained", stored: []string{"b"}, rec: store.PrincipalGroups{Groups: []string{"B"}}, kept: []string{}, gained: true},
		{name: "a null record keeps the stored list", stored: []string{"a"}, rec: store.PrincipalGroups{}, kept: []string{"a"}, truncated: true},
		{name: "a partial sign-in marks partial", stored: []string{"a"}, rec: store.PrincipalGroups{Groups: []string{"a"}, Truncated: true}, kept: []string{"a"}, truncated: true},
		{name: "a partial stored list marks partial", stored: []string{"a"}, storedTrunc: true, rec: store.PrincipalGroups{Groups: []string{"a"}}, kept: []string{"a"}, truncated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kept, truncated, gained := narrowScheduleGroups(tc.stored, tc.storedTrunc, tc.rec)
			if tc.wantNilResult != (kept == nil) || strings.Join(kept, ",") != strings.Join(tc.kept, ",") || truncated != tc.truncated || gained != tc.gained {
				t.Errorf("= %q (nil %v) truncated %v gained %v; want %q truncated %v gained %v", kept, kept == nil, truncated, gained, tc.kept, tc.truncated, tc.gained)
			}
		})
	}
}

// fakeScheduleStore is a runScheduleStore in memory, with the store faults the sweep tests need.
type fakeScheduleStore struct {
	store.Store
	mu         sync.Mutex
	rows       map[uuid.UUID]store.RunSchedule
	dueCalls   int
	owingCalls int
	signedIn   time.Time
	signInErr  error
	groups     store.PrincipalGroups
	groupsErr  error
	getErr     error                        // GetRunSchedule's answer once set
	advanceErr error                        // AdvanceRunSchedule's answer once set
	pauseErr   error                        // PauseRunSchedule's answer once set
	owingErr   error                        // RunsOwingErasure's answer once set
	markErr    error                        // MarkQueuedRunTasksErased's answer once set
	clearErrs  int                          // the next answer clears that fail
	pendingErr error                        // PendingRunScheduleCancels's answer once set
	settleErr  error                        // SettleRunScheduleCancel's answer once set
	runs       map[uuid.UUID]types.AgentRun // GetRun's rows
	getRunErr  error                        // GetRun's answer once set
	kills      int                          // kill claims (UpdateRunStateIf calls)
	onKill     func(id uuid.UUID)           // once set, a kill claim runs it, under the lock, and loses the race
	marked     map[uuid.UUID]bool           // runs MarkQueuedRunTasksErased marked
	markedAt   map[uuid.UUID]time.Time      // a marked run's place in RunsOwingErasure's order, the zero time unless set
	owes       map[uuid.UUID]bool           // marked runs whose blank or answer clear has not gone through since
	blankErrs  int                          // the next blanks that fail
	blanked    []uuid.UUID                  // the blanks that went through
	cleared    []uuid.UUID                  // the runs whose create answer was cleared
	keys       map[string]uuid.UUID         // the run each bound Idempotency-Key made, by its SHA-256 (bindKey)
	lostAnswer error                        // once set, the next advance is written and then answers it, as a commit whose answer was lost
}

func newFakeScheduleStore() *fakeScheduleStore {
	return &fakeScheduleStore{rows: map[uuid.UUID]store.RunSchedule{}, signedIn: time.Now(), groups: store.PrincipalGroups{Groups: []string{}},
		marked: map[uuid.UUID]bool{}, markedAt: map[uuid.UUID]time.Time{}, owes: map[uuid.UUID]bool{}, keys: map[string]uuid.UUID{}}
}

func (f *fakeScheduleStore) CreateRunSchedule(_ context.Context, sc store.RunSchedule, _ int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rows[sc.ID] = sc
	return nil
}

func (f *fakeScheduleStore) ListRunSchedules(_ context.Context, owner string, p store.Page) ([]store.RunSchedule, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var all []store.RunSchedule
	for _, sc := range f.rows {
		if owner == "" || sc.Owner == owner {
			all = append(all, sc)
		}
	}
	slices.SortFunc(all, func(a, b store.RunSchedule) int {
		return cmp.Or(a.NextAt.Compare(b.NextAt), strings.Compare(a.ID.String(), b.ID.String()))
	})
	if p.Offset >= len(all) {
		return nil, nil
	}
	all = all[p.Offset:]
	if p.Limit > 0 && len(all) > p.Limit {
		all = all[:p.Limit]
	}
	return all, nil
}

func (f *fakeScheduleStore) ListRunSchedulesAfter(_ context.Context, owner string, after uuid.UUID, limit int) ([]store.RunSchedule, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var all []store.RunSchedule
	for _, sc := range f.rows {
		if (owner == "" || sc.Owner == owner) && bytes.Compare(sc.ID[:], after[:]) > 0 {
			all = append(all, sc)
		}
	}
	slices.SortFunc(all, func(a, b store.RunSchedule) int { return bytes.Compare(a.ID[:], b.ID[:]) })
	if limit > 0 && len(all) > limit {
		all = all[:limit]
	}
	return all, nil
}

func (f *fakeScheduleStore) GetRunSchedule(_ context.Context, id uuid.UUID) (store.RunSchedule, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getErr != nil {
		return store.RunSchedule{}, f.getErr
	}
	sc, ok := f.rows[id]
	if !ok {
		return store.RunSchedule{}, store.ErrNotFound
	}
	return sc, nil
}

func (f *fakeScheduleStore) GetRun(_ context.Context, id uuid.UUID) (types.AgentRun, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.getRunErr != nil {
		return types.AgentRun{}, f.getRunErr
	}
	run, ok := f.runs[id]
	if !ok {
		return types.AgentRun{}, store.ErrNotFound
	}
	return run, nil
}

func (f *fakeScheduleStore) PauseRunSchedule(_ context.Context, id uuid.UUID, reason string, at time.Time) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pauseErr != nil {
		return false, f.pauseErr
	}
	sc, ok := f.rows[id]
	if !ok || sc.PausedAt != nil {
		return false, nil
	}
	sc.PausedAt, sc.PausedReason = &at, reason
	f.rows[id] = sc
	return true, nil
}

// ResumeRunSchedule is the store's resume: a paused row made active under authority taken at at and the next
// generation, due at next of the row as it stood.
func (f *fakeScheduleStore) ResumeRunSchedule(_ context.Context, id uuid.UUID, authority json.RawMessage, at time.Time,
	next func(store.RunSchedule) time.Time) (store.RunSchedule, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	sc, ok := f.rows[id]
	if !ok || sc.PausedAt == nil {
		return store.RunSchedule{}, false, nil
	}
	sc.NextAt = next(sc)
	sc.PausedAt, sc.PausedReason, sc.Authority, sc.AuthorityAt = nil, "", authority, at
	sc.Generation++
	f.rows[id] = sc
	return sc, true, nil
}

func (f *fakeScheduleStore) DeleteRunSchedule(_ context.Context, id uuid.UUID) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.rows[id]
	delete(f.rows, id)
	return ok, nil
}

// DueRunSchedules is the store's keyset read: due rows after (afterAt, afterID) in (next_at, id) order, at most limit.
func (f *fakeScheduleStore) DueRunSchedules(_ context.Context, before, afterAt time.Time, afterID uuid.UUID, limit int) ([]store.RunSchedule, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dueCalls++
	var out []store.RunSchedule
	for _, sc := range f.rows {
		if sc.PausedAt != nil || sc.NextAt.After(before) {
			continue
		}
		if c := sc.NextAt.Compare(afterAt); c < 0 || (c == 0 && bytes.Compare(sc.ID[:], afterID[:]) <= 0) {
			continue
		}
		out = append(out, sc)
	}
	slices.SortFunc(out, func(a, b store.RunSchedule) int {
		return cmp.Or(a.NextAt.Compare(b.NextAt), bytes.Compare(a.ID[:], b.ID[:]))
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// DueRunSchedulesWithFresh is DueRunSchedules' page with the due schedules at or before the key whose AuthorityAt is at
// or after since ahead of the rest, in (next_at, id) order.
func (f *fakeScheduleStore) DueRunSchedulesWithFresh(_ context.Context, before, afterAt time.Time, afterID uuid.UUID, since time.Time, limit int) ([]store.RunSchedule, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dueCalls++
	var out []store.RunSchedule
	for _, sc := range f.rows {
		if sc.PausedAt == nil && !sc.NextAt.After(before) &&
			(scheduleKey(sc).After(keysetwalk.Key{At: afterAt, ID: afterID}) || !sc.AuthorityAt.Before(since)) {
			out = append(out, sc)
		}
	}
	slices.SortFunc(out, func(a, b store.RunSchedule) int {
		return cmp.Or(a.NextAt.Compare(b.NextAt), bytes.Compare(a.ID[:], b.ID[:]))
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

// bindKey records that the create r carried made runID under its Idempotency-Key, as the create path binds it.
func (f *fakeScheduleStore) bindKey(r *http.Request, runID uuid.UUID) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.keys[idempotencyKeySHA256(r.Header.Get(idempotencyKeyHeader))] = runID
}

func (f *fakeScheduleStore) BoundRunCreateKey(_ context.Context, id store.RunCreateKeyID) (uuid.UUID, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	runID, ok := f.keys[id.KeySHA256]
	return runID, ok, nil
}

func (f *fakeScheduleStore) AdvanceRunSchedule(_ context.Context, id uuid.UUID, wasNext, next time.Time, runID *uuid.UUID, outcome string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.advanceErr != nil {
		return false, f.advanceErr
	}
	sc, ok := f.rows[id]
	if !ok || !sc.NextAt.Equal(wasNext) {
		return false, nil
	}
	sc.NextAt, sc.LastDueAt, sc.LastRunID, sc.LastOutcome = next, &wasNext, runID, outcome
	f.rows[id] = sc
	if err := f.lostAnswer; err != nil {
		f.lostAnswer = nil
		return false, err
	}
	return true, nil
}

// RecordRunSchedule is the store's one write of an occurrence's outcome and its pause, fenced on next_at and, unless
// owed, on the generation; the pause applies to an active row of the generation read. advanceErr fails it, and
// pauseErr too when it pauses.
func (f *fakeScheduleStore) RecordRunSchedule(_ context.Context, r store.RunScheduleRecord) (bool, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	err := f.advanceErr
	if r.Pause != "" {
		err = cmp.Or(err, f.pauseErr)
	}
	if err != nil {
		return false, false, err
	}
	sc, ok := f.rows[r.ID]
	sameAuthority := ok && sc.Generation == r.Generation
	if !ok || !sc.NextAt.Equal(r.WasNext) || !(r.Owed || sameAuthority) {
		return false, false, nil
	}
	sc.NextAt, sc.LastDueAt, sc.LastRunID, sc.LastOutcome = r.Next, &r.WasNext, r.RunID, r.Outcome
	paused := sc.PausedAt == nil && r.Pause != "" && sameAuthority
	if paused {
		at := r.PausedAt
		sc.PausedAt, sc.PausedReason = &at, r.Pause
	}
	f.rows[r.ID] = sc
	if err := f.lostAnswer; err != nil {
		f.lostAnswer = nil
		return false, false, err
	}
	return true, paused, nil
}

// PauseRunScheduleAsRead is PauseRunSchedule on a row that still holds the authority generation read.
func (f *fakeScheduleStore) PauseRunScheduleAsRead(_ context.Context, id uuid.UUID, generation int64, reason string, at time.Time) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pauseErr != nil {
		return false, f.pauseErr
	}
	sc, ok := f.rows[id]
	if !ok || sc.PausedAt != nil || sc.Generation != generation {
		return false, nil
	}
	sc.PausedAt, sc.PausedReason = &at, reason
	f.rows[id] = sc
	return true, nil
}

func (f *fakeScheduleStore) ScheduleOwnerSignedInAt(context.Context, string) (time.Time, bool, error) {
	return f.signedIn, f.signInErr == nil, f.signInErr
}

func (f *fakeScheduleStore) GetPrincipalGroups(context.Context, string, string) (store.PrincipalGroups, error) {
	return f.groups, f.groupsErr
}

func (f *fakeScheduleStore) BlankRunTaskByID(_ context.Context, id uuid.UUID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.blankErrs > 0 {
		f.blankErrs--
		return errors.New("fake: blank failed")
	}
	f.blanked = append(f.blanked, id)
	if !slices.Contains(f.cleared, id) {
		return nil
	}
	delete(f.owes, id)
	return nil
}

func (f *fakeScheduleStore) MarkQueuedRunTasksErased(_ context.Context, id uuid.UUID) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.markErr != nil {
		return false, f.markErr
	}
	if run, ok := f.runs[id]; !ok || run.State != types.RunQueued {
		return false, nil
	}
	f.marked[id], f.owes[id] = true, true
	return true, nil
}

// RunsOwingErasure is the marked runs still QUEUED, or whose blank or answer clear has not gone through since their
// mark, in whatever state: those after (afterAt, afterID) in (markedAt, id) order, at most limit.
func (f *fakeScheduleStore) RunsOwingErasure(_ context.Context, afterAt time.Time, afterID uuid.UUID, limit int) ([]store.RunOwingErasure, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.owingCalls++
	if f.owingErr != nil {
		return nil, f.owingErr
	}
	after := keysetwalk.Key{At: afterAt, ID: afterID}
	var out []store.RunOwingErasure
	for id := range f.marked {
		if (f.runs[id].State == types.RunQueued || f.owes[id]) && (keysetwalk.Key{At: f.markedAt[id], ID: id}).After(after) {
			out = append(out, store.RunOwingErasure{ID: id, MarkedAt: f.markedAt[id]})
		}
	}
	slices.SortFunc(out, func(a, b store.RunOwingErasure) int {
		return cmp.Or(a.MarkedAt.Compare(b.MarkedAt), bytes.Compare(a.ID[:], b.ID[:]))
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (f *fakeScheduleStore) ClearRunCreateResponseOfRun(_ context.Context, id uuid.UUID) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.clearErrs > 0 {
		f.clearErrs--
		return errors.New("fake: answer clear failed")
	}
	f.cleared = append(f.cleared, id)
	if slices.Contains(f.blanked, id) {
		delete(f.owes, id)
	}
	return nil
}

// setState puts a seeded run in state, as a kill that won would.
func (f *fakeScheduleStore) setState(id uuid.UUID, state types.RunState) {
	f.mu.Lock()
	defer f.mu.Unlock()
	run := f.runs[id]
	run.State = state
	f.runs[id] = run
}

func (f *fakeScheduleStore) UpdateRunStateIf(_ context.Context, id uuid.UUID, _, _ types.RunState) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.kills++
	if f.onKill != nil {
		f.onKill(id)
		return false, nil
	}
	return false, errors.New("fake: kill claim not expected")
}

// PendingRunScheduleCancels is the schedules whose last outcome starts with prefix: those after (afterAt, afterID) in
// (next_at, id) order, at most limit.
func (f *fakeScheduleStore) PendingRunScheduleCancels(_ context.Context, prefix string, afterAt time.Time, afterID uuid.UUID, limit int) ([]store.RunSchedule, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pendingErr != nil {
		return nil, f.pendingErr
	}
	var out []store.RunSchedule
	for _, sc := range f.rows {
		if strings.HasPrefix(sc.LastOutcome, prefix) && scheduleKey(sc).After(keysetwalk.Key{At: afterAt, ID: afterID}) {
			out = append(out, sc)
		}
	}
	slices.SortFunc(out, func(a, b store.RunSchedule) int {
		return cmp.Or(a.NextAt.Compare(b.NextAt), bytes.Compare(a.ID[:], b.ID[:]))
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (f *fakeScheduleStore) SettleRunScheduleCancel(_ context.Context, id, runID uuid.UUID, was, outcome string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.settleErr != nil {
		return false, f.settleErr
	}
	sc, ok := f.rows[id]
	if !ok || sc.LastRunID == nil || *sc.LastRunID != runID || sc.LastOutcome != was {
		return false, nil
	}
	sc.LastOutcome = outcome
	f.rows[id] = sc
	return true, nil
}

func (f *fakeScheduleStore) row(t *testing.T, id uuid.UUID) store.RunSchedule {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	sc, ok := f.rows[id]
	if !ok {
		t.Fatalf("schedule %s is gone", id)
	}
	return sc
}

// seed stores a daily schedule of sub-person's due at next, paused when paused is set.
func (f *fakeScheduleStore) seed(next time.Time, paused bool) store.RunSchedule {
	sc := store.RunSchedule{ID: uuid.New(), Owner: "sub-person", Every: scheduleEveryDaily, LocalTime: next.UTC().Format("15:04"),
		TimeZone: "UTC", Request: json.RawMessage(`{"agent":"claude-code","task":"t"}`),
		Authority: mustJSON(queueAuthority{Sub: "sub-person", Groups: []string{}}), AuthorityAt: next.Add(-time.Hour), NextAt: next}
	if paused {
		at := next.Add(-time.Minute)
		sc.PausedAt, sc.PausedReason = &at, schedulePausedByOwner
	}
	f.rows[sc.ID] = sc
	return sc
}

func scheduleTestServer(st store.Store) *Server {
	return New(Config{Store: st, Audit: &recRecorder{}})
}

// scheduleRequest is a request to a schedule route as ctx's caller, with the {id} parameter set when id is.
func scheduleRequest(ctx context.Context, method, path, id, body string) *http.Request {
	r := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
	if id != "" {
		rc := chi.NewRouteContext()
		rc.URLParams.Add("id", id)
		r = r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, rc))
	}
	return r
}

const scheduleTestBody = `{"name":"Nightly","every":"daily","time":"09:00","time_zone":"Europe/London","request":{"agent":"claude-code","task":"t"}}`

func createScheduleAs(ctx context.Context, srv *Server, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	srv.handleCreateRunSchedule(w, scheduleRequest(ctx, http.MethodPost, "/api/v1/run-schedules", "", body))
	return w
}

func TestRunScheduleCreate_Off(t *testing.T) {
	t.Setenv(envScheduledRuns, "")
	st := newFakeScheduleStore()
	w := createScheduleAs(memberCtxFor("sub-person"), scheduleTestServer(st), scheduleTestBody)
	if w.Code != http.StatusUnprocessableEntity || errorReason(w) != reasonScheduledRunsOff {
		t.Fatalf("create with the switch off = %d %s; want 422 %s", w.Code, w.Body, reasonScheduledRunsOff)
	}
	if len(st.rows) != 0 {
		t.Errorf("a refused create stored %d schedules", len(st.rows))
	}
}

func TestRunScheduleCreate_RefusesStartAtInRequest(t *testing.T) {
	t.Setenv(envScheduledRuns, "1")
	st := newFakeScheduleStore()
	srv := scheduleTestServer(st)
	for _, field := range []string{`"start_at":"2026-12-01T09:00"`, `"start_time_zone":"UTC"`} {
		body := `{"every":"daily","time":"09:00","time_zone":"UTC","request":{"agent":"claude-code",` + field + `}}`
		if w := createScheduleAs(memberCtxFor("sub-person"), srv, body); w.Code != http.StatusBadRequest || errorReason(w) != reasonRunScheduleInvalid {
			t.Errorf("request with %s = %d %s; want 400 %s", field, w.Code, w.Body, reasonRunScheduleInvalid)
		}
	}
	if len(st.rows) != 0 {
		t.Errorf("a refused create stored %d schedules", len(st.rows))
	}
}

// A confirmed weekday is a day of the week for a weekly schedule only; any other body carrying one is refused.
func TestRunScheduleCreate_WeekdayInBody(t *testing.T) {
	t.Setenv(envScheduledRuns, "1")
	body := func(every, weekday string) string {
		return `{"every":"` + every + `","weekday":` + weekday + `,"time":"09:00","time_zone":"UTC","request":{"agent":"claude-code"}}`
	}
	for name, tc := range map[string]struct {
		every, weekday string
		ok             bool
	}{
		"weekly Tuesday":  {"weekly", "2", true},
		"weekly Sunday":   {"weekly", "0", true},
		"weekly past 6":   {"weekly", "7", false},
		"weekly negative": {"weekly", "-1", false},
		"daily":           {"daily", "2", false},
		"weekdays":        {"weekdays", "2", false},
	} {
		w := httptest.NewRecorder()
		in, _, ok := decodeRunScheduleBody(w, scheduleRequest(memberCtxFor("sub-person"), http.MethodPost, "/api/v1/run-schedules", "", body(tc.every, tc.weekday)))
		if ok != tc.ok || (!ok && (w.Code != http.StatusBadRequest || errorReason(w) != reasonRunScheduleInvalid)) || (ok && (in.Weekday == nil || strconv.Itoa(*in.Weekday) != tc.weekday)) {
			t.Errorf("%s: ok %v (%d %s); want ok %v", name, ok, w.Code, w.Body, tc.ok)
		}
	}
}

// A weekly create whose confirmed weekday is not its first start's now is refused 409 and stores nothing: made at
// 09:01 for 09:00, the first start is Tuesday 1 December, so a Monday confirmed before the minute passed is stale. The
// refusal's detail is that first start, by the server's clock, for the console to show.
func TestRunScheduleCreate_WeeklyWeekdayMovedIsRefused(t *testing.T) {
	t.Setenv(envScheduledRuns, "1")
	st := newFakeScheduleStore()
	srv := New(Config{Store: st, Audit: &recRecorder{}, Now: func() time.Time { return time.Date(2026, 11, 30, 9, 1, 0, 0, time.UTC) }})
	body := `{"every":"weekly","weekday":1,"time":"09:00","time_zone":"UTC","request":{"agent":"claude-code","task":"t"}}`
	w := createScheduleAs(memberCtxFor("sub-person"), srv, body)
	if w.Code != http.StatusConflict || errorReason(w) != reasonRunScheduleWeekdayMoved || !strings.Contains(w.Body.String(), "Tuesday") ||
		!strings.Contains(w.Body.String(), `"detail":"2026-12-01T09:00:00Z"`) {
		t.Fatalf("a stale Monday = %d %s; want 409 %s naming Tuesday, with the first start in detail", w.Code, w.Body, reasonRunScheduleWeekdayMoved)
	}
	if len(st.rows) != 0 {
		t.Errorf("a refused create stored %d schedules", len(st.rows))
	}
}

// A schedule's name is held to a run title's 200 characters, counted in runes, with the title's reason.
func TestRunScheduleCreate_RefusesALongName(t *testing.T) {
	t.Setenv(envScheduledRuns, "1")
	body := func(name string) string {
		return `{"name":"` + name + `","every":"daily","time":"09:00","time_zone":"UTC","request":{"agent":"claude-code"}}`
	}
	st := newFakeScheduleStore()
	w := createScheduleAs(memberCtxFor("sub-person"), scheduleTestServer(st), body(strings.Repeat("é", maxRunTitleLen+1)))
	if w.Code != http.StatusBadRequest || errorReason(w) != reasonRunFieldTooLong || !strings.Contains(w.Body.String(), "name is too long (201 chars, max 200)") {
		t.Fatalf("a 201-character name = %d %s; want 400 %s naming the name", w.Code, w.Body, reasonRunFieldTooLong)
	}
	if len(st.rows) != 0 {
		t.Errorf("a refused create stored %d schedules", len(st.rows))
	}
	// The length check is the body decode's last step, so a name at the cap is read here and not sent on to the
	// launch's refusals, which this fake store does not answer.
	w = httptest.NewRecorder()
	if _, _, ok := decodeRunScheduleBody(w, scheduleRequest(memberCtxFor("sub-person"), http.MethodPost, "/api/v1/run-schedules", "", body(strings.Repeat("é", maxRunTitleLen)))); !ok {
		t.Errorf("a 200-character name of 400 bytes = %d %s; want it past the length check", w.Code, w.Body)
	}
}

// The admin token (no person) and a service identity keep no schedule.
func TestRunScheduleCreate_RefusesNonPerson(t *testing.T) {
	t.Setenv(envScheduledRuns, "1")
	for name, ctx := range map[string]context.Context{
		"admin token":      context.Background(),
		"service identity": withServiceIdentity(memberCtxFor("svc-bot"), "svc-bot", "sub-sponsor"),
	} {
		st := newFakeScheduleStore()
		w := createScheduleAs(ctx, scheduleTestServer(st), scheduleTestBody)
		if w.Code != http.StatusUnprocessableEntity || errorReason(w) != reasonRunScheduleOwnerUnsupported {
			t.Errorf("%s: create = %d %s; want 422 %s", name, w.Code, w.Body, reasonRunScheduleOwnerUnsupported)
		}
		if len(st.rows) != 0 {
			t.Errorf("%s: a refused create stored %d schedules", name, len(st.rows))
		}
	}
}

// Every API token is refused, whatever its role or kind, with the single sign-on sentence: no schedule outlives
// a token.
func TestRunScheduleCreate_RefusesEveryToken(t *testing.T) {
	t.Setenv(envScheduledRuns, "1")
	token := func(role string, cli bool) context.Context {
		ctx := withAPITokenID(withHumanIdentity(context.Background(), "sub-person", "person@corp.example", role, types.UserTypeStandard, []string{}, false), uuid.New())
		if cli {
			ctx = withCLISessionID(ctx, uuid.New())
		}
		return ctx
	}
	for name, ctx := range map[string]context.Context{
		"wdn_ token, role admin":  token(oidc.RoleAdmin, false),
		"a member's wdn_ token":   token(oidc.RoleUser, false),
		"cli_access token":        token(oidc.RoleUser, true),
		"cli_admin step-up token": token(oidc.RoleAdmin, true),
	} {
		st := newFakeScheduleStore()
		w := createScheduleAs(ctx, scheduleTestServer(st), scheduleTestBody)
		if w.Code != http.StatusUnprocessableEntity || errorReason(w) != reasonRunScheduleOwnerUnsupported ||
			!strings.Contains(w.Body.String(), runScheduleOwnerUnsupportedMsg) {
			t.Errorf("%s: create = %d %s; want 422 %s with its sentence", name, w.Code, w.Body, reasonRunScheduleOwnerUnsupported)
		}
		if len(st.rows) != 0 {
			t.Errorf("%s: a refused create stored %d schedules", name, len(st.rows))
		}
	}
}

// A resume while scheduled runs are off says the schedule cannot resume, never "Start the run now", and the
// schedule stays paused.
func TestRunScheduleResume_OffIsRefusedWithItsOwnSentence(t *testing.T) {
	t.Setenv(envScheduledRuns, "")
	st := newFakeScheduleStore()
	sc := st.seed(time.Now().Add(time.Hour), true)
	w := httptest.NewRecorder()
	scheduleTestServer(st).handleResumeRunSchedule(w, scheduleRequest(memberCtxFor("sub-person"), http.MethodPost,
		"/api/v1/run-schedules/"+sc.ID.String()+"/resume", sc.ID.String(), ""))
	if w.Code != http.StatusUnprocessableEntity || errorReason(w) != reasonScheduledRunsOff || !strings.Contains(w.Body.String(), runScheduleResumeOffMsg) {
		t.Fatalf("resume with the switch off = %d %s; want 422 %s with the resume sentence", w.Code, w.Body, reasonScheduledRunsOff)
	}
	if strings.Contains(w.Body.String(), "Start the run now") {
		t.Errorf("the resume refusal gives one-time advice: %s", w.Body)
	}
	if st.row(t, sc.ID).PausedAt == nil {
		t.Error("the refused resume left the schedule active")
	}
}

func TestRunScheduleSweep_OffFiresNothing(t *testing.T) {
	t.Setenv(envScheduledRuns, "")
	st := newFakeScheduleStore()
	st.seed(time.Now().Add(time.Minute), false)
	if err := scheduleTestServer(st).RunScheduleSweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st.dueCalls != 0 {
		t.Errorf("the sweep with the switch off read due schedules %d times", st.dueCalls)
	}
}

// testSweep is a tick over st with create answering as given, the owner live unless live says otherwise.
func testSweep(srv *Server, st *fakeScheduleStore, now time.Time, create http.HandlerFunc, live bool) (*scheduleSweep, *int) {
	creates := 0
	sw := srv.newScheduleSweep(st)
	sw.now = now
	sw.create = func(w http.ResponseWriter, r *http.Request) {
		creates++
		if create != nil {
			create(w, r)
		}
	}
	sw.live = func(context.Context, queueAuthority, time.Time) (bool, error) { return live, nil }
	sw.cancel = func(context.Context, uuid.UUID, string) (bool, error) { return true, nil }
	return sw, &creates
}

func answers(codes ...int) http.HandlerFunc {
	i := 0
	return func(w http.ResponseWriter, _ *http.Request) {
		code := codes[min(i, len(codes)-1)]
		i++
		if code == http.StatusConflict {
			writeErrorReason(w, code, reasonIdempotencyKeyInFlight, "A request with this key is still being answered.")
			return
		}
		writeErrorReason(w, code, reasonScheduledRunsUnavailable, scheduledRunsUnavailableMsg)
	}
}

// A create still running under the key (409), then a server fault (503), leave a slot that is still ahead
// unadvanced: the next tick tries the same key.
func TestRunScheduleSweep_InFlightLeavesUnadvanced(t *testing.T) {
	t.Setenv(envScheduledRuns, "1")
	st := newFakeScheduleStore()
	now := time.Now()
	sc := st.seed(now.Add(time.Minute), false)
	srv := scheduleTestServer(st)
	sw, creates := testSweep(srv, st, now, answers(http.StatusConflict, http.StatusServiceUnavailable), true)
	// The busy key is another sweep's work and the tick is clean; the 503 is a fault and the tick says so.
	if err := sw.run(context.Background()); err != nil {
		t.Fatalf("a busy key failed the tick: %v", err)
	}
	if err := sw.run(context.Background()); err == nil {
		t.Fatal("a 503 from the booking left the tick clean")
	}
	if got := st.row(t, sc.ID); !got.NextAt.Equal(sc.NextAt) || got.LastOutcome != "" || got.PausedAt != nil {
		t.Errorf("after 409 then 503 the schedule is %+v; want it unadvanced and active", got)
	}
	if *creates != 2 {
		t.Errorf("creates = %d, want 2", *creates)
	}
}

// A missed slot an hour old whose replay meets a create still running under the key is left for the next tick,
// never recorded missed; one 25 hours old is recorded missed without a replay.
func TestRunScheduleSweep_MissedInFlightLeavesUnadvanced(t *testing.T) {
	t.Setenv(envScheduledRuns, "1")
	now := time.Now()
	st := newFakeScheduleStore()
	sc := st.seed(now.Add(-time.Hour), false)
	sw, creates := testSweep(scheduleTestServer(st), st, now, answers(http.StatusConflict), true)
	if err := sw.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := st.row(t, sc.ID); !got.NextAt.Equal(sc.NextAt) || got.LastOutcome == scheduleOutcomeMissed || *creates != 1 {
		t.Errorf("an hour-old slot whose replay is in flight = %+v after %d creates; want unadvanced after one replay", got, *creates)
	}

	st = newFakeScheduleStore()
	sc = st.seed(now.Add(-25*time.Hour), false)
	sw, creates = testSweep(scheduleTestServer(st), st, now, answers(http.StatusConflict), true)
	if err := sw.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := st.row(t, sc.ID); got.LastOutcome != scheduleOutcomeMissed || !got.NextAt.After(now) || *creates != 0 {
		t.Errorf("a 25-hour-old slot = %+v after %d creates; want advanced missed with no replay", got, *creates)
	}
}

// A sign-in read that fails, or a groups read that fails with anything but not-found, books nothing and pauses
// nothing: the schedule waits for the next tick, and the tick reports the fault.
func TestRunScheduleSweep_StoreErrorsLeaveItForNextTick(t *testing.T) {
	t.Setenv(envScheduledRuns, "1")
	for name, fault := range map[string]func(*fakeScheduleStore){
		"sign-in read": func(f *fakeScheduleStore) { f.signInErr = errors.New("postgres is down") },
		"groups read":  func(f *fakeScheduleStore) { f.groupsErr = errors.New("postgres is down") },
	} {
		now := time.Now()
		st := newFakeScheduleStore()
		sc := st.seed(now.Add(time.Minute), false)
		fault(st)
		sw, creates := testSweep(scheduleTestServer(st), st, now, answers(http.StatusServiceUnavailable), true)
		if err := sw.run(context.Background()); err == nil || !strings.Contains(err.Error(), "1 of 1 due schedules") {
			t.Errorf("%s fault: the tick answered %v; want its fault", name, err)
		}
		if got := st.row(t, sc.ID); *creates != 0 || got.PausedAt != nil || !got.NextAt.Equal(sc.NextAt) {
			t.Errorf("%s fault: %d creates, schedule %+v; want no create, no pause, next_at unchanged", name, *creates, got)
		}
	}
}

// A fault on one schedule's turn does not stop the others, and the tick still answers it, counting the schedules it
// hit and the ones already past their time: a booking the create path answered 503 for, a slot whose advance the
// store refused, and a pause it refused.
func TestRunScheduleSweep_FaultsAreReportedAfterTheOthersRan(t *testing.T) {
	t.Setenv(envScheduledRuns, "1")
	now := time.Now()
	t.Run("a failing booking among bookings", func(t *testing.T) {
		st := newFakeScheduleStore()
		bad := st.seed(now.Add(-time.Minute), false) // already past its time
		good := st.seed(now.Add(time.Minute), false)
		runID := uuid.New()
		sw, creates := testSweep(scheduleTestServer(st), st, now, func(w http.ResponseWriter, r *http.Request) {
			if strings.Contains(r.Header.Get(idempotencyKeyHeader), bad.ID.String()) {
				answers(http.StatusServiceUnavailable)(w, r)
				return
			}
			booking201(runID, false, nil)(w, r)
		}, true)
		err := sw.run(context.Background())
		if err == nil || !strings.Contains(err.Error(), "1 of 2 due schedules") || !strings.Contains(err.Error(), "1 already overdue") || !strings.Contains(err.Error(), "1 booked") {
			t.Fatalf("the tick answered %v; want 1 of 2 faulted, 1 overdue, 1 booked", err)
		}
		if *creates != 2 || st.row(t, good.ID).LastOutcome != scheduleOutcomeBooked || !st.row(t, bad.ID).NextAt.Equal(bad.NextAt) {
			t.Errorf("creates %d, good %+v, bad %+v; want both tried, the good one booked, the bad one unmoved", *creates, st.row(t, good.ID), st.row(t, bad.ID))
		}
	})
	t.Run("an unavailable write store", func(t *testing.T) {
		st := newFakeScheduleStore()
		sc := st.seed(now.Add(time.Minute), false)
		st.advanceErr = errors.New("postgres is read-only")
		sw, _ := testSweep(scheduleTestServer(st), st, now, booking201(uuid.New(), false, nil), true)
		if err := sw.run(context.Background()); err == nil || !strings.Contains(err.Error(), "1 of 1 due schedules") || !strings.Contains(err.Error(), "0 already overdue") {
			t.Errorf("the tick answered %v; want its fault with nothing overdue yet", err)
		}
		if got := st.row(t, sc.ID); !got.NextAt.Equal(sc.NextAt) {
			t.Errorf("the schedule moved to %v with the store refusing writes", got.NextAt)
		}
	})
	t.Run("a pause the store refuses", func(t *testing.T) {
		st := newFakeScheduleStore()
		st.seed(now.Add(time.Minute), false)
		st.pauseErr = errors.New("postgres is read-only")
		sw, _ := testSweep(scheduleTestServer(st), st, now, nil, false) // owner not live: it would pause
		if err := sw.run(context.Background()); err == nil {
			t.Error("a refused pause left the tick clean")
		}
	})
	t.Run("a clean tick", func(t *testing.T) {
		st := newFakeScheduleStore()
		st.seed(now.Add(time.Minute), false)
		sw, _ := testSweep(scheduleTestServer(st), st, now, booking201(uuid.New(), false, nil), true)
		if err := sw.run(context.Background()); err != nil {
			t.Errorf("a tick with nothing wrong answered %v", err)
		}
	})
}

// bookingsByKey answers a create with a run, or 503 for the schedules in failing, and counts the attempts at each
// schedule by the id in its idempotency key (run-schedule:<id>:<due unix>).
func bookingsByKey(failing map[uuid.UUID]bool) (http.HandlerFunc, map[uuid.UUID]int) {
	attempts := map[uuid.UUID]int{}
	return func(w http.ResponseWriter, r *http.Request) {
		id, _ := uuid.Parse(strings.Split(r.Header.Get(idempotencyKeyHeader), ":")[1])
		attempts[id]++
		if failing[id] {
			answers(http.StatusServiceUnavailable)(w, r)
			return
		}
		booking201(uuid.New(), false, nil)(w, r)
	}, attempts
}

// seedDue seeds n schedules due one after another from start, ms apart (0 for one shared start time), and returns them
// in the order the sweep reads them: (next_at, id).
func seedDue(st *fakeScheduleStore, n int, start time.Time, ms int) []store.RunSchedule {
	var out []store.RunSchedule
	for i := range n {
		out = append(out, st.seed(start.Add(time.Duration(i*ms)*time.Millisecond), false))
	}
	slices.SortFunc(out, func(a, b store.RunSchedule) int {
		return cmp.Or(a.NextAt.Compare(b.NextAt), bytes.Compare(a.ID[:], b.ID[:]))
	})
	return out
}

func bookedCount(st *fakeScheduleStore) (n int) {
	for _, sc := range st.rows {
		if sc.LastOutcome == scheduleOutcomeBooked {
			n++
		}
	}
	return n
}

// 1601 schedules with one start time (a common booking minute) that all book are booked across the four ticks before
// it, 500 a tick: a tick reads scheduleSweepBatches pages, the ones its retry lane does not need read forward, and the
// next resumes after the last schedule it took.
func TestRunScheduleSweep_AlignedCohortIsBookedInBatches(t *testing.T) {
	t.Setenv(envScheduledRuns, "1")
	now := time.Now()
	st := newFakeScheduleStore()
	seedDue(st, 1601, now.Add(time.Minute), 0)
	srv := scheduleTestServer(st)
	create, attempts := bookingsByKey(nil)
	for tick := 1; tick <= 4; tick++ {
		sw, _ := testSweep(srv, st, now, create, true)
		if err := sw.run(context.Background()); err != nil {
			t.Fatal(err)
		}
		if got, want := bookedCount(st), min(tick*scheduleSweepBatch*scheduleSweepBatches, 1601); got != want {
			t.Fatalf("after tick %d, %d of 1601 booked; want %d", tick, got, want)
		}
	}
	for id, n := range attempts {
		if n != 1 {
			t.Errorf("schedule %s was booked %d times", id, n)
		}
	}
}

// A failing early page does not hide the schedules behind it: the tick walks past 60 schedules the create path
// answers 503 for, books the 60 after them, and reports the 60. The next tick's retry lane tries them again.
func TestRunScheduleSweep_FailingEarlyPageDoesNotHideTheRest(t *testing.T) {
	t.Setenv(envScheduledRuns, "1")
	now := time.Now()
	st := newFakeScheduleStore()
	due := seedDue(st, 120, now.Add(time.Minute), 1)
	failing := map[uuid.UUID]bool{}
	for _, sc := range due[:60] {
		failing[sc.ID] = true
	}
	create, attempts := bookingsByKey(failing)
	srv := scheduleTestServer(st)
	sw, _ := testSweep(srv, st, now, create, true)
	if err := sw.run(context.Background()); err == nil || !strings.Contains(err.Error(), "60 of 120 due schedules") {
		t.Fatalf("the tick answered %v; want 60 of 120 faulted", err)
	}
	if got := bookedCount(st); got != 60 {
		t.Errorf("booked %d; want the 60 behind the failing ones", got)
	}
	sw2, _ := testSweep(srv, st, now, create, true)
	if err := sw2.run(context.Background()); err == nil {
		t.Fatal("the failing schedules were not tried again")
	}
	for _, sc := range due[:60] {
		if attempts[sc.ID] != 2 {
			t.Fatalf("a failing schedule was tried %d times over two ticks; want 2", attempts[sc.ID])
		}
	}
}

// The sweep's forward position survives from one tick to the next while a tick stops at its bound: the first tick reads
// 500 (no retry round yet, so its retry pages read forward), the second reads on after the last schedule the first
// took, and its retry lane reads the 50 failing ones at the front again, so the tick says they still fail; the third
// tick has nothing ahead and retries them again.
func TestRunScheduleSweep_BoundedTickResumesWhereItStopped(t *testing.T) {
	t.Setenv(envScheduledRuns, "1")
	now := time.Now()
	st := newFakeScheduleStore()
	due := seedDue(st, 600, now.Add(time.Minute), 1)
	failing := map[uuid.UUID]bool{}
	for _, sc := range due[:50] {
		failing[sc.ID] = true
	}
	create, attempts := bookingsByKey(failing)
	srv := scheduleTestServer(st)
	tick := func() error {
		sw, _ := testSweep(srv, st, now, create, true)
		return sw.run(context.Background())
	}
	tries := func() (n int) {
		for _, sc := range due[:50] {
			n += attempts[sc.ID]
		}
		return n
	}
	if err := tick(); err == nil || bookedCount(st) != 450 || tries() != 50 {
		t.Fatalf("tick 1: %v, %d booked, %d tries of the failing; want a fault, 450 booked, 50 tries", err, bookedCount(st), tries())
	}
	// Tick 2 reads on after tick 1's last row (100 left); its retry lane reads the failing 50 at the front once more.
	if err := tick(); err == nil || !strings.Contains(err.Error(), "50 of 150 due schedules") || bookedCount(st) != 550 || tries() != 100 {
		t.Fatalf("tick 2: %v, %d booked, %d tries of the failing; want 50 of 150 faulted, 550 booked, 100 tries", err, bookedCount(st), tries())
	}
	if err := tick(); err == nil || !strings.Contains(err.Error(), "50 of 50 due schedules") || tries() != 150 {
		t.Fatalf("tick 3: %v, %d tries of the failing; want 50 of 50 faulted, 150 tries", err, tries())
	}
	for id, n := range attempts {
		if !failing[id] && n != 1 {
			t.Errorf("healthy schedule %s was tried %d times; want once", id, n)
		}
	}
}

// The due sweep's bound (scheduleSweepBatch) at scale. Behind an early schedule and 1500 more whose bookings keep
// failing, a healthy schedule at the tail is booked within ceil(1502/400) = 4 ticks, the forward lane's bound; the
// early one, whose first booking failed, is booked on the next tick by the retry lane, and one in the middle that
// recovers after its first try is booked within two retry rounds. Once the forward lane has passed them all, a
// schedule due after them is booked on the next tick, however many still fail behind it. No tick reads the due list
// more than scheduleSweepBatches times, and no schedule is booked twice.
func TestRunScheduleSweep_FairnessBoundAtScale(t *testing.T) {
	t.Setenv(envScheduledRuns, "1")
	now := time.Now()
	st := newFakeScheduleStore()
	due := seedDue(st, 1502, now.Add(time.Minute), 1)
	early, middle, tail := due[0], due[750], due[1501]
	failing, recovers := map[uuid.UUID]bool{}, map[uuid.UUID]bool{early.ID: true, middle.ID: true}
	for _, sc := range due[:1501] {
		failing[sc.ID] = true
	}
	attempts, made := map[uuid.UUID]int{}, map[uuid.UUID]int{}
	create := func(w http.ResponseWriter, r *http.Request) {
		id, _ := uuid.Parse(strings.Split(r.Header.Get(idempotencyKeyHeader), ":")[1])
		attempts[id]++
		if failing[id] && !(recovers[id] && attempts[id] > 1) {
			answers(http.StatusServiceUnavailable)(w, r)
			return
		}
		made[id]++
		booking201(uuid.New(), false, nil)(w, r)
	}
	srv := scheduleTestServer(st)
	var fresh store.RunSchedule
	bookedOn := map[uuid.UUID]int{}
	// The bounds: the forward lane's for the tail, and two retry rounds after its first try for the middle one.
	tailBy, middleBy := (1502+399)/400, 2+2*((1501+99)/100+1)
	for tick := 1; tick <= middleBy; tick++ {
		if tick == 5 {
			fresh = st.seed(tail.NextAt.Add(time.Second), false) // due after every one the forward lane has passed
		}
		reads := st.dueCalls
		sw, _ := testSweep(srv, st, now, create, true)
		if err := sw.run(context.Background()); err == nil {
			t.Fatalf("tick %d answered clean with 1500 schedules failing", tick)
		}
		if reads = st.dueCalls - reads; reads > scheduleSweepBatches {
			t.Fatalf("tick %d read the due list %d times; the bound is %d", tick, reads, scheduleSweepBatches)
		}
		for _, sc := range []store.RunSchedule{early, middle, tail, fresh} {
			if sc.ID != uuid.Nil && bookedOn[sc.ID] == 0 && st.row(t, sc.ID).LastOutcome == scheduleOutcomeBooked {
				bookedOn[sc.ID] = tick
			}
		}
	}
	if got := bookedOn[tail.ID]; got == 0 || got > tailBy {
		t.Errorf("the tail schedule was booked on tick %d; want by tick %d", got, tailBy)
	}
	if bookedOn[early.ID] != 2 {
		t.Errorf("the early schedule was booked on tick %d; want tick 2, its first retry", bookedOn[early.ID])
	}
	// The middle one is first tried on tick 2, then again within two retry rounds of ceil(1501/100)+1 ticks each.
	if got := bookedOn[middle.ID]; got == 0 || got > middleBy {
		t.Errorf("the middle schedule was booked on tick %d; want by tick %d", got, middleBy)
	}
	if bookedOn[fresh.ID] != 5 {
		t.Errorf("a schedule due after the failing ones was booked on tick %d; want tick 5, the tick it was due", bookedOn[fresh.ID])
	}
	for id, n := range made {
		if n != 1 {
			t.Errorf("schedule %s was booked %d times", id, n)
		}
	}
}

// A schedule made just before its start sorts behind a forward position the sweep has already passed, and 1500 earlier
// schedules whose bookings keep failing sit ahead of it in the retry round. The tick after its create books it all the
// same, before its start: the first read takes the schedules made within scheduleFreshWindow wherever they sort. The
// clock moves on 30 seconds a tick, and no tick reads the due list more than scheduleSweepBatches times.
func TestRunScheduleSweep_ScheduleMadeBehindThePositionIsBookedBeforeItsStart(t *testing.T) {
	t.Setenv(envScheduledRuns, "1")
	now0 := time.Now().Truncate(time.Second)
	st := newFakeScheduleStore()
	failing := map[uuid.UUID]bool{}
	for _, sc := range seedDue(st, 1500, now0.Add(-5*time.Minute), 1) {
		failing[sc.ID] = true
	}
	later := st.seed(now0.Add(2*time.Minute), false) // the forward position reaches it at now0
	srv := scheduleTestServer(st)
	create := func(w http.ResponseWriter, r *http.Request) {
		id, _ := uuid.Parse(strings.Split(r.Header.Get(idempotencyKeyHeader), ":")[1])
		if failing[id] {
			answers(http.StatusServiceUnavailable)(w, r)
			return
		}
		booking201(uuid.New(), false, nil)(w, r)
	}
	tick := func(at time.Time) {
		t.Helper()
		reads := st.dueCalls
		sw, _ := testSweep(srv, st, at, create, true)
		_ = sw.run(context.Background()) // the failing schedules fail every tick
		if reads = st.dueCalls - reads; reads > scheduleSweepBatches {
			t.Fatalf("the tick at %s read the due list %d times; the bound is %d", at.Sub(now0), reads, scheduleSweepBatches)
		}
	}
	for at := now0.Add(-90 * time.Second); !at.After(now0); at = at.Add(30 * time.Second) {
		tick(at)
	}
	if got := st.row(t, later.ID); got.LastOutcome != scheduleOutcomeBooked {
		t.Fatalf("the schedule due at now0+2m is %+v after the tick at now0; want it booked, the forward position past it", got)
	}
	made := st.seed(now0.Add(time.Minute), false) // made at now0+5s for now0+1m: behind the position
	made.AuthorityAt = now0.Add(5 * time.Second)
	st.rows[made.ID] = made
	tick(now0.Add(30 * time.Second)) // the one tick before its start
	if got := st.row(t, made.ID); got.LastOutcome != scheduleOutcomeBooked || got.LastDueAt == nil || !got.LastDueAt.Equal(made.NextAt) {
		t.Errorf("the schedule made behind the position is %+v after the tick before its start; want its first start booked", got)
	}
}

// After a fresh booking, the owner's standing is unread and the write that would hold the booking on the schedule
// fails too, so the run is recorded only under the slot's key. The next tick finds the owner no longer live: before it
// pauses the schedule it reads the slot's key, finds the run, and cancels it identity_inactive with its record and its
// one run.schedule.fire row, booking nothing again.
func TestRunScheduleSweep_UnrecordedBookingIsCancelledWhenItsOwnerIsInactive(t *testing.T) {
	t.Setenv(envScheduledRuns, "1")
	now := time.Now()
	st := newFakeScheduleStore()
	sc := st.seed(now.Add(time.Minute), false)
	runID := uuid.New()
	st.runs = map[uuid.UUID]types.AgentRun{runID: {ID: runID, State: types.RunQueued}}
	srv := scheduleTestServer(st)
	creates := 0
	create := func(w http.ResponseWriter, r *http.Request) {
		creates++
		st.bindKey(r, runID)
		booking201(runID, false, nil)(w, r)
	}
	sw, _ := testSweep(srv, st, now, create, true)
	reads := 0
	sw.live = func(context.Context, queueAuthority, time.Time) (bool, error) {
		if reads++; reads == 2 {
			return false, errors.New("fake: standing read failed")
		}
		return true, nil
	}
	st.advanceErr = errors.New("fake: write failed") // the hold
	if err := sw.run(context.Background()); err == nil {
		t.Fatal("a tick whose standing read and hold both failed answered clean")
	}
	if got := st.row(t, sc.ID); got.LastRunID != nil || !got.NextAt.Equal(sc.NextAt) {
		t.Fatalf("after the failed hold the schedule is %+v; want nothing recorded, the slot unmoved", got)
	}
	st.advanceErr = nil
	sw2, _ := testSweep(srv, st, now, create, false) // the owner is no longer live
	var cancelled []string
	sw2.cancel = func(_ context.Context, id uuid.UUID, reason string) (bool, error) {
		if id == runID {
			cancelled = append(cancelled, reason)
		}
		return true, nil
	}
	if err := sw2.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := st.row(t, sc.ID)
	if creates != 1 || len(cancelled) != 1 || cancelled[0] != scheduleKillReason(schedulePausedIdentity) {
		t.Errorf("the next tick: %d creates in all, cancels %v; want 1 and run %s cancelled %s", creates, cancelled, runID, scheduleKillReason(schedulePausedIdentity))
	}
	if got.PausedAt == nil || got.PausedReason != schedulePausedIdentity || got.LastOutcome != scheduleOutcomeCancelled+schedulePausedIdentity || got.NextAt.Equal(sc.NextAt) {
		t.Errorf("the schedule after the next tick = %+v; want it paused %s, recorded %s%s and moved on", got, schedulePausedIdentity, scheduleOutcomeCancelled, schedulePausedIdentity)
	}
	if rows := fireRowsNaming(srv, schedulePausedIdentity); len(rows) != 1 || rows[0]["run_id"] != runID.String() {
		t.Errorf("fire rows naming %s = %v; want one for run %s", schedulePausedIdentity, rows, runID)
	}
}

// A held booking whose owner the next tick finds no longer live owes its cancel on the schedule in the write that pauses
// it. When that write fails, the tick pauses and cancels nothing and the booking stays held; when the cancel fails
// after it, the cancel stays owed on the paused schedule. Either way a later tick cancels the run and records
// cancelled:identity_inactive with its one run.schedule.fire row.
func TestRunScheduleSweep_InactiveOwnersCancelIsOwedWithThePause(t *testing.T) {
	t.Setenv(envScheduledRuns, "1")
	for _, tc := range []string{"record fails", "cancel fails after the pause"} {
		t.Run(tc, func(t *testing.T) {
			now := time.Now()
			st := newFakeScheduleStore()
			sc := st.seed(now.Add(time.Minute), false)
			runID := uuid.New()
			st.runs = map[uuid.UUID]types.AgentRun{runID: {ID: runID, State: types.RunQueued}}
			srv := scheduleTestServer(st)
			sw, _ := testSweep(srv, st, now, booking201(runID, false, nil), true)
			reads := 0
			sw.live = func(context.Context, queueAuthority, time.Time) (bool, error) {
				if reads++; reads == 2 {
					return false, errors.New("fake: standing read failed")
				}
				return true, nil
			}
			if err := sw.run(context.Background()); err == nil {
				t.Fatal("a failed live read after the booking answered clean")
			}
			cancels := 0
			inactive := func(cancelFails bool) error {
				sw, _ := testSweep(srv, st, now, nil, false)
				sw.cancel = func(context.Context, uuid.UUID, string) (bool, error) {
					cancels++
					if cancelFails {
						return false, errors.New("fake: kill failed")
					}
					return true, nil
				}
				return sw.run(context.Background())
			}
			if tc == "record fails" {
				st.advanceErr = errors.New("fake: write failed")
				if err := inactive(false); err == nil {
					t.Fatal("a tick whose record failed answered clean")
				}
				st.advanceErr = nil
				if got := st.row(t, sc.ID); cancels != 0 || got.PausedAt != nil || got.LastOutcome != scheduleOutcomeBooked || !got.NextAt.Equal(sc.NextAt) {
					t.Fatalf("after the failed record: %d cancels, schedule %+v; want no cancel, no pause, the booking still held", cancels, got)
				}
			} else {
				if err := inactive(true); err == nil {
					t.Fatal("a tick whose cancel failed answered clean")
				}
				if got := st.row(t, sc.ID); got.PausedAt == nil || got.LastOutcome != scheduleOutcomeCancelPending+schedulePausedIdentity || got.LastRunID == nil || *got.LastRunID != runID {
					t.Fatalf("after the failed cancel the schedule is %+v; want it paused with the cancel of run %s owed", got, runID)
				}
				if rows := fireRowsNaming(srv, schedulePausedIdentity); len(rows) != 0 {
					t.Fatalf("fire rows naming %s while the cancel is owed = %v; want none", schedulePausedIdentity, rows)
				}
			}
			if err := inactive(false); err != nil {
				t.Fatal(err)
			}
			got := st.row(t, sc.ID)
			if got.PausedAt == nil || got.LastOutcome != scheduleOutcomeCancelled+schedulePausedIdentity || got.NextAt.Equal(sc.NextAt) {
				t.Errorf("the schedule after the cancel went through = %+v; want it paused, recorded %s%s and moved on", got, scheduleOutcomeCancelled, schedulePausedIdentity)
			}
			if rows := fireRowsNaming(srv, schedulePausedIdentity); len(rows) != 1 || rows[0]["run_id"] != runID.String() {
				t.Errorf("fire rows naming %s = %v; want one for run %s", schedulePausedIdentity, rows, runID)
			}
		})
	}
}

// pauseRowsNaming is how many run.schedule.pause rows srv wrote for reason.
func pauseRowsNaming(srv *Server, reason string) (n int) {
	for _, ev := range srv.cfg.Audit.(*recRecorder).snapshot() {
		var data map[string]any
		if ev.Action == "run.schedule.pause" && json.Unmarshal(ev.Data, &data) == nil && data["reason"] == reason {
			n++
		}
	}
	return n
}

// heldOrBoundBooking books sc's slot as runID on a tick whose re-check of the owner after the booking fails, so the
// booking is held on the schedule, or, with bound set, known only to the slot's key (the hold's write fails too).
func heldOrBoundBooking(t *testing.T, srv *Server, st *fakeScheduleStore, now time.Time, runID uuid.UUID, bound bool) http.HandlerFunc {
	t.Helper()
	create := func(w http.ResponseWriter, r *http.Request) {
		st.bindKey(r, runID)
		booking201(runID, false, nil)(w, r)
	}
	sw, _ := testSweep(srv, st, now, create, true)
	reads := 0
	sw.live = func(context.Context, queueAuthority, time.Time) (bool, error) {
		if reads++; reads == 2 {
			return false, errors.New("fake: standing read failed")
		}
		return true, nil
	}
	if bound {
		st.advanceErr = errors.New("fake: write failed")
	}
	if err := sw.run(context.Background()); err == nil {
		t.Fatal("a tick whose re-check after the booking failed answered clean")
	}
	st.advanceErr = nil
	return create
}

// A booking the schedule holds, or that only its slot's key knows, whose owner the next tick finds idle, without a
// group record, or with a group gained, while still live, keeps its run (a pause leaves a start already booked in
// place): the slot is recorded booked with its one success row, and the schedule is paused for that reason in the same
// write, with its run.schedule.pause row. Nothing is booked again or cancelled.
func TestRunScheduleSweep_FoundBookingIsRecordedAndTheScheduleStillPaused(t *testing.T) {
	t.Setenv(envScheduledRuns, "1")
	for _, standing := range []struct {
		name, reason string
		set          func(st *fakeScheduleStore, now time.Time)
	}{
		{"idle", schedulePausedOwnerIdle, func(st *fakeScheduleStore, now time.Time) { st.signedIn = now.Add(-scheduleOwnerIdle - time.Hour) }},
		{"no group record", schedulePausedOwnerIdle, func(st *fakeScheduleStore, _ time.Time) { st.groupsErr = store.ErrNotFound }},
		{"group gained", schedulePausedGroupsChanged, func(st *fakeScheduleStore, _ time.Time) {
			st.groups = store.PrincipalGroups{Groups: []string{"gained"}}
		}},
	} {
		for _, bound := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, bound only %v", standing.name, bound), func(t *testing.T) {
				now := time.Now()
				st := newFakeScheduleStore()
				sc := st.seed(now.Add(time.Minute), false)
				runID := uuid.New()
				st.runs = map[uuid.UUID]types.AgentRun{runID: {ID: runID, State: types.RunQueued}}
				srv := scheduleTestServer(st)
				create := heldOrBoundBooking(t, srv, st, now, runID, bound)
				if got := st.row(t, sc.ID); scheduleBookingHeld(got) == bound {
					t.Fatalf("after the first tick the schedule is %+v; want the booking held %v", got, !bound)
				}
				standing.set(st, now)
				sw, creates := testSweep(srv, st, now, create, true)
				cancels := 0
				sw.cancel = func(context.Context, uuid.UUID, string) (bool, error) { cancels++; return true, nil }
				if err := sw.run(context.Background()); err != nil {
					t.Fatal(err)
				}
				got := st.row(t, sc.ID)
				if *creates != 0 || cancels != 0 || got.LastOutcome != scheduleOutcomeBooked || got.LastRunID == nil || *got.LastRunID != runID ||
					got.LastDueAt == nil || !got.LastDueAt.Equal(sc.NextAt) || got.NextAt.Equal(sc.NextAt) {
					t.Errorf("%d creates, %d cancels, schedule %+v; want none, the slot recorded booked for run %s and moved on", *creates, cancels, got, runID)
				}
				if got.PausedAt == nil || got.PausedReason != standing.reason {
					t.Errorf("the schedule is paused %v with %q; want paused %s", got.PausedAt != nil, got.PausedReason, standing.reason)
				}
				if n, p := fireRowsBooked(srv, runID), pauseRowsNaming(srv, standing.reason); n != 1 || p != 1 {
					t.Errorf("%d success fire rows for run %s and %d pause rows naming %s; want 1 and 1", n, runID, p, standing.reason)
				}
			})
		}
	}
}

// The pause of an owner no longer live is written with the cancel it owes, so neither stands without the other:
//   - a stop right after that write (here its answer is lost) leaves the schedule paused identity_inactive with the
//     cancel owed, and a restarted server cancels the run and keeps the pause though the owner is live again;
//   - a pause write that fails records and cancels nothing, so the next tick, the owner live again, records the held
//     booking booked and books nothing new: no run is cancelled for a cause the schedule does not carry;
//   - a resume after that write is the owner's own: the cancel still goes through, and the schedule stays active.
func TestRunScheduleSweep_IdentityPauseIsWrittenWithItsCancel(t *testing.T) {
	t.Setenv(envScheduledRuns, "1")
	for _, tc := range []string{"stop after the write", "pause write fails", "resume after the write"} {
		t.Run(tc, func(t *testing.T) {
			now := time.Now()
			st := newFakeScheduleStore()
			sc := st.seed(now.Add(time.Minute), false)
			runID := uuid.New()
			st.runs = map[uuid.UUID]types.AgentRun{runID: {ID: runID, State: types.RunQueued}}
			srv := scheduleTestServer(st)
			create := heldOrBoundBooking(t, srv, st, now, runID, false)
			cancels := 0
			cancel := func(context.Context, uuid.UUID, string) (bool, error) { cancels++; return true, nil }
			if tc == "pause write fails" {
				st.pauseErr = errors.New("fake: pause write failed")
			} else {
				st.lostAnswer = errors.New("fake: connection lost after the commit")
			}
			sw, _ := testSweep(srv, st, now, create, false) // the owner is no longer live
			sw.cancel = cancel
			if err := sw.run(context.Background()); err == nil {
				t.Fatal("a tick whose write failed answered clean")
			}
			st.pauseErr = nil
			if got := st.row(t, sc.ID); cancels != 0 {
				t.Fatalf("the failed write's tick cancelled %d runs; schedule %+v", cancels, got)
			}
			if tc == "resume after the write" {
				resumed := st.row(t, sc.ID)
				at := now.Add(10 * time.Second)
				resumed.PausedAt, resumed.PausedReason, resumed.AuthorityAt = nil, "", at
				resumed.Generation++
				st.rows[sc.ID] = resumed
			}
			srv2 := scheduleTestServer(st) // a restart: positions from the front, the same store
			next := st.row(t, sc.ID).NextAt
			at := now
			if tc != "pause write fails" {
				at = next.Add(-time.Minute) // the next slot is due
			}
			sw2, creates := testSweep(srv2, st, at, booking201(uuid.New(), false, nil), true) // the owner is live again
			sw2.cancel = cancel
			if err := sw2.run(context.Background()); err != nil {
				t.Fatal(err)
			}
			got := st.row(t, sc.ID)
			switch tc {
			case "stop after the write":
				if *creates != 0 || cancels != 1 || got.PausedAt == nil || got.PausedReason != schedulePausedIdentity ||
					got.LastOutcome != scheduleOutcomeCancelled+schedulePausedIdentity || !got.NextAt.Equal(next) {
					t.Errorf("after the restart: %d creates, %d cancels, schedule %+v; want the run cancelled, the schedule still paused %s and its next slot unbooked",
						*creates, cancels, got, schedulePausedIdentity)
				}
				if rows := fireRowsNaming(srv2, schedulePausedIdentity); len(rows) != 1 || rows[0]["run_id"] != runID.String() {
					t.Errorf("fire rows naming %s after the restart = %v; want one for run %s", schedulePausedIdentity, rows, runID)
				}
			case "pause write fails":
				if *creates != 0 || cancels != 0 || got.PausedAt != nil || got.LastOutcome != scheduleOutcomeBooked || got.NextAt.Equal(sc.NextAt) {
					t.Errorf("the owner live again: %d creates, %d cancels, schedule %+v; want the held booking recorded booked, nothing cancelled or paused",
						*creates, cancels, got)
				}
				if a, b := fireRowsNaming(srv, schedulePausedIdentity), fireRowsNaming(srv2, schedulePausedIdentity); len(a)+len(b) != 0 || fireRowsBooked(srv2, runID) != 1 {
					t.Errorf("fire rows naming %s = %v and %v, success rows %d; want none and one", schedulePausedIdentity, a, b, fireRowsBooked(srv2, runID))
				}
			case "resume after the write":
				if cancels != 1 || got.PausedAt != nil || *creates != 1 || got.LastOutcome != scheduleOutcomeBooked || got.NextAt.Equal(next) {
					t.Errorf("after the resume: %d cancels, %d creates, schedule %+v; want the run cancelled, the schedule active and its next slot booked",
						cancels, *creates, got)
				}
				if rows := fireRowsNaming(srv2, schedulePausedIdentity); len(rows) != 1 || rows[0]["run_id"] != runID.String() {
					t.Errorf("fire rows naming %s after the resume = %v; want one for run %s", schedulePausedIdentity, rows, runID)
				}
			}
		})
	}
}

// resumed is the owner's pause and resume of id as the store records them: active again under a new authority taken at
// at, the next generation, due at exactly the same start (a resume before it).
func (f *fakeScheduleStore) resumed(id uuid.UUID, at time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	sc := f.rows[id]
	sc.PausedAt, sc.PausedReason, sc.AuthorityAt = nil, "", at
	sc.Generation++
	f.rows[id] = sc
}

// A sweep that read a schedule, then decided under its owner's standing, writes nothing the decision rests on once the
// owner has paused and resumed the schedule in between, even with its next start exactly the same: no pause, no
// record of a kept booking. The next tick decides under the new authority. A run the old decision must cancel is still
// cancelled and recorded (owed), without the pause. The control is the same tick with no resume.
func TestRunScheduleSweep_StaleSweepLeavesAResumedScheduleToItsNewAuthority(t *testing.T) {
	t.Setenv(envScheduledRuns, "1")
	for _, tc := range []struct {
		name       string
		held, live bool
		set        func(st *fakeScheduleStore, now time.Time)
		reason     string
	}{
		{"group gained, nothing booked", false, true, func(st *fakeScheduleStore, _ time.Time) {
			st.groups = store.PrincipalGroups{Groups: []string{"gained"}}
		}, schedulePausedGroupsChanged},
		{"idle, booking held", true, true, func(st *fakeScheduleStore, now time.Time) { st.signedIn = now.Add(-scheduleOwnerIdle - time.Hour) },
			schedulePausedOwnerIdle},
		{"not live, booking held", true, false, func(*fakeScheduleStore, time.Time) {}, schedulePausedIdentity},
	} {
		for _, resumed := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, resumed %v", tc.name, resumed), func(t *testing.T) {
				now := time.Now()
				st := newFakeScheduleStore()
				sc := st.seed(now.Add(time.Minute), false)
				runID := uuid.New()
				st.runs = map[uuid.UUID]types.AgentRun{runID: {ID: runID, State: types.RunQueued}}
				srv := scheduleTestServer(st)
				create := booking201(uuid.New(), false, nil)
				if tc.held {
					create = heldOrBoundBooking(t, srv, st, now, runID, false)
				}
				tc.set(st, now)
				newAuthority := now.Add(time.Second)
				sw, creates := testSweep(srv, st, now, create, tc.live)
				cancels := 0
				sw.cancel = func(context.Context, uuid.UUID, string) (bool, error) { cancels++; return true, nil }
				sw.live = func(context.Context, queueAuthority, time.Time) (bool, error) {
					if resumed {
						st.resumed(sc.ID, newAuthority) // after the due read, before any write
					}
					return tc.live, nil
				}
				if err := sw.run(context.Background()); err != nil {
					t.Fatal(err)
				}
				got := st.row(t, sc.ID)
				if pauses := pauseRowsNaming(srv, tc.reason); resumed == (got.PausedAt != nil) || pauses != map[bool]int{true: 0, false: 1}[resumed] {
					t.Fatalf("schedule %+v with %d pause rows naming %s; want it paused only without the resume", got, pauses, tc.reason)
				}
				if !resumed && got.PausedReason != tc.reason {
					t.Errorf("paused %q; want %s", got.PausedReason, tc.reason)
				}
				switch {
				case !tc.held:
					if *creates != 0 || !got.NextAt.Equal(sc.NextAt) || got.LastOutcome != "" {
						t.Errorf("%d creates, schedule %+v; want nothing booked or recorded", *creates, got)
					}
				case tc.live && resumed:
					if cancels != 0 || !scheduleBookingHeld(got) || !got.NextAt.Equal(sc.NextAt) || fireRowsBooked(srv, runID) != 0 {
						t.Errorf("%d cancels, schedule %+v; want the booking still held for its slot, nothing recorded", cancels, got)
					}
				case tc.live:
					if cancels != 0 || got.LastOutcome != scheduleOutcomeBooked || got.NextAt.Equal(sc.NextAt) || fireRowsBooked(srv, runID) != 1 {
						t.Errorf("%d cancels, schedule %+v; want the booking recorded and kept", cancels, got)
					}
				default:
					if cancels != 1 || got.LastOutcome != scheduleOutcomeCancelled+schedulePausedIdentity || got.NextAt.Equal(sc.NextAt) {
						t.Errorf("%d cancels, schedule %+v; want the run cancelled and recorded %s%s", cancels, got, scheduleOutcomeCancelled, schedulePausedIdentity)
					}
					if rows := fireRowsNaming(srv, schedulePausedIdentity); len(rows) != 1 {
						t.Errorf("fire rows naming %s = %v; want one", schedulePausedIdentity, rows)
					}
				}
				if !resumed || !tc.live {
					return
				}
				// The next tick reads the new authority, under which the owner may book.
				st.groups, st.signedIn = store.PrincipalGroups{Groups: []string{}}, now
				sw2, creates2 := testSweep(srv, st, now, create, true)
				if err := sw2.run(context.Background()); err != nil {
					t.Fatal(err)
				}
				if got := st.row(t, sc.ID); got.PausedAt != nil || got.LastOutcome != scheduleOutcomeBooked || got.NextAt.Equal(sc.NextAt) ||
					*creates2 != map[bool]int{true: 0, false: 1}[tc.held] {
					t.Errorf("the next tick: %d creates, schedule %+v; want the slot booked under the new authority, active", *creates2, got)
				}
			})
		}
	}
}

// A failed read of the owner's standing after a booking is not "not live": the booking is not cancelled and the
// schedule is not paused identity_inactive. The slot waits, the tick says so, and the booking is held on the row (the
// slot's run, booked, the slot not moved), so the next tick settles it without booking again and records it booked
// once the read answers.
func TestRunScheduleSweep_FailedLiveReadAfterBookingIsHeldForTheNextTick(t *testing.T) {
	t.Setenv(envScheduledRuns, "1")
	now := time.Now()
	st := newFakeScheduleStore()
	sc := st.seed(now.Add(time.Minute), false)
	runID := uuid.New()
	st.runs = map[uuid.UUID]types.AgentRun{runID: {ID: runID, State: types.RunQueued}}
	srv := scheduleTestServer(st)
	cancels := 0
	reads := 0
	sw, _ := testSweep(srv, st, now, booking201(runID, false, nil), true)
	sw.cancel = func(context.Context, uuid.UUID, string) (bool, error) { cancels++; return true, nil }
	sw.live = func(context.Context, queueAuthority, time.Time) (bool, error) {
		reads++
		if reads == 2 { // the first read is standing's, before the booking; the second is the re-check after it
			return false, errors.New("fake: standing read failed")
		}
		return true, nil
	}
	if err := sw.run(context.Background()); err == nil || !strings.Contains(err.Error(), "1 of 1 due schedules") {
		t.Fatalf("a failed live read after the booking answered %v; want its fault", err)
	}
	got := st.row(t, sc.ID)
	if cancels != 0 || got.PausedAt != nil || !got.NextAt.Equal(sc.NextAt) {
		t.Errorf("after the failed read: %d cancels, schedule %+v; want no cancel, no pause, the slot unadvanced", cancels, got)
	}
	if got.LastOutcome != scheduleOutcomeBooked || got.LastRunID == nil || *got.LastRunID != runID || got.LastDueAt == nil || !got.LastDueAt.Equal(sc.NextAt) {
		t.Errorf("after the failed read the schedule is %+v; want the booking of run %s held for its slot", got, runID)
	}
	sw2, creates := testSweep(srv, st, now, booking201(runID, true, nil), true)
	if err := sw2.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := st.row(t, sc.ID); *creates != 0 || got.LastOutcome != scheduleOutcomeBooked || got.LastRunID == nil || *got.LastRunID != runID || got.NextAt.Equal(sc.NextAt) {
		t.Errorf("after the next tick: %d creates, schedule %+v; want no new booking, booked for run %s and moved on", *creates, got, runID)
	}
	if rows := fireRowsBooked(srv, runID); rows != 1 {
		t.Errorf("run.schedule.fire success rows for run %s = %d; want 1", runID, rows)
	}
}

// A booking held after a failed read of the owner's standing, whose owner the next tick finds no longer live, has its
// run cancelled identity_inactive, the schedule paused, the slot moved on recorded cancelled and one run.schedule.fire
// row naming the cause and the run, as a fresh booking would: the next tick's standing read does not pause the
// schedule over the booking unsettled.
func TestRunScheduleSweep_HeldBookingWhoseOwnerIsInactiveIsCancelled(t *testing.T) {
	t.Setenv(envScheduledRuns, "1")
	now := time.Now()
	st := newFakeScheduleStore()
	sc := st.seed(now.Add(time.Minute), false)
	runID := uuid.New()
	st.runs = map[uuid.UUID]types.AgentRun{runID: {ID: runID, State: types.RunQueued}}
	srv := scheduleTestServer(st)
	sw, _ := testSweep(srv, st, now, booking201(runID, false, nil), true)
	reads := 0
	sw.live = func(context.Context, queueAuthority, time.Time) (bool, error) {
		if reads++; reads == 2 {
			return false, errors.New("fake: standing read failed")
		}
		return true, nil
	}
	if err := sw.run(context.Background()); err == nil {
		t.Fatal("a failed live read after the booking answered clean")
	}
	sw2, creates := testSweep(srv, st, now, booking201(runID, true, nil), false) // the owner is no longer live
	var cancelled []string
	sw2.cancel = func(_ context.Context, id uuid.UUID, reason string) (bool, error) {
		if id == runID {
			cancelled = append(cancelled, reason)
		}
		return true, nil
	}
	if err := sw2.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := st.row(t, sc.ID)
	if *creates != 0 || len(cancelled) != 1 || cancelled[0] != scheduleKillReason(schedulePausedIdentity) {
		t.Errorf("the next tick: %d creates, cancels %v; want no booking and run %s cancelled %s", *creates, cancelled, runID, scheduleKillReason(schedulePausedIdentity))
	}
	if got.PausedAt == nil || got.LastOutcome != scheduleOutcomeCancelled+schedulePausedIdentity || got.NextAt.Equal(sc.NextAt) {
		t.Errorf("the schedule after the next tick = %+v; want it paused, recorded %s%s and moved on", got, scheduleOutcomeCancelled, schedulePausedIdentity)
	}
	if rows := fireRowsNaming(srv, schedulePausedIdentity); len(rows) != 1 || rows[0]["run_id"] != runID.String() {
		t.Errorf("fire rows naming %s = %v; want one for run %s", schedulePausedIdentity, rows, runID)
	}
}

// fireRowsBooked is how many run.schedule.fire success rows srv wrote for runID.
func fireRowsBooked(srv *Server, runID uuid.UUID) (n int) {
	for _, ev := range srv.cfg.Audit.(*recRecorder).snapshot() {
		if ev.Action == "run.schedule.fire" && ev.Outcome == "success" && ev.RunID != nil && *ev.RunID == runID {
			n++
		}
	}
	return n
}

// Each failure the sweep meets while erasing or cancelling a booked run, or while listing the runs that owe one, fails
// the tick's answer: the run (or the failed list read) is counted, and a clean pass answers nil.
func TestRunScheduleSweep_ErasureAndCancelFaultsAreCounted(t *testing.T) {
	t.Setenv(envScheduledRuns, "1")
	now := time.Now()
	ctx := context.Background()
	const runsLine, readsLine = "1 booked runs not erased or cancelled", "1 list reads failed"
	// owing is a store with one marked, QUEUED run that owes its erasure.
	owing := func() (*fakeScheduleStore, *scheduleSweep) {
		st := newFakeScheduleStore()
		runID := uuid.New()
		st.runs = map[uuid.UUID]types.AgentRun{runID: {ID: runID, State: types.RunQueued}}
		st.marked[runID], st.owes[runID] = true, true
		sw, _ := testSweep(scheduleTestServer(st), st, now, nil, true)
		return st, sw
	}
	// pending is a store with one schedule whose last booking's cancel is still pending.
	pending := func() (*fakeScheduleStore, *scheduleSweep) {
		st := newFakeScheduleStore()
		sc := st.seed(now.Add(time.Hour), false)
		runID, due := uuid.New(), now.Add(-time.Minute)
		sc.LastRunID, sc.LastDueAt, sc.LastOutcome = &runID, &due, scheduleOutcomeCancelPending+scheduleCancelPaused
		st.rows[sc.ID] = sc
		sw, _ := testSweep(scheduleTestServer(st), st, now, nil, true)
		return st, sw
	}
	answer := func(sw *scheduleSweep) error { return sw.report(ctx, 0, 0, 0, nil) }
	contains := func(t *testing.T, err error, want string) {
		t.Helper()
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("the tick answered %v; want %q", err, want)
		}
	}

	t.Run("owed erasures cannot be listed", func(t *testing.T) {
		st, sw := owing()
		st.owingErr = errors.New("fake: list failed")
		sw.settleErasures(ctx)
		contains(t, answer(sw), readsLine)
	})
	t.Run("a blank fails", func(t *testing.T) {
		st, sw := owing()
		st.blankErrs = 1
		sw.settleErasures(ctx)
		contains(t, answer(sw), runsLine)
	})
	t.Run("an answer clear fails", func(t *testing.T) {
		st, sw := owing()
		st.clearErrs = 1
		sw.settleErasures(ctx)
		contains(t, answer(sw), runsLine)
	})
	t.Run("the erased run's cancel fails", func(t *testing.T) {
		_, sw := owing()
		sw.cancel = func(context.Context, uuid.UUID, string) (bool, error) { return false, errors.New("fake: kill failed") }
		sw.settleErasures(ctx)
		contains(t, answer(sw), runsLine)
	})
	t.Run("a booking whose schedule is gone is not marked", func(t *testing.T) {
		st := newFakeScheduleStore()
		sc := st.seed(now.Add(time.Minute), false)
		runID := uuid.New()
		st.runs = map[uuid.UUID]types.AgentRun{runID: {ID: runID, State: types.RunQueued}}
		st.markErr = errors.New("fake: mark failed")
		sw, _ := testSweep(scheduleTestServer(st), st, now, booking201(runID, false, func() { _, _ = st.DeleteRunSchedule(ctx, sc.ID) }), true)
		contains(t, sw.run(ctx), runsLine)
	})
	t.Run("pending cancels cannot be listed", func(t *testing.T) {
		st, sw := pending()
		st.pendingErr = errors.New("fake: list failed")
		sw.retryCancels(ctx)
		contains(t, answer(sw), readsLine)
	})
	t.Run("a pending cancel fails again", func(t *testing.T) {
		_, sw := pending()
		sw.cancel = func(context.Context, uuid.UUID, string) (bool, error) { return false, errors.New("fake: kill failed") }
		sw.retryCancels(ctx)
		contains(t, answer(sw), runsLine)
	})
	t.Run("a pending cancel cannot be settled", func(t *testing.T) {
		st, sw := pending()
		st.settleErr = errors.New("fake: settle failed")
		sw.retryCancels(ctx)
		contains(t, answer(sw), runsLine)
	})
	t.Run("a due read that fails keeps the faults so far", func(t *testing.T) {
		st, sw := owing()
		st.blankErrs = 1
		sw.settleErasures(ctx)
		readErr := errors.New("fake: due read failed")
		got := sw.report(ctx, 0, 0, 3, readErr)
		if !errors.Is(got, readErr) || !strings.Contains(got.Error(), runsLine) || !strings.Contains(got.Error(), "3 slots missed") {
			t.Errorf("the tick answered %v; want the read error with the run count and the missed slots", got)
		}
	})
	t.Run("a clean pass answers nil", func(t *testing.T) {
		_, sw := owing()
		sw.settleErasures(ctx)
		_, sw2 := pending()
		sw2.retryCancels(ctx)
		if err := answer(sw); err != nil {
			t.Errorf("a settled erasure answered %v", err)
		}
		if err := answer(sw2); err != nil {
			t.Errorf("a settled cancel answered %v", err)
		}
	})
}

// The runs owing their erasure and the pending cancels are each read in two lanes (scheduleQueuePages): 60 whose cancel
// keeps failing at the front of either list do not keep the one after them from its turn, and the first of them, whose
// cancel goes through on its second try, is settled on the next tick by the retry lane. Each tick reads either list at
// most scheduleQueuePages times.
func TestRunScheduleSweep_ErasureAndCancelQueuesReachTheTail(t *testing.T) {
	t.Setenv(envScheduledRuns, "1")
	now := time.Now()
	ctx := context.Background()
	// killer fails the cancel of every run in failing, but lets each run in recovers through on its second try; a cancel
	// that goes through kills the run.
	killer := func(st *fakeScheduleStore, failing, recovers map[uuid.UUID]bool) func(context.Context, uuid.UUID, string) (bool, error) {
		tries := map[uuid.UUID]int{}
		return func(_ context.Context, id uuid.UUID, _ string) (bool, error) {
			tries[id]++
			if failing[id] && !(recovers[id] && tries[id] > 1) {
				return false, errors.New("fake: kill failed")
			}
			st.setState(id, types.RunKilled)
			return true, nil
		}
	}
	t.Run("runs owing their erasure", func(t *testing.T) {
		st := newFakeScheduleStore()
		st.runs = map[uuid.UUID]types.AgentRun{}
		var ids []uuid.UUID
		for i := range 61 {
			id := uuid.New()
			st.runs[id] = types.AgentRun{ID: id, State: types.RunQueued}
			st.marked[id], st.markedAt[id] = true, now.Add(time.Duration(i)*time.Second)
			ids = append(ids, id)
		}
		first, last := ids[0], ids[60]
		failing := map[uuid.UUID]bool{}
		for _, id := range ids[:60] {
			failing[id] = true
		}
		srv := scheduleTestServer(st)
		cancel := killer(st, failing, map[uuid.UUID]bool{first: true})
		for tick := 1; tick <= 2; tick++ {
			reads := st.owingCalls
			sw, _ := testSweep(srv, st, now, nil, true)
			sw.cancel = cancel
			sw.settleErasures(ctx)
			if reads = st.owingCalls - reads; reads > scheduleQueuePages {
				t.Fatalf("tick %d read the runs owing their erasure %d times; the bound is %d", tick, reads, scheduleQueuePages)
			}
		}
		if st.runs[last].State != types.RunKilled || st.runs[first].State != types.RunKilled {
			t.Errorf("after two ticks the last run is %s and the first %s; want both cancelled", st.runs[last].State, st.runs[first].State)
		}
	})
	t.Run("pending cancels", func(t *testing.T) {
		st := newFakeScheduleStore()
		st.runs = map[uuid.UUID]types.AgentRun{}
		var scs []store.RunSchedule
		for i := range 61 {
			sc := st.seed(now.Add(time.Hour+time.Duration(i)*time.Second), false)
			runID, dueAt := uuid.New(), now.Add(-time.Minute)
			sc.LastRunID, sc.LastDueAt, sc.LastOutcome = &runID, &dueAt, scheduleOutcomeCancelPending+scheduleCancelPaused
			st.rows[sc.ID] = sc
			st.runs[runID] = types.AgentRun{ID: runID, State: types.RunQueued}
			scs = append(scs, sc)
		}
		first, last := scs[0], scs[60]
		failing := map[uuid.UUID]bool{}
		for _, sc := range scs[:60] {
			failing[*sc.LastRunID] = true
		}
		srv := scheduleTestServer(st)
		cancel := killer(st, failing, map[uuid.UUID]bool{*first.LastRunID: true})
		for range 2 {
			sw, _ := testSweep(srv, st, now, nil, true)
			sw.cancel = cancel
			sw.retryCancels(ctx)
		}
		want := scheduleOutcomeCancelled + scheduleCancelPaused
		if a, b := st.row(t, last.ID).LastOutcome, st.row(t, first.ID).LastOutcome; a != want || b != want {
			t.Errorf("after two ticks the last pending cancel is %q and the first %q; want both %q", a, b, want)
		}
	})
}

// A missed slot whose owner is no longer live pauses identity_inactive before any replay.
func TestRunScheduleSweep_MissedNotLivePausesBeforeReplay(t *testing.T) {
	t.Setenv(envScheduledRuns, "1")
	now := time.Now()
	st := newFakeScheduleStore()
	sc := st.seed(now.Add(-time.Hour), false)
	sw, creates := testSweep(scheduleTestServer(st), st, now, answers(http.StatusCreated), false)
	if err := sw.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := st.row(t, sc.ID); *creates != 0 || got.PausedAt == nil || got.PausedReason != schedulePausedIdentity {
		t.Errorf("%d creates, schedule %+v; want paused %s and the create never called", *creates, got, schedulePausedIdentity)
	}
}

// booking201 answers a create with one run, as a replay when replayed is set; before runs first.
func booking201(runID uuid.UUID, replayed bool, before func()) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		if before != nil {
			before()
		}
		if replayed {
			w.Header().Set(idempotentReplayedHeader, "true")
		}
		writeJSON(w, http.StatusCreated, map[string]any{"id": runID})
	}
}

// A fresh booking whose schedule is paused, unreadable or gone once the 201 is in is cancelled with that cause, never
// session_revoked, and writes one run.schedule.fire row naming it. A paused or unreadable slot moves on recorded
// cancelled, so no later replay of its key is recorded booked; a gone one has no row to advance and still writes its
// fire row. The failed read of an unreadable one fails the tick's answer.
func TestRunScheduleSweep_CancelledBookingAdvancesWithItsCause(t *testing.T) {
	t.Setenv(envScheduledRuns, "1")
	for _, tc := range []struct {
		reason string
		during func(*fakeScheduleStore, uuid.UUID)
	}{
		{scheduleCancelPaused, func(st *fakeScheduleStore, id uuid.UUID) {
			_, _ = st.PauseRunSchedule(context.Background(), id, schedulePausedByOwner, time.Now())
		}},
		{scheduleCancelUnread, func(st *fakeScheduleStore, _ uuid.UUID) { st.getErr = errors.New("fake: read failed") }},
		{scheduleCancelGone, func(st *fakeScheduleStore, id uuid.UUID) { _, _ = st.DeleteRunSchedule(context.Background(), id) }},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			now := time.Now()
			st := newFakeScheduleStore()
			sc := st.seed(now.Add(time.Minute), false)
			runID := uuid.New()
			srv := scheduleTestServer(st)
			sw, _ := testSweep(srv, st, now, booking201(runID, false, func() { tc.during(st, sc.ID) }), true)
			var cancelled []string
			sw.cancel = func(_ context.Context, id uuid.UUID, reason string) (bool, error) {
				if id == runID {
					cancelled = append(cancelled, reason)
				}
				return true, nil
			}
			// A schedule unread after its booking is a store fault the tick counts, though its run is still cancelled.
			err := sw.run(context.Background())
			if tc.reason == scheduleCancelUnread {
				if err == nil || !strings.Contains(err.Error(), "1 of 1 due schedules met a store or booking fault") {
					t.Errorf("the tick with the schedule unread after its booking answered %v; want its store fault counted", err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			if len(cancelled) != 1 || cancelled[0] != tc.reason {
				t.Errorf("cancel reasons = %v, want [%s]", cancelled, tc.reason)
			}
			fires := 0
			for _, ev := range srv.cfg.Audit.(*recRecorder).snapshot() {
				var data map[string]any
				if ev.Action == "run.schedule.fire" && json.Unmarshal(ev.Data, &data) == nil && data["reason"] == tc.reason {
					fires++
				}
			}
			if fires != 1 {
				t.Errorf("run.schedule.fire rows naming %s = %d, want 1", tc.reason, fires)
			}
			if tc.reason == scheduleCancelGone {
				return
			}
			st.getErr = nil
			got := st.row(t, sc.ID)
			if got.LastOutcome != scheduleOutcomeCancelled+tc.reason || got.LastRunID == nil || *got.LastRunID != runID || got.NextAt.Equal(sc.NextAt) {
				t.Errorf("the schedule after the cancel = %+v; want it past the slot, recorded %s%s", got, scheduleOutcomeCancelled, tc.reason)
			}
		})
	}
}

// fireRowsNaming is the run.schedule.fire rows srv wrote whose reason or cancel_too_late is reason.
func fireRowsNaming(srv *Server, reason string) []map[string]any {
	var out []map[string]any
	for _, ev := range srv.cfg.Audit.(*recRecorder).snapshot() {
		var data map[string]any
		if ev.Action == "run.schedule.fire" && json.Unmarshal(ev.Data, &data) == nil && (data["reason"] == reason || data["cancel_too_late"] == reason) {
			out = append(out, data)
		}
	}
	return out
}

// A fresh booking whose cancel fails is recorded cancel_pending with no fire row, never cancelled while its run may
// still start, and its schedule books nothing while it stays pending, even with its next slot due. The tick after the
// cancel goes through settles it cancelled, paused or not, and writes the slot's one fire row. A gone schedule has no
// row to hold the retry, so its one fire row says the run was not cancelled.
func TestRunScheduleSweep_FailedCancelStaysPendingUntilItStops(t *testing.T) {
	t.Setenv(envScheduledRuns, "1")
	for _, tc := range []struct {
		reason string
		during func(*fakeScheduleStore, uuid.UUID)
	}{
		{scheduleCancelPaused, func(st *fakeScheduleStore, id uuid.UUID) {
			_, _ = st.PauseRunSchedule(context.Background(), id, schedulePausedByOwner, time.Now())
		}},
		{scheduleCancelUnread, func(st *fakeScheduleStore, _ uuid.UUID) { st.getErr = errors.New("fake: read failed") }},
		{scheduleCancelGone, func(st *fakeScheduleStore, id uuid.UUID) { _, _ = st.DeleteRunSchedule(context.Background(), id) }},
	} {
		t.Run(tc.reason, func(t *testing.T) {
			now := time.Now()
			st := newFakeScheduleStore()
			sc := st.seed(now.Add(time.Minute), false)
			runID := uuid.New()
			srv := scheduleTestServer(st)
			creates, fail := 0, true
			tick := func(at time.Time) error { // each tick a sweep of its own, as RunScheduleSweep makes one
				sw, _ := testSweep(srv, st, at, func(w http.ResponseWriter, r *http.Request) {
					creates++
					booking201(runID, false, func() { tc.during(st, sc.ID) })(w, r)
				}, true)
				sw.cancel = func(context.Context, uuid.UUID, string) (bool, error) {
					if fail {
						return false, errors.New("fake: kill failed")
					}
					return true, nil
				}
				return sw.run(context.Background())
			}
			if err := tick(now); err == nil || !strings.Contains(err.Error(), "1 booked runs not erased or cancelled") {
				t.Fatalf("the tick with a failed cancel answered %v; want it counted", err)
			}
			st.getErr = nil
			if tc.reason == scheduleCancelGone {
				if rows := fireRowsNaming(srv, tc.reason); len(rows) != 1 || rows[0]["cancelled"] != false {
					t.Errorf("fire rows naming %s = %v; want one with cancelled false", tc.reason, rows)
				}
				return
			}
			got := st.row(t, sc.ID)
			if got.LastOutcome != scheduleOutcomeCancelPending+tc.reason || got.LastRunID == nil || *got.LastRunID != runID {
				t.Errorf("the schedule after a failed cancel = %+v; want it recorded %s%s for its run", got, scheduleOutcomeCancelPending, tc.reason)
			}
			if rows := fireRowsNaming(srv, tc.reason); len(rows) != 0 {
				t.Errorf("fire rows naming %s after a failed cancel = %v; want none", tc.reason, rows)
			}

			if err := tick(got.NextAt.Add(-time.Minute)); err == nil { // the next slot is due
				t.Fatal("a tick while the cancel still fails answered clean")
			}
			if again := st.row(t, sc.ID); creates != 1 || again.LastOutcome != got.LastOutcome || !again.NextAt.Equal(got.NextAt) {
				t.Errorf("a tick while the cancel still fails: %d creates, schedule %+v; want no new booking, still pending", creates, again)
			}

			fail = false
			if err := tick(now); err != nil {
				t.Fatal(err)
			}
			if got := st.row(t, sc.ID); got.LastOutcome != scheduleOutcomeCancelled+tc.reason {
				t.Errorf("the schedule after the cancel went through = %+v; want it recorded %s%s", got, scheduleOutcomeCancelled, tc.reason)
			}
			if rows := fireRowsNaming(srv, tc.reason); len(rows) != 1 || rows[0]["run_id"] != runID.String() {
				t.Errorf("fire rows naming %s after the cancel went through = %v; want one for run %s", tc.reason, rows, runID)
			}
		})
	}
}

// A fresh booking whose schedule is gone, and whose blank or cancel fails once, stays QUEUED and marked, so no
// promotion takes it, and a new Server over the same store blanks it, clears its create answer and cancels it on its
// first tick. A failed blank holds the cancel. A marked run another path killed before that tick still has its text
// blanked and its answer cleared. This test must fail if the sweep's pass over marked runs (settleErasures) is
// removed, if that pass lists only QUEUED runs, or if a failed blank no longer holds the cancel.
func TestRunScheduleSweep_GoneBookingErasureOutlivesAFailedStep(t *testing.T) {
	t.Setenv(envScheduledRuns, "1")
	for _, tc := range []struct {
		name                       string
		blankFails, cancel, killed bool
	}{
		{"blank fails once", true, false, false},
		{"cancel fails once", false, true, false},
		{"killed before the retry", true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			st := newFakeScheduleStore()
			sc := st.seed(now.Add(time.Minute), false)
			runID := uuid.New()
			st.runs = map[uuid.UUID]types.AgentRun{runID: {ID: runID, State: types.RunQueued}}
			if tc.blankFails {
				st.blankErrs = 1
			}
			sw, _ := testSweep(scheduleTestServer(st), st, now, booking201(runID, false, func() {
				_, _ = st.DeleteRunSchedule(context.Background(), sc.ID)
			}), true)
			var cancels []string
			sw.cancel = func(_ context.Context, id uuid.UUID, reason string) (bool, error) {
				cancels = append(cancels, reason)
				return false, errors.New("fake: kill failed")
			}
			if err := sw.run(context.Background()); err == nil || !strings.Contains(err.Error(), "1 booked runs not erased or cancelled") {
				t.Fatalf("the tick with a failed erasure step answered %v; want it counted", err)
			}
			if !st.marked[runID] || st.runs[runID].State != types.RunQueued {
				t.Fatalf("after the failed step the run is %s, marked %v; want QUEUED and marked", st.runs[runID].State, st.marked[runID])
			}
			if tc.blankFails && len(cancels) != 0 {
				t.Errorf("a failed blank was followed by cancels %v; want the cancel held until the blank is done", cancels)
			}
			if tc.cancel && (len(cancels) != 1 || cancels[0] != scheduleCancelGone) {
				t.Errorf("cancels = %v, want [%s]", cancels, scheduleCancelGone)
			}
			if tc.killed {
				st.setState(runID, types.RunKilled) // the owner's kill, a queue expiry or a pool removal
			}

			blanksBefore := len(st.blanked)
			restarted := scheduleTestServer(st)
			sw2, creates := testSweep(restarted, st, now, nil, true)
			var retried []string
			sw2.cancel = func(_ context.Context, id uuid.UUID, reason string) (bool, error) {
				retried = append(retried, reason)
				st.setState(id, types.RunKilled)
				return true, nil
			}
			sw2.settleErasures(context.Background())
			if err := sw2.run(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(st.blanked) != blanksBefore+1 || st.blanked[len(st.blanked)-1] != runID || !slices.Contains(st.cleared, runID) {
				t.Errorf("after a restart blanks %v (was %d), cleared answers %v; want run %s blanked again and its answer cleared",
					st.blanked, blanksBefore, st.cleared, runID)
			}
			if len(retried) != 1 || retried[0] != scheduleCancelErased || st.runs[runID].State != types.RunKilled || *creates != 0 {
				t.Errorf("after a restart cancels %v, run %s, creates %d; want one %s cancel, KILLED, no booking",
					retried, st.runs[runID].State, *creates, scheduleCancelErased)
			}
			if again, _ := st.RunsOwingErasure(context.Background(), time.Time{}, uuid.Nil, 1); len(again) != 0 {
				t.Errorf("runs still owing their erasure after it settled: %v", again)
			}
		})
	}
}

// A run read that fails claims no kill and answers its error, so the sweep tries again; a run that is gone is
// stopped.
func TestCancelBookedRun_FailedReadClaimsNoKill(t *testing.T) {
	st := newFakeScheduleStore()
	st.getRunErr = errors.New("fake: postgres is down")
	srv := scheduleTestServer(st)
	if stopped, err := srv.cancelBookedRun(context.Background(), uuid.New(), scheduleCancelPaused); stopped || err == nil || st.kills != 0 {
		t.Errorf("a failed run read = %v, %v after %d kill claims; want false, its error, no claim", stopped, err, st.kills)
	}
	st.getRunErr = nil
	if stopped, err := srv.cancelBookedRun(context.Background(), uuid.New(), scheduleCancelPaused); !stopped || err != nil || st.kills != 0 {
		t.Errorf("a gone run = %v, %v after %d kill claims; want true, nil, no claim", stopped, err, st.kills)
	}
}

// A run that started before its booking's cancel (a terminal run with AdmittedAt set) is not stopped and claims no
// kill; the sweep records the slot booked, with one success fire row naming the cancel as too late.
func TestRunScheduleSweep_CancelAfterTheStartIsRecordedBooked(t *testing.T) {
	t.Setenv(envScheduledRuns, "1")
	now := time.Now()
	admitted := now.Add(-time.Minute)
	st := newFakeScheduleStore()
	sc := st.seed(now.Add(time.Minute), false)
	runID := uuid.New()
	st.runs = map[uuid.UUID]types.AgentRun{runID: {ID: runID, State: types.RunCompleted, AdmittedAt: &admitted}}
	srv := scheduleTestServer(st)
	if stopped, err := srv.cancelBookedRun(context.Background(), runID, scheduleCancelPaused); stopped || err != nil || st.kills != 0 {
		t.Fatalf("a started run's cancel = %v, %v after %d kill claims; want false, nil, no claim", stopped, err, st.kills)
	}
	sw, _ := testSweep(srv, st, now, booking201(runID, false, func() {
		_, _ = st.PauseRunSchedule(context.Background(), sc.ID, schedulePausedByOwner, time.Now())
	}), true)
	sw.cancel = srv.cancelBookedRun
	if err := sw.run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := st.row(t, sc.ID); got.LastOutcome != scheduleOutcomeBooked || got.LastRunID == nil || *got.LastRunID != runID || got.NextAt.Equal(sc.NextAt) {
		t.Errorf("the schedule after a cancel that came too late = %+v; want it past the slot, recorded %s", got, scheduleOutcomeBooked)
	}
	var fires []types.AuditEvent
	for _, ev := range srv.cfg.Audit.(*recRecorder).snapshot() {
		if ev.Action == "run.schedule.fire" {
			fires = append(fires, ev)
		}
	}
	if rows := fireRowsNaming(srv, scheduleCancelPaused); len(fires) != 1 || fires[0].Outcome != "success" || len(rows) != 1 ||
		rows[0]["cancel_too_late"] != scheduleCancelPaused || rows[0]["run_id"] != runID.String() || rows[0]["reason"] != nil {
		t.Errorf("fire rows = %d (%v); want one success row with cancel_too_late %s for run %s", len(fires), rows, scheduleCancelPaused, runID)
	}
	if st.kills != 0 {
		t.Errorf("kill claims = %d, want none for a run that started", st.kills)
	}
}

// A kill that loses its claim reads the run once more: one that the race left stopped (killed before it started) is
// stopped, after the one claim.
func TestCancelBookedRun_LostClaimReadsTheRunAgain(t *testing.T) {
	st := newFakeScheduleStore()
	runID := uuid.New()
	st.runs = map[uuid.UUID]types.AgentRun{runID: {ID: runID, State: types.RunQueued}}
	st.onKill = func(id uuid.UUID) { st.runs[id] = types.AgentRun{ID: id, State: types.RunKilled} }
	srv := scheduleTestServer(st)
	if stopped, err := srv.cancelBookedRun(context.Background(), runID, scheduleCancelPaused); !stopped || err != nil || st.kills != 1 {
		t.Errorf("a lost claim on a run the race stopped = %v, %v after %d kill claims; want true, nil, one claim", stopped, err, st.kills)
	}
}

// A replayed 201 re-reads its run: one that ended before it started (killed while it waited) is recorded
// cancelled:run_ended, never booked; one still waiting is recorded booked.
func TestRunScheduleSweep_ReplayedEndedRunIsNotBooked(t *testing.T) {
	t.Setenv(envScheduledRuns, "1")
	admitted := time.Now().Add(-time.Minute)
	for _, tc := range []struct {
		name string
		run  *types.AgentRun
		want string
	}{
		{"killed while it waited", &types.AgentRun{State: types.RunKilled}, scheduleOutcomeCancelled + scheduleRunEnded},
		{"gone", nil, scheduleOutcomeCancelled + scheduleRunEnded},
		{"still waiting", &types.AgentRun{State: types.RunQueued}, scheduleOutcomeBooked},
		{"started and ended", &types.AgentRun{State: types.RunCompleted, AdmittedAt: &admitted}, scheduleOutcomeBooked},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			st := newFakeScheduleStore()
			sc := st.seed(now.Add(time.Minute), false)
			runID := uuid.New()
			st.runs = map[uuid.UUID]types.AgentRun{}
			if tc.run != nil {
				st.runs[runID] = *tc.run
			}
			sw, _ := testSweep(scheduleTestServer(st), st, now, booking201(runID, true, nil), true)
			if err := sw.run(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := st.row(t, sc.ID); got.LastOutcome != tc.want || got.NextAt.Equal(sc.NextAt) {
				t.Errorf("the schedule after the replay = %+v; want it past the slot, recorded %s", got, tc.want)
			}
		})
	}
}

// Two sweeps over one due slot (an overlapping leader, or every replica sweeping) book it under one key, and only
// the sweep whose advance wins writes the slot's run.schedule.fire row: one row, whether the slot was booked or
// skipped. The second sweep's whole turn runs inside the first one's create.
func TestRunScheduleSweep_TwoSweepsWriteOneFireRow(t *testing.T) {
	t.Setenv(envScheduledRuns, "1")
	for _, tc := range []struct {
		name    string
		code    int
		outcome string
	}{
		{"booked", http.StatusCreated, scheduleOutcomeBooked},
		{"skipped", http.StatusUnprocessableEntity, scheduleOutcomeSkippedPrefix + reasonScheduledRunsUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := time.Now()
			st := newFakeScheduleStore()
			sc := st.seed(now.Add(time.Minute), false)
			runID := uuid.New()
			st.runs = map[uuid.UUID]types.AgentRun{runID: {State: types.RunQueued}}
			srv := scheduleTestServer(st)
			answer := func(replayed bool) http.HandlerFunc {
				if tc.code == http.StatusCreated {
					return booking201(runID, replayed, nil)
				}
				return answers(tc.code)
			}
			second, _ := testSweep(srv, st, now, answer(false), true)
			first, _ := testSweep(srv, st, now, func(w http.ResponseWriter, r *http.Request) {
				if err := second.run(context.Background()); err != nil {
					t.Error(err)
				}
				answer(true)(w, r)
			}, true)
			if err := first.run(context.Background()); err != nil {
				t.Fatal(err)
			}
			fires := 0
			for _, ev := range srv.cfg.Audit.(*recRecorder).snapshot() {
				if ev.Action == "run.schedule.fire" {
					fires++
				}
			}
			if fires != 1 {
				t.Errorf("run.schedule.fire rows = %d, want 1", fires)
			}
			if got := st.row(t, sc.ID); got.LastOutcome != tc.outcome || !got.NextAt.Equal(sc.NextAt.Truncate(time.Minute).Add(24*time.Hour)) {
				t.Errorf("the schedule after both sweeps = %+v; want one slot on, recorded %s", got, tc.outcome)
			}
		})
	}
}

// A booking acts with the email of the owner's latest sign-in, not the one stored at create, since the start
// derives role and user type from it; a sign-in record with no email keeps the stored one.
func TestRunScheduleSweep_BookingTakesTheLiveEmail(t *testing.T) {
	t.Setenv(envScheduledRuns, "1")
	for _, tc := range []struct{ signedIn, want string }{
		{"renamed@corp.example", "renamed@corp.example"},
		{"", "person@corp.example"},
	} {
		now := time.Now()
		st := newFakeScheduleStore()
		sc := st.seed(now.Add(time.Minute), false)
		sc.Authority = mustJSON(queueAuthority{Sub: "sub-person", Email: "person@corp.example", Groups: []string{}})
		st.rows[sc.ID] = sc
		st.groups.Email = tc.signedIn
		var got string
		sw, creates := testSweep(scheduleTestServer(st), st, now, func(w http.ResponseWriter, r *http.Request) {
			got = oidcEmailFromContext(r.Context())
			answers(http.StatusUnprocessableEntity)(w, r)
		}, true)
		if err := sw.run(context.Background()); err != nil {
			t.Fatal(err)
		}
		if *creates != 1 || got != tc.want {
			t.Errorf("sign-in email %q: the booking acted as %q (%d creates); want %q", tc.signedIn, got, *creates, tc.want)
		}
	}
}

// A due row whose rule or authority cannot be read is paused refused:unreadable with a run.schedule.pause row,
// books nothing, and leaves the due list, so it cannot starve the schedules behind it.
func TestRunScheduleSweep_UnreadableRowPauses(t *testing.T) {
	t.Setenv(envScheduledRuns, "1")
	for name, spoil := range map[string]func(*store.RunSchedule){
		"rule":      func(sc *store.RunSchedule) { sc.TimeZone = "Nowhere/Unknown" },
		"authority": func(sc *store.RunSchedule) { sc.Authority = json.RawMessage(`"not an authority"`) },
	} {
		t.Run(name, func(t *testing.T) {
			now := time.Now()
			st := newFakeScheduleStore()
			sc := st.seed(now.Add(time.Minute), false)
			spoil(&sc)
			st.rows[sc.ID] = sc
			srv := scheduleTestServer(st)
			sw, creates := testSweep(srv, st, now, answers(http.StatusUnprocessableEntity), true)
			if err := sw.run(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got := st.row(t, sc.ID); got.PausedAt == nil || got.PausedReason != schedulePausedUnreadable || *creates != 0 {
				t.Errorf("after the tick the schedule is %+v with %d creates; want it paused %s, nothing booked", got, *creates, schedulePausedUnreadable)
			}
			pauses := 0
			for _, ev := range srv.cfg.Audit.(*recRecorder).snapshot() {
				if ev.Action == "run.schedule.pause" && strings.Contains(string(ev.Data), schedulePausedUnreadable) {
					pauses++
				}
			}
			if pauses != 1 {
				t.Errorf("run.schedule.pause rows naming %s = %d, want 1", schedulePausedUnreadable, pauses)
			}
			if due, _ := st.DueRunSchedules(context.Background(), now.Add(time.Hour), time.Time{}, uuid.Nil, 50); len(due) != 0 {
				t.Errorf("due after the pause = %d, want 0", len(due))
			}
		})
	}
}

// Each arm of scheduleOwnerAuthority refuses on its own: a person's session carrying only that one marker is a
// 422 run_schedule_owner_unsupported, while the same session without it keeps a schedule. Removing any one arm
// fails its case.
func TestScheduleOwnerAuthority_EachArmRefusesAlone(t *testing.T) {
	person := func() context.Context { return memberCtxFor("sub-person") }
	for name, ctx := range map[string]context.Context{
		"delegate":             audit.WithDelegation(person(), types.DelegationVia{Delegate: uuid.New(), Grant: uuid.New()}),
		"device":               context.WithValue(person(), deviceCtxKey{}, types.Device{ID: uuid.New()}),
		"break glass":          context.WithValue(person(), breakGlassKey{}, "outage"),
		"binding":              withLaunchBinding(person(), uuid.New()),
		"workload":             withLaunchWorkload(person(), store.Workload{Owner: "sub-person", Name: "nightly"}),
		"portal person launch": memberCtxFor(types.PortalPersonPrefix + uuid.NewString()),
	} {
		w := httptest.NewRecorder()
		if _, ok := scheduleOwnerAuthority(w, scheduleRequest(ctx, http.MethodPost, "/api/v1/run-schedules", "", "")); ok ||
			w.Code != http.StatusUnprocessableEntity || errorReason(w) != reasonRunScheduleOwnerUnsupported {
			t.Errorf("%s: owner authority = %v, %d %s; want refused 422 %s", name, ok, w.Code, w.Body, reasonRunScheduleOwnerUnsupported)
		}
	}
	w := httptest.NewRecorder()
	if a, ok := scheduleOwnerAuthority(w, scheduleRequest(person(), http.MethodPost, "/api/v1/run-schedules", "", "")); !ok || a.Sub != "sub-person" {
		t.Errorf("a plain person's session = %+v, %v (%d %s); want it kept", a, ok, w.Code, w.Body)
	}
}

// A cancel left pending is still retried and recorded once WARDYN_SCHEDULED_RUNS is off: the switch governs new
// bookings only, so a failed cancel stays pending while the store is down and settles, with its one fire row, when
// the store answers, with the switch off throughout.
func TestRunScheduleSweep_OffStillSettlesAPendingCancel(t *testing.T) {
	t.Setenv(envScheduledRuns, "")
	st := newFakeScheduleStore()
	sc := st.seed(time.Now().Add(time.Hour), false)
	runID, due := uuid.New(), time.Now().Add(-time.Minute)
	sc.LastRunID, sc.LastDueAt, sc.LastOutcome = &runID, &due, scheduleOutcomeCancelPending+scheduleCancelPaused
	st.rows[sc.ID] = sc
	srv := scheduleTestServer(st)

	st.getRunErr = errors.New("fake: run read failed")
	if err := srv.RunScheduleSweep(context.Background()); err == nil || !strings.Contains(err.Error(), "1 booked runs not erased or cancelled") {
		t.Fatalf("a tick with the switch off and a cancel that fails answered %v; want it counted", err)
	}
	if got := st.row(t, sc.ID); got.LastOutcome != scheduleOutcomeCancelPending+scheduleCancelPaused {
		t.Errorf("the schedule while the cancel still fails = %q; want it still pending", got.LastOutcome)
	}
	if rows := fireRowsNaming(srv, scheduleCancelPaused); len(rows) != 0 {
		t.Errorf("fire rows while the cancel still fails = %v; want none", rows)
	}

	st.getRunErr = nil // the run is gone: stopped
	for range 2 {      // a second tick finds nothing pending and writes no second row
		if err := srv.RunScheduleSweep(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if got := st.row(t, sc.ID); got.LastOutcome != scheduleOutcomeCancelled+scheduleCancelPaused {
		t.Errorf("the schedule after the store recovered = %q; want %s%s", got.LastOutcome, scheduleOutcomeCancelled, scheduleCancelPaused)
	}
	if rows := fireRowsNaming(srv, scheduleCancelPaused); len(rows) != 1 || rows[0]["run_id"] != runID.String() {
		t.Errorf("fire rows after the store recovered = %v; want one for run %s", rows, runID)
	}
	if st.dueCalls != 0 {
		t.Errorf("the sweep with the switch off read due schedules %d times", st.dueCalls)
	}
}

// The admin list's stable read (?order=id) walks past one page of schedules by an id cursor and says so with
// X-Wardyn-Truncated until the last page: 450 schedules of several owners are each read exactly once, even though the
// sweep advances a schedule's next_at between two page fetches, which the soonest-first order cannot survive.
func TestRunScheduleList_AdminStableReadSurvivesAdvances(t *testing.T) {
	st := newFakeScheduleStore()
	base := time.Now().Add(time.Hour)
	want := map[uuid.UUID]bool{}
	for i := range 450 {
		sc := st.seed(base.Add(time.Duration(i)*time.Minute), false)
		sc.Owner = "sub-" + strconv.Itoa(i%3)
		st.rows[sc.ID] = sc
		want[sc.ID] = true
	}
	srv := scheduleTestServer(st)
	ctx := operatorCtx("sub-admin", "admin@corp.example", oidc.RoleAdmin)
	seen := map[uuid.UUID]int{}
	pages, cursor := 0, ""
	for {
		w := httptest.NewRecorder()
		srv.handleListRunSchedules(w, scheduleRequest(ctx, http.MethodGet, "/api/v1/run-schedules?view=admin&order=id&limit=200&cursor="+cursor, "", ""))
		if w.Code != http.StatusOK {
			t.Fatalf("list after %q = %d %s", cursor, w.Code, w.Body)
		}
		var got []runScheduleView
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatal(err)
		}
		pages++
		for _, v := range got {
			seen[v.ID]++
		}
		if w.Header().Get("X-Wardyn-Truncated") != "true" {
			break
		}
		cursor = got[len(got)-1].ID.String()
		// The sweep books each schedule due and moves its next_at on, between two fetches: every schedule of the first
		// page jumps a day ahead, past the rest, which a next_at order would then repeat or skip.
		for _, v := range got {
			sc := st.rows[v.ID]
			sc.NextAt = sc.NextAt.Add(24 * time.Hour)
			st.rows[v.ID] = sc
		}
	}
	if len(seen) != 450 || pages != 3 {
		t.Errorf("the stable read found %d schedules in %d pages; want 450 in 3", len(seen), pages)
	}
	for id, n := range seen {
		if !want[id] || n != 1 {
			t.Errorf("schedule %s read %d times, want once", id, n)
		}
	}
}

// The soonest-first read pages by offset, and the stable read refuses an order it does not know, a cursor outside
// order=id and a cursor that is not an id.
func TestRunScheduleList_OrderAndCursorValidated(t *testing.T) {
	st := newFakeScheduleStore()
	st.seed(time.Now().Add(time.Hour), false)
	srv := scheduleTestServer(st)
	ctx := operatorCtx("sub-admin", "admin@corp.example", oidc.RoleAdmin)
	for query, want := range map[string]int{
		"?view=admin":          http.StatusOK,
		"?view=admin&order=id": http.StatusOK,
		"?view=admin&order=id&cursor=" + uuid.NewString(): http.StatusOK,
		"?view=admin&order=next_at":                       http.StatusBadRequest,
		"?view=admin&cursor=" + uuid.NewString():          http.StatusBadRequest,
		"?view=admin&order=id&cursor=nope":                http.StatusBadRequest,
	} {
		w := httptest.NewRecorder()
		srv.handleListRunSchedules(w, scheduleRequest(ctx, http.MethodGet, "/api/v1/run-schedules"+query, "", ""))
		if w.Code != want {
			t.Errorf("GET /run-schedules%s = %d, want %d", query, w.Code, want)
		}
	}
}
