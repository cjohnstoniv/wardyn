// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A token's kind is on the wire, so an assistant token reads differently from an api token in both token lists,
// and a row from a server that sends no kind reads "-".
func TestTokenListsShowTheKind(t *testing.T) {
	toks := []types.APIToken{
		{ID: uuid.New(), Principal: "alice", Role: "member", Name: "ci-api", CreatedAt: time.Now(), Kind: types.APITokenKindAPI},
		{ID: uuid.New(), Principal: "alice", Role: "member", Name: "helper", CreatedAt: time.Now(), Kind: types.APITokenKindAssistant},
		{ID: uuid.New(), Principal: "alice", Role: "member", Name: "older-server", CreatedAt: time.Now()},
	}
	for _, tc := range []struct {
		name string
		args []string
	}{
		{"session list", []string{"session", "list"}},
		{"service-identity token list", []string{"service-identity", "token", "list", "ci-nightly"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newCmdServer(t, 200, toks)
			stdout, _, err := runCLI(t, "", append(tc.args, "--url", srv.URL, "--token", "tok")...)
			if err != nil {
				t.Fatal(err)
			}
			for name, want := range map[string]string{"ci-api": "api", "helper": "assistant", "older-server": "-"} {
				var row []string
				for _, line := range strings.Split(stdout, "\n") {
					if f := strings.Fields(line); slices.Contains(f, name) {
						row = f
					}
				}
				if len(row) == 0 || row[len(row)-1] != want {
					t.Errorf("%s: row %v, want the kind column %q", name, row, want)
				}
			}
		})
	}
}

// The kind is in the token's JSON, and a token without one has no kind key.
func TestAPITokenKindOnTheWire(t *testing.T) {
	raw, err := json.Marshal(types.APIToken{Name: "helper", Kind: types.APITokenKindAssistant})
	if err != nil || !strings.Contains(string(raw), `"kind":"assistant"`) {
		t.Errorf("token JSON = %s (%v), want kind assistant", raw, err)
	}
	raw, _ = json.Marshal(types.APIToken{Name: "older"})
	if strings.Contains(string(raw), `"kind"`) {
		t.Errorf("token JSON = %s, want no kind key", raw)
	}
}
