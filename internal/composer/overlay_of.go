// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package composer

import (
	"slices"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// OverlayOf is a as an overlay, so ApplyOverlay(service, OverlayOf(sponsor)) is what both sides allow: the meet
// of two resolved ceilings, which a sponsor cap takes. It names every field of a that bounds anything, in the
// rule the meet reads it by (the per-field table in docs/design/0.8/0.8.6-comp.md), and leaves nil a value that
// means "no bound", so the other side keeps its own:
//   - an empty allowed_methods, which reads as all methods;
//   - an int bound <= 0 (tightest), and an autonomy, allow-list or capability list with nothing in it;
//   - a nil azure_devops_capabilities or github_capabilities, which read as the provider row's profile;
//   - a flag the meet ANDs that is on, and a flag it ORs that is off;
//   - allowed_domains when a allows all egress, since the list bounds nothing there.
//
// push_rules.hold_unattended is the exception: it is always named, as "refuse" unless a holds, since an unset value
// and no push rules refuse at runtime (pushOverlayOf). No push rules also name the default push hold.
//
// A value whose zero is a finite default (first_use_hold_seconds, max_holds, the sandbox size, the push hold) is
// named as it is: the meet reads it through the runtime's own default, as for any overlay. A nil desktop is named as
// its defaults (types.DesktopControls.Effective), since an overlay's nil desktop is no bound at all.
//
// eligible_grants pass through ApplyOverlay unchanged, so the caller re-intersects the result against the other
// side's grants, as the resolver does after each overlay.
func OverlayOf(a Authority) Overlay {
	return Overlay{Ceiling: ceilingOverlayOf(a.Ceiling), Limits: limitsOverlayOf(a.Limits)}
}

func ceilingOverlayOf(c types.RunPolicySpec) types.CeilingOverlay {
	c = cloneProposal(c)
	o := types.CeilingOverlay{
		DeniedDomains:       listIfAny(c.DeniedDomains),
		RefuseIPLiterals:    boolIfOn(c.RefuseIPLiterals),
		FirstUseApproval:    &c.FirstUseApproval,
		FirstUseHoldSeconds: &c.FirstUseHoldSeconds,
		MaxHolds:            &c.MaxHolds,
		EligibleGrants:      &c.EligibleGrants,
		WorkspaceMounts:     &c.WorkspaceMounts,
		WorkspaceRepos:      &c.WorkspaceRepos,
		UIApps:              &c.UIApps,
		Resources:           resourcesOverlayOf(c.Resources),
		ToolRules:           &c.ToolRules,
		PushRules:           pushOverlayOf(c.PushRules),
		HostRules:           hostRulesIfAny(c.HostRules),
		ToolArgRules:        listIfAny(c.ToolArgRules),
		AutoStopAfterSec:    positive(c.AutoStopAfterSec),
	}
	if c.AllowAllEgress {
		o.AllowAllEgress = nil
	} else {
		off := false
		o.AllowAllEgress = &off
		o.AllowedDomains = &c.AllowedDomains
	}
	if !c.GitPushAnyBranch {
		off := false
		o.GitPushAnyBranch = &off
	}
	if m := normMethods(c.AllowedMethods); len(m) > 0 {
		o.AllowedMethods = &m
	}
	if c.MinConfinementClass != "" {
		o.MinConfinementClass = &c.MinConfinementClass
	}
	if c.LLMInspection != nil {
		li := *c.LLMInspection
		li.WorkspaceSecretValues = nil // resolved at dispatch, never authored (validatePresence)
		o.LLMInspection = &li
	}
	if len(c.AzureDevOpsCapabilities) > 0 {
		o.AzureDevOpsCapabilities = &c.AzureDevOpsCapabilities
	}
	if len(c.GitHubCapabilities) > 0 {
		o.GitHubCapabilities = &c.GitHubCapabilities
	}
	if c.HarnessInnerWalls != nil && *c.HarnessInnerWalls != (types.HarnessInnerWalls{}) {
		o.HarnessInnerWalls = c.HarnessInnerWalls
	}
	desktop := c.Desktop.Effective() // nil is the defaults, which block copy out and download: a bound, never none
	o.Desktop = &desktop
	o.Outage = c.Outage
	if c.Recording != "" {
		o.Recording = &c.Recording
	}
	if c.RecordingOutput != "" {
		o.RecordingOutput = &c.RecordingOutput
	}
	if c.DataOut != "" {
		o.DataOut = &c.DataOut
	}
	o.LocalFolders = c.LocalFolders.Clone()
	if c.Kernel != nil {
		k := *c.Kernel
		o.Kernel = &k
	}
	return o
}

func limitsOverlayOf(l types.GovernanceLimits) types.LimitsOverlay {
	o := types.LimitsOverlay{
		DenyTaskModeExec:             boolIfOn(l.DenyTaskModeExec),
		DenyInteractive:              boolIfOn(l.DenyInteractive),
		DenyUIApps:                   boolIfOn(l.DenyUIApps),
		DenyBackgroundDesktopWatch:   boolIfOn(l.DenyBackgroundDesktopWatch),
		DenyUserDrive:                boolIfOn(l.DenyUserDrive),
		DenyMemberDrives:             boolIfOn(l.DenyMemberDrives),
		DenyKeptMachines:             boolIfOn(l.DenyKeptMachines),
		DenyScheduledRuns:            boolIfOn(l.DenyScheduledRuns),
		DenyComponents:               listIfAny(l.DenyComponents),
		DenyModelProviders:           listIfAny(l.DenyModelProviders),
		AllowedMacOSBases:            listIfAny(l.AllowedMacOSBases),
		AllowedModels:                listIfAny(l.AllowedModels),
		RequiredImageSigners:         listIfAny(l.RequiredImageSigners),
		MaxConcurrentRuns:            positive(l.MaxConcurrentRuns),
		MaxCPUMillis:                 positive(l.MaxCPUMillis),
		MaxMemoryMiB:                 positive(l.MaxMemoryMiB),
		MaxEphemeralDiskMiB:          positive(l.MaxEphemeralDiskMiB),
		MaxDriveSizeMiB:              positive(l.MaxDriveSizeMiB),
		MaxRunModelTokens:            positive(l.MaxRunModelTokens),
		MaxRunModelRequestsPerMinute: positive(l.MaxRunModelRequestsPerMinute),
		MaxEndAheadSec:               positive(l.MaxEndAheadSec),
		DefaultEndSec:                positive(l.DefaultEndSec),
		MaxWaitSec:                   positive(l.MaxWaitSec),
		DefaultWaitSec:               positive(l.DefaultWaitSec),
		PauseIdleAfterSec:            positive(l.PauseIdleAfterSec),
	}
	if len(l.DenyPlacements) > 0 {
		p := slices.Clone(l.DenyPlacements)
		o.DenyPlacements = &p
	}
	// The meet ANDs these four, so only an off flag bounds the other side.
	for _, f := range []struct {
		on  bool
		set **bool
	}{
		{l.LocalSelfDefinedComponents, &o.LocalSelfDefinedComponents},
		{l.AllowChildRuns, &o.AllowChildRuns},
		{l.AllowNoEnd, &o.AllowNoEnd},
		{l.UserChangesLimits, &o.UserChangesLimits},
	} {
		if !f.on {
			off := false
			*f.set = &off
		}
	}
	if r := l.AutonomyRubric; r != nil && *r != (types.AutonomyRubric{}) {
		c := *r
		o.AutonomyRubric = &c
	}
	if f := l.ConfinementFloors; f != nil && *f != (types.ConfinementFloors{}) {
		c := *f
		o.ConfinementFloors = &c
	}
	return o
}

// resourcesOverlayOf names the three sizes whose zero is the deployment's default (the meet reads them through
// it) and the disk cap when there is one.
func resourcesOverlayOf(r *types.ResourceLimits) *types.ResourcesOverlay {
	var v types.ResourceLimits
	if r != nil {
		v = *r
	}
	return &types.ResourcesOverlay{CPUMillis: &v.CPUMillis, MemoryMiB: &v.MemoryMiB, PidsLimit: &v.PidsLimit,
		DiskMiB: positive(v.DiskMiB)}
}

// pushOverlayOf always names hold_unattended, and fails closed: "hold" only where p says hold, else "refuse", since
// unset and no push rules refuse at runtime. So the other side's "hold" stays only where both hold. No push rules
// also name the default hold_seconds, as an empty block does, and bound nothing else.
func pushOverlayOf(p *types.PushRulesSpec) *types.PushRulesOverlay {
	hold := types.HoldUnattendedRefuse
	if p != nil && p.HoldUnattended == types.HoldUnattendedHold {
		hold = types.HoldUnattendedHold
	}
	if p == nil {
		// No push rules wait the default hold, as an empty block does, so a longer service hold is capped to it.
		sec := defaultPushHoldSec
		return &types.PushRulesOverlay{HoldUnattended: &hold, HoldSeconds: &sec}
	}
	c := *p
	return &types.PushRulesOverlay{
		DenyPaths: &c.DenyPaths, RequireReviewPaths: &c.RequireReviewPaths,
		MaxInspectPackMiB: &c.MaxInspectPackMiB, HoldSeconds: &c.HoldSeconds,
		DenyNewExecutables: boolIfOn(c.DenyNewExecutables), DenyAll: boolIfOn(c.DenyAll),
		MaxFileSizeMiB: positive(c.MaxFileSizeMiB), HoldUnattended: &hold,
	}
}

// positive is a pointer to n when it is a bound (> 0), else nil.
func positive(n int) *int {
	if n <= 0 {
		return nil
	}
	return &n
}

// boolIfOn is a pointer to true when on, else nil: a flag the meet ORs bounds only when it is on.
func boolIfOn(on bool) *bool {
	if !on {
		return nil
	}
	return &on
}

// listIfAny is a pointer to a copy of xs when it names anything, else nil.
func listIfAny[T any](xs []T) *[]T {
	if len(xs) == 0 {
		return nil
	}
	c := slices.Clone(xs)
	return &c
}

func hostRulesIfAny(h []types.HostRuleSet) *[]types.HostRuleSet {
	return listIfAny(h)
}
