// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"strings"
	"testing"
)

// TestConfigRefusesBadMCPToolPins: a malformed pin stops the proxy at load, on a brokered server and on a
// relay server, and a well-formed one loads on both.
func TestConfigRefusesBadMCPToolPins(t *testing.T) {
	good := map[string]string{"read_file": "sha256:" + strings.Repeat("0", 64)}
	bad := map[string]string{"read_file": "sha256:XYZ"}
	remote := func(pins map[string]string) map[string]any {
		return map[string]any{"mcp_servers": []MCPServerConfig{{Key: "docs", URL: "https://mcp.example.com/mcp", ToolPins: pins}}}
	}
	relay := func(pins map[string]string) map[string]any {
		return map[string]any{"mcp_servers": []MCPServerConfig{{Key: "files", ToolPins: pins,
			Relay: &MCPRelayTarget{Addr: "10.88.0.3:8765", Token: strings.Repeat("a", 43)}}}}
	}
	for name, mk := range map[string]func(map[string]string) map[string]any{"brokered": remote, "relay": relay} {
		if _, err := LoadConfigBytes(baseConfigJSON(t, mk(good))); err != nil {
			t.Errorf("%s server, good pins: %v", name, err)
		}
		_, err := LoadConfigBytes(baseConfigJSON(t, mk(bad)))
		if err == nil || !strings.Contains(err.Error(), "config: mcp_servers[0].tool_pins:") {
			t.Errorf("%s server, bad digest: got %v, want a mcp_servers[0].tool_pins error", name, err)
		}
	}
}
