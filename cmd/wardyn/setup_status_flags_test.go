// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"net/http"
	"strings"
	"testing"
)

// TestSetupStatusRefusesJSONWithPreUpgrade: --pre-upgrade prints plain text and reads no server, so
// --json beside it is refused, naming both flags, with nothing on stdout.
func TestSetupStatusRefusesJSONWithPreUpgrade(t *testing.T) {
	rig := newRouteRig(t, map[string]func(http.ResponseWriter, []byte){})
	out, err := rig.run(t, "setup", "status", "--json", "--pre-upgrade")
	if err == nil || !strings.Contains(err.Error(), "json") || !strings.Contains(err.Error(), "pre-upgrade") {
		t.Fatalf("err = %v, want it to name --json and --pre-upgrade", err)
	}
	if out != "" {
		t.Errorf("stdout = %q, want nothing", out)
	}
}
