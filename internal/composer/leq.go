// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package composer

import (
	"cmp"
	"slices"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/adoscope"
	"github.com/cjohnstoniv/wardyn/internal/ghscope"
	"github.com/cjohnstoniv/wardyn/internal/runner/sizing"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Leq reports whether policy a, under limits la, is at most as permissive as
// policy b under limits lb: every request, grant, size and duration a admits, b
// admits too.
//
// It is CONSERVATIVE. It reads values the way the runtime does (the same
// normalisers as the overlay meet: a zero that means a finite default is
// replaced by that default before two values are compared), and it answers false
// for anything it cannot prove narrower. A false negative costs an extra
// approval; a false positive is a silent widening, because GOV4 exempts a change
// Leq proves narrowing from second-person approval. So a field no rule below
// covers must not differ at all (see leq_fallback.go), and the coverage guard
// fails a field with no rule here.
//
// Each rule is the inverse of the meet's for the same field: ApplyOverlay(b, o)
// is at most as permissive as b, so Leq(ApplyOverlay(b, o), b) holds. Both read an
// allowlist entry's port under the port rule (portCovers). eligible_grants are
// judged by GrantWithin, the one grant-dominance contract.
func Leq(a, b types.RunPolicySpec, la, lb types.GovernanceLimits) bool {
	return leqEgress(a, b) && leqPosture(a, b) && leqPush(a.PushRules, b.PushRules) &&
		leqLimits(la, lb) && leqRunLimits(la, lb) &&
		equalOutsideCeilingRules(a, b) && equalOutsideLimitRules(la, lb)
}

// notLooser reports whether bound a is at least as tight as bound b, where a
// value <= 0 is no bound.
func notLooser(a, b int) bool { return !looser(a, b) }

// leqSize compares two size fields where a zero means the deployment's default
// size def (0 where zero is unbounded).
func leqSize(a, b, def int) bool {
	norm := func(x int) int {
		if x <= 0 {
			return def
		}
		return x
	}
	return notLooser(norm(a), norm(b))
}

func leqEgress(a, b types.RunPolicySpec) bool {
	if a.AllowAllEgress && !b.AllowAllEgress || b.RefuseIPLiterals && !a.RefuseIPLiterals {
		return false
	}
	if firstUseApprovalRank(a.FirstUseApproval) < firstUseApprovalRank(b.FirstUseApproval) ||
		normFirstUseHold(a.FirstUseHoldSeconds) > normFirstUseHold(b.FirstUseHoldSeconds) ||
		normMaxHolds(a.MaxHolds) > normMaxHolds(b.MaxHolds) {
		return false
	}
	return leqAllowedDomains(a.AllowedDomains, b.AllowedDomains) &&
		leqDeniedDomains(a.DeniedDomains, b.DeniedDomains) &&
		leqSubsetWhenSet(normMethods(a.AllowedMethods), normMethods(b.AllowedMethods)) &&
		types.HostRuleSetsWithin(a.HostRules, b.HostRules) &&
		types.ToolArgRulesWithin(a.ToolArgRules, b.ToolArgRules)
}

// leqSubsetWhenSet is allowed_methods' shape: an empty b is the unrestricted
// reading, so anything is within it; otherwise a must name a non-empty subset of b.
func leqSubsetWhenSet(a, b []string) bool {
	if len(b) == 0 {
		return true
	}
	return len(a) > 0 && !slices.ContainsFunc(a, func(s string) bool { return !slices.Contains(b, s) })
}

// leqCapabilities is azure_devops_capabilities and github_capabilities: an empty b is the provider
// row's default profile, which a list cannot be proven within, so only an empty
// a is within it; otherwise a must name a non-empty subset of b.
func leqCapabilities(a, b []string) bool {
	if len(b) == 0 {
		return len(a) == 0
	}
	return leqSubsetWhenSet(a, b)
}

// leqAllowedDomains holds when every entry of a is covered by an entry of b,
// under the proxy's own matcher and the port rule (coversOnPort). An entry the
// matcher cannot read is unproven. A b with allow_all_egress never covers an
// entry (an exact entry also reaches private literal IPs and enrols credential
// injection), so b's own list is the only thing a is measured against.
func leqAllowedDomains(a, b []string) bool {
	var base []domEntry
	for _, s := range b {
		if e, ok := parseDomEntry(s); ok {
			base = append(base, e)
		}
	}
	for _, s := range a {
		e, ok := parseDomEntry(s)
		if !ok || !slices.ContainsFunc(base, func(f domEntry) bool { return coversOnPort(f, e) }) {
			return false
		}
	}
	return true
}

// coversOnPort is f.covers(e) read as a run with the port rule on reads it (every desktop VM run, and a
// container run whose operator turned it on): a bare entry or wildcard reaches 80 and 443 only, so it
// covers a port-qualified entry only on those two ports. With the rule off a bare entry reaches every port,
// so a container run there may see a narrowing judged a widening and held for a second human; that false
// hold is accepted, never the reverse.
func coversOnPort(f, e domEntry) bool { return f.covers(e) && portCovers(f.port, e.port) }

// AllowlistWithin reports whether every entry of next is covered by an entry of old on the whole entry,
// as Leq reads an allowlist (leqAllowedDomains). It compares two lists as written, so a list a policy open
// to all egress would read differently (ApplyRestrictionOverlay) cannot hide an entry from it.
func AllowlistWithin(next, old []string) bool { return leqAllowedDomains(next, old) }

// leqDeniedDomains holds when every denial of b is still in force in a: some
// entry of a covers it. An unreadable b entry must reappear as typed.
func leqDeniedDomains(a, b []string) bool {
	var held []domEntry
	var raw []string
	for _, s := range a {
		if e, ok := parseDomEntry(s); ok {
			held = append(held, e)
		} else {
			raw = append(raw, strings.ToLower(strings.TrimSpace(s)))
		}
	}
	for _, s := range b {
		if f, ok := parseDomEntry(s); ok {
			if !slices.ContainsFunc(held, func(e domEntry) bool { return e.covers(f) }) {
				return false
			}
		} else if s = strings.ToLower(strings.TrimSpace(s)); s != "" && !slices.Contains(raw, s) {
			return false
		}
	}
	return true
}

func leqPosture(a, b types.RunPolicySpec) bool {
	if confinementRank(a.MinConfinementClass) < confinementRank(b.MinConfinementClass) ||
		!notLooser(a.AutoStopAfterSec, b.AutoStopAfterSec) ||
		(a.GitPushAnyBranch && !b.GitPushAnyBranch) ||
		!leqCapabilities(capStrings(adoscope.ExpandPR(a.AzureDevOpsCapabilities)), capStrings(adoscope.ExpandPR(b.AzureDevOpsCapabilities))) ||
		!leqCapabilities(capStrings(ghscope.ExpandPR(a.GitHubCapabilities)), capStrings(ghscope.ExpandPR(b.GitHubCapabilities))) {
		return false
	}
	for _, g := range a.EligibleGrants {
		if GrantWithin(g, b.EligibleGrants) != nil {
			return false
		}
	}
	return leqMounts(a.WorkspaceMounts, b.WorkspaceMounts) &&
		leqWorkspaceRepos(a.WorkspaceRepos, b.WorkspaceRepos) &&
		leqLLMInspection(a.LLMInspection, b.LLMInspection) &&
		leqUIApps(a.UIApps, b.UIApps) &&
		leqResources(a.Resources, b.Resources) &&
		leqToolRules(a.ToolRules, b.ToolRules) &&
		leqInnerWalls(a.HarnessInnerWalls, b.HarnessInnerWalls) &&
		leqDesktop(a.Desktop, b.Desktop) &&
		leqOutage(a.Outage, b.Outage) &&
		a.Recording.Rank() >= b.Recording.Rank() &&
		a.RecordingOutput.AtLeast(b.RecordingOutput) == a.RecordingOutput &&
		leqKernel(a.Kernel, b.Kernel) &&
		leqDataOut(a.DataOut, b.DataOut) &&
		a.LocalFolders.AtLeastAsStrict(b.LocalFolders)
}

// leqKernel holds when a enforces in the kernel wherever b does: "on" is the stricter value.
func leqKernel(a, b *types.KernelControls) bool {
	return b == nil || b.Enforce != types.KernelEnforceOn || a != nil && a.Enforce == types.KernelEnforceOn
}

// leqDesktop holds when no desktop direction of a is looser than b's (allowed < review < blocked,
// types.TransferStrictness), either side's defaults applied.
func leqDesktop(a, b *types.DesktopControls) bool {
	x, y := a.Effective(), b.Effective()
	opens := func(p, q types.TransferRule) bool { return types.TransferStrictness(p) < types.TransferStrictness(q) }
	return !opens(x.PasteIn, y.PasteIn) && !opens(x.CopyOut, y.CopyOut) && !opens(x.Upload, y.Upload) && !opens(x.Download, y.Download)
}

// leqOutage holds when a's outage terms are no looser than b's: no longer an allowance (unset read as the longest a site
// can set), and strict and "end" kept where b sets them.
func leqOutage(a, b *types.OutageControls) bool {
	if b == nil {
		return true
	}
	if a == nil {
		a = &types.OutageControls{}
	}
	longest := func(m int) int {
		if m <= 0 {
			return types.OutageAllowanceMaxMinutes
		}
		return m
	}
	return longest(a.AllowanceMinutes) <= longest(b.AllowanceMinutes) && (a.Strict || !b.Strict) &&
		(a.Unattended == types.OutageUnattendedEnd || b.Unattended != types.OutageUnattendedEnd)
}

// leqMounts holds when every mount of a is a (source, target) mount of b, and
// read-only wherever b's is.
func leqMounts(a, b []types.WorkspaceMount) bool {
	for _, m := range a {
		i := slices.IndexFunc(b, func(x types.WorkspaceMount) bool { return x.Source == m.Source && x.Target == m.Target })
		if i < 0 || (b[i].ReadOnlyOrDefault() && !m.ReadOnlyOrDefault()) {
			return false
		}
	}
	return true
}

func leqWorkspaceRepos(a, b []types.WorkspaceRepo) bool {
	return !slices.ContainsFunc(a, func(r types.WorkspaceRepo) bool { return !slices.Contains(b, r) })
}

// leqLLMInspection holds when a inspects wherever b does and does so in the
// same way: dropping an inspection b names is a loosening, and two differing
// inspections are not comparable. Adding one where b has none narrows only
// while it names no detector sidecar: a sidecar is a host the proxy posts
// spans of model traffic to, so adding one is never proven narrower.
func leqLLMInspection(a, b *types.LLMInspectionSpec) bool {
	switch {
	case b == nil:
		return a == nil || strings.TrimSpace(a.DetectorSidecarURL) == ""
	case a == nil:
		return false
	}
	return sameJSON(a, b)
}

// leqUIApps holds when every app of a is a (name, port) app of b serving the
// same path, inbound only where b's is and with callers b's names too (a caller
// added over b is not a narrowing), and a desktop wherever b's is. An empty a is not within a b that names
// apps: an empty ceiling list is no opinion to Clamp (a run may declare any
// app), and deny_ui_apps is the limit that removes them.
func leqUIApps(a, b []types.UIApp) bool {
	if len(a) == 0 && len(b) > 0 {
		return false
	}
	for _, app := range a {
		if !slices.ContainsFunc(b, func(x types.UIApp) bool {
			return x.Name == app.Name && x.Port == app.Port && x.PathOrRoot() == app.PathOrRoot() &&
				(app.IsDesktop() || !x.IsDesktop()) &&
				(!app.Inbound || x.Inbound && !slices.ContainsFunc(app.Callers, func(c string) bool { return !slices.Contains(x.Callers, c) }))
		}) {
			return false
		}
	}
	return true
}

func leqResources(a, b *types.ResourceLimits) bool {
	var ra, rb types.ResourceLimits
	if a != nil {
		ra = *a
	}
	if b != nil {
		rb = *b
	}
	eff := sizing.EffectiveLimits()
	return leqSize(ra.CPUMillis, rb.CPUMillis, int(eff.CPUMillis)) &&
		leqSize(ra.MemoryMiB, rb.MemoryMiB, int(eff.MemoryMiB)) &&
		leqSize(ra.PidsLimit, rb.PidsLimit, int(eff.PidsLimit)) &&
		leqSize(ra.DiskMiB, rb.DiskMiB, 0)
}

// leqToolRules holds when, for every tool either side names and for the "*"
// default, a's effect is at least as strict as b's.
func leqToolRules(a, b []types.ToolRule) bool {
	ea, eb := toolEffects(a), toolEffects(b)
	check := func(tool string) bool {
		return toolStrictness(effectFor(ea, tool)) >= toolStrictness(effectFor(eb, tool))
	}
	if !check("*") {
		return false
	}
	for t := range ea {
		if !check(t) {
			return false
		}
	}
	for t := range eb {
		if !check(t) {
			return false
		}
	}
	return true
}

// leqPush compares push_rules. Path lists must keep every path of b (by exact
// spelling: a differently spelled path that happens to cover it is unproven),
// and each bound is compared after the broker's own default is applied.
func leqPush(a, b *types.PushRulesSpec) bool {
	var pa, pb types.PushRulesSpec
	if a != nil {
		pa = *a
	}
	if b != nil {
		pb = *b
	}
	contains := func(have, want []string) bool {
		return !slices.ContainsFunc(want, func(p string) bool { return !slices.Contains(have, p) })
	}
	packCap := func(p *types.PushRulesSpec) int { // 0 = no inspection, so no cap
		switch {
		case !p.IsSet():
			return 0
		case p.MaxInspectPackMiB > 0:
			return p.MaxInspectPackMiB
		}
		return defaultInspectPackMiB
	}
	return contains(pa.DenyPaths, pb.DenyPaths) &&
		contains(pa.RequireReviewPaths, pb.RequireReviewPaths) &&
		(pa.DenyNewExecutables || !pb.DenyNewExecutables) &&
		(pa.DenyAll || !pb.DenyAll) &&
		(pa.HoldUnattended == types.HoldUnattendedRefuse || pa.HoldUnattended == pb.HoldUnattended || (pa.HoldUnattended == "" && pb.HoldUnattended == types.HoldUnattendedHold)) &&
		notLooser(pa.MaxFileSizeMiB, pb.MaxFileSizeMiB) &&
		normPushHold(pa.HoldSeconds) <= normPushHold(pb.HoldSeconds) &&
		notLooser(packCap(&pa), packCap(&pb))
}

func leqLimits(a, b types.GovernanceLimits) bool {
	if a.LocalSelfDefinedComponents && !b.LocalSelfDefinedComponents {
		return false
	}
	if a.AllowChildRuns && !b.AllowChildRuns {
		return false
	}
	for _, p := range [][2]bool{
		{a.DenyTaskModeExec, b.DenyTaskModeExec}, {a.DenyInteractive, b.DenyInteractive},
		{a.DenyUIApps, b.DenyUIApps}, {a.DenyUserDrive, b.DenyUserDrive},
		{a.DenyMemberDrives, b.DenyMemberDrives}, {a.DenyKeptMachines, b.DenyKeptMachines},
		{a.DenyBackgroundDesktopWatch, b.DenyBackgroundDesktopWatch}, {a.DenyScheduledRuns, b.DenyScheduledRuns},
	} {
		if p[1] && !p[0] { // a denial the base keeps must stay
			return false
		}
	}
	if slices.ContainsFunc(b.DenyPlacements, func(p types.Placement) bool { return !slices.Contains(a.DenyPlacements, p) }) {
		return false // a placement denial the base keeps must stay
	}
	if slices.ContainsFunc(b.DenyComponents, func(id string) bool { return !slices.Contains(a.DenyComponents, id) }) ||
		slices.ContainsFunc(b.DenyModelProviders, func(id string) bool { return !slices.Contains(a.DenyModelProviders, id) }) {
		return false // a component or provider denial the base keeps must stay
	}
	if len(b.AllowedMacOSBases) > 0 && (len(a.AllowedMacOSBases) == 0 ||
		slices.ContainsFunc(a.AllowedMacOSBases, func(n string) bool { return !slices.Contains(b.AllowedMacOSBases, n) })) {
		return false // a macOS base the base does not allow must stay refused
	}
	if len(b.AllowedModels) > 0 && (len(a.AllowedModels) == 0 ||
		slices.ContainsFunc(a.AllowedModels, func(n string) bool { return !slices.Contains(b.AllowedModels, n) })) {
		return false // a model the base does not allow must stay refused
	}
	if slices.ContainsFunc(b.RequiredImageSigners, func(n string) bool { return !slices.Contains(a.RequiredImageSigners, n) }) {
		return false // a signer the base requires must stay required
	}
	for _, p := range [][2]int{
		{a.MaxConcurrentRuns, b.MaxConcurrentRuns}, {a.MaxCPUMillis, b.MaxCPUMillis},
		{a.MaxMemoryMiB, b.MaxMemoryMiB}, {a.MaxEphemeralDiskMiB, b.MaxEphemeralDiskMiB},
		{a.MaxDriveSizeMiB, b.MaxDriveSizeMiB}, {a.MaxRunModelTokens, b.MaxRunModelTokens},
		{a.MaxRunModelRequestsPerMinute, b.MaxRunModelRequestsPerMinute},
	} {
		if !notLooser(p[0], p[1]) {
			return false
		}
	}
	return leqRubric(a.AutonomyRubric, b.AutonomyRubric) && leqConfinementFloors(a.ConfinementFloors, b.ConfinementFloors)
}

// leqRubric holds when a caps every posture b caps, at the same level or lower, and keeps b's guardrail lock.
func leqRubric(a, b *types.AutonomyRubric) bool {
	levels := func(r *types.AutonomyRubric) []types.AutonomyLevel {
		if r == nil {
			return make([]types.AutonomyLevel, 10)
		}
		return []types.AutonomyLevel{
			r.EgressOpen, r.EgressReviewed, r.EgressSealed,
			r.SecretsPowerful, r.SecretsBaseline, r.SecretsNone,
			r.ConfinementCC1, r.ConfinementCC2, r.ConfinementCC3, r.SelfDefinedComponent,
		}
	}
	if b != nil && b.AgentGuardrailLocks && (a == nil || !a.AgentGuardrailLocks) {
		return false
	}
	la, lb := levels(a), levels(b)
	for i := range la {
		switch {
		case lb[i] == "": // b caps nothing here
		case la[i] == "" || la[i].Rank() > lb[i].Rank():
			return false
		}
	}
	return true
}

// leqConfinementFloors holds when a floors every trait b floors, at the same class or higher: a floor a lowers
// or removes is wider, and one a adds or raises is narrower. Dropping b's ignore_vm_boundary is wider too: a
// VM run's own boundary would then meet a floor b holds it to the container runtimes for. So is dropping b's
// strongest_offered: a run could then take a weaker class than its placement offers.
func leqConfinementFloors(a, b *types.ConfinementFloors) bool {
	if b != nil && b.IgnoreVMBoundary && (a == nil || !a.IgnoreVMBoundary) {
		return false
	}
	if b != nil && b.StrongestOffered && (a == nil || !a.StrongestOffered) {
		return false
	}
	classes := func(f *types.ConfinementFloors) [3]types.ConfinementClass {
		if f == nil {
			return [3]types.ConfinementClass{}
		}
		return [3]types.ConfinementClass{f.OwnImage, f.SelfDefinedComponent, f.DataOutOpen}
	}
	ca, cb := classes(a), classes(b)
	for i := range cb {
		if cb[i] != "" && confinementRank(ca[i]) < confinementRank(cb[i]) {
			return false
		}
	}
	return true
}

// leqRunLimits compares the run-lifetime bounds the way TightenRunLimits reads
// them. A default is compared as the maximum when it is 0.
func leqRunLimits(a, b types.GovernanceLimits) bool {
	return notLooser(a.MaxEndAheadSec, b.MaxEndAheadSec) &&
		notLooser(a.MaxWaitSec, b.MaxWaitSec) &&
		notLooser(a.PauseIdleAfterSec, b.PauseIdleAfterSec) &&
		(!a.AllowNoEnd || b.AllowNoEnd) &&
		(!a.UserChangesLimits || b.UserChangesLimits) &&
		notLooser(cmp.Or(a.DefaultEndSec, a.MaxEndAheadSec), cmp.Or(b.DefaultEndSec, b.MaxEndAheadSec)) &&
		notLooser(cmp.Or(a.DefaultWaitSec, a.MaxWaitSec), cmp.Or(b.DefaultWaitSec, b.MaxWaitSec))
}

// leqInnerWalls holds when every axis of harness_inner_walls b chooses, a chooses the same. A set axis
// only narrows an unset one; two different choices are incomparable, since each asks for walls the
// other's run lacks.
func leqInnerWalls(a, b *types.HarnessInnerWalls) bool {
	if b == nil {
		return true
	}
	var x types.HarnessInnerWalls
	if a != nil {
		x = *a
	}
	return (b.SandboxMode == "" || x.SandboxMode == b.SandboxMode) && (b.Approvals == "" || x.Approvals == b.Approvals)
}
