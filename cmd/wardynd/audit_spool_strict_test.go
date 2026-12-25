// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/secretmask"
)

// A spool that cannot be opened refuses the serving boot under strict audit, naming the path and the ways
// out; without strict audit, and in a maintenance command, the chain is built with no spool.
func TestAuditChainStrictRefusesAnUnopenableSpool(t *testing.T) {
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(file, "audit-spool.jsonl") // its directory is a file
	_, _, _, _, err := buildAuditChain(t.Context(), "", path, "", nil, secretmask.NewRegistry(), nil, serveChain{strict: true})
	if err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "-audit-spool=") {
		t.Fatalf("strict boot: err = %v, want a refusal naming %s and -audit-spool=", err, path)
	}
	for name, serve := range map[string][]serveChain{"not strict": {{}}, "maintenance": nil} {
		if _, _, spool, _, err := buildAuditChain(t.Context(), "", path, "", nil, secretmask.NewRegistry(), nil, serve...); err != nil || spool != nil {
			t.Errorf("%s: spool %v, err %v, want neither", name, spool, err)
		}
	}
	if _, _, _, _, err := buildAuditChain(t.Context(), "", "", "", nil, secretmask.NewRegistry(), nil, serveChain{strict: true}); err != nil {
		t.Errorf("strict with the spool turned off: %v", err)
	}
}
