// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package contentscan

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"regexp/syntax"
	"strings"
	"testing"
)

// cat joins the pieces of a fake credential at run time, so the source file never holds a string
// shaped like one (the repository's own secret scan reads test files too).
func cat(parts ...string) string { return strings.Join(parts, "") }

// mixed returns n characters of a fixed mixed-case alphanumeric run: enough entropy to pass every
// rule's floor, and the same on every run.
func mixed(n int) string {
	const alphabet = "aB3dE5gH7jK9mN1pQ2rS4tU6vW8xY0zC"
	return strings.Repeat(alphabet, n/len(alphabet)+1)[:n]
}

func ruleByID(t *testing.T, id string) *gitleaksRule {
	t.Helper()
	for i := range loadGitleaks().rules {
		if r := &loadGitleaks().rules[i]; r.id == id {
			return r
		}
	}
	t.Fatalf("no vendored rule %q", id)
	return nil
}

func scanText(text string) []Finding {
	var out []Finding
	regexSecretDetector{}.Scan(Span{FieldPath: "leaf", Text: text}, &out)
	return out
}

func detectorSet(fs []Finding) map[string]Severity {
	m := map[string]Severity{}
	for _, f := range fs {
		m[f.Detector] = f.Severity
	}
	return m
}

// legacySamples is one credential per rule of the original catalog (secretRules), with the severity
// the catalog has always given it.
func legacySamples() map[string]struct {
	text string
	sev  Severity
} {
	type s = struct {
		text string
		sev  Severity
	}
	return map[string]s{
		"aws-access-key-id":       {cat("AKIA", "ABCDEFGHIJKLMNOP"), SevHigh},
		"github-pat":              {cat("ghp", "_", mixed(36)), SevHigh},
		"github-fine-grained-pat": {cat("github", "_pat_", mixed(82)), SevHigh},
		"slack-token":             {cat("xox", "b-1234567890-1234567890123-", mixed(24)), SevHigh},
		"slack-webhook":           {cat("https://hooks.slack", ".com/services/T", mixed(8), "/B", mixed(8), "/", mixed(24)), SevHigh},
		"google-api-key":          {cat("AI", "za", mixed(35)), SevHigh},
		"stripe-key":              {cat("sk_", "live_", mixed(24)), SevHigh},
		"private-key-pem":         {cat("-----BEGIN ", "RSA PRIVATE KEY-----"), SevCritical},
		"jwt":                     {cat("eyJ", "hbGciOiJIUzI1NiJ9.", "eyJ", "zdWIiOiIxMjM0NTY3ODkwIn0.", "abcdefghijk"), SevMedium},
	}
}

// TestGitleaksExistingRuleIDsMap pins the id contract: every rule id of the original catalog still
// names its findings, with the same severity, exactly once per span; and each id either is a
// gitleaks id letter for letter or is the target of a documented alias row (gitleaksAlias).
func TestGitleaksExistingRuleIDsMap(t *testing.T) {
	samples := legacySamples()
	byID := map[string]bool{}
	for _, r := range loadGitleaks().rules {
		byID[r.id] = true
	}
	aliased := map[string]bool{}
	for from, to := range gitleaksAlias {
		if !byID[from] {
			t.Errorf("alias row %q names no vendored rule", from)
		}
		aliased[to] = true
	}
	for _, old := range secretRules {
		if !byID[old.name] && !aliased[old.name] {
			t.Errorf("original rule id %q is neither a gitleaks id nor an alias target: document it in gitleaksAlias", old.name)
		}
		sample, ok := samples[old.name]
		if !ok {
			t.Fatalf("no sample for original rule %q", old.name)
		}
		fs := scanText("prefix " + sample.text + " suffix")
		count := 0
		for _, f := range fs {
			if f.Detector == "regex:"+old.name {
				count++
				if f.Severity != sample.sev || f.Severity != old.severity {
					t.Errorf("%s: severity %s, the original catalog says %s", old.name, f.Severity, old.severity)
				}
			}
		}
		if count != 1 {
			t.Errorf("%s: %d findings under the original id, want exactly 1 (an aliased gitleaks rule must not add a second)", old.name, count)
		}
		if name, found := MatchSecretFormat(sample.text); !found || name != old.name {
			t.Errorf("MatchSecretFormat(%s sample) = %q, %v; want %q", old.name, name, found, old.name)
		}
	}
	for from, to := range gitleaksAlias {
		var legacy *secretRule
		for i := range secretRules {
			if secretRules[i].name == to {
				legacy = &secretRules[i]
			}
		}
		if legacy == nil {
			t.Errorf("alias %s -> %s: target is not an original id", from, to)
		} else if got := ruleSeverity[from]; got != legacy.severity {
			t.Errorf("alias %s has severity %s, its original %s has %s", from, got, to, legacy.severity)
		}
	}
}

// TestGitleaksSeverityTable is the upgrade guard: every compiled rule has a row, no row outlives its
// rule, and every severity is a level the engine blocks on.
func TestGitleaksSeverityTable(t *testing.T) {
	loaded := map[string]bool{}
	for _, r := range loadGitleaks().rules {
		loaded[r.id] = true
		if sev, ok := ruleSeverity[r.id]; !ok || severityRank(sev) == 0 {
			t.Errorf("rule %s has no severity row (got %q): decide it in gitleaks_severity.go", r.id, sev)
		}
	}
	// Only a rule with an original-catalog counterpart, or a prefixed provider token, may block by default.
	for _, r := range loadGitleaks().rules {
		_, aliased := gitleaksAlias[r.id]
		original := aliased
		for _, old := range secretRules {
			original = original || old.name == r.id
		}
		if sev := ruleSeverity[r.id]; severityRank(sev) > severityRank(SevInfo) && !original && !r.refusal && sev != SevHigh {
			t.Errorf("rule %s is %s but has no original counterpart and is not a pinned prefixed rule: it must be info", r.id, sev)
		}
		if ruleSeverity[r.id] == SevInfo && (r.refusal || original) {
			t.Errorf("rule %s is info but is a pinned or original rule", r.id)
		}
	}
	for id := range ruleSeverity {
		if !loaded[id] {
			t.Errorf("severity row %q names no compiled rule", id)
		}
	}
}

// TestGitleaksRefusalListIsPrefixedOnly holds the pinned refusal list to the high-precision
// contract: each id is a compiled rule, listed once, never a keyword-context or generic rule, and
// never below medium severity.
func TestGitleaksRefusalListIsPrefixedOnly(t *testing.T) {
	seen := map[string]bool{}
	for _, id := range refusalRuleIDs {
		if seen[id] {
			t.Errorf("refusal rule %s listed twice", id)
		}
		seen[id] = true
		r := ruleByID(t, id)
		if !r.refusal {
			t.Errorf("rule %s is on the refusal list but not marked", id)
		}
		if contextPrefixed(r.re.String()) {
			t.Errorf("rule %s opens with a keyword-context prefix: not a prefixed pattern", id)
		}
		if severityRank(r.severity) < severityRank(SevMedium) {
			t.Errorf("refusal rule %s has severity %s", id, r.severity)
		}
	}
	for _, generic := range []string{"generic-api-key", "curl-auth-header", "curl-auth-user", "vault-service-token", "twilio-api-key"} {
		if seen[generic] {
			t.Errorf("%s must not be a refusal rule", generic)
		}
	}
}

// TestGitleaksTOMLParserLosesNothing checks the reader against the raw file: as many rules, regexes,
// keyword lists and entropy floors parsed as the file declares, and a malformed file is an error.
func TestGitleaksTOMLParserLosesNothing(t *testing.T) {
	doc, err := parseGitleaksTOML(gitleaksTOML)
	if err != nil {
		t.Fatal(err)
	}
	count := func(re string) int { return len(regexp.MustCompile(re).FindAllString(gitleaksTOML, -1)) }
	var withRegex, withKeywords, withEntropy int
	for _, r := range doc.rules {
		if r.id == "" {
			t.Error("a rule parsed without an id")
		}
		if r.regex != "" {
			withRegex++
		}
		if len(r.keywords) > 0 {
			withKeywords++
		}
		if r.entropy != 0 {
			withEntropy++
		}
	}
	for name, pair := range map[string][2]int{
		"rules":    {len(doc.rules), count(`(?m)^\[\[rules\]\]$`)},
		"regexes":  {withRegex, count(`(?m)^regex = `)},
		"keywords": {withKeywords, count(`(?m)^keywords = `)},
		"entropy":  {withEntropy, count(`(?m)^entropy = `)},
	} {
		if pair[0] != pair[1] {
			t.Errorf("%s: parsed %d, the file declares %d", name, pair[0], pair[1])
		}
	}
	if len(doc.global.regexes) == 0 || len(doc.global.stopwords) == 0 {
		t.Errorf("the global allowlist parsed empty: %+v", doc.global)
	}
	for _, bad := range []string{"[[other]]\n", "[[rules.allowlists]]\n", "[[rules]]\nregex = '''abc\n", "[[rules]]\nkeywords = [\"a\"\n"} {
		if _, err := parseGitleaksTOML(bad); err == nil {
			t.Errorf("parseGitleaksTOML(%q) = nil, want an error", bad)
		}
	}
	// Upgrade guard: the count the rest of this change was weighed against.
	if got, want := len(loadGitleaks().rules), len(doc.rules)-5; got != want {
		t.Errorf("compiled %d rules, want %d (the file's rules less the 5 that apply only to named file paths)", got, want)
	}
}

// TestGitleaksRuleJudgment checks entropy floors and allowlists the way gitleaks applies them: a
// low-entropy value, a stopword and a placeholder are excused; a real-looking value is not.
func TestGitleaksRuleJudgment(t *testing.T) {
	hit := func(text string) bool { return detectorSet(scanText(text))["regex:generic-api-key"] != "" }
	if !hit(cat(`api_key = "`, mixed(24), `"`)) {
		t.Error("a mixed-case key assigned to api_key must be found")
	}
	if hit(cat(`api_key = "`, strings.Repeat("a", 24), `"`)) {
		t.Error("a one-letter value is below the entropy floor")
	}
	if hit(cat(`secret_key: "`, "authorization", mixed(6), `"`)) {
		t.Error("a value holding a stopword must be excused")
	}
	for _, text := range []string{
		`import { secretKey } from "./config"`,
		cat("the ", "tokenizer", " function"),
	} {
		if hit(text) {
			t.Errorf("%q must not be a finding", text)
		}
	}
}

// TestGitleaksWindowedRulesMatchWholeSpanRuns proves the keyword-window speed-up finds what a
// whole-span run finds: for every windowed rule, on the ordinary-traffic files and on a span that
// holds real context hits, both return the same matches.
func TestGitleaksWindowedRulesMatchWholeSpanRuns(t *testing.T) {
	texts := []string{
		"DATADOG_API_KEY = \"" + strings.ToLower(mixed(40)) + "\"\n" +
			"zendesk_secret: " + strings.ToLower(mixed(40)) + "\n" +
			strings.Repeat("filler line with api and key words\n", 400) +
			"mailgun_api_key = key-" + strings.ToLower(mixed(32)) + "\n",
	}
	files, err := filepath.Glob("testdata/ordinary/*")
	if err != nil || len(files) == 0 {
		t.Fatalf("no ordinary-traffic files: %v", err)
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		texts = append(texts, string(b))
	}
	windowed, found := 0, 0
	for _, text := range texts {
		lower := asciiLower(text)
		for i := range loadGitleaks().rules {
			r := &loadGitleaks().rules[i]
			if r.window == 0 || !r.hasKeyword(lower) {
				continue
			}
			windowed++
			want := r.re.FindAllStringSubmatchIndex(text, maxGitleaksCandidates)
			if got := r.candidates(text, lower); !reflect.DeepEqual(got, want) && len(got)+len(want) > 0 {
				t.Errorf("%s: windowed run found %v, whole-span run %v", r.id, got, want)
			}
			found += len(want)
		}
	}
	if windowed == 0 || found == 0 {
		t.Fatalf("the check ran %d windowed rules and saw %d matches: it proves nothing", windowed, found)
	}
	if n := countWindowed(); n < 90 {
		t.Errorf("only %d rules are windowed; the context-prefix detection has regressed", n)
	}
}

func countWindowed() int {
	n := 0
	for _, r := range loadGitleaks().rules {
		if r.window > 0 {
			n++
		}
	}
	return n
}

// TestGitleaksFindingIsContentFree: a finding from a vendored rule carries the rule id and span only.
func TestGitleaksFindingIsContentFree(t *testing.T) {
	secret := cat("glpat", "-", mixed(20))
	eng := patternsEngine(t, "alert", "")
	body, _ := json.Marshal(map[string]any{"messages": []map[string]string{{"role": "user", "content": "deploy with " + secret + " now"}}})
	res, _, err := eng.ScanRequest(ChannelGeneric, body)
	if err != nil {
		t.Fatal(err)
	}
	var got *Finding
	for i := range res.Findings {
		if res.Findings[i].Detector == "regex:gitlab-pat" {
			got = &res.Findings[i]
		}
	}
	if got == nil {
		t.Fatalf("no regex:gitlab-pat finding in %+v", res.Findings)
	}
	if got.Severity != SevHigh || got.Sample != maskedPlaceholder || got.Length != len(secret) {
		t.Errorf("finding = %+v, want high severity, masked sample, length %d", *got, len(secret))
	}
	raw, _ := json.Marshal(res)
	if strings.Contains(string(raw), mixed(20)) || strings.Contains(string(raw), "glpat-") {
		t.Errorf("the result carries the secret: %s", raw)
	}
	// A pinned-prefix secret used as a JSON key is masked out of the field path too.
	keyBody, _ := json.Marshal(map[string]any{secret: "value"})
	kres, _, _ := eng.ScanRequest(ChannelGeneric, keyBody)
	for _, f := range kres.Findings {
		if strings.Contains(f.FieldPath, mixed(20)) {
			t.Errorf("field path %q carries the key's secret", f.FieldPath)
		}
	}
}

// literalChars is the fewest fixed characters any way of matching the expression must contain: a
// concatenation adds its parts (the parser factors "fm1a_|fm2_" into "fm" plus a choice, so a run of
// literals is not one node), an alternation takes its weakest branch, and a character class adds none.
func literalChars(re *syntax.Regexp) int {
	switch re.Op {
	case syntax.OpLiteral:
		return len(re.Rune)
	case syntax.OpCapture, syntax.OpPlus:
		return literalChars(re.Sub[0])
	case syntax.OpRepeat:
		if re.Min < 1 {
			return 0
		}
		return literalChars(re.Sub[0])
	case syntax.OpConcat:
		total := 0
		for _, s := range re.Sub {
			total += literalChars(s)
		}
		return total
	case syntax.OpAlternate:
		least := -1
		for _, s := range re.Sub {
			if n := literalChars(s); least < 0 || n < least {
				least = n
			}
		}
		return max(least, 0)
	}
	return 0
}

// TestGitleaksRefusalRulesEveryAlternativeHasALiteral: a rule with one alternative that is only a
// character class (sourcegraph's bare 40-hex form) would refuse a git SHA, so each alternative of each
// pinned rule must carry a literal. The case that prompted the check is also pinned directly.
func TestGitleaksRefusalRulesEveryAlternativeHasALiteral(t *testing.T) {
	for _, id := range refusalRuleIDs {
		parsed, err := syntax.Parse(ruleByID(t, id).re.String(), syntax.Perl)
		if err != nil {
			t.Fatalf("%s: %v", id, err)
		}
		if n := literalChars(parsed); n < 3 {
			t.Errorf("pinned rule %s has an alternative with only %d fixed characters (no literal prefix): %s", id, n, ruleByID(t, id).re.String())
		}
	}
	sha := "0123456789abcdef0123456789abcdef01234567"
	for _, text := range []string{sha, "https://sourcegraph.com/github.com/acme/app@" + sha, "commit " + sha} {
		if name, found := MatchSecretFormat(text); found {
			t.Errorf("MatchSecretFormat(%q) = %q: a git SHA is not a credential", text, name)
		}
		if got := maskFormats("refs." + text); got != "refs."+text {
			t.Errorf("maskFormats hid a git SHA: %q", got)
		}
	}
}

// TestGitleaksDecoysCannotHideAToken: a span of look-alikes that every allowlist and entropy check
// excuses, followed by a real token, still yields a finding once the candidate bound is reached; a few
// look-alikes alone do not.
func TestGitleaksDecoysCannotHideAToken(t *testing.T) {
	decoy := cat("glpat", "-", strings.Repeat("a", 20)) // below the rule's entropy floor
	real := cat("glpat", "-", mixed(20))
	few := strings.Repeat(decoy+" ", 5)
	many := strings.Repeat(decoy+" ", maxGitleaksCandidates+8)
	has := func(text string) bool { return detectorSet(scanText(text))["regex:gitlab-pat"] != "" }
	if has(few) {
		t.Error("five excused look-alikes must not be a finding")
	}
	if !has(few + real) {
		t.Error("a real token after a few decoys must be found")
	}
	if !has(many) {
		t.Error("more look-alikes than the candidate bound must be reported, not silently passed")
	}
	if !has(many + real) {
		t.Error("a real token behind more decoys than the candidate bound was missed")
	}
}
