// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"strings"
	"testing"
)

// WARDYN_AWS_SIGNIN boots as server or sandbox in any case; empty or unset
// takes the default, sandbox; anything else refuses boot naming both values.
func TestResolveAWSSignIn(t *testing.T) {
	ptr := func(s string) *string { return &s }
	for _, tc := range []struct {
		name   string
		raw    *string
		server bool
	}{
		{"unset flag", nil, false},
		{"empty", ptr(""), false},
		{"blank", ptr("  "), false},
		{"sandbox", ptr("sandbox"), false},
		{"server", ptr("server"), true},
		{"server in another case", ptr(" Server "), true},
	} {
		got, err := resolveAWSSignIn(&bootFlags{awsSignIn: tc.raw})
		if err != nil || got != tc.server {
			t.Errorf("%s: got %v, %v, want %v", tc.name, got, err, tc.server)
		}
	}
	for _, raw := range []string{"on", "sandboxed", "wardynd"} {
		_, err := resolveAWSSignIn(&bootFlags{awsSignIn: &raw})
		if err == nil || !strings.Contains(err.Error(), "refusing to start") || !strings.Contains(err.Error(), "WARDYN_AWS_SIGNIN="+raw) ||
			!strings.Contains(err.Error(), "server") || !strings.Contains(err.Error(), "sandbox") {
			t.Errorf("%q: err = %v, want a boot refusal naming the value, server and sandbox", raw, err)
		}
	}
}
