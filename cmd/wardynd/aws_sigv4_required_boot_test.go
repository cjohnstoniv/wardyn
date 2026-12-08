// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"slices"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// WARDYN_AWS_SIGV4_REQUIRED boots only as a list of placements, and only while AWS re-signing at the proxy is
// on, since with it off every AWS run on a listed placement would be refused.
func TestResolveAWSSigV4Required(t *testing.T) {
	ptr := func(s string) *string { return &s }
	for _, tc := range []struct {
		name         string
		required     *string
		atProxy      *string
		want         []types.Placement
		wantErrNamed string
	}{
		{"unset flag", nil, nil, nil, ""},
		{"empty", ptr(""), ptr("on"), nil, ""},
		{"empty with the switch off", ptr(""), ptr("off"), nil, ""},
		{"remote", ptr("remote"), ptr("on"), []types.Placement{types.PlacementRemote}, ""},
		{"both placements", ptr("remote, local"), ptr("on"), []types.Placement{types.PlacementRemote, types.PlacementLocal}, ""},
		{"default switch", ptr("local"), nil, []types.Placement{types.PlacementLocal}, ""},
		{"unknown value", ptr("remote,cloud"), ptr("on"), nil, `"cloud"`},
		{"switch off", ptr("remote"), ptr("off"), nil, "WARDYN_AWS_SIGV4_AT_PROXY"},
		{"switch false", ptr("local"), ptr(" FALSE "), nil, "WARDYN_AWS_SIGV4_AT_PROXY"},
	} {
		got, err := resolveAWSSigV4Required(&bootFlags{awsSigV4Required: tc.required, awsSigV4AtProxy: tc.atProxy})
		if tc.wantErrNamed != "" {
			if err == nil || !strings.Contains(err.Error(), "refusing to start") || !strings.Contains(err.Error(), "WARDYN_AWS_SIGV4_REQUIRED") ||
				!strings.Contains(err.Error(), tc.wantErrNamed) {
				t.Errorf("%s: err = %v, want a boot refusal naming WARDYN_AWS_SIGV4_REQUIRED and %s", tc.name, err, tc.wantErrNamed)
			}
			continue
		}
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("%s: got %v, %v, want %v", tc.name, got, err, tc.want)
		}
	}
}
