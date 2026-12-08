// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"maps"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestDispatchCarriesMCPToolPins: an admin's pins on a remote or a stdio MCP component reach the server's
// proxy entry, each server its own, and a server without pins gets none.
func TestDispatchCarriesMCPToolPins(t *testing.T) {
	pins := map[string]string{"read_file": "sha256:" + strings.Repeat("a", 64)}
	remote := types.ComponentDefinition{Hosts: []string{"mcp.corp.example"},
		MCP: &types.ComponentMCP{URL: "https://mcp.corp.example/mcp", Transport: types.ComponentMCPTransportHTTP, ToolPins: pins}}
	local := types.ComponentDefinition{Hosts: []string{"api.example.com"},
		MCP: &types.ComponentMCP{Transport: types.ComponentMCPTransportStdio, ToolPins: pins,
			Launch: &types.ComponentMCPLaunch{Command: "npx", Args: []string{"-y", "@example/mcp-files@1.4.2"}}}}
	plain := types.ComponentDefinition{Hosts: []string{"mcp.other.example"},
		MCP: &types.ComponentMCP{URL: "https://mcp.other.example/mcp", Transport: types.ComponentMCPTransportHTTP}}
	var comps runComponents
	for i, def := range []types.ComponentDefinition{remote, local, plain} {
		comps.attached = append(comps.attached, attachedComponent{snapshot: types.RunComponent{
			Name: string(rune('a' + i)), SelfDefined: true, Definition: def, MCPHarnesses: []string{"claude-code"}}})
	}
	d := comps.dispatch()
	if len(d.MCP) != 3 {
		t.Fatalf("dispatch kept %d servers, want 3", len(d.MCP))
	}
	var injections []runner.InjectionGrant
	out := dispatchMCP(d.MCP, withholding{}, &injections, "http://wardyn-proxy:3128", false, map[string]string{})
	if len(out.servers) != 3 {
		t.Fatalf("dispatchMCP kept %d servers, want 3", len(out.servers))
	}
	for i, wantPinned := range []bool{true, true, false} {
		got := out.servers[i].ToolPins
		if wantPinned && !maps.Equal(got, pins) || !wantPinned && len(got) != 0 {
			t.Errorf("server %d (%s): tool pins %v, want pinned=%v", i, out.servers[i].Key, got, wantPinned)
		}
	}
	// The entry holds its own copy: a later edit of the component's map does not move a dispatched pin.
	out.servers[0].ToolPins["read_file"] = "changed"
	if pins["read_file"] == "changed" {
		t.Error("the proxy entry shares the component's pin map")
	}
}
