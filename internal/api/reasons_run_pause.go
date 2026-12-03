// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// The pause and Resume reasons of a run, kept beside run_pause.go so reasons.go stays under
// scripts/check-file-size.sh's 1000-line gate. reasonsGoFiles lists this file.

// POST /runs/{id}/resume (run_pause.go).
const (
	reasonRunResumeNotRunning = "run_resume_not_running" // the run is not in a resumable state
	reasonRunResumeFailed     = "run_resume_failed"      // thawForExec failed
)

// POST /runs/{id}/pause and the Resume of a person's pause (run_pause_person.go, run_pause_stop.go).
const (
	reasonRunPauseUnsupported      = "run_pause_unsupported"       // neither method keeps this run; the sentence says why
	reasonRunPauseNotRunning       = "run_pause_not_running"       // the run is not RUNNING, is kept, or has no sandbox
	reasonRunPauseInSignin         = "run_pause_in_signin"         // a desktop sign-in is in progress in the run
	reasonRunPauseAlreadyStopped   = "run_pause_already_stopped"   // the run is already paused with its agent stopped
	reasonRunPausedByPerson        = "run_paused_by_person"        // a person paused the run; only Resume resumes it
	reasonRunPauseFailed           = "run_pause_failed"            // a freeze, end or store call failed; a failed flush alone still pauses
	reasonRunPauseStopUnconfirmed  = "run_pause_stop_unconfirmed"  // the agent stopped, but not every MCP server of the run is confirmed stopped yet
	reasonRunPauseChanged          = "run_pause_changed"           // the run's pause changed while Resume was starting
	reasonResumeMoveInFlight       = "resume_move_in_flight"       // a move holds the run; it resumes at its destination
	reasonRunResumeMoveUnreadable  = "run_resume_move_unreadable"  // whether a move holds the run could not be read
	reasonRunResumeInProgress      = "run_resume_in_progress"      // another Resume of this stopped pause is starting it
	reasonRunResumeLocalContained  = "run_resume_local_contained"  // a local operator contained the run on its runner
	reasonRunResumeStopUnconfirmed = "run_resume_stop_unconfirmed" // the stopped agent's exit is not confirmed yet
	reasonRunPauseRevokeFailed     = "run_pause_revoke_failed"     // the stopped pause's credential revoke did not finish; Resume does not start the agent
	reasonRunTokenPriorEpoch       = "run_token_prior_epoch"       // 401: the run token is from before the run's last stopped pause
	reasonRunTokenEpochUnreadable  = "run_token_epoch_unreadable"  // 503: the run's token lineage could not be read
	reasonRunRenewPaused           = "run_renew_paused"            // 503: the run is paused with its agent stopped and its lineage not cut yet; retry
)
