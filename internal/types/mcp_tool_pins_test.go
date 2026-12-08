// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package types_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

func TestMCPToolDescriptorDigest(t *testing.T) {
	const base = `{"name":"read","description":"Reads a file","inputSchema":{"type":"object","properties":{"path":{"type":"string"}}},"annotations":{"readOnlyHint":true}}`
	want, err := types.MCPToolDescriptorDigest(json.RawMessage(base))
	if err != nil {
		t.Fatal(err)
	}
	if !types.ValidMCPToolPinDigest(want) {
		t.Fatalf("digest %q is not a valid pin", want)
	}
	same := map[string]string{
		"key order and spacing": `{ "annotations" : {"readOnlyHint":true}, "inputSchema":{"properties":{"path":{"type":"string"}},"type":"object"}, "description":"Reads a file", "name":"read" }`,
		"_meta added":           `{"name":"read","description":"Reads a file","inputSchema":{"type":"object","properties":{"path":{"type":"string"}}},"annotations":{"readOnlyHint":true},"_meta":{"seen":123}}`,
		"_meta changed":         `{"_meta":{"seen":456},"name":"read","description":"Reads a file","inputSchema":{"type":"object","properties":{"path":{"type":"string"}}},"annotations":{"readOnlyHint":true}}`,
	}
	for name, entry := range same {
		got, err := types.MCPToolDescriptorDigest(json.RawMessage(entry))
		if err != nil || got != want {
			t.Errorf("%s: got %q, %v; want %q", name, got, err, want)
		}
	}
	changed := map[string]string{
		"description": `{"name":"read","description":"Reads any file","inputSchema":{"type":"object","properties":{"path":{"type":"string"}}},"annotations":{"readOnlyHint":true}}`,
		"inputSchema": `{"name":"read","description":"Reads a file","inputSchema":{"type":"object","properties":{"path":{"type":"number"}}},"annotations":{"readOnlyHint":true}}`,
		"annotations": `{"name":"read","description":"Reads a file","inputSchema":{"type":"object","properties":{"path":{"type":"string"}}},"annotations":{"readOnlyHint":false}}`,
		"title added": `{"name":"read","title":"Read","description":"Reads a file","inputSchema":{"type":"object","properties":{"path":{"type":"string"}}},"annotations":{"readOnlyHint":true}}`,
		"name":        `{"name":"write","description":"Reads a file","inputSchema":{"type":"object","properties":{"path":{"type":"string"}}},"annotations":{"readOnlyHint":true}}`,
	}
	for name, entry := range changed {
		got, err := types.MCPToolDescriptorDigest(json.RawMessage(entry))
		if err != nil || got == want {
			t.Errorf("%s: got %q, %v; want a digest other than %q", name, got, err, want)
		}
	}
	for name, entry := range map[string]string{
		"repeated key":        `{"name":"read","name":"write"}`,
		"repeated nested key": `{"name":"read","inputSchema":{"a":1,"a":2}}`,
		"array":               `[{"name":"read"}]`,
		"string":              `"read"`,
		"null":                `null`,
		"trailing data":       `{"name":"read"} {}`,
		"empty":               ``,
	} {
		if got, err := types.MCPToolDescriptorDigest(json.RawMessage(entry)); err == nil {
			t.Errorf("%s: got digest %q, want an error", name, got)
		}
	}
}

func TestValidateMCPToolPins(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	tooMany := map[string]string{}
	for i := 0; i <= types.MaxComponentMCPToolPins; i++ {
		tooMany[fmt.Sprintf("t%d", i)] = digest
	}
	atCap := map[string]string{}
	for i := 0; i < types.MaxComponentMCPToolPins; i++ {
		atCap[fmt.Sprintf("t%d", i)] = digest
	}
	for name, tc := range map[string]struct {
		pins map[string]string
		bad  string // a substring of the error; empty for good
	}{
		"none":                {nil, ""},
		"one":                 {map[string]string{"read_file": digest}, ""},
		"at the cap":          {atCap, ""},
		"128-byte name":       {map[string]string{strings.Repeat("n", 128): digest}, ""},
		"over the cap":        {tooMany, "at most 512"},
		"empty name":          {map[string]string{"": digest}, `tool name ""`},
		"name with a space":   {map[string]string{"read file": digest}, `"read file"`},
		"129-byte name":       {map[string]string{strings.Repeat("n", 129): digest}, "tool name"},
		"non-ASCII name":      {map[string]string{"lés": digest}, "tool name"},
		"digest without algo": {map[string]string{"t": strings.Repeat("a", 64)}, `"t"`},
		"upper-case digest":   {map[string]string{"t": "sha256:" + strings.Repeat("A", 64)}, `"t"`},
		"short digest":        {map[string]string{"t": "sha256:abc"}, `"t"`},
	} {
		err := types.ValidateMCPToolPins(tc.pins)
		switch {
		case tc.bad == "" && err != nil:
			t.Errorf("%s: %v", name, err)
		case tc.bad != "" && (err == nil || !strings.Contains(err.Error(), tc.bad)):
			t.Errorf("%s: got %v, want an error with %q", name, err, tc.bad)
		}
	}
}

// TestComponentMCP_ToolPins: both transports carry pins and a bad pin is refused at save, the error naming mcp.tool_pins.
func TestComponentMCP_ToolPins(t *testing.T) {
	digest := "sha256:" + strings.Repeat("0", 64)
	remote := mcpDef("https://mcp.corp.example/mcp", "mcp.corp.example")
	local := localMCP("npx", "-y", "srv@1.0.0")
	for name, d := range map[string]types.ComponentDefinition{"http": remote, "stdio": local} {
		d.MCP.ToolPins = map[string]string{"read": digest}
		for _, person := range []bool{false, true} {
			if err := d.Validate(proxy.ValidDomainEntry, person); err != nil {
				t.Errorf("%s, person=%v: %v", name, person, err)
			}
		}
		d.MCP.ToolPins = map[string]string{"read": "sha256:nothex"}
		if err := d.Validate(proxy.ValidDomainEntry, true); err == nil || !strings.HasPrefix(err.Error(), "mcp.tool_pins") {
			t.Errorf("%s: a bad digest got %v, want an mcp.tool_pins error", name, err)
		}
	}
}
