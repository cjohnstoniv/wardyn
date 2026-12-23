// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// maxMCPPinInput is the most a tool list the pin command reads can hold.
const maxMCPPinInput = 10 << 20

// mcpCmd is `wardyn mcp`: commands about MCP servers that need no control plane.
func mcpCmd() *cobra.Command {
	cmd := subcommandGroup(&cobra.Command{
		Use:   "mcp",
		Short: "Work with MCP servers' tools",
	})
	cmd.AddCommand(mcpPinCmd())
	return cmd
}

// mcpPinCmd prints the tool pins of one saved tools/list answer. It reads a file, or standard input, and
// uses no sign-in: the pins are a digest of text the server already gave.
func mcpPinCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "pin [file]",
		Short: "Print the tool_pins of a saved MCP tool list, for a component's mcp block",
		Long: "Reads one tools/list answer (the JSON-RPC message, its result object, or the bare tools array) from the file,\n" +
			"or from standard input, and prints {\"tool_pins\": {...}}: each tool's name and the digest of its whole entry\n" +
			"except its _meta member. The proxy computes the same digest, so a pinned tool is shown to a run only while\n" +
			"the server still sends exactly this entry.",
		Example: "  wardyn mcp pin tools.json",
		Args:    cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			raw, err := readMCPPinInput(cmd.InOrStdin(), args)
			if err != nil {
				return err
			}
			pins, err := mcpToolPins(raw)
			if err != nil {
				return usageError(err)
			}
			enc := json.NewEncoder(cmd.OutOrStdout())
			enc.SetEscapeHTML(false)
			enc.SetIndent("", "  ")
			return enc.Encode(map[string]map[string]string{"tool_pins": pins})
		},
	}
}

// readMCPPinInput reads the named file, or stdin when none is named, and refuses more than maxMCPPinInput bytes.
func readMCPPinInput(stdin io.Reader, args []string) ([]byte, error) {
	r := stdin
	if len(args) == 1 {
		f, err := os.Open(args[0])
		if err != nil {
			return nil, err
		}
		defer f.Close()
		r = f
	}
	raw, err := io.ReadAll(io.LimitReader(r, maxMCPPinInput+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxMCPPinInput {
		return nil, usageError(fmt.Errorf("the tool list is over %d MiB", maxMCPPinInput>>20))
	}
	return raw, nil
}

// mcpToolPins is each tool's name and descriptor digest from raw, which is a tools/list JSON-RPC message, its
// result object, or the tools array itself.
func mcpToolPins(raw []byte) (map[string]string, error) {
	tools, err := mcpPinTools(raw)
	if err != nil {
		return nil, err
	}
	var entries []json.RawMessage
	if t := bytes.TrimSpace(tools); len(t) == 0 || t[0] != '[' || json.Unmarshal(t, &entries) != nil { // as the proxy's list filter
		return nil, errors.New("the tools are not an array")
	}
	if len(entries) > types.MaxComponentMCPToolPins {
		return nil, fmt.Errorf("%d tools; at most %d can be pinned", len(entries), types.MaxComponentMCPToolPins)
	}
	pins := make(map[string]string, len(entries))
	seen := make(map[string]int, len(entries))
	for i, e := range entries {
		name, ok := mcpPinEntryName(e)
		if !ok {
			return nil, fmt.Errorf("tool %d has no name that is exactly one string member \"name\"", i)
		}
		if first, dup := seen[name]; dup {
			return nil, fmt.Errorf("tools %d and %d are both named %q", first, i, name)
		}
		seen[name] = i
		digest, err := types.MCPToolDescriptorDigest(e)
		if err != nil {
			return nil, fmt.Errorf("tool %d (%q): %w", i, name, err)
		}
		pins[name] = digest
	}
	if err := types.ValidateMCPToolPins(pins); err != nil {
		return nil, err
	}
	return pins, nil
}

// mcpPinTools is the tools array's JSON: the array itself, or the "tools" of the object, or of the object's
// "result" when it has one.
func mcpPinTools(raw []byte) (json.RawMessage, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) > 0 && raw[0] == '[' {
		return raw, nil
	}
	obj, err := mcpPinKeys(raw, "result", "tools")
	if err != nil {
		return nil, fmt.Errorf("the input is not a tool list: %w", err)
	}
	if res, ok := obj["result"]; ok {
		if obj, err = mcpPinKeys(res, "tools"); err != nil {
			return nil, fmt.Errorf("the input's result is not a tool list: %w", err)
		}
	}
	tools, ok := obj["tools"]
	if !ok {
		return nil, errors.New("the input has no tools")
	}
	return tools, nil
}

// mcpPinEntryName is a tool entry's name when the entry gives exactly one string, read the way the proxy's list
// filter reads it.
func mcpPinEntryName(entry json.RawMessage) (string, bool) {
	obj, err := mcpPinKeys(entry, "name")
	if err != nil {
		return "", false
	}
	var name string
	if json.Unmarshal(obj["name"], &name) != nil {
		return "", false
	}
	return name, true
}

// mcpPinKeys decodes a JSON object, refusing one that spells any of names with different case or gives it
// twice, or that is followed by more data. It matches the proxy's exactKeys.
func mcpPinKeys(raw json.RawMessage, names ...string) (map[string]json.RawMessage, error) {
	notObject := errors.New("not a JSON object")
	dec := json.NewDecoder(bytes.NewReader(raw))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, notObject
	}
	obj := map[string]json.RawMessage{}
	for dec.More() {
		t, err := dec.Token()
		k, ok := t.(string)
		var v json.RawMessage
		if err != nil || !ok || dec.Decode(&v) != nil {
			return nil, notObject
		}
		for _, n := range names {
			if _, dup := obj[k]; strings.EqualFold(k, n) && (k != n || dup) {
				return nil, fmt.Errorf("ambiguous key %q", k)
			}
		}
		obj[k] = v
	}
	if t, err := dec.Token(); err != nil || t != json.Delim('}') {
		return nil, notObject
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, notObject
	}
	return obj, nil
}
