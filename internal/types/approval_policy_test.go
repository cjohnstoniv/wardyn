// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package types

import (
	"errors"
	"os"
	"regexp"
	"slices"
	"testing"
)

// TestPolicyExemptKindMatchesMigration compares PolicyExemptKind, over every approval kind, with the IN list
// of the approval_policy_exempt SQL function in migration 0454, so the Go and SQL lists cannot drift.
func TestPolicyExemptKindMatchesMigration(t *testing.T) {
	src, err := os.ReadFile("../db/migrations/0454_approval_policy_stamp.sql")
	if err != nil {
		t.Fatalf("read migration: %v", err)
	}
	m := regexp.MustCompile(`(?s)FUNCTION approval_policy_exempt\(.*?SELECT p_kind IN \(([^)]*)\)`).FindSubmatch(src)
	if m == nil {
		t.Fatal("approval_policy_exempt's IN list not found in 0454 — re-anchor this guard")
	}
	var sql []string
	for _, q := range regexp.MustCompile(`'([^']+)'`).FindAllSubmatch(m[1], -1) {
		sql = append(sql, string(q[1]))
	}
	var goKinds []string
	for _, k := range ApprovalKinds {
		if PolicyExemptKind(k) {
			goKinds = append(goKinds, string(k))
		}
	}
	slices.Sort(sql)
	slices.Sort(goKinds)
	if !slices.Equal(sql, goKinds) {
		t.Errorf("exempt kinds: SQL %v, Go %v", sql, goKinds)
	}
	if len(sql) != 3 {
		t.Errorf("exempt list = %v, want exactly credential_reauth, human_takeover and file_download", sql)
	}
}

func TestApprovalPolicyChangedErrorMatchesSentinel(t *testing.T) {
	var err error = &ApprovalPolicyChangedError{RaisedGeneration: 1, CurrentGeneration: 2}
	if !errors.Is(err, ErrApprovalPolicyChanged) {
		t.Error("ApprovalPolicyChangedError does not match ErrApprovalPolicyChanged")
	}
	if errors.Is(err, ErrApprovalPolicyUnknown) {
		t.Error("ApprovalPolicyChangedError matches ErrApprovalPolicyUnknown")
	}
	if (&ApprovalPolicyChangedError{MCPServer: "srv"}).Error() == err.Error() {
		t.Error("an MCP server's error reads like the run's")
	}
}
