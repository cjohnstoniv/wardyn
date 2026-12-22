// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package types

import (
	"reflect"
	"strings"
	"testing"
)

func TestValidateGitHubReadRefs(t *testing.T) {
	long := make([]string, 65)
	for i := range long {
		long[i] = "refs/heads/b"
	}
	good := [][]string{
		nil, {}, {"refs/heads/main"}, {"refs/heads/release/*", "refs/tags/v1.0"}, {"refs/tags/*"}, {"refs/heads/*"},
		make([]string, 0, 3), long[:64],
	}
	for _, g := range good {
		if err := ValidateGitHubReadRefs(g); err != nil {
			t.Errorf("%v refused: %v", g, err)
		}
	}
	bad := map[string][]string{
		"run namespace":      {"refs/heads/wardyn/x"},
		"run namespace glob": {"refs/heads/wardyn/*"},
		"pull ref":           {"refs/pull/1/head"},
		"star in segment":    {"refs/heads/*x"},
		"two stars":          {"refs/heads/*/*"},
		"dotdot":             {"refs/heads/a..b"},
		"double slash":       {"refs/heads/a//b"},
		"reflog":             {"refs/heads/a@{1}"},
		"space":              {"refs/heads/a b"},
		"colon":              {"refs/heads/a:b"},
		"control":            {"refs/heads/a\x01"},
		"trailing slash":     {"refs/heads/a/"},
		"trailing dot":       {"refs/heads/a."},
		"lock":               {"refs/heads/a.lock"},
		"inner lock":         {"refs/heads/a.lock/b"},
		"inner dot start":    {"refs/heads/.a/b"},
		"last dot start":     {"refs/heads/a/.b"},
		"glob inner lock":    {"refs/heads/a.lock/*"},
		"glob inner dot":     {"refs/heads/x/.a/*"},
		"empty entry":        {""},
		"65 entries":         long,
	}
	for name, b := range bad {
		if err := ValidateGitHubReadRefs(b); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := ValidateGitHubReadRefs([]string{"refs/heads/wardyn/x"}); err == nil || !strings.Contains(err.Error(), "never readable") {
		t.Errorf("run namespace error = %v", err)
	}
}

func TestGitHubReadRefAllowed(t *testing.T) {
	refs := []string{"refs/heads/main", "refs/heads/release/*", "refs/tags/v1"}
	for ref, want := range map[string]bool{
		"refs/heads/main":            true,
		"refs/heads/release/1":       true,
		"refs/heads/release/1/2":     true,
		"refs/heads/release/":        false,
		"refs/heads/release":         false,
		"refs/heads/main2":           false,
		"refs/heads/main/x":          false,
		"refs/tags/v1":               true,
		"refs/tags/v2":               false,
		"refs/heads/wardyn/abc/work": false,
	} {
		if got := GitHubReadRefAllowed(refs, ref); got != want {
			t.Errorf("%q = %v, want %v", ref, got, want)
		}
	}
	if GitHubReadRefAllowed([]string{"refs/heads/*"}, "refs/heads/wardyn/abc/work") {
		t.Error("refs/heads/* reads a run namespace")
	}
	if !GitHubReadRefAllowed([]string{"refs/heads/*"}, "refs/heads/a/b") {
		t.Error("refs/heads/* refused a branch")
	}
	if GitHubReadRefAllowed(nil, "refs/heads/main") || GitHubReadRefAllowed([]string{}, "refs/heads/main") {
		t.Error("an empty list reads a ref")
	}
}

func TestMeetGitHubReadRefs(t *testing.T) {
	p := func(s ...string) *[]string {
		if s == nil {
			s = []string{}
		}
		return &s
	}
	cases := []struct {
		name string
		a, b *[]string
		want *[]string
	}{
		{"both unscoped", nil, nil, nil},
		{"a unscoped", nil, p("refs/heads/a"), p("refs/heads/a")},
		{"b unscoped", p("refs/heads/a"), nil, p("refs/heads/a")},
		{"narrower wins", p("refs/heads/*"), p("refs/heads/a/*", "refs/tags/v1"), p("refs/heads/a/*")},
		{"exact under prefix", p("refs/heads/a/*"), p("refs/heads/a/b"), p("refs/heads/a/b")},
		{"disjoint is empty", p("refs/heads/a"), p("refs/heads/b"), p()},
		{"empty stays empty", p(), p("refs/heads/a"), p()},
		{"sorted and deduped", p("refs/heads/b", "refs/heads/a", "refs/heads/a"), p("refs/heads/*"), p("refs/heads/a", "refs/heads/b")},
		{"nested prefixes", p("refs/heads/a/*"), p("refs/heads/a/b/*"), p("refs/heads/a/b/*")},
		{"similar prefix not covered", p("refs/heads/a/*"), p("refs/heads/ab/*"), p()},
	}
	for _, c := range cases {
		got := MeetGitHubReadRefs(c.a, c.b)
		if (got == nil) != (c.want == nil) || (got != nil && !reflect.DeepEqual(*got, *c.want)) {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestGitHubReadRefsWithin(t *testing.T) {
	p := func(s ...string) *[]string { return &s }
	if err := GitHubReadRefsWithin(nil, nil); err != nil {
		t.Errorf("no ceiling, unscoped: %v", err)
	}
	if err := GitHubReadRefsWithin(p("refs/heads/x"), nil); err != nil {
		t.Errorf("no ceiling: %v", err)
	}
	if err := GitHubReadRefsWithin(nil, p("refs/heads/a")); err == nil {
		t.Error("unscoped under a ceiling accepted")
	}
	if err := GitHubReadRefsWithin(p(), p("refs/heads/a")); err != nil {
		t.Errorf("empty under a ceiling: %v", err)
	}
	if err := GitHubReadRefsWithin(p("refs/heads/a/b", "refs/tags/v1"), p("refs/heads/a/*", "refs/tags/*")); err != nil {
		t.Errorf("covered: %v", err)
	}
	if err := GitHubReadRefsWithin(p("refs/heads/b"), p("refs/heads/a/*")); err == nil {
		t.Error("uncovered entry accepted")
	}
	if err := GitHubReadRefsWithin(p("refs/heads/a/*"), p("refs/heads/a/b")); err == nil {
		t.Error("wider prefix under an exact ceiling accepted")
	}
}

func TestGitHubReadRefPrefixes(t *testing.T) {
	got := GitHubReadRefPrefixes([]string{"refs/heads/main", "refs/heads/release/*", "refs/tags/*"})
	want := []string{"refs/heads/main", "refs/heads/release/", "refs/tags/"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}
