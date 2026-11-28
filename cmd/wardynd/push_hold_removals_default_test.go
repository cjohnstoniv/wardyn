// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"regexp"
	"testing"
)

// TestPushHoldRemovalsDefaultsOn pins WARDYN_PUSH_HOLD_REMOVALS through the real flag parser: on when
// unset or empty, off only when set to false. It also pins the two lines that carry the reading to the
// run's proxy (main.go into api.Config, runs_dispatch.go into proxy.Config), whose hold path is shared
// by GitHub and Azure DevOps; each backend's hold on that setting is pinned in internal/egress/proxy
// (TestPushHoldRemovals_GitHub, TestPushHoldRemovals_AzureDevOps).
func TestPushHoldRemovalsDefaultsOn(t *testing.T) {
	oldArgs := os.Args
	t.Cleanup(func() { os.Args = oldArgs })
	off := "false"
	for _, c := range []struct {
		name string
		env  *string // nil: unset
		want bool
	}{
		{"unset", nil, true},
		{"empty", new(string), true},
		{"false", &off, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			ensureUnset(t, "WARDYN_PUSH_HOLD_REMOVALS")
			if c.env != nil {
				t.Setenv("WARDYN_PUSH_HOLD_REMOVALS", *c.env)
			}
			os.Args = []string{"wardynd-test"}
			resetFlags(t)
			if got := *parseBootFlags().pushHoldRemovals; got != c.want {
				t.Fatalf("WARDYN_PUSH_HOLD_REMOVALS (%s) reads as on=%v, want %v", c.name, got, c.want)
			}
		})
	}
	for _, c := range []struct{ file, pattern, msg string }{
		{"main.go", `(?m)^\s*PushHoldRemovals:\s+\*f\.pushHoldRemovals,$`, "main.go no longer sets api.Config.PushHoldRemovals from -push-hold-removals"},
		{"../../internal/api/runs_dispatch.go", `(?m)^\s*PushHoldRemovals:\s+pushHoldRemovalsFor\(s\.cfg\.PushHoldRemovals, policy, p\.PushRuleSets\),$`, "runs_dispatch.go no longer stamps proxy.Config.PushHoldRemovals through pushHoldRemovalsFor"},
	} {
		src, err := os.ReadFile(c.file)
		if err != nil {
			t.Fatal(err)
		}
		if !regexp.MustCompile(c.pattern).Match(src) {
			t.Error(c.msg)
		}
	}
}
