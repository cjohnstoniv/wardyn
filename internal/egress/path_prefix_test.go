// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package egress

import (
	"net/http"
	"testing"
)

func TestPathPrefixRefusal(t *testing.T) {
	for _, ok := range []string{"/deployments", "/a/b-c_d.e~f", "/v1/x", "/a:b@c,d+e=f$g&h"} {
		if why := PathPrefixRefusal(ok); why != "" {
			t.Errorf("PathPrefixRefusal(%q) = %q, want accepted", ok, why)
		}
	}
	for _, bad := range []string{
		"", "/", "deployments", "https://gw.test/deployments", "//gw.test/deployments", "/deployments/",
		"/a//b", "/a/./b", "/a/../b", "/..", "/a/%2e%2e/b", "/a%2Fb", "/a?x=1", "/a#f", `/a\b`, "/a b", "/a\tb", "/a\x7f", "/a;x=1", "/a/b;v",
		"/déployments", "/a!b", "/a'b", "/a(b)", "/a*b", "/a[b]",
	} {
		if PathPrefixRefusal(bad) == "" {
			t.Errorf("PathPrefixRefusal(%q) accepted it", bad)
		}
	}
}

func TestUnderPathPrefix(t *testing.T) {
	for _, c := range []struct {
		path, prefix string
		want         bool
	}{
		{"/deployments", "/deployments", true},
		{"/deployments/m/chat", "/deployments", true},
		{"/deploymentsX", "/deployments", false},
		{"/deployments-x/y", "/deployments", false},
		{"/deploy", "/deployments", false},
		{"/", "/deployments", false},
		{"/other/deployments", "/deployments", false},
		{"/deployments/../admin", "/deployments", false},
		{"/deployments/./x", "/deployments", false},
		{"/deployments/..;x/admin", "/deployments", false},
		{`/deployments\..\admin`, "/deployments", false},
		{"/deployments/x\r\n", "/deployments", false},
		{"/anything", "", true},
		{"/a/../b", "", false},
	} {
		if got := UnderPathPrefix(c.path, c.prefix); got != c.want {
			t.Errorf("UnderPathPrefix(%q, %q) = %v, want %v", c.path, c.prefix, got, c.want)
		}
	}
}

// A rule with PathPrefixes carries its credential only under them; a rule without any is unchanged.
func TestInjectionRuleAllowsInjection_PathPrefixes(t *testing.T) {
	r := InjectionRule{PathPrefixes: []string{"/inference", "/deployments"}}
	if r.Pinned() {
		t.Fatal("PathPrefixes alone must not make a rule Pinned: the pin is a different narrowing")
	}
	for _, c := range []struct {
		path string
		want bool
	}{
		{"/inference/v1/messages", true},
		{"/deployments/app/chat", true},
		{"/deployments", true},
		{"/deploymentsX", false},
		{"/admin", false},
		{"/deployments/../admin", false},
	} {
		if got := r.AllowsInjection(http.MethodPost, c.path, ""); got != c.want {
			t.Errorf("AllowsInjection(POST %s) = %v, want %v", c.path, got, c.want)
		}
	}
	if !(InjectionRule{}).AllowsInjection(http.MethodPost, "/admin", "") {
		t.Error("a rule with no PathPrefixes must allow every path, as before")
	}
	both := InjectionRule{PathPrefixes: []string{"/p"}, PinRoutes: []PinRoute{{Method: http.MethodPost, Path: "/q"}}}
	if both.AllowsInjection(http.MethodPost, "/q", "") {
		t.Error("with PathPrefixes and PinRoutes both set, a request must satisfy both")
	}
}
