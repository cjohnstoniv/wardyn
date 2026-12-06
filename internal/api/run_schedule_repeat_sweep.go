// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/keysetwalk"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The repeating schedules' sweep (run_schedule_repeat.go): one tick books each schedule due within the booking lead.

// RunScheduleSweep books the repeating schedules due within the booking lead, on the sweeper leader every 30 seconds,
// each queue within its bound (scheduleSweepBatch, scheduleQueuePages). It first settles the erasures runs still owe
// (settleErasures), whatever WARDYN_SCHEDULED_RUNS says: the switch governs new bookings only. Off, it also retries the
// cancels left pending (retryCancels), then starts nothing and pauses nothing. It returns an error when a due read
// fails, and when a schedule's turn, an erasure or a cancel meets a store or kill fault, after every other due
// schedule has had its turn (report).
func (s *Server) RunScheduleSweep(ctx context.Context) error {
	st, ok := s.cfg.Store.(runScheduleStore)
	if !ok {
		return nil
	}
	sw := s.newScheduleSweep(st)
	sw.settleErasures(ctx)
	if !envEnabled(envScheduledRuns) {
		sw.retryCancels(ctx)
		return sw.report(ctx, 0, 0, 0, nil) // a cancel or an erasure that failed still fails the tick, switch or no switch
	}
	return sw.run(ctx)
}

// scheduleSweep is one tick. create, live and cancel are the server's own (handleCreateRunRoute,
// queueOwnerLive, cancelBookedRun); a test replaces them.
type scheduleSweep struct {
	s      *Server
	st     runScheduleStore
	now    time.Time
	create http.HandlerFunc
	live   func(context.Context, queueAuthority, time.Time) (bool, error)
	cancel func(context.Context, uuid.UUID, string) (bool, error)
	// faults is every schedule whose turn met a store or booking fault, so its slot waits for the next tick (a booking
	// whose schedule was unread after it stays held); the value is whether that slot is already past its time.
	// runFaults is every run whose erasure, erasure mark read or cancel failed, to be tried again, and readFaults the list
	// reads (owed erasures, pending cancels, held bookings of paused schedules) that failed. The tick's result
	// reports all three (report).
	faults     map[uuid.UUID]bool
	runFaults  map[uuid.UUID]bool
	readFaults int
}

func (s *Server) newScheduleSweep(st runScheduleStore) *scheduleSweep {
	return &scheduleSweep{s: s, st: st, now: s.cfg.Now(), create: s.handleCreateRunRoute, live: s.queueOwnerLive, cancel: s.cancelBookedRun,
		faults: map[uuid.UUID]bool{}, runFaults: map[uuid.UUID]bool{}}
}

// fault records that sc's turn could not finish because the store or the create path failed, not because the
// schedule or its owner is in the way.
func (sw *scheduleSweep) fault(sc store.RunSchedule) {
	sw.faults[sc.ID] = sc.NextAt.Before(sw.now)
}

// faultRun records a booked run whose erasure or cancel failed and will be tried again.
func (sw *scheduleSweep) faultRun(runID uuid.UUID) { sw.runFaults[runID] = true }

// scheduleTick is what one schedule's turn in a tick came to, for the tick's log line.
type scheduleTick int

const (
	scheduleTickNone scheduleTick = iota
	scheduleTickBooked
	scheduleTickMissed
)

// scheduleKey is a schedule's place in the due list's and the pending cancels' (next_at, id) order.
func scheduleKey(sc store.RunSchedule) keysetwalk.Key {
	return keysetwalk.Key{At: sc.NextAt, ID: sc.ID}
}

// run books the due list in two lanes (keysetwalk.Walk, with the bounds at scheduleSweepBatch): the forward lane reads
// on from where the last tick left it, and the retry lane reads again the schedules behind that position that are still
// due (a fault, a key in flight), so neither kind holds the other back. The tick's first read also takes the schedules
// made or resumed within scheduleFreshWindow that sort behind the position, so a first start soon after a create or a
// resume never waits behind the retries.
func (sw *scheduleSweep) run(ctx context.Context) error {
	sw.retryCancels(ctx)
	sw.settlePausedHolds(ctx)
	before, since := sw.now.Add(scheduleFireLead), sw.now.Add(-scheduleFreshWindow)
	var missed, booked, seen int
	err := keysetwalk.Walk(ctx, &sw.s.scheduleLanes.due, scheduleSweepBatches, scheduleRetryPages, scheduleSweepBatch,
		func(ctx context.Context, after keysetwalk.Key, limit int) ([]store.RunSchedule, error) {
			return sw.st.DueRunSchedules(ctx, before, after.At, after.ID, limit)
		},
		func(ctx context.Context, after keysetwalk.Key, limit int) ([]store.RunSchedule, error) {
			return sw.st.DueRunSchedulesWithFresh(ctx, before, after.At, after.ID, since, limit)
		}, scheduleKey,
		func(sc store.RunSchedule) {
			seen++
			switch sw.one(ctx, sc) {
			case scheduleTickBooked:
				booked++
			case scheduleTickMissed:
				missed++
			}
		})
	return sw.report(ctx, seen, booked, missed, err)
}

// report is the tick's answer: nil when nothing faulted, else an error counting the schedules whose turn met a fault
// and how many of them were already past their time, the runs whose erasure or cancel failed, the list reads that
// failed and the slots missed, wrapped around readErr (a due read that failed) when there is one. It logs the same.
func (sw *scheduleSweep) report(ctx context.Context, seen, booked, missed int, readErr error) error {
	if missed > 0 {
		slog.WarnContext(ctx, "wardynd: scheduled starts missed", slog.Int("missed", missed), slog.Int("booked", booked))
	}
	var parts []string
	if n := len(sw.faults); n > 0 {
		overdue := 0
		for _, past := range sw.faults {
			if past {
				overdue++
			}
		}
		slog.ErrorContext(ctx, "wardynd: scheduled starts could not advance", slog.Int("faulted", n), slog.Int("overdue", overdue), slog.Int("booked", booked))
		parts = append(parts, fmt.Sprintf("%d of %d due schedules met a store or booking fault (%d already overdue), %d booked", n, seen, overdue, booked))
	}
	if n := len(sw.runFaults); n > 0 {
		slog.ErrorContext(ctx, "wardynd: booked runs not erased or cancelled", slog.Int("runs", n))
		parts = append(parts, fmt.Sprintf("%d booked runs not erased or cancelled", n))
	}
	if sw.readFaults > 0 {
		parts = append(parts, fmt.Sprintf("%d list reads failed", sw.readFaults))
	}
	if len(parts) == 0 && readErr == nil {
		return nil
	}
	if missed > 0 {
		parts = append(parts, fmt.Sprintf("%d slots missed", missed))
	}
	summary := strings.Join(parts, "; ")
	if readErr != nil {
		if summary == "" {
			return readErr
		}
		return fmt.Errorf("%w; run schedule sweep so far: %s", readErr, summary)
	}
	return fmt.Errorf("run schedule sweep: %s", summary)
}

// one is a due schedule's turn: the owner's standing, with their groups and email from the latest sign-in; then a
// booking held on the row is settled (holdBooking), or a schedule whose owner may not book is paused (pauseOwner), or
// a missed slot or a fresh booking, then the booking's outcome.
func (sw *scheduleSweep) one(ctx context.Context, sc store.RunSchedule) scheduleTick {
	if strings.HasPrefix(sc.LastOutcome, scheduleOutcomeCancelPending) {
		return scheduleTickNone // its last booking may still start: never book over a cancel still being retried
	}
	// A row it cannot read pauses, so it never stays at the head of the due list starving every other schedule.
	rule, err := scheduleRuleOf(sc)
	if err != nil {
		slog.WarnContext(ctx, "wardynd: run schedule rule unreadable", slog.String("schedule", sc.ID.String()), slog.Any("err", err))
		sw.pause(ctx, sc, schedulePausedUnreadable)
		return scheduleTickNone
	}
	var a queueAuthority
	if err := json.Unmarshal(sc.Authority, &a); err != nil {
		slog.WarnContext(ctx, "wardynd: run schedule authority unreadable", slog.String("schedule", sc.ID.String()), slog.Any("err", err))
		sw.pause(ctx, sc, schedulePausedUnreadable)
		return scheduleTickNone
	}
	a, reason, ok := sw.standing(ctx, sc, a)
	switch {
	case !ok:
		return scheduleTickNone // a held booking stays held, for a later tick
	case scheduleBookingHeld(sc):
		return sw.settle(ctx, sc, rule, a, *sc.LastRunID, true, nil, reason) // never booked again
	case reason != "":
		return sw.pauseOwner(ctx, sc, rule, a, reason)
	}

	if sc.NextAt.Before(sw.now) {
		return sw.missed(ctx, sc, rule, a)
	}
	if !sw.unmoved(ctx, sc) {
		return scheduleTickNone // deleted, paused or moved since the due read, or unread: book nothing
	}
	code, hdr, body := sw.book(ctx, sc, a)
	return sw.outcome(ctx, sc, rule, a, code, hdr, body)
}

// unmoved reports whether sc is still active and due at the slot the due read saw. A schedule that is gone, paused
// or moved is not; one that could not be read is not either, and is a fault.
func (sw *scheduleSweep) unmoved(ctx context.Context, sc store.RunSchedule) bool {
	cur, err := sw.st.GetRunSchedule(ctx, sc.ID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		sw.fault(sc)
	}
	return err == nil && cur.PausedAt == nil && cur.NextAt.Equal(sc.NextAt)
}

// standing is why sc's owner may not book now: identity_inactive when they may no longer act; owner_idle when they
// have not signed in through SSO for scheduleOwnerIdle, or have no group record; groups_changed when they gained a
// group since the create or resume; "" when they may book, with a narrowed to their groups and email from the latest
// sign-in. ok is false when a read failed, which books nothing and pauses nothing: the next tick asks again.
func (sw *scheduleSweep) standing(ctx context.Context, sc store.RunSchedule, a queueAuthority) (_ queueAuthority, reason string, ok bool) {
	live, err := sw.live(ctx, a, sc.AuthorityAt)
	if err != nil {
		sw.fault(sc)
		return a, "", false
	}
	if !live {
		return a, schedulePausedIdentity, true
	}
	at, found, err := sw.st.ScheduleOwnerSignedInAt(ctx, a.Sub)
	if err != nil {
		sw.fault(sc)
		return a, "", false
	}
	if !found || at.Before(sw.now.Add(-scheduleOwnerIdle)) {
		return a, schedulePausedOwnerIdle, true
	}
	rec, err := sw.st.GetPrincipalGroups(ctx, a.Sub, "")
	switch {
	case errors.Is(err, store.ErrNotFound):
		return a, schedulePausedOwnerIdle, true
	case err != nil:
		sw.fault(sc)
		return a, "", false // never narrow against a record that was not read
	}
	kept, truncated, gained := narrowScheduleGroups(a.Groups, a.GroupsTruncated, rec)
	if gained {
		return a, schedulePausedGroupsChanged, true
	}
	a.Groups, a.GroupsTruncated = kept, truncated
	if rec.Email != "" {
		a.Email = rec.Email // the booked run's start derives role and user type from it, so it is the live one
	}
	return a, "", true
}

// pauseOwner pauses sc for reason, a cause in its owner's standing. When its slot's key already made a run that the
// schedule does not record (a write after the booking failed), that booking is settled as a held one is, and the pause
// written with its record (settle): a pause alone would take the schedule out of the due list and strand it. A key
// that cannot be read pauses nothing, for the next tick.
func (sw *scheduleSweep) pauseOwner(ctx context.Context, sc store.RunSchedule, rule scheduleRule, a queueAuthority, reason string) scheduleTick {
	runID, found, err := sw.slotBooking(ctx, sc, a)
	switch {
	case err != nil:
		slog.WarnContext(ctx, "wardynd: run schedule slot key unread", slog.String("schedule", sc.ID.String()), slog.Any("err", err))
		sw.fault(sc)
		return scheduleTickNone
	case found:
		return sw.settle(ctx, sc, rule, a, runID, true, nil, reason)
	}
	sw.pause(ctx, sc, reason)
	return scheduleTickNone
}

// slotBooking is the run sc's slot key made, if it made one: the key's scope is the one the create path holds the
// booking's request in (runCreateKeyIDOf).
func (sw *scheduleSweep) slotBooking(ctx context.Context, sc store.RunSchedule, a queueAuthority) (uuid.UUID, bool, error) {
	r, err := sw.bookingRequest(ctx, sc, a, nil)
	if err != nil {
		return uuid.Nil, false, err
	}
	return sw.st.BoundRunCreateKey(ctx, runCreateKeyIDOf(r, r.Header.Get(idempotencyKeyHeader)))
}

// missed handles a slot whose time passed unbooked. Within the create's key window its booking is replayed once
// under the same key, so a run booked before a lost advance is recorded, never skipped. An in-flight key or a
// server fault leaves it for the next tick; anything else records the slot missed.
func (sw *scheduleSweep) missed(ctx context.Context, sc store.RunSchedule, rule scheduleRule, a queueAuthority) scheduleTick {
	if sw.now.Sub(sc.NextAt) < scheduleReplayWindow {
		if !sw.unmoved(ctx, sc) {
			return scheduleTickNone
		}
		code, hdr, body := sw.book(ctx, sc, a)
		switch {
		case code == http.StatusCreated:
			return sw.outcome(ctx, sc, rule, a, code, hdr, body)
		case retryableBooking(code, body):
			sw.faultOnServerError(sc, code)
			return scheduleTickNone
		}
	}
	if !sw.record(ctx, sc, store.RunScheduleRecord{Next: rule.nextOccurrence(sw.now), Outcome: scheduleOutcomeMissed}) {
		return scheduleTickNone // the write failed, or another sweep or a resume moved the schedule on
	}
	sw.fire(ctx, sc, nil, "failure", map[string]any{"reason": scheduleOutcomeMissed, "due_at": sc.NextAt})
	return scheduleTickMissed
}

// book posts the slot's one-time scheduled run through the create path as the schedule's owner (bookingRequest).
func (sw *scheduleSweep) book(ctx context.Context, sc store.RunSchedule, a queueAuthority) (int, http.Header, []byte) {
	body, err := withScheduleStart(sc.Request, sc.NextAt.Format(time.RFC3339), sc.TimeZone)
	if err != nil {
		return http.StatusBadRequest, http.Header{}, nil
	}
	r, err := sw.bookingRequest(ctx, sc, a, body)
	if err != nil {
		return http.StatusInternalServerError, http.Header{}, nil
	}
	rec := &scheduleRecorder{header: http.Header{}}
	sw.create(rec, r)
	if rec.code == 0 {
		rec.code = http.StatusOK
	}
	return rec.code, rec.header, rec.body.Bytes()
}

// bookingRequest is the create request that books sc's slot as its owner, with the schedule's stored revocation issue
// on its context so the booked run judges revocations from it, under the key run-schedule:<id>:<due unix>. Its context
// names the slot and the authority generation read, which the queued insert checks under the schedule's row lock
// (store.RunQueueEntry.Booking): a pause or resume since stores no run and binds no key.
func (sw *scheduleSweep) bookingRequest(ctx context.Context, sc store.RunSchedule, a queueAuthority, body []byte) (*http.Request, error) {
	ctx2 := bindAuthority(ctx, a, contextChoice{})
	if a.Epoch != nil {
		ctx2 = oidc.WithAuthorityEpoch(ctx2, *a.Epoch)
	}
	if a.Seq != 0 {
		ctx2 = oidc.WithRevocationSeq(ctx2, a.Sub, a.Seq)
	}
	ctx2 = context.WithValue(ctx2, scheduleBookingKey{}, store.ScheduleBooking{Schedule: sc.ID, Slot: sc.NextAt,
		Generation: sc.Generation, AuthorityAt: sc.AuthorityAt})
	r, err := http.NewRequestWithContext(ctx2, http.MethodPost, "/api/v1/runs", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	r.Header.Set(idempotencyKeyHeader, fmt.Sprintf("run-schedule:%s:%d", sc.ID, sc.NextAt.Unix()))
	r.Header.Set("Content-Type", "application/json")
	return r, nil
}

// faultOnServerError records a booking the create path answered 5xx: its store or a dependency failed. A 409 for a
// key still in flight is another sweep's work, not a fault.
func (sw *scheduleSweep) faultOnServerError(sc store.RunSchedule, code int) {
	if code >= http.StatusInternalServerError {
		sw.fault(sc)
	}
}

// outcome records what a booking came to. A fresh 201 re-reads the schedule (a schedule gone with its run marked
// erased cancels that run, dropBooked) and re-checks the owner; a replayed 201 was booked before any such change and keeps its run, unless
// that run ended before it started (settle). A refusal by the owner's standing
// pauses the schedule; a busy key or a fault leaves it for the next tick; any other refusal skips this slot.
func (sw *scheduleSweep) outcome(ctx context.Context, sc store.RunSchedule, rule scheduleRule, a queueAuthority, code int, hdr http.Header, body []byte) scheduleTick {
	reason := bookingReason(body)
	switch {
	case code == http.StatusCreated:
		return sw.booked(ctx, sc, rule, a, hdr, body)
	case code == http.StatusUnauthorized || code == http.StatusForbidden ||
		(code == http.StatusConflict && reason == string(authz.ReasonAdminView)):
		if reason == "" {
			reason = strconv.Itoa(code)
		}
		if sw.advancePaused(ctx, sc, rule, nil, scheduleOutcomeRefused, scheduleRefusedPrefix+reason) {
			sw.fire(ctx, sc, nil, "failure", map[string]any{"reason": reason, "due_at": sc.NextAt})
		}
		return scheduleTickNone
	case retryableBooking(code, body):
		sw.faultOnServerError(sc, code)
		return scheduleTickNone
	default:
		if reason == "" {
			reason = strconv.Itoa(code)
		}
		if sw.advance(ctx, sc, rule, nil, scheduleOutcomeSkippedPrefix+reason) {
			sw.fire(ctx, sc, nil, "failure", map[string]any{"reason": reason, "due_at": sc.NextAt})
		}
		return scheduleTickNone
	}
}

func (sw *scheduleSweep) booked(ctx context.Context, sc store.RunSchedule, rule scheduleRule, a queueAuthority, hdr http.Header, body []byte) scheduleTick {
	var made struct {
		ID uuid.UUID `json:"id"`
	}
	_ = json.Unmarshal(body, &made) //nolint:errcheck // a 201 carries the run; a nil id is handled below
	runID := made.ID
	if runID == uuid.Nil {
		slog.WarnContext(ctx, "wardynd: run schedule booking answered no run id", slog.String("schedule", sc.ID.String()))
		sw.fault(sc)
		return scheduleTickNone
	}
	if hdr.Get(idempotentReplayedHeader) == "true" {
		return sw.settle(ctx, sc, rule, a, runID, true, map[string]any{"replayed": true}, "")
	}
	// The insert stored the run only while the schedule was active at this slot under the authority read, and held it
	// on the row in the same commit, where the schedule shows it booked; so a pause or a Delete read here came after
	// that and keeps the run, as it keeps any booked start. Only an erasure's mark on the run cancels it (dropBooked).
	_, err := sw.st.GetRunSchedule(ctx, sc.ID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return sw.dropBooked(ctx, sc, runID)
	case err != nil:
		// The store failed: the tick counts it, and the booking stays held for a later tick to settle, from the due list
		// or, while the schedule is paused, from settlePausedHolds. A schedule gone meanwhile leaves the run to its
		// erasure mark, if any (settleErasures).
		slog.WarnContext(ctx, "wardynd: run schedule unread after its booking", slog.String("schedule", sc.ID.String()), slog.Any("err", err))
		sw.fault(sc)
		sw.holdBooking(ctx, sc, runID)
		return scheduleTickNone
	}
	return sw.settle(ctx, sc, rule, a, runID, false, nil, "")
}

// settle ends the turn of a slot booked as runID. A booking that may be older than this tick (a replayed or a held
// one, checkRun) records the slot cancelled:run_ended when its run ended before it started. An owner no longer live
// (pause is identity_inactive, or the read here says so) has the run cancelled and the schedule paused
// identity_inactive (dropInactive). Otherwise the slot is recorded booked, with extra in its fire row: a pause already
// booked leaves the run in place. pause, the owner's standing found this tick, pauses the schedule in the same write
// as the slot's record (advancePaused). A read that fails, of the run or of the owner's standing, is not an answer:
// the booking stays, the slot waits, and the booking is held on the row (holdBooking) for a later tick to settle.
func (sw *scheduleSweep) settle(ctx context.Context, sc store.RunSchedule, rule scheduleRule, a queueAuthority, runID uuid.UUID, checkRun bool, extra map[string]any, pause string) scheduleTick {
	data := func(more map[string]any) map[string]any {
		for k, v := range extra {
			more[k] = v
		}
		return more
	}
	if checkRun {
		run, err := sw.s.cfg.Store.GetRun(ctx, runID)
		switch {
		case err != nil && !errors.Is(err, store.ErrNotFound):
			slog.WarnContext(ctx, "wardynd: run schedule booking unread", slog.String("run_id", runID.String()), slog.Any("err", err))
			sw.fault(sc)
			sw.holdBooking(ctx, sc, runID)
			return scheduleTickNone
		case err != nil || (run.State.IsTerminal() && run.AdmittedAt == nil):
			if sw.advancePaused(ctx, sc, rule, &runID, scheduleOutcomeCancelled+scheduleRunEnded, pause) {
				sw.fire(ctx, sc, &runID, "failure", data(map[string]any{"reason": scheduleRunEnded, "run_id": runID, "due_at": sc.NextAt}))
			}
			return scheduleTickNone
		}
	}
	live := pause != schedulePausedIdentity
	if live {
		var err error
		if live, err = sw.live(ctx, a, sc.AuthorityAt); err != nil {
			sw.fault(sc)
			sw.holdBooking(ctx, sc, runID)
			return scheduleTickNone
		}
	}
	if !live {
		sw.dropInactive(ctx, sc, rule, runID)
		return scheduleTickNone
	}
	if !sw.advancePaused(ctx, sc, rule, &runID, scheduleOutcomeBooked, pause) {
		return scheduleTickNone // another sweep recorded this slot's booking, and wrote its row
	}
	sw.fire(ctx, sc, &runID, "success", data(map[string]any{"run_id": runID, "due_at": sc.NextAt}))
	return scheduleTickBooked
}

// dropInactive ends the booking of an owner no longer live: one write moves the slot on recorded
// cancel_pending:identity_inactive for runID and pauses the schedule identity_inactive (record, owed), then the run
// is cancelled and that record settled (retryCancel). The next start follows the authority the row holds under the
// write's lock (NextFrom, successor), so a resume landing after this sweep's read moves it past that resume too. retryCancels reads a pending cancel paused or not, so a cancel
// that fails, or a stop after the write, leaves it owed on a paused schedule; a resume after that write is the
// owner's own and stands. A resume before it gave the schedule a new authority: the write still records the cancel
// owed, but leaves the pause to the next tick under that authority. A write that fails records, pauses and cancels
// nothing: the schedule stays as it was (held, or with the run only in its slot's key), and the next tick decides
// again from the owner's standing then.
func (sw *scheduleSweep) dropInactive(ctx context.Context, sc store.RunSchedule, rule scheduleRule, runID uuid.UUID) {
	pending := scheduleOutcomeCancelPending + schedulePausedIdentity
	next := func(cur store.RunSchedule) time.Time { return successor(rule, cur) }
	if !sw.record(ctx, sc, store.RunScheduleRecord{NextFrom: next, RunID: &runID, Outcome: pending, Pause: schedulePausedIdentity, Owed: true}) {
		return // the write failed, or another sweep recorded this slot and owes or settled its booking
	}
	slot := sc.NextAt
	sc.LastRunID, sc.LastDueAt, sc.LastOutcome = &runID, &slot, pending
	sw.retryCancel(ctx, sc)
}

// scheduleBookingHeld reports whether sc's row holds a booking of the slot it is due at (holdBooking).
func scheduleBookingHeld(sc store.RunSchedule) bool {
	return sc.LastRunID != nil && sc.LastDueAt != nil && sc.LastDueAt.Equal(sc.NextAt) && sc.LastOutcome == scheduleOutcomeBooked
}

// holdBooking records runID on sc's row as the booking of its slot without moving the slot (an advance from the slot
// to itself), so a later tick settles that booking (settle) before it reads the owner's standing, and an owner found
// no longer live then has the run cancelled, not just the schedule paused. A fresh booking's insert already wrote it
// (store.RunQueueEntry.Booking); a booking found by its key alone was stored before inserts did. Like an owed record it
// is fenced on the slot only: it records a run that exists, whatever authority the schedule now holds. A write that
// fails leaves the row as it was, for the next tick to book the slot again under the same key.
func (sw *scheduleSweep) holdBooking(ctx context.Context, sc store.RunSchedule, runID uuid.UUID) {
	if scheduleBookingHeld(sc) {
		return
	}
	if _, err := sw.st.AdvanceRunSchedule(ctx, sc.ID, sc.NextAt, sc.NextAt, &runID, scheduleOutcomeBooked); err != nil {
		slog.WarnContext(ctx, "wardynd: run schedule booking not held", slog.String("schedule", sc.ID.String()), slog.Any("err", err))
	}
}

// dropBooked ends a fresh booking whose schedule is gone. The schedule's absence alone is no authority over the run:
// an owner's Delete leaves a booked start in place, settled by another sweep or not, and an erasure's own cancel and
// blank reach a run stored before it deleted the schedule (eraseRunTasks). Only a run marked erased (RunTasksErased)
// is erased and cancelled here: its insert found the schedule already gone (store.CreateQueuedRun), or an erasure has
// marked it. The cancel waits for that erasure: a step that fails leaves the run QUEUED, never cancelled with its text,
// and settleErasures finishes a marked run on a later tick, as it does one whose mark this read missed.
func (sw *scheduleSweep) dropBooked(ctx context.Context, sc store.RunSchedule, runID uuid.UUID) scheduleTick {
	reason := scheduleCancelGone
	marked, err := sw.st.RunTasksErased(ctx, runID)
	switch {
	case err != nil:
		slog.WarnContext(ctx, "wardynd: run schedule booking's erasure mark unread", slog.String("run_id", runID.String()), slog.Any("err", err))
		sw.faultRun(runID)
		return scheduleTickNone
	case !marked:
		return scheduleTickNone
	}
	if !sw.eraseBooked(ctx, runID) {
		sw.fire(ctx, sc, &runID, "failure", map[string]any{"reason": reason, "run_id": runID, "due_at": sc.NextAt, "cancelled": false})
		return scheduleTickNone
	}
	stopped, err := sw.cancel(ctx, runID, reason)
	if err != nil {
		sw.faultRun(runID)
	}
	// A gone schedule has no row to advance or to retry from, so its fire row cannot wait on either, and says
	// whether the run was stopped; only the sweep that got the fresh 201 reaches here, so two sweeps write one row.
	// A marked run whose cancel failed stays QUEUED and marked, for settleErasures.
	if err != nil {
		slog.ErrorContext(ctx, "wardynd: run schedule booking not cancelled", slog.String("schedule", sc.ID.String()),
			slog.String("run_id", runID.String()), slog.Any("err", err))
	}
	sw.fire(ctx, sc, &runID, "failure", map[string]any{"reason": reason, "run_id": runID, "due_at": sc.NextAt, "cancelled": stopped})
	return scheduleTickNone
}

// eraseBooked blanks one marked run's text (BlankRunTaskByID) and clears the answer its create key kept, which
// names the run's task and title (ClearRunCreateResponseOfRun); the key stays bound, so a replay is rebuilt from
// the blank run. It reports whether both were done.
func (sw *scheduleSweep) eraseBooked(ctx context.Context, runID uuid.UUID) bool {
	done := true
	if err := sw.st.BlankRunTaskByID(ctx, runID); err != nil {
		slog.WarnContext(ctx, "wardynd: erased run not blanked", slog.String("run_id", runID.String()), slog.Any("err", err))
		done = false
	}
	if err := sw.st.ClearRunCreateResponseOfRun(ctx, runID); err != nil {
		slog.WarnContext(ctx, "wardynd: erased run's create answer not cleared", slog.String("run_id", runID.String()), slog.Any("err", err))
		done = false
	}
	if !done {
		sw.faultRun(runID)
	}
	return done
}

// settleErasures finishes every run an erasure marked that still owes part of it (RunsOwingErasure), in whatever
// state and with or without a queue row: a booking whose schedule was gone, one whose blank, answer clear or
// cancel failed, a person's run its erasure left waiting after a failed cancel, one another path ended first, or
// one a server that stopped midway left. It erases the run again (eraseBooked) and, once that is done, cancels it
// with scheduleCancelErased while it waits (cancelBookedRun leaves a run that is not QUEUED as it is). A step that
// fails again leaves the run listed, for its retry lane (scheduleQueuePages); one that owes nothing more is no longer
// listed. The kill's own run.kill row records a cancel.
func (sw *scheduleSweep) settleErasures(ctx context.Context) {
	err := keysetwalk.Walk(ctx, &sw.s.scheduleLanes.erasures, scheduleQueuePages, 1, scheduleSweepBatch,
		func(ctx context.Context, after keysetwalk.Key, limit int) ([]store.RunOwingErasure, error) {
			return sw.st.RunsOwingErasure(ctx, after.At, after.ID, limit)
		}, nil,
		func(o store.RunOwingErasure) keysetwalk.Key { return keysetwalk.Key{At: o.MarkedAt, ID: o.ID} },
		func(o store.RunOwingErasure) {
			if !sw.eraseBooked(ctx, o.ID) {
				return
			}
			if _, err := sw.cancel(ctx, o.ID, scheduleCancelErased); err != nil {
				slog.ErrorContext(ctx, "wardynd: erased run still not cancelled", slog.String("run_id", o.ID.String()), slog.Any("err", err))
				sw.faultRun(o.ID)
			}
		})
	if err != nil {
		slog.WarnContext(ctx, "wardynd: runs owing their erasure unread", slog.Any("err", err))
		sw.readFaults++
	}
}

// advance moves the schedule past this slot to the next after it (advancePaused, with no pause), and reports whether
// this sweep's write did: only then does it write the slot's run.schedule.fire row, so two sweeps at once write one.
func (sw *scheduleSweep) advance(ctx context.Context, sc store.RunSchedule, rule scheduleRule, runID *uuid.UUID, outcome string) bool {
	return sw.advancePaused(ctx, sc, rule, runID, outcome, "")
}

// advancePaused records the slot's outcome, moves the schedule to its next occurrence (successor) and, when reason is
// not "", pauses it as the system with reason, all in one write (record).
func (sw *scheduleSweep) advancePaused(ctx context.Context, sc store.RunSchedule, rule scheduleRule, runID *uuid.UUID, outcome, reason string) bool {
	return sw.record(ctx, sc, store.RunScheduleRecord{Next: successor(rule, sc), RunID: runID, Outcome: outcome, Pause: reason})
}

// successor is the start after sc's slot that a record of that slot moves it to: the first after both the slot and the
// authority's issue, so a resume that kept a slot already passed (resumeNext) books no start that fell while the
// schedule was paused.
func successor(rule scheduleRule, sc store.RunSchedule) time.Time {
	from := sc.NextAt
	if sc.AuthorityAt.After(from) {
		from = sc.AuthorityAt
	}
	return rule.nextOccurrence(from)
}

// settlePausedHolds settles the booking each paused schedule holds (scheduleBookingHeld), which the due list, of
// active schedules only, never reads, in two lanes as retryCancels reads: settle records the slot as for an active
// schedule and leaves the pause, so while WARDYN_SCHEDULED_RUNS is on a booking the schedule shows is recorded whether
// or not it is paused. A schedule whose rule or authority this server cannot read keeps its booking held, logged each
// tick: a resume refuses that rule too, so only a fixed row or a delete ends it.
func (sw *scheduleSweep) settlePausedHolds(ctx context.Context) {
	err := keysetwalk.Walk(ctx, &sw.s.scheduleLanes.holds, scheduleQueuePages, 1, scheduleSweepBatch,
		func(ctx context.Context, after keysetwalk.Key, limit int) ([]store.RunSchedule, error) {
			return sw.st.PausedRunScheduleHolds(ctx, after.At, after.ID, limit)
		}, nil, scheduleKey, func(sc store.RunSchedule) {
			if !scheduleBookingHeld(sc) {
				return
			}
			rule, err := scheduleRuleOf(sc)
			var a queueAuthority
			if err == nil {
				err = json.Unmarshal(sc.Authority, &a)
			}
			if err != nil {
				slog.WarnContext(ctx, "wardynd: run schedule booking held on a paused schedule unsettled: its rule or authority is unreadable",
					slog.String("schedule", sc.ID.String()), slog.String("run_id", sc.LastRunID.String()), slog.Any("err", err))
				return
			}
			sw.settle(ctx, sc, rule, a, *sc.LastRunID, true, nil, "")
		})
	if err != nil {
		slog.WarnContext(ctx, "wardynd: run schedule bookings held on paused schedules unread", slog.Any("err", err))
		sw.readFaults++
	}
}

// record writes r to sc as this sweep read it (RecordRunSchedule): only while sc is still due at the occurrence read
// and, unless r.Owed, still holds the authority read (its generation and the time it was taken), so a resume since
// leaves the decision to the next tick under the new authority; an owed cancel is still recorded then, without its
// pause (a resume keeps an unsettled booking's slot, resumeNext). The pause's run.schedule.pause row is written when
// this write paused the schedule. It reports whether the write matched; a write that fails is a fault.
func (sw *scheduleSweep) record(ctx context.Context, sc store.RunSchedule, r store.RunScheduleRecord) bool {
	r.ID, r.WasNext, r.Generation, r.AuthorityAt, r.PausedAt = sc.ID, sc.NextAt, sc.Generation, sc.AuthorityAt, sw.now
	won, paused, err := sw.st.RecordRunSchedule(ctx, r)
	if err != nil {
		slog.WarnContext(ctx, "wardynd: run schedule record failed", slog.String("schedule", sc.ID.String()), slog.Any("err", err))
		sw.fault(sc)
		return false
	}
	if paused {
		sw.pauseAudit(ctx, sc, r.Pause)
	}
	return won
}

// pause pauses a schedule as the system, with the reason; the row is written only when it is active and still holds
// the authority this sweep read (PauseRunScheduleAsRead).
func (sw *scheduleSweep) pause(ctx context.Context, sc store.RunSchedule, reason string) {
	paused, err := sw.st.PauseRunScheduleAsRead(ctx, sc.ID, sc.Generation, sc.AuthorityAt, reason, sw.now)
	if err != nil {
		slog.WarnContext(ctx, "wardynd: run schedule pause failed", slog.String("schedule", sc.ID.String()), slog.Any("err", err))
		sw.fault(sc)
		return
	}
	if paused {
		sw.pauseAudit(ctx, sc, reason)
	}
}

// pauseAudit writes the run.schedule.pause row of a pause the sweep made.
func (sw *scheduleSweep) pauseAudit(ctx context.Context, sc store.RunSchedule, reason string) {
	sw.s.recordAudit(ctx, sw.s.auditEvent(nil, types.ActorSystem, "wardynd", "run.schedule.pause", sc.ID.String(), "success",
		mustJSON(map[string]any{"reason": reason})))
}

// fire writes one slot's run.schedule.fire row, on the booked run's trail when there is one.
func (sw *scheduleSweep) fire(ctx context.Context, sc store.RunSchedule, runID *uuid.UUID, outcome string, data map[string]any) {
	sw.s.recordAudit(ctx, sw.s.auditEvent(runID, types.ActorSystem, "wardynd", "run.schedule.fire", sc.ID.String(), outcome, mustJSON(data)))
}
