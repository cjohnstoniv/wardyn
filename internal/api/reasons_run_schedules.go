// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// The reasons and sentences of the repeating schedule routes (/run-schedules, run_schedule_repeat.go), kept
// beside them. TestReasonDocsMatchReasonsGo and TestNoAdHocErrorBodyOrReasonLiteral read this file through
// reasonsGoFiles.
const (
	reasonRunScheduleInvalid          = "run_schedule_invalid"           // 400: every, time, time_zone or a start field in request, or a list's order or cursor
	reasonRunScheduleOwnerUnsupported = "run_schedule_owner_unsupported" // 422: only a person signed in through SSO keeps a schedule
	reasonRunScheduleLimit            = "run_schedule_limit"             // 409: the owner has the most schedules
	reasonRunScheduleNotFound         = "run_schedule_not_found"         // 404
	reasonRunScheduleWeekdayMoved     = "run_schedule_weekday_moved"     // 409: a weekly schedule's first start fell on another weekday than the one confirmed
	reasonRunScheduleCancelPending    = "run_schedule_cancel_pending"    // 409: a delete while the schedule still owes its booked run's cancel
)

const (
	runScheduleListOrderMsg        = "The only list order is id, and a cursor is the id of the last schedule of the previous page, with order=id."
	runScheduleInvalidMsg          = "A schedule needs every (daily, weekdays or weekly), time (HH:MM) and time_zone (an IANA zone such as Europe/London), and its request carries no start_at."
	runScheduleOwnerUnsupportedMsg = "Only a person signed in with single sign-on can keep a repeating schedule."
	runScheduleLimitMsg            = "You have 20 schedules, the most allowed. Delete one first."
	runScheduleNotFoundMsg         = "No such schedule."
	runScheduleCancelPendingMsg    = "This schedule is still cancelling its last booked run. Delete it again once that is done."
	// runScheduleWeekdayMovedMsg answers a weekly create whose confirmed weekday is not its first start's now; %s is
	// that weekday.
	runScheduleWeekdayMovedMsg = "The first start now falls on %s, not the weekday you confirmed. Check the schedule and create it again."
	// runScheduleResumeOffMsg answers a resume while WARDYN_SCHEDULED_RUNS is off, with reasonScheduledRunsOff.
	runScheduleResumeOffMsg = "Scheduled runs are off on this server, so this schedule can't resume."
	// runScheduleResumeDeniedMsg answers a resume the governance profile's deny_scheduled_runs refuses, with
	// reasonScheduledRunsDenied.
	runScheduleResumeDeniedMsg = "Your team can't schedule runs now, so this schedule can't resume. Ask your admin."
)
