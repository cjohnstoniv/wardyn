// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package composer

import (
	"bytes"
	"cmp"
	"encoding/json"
	"slices"
	"strconv"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/adoscope"
	"github.com/cjohnstoniv/wardyn/internal/ghscope"
	"github.com/cjohnstoniv/wardyn/internal/runner/sizing"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// meetPosture composes every ceiling field that is not network reach or push
// content: the confinement floor, grants, lifecycle, what is mounted, what the
// tools may do, and the sandbox size.
func (m *meeter) meetPosture(o types.CeilingOverlay) {
	c := &m.out.Ceiling
	if o.MinConfinementClass != nil {
		m.meetConfinement(*o.MinConfinementClass)
	}
	if o.EligibleGrants != nil {
		// The overlay's grants pass through: re-intersecting them against the
		// resolved base is the resolver's job, step by step, with the one grant
		// comparator (composer cannot see which base a chain step resolved).
		c.EligibleGrants = cloneProposal(types.RunPolicySpec{EligibleGrants: *o.EligibleGrants}).EligibleGrants
	}
	if o.AutoStopAfterSec != nil {
		b, v := c.AutoStopAfterSec, *o.AutoStopAfterSec
		if looser(v, b) {
			m.widen("auto_stop_after_sec", "%d does not stop an idle sandbox as soon as the base's %d", v, b)
		}
		c.AutoStopAfterSec = autoStopMeet(b, v)
	}
	if o.WorkspaceMounts != nil {
		c.WorkspaceMounts = m.meetMounts(c.WorkspaceMounts, *o.WorkspaceMounts)
	}
	if o.WorkspaceRepos != nil {
		c.WorkspaceRepos = m.meetRepos(c.WorkspaceRepos, *o.WorkspaceRepos)
	}
	if o.LLMInspection != nil {
		m.meetLLM(o.LLMInspection)
	}
	if o.UIApps != nil {
		c.UIApps = m.meetUIApps(c.UIApps, *o.UIApps)
	}
	if o.Resources != nil {
		m.meetResources(o.Resources)
	}
	if o.ToolRules != nil {
		c.ToolRules = m.meetToolRules(c.ToolRules, *o.ToolRules)
	}
	if o.GitPushAnyBranch != nil {
		if *o.GitPushAnyBranch && !c.GitPushAnyBranch {
			m.widen("git_push_any_branch", "the base keeps push branch-namespace confinement on, and an overlay can only turn it on")
		}
		c.GitPushAnyBranch = c.GitPushAnyBranch && *o.GitPushAnyBranch
	}
	if o.AzureDevOpsCapabilities != nil {
		if both, ok := m.meetCapabilities("azure_devops_capabilities", capStrings(adoscope.ExpandPR(c.AzureDevOpsCapabilities)), capStrings(adoscope.ExpandPR(*o.AzureDevOpsCapabilities))); ok {
			c.AzureDevOpsCapabilities = toCaps[adoscope.Capability](both)
		}
	}
	if o.HarnessInnerWalls != nil {
		m.meetInnerWalls(*o.HarnessInnerWalls)
	}
	m.meetNarrowOnly(o)
	m.meetDataOut(o.DataOut)
	m.meetLocalFolders(o.LocalFolders)
	if o.GitHubCapabilities != nil {
		if both, ok := m.meetCapabilities("github_capabilities", capStrings(ghscope.ExpandPR(c.GitHubCapabilities)), capStrings(ghscope.ExpandPR(*o.GitHubCapabilities))); ok {
			c.GitHubCapabilities = toCaps[ghscope.Capability](both)
		}
	}
}

// meetNarrowOnly composes the desktop, outage, recording and kernel fields,
// each of which an overlay may only tighten, in that order.
func (m *meeter) meetNarrowOnly(o types.CeilingOverlay) {
	c := &m.out.Ceiling
	if o.Desktop != nil {
		if !leqDesktop(o.Desktop, c.Desktop) {
			m.widen("desktop", "the base blocks a desktop direction, and an overlay can only block more")
		}
		d := c.Desktop.Meet(o.Desktop)
		c.Desktop = &d
	}
	if o.Outage != nil {
		if !leqOutage(o.Outage, c.Outage) {
			m.widen("outage", "the overlay's outage terms are looser than the base's")
		}
		t := c.Outage.Meet(o.Outage)
		c.Outage = &t
	}
	if o.Recording != nil {
		// A level is a minimum: the overlay may record more than the base, and less is a widening.
		if o.Recording.Rank() < c.Recording.Rank() {
			m.widen("recording", "the base records at %q, and an overlay may only record more", c.Recording)
		}
		c.Recording = c.Recording.AtLeast(*o.Recording)
	}
	if o.RecordingOutput != nil {
		// recording-only only narrows: an overlay that streams under a base that does not is a widening.
		if c.RecordingOutput == types.RecordingOutputOnly && *o.RecordingOutput != types.RecordingOutputOnly {
			m.widen("recording_output", "the base keeps the output in the recording only, and an overlay may not stream it")
		}
		c.RecordingOutput = c.RecordingOutput.AtLeast(*o.RecordingOutput)
	}
	if o.Kernel != nil {
		// "on" only narrows: either layer asking for it keeps it, and an overlay that does not is looser than a base that does.
		if c.Kernel.EnforceOn() && o.Kernel.Enforce != types.KernelEnforceOn {
			m.widen("kernel", "the base enforces in the kernel, and an overlay can only turn that on")
		}
		if c.Kernel.EnforceOn() || o.Kernel.Enforce == types.KernelEnforceOn {
			c.Kernel = &types.KernelControls{Enforce: types.KernelEnforceOn}
		}
	}
}

func (m *meeter) meetConfinement(v types.ConfinementClass) {
	c := &m.out.Ceiling
	switch br, vr := confinementRank(c.MinConfinementClass), confinementRank(v); {
	case vr > br:
		c.MinConfinementClass = types.ConfinementClass(strings.ToUpper(strings.TrimSpace(string(v))))
	case vr < br:
		m.widen("min_confinement_class", "%q is below the base's %q", v, c.MinConfinementClass)
	}
}

// autoStopMeet is the smaller positive of two auto-stop bounds. A value <= 0
// reaps nothing, so two of them stay unbounded, and the smaller spelling wins
// so the result does not depend on which side said it.
func autoStopMeet(a, b int) int {
	if a <= 0 && b <= 0 {
		return min(a, b)
	}
	return tightest(a, b)
}

type mountKey struct{ source, target string }

// meetMounts keeps the (source, target) pairs both sides name, read-only if
// either side is.
func (m *meeter) meetMounts(base, ov []types.WorkspaceMount) []types.WorkspaceMount {
	var out []types.WorkspaceMount
	seen := map[mountKey]bool{}
	for _, o := range ov {
		k := mountKey{o.Source, o.Target}
		i := slices.IndexFunc(base, func(b types.WorkspaceMount) bool { return mountKey{b.Source, b.Target} == k })
		switch {
		case i < 0:
			m.widen("workspace_mounts", "%s is not a mount of the base", o.Target) // the target only: a host path is the super admin's to read
			continue
		case base[i].ReadOnlyOrDefault() && !o.ReadOnlyOrDefault():
			m.widen("workspace_mounts", "%s is read-only in the base", o.Target)
		}
		if seen[k] {
			continue
		}
		seen[k] = true
		ro := base[i].ReadOnlyOrDefault() || o.ReadOnlyOrDefault()
		out = append(out, types.WorkspaceMount{Source: o.Source, Target: o.Target, ReadOnly: &ro})
	}
	slices.SortFunc(out, func(a, b types.WorkspaceMount) int {
		return strings.Compare(a.Source+"\x00"+a.Target, b.Source+"\x00"+b.Target)
	})
	return out
}

// meetRepos keeps the repos both sides name, by identity (repo, target, ref).
func (m *meeter) meetRepos(base, ov []types.WorkspaceRepo) []types.WorkspaceRepo {
	var out []types.WorkspaceRepo
	for _, o := range ov {
		if !slices.Contains(base, o) {
			m.widen("workspace_repos", "%s is not a repo of the base", o.Repo)
			continue
		}
		if !slices.Contains(out, o) {
			out = append(out, o)
		}
	}
	slices.SortFunc(out, func(a, b types.WorkspaceRepo) int {
		return strings.Compare(a.Repo+"\x00"+a.Target+"\x00"+a.Ref, b.Repo+"\x00"+b.Target+"\x00"+b.Ref)
	})
	return out
}

// meetLLM takes whichever side names an inspection, and refuses two that
// differ: neither is stricter than the other in any order a meet can state.
func (m *meeter) meetLLM(o *types.LLMInspectionSpec) {
	c := &m.out.Ceiling
	cp := cloneProposal(types.RunPolicySpec{LLMInspection: o}).LLMInspection
	if c.LLMInspection == nil {
		c.LLMInspection = cp
		return
	}
	if !sameJSON(c.LLMInspection, cp) {
		m.fail(ReasonOverlayInvalid, "llm_inspection", "the overlay's inspection differs from the base's; set it on one side only")
	}
}

func sameJSON(a, b any) bool {
	x, errA := json.Marshal(a)
	y, errB := json.Marshal(b)
	return errA == nil && errB == nil && bytes.Equal(x, y)
}

// meetUIApps keeps the (name, port, path) apps both sides name, the same
// identity Leq compares. A base without any stays without any. A kept app is inbound only if both sides
// make it inbound, and its callers are the ones both sides name; an overlay that makes an app inbound, or
// names a caller, beyond its base widens (refused at write, narrowed with a warning at resolve). A
// kept app is a desktop when either side declares it one (meetUIAppKind); an overlay app of any other kind widens.
//
// An empty list is no opinion to Clamp, so it can never be the result over a base that names apps. An
// overlay that sets ui_apps empty there means "no UI apps": the base's list is kept and the composed
// limits deny UI apps (deny_ui_apps), which only narrows. A non-empty overlay sharing no app with
// the base has no representable result, as a disjoint allowed_methods pair has none, and is refused.
func (m *meeter) meetUIApps(base, ov []types.UIApp) []types.UIApp {
	if len(ov) == 0 && len(base) > 0 {
		m.out.Limits.DenyUIApps = true
		return base
	}
	var out []types.UIApp
	for _, o := range ov {
		if o.Kind != "" && o.Kind != types.UIAppKindDesktop {
			m.widen("ui_apps", "%s:%d: invalid kind %q (want %q or none)", o.Name, o.Port, o.Kind, types.UIAppKindDesktop)
		}
		i := slices.IndexFunc(base, func(b types.UIApp) bool { return b.Name == o.Name && b.Port == o.Port })
		if i < 0 {
			m.widen("ui_apps", "%s:%d is not a UI app of the base", o.Name, o.Port)
			continue
		}
		if base[i].PathOrRoot() != o.PathOrRoot() {
			m.widen("ui_apps", "%s:%d serves %s in the base, not %s", o.Name, o.Port, base[i].PathOrRoot(), o.PathOrRoot())
			continue
		}
		app := types.UIApp{Name: o.Name, Port: o.Port, Path: base[i].Path, Inbound: base[i].Inbound && o.Inbound, Kind: meetUIAppKind(base[i], o)}
		if o.Inbound && !base[i].Inbound {
			m.widen("ui_apps", "%s:%d is not inbound in the base", o.Name, o.Port)
		}
		if extra := slices.DeleteFunc(slices.Clone(o.Callers), func(x string) bool { return slices.Contains(base[i].Callers, x) }); app.Inbound && len(extra) > 0 {
			m.widen("ui_apps", "%s:%d: the base does not let %s call it", o.Name, o.Port, trimJoin(extra))
		}
		if app.Inbound {
			app.Callers = slices.DeleteFunc(slices.Clone(o.Callers), func(x string) bool { return !slices.Contains(base[i].Callers, x) })
		}
		if !slices.ContainsFunc(out, func(x types.UIApp) bool { return x.Name == app.Name && x.Port == app.Port }) {
			out = append(out, app)
		}
	}
	slices.SortFunc(out, func(a, b types.UIApp) int {
		return cmp.Or(strings.Compare(a.Name, b.Name), cmp.Compare(a.Port, b.Port))
	})
	if len(base) > 0 && len(out) == 0 {
		m.fail(ReasonOverlayUnsatisfiable, "ui_apps", "none of the base's UI apps (%s) is in the overlay (%s); drop ui_apps from the overlay and set limits.deny_ui_apps", uiAppList(base), uiAppList(ov))
	}
	return out
}

// meetUIAppKind is the meet's kind for one app: the desktop kind when either side declares it, since the kind only
// adds the desktop's rules to an app (types.UIAppKindDesktop), so keeping it never widens.
func meetUIAppKind(a, b types.UIApp) string {
	if a.Kind == types.UIAppKindDesktop || b.Kind == types.UIAppKindDesktop {
		return types.UIAppKindDesktop
	}
	return ""
}

// uiAppList spells apps as name:port for a refusal.
func uiAppList(apps []types.UIApp) string {
	out := make([]string, 0, len(apps))
	for _, a := range apps {
		out = append(out, a.Name+":"+strconv.Itoa(a.Port))
	}
	return trimJoin(out)
}

// meetResources composes the sandbox size per field. A zero CPU, memory or pids
// limit means the deployment's default size, so it is replaced by that value
// before the smaller is taken; a zero disk limit is unbounded.
func (m *meeter) meetResources(o *types.ResourcesOverlay) {
	c := &m.out.Ceiling
	var r types.ResourceLimits
	if c.Resources != nil {
		r = *c.Resources
	}
	eff := sizing.EffectiveLimits()
	m.meetSize("resources.cpu_millis", &r.CPUMillis, o.CPUMillis, int(eff.CPUMillis))
	m.meetSize("resources.memory_mib", &r.MemoryMiB, o.MemoryMiB, int(eff.MemoryMiB))
	m.meetSize("resources.pids_limit", &r.PidsLimit, o.PidsLimit, int(eff.PidsLimit))
	m.meetSize("resources.disk_mib", &r.DiskMiB, o.DiskMiB, 0)
	if r == (types.ResourceLimits{}) {
		c.Resources = nil
		return
	}
	c.Resources = &r
}

// meetSize meets one size field. def is the runtime's value for an unset field
// (0 where unset means unbounded).
func (m *meeter) meetSize(field string, base *int, ov *int, def int) {
	if ov == nil {
		return
	}
	norm := func(x int) int {
		if x <= 0 {
			return def
		}
		return x
	}
	b, v := norm(*base), norm(*ov)
	if looser(v, b) {
		m.widen(field, "%d is larger than the base's %d", v, b)
	}
	*base = tightest(b, v)
}

// toolEffects reads a rule list the way the proxy compiles it: a tool maps to
// its (last) effect, and "*" is the default for an unnamed tool.
func toolEffects(rules []types.ToolRule) map[string]types.ToolEffect {
	out := make(map[string]types.ToolEffect, len(rules))
	for _, r := range rules {
		out[r.Tool] = r.Effect
	}
	return out
}

// effectFor is a rule list's effect on tool: the named rule, else the "*"
// default, else hold (the toolgate's own fallback).
func effectFor(rules map[string]types.ToolEffect, tool string) types.ToolEffect {
	if e, ok := rules[tool]; ok {
		return e
	}
	if e, ok := rules["*"]; ok {
		return e
	}
	return types.ToolHold
}

// meetToolRules takes, for every tool either side names and for the "*" default,
// the stricter effect, and spells the result out so no tool falls back to a
// default the other side would have read differently.
func (m *meeter) meetToolRules(base, ov []types.ToolRule) []types.ToolRule {
	if len(base) == 0 && len(ov) == 0 {
		return nil
	}
	b, o := toolEffects(base), toolEffects(ov)
	tools := map[string]bool{"*": true}
	for t := range b {
		tools[t] = true
	}
	for t := range o {
		tools[t] = true
	}
	var out []types.ToolRule
	for t := range tools {
		be, oe := effectFor(b, t), effectFor(o, t)
		if toolStrictness(oe) < toolStrictness(be) {
			m.widen("tool_rules", "tool %q is %s in the overlay and %s in the base", t, oe, be)
		}
		e := be
		if toolStrictness(oe) > toolStrictness(be) {
			e = oe
		}
		out = append(out, types.ToolRule{Tool: t, Effect: e})
	}
	slices.SortFunc(out, func(x, y types.ToolRule) int { return strings.Compare(x.Tool, y.Tool) })
	return out
}

// meetCapabilities intersects two capability lists (field names which) where
// empty means "the provider row's default profile", which a list cannot be
// proven within: an overlay list under an empty base is a widening and leaves
// the base as it is (ok=false). A disjoint pair has no representable result.
func (m *meeter) meetCapabilities(field string, base, want []string) (both []string, ok bool) {
	if len(base) == 0 {
		// An empty base is the provider row's default profile, which a list
		// cannot be proven within, so the base's reading is kept.
		m.widen(field, "the base carries the provider row's default profile, which a list cannot be proven within")
		return nil, false
	}
	for _, s := range want {
		if slices.Contains(base, s) {
			both = append(both, s)
		}
	}
	switch {
	case len(both) == 0:
		m.fail(ReasonOverlayUnsatisfiable, field, "no capability is in both the base (%s) and the overlay (%s)", trimJoin(base), trimJoin(want))
	case len(both) < len(want):
		m.widen(field, "the base does not carry %s", trimJoin(slicesDiff(want, both)))
	}
	return both, true
}

func capStrings[C ~string](in []C) []string {
	out := make([]string, 0, len(in))
	for _, c := range in {
		out = append(out, string(c))
	}
	slices.Sort(out)
	return slices.Compact(out)
}

func toCaps[C ~string](in []string) []C {
	out := make([]C, 0, len(in))
	for _, s := range in {
		out = append(out, C(s))
	}
	return out
}

// meetInnerWalls lays an overlay's harness_inner_walls over the base's: an axis set on one side is
// that side's, and set on both it must agree.
func (m *meeter) meetInnerWalls(o types.HarnessInnerWalls) {
	c := &m.out.Ceiling
	var b types.HarnessInnerWalls
	if c.HarnessInnerWalls != nil {
		b = *c.HarnessInnerWalls
	}
	b.SandboxMode = m.meetInnerWall("harness_inner_walls.sandbox_mode", b.SandboxMode, o.SandboxMode)
	b.Approvals = m.meetInnerWall("harness_inner_walls.approvals", b.Approvals, o.Approvals)
	if b != (types.HarnessInnerWalls{}) {
		c.HarnessInnerWalls = &b
	}
}

func (m *meeter) meetInnerWall(field, base, over string) string {
	switch {
	case over == "":
	case base == "":
		return over
	case base != over:
		m.fail(ReasonOverlayInvalid, field, "the overlay chooses %q and the base %q; set it on one side only", over, base)
	}
	return base
}

// validateOutage refuses an overlay's outage terms outside their bounds (meet.go validatePresence).
func (m *meeter) validateOutage(o *types.OutageControls) {
	if o == nil {
		return
	}
	// Every field named, so the meet guard sees each one judged.
	if err := types.ValidateOutageControls(&types.OutageControls{AllowanceMinutes: o.AllowanceMinutes, Strict: o.Strict, Unattended: o.Unattended}); err != nil {
		m.fail(ReasonOverlayInvalid, "outage", "%v", err)
	}
}
