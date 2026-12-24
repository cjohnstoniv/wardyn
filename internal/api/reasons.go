// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// The machine-readable refusal reasons the credential-injection lanes (Azure DevOps, AWS SSO, Bedrock bearer) send on the
// wire beside their human sentence: internal/api's half of client.APIError.Reason (#204, #656). docs/sdk.md documents this
// set. By convention a lane's refusal picks one of these rather than an ad-hoc string, and a lane that shares a SHAPE with
// another (a hold gone terminal, an approval store that could not be read) shares its reason too. Nothing enforces the
// convention yet: the fail() closures take a plain string, and the Azure DevOps redemption passes ADOEntraFailure's own
// values (ado_entra_store.go) through unchanged; #656's guard-test item is where that check lands.
//
// Reason coverage is swept lane by lane (#656), so this set grows as each lane converts. A reason only one lane sends still
// lives here, so the next lane picks from the same vocabulary rather than starting a second one. The set continues in
// reasons_routes.go (this file hit scripts/check-file-size.sh's 1000-line gate); TestReasonDocsMatchReasonsGo and
// TestNoAdHocAuthz read both files.
const (
	// Shared by every lane's resolve arm: the dispatch-time-snapshot family
	// of refusals (I1-I3 in the Azure DevOps and AWS SSO doc comments).
	reasonMissingScopeSnapshot = "missing_scope_snapshot" // the grant names no dispatch-time snapshot
	reasonOwnerNotCaller       = "owner_not_caller"       // the snapshot's owner is not the run token's own subject
	reasonRosterUnreadable     = "roster_unreadable"      // the site configuration could not be read
	reasonScopeChanged         = "scope_changed"          // the live roster has drifted from the dispatch-time snapshot
	reasonRunUnreadable        = "run_unreadable"         // the run row itself could not be read
	reasonStoreError           = "store_error"            // the credential store read failed

	// Azure DevOps resolve only.
	reasonHostNotOrganisation = "host_not_organisation" // the requested host is outside the snapshot's organisation
	reasonTokenMode           = "token_mode"            // dispatch chose the bearer-key lane, not per-user Entra
	reasonSigninUnconfigured  = "signin_unconfigured"   // no Entra app registration for this organisation
	reasonSigninUnreadable    = "signin_unreadable"     // the Entra roster row could not be read
	reasonBearerMintScopes    = "mint_scopes"           // S2: the Entra bearer could create personal access tokens
	reasonBearerScopeUnknown  = "scope_unknown"         // S2: the authority reported no granted scope for the bearer

	// Azure DevOps personal access token creation (ado_pat_contract.go).
	reasonADOPATPolicyBlocked  = "ado_pat_policy_blocked"  // the organisation restricts who may create tokens
	reasonADOPATLifespanPolicy = "ado_pat_lifespan_policy" // the requested life is above the organisation's maximum
	reasonADOPATConsentNeeded  = "ado_pat_consent_needed"  // the sign-in's grant cannot create tokens: consent or scope is missing
	reasonADOPATMintRefused    = "ado_pat_mint_refused"    // any other refusal from the token API
	reasonADOPATUnavailable    = "ado_pat_unavailable"     // this deployment cannot create a run's personal access token
	reasonADOPATRunInactive    = "ado_pat_run_inactive"    // the run is paused or has ended, so no token is created for it
	reasonADOPATRunUnmasked    = "ado_pat_run_unmasked"    // the run started before runs kept a masking manifest, so no token is created for it

	// AWS SSO resolve only.
	reasonSSOHostNotPortal = "sso_host_not_portal" // the requested host is outside the credential's own SSO portal

	// The Azure DevOps capability-escalation chain and the sign-in/consent
	// HOLD chain — shared with AWS SSO's re-auth hold below, because both
	// are the same shape: an approval-backed hold that can go terminal, hit
	// its per-run cap, or fail to even raise.
	reasonCapabilityNotGrantable   = "capability_not_grantable"
	reasonApprovalsUnreadable      = "approvals_unreadable"
	reasonCapabilityAboveCeiling   = "capability_above_ceiling"
	reasonApprovalMismatch         = "approval_mismatch"
	reasonCapabilityDenied         = "capability_denied"
	reasonCapabilityClosed         = "capability_closed"
	reasonCapabilityAlwaysDeny     = "capability_always_deny"
	reasonCapabilityHoldsExhausted = "capability_holds_exhausted"
	reasonRaiseFailed              = "raise_failed"
	reasonCapabilityReview         = "capability_review"
	reasonOnceUnspendable          = "once_unspendable"

	// The hold-chain terminal/exhausted pair, shared by the Azure DevOps
	// sign-in hold and the AWS SSO re-auth hold — see reasonRaiseFailed and
	// reasonApprovalsUnreadable above for the other two members of this
	// shape.
	reasonSigninClosed         = "signin_closed"
	reasonSigninHoldsExhausted = "signin_holds_exhausted"

	// POST /runs with a launch preset (presets.go, #1143).
	reasonPresetUnknown       = "preset_unknown"                // no such preset, or not open to the caller's user type
	reasonPresetField         = "preset_field_not_per_launch"   // a field other than title/task set beside preset
	reasonPresetVersionMoved  = "preset_version_changed"        // the pinned preset_version is not the current one
	reasonPresetVersionNoName = "preset_version_without_preset" // preset_version with no preset

	// #656 slice 1 — GET/POST /approvals and its decide/push-content arms.
	// Shared across kinds because the shape ("the named approval row could
	// not be loaded at all") is the same regardless of which decide arm asked.
	reasonApprovalNotFound             = "approval_not_found"              // the approval row does not exist, or the caller may not see it
	reasonInvalidApprovalState         = "invalid_approval_state"          // ?state= is not one of the closed set
	reasonInvalidRunIDParam            = "invalid_run_id_param"            // ?run_id= does not parse as a UUID
	reasonListingUnscopedBackend       = "listing_unscoped_backend"        // the store backend cannot scope this listing to the caller's own runs (approvals AND runs listings — same missing capability)
	reasonApprovalRunEnded             = "approval_run_ended"              // the run ended before the approval was decided; it was auto-cancelled
	reasonApprovalRunPastLifetime      = "approval_run_past_lifetime"      // the run reached its lifetime cap before the approval was decided; the sweep that ends it cancels the approval
	reasonCredentialReauthNotDecidable = "credential_reauth_not_decidable" // a credential-reauth approval is resolved by signing in again, not Approve/Deny
	reasonDecisionScopeInvalidForKind  = "decision_scope_invalid_for_kind" // decision_scope was sent on an approval kind that does not accept one
	reasonTakeoverNotDecidable         = "takeover_not_decidable"          // a takeover request is answered by taking over or declining, not Approve/Deny
	reasonNotATakeoverRequest          = "not_a_takeover_request"          // take over, hand back or decline named an approval of another kind
	reasonTakeoverNotHolder            = "takeover_not_holder"             // hand back by someone who does not have control
	reasonApprovalAlreadyDecided       = "approval_already_decided"        // the approval was already approved or denied
	reasonInvalidRequestBody           = "invalid_request_body"            // the JSON body did not decode
	reasonInvalidViewParam             = "invalid_view_param"              // ?view= is not one of "", "user", "admin" (approvals AND runs listings)
	reasonEgressSecondHumanLocalMode   = "egress_second_human_local_mode"  // WARDYN_EGRESS_SECOND_HUMAN or WARDYN_CAPABILITY_SECOND_HUMAN cannot be enforced with nobody authenticated (local mode)

	// The `decision_scope=always` persistence path (approvals.go): a
	// permanent approved-egress entry has its own small validation chain,
	// each arm a distinct reason so a client can tell WHICH condition failed.
	reasonInvalidDecisionScope           = "invalid_decision_scope"            // decision_scope is not one of once|run|until|always
	reasonDecisionScopeUntilNeedsExpiry  = "decision_scope_until_needs_expiry" // scope=until with no decision_expires_at
	reasonDecisionExpiryInPast           = "decision_expiry_in_past"           // decision_expires_at is not in the future
	reasonDecisionExpiryTooFar           = "decision_expiry_too_far"           // decision_expires_at is more than 30d out
	reasonDecisionExpiryWithoutUntil     = "decision_expiry_without_until"     // decision_expires_at set without scope=until
	reasonDecisionScopeAlwaysUnavailable = "decision_scope_always_unavailable" // this backend has no store to persist an always-entry to
	reasonDecisionAlwaysNoWorkspaceLink  = "decision_always_no_workspace_link" // the run this approval is on names no workspace to persist against
	reasonDecisionAlwaysInvalidHost      = "decision_always_invalid_host"      // the approval's host is not a plain lowercase host
	reasonDecisionAlwaysWorkspaceGone    = "decision_always_workspace_gone"    // the run's recorded workspace no longer exists
	reasonDecisionAlwaysHostBuiltin      = "decision_always_host_builtin"      // the host is already routed/wired in by construction; an always-entry is never consulted
	reasonDecisionAlwaysHostDenied       = "decision_always_host_denied"       // the host is on this deployment's permanent-egress reject list

	// Push-content review (approvals_push.go).
	reasonInvalidPushScope       = "invalid_push_scope"         // requested_scope failed PushContentScope.Validate or set a server-only field
	reasonInvalidPushPathList    = "invalid_push_path_list"     // path_list does not verify against the requested scope
	reasonPushContentUnattended  = "push_content_unattended"    // the run is unattended, so a push needing review is refused rather than held
	reasonPushPathListCapReached = "push_path_list_cap_reached" // the run already holds the maximum number of pending push path lists
	reasonPushNotHeld            = "push_not_held"              // the named approval is not a held push_content approval
	// reasonPushPathListsRequirePostgres also covers approvals_push.go's earlier
	// "run store unavailable" arm (#656 L1 fold): both fire on the identical
	// s.cfg.Store == nil / not-a-*Store cause, one route apart, so one reason.
	reasonPushPathListsRequirePostgres = "push_path_lists_require_postgres" // this backend has no Postgres-backed run/push-path-list store configured

	// #656 slice 1 — POST /runs and its field/policy validation.
	//
	// seedRequestWorkspace's workspace_id resolution (#656 M1: five distinct
	// causes used to share reasonWorkspaceSeedFailed; split so a caller can
	// tell "no store" from "no base image" from "conflicts with the policy").
	reasonWorkspaceSeedStoreUnavailable    = "workspace_seed_store_unavailable"     // workspace_id was sent but this backend has no store configured
	reasonWorkspaceSeedUnreadable          = "workspace_seed_unreadable"            // the named workspace could not be read
	reasonWorkspaceSeedSourceTargetInvalid = "workspace_seed_source_target_invalid" // a stored source's target fails the authored-target deny-list
	reasonWorkspaceSeedNoBaseImage         = "workspace_seed_no_base_image"         // an exec run named a workspace with no base image and no --agent/--image
	reasonWorkspaceSeedPolicyConflict      = "workspace_seed_policy_conflict"       // the seeded sources collide with the policy's own mount/repo targets, or a policy mount would land on files the server places itself
	// The 0.9 New Run request contract (run_contract.go): fields the console's
	// panels send beyond today's. The workspace refusals' sentences are
	// workspace_refusals.go's, with a TypeScript twin.
	reasonPlacementInvalid        = "placement_invalid"          // placement is neither remote nor local, or runner_id has no local placement
	reasonWorkspaceTargetInvalid  = "workspace_target_invalid"   // a workspace selection's target is not an absolute, cleaned path under /home/agent
	reasonWorkspaceTargetOverlap  = "workspace_target_overlap"   // two different workspaces' targets are equal or nested (a drive's included), or two repositories clone into one directory
	reasonWorkspacePinConflict    = "workspace_pin_conflict"     // the attached workspaces pin two different model providers
	reasonImageConflict           = "image_conflict"             // the attached workspaces use two different base images: a refusal about the run's image, not a workspace field
	reasonImageDigestRequired     = "image_digest_required"      // images.require_digest is on and a member's image is not pinned by digest (image@sha256:<digest>)
	reasonAllowedImageInvalid     = "allowed_image_invalid"      // allowed_image is malformed, or is combined with image or devcontainer_repo
	reasonWorkspaceADOOrgConflict = "workspace_ado_org_conflict" // the attached workspaces use two Azure DevOps organisations
	reasonResourcesInvalid        = "resources_invalid"          // resources carries a negative or absurd CPU or memory value
	reasonOverrideInvalid         = "override_invalid"           // an overrides entry is malformed
	reasonOverrideRefused         = "override_refused"           // an override the narrowing table never allows from a request
	reasonRequestFieldUnavailable = "request_field_unavailable"  // a field that changes the run's posture, which this server cannot honour yet: refused, never dropped
	// The run's attached workspaces (run_attachments.go).
	reasonWorkspaceSelectionInvalid = "workspace_selection_invalid" // workspaces[] names an id twice or a malformed one, or workspace_id is not workspaces[0]
	reasonWorkspaceRepoUnknown      = "workspace_repo_unknown"      // a workspaces[].repos entry names a repository the workspace does not carry
	reasonRunRefInvalid             = "run_ref_invalid"             // a workspaces[].repos entry is malformed: a repo named twice, or a ref that is not a branch, tag or commit name
	// validateImageBuildRequest (#656 M1: split from reasonInvalidImageBuildRequest,
	// one cause was the caller's own request shape, the other a deployment
	// capability neither request field can fix).
	reasonImageDevcontainerExclusive = "image_devcontainer_exclusive" // image and devcontainer_repo were both set
	reasonImageBuilderUnavailable    = "image_builder_unavailable"    // a custom image was requested but this control plane has no image builder wired
	// The policy overlay (run_policy_overlay.go): a document's partial policy laid onto the caller's default.
	reasonPolicyOverlayInvalid  = "policy_overlay_invalid"  // policy_overlay is not a non-empty object of carried policy keys with usable values
	reasonPolicyOverlayConflict = "policy_overlay_conflict" // policy_overlay was sent beside policy_id or inline_policy
	// Extra containers (run_containers.go): the request's containers, refused by their shape or the run's size.
	reasonRunContainersInvalid    = "run_containers_invalid"     // a containers entry is malformed: name, image pin, command, ports or resources
	reasonRunContainersOverBudget = "run_containers_over_budget" // the extra containers leave the agent less than its floor of the run's size
	// The 0.9 run-mode contract (run_mode.go): what a person is starting. The
	// sentences are run_mode_refusals.go's, with a TypeScript twin.
	reasonRunModeRequired    = "run_mode_required"    // a new client's mode or background workload is unset, and is never inferred
	reasonRunModeInvalid     = "run_mode_invalid"     // a run-mode carrier is malformed
	reasonRunModeConflict    = "run_mode_conflict"    // run-mode carriers contradict each other, or an older field that replaced them
	reasonStartFolderInvalid = "start_folder_invalid" // start_folder is malformed, names an attachment the run lacks, or escapes its mount
	reasonRunBackgroundOnly  = "run_background_only"  // a background run has no interactive door: attach, interactive exec, SSH, UI gateway, desktop
	// Several agents in one background run (run_multi_agent.go).
	reasonMultiAgentTasksOff = "multi_agent_tasks_off" // tools[].task while WARDYN_MULTI_AGENT_TASKS is off
	// The main drive (run_main_drive.go). The sentence is mainDriveUnenforceableMsg's, with a TypeScript twin.
	reasonMainDriveUnenforceable = "main_drive_unenforceable" // the run's policy writes a disk size the runner it lands on cannot cap
	// The run shape (run_shape.go): New Run's choice, checked against the carriers.
	reasonRunShapeConflict = "run_shape_conflict" // shape does not fit the run's experience, workload or tools
	// A service (run_service.go): a background command kept running.
	reasonRunServiceShape = "run_service_shape" // service rides a run that is not a background command
	// An application run whose declared app the resolved policy strips (governance_run_doors.go).
	reasonRunApplicationUIAppsDenied = "run_application_ui_apps_denied" // shape application declares an app the profile's deny_ui_apps removes
	// The harness set (run_harness_set.go): the harnesses a run includes and the
	// image that carries them. Each body names the harness in `tool`.
	reasonHarnessNotInstalled      = "harness_not_installed"      // a run-mode request includes a harness no sandbox image here carries
	reasonHarnessSetNoImage        = "harness_set_no_image"       // no declared sandbox image carries every included harness
	reasonHarnessSetCustomImage    = "harness_set_custom_image"   // a run with two or more harnesses names a custom image
	reasonHarnessProvidersConflict = "harness_providers_conflict" // two harnesses' different model providers share an injection host, or two Azure Foundry providers
	// validateWorkspaceSources / authorizeSpecWorkspaceSources (#656 M1: split
	// from reasonWorkspaceSourcesInvalid/reasonWorkspaceSourcesUnauthorized —
	// except the not-onboarded arm, which STAYS one shared reason across both
	// functions on purpose, H1: a distinguishable reason there would be exactly
	// the cross-member existence oracle authorizeSpecWorkspaceSources' own doc
	// comment says the byte-identical SENTENCE already closes).
	reasonWorkspaceSourcesStoreUnavailable     = "workspace_sources_store_unavailable"      // workspace onboarding needs a store, and this backend has none
	reasonWorkspaceSourcesListUnavailable      = "workspace_sources_list_unavailable"       // the workspace list could not be read to resolve sources against
	reasonWorkspaceSourceNotOnboarded          = "workspace_source_not_onboarded"           // the source is not onboarded — SHARED, see the doc comment above
	reasonWorkspaceSourceMountNotAllowed       = "workspace_source_mount_not_allowed"       // the source IS onboarded, but the member-safe mount gate refuses it, for a member or for an operator's scan of a folder inside a member workspace root or attached by a member's workspace
	reasonWorkspaceSourceRunnerUnavailable     = "workspace_source_runner_unavailable"      // a folder is bound to a runner that is revoked, gone, or not the workspace owner's
	reasonWorkspaceSessionRunnerBound          = "workspace_session_runner_bound"           // record/verify runs on Wardyn's own executor, which never binds a folder on a runner
	reasonRunnerCapabilitiesUnavailable        = "runner_capabilities_unavailable"          // the runner's advertised capabilities could not be read
	reasonConfinementClassConflict             = "confinement_class_conflict"               // the requested confinement_class conflicts with the resolved policy
	reasonConfinementClassUnsupported          = "confinement_class_unsupported"            // the runner does not advertise the enforced confinement class
	reasonRunGrantsRequireSPIRE                = "run_grants_require_spire"                 // the policy names a grant (e.g. cloud_sts) the embedded identity provider cannot issue
	reasonRunFieldTooLong                      = "run_field_too_long"                       // task/agent exceeds its max length
	reasonRunFieldControlChar                  = "run_field_control_char"                   // task/agent contains a disallowed control character
	reasonAgentRequired                        = "agent_required"                           // no agent, and no image/workspace to run one in instead
	reasonAgentNotEnabled                      = "agent_not_enabled"                        // the named agent is not enabled in this deployment's site config
	reasonRunTaskReserved                      = "run_task_reserved"                        // task names a server-reserved value (e.g. a probe/verify sentinel)
	reasonConfinementClassUnknown              = "confinement_class_unknown"                // confinement_class is not CC1/CC2/CC3
	reasonTaskModeUnknown                      = "task_mode_unknown"                        // task_mode is not "harness" or "exec"
	reasonLocalFolderInvalid                   = "local_folder_invalid"                     // local_folder's name or remote_dir is malformed
	reasonLocalFolderUnsupported               = "local_folder_unsupported"                 // local_folder on a run or deployment that cannot hold the agent for it
	reasonComputerFoldersOff                   = "computer_folders_off"                     // WARDYN_COMPUTER_FOLDERS is off: no folder from a personal computer
	reasonComputerRunnerOffline                = "computer_runner_offline"                  // the runner holding the folder is not connected, or did not answer
	reasonComputerRunnerNoFolders              = "computer_runner_no_folders"               // the runner does not share folders (older than 0.10, or not --substrate folders)
	reasonComputerFolderRefused                = "computer_folder_refused"                  // the runner refused that path (outside its roots, a symlink, a credential folder)
	reasonMachineKindUnknown                   = "machine_kind_unknown"                     // machine_kind is not "container" or "linux_vm"
	reasonMacOSBaseInvalid                     = "macos_base_invalid"                       // macos_base on a run that is not a macOS VM, or not a base name
	reasonInteractiveStartUnknown              = "interactive_start_unknown"                // interactive_start is not "shell" or "agent"
	reasonToolApprovalsUnknown                 = "tool_approvals_unknown"                   // tool_approvals is not "auto" or "hold"
	reasonToolApprovalsHoldUnsupportedAgent    = "tool_approvals_hold_unsupported_agent"    // tool_approvals=hold on an agent with no external tool-approval contract (codex-cli)
	reasonToolApprovalsHoldInteractiveConflict = "tool_approvals_hold_interactive_conflict" // tool_approvals=hold on an interactive run, whose tool use is already supervised in the attach pane
	reasonHarnessInnerWallsLooser              = "harness_inner_walls_looser"               // the policy's harness_inner_walls is looser than the walls the run's harness launches with
	reasonHarnessInnerWallsUnmet               = "harness_inner_walls_unmet"                // the run cannot launch with the policy's harness_inner_walls on its harness and lane
	reasonHarnessSandboxUnavailable            = "harness_sandbox_unavailable"              // harness_inner_walls.sandbox_mode names a harness sandbox mode, which cannot start at the run's confinement class
	reasonManagedSettingsUndelivered           = "managed_settings_undelivered"             // a hold governance or the run's policy imposed needs Claude Code's managed settings, which the run's runner cannot deliver or vouch for
	reasonDesktopTransferBlocked               = "desktop_transfer_blocked"                 // the run's desktop rules block this file direction
	reasonDesktopTransferTooLarge              = "desktop_transfer_too_large"               // the upload is over the desktop upload limit
	reasonDesktopTransferBadRequest            = "desktop_transfer_bad_request"             // the file name is not a plain name, or the upload has no Content-Length
	reasonDesktopTransferUnavailable           = "desktop_transfer_unavailable"             // the run declares no UI app, so it has no desktop
	reasonDesktopTransferNotFound              = "desktop_transfer_not_found"               // no regular file of that name in the transfer folder
	reasonDesktopTransferFailed                = "desktop_transfer_failed"                  // the in-sandbox half of a transfer failed
	reasonDesktopRulesUnreadable               = "desktop_rules_unreadable"                 // the run's desktop rules could not be read (a failed read, or no recorded policy): the desktop socket and the Files panel refuse
	reasonIntegrationIDRetired                 = "integration_id_retired"                   // integration_id no longer chooses a model credential; a run's model provider does
	reasonRunKillAlreadyTerminal               = "run_kill_already_terminal"                // the run is already in a terminal state other than killed
	reasonRunKillStateChanged                  = "run_kill_state_changed"                   // the run ended or kept moving between the read and the write
	reasonRunKillStarted                       = "run_kill_started"                         // a kill with not_started=true found the run past QUEUED: nothing was ended
	reasonRunMaxWaitInvalid                    = "run_max_wait_invalid"                     // max_wait_sec is below 1
	reasonRunQueued                            = "run_queued"                               // the run is waiting for a slot in its pool: its end is set when it starts
	// Watching a background macOS run's desktop (run_background_watch.go, run_background_watch_limit.go). A
	// profile's deny_background_desktop_watch answers as governance_unit. Kept out of the run-mode block above.
	reasonRunBackgroundWatchSiteOff       = "run_background_watch_site_off"       // macos_vm.allow_background_watch is false: no one may watch a background desktop on this install
	reasonRunBackgroundWatchNotBackground = "run_background_watch_not_background" // the run is not a background task: its desktop has its own door
	reasonRunBackgroundWatchOldBoot       = "run_background_watch_old_boot"       // the run's boot predates asking its helper to force the desktop view only
	reasonRunBackgroundWatchUnconfirmed   = "run_background_watch_unconfirmed"    // no report that this boot's desktop is forced view only, or the Mac's caps don't say observe
	reasonRunBackgroundWatchOffline       = "run_background_watch_offline"        // the run's runner is not connected, so its caps can't be read
	reasonRunBackgroundWatchControl       = "run_background_watch_control"        // the run's Mac offers desktop control, which a watch does not open
	reasonRunBackgroundWatchPaused        = "run_background_watch_paused"         // the run is paused, and a watch never wakes it

	// An attended window onto a macOS VM run (run_mac_window.go). A profile's deny_ui_apps or deny_interactive
	// answers as governance_unit, and an agent whose desktop sign-ins are Not allowed as desktop_sign_ins_off.
	reasonMacWindowSiteOff        = "mac_window_site_off"        // macos_vm.allow_attended_window is not true: no window on this install
	reasonMacWindowNotMacOSVM     = "mac_window_not_macos_vm"    // the run is not a macOS VM run
	reasonMacWindowNotYourMac     = "mac_window_not_your_mac"    // the run is not on a Mac whose runner the caller registered
	reasonMacWindowUnrecorded     = "mac_window_unrecorded"      // the run's recording level is Screen and actions, and a window on the Mac isn't recorded
	reasonMacWindowOffline        = "mac_window_offline"         // the run's runner is not connected
	reasonMacWindowRunnerTooOld   = "mac_window_runner_too_old"  // the runner's caps say it can't open a window
	reasonMacWindowDesktopControl = "mac_window_desktop_control" // a browser desktop that had control of the run did not close in time: one keyboard at a time
	reasonMacWindowPaused         = "mac_window_paused"          // the run is paused
	reasonMacWindowPreparing      = "mac_window_preparing"       // the run is still being prepared
	reasonMacWindowNotHere        = "mac_window_not_here"        // the runner is connected through another server, and nothing routes the call there
	reasonMacWindowOpen           = "mac_window_open"            // the run already has a window open
	reasonMacWindowNotAtMac       = "mac_window_not_at_mac"      // the person isn't signed in at the Mac's screen, or it is locked
	reasonMacWindowLockUnknown    = "mac_window_lock_unknown"    // the Mac can't tell whether its screen is locked, so the window fails closed
	reasonMacWindowRevoked        = "mac_window_revoked"         // the caller's session was cut off
	reasonMacWindowFailed         = "mac_window_failed"          // the runner could not open the window
	reasonDesktopWindowInvalid    = "desktop_window_invalid"     // desktop_window is not "at_start", or is on a run that is not a macOS VM

	// One-time scheduled runs (run_schedule.go): start_at on a create. Kept out of the run-mode block above,
	// which ui/src/app/lib/run-mode-refusals.test.ts reads as the run-mode set.
	reasonScheduledRunsOff         = "scheduled_runs_off"         // start_at sent while WARDYN_SCHEDULED_RUNS is off
	reasonScheduledRunsUnavailable = "scheduled_runs_unavailable" // start_at on a deployment that places no runs, so no queue can hold it
	reasonStartAtInvalid           = "start_at_invalid"           // start_at or start_time_zone is malformed, or one is sent without the other
	reasonStartAtPast              = "start_at_past"              // start_at is not in the future
	reasonStartAtTooFar            = "start_at_too_far"           // start_at is later than 7 days less the run's wait

	// POST /runs/{id}/revive and each run's result in POST /admin/runs/restart
	// (#1342): the run's substrate cannot replace a proxy in place
	// (runner.ErrReviveUnsupported; on Kubernetes, only a server-cluster run
	// lost in an outage and kept with its proxy stopped can be revived).
	// Nothing changed; stop the run and start a new one.
	reasonReviveUnsupported = "revive_unsupported"

	// Policy readback (run_proxy_readback.go). POST /runs/{id}/revive: a start that must confirm its
	// policy on a substrate that cannot answer the new proxy's config hash (409, nothing changed); a
	// new proxy that did not confirm it, so the run is lost again (502). POST /internal/proxy/loaded:
	// a report whose body is not a config hash (400), or one the store could not record (503).
	reasonReviveReadbackUnsupported   = "revive_readback_unsupported"
	reasonRevivePolicyUnconfirmedLost = "revive_policy_unconfirmed_lost"
	reasonProxyReportInvalid          = "proxy_report_invalid"
	reasonProxyReportUnrecorded       = "proxy_report_unrecorded" // the report could not be stored (503); the proxy retries

	// GET /runs list filters (runs_list_filter.go) and GET /runs/policy-history paging (runs_policy.go): one
	// reason per rejected query parameter.
	reasonInvalidOwnerParam         = "invalid_owner_param"          // ?owner= is not "", "me", or "all"
	reasonInvalidStatusParam        = "invalid_status_param"         // ?status= names a value outside the closed set
	reasonStatusNeedsExclusive      = "status_needs_exclusive"       // status=needs was combined with another status value
	reasonStatusNeedsRequiresView   = "status_needs_requires_view"   // status=needs requires view=user or view=admin
	reasonInvalidEndedWithinParam   = "invalid_ended_within_param"   // ?ended_within= is not one of the closed durations
	reasonInvalidIncludeKilledParam = "invalid_include_killed_param" // ?include_killed= is not "", "0", or "1"
	reasonInvalidSponsoredParam     = "invalid_sponsored_param"      // ?sponsored= is not "" or "exclude"
	reasonInvalidNoEndParam         = "invalid_no_end_param"         // ?no_end= is not "", "0", or "1"
	reasonInvalidServiceParam       = "invalid_service_param"        // ?service= is present and not "0" or "1"
	reasonInvalidCountsParam        = "invalid_counts_param"         // ?counts= is not "" or "skip"
	reasonInvalidEndedAfterParam    = "invalid_ended_after_param"    // ?ended_after= is not an RFC 3339 time
	reasonRunsSearchQueryTooLong    = "runs_search_query_too_long"   // ?q= exceeds the maximum search length
	reasonInvalidLimitParam         = "invalid_limit_param"          // ?limit= does not parse as a non-negative integer
	reasonInvalidOffsetParam        = "invalid_offset_param"         // ?offset= does not parse as a non-negative integer

	// #656 slice 1 — workspaces (workspaces.go, workspace_admission.go,
	// workspace_envcode.go, workspace_providers.go).
	reasonWorkspaceRepoNotAdmitted    = "workspace_repo_not_admitted"     // the repository is not on this deployment's admitted list
	reasonRepoURLCredentials          = "repo_url_credentials"            // an http(s) repository URL carries a user name, password or token; a git_pat grant carries it instead
	reasonWorkspaceEnvcodeNoLocalDir  = "workspace_envcode_no_local_dir"  // the workspace has no local_dir source to emit env-as-code from
	reasonWorkspaceEnvcodeNoProfile   = "workspace_envcode_no_profile"    // the workspace has no scanned profile to emit from
	reasonWorkspaceProvidersInvalid   = "workspace_providers_invalid"     // the submitted provider block fails validation
	reasonWorkspaceRequestInvalid     = "workspace_request_invalid"       // the create/update request body fails workspace-request validation
	reasonWorkspaceSSHSourcesNotReady = "workspace_ssh_sources_not_ready" // an SSH-remote source names a secret that has not been stored yet
	reasonWorkspaceSourcesNotAllowed  = "workspace_sources_not_allowed"   // the caller's own local_dir sources fail the member-safe mount gate
	reasonWorkspaceDeleteActiveRun    = "workspace_delete_active_run"     // the workspace is in use by a still-active run
	reasonWorkspaceNameTaken          = "workspace_name_taken"            // another workspace already has this name
	reasonWorkspaceUpdateConflict     = "workspace_update_conflict"       // the workspace changed while the edit was being prepared

	// Site-config, governance and the user-drive doors share this one: the caller's group-membership snapshot is missing or
	// was truncated at sign-in, so a group-keyed governance profile cannot be resolved. Same cause, three routes (PUT/POST
	// governance, the drive resolver), one reason.
	//
	// A literal, not a reference to authz.ReasonGroupsSnapshotStale (internal/authz/registry.go), so
	// TestReasonDocsMatchReasonsGo (which reads only string literals in this file) can see it. It is the SAME registered reason
	// string, not a second copy: see adHocReasonLiterals["reasons.go:groups_snapshot_stale"] (refusal_test.go) for
	// TestNoAdHocAuthz's matching exception.
	reasonGroupsSnapshotStale = "groups_snapshot_stale"

	// GET/PUT /site-config.
	reasonSiteConfigRequestInvalid          = "site_config_request_invalid"            // the PUT body did not decode
	reasonSiteConfigIntegrationsViaOwnRoute = "site_config_integrations_via_own_route" // integrations were named inline instead of through their own endpoints
	reasonSiteConfigInvalid                 = "site_config_invalid"                    // the submitted config fails one of validateAgentProviders/validateSiteConfig/validateModelProviders/validateDefaultProviders/validateModelProviderImagePrereqs
	reasonSiteConfigStale                   = "site_config_stale"                      // If-Match does not match the current site-config ETag, or (with no If-Match) a stored redirect row the body keeps was changed by another writer since the read
	reasonSiteConfigEgressViaOwnRoute       = "site_config_egress_via_own_route"       // a changed egress block was named inline instead of through PUT /governance/egress-baseline
	reasonSiteConfigRecordingViaOwnRoute    = "site_config_recording_via_own_route"    // a changed recording block was named inline instead of through PUT /governance/recording
	reasonSiteConfigRunnersViaOwnRoute      = "site_config_runners_via_own_route"      // a changed runners.enabled was named inline instead of through PUT /runners/settings

	// Any write carrying the console's X-Wardyn-Expected-Principal header (expected_principal.go).
	reasonExpectedPrincipalMismatch = "expected_principal_mismatch" // the draft was composed under a different person than the one now signed in

	// GET/PUT /governance/egress-baseline.
	reasonEgressBaselineInvalid = "egress_baseline_invalid" // a baseline host is not an exact hostname, or the set is too large
	reasonEgressBaselineStale   = "egress_baseline_stale"   // If-Match does not match the current baseline ETag

	// GET/PUT /governance/recording.
	reasonRecordingInvalid = "recording_level_invalid" // the recording level is not one (off, terminal or screen_actions)
	reasonRecordingStale   = "recording_level_stale"   // If-Match does not match the current recording ETag

	// PUT/DELETE /governance/units/{id}/envelope (governance_envelope.go).
	reasonEnvelopeInvalid    = "envelope_invalid"     // the unit is unknown or Default, or the group list is not valid
	reasonEnvelopeNested     = "envelope_nested"      // an envelope already sits on a unit above or below this one
	reasonEnvelopeGroupTaken = "envelope_group_taken" // a group is already approved on another unit's envelope

	// GET/PUT /governance/boundary, POST /governance/dry-run, and the boundary's own refusals.
	reasonBoundaryInvalid = "boundary_invalid" // the boundary document has no mode, or names a knob it cannot hold, or a value that knob refuses
	// POST/PUT/DELETE /governance/restrictions, PUT /workspaces/{id}/owning-unit, and the restriction refusals at a launch.
	reasonRestrictionInvalid         = "restriction_invalid"           // the restriction names a knob it cannot hold, turns a permission on, or fails validation
	reasonRestrictionNotFound        = "restriction_not_found"         // no restriction has that id
	reasonRestrictionHost            = "restriction_host"              // an egress approval would admit a host a restriction on the run's owner denies
	reasonWorkspaceOwningUnitDefault = "workspace_owning_unit_default" // the Default unit cannot be pinned: unpin the workspace with null instead
	reasonBoundaryStale              = "boundary_stale"                // If-Match does not match the current boundary ETag
	reasonBoundaryHost               = "boundary_host"                 // an egress approval would admit a host the Wardyn boundary does not allow
	reasonDomainReasonRequired       = "domain_reason_required"        // a wildcard or shared-host allowlist entry of a unit or the boundary has no written reason
	reasonDomainReasonInvalid        = "domain_reason_invalid"         // a domain_reasons value is empty, too long, or holds a line break or control character
	reasonGrantWithheld              = "credential_withheld"           // a mint or redeem of a grant the run's profile, the Wardyn boundary or the owner's walls now withhold
	reasonGrantWithheldUnread        = "credential_withheld_unread"    // the run, its grants, its profile or the boundary could not be read to check the mint
	reasonBreakGlassReasonRequired   = "break_glass_reason_required"   // an admin-token break-glass run without a usable reason

	// PUT /components/{id}/owning-unit, and the strict switch of PUT /workspaces/{id}/owning-unit.
	reasonComponentOwningUnitDefault         = "component_owning_unit_default"           // the Default unit cannot pin a component: unpin it with null instead
	reasonWorkspaceOwningUnitStrictNeedsUnit = "workspace_owning_unit_strict_needs_unit" // a strict workspace pin needs a unit

	// GET/PUT/DELETE /me/walls (personal_walls.go), and the walls' refusals at an approval.
	reasonWallsInvalid      = "walls_invalid"       // the walls name a knob wider than no limit, a site that is not a DNS name or wildcard, or a list over its cap
	reasonWallsNeedPerson   = "walls_need_person"   // the caller is no signed-in person (the admin token, local mode, a service identity)
	reasonWallsUnavailable  = "walls_unavailable"   // the store keeps no personal settings (not the Postgres store)
	reasonPersonalWallsHost = "personal_walls_host" // an egress approval would admit a host the run owner's walls deny

	// /wall-presets (wall_presets.go), a run's wall_preset at launch, and the preset's refusals at an approval.
	reasonWallPresetInvalid         = "wall_preset_invalid"          // 422: a preset that names a wider value or no limit, or a launch whose frozen copy no longer validates
	reasonWallPresetScopeForbidden  = "wall_preset_scope_forbidden"  // 403: a write to the organisation or a group the caller may not save to
	reasonWallPresetBuiltin         = "wall_preset_builtin"          // 403: an edit or delete of Open, Read-only or Sealed
	reasonWallPresetHost            = "wall_preset_host"             // 403: an egress approval would admit a host the run's wall preset denies
	reasonWallPresetNotFound        = "wall_preset_not_found"        // 404: no such preset, or the caller may not see it
	reasonWallPresetNameTaken       = "wall_preset_name_taken"       // 409: another preset of the same audience, or a built-in, uses the name (case-insensitive)
	reasonWallPresetVersionConflict = "wall_preset_version_conflict" // 409: the preset changed since the version the caller read
	reasonWallPresetLimitReached    = "wall_preset_limit_reached"    // 409: the audience already holds the most presets it may
	reasonWallPresetUnknown         = "wall_preset_unknown"          // 422: a launch names a preset that does not exist or the caller may not see
	reasonWallPresetsUnavailable    = "wall_presets_unavailable"     // 501: the store keeps no wall presets (not the Postgres store)
	reasonNoNetworkNeedsEgress      = "no_network_needs_egress"      // 422: a launch with the No network preset that needs a host; the message names each source

	// /governance/approval-rules, and an approval rule's own refusals inside decide().
	reasonApprovalRuleInvalid       = "approval_rule_invalid"        // the rule document names an unknown kind, a glob, a wildcard host, a scope other than once or run, or no repo or preset
	reasonApprovalRuleNotFound      = "approval_rule_not_found"      // no approval rule has that name
	reasonApprovalRuleChanged       = "approval_rule_changed"        // the rule was written after it matched, so it decides nothing
	reasonApprovalRuleNotApplicable = "approval_rule_not_applicable" // an approval rule never decides this approval: the kind, an Azure DevOps escalation, one MCP call, a run no service identity created, or a match that no longer holds
	reasonApprovalRuleHost          = "approval_rule_host"           // a rule's host is outside the Wardyn boundary in hard_limits
	reasonApprovalRuleTimedOut      = "approval_rule_timed_out"      // the raise's rule work ran past its bound, so the approval waits for a person
	reasonApprovalRuleHostDenied    = "approval_rule_host_denied"    // a person's deny for this host still stands on this run, so a rule does not decide it

	// PUT /governance/credential-delivery.
	reasonCredentialDeliveryInvalid     = "credential_delivery_invalid"     // an unknown or fixed class, a mode outside the class's bounds or one the server cannot build (422), or require_posture without runner_resident
	reasonCredentialDeliveryUnavailable = "credential_delivery_unavailable" // the store keeps no delivery policy (not the Postgres store)
	reasonCredentialDeliveryStale       = "credential_delivery_stale"       // If-Match does not match the current policy ETag

	// POST /site-config/test-proxy and POST /site-config/test-redirect (site_config_probe.go).
	reasonSiteConfigProbeRequestInvalid = "site_config_probe_request_invalid" // the probe body did not decode
	reasonSiteConfigProbeURLInvalid     = "site_config_probe_url_invalid"     // the probe target is not a plain http(s) URL
	reasonEgressRedirectFromRequired    = "egress_redirect_from_required"     // an egress-redirect edit named no `from`
	reasonEgressRedirectNotFound        = "egress_redirect_not_found"         // no egress_redirects entry matches `from`
	reasonEgressRedirectUnsafeURL       = "egress_redirect_unsafe_url"        // the stored redirect has userinfo, a query string or a fragment, so it is not used

	// PUT/POST /governance/{profiles,assignments} and the preview routes.
	reasonGovernanceUnitRequestInvalid = "governance_unit_request_invalid" // the profile body did not decode
	reasonGovernanceCeilingInvalid     = "governance_ceiling_invalid"      // the ceiling names a grant outside the deployment's own EligibleGrants, or one pairing twice
	reasonGovernanceUnitNameConflict   = "governance_unit_name_conflict"   // a profile by that name already exists
	reasonGovernanceUnitStale          = "governance_unit_stale"           // the unit was saved, or deleted, after the updated_at the PUT named as expected_updated_at
	reasonGovernanceUnitInUse          = "governance_unit_in_use"          // the profile is still assigned; delete its assignments first
	reasonGovernanceUnitHasLiveRuns    = "governance_unit_has_live_runs"   // runs that have not ended were launched under the profile; it stays until they end
	reasonGovernanceMembershipInvalid  = "governance_membership_invalid"   // the assignment fails validation
	// Composed profiles (migration 0125). The first three are write refusals. The fourth is the SAME
	// string as authz's registered reason of that name: a 409 at a profile write that would leave a
	// descendant with a policy nothing satisfies, and the 403 at every launch and live door when a
	// composition cannot be applied (see adHocReasonLiterals["reasons.go:governance_overlay_unsatisfiable"]
	// in refusal_test.go, and documentedDuplicateReasonValues).
	reasonGovernanceOverlayInvalid       = "governance_overlay_invalid"       // the overlay names something its base does not permit, or does not decode
	reasonGovernanceUnitCycle            = "governance_unit_cycle"            // the write would make a profile its own base
	reasonGovernanceUnitDepth            = "governance_unit_depth"            // the write would put a unit deeper than the maximum unit depth
	reasonGovernanceOverlayUnsatisfiable = "governance_overlay_unsatisfiable" // nothing satisfies a profile and its base together
	reasonGovernanceMountKeepUnknown     = "governance_mount_keep_unknown"    // a mount sent back with a withheld source names a target with no stored host path
	// reasonGovernancePreviewClaimsInvalid is shared by GET /governance/check
	// and the user-drive naming preview (user_drives_preview.go): both feed the
	// same normalizeGovernancePreviewClaims validator over user_subjects/groups.
	reasonGovernancePreviewClaimsInvalid = "governance_preview_claims_invalid"

	// /api/v1/secrets.
	reasonSecretNameInvalid       = "secret_name_invalid"        // the name fails the secret-name format
	reasonSecretNameReserved      = "secret_name_reserved"       // the name is reserved for platform internals
	reasonSecretOwnerParamRefused = "secret_owner_param_refused" // ?owner= was sent on a write, which only the owning person may do
	reasonSecretBodyInvalid       = "secret_body_invalid"        // the body is not {"value":"<non-empty secret>"}
	reasonSecretValueTooShort     = "secret_value_too_short"     // the value is below the mask's minimum length
	reasonSecretCapReached        = "secret_cap_reached"         // the owner already holds the maximum number of secrets
	reasonSecretNotFound          = "secret_not_found"           // that owner holds no secret by that name
	reasonSecretExists            = "secret_exists"              // a create-only write named a secret its namespace already holds

	// /api/v1/people.
	reasonPeopleStoreUnavailable  = "people_store_unavailable"  // pre-created people require the Postgres store backend
	reasonIdentityNotFound        = "identity_not_found"        // no identity row by that id
	reasonIdentityNotBound        = "identity_not_bound"        // the identity row has no principal to clear, or another one by the time it was locked
	reasonIdentityNotRebindable   = "identity_not_rebindable"   // the identity has no object id, so an unbind would orphan it
	reasonIdentityPrincipalInUse  = "identity_principal_in_use" // the principal an unbind would release still holds an API token, SSH key or active run
	reasonPersonPrincipalInvalid  = "person_principal_invalid"  // principal is not 1-255 printable characters
	reasonPersonPrincipalReserved = "person_principal_reserved" // principal is reserved for a non-person identity
	reasonPersonEmailInvalid      = "person_email_invalid"      // email fails validation
	reasonPersonCollision         = "person_collision"          // the principal or email collides with an existing person
	reasonPersonEmailTaken        = "person_email_taken"        // another subject is already known by this email
	reasonPeopleListParamInvalid  = "people_list_param_invalid" // GET /people: state or cursor is not one the endpoint accepts
	// reasonPersonMintNoHuman / reasonAPITokenFromAPIToken are shared: minting a
	// token needs a signed-in human, and neither an API token nor a delegated
	// token may mint another — the SAME two shapes apitokens.go's own
	// self-service mint door refuses with byte-identical sentences.
	reasonPersonMintNoHuman    = "mint_no_human"
	reasonAPITokenFromAPIToken = "api_token_from_api_token"

	// /api/v1/tokens (self-service) and /api/v1/sessions/revoke,
	// /api/v1/delegation's authentication lookups.
	// reasonTokenLookupUnavailable is shared by the API-token and delegated-token
	// authentication middlewares: both answer the SAME shape (the revocation
	// store could not be read to authenticate the bearer) with a 503.
	reasonTokenLookupUnavailable     = "token_lookup_unavailable"
	reasonAPITokenNoHuman            = "api_token_no_human"             // an API token belongs to a signed-in human
	reasonAPITokenFromDelegatedToken = "api_token_from_delegated_token" // a delegated (portal) token cannot mint an API token
	reasonAPITokenMemberModeMint     = "api_token_member_mode_mint"     // a member-mode session cannot mint a token that would outlive the view
	reasonAPITokenNameInvalid        = "api_token_name_invalid"         // name exceeds the length cap or has a control character
	reasonAPITokenTTLInvalid         = "api_token_ttl_invalid"          // ttl_seconds is negative or implausibly large
	// An assistant token's mint, on every install (assistant_token_peers.go): a connected server may be of a release
	// that takes the token as an ordinary API token, or the database's sessions could not be read.
	reasonAssistantTokenPeerTooOld      = "assistant_token_peer_too_old"     // 409: a server before 0.11.0-rc.7, an unreadable server label, or an own-login session with no release
	reasonAssistantTokenPeersUnreadable = "assistant_token_peers_unreadable" // 503: the database sessions could not be read

	// CLI sign-in (cli_sign_in.go, cli_sessions.go). cli_sign_in_invalid is one answer for every refusal of the token
	// call, and cli_session_invalid one reason and sentence for every refusal of a refresh, so neither is an oracle.
	// Past a valid device proof a refresh's detail may name a sign-out, a lifetime or an idle end (cliSessionEndDetail).
	reasonCLISignInRateLimited       = "cli_sign_in_rate_limited"      // too many sign-in attempts or refreshes from this address or for this session
	reasonCLISignInInvalidRequest    = "cli_sign_in_invalid_request"   // the sign-in request body is malformed
	reasonCLIPasteSignInOff          = "cli_paste_sign_in_off"         // paste-back sign-in while WARDYN_CLI_PASTE_SIGN_IN is off
	reasonCLIFileStoreOff            = "cli_file_store_off"            // a CLI that reports the file store while WARDYN_CLI_FILE_STORE is off
	reasonCLISignInPendingCap        = "cli_sign_in_pending_cap"       // too many sign-ins are waiting for approval deployment-wide
	reasonCLISignInNotFound          = "cli_sign_in_not_found"         // no such sign-in request
	reasonCLISignInUsed              = "cli_sign_in_used"              // the sign-in link was already approved, denied or redeemed
	reasonCLISignInExpired           = "cli_sign_in_expired"           // the sign-in link expired
	reasonCLIAdminNeedsSession       = "cli_admin_needs_session"       // wardyn login --admin without a live CLI sign-in of the approver on that computer
	reasonCLISignInInvalid           = "cli_sign_in_invalid"           // the token call's code, verifier, proof or request is not valid
	reasonCLISessionInvalid          = "cli_session_invalid"           // the CLI session cannot refresh: unknown, ended, expired, idle, cut, reused or a bad proof
	reasonCLISessionNotFound         = "cli_session_not_found"         // no such live CLI session of the caller
	reasonAPITokenCapReached         = "api_token_cap_reached"         // the principal already holds the maximum number of live tokens
	reasonSessionsRevokeParamInvalid = "sessions_revoke_param_invalid" // the body must set exactly one of sub/all

	// /api/v1/invitations and /api/v1/me/invitations (#1508).
	reasonInvitationTargetInvalid    = "invitation_target_invalid"     // the principal is not a subject, or is reserved, or is a service: principal
	reasonInvitationTargetUnknown    = "invitation_target_unknown"     // no person row and no bound identity has that principal
	reasonInvitationReplacesInvalid  = "invitation_replaces_invalid"   // replaces_token_id is not a live admin-minted token of the target
	reasonInvitationTTLInvalid       = "invitation_ttl_invalid"        // expires_in_seconds is outside 1 s to 14 d, or token_ttl_seconds is negative or over 100 years
	reasonInvitationCapReached       = "invitation_cap_reached"        // the target already has the maximum pending invitations
	reasonInvitationNotFound         = "invitation_not_found"          // no invitation by that id that this caller may act on
	reasonInvitationNotPending       = "invitation_not_pending"        // the invitation was claimed, revoked or expired
	reasonInvitationListParamInvalid = "invitation_list_param_invalid" // GET /invitations: state is not one the endpoint accepts

	// POST /api/v1/tokens/{id}/move (#1508).
	reasonTokenMoveInvalid = "token_move_invalid" // the token is not live and admin-minted, or the service identity is unknown or retired

	// /api/v1/service-identities and /api/v1/me/service-identities (#1508).
	reasonServiceIdentityNameInvalid             = "service_identity_name_invalid"              // the name does not match ^[a-z][a-z0-9-]{2,62}$
	reasonServiceIdentityNameTaken               = "service_identity_name_taken"                // a service identity or a principal-keyed table already holds the name
	reasonServiceIdentitySponsorInvalid          = "service_identity_sponsor_invalid"           // the sponsor is not exactly a bound, non-deactivated person's principal
	reasonServiceIdentityNotFound                = "service_identity_not_found"                 // no service identity by that name that this caller may act on
	reasonServiceIdentityInactive                = "service_identity_inactive"                  // the service identity is suspended or retired, or its sponsor's session is not live
	reasonServiceIdentityDescriptionInvalid      = "service_identity_description_invalid"       // the description exceeds 200 characters or has a control character
	reasonServiceIdentityUserTypeUnknown         = "service_identity_user_type_unknown"         // the user type does not exist on this deployment
	reasonServiceIdentityPatchEmpty              = "service_identity_patch_empty"               // PATCH named none of description, sponsor or suspended
	reasonServiceIdentityPrewrappedPrefixInvalid = "service_identity_prewrapped_prefix_invalid" // the PATCH's prewrapped_prefix is not a namespace prefix grant
	reasonIdentityControlMintTier                = "identity_control_mint_tier"                 // 403: only a security operator sponsoring an identity controller may mint its token
	reasonIdentityControlInbound                 = "identity_control_inbound"                   // 422: an identity controller holds no inbound token
	reasonInboundTrustControllerIdentity         = "inbound_trust_controller_identity"          // 422: an identity controller holds no inbound trust
	reasonNeedsSSO                               = "needs_sso"                                  // service identities need SSO: local mode has no sponsor to bind

	// /api/v1/access (role-mapping admin).
	reasonSSONotConfigured             = "sso_not_configured"               // the route needs OIDC, and this deployment has none configured
	reasonAccessRoleMapValueInvalid    = "access_role_map_value_invalid"    // ?value= (or the body's value) does not canonicalize
	reasonAccessMappingTargetInvalid   = "access_mapping_target_invalid"    // the mapping key/value pair fails validation
	reasonAccessEmailMappingDisabled   = "access_email_mapping_disabled"    // email-keyed mappings are off on this install
	reasonAccessLockout                = "access_lockout"                   // the edit would lock every admin out
	reasonAccessUnknownUserType        = "access_unknown_user_type"         // the mapping names a user type this deployment does not have
	reasonAccessPreviewNoSessionClaims = "access_preview_no_session_claims" // use_session was set with no caller session to read claims from

	// /api/v1/permissions (capability grants + availability).
	reasonCapabilityGrantInvalid          = "capability_grant_invalid"           // the grant fails validation
	reasonCapabilityGrantDenyHeld         = "capability_grant_deny_held"         // keep_deny: a deny holds the grant's key, so the allow was not written
	reasonCapabilityKindUnknown           = "capability_kind_unknown"            // the enforcement body names an unknown capability kind
	reasonCapabilityEnforcementStale      = "capability_enforcement_stale"       // If-Match does not match the current enforcement ETag
	reasonAvailabilityKindNotRestrictable = "availability_kind_not_restrictable" // this capability kind cannot be restricted to a list
	reasonAvailabilityTargetInvalid       = "availability_target_invalid"        // the wildcard path segment naming the target does not decode or names the wildcard itself
	reasonAvailabilityRestrictedRequired  = "availability_restricted_required"   // the body named no `restricted` value
	reasonAvailabilityOnlyEmpty           = "availability_only_empty"            // "Only" was chosen with an empty allow-list

	// /api/v1/delegation (portal delegate registration).
	reasonDelegationStoreUnavailable = "delegation_store_unavailable" // delegate registration requires the Postgres store backend
	reasonDelegateNameInvalid        = "delegate_name_invalid"
	reasonDelegateClientIDInvalid    = "delegate_client_id_invalid"
	reasonDelegateClientIDIsPortal   = "delegate_client_id_is_portal" // idp_client_id named this deployment's own OIDC client
	reasonDelegateGroupInvalid       = "delegate_group_invalid"
	reasonDelegateRunInUnderInvalid  = "delegate_run_in_under_invalid" // run_in_under names no existing governance unit
	reasonPortalUnitScope            = "portal_unit_scope"             // a pinned portal's launch resolved outside its unit
	reasonPortalUnitUnavailable      = "portal_unit_unavailable"       // the portal's row or the units could not be read (503)

	// Team drives for an issuer portal (user_drives_portal.go, run_drives_portal.go, portal_pin.go).
	reasonPortalRunScope             = "portal_run_scope"               // the run mounted another portal's drive, so this portal cannot reach it (403)
	reasonDrivePortalBackend         = "drive_portal_backend"           // a portal's folder needs a drive on docker_volume or k8s_pvc_static (422)
	reasonDrivePortalSecondPlace     = "drive_portal_second_place"      // a drive with a second place cannot be a portal's folder (422)
	reasonDrivePortalNotIssuerPortal = "drive_portal_not_issuer_portal" // the portal has no issuer of its own, so it takes no team drive (422)
	reasonDrivePortalNotLive         = "drive_portal_not_live"          // the portal is unknown or revoked (422)

	// /api/v1/setup/integrations and /api/v1/setup/onboarding.
	reasonIntegrationInvalid              = "integration_invalid"                // the integration write fails validation
	reasonIntegrationNotFound             = "integration_not_found"              // no stored integration by that id
	reasonSetupOnboardingStoreUnavailable = "setup_onboarding_store_unavailable" // onboarding-complete needs a configured store

	// /api/v1/ssh-keys (self-service) and the admin delete-by-principal door.
	reasonSSHKeyInvalid                       = "ssh_key_invalid"              // the public-key line does not parse
	reasonSSHKeyRequiresHuman                 = "ssh_key_requires_human"       // only a signed-in human's own POST can register a working key
	reasonSSHKeyCapReached                    = "ssh_key_cap_reached"          // the principal already holds the maximum number of keys
	reasonSSHKeyRevokedSession                = "ssh_key_revoked_session"      // the session was revoked mid-request; sign in again
	reasonSSHKeyRegistrationRefused           = "ssh_key_registration_refused" // deliberately generic (THREAT-MODEL.md): never confirms whether the key is already registered, by whom
	reasonSSHKeyFingerprintInvalidEncoding    = "ssh_key_fingerprint_invalid_encoding"
	reasonSSHKeyAdminPrincipalInvalidEncoding = "ssh_key_admin_principal_invalid_encoding"
	reasonSSHKeyAdminPrincipalRequired        = "ssh_key_admin_principal_required"

	// /api/v1/drives (user drives): allocation/grant/reclaim admin.
	reasonUserDriveRequestInvalid        = "user_drive_request_invalid"         // the create/update body fails validation
	reasonUserDriveRehomeInvalid         = "user_drive_rehome_invalid"          // the re-home guard refused the requested change
	reasonUserDriveAllocatedConflict     = "user_drive_allocated_conflict"      // the drive was allocated to someone else mid-edit
	reasonUserDriveSlugConflict          = "user_drive_slug_conflict"           // another drive's name folds to the same storage-object name
	reasonUserDriveHomeNamespaceConflict = "user_drive_home_namespace_conflict" // another host_path drive on the same root uses a different home_template
	reasonUserDriveNameConflict          = "user_drive_name_conflict"           // a drive by that name already exists
	reasonUserDriveStillAllocated        = "user_drive_still_allocated"         // the drive cannot be deleted while allocations exist
	// reasonUserDriveGrantInvalid covers every shape ValidateUserDriveGrant (or
	// the group-subject/home-name checks beside it) refuses — all prefixed
	// "invalid allocation: " on the wire, one cause bucket on the wire reason.
	reasonUserDriveGrantInvalid            = "user_drive_grant_invalid"
	reasonUserDriveSizeRefused             = "user_drive_size_refused"              // the size override exceeds what the ceiling allows
	reasonUserDriveGrantConflict           = "user_drive_grant_conflict"            // that grant already exists
	reasonUserDriveReclaimInvalid          = "user_drive_reclaim_invalid"           // the reclaim request fails validation
	reasonUserDriveReclaimSubjectAmbiguous = "user_drive_reclaim_subject_ambiguous" // subject_type names more than one person's storage
	reasonUserDriveNotReclaimable          = "user_drive_not_reclaimable"           // this drive cannot be reclaimed here (wrong backend/runner target)
	reasonUserDriveReclaimFailed           = "user_drive_reclaim_failed"            // the reclaim object read/write failed
	reasonUserDriveReclaimUnsupported      = "user_drive_reclaim_unsupported"       // this deployment's runner cannot reclaim drive storage
	reasonUserDriveReclaimConflict         = "user_drive_reclaim_conflict"          // the reclaim was refused at the storage layer
	reasonUserDrivePreviewNoClaims         = "user_drive_preview_no_claims"         // the naming preview named no user_subjects
	reasonUserDriveDeniedByUnit            = "user_drive_denied_by_unit"            // the caller's governance profile shuts the drive door

	reasonUserDriveCeilingUnavailable     = "user_drive_ceiling_unavailable"       // the drive write's deployment ceiling could not be answered: the drive-size ceiling (site config) could not be read, or a host_path share did not answer in time (503)
	reasonUserDriveRehomeListUnavailable  = "user_drive_rehome_list_unavailable"   // the drive list could not be read to run the re-home guard or the host_path nesting check (500)
	reasonUserDriveReclaimNoDirectoryName = "user_drive_reclaim_no_directory_name" // the allocation resolves to no directory name, so there is no object to reclaim

	// owner_ambiguous / owner_unresolved: resolveSecretOwner's (secrets.go) and
	// resolveSSHKeyOwner's (sshkeys_admin.go) shared two-cause shape — more
	// than one known principal matches a name, or none does.
	reasonOwnerAmbiguous  = "owner_ambiguous"
	reasonOwnerUnresolved = "owner_unresolved"

	// person_token_mint_removed: POST /people/{principal}/tokens refuses every caller (#1477).
	reasonPersonTokenMintRemoved = "person_token_mint_removed"
)

// The driveRefusal* closed set (internal/api/user_drives_run.go's
// refuseDrive/driveBindFailure): one reason per launch-time drive-mount
// cause, already used for the wardyn_drive_refusals_total metric and its own
// WARN log line, now also on the wire. Declared here, not beside refuseDrive,
// so TestReasonDocsMatchReasonsGo (which only reads this file) can see every
// wire-visible reason in one place (#656 slice 2 review round).
const (
	driveRefusalNoAllocation      = "no_allocation"
	driveRefusalPaused            = "paused"
	driveRefusalRunnerCannotMount = "runner_cannot_mount"
	driveRefusalBackendElsewhere  = "backend_elsewhere"
	driveRefusalCeilingMoved      = "ceiling_moved"
	driveRefusalHomeMissing       = "home_missing"
	// driveRefusalHomeUnreadable is the #165 arm: the home directory EXISTS
	// (driveRefusalHomeMissing's own check already passed) but the sandbox's
	// own agent uid — not this daemon's root process — cannot read it. A
	// distinct reason from home_missing because the remedy differs: an admin
	// fixes permissions, not a directory that is already there.
	driveRefusalHomeUnreadable   = "home_unreadable"
	driveRefusalShareUnreachable = "share_unreachable"
	driveRefusalReadOnly         = "read_only"
	// driveRefusalDrivesDisabled is the ORG SWITCH, not a door: this install
	// offers no drives at all, so nobody was denied by a profile. Counted like
	// the rest, because an operator who turns the switch off wants to see how
	// many runs are still asking. Shared with userDriveWriteRefusal's OWN
	// org-switch check (user_drives.go): the identical cause, one route apart.
	driveRefusalDrivesDisabled = "drives_disabled"
	// driveRefusalReclaiming: a super admin's reclaim has claimed the drive's storage object, and no run attaches it
	// until the reclaim confirms the object gone (user_drives_reclaim_fence.go).
	driveRefusalReclaiming = "reclaiming"
)

// The drives[] carrier (run_drives.go); the sentences are drive_refusals.go's.
const (
	reasonDriveSelectionConflict = "drive_selection_conflict" // drive and drives were both sent
	reasonDriveInvalid           = "drive_invalid"            // a drives[] entry is malformed or repeated, or there are too many
	// drive_not_found, drive_not_in_pool and drive_target_conflict are authz
	// reasons (authz.ReasonDrive*): each is also an authz.denied row.
	// reasonDriveShareBesideManaged: a shared and a managed Kubernetes drive in one run.
	reasonDriveShareBesideManaged = "drive_share_beside_managed"
	// reasonDriveOneDisk: a macOS VM run naming a second disk drive, a kept work folder counting as one.
	reasonDriveOneDisk = "drive_one_disk"
	// reasonDriveInAnotherRun: a disk drive another run that has not ended holds.
	reasonDriveInAnotherRun = "drive_in_another_run"
)

// Member drives (member_drives.go, member_drives_admin.go): a person's own
// drive. The sentences are member_drives.go's; the console's twin is
// pinned to the same golden table. A foreign, admin or unknown id on the
// member delete answers authz.ReasonDriveNotFound.
const (
	reasonMemberDriveRequiresPerson    = "member_drive_requires_person"    // not a person's session or own token
	reasonMemberDrivesDisabled         = "member_drives_disabled"          // the organisation switch is off
	reasonMemberDrivesDeniedByUnit     = "member_drives_denied_by_unit"    // the caller's governance profile shuts creating
	reasonMemberDriveLimitReached      = "member_drive_limit_reached"      // the person already holds the most drives allowed
	reasonMemberDriveUnsupported       = "member_drive_unsupported"        // this deployment has no managed backend, or no drive size
	reasonMemberDriveDeleteUnavailable = "member_drive_delete_unavailable" // the substrate could not delete what it would create
	reasonMemberDriveNameInvalid       = "member_drive_name_invalid"       // the name fails the drive name rule
	reasonMemberDriveNameTaken         = "member_drive_name_taken"         // a drive the caller can use already has the name
	reasonMemberDriveInUse             = "member_drive_in_use"             // a live or kept run still holds the drive
	reasonMemberDriveBusy              = "member_drive_busy"               // another delete of the drive is in flight
	reasonMemberDriveDeleteFailed      = "member_drive_delete_failed"      // the delete could not be confirmed (the drive may be held, or the claim given up before any call)
	reasonMemberDriveRateLimited       = "member_drive_rate_limited"       // too many creates and deletes in a minute
	reasonUserDriveMemberOwned         = "user_drive_member_owned"         // an admin drive route named a person's drive
	reasonKeepWorkFolderDisabled       = "keep_work_folder_disabled"       // member drives or the keep_main_drive switch is off
)

// git_pat narrowing (runs_dispatch_pat_scope.go): a run is refused when a
// narrowed git_pat grant's repos, access or api could not be enforced.
const (
	reasonGitPATNarrowingNeedsBroker     = "git_pat_narrowing_needs_broker"     // the PAT broker is off, so the PAT is resident and nothing narrows it
	reasonGitPATNarrowingSSHConflict     = "git_pat_narrowing_ssh_conflict"     // a same-forge ssh_key is a second push path the broker cannot see
	reasonGitPATNarrowingUnsupportedHost = "git_pat_narrowing_unsupported_host" // the host is served by a lane that ignores the narrowing axes
	reasonGitPATAPIForgeDisabled         = "git_pat_api_forge_disabled"         // api: true on a forge whose API door is off on this deployment
	reasonGitPATBrokerOffResident        = "git_pat_broker_off_resident"        // the PAT broker is off, and a member's run (or any, under WARDYN_GIT_PAT_BROKER_OFF_REFUSED) may not hold the PAT
	reasonPushDenyAllResidentPAT         = "push_deny_all_resident_pat"         // the run refuses every push, and the broker-off lane would put a git PAT in the sandbox
	reasonPushDenyAllSSHKey              = "push_deny_all_ssh_key"              // the run refuses every push, and an ssh_key would let it push over SSH, which no broker sees
)

// Run templates (template_document.go, template_refusals.go): the refusals of
// a template document and of the scopes it is published to. The sentences are
// template_refusals.go's, with a TypeScript twin; the console matches on the
// reason, never on the text.
const (
	reasonTemplateDocumentInvalid    = "template_document_invalid"     // the text is not one well-formed, bounded template document
	reasonTemplateVersionUnsupported = "template_version_unsupported"  // api_version or kind is not one this server reads
	reasonTemplateFieldUnknown       = "template_field_unknown"        // a key the template schema does not have
	reasonTemplateFieldInvalid       = "template_field_invalid"        // a value of the wrong shape, null, or a redacted placeholder
	reasonTemplateFieldExcluded      = "template_field_excluded"       // a field that is launch-only or retired and never part of a template
	reasonTemplateSecretRefused      = "template_secret_refused"       // a secret value or credential material, which a template never holds
	reasonTemplateRunStateRefused    = "template_run_state_refused"    // state of one run: identity, session, claim, admission or a resolved result
	reasonTemplateMetadataInContent  = "template_metadata_in_content"  // owner, scope, group or revision, which the server assigns, written in the document
	reasonTemplateFieldUnavailable   = "template_field_unavailable"    // a valid field this server cannot honour yet: refused, never dropped
	reasonTemplateDependencyMissing  = "template_dependency_missing"   // a field whose dependency is neither included nor listed under needs_setup
	reasonTemplateCoverageInvalid    = "template_coverage_invalid"     // coverage does not fit the content: an empty intent, or a full template that needs setup
	reasonTemplateSharedFieldRefused = "template_shared_field_refused" // a field that names one person's own thing, in an organisation or group template
	reasonTemplateScopeForbidden     = "template_scope_forbidden"      // the caller lacks the authority to write to that scope
	reasonTemplateGroupUnverified    = "template_group_unverified"     // the caller's group membership cannot be verified from this sign-in
	reasonTemplateNotFound           = "template_not_found"            // no such template, or the caller may not see it
	reasonTemplateRevisionConflict   = "template_revision_conflict"    // the template changed since the revision the caller read
	reasonTemplatesUnavailable       = "templates_unavailable"         // 501: the template store is not available on this server yet
	reasonTemplateNameTaken          = "template_name_taken"           // another template of the same audience already uses the name (case-insensitive)
	reasonTemplateLimitReached       = "template_limit_reached"        // the audience already holds the most templates it may
	reasonTemplatePolicyFieldRefused = "template_policy_field_refused" // a policy holds only run-wide network, credential and access-rule keys
)

// Kubernetes runner node-loss containment (run_containment.go): a run its runner deleted
// but cannot prove stopped, and the security operator's node record that releases it.
const (
	reasonRunContainmentPending = "run_containment_pending" // identity.renew: the run's runner holds it as containment pending
	reasonRelayIPFenced         = "relay_ip_fenced"         // the run failed at start: its proxy pod was given an IP still fenced for another run
	reasonNodeRecordInvalid     = "node_record_invalid"     // POST /runs/{id}/node-record: the body is not a whole record
	reasonNodeRecordRefused     = "node_record_refused"     // the run is not held pending, its record changed, or the attestation does not fit it
	reasonNodeRecordHumanOnly   = "node_record_human_only"  // the admin token, an API token, or local mode, which cannot show who the people were
)

// A run refused at create, or a revive refused before its claim, because it sets a run proxy setting its
// runner's wardyn-runnerd does not carry (sandboxCreateFailure, proxySettingRunnerRefusal,
// remote.ProxySettingError): the run.create failure row's reason, and the revive's.
const reasonRunnerProxySetting = "runner_proxy_setting_unsupported"

// egress.tls.post_quantum: require on a proxy not proven to enforce it: dispatch, revive, move (409), MCP sandbox.
const reasonPostQuantumProxyUnproven = "post_quantum_proxy_unproven"

// The site names an upstream proxy that cannot be resolved to a URL the proxy can load: dispatch (the run.dispatch
// failure row's reason, the run failed), revive (409) and the organisation-side engine of a via_org run.
const reasonUpstreamProxyUnresolved = "upstream_proxy_unresolved"

// A run whose github_token grants on one repository combine into a read_refs list the proxy will not load (more
// entries than one list may hold): dispatch, the run.dispatch failure row's reason, the run failed.
const reasonGitReadRefsUnrepresentable = "git_read_refs_unrepresentable"

// A run's gateway identity (internal_gateway_identity.go): the provider no longer matches what the run was
// dispatched with, so the mint or the revive is refused and a new run is the way on; and a check or the
// signing key that could not be read just now, on a mint or on the save that turns identity on.
const (
	reasonGatewayIdentityChanged     = "gateway_identity_changed"
	reasonGatewayIdentityUnavailable = "gateway_identity_unavailable"
)

// A portal revoke with ?cut_in_flight=true (gateway_identity_cut.go): the runs it launched get no more
// gateway tokens (403 on the mint, 409 on a revive), and a value of the parameter that is not true or false.
const (
	reasonGatewayAccessCut        = "gateway_access_cut"
	reasonInvalidCutInFlightParam = "invalid_cut_in_flight_param"
)

// A run refused at create because its laptop local model is on a port the runner's person has not allowed,
// or a revive refused before its claim for the same port (sandboxCreateFailure, proxySettingRunnerRefusal,
// remote.LocalModelPortError): the run.create failure row's reason.
const reasonRunnerLocalModelPort = "runner_local_model_port_not_allowed"

// A run refused at create because it asks for gVisor runtime monitoring and where it was placed has no traced gVisor
// runtime (sandboxCreateFailure, runner.ErrGvisorMonitorUnavailable): the run.create failure row's reason.
const reasonGvisorMonitorUnavailable = "gvisor_monitor_unavailable"

// A run that adopts a pod, failed because the pod its platform created did not match the run, a second pod carried its
// ticket, or none appeared before the start deadline (sandboxCreateFailure, runner.ErrAdoptionRefused).
const reasonPodAdoptionRefused = "pod_adoption_refused"

// A request with no session and no bearer on a deployment with single sign-on and no admin token
// (sessionRejectionResponse): the caller has to sign in.
const reasonSignInRequired = "sign_in_required"

// A run launch refused because the host is short of memory or over its load ceiling
// (writeHostCapacityRefusal): a wait, not a fault, so it is a 503 with a Retry-After.
const reasonHostCapacityRefused = "host_capacity_refused"

// A run held to the allowed-models list whose chosen model provider's calls the run's proxy could not
// check (stepAllowedModelsChecked, run_allowed_models.go), refused at every door before it starts, and
// the run failed at dispatch for the same lane.
const reasonAllowedModelsUnchecked = "allowed_models_unchecked"

const reasonModelBudgetUnmetered = "model_budget_unmetered" // a model budget the run's proxy could not count the chosen provider's calls under (run_model_budget.go)

// PUT /workspaces/{id}/approved-egress naming a host on the workspace's denied list (handleSetApprovedEgress):
// deny beats allow, so the approval would change nothing.
const reasonWorkspaceApprovedEgressDenied = "workspace_approved_egress_denied"

// A person's own GitHub token (gh_own_pat.go): the doors that set and remove it, and the run it is
// used on (gh_own_pat_run.go).
const (
	reasonGitHubOwnPATNoSession        = "github_own_pat_no_session"        // the caller has no browser sign-in to store the token under
	reasonGitHubOwnPATPreviewBlocked   = "github_own_pat_preview_blocked"   // refused in the user view: the token is stored under the caller's own identity
	reasonGitHubOwnPATUnknownRow       = "github_own_pat_unknown_row"       // no own-token GitHub row the caller may use has this address
	reasonGitHubOwnPATTokenInvalid     = "github_own_pat_token_invalid"     // not one fine-grained token (github_pat_…), or too long, or has spaces
	reasonGitHubOwnPATExpiryInvalid    = "github_own_pat_expiry_invalid"    // expires_on is not a date after today
	reasonGitHubOwnPATExpiryTooLong    = "github_own_pat_expiry_too_long"   // expires_on is past the 30-day limit
	reasonGitHubOwnPATRejected         = "github_own_pat_rejected"          // GitHub did not accept the token
	reasonGitHubOwnPATCheckUnavailable = "github_own_pat_check_unavailable" // GitHub could not be asked; nothing is known
	reasonGitHubOwnPATAccountMismatch  = "github_own_pat_account_mismatch"  // another GitHub account than the one linked, and no relink
	reasonGitHubOwnTokenRequired       = "github_own_token_required"        // create: the run's owner has no usable token of their own for the row
	reasonGitHubOwnTokenExpired        = "github_own_token_expired"         // create: the owner's token has reached the expiry they entered
	reasonGitHubOwnTokenUndeliverable  = "github_own_token_undeliverable"   // create: the token could not stay out of the sandbox (PAT broker off, a run on a person's runner) or two rows claim the host
	reasonGitHubOwnTokenResident       = "github_own_token_resident"        // mint: the PAT broker is off, so the token would be handed into the sandbox
)

// GET /runs/{id}/attach?transport=local (attach_local.go), after every check of the attach door has
// passed: this run cannot be attached on its runner's own computer, and the CLI attaches through the
// organisation instead. A transport's answer, not a refusal; errorBody.Detail says why. Declared here
// because reasons_routes.go is at scripts/check-file-size.sh's limit.
const reasonAttachLocalUnavailable = "attach_local_unavailable"

// The per-run read and action routes under /runs/{id} below moved here from reasons_routes.go,
// which had reached scripts/check-file-size.sh's limit. Same closed set, same guards.

// PATCH /runs/{id}/title (run_title.go).
const (
	reasonRunTitleStoreUnavailable = "run_title_store_unavailable" // this store cannot rename a run
)

// POST /runs correlation_id (run_correlation_id.go).
const (
	reasonCorrelationIDInvalid = "correlation_id_invalid" // correlation_id is over 128 characters or holds anything but ASCII letters, digits and . _ : / -
)

// POST /runs client and environment (run_context.go, run_context_peers.go).
const (
	reasonRunContextInvalid         = "run_context_invalid"          // client or environment is not 1 to 63 letters, digits, '-', '_' or '.', starting and ending with a letter or digit
	reasonRunContextPeerTooOld      = "run_context_peer_too_old"     // 503: an older server is connected to the database; Retry-After
	reasonRunContextPeersUnreadable = "run_context_peers_unreadable" // 503: the connected servers' releases could not be read
)

// GET /runs/{id}/resources and GET /runs/{id}/files (run_resources.go,
// run_files.go): the two widgets read the identical run-state facts, so they
// share a reason per cause rather than each inventing its own synonym.
const (
	reasonRunInspectNoRunner              = "run_inspect_no_runner"               // this deployment configures no runner at all
	reasonRunInspectTerminal              = "run_inspect_terminal"                // the run has finished; its sandbox is gone
	reasonRunInspectNoSandbox             = "run_inspect_no_sandbox"              // the run never dispatched (or recorded no sandbox ref)
	reasonRunInspectPaused                = "run_inspect_paused"                  // the run is paused
	reasonRunInspectAgentStopped          = "run_inspect_agent_stopped"           // the run is kept with its agent stopped; there is no running sandbox to read
	reasonRunInspectExecStreamUnsupported = "run_inspect_exec_stream_unsupported" // the runner does not support exec streaming
	reasonRunResourcesReadFailed          = "run_resources_read_failed"           // the sandbox resource usage script failed
	reasonRunFilesNoExecSession           = "run_files_no_exec_session"           // the runner returned no exec session
)

// POST /runs/{id}/exec (run_exec.go) and strict audit (audit_strict.go).
const (
	reasonRunExecInvalid     = "run_exec_invalid"     // command is empty or over 128 KiB, or timeout_sec is outside 1 to 300
	reasonRunExecUnavailable = "run_exec_unavailable" // the run cannot take a command now: no runner, not running, ended, paused and not resumed, or a Kubernetes task run whose agent has not started
	reasonRunExecFailed      = "run_exec_failed"      // the runner could not start the command, or lost it before it ended
	reasonRunExecOff         = "run_exec_off"         // 409: the operator left exec out of WARDYN_SSH_CHANNELS, so commands are off for the deployment
	reasonRunExecBusy        = "run_exec_busy"        // 429: the run already holds its most SSH channels and commands at once (WARDYN_SSH_MAX_SESSIONS_PER_RUN)
	reasonAuditUnavailable   = "audit_unavailable"    // strict audit is on and the change's intent row could not be written first; nothing was changed
)

// GET /runs/{id}/output (run_output.go).
const (
	reasonRunOutputTailInvalid   = "run_output_tail_invalid"   // ?tail= is not a positive number of bytes
	reasonRunOutputCursorInvalid = "run_output_cursor_invalid" // the stream's cursor is not <generation>:<offset>
	reasonRunOutputInteractive   = "run_output_interactive"    // the run is interactive and has no pane snapshot to serve
	reasonRunOutputOff           = "run_output_off"            // WARDYN_EXEC_OUTPUT_TAIL=off
	reasonRunOutputNotKept       = "run_output_not_kept"       // no output is kept for the run (one never captured, or one still being captured)
	reasonRunOutputExpired       = "run_output_expired"        // the tail outlived WARDYN_EXEC_OUTPUT_TAIL_TTL, or the run ended past WARDYN_RUN_OUTPUT_RETENTION_DAYS
	reasonRunOutputErased        = "run_output_erased"         // the run's output was erased (404)
	reasonRunOutputNotCaptured   = "run_output_not_captured"   // the run's runner reports it cannot capture a run's output; the recording may have it
)

// GET /runs/{id}/sign-in (run_sign_in.go).
const (
	reasonRunSignInNotAWS     = "run_sign_in_not_aws"    // the run is not an AWS sign-in run
	reasonRunSignInUnreadable = "run_sign_in_unreadable" // the pane, or the capture's audit row, could not be read in time
)

// POST /runs/{id}/computer-folder/bring-back (run_computer_folder_bring_back.go).
const (
	reasonComputerFolderNone             = "computer_folder_none"              // the run has no folder from the person's computer
	reasonComputerFolderCopyInOnly       = "computer_folder_copy_in_only"      // the folder is Copy in only: nothing comes back
	reasonComputerFolderNotSynced        = "computer_folder_not_synced"        // the folder's first sync never landed
	reasonComputerFolderNotRunning       = "computer_folder_not_running"       // the run is not RUNNING: a kill or another end got there first
	reasonComputerFolderPaused           = "computer_folder_paused"            // the run is paused: resuming it for the pass would let its agent write
	reasonComputerFolderAgentUnstoppable = "computer_folder_agent_unstoppable" // the sandbox's PID 1 is not Wardyn's idle main process, so the agent cannot be stopped first
)

// Workloads and their namespace bindings (workloads.go, workload_bindings.go).
const (
	reasonWorkloadsUnavailable       = "workloads_unavailable"         // 501: this store keeps no workloads
	reasonWorkloadInvalid            = "workload_invalid"              // 400: the header or the intent is not a workload the door accepts; diagnostics say where
	reasonWorkloadNotFound           = "workload_not_found"            // 404: no such workload, or one the caller may not reach
	reasonWorkloadSourceConflict     = "workload_source_conflict"      // 409: a custom resource owns the workload (or the API does, for a custom resource)
	reasonWorkloadCapReached         = "workload_cap_reached"          // 422: the owner holds 100 workloads
	reasonWorkloadManagedByK8s       = "workload_managed_by_k8s"       // 409: a custom resource's workload is deleted in Git, or by an admin
	reasonWorkloadBindingNeedsPerson = "workload_binding_needs_person" // 403: a binding is made by a signed-in person, never an API token
	reasonWorkloadBindingInvalid     = "workload_binding_invalid"      // 400: the pool, namespace or service is missing or malformed
	reasonWorkloadBindingConflict    = "workload_binding_conflict"     // 409: the namespace is bound on the pool already
	reasonWorkloadBindingNotFound    = "workload_binding_not_found"    // 404: no such binding
	reasonWorkloadBindingPoolScope   = "workload_binding_pool_scope"   // 422: the pool is a person's own; a binding names an organization pool only
	reasonWorkloadPolicyPinMismatch  = "workload_policy_pin_mismatch"  // 409: a launch resolves to another launch policy digest than its workload's pin
	reasonWorkloadPolicyPinInvalid   = "workload_policy_pin_invalid"   // 400: a pin is not 64 lowercase hex characters
	// A custom resource's status reason (runner_workloads.go), never an HTTP error reason. A launch records
	// workload_binding_inactive as its refusal, so a restart's 200 (launch.reason) and last_refusal may carry it.
	reasonWorkloadPoolMismatch    = "workload_pool_mismatch"    // the resource names a runner pool other than its namespace binding's
	reasonWorkloadBindingInactive = "workload_binding_inactive" // the binding's identity is suspended or retired, its sponsor changed, or the sponsor's access was revoked
)

// A person's disk drive kept on a Mac (member_drives.go): its delete while the Mac is away.
const (
	reasonMemberDriveDeleteDeferred = "member_drive_delete_deferred" // 202: the Mac is offline; the disk is removed when it reconnects
	reasonMemberDriveRecordOnly     = "member_drive_record_only"     // 200: the Mac is no longer registered; only the record was removed
)

// POST /runs Idempotency-Key (runs_idempotency.go).
const (
	reasonIdempotencyKeyInvalid  = "idempotency_key_invalid"   // 400: not one value of 1-255 visible ASCII characters
	reasonIdempotencyKeyReused   = "idempotency_key_reused"    // 422: the key was used with a different request in the last 24 hours
	reasonIdempotencyKeyInFlight = "idempotency_key_in_flight" // 409: a request with the key is still being answered; Retry-After says when to try again
)

// One MCP call's approval raise on the internal route (approvals_mcp_call.go).
const (
	// 400: a requested_scope carrying call_sha256 that is not the hash of its own server, tool and arguments, repeats a key or spells one in another case, shows a tool name that is not its raw tool's, or is on a kind other than tool_call
	reasonMCPCallScopeInvalid = "mcp_call_scope_invalid"
	// 400: an MCP call larger than a person can be shown (arguments over 32 KiB, or a scope over 64 KiB)
	reasonMCPCallTooLarge = "mcp_call_too_large"
	// 400: a requested_scope naming cluster that is not exactly one kubectl write's scope, on tool_call, hashing to its own call_sha256 (approvals_kube_call.go)
	reasonKubeCallScopeInvalid = "kube_call_scope_invalid"
	// 400: a requested_scope naming host and call_sha256 that is not exactly one host rule hold's scope, on tool_call, hashing to its own call_sha256 (approvals_host_call.go)
	reasonHostCallScopeInvalid = "host_call_scope_invalid"
)

// A keyed MCP call's operation key, at its raise and at its send record (approvals_mcp_call_send.go).
const (
	// 409: the key was already sent in its run's namespace with this call; the body names the approval, sent_at and answered
	reasonOperationAlreadySent = "operation_already_sent"
	// 409: the key was already sent in its run's namespace with another call
	reasonOperationKeyReused = "operation_key_reused"
)

// The signed audit receipt, checkpoint and key routes (audit_receipt.go).
const (
	reasonAuditReceiptRequestInvalid   = "audit_receipt_request_invalid"   // 400: events or one run, in the shapes the route reads
	reasonAuditReceiptNotFound         = "audit_receipt_not_found"         // 404: no such audit event, or the run has no audit rows
	reasonAuditReceiptPending          = "audit_receipt_pending"           // 409: newer than the last signed checkpoint; retry after Retry-After
	reasonAuditReceiptUnchained        = "audit_receipt_unchained"         // 409: in no checkpoint and will never be (no row hash, or before signing began)
	reasonAuditReceiptProofUnavailable = "audit_receipt_proof_unavailable" // 409: its checkpoint's stored rows no longer match what was signed
	reasonAuditReceiptTooLarge         = "audit_receipt_too_large"         // 413: more events or checkpoints than one receipt carries
	reasonAuditReceiptSigningOff       = "audit_receipt_signing_off"       // 503: checkpoint signing is off, or its key could not be loaded
	reasonAuditReceiptStoreUnavailable = "audit_receipt_store_unavailable" // 501: needs the Postgres store
	reasonAuditReceiptReadFailed       = "audit_receipt_read_failed"       // 500: the receipt could not be read or assembled
)

// Image admission's refusals (run_image_admission.go): the same values as imageadmit.Reason.
const (
	reasonImageAdmissionNoPolicy    = "image_admission_no_policy"   // no signer the site trusts covers the member's image, or a signer the profile requires does not or is undefined
	reasonImageSignatureMissing     = "image_signature_missing"     // no signature on the image's digest from a signer that covers it
	reasonImageSignatureInvalid     = "image_signature_invalid"     // signed, but by another identity or key than the covering signer requires
	reasonImageAttestationMissing   = "image_attestation_missing"   // the signer did not attest a type it requires
	reasonImageAdmissionUnavailable = "image_admission_unavailable" // the image's registry or a trust root could not be read (503)
)

// A run's model token usage (run_model_usage.go).
const (
	reasonModelUsageUnsupported = "model_usage_unsupported"  // 501: this store keeps no model usage
	reasonModelUsageReadFailed  = "model_usage_read_failed"  // 500: the run's usage rows could not be read
	reasonModelUsageWriteFailed = "model_usage_write_failed" // 500: a usage record could not be stored; the proxy retries
)

// Support sessions (support_grant.go, support_entry.go): an admin's request to help inside someone's run.
const (
	reasonSupportDisabled      = "support_disabled"        // 409: WARDYN_SUPPORT_SESSIONS is off, so a request or an accept is refused
	reasonSupportNotAllowed    = "support_not_allowed"     // 403: the caller may not ask for help in a run: not a super admin signed in as a person, or the run's own owner
	reasonSupportRunIneligible = "support_run_ineligible"  // 409: the run cannot take a helper (not running, lost, operator-owned, a service's, a background task, or local mode)
	reasonSupportGrantOpen     = "support_grant_open"      // 409: the run already has a request or help session open
	reasonSupportGrantNotFound = "support_grant_not_found" // 404: no such open help request on this run, or it was already answered, ended or lapsed
	reasonSupportRequestBad    = "support_request_invalid" // 400: the doors, reason or minutes are not what the route reads
	reasonSupportUnavailable   = "support_unavailable"     // 503: the support grant store is not available here, or could not be read
)

const reasonGPUUnknown = "gpu_unknown" // 400: gpu is not "nvidia" or "render"

// Inputs to a run by reference (run_inputs.go): POST /run-inputs, DELETE /run-inputs/{id} and the create's inputs.
const (
	reasonRunInputsOff        = "run_inputs_off"                   // 403 on an upload, 422 on a create or preflight naming inputs: features.run_inputs is off
	reasonRunInputsDelegated  = "run_inputs_delegated"             // 403: a portal's delegated token cannot give a run inputs
	reasonRunInputsUnavail    = "run_inputs_unavailable"           // 501: this store keeps no run inputs
	reasonRunInputEmpty       = "run_input_empty"                  // 400: the upload has no bytes
	reasonRunInputNameInvalid = "run_input_name_invalid"           // 400: the name is not 1 to 128 of letters, digits, dot, dash and underscore
	reasonRunInputQuota       = "run_input_quota"                  // 429: the caller already holds the most unbound inputs, in number or bytes
	reasonRunInputNotFound    = "run_input_not_found"              // 404: no such unbound input of the caller's, or no such input of the run
	reasonRunInputInvalid     = "run_input_invalid"                // 422: more than 4 inputs, a repeated id, or over 16 MiB in all
	reasonRunInputUnsupported = "run_input_unsupported"            // 422: inputs reach a background run's task in a container sandbox
	reasonRunInputsSubstrate  = "run_inputs_substrate_unsupported" // 422: this server's sandboxes are neither Docker nor Kubernetes, so they cannot stage run inputs
	reasonRunInputUnavailable = "run_input_unavailable"            // 422: an input is not the caller's, is already used by a run, or has expired
	reasonRunInputNameDup     = "run_input_name_duplicate"         // 422: two named inputs share a name
)
