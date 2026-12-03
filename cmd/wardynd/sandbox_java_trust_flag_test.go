// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"regexp"
	"testing"
)

// TestBootFlags_SandboxJavaTrustDefault: WARDYN_SANDBOX_JAVA_TRUST is on unless set false, and main.go hands it to
// api.Config.
func TestBootFlags_SandboxJavaTrustDefault(t *testing.T) {
	oldArgs := os.Args
	t.Cleanup(func() { os.Args = oldArgs })
	for _, c := range []struct {
		name string
		env  *string
		want bool
	}{{"unset", nil, true}, {"true", ptr("true"), true}, {"false", ptr("false"), false}} {
		t.Run(c.name, func(t *testing.T) {
			ensureUnset(t, "WARDYN_SANDBOX_JAVA_TRUST")
			if c.env != nil {
				t.Setenv("WARDYN_SANDBOX_JAVA_TRUST", *c.env)
			}
			os.Args = []string{"wardynd-test"}
			resetFlags(t)
			if got := *parseBootFlags().sandboxJavaTrust; got != c.want {
				t.Fatalf("reads as %v, want %v", got, c.want)
			}
		})
	}
	src, err := os.ReadFile("main.go")
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`(?m)^\s*SandboxJavaTrust:\s+\*f\.sandboxJavaTrust,$`).Match(src) {
		t.Error("main.go no longer sets api.Config.SandboxJavaTrust from the flag")
	}
}
