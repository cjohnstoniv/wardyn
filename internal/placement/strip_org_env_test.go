// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package placement

import (
	"testing"

	"github.com/google/uuid"
)

// The laptop copy drops every key an organisation component set, but keeps the run's own member of
// OTEL_RESOURCE_ATTRIBUTES and nothing else of it.
func TestStripOrgEnv(t *testing.T) {
	id := uuid.New()
	own := "wardyn.run_id=" + id.String()
	for _, tc := range []struct {
		name     string
		untraced bool
		env      map[string]string
		want     map[string]string
	}{
		{"component members and the run's", false, map[string]string{"OTEL_RESOURCE_ATTRIBUTES": "team=org," + own, "ORG": "x", "OWN": "y"}, map[string]string{"OTEL_RESOURCE_ATTRIBUTES": own, "OWN": "y"}},
		{"the component's value alone", false, map[string]string{"OTEL_RESOURCE_ATTRIBUTES": "team=org"}, map[string]string{}},
		{"another run's member", false, map[string]string{"OTEL_RESOURCE_ATTRIBUTES": "wardyn.run_id=" + uuid.NewString()}, map[string]string{}},
		{"the exact member on an untraced run", true, map[string]string{"OTEL_RESOURCE_ATTRIBUTES": own, "ORG": "x", "OWN": "y"}, map[string]string{"OWN": "y"}},
	} {
		StripOrgEnv(tc.env, []string{"OTEL_RESOURCE_ATTRIBUTES", "ORG"}, id, !tc.untraced)
		if len(tc.env) != len(tc.want) {
			t.Errorf("%s: env = %v, want %v", tc.name, tc.env, tc.want)
		}
		for k, v := range tc.want {
			if tc.env[k] != v {
				t.Errorf("%s: %s = %q, want %q", tc.name, k, tc.env[k], v)
			}
		}
	}
}
