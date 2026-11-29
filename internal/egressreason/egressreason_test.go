// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package egressreason

import (
	"errors"
	"maps"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
)

func TestNeedsReason(t *testing.T) {
	cases := []struct {
		entry    string
		patterns []string
		want     bool
	}{
		{"*.example.com", nil, true},
		{"*.example.com:8443", nil, true},
		{"api.example.com", nil, false},
		{"s3.amazonaws.com", nil, true},
		{"s3.amazonaws.com:443", nil, true},
		{"git.corp.example", []string{"*.corp.example"}, true},
		{"corp.example", []string{"*.corp.example"}, false},
		{"files.example", []string{"files.example"}, true},
		// The proxy's normaliser: each of these is a valid entry, so the classifier must read it as the proxy does.
		{" *.example.com", nil, true},
		{"*.EXAMPLE.com", nil, true},
		{"*.example.com.", nil, true},
		{" s3.amazonaws.com", nil, true},
		{"S3.AMAZONAWS.COM", nil, true},
		{"s3.amazonaws.com.", nil, true},
		{"s3.amazonaws.com.:443", nil, true},
		{"api.example.com ", nil, false},
	}
	for _, c := range cases {
		if err := proxy.ValidDomainEntry(c.entry); err != nil {
			t.Fatalf("%q is not a valid entry: %v", c.entry, err)
		}
		if got := NeedsReason(c.entry, c.patterns); got != c.want {
			t.Errorf("NeedsReason(%q, %v) = %v, want %v", c.entry, c.patterns, got, c.want)
		}
	}
}

func TestValidReason(t *testing.T) {
	refused := []string{"", "   ", strings.Repeat("a", 301), "two\nlines", "bell\u0007", "rtl\u202eoverride",
		"isolate\u2066x", "mark\u200f", "line\u2028sep"}
	for _, s := range refused {
		if ValidReason(s) == nil {
			t.Errorf("ValidReason(%q) = nil, want a refusal", s)
		}
	}
	kept := []string{strings.Repeat("a", 300), "Café builds pull release assets 🚀"}
	for _, s := range kept {
		if err := ValidReason(s); err != nil {
			t.Errorf("ValidReason(%q) = %v, want nil", s, err)
		}
	}
}

func ptr(m map[string]string) *map[string]string { return &m }

func TestCheck(t *testing.T) {
	wild := "*.example.com"
	narrow := "api.example.com"
	type tc struct {
		name          string
		stored        []string
		storedReasons map[string]string
		next          []string
		nextReasons   *map[string]string
		want          map[string]string
		wantRequired  []string
	}
	cases := []tc{
		{name: "new wildcard without a reason", next: []string{narrow, wild}, nextReasons: ptr(nil), wantRequired: []string{wild}},
		{name: "new wildcard, map omitted", next: []string{wild}, wantRequired: []string{wild}},
		{name: "new wildcard with a reason", next: []string{wild}, nextReasons: ptr(map[string]string{wild: "build mirrors"}),
			want: map[string]string{wild: "build mirrors"}},
		{name: "legacy wildcard without a reason", stored: []string{wild}, next: []string{wild}, nextReasons: ptr(nil),
			want: map[string]string{}},
		{name: "kept wildcard loses its reason (sent map without the key)", stored: []string{wild, narrow},
			storedReasons: map[string]string{wild: "r"}, next: []string{wild, narrow},
			nextReasons: ptr(map[string]string{narrow: "n"}), wantRequired: []string{wild}},
		{name: "kept wildcard loses its reason (sent {})", stored: []string{wild}, storedReasons: map[string]string{wild: "r"},
			next: []string{wild}, nextReasons: ptr(map[string]string{}), wantRequired: []string{wild}},
		{name: "kept wildcard's reason changes", stored: []string{wild}, storedReasons: map[string]string{wild: "r"},
			next: []string{wild}, nextReasons: ptr(map[string]string{wild: "r2"}), want: map[string]string{wild: "r2"}},
		{name: "kept narrow entry loses its reason", stored: []string{narrow}, storedReasons: map[string]string{narrow: "n"},
			next: []string{narrow}, nextReasons: ptr(map[string]string{}), want: map[string]string{}},
		{name: "a key for an entry not in next is dropped", next: []string{wild},
			nextReasons: ptr(map[string]string{wild: "r", "gone.example": "x"}), want: map[string]string{wild: "r"}},
		{name: "omitted map keeps the stored reasons and drops a removed entry's", stored: []string{wild, narrow, "old.example"},
			storedReasons: map[string]string{wild: "r", narrow: "n", "old.example": "o"}, next: []string{wild, narrow},
			want: map[string]string{wild: "r", narrow: "n"}},
		{name: "a reason on a narrow entry is kept", next: []string{narrow}, nextReasons: ptr(map[string]string{narrow: "n"}),
			want: map[string]string{narrow: "n"}},
		{name: "shared host and pattern need reasons", next: []string{"s3.amazonaws.com", "files.example", narrow},
			nextReasons: ptr(nil), wantRequired: []string{"files.example", "s3.amazonaws.com"}},
		{name: "a reason is stored trimmed", next: []string{wild}, nextReasons: ptr(map[string]string{wild: "  ok\n"}),
			want: map[string]string{wild: "ok"}},
		{name: "trailing spaces past the cap are not stored", next: []string{wild},
			nextReasons: ptr(map[string]string{wild: "x" + strings.Repeat(" ", 100000)}), want: map[string]string{wild: "x"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, err := Check(c.stored, c.storedReasons, c.next, c.nextReasons, []string{"files.example"})
			if c.wantRequired != nil {
				var req *RequiredError
				if !errors.As(err, &req) || strings.Join(req.Entries, ",") != strings.Join(c.wantRequired, ",") {
					t.Fatalf("err = %v, want RequiredError naming %v", err, c.wantRequired)
				}
				return
			}
			if err != nil {
				t.Fatalf("err = %v", err)
			}
			if !maps.Equal(got, c.want) {
				t.Fatalf("returned %v, want %v", got, c.want)
			}
		})
	}
	_, err := Check(nil, nil, []string{wild}, ptr(map[string]string{wild: "two\nlines"}), nil)
	var inv *InvalidError
	if !errors.As(err, &inv) || inv.Entry != wild {
		t.Fatalf("err = %v, want InvalidError naming %s", err, wild)
	}
}

func TestParsePatterns(t *testing.T) {
	for _, bad := range []string{"*.ex*ample.com", "files.example,files.example", "files.example:443", "a.example,,b.example"} {
		if _, err := ParsePatterns(bad); err == nil {
			t.Errorf("ParsePatterns(%q) = nil error, want a refusal", bad)
		}
	}
	if got, err := ParsePatterns(""); err != nil || got != nil {
		t.Fatalf("ParsePatterns(\"\") = %v, %v; want none", got, err)
	}
	got, err := ParsePatterns(" Files.Example , *.corp.example")
	if err != nil || strings.Join(got, ",") != "files.example,*.corp.example" {
		t.Fatalf("ParsePatterns = %v, %v", got, err)
	}
}
