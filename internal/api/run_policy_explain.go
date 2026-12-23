// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"net"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/hostrules"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

// The closed set of runPolicyChange.Cause values, in the order the changes are
// listed. The order is the cause table's: launch-time additions first, the
// generic cause last.
const (
	causeWorkspace     = "workspace"
	causeSourceControl = "source_control"
	causeComponent     = "component"
	causeMirror        = "mirror"
	causeModelAccess   = "model_access"
	causeGitBroker     = "git_broker"
	causeOverlay       = "overlay"
	causeUnit          = "unit"
	causeWalls         = "walls"
	causeWallPreset    = "wall_preset" // the run's wall preset; the view's wall_preset names it, or for a personal preset read by another, its scope
	causeAgentRules    = "agent_rules" // the organisation's rules for an agent the run includes; the change's agent names the harness
	causeOrgDisk       = "org_disk"
	causePoolDisk      = "pool_disk" // the console heading is policy-tab-copy.ts pool_disk
	causeRestart       = "restart"
	causeLimits        = "limits"
	causeLaunch        = "launch"
)

var causeOrder = []string{
	causeWorkspace, causeSourceControl, causeComponent, causeMirror, causeModelAccess, causeGitBroker,
	causeOverlay, causeUnit, causeWalls, causeWallPreset, causeAgentRules, causeOrgDisk, causePoolDisk, causeRestart, causeLimits, causeLaunch,
}

// The RunPolicySpec fields a change can name, as their JSON names. The list
// fields hold set entries; the rest are scalars, held as a one-entry set so the
// same diff serves both.
const (
	fieldAllowed   = "allowed_domains"
	fieldDenied    = "denied_domains"
	fieldGrants    = "eligible_grants"
	fieldMounts    = "workspace_mounts"
	fieldRepos     = "workspace_repos"
	fieldUIApps    = "ui_apps"
	fieldToolRules = "tool_rules"
	fieldADOCaps   = "azure_devops_capabilities"
	fieldGHCaps    = "github_capabilities"
	fieldMethods   = "allowed_methods"
	fieldMinCC     = "min_confinement_class"
	fieldDesktop   = "desktop"
	fieldPushRules = "push_rules"
	fieldDataOut   = "data_out"
	fieldRecording = "recording"
	fieldDisk      = "resources.disk_mib"
)

// pushRulesDenyAll is the entry of the walls' added push_rules that says every push is refused.
const pushRulesDenyAll = "deny_all"

var policyFieldOrder = []string{
	fieldAllowed, fieldDenied, "allow_all_egress", "refuse_ip_literals", "first_use_approval", "first_use_hold_seconds", "max_holds",
	fieldMethods, "host_rules", fieldMinCC, fieldDesktop, fieldGrants, "auto_stop_after_sec", fieldMounts, fieldRepos, fieldUIApps,
	"resources.cpu_millis", "resources.memory_mib", "resources.pids_limit", fieldDisk,
	fieldToolRules, "git_push_any_branch", fieldADOCaps, fieldGHCaps, fieldDataOut, fieldRecording, fieldPushRules,
}

// explainerOnlyFields are the fields the explainer lists and the fold's provenance rows do not: the fold has
// no row for them (specEntries leaves them out). Every knob the final seal narrows (sealPolicy) is a field above,
// which TestEverySealKnobIsExplained keeps true.
var explainerOnlyFields = []string{fieldDesktop, fieldDataOut, fieldRecording, fieldPushRules}

// The fields the member bound (boundUserSpec and the disk and ui_apps halves)
// can narrow: a removal or change in one of these, on a bound run, is cause
// "limits". The scalars are the two that hold a single value.
var (
	limitsFields = map[string]bool{
		fieldAllowed: true, fieldDenied: true, fieldGrants: true, fieldMinCC: true, fieldMounts: true, fieldRepos: true,
		fieldUIApps: true, fieldADOCaps: true, fieldGHCaps: true, "resources.cpu_millis": true, "resources.memory_mib": true,
		"resources.pids_limit": true, fieldDisk: true,
	}
	scalarFields = map[string]bool{
		fieldMinCC: true, "resources.cpu_millis": true, "resources.memory_mib": true,
		"resources.pids_limit": true, fieldDisk: true,
	}
)

// auditEvidence is what the run's own audit rows say about how launch changed
// its policy. Every set holds entries exactly as they were written into the
// spec, so membership is an exact match.
type auditEvidence struct {
	workspace, sourceControl, component, mirror, model, confine, profileDenied map[string]bool
	mirrorHosts                                                                map[string]bool // bare hosts of successful mirror rows
	profile                                                                    string
	profileMaxDisk                                                             int
	restart                                                                    map[string]time.Time
	restartHosts                                                               []string // restart denies in the order they were added
	clamp                                                                      []string
	bounded                                                                    bool                  // the member bound applied (policy_source.bounded)
	overlay                                                                    []string              // the keys a policy_overlay laid onto the default (policy_source.overlay)
	diskFilled                                                                 bool                  // disk_mib_filled: no policy wrote the size (soft)
	diskBasis                                                                  client.MainDriveBasis // disk_mib_basis; empty on a run that predates it
	diskDefaultSource                                                          types.LimitSource     // disk_mib_default_source, with basis default
	legacyGitBroker                                                            bool                  // no confine row exists and the run holds a github grant
	walls                                                                      *wallsSourceRecord    // what the launching person's walls narrowed (policy_source.personal_walls)
	preset                                                                     *wallsSourceRecord    // what the run's wall preset narrowed (policy_source.wall_preset)

	agentRules []agentRulesSourceRecord // what the rules of each agent the run includes narrowed (policy_source.agent_rules)
}

// explainRunPolicy attributes each difference between the policy a run started
// from (base, nil for an older run) and the one it got (resolved) to one of
// the closed causes. Evidence rows decide first, derivations second, and
// "launch" is the generic remainder. Without a base only what the evidence
// rows state can be said, limited to entries present in resolved.
func explainRunPolicy(base *types.RunPolicySpec, resolved types.RunPolicySpec, ev auditEvidence, sc types.SiteConfig, run types.AgentRun) []runPolicyChange {
	x := &explainer{ev: ev, sc: sc, resolvedDisk: diskMiB(resolved), mirrorTo: map[string]bool{}}
	for _, r := range sc.EgressRedirects {
		if e := redirectEntry(r); e != "" && slices.Contains(resolved.AllowedDomains, e) {
			x.mirrorTo[e] = true
		}
	}
	from := base
	if from == nil {
		b := x.evidenceBase(resolved)
		from = &b
	}
	old, cur := policyFieldSets(*from), policyFieldSets(resolved)
	x.derive(run, setDiff(cur[fieldAllowed], old[fieldAllowed]))

	groups := map[changeKey]*runPolicyChange{}
	put := func(field, entry string, added bool) {
		cause, profile, at := x.cause(field, entry, added)
		if field == fieldDesktop && cause != causeWalls && cause != causeWallPreset && cause != causeAgentRules {
			return // only a person's walls, the run's wall preset or an agent's rules (which meet the same wall steps) are said to narrow the desktop; any other layer's change stays unshown
		}
		k := changeKey{cause: cause, field: field, profile: profile}
		if at != nil {
			k.at = *at
		}
		c := groups[k]
		if c == nil {
			c = &runPolicyChange{Cause: cause, Field: field, Unit: profile, At: at}
			if cause == causeAgentRules {
				c.Unit, c.Agent = "", profile // the key's name is the harness, not a governance unit
			}
			groups[k] = c
		}
		if added {
			c.Added = append(c.Added, entry)
		} else {
			c.Removed = append(c.Removed, entry)
		}
	}
	for _, field := range policyFieldOrder {
		for _, e := range setDiff(cur[field], old[field]) {
			put(field, e, true)
		}
		for _, e := range setDiff(old[field], cur[field]) {
			put(field, e, false)
		}
	}

	out := make([]runPolicyChange, 0, len(groups))
	for _, c := range groups {
		out = append(out, *c)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if ca, cb := slices.Index(causeOrder, a.Cause), slices.Index(causeOrder, b.Cause); ca != cb {
			return ca < cb
		}
		if fa, fb := slices.Index(policyFieldOrder, a.Field), slices.Index(policyFieldOrder, b.Field); fa != fb {
			return fa < fb
		}
		if a.At != nil && b.At != nil && !a.At.Equal(*b.At) {
			return a.At.Before(*b.At)
		}
		if a.Agent != b.Agent { // two agents narrowing one field tie on all of the above, and the map is unordered
			return a.Agent < b.Agent
		}
		return a.Unit < b.Unit
	})
	for i := range out {
		if out[i].Cause == causeLimits {
			out[i].Detail = slices.Clone(ev.clamp) // once: the first limits change carries the sentences
			break
		}
	}
	for i := range out {
		if out[i].Field == fieldDisk {
			out[i].Detail = append(out[i].Detail, diskBasisSentence(ev.diskBasis, ev.diskDefaultSource)...)
		}
	}
	return out
}

type changeKey struct {
	cause, field, profile string
	at                    time.Time
}

type explainer struct {
	ev           auditEvidence
	sc           types.SiteConfig
	resolvedDisk int
	mirrorTo     map[string]bool // rule 3: mirror entries in the allowlist, from the site config (a tokenless mirror writes no row)
	providerHost map[string]bool // rule 9
	adoEntries   map[string]bool // rule 10
}

// evidenceBase is the base an older run is diffed against: the resolved policy
// minus every entry the evidence rows claim, so that only claimed entries show
// up as changes and the rest is silence rather than a guess.
func (x *explainer) evidenceBase(resolved types.RunPolicySpec) types.RunPolicySpec {
	b := resolved.Clone()
	claimed := func(field string, entry string) bool {
		switch field {
		case fieldAllowed:
			ev := x.ev
			return ev.workspace[entry] || ev.sourceControl[entry] || ev.component[entry] || ev.mirror[entry] || x.mirrorTo[entry] || ev.model[entry]
		default:
			_, restart := x.ev.restart[entry]
			return x.ev.confine[entry] || x.ev.profileDenied[entry] || restart || x.legacyGit(entry)
		}
	}
	b.AllowedDomains = slices.DeleteFunc(b.AllowedDomains, func(e string) bool { return claimed(fieldAllowed, e) })
	b.DeniedDomains = slices.DeleteFunc(b.DeniedDomains, func(e string) bool { return claimed(fieldDenied, e) })
	if b.Resources != nil && (x.diskOutsidePolicy() || x.profileClampedDisk()) {
		r := *b.Resources
		r.DiskMiB = 0
		b.Resources = &r
	}
	return b
}

// legacyGit is rule 12: an older run's broker-managed host, when it held a
// github grant (confineGitBrokerEgress is a no-op without one).
func (x *explainer) legacyGit(entry string) bool {
	return x.ev.legacyGitBroker && (gitBrokerManaged(entry) || slices.Contains(gitBrokerSSHHosts(), egressEntryHost(entry)))
}

// diskOutsidePolicy: the size is not one the run's policy wrote. A run recorded with a basis says
// so; an older one has only the bit that its size was filled in from the org default.
func (x *explainer) diskOutsidePolicy() bool {
	switch x.ev.diskBasis {
	case client.MainDriveBasisRequest, client.MainDriveBasisDefault:
		return true
	case "":
		return x.ev.diskFilled
	}
	return false
}

func (x *explainer) profileClampedDisk() bool {
	return x.ev.profileMaxDisk > 0 && x.resolvedDisk == x.ev.profileMaxDisk
}

// derive fills the two derivation sets from the entries launch added to the
// allowlist: the chosen model provider's key host (rule 9) and the Azure DevOps
// Entra hosts of every organisation whose <org>.visualstudio.com entry is among
// them (rule 10).
func (x *explainer) derive(run types.AgentRun, added []string) {
	x.providerHost, x.adoEntries = map[string]bool{}, map[string]bool{}
	if run.ModelProviderID != "" {
		if p, ok := modelProviderByID(x.sc.ModelProviders, run.ModelProviderID); ok {
			if lane, ok := providerKeyLaneFor(p, run.Agent); ok {
				x.providerHost[lane.host] = true
			}
		}
	}
	for _, e := range added {
		host, port, err := net.SplitHostPort(e)
		org, isOrgHost := strings.CutSuffix(host, ".visualstudio.com")
		if err != nil || port != adoEntraHostPort || !isOrgHost || org == "" || strings.Contains(org, ".") {
			continue
		}
		for _, entry := range adoEntraEgressEntries(org) {
			if slices.Contains(added, entry) {
				x.adoEntries[entry] = true
			}
		}
	}
}

// cause is the rule table: the first rule that names the entry wins. Rules 1-8
// read the launch audit rows, rules 9-12 derive a cause from the entry itself.
func (x *explainer) cause(field, entry string, added bool) (cause, profile string, at *time.Time) {
	if cause, profile, at, ok := x.evidenceCause(field, entry, added); ok {
		return cause, profile, at
	}
	return x.derivedCause(field, entry, added), "", nil
}

func (x *explainer) evidenceCause(field, entry string, added bool) (cause, profile string, at *time.Time, ok bool) {
	ev := x.ev
	allowAdded, denyAdded := field == fieldAllowed && added, field == fieldDenied && added
	switch {
	case wallsRecordHas(ev.walls, field, entry, added):
		return causeWalls, "", nil, true
	case wallsRecordHas(ev.preset, field, entry, added):
		return causeWallPreset, "", nil, true
	case agentRulesHarness(ev.agentRules, field, entry, added) != "":
		return causeAgentRules, agentRulesHarness(ev.agentRules, field, entry, added), nil, true
	case allowAdded && ev.workspace[entry]:
		return causeWorkspace, "", nil, true
	case allowAdded && ev.sourceControl[entry]:
		return causeSourceControl, "", nil, true
	case allowAdded && ev.component[entry]:
		return causeComponent, "", nil, true
	case x.mirrored(field, entry, added):
		return causeMirror, "", nil, true
	case allowAdded && ev.model[entry]:
		return causeModelAccess, "", nil, true
	case ev.confine[entry] && (denyAdded || field == fieldAllowed && !added):
		return causeGitBroker, "", nil, true
	case denyAdded && ev.profileDenied[entry], field == fieldDisk && x.profileClampedDisk():
		return causeUnit, ev.profile, nil, true
	case field == fieldDisk && x.diskOutsidePolicy() && ev.diskBasis != client.MainDriveBasisRequest:
		if ev.diskDefaultSource == types.LimitSourcePool {
			return causePoolDisk, "", nil, true
		}
		return causeOrgDisk, "", nil, true
	case denyAdded && !ev.restart[entry].IsZero():
		t := ev.restart[entry]
		return causeRestart, "", &t, true
	}
	return "", "", nil, false
}

// wallsRecordHas is the walls rule, for the person's walls (cause walls) and then the run's wall preset
// (cause wall_preset): the entry is one the record took out of the run (an allowlist entry or a grant)
// or added to it (a deny or a blocked desktop direction), as the run.create row recorded, or the field
// is a scalar knob it narrowed. List entries are matched exactly, so a knob the boundary also narrowed
// keeps each of its entries with the layer that changed it. A scalar holds one value that several layers may have tightened; the walls
// steps run first, the person's before the preset's, and the record cannot tell them apart, so it is the first that names it.
func wallsRecordHas(w *wallsSourceRecord, field, entry string, added bool) bool {
	if w == nil {
		return false
	}
	switch {
	case field == fieldAllowed && !added:
		return slices.Contains(w.Removed[fieldAllowed], strings.ToLower(strings.TrimSpace(entry)))
	case field == fieldGrants && !added:
		return slices.Contains(w.Removed[fieldGrants], entry)
	case field == fieldDenied && added:
		return slices.Contains(w.Added[fieldDenied], strings.ToLower(strings.TrimSpace(entry)))
	case field == fieldDesktop:
		return added && slices.Contains(w.Added[fieldDesktop], entry)
	case field == fieldAllowed, field == fieldGrants, field == fieldDenied:
		return false
	}
	return slices.Contains(w.Narrowed, field)
}

// agentRulesHarness is the harness whose rules the run.create record names as having made the change (wallsRecordHas
// over each harness's record, in the order the rules met), "" when none did.
func agentRulesHarness(recs []agentRulesSourceRecord, field, entry string, added bool) string {
	for _, rec := range recs {
		if wallsRecordHas(rec.WallsSourceRecord, field, entry, added) {
			return rec.Harness
		}
	}
	return ""
}

func (x *explainer) derivedCause(field, entry string, added bool) string {
	allowAdded, denyAdded := field == fieldAllowed && added, field == fieldDenied && added
	switch {
	case allowAdded && x.providerHost[entry]:
		return causeModelAccess
	case allowAdded && x.adoEntries[entry]:
		return causeSourceControl
	case x.overlaid(field):
		return causeOverlay
	case x.ev.bounded && limitsFields[field] && (scalarFields[field] || !added || field == fieldDenied):
		return causeLimits
	case (denyAdded || field == fieldAllowed && !added) && x.legacyGit(entry):
		return causeGitBroker
	}
	return causeLaunch
}

// overlaid reports whether the run's policy_overlay named the key field belongs
// to: the overlay replaced the default's value there, so a difference in it is
// the person's, its clamp included (the clamp only takes back what they named).
func (x *explainer) overlaid(field string) bool {
	key, _, _ := strings.Cut(field, ".")
	return slices.Contains(x.ev.overlay, key)
}

// redirectEntry is the allowlist entry substituteArtifactEgress writes for a
// redirect's To: host:port, "" for a To with no host.
func redirectEntry(r types.EgressRedirect) string {
	to := strings.ToLower(hostrules.HostOf(r.To))
	if to == "" {
		return ""
	}
	return net.JoinHostPort(to, strconv.Itoa(redirectPort(r.To)))
}

// mirrored is rule 3: the mirror host itself, the public hosts a mirror
// replaced (only for a redirect whose To a mirror row or the resolved
// allowlist names), and the deny a
// network-only redirect adds on its From host.
func (x *explainer) mirrored(field, entry string, added bool) bool {
	switch {
	case field == fieldAllowed && added:
		return x.ev.mirror[entry] || x.mirrorTo[entry]
	case field == fieldAllowed:
		for _, r := range x.sc.EgressRedirects {
			if !x.ev.mirrorHosts[strings.ToLower(hostrules.HostOf(r.To))] && !x.mirrorTo[redirectEntry(r)] {
				continue
			}
			pub := map[string]bool{}
			for _, h := range redirectPublicHosts(r) {
				pub[strings.ToLower(h)] = true
			}
			if entryCoversAny(entry, pub) {
				return true
			}
		}
	case field == fieldDenied && added:
		for _, r := range x.sc.EgressRedirects {
			if r.Ecosystem == "" && strings.ToLower(hostrules.HostOf(r.From)) == entry {
				return true
			}
		}
	}
	return false
}

// uiAppKey is a ui_app's entry key: its name, and for an inbound app the callers it admits, so making an app
// inbound or adding a caller is a change the diff sees and not a no-op on an unchanged name.
func uiAppKey(a types.UIApp) string {
	if !a.Inbound {
		return a.Name
	}
	if len(a.Callers) == 0 {
		return a.Name + " (inbound)"
	}
	return a.Name + " (inbound: " + strings.Join(a.Callers, ", ") + ")"
}

// desktopBlocked names the desktop directions sp blocks, as the field-set row lists them.
func desktopBlocked(sp types.RunPolicySpec) []string {
	d := sp.Desktop.Effective()
	var out []string
	for _, dir := range []struct {
		name string
		rule types.TransferRule
	}{{"Block paste in", d.PasteIn}, {"Block copy out", d.CopyOut}, {"Block upload", d.Upload}, {"Block download", d.Download}} {
		if dir.rule == types.TransferBlocked {
			out = append(out, dir.name)
		}
	}
	if d.Download == types.TransferReview { // held for a person's yes on each file: neither allowed nor blocked
		out = append(out, "Review download")
	}
	return out
}

// policyFieldSets is a spec's comparable content: each list field as its
// redaction-safe entry keys, each scalar as a one-entry set (none when unset).
// A grant is "kind:host" or "kind:repo,repo", a mount its target, a repo
// "repo@ref". Nothing here reads a mount source or a secret name, so the same
// keys come out of a spec and of its redacted copy.
func policyFieldSets(sp types.RunPolicySpec) map[string][]string {
	m := map[string][]string{
		fieldAllowed: sp.AllowedDomains, fieldDenied: sp.DeniedDomains, fieldMethods: sp.AllowedMethods,
	}
	scalar := func(field, v string) {
		if v != "" && v != "0" && v != "false" {
			m[field] = []string{v}
		}
	}
	scalar("allow_all_egress", strconv.FormatBool(sp.AllowAllEgress))
	scalar("refuse_ip_literals", strconv.FormatBool(sp.RefuseIPLiterals))
	scalar("first_use_approval", string(sp.FirstUseApproval))
	scalar("first_use_hold_seconds", strconv.Itoa(sp.FirstUseHoldSeconds))
	scalar("max_holds", strconv.Itoa(sp.MaxHolds))
	scalar(fieldMinCC, string(sp.MinConfinementClass))
	scalar("auto_stop_after_sec", strconv.Itoa(sp.AutoStopAfterSec))
	scalar("git_push_any_branch", strconv.FormatBool(sp.GitPushAnyBranch))
	if r := sp.Resources; r != nil {
		scalar("resources.cpu_millis", strconv.Itoa(r.CPUMillis))
		scalar("resources.memory_mib", strconv.Itoa(r.MemoryMiB))
		scalar("resources.pids_limit", strconv.Itoa(r.PidsLimit))
		scalar(fieldDisk, strconv.Itoa(r.DiskMiB))
	}
	if blocked := desktopBlocked(sp); len(blocked) > 0 {
		m[fieldDesktop] = blocked
	}
	if r := sp.DataOut.DataOut(); r != types.TransferAllowed {
		m[fieldDataOut] = []string{string(r)}
	}
	scalar(fieldRecording, string(sp.Recording))
	if rules := pushRuleEntries(sp.PushRules); len(rules) > 0 {
		m[fieldPushRules] = rules
	}
	for _, g := range sp.EligibleGrants {
		m[fieldGrants] = append(m[fieldGrants], grantKey(g))
	}
	for _, s := range sp.HostRules { // one entry per set: layers' sets apply side by side, never merged
		m["host_rules"] = append(m["host_rules"], types.HostRuleSetKey(s))
	}
	for _, mnt := range sp.WorkspaceMounts {
		m[fieldMounts] = append(m[fieldMounts], mnt.Target)
	}
	for _, r := range sp.WorkspaceRepos {
		key := redactRepoURL(r.Repo) // a legacy row
		if r.Ref != "" {
			key += "@" + r.Ref
		}
		m[fieldRepos] = append(m[fieldRepos], key)
	}
	for _, a := range sp.UIApps {
		m[fieldUIApps] = append(m[fieldUIApps], uiAppKey(a))
	}
	for _, t := range sp.ToolRules {
		m[fieldToolRules] = append(m[fieldToolRules], t.Tool+":"+string(t.Effect))
	}
	for _, c := range sp.AzureDevOpsCapabilities {
		m[fieldADOCaps] = append(m[fieldADOCaps], string(c))
	}
	for _, c := range sp.GitHubCapabilities {
		m[fieldGHCaps] = append(m[fieldGHCaps], string(c))
	}
	return m
}

// pushRuleEntries names the push refusals a spec holds, one entry each: every push refused, the executable and
// size limits, and the path patterns it denies or holds for review. The patterns are policy content the spec
// view shows as well; nothing here reads a secret.
func pushRuleEntries(pr *types.PushRulesSpec) []string {
	if !pr.IsSet() {
		return nil
	}
	var out []string
	if pr.DenyAll {
		out = append(out, pushRulesDenyAll)
	}
	if pr.DenyNewExecutables {
		out = append(out, "deny_new_executables")
	}
	if pr.MaxFileSizeMiB > 0 {
		out = append(out, "max_file_size_mib:"+strconv.Itoa(pr.MaxFileSizeMiB))
	}
	if pr.MaxInspectPackMiB > 0 {
		out = append(out, "max_inspect_pack_mib:"+strconv.Itoa(pr.MaxInspectPackMiB))
	}
	for _, p := range pr.DenyPaths {
		out = append(out, "deny_path:"+p)
	}
	for _, p := range pr.RequireReviewPaths {
		out = append(out, "review_path:"+p)
	}
	return out
}

// grantKey names a grant by its kind and the one non-secret thing that says
// what it reaches: a host, or the repos.
func grantKey(g types.GrantSpec) string {
	var scope struct {
		Host  string   `json:"host"`
		Repos []string `json:"repos"`
	}
	_ = json.Unmarshal(g.Scope, &scope) // an unreadable scope is just the bare kind
	detail := scope.Host
	if detail == "" {
		detail = strings.Join(scope.Repos, ",")
	}
	if detail == "" {
		return string(g.Kind)
	}
	return string(g.Kind) + ":" + detail
}

func diskMiB(sp types.RunPolicySpec) int {
	if sp.Resources == nil {
		return 0
	}
	return sp.Resources.DiskMiB
}

// setDiff is the entries of a not in b, in a's order, once each.
func setDiff(a, b []string) []string {
	var out []string
	for _, e := range a {
		if !slices.Contains(b, e) && !slices.Contains(out, e) {
			out = append(out, e)
		}
	}
	return out
}

// diskBasisSentence says where a recorded main-drive size came from, for the sources whose group
// heading does not already say it. It names "the run's policy", never an admin: an inline or
// overlay policy can be written by the person who launched the run.
func diskBasisSentence(b client.MainDriveBasis, src types.LimitSource) []string {
	switch b {
	case client.MainDriveBasisRequest:
		return []string{"The disk size is from the request that started this run."}
	case client.MainDriveBasisPolicy:
		return []string{"The disk size is set by the run's policy."}
	case client.MainDriveBasisDefault:
		if src == types.LimitSourcePool {
			return []string{"The disk size is the default of the pool this run started in."}
		}
		return []string{"The disk size is this server's default."}
	}
	return nil
}
