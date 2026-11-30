// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package types

import (
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

// Governance change states (migration 0126's CHECK).
const (
	GovernanceChangePending  = "pending"
	GovernanceChangeApplied  = "applied"
	GovernanceChangeRejected = "rejected"
	GovernanceChangeExpired  = "expired"
	GovernanceChangeStale    = "stale"
)

// The target kinds a governance change can hold (governance_changes.target_kind has no CHECK: the
// closed set is the table in internal/api, and a later lane adds a kind with no DDL).
const (
	GovernanceTargetUnit       = "governance_unit"
	GovernanceTargetMembership = "governance_membership"

	GovernanceTargetCapabilityGrant        = "capability_grant"
	GovernanceTargetCapabilityEnforcement  = "capability_enforcement"
	GovernanceTargetCapabilityAvailability = "capability_availability"
	GovernanceTargetUserTypePriority       = "user_type_priority"
	GovernanceTargetRoleMapping            = "role_mapping"
	GovernanceTargetKeyDomainAssignment    = "key_domain_assignment"
	GovernanceTargetEgressBaseline         = "egress_baseline"
	GovernanceTargetRunnerPoolUsePolicy    = "runner_pool_use_policy"
	GovernanceTargetRemoteRunnerPeople     = "remote_runner_people_policy"
	GovernanceTargetCredentialDelivery     = "local_credential_delivery"
	GovernanceTargetServiceIdentity        = "service_identity"
	GovernanceTargetRunnerTrust            = "runner_trust"
	GovernanceTargetRunNodeRecord          = "run_node_record"
	GovernanceTargetBoundary               = "governance_boundary"
	GovernanceTargetEgressListSource       = "egress_list_source"
	GovernanceTargetUnitAdmin              = "governance_unit_admin"
	GovernanceTargetRestriction            = "governance_restriction"
	GovernanceTargetWorkspaceOwningUnit    = "workspace_owning_unit"
	GovernanceTargetComponentOwningUnit    = "component_owning_unit"
	GovernanceTargetApprovalRule           = "approval_rule"
	GovernanceTargetRecording              = "org_recording"
	GovernanceTargetUnitDeciders           = "governance_unit_deciders"
	GovernanceTargetEnvelope               = "governance_envelope"
	GovernanceTargetElevation              = "governance_elevation"
	GovernanceTargetImageRequest           = "governance_image_request"
	GovernanceTargetApprovalCounts         = "governance_approval_counts"
	GovernanceTargetAgentRules             = "agent_rules"
)

// GovernanceChange is one governance write held for a second human (migration 0126). Payload is the
// validated request, replayed on approval; Diff is the server-rendered before/after the reviewer
// reads. Neither carries a secret value.
//
// The four personal fields (ProposedBy, ProposedByEmail, DecidedBy, DecidedByEmail) are cleared by the
// audit_personal_fields erasure scope. The emails never reach a response: they exist for the
// distinct-human comparison and the erasure match only.
type GovernanceChange struct {
	ID         uuid.UUID       `json:"id"`
	TargetKind string          `json:"target_kind"`
	Op         string          `json:"op"`
	TargetKey  string          `json:"target_key"`
	State      string          `json:"state"`
	ProposedBy string          `json:"proposed_by"`
	ProposedAt time.Time       `json:"proposed_at"`
	ExpiresAt  time.Time       `json:"expires_at"`
	Diff       json.RawMessage `json:"diff"`
	DecidedBy  string          `json:"decided_by,omitempty"`
	DecidedAt  *time.Time      `json:"decided_at,omitempty"`
	// DraftedWithSession is the assistant session the change was drafted in, set only when the server verified
	// it. It is informational: it changes no verdict, risk or approval count.
	DraftedWithSession *uuid.UUID `json:"drafted_with_session,omitempty"`
	// Reason is a rejection's optional explanation.
	Reason string `json:"reason,omitempty"`
	// Note is the proposer's reason and ticket (migration: note_reason, note_ticket), absent when
	// none was written. It is separate from Reason, which a rejection sets.
	Note *ChangeNote `json:"note,omitempty"`

	// Payload, hashes and emails stay server-side.
	Payload         json.RawMessage `json:"-"`
	BaseHash        string          `json:"-"`
	DeploymentHash  string          `json:"-"`
	ProposedByEmail string          `json:"-"`
	DecidedByEmail  string          `json:"-"`
	// RequiredApprovals is how many distinct people must approve, fixed when the change was proposed, and
	// RequireSecurity whether one of them must hold the security tier. The wire carries them only inside
	// the read model's approvals block.
	RequiredApprovals int  `json:"-"`
	RequireSecurity   bool `json:"-"`
}
