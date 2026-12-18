// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package client_test

// dto_parity_test.go pins the SDK request DTOs' wire tag OPTIONS.
//
// Type identity is guarded elsewhere: internal/api declares each server body as
// `type xRequest = client.XRequest` and pins those aliases at COMPILE time from
// inside the package (internal/api/dto_alias_test.go) — a re-expanded struct
// copy fails to build there, so no source parsing is needed from this side.
// What the alias identity does NOT cover is the json tag options on the SDK
// types; the test below pins those.

import (
	"encoding/json"
	"maps"
	"slices"
	"testing"

	"github.com/cjohnstoniv/wardyn/pkg/client"
)

// TestRequestDTOs_ZeroValueOmitOptionals pins the tag OPTIONS the alias identity
// does not cover: a minimal request must put only the always-sent keys on the
// wire, so a new optional field added without omitempty (which would post e.g.
// "task_mode":"" or "llm_cred":null and override a server default or binding)
// fails here rather than in production.
func TestRequestDTOs_ZeroValueOmitOptionals(t *testing.T) {
	for _, tc := range []struct {
		name string
		req  any
		want []string
	}{
		{"CreateRunRequest", client.CreateRunRequest{}, []string{"agent", "repo"}},
		{"PolicyRequest", client.PolicyRequest{}, []string{"name", "spec"}},
		// Only `name` survives the zero value: under the composition model the
		// legacy scalars (kind/source/…) are deprecated optionals, and omitting
		// `sources` entirely is legal — the server onboards the floor (one
		// ephemeral scratch source) rather than rejecting the request.
		{"WorkspaceRequest", client.WorkspaceRequest{}, []string{"name"}},
		// WorkspaceID is the one required field (which workspace this selection
		// names); EnabledOptional/ReadOnly must both be omitempty so a
		// selection that enables nothing and narrows nothing doesn't post
		// `"enabled_optional":null` or `"read_only":null` — which would
		// override the contract's own resolved default instead of leaving it
		// alone (ReadOnly's whole point is nil == "no narrowing").
		{"WorkspaceSelection", client.WorkspaceSelection{}, []string{"workspace_id"}},
		// The mirror for a user drive: `enabled` is ALWAYS on the wire (a drive
		// selection that says nothing is not a selection), and ReadOnly must be
		// omitempty for exactly WorkspaceSelection.ReadOnly's reason — nil means
		// "no narrowing", and posting `"read_only":null` would be a value the
		// server has to special-case instead of an absence it can ignore.
		{"DriveSelection", client.DriveSelection{}, []string{"enabled"}},
		// PushRulesSpec (RunPolicySpec.PushRules) has no required field: every
		// one — deny_paths, max_inspect_pack_mib, require_review_paths,
		// hold_seconds — must be omitempty, so a nil
		// *PushRulesSpec's pointee never posts as an empty-but-present
		// `"push_rules":{}` that would read as "rules set, none of them" —
		// distinct from the nil pointer itself, which never marshals at all.
		{"PushRulesSpec", client.PushRulesSpec{}, []string{}},
		// The device name is the whole request and is required.
		{"DeviceEnrolmentTokenRequest", client.DeviceEnrolmentTokenRequest{}, []string{"name"}},
		// name/backend are always on the wire (a drive with no name or backend
		// is not a request); every other field defaults to the zero value a new
		// drive would otherwise want, so must be omitempty.
		{"DriveRequest", client.DriveRequest{}, []string{"backend", "name"}},
		// subject_type/subject/drive_id/priority are always on the wire — the
		// natural key plus the one non-pointer override, which has no "unset"
		// value of its own (0 already means "no override").
		{"DriveGrantRequest", client.DriveGrantRequest{}, []string{"drive_id", "priority", "subject", "subject_type"}},
		// An invitation's four fields are all optional; a PATCH names only what it changes; the claim and
		// the mint always send the token's name (the server falls back, or refuses, on an empty one).
		{"CreateInvitationRequest", client.CreateInvitationRequest{}, []string{}},
		{"ClaimInvitationRequest", client.ClaimInvitationRequest{}, []string{"name"}},
		{"CreateServiceIdentityRequest", client.CreateServiceIdentityRequest{}, []string{"description", "name", "sponsor", "user_type"}},
		{"UpdateServiceIdentityRequest", client.UpdateServiceIdentityRequest{}, []string{}},
		{"AddServiceIdentitySponsorRequest", client.AddServiceIdentitySponsorRequest{}, []string{"sponsor"}},
		{"MintServiceTokenRequest", client.MintServiceTokenRequest{}, []string{"name"}},
		{"MoveTokenRequest", client.MoveTokenRequest{}, []string{"service_identity"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, err := json.Marshal(tc.req)
			if err != nil {
				t.Fatalf("marshal: %v", err)
			}
			var raw map[string]any
			if err := json.Unmarshal(b, &raw); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			got := slices.Sorted(maps.Keys(raw))
			if !slices.Equal(got, tc.want) {
				t.Errorf("zero-value %s marshals to keys %v, want %v — every "+
					"optional field needs `omitempty` so a minimal request does not post "+
					"empty values the server would treat as explicit choices", tc.name, got, tc.want)
			}
		})
	}
}
