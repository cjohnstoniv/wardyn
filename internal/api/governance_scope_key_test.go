// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import "testing"

// TestScopeIdentityNeverCollides: identities that differ only in where a subject's bytes end, or in
// which list holds them, get different keys, including subjects that hold the old separator bytes.
func TestScopeIdentityNeverCollides(t *testing.T) {
	pairs := [][2][2][]string{
		{{{"a\x1fb"}, nil}, {{"a", "b"}, nil}},
		{{{"a\x1e"}, nil}, {{"a"}, {"\x1e"}}},
		{{{"a"}, {"b"}}, {{"a\x1eb"}, nil}},
		{{nil, {"a\x1fb"}}, {nil, {"a", "b"}}},
		{{{"1:a"}, nil}, {{"1"}, {"a"}}},
		{{nil, nil}, {{""}, nil}},
	}
	for i, p := range pairs {
		a, b := scopeIdentity(p[0][0], p[0][1]), scopeIdentity(p[1][0], p[1][1])
		if a == b {
			t.Errorf("pair %d: %v and %v share the key %q", i, p[0], p[1], a)
		}
	}
	first, again := scopeIdentity([]string{"x"}, []string{"y"}), scopeIdentity([]string{"x"}, []string{"y"})
	if first != again {
		t.Error("the same identity gave two keys")
	}
}
