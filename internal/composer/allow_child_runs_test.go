// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package composer

import (
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

func TestAllowChildRunsMeetsWithAND(t *testing.T) {
	on := Authority{Limits: types.GovernanceLimits{AllowChildRuns: true}}
	off := Authority{}
	for _, tc := range []struct {
		name     string
		base     Authority
		overlay  bool
		want     bool
		wantWarn bool
	}{
		{"true meet true", on, true, true, false},
		{"true meet false", on, false, false, false},
		{"false meet true", off, true, false, true},
	} {
		got, warns, err := ApplyOverlay(tc.base, limitsOverlay(types.LimitsOverlay{AllowChildRuns: ptr(tc.overlay)}))
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if got.Limits.AllowChildRuns != tc.want {
			t.Errorf("%s: AllowChildRuns = %v, want %v", tc.name, got.Limits.AllowChildRuns, tc.want)
		}
		if (len(warns) > 0) != tc.wantWarn {
			t.Errorf("%s: warnings = %v, want a widen warning: %v", tc.name, warns, tc.wantWarn)
		}
	}
}

func TestAllowChildRunsLeqAndOverlayOf(t *testing.T) {
	on := Authority{Limits: types.GovernanceLimits{AllowChildRuns: true}}
	off := Authority{}
	if Leq(on.Ceiling, off.Ceiling, on.Limits, off.Limits) {
		t.Error("Leq(true, false) = true, want false")
	}
	if !Leq(off.Ceiling, on.Ceiling, off.Limits, on.Limits) {
		t.Error("Leq(false, true) = false, want true")
	}
	if got := OverlayOf(off).Limits.AllowChildRuns; got == nil || *got {
		t.Errorf("OverlayOf(false) = %v, want *false", got)
	}
	if got := OverlayOf(on).Limits.AllowChildRuns; got != nil {
		t.Errorf("OverlayOf(true) = %v, want nil", got)
	}
}
