// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// The reasons of a child run's start and their fixed sentences, kept beside run_children.go so reasons.go stays
// under scripts/check-file-size.sh's 1000-line gate. reasonsGoFiles lists this file.

// Child runs (run_children.go).
const (
	reasonChildRunsOff = "child_runs_off" // 403: no profile, or the met limits leave allow_child_runs off
	childRunsOffMsg    = "Child runs are not allowed: the owner's profile does not set allow_child_runs, or did not when this run started."

	reasonChildRunFieldRefused = "child_run_field_refused" // 400: a field a child may not set, or a value wider than the parent's

	reasonChildRunDepthExceeded = "child_run_depth_exceeded" // 409: the parent is three runs below its tree's first run
	childRunDepthExceededMsg    = "A child run cannot start here: the run is already three runs below the first run of its tree."

	reasonChildRunParentEnded = "child_run_parent_ended" // 409: the parent or an ancestor has ended, or the parent is not running
	childRunParentEndedMsg    = "A child run cannot start: the run or one of the runs above it has ended."

	reasonChildRunParentSetupUnknown = "child_run_parent_setup_unknown" // 409: the parent kept no launch setup to copy
	childRunParentSetupUnknownMsg    = "A child run cannot start: the run kept no launch setup to copy."

	reasonChildRunRunnerUnavailable = "child_run_runner_unavailable" // 409: the child cannot run on the parent's runner and pool now
	childRunRunnerUnavailableMsg    = "A child run cannot start: it cannot run on the parent's runner and pool now."

	reasonChildRunOwnerUnresolved = "child_run_owner_unresolved" // 409: the parent's owner is no person with a sign-in on record, can no longer act, or its first run was launched through a portal since revoked
	childRunOwnerUnresolvedMsg    = "A child run cannot start: the run's owner can no longer act, or the portal its first run was launched through was revoked."

	reasonChildRunBudgetUnsupported = "child_run_budget_unsupported" // 409: the tree's token budget cannot be held on this runner
	childRunBudgetUnsupportedMsg    = "A child run cannot start: the tree's model token budget cannot be held on this runner."

	reasonChildRunBudgetUnavailable = "child_run_budget_unavailable" // 503: the first run's or the parent's proxy could not be asked whether it takes a hold now
	childRunBudgetUnavailableMsg    = "A child run cannot start now: the proxy of the first run or the parent could not be asked whether it holds model calls. Try again."

	reasonChildRunBudgetExhausted = "budget_exhausted" // 403: the tree has used its first run's token budget
	childRunBudgetExhaustedMsg    = "A child run cannot start: the tree has used its first run's model token budget."

	reasonChildRunWidens = "child_run_widens" // 403: the child's policy_overlay, or the parent's current authority, asks for more than the owner's current ceiling and the parent allow, or the child's resolved policy is wider than its parent's, or the parent runs a command or adopted workload or a task_mode of exec
	childRunWidensMsg    = "The child's policy_overlay asks for more than the parent and the owner's current ceiling allow."
	childRunWorkloadMsg  = "A child run cannot copy a command or adopted workload."

	reasonChildRunCeilingConflict = "child_run_ceiling_conflict" // 403: the parent's authority and the owner's ceiling leave nothing
	childRunCeilingConflictMsg    = "A child run cannot start: the parent's authority and the owner's current ceiling leave nothing in common."

	reasonChildRunParentUnreadable = "child_run_parent_unreadable" // 503: the parent's policy, proxy config, setup or tree could not be read
	childRunParentUnreadableMsg    = "A child run cannot start: the parent's policy, setup or tree could not be read."

	reasonChildRunNotFound = "child_run_not_found" // 404: the id is no child of the token's run (a missing run, a grandchild, a sibling and an ancestor all look alike)
	childRunNotFoundMsg    = "Child run not found."
)
