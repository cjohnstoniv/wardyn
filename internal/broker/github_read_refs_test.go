// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package broker

import (
	"encoding/json"
	"testing"
)

func TestValidateGitHubScopeShapeReadRefs(t *testing.T) {
	for _, c := range []struct {
		name, scope string
		ok          bool
	}{
		{"absent", `{"repos":["acme/app"]}`, true},
		{"valid list", `{"repos":["acme/app"],"read_refs":["refs/heads/main","refs/heads/release/*","refs/tags/v1"]}`, true},
		{"empty list", `{"repos":["acme/app"],"read_refs":[]}`, true},
		{"run namespace", `{"repos":["acme/app"],"read_refs":["refs/heads/wardyn/x"]}`, false},
		{"bad pattern", `{"repos":["acme/app"],"read_refs":["main"]}`, false},
		{"not a list", `{"repos":["acme/app"],"read_refs":"refs/heads/main"}`, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := ValidateGitHubScopeShape(json.RawMessage(c.scope))
			if (err == nil) != c.ok {
				t.Fatalf("ValidateGitHubScopeShape(%s) = %v, want ok=%v", c.scope, err, c.ok)
			}
		})
	}
}
