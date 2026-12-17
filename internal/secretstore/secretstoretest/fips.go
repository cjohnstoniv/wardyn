// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package secretstoretest

import (
	"context"
	"crypto/fips140"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

const fipsChildEnv = "WARDYN_TEST_FIPS_CHILD"

// UnderFIPSOnly re-runs the calling test in a child process started with
// GODEBUG=fips140=only (Go reads it only at process start). It returns true in
// the child, where the test runs, and false in the parent once the child passes.
//
//	if !secretstoretest.UnderFIPSOnly(t) {
//		return
//	}
func UnderFIPSOnly(t *testing.T) bool {
	t.Helper()
	if os.Getenv(fipsChildEnv) == "1" {
		if !fips140.Enforced() {
			t.Fatal("the child is not running with GODEBUG=fips140=only")
		}
		return true
	}
	// A child that hangs fails the test in two minutes instead of the suite.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^"+t.Name()+"$", "-test.count=1", "-test.v")
	cmd.Env = append(os.Environ(), "GODEBUG=fips140=only", fipsChildEnv+"=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%s under GODEBUG=fips140=only: %v\n%s", t.Name(), err, out)
	}
	if !strings.Contains(string(out), "--- PASS: "+t.Name()) {
		t.Fatalf("%s did not run under GODEBUG=fips140=only:\n%s", t.Name(), out)
	}
	return false
}
