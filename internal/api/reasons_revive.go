// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// The revive-refusal reasons, split out of reasons_routes.go to keep that file
// under scripts/check-file-size.sh's 1000-line gate: the same closed set and
// the same convention as reasons.go, not a second vocabulary.
// TestReasonDocsMatchReasonsGo and TestNoAdHocAuthz read this file too.

// POST /runs/{id}/revive and the admin bulk restart (run_revive.go):
// reviveError's own status+reason+msg replaces its former bare (status, msg)
// pair, so the SAME reason recordAudit already wrote to the audit row for a
// revive refusal (#656 slice 3) now also reaches the wire. One reason per
// distinct revive-refusal cause; a few call sites answer the SAME cause two
// ways (the runner substrate cannot revive at all) and share one on purpose.
const (
	reasonPolicyPreviewRateLimited    = "policy_preview_rate_limited"
	reasonProfileSynthesisBusy        = "profile_synthesis_busy"        // two profile syntheses already run on this replica
	reasonReviveLocalModeNotOwner     = "local_mode_not_owner"          // local mode mints for the run's own owner; nobody else may revive it — the SAME literal this refusal's own audit row already carried
	reasonReviveUnsupportedDeployment = "revive_unsupported_deployment" // this deployment's store has no RunReviver, or configures no runner at all
	// reasonReviveUnsupportedRunner covers three arms that all answer the
	// identical runner.ErrReviveUnsupported fact: the runner does not
	// implement ProxyReviver, a rebooted run's runner does not also implement
	// SandboxStarter, and the run's own CanReplaceProxy check refused with
	// this same sentinel.
	reasonReviveUnsupportedRunner           = "revive_unsupported_runner"
	reasonReviveBulkCannotStartAgent        = "revive_bulk_cannot_start_agent"        // a bulk restart cannot start a stopped agent; only the run's own page can
	reasonReviveAlreadyInProgress           = "revive_already_in_progress"            // another revive of this run is already running
	reasonReviveLiveTooSoon                 = "revive_live_too_soon"                  // a live run's proxy was replaced less than reviveLiveEvery ago
	reasonReviveContainmentRecovering       = "revive_containment_recovering"         // the run's runner held it contained; a recovery is queued for its next session
	reasonReviveLocalContained              = "revive_local_contained"                // a local operator contained the run on its runner; only ending it clears that
	reasonReviveMintIdentityFailed          = "revive_mint_identity_failed"           // minting the fresh run token failed
	reasonReviveEncodeConfigFailed          = "revive_encode_config_failed"           // the rewritten proxy config would not marshal to JSON
	reasonRevivePullImageFailed             = "revive_pull_image_failed"              // the proxy image could not be pulled
	reasonReviveClaimFailed                 = "revive_claim_failed"                   // the claim that marks the run revived failed
	reasonReviveRunChanged                  = "revive_run_changed"                    // the run ended, was lost again, or was revived elsewhere mid-request
	reasonReviveProxyKeptCurrent            = "revive_proxy_kept_current"             // the old proxy was never touched; a still-live run keeps it after a failed replace
	reasonReviveProxyReplaceFailedLost      = "revive_proxy_replace_failed_lost"      // the proxy could not be replaced, so the run has no egress and is lost again
	reasonReviveAgentStartFailedLost        = "revive_agent_start_failed_lost"        // the agent could not be started behind the new proxy, so the run is lost again
	reasonReviveRecoveryUnresolved          = "revive_recovery_unresolved"            // the revive failed and the run could not be recorded as lost; its proxy is stopped and a sweep recovers it
	reasonReviveSubstrateUnreadable         = "revive_substrate_unreadable"           // the run's substrate could not answer whether it can replace a proxy
	reasonReviveModelBudgetUnread           = "revive_model_budget_unread"            // the run's model usage could not be read, so its model budget could not be carried
	reasonReviveConfigNotStored             = "revive_config_not_stored"              // no proxy config is stored for this run (it predates this release, or none is kept)
	reasonReviveConfigUnreadable            = "revive_config_unreadable"              // the stored proxy config could not be read
	reasonReviveConfigDoesNotLoad           = "revive_config_does_not_load"           // the stored proxy config, or the one the revive would start the new proxy with, failed to parse or validate
	reasonReviveNotRunning                  = "revive_not_running"                    // the run is not in the RUNNING state, or has no sandbox
	reasonReviveEndedFilesGone              = "revive_ended_files_gone"               // the run ended and its files are no longer kept
	reasonRevivePastEnd                     = "revive_past_end"                       // the run has passed its scheduled end; extend it first
	reasonReviveMaxAge                      = "revive_max_age"                        // the run has reached its maximum age, which no extension moves; start a new run
	reasonReviveEndedTaskRun                = "revive_ended_task_run"                 // a task run's agent cannot be started again once it has ended
	reasonReviveGPUAgentStart               = "revive_gpu_agent_start"                // a GPU run's stopped agent is not started again
	reasonReviveRebootAgentStopped          = "revive_reboot_agent_stopped"           // the run was lost to a reboot; only its own page can start its agent again
	reasonReviveEndedAgentStopped           = "revive_ended_agent_stopped"            // the run has ended and its agent is stopped; only its own page can start it again
	reasonReviveUnknownLostReason           = "revive_unknown_lost_reason"            // the run's lost_reason is not one revive recognizes
	reasonReviveAgentStatusUnreadable       = "revive_agent_status_unreadable"        // the run's agent status could not be probed
	reasonReviveConfigRunMismatch           = "revive_config_run_mismatch"            // the stored proxy config names a different run than the one being revived
	reasonReviveCeilingDeniesGitBroker      = "revive_ceiling_denies_git_broker"      // the owner's current governance profile now denies GitHub, which the run's git broker needs
	reasonReviveCeilingDeniesAzureCLI       = "revive_ceiling_denies_azure_cli"       // the owner's current governance profile now denies Azure Resource Manager, which the run's Azure CLI door needs
	reasonReviveCeilingDeniesKubectlCLI     = "revive_ceiling_denies_kubectl_cli"     // the owner's current governance profile now denies the API server the run's kubectl door needs
	reasonReviveOwnerAuthorityUnreadable    = "revive_owner_authority_unreadable"     // the owner's launch-door or model-credential re-check, or the read of the run's git_pat grants for its brokered set, could not be completed
	reasonReviveAdminRestartCountInvalid    = "revive_admin_restart_count_invalid"    // run_ids named none, or more than the bulk maximum
	reasonReviveProxyWindowStoreUnavailable = "revive_proxy_window_store_unavailable" // this store cannot list run proxy releases
	reasonRunCapacityStoreUnavailable       = "run_capacity_store_unavailable"        // this store cannot report fleet capacity
	reasonRevivePausedByPerson              = "revive_run_paused"                     // a person paused the run with its agent stopped; only Resume starts it
	reasonReviveParentEnded                 = "revive_parent_ended"                   // a child run whose parent or an ancestor has ended
)

// reasonReviveRunnerUpdateNeeded: a container run on a connected Docker runner older than 0.10.0-rc.20
// (no ProxyFence) is not revived or live-edited; the runner is updated first.
const reasonReviveRunnerUpdateNeeded = "revive_runner_update_needed"

// Image admission at revive (run_revive_image.go).
const reasonReviveImageNotAdmitted = "revive_image_not_admitted" // the image is held (images.admission enforce, or a profile's required_image_signers) and the run's create pinned no checked digest: started before admission was enforced, or in audit mode

// PATCH /runs/{id}/egress, the live egress edit (run_egress_edit.go). A refusal from the revive path
// it runs through keeps that path's own reason.
const (
	reasonEgressEditInvalid       = "egress_edit_invalid"         // the body names no host, too many, or an entry the proxy cannot match
	reasonEgressEditRunNotLive    = "egress_edit_run_not_live"    // the run is not running, has no sandbox, or is lost
	reasonEgressEditInProgress    = "egress_edit_in_progress"     // another egress edit of this run has not answered yet
	reasonEgressEditHostNotListed = "egress_edit_host_not_listed" // a remove_hosts entry is not an entry on the run's allowlist
	reasonEgressEditUnsupported   = "egress_edit_unsupported"     // no readback in the store, a substrate that cannot hash what it hands a proxy, a Kubernetes edit the running proxy cannot take in place, or a Kubernetes runner older than 0.10.1
	reasonEgressEditLegacyProxy   = "egress_edit_legacy_proxy"    // the run's runner or proxy image is known to be older than firstRenewGateRelease
	reasonEgressEditUnconfirmed   = "egress_edit_unconfirmed"     // the new proxy did not confirm the edit; its stop is confirmed
	reasonEgressEditSuperseded    = "egress_edit_superseded"      // another revive replaced the edit's proxy start before it confirmed
	// reasonEgressEditContainmentUnresolved: the new proxy did not confirm the edit, and its stop is not confirmed yet.
	reasonEgressEditContainmentUnresolved = "egress_edit_containment_unresolved"
	reasonEgressEditNoNetwork             = "egress_edit_no_network" // 409: a No network run's edit; it has nothing to narrow
)
