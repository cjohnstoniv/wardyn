// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package client

import (
	"context"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// RunPolicyView is GET /api/v1/runs/{id}/policy: the policy a run got, where it
// started from, and what Wardyn changed when it started.
//
// State is "recorded", "not_yet" (the run has not reached sandbox setup) or
// "never" (it ended before that, so no policy was applied); Spec and
// RecordedAt are set only for "recorded". Spec is a normal policy document, with
// hidden values replaced (see Redacted). Complete is false for a run launched
// before Wardyn recorded each change, whose Changes may be missing entries.
type RunPolicyView struct {
	RunID      uuid.UUID            `json:"run_id"`
	State      string               `json:"state"`
	RecordedAt *time.Time           `json:"recorded_at,omitempty"`
	Source     RunPolicySource      `json:"source"`
	Spec       *types.RunPolicySpec `json:"spec,omitempty"`
	// Redacted is true when the reader was shown less than a super admin: mount
	// sources read as "<redacted>" below the super admin tier, and secret names
	// are dropped below the security admin tier. Such a spec is a starting
	// point, not a policy that validates.
	Redacted bool `json:"redacted"`
	// Changes is never null.
	Changes  []RunPolicyChange `json:"changes"`
	Complete bool              `json:"complete"`
	// StoredPolicyNow is set when the run started from a saved policy.
	StoredPolicyNow *StoredPolicyNow `json:"stored_policy_now,omitempty"`
	// Provenance is which layer set each top-level policy value (its json
	// name): deployment, profile (the leaf's name), member or operator, the
	// contact to ask, and whether the value is locked.
	Provenance map[string]PolicyProvenance `json:"provenance,omitempty"`
	// HostMarks is which allowed hosts the run's proxy opened at launch. Absent
	// for a run recorded before it existed and for one restarted since.
	HostMarks *RunPolicyHostMarks `json:"host_marks,omitempty"`
	// InspectionLeftTo names each model provider whose gateway checks the run's
	// prompts itself; Wardyn still checks them for the run's own secret values
	// when the policy has that check. Absent when no provider does.
	InspectionLeftTo []string `json:"inspection_left_to,omitempty"`
	// WallPreset is the wall preset the run was launched with and what it
	// narrowed, removed and added. A personal preset read by anyone but the
	// run's owner carries its scope alone.
	WallPreset *RunPolicyWallPreset `json:"wall_preset,omitempty"`
	// PushesUnstoppable is set when the install's git token broker is off and the run's capability list leaves out
	// code_write: a git token in the sandbox can still push.
	PushesUnstoppable bool `json:"pushes_unstoppable,omitempty"`
	// SecretsAsValue is each host-scoped secret that went into the sandbox, or to the runner, as its value although a
	// placeholder switch was on, and why. Absent when none did.
	SecretsAsValue []RunPolicySecretAsValue `json:"secrets_as_value,omitempty"`
	// SecretsAsValueTruncated is set when more than 50 secrets went in as their value; the list holds the first 50.
	SecretsAsValueTruncated bool `json:"secrets_as_value_truncated,omitempty"`
}

// RunPolicySecretAsValue is one secret that went in as its value. SecretName is dropped below the security admin
// tier; Cause is a stable token (value_multiline, host_not_allowlisted, host_taken, grant_unrecorded, rule_invalid),
// absent on a row written before causes; Reason is the sentence; Delivery is runner_resident for a value the runner got.
type RunPolicySecretAsValue struct {
	Kind       string `json:"kind"`
	SecretName string `json:"secret_name,omitempty"`
	Host       string `json:"host"`
	Cause      string `json:"cause,omitempty"`
	Reason     string `json:"reason"`
	Delivery   string `json:"delivery,omitempty"`
}

// RunPolicyWallPreset is a run's wall preset in its policy view: Narrowed names
// the knobs it narrowed, Removed and Added the list entries it took out or added.
type RunPolicyWallPreset struct {
	ID       string              `json:"id,omitempty"`
	Name     string              `json:"name,omitempty"`
	Scope    string              `json:"scope"`
	GroupID  string              `json:"group_id,omitempty"`
	Version  int                 `json:"version,omitempty"`
	Narrowed []string            `json:"narrowed,omitempty"`
	Removed  map[string][]string `json:"removed,omitempty"`
	Added    map[string][]string `json:"added,omitempty"`
}

// RunPolicyHostMarks lists the allowed_domains entries the proxy terminates TLS
// for on every destination they allow (Inspected). Partial maps an entry it opens only some destinations of
// (a wildcard, or a host with no port opened on one port) to those destinations. Every other allowed
// entry passes through unread (Tunnel only).
// Terminated is every host the proxy terminates: "host" on any port, "host:port" scoped to one.
type RunPolicyHostMarks struct {
	Inspected  []string            `json:"inspected"`
	Partial    map[string][]string `json:"partial,omitempty"`
	Terminated []string            `json:"terminated"`
	// Outside is the Terminated hosts the proxy opens on a port no allowed_domains entry names; under
	// allow-all, every one it opens, whatever the allowlist names. It can overlap allowed_domains.
	Outside []string `json:"outside"`
}

// The RunPolicyView.State values.
const (
	RunPolicyViewRecorded = "recorded"
	RunPolicyViewNotYet   = "not_yet"
	RunPolicyViewNever    = "never"
)

// RunPolicySource says where a run's policy started: Kind is "stored" (a saved
// policy, PolicyID and Name as of launch, Deleted once it is gone), "inline",
// "default", "profile" (Name is the governance profile), or "unknown".
type RunPolicySource struct {
	Kind          string     `json:"kind"`
	PolicyID      *uuid.UUID `json:"policy_id,omitempty"`
	Name          string     `json:"name,omitempty"`
	Deleted       bool       `json:"deleted,omitempty"`
	Preset        string     `json:"preset,omitempty"`
	PresetVersion int        `json:"preset_version,omitempty"`
	// OverridesDiff is what the person changed on the New Run cards: the edits
	// that stood, never a secret value. Absent for a run they did not edit.
	OverridesDiff *RunOverridesDiff `json:"overrides_diff,omitempty"`
}

// RunOverridesDiff is a run's recorded New Run edits (policy_source.overrides_diff
// on run.create, and RunPolicySource.OverridesDiff on the run). Clamped lists the
// edits the person's ceiling then dropped, as "field value".
type RunOverridesDiff struct {
	RunOverrides
	Clamped []string `json:"clamped,omitempty"`
}

// RunPolicyChange is one group of entries changed at launch for one Cause:
// workspace, source_control, mirror, model_access, git_broker, overlay, profile,
// org_disk, restart, limits or launch. Field is a RunPolicySpec json name.
// Entries are keys that never name a hidden value: a grant is "kind:host" or
// "kind:repo,repo", a mount its target, a repo "repo@ref", an app its name.
type RunPolicyChange struct {
	Cause   string   `json:"cause"`
	Field   string   `json:"field"`
	Added   []string `json:"added,omitempty"`
	Removed []string `json:"removed,omitempty"`
	// Detail is the launch-time narrowing sentences, verbatim (Cause "limits" only).
	Detail []string   `json:"detail,omitempty"`
	Unit   string     `json:"unit,omitempty"`
	Agent  string     `json:"agent,omitempty"` // the harness whose rules made the change (Cause "agent_rules" only)
	At     *time.Time `json:"at,omitempty"`    // when the run was restarted (Cause "restart")
}

// StoredPolicyNow compares the saved policy a run started from with what it
// reads now: State is "same", "changed", "updated" (an older run whose saved
// policy was edited since — possibly a rename only) or "deleted".
type StoredPolicyNow struct {
	State     string     `json:"state"`
	Name      string     `json:"name,omitempty"`
	UpdatedAt *time.Time `json:"updated_at,omitempty"`
}

// GetRunPolicy returns the policy a run got (owner-or-admin; a run the caller
// cannot read is a 404). GET /api/v1/runs/{id}/policy.
func (c *Client) GetRunPolicy(ctx context.Context, runID uuid.UUID) (RunPolicyView, error) {
	var out RunPolicyView
	err := c.do(ctx, http.MethodGet, "/api/v1/runs/"+runID.String()+"/policy", nil, &out)
	return out, err
}
