// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"strings"
	"testing"
)

// The setup row appears for a preview domain at or under the console's host and for nothing else.
func TestPreviewDomainCheck(t *testing.T) {
	const console = "https://wardyn.example.com/auth/callback"
	for _, tc := range []struct {
		name, listen, redirect, advertise, template string
		want                                        bool
	}{
		{"per-run hosts under the console", ":8081", console, "", "https://run-{run}.wardyn.example.com", true},
		{"the gateway on the console's host", ":8081", console, "https://wardyn.example.com:8081", "", true},
		{"the template wins over the advertised address", ":8081", console, "https://wardyn.example.com:8081", "https://run-{run}.ui.example.net", false},
		{"per-run hosts on another domain", ":8081", console, "", "https://run-{run}.ui.example.net", false},
		{"a sibling subdomain", ":8081", console, "", "https://run-{run}.ui.example.com", false},
		{"a host that only ends with the console's name", ":8081", console, "", "https://run-{run}.notwardyn.example.com", false},
		{"the gateway off", "", console, "", "https://run-{run}.wardyn.example.com", false},
		{"localhost console", ":8081", "http://localhost:8080/auth/callback", "http://localhost:8081", "", false},
		{"a loopback address console", ":8081", "http://127.0.0.1:8080/auth/callback", "http://127.0.0.1:8081", "", false},
		{"an IPv6 loopback console", ":8081", "http://[::1]:8080/auth/callback", "http://[::1]:8081", "", false},
		{"another IP address, same address on another port", ":8081", "http://10.0.0.5:8080/auth/callback", "http://10.0.0.5:8081", "", true},
		{"an IPv6 address, expanded against compressed", ":8081", "http://[2001:db8::5]:8080/auth/callback", "http://[2001:0db8:0000:0000:0000:0000:0000:0005]:8081", "", true},
		{"an IPv6 address, compressed against expanded", ":8081", "http://[2001:0db8:0:0:0:0:0:5]:8080/auth/callback", "http://[2001:db8::5]:8081", "", true},
		{"an IPv6 address, upper case against lower", ":8081", "http://[2001:DB8::5]:8080/auth/callback", "http://[2001:db8::5]:8081", "", true},
		{"an IPv6 address, a different one", ":8081", "http://[2001:db8::5]:8080/auth/callback", "http://[2001:db8::6]:8081", "", false},
		{"an IPv4-mapped IPv6 address against its IPv4, which keeps its own cookies", ":8081", "http://10.0.0.5:8080/auth/callback", "http://[::ffff:10.0.0.5]:8081", "", false},
		{"another IP address, a different one", ":8081", "http://10.0.0.5:8080/auth/callback", "http://10.0.0.6:8081", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chk, ok := previewDomainCheck(tc.listen, tc.redirect, tc.advertise, tc.template)
			if ok != tc.want {
				t.Fatalf("row shown = %v, want %v", ok, tc.want)
			}
			if ok && (chk.ID != "preview_domain" || chk.Status != "warn" || chk.Blocking || !strings.Contains(chk.Fix, "run-{run}.ui.example.com") || strings.Contains(chk.Fix, "example.net")) {
				t.Errorf("row = %+v, want a non-blocking warn with a fix", chk)
			}
		})
	}
}
