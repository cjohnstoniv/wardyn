// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package opa

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

func TestVersionNamesBundleAndBytes(t *testing.T) {
	e, err := New(types.RunPolicySpec{})
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(`^wardyn-egress/\d+\+[0-9a-f]{12}$`).MatchString(e.Version()) {
		t.Fatalf("Version() = %q, want wardyn-egress/<n>+<12 hex>", e.Version())
	}
	other, err := NewWithModule(types.RunPolicySpec{}, defaultModule+"\n# edited\n")
	if err != nil {
		t.Fatal(err)
	}
	if other.Version() == e.Version() {
		t.Fatalf("an edited bundle kept the version %q", e.Version())
	}
}

// brokenBundles are modules a proxy never ships: each must end in a refusal, never an allow.
func TestUndefinedAndFailingBundlesReturnErrors(t *testing.T) {
	head := "package wardyn.egress\nbundle_version := \"t/1\"\ndefault method_allowed := false\n"
	for name, tc := range map[string]struct {
		body string
		want error
	}{
		"undefined":     {`verdict := "allow" if { input.host == "never.example" }`, ErrUndefined},
		"builtin error": {`verdict := "allow" if { 1 / to_number(input.port - input.port) > 0 }`, nil},
		"unknown word":  {`verdict := "maybe"`, nil},
		"not a string":  {`verdict := true`, nil},
	} {
		e, err := NewWithModule(types.RunPolicySpec{AllowAllEgress: true}, head+tc.body)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		v, err := e.Verdict(context.Background(), Query{Host: "example.com", Port: 443})
		if err == nil || v != "" {
			t.Errorf("%s: verdict %q err %v, want an error and no verdict", name, v, err)
		}
		if tc.want != nil && !errors.Is(err, tc.want) {
			t.Errorf("%s: err %v, want %v", name, err, tc.want)
		}
	}
}

func TestCancelledEvaluationIsAnError(t *testing.T) {
	e, _ := New(types.RunPolicySpec{AllowAllEgress: true})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if v, err := e.Verdict(ctx, Query{Host: "example.com", Port: 443}); err == nil || v != "" {
		t.Fatalf("cancelled: verdict %q err %v, want an error", v, err)
	}
}

func TestBundleWithoutVersionOrWithNetworkBuiltinIsRefused(t *testing.T) {
	if _, err := NewWithModule(types.RunPolicySpec{}, "package wardyn.egress\nverdict := \"deny\"\n"); err == nil {
		t.Error("a bundle with no bundle_version was accepted")
	}
	mod := "package wardyn.egress\nbundle_version := \"t/1\"\nverdict := \"allow\" if { http.send({\"method\": \"get\", \"url\": \"http://127.0.0.1\"}) }\n"
	if _, err := NewWithModule(types.RunPolicySpec{}, mod); err == nil || !strings.Contains(err.Error(), "http.send") {
		t.Errorf("a bundle calling http.send compiled: %v", err)
	}
}

func TestPortQualifiedEntries(t *testing.T) {
	e, err := New(types.RunPolicySpec{
		AllowedDomains: []string{"a.example.com:443", "*.wild.example.com:8443"},
		DeniedDomains:  []string{"a.example.com:22", "*.bad.example.com:80"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		host string
		port int
		want egress.HostVerdict
	}{
		{"a.example.com", 443, egress.VerdictAllow},
		{"a.example.com", 80, egress.VerdictUnknown},
		{"a.example.com", 22, egress.VerdictDeny},
		{"x.wild.example.com", 8443, egress.VerdictAllow},
		{"x.wild.example.com", 443, egress.VerdictUnknown},
		{"x.bad.example.com", 80, egress.VerdictDeny},
		{"x.bad.example.com", 443, egress.VerdictUnknown},
	} {
		if got, err := e.Verdict(context.Background(), Query{Host: tc.host, Port: tc.port}); err != nil || got != tc.want {
			t.Errorf("%s:%d = %q, %v; want %q", tc.host, tc.port, got, err, tc.want)
		}
	}
}
