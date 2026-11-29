// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"strings"
	"testing"
)

// TestPolicyRenderRefusesAnEmptySpec: blank input, a comment-only file, `null` and `{"spec": null}` are a
// missing or truncated source, not a policy that sets nothing; `{}` is that policy.
func TestPolicyRenderRefusesAnEmptySpec(t *testing.T) {
	for name, stdin := range map[string]string{
		"blank":        "",
		"comment only": "# only a comment\n",
		"null":         "null\n",
		"spec null":    "{\"spec\": null}",
	} {
		_, _, err := runCLI(t, stdin, "policy", "render", "-f", "-")
		if err == nil || !strings.Contains(err.Error(), "the policy spec is empty or null") {
			t.Errorf("%s: err = %v, want it to say the policy spec is empty or null", name, err)
		}
	}
	out, _, err := runCLI(t, "{}", "policy", "render", "-f", "-")
	if err != nil || strings.TrimSpace(out) == "" {
		t.Errorf("{}: out=%q err=%v, want the zero spec and exit 0", out, err)
	}
}
