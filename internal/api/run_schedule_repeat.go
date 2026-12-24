// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/keysetwalk"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Repeating schedules (#3458): a person's run repeated daily, on weekdays or weekly at one wall-clock time in one
// zone. Each occurrence is booked as a one-time scheduled run (run_schedule.go) a short lead before its time,
// through the create path as the owner, so every start is checked as policy stands then.

const (
	scheduleFireLead  = 2 * time.Minute     // an occurrence is booked this long before it is due
	scheduleOwnerIdle = 30 * 24 * time.Hour // no SSO sign-in for this long pauses the owner's schedules
	runScheduleLimit  = 20                  // schedules per owner
	// scheduleSweepBatch is the most rows one read of a sweep queue takes, and scheduleSweepBatches the most reads of the
	// due list one tick makes, scheduleRetryPages of them kept for its retry lane while it has schedules to retry
	// (keysetwalk). A tick reads up to 500 due schedules in (next_at, id) order, one create at a time: 500 a tick when
	// every booking goes through, since pages the retry lane does not need are read forward. The bounds that gives:
	//   - A schedule made or resumed within scheduleFreshWindow, due and behind the forward position, is read on every
	//     tick until its start while fewer than 50 such schedules sort before it (the tick's first read).
	//   - A due schedule ahead of the forward position is read within ceil(n/350) ticks, n being the due schedules from
	//     the position up to and including it, however many keep failing behind the position (400 a tick less the
	//     schedules the first read returns behind the position).
	//   - One at or behind the position (read before and still due) is read again within two retry rounds of
	//     ceil(m/100)+1 ticks each, m being the due schedules at or behind the position.
	scheduleSweepBatch   = 50
	scheduleSweepBatches = 10
	scheduleRetryPages   = 2
	// scheduleFreshWindow is how recently a schedule must have been made or resumed (authority_at) for the tick's first
	// read to take it wherever it sorts. Only a schedule whose start is within scheduleFireLead of its create or resume
	// can sort behind a position the forward lane has passed; the extra minute covers the create's own time and the
	// clocks of the server that took it and the sweep's.
	scheduleFreshWindow = scheduleFireLead + time.Minute
	// scheduleQueuePages is the most reads a tick makes of the runs owing their erasure, and of the pending cancels: one
	// for each lane, so a run or cancel ahead is reached within ceil(n/50) ticks and one tried before is tried again
	// within two rounds of ceil(m/50)+1 ticks each, however many keep failing; 100 a tick when every one goes through.
	scheduleQueuePages = 2
	// scheduleReplayWindow is how long a missed occurrence's booking is replayed under its key: the create
	// keeps an Idempotency-Key's answer this long (handleCreateRunRoute).
	scheduleReplayWindow = 24 * time.Hour
)

// Why a schedule paused (run_schedules.paused_reason). A booking refused 401, 403 or 409 admin_view pauses
// with scheduleRefusedPrefix and the refusal's reason.
const (
	schedulePausedByOwner        = "by_owner"
	schedulePausedByAdmin        = "by_admin"
	schedulePausedOwnerIdle      = "owner_idle"
	schedulePausedIdentity       = "identity_inactive"
	schedulePausedGroupsChanged  = "groups_changed"
	scheduleRefusedPrefix        = "refused:"
	schedulePausedUnreadable     = scheduleRefusedPrefix + "unreadable" // a stored rule or authority the sweep cannot read
	scheduleOutcomeBooked        = store.RunScheduleBooked
	scheduleOutcomeMissed        = "missed"
	scheduleOutcomeRefused       = "refused"
	scheduleOutcomeSkippedPrefix = "skipped:"
	scheduleOutcomeCancelled     = "cancelled:"
	// scheduleOutcomeCancelPending and the cancel's reason is a slot whose booking's cancel failed; the sweep retries
	// it (retryCancels) and books nothing for the schedule until it settles.
	scheduleOutcomeCancelPending = store.RunScheduleCancelPending
)

// Why the sweep cancelled a booking it made, or recorded a replayed one as not booked: the kill's reason, the
// fire row's, and after scheduleOutcomeCancelled the slot's outcome. A booking whose owner may no longer act is
// killed session_revoked, as their queued runs are when their credentials are revoked (cancelQueuedRunsOf). The
// paused and unread causes are a server before 0.11.1's, still settled when it left one pending (retryCancels).
const (
	scheduleCancelGone   = "schedule_gone"
	scheduleCancelPaused = "schedule_paused"
	scheduleCancelUnread = "schedule_unread"
	scheduleRunEnded     = "run_ended" // a replayed booking whose run ended before it started
	// scheduleCancelErased is the kill's reason for a QUEUED run an erasure marked whose cancel the sweep finished
	// (settleErasures).
	scheduleCancelErased = "tasks_erased"
)

// Every rule a schedule may repeat by.
const (
	scheduleEveryDaily    = "daily"
	scheduleEveryWeekdays = "weekdays"
	scheduleEveryWeekly   = "weekly"
)

// runScheduleStore is the store a repeating schedule needs: its own rows, the owner's latest SSO sign-in
// and its groups, and the erasure of one booked run: its mark, its blank and its kept create answer.
type runScheduleStore interface {
	CreateRunSchedule(ctx context.Context, sc store.RunSchedule, limit int) error
	ListRunSchedules(ctx context.Context, owner string, p store.Page) ([]store.RunSchedule, error)
	ListRunSchedulesAfter(ctx context.Context, owner string, after uuid.UUID, limit int) ([]store.RunSchedule, error)
	GetRunSchedule(ctx context.Context, id uuid.UUID) (store.RunSchedule, error)
	PauseRunSchedule(ctx context.Context, id uuid.UUID, reason string, at time.Time) (store.RunSchedule, bool, error)
	ResumeRunSchedule(ctx context.Context, id uuid.UUID, authority json.RawMessage, authorityAt time.Time,
		next func(cur store.RunSchedule) time.Time) (store.RunSchedule, bool, error)
	DeleteRunSchedule(ctx context.Context, id uuid.UUID) (*store.RunSchedule, error)
	DueRunSchedules(ctx context.Context, before, afterAt time.Time, afterID uuid.UUID, limit int) ([]store.RunSchedule, error)
	DueRunSchedulesWithFresh(ctx context.Context, before, afterAt time.Time, afterID uuid.UUID, since time.Time, limit int) ([]store.RunSchedule, error)
	BoundRunCreateKey(ctx context.Context, id store.RunCreateKeyID) (uuid.UUID, bool, error)
	RecordRunSchedule(ctx context.Context, r store.RunScheduleRecord) (won, paused bool, err error)
	PauseRunScheduleAsRead(ctx context.Context, id uuid.UUID, generation int64, authorityAt time.Time, reason string, at time.Time) (bool, error)
	AdvanceRunSchedule(ctx context.Context, id uuid.UUID, wasNext, next time.Time, runID *uuid.UUID, outcome string) (bool, error)
	ScheduleOwnerSignedInAt(ctx context.Context, principal string) (time.Time, bool, error)
	GetPrincipalGroups(ctx context.Context, principal, portal string) (store.PrincipalGroups, error)
	BlankRunTaskByID(ctx context.Context, runID uuid.UUID) error
	RunTasksErased(ctx context.Context, runID uuid.UUID) (bool, error)
	RunsOwingErasure(ctx context.Context, afterAt time.Time, afterID uuid.UUID, limit int) ([]store.RunOwingErasure, error)
	ClearRunCreateResponseOfRun(ctx context.Context, runID uuid.UUID) error
	PendingRunScheduleCancels(ctx context.Context, prefix string, afterAt time.Time, afterID uuid.UUID, limit int) ([]store.RunSchedule, error)
	PausedRunScheduleHolds(ctx context.Context, afterAt time.Time, afterID uuid.UUID, limit int) ([]store.RunSchedule, error)
	SettleRunScheduleCancel(ctx context.Context, id, runID uuid.UUID, was, outcome string) (bool, error)
}

// scheduleLanes is where each of the sweep's four queues stands between ticks (keysetwalk.Lanes): the due list, the
// runs owing their erasure, the pending cancels and the bookings held on paused schedules. It lives as long as the process and is not stored, so a restart
// reads each from the front; the sweep's compare-and-set advances and settles and its idempotency keys make a repeated
// read harmless.
type scheduleLanes struct {
	due, erasures, cancels, holds keysetwalk.Lanes
}

// runScheduleEraser deletes a person's schedules (eraseRunSchedulesOf).
type runScheduleEraser interface {
	DeleteRunSchedulesOf(ctx context.Context, owner string) (int, error)
}

var (
	_ runScheduleStore  = store.PG{}
	_ runScheduleEraser = store.PG{}
)

// eraseRunSchedulesOf deletes every schedule the person owns. A schedule holds their task text and their identity
// snapshot (email and IdP groups), so the run tasks erasure deletes it, and so does the credentials erasure beside
// the login group snapshot, which a leaver purge runs.
func (s *Server) eraseRunSchedulesOf(ctx context.Context, person string) error {
	se, ok := s.cfg.Store.(runScheduleEraser)
	if !ok {
		return nil
	}
	_, err := se.DeleteRunSchedulesOf(ctx, person)
	return err
}

type scheduleRule struct {
	Every     string       // "daily" | "weekdays" | "weekly"
	Weekday   time.Weekday // weekly only
	Hour, Min int
	Zone      *time.Location
}

// scheduleLocalTime is a schedule's wall-clock time, as the table's own check reads it.
var scheduleLocalTime = regexp.MustCompile(`^([01][0-9]|2[0-3]):([0-5][0-9])$`)

// parseScheduleRule reads a rule from its wire form; false when every, the time or the zone is not one a
// schedule takes. "Local" is refused: it is the server's zone, not one the person chose.
func parseScheduleRule(every, hhmm, zone string) (scheduleRule, bool) {
	switch every {
	case scheduleEveryDaily, scheduleEveryWeekdays, scheduleEveryWeekly:
	default:
		return scheduleRule{}, false
	}
	m := scheduleLocalTime.FindStringSubmatch(hhmm)
	if m == nil || zone == "" || zone == "Local" {
		return scheduleRule{}, false
	}
	loc, err := time.LoadLocation(zone)
	if err != nil {
		return scheduleRule{}, false
	}
	h, _ := strconv.Atoi(m[1])  //nolint:errcheck // two digits, matched above
	mi, _ := strconv.Atoi(m[2]) //nolint:errcheck // two digits, matched above
	return scheduleRule{Every: every, Hour: h, Min: mi, Zone: loc}, true
}

// scheduleRuleOf is a stored schedule's rule, its weekly weekday read back from the row.
func scheduleRuleOf(sc store.RunSchedule) (scheduleRule, error) {
	rule, ok := parseScheduleRule(sc.Every, sc.LocalTime, sc.TimeZone)
	if !ok {
		return scheduleRule{}, fmt.Errorf("schedule %s has a rule this server cannot read (%s %s %s)", sc.ID, sc.Every, sc.LocalTime, sc.TimeZone)
	}
	if rule.Every == scheduleEveryWeekly {
		if sc.Weekday == nil {
			return scheduleRule{}, fmt.Errorf("weekly schedule %s has no weekday", sc.ID)
		}
		rule.Weekday = time.Weekday(*sc.Weekday)
	}
	return rule, nil
}

// nextOccurrence is the first start of r strictly after `after`. A wall time the zone's clocks skip or repeat on
// some day starts at the instant time.Date gives for that day: Go's normalisation applies to every start.
func (r scheduleRule) nextOccurrence(after time.Time) time.Time {
	y, m, d := after.In(r.Zone).Date()
	for i := 0; i <= 8; i++ {
		c := time.Date(y, m, d+i, r.Hour, r.Min, 0, 0, r.Zone)
		if !c.After(after) {
			continue
		}
		switch wd := c.Weekday(); r.Every {
		case scheduleEveryWeekdays:
			if wd == time.Saturday || wd == time.Sunday {
				continue
			}
		case scheduleEveryWeekly:
			if wd != r.Weekday {
				continue
			}
		}
		return c
	}
	return time.Time{} // unreachable for a rule parseScheduleRule accepted: eight days hold every weekday
}

// firstSlot is the schedule's first start after now. For weekly, the weekday is the first slot's own weekday in the
// zone: the next instant at the wall time, as a daily rule finds it, so a weekly schedule made just after its time
// starts the next day and repeats on that weekday.
func (r *scheduleRule) firstSlot(now time.Time) time.Time {
	if r.Every != scheduleEveryWeekly {
		return r.nextOccurrence(now)
	}
	daily := scheduleRule{Every: scheduleEveryDaily, Hour: r.Hour, Min: r.Min, Zone: r.Zone}
	first := daily.nextOccurrence(now)
	r.Weekday = first.In(r.Zone).Weekday()
	return first
}

// narrowScheduleGroups is the stored groups that the owner's latest SSO sign-in still carries, and whether that
// sign-in holds a group the stored list does not (#3458). A gained group is never dropped here: the caller pauses the
// schedule, because a DENY grant on that group must apply. A partial list on either side marks the result partial,
// as store.PG.NarrowPrincipalGroups does. A record with no list (a stored JSON null) removes nothing, gains nothing
// and marks the result partial.
func narrowScheduleGroups(stored []string, storedTruncated bool, rec store.PrincipalGroups) (kept []string, truncated, gained bool) {
	if rec.Groups == nil {
		return stored, true, false
	}
	for _, g := range rec.Groups {
		if !slices.Contains(stored, g) {
			gained = true
			break
		}
	}
	if stored == nil {
		return nil, storedTruncated || rec.Truncated, gained
	}
	kept = make([]string, 0, len(stored))
	for _, g := range stored {
		if slices.Contains(rec.Groups, g) {
			kept = append(kept, g)
		}
	}
	return kept, storedTruncated || rec.Truncated, gained
}

// runScheduleView is a schedule on the wire. It never carries the stored request or authority.
type runScheduleView struct {
	ID       uuid.UUID             `json:"id"`
	Name     string                `json:"name"`
	Every    string                `json:"every"`
	Weekday  *int                  `json:"weekday,omitempty"`
	Time     string                `json:"time"`
	TimeZone string                `json:"time_zone"`
	NextAt   time.Time             `json:"next_at"`
	Paused   *runSchedulePauseView `json:"paused,omitempty"`
	Last     *runScheduleLastView  `json:"last,omitempty"`
	Owner    string                `json:"owner,omitempty"` // the admin view only
}

type runSchedulePauseView struct {
	At     time.Time `json:"at"`
	Reason string    `json:"reason"`
}

type runScheduleLastView struct {
	DueAt   time.Time  `json:"due_at"`
	RunID   *uuid.UUID `json:"run_id,omitempty"`
	Outcome string     `json:"outcome"`
}

func runScheduleViewOf(sc store.RunSchedule, withOwner bool) runScheduleView {
	v := runScheduleView{ID: sc.ID, Name: sc.Name, Every: sc.Every, Weekday: sc.Weekday, Time: sc.LocalTime,
		TimeZone: sc.TimeZone, NextAt: sc.NextAt}
	if sc.PausedAt != nil {
		v.Paused = &runSchedulePauseView{At: *sc.PausedAt, Reason: sc.PausedReason}
	}
	if sc.LastDueAt != nil {
		v.Last = &runScheduleLastView{DueAt: *sc.LastDueAt, RunID: sc.LastRunID, Outcome: sc.LastOutcome}
	}
	if withOwner {
		v.Owner = sc.Owner
	}
	return v
}

// mountRunScheduleRoutes mounts the repeating schedule routes on the authenticated group. Each handler scopes to
// the caller's own schedules; an operator (isSecurityOperator) may also list, pause and delete another person's.
func (s *Server) mountRunScheduleRoutes(r chi.Router) {
	r.Get("/run-schedules", s.handleListRunSchedules)
	r.Post("/run-schedules", s.handleCreateRunSchedule)
	r.Post("/run-schedules/{id}/pause", s.handlePauseRunSchedule)
	r.Post("/run-schedules/{id}/resume", s.handleResumeRunSchedule)
	r.Delete("/run-schedules/{id}", s.handleDeleteRunSchedule)
}

// runScheduleStoreOr is the schedule store, or a 503 scheduled_runs_unavailable when the store keeps none.
func (s *Server) runScheduleStoreOr(w http.ResponseWriter) (runScheduleStore, bool) {
	st, ok := s.cfg.Store.(runScheduleStore)
	if !ok {
		writeErrorReason(w, http.StatusServiceUnavailable, reasonScheduledRunsUnavailable, scheduledRunsUnavailableMsg)
	}
	return st, ok
}

// runScheduleOf reads the {id} schedule; a missing one is the 404 every caller who may not see it also gets.
func runScheduleOf(w http.ResponseWriter, r *http.Request, st runScheduleStore) (store.RunSchedule, bool) {
	id, ok := parseIDParam(w, r, "id", "schedule")
	if !ok {
		return store.RunSchedule{}, false
	}
	sc, err := st.GetRunSchedule(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeErrorReason(w, http.StatusNotFound, reasonRunScheduleNotFound, runScheduleNotFoundMsg)
		return store.RunSchedule{}, false
	}
	if err != nil {
		writeServerError(w, r, "read run schedule", err)
		return store.RunSchedule{}, false
	}
	return sc, true
}

// runScheduleBody is POST /run-schedules' body. A weekly schedule repeats on its first slot's weekday
// (scheduleRule.firstSlot); Weekday is the one the person confirmed (0 is Sunday), for a weekly schedule only. When
// the first slot now falls on another weekday the create is refused (reasonRunScheduleWeekdayMoved) and the person
// confirms again; a body without it is taken as it stands.
type runScheduleBody struct {
	Name     string          `json:"name"`
	Every    string          `json:"every"`
	Weekday  *int            `json:"weekday,omitempty"`
	Time     string          `json:"time"`
	TimeZone string          `json:"time_zone"`
	Request  json.RawMessage `json:"request"`
}

// decodeRunScheduleBody reads the body strictly with the create's body cap. A bad rule, a request that is not
// an object, or one carrying start_at or start_time_zone is a 400 run_schedule_invalid. A name longer than a
// run title may be is a 400 run_field_too_long, as the title's is.
func decodeRunScheduleBody(w http.ResponseWriter, r *http.Request) (runScheduleBody, scheduleRule, bool) {
	var in runScheduleBody
	var fields map[string]json.RawMessage
	rule, ok := scheduleRule{}, false
	if types.DecodeOneJSON(http.MaxBytesReader(w, r.Body, maxJSONBody), &in, true) == nil && json.Unmarshal(in.Request, &fields) == nil && fields != nil {
		_, hasStart := fields["start_at"]
		_, hasZone := fields["start_time_zone"]
		if inputs := strings.TrimSpace(string(fields["inputs"])); inputs != "" && inputs != "null" && inputs != "[]" {
			writeErrorReason(w, http.StatusUnprocessableEntity, reasonRunInputUnsupported, runInputsUnsupported)
			return in, rule, false
		}
		if !hasStart && !hasZone {
			rule, ok = parseScheduleRule(in.Every, in.Time, in.TimeZone)
			// A confirmed weekday means something for a weekly schedule only, and is a day of the week.
			ok = ok && (in.Weekday == nil || (rule.Every == scheduleEveryWeekly && *in.Weekday >= 0 && *in.Weekday <= 6))
		}
	}
	if !ok {
		writeErrorReason(w, http.StatusBadRequest, reasonRunScheduleInvalid, runScheduleInvalidMsg)
		return in, rule, false
	}
	if n := utf8.RuneCountInString(in.Name); n > maxRunTitleLen {
		writeErrorReason(w, http.StatusBadRequest, reasonRunFieldTooLong, fmt.Sprintf(runFieldTooLongRefusal, "name", n, maxRunTitleLen))
		return in, rule, false
	}
	return in, rule, true
}

// scheduleOwnerAuthority is the caller's authority when they may keep a schedule: a person signed in through
// SSO on a session. A service identity, a portal or device launch, break-glass, a namespace binding, a workload,
// local mode, the admin token and every API token (a wdn_ token of any role, cli_access, a cli_admin step-up) are
// refused 422 run_schedule_owner_unsupported: queueOwnerLive names no token, so a schedule must never outlive
// one.
func scheduleOwnerAuthority(w http.ResponseWriter, r *http.Request) (queueAuthority, bool) {
	a := captureQueueAuthority(r.Context())
	if a.Sub == "" || a.Service != "" || a.Delegate != nil || a.Device != nil || a.BreakGlass != "" || a.Binding != nil ||
		a.WorkloadName != "" || a.portalIssuerLaunch() || apiTokenIDFromContext(r.Context()) != uuid.Nil {
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonRunScheduleOwnerUnsupported, runScheduleOwnerUnsupportedMsg)
		return queueAuthority{}, false
	}
	return a, true
}

// withScheduleStart is a stored request with start_at and start_time_zone set: the body one booking posts.
// Keys marshal in order, so the same schedule and slot always give the same bytes.
func withScheduleStart(request json.RawMessage, startAt, zone string) ([]byte, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(request, &fields); err != nil || fields == nil {
		return nil, fmt.Errorf("stored schedule request is not an object: %v", err)
	}
	fields["start_at"] = mustJSON(startAt)
	fields["start_time_zone"] = mustJSON(zone)
	return json.Marshal(fields)
}

// schedulePreflight runs the launch's refusals, dry and with no row, on request as a one-time scheduled run
// starting a representative near time: the seven-day cap is met by each slot at its own booking. The context
// choice slot is installed as the create installs it, so a unit the request pins is the one judged. A resume
// asks the scheduled-runs door first, with its own sentence. It writes its own refusal and reports false.
func (s *Server) schedulePreflight(w http.ResponseWriter, r *http.Request, request json.RawMessage, zone string, resume bool) bool {
	start := s.cfg.Now().Add(scheduleFireLead + time.Minute).UTC().Format(time.RFC3339)
	body, err := withScheduleStart(request, start, zone)
	if err != nil {
		writeErrorReason(w, http.StatusBadRequest, reasonRunScheduleInvalid, runScheduleInvalidMsg)
		return false
	}
	r2 := r.Clone(r.Context())
	r2.Body, r2.ContentLength = io.NopCloser(bytes.NewReader(body)), int64(len(body))
	r2 = withContextChoiceSlot(r2)
	req, ceiling, reqCC, _, ok := s.decodeAndValidateCreateRun(w, r2)
	if !ok {
		return false
	}
	if resume {
		if ref := s.scheduleResumeDoorRefusal(r2.Context(), ceiling); ref != nil {
			ref.write(s, w, r2)
			return false
		}
	}
	_, ok = s.foldRunRequest(w, r2, foldPreflight, &req, ceiling, reqCC)
	return ok
}

// scheduleResumeDoorRefusal is scheduleDoorRefusal with the resume's own sentence, so the 403 body says why a
// schedule cannot resume, not "Start the run now"; the authz.denied row it records names the reason and the layer.
func (s *Server) scheduleResumeDoorRefusal(ctx context.Context, c governanceCeiling) *runRefusal {
	if !c.Limits.DenyScheduledRuns || s.runUngoverned(ctx) {
		return nil
	}
	d := authz.Deny(authz.ReasonGovernanceUnit, "runs.schedule", runScheduleResumeDeniedMsg).WithPolicy(s.ceilingPolicy(ctx, c))
	if c.Unit != nil {
		d = d.OnKnob(s.runLockOf(ctx, c.Unit, "deny_scheduled_runs"))
	}
	return runDoorDenied(reasonScheduledRunsDenied, d)
}

// handleCreateRunSchedule is POST /run-schedules.
func (s *Server) handleCreateRunSchedule(w http.ResponseWriter, r *http.Request) {
	if !envEnabled(envScheduledRuns) {
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonScheduledRunsOff, scheduledRunsOffMsg)
		return
	}
	st, ok := s.runScheduleStoreOr(w)
	if !ok {
		return
	}
	if s.refuseAdminViewLaunch(w, r) {
		return
	}
	in, rule, ok := decodeRunScheduleBody(w, r)
	if !ok {
		return
	}
	a, ok := scheduleOwnerAuthority(w, r)
	if !ok {
		return
	}
	now := s.cfg.Now()
	first := rule.firstSlot(now)
	if in.Weekday != nil && *in.Weekday != int(rule.Weekday) {
		// detail is the first start by this server's clock (RFC 3339, UTC), for the console to show and confirm: a
		// weekday alone would leave the console to find the date from its own clock, which may disagree.
		writeJSON(w, http.StatusConflict, errorBody{Error: fmt.Sprintf(runScheduleWeekdayMovedMsg, rule.Weekday), Reason: reasonRunScheduleWeekdayMoved,
			Detail: first.UTC().Format(time.RFC3339)})
		return
	}
	if !s.schedulePreflight(w, r, in.Request, in.TimeZone, false) {
		return
	}
	sc := store.RunSchedule{ID: uuid.New(), Owner: a.Sub, Name: in.Name, Every: rule.Every,
		LocalTime: fmt.Sprintf("%02d:%02d", rule.Hour, rule.Min), TimeZone: in.TimeZone, Request: in.Request,
		Authority: mustJSON(a), AuthorityAt: now, NextAt: first}
	if rule.Every == scheduleEveryWeekly {
		wd := int(rule.Weekday)
		sc.Weekday = &wd
	}
	switch err := st.CreateRunSchedule(r.Context(), sc, runScheduleLimit); {
	case errors.Is(err, store.ErrRunScheduleLimit):
		writeErrorReason(w, http.StatusConflict, reasonRunScheduleLimit, runScheduleLimitMsg)
		return
	case err != nil:
		writeServerError(w, r, "create run schedule", err)
		return
	}
	// A schedule from an assistant draft is marked as a run from one is (assistantProvenance); the runs it books carry none.
	createData := map[string]any{"every": sc.Every, "time": sc.LocalTime, "time_zone": sc.TimeZone, "next_at": sc.NextAt}
	s.stampAssistantProvenance(r, createData, types.AssistantTargetRun, "create", provenanceNewKey)
	s.recordAudit(r.Context(), s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r), "run.schedule.create",
		sc.ID.String(), "success", mustJSON(createData)))
	writeJSON(w, http.StatusCreated, runScheduleViewOf(sc, false))
}

// runScheduleAfterNoChange reads the schedule again after a pause or resume that the store reported as changing
// nothing: a concurrent pause, resume or delete won, and the row read before the call is no longer the state to
// answer with. A schedule that is gone is the 404 any other read of it gets.
func runScheduleAfterNoChange(w http.ResponseWriter, r *http.Request, st runScheduleStore, id uuid.UUID) (store.RunSchedule, bool) {
	sc, err := st.GetRunSchedule(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeErrorReason(w, http.StatusNotFound, reasonRunScheduleNotFound, runScheduleNotFoundMsg)
		return store.RunSchedule{}, false
	}
	if err != nil {
		writeServerError(w, r, "read run schedule", err)
		return store.RunSchedule{}, false
	}
	return sc, true
}

// handlePauseRunSchedule is POST /run-schedules/{id}/pause, for the owner or an operator. A start already booked
// stays booked: it is cancelled on the Runs board.
func (s *Server) handlePauseRunSchedule(w http.ResponseWriter, r *http.Request) {
	st, ok := s.runScheduleStoreOr(w)
	if !ok {
		return
	}
	sc, ok := runScheduleOf(w, r, st)
	if !ok {
		return
	}
	ctx := r.Context()
	caller := oidcHumanFromContext(ctx)
	if sc.Owner != caller && !s.isSecurityOperator(ctx) {
		writeErrorReason(w, http.StatusNotFound, reasonRunScheduleNotFound, runScheduleNotFoundMsg)
		return
	}
	reason := schedulePausedByOwner
	if sc.Owner != caller {
		reason = schedulePausedByAdmin
	}
	row, paused, err := st.PauseRunSchedule(ctx, sc.ID, reason, s.cfg.Now())
	if err != nil {
		writeServerError(w, r, "pause run schedule", err)
		return
	}
	if paused {
		sc = row // as written: a booking committed since the read above is on it
		s.recordAudit(ctx, s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r), "run.schedule.pause",
			sc.ID.String(), "success", mustJSON(map[string]any{"reason": reason})))
	} else if sc, ok = runScheduleAfterNoChange(w, r, st, sc.ID); !ok {
		return
	}
	writeJSON(w, http.StatusOK, runScheduleViewOf(sc, sc.Owner != caller))
}

// handleResumeRunSchedule is POST /run-schedules/{id}/resume, for the owner alone. It runs the create's checks
// again as the caller and stores the caller's authority afresh: this is how a schedule paused for a revocation or
// a changed group recovers.
func (s *Server) handleResumeRunSchedule(w http.ResponseWriter, r *http.Request) {
	if !envEnabled(envScheduledRuns) {
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonScheduledRunsOff, runScheduleResumeOffMsg)
		return
	}
	st, ok := s.runScheduleStoreOr(w)
	if !ok {
		return
	}
	if s.refuseAdminViewLaunch(w, r) {
		return
	}
	a, ok := scheduleOwnerAuthority(w, r)
	if !ok {
		return
	}
	sc, ok := runScheduleOf(w, r, st)
	if !ok {
		return
	}
	if sc.Owner != a.Sub {
		writeErrorReason(w, http.StatusNotFound, reasonRunScheduleNotFound, runScheduleNotFoundMsg)
		return
	}
	if sc.PausedAt == nil {
		writeJSON(w, http.StatusOK, runScheduleViewOf(sc, false))
		return
	}
	rule, err := scheduleRuleOf(sc)
	if err != nil {
		writeServerError(w, r, "read run schedule rule", err)
		return
	}
	if !s.schedulePreflight(w, r, sc.Request, sc.TimeZone, true) {
		return
	}
	now := s.cfg.Now()
	ctx := r.Context()
	got, resumed, err := st.ResumeRunSchedule(ctx, sc.ID, mustJSON(a), now, func(cur store.RunSchedule) time.Time {
		return resumeNext(rule, cur, now)
	})
	if err != nil {
		writeServerError(w, r, "resume run schedule", err)
		return
	}
	if resumed {
		sc = got
		s.recordAudit(ctx, s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r), "run.schedule.resume",
			sc.ID.String(), "success", mustJSON(map[string]any{"next_at": sc.NextAt})))
	} else if sc, ok = runScheduleAfterNoChange(w, r, st, sc.ID); !ok {
		return
	}
	writeJSON(w, http.StatusOK, runScheduleViewOf(sc, false))
}

// resumeNext is the start a resumed schedule is due at, from its row under the resume's lock. A booking not yet settled
// (scheduleBookingHeld: its insert wrote it, or a failed read held it) keeps its slot, even one already passed, so the
// sweep still settles it and a cancel it owes is still recorded on that slot. Otherwise it is the first start after
// now and after the last slot recorded, so a slot already booked or recorded is never settled twice.
func resumeNext(rule scheduleRule, cur store.RunSchedule, now time.Time) time.Time {
	if scheduleBookingHeld(cur) {
		return cur.NextAt
	}
	if cur.LastDueAt != nil && cur.LastDueAt.After(now) {
		now = *cur.LastDueAt
	}
	return rule.nextOccurrence(now)
}

// handleDeleteRunSchedule is DELETE /run-schedules/{id}, for the owner or an operator. A start already booked
// stays booked. A booked run whose cancel the schedule still owes (cancel_pending) has that cancel finished first, as
// the sweep's retry would (retryCancel), since the row is its only retry: while it is still owed the delete is
// refused 409 run_schedule_cancel_pending and the schedule stays, for the sweep to settle
// (store.ErrRunScheduleCancelOwed). The first read decides who may delete; the run.schedule.delete row is built from
// the row the delete removed, so a booking held or recorded in between is named as it was deleted.
func (s *Server) handleDeleteRunSchedule(w http.ResponseWriter, r *http.Request) {
	st, ok := s.runScheduleStoreOr(w)
	if !ok {
		return
	}
	sc, ok := runScheduleOf(w, r, st)
	if !ok {
		return
	}
	ctx := r.Context()
	if sc.Owner != oidcHumanFromContext(ctx) && !s.isSecurityOperator(ctx) {
		writeErrorReason(w, http.StatusNotFound, reasonRunScheduleNotFound, runScheduleNotFoundMsg)
		return
	}
	if strings.HasPrefix(sc.LastOutcome, scheduleOutcomeCancelPending) {
		s.newScheduleSweep(st).retryCancel(ctx, sc)
	}
	deleted, err := st.DeleteRunSchedule(ctx, sc.ID)
	switch {
	case errors.Is(err, store.ErrRunScheduleCancelOwed):
		writeErrorReason(w, http.StatusConflict, reasonRunScheduleCancelPending, runScheduleCancelPendingMsg)
		return
	case err != nil:
		writeServerError(w, r, "delete run schedule", err)
		return
	}
	if deleted != nil {
		data := map[string]any{"owner": deleted.Owner}
		if scheduleBookingHeld(*deleted) { // a booking not yet recorded: no fire row will name it now
			data["run_id"], data["due_at"] = *deleted.LastRunID, deleted.NextAt
		}
		s.recordAudit(ctx, s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r), "run.schedule.delete",
			sc.ID.String(), "success", mustJSON(data)))
	}
	w.WriteHeader(http.StatusNoContent)
}
