// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package contentscan

import (
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

// letters is a high-entropy run of mixed-case letters only: above generic-api-key's entropy floor, and
// excused by that rule's own allowlist for values with no digit.
func letters(n int) string {
	const alpha = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
	rng := rand.New(rand.NewSource(7))
	b := make([]byte, n)
	for i := range b {
		b[i] = alpha[rng.Intn(len(alpha))]
	}
	return string(b)
}

// state runs the detector over text and reports the findings' detectors and the rules left incomplete.
func state(text string) (map[string]Severity, []incompleteRule) {
	var fs []Finding
	inc := regexSecretDetector{}.scanIncomplete(Span{FieldPath: "leaf", Text: text}, &fs)
	return detectorSet(fs), inc
}

// TestGitleaksDeepPassBoundary pins the candidate bound of the deep pass at its edge: a real token that
// is the 4096th candidate is found, one more look-alike ahead of it leaves the pass incomplete, and the
// same two counts of look-alikes alone are a negative at 4096 and incomplete at 4097.
func TestGitleaksDeepPassBoundary(t *testing.T) {
	decoy, real := decoyToken(), cat("glpat", "-", mixed(20))
	for _, tc := range []struct {
		decoys   int
		withReal bool
		found    bool
		cut      bool
	}{
		{maxGitleaksDeepCandidates - 1, true, true, false}, // the real token is candidate 4096
		{maxGitleaksDeepCandidates, true, true, false},     // candidate 4097: judged, the bound counts the next one
		{maxGitleaksDeepCandidates + 1, true, false, true}, // candidate 4098 is never reached
		{maxGitleaksDeepCandidates, false, false, false},
		{maxGitleaksDeepCandidates + 1, false, false, true},
	} {
		text := strings.Repeat(decoy+" ", tc.decoys)
		if tc.withReal {
			text += real
		}
		found, inc := state(text)
		if got := found["regex:gitlab-pat"] != ""; got != tc.found {
			t.Errorf("%d decoys, real=%v: found=%v, want %v", tc.decoys, tc.withReal, got, tc.found)
		}
		if got := len(inc) == 1 && inc[0].name == "gitlab-pat"; got != tc.cut || (!tc.cut && len(inc) != 0) {
			t.Errorf("%d decoys, real=%v: incomplete=%+v, want cut=%v", tc.decoys, tc.withReal, inc, tc.cut)
		}
	}
}

// longLine is n excused generic-api-key candidates (letters only, above the entropy floor, excused by the
// rule's allowlist, so the line around each is read) on one line of about 900 KB, then a real key.
func longLine(n int) string {
	pad := strings.Repeat("z", 900_000)
	var b strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&b, `api_key = "%s" `, letters(24))
	}
	b.WriteString(pad)
	fmt.Fprintf(&b, ` api_key = "%s"`, mixed(24))
	return b.String()
}

// TestGitleaksLineWorkBoundIsForTheDeepPassOnly: the first maxGitleaksCandidates candidates are always
// judged, however long their line, so ten of them on a 900 KB line cannot hide a real key behind
// them. Past them the deep pass stops once maxGitleaksLineWork bytes of line have been read, and says
// so; just inside the bound it still finds the key.
func TestGitleaksLineWorkBoundIsForTheDeepPassOnly(t *testing.T) {
	for _, tc := range []struct {
		name string
		n    int
		want string // "found", "cut"
	}{
		{"ten excused candidates on a long line", 10, "found"},
		{"the whole first pass on a long line", maxGitleaksCandidates - 1, "found"},
		{"seven deep-pass candidates inside the bound", maxGitleaksCandidates + 7, "found"},
		{"eleven deep-pass candidates past the bound", maxGitleaksCandidates + 11, "cut"},
	} {
		found, inc := state(longLine(tc.n))
		gotFound := found["regex:generic-api-key"] != ""
		gotCut := len(inc) == 1 && inc[0].name == "generic-api-key"
		if (tc.want == "found") != gotFound || (tc.want == "cut") != gotCut {
			t.Errorf("%s: found=%v incomplete=%+v, want %s", tc.name, gotFound, inc, tc.want)
		}
	}
}

// TestGitleaksLineAllowlistExcusesAGenericKey: generic-api-key's allowlist on the line around a match
// (a Docker build secret mount, an import statement) excuses a value the rule would otherwise report.
func TestGitleaksLineAllowlistExcusesAGenericKey(t *testing.T) {
	key := `api_key = "` + mixed(24) + `"`
	if found, _ := state("deploy with " + key); found["regex:generic-api-key"] == "" {
		t.Fatal("the control key is not reported: the fixture proves nothing")
	}
	for name, line := range map[string]string{
		"a secret mount": "RUN --mount=type=secret,id=build " + key,
		"an import line": `import { a } from "b"; ` + key,
	} {
		if found, _ := state(line); found["regex:generic-api-key"] != "" {
			t.Errorf("%s: the line allowlist did not excuse the key", name)
		}
	}
}

// TestGitleaksIncompleteRulesNameTheFindingsRules: an aliased gitleaks rule is named as its findings are
// (aws-access-token is aws-access-key-id), and a rule past the 16-name cap still raises the block
// severity: only the audit list is capped, not what the scan could not rule out.
func TestGitleaksIncompleteRulesNameTheFindingsRules(t *testing.T) {
	example := cat("AKIA", "IOSFODNN7EXAMPLE") // excused by the rule's EXAMPLE allowlist
	_, inc := state(strings.Repeat(example+" ", maxGitleaksDeepCandidates+2))
	if len(inc) != 1 || inc[0].name != "aws-access-key-id" {
		t.Fatalf("incomplete = %+v, want the aliased name aws-access-key-id", inc)
	}

	var res Result
	var many []incompleteRule
	for i := 0; i < maxIncompleteRules+1; i++ {
		many = append(many, incompleteRule{name: fmt.Sprintf("rule-%02d", i), severity: SevInfo})
	}
	many[maxIncompleteRules] = incompleteRule{name: "rule-late", severity: SevHigh} // the 17th, past the cap
	noteIncomplete(&res, many)
	if len(res.IncompleteRules) != maxIncompleteRules || !res.ScanIncomplete {
		t.Fatalf("named rules = %d, want the cap %d", len(res.IncompleteRules), maxIncompleteRules)
	}
	eng := patternsEngine(t, "block", "high")
	if !eng.ShouldBlock(res) {
		t.Error("the only incomplete rule at or above block_min is past the audit cap, and the result must still block")
	}
	alert := patternsEngine(t, "alert", "high")
	if alert.ShouldBlock(res) {
		t.Error("alert mode must not block on an incomplete pass")
	}
	low := Result{}
	noteIncomplete(&low, many[:maxIncompleteRules])
	if eng.ShouldBlock(low) {
		t.Error("sixteen info-severity incomplete rules are below block_min and keep the fail-open default")
	}
}

// TestGitleaksImporterRejectsAnImpossibleRule: a secretGroup the regex does not have and a non-finite
// entropy floor stop compilation, as gitleaks's own loader refuses the first.
func TestGitleaksImporterRejectsAnImpossibleRule(t *testing.T) {
	rule := func(extra string) string { return "[[rules]]\nid = \"x\"\nregex = '''a(b)'''\n" + extra }
	for name, src := range map[string]string{
		"secretGroup past the regex's groups": rule("secretGroup = 2\n"),
		"entropy inf":                         rule("entropy = inf\n"),
		"entropy nan":                         rule("entropy = nan\n"),
	} {
		if _, err := compileGitleaks(src); err == nil {
			t.Errorf("%s: compileGitleaks accepted the rule", name)
		}
	}
	if _, err := compileGitleaks(rule("secretGroup = 1\nentropy = 3.5\n")); err != nil {
		t.Errorf("a valid secretGroup and entropy must compile: %v", err)
	}
}
