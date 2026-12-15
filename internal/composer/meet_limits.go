// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package composer

import (
	"cmp"
	"slices"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// meetLimits composes GovernanceLimits: every switch that refuses a request
// shape only turns on, every size or duration bound takes the smaller positive
// value (0 is no bound), the autonomy rubric takes the lower level per field,
// and the confinement floors take the higher class per trait.
func (m *meeter) meetLimits(o types.LimitsOverlay) {
	l := &m.out.Limits
	if o.LocalSelfDefinedComponents != nil {
		m.widenIf("local_self_defined_components", *o.LocalSelfDefinedComponents && !l.LocalSelfDefinedComponents)
		l.LocalSelfDefinedComponents = l.LocalSelfDefinedComponents && *o.LocalSelfDefinedComponents
	}
	if o.AllowChildRuns != nil {
		m.widenIf("allow_child_runs", *o.AllowChildRuns && !l.AllowChildRuns)
		l.AllowChildRuns = l.AllowChildRuns && *o.AllowChildRuns
	}
	// A denial is only ever added: one the overlay leaves off stays the base's.
	for _, f := range []struct {
		base *bool
		ov   *bool
	}{
		{&l.DenyTaskModeExec, o.DenyTaskModeExec},
		{&l.DenyInteractive, o.DenyInteractive},
		{&l.DenyUIApps, o.DenyUIApps},
		{&l.DenyUserDrive, o.DenyUserDrive},
		{&l.DenyMemberDrives, o.DenyMemberDrives},
		{&l.DenyKeptMachines, o.DenyKeptMachines},
		{&l.DenyScheduledRuns, o.DenyScheduledRuns},
		{&l.DenyBackgroundDesktopWatch, o.DenyBackgroundDesktopWatch},
	} {
		if f.ov != nil {
			*f.base = *f.base || *f.ov
		}
	}
	if o.DenyPlacements != nil {
		l.DenyPlacements = unionPlacements(l.DenyPlacements, *o.DenyPlacements)
	}
	m.meetDenyLists(o)
	if o.AllowedMacOSBases != nil {
		m.meetMacOSBases(*o.AllowedMacOSBases)
	}
	if o.AllowedModels != nil {
		m.meetAllowedModels(*o.AllowedModels)
	}
	if o.RequiredImageSigners != nil {
		l.RequiredImageSigners = unionSigners(l.RequiredImageSigners, *o.RequiredImageSigners)
	}
	for _, f := range []struct {
		name string
		base *int
		ov   *int
	}{
		{"max_concurrent_runs", &l.MaxConcurrentRuns, o.MaxConcurrentRuns},
		{"max_cpu_millis", &l.MaxCPUMillis, o.MaxCPUMillis},
		{"max_memory_mib", &l.MaxMemoryMiB, o.MaxMemoryMiB},
		{"max_ephemeral_disk_mib", &l.MaxEphemeralDiskMiB, o.MaxEphemeralDiskMiB},
		{"max_drive_size_mib", &l.MaxDriveSizeMiB, o.MaxDriveSizeMiB},
		{"max_run_model_tokens", &l.MaxRunModelTokens, o.MaxRunModelTokens},
		{"max_run_model_requests_per_minute", &l.MaxRunModelRequestsPerMinute, o.MaxRunModelRequestsPerMinute},
	} {
		if f.ov == nil {
			continue
		}
		if looser(*f.ov, *f.base) {
			m.widen(f.name, "%d is a weaker bound than the base's %d", *f.ov, *f.base)
		}
		*f.base = tightest(*f.base, *f.ov)
	}
	if o.AutonomyRubric != nil {
		m.meetRubric(o.AutonomyRubric)
	}
	if o.ConfinementFloors != nil {
		m.meetConfinementFloors(o.ConfinementFloors)
	}
	m.meetRunLimits(o)
}

// meetRunLimits composes the run-lifetime bounds. The bound fields go through
// the same TightenRunLimits the live-run reclamp uses, so a running child is cut
// to exactly what a new run gets. The two defaults add the one thing that
// function leaves alone: a default is the smaller of the two after 0 is read as
// "the maximum", then clamped to the composed maximum.
func (m *meeter) meetRunLimits(o types.LimitsOverlay) {
	if o.MaxEndAheadSec == nil && o.DefaultEndSec == nil && o.AllowNoEnd == nil && o.MaxWaitSec == nil &&
		o.DefaultWaitSec == nil && o.UserChangesLimits == nil && o.PauseIdleAfterSec == nil {
		return
	}
	l := &m.out.Limits
	base := l.RunLimits
	ov := types.RunLimits{
		MaxEndAheadSec:    derefInt(o.MaxEndAheadSec),
		MaxWaitSec:        derefInt(o.MaxWaitSec),
		PauseIdleAfterSec: derefInt(o.PauseIdleAfterSec),
		// The identity of AND, so a flag the overlay does not name is the base's.
		AllowNoEnd:        o.AllowNoEnd == nil || *o.AllowNoEnd,
		UserChangesLimits: o.UserChangesLimits == nil || *o.UserChangesLimits,
	}
	got := TightenRunLimits(base, ov)
	m.widenIf("max_end_ahead_sec", o.MaxEndAheadSec != nil && looser(*o.MaxEndAheadSec, base.MaxEndAheadSec))
	m.widenIf("max_wait_sec", o.MaxWaitSec != nil && looser(*o.MaxWaitSec, base.MaxWaitSec))
	m.widenIf("pause_idle_after_sec", o.PauseIdleAfterSec != nil && looser(*o.PauseIdleAfterSec, base.PauseIdleAfterSec))
	m.widenIf("allow_no_end", derefBool(o.AllowNoEnd) && !base.AllowNoEnd)
	m.widenIf("user_changes_limits", derefBool(o.UserChangesLimits) && !base.UserChangesLimits)
	got.DefaultEndSec = m.meetDefault("default_end_sec", base.DefaultEndSec, base.MaxEndAheadSec, o.DefaultEndSec, got.MaxEndAheadSec)
	got.DefaultWaitSec = m.meetDefault("default_wait_sec", base.DefaultWaitSec, base.MaxWaitSec, o.DefaultWaitSec, got.MaxWaitSec)
	l.RunLimits = got
}

// validateMacOSBases refuses an overlay's macOS base that is no base's name; nil names none.
func (m *meeter) validateMacOSBases(b *[]string) {
	if b == nil {
		return
	}
	for _, n := range *b {
		if !types.ValidMacOSBaseName(n) {
			m.fail(ReasonOverlayInvalid, "allowed_macos_bases", "%q is not a macOS base name", n)
		}
	}
}

// validateRequiredImageSigners refuses an overlay's required_image_signers list that a profile could not hold.
func (m *meeter) validateRequiredImageSigners(a *[]string) {
	if a == nil {
		return
	}
	if err := types.ValidRequiredImageSigners(*a); err != nil {
		m.fail(ReasonOverlayInvalid, "required_image_signers", "%v", err)
	}
}

// unionSigners is the requirement meet: every signer either side requires, base order first, each once. More
// names is tighter, so an overlay can add a requirement and never drop the base's.
func unionSigners(base, ov []string) []string {
	out := slices.Clone(base)
	for _, n := range ov {
		if !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	return out
}

// validateAllowedModels refuses an overlay's allowed_models list that a profile could not hold.
func (m *meeter) validateAllowedModels(a *[]string) {
	if a == nil {
		return
	}
	if err := types.ValidAllowedModels(*a); err != nil {
		m.fail(ReasonOverlayInvalid, "allowed_models", "%v", err)
	}
}

// meetMacOSBases intersects two macOS base allow lists where empty means "any base". An empty overlay
// narrows nothing. A disjoint pair has no representable result: the empty list the intersection would be
// allows every base.
func (m *meeter) meetMacOSBases(ov []string) {
	l := &m.out.Limits
	switch {
	case len(ov) == 0:
		return
	case len(l.AllowedMacOSBases) == 0:
		l.AllowedMacOSBases = slices.Clone(ov)
		return
	}
	var both []string
	for _, b := range ov {
		if slices.Contains(l.AllowedMacOSBases, b) {
			both = append(both, b)
		}
	}
	switch {
	case len(both) == 0:
		m.fail(ReasonOverlayUnsatisfiable, "allowed_macos_bases", "no macOS base is in both the base (%s) and the overlay (%s)", trimJoin(l.AllowedMacOSBases), trimJoin(ov))
	case len(both) < len(ov):
		m.widen("allowed_macos_bases", "the base excludes %s", trimJoin(slicesDiff(ov, both)))
	}
	l.AllowedMacOSBases = both
}

// meetAllowedModels intersects two allowed-models lists where empty means no limit, as meetMacOSBases
// does: an empty overlay narrows nothing, an empty base takes the overlay, and a disjoint pair has no
// representable result, since the empty list the intersection would be is no limit.
func (m *meeter) meetAllowedModels(ov []string) {
	l := &m.out.Limits
	switch {
	case len(ov) == 0:
		return
	case len(l.AllowedModels) == 0:
		l.AllowedModels = slices.Clone(ov)
		return
	}
	var both []string
	for _, n := range ov {
		if slices.Contains(l.AllowedModels, n) {
			both = append(both, n)
		}
	}
	switch {
	case len(both) == 0:
		m.fail(ReasonOverlayUnsatisfiable, "allowed_models", "no model is in both the base (%s) and the overlay (%s)", trimJoin(l.AllowedModels), trimJoin(ov))
	case len(both) < len(ov):
		m.widen("allowed_models", "the base excludes %s", trimJoin(slicesDiff(ov, both)))
	}
	l.AllowedModels = both
}

// unionPlacements is a denial list only ever added to: the overlay's denials join the base's, in a
// stable order (remote before local) so the same composition spells the same.
func unionPlacements(base, ov []types.Placement) []types.Placement {
	var out []types.Placement
	for _, p := range []types.Placement{types.PlacementRemote, types.PlacementLocal} {
		if slices.Contains(base, p) || slices.Contains(ov, p) {
			out = append(out, p)
		}
	}
	return out
}

func (m *meeter) widenIf(field string, widens bool) {
	if widens {
		m.widen(field, "is a weaker bound than the base's")
	}
}

func derefInt(p *int) int {
	if p == nil {
		return 0
	}
	return *p
}

// meetDefault meets a default end or wait. 0 reads as the side's maximum (for
// the overlay, the composed maximum, since it names no other); the smaller of
// the two is then clamped to the composed maximum, so the pair always passes the
// writer's own "default past its max" refusal.
func (m *meeter) meetDefault(field string, baseDef, baseMax int, ov *int, resMax int) int {
	if ov == nil {
		return clampDefault(baseDef, resMax)
	}
	b, v := cmp.Or(baseDef, baseMax), cmp.Or(*ov, resMax)
	if looser(v, b) {
		m.widen(field, "%d is a weaker default than the base's %d", v, b)
	}
	return clampDefault(tightest(b, v), resMax)
}

// clampDefault cuts a default to the composed maximum and spells an unset one
// (0, which reads as "the maximum") out as that maximum, so the same composition
// spells the same however its steps were ordered.
func clampDefault(def, resMax int) int {
	if resMax > 0 && (def == 0 || def > resMax) {
		return resMax
	}
	return def
}

// meetRubric takes the lower autonomy level per field and ORs the guardrail lock; a field set on one
// side only takes that side, and a rubric that caps nothing stays nil.
func (m *meeter) meetRubric(o *types.AutonomyRubric) {
	l := &m.out.Limits
	var b types.AutonomyRubric
	if l.AutonomyRubric != nil {
		b = *l.AutonomyRubric
	}
	for _, f := range []struct {
		name string
		base *types.AutonomyLevel
		ov   types.AutonomyLevel
	}{
		{"egress_open", &b.EgressOpen, o.EgressOpen},
		{"egress_reviewed", &b.EgressReviewed, o.EgressReviewed},
		{"egress_sealed", &b.EgressSealed, o.EgressSealed},
		{"secrets_powerful", &b.SecretsPowerful, o.SecretsPowerful},
		{"secrets_baseline", &b.SecretsBaseline, o.SecretsBaseline},
		{"secrets_none", &b.SecretsNone, o.SecretsNone},
		{"confinement_cc1", &b.ConfinementCC1, o.ConfinementCC1},
		{"confinement_cc2", &b.ConfinementCC2, o.ConfinementCC2},
		{"confinement_cc3", &b.ConfinementCC3, o.ConfinementCC3},
		{"self_defined_component", &b.SelfDefinedComponent, o.SelfDefinedComponent},
	} {
		switch {
		case f.ov == "":
		case *f.base == "" || f.ov.Rank() < f.base.Rank():
			*f.base = f.ov
		case f.ov.Rank() > f.base.Rank():
			m.widen("autonomy_rubric."+f.name, "%s allows a higher level than the base's %s", f.ov, *f.base)
		}
	}
	b.AgentGuardrailLocks = b.AgentGuardrailLocks || o.AgentGuardrailLocks
	if b == (types.AutonomyRubric{}) {
		l.AutonomyRubric = nil
		return
	}
	l.AutonomyRubric = &b
}

// meetConfinementFloors takes the higher class per trait: a floor set on one side only takes that side, an
// overlay floor below the base's widens (refused at write, the base's kept at resolve), and floors that raise
// nothing stay nil. The detail is meetConfinement's, so the two floors read alike.
func (m *meeter) meetConfinementFloors(o *types.ConfinementFloors) {
	l := &m.out.Limits
	var b types.ConfinementFloors
	if l.ConfinementFloors != nil {
		b = *l.ConfinementFloors
	}
	for _, f := range []struct {
		name string
		base *types.ConfinementClass
		ov   types.ConfinementClass
	}{
		{"own_image", &b.OwnImage, o.OwnImage},
		{"self_defined_component", &b.SelfDefinedComponent, o.SelfDefinedComponent},
		{"data_out_open", &b.DataOutOpen, o.DataOutOpen},
	} {
		switch br, vr := confinementRank(*f.base), confinementRank(f.ov); {
		case vr > br:
			*f.base = f.ov
		case f.ov != "" && vr < br:
			m.widen("confinement_floors."+f.name, "%q is below the base's %q", f.ov, *f.base)
		}
	}
	// Ignoring a VM's own boundary is the stricter value, so either side's true is kept; an overlay's false is
	// absence, never a widening.
	b.IgnoreVMBoundary = b.IgnoreVMBoundary || o.IgnoreVMBoundary
	b.StrongestOffered = b.StrongestOffered || o.StrongestOffered
	if b == (types.ConfinementFloors{}) {
		l.ConfinementFloors = nil
		return
	}
	l.ConfinementFloors = &b
}
