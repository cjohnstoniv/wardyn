// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestSandboxApprovalView_PolicyClosed pins the sanitised JSON a sandbox's git client polls. policy_closed is true for
// exactly one row, a credential approval the system cancelled for a changed policy, and absent for every other end;
// the deciding identity and the reason text never appear. The git clients' own tests read the first row's JSON.
func TestSandboxApprovalView_PolicyClosed(t *testing.T) {
	id := uuid.MustParse("5e2f0c9a-6b1d-4a83-9c47-0d1e2f3a4b5c")
	for _, c := range []struct {
		name string
		ap   types.ApprovalRequest
		want string
	}{
		{name: "system cancel for a changed policy",
			ap:   types.ApprovalRequest{ID: id, Kind: types.ApprovalCredential, State: types.ApprovalCancelled, DecidedBy: "system", Reason: "policy_changed"},
			want: `{"id":"5e2f0c9a-6b1d-4a83-9c47-0d1e2f3a4b5c","kind":"credential","state":"CANCELLED","policy_closed":true}`},
		{name: "a person's cancel with the same reason",
			ap:   types.ApprovalRequest{ID: id, Kind: types.ApprovalCredential, State: types.ApprovalCancelled, DecidedBy: "alice", Reason: "policy_changed"},
			want: `{"id":"5e2f0c9a-6b1d-4a83-9c47-0d1e2f3a4b5c","kind":"credential","state":"CANCELLED"}`},
		{name: "a run-end cancel",
			ap:   types.ApprovalRequest{ID: id, Kind: types.ApprovalCredential, State: types.ApprovalCancelled, DecidedBy: "system", Reason: "run_killed"},
			want: `{"id":"5e2f0c9a-6b1d-4a83-9c47-0d1e2f3a4b5c","kind":"credential","state":"CANCELLED"}`},
		{name: "another kind of approval",
			ap:   types.ApprovalRequest{ID: id, Kind: types.ApprovalToolCall, State: types.ApprovalCancelled, DecidedBy: "system", Reason: "policy_changed"},
			want: `{"id":"5e2f0c9a-6b1d-4a83-9c47-0d1e2f3a4b5c","kind":"tool_call","state":"CANCELLED"}`},
		{name: "a denial",
			ap:   types.ApprovalRequest{ID: id, Kind: types.ApprovalCredential, State: types.ApprovalDenied, DecidedBy: "alice", Reason: "no"},
			want: `{"id":"5e2f0c9a-6b1d-4a83-9c47-0d1e2f3a4b5c","kind":"credential","state":"DENIED"}`},
		{name: "a denial by the system with the triple's reason",
			ap:   types.ApprovalRequest{ID: id, Kind: types.ApprovalCredential, State: types.ApprovalDenied, DecidedBy: "system", Reason: "policy_changed"},
			want: `{"id":"5e2f0c9a-6b1d-4a83-9c47-0d1e2f3a4b5c","kind":"credential","state":"DENIED"}`},
		{name: "an expiry",
			ap:   types.ApprovalRequest{ID: id, Kind: types.ApprovalCredential, State: types.ApprovalExpired, DecidedBy: "system", Reason: "policy_changed"},
			want: `{"id":"5e2f0c9a-6b1d-4a83-9c47-0d1e2f3a4b5c","kind":"credential","state":"EXPIRED"}`},
		{name: "a pending row",
			ap:   types.ApprovalRequest{ID: id, Kind: types.ApprovalCredential, State: types.ApprovalPending},
			want: `{"id":"5e2f0c9a-6b1d-4a83-9c47-0d1e2f3a4b5c","kind":"credential","state":"PENDING"}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, err := json.Marshal(sandboxApprovalView(c.ap))
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != c.want {
				t.Fatalf("view = %s\nwant   %s", got, c.want)
			}
			for _, leak := range []string{"decided_by", "alice", "reason", "policy_changed", "run_killed"} {
				if strings.Contains(string(got), leak) {
					t.Fatalf("view %s exposes %q", got, leak)
				}
			}
		})
	}
}
