// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestRunContextFlagsAreSentAsTheRequestFields: --client and --environment are the request's client and
// environment, and no flag sends neither key.
func TestRunContextFlagsAreSentAsTheRequestFields(t *testing.T) {
	sent := func(args ...string) map[string]any {
		t.Helper()
		srv := newCmdServer(t, http.StatusOK, types.AgentRun{ID: uuid.New(), State: types.RunPending})
		if err := execCmd(t, append([]string{"run", "--agent", "claude-code", "--url", srv.URL, "--token", "t"}, args...)...); err != nil {
			t.Fatal(err)
		}
		var raw map[string]any
		if err := json.Unmarshal(srv.last().body, &raw); err != nil {
			t.Fatal(err)
		}
		return raw
	}
	if raw := sent("--client", "acme", "--environment", "prod"); raw["client"] != "acme" || raw["environment"] != "prod" {
		t.Errorf("--client and --environment sent %v", raw)
	}
	if raw := sent(); raw["client"] != nil || raw["environment"] != nil {
		t.Errorf("no flag sent %v; want no client or environment", raw)
	}
}

// TestRunFileTakesTheRunContextFromTheFlags: a document cannot carry a client or environment (template fields
// the door excludes), so the flags stand beside --file and reach the create request.
func TestRunFileTakesTheRunContextFromTheFlags(t *testing.T) {
	rig := runFileRig(t)
	file := writeTemplateFile(t, "run.yaml", runDocYAML)
	if _, err := rig.run(t, "run", "--file", file, "--client", "acme"); err != nil {
		t.Fatal(err)
	}
	if sent := rig.sent(runsPath); len(sent) != 1 || !strings.Contains(sent[0], `"client":"acme"`) {
		t.Errorf("create requests = %q; want client acme", sent)
	}
}
