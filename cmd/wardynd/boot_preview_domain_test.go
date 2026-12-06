// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"strings"
	"testing"
)

// A preview domain at or under the console's host warns at boot; a gateway that is off, a domain elsewhere, a
// sibling under the same registrable domain and a localhost console do not.
func TestPreviewDomainUnderConsoleWarning(t *testing.T) {
	const console = "https://wardyn.example.com/auth/callback"
	for _, tc := range []struct {
		name, listen, advertise, template, redirect string
		warns                                       bool
	}{
		{"per-run hosts under the console", ":8081", "", "https://run-{run}.wardyn.example.com", console, true},
		{"per-run hosts under the console, upper case and a trailing dot", ":8081", "", "https://RUN-{run}.Wardyn.Example.com.", console, true},
		{"the gateway on the console's own host", ":8081", "https://wardyn.example.com:8081", "", console, true},
		{"per-run hosts on another domain", ":8081", "", "https://run-{run}.ui.example.net", console, false},
		{"per-run hosts on a sibling subdomain", ":8081", "", "https://run-{run}.ui.example.com", console, false},
		{"a host that only ends with the console's name", ":8081", "", "https://run-{run}.notwardyn.example.com", console, false},
		{"the gateway on its own host", ":8081", "https://wardyn-ui.example.com", "", console, false},
		{"the gateway off", "", "https://wardyn.example.com:8081", "https://run-{run}.wardyn.example.com", console, false},
		{"the compose demo on localhost", ":8081", "http://localhost:8081", "", "http://localhost:8080/auth/callback", false},
		{"a loopback address console", ":8081", "http://127.0.0.1:8081", "", "http://127.0.0.1:8080/auth/callback", false},
		{"another IP address, same address on another port", ":8081", "http://10.0.0.5:8081", "", "http://10.0.0.5:8080/auth/callback", true},
		{"an IPv6 address spelled two ways", ":8081", "http://[2001:0db8:0:0:0:0:0:5]:8081", "", "http://[2001:db8::5]:8080/auth/callback", true},
		{"no redirect URL", ":8081", "", "https://run-{run}.wardyn.example.com", "", false},
		{"no preview address", ":8081", "", "", console, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := previewDomainUnderConsoleWarning(tc.listen, tc.advertise, tc.template, tc.redirect)
			if (got != "") != tc.warns {
				t.Fatalf("warning = %q, want a warning: %v", got, tc.warns)
			}
			if tc.warns && !strings.Contains(got, "run-{run}.ui.example.com") {
				t.Errorf("warning %q does not give the sibling example", got)
			}
		})
	}
}
