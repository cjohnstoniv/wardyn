// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package headerfold

import "testing"

func TestFold(t *testing.T) {
	for in, want := range map[string]string{
		"X-Wardyn-Caller":     "xwardyncaller",
		"X_Wardyn_Caller":     "xwardyncaller",
		"x.wardyn.caller":     "xwardyncaller",
		"X~Wardyn~Caller":     "xwardyncaller",
		"X+Forwarded+Prefix":  "xforwardedprefix",
		"Proxy_Authorization": "proxyauthorization",
		"X-App-Header2":       "xappheader2",
		"":                    "",
		"--__..":              "",
	} {
		if got := Fold(in); got != want {
			t.Errorf("Fold(%q) = %q, want %q", in, got, want)
		}
	}
}
