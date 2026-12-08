// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package types

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
)

// MaxComponentMCPToolPins is the most tools one MCP server's pins can name.
const MaxComponentMCPToolPins = 512

// maxMCPToolPinNameBytes is the longest tool name a pin can carry.
const maxMCPToolPinNameBytes = 128

var mcpToolPinDigestRE = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// MCPToolDescriptorDigest is the digest of one tool entry from an MCP server's tools/list answer: "sha256:" and
// the hex SHA-256 of the entry in its canonical JSON form, without its top-level _meta member. The whole entry
// is hashed, not a list of its fields, so a member a later protocol revision adds is pinned too; _meta is
// protocol metadata a server may vary per answer, so it is left out. An entry that is not one JSON object, or that
// repeats a key at any depth, has no digest.
func MCPToolDescriptorDigest(entry json.RawMessage) (string, error) {
	canon, err := CanonicalJSON(entry)
	if err != nil {
		return "", err
	}
	if len(canon) == 0 || canon[0] != '{' {
		return "", errors.New("a tool entry is not a JSON object")
	}
	var members map[string]json.RawMessage
	if err := json.Unmarshal(canon, &members); err != nil {
		return "", fmt.Errorf("read tool entry: %w", err)
	}
	delete(members, "_meta")
	b, err := json.Marshal(members)
	if err != nil {
		return "", fmt.Errorf("write tool entry: %w", err)
	}
	if canon, err = CanonicalJSON(b); err != nil {
		return "", err
	}
	sum := sha256.Sum256(canon)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// ValidMCPToolPinDigest reports whether s is a digest MCPToolDescriptorDigest could answer.
func ValidMCPToolPinDigest(s string) bool {
	return mcpToolPinDigestRE.MatchString(s)
}

// ValidateMCPToolPins checks one server's tool pins: at most MaxComponentMCPToolPins, each name 1 to 128 bytes of
// printable ASCII with no space, each digest a sha256 digest. The error names the offending key.
func ValidateMCPToolPins(pins map[string]string) error {
	if len(pins) > MaxComponentMCPToolPins {
		return fmt.Errorf("%d tools are pinned; at most %d", len(pins), MaxComponentMCPToolPins)
	}
	for name, digest := range pins {
		if !validMCPToolPinName(name) {
			return fmt.Errorf("tool name %q is not 1 to %d printable ASCII characters without a space", name, maxMCPToolPinNameBytes)
		}
		if !ValidMCPToolPinDigest(digest) {
			return fmt.Errorf("the pin of %q is not sha256: and 64 lower-case hex digits", name)
		}
	}
	return nil
}

func validMCPToolPinName(name string) bool {
	if name == "" || len(name) > maxMCPToolPinNameBytes {
		return false
	}
	for i := 0; i < len(name); i++ {
		if name[i] <= ' ' || name[i] >= 0x7f {
			return false
		}
	}
	return true
}

// validateToolPins checks the server's pins; both transports carry them.
func (m ComponentMCP) validateToolPins() error {
	if err := ValidateMCPToolPins(m.ToolPins); err != nil {
		return fmt.Errorf("mcp.tool_pins: %w", err)
	}
	return nil
}
