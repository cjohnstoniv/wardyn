// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package client_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/pkg/client"
)

// TestRunContext_WireName pins client and environment on the create request and on the run it returns.
func TestRunContext_WireName(t *testing.T) {
	body, err := json.Marshal(client.CreateRunRequest{Agent: "claude-code", Client: "acme", Environment: "prod"})
	if err != nil || !strings.Contains(string(body), `"client":"acme"`) || !strings.Contains(string(body), `"environment":"prod"`) {
		t.Errorf("request = %s (%v); want client and environment on the wire", body, err)
	}
	body, _ = json.Marshal(client.CreateRunRequest{Agent: "claude-code"})
	if strings.Contains(string(body), `"client"`) || strings.Contains(string(body), `"environment"`) {
		t.Errorf("request = %s; a request with none sends none", body)
	}
	var run client.AgentRun
	if err := json.Unmarshal([]byte(`{"client":"acme","environment":"prod"}`), &run); err != nil || run.Client != "acme" || run.Environment != "prod" {
		t.Errorf("run = %+v (%v); want Client acme and Environment prod", run, err)
	}
}
