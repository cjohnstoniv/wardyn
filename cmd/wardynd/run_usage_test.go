// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"strings"
	"testing"
)

// The usage sampler runs on the sweeper leader only, under a sweep family, never as a bare goroutine: every replica
// applies readings through the same persisted state, but one reading per tick is all the substrates should be asked.
func TestRunUsage_LeaderOnly(t *testing.T) {
	b, err := os.ReadFile("boot_serve.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(b)
	if !strings.Contains(src, `leaderGo(rootCtx, leader, "run.usage.sampler", srv.RunUsageSampler)`) {
		t.Error(`boot_serve.go does not start the usage sampler with leaderGo(rootCtx, leader, "run.usage.sampler", ...)`)
	}
	if strings.Contains(src, `goSafe("run.usage`) {
		t.Error("the usage sampler is also started as a bare goroutine")
	}
	if _, ok := sweepFamily("run.usage.sampler"); !ok {
		t.Error("run.usage.sampler has no sweep family, so leaderGo refuses to run it")
	}
}

// WARDYN_RUN_USAGE is on unless set, and the flag reads the variable.
func TestRunUsage_FlagDefaultsOnAndReadsTheEnv(t *testing.T) {
	ensureUnset(t, "WARDYN_RUN_USAGE")
	if got := *defaultSweepFlags(t).runUsage; got != "on" {
		t.Errorf("-run-usage defaults to %q, want on", got)
	}
	t.Setenv("WARDYN_RUN_USAGE", "off")
	if got := *defaultSweepFlags(t).runUsage; got != "off" {
		t.Errorf("WARDYN_RUN_USAGE=off gives -run-usage %q, want off", got)
	}
}
