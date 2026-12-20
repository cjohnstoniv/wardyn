// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package composer_test

import (
	"math/rand"
	"reflect"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/composer"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// fill sets every field of v to a non-zero value, a pointer to one, or a one-element list.
func fill(v reflect.Value) {
	switch v.Kind() {
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int64:
		v.SetInt(7)
	case reflect.String:
		v.SetString("x")
	case reflect.Ptr:
		v.Set(reflect.New(v.Type().Elem()))
		fill(v.Elem())
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		fill(v.Index(0))
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			if v.Type().Field(i).IsExported() {
				fill(v.Field(i))
			}
		}
	}
}

// nilFields names every pointer field of the overlay struct v (and of the overlay structs inside it) that is nil.
func nilFields(prefix string, v reflect.Value) []string {
	var out []string
	for i := 0; i < v.NumField(); i++ {
		name := prefix + v.Type().Field(i).Name
		f := v.Field(i)
		if f.Kind() != reflect.Ptr {
			continue
		}
		if f.IsNil() {
			out = append(out, name)
			continue
		}
		if f.Elem().Kind() == reflect.Struct && (f.Type().Elem().Name() == "ResourcesOverlay" || f.Type().Elem().Name() == "PushRulesOverlay") {
			out = append(out, nilFields(name+".", f.Elem())...)
		}
	}
	return out
}

// boundingPopulated is a fully populated authority whose flags are the ones that bound the other side: the
// meet ANDs allow_all_egress, git_push_any_branch, local_self_defined_components, allow_child_runs, allow_no_end and
// user_changes_limits, so only an off flag names a bound.
func boundingPopulated() composer.Authority {
	var a composer.Authority
	fill(reflect.ValueOf(&a.Ceiling).Elem())
	fill(reflect.ValueOf(&a.Limits).Elem())
	a.Ceiling.AllowAllEgress, a.Ceiling.GitPushAnyBranch = false, false
	a.Limits.LocalSelfDefinedComponents, a.Limits.AllowNoEnd, a.Limits.UserChangesLimits = false, false, false
	a.Limits.AllowChildRuns = false
	return a
}

func TestOverlayOf_SetsEveryField(t *testing.T) {
	ov := composer.OverlayOf(boundingPopulated())
	if got := nilFields("", reflect.ValueOf(ov.Ceiling)); len(got) > 0 {
		t.Errorf("CeilingOverlay fields left nil: %v", got)
	}
	if got := nilFields("", reflect.ValueOf(ov.Limits)); len(got) > 0 {
		t.Errorf("LimitsOverlay fields left nil: %v", got)
	}
}

func TestOverlayOf_NoBoundStaysUnbounded(t *testing.T) {
	// An authority that bounds nothing: no methods named, no int bound, no lists, the flags the meet ANDs on.
	a := composer.Authority{
		Ceiling: types.RunPolicySpec{AllowAllEgress: true, GitPushAnyBranch: true},
		Limits:  types.GovernanceLimits{LocalSelfDefinedComponents: true, AllowChildRuns: true, RunLimits: types.RunLimits{AllowNoEnd: true, UserChangesLimits: true}},
	}
	ov := composer.OverlayOf(a)
	c, l := ov.Ceiling, ov.Limits
	for name, isNil := range map[string]bool{
		"allowed_methods": c.AllowedMethods == nil, "allowed_domains": c.AllowedDomains == nil, "allow_all_egress": c.AllowAllEgress == nil,
		"denied_domains": c.DeniedDomains == nil, "refuse_ip_literals": c.RefuseIPLiterals == nil, "auto_stop_after_sec": c.AutoStopAfterSec == nil,
		"git_push_any_branch": c.GitPushAnyBranch == nil, "host_rules": c.HostRules == nil, "tool_arg_rules": c.ToolArgRules == nil,
		"azure_devops_capabilities": c.AzureDevOpsCapabilities == nil, "github_capabilities": c.GitHubCapabilities == nil,
		"min_confinement_class": c.MinConfinementClass == nil, "llm_inspection": c.LLMInspection == nil, "recording": c.Recording == nil,
		"recording_output": c.RecordingOutput == nil, "data_out": c.DataOut == nil, "outage": c.Outage == nil, "local_folders": c.LocalFolders == nil,
		"harness_inner_walls": c.HarnessInnerWalls == nil, "resources.disk_mib": c.Resources.DiskMiB == nil,
		"max_concurrent_runs": l.MaxConcurrentRuns == nil, "max_cpu_millis": l.MaxCPUMillis == nil, "max_memory_mib": l.MaxMemoryMiB == nil,
		"max_ephemeral_disk_mib": l.MaxEphemeralDiskMiB == nil, "max_drive_size_mib": l.MaxDriveSizeMiB == nil,
		"max_run_model_tokens": l.MaxRunModelTokens == nil, "max_run_model_requests_per_minute": l.MaxRunModelRequestsPerMinute == nil, "max_end_ahead_sec": l.MaxEndAheadSec == nil,
		"default_end_sec": l.DefaultEndSec == nil, "max_wait_sec": l.MaxWaitSec == nil, "default_wait_sec": l.DefaultWaitSec == nil,
		"pause_idle_after_sec": l.PauseIdleAfterSec == nil, "allow_no_end": l.AllowNoEnd == nil, "user_changes_limits": l.UserChangesLimits == nil,
		"local_self_defined_components": l.LocalSelfDefinedComponents == nil, "allow_child_runs": l.AllowChildRuns == nil, "deny_task_mode_exec": l.DenyTaskModeExec == nil,
		"deny_components": l.DenyComponents == nil, "deny_placements": l.DenyPlacements == nil, "allowed_macos_bases": l.AllowedMacOSBases == nil,
		"allowed_models": l.AllowedModels == nil, "required_image_signers": l.RequiredImageSigners == nil,
		"autonomy_rubric": l.AutonomyRubric == nil, "confinement_floors": l.ConfinementFloors == nil,
	} {
		if !isNil {
			t.Errorf("%s names a bound for an authority that has none", name)
		}
	}
	// No push rules still refuse an unattended run's review push and wait the default hold, so hold_unattended is
	// named as refuse and hold_seconds as the default, and nothing else in push_rules is.
	want, sec := types.HoldUnattendedRefuse, composer.DefaultPushHoldSec
	if p := c.PushRules; p == nil || !reflect.DeepEqual(*p, types.PushRulesOverlay{HoldUnattended: &want, HoldSeconds: &sec}) {
		t.Errorf("push_rules = %+v, want hold_unattended refuse and hold_seconds %d alone", p, sec)
	}
}

// A capped service's request is within both sides: the meet is at most as permissive as the service for any two
// generated authorities, and as the sponsor for fixtures that name what bounds the sponsor.
func TestOverlayOf_MeetIsWithinBoth(t *testing.T) {
	r := rand.New(rand.NewSource(7))
	met := 0
	for i := 0; i < 400; i++ {
		service, sponsor := genAuthority(r), genAuthority(r)
		service.Ceiling.EligibleGrants, sponsor.Ceiling.EligibleGrants = nil, nil
		got, _, err := composer.ApplyOverlay(service, composer.OverlayOf(sponsor))
		if err != nil {
			continue
		}
		met++
		if !composer.Leq(got.Ceiling, service.Ceiling, got.Limits, service.Limits) {
			t.Fatalf("case %d: the meet is wider than the service", i)
		}
	}
	if met < 50 {
		t.Errorf("only %d of 400 pairs met; the property was barely exercised", met)
	}

	service := composer.Authority{
		Ceiling: types.RunPolicySpec{
			AllowedDomains: []string{"*.corp.example", "pypi.org"}, DeniedDomains: []string{"x.corp.example"},
			FirstUseApproval: types.FirstUseWaitForReview, MinConfinementClass: "CC1", AutoStopAfterSec: 3600,
			AllowedMethods: []string{"GET", "POST"}, MaxHolds: 32,
		},
		Limits: types.GovernanceLimits{MaxConcurrentRuns: 10, DenyUserDrive: false},
	}
	sponsor := composer.Authority{
		Ceiling: types.RunPolicySpec{
			AllowedDomains: []string{"git.corp.example", "pypi.org"}, DeniedDomains: []string{"y.corp.example"},
			FirstUseApproval: types.FirstUseAlwaysDeny, MinConfinementClass: "CC2", AutoStopAfterSec: 600,
			AllowedMethods: []string{"GET"}, MaxHolds: 4,
		},
		Limits: types.GovernanceLimits{MaxConcurrentRuns: 2, DenyUserDrive: true, DenyComponents: []string{"11111111-1111-4111-8111-111111111111"}},
	}
	got, _, err := composer.ApplyOverlay(service, composer.OverlayOf(sponsor))
	if err != nil {
		t.Fatalf("meet: %v", err)
	}
	if !composer.Leq(got.Ceiling, service.Ceiling, got.Limits, service.Limits) {
		t.Error("the meet is wider than the service")
	}
	if !composer.Leq(got.Ceiling, sponsor.Ceiling, got.Limits, sponsor.Limits) {
		t.Errorf("the meet is wider than the sponsor: %+v", got)
	}
	if want := []string{"pypi.org"}; !reflect.DeepEqual(got.Ceiling.AllowedDomains, want) {
		t.Errorf("allowed_domains = %v, want %v", got.Ceiling.AllowedDomains, want)
	}
	if got.Limits.MaxConcurrentRuns != 2 || !got.Limits.DenyUserDrive || got.Ceiling.AutoStopAfterSec != 600 {
		t.Errorf("limits not met: %+v", got.Limits)
	}
}

// holdAuthority is an authority whose one push rule is a review path, with hold_unattended v; nil rules when none.
func holdAuthority(v string, rules bool) composer.Authority {
	a := composer.Authority{Ceiling: types.RunPolicySpec{AllowedDomains: []string{"git.corp.example"}}}
	if rules {
		a.Ceiling.PushRules = &types.PushRulesSpec{RequireReviewPaths: []string{".github/**"}, HoldUnattended: v}
	}
	return a
}

// cappedHold is the hold_unattended of the service capped by the sponsor, as a sponsor cap meets them.
func cappedHold(t *testing.T, service, sponsor composer.Authority) string {
	t.Helper()
	got, _, err := composer.ApplyOverlay(service, composer.OverlayOf(sponsor))
	if err != nil {
		t.Fatalf("meet: %v", err)
	}
	if got.Ceiling.PushRules == nil {
		return ""
	}
	return got.Ceiling.PushRules.HoldUnattended
}

// A sponsor whose ceiling refuses an unattended run's review push refuses it for the service it caps.
func TestOverlayOf_SponsorRefuseCapsServiceHold(t *testing.T) {
	if got := cappedHold(t, holdAuthority(types.HoldUnattendedHold, true), holdAuthority(types.HoldUnattendedRefuse, true)); got != types.HoldUnattendedRefuse {
		t.Errorf("hold_unattended = %q, want refuse: the cap let the service hold a push the sponsor refuses", got)
	}
}

// A sponsor that leaves hold_unattended unset, or sets no push rules at all, refuses at runtime, so the service it
// caps refuses too.
func TestOverlayOf_SponsorWithoutHoldCapsServiceHold(t *testing.T) {
	for name, sponsor := range map[string]composer.Authority{
		"unset":         holdAuthority("", true),
		"no push rules": holdAuthority("", false),
	} {
		if got := cappedHold(t, holdAuthority(types.HoldUnattendedHold, true), sponsor); got != types.HoldUnattendedRefuse {
			t.Errorf("sponsor %s: hold_unattended = %q, want refuse", name, got)
		}
	}
}

// A sponsor that holds keeps the service's own hold.
func TestOverlayOf_SponsorHoldKeepsServiceHold(t *testing.T) {
	if got := cappedHold(t, holdAuthority(types.HoldUnattendedHold, true), holdAuthority(types.HoldUnattendedHold, true)); got != types.HoldUnattendedHold {
		t.Errorf("hold_unattended = %q, want hold: both sides hold", got)
	}
}

// A sponsor's hold never widens a service that refuses.
func TestOverlayOf_SponsorHoldNeverWidensServiceRefuse(t *testing.T) {
	if got := cappedHold(t, holdAuthority(types.HoldUnattendedRefuse, true), holdAuthority(types.HoldUnattendedHold, true)); got != types.HoldUnattendedRefuse {
		t.Errorf("hold_unattended = %q, want refuse: the sponsor's hold widened the service", got)
	}
}

// A service whose ceiling sets no push rules, capped by a sponsor that refuses or sets none, gets a push_rules block
// that refuses, and a proposal's hold under it is clamped to refuse.
func TestOverlayOf_ServiceWithoutPushRulesIsCappedToRefuse(t *testing.T) {
	for name, sponsor := range map[string]composer.Authority{
		"sponsor refuses":      holdAuthority(types.HoldUnattendedRefuse, true),
		"sponsor sets no rule": holdAuthority("", false),
	} {
		got, _, err := composer.ApplyOverlay(holdAuthority("", false), composer.OverlayOf(sponsor))
		if err != nil {
			t.Fatalf("%s: meet: %v", name, err)
		}
		if p := got.Ceiling.PushRules; p == nil || p.HoldUnattended != types.HoldUnattendedRefuse {
			t.Errorf("%s: capped push_rules = %+v, want a block that refuses", name, p)
			continue
		}
		proposal := types.RunPolicySpec{PushRules: &types.PushRulesSpec{RequireReviewPaths: []string{".github/**"}, HoldUnattended: types.HoldUnattendedHold}}
		out, _ := composer.ClampMember(proposal, got.Ceiling, types.GovernanceLimits{}, types.ResourceLimits{}, types.ResourceLimits{})
		if out.PushRules == nil || out.PushRules.HoldUnattended != types.HoldUnattendedRefuse {
			t.Errorf("%s: clamped push_rules = %+v, want hold turned to refuse", name, out.PushRules)
		}
	}
}

// An attended push from a service holding a review path for 240 s, capped by a sponsor with no push rules or an
// empty block, waits the sponsor's default 120 s, and the capped policy is within both authorities.
func TestOverlayOf_SponsorDefaultHoldSecondsCapsTheService(t *testing.T) {
	service := composer.Authority{Ceiling: types.RunPolicySpec{PushRules: &types.PushRulesSpec{
		RequireReviewPaths: []string{".github/**"}, HoldSeconds: 240}}}
	for name, sponsor := range map[string]composer.Authority{
		"nil block":   {},
		"empty block": {Ceiling: types.RunPolicySpec{PushRules: &types.PushRulesSpec{}}},
	} {
		got, _, err := composer.ApplyOverlay(service, composer.OverlayOf(sponsor))
		if err != nil {
			t.Fatalf("%s: meet: %v", name, err)
		}
		if p := got.Ceiling.PushRules; p == nil || p.HoldSeconds != composer.DefaultPushHoldSec {
			t.Errorf("%s: capped push_rules = %+v, want hold_seconds %d", name, p, composer.DefaultPushHoldSec)
		}
		if !composer.Leq(got.Ceiling, sponsor.Ceiling, got.Limits, sponsor.Limits) {
			t.Errorf("%s: the capped policy is wider than the sponsor: %+v", name, got.Ceiling.PushRules)
		}
		if !composer.Leq(got.Ceiling, service.Ceiling, got.Limits, service.Limits) {
			t.Errorf("%s: the capped policy is wider than the service: %+v", name, got.Ceiling.PushRules)
		}
	}
}

// A sponsor with no desktop block has the desktop defaults, which block copy out and download, so a service that
// allows every direction is capped to them; a sponsor that allows them leaves them.
func TestOverlayOf_SponsorDefaultDesktopCapsTheService(t *testing.T) {
	open := &types.DesktopControls{PasteIn: types.TransferAllowed, CopyOut: types.TransferAllowed, Upload: types.TransferAllowed, Download: types.TransferAllowed}
	service := composer.Authority{Ceiling: types.RunPolicySpec{Desktop: open}}
	for name, tc := range map[string]struct {
		sponsor *types.DesktopControls
		want    types.TransferRule
	}{
		"nil block":   {nil, types.TransferBlocked},
		"empty block": {&types.DesktopControls{}, types.TransferBlocked},
		"open block":  {open, types.TransferAllowed},
	} {
		sponsor := composer.Authority{Ceiling: types.RunPolicySpec{Desktop: tc.sponsor}}
		got, _, err := composer.ApplyOverlay(service, composer.OverlayOf(sponsor))
		if err != nil {
			t.Fatalf("%s: meet: %v", name, err)
		}
		if d := got.Ceiling.Desktop.Effective(); d.CopyOut != tc.want || d.Download != tc.want || d.PasteIn != types.TransferAllowed || d.Upload != types.TransferAllowed {
			t.Errorf("%s: capped desktop = %+v, want copy_out and download %s, paste_in and upload allowed", name, d, tc.want)
		}
		if !composer.Leq(got.Ceiling, sponsor.Ceiling, got.Limits, sponsor.Limits) {
			t.Errorf("%s: the capped desktop is wider than the sponsor: %+v", name, got.Ceiling.Desktop)
		}
	}
}
