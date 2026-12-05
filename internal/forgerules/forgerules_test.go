// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package forgerules

import (
	"slices"
	"strings"
	"testing"
)

func active(id int64, paths ...string) Ruleset {
	return Ruleset{ID: id, Name: "paths", Target: "push", Enforcement: "active", BypassKnown: true, CanBypass: "never", FilePaths: paths}
}

// A ruleset with a bypass actor exempts that actor, so it does not bind "every pusher" and backs nothing.
// An unrelated contributor (no bypass role) is held by the ruleset with no bypass actor and by nothing else.
func TestGradeUnrelatedContributor(t *testing.T) {
	deny := []string{".github/workflows/**"}
	bound := active(7, ".github/workflows/**")
	if e := Grade("private", []Ruleset{bound}, deny); !e.Verified() || !slices.Equal(e.RulesetIDs, []int64{7}) {
		t.Fatalf("a ruleset with no bypass actor must back the pattern for every pusher: %+v", e)
	}
	exempt := bound
	exempt.BypassActors = 1
	e := Grade("private", []Ruleset{exempt}, deny)
	if e.Verified() || len(e.RulesetIDs) != 0 || !strings.Contains(strings.Join(e.Skipped, ";"), "bypass actor") {
		t.Fatalf("a ruleset with a bypass actor must back nothing and say why: %+v", e)
	}
	// GitHub leaves bypass_actors out for a reader without write access: absent is unknown, not empty.
	hidden := bound
	hidden.BypassKnown = false
	if e := Grade("private", []Ruleset{hidden}, deny); e.Verified() || !strings.Contains(strings.Join(e.Skipped, ";"), "bypass_actors") {
		t.Fatalf("a ruleset whose bypass_actors GitHub did not return must back nothing and say why: %+v", e)
	}
	// An org admin's own read can report always/exempt even with an empty list; absent is unverifiable.
	for _, mode := range []string{"always", "exempt", "pull_request", ""} {
		rs := bound
		rs.CanBypass = mode
		if Grade("private", []Ruleset{rs}, deny).Verified() {
			t.Errorf("current_user_can_bypass %q must not back a pattern", mode)
		}
	}
}

// A push ruleset reaches the fork network, so a fork of a private repository is graded on the rulesets
// GitHub lists for it; a fork whose listing carries none is graded unbacked, and a public fork has no
// push rulesets at all. Wardyn's own decision stays active in every case.
func TestGradeFork(t *testing.T) {
	deny := []string{".github/workflows/**", "infra/"}
	inherited := active(9, ".github/workflows/**", "infra/**")
	if e := Grade("private", []Ruleset{inherited}, deny); len(e.Backed) != 2 || !slices.Equal(e.RulesetIDs, []int64{9}) {
		t.Fatalf("a fork listing the parent's push ruleset must be backed by it: %+v", e)
	}
	if e := Grade("private", nil, deny); e.Verified() || !slices.Equal(e.Unbacked, deny) {
		t.Fatalf("a fork listing no push ruleset must back nothing: %+v", e)
	}
	e := Grade("public", []Ruleset{inherited}, deny)
	if e.Verified() || !strings.Contains(e.Skipped[0], "private and internal") {
		t.Fatalf("a public repository has no push rulesets: %+v", e)
	}
	if e := Grade("", []Ruleset{inherited}, deny); e.Verified() {
		t.Fatalf("unknown visibility must back nothing: %+v", e)
	}
}

func TestGradeRulesetStates(t *testing.T) {
	deny := []string{"secrets/**"}
	for name, mut := range map[string]func(*Ruleset){
		"evaluate":      func(r *Ruleset) { r.Enforcement = "evaluate" },
		"disabled":      func(r *Ruleset) { r.Enforcement = "disabled" },
		"branch target": func(r *Ruleset) { r.Target = "branch" },
	} {
		rs := active(3, "secrets/**")
		mut(&rs)
		if e := Grade("internal", []Ruleset{rs}, deny); e.Verified() {
			t.Errorf("%s ruleset must back nothing: %+v", name, e)
		}
	}
	if e := Grade("internal", []Ruleset{active(3, "secrets/**")}, deny); !e.Verified() {
		t.Errorf("internal repository with an active push ruleset must back it: %+v", e)
	}
}

func TestGradeOnlyDeniesMapAndUnrepresentableStayUnbacked(t *testing.T) {
	rs := active(5, ".github/workflows/**", "*.pem", "a[bc]/**", "x/**/y")
	deny := []string{"/.github/workflows/**", "*.pem", "a[bc]/**", "x/**/y", "not-in-ruleset/**", "a**b/c"}
	e := Grade("private", []Ruleset{rs}, deny)
	if want := []string{"/.github/workflows/**", "*.pem", "x/**/y"}; !slices.Equal(e.Backed, want) {
		t.Errorf("backed = %v, want %v", e.Backed, want)
	}
	if want := []string{"a[bc]/**", "not-in-ruleset/**", "a**b/c"}; !slices.Equal(e.Unbacked, want) {
		t.Errorf("unbacked = %v, want %v (a character class or an embedded ** is not compared, and a missing pattern is Wardyn's alone)", e.Unbacked, want)
	}
	// Only the normalised form counts: a trailing slash reads as /**, and the entry as written is no spelling.
	if e := Grade("private", []Ruleset{active(5, "infra/**")}, []string{"infra/"}); !e.Verified() {
		t.Errorf("infra/ must read as infra/**: %+v", e)
	}
	for _, c := range []struct{ spelled, deny string }{{"secrets/", "secrets/"}, {"/x/**", "/x/**"}, {"/x/**", "x/**"}} {
		if e := Grade("private", []Ruleset{active(5, c.spelled)}, []string{c.deny}); e.Verified() {
			t.Errorf("a ruleset spelling %q must not back %q: %+v", c.spelled, c.deny, e)
		}
	}
}

func TestDescribe(t *testing.T) {
	if got := Describe(Grade("private", []Ruleset{active(4, "a/**")}, nil)); !strings.Contains(got, "4 (a/**)") || !strings.Contains(got, "only reads") {
		t.Errorf("describe = %q", got)
	}
	if got := Describe(Grade("public", nil, nil)); !strings.Contains(got, "private and internal") {
		t.Errorf("describe public = %q", got)
	}
	if got := Describe(Grade("private", nil, nil)); got != "" {
		t.Errorf("a private repository with no ruleset says nothing, got %q", got)
	}
}

// A read that did not cover every ruleset cannot call an unspelled pattern "Wardyn's rules alone": it
// is unknown, the positive evidence stays, and the description says the read was incomplete.
func TestGradeIncompleteReadIsUnknownNotUnbacked(t *testing.T) {
	deny := []string{".github/workflows/**", "infra/**"}
	rs := []Ruleset{active(7, ".github/workflows/**")}

	complete := GradeRead("private", rs, deny, "")
	if !slices.Equal(complete.Unbacked, []string{"infra/**"}) || len(complete.Unknown) != 0 || complete.Incomplete != "" {
		t.Fatalf("a complete read leaves the unspelled pattern Wardyn's alone: %+v", complete)
	}
	partial := GradeRead("private", rs, deny, "only the first page of 100 rulesets was read")
	if !partial.Verified() || !slices.Equal(partial.Backed, []string{".github/workflows/**"}) {
		t.Errorf("an incomplete read keeps what it did observe: %+v", partial)
	}
	if len(partial.Unbacked) != 0 || !slices.Equal(partial.Unknown, []string{"infra/**"}) || partial.Inspected != 1 {
		t.Errorf("an incomplete read must grade the rest unknown, not unbacked: %+v", partial)
	}
	// Nothing observed and the read incomplete: not verified, and described as unknown, not as none.
	none := GradeRead("private", nil, deny, "more than 10 active push rulesets exist and only the first 10 were read")
	if none.Verified() || len(none.Unbacked) != 0 || len(none.Unknown) != 2 {
		t.Errorf("incomplete read with no rulesets: %+v", none)
	}
	if d := Describe(none); !strings.Contains(d, "was observed among the 0 inspected") || !strings.Contains(d, "unknown") || strings.Contains(d, "restricts file paths for every pusher (") {
		t.Errorf("Describe of an incomplete negative: %q", d)
	}
	if d := Describe(partial); !strings.Contains(d, "read was incomplete") {
		t.Errorf("Describe of an incomplete positive: %q", d)
	}
	// A public repository has no push rulesets whatever was left unread.
	if e := GradeRead("public", nil, deny, "only the first page"); e.Incomplete != "" || len(e.Unbacked) != 2 || len(e.Unknown) != 0 {
		t.Errorf("public repository: %+v", e)
	}
}
