// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// Continues reasons.go's closed set of machine-readable wire reasons (see its
// own header comment for the convention this whole set follows). Split into a
// second file only because #656 slice 3 finishing the route-surface sweep
// pushed reasons.go past scripts/check-file-size.sh's 1000-line gate — not a
// second vocabulary or a different rule. TestReasonDocsMatchReasonsGo and
// TestNoAdHocAuthz both read this file too, so a value declared here is exactly
// as visible to the guards as one declared in reasons.go itself. The revive
// block lives in reasons_revive.go and the auth door blocks in reasons_auth_doors.go,
// split out for the same size gate.

// ownerRefusal's own reason values (run_owner_authority.go): a revive's and a
// run-end-extension's shared re-check of the owner's launch-door capabilities,
// governance profile and model credential. Already used for the audit row
// before #656 slice 3; declared here, not beside ownerRefusal, for the same
// reason the driveRefusal* set is declared here rather than beside refuseDrive.
const (
	reasonOwnerUnitUnreadable = "unit_unreadable" // the owner's captured governance profile could not be read back
	reasonOwnerUnitGone       = "unit_gone"       // the governance profile captured at launch no longer exists
	// reasonOwnerCapability* names the launch door persistedLaunchDoors found
	// closed: the SAME six capability kinds capabilities.go's own cap* consts
	// enumerate, so the reason names the kind rather than repeating a run's
	// specific agent/workspace/policy id (never on the wire).
	reasonOwnerCapabilityAgent             = "capability_agent"
	reasonOwnerCapabilityWorkspace         = "capability_workspace"
	reasonOwnerCapabilityModelProvider     = "capability_model_provider"
	reasonOwnerCapabilityPolicy            = "capability_policy"
	reasonOwnerCapabilityWorkspaceProvider = "capability_workspace_provider"
	reasonOwnerCapabilityComponent         = "capability_component"
	// reasonOwnerCapabilityUnknown is defensive only: capabilityLostReason's
	// (run_owner_authority.go) fallback for a capability kind outside the six
	// above, which persistedLaunchDoors cannot produce today.
	reasonOwnerCapabilityUnknown     = "capability_unknown"
	reasonOwnerModelCredentialErased = "model_credential_erased" // the secret this run's proxy would inject no longer exists
	reasonOwnerModelProviderDisabled = "model_provider_disabled" // the integration supplying this run's credential, or the run's model provider, was turned off
	reasonOwnerModelProviderGone     = "model_provider_gone"     // the model provider that authored this run's credential was deleted (or re-created under a new UID)
	reasonOwnerComponentGone         = "component_gone"          // an organisation's component this run was launched with has since been deleted
	// reasonOwnerUnverifiable is extendRefusal's own bucket (run_owner_authority.go):
	// three arms (proxy config unreadable, config does not load, capability
	// re-check itself failed) that all answer the identical client-facing fact —
	// the owner's authority to extend this run could not be confirmed right now.
	reasonOwnerUnverifiable = "owner_unverifiable"

	// POST /site-config/test-proxy and POST /site-config/test-redirect (site_config_probe.go).
	reasonSiteConfigProbeRequestInvalid = "site_config_probe_request_invalid" // the probe body did not decode
	reasonSiteConfigProbeURLInvalid     = "site_config_probe_url_invalid"     // the probe target is not a plain http(s) URL
	reasonEgressRedirectFromRequired    = "egress_redirect_from_required"     // an egress-redirect edit named no `from`
	reasonEgressRedirectNotFound        = "egress_redirect_not_found"         // no egress_redirects entry matches `from`
	reasonEgressRedirectUnsafeURL       = "egress_redirect_unsafe_url"        // the stored redirect has userinfo, a query string or a fragment, so it is not used
	reasonEgressRedirectRefused         = "egress_redirect_refused"           // another redirect's token or port means runs refuse this one
)

// PATCH /runs/{id} (run_end_wait.go): the run's end and wait budget.
const (
	reasonRunEndWaitNeitherField     = "run_end_wait_neither_field"     // the body set neither ends_at nor wait_budget_sec
	reasonRunWaitBudgetNotANumber    = "run_wait_budget_not_a_number"   // wait_budget_sec was present but null
	reasonRunEndWaitAlreadyFinished  = "run_end_wait_already_finished"  // the run is already in a terminal state
	reasonRunEndWaitFilesGone        = "run_end_wait_files_gone"        // the run ended and its files are no longer kept
	reasonRunEndWaitMaxLifetime      = "run_end_wait_max_lifetime"      // the run has reached its maximum lifetime and is being ended, so its end and wait cannot move
	reasonRunEndWaitStoreUnavailable = "run_end_wait_store_unavailable" // this store cannot change a run's end
	// reasonRunLimitsGateDenied is planRunEndWait's own shared cause: the
	// user_changes_limits gate refused this change, for any of the 4 fields
	// gateRefusal names — the SAME gate regardless of which field it blocked.
	reasonRunLimitsGateDenied   = "run_limits_gate_denied"
	reasonRunEndNoEndNotAllowed = "run_end_no_end_not_allowed" // the deployment's run-limits do not allow No end at all, gate or no gate
	reasonRunEndMustBeFuture    = "run_end_must_be_future"     // ends_at is not after now
	reasonRunWaitBudgetTooSmall = "run_wait_budget_too_small"  // wait_budget_sec is below 1
	reasonRunEndWaitChanged     = "run_end_wait_changed"       // the run changed while the PATCH was being decided
)

// POST /runs (run_end_create.go): the create-time end. The No end refusals reuse
// run_end_no_end_not_allowed and run_limits_gate_denied above.
const (
	reasonRunEndConflictingFields = "run_end_conflicting_fields" // both ends_after_sec and no_end were set
	reasonRunEndAfterTooSmall     = "run_end_after_too_small"    // ends_after_sec is below 1
	reasonRunEndAfterTooLarge     = "run_end_after_too_large"    // ends_after_sec is past 2147483647
)

// notFoundIf's (helpers.go) own reasons: one per resource kind its ~27
// call sites name (#656 slice 3). notFoundIf itself cannot tell one kind
// from another, so each caller supplies its own; declared together here so
// TestReasonDocsMatchReasonsGo sees the whole set in one place. A kind
// already exercised for a DIFFERENT shape entirely (reasonApprovalNotFound,
// #656 slice 1) is reused rather than duplicated — same cause, same const.
// reasonRunNotFound is likewise the SAME literal auditRenewDenied
// (internal.go) already wrote for a renewal on a run that no longer exists.
const (
	reasonWorkspaceNotFound            = "workspace_not_found"
	reasonUserDriveNotFound            = "user_drive_not_found"
	reasonUserDriveAllocationNotFound  = "user_drive_allocation_not_found"
	reasonSSHKeyNotFoundEntity         = "ssh_key_not_found"
	reasonPresetNotFound               = "preset_not_found" // the admin preset-management route named no such preset — reasonPresetUnknown covers a RUN naming one instead
	reasonPolicyNotFound               = "policy_not_found"
	reasonCapabilityGrantNotFound      = "capability_grant_not_found"
	reasonRunNotFound                  = "run_not_found"
	reasonGovernanceMembershipNotFound = "governance_membership_not_found"
	reasonGovernanceUnitNotFoundByID   = "governance_unit_not_found" // governance.go's own by-id GET/PUT/DELETE — distinct from reviveCeiling's reasonOwnerUnitGone (a run's CAPTURED profile going missing later)
	reasonEnrolmentTokenNotFound       = "enrolment_token_not_found"
	reasonDeviceNotFound               = "device_not_found"
	reasonDelegateNotFound             = "delegate_not_found"
	reasonAPITokenNotFoundEntity       = "api_token_not_found"
	reasonRoleMappingNotFound          = "role_mapping_not_found"
)

// helpers.go's own shared foundational refusals (#656 slice 3): one path
// param parse failure, one auth-middleware claims failure, one body-decode
// failure, all reused by dozens of call sites across the package, since the
// cause really is identical regardless of which handler hit it.
const (
	reasonInvalidIDParam            = "invalid_id_param"            // a {param} path segment does not parse as a UUID
	reasonMissingRunClaims          = "missing_run_claims"          // the internal run token's claims could not be read
	reasonRunIDMismatch             = "run_id_mismatch"             // the token's run id does not match the path's {runID}
	reasonWorkspaceStoreUnavailable = "workspace_store_unavailable" // this build has no store configured at all (harness-only; wardynd always wires one)
	// scan-upload's own 3-arm refusal (authSandboxRunUpload's sole caller today,
	// scanresult.go): the same shape a future verify-result/recording caller
	// would reuse the HELPER for for, but not these three specific reasons.
	reasonScanUploadRunNotFound = "scan_upload_run_not_found"
	reasonScanUploadNotGoverned = "scan_upload_not_governed"
	reasonScanUploadWrongTask   = "scan_upload_wrong_task"
	// scopedWorkspaceWrite's 4 callers (#656 slice 3): each validator's whole
	// failure set is one cause bucket, the same grain as reasonSiteConfigInvalid
	// above — a caller already knows which route it called, so the reason need
	// only say "the body failed this route's validation", not which check.
	reasonWorkspaceRequirementsInvalid   = "workspace_requirements_invalid"
	reasonWorkspaceApprovedEgressInvalid = "workspace_approved_egress_invalid"
	// reasonWorkspaceApprovedEgressDeadHost is its own reason, not folded into
	// the bucket above: the remedy is different (use the git-broker/control-plane
	// door this host is already routed through, not fix a malformed domain).
	reasonWorkspaceApprovedEgressDeadHost = "workspace_approved_egress_dead_host"
	reasonWorkspaceDeniedEgressInvalid    = "workspace_denied_egress_invalid"
	reasonWorkspaceLLMCredInvalid         = "workspace_llm_cred_invalid"
	// readCappedBody's own three shapes (helpers.go): shared by every caller that
	// reads a request body under a cap, not only decodeStrictKeys's.
	reasonRequestBodyTooLarge   = "request_body_too_large"
	reasonRequestBodyTimeout    = "request_body_timeout"
	reasonRequestBodyUnreadable = "request_body_unreadable"
)

// POST/Review /runs' model-provider door (run_model_provider.go), the 3 field
// arms outside writeProviderRefusal — which always carries its own reason,
// llmRefusalAuditReason or the generic authz.ReasonModelProviderUnavailable.
const (
	reasonModelProviderIDInvalid         = "model_provider_id_invalid"          // model_provider is not a plain provider id
	reasonModelProviderNotApplicable     = "model_provider_not_applicable"      // model_provider was set on a run that calls no model
	reasonModelProviderNoBlockConfigured = "model_provider_no_block_configured" // model_provider was named but this deployment has no model providers
)

// PUT /model-providers and PUT /site-config: a provider's path_prefixes break a rule (model_provider_path_prefixes.go).
const reasonModelProviderPathPrefixInvalid = "model_provider_path_prefix_invalid"

// PUT /model-providers and PUT /site-config: a provider's alias_hosts break a rule (model_provider_alias_hosts.go).
const reasonModelProviderAliasHostInvalid = "model_provider_alias_host_invalid"

// PUT /model-providers and PUT /site-config: a provider's inference_paths break a rule (model_provider_inference_paths.go).
const reasonModelProviderInferencePathInvalid = "model_provider_inference_path_invalid"

// PUT /model-providers and PUT /site-config: a provider's deployments or deployment routes break a rule (model_provider_deployments.go).
const reasonModelProviderDeploymentInvalid = "model_provider_deployment_invalid"

// POST /internal/* (internal.go, internal_live_run.go): the sidecar/proxy
// surface, not the member-facing API.
const (
	reasonInternalDecisionLogInvalid        = "internal_decision_log_invalid"         // the egress decision log body did not decode, or a call-end record carried a decision's fields; an egress reservation's body did not decode
	reasonInternalDecisionUnrecorded        = "internal_decision_unrecorded"          // the decision's egress row was neither written nor spooled; retry
	reasonInternalMCPToolDigestsUnavailable = "internal_mcp_tool_digests_unavailable" // no store keeps first-seen MCP tool digests; the proxy keeps them in memory
	reasonGroundtruthBatchInvalid           = "groundtruth_batch_invalid"             // the ground-truth batch body did not decode
	reasonGroundtruthBatchTooLarge          = "groundtruth_batch_too_large"           // the batch named more than 1000 events
	reasonGroundtruthActionNotKernel        = "groundtruth_action_not_kernel"         // an event's action lacks the required kernel. prefix
	reasonGroundtruthActionRefused          = "groundtruth_action_refused"            // a gVisor stream event's action is not one of the six the stream writes (groundtruthActionRefusal)
	reasonGroundtruthWriteFailed            = "groundtruth_write_failed"              // persisting a ground-truth event failed
	// reasonInternalApprovalRequestInvalid, reasonUnsupportedInternalApprovalKind,
	// reasonMissingRequestedScope and reasonReservedScopeKey are
	// handleInternalRequestApproval's own refusals (internal.go); the latter
	// three are already the exact strings its own s.auditAuthFailedAs call
	// wrote before #656 slice 3 gave them a reasons.go home.
	reasonInternalApprovalRequestInvalid   = "internal_approval_request_invalid"
	reasonUnsupportedInternalApprovalKind  = "unsupported_internal_approval_kind"
	reasonMissingRequestedScope            = "missing_requested_scope"
	reasonReservedScopeKey                 = "reserved_scope_key"
	reasonInternalApprovalCountUnavailable = "internal_approval_count_unavailable" // the per-run approval count could not be read
	reasonInternalApprovalCapReached       = "internal_approval_cap_reached"       // the run already holds the maximum number of approvals
	reasonBrokerNotConfigured              = "broker_not_configured"               // this deployment configures no credential broker
	reasonMintGrantIDRequired              = "mint_grant_id_required"              // the mint request named no grant_id
	// reasonBrokeredForgeSingleLane{,Unverifiable} are handleInternalMint's own
	// single-lane guard (internal.go); already the exact strings its own audit
	// row wrote before #656 slice 3 put them on the wire too.
	reasonBrokeredForgeSingleLane             = "brokered_forge_single_lane"
	reasonBrokeredForgeSingleLaneUnverifiable = "brokered_forge_single_lane_unverifiable"
	reasonGrantRunMismatch                    = "grant_run_mismatch"          // the grant belongs to a different run
	reasonGrantNotFound                       = "grant_not_found"             // no such grant
	reasonGrantRequiresSPIRE                  = "grant_requires_spire"        // the grant needs the embedded SPIRE identity provider
	reasonGrantRunRevoked                     = "grant_run_revoked"           // the run's credentials were revoked, so nothing is minted for it
	reasonGrantNotApproved                    = "grant_not_approved"          // the grant's approval is not in the approved state
	reasonGrantRefRulesetRequired             = "grant_ref_ruleset_required"  // a required GitHub ref ruleset does not confine the repository
	reasonGrantKindUnsupported                = "grant_kind_unsupported"      // this server cannot mint a credential of the grant's kind
	reasonRunRenewStoreUnavailable            = "run_renew_store_unavailable" // no store configured to verify the run is still alive
	reasonRunRenewReadFailed                  = "run_renew_read_failed"       // reading the run for the renew gate failed
	reasonRunRenewStampFailed                 = "run_renew_stamp_failed"      // stamping the run's token-renewed marker failed
	reasonRunRenewLeaseBusy                   = "run_renew_lease_busy"        // the run's runner lease is being sent by another holder; retry
	reasonDeviceCertRefused                   = "run_device_cert_refused"     // a macOS sandbox's Mac no longer passes the MDM device-certificate check; final
	reasonDeviceCertUnchecked                 = "run_device_cert_unchecked"   // the Mac's MDM device certificate could not be checked now; retry
	reasonDeviceCertUnmatched                 = "run_device_cert_unmatched"   // the Mac's MDM device certificate chains to the CA but fails mdm_device_cert_match; final
	// reasonInternalLivenessReadFailed is refuseTerminalRun's own 503
	// (internal_live_run.go) — the shared /internal/* liveness gate every
	// sidecar door runs through.
	reasonInternalLivenessReadFailed = "internal_liveness_read_failed"
	// reasonViaOrgUpstreamProxyRefused is the via_org route's 503 when the run's engine cannot be built because
	// the site's upstream proxy URL writes its host in a spelling the proxy refuses (via_org.go): no retry helps.
	reasonViaOrgUpstreamProxyRefused = "via_org_upstream_proxy_refused"
)

// internalAuth's run-certificate check (internal_peer.go), only with WARDYN_INTERNAL_MTLS on: a request that
// did not come through a runner's relay must also present its run's certificate.
const (
	// No client certificate was presented.
	reasonInternalPeerRequired = "internal_peer_required"
	// The certificate did not verify against the SPIRE bundle, or has expired.
	reasonInternalPeerInvalid = "internal_peer_invalid"
	// The certificate's SPIFFE ID is not a run's in this trust domain.
	reasonInternalPeerNotARun = "internal_peer_not_a_run"
	// The certificate names a different run than the token.
	reasonInternalPeerMismatch = "internal_peer_mismatch"
)

// The credential-injection sinks' own closed set (injection.go's
// storeReadRefusal and its callers across injection_provider_key.go,
// injection_awssso.go, provider_subscription.go, internal.go): one reason per
// cause, shared across every lane that hits the identical store-level fact
// rather than each inventing a synonym — sinkStoreUnreachable's own sentence
// already flows to several of these unchanged.
const (
	reasonSinkStoreUnavailable = "store_unavailable" // the credential store did not answer (transient)
	reasonSinkSecretNotFound   = "not_found"         // the named secret is not in the store
	reasonSinkSecretRefused    = "refused"           // the secret exists but the store refused to serve it
	reasonSinkResolveFailed    = "resolve_failed"    // resolving a subscription/managed token failed for a reason other than an unreachable store
	// reasonProviderStoreRefused is providerStoreReadRefusal's own split of
	// reasonSinkSecretRefused: a person's own model-provider credential, never
	// the generic secret sentence.
	reasonProviderStoreRefused = "store_refused"
)

// /internal/sso-token (ssotoken.go).
const (
	reasonSSOTokenNoSecretStore = "sso_token_no_secret_store" // this deployment configures no secret store
	reasonSSOTokenWrongRunKind  = "sso_token_wrong_run_kind"  // the run is not an aws-sso container-login run
)

// /api/v1/model-providers/{id}/sign-in (provider_signin.go), the console's
// own sign-in door (distinct from run-create's model-provider choice,
// run_model_provider.go).
const (
	reasonProviderSignInNoBlock            = "provider_sign_in_no_block"             // this deployment configures no model providers
	reasonModelProviderNotFoundEntity      = "model_provider_not_found"              // no such provider, or the caller may not see it
	reasonProviderSignInUntyped            = "provider_sign_in_untyped"              // no login convention is wired for this provider's kind
	reasonProviderSignInDisabled           = "provider_sign_in_disabled"             // the provider is turned off
	reasonProviderSignInConfigUnreadable   = "provider_sign_in_config_unreadable"    // the site config could not be read
	reasonProviderSignInPreviewBlocked     = "provider_sign_in_preview_blocked"      // a previewing admin cannot capture into the previewed identity
	reasonProviderSignInNoPortal           = "provider_sign_in_no_portal"            // the Bedrock provider names no SSO portal/region
	reasonProviderSignInAccountAmbiguous   = "provider_sign_in_account_ambiguous"    // more than one account could serve this caller, unpinned
	reasonProviderSignInNoImage            = "provider_sign_in_no_image"             // no sign-in image resolves for this agent
	reasonProviderSignInCaptureBodyInvalid = "provider_sign_in_capture_body_invalid" // the capture body did not decode, or run_id is not a UUID
	reasonProviderSignInAWSByHelper        = "provider_sign_in_aws_by_helper"        // this Bedrock provider captures via the CLI helper, not this door
	// reasonHarnessPasteInvalid is harnessPasteRefusal's own bucket (shared with
	// harnesscred.go's identical door): via-helper/empty/too-long all fail the
	// same paste-shape validation.
	reasonHarnessPasteInvalid          = "harness_paste_invalid"
	reasonProviderSignInNotYourRun     = "provider_sign_in_not_your_run"    // the named run is not this caller's own sign-in for this provider
	reasonProviderSignInCaptureChanged = "provider_sign_in_capture_changed" // the provider's address changed since this sign-in was launched
)

// errRecordCeilingLimit's own wire reason (workspace_run_launch.go): a launch
// refused by the acting principal's governance profile limits (interactive
// not allowed, or the concurrent-run cap) — shared by every launch door that
// maps the sentinel to a 403 (provider_signin.go, harnesscred_launch.go,
// record.go), since it is the identical cause regardless of which door hit it.
const reasonRecordCeilingLimit = "record_ceiling_limit"

// /internal/injection/{grantID} (injection.go): the proxy's own api_key
// resolve door. Most values here are already the exact strings each site's
// own secret.read audit row wrote.
const (
	reasonInjectionGrantNotAPIKey     = "injection_grant_not_api_key"
	reasonInjectionReservedSecretName = "reserved_secret_name"
	reasonInjectionInvalidHeaderName  = "invalid_header_name"
)

// Record Mode (record.go): per-task recording sandboxes and their promotion
// to durable requirement rows.
const (
	reasonRecordSessionNameRequired = "record_session_name_required"
	reasonRecordLabelCollision      = "record_label_collision"
	reasonRecordNoRunner            = "record_no_runner"
	reasonRecordImportStepBusy      = "record_import_step_busy"
	reasonRecordPromoteNoRecording  = "record_promote_no_recording"
	// reasonRecordPromoteRejected is promotableRecordHosts' own bucket: several
	// distinct pre-promotion checks (incomplete/borrowed/plumbing/contradicted/
	// shapeless evidence) all refuse a promotion for the same reason — the
	// entry is not durable-policy material yet.
	reasonRecordPromoteRejected          = "record_promote_rejected"
	reasonRecordPromoteHostNotPromotable = "record_promote_host_not_promotable"
	reasonRecordPromoteCapReached        = "record_promote_cap_reached"
	reasonRecordPromoteConflict          = "record_promote_conflict"
)

// /api/v1/user-types (user_types.go).
const (
	reasonUserTypeRequestInvalid    = "user_type_request_invalid" // the body fails userTypeFromRequest's shape validation
	reasonUserTypeConflict          = "user_type_conflict"        // the id or name collides with an existing type
	reasonUserTypeNotFound          = "user_type_not_found"
	reasonUserTypeIDImmutable       = "user_type_id_immutable"         // the body's id does not match the path
	reasonUserTypeBuiltInNoPriority = "user_type_built_in_no_priority" // the built-in type never wins a tie, so it takes no priority
	reasonUserTypeBuiltInImmutable  = "user_type_built_in_immutable"   // the built-in type cannot be removed
	reasonUserTypeInUse             = "user_type_in_use"               // a role mapping, grant or token stamp still names this type
	reasonUserTypeDeleteConflict    = "user_type_delete_conflict"      // something started naming it between the read and the delete
)

// /api/v1/key-domains (key_domains.go). The unknown-domain and ambiguous-
// membership refusals are authz reasons (authz.ReasonKeyDomainUnknown,
// authz.ReasonKeyDomainAmbiguous).
const (
	reasonKeyDomainRequestInvalid     = "key_domain_request_invalid"      // the subject type, subject or body fails validation
	reasonKeyDomainAssignmentNotFound = "key_domain_assignment_not_found" // a delete named an assignment that is not there
	reasonKeyDomainsStoreUnavailable  = "key_domains_store_unavailable"   // no Postgres-backed key-domain service is wired
)

// POST /runs/{id}/attach (attach.go): the interactive WebSocket door.
const (
	reasonAttachNoRunner          = "attach_no_runner"           // this deployment configures no runner
	reasonAttachTicketNotYourRun  = "attach_ticket_not_your_run" // the ticket's stamped principal is not this run's owner
	reasonAttachNotRunning        = "attach_not_running"         // the run is not in the RUNNING state
	reasonAttachRunKept           = "attach_run_kept"            // the run is kept (ended/lost); its agent is stopped
	reasonAttachNoSandbox         = "attach_no_sandbox"          // the run has no sandbox ref
	reasonAttachResumeFailed      = "attach_resume_failed"       // thawing a paused run for the attach failed
	reasonAttachTicketMintFailed  = "attach_ticket_mint_failed"  // mintAttachTicket failed
	reasonAttachTakeoverNoHolder  = "attach_takeover_no_holder"  // nobody is currently attached to this run
	reasonAttachSessionCapReached = "attach_session_cap_reached" // this run already has the maximum number of live terminal sessions on this replica
)

// /api/v1/presets (presets.go): validatePresetRequest's whole check is
// one cause bucket, the same grain as reasonSiteConfigInvalid. Deliberately
// NOT split per arm (#656 final review round L2 considered it: the "user type
// does not exist" and "unknown confinement_class" arms echo POST /runs' own
// per-field reasons) — this is an operator-only authoring route, the field
// the caller sent is already in the 400's own message, and slice 1's
// reasonWorkspaceRequestInvalid bucket is the same policy for the same kind
// of route.
const reasonPresetRequestInvalid = "preset_request_invalid"

// /api/v1/model-providers/{id}/credential (model_provider_credentials.go):
// the console's own key/token storage door, distinct from the sign-in door
// (provider_signin.go) and run-create's model-provider choice
// (run_model_provider.go).
const (
	reasonModelProviderCredentialNoStore          = "model_provider_credential_no_store"          // this deployment configures no secret store
	reasonModelProviderCredentialNoPerson         = "model_provider_credential_no_person"         // the caller resolves to no storable identity (e.g. the admin token)
	reasonModelProviderCredentialIsSignIn         = "model_provider_credential_is_sign_in"        // this provider's kind is a sign-in, not a pasted key/token
	reasonModelProviderCredentialBodyInvalid      = "model_provider_credential_body_invalid"      // the body did not decode, or value is empty
	reasonModelProviderCredentialTooShort         = "model_provider_credential_too_short"         // the value is below the mask's minimum length
	reasonModelProviderCredentialStoreUnavailable = "model_provider_credential_store_unavailable" // the secret store did not answer (transient)
)

// GET /api/v1/runs/{id}/recording-chain (recording_chain.go): a recording's stretch of the audit chain.
const (
	reasonRecordingChainKeyRequired = "recording_chain_key_required" // the check named no recording key
	reasonRecordingChainBusy        = "recording_chain_busy"         // another recording's range check is walking the log on this replica
)

// /api/v1/admin/audit (audit.go): the security tier's audit-log query,
// export and chain-verification doors.
const (
	reasonAuditInvalidRunID                = "audit_invalid_run_id"
	reasonAuditExportStoreUnavailable      = "audit_export_store_unavailable"
	reasonAuditExportReadFailed            = "audit_export_read_failed"
	reasonAuditScopeUnavailable            = "audit_scope_unavailable"
	reasonAuditChainVerifyStoreUnavailable = "audit_chain_verify_store_unavailable"
	reasonAuditChainVerifyBusy             = "audit_chain_verify_busy"
	reasonAuditChainSweepFailed            = "audit_chain_sweep_failed"
	reasonAuditInvalidTimestampParam       = "audit_invalid_timestamp_param"
	reasonAuditInvalidActorType            = "audit_invalid_actor_type"
	reasonAuditInvalidOrigin               = "audit_invalid_origin"
	reasonAuditInvalidDestCategory         = "audit_invalid_dest_category"
	reasonAuditInvalidCPContact            = "audit_invalid_cp_contact"
	reasonAuditUnitTargetFilter            = "audit_unit_target_filter"
	reasonAuditUnitDataFilter              = "audit_unit_data_filter"
	reasonAuditInvalidExportForm           = "audit_invalid_export_form"
	reasonAuditPartitionNotFound           = "audit_partition_not_found"
	reasonAuditPartitionOpen               = "audit_partition_open"
	reasonAuditRetentionStoreUnavailable   = "audit_retention_store_unavailable"
	reasonAuditRetentionReadFailed         = "audit_retention_read_failed"
	reasonAuditRetentionBodyInvalid        = "audit_retention_body_invalid"
	reasonAuditRetentionDropFailed         = "audit_retention_drop_failed"
)

// POST /api/v1/sources/{id}/scan and the admin bulk scan (source_scan.go).
const (
	reasonSourceNotFound            = "source_not_found"
	reasonSourceScanAlreadyRunning  = "source_scan_already_running"
	reasonSourceScanUnsupportedKind = "source_scan_unsupported_kind" // this source kind has nothing to scan
	// reasonSourceScanFailed is scanLocalDirSource's own bucket: whatever
	// `detail` names, the scan itself did not complete.
	reasonSourceScanFailed   = "source_scan_failed"
	reasonSourceScanNoRunner = "source_scan_no_runner"
	// reasonSourceScanRunnerBound: the folder is bound to a runner, so Wardyn cannot read it here.
	reasonSourceScanRunnerBound = "source_scan_runner_bound"
)

// POST /runs and POST /runs/preflight's policy resolution (inline_policy.go):
// resolveRunPolicy and boundUserSpec, shared by create and the dry-run
// preview so the two can never disagree.
const (
	reasonInlinePolicyXOR  = "inline_policy_xor" // policy_id and inline_policy were both set
	reasonPolicyIDNotFound = "policy_id_not_found"
	// reasonInlinePolicyInvalid is the whole resolution chain's bucket
	// (grant filtering, domain-count cap, validatePolicySpec,
	// validateInlineSecretRefs — inline or stored): one cause, "this
	// policy/spec fails validation", the same grain as reasonSiteConfigInvalid.
	reasonInlinePolicyInvalid = "inline_policy_invalid"
)

// GET/PUT /api/v1/ui-layout (ui_layout.go): the console's own saved-layout
// door.
const (
	reasonUILayoutInvalidPreset          = "ui_layout_invalid_preset"
	reasonUILayoutTooManyWidgets         = "ui_layout_too_many_widgets"
	reasonUILayoutUnknownWidget          = "ui_layout_unknown_widget"
	reasonUILayoutInvalidGeometry        = "ui_layout_invalid_geometry"
	reasonUILayoutPersistenceUnavailable = "ui_layout_persistence_unavailable"
)

// /scm/azure-devops/signin and its callback (ado_entra.go): the console's own
// Azure DevOps per-person sign-in doors, distinct from the ADOEntraFailure
// enum a REDEMPTION classifies as (ado_entra_store.go, its own documented
// guard exception). DELETE /scm/azure-devops/connection (ado_pat_console.go)
// reuses the no-session and unconfigured values.
const (
	reasonADOSignInUnconfigured = "ado_sign_in_unconfigured"
	reasonADOSignInForeignApp   = "ado_sign_in_foreign_app"
	reasonADOSignInNoSession    = "ado_sign_in_no_session"
	reasonADOSignInScopeInvalid = "ado_sign_in_scope_invalid"
	// reasonADOSignInPromptInvalid: ?prompt= (adoRequestedPrompt) is set to
	// anything other than "" or "select_account" — landed on main (#659 Q2)
	// after this branch was cut, caught by the merge's own guard re-run
	// (#656 final review round).
	reasonADOSignInPromptInvalid = "ado_sign_in_prompt_invalid"
	// ReasonADOPATNeedsConsoleApp is S1 (ErrADOMintNeedsSecret): a minted_pat
	// row the console cannot redeem with its own secret. Exported for the boot
	// log in cmd/wardynd.
	ReasonADOPATNeedsConsoleApp = "ado_pat_needs_console_app"
)

// GET /model-providers-entra/signin and the callback it shares with the Azure
// DevOps sign-in (azure_foundry_entra.go): the per-row door of the Azure
// Foundry capture. The callback answers a refusal the person can act on as a
// redirect with a fixed code (the vocabulary of the Azure DevOps callback plus
// row_changed) and an attack-shaped one in band.
const (
	reasonAzureSignInUnconfigured     = "azure_sign_in_unconfigured"     // no console Entra sign-in is configured
	reasonAzureSignInUnknownRow       = "azure_sign_in_unknown_row"      // the uid is not an azure_foundry provider
	reasonAzureSignInNoSession        = "azure_sign_in_no_session"       // no session subject to bind the capture to
	reasonAzureCallbackCookiesInvalid = "azure_callback_cookies_invalid" // the one-time nonce or verifier cookie is missing, or the stamped row is malformed
	reasonAzureCallbackMissingCode    = "azure_callback_missing_code"    // the authority redirected back with no code
	reasonHostNotEndpoint             = "host_not_endpoint"              // the requested host is not the Azure provider's own endpoint
)

// POST /workspace-providers/git/{id}/org-check (ado_pat_orgcheck.go).
const (
	reasonADOOrgCheckUnknownRow   = "ado_org_check_unknown_row"  // no such row, or not the row that creates tokens (D-6)
	reasonADOOrgCheckOrganisation = "ado_org_check_organisation" // the row names no organisation and the request named none it serves
)

// PUT/DELETE /me/scm/azure-devops/token (ado_own_pat.go): a person adding or
// removing their own Azure DevOps token. A caller with no session subject is
// answered with reasonADOSignInNoSession, the same cause at the sign-in door.
const (
	reasonADOOwnPATUnknownRow       = "ado_own_pat_unknown_row"       // no own-token row the caller may use has this address
	reasonADOOwnPATTokenInvalid     = "ado_own_pat_token_invalid"     // the pasted value is empty, too long, or has spaces
	reasonADOOwnPATExpiryInvalid    = "ado_own_pat_expiry_invalid"    // expires_on is not a date after today
	reasonADOOwnPATExpiryTooLong    = "ado_own_pat_expiry_too_long"   // expires_on is past the row's pat_max_days
	reasonADOOwnPATRejected         = "ado_own_pat_rejected"          // Azure DevOps did not accept the token for the organisation
	reasonADOOwnPATIdentityMismatch = "ado_own_pat_identity_mismatch" // the token belongs to another account (never named)
	reasonADOOwnPATCheckUnavailable = "ado_own_pat_check_unavailable" // Azure DevOps could not be asked; nothing is known
	reasonADOOwnPATRequestRefused   = "ado_own_pat_request_refused"   // Azure DevOps answered 400: it refused the request, not the token
)

// The own-token arm of the Azure DevOps injection resolve
// (runs_dispatch_ado_own_pat.go), beside reasons.go's Azure DevOps resolve set.
const (
	reasonADOOwnPATNotAdded = "ado_own_pat_not_added" // the run's owner has no token of their own stored for the row
	reasonADOOwnPATExpired  = "ado_own_pat_expired"   // the owner's token has reached the expiry they entered
	reasonADOOwnPATOtherOrg = "ado_own_pat_other_org" // the owner's token is for a different organisation than the run's
)

// The callback half of the same door (consumeADOCookies, handleADOCallback):
// browser-reachable (the identity provider's own redirect lands here), and
// previously answered with a bare http.Error — no JSON body, no reason at
// all. reasonADOCallbackCookiesInvalid covers
// all three single-use state/nonce/pkce cookie causes as one bucket: the
// remedy is identical for all three (start the sign-in again from Settings),
// so there is nothing a caller could do differently by telling them apart.
// reasonADOCallbackIdentityBinding and reasonADOCallbackUnusableGrant reuse
// the EXACT strings this callback's own auditADOCapture rows already carried
// for these two causes, unchanged by this fix; its store-write failure reuses
// reasonStoreError directly rather than a third name for "a store errored".
const (
	reasonADOCallbackCookiesInvalid  = "ado_callback_cookies_invalid"
	reasonADOCallbackMissingCode     = "ado_callback_missing_code"
	reasonADOCallbackIdentityBinding = "identity_binding"
	reasonADOCallbackUnusableGrant   = "unusable_grant"
	// reasonEndpointOIDCIssuerMismatch is an endpoint sign-in whose identity token came from an authority other
	// than the one the console signs the person in with, under the console binding. Unlike identity_binding
	// (the token is another person's), the person cannot fix it: their admin pointed the provider at the wrong
	// authority.
	reasonEndpointOIDCIssuerMismatch = "identity_issuer_mismatch"
	// reasonEndpointOIDCIDTokenMissing is an endpoint sign-in on a row that asks for an identity token (openid)
	// whose authority answered the token request successfully but with none. The admin turns require_id_token off
	// when the client cannot ask for openid.
	reasonEndpointOIDCIDTokenMissing = "id_token_missing"
	// reasonEndpointOIDCScopeRefused is an endpoint sign-in the authority refused with invalid_scope: one of the
	// requested scopes (openid, offline_access or the row's own) was not granted. Which one is not known.
	reasonEndpointOIDCScopeRefused = "scope_refused"
)

// The sign-in door and callback of a custom endpoint that signs people in (endpoint_oidc.go), and the paste
// door's refusal for such a row (model_provider_credentials.go). The callback's invalid reason buckets every
// state, one-time cookie, MAC, session and stamped-row cause as one: the remedy is the same for all.
const (
	reasonModelProviderCredentialSignsIn = "model_provider_credential_signs_in"
	reasonEndpointOIDCUnconfigured       = "endpoint_oidc_unconfigured"
	reasonEndpointOIDCUnknownRow         = "endpoint_oidc_unknown_row"
	reasonEndpointOIDCNoSession          = "endpoint_oidc_no_session"
	reasonEndpointOIDCAuthority          = "endpoint_oidc_authority_unavailable"
	reasonEndpointOIDCCallbackInvalid    = "endpoint_oidc_callback_invalid"
	reasonEndpointOIDCMissingCode        = "endpoint_oidc_callback_missing_code"
)

// POST /api/v1/me/view (user_view.go): the admin/security-admin user-view
// toggle.
const (
	reasonUserViewNoHuman      = "user_view_no_human"
	reasonUserViewInvalidField = "user_view_invalid_field"
	reasonUserViewTypeInvalid  = "user_view_type_invalid"
	reasonUserViewNoSession    = "user_view_no_session"
)

// /api/v1/sources (sources.go): the shared source library.
const (
	reasonSourceWriteInvalid   = "source_write_invalid" // validateSourceWrite's own bucket
	reasonSourceDeleteConflict = "source_delete_conflict"
	reasonSourceInUse          = "source_in_use"
)

// /api/v1/admin/branding (branding.go).
const (
	reasonBrandingNotBranded       = "branding_not_branded"
	reasonBrandingStoreUnavailable = "branding_store_unavailable"
	reasonBrandingBodyUnreadable   = "branding_body_unreadable"
)

// writeServerError's own classified/unclassified split (writeservererror.go):
// the ONE 5xx chokepoint ~149 sites in this package were written against
// before it existed. reasonInternalError is deliberately the single generic
// fallback for everything writeServerError does not otherwise classify —
// never the driver text err carries (that stays in the log line, not the
// wire), just enough for a caller to tell "server-side, not yours" from a
// specific classified cause.
const (
	reasonOrgRevoked    = "org_revoked"
	reasonInternalError = "internal_error"
)

// GET /api/v1/directory/search (directory_search.go).
const (
	reasonDirectorySearchQueryTooShort = "directory_search_query_too_short"
	reasonDirectorySearchUnknownType   = "directory_search_unknown_type"
	reasonDirectorySearchRateLimited   = "directory_search_rate_limited"
	reasonDirectorySearchFailed        = "directory_search_failed"
)

// POST /api/v1/runs/preflight (preflight.go): an authorised caller at the
// per-person rate limit, so not an authz.denied reason and not audited.
const reasonPreflightRateLimited = "preflight_rate_limited"

// GET /api/v1/workspaces/{id}/branches (workspace_branches.go). It also answers
// reasonWorkspaceRepoUnknown (reasons.go) for a repository the workspace does not carry.
const reasonBranchListRateLimited = "branch_list_rate_limited"

// POST /api/v1/runs and POST /api/v1/runs/preflight (run_fit.go): the runs namespace's
// ResourceQuota cannot hold this run. A 422 before the mint, not audited, like run_quota.
const reasonNamespaceQuotaExceeded = "namespace_quota_exceeded"

// /api/v1/base-images (base_images.go).
const (
	reasonBaseImageWriteInvalid = "base_image_write_invalid" // validateBaseImageWrite's own bucket
	reasonBaseImageInUse        = "base_image_in_use"
	reasonBaseImageNotFound     = "base_image_not_found"
	// A prewrapped image (base_images_prewrapped.go): registered by digest, checked on this control
	// plane's own cluster, retried only from refused or interrupted.
	reasonPrewrappedImageNotPinned   = "prewrapped_image_not_pinned"
	reasonPrewrappedCheckUnavailable = "prewrapped_check_unavailable"
	reasonPrewrappedCheckInProgress  = "prewrapped_check_in_progress"
	reasonPrewrappedAlreadyReady     = "prewrapped_already_ready"
	// A workspace write or a run named a prewrapped image with no ready row (sources.go, run doors).
	reasonPrewrappedImageNotRegistered = "prewrapped_image_not_registered"
	// A run of a prewrapped image refused at sandbox create (run_placement_dispatch.go): its runner's
	// architecture is not one the image was checked on, or the runner reports none.
	reasonPrewrappedPlatformMismatch = "prewrapped_platform_mismatch"
	reasonPrewrappedPlatformUnknown  = "prewrapped_platform_unknown"
)

// DELETE /people/{principal}/credentials (credential_erase.go).
const (
	reasonCredentialErasePrincipalRequired = "credential_erase_principal_required"
	reasonCredentialEraseOperatorNamespace = "credential_erase_operator_namespace"
	// The Azure DevOps sign-in's configuration could not be read, so the erase
	// could not take the sign-in's lock and refused (#1478).
	reasonCredentialEraseSignInConfigUnreadable = "credential_erase_signin_config_unreadable"
	// Revoking a token of the person's runs did not finish, so nothing was erased; POST /erasure too.
	reasonCredentialEraseRevokeUnfinished = "credential_erase_revoke_unfinished"
)

// /me/secrets and /shared-secrets (secrets_explicit.go): the caller has no personal namespace to name
// (the admin token, local mode, a device or a delegated portal), so 403.
const reasonSecretPersonalNeedsPerson = "secret_personal_needs_person"

// A write of a stored credential that began before an erase of its owner (writeServerError):
// 409, nothing saved, a new attempt lands.
const reasonCredentialErasedDuringWrite = "credential_erased_during_write"

// POST /people/{principal}/erasure (person_erasure.go).
const (
	// scopes is not a non-empty list of known scope names.
	reasonErasureScopeUnknown = "erasure_scope_unknown"
	// The person named is the caller, and a scope other than credentials was asked for.
	reasonErasureSelfRefused = "erasure_self_refused"
	// The principal names the operator namespace, which is no person's.
	reasonErasureOperatorNamespace = "erasure_operator_namespace"
	// A scope failed part way: the body names what is done and what is left.
	reasonErasureIncomplete = "erasure_incomplete"
)

// POST /people/{principal}/tokens/revoke (people.go): a token could not be revoked, or one is still live
// after the call; the body lists the ids revoked so far.
const reasonTokenRevokeUnfinished = "token_revoke_unfinished"

// GET /permissions/explain (capabilities_explain.go).
const reasonExplainPrincipalInvalid = "explain_principal_invalid"

// GET /admin/credentials/inventory (credential_inventory.go).
const reasonCredentialInventoryNoMeta = "credential_inventory_no_meta"

// PUT /internal/recordings/{runID} (recording.go).
const (
	reasonRecordingOff         = "recording_off"
	reasonRecordingTooLarge    = "recording_too_large"
	reasonRecordingErased      = "recording_erased"
	reasonRecordingInvalidPart = "recording_invalid_part" // {part} is not canonical decimal >= 2 (handleUploadRecordingPart)
	// reasonRecordingFinalInvalid is a recording.FinalHeader that does not name the upload's own part (400).
	reasonRecordingFinalInvalid = "recording_final_invalid"
	// reasonRecordingSealed is any part but 1 once the run's recording is sealed, other than the sealed part sent
	// again with its mark, and an upload in flight when the cast was sealed that would change it (409).
	reasonRecordingSealed = "recording_sealed"
	// reasonRecordingSuperseded is an upload in flight when the run's agent was started again: it belongs to the cast
	// that start replaced (409).
	reasonRecordingSuperseded = "recording_superseded"
	// reasonRecordingPartLimit is recording.upload's ONLY name for a part
	// above types.RecordingMaxParts — the wire reason AND the nested
	// audit-detail field this refusal's own recording.upload row carries
	// (#656 final review round L3: recording.go used to declare a second,
	// separately-drifting const for the identical fact; deleted in favor of
	// this one).
	reasonRecordingPartLimit = "part_limit"
)

// The Azure DevOps escalation's decision rule (injection_ado_capability.go).
const (
	reasonADODecisionScopeInvalid = "ado_decision_scope_invalid"
	reasonADOAccessAboveCeiling   = "ado_access_above_ceiling"
)

// reasonReservedPrincipal is the SAME value as authFailedReservedPrincipal
// (oidc.DenialReservedPrincipal) — a literal here so the docs guard, which
// only reads this file, can see it (#656 slice 3).
const reasonReservedPrincipal = "reserved_principal"

// /internal/scan-results/{runID} (scanresult.go).
const (
	reasonScanFactsInvalid     = "scan_facts_invalid"
	reasonScanUploadSuperseded = "scan_upload_superseded"
)

// POST /policies/grade (policy_grade.go) — a dry-run grading preview,
// distinct from the real policy CRUD door (reasonPolicyRequestInvalid) even
// though both run validatePolicySpec.
const reasonPolicyGradeSpecInvalid = "policy_grade_spec_invalid"

// The AI Run Composer's profile synthesis (profile.go).
const reasonSynthesizedProfileInvalid = "synthesized_profile_invalid"

// The user-drive resolver's own closed enum (user_drives_resolve.go) members
// that reach writeDriveError's wire body. driveUnavailableGroups,
// driveUnavailableUnknown and driveUnavailableGovernance stay declared beside
// their own GET /me field instead — they never reach errorBody.Reason, so
// TestReasonDocsMatchReasonsGo does not need to see them, and docs/sdk.md does
// not document them (#656 slice 2 review round S3: a documented-but-unsent
// reason is worse than an undocumented one, and `unavailable` collided with
// ADOEntraFailure's own reason of the same name).
const (
	driveUnavailableUserType    = "user_type_unknown" // the caller's stamped user type no longer exists. 403 at launch.
	driveUnavailableUnmountable = "unmountable"       // an allocation EXISTS and cannot be mounted — a home name that cannot name a directory, a share that is not there. 422 at launch, and the one state whose remedy is an admin's, not the member's.

	// driveRefusalSubjectUnsupported is unmountable for a sign-in subject no home is derived from
	// (types.DriveSubjectFoldsOntoASCII); an admin's home override is the remedy. 422 at launch and
	// preview, 400 at the admin reclaim, and GET /me's user_drive_unavailable token for the same state.
	driveRefusalSubjectUnsupported = "drive_subject_unsupported"
)

// Moved here from beside their own call sites (#656 final review round):
// each was already a named, wire-reaching const, just declared in a file
// TestReasonDocsMatchReasonsGo never reads. No call site changes — a Go
// const's visibility is package-wide regardless of which file declares it.

// PUT /api/v1/branding (branding.go): the named reasons a refused write
// carries, one per validation rule.
const (
	brandReasonOrgName    = "invalid_org_name"
	brandReasonNameFormat = "invalid_name_format"
	brandReasonColour     = "invalid_colour"
	brandReasonContrast   = "low_contrast"
	brandReasonLink       = "link_not_https"
	brandReasonLinkShape  = "invalid_link"
	brandReasonLogoSize   = "logo_too_large"
	brandReasonLogo       = "invalid_logo"
	// brandReasonLogoFromFile: remove_logo or a new logo on a logo the site config delivers (#1215).
	brandReasonLogoFromFile = "logo_from_site_config"
)

// The CSRF guard's own refusal (csrf.go, http.go's local-mode arm, attach.go):
// the SAME reason its auth.fail audit row already carried.
const csrfAuditReason = "cross_origin_refused"

// llmRefusalAuditReason is POST /runs' model-credential refusal CLASS
// (runs_dispatch_llm_mechanism.go) — a wire value the console grades an
// ending by (lib/api/audit.ts's CREDENTIAL_REASON), not ordinary copy.
const llmRefusalAuditReason = "model_credential"

// gitCredentialRefusalReason is the 422 the New Run rail recognises
// (scmaccess.go, the 0.7.7 relaunch path).
const gitCredentialRefusalReason = "git_credential"

// The UI-sandbox relay session's own re-check refusals (uigateway_session.go)
// that are not already covered by an existing value. The fourth member of
// this closed set, "run row unreadable", reuses reasonRunUnreadable (above)
// directly rather than a second name for the same cause.
const (
	uiDeniedReasonNotAuthorized         = "not_authorized"
	uiDeniedReasonRevoked               = "revoked"
	uiDeniedReasonRevocationUnavailable = "revocation_unavailable"
	// A session opened through a portal ends with that portal's grant (#1475):
	// the portal was revoked or the grant expired, or the store could not say.
	uiDeniedReasonDelegationEnded       = "delegation_ended"
	uiDeniedReasonDelegationUnavailable = "delegation_unavailable"
)

// reasonLockUnavailable: a cross-replica lock the request needs could not be
// taken (held elsewhere past its wait, the lock pool full, the database not
// answering). Nothing was done; the request is safe to retry (locks.go).
const reasonLockUnavailable = "lock_unavailable"

// The governance four-eyes lane (WARDYN_GOVERNANCE_SECOND_HUMAN; governance_change_gate.go,
// governance_changes.go).
const (
	reasonGovernanceSecondHumanLocalMode = "governance_second_human_local_mode" // WARDYN_GOVERNANCE_SECOND_HUMAN cannot be enforced with nobody authenticated (local mode)
	reasonGovernanceChangePending        = "governance_change_pending"          // a live change already holds this target
	reasonGovernanceChangeStale          = "governance_change_stale"            // the target, or the deployment default, changed since the proposal
	reasonGovernanceChangeNotPending     = "governance_change_not_pending"      // the change was already applied, rejected, expired or marked stale
	reasonGovernanceChangeNotFound       = "governance_change_not_found"        // a /governance/changes route named no change, or one of a kind the caller may not see
	reasonGovernanceChangeStateInvalid   = "governance_change_state_invalid"    // ?state= is not one of the five change states
	// A change that needs the approval of several people (governance_change_approvals.go).
	reasonGovernanceChangeAlreadyApproved  = "governance_change_already_approved"           // the same person, by principal or email, already holds an approval that counts
	reasonGovernanceChangeSecurityApprover = "governance_change_security_approver_required" // the last approval would leave no security admin among those counted
	reasonGovernanceChangeProposerInactive = "governance_change_proposer_inactive"          // the last approval, while the proposer is deactivated
	reasonGovernanceChangeReasonRequired   = "governance_change_reason_required"            // a reject by someone other than the proposer needs a reason
	reasonGovernanceChangeApprovalNotFound = "governance_change_approval_not_found"         // take back, when the caller holds no approval that counts
)

// How many approvals each kind of governance change needs (governance_approval_counts.go).
const (
	reasonGovernanceApprovalCountsMinimumUnset = "governance_approval_counts_minimum_unset" // a PUT while WARDYN_GOVERNANCE_MIN_APPROVALS is unset
	reasonGovernanceApprovalCountsLocalMode    = "governance_approval_counts_local_mode"    // a PUT in local mode, which authenticates nobody
	reasonGovernanceApprovalCountsInvalid      = "governance_approval_counts_invalid"       // a count out of range, a kind the page does not list, or a kind twice
	reasonGovernanceApprovalCountsUnreachable  = "governance_approval_counts_unreachable"   // a count above the people who can approve, or edits to the counts that could not pass
)

// reasonIdentityDeactivated: a run, API token, SSH key, stored credential or runner registration
// token was refused because its owner's identity is deactivated or was suspended since the caller
// was admitted (leaver deprovisioning). One sentence, so a suspension reads like a cut session.
const reasonIdentityDeactivated = "identity_deactivated"

// applyRunComponents' own refusals (components_run.go): the component gate at
// POST /runs, its Review and the policy preview. Who may attach a component is
// not here — that is authz's capability_component / capability_feature.
const (
	reasonComponentRefInvalid              = "component_ref_invalid"              // components[] is malformed: too many entries, an entry naming both or neither of id and inline, or one component twice
	reasonComponentStoreUnavailable        = "component_store_unavailable"        // this deployment's store cannot record components
	reasonComponentDefinitionInvalid       = "component_definition_invalid"       // the component's definition breaks a rule: a host, a delivery, a name Wardyn manages, a model provider's variable
	reasonComponentSecretNotOwned          = "component_secret_not_owned"         // a secret the component delivers is not one the caller holds in their own namespace
	reasonComponentSecretMissing           = "component_secret_missing"           // a secret the organisation provides for the component has not been stored
	reasonComponentHostDenied              = "component_host_denied"              // a host of the component is on a deny list, or is not one the caller's egress_host rows allow
	reasonComponentHostServesModel         = "component_host_serves_model"        // a host of the component serves a model on this deployment
	reasonComponentHostCollision           = "component_host_collision"           // a header delivery names a host that already carries a credential on the run
	reasonComponentResidentDeliveryDenied  = "component_resident_delivery_denied" // the organisation turned off env and file delivery (components.deny_resident_delivery)
	reasonComponentImageUnmet              = "component_image_unmet"              // the run's image does not meet an attached component's image requirement (#1972)
	reasonComponentCLIAWSInjectOff         = "component_cli_aws_inject_off"       // reserved: an AWS CLI row with the retired WARDYN_AWS_SSO_PROXY_INJECT=off, which no server that booted has
	reasonComponentCLISignInRequired       = "component_cli_sign_in_required"     // the caller has not signed in for an AWS or Azure CLI row the run attaches
	reasonComponentCLIAzureNoEntra         = "component_cli_azure_no_entra"       // an Azure CLI row on a deployment whose console does not sign people in with Microsoft Entra
	reasonComponentCLIAWSWithBedrockSignIn = "component_cli_aws_bedrock_sign_in"  // an AWS CLI row on a run whose model comes through an AWS sign-in: one AWS profile per sandbox
	reasonCLINoGitHubRepo                  = "cli_no_github_repo"                 // a GitHub CLI row is attached, and the run has no GitHub repository on the App lane for it to act on
)

// The AWS CLI row's sign-in door (POST /components/{id}/sign-in) and its
// capture (cli_aws_signin.go).
const (
	reasonCLISignInNotAWS         = "cli_sign_in_not_aws"         // the component is not an AWS CLI row
	reasonCLISignInPreviewBlocked = "cli_sign_in_preview_blocked" // a previewing admin cannot capture into the previewed identity
	reasonCLISignInCaptureChanged = "cli_sign_in_capture_changed" // the row was removed or re-pinned while its sign-in was open
	reasonCLISignInNotAzure       = "cli_sign_in_not_azure"       // GET /components-entra/signin: the component is not an Azure CLI row
)

// A built-in Git provider component's own refusals; its repositories meet the
// workspace doors' reasons (workspace_repo_not_admitted, capability_workspace_provider).
const (
	reasonComponentBuiltinLaneOff            = "component_builtin_lane_off"             // the GitHub provider row that admits a repository has the GitHub App lane off
	reasonComponentBuiltinAccessAboveCeiling = "component_builtin_access_above_ceiling" // the caller's ceiling does not allow the asked access to GitHub repositories
)

// reasonCredentialHostCollision: two of a run's credentials are bound to one
// host, and the proxy carries one per host. The three run doors answer it as a
// 422 for any run (credentialHostRefusal), and dispatch records it on a failed
// run's run.create row when the collision only appears there
// (settleCredentialHosts). component_host_collision is the same rule for a
// component's own header.
const reasonCredentialHostCollision = "credential_host_collision"

// The component routes' own reasons (components_routes.go): a person's saved
// components under /me/components and the organisation's under /components. The
// definition, shared-secret and store-unavailable refusals they also answer are
// the gate's, declared above.
const (
	reasonComponentCapReached      = "component_cap_reached"      // the person, or the organisation, is at the saved-component limit
	reasonComponentNameConflict    = "component_name_conflict"    // another component of this owner already has the name (or, for an org id, the id)
	reasonComponentNotFound        = "component_not_found"        // no such component of this owner's; another person's and an absent id answer alike
	reasonComponentVersionConflict = "component_version_conflict" // the row is no longer at the expected_version the caller read
)

// Runner registration request and deployment refusals. Token and claim refusals
// retain the shared placement enum values.
const (
	reasonRunnerRegistrationUnavailable = "runner_registration_unavailable"
	reasonRemoteRunnerNotFound          = "remote_runner_not_found" // no remote-hosted runner has that id (the operators' /remote-runners routes)
	reasonRunnerRegistrationRateLimited = "runner_registration_rate_limited"
	reasonRunnerTokenRateLimited        = "runner_token_rate_limited" // a person minted too many runner registration tokens in an hour
	reasonRunnerRegistrationInvalid     = "runner_registration_invalid"
	reasonRunnerOwnerInvalid            = "runner_owner_invalid"
	reasonRunnerKeyAlreadyRegistered    = "runner_key_already_registered"
	reasonRunnerLimitsRequired          = "runner_limits_required" // a registration that declares no limits, or limits that are not valid
)

// The runners management routes (runner_inventory.go).
const (
	reasonRunnerNotFound         = "runner_not_found"
	reasonRunnerTokenNotFound    = "runner_token_not_found"
	reasonRunnerFilterInvalid    = "runner_filter_invalid"
	reasonRunnerSessionRequired  = "runner_session_required"
	reasonRunnersOrgURLInvalid   = "runners_org_url_invalid"
	reasonRunnersEnabledRequired = "runners_enabled_required"
	reasonRunnerMDMDeviceInvalid = "runner_mdm_device_invalid" // PUT /runners/settings: a CA bundle, CRL URL or match name list that is not valid, the CA and first CRL URL not set together, too many or repeated CRL URLs, or a setting that needs a CA with none set
	reasonRunnerLimitsInvalid    = "runner_limits_invalid"
	reasonRunnerTrustInvalid     = "runner_trust_invalid"  // PUT /runners/{id}/trust: an unknown class, no reason, an unclaimed runner, or a class its owner kind cannot hold
	reasonRunnerLabelsInvalid    = "runner_labels_invalid" // PUT /runners/{id}/labels: a key or value outside label syntax, more than 16, or an unclaimed runner
	reasonRunnerDrainInvalid     = "runner_drain_invalid"  // PUT /runners/{id}/drain: no reason, or an unclaimed runner
)

// Runner route admission fails closed on absent or unreadable configuration.
const (
	reasonRunnersDisabled          = "runners_disabled"
	reasonRunnersConfigUnavailable = "runners_config_unavailable"
	reasonRunnerStreamUnavailable  = "runner_stream_unavailable"
	reasonRunnerStreamRateLimited  = "runner_stream_rate_limited"
	// reasonRunnerRevokeReasonInvalid: an owner's revoke names a reason other than not_mine.
	reasonRunnerRevokeReasonInvalid = "runner_revoke_reason_invalid"
)

// GET /runs/{id}/launch-intent (launch_intent.go).
const (
	reasonLaunchIntentNotFound = "launch_intent_not_found" // the run kept no setup, or the caller may not see it
)

// Desktop sign-ins (run_desktop_signin.go).
const (
	reasonDesktopSigninsOff              = "desktop_signins_off"               // WARDYN_DESKTOP_SIGNINS is not on
	reasonDesktopSigninNotRunning        = "desktop_signin_not_running"        // the run is not running in a sandbox
	reasonDesktopSigninNoDesktop         = "desktop_signin_no_desktop"         // the run's policy declares no novnc app
	reasonDesktopSigninRunnerUnsupported = "desktop_signin_runner_unsupported" // the run started without sign-ins: another runner, another desktop image, or sign-ins were off
	reasonDesktopSigninImageNotGranted   = "desktop_signin_image_not_granted"  // the run's image was its person's choice, and its sign-in variant is not granted to them
	reasonDesktopSigninOpen              = "desktop_signin_open"               // a sign-in is already open on the run
	reasonDesktopSigninNotOpen           = "desktop_signin_not_open"           // no sign-in is open on the run
	reasonDesktopSigninStarting          = "desktop_signin_starting"           // the sign-in's begin has not yet recorded that it stopped the agent; the end can be asked again
	reasonDesktopSigninNotHolder         = "desktop_signin_not_holder"         // the open sign-in was begun by someone else
	reasonDesktopSigninPauseFailed       = "desktop_signin_pause_failed"       // the agent could not be stopped and proven stopped
	reasonDesktopSigninStartFailed       = "desktop_signin_start_failed"       // the person's display did not start
	reasonDesktopSigninEndFailed         = "desktop_signin_end_failed"         // the display could not be proven closed, or the agent could not be resumed; the agent stays stopped
	reasonDesktopSigninSiteInvalid       = "desktop_signin_site_invalid"       // a share's site is not a registrable host name
	reasonDesktopSigninShareFailed       = "desktop_signin_share_failed"       // a share's export or import failed; nothing was shared
	reasonDesktopSigninUnavailable       = "desktop_signin_unavailable"        // the sign-in store could not be read or written
	reasonDesktopSigninCredentialRefused = "desktop_signin_credential_refused" // the proxy's check: not an open sign-in's credential
	reasonDesktopSigninResumeFailed      = "desktop_signin_resume_failed"      // run.kill: a sign-in's agent could not be resumed at its begin or its end, so the run was killed
)

// Sign-ins in a Linux VM's desktop (run_desktop_vm_signin.go).
const (
	reasonDesktopSignInsOff          = "desktop_sign_ins_off"           // the admin set Not allowed for the run's agent, or the run's desktop keeps none
	reasonDesktopSignInsUnavailable  = "desktop_sign_ins_unavailable"   // the run has no sign-in store, or it could not be read
	reasonDesktopSignInsPauseFailed  = "desktop_sign_ins_pause_failed"  // the agent was not paused; it keeps running
	reasonDesktopSignInsResumeFailed = "desktop_sign_ins_resume_failed" // the agent was not resumed, or its resume was not recorded
)

// The assistant's settings and availability (assistant_settings.go, assistant_availability.go).
const (
	reasonAssistantOff                 = "assistant_off"                   // the purpose is turned off for the organisation
	reasonAssistantNoProvider          = "assistant_no_provider"           // no provider is marked to serve the purpose
	reasonAssistantUnitDenies          = "assistant_unit_denies"           // the person's governance profile rules out every marked provider or model
	reasonAssistantNotConnected        = "assistant_not_connected"         // the person has no credential for a marked provider
	reasonAssistantSettingsInvalid     = "assistant_settings_invalid"      // the block, its If-Match or a purpose is refused
	reasonAssistantCannotServe         = "assistant_provider_cannot_serve" // a marked provider does not pair with Claude Code, or is a Bedrock kind
	reasonAssistantDefersInspection    = "assistant_provider_defers_inspection"
	reasonAssistantSettingsViaOwnRoute = "assistant_settings_via_own_route" // a changed assistant block was named inline instead of through PUT /assistant/settings
)

// The assistant's sessions (assistant_session.go, assistant_run.go).
const (
	reasonAssistantAtRunLimit             = "assistant_at_run_limit"             // the person's max_concurrent_runs is spent
	reasonAssistantKindNeverSent          = "assistant_kind_never_sent"          // the target's kind is on the never-sent list
	reasonAssistantSessionNotFound        = "assistant_session_not_found"        // no such session for this person, or the call names another session than the live one
	reasonAssistantSessionStartStale      = "assistant_session_start_stale"      // a start named another live session than the one there
	reasonAssistantPurposeTargetMismatch  = "assistant_purpose_target_mismatch"  // the purpose does not take that kind of target
	reasonAssistantPreviewStale           = "assistant_preview_stale"            // the records or the serving binding changed since the preview
	reasonAssistantRateLimited            = "assistant_rate_limited"             // too many assistant requests or open streams from this person
	reasonAssistantRoleDenied             = "assistant_role_denied"              // the person's role no longer allows the session, or the caller is no person
	reasonAssistantSessionProviderChanged = "assistant_session_provider_changed" // the session's provider or model no longer holds
	reasonAssistantTargetNotFound         = "assistant_target_not_found"         // no such target, or one the person cannot read
	reasonAssistantSessionsUnavailable    = "assistant_sessions_unavailable"     // this server's store keeps no assistant sessions
	reasonAssistantSessionEventsFull      = "assistant_session_events_full"      // the run's session holds as many events as it may
	reasonAssistantStreamUnavailable      = "assistant_stream_unavailable"       // this server cannot stream the session's events; read them by long-poll
	reasonAssistantToolUnknown            = "assistant_tool_unknown"             // the run called a tool the server does not have
	reasonAssistantToolRefused            = "assistant_tool_refused"             // the session's purpose or the organisation's settings keep that tool from the run
	reasonAssistantRepoHostUnsupported    = "assistant_repo_host_unsupported"    // a repository draft cannot read this repository host yet
	reasonAssistantBuildFilesNotPending   = "assistant_build_files_not_pending"  // the session is not waiting for its build files to be confirmed
	reasonAssistantRepoNoCredential       = "assistant_repo_no_credential"       // no git access is set up to read this repository
	reasonAssistantRepoSignInNeeded       = "assistant_repo_sign_in_needed"      // the person's Azure DevOps sign-in has lapsed
	reasonAssistantRepoReadRefused        = "assistant_repo_read_refused"        // the repository host refused the read
	reasonAssistantRepoUnreachable        = "assistant_repo_unreachable"         // the repository host could not be reached
	reasonAssistantBuildFilesPending      = "assistant_build_files_pending"      // the session still waits for its build files to be confirmed
)

// The approval policy stamp (approvals.go writeDecideError, internal.go, internal_mint.go).
const (
	reasonApprovalPolicyChanged = "approval_policy_changed" // a decision on an approval raised under a policy that is no longer in force
	reasonApprovalPolicyUnknown = "approval_policy_unknown" // the raiser's policy could not be named, so nothing was raised, joined, polled or minted
	reasonApprovalPolicyCurrent = "approval_policy_current" // a close-stale found the approval current again, so it stayed pending
)
