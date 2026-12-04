// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package composer

import (
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

func kernelSpec(e types.KernelEnforce) types.RunPolicySpec {
	return types.RunPolicySpec{MinConfinementClass: types.CC2, Kernel: &types.KernelControls{Enforce: e}}
}

// TestKernelEnforceClampLeqMeet: "on" only narrows. A ceiling with it turns a proposal on, a spec without it
// is looser than one with it, and an overlay can add it but never drop it.
func TestKernelEnforceClampLeqMeet(t *testing.T) {
	const on, off = types.KernelEnforceOn, types.KernelEnforceOff
	for _, tc := range []struct {
		proposed, ceiling types.KernelEnforce
		warns             int
	}{
		{"", on, 0}, {off, on, 1}, {on, on, 0},
	} {
		out, warns := Clamp(kernelSpec(tc.proposed), kernelSpec(tc.ceiling), types.GovernanceLimits{})
		if !out.Kernel.EnforceOn() || len(warns) != tc.warns {
			t.Errorf("Clamp(%q under on) = %+v with %d warnings, want on with %d", tc.proposed, out.Kernel, len(warns), tc.warns)
		}
	}
	out, _ := Clamp(kernelSpec(on), kernelSpec(off), types.GovernanceLimits{})
	if !out.Kernel.EnforceOn() {
		t.Errorf("Clamp(on under off) = %+v, want on kept", out.Kernel)
	}
	for _, tc := range []struct {
		a, b types.KernelEnforce
		want bool
	}{
		{on, on, true}, {on, off, true}, {off, on, false}, {"", on, false}, {"", "", true}, {off, "", true},
	} {
		if got := Leq(kernelSpec(tc.a), kernelSpec(tc.b), types.GovernanceLimits{}, types.GovernanceLimits{}); got != tc.want {
			t.Errorf("Leq(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
	if Leq(types.RunPolicySpec{MinConfinementClass: types.CC2}, kernelSpec(on), types.GovernanceLimits{}, types.GovernanceLimits{}) {
		t.Error("a spec with no kernel block is looser than one that enforces")
	}
	for _, tc := range []struct {
		base, over types.KernelEnforce
		want       types.KernelEnforce
		bad, warns bool
	}{
		{"", on, on, false, false}, {off, on, on, false, false}, {on, on, on, false, false},
		{on, off, on, false, true}, {on, "", on, false, true}, {"", "maybe", "", true, false},
	} {
		got, warns, err := ApplyOverlay(Authority{Ceiling: kernelSpec(tc.base)}, Overlay{Ceiling: types.CeilingOverlay{Kernel: &types.KernelControls{Enforce: tc.over}}})
		if (err != nil) != tc.bad {
			t.Errorf("meet(%q, %q): err = %v, want refusal %v", tc.base, tc.over, err, tc.bad)
			continue
		}
		if (len(warns) > 0) != tc.warns {
			t.Errorf("meet(%q, %q) warnings = %q, want a widening note %v", tc.base, tc.over, warns, tc.warns)
		}
		if err == nil && got.Ceiling.Kernel.EnforceOn() != (tc.want == on) {
			t.Errorf("meet(%q, %q) = %+v, want %q", tc.base, tc.over, got.Ceiling.Kernel, tc.want)
		}
	}
}
