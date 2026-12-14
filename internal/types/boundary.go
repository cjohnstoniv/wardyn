// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package types

import (
	"time"

	"github.com/cjohnstoniv/wardyn/internal/adoscope"
	"github.com/cjohnstoniv/wardyn/internal/ghscope"
	"github.com/cjohnstoniv/wardyn/internal/policyref"
)

// BoundaryMode is the Wardyn boundary's mode: no_limits matches the organisation's boundary (the
// limits outside Wardyn, which Wardyn never sees), so it narrows nothing; hard_limits is a Wardyn
// allow/deny list inside it.
type BoundaryMode string

const (
	BoundaryNoLimits   BoundaryMode = "no_limits"
	BoundaryHardLimits BoundaryMode = "hard_limits"
)

// Boundary is the Wardyn boundary (migration 0200): the outermost layer of every run's effective
// policy. A deployment with no row is in no_limits, so every run resolves as it did before the
// boundary existed.
//
// Presence is typed, as in a composed profile's overlay: a knob the boundary does not name is no
// limit. The spec is kept in no_limits too, as a draft that binds nothing.
type Boundary struct {
	Mode      BoundaryMode       `json:"mode"`
	Spec      BoundarySpec       `json:"spec"`
	Limits    BoundaryLimits     `json:"limits"`
	Contact   *policyref.Contact `json:"contact,omitempty"`
	UpdatedBy string             `json:"updated_by,omitempty"`
	UpdatedAt *time.Time         `json:"updated_at,omitempty"`
	// LockedKnobs are the knobs no unit may change, a narrowing included (docs/operations/unit-admins.md).
	LockedKnobs []string `json:"locked_knobs,omitempty"`
	// DomainReasons is the written reason for each wildcard or shared-host entry of spec.allowed_domains, keyed by
	// the entry as stored there (internal/egressreason).
	DomainReasons map[string]string `json:"domain_reasons,omitempty"`
	// ListStamps names the list source and revision each bound knob holds. It is read from the row and set only by
	// the store's stamp writes, never by a boundary write, so it is not part of the JSON.
	ListStamps ListStamps `json:"-"`
	// SaveHeldForApproval is set on the read: this caller's save would be held for a second human, not applied
	// (WARDYN_GOVERNANCE_SECOND_HUMAN on, the caller is not the admin token and the server is not in local mode,
	// which refuses the write instead), so the editor words its submit as a request. Never stored.
	SaveHeldForApproval bool `json:"save_held_for_approval,omitempty"`
}

// HardLimits reports whether the boundary binds runs.
func (b Boundary) HardLimits() bool { return b.Mode == BoundaryHardLimits }

// BoundarySpec is the part of a RunPolicySpec the boundary bounds. Each knob meets without a state
// that nothing satisfies, so the boundary narrows a wider policy and never refuses it.
type BoundarySpec struct {
	AllowedDomains      *[]string         `json:"allowed_domains,omitempty"`
	DeniedDomains       *[]string         `json:"denied_domains,omitempty"`
	AllowAllEgress      *bool             `json:"allow_all_egress,omitempty"`
	MinConfinementClass *ConfinementClass `json:"min_confinement_class,omitempty"`
	EligibleGrants      *[]GrantSpec      `json:"eligible_grants,omitempty"`
	// Desktop blocks desktop directions for every run (#2967). It only blocks more: a direction it
	// allows is left to the layers below, and one it leaves unset is that direction's default.
	Desktop *DesktopControls `json:"desktop,omitempty"`
	// DataOut is the least strict rule for content leaving any run (allowed, review or blocked): a run's own
	// is at least this strict (docs/POLICIES.md#data_out).
	DataOut *TransferRule `json:"data_out,omitempty"`
	// LocalFolders are walls every run's folders from a person's computer keep; a run's own only add to them.
	LocalFolders *LocalFolderRules `json:"local_folders,omitempty"`
	// AzureDevOpsCapabilities caps every run's Azure DevOps capabilities in hard_limits: a capability it
	// does not list is refused at dispatch, at each request, at each approval and at each credential
	// resolve, whatever a provider row allows. pr reads as its parts. nil is no cap; an empty list is
	// refused at write. It never reaches Overlay(): a list meet keeps a run on the provider's default
	// profile as it is, so the cap is met with the row's ceiling instead.
	AzureDevOpsCapabilities *[]adoscope.Capability `json:"azure_devops_capabilities,omitempty"`
	// GitHubCapabilities is AzureDevOpsCapabilities' GitHub twin, applied to the GitHub CLI's
	// capabilities and to git pushes (code_write) at launch.
	GitHubCapabilities *[]ghscope.Capability `json:"github_capabilities,omitempty"`
	// ProviderSecretHeaders are the model gateways whose secret-backed extra headers a provider may declare
	// and a run may send. Unlike every other knob, absent allows none, in either mode, and so does []. It
	// never reaches Overlay(), and the break-glass test does not read it.
	ProviderSecretHeaders *[]BoundarySecretHeader `json:"provider_secret_headers,omitempty"`
}

// BoundarySecretHeader allows secret-backed extra headers on one gateway host: Host is a provider base_url's host,
// exactly (no wildcard, no port); Header, when set, the one header name allowed there (compared ignoring
// punctuation and case), else any; Sources, when set, the value sources allowed (ProviderHeaderSecretShared and
// the rest), else any.
type BoundarySecretHeader struct {
	Host    string   `json:"host"`
	Header  string   `json:"header,omitempty"`
	Sources []string `json:"sources,omitempty"`
}

// BoundaryLimits is the GovernanceLimits subset the boundary bounds. MaxEndAheadSec is also the cap
// on a run governance alone leaves uncapped (an operator's, or the admin token's).
type BoundaryLimits struct {
	MaxEndAheadSec *int `json:"max_end_ahead_sec,omitempty"`
}

// BoundaryWrite is the body of PUT /governance/boundary: the whole document but the server-set
// fields. Mode is required, so a write that only edits the spec cannot change the mode by leaving it
// out.
type BoundaryWrite struct {
	Mode    BoundaryMode       `json:"mode"`
	Spec    BoundarySpec       `json:"spec"`
	Limits  BoundaryLimits     `json:"limits"`
	Contact *policyref.Contact `json:"contact,omitempty"`
	// LockedKnobs replaces the boundary's locks when present; absent keeps them, so a client that does
	// not know the field never unlocks a knob.
	LockedKnobs *[]string `json:"locked_knobs,omitempty"`
	// DomainReasons replaces the reasons of spec.allowed_domains when present ({} clears them); absent keeps the
	// stored ones. The write's reason check is the only place an absent map is filled.
	DomainReasons *map[string]string `json:"domain_reasons,omitempty"`
}

// Overlay is the boundary as a composed-profile overlay over an effective policy. Eligible grants
// are left out: an overlay's grants pass through the meet, and the boundary re-intersects them
// instead. A boundary allowlist with allow_all_egress unnamed also turns open egress off, since an
// allowlist bounds nothing while all egress is open.
func (b BoundarySpec) Overlay() CeilingOverlay {
	out := CeilingOverlay{
		AllowedDomains: b.AllowedDomains, DeniedDomains: b.DeniedDomains,
		AllowAllEgress: b.AllowAllEgress, MinConfinementClass: b.MinConfinementClass,
		Desktop: b.Desktop, DataOut: b.DataOut, LocalFolders: b.LocalFolders,
	}
	if b.AllowedDomains != nil && b.AllowAllEgress == nil {
		off := false
		out.AllowAllEgress = &off
	}
	return out
}

// Overlay is the boundary's limits as a limits overlay.
func (l BoundaryLimits) Overlay() LimitsOverlay {
	return LimitsOverlay{MaxEndAheadSec: l.MaxEndAheadSec}
}
