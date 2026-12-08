// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package composer

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/adoscope"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

func ptr[T any](v T) *T { return &v }

func overlayOf(c types.CeilingOverlay) Overlay { return Overlay{Ceiling: c} }

func limitsOverlay(l types.LimitsOverlay) Overlay { return Overlay{Limits: l} }

func mustApply(t *testing.T, base Authority, ov Overlay) Authority {
	t.Helper()
	got, _, err := ApplyOverlay(base, ov)
	if err != nil {
		t.Fatalf("ApplyOverlay: %v", err)
	}
	return got
}

func wantOverlayErr(t *testing.T, err error, reason, field string) {
	t.Helper()
	var oe *OverlayError
	if !errors.As(err, &oe) {
		t.Fatalf("error = %v, want an *OverlayError", err)
	}
	if oe.Reason != reason || oe.Field != field {
		t.Fatalf("error = %v, want %s on %s", oe, reason, field)
	}
}

func TestMeetAllowedDomains(t *testing.T) {
	base := Authority{Ceiling: types.RunPolicySpec{AllowedDomains: []string{"*.corp.example", "api.vendor.example", "10.0.0.5"}}}
	for _, tc := range []struct {
		name string
		ov   []string
		want []string
		bad  bool // refused at write
	}{
		{"an exact host under the base's wildcard", []string{"git.corp.example"}, []string{}, true},
		{"the base's own entry", []string{"api.vendor.example"}, []string{"api.vendor.example"}, false},
		{"an empty list is a value: no domains", []string{}, []string{}, false},
		{"a host outside the base", []string{"evil.example"}, []string{}, true},
		{"a wildcard wider than the base's", []string{"*.example"}, []string{"*.corp.example"}, true},
		{"a literal IP the base names exactly", []string{"10.0.0.5"}, []string{"10.0.0.5"}, false},
		{"a literal IP the base does not name", []string{"10.0.0.6"}, []string{}, true},
		{"a port narrows an any-port entry", []string{"api.vendor.example:443"}, []string{"api.vendor.example:443"}, false},
		{"a bare entry is not covered by a port-qualified base",
			[]string{"p.example"}, []string{"p.example:443"}, true},
		{"an entry nothing can match", []string{"not a host/"}, []string{}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := base
			if strings.HasPrefix(tc.name, "a bare entry") {
				b = Authority{Ceiling: types.RunPolicySpec{AllowedDomains: []string{"p.example:443"}}}
			}
			ov := overlayOf(types.CeilingOverlay{AllowedDomains: &tc.ov})
			err := ValidateOverlay(b, ov)
			if tc.bad {
				wantOverlayErr(t, err, ReasonOverlayInvalid, "allowed_domains")
			} else if err != nil {
				t.Fatalf("ValidateOverlay: %v", err)
			}
			got, warns, aerr := ApplyOverlay(b, ov)
			if aerr != nil {
				t.Fatal(aerr)
			}
			if tc.bad && len(warns) == 0 {
				t.Error("the lenient meet dropped something without a warning")
			}
			if !slices.Equal(got.Ceiling.AllowedDomains, tc.want) {
				t.Errorf("allowed_domains = %v, want %v", got.Ceiling.AllowedDomains, tc.want)
			}
		})
	}
}

// The meet reads a bare entry under the port rule: it reaches 80 and 443 only, so met with another
// port it is nothing, in either direction, for a name, a wildcard and a literal IP alike, and met with
// 443 it is 443. A port both sides name beside a bare host is kept.
func TestMeetAllowedDomainsReadsABareEntryUnderThePortRule(t *testing.T) {
	for _, tc := range []struct {
		name           string
		base, ov, want []string
		bad            bool // refused at write
	}{
		{"a bare base met with another port", []string{"b.example"}, []string{"b.example:8443"}, []string{}, true},
		{"another port met with a bare overlay", []string{"b.example:8443"}, []string{"b.example"}, []string{}, true},
		{"a bare base met with 443", []string{"b.example"}, []string{"b.example:443"}, []string{"b.example:443"}, false},
		{"a bare wildcard met with another port", []string{"*.corp.example"}, []string{"*.corp.example:8443"}, []string{}, true},
		{"a bare wildcard met with 443", []string{"*.corp.example"}, []string{"*.corp.example:443"}, []string{"*.corp.example:443"}, false},
		{"a bare literal IP met with another port", []string{"10.0.0.5"}, []string{"10.0.0.5:22"}, []string{}, true},
		{"a bare literal IP met with 443", []string{"10.0.0.5"}, []string{"10.0.0.5:443"}, []string{"10.0.0.5:443"}, false},
		{"a port both name beside a bare host", []string{"b.example", "b.example:22"}, []string{"b.example", "b.example:22"}, []string{"b.example", "b.example:22"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := Authority{Ceiling: types.RunPolicySpec{AllowedDomains: tc.base}}
			ov := overlayOf(types.CeilingOverlay{AllowedDomains: &tc.ov})
			err := ValidateOverlay(b, ov)
			if tc.bad {
				wantOverlayErr(t, err, ReasonOverlayInvalid, "allowed_domains")
			} else if err != nil {
				t.Fatalf("ValidateOverlay: %v", err)
			}
			got, _, aerr := ApplyOverlay(b, ov)
			if aerr != nil {
				t.Fatal(aerr)
			}
			if !slices.Equal(got.Ceiling.AllowedDomains, tc.want) {
				t.Errorf("allowed_domains = %v, want %v", got.Ceiling.AllowedDomains, tc.want)
			}
		})
	}
}

// An overlay stored before MEET-PORT-RULE named a port the base only names bare (h:8443 under h). The older
// write check passed it; ValidateOverlay now refuses it (M2). Resolve still runs the lenient ApplyOverlay on
// what is stored: it warns that the entry is uncovered (M2') but keeps it in the overlay set, and the base's
// bare h (80/443) met with h:8443 is nothing (M1), so the run keeps neither h nor h:8443 and reaches h on no
// port unless another overlay entry covers it. The meet takes no substrate: the result is the same for a VM,
// a container with the port rule on and one with it off (the reach per substrate is pinned in
// internal/egress/proxy TestOverlayOracleStoredOverlayNamingAPortUnderABareBase).
func TestMeetStoredOverlayNamingAPortUnderABareBase(t *testing.T) {
	const warn = "allowed_domains: 1 entr(y/ies) the base's own allowed_domains do not cover: h.example:8443"
	for _, tc := range []struct {
		name           string
		base, ov, want []string
		warns          []string
		bad            bool // refused at write now
	}{
		{"M2/M2': h:8443 under a bare h keeps nothing, with a warning", []string{"h.example"}, []string{"h.example:8443"}, []string{}, []string{warn}, true},
		{"M2/M2': h beside h:8443 under a bare h keeps h only, with a warning", []string{"h.example"}, []string{"h.example", "h.example:8443"}, []string{"h.example"}, []string{warn}, true},
		{"the documented way: base names h:8443 first, so h:8443 is kept", []string{"h.example:8443"}, []string{"h.example:8443"}, []string{"h.example:8443"}, nil, false},
		{"h:443 under a bare h is covered and kept as h:443, no warning", []string{"h.example"}, []string{"h.example:443"}, []string{"h.example:443"}, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := Authority{Ceiling: types.RunPolicySpec{AllowedDomains: tc.base}}
			ov := overlayOf(types.CeilingOverlay{AllowedDomains: &tc.ov})
			err := ValidateOverlay(b, ov)
			if tc.bad {
				wantOverlayErr(t, err, ReasonOverlayInvalid, "allowed_domains")
			} else if err != nil {
				t.Fatalf("ValidateOverlay: %v", err)
			}
			got, warns, aerr := ApplyOverlay(b, ov)
			if aerr != nil {
				t.Fatal(aerr)
			}
			if !slices.Equal(got.Ceiling.AllowedDomains, tc.want) {
				t.Errorf("allowed_domains = %v, want %v", got.Ceiling.AllowedDomains, tc.want)
			}
			if !slices.Equal(warns, tc.warns) {
				t.Errorf("warnings = %q, want %q", warns, tc.warns)
			}
		})
	}
}

// The meet minimises an overlay's allowed_domains quadratically, so the overlay is count-capped
// before it, at write and at resolve alike.
func TestOverlayAllowedDomainsCountCap(t *testing.T) {
	base := Authority{Ceiling: types.RunPolicySpec{AllowedDomains: []string{"*.corp.example"}}}
	hosts := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("*.h%d.corp.example", i)
		}
		return out
	}
	atCap, over := hosts(types.MaxAllowedDomainsPerSpec), hosts(types.MaxAllowedDomainsPerSpec+1)
	if err := ValidateOverlay(base, overlayOf(types.CeilingOverlay{AllowedDomains: &atCap})); err != nil {
		t.Fatalf("a list at the cap = %v, want accepted", err)
	}
	ov := overlayOf(types.CeilingOverlay{AllowedDomains: &over})
	wantOverlayErr(t, ValidateOverlay(base, ov), ReasonOverlayInvalid, "allowed_domains")
	_, _, err := ApplyOverlay(base, ov)
	wantOverlayErr(t, err, ReasonOverlayInvalid, "allowed_domains")
}

// A base's allow-all never covers an entry, so an overlay naming a private
// literal IP or an internal host under one is refused at write and gets nothing
// extra at resolve.
func TestMeetAllowAllNeverCoversAnEntry(t *testing.T) {
	base := Authority{Ceiling: types.RunPolicySpec{AllowAllEgress: true}}
	ov := overlayOf(types.CeilingOverlay{AllowedDomains: &[]string{"10.0.0.5", "db.corp.internal"}})
	wantOverlayErr(t, ValidateOverlay(base, ov), ReasonOverlayInvalid, "allowed_domains")
	got := mustApply(t, base, ov)
	if len(got.Ceiling.AllowedDomains) != 0 {
		t.Errorf("allowed_domains = %v: an allow-all base must not lend an entry to the overlay", got.Ceiling.AllowedDomains)
	}
	if !got.Ceiling.AllowAllEgress {
		t.Error("the overlay did not name allow_all_egress, so the base's value is inherited")
	}
}

func TestMeetAllowAllIsAnd(t *testing.T) {
	on, off := Authority{Ceiling: types.RunPolicySpec{AllowAllEgress: true}}, Authority{}
	if got := mustApply(t, on, overlayOf(types.CeilingOverlay{AllowAllEgress: ptr(false)})); got.Ceiling.AllowAllEgress {
		t.Error("an overlay may turn allow-all off")
	}
	wantOverlayErr(t, ValidateOverlay(off, overlayOf(types.CeilingOverlay{AllowAllEgress: ptr(true)})), ReasonOverlayInvalid, "allow_all_egress")
	if got := mustApply(t, off, overlayOf(types.CeilingOverlay{AllowAllEgress: ptr(true)})); got.Ceiling.AllowAllEgress {
		t.Error("an overlay must never turn allow-all on")
	}
}

func TestMeetMethods(t *testing.T) {
	base := Authority{Ceiling: types.RunPolicySpec{AllowedMethods: []string{"GET", "HEAD"}}}
	_, _, err := ApplyOverlay(base, overlayOf(types.CeilingOverlay{AllowedMethods: &[]string{"post"}}))
	wantOverlayErr(t, err, ReasonOverlayUnsatisfiable, "allowed_methods")

	got := mustApply(t, base, overlayOf(types.CeilingOverlay{AllowedMethods: &[]string{"get", "POST"}}))
	if !slices.Equal(got.Ceiling.AllowedMethods, []string{"GET"}) {
		t.Errorf("methods = %v, want [GET]", got.Ceiling.AllowedMethods)
	}
	wantOverlayErr(t, ValidateOverlay(base, overlayOf(types.CeilingOverlay{AllowedMethods: &[]string{"get", "POST"}})), ReasonOverlayInvalid, "allowed_methods")

	// An empty overlay list would read as "every method" in the proxy.
	for _, empty := range [][]string{{}, {" ", ""}} {
		_, _, err = ApplyOverlay(base, overlayOf(types.CeilingOverlay{AllowedMethods: &empty}))
		wantOverlayErr(t, err, ReasonOverlayInvalid, "allowed_methods")
	}
	// An overlay narrows a base that allows every method.
	got = mustApply(t, Authority{}, overlayOf(types.CeilingOverlay{AllowedMethods: &[]string{"get"}}))
	if !slices.Equal(got.Ceiling.AllowedMethods, []string{"GET"}) {
		t.Errorf("methods = %v, want [GET]", got.Ceiling.AllowedMethods)
	}
}

func TestMeetCapabilities(t *testing.T) {
	base := Authority{Ceiling: types.RunPolicySpec{AzureDevOpsCapabilities: []adoscope.Capability{adoscope.CapCodeRead, adoscope.CapWorkRead}}}
	_, _, err := ApplyOverlay(base, overlayOf(types.CeilingOverlay{AzureDevOpsCapabilities: &[]adoscope.Capability{adoscope.CapBuildRead}}))
	wantOverlayErr(t, err, ReasonOverlayUnsatisfiable, "azure_devops_capabilities")
	_, _, err = ApplyOverlay(base, overlayOf(types.CeilingOverlay{AzureDevOpsCapabilities: &[]adoscope.Capability{}}))
	wantOverlayErr(t, err, ReasonOverlayInvalid, "azure_devops_capabilities")
	got := mustApply(t, base, overlayOf(types.CeilingOverlay{AzureDevOpsCapabilities: &[]adoscope.Capability{adoscope.CapCodeRead}}))
	if !slices.Equal(got.Ceiling.AzureDevOpsCapabilities, []adoscope.Capability{adoscope.CapCodeRead}) {
		t.Errorf("capabilities = %v", got.Ceiling.AzureDevOpsCapabilities)
	}
	// A list under an empty base (the row's default profile) is a widening: refused at write, dropped at resolve.
	ov := overlayOf(types.CeilingOverlay{AzureDevOpsCapabilities: &[]adoscope.Capability{adoscope.CapCodeRead}})
	wantOverlayErr(t, ValidateOverlay(Authority{}, ov), ReasonOverlayInvalid, "azure_devops_capabilities")
	got, warns, err := ApplyOverlay(Authority{}, ov)
	if err != nil || len(warns) == 0 || len(got.Ceiling.AzureDevOpsCapabilities) != 0 {
		t.Errorf("resolve = %v, warns %v, err %v; want an empty list and a warning", got.Ceiling.AzureDevOpsCapabilities, warns, err)
	}
}

func TestMeetLLMInspection(t *testing.T) {
	block := &types.LLMInspectionSpec{Mode: "block", DetectSecrets: true}
	alert := &types.LLMInspectionSpec{Mode: "alert", DetectSecrets: true}
	got := mustApply(t, Authority{}, overlayOf(types.CeilingOverlay{LLMInspection: block}))
	if got.Ceiling.LLMInspection == nil || got.Ceiling.LLMInspection.Mode != "block" {
		t.Fatalf("the overlay's inspection should apply over a base with none: %+v", got.Ceiling.LLMInspection)
	}
	if got.Ceiling.LLMInspection == block {
		t.Error("the result aliases the overlay")
	}
	base := Authority{Ceiling: types.RunPolicySpec{LLMInspection: block}}
	_ = mustApply(t, base, overlayOf(types.CeilingOverlay{LLMInspection: &types.LLMInspectionSpec{Mode: "block", DetectSecrets: true}}))
	_, _, err := ApplyOverlay(base, overlayOf(types.CeilingOverlay{LLMInspection: alert}))
	wantOverlayErr(t, err, ReasonOverlayInvalid, "llm_inspection")
	_, _, err = ApplyOverlay(Authority{}, overlayOf(types.CeilingOverlay{LLMInspection: &types.LLMInspectionSpec{Mode: "alert", WorkspaceSecretValues: []string{"hunter2hunter2"}}}))
	wantOverlayErr(t, err, ReasonOverlayInvalid, "llm_inspection.workspace_secret_values")
}

func TestMeetFirstUseAndHolds(t *testing.T) {
	base := Authority{Ceiling: types.RunPolicySpec{
		FirstUseApproval: types.FirstUseDenyWithReview, FirstUseHoldSeconds: 0, MaxHolds: 0,
	}}
	got := mustApply(t, base, overlayOf(types.CeilingOverlay{
		FirstUseApproval: ptr(types.FirstUseWaitForReview), FirstUseHoldSeconds: ptr(120), MaxHolds: ptr(64),
	}))
	c := got.Ceiling
	if c.FirstUseApproval != types.FirstUseDenyWithReview {
		t.Errorf("first_use_approval = %q: wait_for_review is looser than the base's", c.FirstUseApproval)
	}
	// The base's zeros are the runtime's 30 s and 16, so a larger overlay value is cut to THEM, not taken raw.
	if c.FirstUseHoldSeconds != 30 || c.MaxHolds != 16 {
		t.Errorf("hold = %ds, max_holds = %d, want the base's effective 30 and 16", c.FirstUseHoldSeconds, c.MaxHolds)
	}
	got = mustApply(t, base, overlayOf(types.CeilingOverlay{FirstUseApproval: ptr(types.FirstUseAlwaysDeny), FirstUseHoldSeconds: ptr(10)}))
	if got.Ceiling.FirstUseApproval != types.FirstUseAlwaysDeny || got.Ceiling.FirstUseHoldSeconds != 10 {
		t.Errorf("a stricter overlay must win: %+v", got.Ceiling)
	}
	wantOverlayErr(t, ValidateOverlay(base, overlayOf(types.CeilingOverlay{MaxHolds: ptr(64)})), ReasonOverlayInvalid, "max_holds")
}

func TestMeetConfinementAndAutoStop(t *testing.T) {
	base := Authority{Ceiling: types.RunPolicySpec{MinConfinementClass: types.CC2, AutoStopAfterSec: 3600}}
	got := mustApply(t, base, overlayOf(types.CeilingOverlay{MinConfinementClass: ptr(types.ConfinementClass("cc3")), AutoStopAfterSec: ptr(600)}))
	if got.Ceiling.MinConfinementClass != types.CC3 || got.Ceiling.AutoStopAfterSec != 600 {
		t.Errorf("got %+v, want CC3 and 600", got.Ceiling)
	}
	got = mustApply(t, base, overlayOf(types.CeilingOverlay{MinConfinementClass: ptr(types.CC1), AutoStopAfterSec: ptr(-1)}))
	if got.Ceiling.MinConfinementClass != types.CC2 || got.Ceiling.AutoStopAfterSec != 3600 {
		t.Errorf("a lower floor or a never-reap must not win: %+v", got.Ceiling)
	}
	wantOverlayErr(t, ValidateOverlay(base, overlayOf(types.CeilingOverlay{AutoStopAfterSec: ptr(0)})), ReasonOverlayInvalid, "auto_stop_after_sec")
}

func TestMeetResourcesNormaliseZero(t *testing.T) {
	def := types.ResourceLimits{CPUMillis: 2000, MemoryMiB: 4096, PidsLimit: 512}
	// A base with no resources runs at the deployment size; a larger overlay value must not exceed it.
	got := mustApply(t, Authority{}, overlayOf(types.CeilingOverlay{Resources: &types.ResourcesOverlay{CPUMillis: ptr(64000), MemoryMiB: ptr(1024)}}))
	r := got.Ceiling.Resources
	if r == nil || r.CPUMillis != def.CPUMillis || r.MemoryMiB != 1024 {
		t.Fatalf("resources = %+v, want cpu %d (the deployment size) and 1024 MiB", r, def.CPUMillis)
	}
	// An explicit zero in the overlay is the deployment size too.
	got = mustApply(t, Authority{Ceiling: types.RunPolicySpec{Resources: &types.ResourceLimits{CPUMillis: 64000}}},
		overlayOf(types.CeilingOverlay{Resources: &types.ResourcesOverlay{CPUMillis: ptr(0)}}))
	if got.Ceiling.Resources.CPUMillis != def.CPUMillis {
		t.Errorf("cpu = %d, want the deployment's %d: zero is not unbounded", got.Ceiling.Resources.CPUMillis, def.CPUMillis)
	}
	// Disk has no default: zero is unbounded, so a positive overlay value narrows it.
	got = mustApply(t, Authority{}, overlayOf(types.CeilingOverlay{Resources: &types.ResourcesOverlay{DiskMiB: ptr(512)}}))
	if got.Ceiling.Resources.DiskMiB != 512 {
		t.Errorf("disk = %d, want 512", got.Ceiling.Resources.DiskMiB)
	}
}

func TestMeetPushRules(t *testing.T) {
	t.Run("pack cap 0 means 32 under an active rule", func(t *testing.T) {
		base := Authority{Ceiling: types.RunPolicySpec{PushRules: &types.PushRulesSpec{DenyPaths: []string{".github/**"}}}}
		got := mustApply(t, base, overlayOf(types.CeilingOverlay{PushRules: &types.PushRulesOverlay{MaxInspectPackMiB: ptr(64)}}))
		if p := got.Ceiling.PushRules.MaxInspectPackMiB; p != 32 {
			t.Errorf("pack cap = %d, want 32: the base's 0 is the broker's 32, and meet(0, 64) taken raw would widen it", p)
		}
		wantOverlayErr(t, ValidateOverlay(base, overlayOf(types.CeilingOverlay{PushRules: &types.PushRulesOverlay{MaxInspectPackMiB: ptr(64)}})),
			ReasonOverlayInvalid, "push_rules.max_inspect_pack_mib")
	})
	t.Run("an overlay may add a rule where the base had none", func(t *testing.T) {
		got := mustApply(t, Authority{}, overlayOf(types.CeilingOverlay{PushRules: &types.PushRulesOverlay{MaxInspectPackMiB: ptr(64)}}))
		if p := got.Ceiling.PushRules.MaxInspectPackMiB; p != 64 {
			t.Errorf("pack cap = %d, want 64: a base with no rule bounds nothing", p)
		}
	})
	t.Run("paths union, bounds narrow", func(t *testing.T) {
		base := Authority{Ceiling: types.RunPolicySpec{PushRules: &types.PushRulesSpec{
			DenyPaths: []string{"a/**"}, MaxFileSizeMiB: 10, HoldSeconds: 300}}}
		got := mustApply(t, base, overlayOf(types.CeilingOverlay{PushRules: &types.PushRulesOverlay{
			DenyPaths: &[]string{"b/**"}, RequireReviewPaths: &[]string{"c/"}, MaxFileSizeMiB: ptr(5), HoldSeconds: ptr(0), DenyNewExecutables: ptr(true)}}))
		p := got.Ceiling.PushRules
		if !slices.Equal(p.DenyPaths, []string{"a/**", "b/**"}) || !slices.Equal(p.RequireReviewPaths, []string{"c/"}) ||
			p.MaxFileSizeMiB != 5 || p.HoldSeconds != 120 || !p.DenyNewExecutables {
			t.Errorf("push_rules = %+v", p)
		}
	})
	t.Run("deny_all is OR'd and never a widening", func(t *testing.T) {
		on, off := Authority{Ceiling: types.RunPolicySpec{PushRules: &types.PushRulesSpec{DenyAll: true}}}, Authority{}
		for name, c := range map[string]struct {
			base Authority
			o    *bool
			want bool
		}{
			"an overlay adds it":         {off, ptr(true), true},
			"false keeps the base's":     {on, ptr(false), true},
			"unset keeps the base's":     {on, nil, true},
			"false under none adds none": {off, ptr(false), false},
		} {
			got := mustApply(t, c.base, overlayOf(types.CeilingOverlay{PushRules: &types.PushRulesOverlay{DenyAll: c.o}}))
			if p := got.Ceiling.PushRules; (p != nil && p.DenyAll) != c.want {
				t.Errorf("%s: push_rules = %+v, want deny_all %v", name, p, c.want)
			}
		}
	})
	t.Run("a looser file cap is not taken", func(t *testing.T) {
		base := Authority{Ceiling: types.RunPolicySpec{PushRules: &types.PushRulesSpec{MaxFileSizeMiB: 10}}}
		got := mustApply(t, base, overlayOf(types.CeilingOverlay{PushRules: &types.PushRulesOverlay{MaxFileSizeMiB: ptr(0)}}))
		if got.Ceiling.PushRules.MaxFileSizeMiB != 10 {
			t.Errorf("max_file_size_mib = %d, want the base's 10: off is unbounded", got.Ceiling.PushRules.MaxFileSizeMiB)
		}
	})
}

func TestMeetToolRulesAreStricterPerTool(t *testing.T) {
	base := Authority{Ceiling: types.RunPolicySpec{ToolRules: []types.ToolRule{{Tool: "*", Effect: types.ToolAllow}, {Tool: "Bash", Effect: types.ToolHold}}}}
	got := mustApply(t, base, overlayOf(types.CeilingOverlay{ToolRules: &[]types.ToolRule{{Tool: "*", Effect: types.ToolHold}, {Tool: "Bash", Effect: types.ToolAllow}, {Tool: "WebFetch", Effect: types.ToolDeny}}}))
	want := []types.ToolRule{{Tool: "*", Effect: types.ToolHold}, {Tool: "Bash", Effect: types.ToolHold}, {Tool: "WebFetch", Effect: types.ToolDeny}}
	if !slices.Equal(got.Ceiling.ToolRules, want) {
		t.Errorf("tool_rules = %v, want %v", got.Ceiling.ToolRules, want)
	}
	// A tool only the base names is stricter than the overlay's unset default (hold) only where the base denies.
	base.Ceiling.ToolRules = append(base.Ceiling.ToolRules, types.ToolRule{Tool: "Read", Effect: types.ToolDeny})
	got = mustApply(t, base, overlayOf(types.CeilingOverlay{ToolRules: &[]types.ToolRule{{Tool: "*", Effect: types.ToolAllow}}}))
	if e := effectFor(toolEffects(got.Ceiling.ToolRules), "Read"); e != types.ToolDeny {
		t.Errorf("Read = %s: a deny of the base's must survive an overlay that does not name it", e)
	}
	_, _, err := ApplyOverlay(base, overlayOf(types.CeilingOverlay{ToolRules: &[]types.ToolRule{{Tool: "x", Effect: "maybe"}}}))
	wantOverlayErr(t, err, ReasonOverlayInvalid, "tool_rules")
}

func TestMeetMountsReposUIApps(t *testing.T) {
	ro, rw := true, false
	base := Authority{Ceiling: types.RunPolicySpec{
		WorkspaceMounts: []types.WorkspaceMount{{Source: "/a", Target: "/w/a"}, {Source: "/b", Target: "/w/b", ReadOnly: &rw}},
		WorkspaceRepos:  []types.WorkspaceRepo{{Repo: "org/one"}, {Repo: "org/two", Ref: "main"}},
		UIApps:          []types.UIApp{{Name: "jupyter", Port: 8888}, {Name: "docs", Port: 8000, Path: "/x"}},
	}}
	got := mustApply(t, base, overlayOf(types.CeilingOverlay{
		WorkspaceMounts: &[]types.WorkspaceMount{{Source: "/b", Target: "/w/b", ReadOnly: &ro}, {Source: "/c", Target: "/w/c"}},
		WorkspaceRepos:  &[]types.WorkspaceRepo{{Repo: "org/two", Ref: "main"}, {Repo: "org/three"}},
		UIApps:          &[]types.UIApp{{Name: "docs", Port: 8000, Path: "/x"}, {Name: "docs", Port: 9000}},
	}))
	c := got.Ceiling
	if len(c.WorkspaceMounts) != 1 || c.WorkspaceMounts[0].Source != "/b" || !c.WorkspaceMounts[0].ReadOnlyOrDefault() {
		t.Errorf("mounts = %+v, want only /b, read-only because the overlay says so", c.WorkspaceMounts)
	}
	if !slices.Equal(c.WorkspaceRepos, []types.WorkspaceRepo{{Repo: "org/two", Ref: "main"}}) {
		t.Errorf("repos = %+v", c.WorkspaceRepos)
	}
	if len(c.UIApps) != 1 || c.UIApps[0].Name != "docs" || c.UIApps[0].Port != 8000 {
		t.Errorf("ui_apps = %+v", c.UIApps)
	}
	// A read-write overlay mount over a read-only base mount is a widening.
	wantOverlayErr(t, ValidateOverlay(base, overlayOf(types.CeilingOverlay{WorkspaceMounts: &[]types.WorkspaceMount{{Source: "/a", Target: "/w/a", ReadOnly: &rw}}})),
		ReasonOverlayInvalid, "workspace_mounts")
}

// sameUIApps compares app lists field by field: a UIApp carries a slice, so slices.Equal cannot.
func sameUIApps(a, b []types.UIApp) bool {
	return slices.EqualFunc(a, b, func(x, y types.UIApp) bool {
		return x.Name == y.Name && x.Port == y.Port && x.Path == y.Path && x.Inbound == y.Inbound && slices.Equal(x.Callers, y.Callers)
	})
}

// TestMeetUIAppsMatchLeq pins that the meet, strict validation, Leq and Clamp agree on
// a ui_app: an overlay app must serve the path the base app serves (an absent
// path and "/" are the same path), or it is a widening. No meet over a base with
// apps comes out as the empty list Clamp reads as no opinion.
func TestMeetUIAppsMatchLeq(t *testing.T) {
	docs, shell := types.UIApp{Name: "docs", Port: 8000}, types.UIApp{Name: "shell", Port: 9999}
	for _, tc := range []struct {
		name          string
		base, overlay string
		wantWiden     bool
	}{
		{"equal paths", "/a", "/a", false},
		{"absent and root", "", "/", false},
		{"root and absent", "/", "", false},
		{"differing paths", "/z", "/a", true},
		{"base root, overlay path", "", "/a", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := Authority{Ceiling: types.RunPolicySpec{MinConfinementClass: types.CC2, UIApps: []types.UIApp{{Name: "docs", Port: 8000, Path: tc.base}}}}
			ov := overlayOf(types.CeilingOverlay{UIApps: &[]types.UIApp{{Name: "docs", Port: 8000, Path: tc.overlay}}})
			err := ValidateOverlay(base, ov)
			if tc.wantWiden {
				wantOverlayErr(t, err, ReasonOverlayInvalid, "ui_apps")
			} else if err != nil {
				t.Fatalf("ValidateOverlay: %v", err)
			}
			got, warns, err := ApplyOverlay(base, ov)
			if tc.wantWiden {
				// Nothing of the base is left, so resolution refuses instead of handing a run no opinion.
				wantOverlayErr(t, err, ReasonOverlayUnsatisfiable, "ui_apps")
				return
			}
			if err != nil {
				t.Fatalf("ApplyOverlay: %v", err)
			}
			if len(warns) != 0 {
				t.Errorf("warnings = %v, want none for a matching path", warns)
			}
			if !Leq(got.Ceiling, base.Ceiling, got.Limits, base.Limits) {
				t.Errorf("Leq(ApplyOverlay(base, ov), base) is false: result ui_apps = %+v", got.Ceiling.UIApps)
			}
			run, _ := Clamp(types.RunPolicySpec{UIApps: []types.UIApp{docs, shell}}, got.Ceiling, got.Limits)
			if len(run.UIApps) != 1 || run.UIApps[0].Name != "docs" {
				t.Errorf("a run under the result keeps ui_apps = %+v, want only docs", run.UIApps)
			}
		})
	}
	// An empty overlay over a base with apps means "no UI apps": the base's list is kept, so a run is
	// never handed the empty list Clamp reads as no opinion, and the composed limits deny UI apps. The
	// lists are equal and the denial only narrows, so the result is within the base.
	t.Run("an empty overlay over a base with apps denies them", func(t *testing.T) {
		base := Authority{Ceiling: types.RunPolicySpec{MinConfinementClass: types.CC2, UIApps: []types.UIApp{docs}}}
		ov := overlayOf(types.CeilingOverlay{UIApps: &[]types.UIApp{}})
		if err := ValidateOverlay(base, ov); err != nil {
			t.Fatalf("ValidateOverlay: %v", err)
		}
		got, warns, err := ApplyOverlay(base, ov)
		if err != nil || len(warns) != 0 {
			t.Fatalf("ApplyOverlay: err = %v, warnings = %v", err, warns)
		}
		if !sameUIApps(got.Ceiling.UIApps, base.Ceiling.UIApps) || !got.Limits.DenyUIApps {
			t.Fatalf("ui_apps = %+v, deny_ui_apps = %v; want the base's list and the denial", got.Ceiling.UIApps, got.Limits.DenyUIApps)
		}
		if !Leq(got.Ceiling, base.Ceiling, got.Limits, base.Limits) {
			t.Error("Leq(ApplyOverlay(base, ov), base) is false for an emptied overlay list")
		}
		if run, _ := Clamp(types.RunPolicySpec{UIApps: []types.UIApp{shell}}, got.Ceiling, got.Limits); len(run.UIApps) != 0 {
			t.Errorf("Clamp read the result as no opinion and kept %+v", run.UIApps)
		}
	})
	t.Run("a non-empty overlay sharing no app with the base is refused", func(t *testing.T) {
		base := Authority{Ceiling: types.RunPolicySpec{MinConfinementClass: types.CC2, UIApps: []types.UIApp{docs}}}
		ov := overlayOf(types.CeilingOverlay{UIApps: &[]types.UIApp{shell}})
		wantOverlayErr(t, ValidateOverlay(base, ov), ReasonOverlayInvalid, "ui_apps")
		_, _, err := ApplyOverlay(base, ov)
		wantOverlayErr(t, err, ReasonOverlayUnsatisfiable, "ui_apps")
		var oe *OverlayError
		if want := "none of the base's UI apps (docs:8000) is in the overlay (shell:9999); drop ui_apps from the overlay and set limits.deny_ui_apps"; !errors.As(err, &oe) || oe.Detail != want {
			t.Errorf("detail = %q, want %q", oe.Detail, want)
		}
	})
	t.Run("an empty overlay over a base without apps", func(t *testing.T) {
		got := mustApply(t, Authority{Ceiling: types.RunPolicySpec{MinConfinementClass: types.CC2}}, overlayOf(types.CeilingOverlay{UIApps: &[]types.UIApp{}}))
		if len(got.Ceiling.UIApps) != 0 {
			t.Errorf("ui_apps = %+v, want none", got.Ceiling.UIApps)
		}
	})
}

// TestMeetUIAppsInboundCallers pins the inbound declaration through the meet: an app is inbound
// only if both sides make it inbound, and its callers are the ones both sides name. An overlay that asks
// for more than its base (inbound over a base app that is not, a caller the base does not name) is
// refused at write and narrowed with a warning at resolve, to the same result.
func TestMeetUIAppsInboundCallers(t *testing.T) {
	ana, bo, svc := "user:ana@example.com", "group:payments", "service:billing"
	app := func(inbound bool, callers ...string) types.UIApp {
		return types.UIApp{Name: "api", Port: 8080, Inbound: inbound, Callers: callers}
	}
	rows := []struct {
		name     string
		base, ov types.UIApp
		want     types.UIApp
		widens   bool
	}{
		{"both inbound, callers intersect", app(true, ana, bo), app(true, bo, svc), app(true, bo), true},
		{"both inbound, overlay drops a caller", app(true, ana, bo), app(true, bo), app(true, bo), false},
		{"both inbound, overlay adds a caller", app(true, ana), app(true, ana, bo), app(true, ana), true},
		{"both inbound, no caller in common", app(true, ana), app(true, bo), app(true), true},
		{"overlay not inbound", app(true, ana), app(false), app(false), false},
		{"base not inbound", app(false), app(true), app(false), true},
		{"base not inbound, overlay names a caller", app(false), app(true, ana), app(false), true},
		{"neither inbound", app(false), app(false), app(false), false},
	}
	for _, r := range rows {
		t.Run(r.name, func(t *testing.T) {
			base := Authority{Ceiling: types.RunPolicySpec{MinConfinementClass: types.CC2, UIApps: []types.UIApp{r.base}}}
			ov := overlayOf(types.CeilingOverlay{UIApps: &[]types.UIApp{r.ov}})
			if err := ValidateOverlay(base, ov); r.widens {
				wantOverlayErr(t, err, ReasonOverlayInvalid, "ui_apps")
			} else if err != nil {
				t.Fatalf("ValidateOverlay: %v", err)
			}
			got, warns, err := ApplyOverlay(base, ov)
			if err != nil || (len(warns) > 0) != r.widens {
				t.Fatalf("ApplyOverlay: err = %v, warnings = %v, want a warning %v", err, warns, r.widens)
			}
			if !sameUIApps(got.Ceiling.UIApps, []types.UIApp{r.want}) {
				t.Errorf("ui_apps = %+v, want %+v", got.Ceiling.UIApps, r.want)
			}
			if !Leq(got.Ceiling, base.Ceiling, got.Limits, base.Limits) {
				t.Errorf("the meet is not within its base: %+v", got.Ceiling.UIApps)
			}
		})
	}
}

// TestMeetUIAppsNarrowingBindsThroughClamp pins a non-empty narrowing: an overlay keeps one of the
// base's two apps, the result is within the base, and a run under it is clamped to that one app.
func TestMeetUIAppsNarrowingBindsThroughClamp(t *testing.T) {
	jupyter, docs := types.UIApp{Name: "jupyter", Port: 8888}, types.UIApp{Name: "docs", Port: 8000}
	base := Authority{Ceiling: types.RunPolicySpec{MinConfinementClass: types.CC2, UIApps: []types.UIApp{jupyter, docs}}}
	ov := overlayOf(types.CeilingOverlay{UIApps: &[]types.UIApp{docs}})
	if err := ValidateOverlay(base, ov); err != nil {
		t.Fatalf("ValidateOverlay: %v", err)
	}
	got, warns, err := ApplyOverlay(base, ov)
	if err != nil || len(warns) != 0 {
		t.Fatalf("ApplyOverlay: err = %v, warnings = %v", err, warns)
	}
	if !sameUIApps(got.Ceiling.UIApps, []types.UIApp{docs}) || got.Limits.DenyUIApps {
		t.Fatalf("ui_apps = %+v, deny_ui_apps = %v; want only docs and no denial", got.Ceiling.UIApps, got.Limits.DenyUIApps)
	}
	if !Leq(got.Ceiling, base.Ceiling, got.Limits, base.Limits) {
		t.Error("Leq(ApplyOverlay(base, ov), base) is false for a narrowing")
	}
	run, clampWarns := Clamp(types.RunPolicySpec{UIApps: []types.UIApp{jupyter, docs}}, got.Ceiling, got.Limits)
	if !sameUIApps(run.UIApps, []types.UIApp{docs}) || !hasWarn(clampWarns, "dropped 1 ui_app") {
		t.Errorf("a run under the result has ui_apps = %+v, warnings = %v; want only docs", run.UIApps, clampWarns)
	}
}

func TestMeetLimits(t *testing.T) {
	base := Authority{Limits: types.GovernanceLimits{
		MaxConcurrentRuns: 4, MaxCPUMillis: 2000,
		AutonomyRubric: &types.AutonomyRubric{EgressOpen: types.AutonomyL1, SecretsNone: types.AutonomyL3},
		RunLimits:      types.RunLimits{MaxEndAheadSec: 7200, DefaultEndSec: 3600, AllowNoEnd: true, UserChangesLimits: true, MaxWaitSec: 600},
	}}
	got := mustApply(t, base, limitsOverlay(types.LimitsOverlay{
		DenyInteractive: ptr(true), MaxConcurrentRuns: ptr(8), MaxCPUMillis: ptr(1000), MaxMemoryMiB: ptr(512),
		AutonomyRubric: &types.AutonomyRubric{EgressOpen: types.AutonomyL3, SecretsNone: types.AutonomyL0, ConfinementCC1: types.AutonomyL2},
		MaxEndAheadSec: ptr(1800), AllowNoEnd: ptr(false), MaxWaitSec: ptr(0), PauseIdleAfterSec: ptr(300),
	}))
	l := got.Limits
	if !l.DenyInteractive || l.MaxConcurrentRuns != 4 || l.MaxCPUMillis != 1000 || l.MaxMemoryMiB != 512 {
		t.Errorf("limits = %+v", l)
	}
	if r := l.AutonomyRubric; r.EgressOpen != types.AutonomyL1 || r.SecretsNone != types.AutonomyL0 || r.ConfinementCC1 != types.AutonomyL2 {
		t.Errorf("rubric = %+v: the lower level per field, and a field one side sets takes that side", r)
	}
	if l.MaxEndAheadSec != 1800 || l.DefaultEndSec != 1800 {
		t.Errorf("end = max %d default %d: the default is clamped to the composed max", l.MaxEndAheadSec, l.DefaultEndSec)
	}
	if l.AllowNoEnd || !l.UserChangesLimits || l.MaxWaitSec != 600 || l.PauseIdleAfterSec != 300 {
		t.Errorf("run limits = %+v", l.RunLimits)
	}
	wantOverlayErr(t, ValidateOverlay(base, limitsOverlay(types.LimitsOverlay{MaxConcurrentRuns: ptr(8)})), ReasonOverlayInvalid, "max_concurrent_runs")
	_, _, err := ApplyOverlay(base, limitsOverlay(types.LimitsOverlay{MaxCPUMillis: ptr(-1)}))
	wantOverlayErr(t, err, ReasonOverlayInvalid, "max_cpu_millis")
	_, _, err = ApplyOverlay(base, limitsOverlay(types.LimitsOverlay{AutonomyRubric: &types.AutonomyRubric{EgressOpen: "L9"}}))
	wantOverlayErr(t, err, ReasonOverlayInvalid, "autonomy_rubric")
}

func TestMeetRunModelBudget(t *testing.T) {
	for _, tc := range []struct {
		name             string
		base, overlay    int
		wantTokens, want int
	}{
		{"0 base with 500 overlay gives 500", 0, 500, 500, 500},
		{"500 base with 300 overlay gives 300", 500, 300, 300, 300},
		{"500 base with 0 overlay is kept", 500, 0, 500, 500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := Authority{Limits: types.GovernanceLimits{MaxRunModelTokens: tc.base, MaxRunModelRequestsPerMinute: tc.base}}
			got := mustApply(t, base, limitsOverlay(types.LimitsOverlay{
				MaxRunModelTokens: ptr(tc.overlay), MaxRunModelRequestsPerMinute: ptr(tc.overlay)}))
			if got.Limits.MaxRunModelTokens != tc.wantTokens || got.Limits.MaxRunModelRequestsPerMinute != tc.want {
				t.Errorf("limits = %d tokens, %d per minute; want %d and %d",
					got.Limits.MaxRunModelTokens, got.Limits.MaxRunModelRequestsPerMinute, tc.wantTokens, tc.want)
			}
		})
	}
	base := Authority{Limits: types.GovernanceLimits{MaxRunModelTokens: 300, MaxRunModelRequestsPerMinute: 30}}
	wantOverlayErr(t, ValidateOverlay(base, limitsOverlay(types.LimitsOverlay{MaxRunModelTokens: ptr(500)})), ReasonOverlayInvalid, "max_run_model_tokens")
	wantOverlayErr(t, ValidateOverlay(base, limitsOverlay(types.LimitsOverlay{MaxRunModelRequestsPerMinute: ptr(60)})), ReasonOverlayInvalid, "max_run_model_requests_per_minute")
	_, _, err := ApplyOverlay(base, limitsOverlay(types.LimitsOverlay{MaxRunModelTokens: ptr(-1)}))
	wantOverlayErr(t, err, ReasonOverlayInvalid, "max_run_model_tokens")
	_, _, err = ApplyOverlay(base, limitsOverlay(types.LimitsOverlay{MaxRunModelRequestsPerMinute: ptr(-1)}))
	wantOverlayErr(t, err, ReasonOverlayInvalid, "max_run_model_requests_per_minute")
}

func TestMeetGuardrailLocksOnlyTighten(t *testing.T) {
	locked := Authority{Limits: types.GovernanceLimits{AutonomyRubric: &types.AutonomyRubric{AgentGuardrailLocks: true}}}
	got := mustApply(t, locked, limitsOverlay(types.LimitsOverlay{AutonomyRubric: &types.AutonomyRubric{EgressOpen: types.AutonomyL1}}))
	if r := got.Limits.AutonomyRubric; r == nil || !r.AgentGuardrailLocks || r.EgressOpen != types.AutonomyL1 {
		t.Errorf("rubric = %+v: an overlay that does not mention the lock must keep the base's", r)
	}
	got = mustApply(t, Authority{}, limitsOverlay(types.LimitsOverlay{AutonomyRubric: &types.AutonomyRubric{AgentGuardrailLocks: true}}))
	if r := got.Limits.AutonomyRubric; r == nil || !r.AgentGuardrailLocks {
		t.Errorf("rubric = %+v: an overlay may turn the lock on", r)
	}
}

func TestMeetDefaultsClampWhenTheMaxTightens(t *testing.T) {
	base := Authority{Limits: types.GovernanceLimits{RunLimits: types.RunLimits{MaxWaitSec: 900, DefaultWaitSec: 900}}}
	got := mustApply(t, base, limitsOverlay(types.LimitsOverlay{MaxWaitSec: ptr(300)}))
	if got.Limits.DefaultWaitSec != 300 {
		t.Errorf("default_wait_sec = %d, want 300: a default past its max is a result the writer refuses", got.Limits.DefaultWaitSec)
	}
}

func TestMeetLeavesTheBaseAlone(t *testing.T) {
	base := Authority{Ceiling: types.RunPolicySpec{
		AllowedDomains: []string{"a.example"}, DeniedDomains: []string{"x.example"},
		WorkspaceMounts: []types.WorkspaceMount{{Source: "/a", Target: "/w"}}, PushRules: &types.PushRulesSpec{DenyPaths: []string{"a"}},
	}, Limits: types.GovernanceLimits{AutonomyRubric: &types.AutonomyRubric{EgressOpen: types.AutonomyL1}}}
	before := cloneAuthority(base)
	got := mustApply(t, base, Overlay{
		Ceiling: types.CeilingOverlay{
			AllowedDomains: &[]string{}, DeniedDomains: &[]string{"y.example"},
			PushRules: &types.PushRulesOverlay{DenyPaths: &[]string{"b"}},
		},
		Limits: types.LimitsOverlay{AutonomyRubric: &types.AutonomyRubric{EgressOpen: types.AutonomyL0}},
	})
	got.Ceiling.DeniedDomains[0] = "mutated"
	got.Ceiling.PushRules.DenyPaths[0] = "mutated"
	got.Limits.AutonomyRubric.EgressOpen = types.AutonomyL3
	got.Ceiling.WorkspaceMounts[0].Source = "mutated"
	if !sameJSON(base, before) {
		t.Errorf("ApplyOverlay changed its base argument: %+v", base)
	}
}

func TestMeetEmptyOverlayIsTheBase(t *testing.T) {
	base := Authority{Ceiling: types.RunPolicySpec{
		AllowedDomains: []string{"b.example", "a.example"}, FirstUseHoldSeconds: 0, MaxHolds: 0,
		Resources: &types.ResourceLimits{CPUMillis: 64000}, PushRules: &types.PushRulesSpec{DenyPaths: []string{"z", "a"}},
	}, Limits: types.GovernanceLimits{MaxCPUMillis: 0}}
	got, warns, err := ApplyOverlay(base, Overlay{})
	if err != nil || len(warns) != 0 {
		t.Fatalf("err %v warns %v", err, warns)
	}
	if !sameJSON(got, base) {
		t.Errorf("an empty overlay changed the base:\n got %+v\nbase %+v", got, base)
	}
}

// A wildcard suffix can match the dotted text of an address ("*.0.5" matches
// "10.0.0.5" in the proxy's host verdict) without ever granting the trust an
// EXACT entry gets over the private-address guard. An exact literal IP is
// therefore covered by an equal exact entry and by nothing else.
func TestMeetLiteralIPIsNotCoveredByAWildcard(t *testing.T) {
	base := Authority{Ceiling: types.RunPolicySpec{AllowedDomains: []string{"*.0.5"}}}
	ov := overlayOf(types.CeilingOverlay{AllowedDomains: &[]string{"10.0.0.5"}})
	wantOverlayErr(t, ValidateOverlay(base, ov), ReasonOverlayInvalid, "allowed_domains")
	if got := mustApply(t, base, ov); len(got.Ceiling.AllowedDomains) != 0 {
		t.Errorf("allowed_domains = %v: a literal IP must never come out of a wildcard", got.Ceiling.AllowedDomains)
	}
}

func TestOverlayDuplicateToolRule(t *testing.T) {
	base := Authority{Ceiling: types.RunPolicySpec{ToolRules: []types.ToolRule{{Tool: "*", Effect: types.ToolAllow}}}}
	dup := overlayOf(types.CeilingOverlay{ToolRules: &[]types.ToolRule{{Tool: "Bash", Effect: types.ToolDeny}, {Tool: "Bash", Effect: types.ToolAllow}}})
	err := ValidateOverlay(base, dup)
	var oe *OverlayError
	if !errors.As(err, &oe) || oe.Reason != ReasonOverlayInvalid || oe.Field != "tool_rules" {
		t.Fatalf("ValidateOverlay = %v, want a governance_overlay_invalid refusal on tool_rules", err)
	}
	got, warns, err := ApplyOverlay(base, dup)
	if err != nil || len(warns) == 0 {
		t.Fatalf("ApplyOverlay = %v, %v, want the stored overlay to keep resolving with a warning", warns, err)
	}
	if e := effectFor(toolEffects(got.Ceiling.ToolRules), "Bash"); e != types.ToolAllow {
		t.Errorf("Bash = %v, want the last rule's effect", e)
	}
}
