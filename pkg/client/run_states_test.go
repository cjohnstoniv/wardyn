// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package client

import (
	"os"
	"regexp"
	"testing"
)

// Every RunState the server can answer has an SDK constant, so a caller switching on state is never
// left without a name for QUEUED or whatever comes next. Both sides are read from source.
func TestRunStateConstantsCoverEveryServerState(t *testing.T) {
	server, err := os.ReadFile("../../internal/types/types.go")
	if err != nil {
		t.Fatal(err)
	}
	// RunPaused is declared in its own file: it is a read-only state, not a stored one.
	paused, err := os.ReadFile("../../internal/types/run_paused.go")
	if err != nil {
		t.Fatal(err)
	}
	sdk, err := os.ReadFile("types.go")
	if err != nil {
		t.Fatal(err)
	}
	names := regexp.MustCompile(`\b(Run\w+)\s+RunState\s*=\s*"[A-Z_]+"`).FindAllStringSubmatch(string(server), -1)
	if len(names) < 10 {
		t.Fatalf("found %d RunState constants in internal/types; the scan is stale", len(names))
	}
	// run_paused.go declares RunPaused as RunState("PAUSED"), not in the form types.go uses.
	names = append(names, regexp.MustCompile(`\b(Run\w+)\s*=\s*RunState\("[A-Z_]+"\)`).FindAllStringSubmatch(string(paused), -1)...)
	if len(names) == 0 || names[len(names)-1][1] != "RunPaused" {
		t.Fatal("found no RunPaused in internal/types/run_paused.go; the scan is stale")
	}
	for _, m := range names {
		if !regexp.MustCompile(`\b` + m[1] + `\s+= types\.` + m[1] + `\b`).Match(sdk) {
			t.Errorf("client has no constant %s = types.%s", m[1], m[1])
		}
	}
}
