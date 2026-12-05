// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package contentscan

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
)

// upstreamGitleaksSHA256 is the hash of gitleaks v8.30.1's config/gitleaks.toml (gitleaks/SOURCE.txt
// records the same value). The expectations below are read off that release, so they hold only for it.
const upstreamGitleaksSHA256 = "e163e53b9e7e8a8511e77271e2b323ed057759542a6d988258afe3a1fa329caf"

// TestGitleaksImporterPinnedToUpstream pins the importer's output to the v8.30.1 rule file: the
// file's hash, the counts of what it holds, and the semantics of representative rules (entropy floor,
// secret group, keyword list, allowlists), so an upgrade that changes what a rule means fails here
// rather than passing as pattern-equivalent.
func TestGitleaksImporterPinnedToUpstream(t *testing.T) {
	sum := sha256.Sum256([]byte(gitleaksTOML))
	if got := hex.EncodeToString(sum[:]); got != upstreamGitleaksSHA256 {
		t.Fatalf("gitleaks.toml sha256 = %s, want the v8.30.1 file %s: update SOURCE.txt and every pinned expectation in this test together", got, upstreamGitleaksSHA256)
	}
	doc, err := parseGitleaksTOML(gitleaksTOML)
	if err != nil {
		t.Fatal(err)
	}
	allowlists, targets := 0, map[string]int{}
	for _, r := range doc.rules {
		allowlists += len(r.allowlists)
		for _, a := range r.allowlists {
			targets[a.regexTarget+"/"+a.condition]++
		}
	}
	if len(doc.rules) != 222 || allowlists != 13 {
		t.Errorf("v8.30.1 holds 222 rules and 13 rule allowlists, parsed %d and %d", len(doc.rules), allowlists)
	}
	for kind, want := range map[string]int{"/": 9, "match/": 2, "line/": 1, "line/AND": 1} {
		if targets[kind] != want {
			t.Errorf("rule allowlists of kind %q: parsed %d, v8.30.1 has %d", kind, targets[kind], want)
		}
	}
	if len(doc.global.regexes) != 13 || len(doc.global.stopwords) != 2 || len(doc.global.paths) != 25 {
		t.Errorf("global allowlist parsed %d regexes, %d stopwords, %d paths; v8.30.1 has 13, 2, 25",
			len(doc.global.regexes), len(doc.global.stopwords), len(doc.global.paths))
	}
	byID := map[string]tomlRule{}
	for _, r := range doc.rules {
		byID[r.id] = r
	}
	for _, want := range []struct {
		id         string
		entropy    float64
		group      int
		keywords   int
		allowlists int
	}{
		{"github-pat", 3, 0, 1, 1},
		{"gitlab-pat", 3, 0, 1, 0},
		{"aws-access-token", 3, 0, 5, 1},
		{"generic-api-key", 3.5, 0, 10, 4},
		{"sonar-api-token", 0, 2, 1, 0},
		{"private-key", 0, 0, 1, 0},
	} {
		got, ok := byID[want.id]
		if !ok {
			t.Errorf("rule %s is missing from the import", want.id)
			continue
		}
		if got.entropy != want.entropy || got.secretGroup != want.group || len(got.keywords) != want.keywords || len(got.allowlists) != want.allowlists {
			t.Errorf("rule %s: entropy %v group %d keywords %d allowlists %d; v8.30.1 has %v %d %d %d", want.id,
				got.entropy, got.secretGroup, len(got.keywords), len(got.allowlists), want.entropy, want.group, want.keywords, want.allowlists)
		}
	}
}

// TestGitleaksImporterRejectsWhatItCannotEvaluate: every key the importer does not evaluate, every
// value of the wrong type and every unknown selector stops the import, so a rule file that carries a
// predicate Wardyn would silently skip cannot be built into the detector. The only keys dropped are
// the documentation ones in ignoredTOMLKeys.
func TestGitleaksImporterRejectsWhatItCannotEvaluate(t *testing.T) {
	rule := func(body string) string { return "[[rules]]\nid = \"x\"\nregex = '''abc'''\n" + body }
	allow := func(body string) string { return rule("[[rules.allowlists]]\n" + body) }
	for name, bad := range map[string]string{
		"unknown rule key":           rule("skipReport = true\n"),
		"unknown rule key, string":   rule("required = \"y\"\n"),
		"unknown allowlist key":      allow("commits = [\"abc\"]\n"),
		"unknown allowlist selector": allow("targetRules = [\"x\"]\n"),
		"unknown preamble key":       "extend = \"base\"\n[[rules]]\nid = \"x\"\n",
		"entropy as a string":        rule("entropy = \"3.5\"\n"),
		"entropy negative":           rule("entropy = -1\n"),
		"keywords as a string":       rule("keywords = \"abc\"\n"),
		"regex as an array":          "[[rules]]\nid = \"x\"\nregex = ['''abc''']\n",
		"id as a number":             "[[rules]]\nid = 5\n",
		"secretGroup fractional":     rule("secretGroup = 1.5\n"),
		"secretGroup as a string":    rule("secretGroup = \"2\"\n"),
		"regexes as a string":        allow("regexes = '''abc'''\n"),
		"stopwords as a number":      allow("stopwords = 4\n"),
		"unknown regexTarget":        allow("regexTarget = \"file\"\nregexes = ['''a''']\n"),
		"unknown condition":          allow("condition = \"XOR\"\nregexes = ['''a''']\n"),
		"condition as an array":      allow("condition = [\"AND\"]\n"),
		"duplicate key":              rule("regex = '''def'''\n"),
		"global allowlist key":       "[allowlist]\ncommits = [\"abc\"]\n",
		"global allowlist type":      "[allowlist]\nregexes = 7\n",
		"bare word value":            rule("entropy = true\n"),
	} {
		if _, err := parseGitleaksTOML(bad); err == nil {
			t.Errorf("%s: parseGitleaksTOML accepted %q", name, bad)
		}
	}
	// What is explicitly ignored still imports, and nothing else changes.
	doc, err := parseGitleaksTOML("title = \"t\"\nminVersion = \"v8.0.0\"\n" + rule("description = \"d\"\ntags = [\"a\"]\nentropy = 3\n"))
	if err != nil {
		t.Fatalf("documentation keys must import: %v", err)
	}
	if len(doc.rules) != 1 || doc.rules[0].entropy != 3 || doc.rules[0].regex != "abc" {
		t.Errorf("import of a rule with documentation keys: %+v", doc.rules)
	}
	for key := range ignoredTOMLKeys {
		for name, kinds := range map[string]map[string]tomlKind{"rule": tomlRuleKeys, "allowlist": tomlAllowKeys, "preamble": tomlPreambleKeys} {
			if _, ok := kinds[key]; ok {
				t.Errorf("%q is both ignored and supported in the %s table", key, name)
			}
		}
	}
	if strings.Contains(strings.Join(mapKeys(ignoredTOMLKeys), ","), "skipReport") {
		t.Error("skipReport changes what is reported and must not be ignored")
	}
}

func mapKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
