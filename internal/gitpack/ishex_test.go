// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package gitpack

import "testing"

// IsHex is a non-empty run of lowercase hex digits, the one spelling of an object id every caller checks.
func TestIsHex(t *testing.T) {
	for in, want := range map[string]bool{"": false, "0": true, "abc": true, "0123456789abcdef": true, "ABC": false, "xyz": false, "ab cd": false, "ab\n": false} {
		if got := IsHex(in); got != want {
			t.Errorf("IsHex(%q) = %v, want %v", in, got, want)
		}
	}
}
