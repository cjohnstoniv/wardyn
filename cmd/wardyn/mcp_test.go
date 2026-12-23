// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// runMCPPin runs `wardyn mcp pin args...` with in as stdin and answers what it printed.
func runMCPPin(t *testing.T, in string, args ...string) (string, error) {
	t.Helper()
	root := rootCmd()
	root.SetArgs(append([]string{"mcp", "pin"}, args...))
	root.SetIn(strings.NewReader(in))
	var out strings.Builder
	root.SetOut(&out)
	root.SetErr(&strings.Builder{})
	err := root.Execute()
	return out.String(), err
}

const (
	pinToolB = `{"name":"b","description":"second","inputSchema":{"type":"object"},"_meta":{"seen":1}}`
	pinToolA = `{"name":"a","description":"first","inputSchema":{"type":"object","properties":{"x":{"type":"string"}}}}`
)

// A tool list gives the same pins in the three shapes it can be saved in, sorted by name, each digest the one
// the proxy computes.
func TestMCPPinPrintsSortedPins(t *testing.T) {
	tools := "[" + pinToolB + "," + pinToolA + "]"
	dir := t.TempDir()
	file := filepath.Join(dir, "tools.json")
	if err := os.WriteFile(file, []byte(`{"jsonrpc":"2.0","id":3,"result":{"tools":`+tools+`}}`), 0o600); err != nil {
		t.Fatal(err)
	}

	want := fmt.Sprintf("{\n  \"tool_pins\": {\n    \"a\": %q,\n    \"b\": %q\n  }\n}\n",
		mustToolDigest(t, pinToolA), mustToolDigest(t, pinToolB))
	for name, run := range map[string]func() (string, error){
		"json-rpc message on stdin": func() (string, error) {
			return runMCPPin(t, `{"jsonrpc":"2.0","id":3,"result":{"tools":`+tools+`}}`)
		},
		"result object on stdin": func() (string, error) { return runMCPPin(t, `{"tools":`+tools+`}`) },
		"bare array on stdin":    func() (string, error) { return runMCPPin(t, tools) },
		"file":                   func() (string, error) { return runMCPPin(t, "", file) },
	} {
		t.Run(name, func(t *testing.T) {
			got, err := run()
			if err != nil {
				t.Fatalf("pin failed: %v", err)
			}
			if got != want {
				t.Errorf("output = %q, want %q", got, want)
			}
		})
	}
}

// A pin ignores the entry's _meta member, as the proxy's digest does.
func TestMCPPinIgnoresMeta(t *testing.T) {
	a, err := runMCPPin(t, `[{"name":"t","description":"d","_meta":{"n":1}}]`)
	if err != nil {
		t.Fatal(err)
	}
	b, err := runMCPPin(t, `[{"_meta":{"n":2},"description":"d","name":"t"}]`)
	if err != nil {
		t.Fatal(err)
	}
	if a != b {
		t.Errorf("pins differ on _meta alone: %q vs %q", a, b)
	}
}

// An entry with no readable name, or whose name key is ambiguous, is an error that names its index.
func TestMCPPinRefusesNamelessEntry(t *testing.T) {
	for name, in := range map[string]string{
		"no name":             `[{"name":"a"},{"description":"x"}]`,
		"name not a string":   `[{"name":"a"},{"name":7}]`,
		"case-variant name":   `[{"name":"a"},{"name":"a","Name":"b"}]`,
		"only a case-variant": `[{"name":"a"},{"Name":"b"}]`,
		"repeated name key":   `[{"name":"a"},{"name":"b","name":"c"}]`,
		"entry not an object": `[{"name":"a"},"b"]`,
	} {
		t.Run(name, func(t *testing.T) {
			out, err := runMCPPin(t, in)
			if err == nil {
				t.Fatalf("pin accepted %s and printed %q", in, out)
			}
			if !strings.Contains(err.Error(), "tool 1") {
				t.Errorf("error %q does not name entry 1", err)
			}
			if out != "" {
				t.Errorf("a refusal printed %q", out)
			}
		})
	}
}

// Two entries with one name, an entry whose key repeats below the top level, and input that is no tool list are
// each refused.
func TestMCPPinRefusesAmbiguousInput(t *testing.T) {
	for name, in := range map[string]string{
		"same name twice":       `[{"name":"a"},{"name":"a","description":"x"}]`,
		"repeated nested key":   `[{"name":"a","inputSchema":{"type":"x","type":"y"}}]`,
		"no tools":              `{"result":{}}`,
		"error answer":          `{"jsonrpc":"2.0","id":1,"error":{"code":-1,"message":"no"}}`,
		"result is case-varied": `{"Result":{"tools":[]},"result":{"tools":[]}}`,
		"tools not an array":    `{"tools":{"name":"a"}}`,
		"tools null":            `{"tools":null}`,
		"result tools null":     `{"result":{"tools":null}}`,
		"trailing data":         `[{"name":"a"}] []`,
		"empty input":           ``,
	} {
		t.Run(name, func(t *testing.T) {
			if out, err := runMCPPin(t, in); err == nil {
				t.Fatalf("pin accepted %s and printed %q", in, out)
			}
		})
	}
}

// More than 512 tools is refused; exactly 512 is pinned.
func TestMCPPinOver512(t *testing.T) {
	list := func(n int) string {
		entries := make([]string, n)
		for i := range entries {
			entries[i] = fmt.Sprintf(`{"name":"tool%d"}`, i)
		}
		return "[" + strings.Join(entries, ",") + "]"
	}
	out, err := runMCPPin(t, list(types.MaxComponentMCPToolPins))
	if err != nil {
		t.Fatalf("512 tools refused: %v", err)
	}
	var got struct {
		ToolPins map[string]string `json:"tool_pins"`
	}
	if err := json.Unmarshal([]byte(out), &got); err != nil || len(got.ToolPins) != types.MaxComponentMCPToolPins {
		t.Fatalf("512 tools gave %d pins, err %v", len(got.ToolPins), err)
	}
	if out, err := runMCPPin(t, list(types.MaxComponentMCPToolPins+1)); err == nil {
		t.Fatalf("513 tools accepted, printed %d bytes", len(out))
	}
}

func mustToolDigest(t *testing.T, entry string) string {
	t.Helper()
	d, err := types.MCPToolDescriptorDigest(json.RawMessage(entry))
	if err != nil {
		t.Fatal(err)
	}
	return d
}
