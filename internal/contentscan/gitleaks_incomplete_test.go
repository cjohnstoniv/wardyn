// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package contentscan

import (
	"slices"
	"strings"
	"testing"
)

// decoyToken is a gitlab-pat look-alike under the rule's entropy floor: every pass excuses it.
func decoyToken() string { return cat("glpat", "-", strings.Repeat("a", 20)) }

// TestGitleaksLateDetectionAfterTheCandidateCap: a real token behind more look-alikes than the
// first-pass bound is still found, at the real token's own offset (never a decoy's), and a span of
// look-alikes alone is a clean negative that is not flagged incomplete.
func TestGitleaksLateDetectionAfterTheCandidateCap(t *testing.T) {
	decoy, real := decoyToken(), cat("glpat", "-", mixed(20))
	for _, n := range []int{5, maxGitleaksCandidates, maxGitleaksCandidates + 1, maxGitleaksCandidates + 8, 1000} {
		decoys := strings.Repeat(decoy+" ", n)
		text := decoys + real
		var fs []Finding
		incomplete := regexSecretDetector{}.scanIncomplete(Span{FieldPath: "leaf", Text: text}, &fs)
		var found *Finding
		for i := range fs {
			if fs[i].Detector == "regex:gitlab-pat" {
				found = &fs[i]
			}
		}
		if found == nil {
			t.Errorf("%d decoys then a real token: not found", n)
			continue
		}
		if found.Offset != len(decoys) || found.Length != len(real) {
			t.Errorf("%d decoys: finding at %d+%d, want the real token at %d+%d", n, found.Offset, found.Length, len(decoys), len(real))
		}
		if len(incomplete) != 0 {
			t.Errorf("%d decoys then a real token: scan flagged incomplete %v although it finished", n, incomplete)
		}
		if !refusesAs(text, "gitlab-pat") {
			t.Errorf("%d decoys then a real token: the refusal caller did not refuse it", n)
		}
		// The look-alikes alone are a negative: no finding, and the scan finished.
		var none []Finding
		if inc := (regexSecretDetector{}).scanIncomplete(Span{FieldPath: "leaf", Text: decoys}, &none); len(none) != 0 || len(inc) != 0 {
			t.Errorf("%d decoys alone: findings %v incomplete %v, want a clean negative", n, none, inc)
		}
		if name, ok := MatchSecretFormat(decoys); ok {
			t.Errorf("%d decoys alone: refused as %q", n, name)
		}
	}
}

// refusesAs reports whether the refusal caller names want for text.
func refusesAs(text, want string) bool {
	name, ok := MatchSecretFormat(text)
	return ok && name == want
}

// TestGitleaksTruncationIsNotANegative: a span with more look-alikes than even the second pass may
// judge ends as an explicit incomplete state: no finding is invented from an excused decoy, the
// Result records which rule was cut short in machine-readable fields, ShouldBlock keeps the existing
// fail-open default and blocks only when the policy fails closed, and the refusal caller fails closed.
func TestGitleaksTruncationIsNotANegative(t *testing.T) {
	decoys := strings.Repeat(decoyToken()+" ", maxGitleaksDeepCandidates+8)
	text := decoys + cat("glpat", "-", mixed(20))

	var fs []Finding
	incomplete := regexSecretDetector{}.scanIncomplete(Span{FieldPath: "leaf", Text: text}, &fs)
	if len(incomplete) != 1 || incomplete[0].name != "gitlab-pat" || incomplete[0].severity != SevHigh {
		t.Fatalf("incomplete rules = %+v, want gitlab-pat at high", incomplete)
	}
	for _, f := range fs {
		if f.Detector == "regex:gitlab-pat" {
			t.Errorf("an excused decoy was reported as a finding at %d+%d", f.Offset, f.Length)
		}
	}
	if name, ok := MatchSecretFormat(text); !ok || name != "gitlab-pat" {
		t.Errorf("refusal caller = %q, %v: an incomplete rule must refuse (fail closed)", name, ok)
	}

	eng := patternsEngine(t, "block", "high")
	res, _, err := eng.ScanRequest(ChannelGeneric, leafBody([]string{text}))
	if err != nil {
		t.Fatal(err)
	}
	if !res.ScanIncomplete || !res.Skipped || res.SkipReason != "rule_scan_incomplete" || !slices.Equal(res.IncompleteRules, []string{"gitlab-pat"}) {
		t.Errorf("result does not say the scan was incomplete: %+v", res)
	}
	if !eng.ShouldBlock(res) {
		t.Error("a decoy flood ahead of a real token must block when the incomplete rule is at or above block_min_severity, whatever on_scanner_error says")
	}
	if !eng.failOpen {
		t.Fatal("the fixture must run under the default fail-open policy")
	}

	// Below the threshold the pass is an ordinary skip: fail-open by default, closed under on_scanner_error=block.
	above := patternsEngine(t, "block", "critical")
	resAbove, _, _ := above.ScanRequest(ChannelGeneric, leafBody([]string{text}))
	if !resAbove.ScanIncomplete || above.ShouldBlock(resAbove) {
		t.Errorf("an incomplete high rule under block_min_severity critical must keep the fail-open default: %+v", resAbove)
	}
	above.failOpen = false
	if !above.ShouldBlock(resAbove) {
		t.Error("an incomplete rule pass must block when the policy fails closed")
	}

	// Alert mode keeps its behaviour: the flag is recorded and nothing blocks.
	alert := patternsEngine(t, "alert", "high")
	resAlert, _, _ := alert.ScanRequest(ChannelGeneric, leafBody([]string{text}))
	alert.failOpen = false
	if !resAlert.ScanIncomplete || alert.ShouldBlock(resAlert) {
		t.Errorf("alert mode must record the incomplete pass and never block: %+v", resAlert)
	}

	// A skip reason that arrived first keeps the slot, and the flag still carries the truncation.
	capped := patternsEngine(t, "block", "high")
	capped.maxBytes = len(text) + 10
	r2, _, _ := capped.ScanRequest(ChannelGeneric, leafBody([]string{strings.Repeat("x", len(text)+20), text}))
	if !r2.ScanIncomplete || r2.SkipReason != "span_oversize" {
		t.Errorf("incomplete flag behind an earlier skip: %+v", r2)
	}

	// An ordinary span is neither flagged nor skipped.
	clean, _, _ := patternsEngine(t, "block", "high").ScanRequest(ChannelGeneric, leafBody([]string{"ordinary prompt text"}))
	if clean.ScanIncomplete || clean.Skipped || len(clean.IncompleteRules) != 0 {
		t.Errorf("a clean span reported as incomplete: %+v", clean)
	}
}
