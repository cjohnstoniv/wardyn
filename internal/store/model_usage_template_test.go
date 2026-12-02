// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
)

// Only an uncounted unknown_shape row stores a template; a counted or partial row that names the reason, and
// every ordinary row, stores none.
func TestUsageURLTemplate_NeedsTheUncountedStateAndReason(t *testing.T) {
	const path = "/wardyn/llm/anthropic/prod-key-abc/infer?k=v"
	for _, tc := range []struct{ state, reason, want string }{
		{"uncounted", "unknown_shape", "/wardyn/llm/anthropic/{id}/infer"},
		{"counted", "unknown_shape", ""},
		{"partial", "unknown_shape", ""},
		{"uncounted", "no_usage", ""},
		{"counted", "", ""},
	} {
		u := egress.ModelUsage{CallID: uuid.New(), State: tc.state, Reason: tc.reason}
		if got := usageURLTemplate(u, path); got != tc.want {
			t.Errorf("%s/%s: template %q, want %q", tc.state, tc.reason, got, tc.want)
		}
	}
}
