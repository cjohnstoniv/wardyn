// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package composer

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"sort"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/ghscope"
	"github.com/cjohnstoniv/wardyn/internal/runner/sizing"
	"github.com/cjohnstoniv/wardyn/internal/runnerpool"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// maxGrantTTLSeconds mirrors the broker ceiling (credentials live at most 1h); a proposal can never exceed it.
const maxGrantTTLSeconds = 3600

// confinementRank ranks isolation strength (CC1<CC2<CC3); normalizes case/whitespace since composer input can be untrusted JSON.
func confinementRank(c types.ConfinementClass) int {
	return types.ConfinementClass(strings.ToUpper(strings.TrimSpace(string(c)))).Rank()
}

// EffectiveConfinementFloor caps the per-run floor (the Getting Started default tier, sent
// raise-only) at the strongest class this host's runner can enforce, then returns
// max(policyMin, cappedFloor). The cap degrades only the per-run floor, never policyMin — an
// unenforceable policy minimum still fails closed at launch (invariant 5); degrading it here would
// make compose the one path that bypasses an operator security control. cap=="" means "do not cap".
// Feeding the result into Clamp's ceiling reuses its existing "confinement raised" warning.
func EffectiveConfinementFloor(policyMin, floor, cap types.ConfinementClass) types.ConfinementClass {
	if confinementRank(cap) > 0 && confinementRank(floor) > confinementRank(cap) {
		floor = cap
	}
	eff := policyMin
	if confinementRank(floor) > confinementRank(eff) {
		eff = floor
	}
	return eff
}

// Clamp tightens a proposed RunPolicySpec to the operator's policy ceiling so the composer can never
// propose something more permissive than the operator allows, returning the clamped spec and a
// warning for every tightening performed. Defense-in-depth alongside the deterministic risk grade:
// the grade informs the human, this enforces the operator's hard limits regardless of what an
// untrusted-input-driven analyzer or a member's own inline_policy proposed.
//
// The returned spec owns its memory (see cloneProposal): it shares no backing array or pointee with
// either argument, so a later mutation of either side can never move an already-enforced ceiling.
//
// limits is the acting principal's GovernanceLimits; only its size caps (MaxCPUMillis, MaxMemoryMiB,
// MaxEphemeralDiskMiB; 0 = unlimited) are read here. Disk is applied via CapDiskMiB, shared with
// dispatch's own ephemeral-disk clamp so preview and the actual run agree, and only clamps a non-zero
// request since 0 means unbounded scratch. CPU and memory fold into the resource ceiling below.
func Clamp(proposed, ceiling types.RunPolicySpec, limits types.GovernanceLimits) (types.RunPolicySpec, []string) {
	var size types.ResourceLimits
	if r := ceiling.Resources; r != nil {
		size = types.ResourceLimits{CPUMillis: r.CPUMillis, MemoryMiB: r.MemoryMiB}
	}
	return clamp(proposed, ceiling, limits, size, MemberDefault(types.ResourceLimits{}, ceiling.Resources), true)
}

// ClampMember is Clamp for a governed member's own run policy. CPU and memory are bounded by the
// member cap from size, the profile's AUTHORED size (a resolved ceiling carries the deployment's size
// where its profile sets none, #1949), and memberDefault, the member's size before any ask (from the
// deployment's own default, which Clamp alone cannot see). A cut of either is not warned here: the
// run's placement step applies the ask within every limit and says exactly when it was cut, so the
// warning and the run's resources_applied agree.
func ClampMember(proposed, ceiling types.RunPolicySpec, limits types.GovernanceLimits, size, memberDefault types.ResourceLimits) (types.RunPolicySpec, []string) {
	return clamp(proposed, ceiling, limits, size, memberDefault, false)
}

func clamp(proposed, ceiling types.RunPolicySpec, limits types.GovernanceLimits, size, untouched types.ResourceLimits, warnSize bool) (types.RunPolicySpec, []string) {
	out := cloneProposal(proposed)
	var warns []string

	if cr := confinementRank(ceiling.MinConfinementClass); cr > 0 && confinementRank(out.MinConfinementClass) < cr {
		warns = append(warns, fmt.Sprintf("confinement raised from %q to operator minimum %q",
			out.MinConfinementClass, ceiling.MinConfinementClass))
		out.MinConfinementClass = ceiling.MinConfinementClass
	}

	warns = clampOperatorSwitches(&out, ceiling, warns)
	warns = clampInnerWalls(&out, ceiling, warns)
	warns = clampDesktop(&out, ceiling, warns)
	warns = clampOutage(&out, ceiling, warns)
	warns = clampRecording(&out, ceiling, warns)
	warns = clampKernel(&out, ceiling, warns)

	// Per-tool effects: a proposal may narrow the operator's rules, never widen.
	warns = clampToolRules(&out, ceiling, warns)
	// Host rules: the ceiling's sets appended to the proposal's, never merged (types.AppendHostRuleSets).
	out.HostRules = types.AppendHostRuleSets(out.HostRules, ceiling.HostRules)
	// Argument rules likewise: the ceiling's rules appended to the proposal's, never merged (types.AppendToolArgRules).
	out.ToolArgRules = types.AppendToolArgRules(out.ToolArgRules, ceiling.ToolArgRules)

	// Allowed domains: intersect to the ceiling's allowlist unless it allows all. An empty ceiling
	// allowlist means default-deny — don't skip this block when empty, or the strictest posture leaks.
	// Under an allow-all ceiling the proposal's entries are kept as authored. An exact entry still
	// carries what allow-all never gives (the proxy's trust of a private-range literal address), and
	// that is bounded by the member path before it calls here (internal/api's
	// dropUncoveredPrivateLiterals), not by this function.
	if !ceiling.AllowAllEgress {
		allowed := toSet(ceiling.AllowedDomains)
		kept, dropped := partition(out.AllowedDomains, func(d string) bool { return allowed[strings.ToLower(strings.TrimSpace(d))] })
		if len(dropped) > 0 {
			warns = append(warns, fmt.Sprintf("dropped %d egress domain(s) not in operator allowlist: %s", len(dropped), strings.Join(dropped, ",")))
			out.AllowedDomains = kept
		}
	}

	// Denied domains: union the ceiling's deny-list (deny always wins).
	if len(ceiling.DeniedDomains) > 0 {
		out.DeniedDomains = union(out.DeniedDomains, ceiling.DeniedDomains)
	}

	// First-use approval must never be weaker than the ceiling: a wait_for_review proposal under an
	// always_deny ceiling must not reopen that escalation. Always normalize the output, even absent a raise.
	effectiveFUA, ceilingFUA := out.FirstUseApproval.Normalize(), ceiling.FirstUseApproval.Normalize()
	if firstUseApprovalRank(ceilingFUA) > firstUseApprovalRank(effectiveFUA) {
		warns = append(warns, fmt.Sprintf("first_use_approval raised from %q to operator minimum %q", effectiveFUA, ceilingFUA))
		effectiveFUA = ceilingFUA
	}
	out.FirstUseApproval = effectiveFUA
	// Its two hold knobs are bounds too, as meet and Leq read them: never longer, never more holds.
	if v, c := normFirstUseHold(out.FirstUseHoldSeconds), normFirstUseHold(ceiling.FirstUseHoldSeconds); v > c {
		warns = append(warns, fmt.Sprintf("first_use_hold_seconds lowered from %d to operator maximum %d", v, c))
		out.FirstUseHoldSeconds = c
	}
	if v, c := normMaxHolds(out.MaxHolds), normMaxHolds(ceiling.MaxHolds); v > c {
		warns = append(warns, fmt.Sprintf("max_holds lowered from %d to operator maximum %d", v, c))
		out.MaxHolds = c
	}

	// LLM inspection: nil means OFF. An omitted/weaker proposal or a ceiling that sets NONE is an
	// explicit "turn off the guardrail" escalation, not "no opinion" — inherit the ceiling unconditionally
	// (never merge) so it clears any member-authored llm_inspection, symmetric with workspace_mounts below.
	if ceiling.LLMInspection != nil {
		warns = append(warns, "llm_inspection set to the operator's configured mode: "+ceiling.LLMInspection.Mode)
		cp := *ceiling.LLMInspection
		// Never carries resolved secret VALUES (names only); deep-copy so this never aliases the ceiling's slices.
		cp.WorkspaceSecretNames = append([]string(nil), ceiling.LLMInspection.WorkspaceSecretNames...)
		cp.WorkspaceSecretValues = nil
		cp.ClassifiedMarkers = append([]string(nil), ceiling.LLMInspection.ClassifiedMarkers...)
		out.LLMInspection = &cp
		// Union the sidecar host into allowed_domains so it passes validateLLMInspection's own check —
		// this doesn't widen egress (the sidecar dial bypasses the sandbox allowlist).
		if !out.AllowAllEgress {
			if u, uerr := url.Parse(strings.TrimSpace(ceiling.LLMInspection.DetectorSidecarURL)); uerr == nil && u.Hostname() != "" {
				out.AllowedDomains = union(out.AllowedDomains, []string{u.Hostname()})
			}
		}
	} else if out.LLMInspection != nil {
		warns = append(warns, "llm_inspection dropped: operator policy sets none, so a proposal/inline llm_inspection "+
			"(incl. detector_sidecar_url/intercept_tls) can never survive the clamp")
		out.LLMInspection = nil
	}

	warns = clampMethods(&out, ceiling, warns)

	out.UIApps = clampUIApps(out.UIApps, ceiling.UIApps, &warns)

	out.EligibleGrants = clampGrants(out.EligibleGrants, ceiling, &warns)

	warns = clampResources(&out, ceiling, limits, size, untouched, warnSize, warns)

	// Auto-stop: cap at the ceiling's positive maximum. 0 (platform default) and negative (never reap —
	// most permissive) both rank more permissive than an explicit cap and are capped the same way. When
	// the ceiling sets no positive maximum, nothing happens: lifecycle's reaper treats any value <=0 as
	// never-reaped, so 0 and -1 are the same outcome and rewriting one to the other changes nothing.
	if ceiling.AutoStopAfterSec > 0 && (out.AutoStopAfterSec <= 0 || out.AutoStopAfterSec > ceiling.AutoStopAfterSec) {
		warns = append(warns, fmt.Sprintf("auto_stop_after_sec capped to operator maximum %ds", ceiling.AutoStopAfterSec))
		out.AutoStopAfterSec = ceiling.AutoStopAfterSec
	}

	// Workspace mounts are never composer-introduced: drop any the proposal carried (host paths are operator-authored only).
	if len(out.WorkspaceMounts) > 0 {
		warns = append(warns, fmt.Sprintf("dropped %d proposed workspace mount(s): host mounts are operator-authored, never composer-proposed", len(out.WorkspaceMounts)))
		out.WorkspaceMounts = nil
	}

	warns = clampPushRules(&out, ceiling, warns)
	warns = clampDataOut(&out, ceiling, warns)
	warns = clampLocalFolders(&out, ceiling.LocalFolders, warns)
	warns = clampGitHubCapabilities(&out, ceiling, warns)

	return out, warns
}

// clampGitHubCapabilities bounds github_capabilities by the ceiling's list: the proposal keeps only
// the entries the ceiling lists, in its own order, and a proposal that names none, or keeps none,
// takes the ceiling's list. Nothing on GitHub reads the list as a grant (nothing widens a run to it),
// so taking the ceiling's list only narrows: pushes to github.com are withheld without code_write
// and the GitHub CLI keeps only what it lists. A ceiling that names no list bounds nothing here.
//
// azure_devops_capabilities is not bounded here: dispatch bounds it, where the run's Azure DevOps
// row is known (see the clamp coverage guard's exemptions).
func clampGitHubCapabilities(out *types.RunPolicySpec, ceiling types.RunPolicySpec, warns []string) []string {
	if len(ceiling.GitHubCapabilities) == 0 {
		return warns
	}
	var kept, dropped []ghscope.Capability
	for _, c := range ghscope.ExpandPR(out.GitHubCapabilities) {
		if ghscope.Has(ceiling.GitHubCapabilities, c) {
			kept = append(kept, c)
		} else {
			dropped = append(dropped, c)
		}
	}
	if len(dropped) > 0 {
		names := make([]string, len(dropped))
		for i, c := range dropped {
			names[i] = string(c)
		}
		w := "github_capabilities: dropped " + strings.Join(names, ",") + ", not in the operator's list"
		if len(kept) == 0 {
			w += "; the run takes the operator's list"
		}
		warns = append(warns, w)
	}
	if len(kept) == 0 {
		kept = slices.Clone(ceiling.GitHubCapabilities)
	}
	out.GitHubCapabilities = kept
	return warns
}

// clampResources is Clamp's resource step, split out to keep Clamp readable.
// size is the ceiling's own CPU and memory the member cap reads and untouched the member default it
// starts from; warnSize says whether a cut of either joins the warning.
func clampResources(out *types.RunPolicySpec, ceiling types.RunPolicySpec, limits types.GovernanceLimits, size, untouched types.ResourceLimits, warnSize bool, warns []string) []string {
	// Resources: an unset ceiling is not "no opinion" (Clamp is the operator-ceiling authority for every
	// caller), so it stands at sizing.EffectiveLimits() (the deployment's configured default, else
	// sizing.Default{CPUMillis,MemoryMiB,PidsLimit}) rather than leave a field unbounded. CPU and
	// memory are bounded by the member cap (runnerpool.MemberCap, #1949) from the member's default
	// size, the rule preflight and dispatch also apply; an unset field is filled from the ceiling's
	// size, never above that cap. DiskMiB has no such default and stays skip-when-both-unset.
	eff := sizing.EffectiveLimits()
	var own types.ResourceLimits
	pids := int(eff.PidsLimit)
	if ceiling.Resources != nil {
		own, pids = *ceiling.Resources, cmp.Or(ceiling.Resources.PidsLimit, pids) // a ceiling silent on pids keeps the default bound
	}
	effCeilingResources := &types.ResourceLimits{
		CPUMillis: runnerpool.MemberCap(size.CPUMillis, limits.MaxCPUMillis, untouched.CPUMillis),
		MemoryMiB: runnerpool.MemberCap(size.MemoryMiB, limits.MaxMemoryMiB, untouched.MemoryMiB),
		PidsLimit: pids,
		DiskMiB:   own.DiskMiB,
	}
	fill := types.ResourceLimits{
		CPUMillis: min(cmp.Or(own.CPUMillis, int(eff.CPUMillis)), effCeilingResources.CPUMillis),
		MemoryMiB: min(cmp.Or(own.MemoryMiB, int(eff.MemoryMiB)), effCeilingResources.MemoryMiB),
	}
	{
		before := out.Resources
		cr := types.ResourceLimits{}
		if before != nil {
			cr = *before
		}
		// An unset (<=0) field is FILLED from the ceiling silently: the policy
		// asked for no particular size, so nothing it asked for was cut. Only a
		// positive request above the cap is cut, and only a cut warns.
		capField := func(proposed *int, ceil, fill int) (cut bool) {
			if ceil <= 0 {
				return false
			}
			switch {
			case *proposed > ceil:
				*proposed, cut = ceil, true
			case *proposed <= 0:
				*proposed = fill
			}
			return cut
		}
		cpu := capField(&cr.CPUMillis, effCeilingResources.CPUMillis, fill.CPUMillis)
		mem := capField(&cr.MemoryMiB, effCeilingResources.MemoryMiB, fill.MemoryMiB)
		exceeded := warnSize && (cpu || mem)
		exceeded = capField(&cr.PidsLimit, effCeilingResources.PidsLimit, effCeilingResources.PidsLimit) || exceeded
		exceeded = capField(&cr.DiskMiB, effCeilingResources.DiskMiB, effCeilingResources.DiskMiB) || exceeded
		// Governance limit folded into the same warning; bounds a non-zero request only (see CapDiskMiB).
		if capped := CapDiskMiB(cr.DiskMiB, limits.MaxEphemeralDiskMiB); capped != cr.DiskMiB {
			cr.DiskMiB, exceeded = capped, true
		}
		if before == nil || cr != *before {
			out.Resources = &cr
		}
		if exceeded {
			warns = append(warns, WarnResourcesCapped)
		}
	}
	return warns
}

// clampPushRules only narrows push_rules: a silent ceiling passes the proposal through unclamped;
// when the ceiling sets one, an unset proposal inherits it wholesale, a set proposal gets the
// ceiling's deny_paths unioned in (see unionPaths), max_inspect_pack_mib and max_file_size_mib capped
// (a proposal can neither raise a ceiling's limit nor turn it off with 0), deny_new_executables and deny_all kept on.
//
// IsSet treats an all-zero-but-non-nil PushRulesSpec (push_rules: {} on the wire) as "no opinion"
// like nil, so an empty ceiling doesn't get inherited wholesale and false-warn.
func clampPushRules(out *types.RunPolicySpec, ceiling types.RunPolicySpec, warns []string) []string {
	warns = clampHoldUnattended(out, ceiling.PushRules != nil && ceiling.PushRules.HoldUnattended == types.HoldUnattendedRefuse, warns)
	if !ceiling.PushRules.IsSet() {
		return warns
	}
	if out.PushRules == nil {
		warns = append(warns, "push_rules inherited from the operator's policy")
		cp := *ceiling.PushRules
		cp.DenyPaths = append([]string(nil), ceiling.PushRules.DenyPaths...)
		cp.RequireReviewPaths = append([]string(nil), ceiling.PushRules.RequireReviewPaths...)
		out.PushRules = &cp
		return warns
	}
	merged := *out.PushRules
	if len(ceiling.PushRules.DenyPaths) > 0 {
		merged.DenyPaths = unionPaths(merged.DenyPaths, ceiling.PushRules.DenyPaths)
	}
	if len(ceiling.PushRules.RequireReviewPaths) > 0 {
		merged.RequireReviewPaths = unionPaths(merged.RequireReviewPaths, ceiling.PushRules.RequireReviewPaths)
	}
	if ceil := ceiling.PushRules.MaxInspectPackMiB; ceil > 0 && (merged.MaxInspectPackMiB <= 0 || merged.MaxInspectPackMiB > ceil) {
		warns = append(warns, fmt.Sprintf("push_rules.max_inspect_pack_mib capped to operator maximum %d", ceil))
		merged.MaxInspectPackMiB = ceil
	}
	if ceil := ceiling.PushRules.MaxFileSizeMiB; ceil > 0 && (merged.MaxFileSizeMiB <= 0 || merged.MaxFileSizeMiB > ceil) {
		warns = append(warns, fmt.Sprintf("push_rules.max_file_size_mib capped to operator maximum %d", ceil))
		merged.MaxFileSizeMiB = ceil
	}
	merged.DenyNewExecutables = merged.DenyNewExecutables || ceiling.PushRules.DenyNewExecutables
	merged.DenyAll = merged.DenyAll || ceiling.PushRules.DenyAll
	if ceil := ceiling.PushRules.HoldSeconds; ceil > 0 && (merged.HoldSeconds <= 0 || merged.HoldSeconds > ceil) {
		merged.HoldSeconds = ceil // the shorter of two authored holds, silently: it widens nothing
	}
	out.PushRules = &merged
	return warns
}

// unionPaths is union's exact-string counterpart for deny_paths: union's case-folding would let a
// member's re-typed rule silently displace the ceiling's spelling, weakening it. Dedupe by exact byte string only.
func unionPaths(a, b []string) []string {
	seen := make(map[string]bool, len(a))
	out := make([]string, 0, len(a))
	for _, lists := range [][]string{a, b} {
		for _, s := range lists {
			if !seen[s] {
				seen[s] = true
				out = append(out, s)
			}
		}
	}
	sort.Strings(out)
	return out
}

// cloneProposal takes ownership of the caller's proposal: the returned spec shares no backing array
// or pointee with it, so a later mutation on either side can never move an already-enforced ceiling.
// A shallow `out := proposed` would alias the caller's slices and *ResourceLimits.
//
// Uses slices.Clone (not append([]T(nil),...)) to preserve nil vs non-nil-empty, and types.RunPolicySpec.Clone
// isn't used since it only copies GrantSpec.Scope/WorkspaceMount.ReadOnly one level deep.
func cloneProposal(s types.RunPolicySpec) types.RunPolicySpec {
	out := s
	out.AllowedDomains = slices.Clone(s.AllowedDomains)
	out.DeniedDomains = slices.Clone(s.DeniedDomains)
	out.AllowedMethods = slices.Clone(s.AllowedMethods)
	out.HostRules = types.CloneHostRuleSets(s.HostRules)
	out.ToolArgRules = types.CloneToolArgRules(s.ToolArgRules)
	out.UIApps = slices.Clone(s.UIApps)
	for i := range out.UIApps {
		out.UIApps[i].Callers = slices.Clone(s.UIApps[i].Callers)
	}
	out.ToolRules = slices.Clone(s.ToolRules)
	out.WorkspaceRepos = slices.Clone(s.WorkspaceRepos)
	out.WorkspaceMounts = slices.Clone(s.WorkspaceMounts)
	for i := range out.WorkspaceMounts {
		if ro := s.WorkspaceMounts[i].ReadOnly; ro != nil {
			v := *ro
			out.WorkspaceMounts[i].ReadOnly = &v
		}
	}
	out.EligibleGrants = slices.Clone(s.EligibleGrants)
	for i := range out.EligibleGrants {
		out.EligibleGrants[i].Scope = slices.Clone(s.EligibleGrants[i].Scope)
	}
	if s.Resources != nil {
		r := *s.Resources
		out.Resources = &r
	}
	if s.LLMInspection != nil {
		li := *s.LLMInspection
		li.WorkspaceSecretNames = slices.Clone(s.LLMInspection.WorkspaceSecretNames)
		li.WorkspaceSecretValues = slices.Clone(s.LLMInspection.WorkspaceSecretValues)
		li.ClassifiedMarkers = slices.Clone(s.LLMInspection.ClassifiedMarkers)
		out.LLMInspection = &li
	}
	out.AzureDevOpsCapabilities = slices.Clone(s.AzureDevOpsCapabilities)
	out.GitHubCapabilities = slices.Clone(s.GitHubCapabilities)
	if s.HarnessInnerWalls != nil {
		w := *s.HarnessInnerWalls
		out.HarnessInnerWalls = &w
	}
	if s.Desktop != nil {
		d := *s.Desktop
		out.Desktop = &d
	}
	if s.Outage != nil {
		o := *s.Outage
		out.Outage = &o
	}
	if s.Kernel != nil {
		k := *s.Kernel
		out.Kernel = &k
	}
	if s.PushRules != nil {
		pr := *s.PushRules
		pr.DenyPaths = slices.Clone(s.PushRules.DenyPaths)
		pr.RequireReviewPaths = slices.Clone(s.PushRules.RequireReviewPaths)
		out.PushRules = &pr
	}
	return out
}

// firstUseApprovalRank ranks FirstUseMode strictness (always_deny strictest, wait_for_review loosest);
// Normalize() first so empty/garbage ranks as always_deny, its fail-closed default.
func firstUseApprovalRank(m types.FirstUseMode) int {
	switch m.Normalize() {
	case types.FirstUseAlwaysDeny:
		return 3
	case types.FirstUseDenyWithReview:
		return 2
	default: // types.FirstUseWaitForReview
		return 1
	}
}

// ClampRunConfinement raises a proposed run's confinement class to the policy floor (never lowers)
// so the composer can't emit a run that handleCreateRun would 422 for advertising a weaker class
// than its own inline_policy floor (invariant 5); empty/unknown ranks 0 and is also raised.
// WarnResourcesCapped is shared with dispatch's own ephemeral-disk clamp (runs_dispatch_ceiling.go)
// so the same fact about the same number isn't hand-typed twice and drift apart.
const WarnResourcesCapped = "resources capped to operator maximum"

// CapDiskMiB bounds a non-zero ephemeral-disk size by one operator ceiling; 0 on either side means
// "no bound". Shared by Clamp (preview) and api.ephemeralDiskFor (dispatch) so both ceilings agree —
// previously each applied a different ceiling (profile vs org), so a 100000 MiB policy under a 4096
// MiB org max previewed 100000 but ran on 4096; pinned by TestPreflightAndDispatchAgreeOnEphemeralDisk.
// A zero disk stays zero: a ceiling bounds a request, it never invents one.
func CapDiskMiB(disk, ceil int) int {
	if disk > 0 && ceil > 0 && ceil < disk {
		return ceil
	}
	return disk
}

// MemberDefault is a governed member's size before anything asks for one: the deployment's own
// default size (its default policy's, else the platform's; a zero field of deployment is
// sizing.EffectiveLimits'), lowered per field to the ceiling's own size where it sets one. It is the
// untouched size runnerpool.MemberCap starts from when no admin-authored policy names one, so the
// member cap is never raised past a ceiling below the default (a resolved ceiling carries the
// deployment's own size where its profile sets none).
func MemberDefault(deployment types.ResourceLimits, ceiling *types.ResourceLimits) types.ResourceLimits {
	eff := sizing.EffectiveLimits()
	out := types.ResourceLimits{CPUMillis: cmp.Or(deployment.CPUMillis, int(eff.CPUMillis)), MemoryMiB: cmp.Or(deployment.MemoryMiB, int(eff.MemoryMiB))}
	if ceiling != nil {
		if ceiling.CPUMillis > 0 {
			out.CPUMillis = min(out.CPUMillis, ceiling.CPUMillis)
		}
		if ceiling.MemoryMiB > 0 {
			out.MemoryMiB = min(out.MemoryMiB, ceiling.MemoryMiB)
		}
	}
	return out
}

// CapResources bounds a run's CPU and memory by the profile's maximums and reports whether it
// changed anything. It is the resource-only half of Clamp, for the member launch that carries no
// policy (its spec is the profile's own ceiling, which Clamp must not process because it drops
// workspace mounts), and dispatch's re-assertion of the same bound. Each maximum is the member cap
// with no ceiling size (runnerpool.MemberCap): the maximum, never below floor, the member default
// (MemberDefault), so it never cuts what preflight said a run gets (#1949); a zero floor field leaves
// the maximum as it is. A zero field of r is the platform default (sizing.EffectiveLimits), the size
// the runner gives it. Returns a FRESH block, never an in-place write, so one shared spec cannot
// re-size every later run that reads it.
func CapResources(r *types.ResourceLimits, limits types.GovernanceLimits, floor types.ResourceLimits) (*types.ResourceLimits, bool) {
	if limits.MaxCPUMillis <= 0 && limits.MaxMemoryMiB <= 0 {
		return r, false
	}
	var out types.ResourceLimits
	if r != nil {
		out = *r
	}
	eff := sizing.EffectiveLimits()
	bound := func(field *int, profileMax, floor, def int) {
		if c := runnerpool.MemberCap(0, profileMax, floor); profileMax > 0 && cmp.Or(*field, def) > c {
			*field = c
		}
	}
	bound(&out.CPUMillis, limits.MaxCPUMillis, floor.CPUMillis, int(eff.CPUMillis))
	bound(&out.MemoryMiB, limits.MaxMemoryMiB, floor.MemoryMiB, int(eff.MemoryMiB))
	if r == nil {
		// No block is the platform default; it is cut only where a maximum sits below that default.
		if out == (types.ResourceLimits{}) {
			return nil, false
		}
		return &out, true
	}
	if out.CPUMillis == r.CPUMillis && out.MemoryMiB == r.MemoryMiB {
		return r, false
	}
	return &out, true
}

func ClampRunConfinement(runClass string, floor types.ConfinementClass) (string, string) {
	if fr := confinementRank(floor); fr > 0 && confinementRank(types.ConfinementClass(runClass)) < fr {
		return string(floor), fmt.Sprintf("run confinement raised from %q to policy floor %q", runClass, floor)
	}
	return runClass, ""
}

// normalizeClampTTL resolves a TTL to actual mint seconds: 0 and negative both mean "broker maximum",
// matching GrantWithin (the write-time comparator) so the two sides stay comparable — testing `==0`
// alone would let ttl_seconds=-1 pass a 300s ceiling that the write-time comparator refuses.
func normalizeClampTTL(ttl int) int {
	if ttl <= 0 || ttl > maxGrantTTLSeconds {
		return maxGrantTTLSeconds
	}
	return ttl
}

// CeilingGrantsCovering returns the ceiling grants whose identity covers g (same kind, and for a
// stored-secret kind the same host/secret/known_hosts pairing) — exported so api's write-time
// comparator selects from the same set the runtime clamp bounds against, one definition not two.
// Identity only, never bounds: an undecodable proposal scope is covered by nothing (fail closed).
func CeilingGrantsCovering(g types.GrantSpec, ceiling []types.GrantSpec) []types.GrantSpec {
	want, covered, ok := grantPairingOf(g)
	var out []types.GrantSpec
	for _, cg := range ceiling {
		if cg.Kind != g.Kind {
			continue
		}
		if !covered {
			out = append(out, cg)
			continue
		}
		if !ok {
			continue
		}
		got, cgCovered, cgOK := grantPairingOf(cg)
		if cgCovered && cgOK && samePairing(got, want) {
			out = append(out, cg)
		}
	}
	return out
}

// grantDominatedBy reports whether ceiling grant cg bounds g on every axis a clamp can narrow, the
// same questions GrantWithin asks — if one dominates, the clamp returns g unchanged.
func grantDominatedBy(g, cg types.GrantSpec) bool {
	if cg.RequiresApproval && !g.RequiresApproval {
		return false
	}
	if normalizeClampTTL(g.TTLSeconds) > normalizeClampTTL(cg.TTLSeconds) {
		return false
	}
	if g.Kind == types.GrantGitHubToken && GitHubScopeWithin(g.Scope, cg.Scope) != nil {
		return false
	}
	if g.Kind == types.GrantGitPAT && PATScopeWithin(g.Scope, cg.Scope) != nil {
		return false
	}
	return true
}

// clampGrants narrows each proposed grant to the bound of the ceiling grant(s) that cover it, and
// drops any whose kind the ceiling doesn't carry.
//
// Selects covering grants by identity (CeilingGrantsCovering), never a kind-keyed map — the original
// defect let the LAST same-kind entry supply approval/TTL for a proposal naming the FIRST one's
// pairing. If one covering grant dominates on every remaining axis, bound against that one alone
// (matching the write-time comparator, so an already-permitted proposal passes through unchanged);
// otherwise meet across all candidates (min TTL, approval forced on if any requires it, github scope
// intersected) — order-independent, narrow-only.
//
// A proposal whose pairing no ceiling entry names falls back to the meet of every same-kind entry and
// is still kept — the pairing gate is filterUserGrants' job; the write-time comparator refuses such a
// grant outright, the one deliberate asymmetry between the two.
func clampGrants(grants []types.GrantSpec, ceiling types.RunPolicySpec, warns *[]string) []types.GrantSpec {
	if len(grants) == 0 {
		return grants
	}
	var out []types.GrantSpec
	for _, g := range grants {
		bounds := CeilingGrantsCovering(g, ceiling.EligibleGrants)
		if len(bounds) == 0 {
			bounds = ceilingGrantsBounding(g, ceiling.EligibleGrants)
		} else if i := slices.IndexFunc(bounds, func(cg types.GrantSpec) bool { return grantDominatedBy(g, cg) }); i >= 0 {
			// The comparator accepts g against this grant, so bounding here is a no-op (barring an unset TTL);
			// which dominating grant is picked can't matter since domination means g is already inside all of them.
			bounds = bounds[i : i+1]
		}
		if len(bounds) == 0 {
			*warns = append(*warns, fmt.Sprintf("dropped grant %q: not in operator's eligible grants", g.Kind))
			continue
		}
		// GitHub: intersect repos+permissions down to every bounding ceiling grant (sequential intersection
		// as meet); warnings deduped since the same removal seen against several entries is one fact.
		if g.Kind == types.GrantGitHubToken {
			var scopeWarns []string
			for _, cg := range bounds {
				g.Scope = clampGitHubScope(g.Scope, cg.Scope, &scopeWarns)
			}
			*warns = append(*warns, dedupeStrings(scopeWarns)...)
		}
		// git_pat: the same meet over repos/access/api/forge. An empty repos intersection drops the grant;
		// it is never kept as an unnarrowed one.
		if g.Kind == types.GrantGitPAT {
			var scopeWarns []string
			scope, keep := PATScopeMeet(g.Scope, grantScopes(bounds), &scopeWarns)
			*warns = append(*warns, dedupeStrings(scopeWarns)...)
			if !keep {
				continue
			}
			g.Scope = scope
		}
		// TTL cap: the strictest bound; a ceiling TTL <=0 bounds nothing, leaving the broker maximum.
		max := maxGrantTTLSeconds
		for _, cg := range bounds {
			if cg.TTLSeconds > 0 && cg.TTLSeconds < max {
				max = cg.TTLSeconds
			}
		}
		if g.TTLSeconds <= 0 || g.TTLSeconds > max {
			if g.TTLSeconds > max {
				*warns = append(*warns, fmt.Sprintf("grant %q TTL capped to %ds", g.Kind, max))
			}
			g.TTLSeconds = max
		}
		// Approval only tightens: if any bounding ceiling grant requires it, force it on.
		if !g.RequiresApproval && slices.ContainsFunc(bounds,
			func(cg types.GrantSpec) bool { return cg.RequiresApproval }) {
			*warns = append(*warns, fmt.Sprintf("grant %q forced to require approval (operator policy)", g.Kind))
			g.RequiresApproval = true
		}
		// owner_only tightens the same way: a proposal can't drop a flag the operator set.
		if !g.OwnerOnly && slices.ContainsFunc(bounds, func(cg types.GrantSpec) bool { return cg.OwnerOnly }) {
			g.OwnerOnly = true
		}
		out = append(out, g)
	}
	return out
}

// grantScopes lists each grant's scope, in order.
func grantScopes(grants []types.GrantSpec) []json.RawMessage {
	out := make([]json.RawMessage, len(grants))
	for i, g := range grants {
		out[i] = g.Scope
	}
	return out
}

// dedupeStrings keeps the first occurrence of each value, preserving order.
func dedupeStrings(in []string) []string {
	if len(in) < 2 {
		return in
	}
	seen := make(map[string]bool, len(in))
	out := in[:0:0]
	for _, v := range in {
		if seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	return out
}

// clampGitHubScope intersects a proposed github scope's repos+permissions down to the ceiling's:
// permissions never raised above the ceiling's, repos absent from the ceiling dropped.
func clampGitHubScope(proposed, ceiling json.RawMessage, warns *[]string) json.RawMessage {
	type ghScope struct {
		Repos       []string          `json:"repos"`
		Permissions map[string]string `json:"permissions"`
	}
	var p, c ghScope
	_ = json.Unmarshal(proposed, &p)
	if len(ceiling) > 0 {
		_ = json.Unmarshal(ceiling, &c)
	}
	// SECURITY (RBAC-bypass): an empty ceiling repo list is deny-all, not "any repo". A hand-authored
	// inline_policy has no grounding step, so skipping this intersection under the shipped default.json
	// ceiling ("repos": []) would let a member's arbitrary repo list survive verbatim.
	allowed := toSet(c.Repos)
	kept, dropped := partition(p.Repos, func(r string) bool { return allowed[strings.ToLower(strings.TrimSpace(r))] })
	if len(dropped) > 0 {
		*warns = append(*warns, fmt.Sprintf("github grant: dropped %d repo(s) outside operator scope", len(dropped)))
	}
	p.Repos = kept
	// Deny-by-default (M6): an absent/empty ceiling permission map grants none; every proposed permission is dropped, never raised.
	for perm, lvl := range p.Permissions {
		cl, ok := c.Permissions[perm]
		if !ok {
			*warns = append(*warns, fmt.Sprintf("github grant: dropped permission %q (not in operator policy)", perm))
			delete(p.Permissions, perm)
			continue
		}
		if permRank(lvl) > permRank(cl) {
			*warns = append(*warns, fmt.Sprintf("github grant: permission %q clamped %s→%s", perm, lvl, cl))
			p.Permissions[perm] = cl
		}
	}
	b, err := json.Marshal(p)
	if err != nil {
		return proposed
	}
	return b
}

// GitHubScopeWithin reports whether a proposed github_token scope stays inside a ceiling's, by the
// same rules clampGitHubScope enforces (ceiling repo list is an allowlist, empty = deny-all; an
// absent permission is ungrantable; a present one bounds the level by permRank) — one shared copy so
// accept-here can't drift from widen-there.
//
// Differs in one way: an undecodable scope is an error here, not empty, since a comparator reading
// "no constraint" would fail open (the clamp instead intersects toward empty, fail-closed).
func GitHubScopeWithin(proposed, ceiling json.RawMessage) error {
	type ghScope struct {
		Repos       []string          `json:"repos"`
		Permissions map[string]string `json:"permissions"`
	}
	var p, c ghScope
	if len(proposed) > 0 {
		if err := json.Unmarshal(proposed, &p); err != nil {
			return fmt.Errorf("github scope is not decodable: %w", err)
		}
	}
	if len(ceiling) > 0 {
		if err := json.Unmarshal(ceiling, &c); err != nil {
			return fmt.Errorf("the deployment ceiling's github scope is not decodable: %w", err)
		}
	}
	allowed := toSet(c.Repos)
	for _, r := range p.Repos {
		if !allowed[strings.ToLower(strings.TrimSpace(r))] {
			return fmt.Errorf("github repo %q is outside the deployment ceiling's repo scope", r)
		}
	}
	for perm, lvl := range p.Permissions {
		cl, ok := c.Permissions[perm]
		if !ok {
			return fmt.Errorf("github permission %q is not in the deployment ceiling's permissions", perm)
		}
		if permRank(lvl) > permRank(cl) {
			return fmt.Errorf("github permission %q at %q is above the deployment ceiling's %q", perm, lvl, cl)
		}
	}
	return nil
}

func permRank(level string) int {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "admin":
		return 3
	case "write":
		return 2
	case "read":
		return 1
	default:
		return 0
	}
}

func toSet(xs []string) map[string]bool {
	m := make(map[string]bool, len(xs))
	for _, x := range xs {
		m[strings.ToLower(strings.TrimSpace(x))] = true
	}
	return m
}

func partition(xs []string, keep func(string) bool) (kept, dropped []string) {
	for _, x := range xs {
		if keep(x) {
			kept = append(kept, x)
		} else {
			dropped = append(dropped, x)
		}
	}
	return kept, dropped
}

func union(a, b []string) []string {
	seen := toSet(a)
	out := append([]string(nil), a...)
	for _, x := range b {
		if !seen[strings.ToLower(strings.TrimSpace(x))] {
			out = append(out, x)
			seen[strings.ToLower(strings.TrimSpace(x))] = true
		}
	}
	sort.Strings(out)
	return out
}

// clampMethods bounds allowed_methods by a ceiling that names some. Empty means "all" here (unlike
// AllowedDomains' default-deny), and the proxy drops a blank entry, so whenever nothing it would read
// is left (no proposal, a proposal sharing no method with the ceiling, or only blank entries) the
// result is the ceiling's own list, never one that allows any method.
func clampMethods(out *types.RunPolicySpec, ceiling types.RunPolicySpec, warns []string) []string {
	if len(ceiling.AllowedMethods) == 0 {
		return warns
	}
	allowed := toSet(ceiling.AllowedMethods)
	kept, dropped := partition(out.AllowedMethods, func(m string) bool { return allowed[strings.ToLower(strings.TrimSpace(m))] })
	if len(dropped) > 0 {
		warns = append(warns, fmt.Sprintf("dropped %d method(s) not in operator allowlist: %s", len(dropped), strings.Join(dropped, ",")))
		out.AllowedMethods = kept
	}
	if len(normMethods(out.AllowedMethods)) == 0 {
		warns = append(warns, fmt.Sprintf("allowed_methods restricted to operator's: %s", strings.Join(ceiling.AllowedMethods, ",")))
		out.AllowedMethods = append([]string(nil), ceiling.AllowedMethods...)
	}
	return warns
}

// clampOperatorSwitches forces off boolean controls only an operator may widen: allow-all egress and
// git_push_any_branch. Without this a member could disable push confinement by posting the field. It
// also keeps refuse_ip_literals on where the ceiling sets it.
// Split out of Clamp to keep its branch count under the gocyclo gate.
func clampOperatorSwitches(out *types.RunPolicySpec, ceiling types.RunPolicySpec, warns []string) []string {
	if out.AllowAllEgress && !ceiling.AllowAllEgress {
		warns = append(warns, "allow_all_egress disabled: operator policy does not permit allow-all egress")
		out.AllowAllEgress = false
	}
	// refuse_ip_literals: a ceiling that sets it keeps it on; a proposal may set it itself.
	out.RefuseIPLiterals = out.RefuseIPLiterals || ceiling.RefuseIPLiterals
	if out.GitPushAnyBranch && !ceiling.GitPushAnyBranch {
		warns = append(warns, "git_push_any_branch disabled: operator policy keeps push branch-namespace confinement on")
		out.GitPushAnyBranch = false
	}
	return warns
}

// toolStrictness is types.ToolEffectStrictness, the one order every layer ranks tool effects by:
// allow < hold < approve_each < deny, an effect it does not know ranked with deny.
func toolStrictness(e types.ToolEffect) int { return types.ToolEffectStrictness(e) }

// ceilingToolEffect mirrors proxy.Policy.ToolEffectFor's lookup order (exact rule, else "*" default,
// else hold) so the clamp and enforcement agree.
func ceilingToolEffect(ceiling types.RunPolicySpec, tool string) types.ToolEffect {
	def := types.ToolHold
	for _, r := range ceiling.ToolRules {
		if r.Tool == tool {
			return r.Effect
		}
		if r.Tool == "*" {
			def = r.Effect
		}
	}
	return def
}

// clampToolRules keeps a member's inline tool_rules from widening the operator's: per tool the
// stricter effect wins, and the ceiling's own rules carry into the result so a tool the operator
// denies stays denied when the proposal is silent. Without this a member could post
// `{"tool":"*","effect":"allow"}` and turn a supervised run autonomous.
func clampToolRules(out *types.RunPolicySpec, ceiling types.RunPolicySpec, warns []string) []string {
	if len(out.ToolRules) == 0 {
		if len(ceiling.ToolRules) > 0 {
			out.ToolRules = append([]types.ToolRule(nil), ceiling.ToolRules...)
		}
		return warns
	}
	kept := make([]types.ToolRule, 0, len(out.ToolRules))
	seen := map[string]bool{}
	for _, r := range out.ToolRules {
		if floor := ceilingToolEffect(ceiling, r.Tool); toolStrictness(r.Effect) < toolStrictness(floor) {
			warns = append(warns, fmt.Sprintf("tool_rules: %q raised from %s to the operator's %s", r.Tool, r.Effect, floor))
			r.Effect = floor
		}
		kept = append(kept, r)
		seen[r.Tool] = true
	}
	for _, r := range ceiling.ToolRules {
		if !seen[r.Tool] {
			kept = append(kept, r)
		}
	}
	out.ToolRules = kept
	return warns
}

// clampInnerWalls holds a proposal to every axis of harness_inner_walls the ceiling chooses: the
// ceiling's choice stands, and a proposal's different one is replaced and said. An axis the ceiling
// leaves unset keeps the proposal's, which the create door refuses wherever it would loosen the run.
func clampInnerWalls(out *types.RunPolicySpec, ceiling types.RunPolicySpec, warns []string) []string {
	c := ceiling.HarnessInnerWalls
	if c == nil {
		return warns
	}
	var p types.HarnessInnerWalls
	if out.HarnessInnerWalls != nil {
		p = *out.HarnessInnerWalls
	}
	p.SandboxMode, warns = clampInnerWall("harness_inner_walls.sandbox_mode", p.SandboxMode, c.SandboxMode, warns)
	p.Approvals, warns = clampInnerWall("harness_inner_walls.approvals", p.Approvals, c.Approvals, warns)
	if p != (types.HarnessInnerWalls{}) {
		out.HarnessInnerWalls = &p
	}
	return warns
}

// clampDesktop blocks every desktop direction the ceiling blocks, its defaults included: a member may
// block more, never open what the operator keeps shut. A proposal already within is left as written.
// A proposal that sets no desktop takes a copy of the ceiling's, so it gets what the ceiling gives and
// not the platform default; that asks for nothing narrower than the ceiling, so it is not warned.
func clampDesktop(out *types.RunPolicySpec, ceiling types.RunPolicySpec, warns []string) []string {
	if out.Desktop == nil && ceiling.Desktop != nil {
		d := *ceiling.Desktop
		out.Desktop = &d
		return warns
	}
	if leqDesktop(out.Desktop, ceiling.Desktop) {
		return warns
	}
	m := out.Desktop.Meet(ceiling.Desktop)
	out.Desktop = &m
	return append(warns, "desktop narrowed: operator policy is stricter (review or blocked) on a direction the proposal allowed")
}

// clampOutage meets a proposal's outage terms with the ceiling's: never a longer allowance, and strict and "end" kept
// where the operator sets them. A proposal already within is left as written; one that sets none takes a copy of the
// ceiling's, which asks for nothing looser, so it is not warned.
func clampOutage(out *types.RunPolicySpec, ceiling types.RunPolicySpec, warns []string) []string {
	if ceiling.Outage == nil || leqOutage(out.Outage, ceiling.Outage) {
		return warns
	}
	if out.Outage == nil {
		o := *ceiling.Outage
		out.Outage = &o
		return warns
	}
	m := out.Outage.Meet(ceiling.Outage)
	out.Outage = &m
	return append(warns, "outage terms narrowed: operator policy sets a shorter allowance, strict, or ends unattended runs")
}

// clampRecording raises a proposal's recording level, and its output to recording-only, to the ceiling's: a
// ceiling's is a minimum, so a policy under it may record more, never less. An unset proposal takes the ceiling's.
func clampRecording(out *types.RunPolicySpec, ceiling types.RunPolicySpec, warns []string) []string {
	raised := out.Recording.AtLeast(ceiling.Recording)
	if raised != out.Recording && out.Recording != "" {
		warns = append(warns, fmt.Sprintf("recording raised from %q to operator minimum %q", out.Recording, raised))
	}
	out.Recording = raised
	if o := out.RecordingOutput.AtLeast(ceiling.RecordingOutput); o != out.RecordingOutput && out.RecordingOutput != "" {
		warns = append(warns, fmt.Sprintf("recording_output raised from %q to operator minimum %q", out.RecordingOutput, o))
	}
	out.RecordingOutput = out.RecordingOutput.AtLeast(ceiling.RecordingOutput)
	return warns
}

// clampKernel turns kernel.enforce on where the ceiling has it: "on" only narrows, so a policy under it may ask
// for it and never drop it.
func clampKernel(out *types.RunPolicySpec, ceiling types.RunPolicySpec, warns []string) []string {
	if !ceiling.Kernel.EnforceOn() || out.Kernel.EnforceOn() {
		return warns
	}
	if out.Kernel != nil && out.Kernel.Enforce == types.KernelEnforceOff {
		warns = append(warns, `kernel.enforce raised from "off" to operator minimum "on"`)
	}
	out.Kernel = &types.KernelControls{Enforce: types.KernelEnforceOn}
	return warns
}

func clampInnerWall(field, proposed, ceiling string, warns []string) (string, []string) {
	if ceiling == "" || proposed == ceiling {
		return proposed, warns
	}
	if proposed != "" {
		warns = append(warns, fmt.Sprintf("%s set to %q: operator policy chooses it", field, ceiling))
	}
	return ceiling, warns
}

// clampDataOut raises data_out to the ceiling's rule. A blocked result denies every push, a member's own
// blocked included (which no limit follows).
func clampDataOut(out *types.RunPolicySpec, ceiling types.RunPolicySpec, warns []string) []string {
	if r := types.StricterTransfer(out.DataOut.DataOut(), ceiling.DataOut.DataOut()); r != out.DataOut.DataOut() {
		warns = append(warns, fmt.Sprintf("data_out raised from %q to the ceiling's %q", out.DataOut.DataOut(), r))
		out.DataOut = r
	}
	if out.DataOut.DataOut() == types.TransferBlocked {
		out.PushRules = pushDenyAll(out.PushRules)
	}
	return warns
}
