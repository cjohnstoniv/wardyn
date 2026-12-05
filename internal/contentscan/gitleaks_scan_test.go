// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package contentscan

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func ordinaryFiles(t *testing.T) map[string]string {
	t.Helper()
	paths, err := filepath.Glob("testdata/ordinary/*")
	if err != nil || len(paths) == 0 {
		t.Fatalf("no ordinary-traffic files: %v", err)
	}
	out := map[string]string{}
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		out[filepath.Base(p)] = string(b)
	}
	return out
}

// legacyMatch is MatchSecretFormat as it was before the vendored rules: the original catalog alone.
func legacyMatch(text string) (string, bool) {
	for _, rule := range secretRules {
		if rule.re.MatchString(text) {
			return rule.name, true
		}
	}
	return "", false
}

// TestGitleaksOrdinaryTrafficFalsePositives scans testdata/ordinary, real files of this repository
// (architecture prose, a Helm values file, a go.sum, a package.json, Go source, style docs) used as
// the content of ordinary coding-agent prompts; the tree holds no proxy capture to replay. Nothing
// at medium or above may fire, the refusal callers must refuse none of it, and the only findings
// left are the report-only generic rules (a go.sum hash next to a module name holding "key" is one).
func TestGitleaksOrdinaryTrafficFalsePositives(t *testing.T) {
	low := 0
	for name, text := range ordinaryFiles(t) {
		for _, f := range scanText(text) {
			switch {
			case severityRank(f.Severity) >= severityRank(SevMedium):
				t.Errorf("%s: %s (%s) at %d on ordinary content", name, f.Detector, f.Severity, f.Offset)
			case f.Detector != "regex:generic-api-key" || f.Severity != SevInfo:
				t.Errorf("%s: %s (%s): only the report-only generic rule may fire", name, f.Detector, f.Severity)
			default:
				low++
			}
		}
		if format, found := MatchSecretFormat(text); found {
			t.Errorf("%s: MatchSecretFormat refused ordinary content as %s", name, format)
		}
	}
	if low > 3 {
		t.Errorf("%d report-only generic findings on %d ordinary files: the generic rule has become noisy", low, len(ordinaryFiles(t)))
	}
}

// stringLeaves collects every key and string value of a decoded YAML or JSON document.
func stringLeaves(v any, out *[]string) {
	switch x := v.(type) {
	case string:
		*out = append(*out, x)
	case []any:
		for _, e := range x {
			stringLeaves(e, out)
		}
	case map[string]any:
		for k, e := range x {
			*out = append(*out, k)
			stringLeaves(e, out)
		}
	}
}

// TestGitleaksUpgradeStoredTemplatesAndHeaderConfigs is the upgrade test. A record stored before the
// vendored rules existed must not start being refused by the callers that refuse secret-shaped
// content (template fields and keys, an image record's user, an extra gateway header's value): every
// key and value of the shipped templates and policies, and a set of header configs as operators
// store them, is judged by MatchSecretFormat, which must answer exactly as the original catalog did.
func TestGitleaksUpgradeStoredTemplatesAndHeaderConfigs(t *testing.T) {
	var leaves []string
	for _, pattern := range []string{"../../examples/templates/*.yaml", "../../examples/policies/*.yaml", "../../examples/policies/*.json"} {
		files, err := filepath.Glob(pattern)
		if err != nil || len(files) == 0 {
			t.Fatalf("%s matched no stored record: %v", pattern, err)
		}
		for _, f := range files {
			raw, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			var doc any
			if err := yaml.Unmarshal(raw, &doc); err != nil {
				t.Fatalf("%s: %v", f, err)
			}
			stringLeaves(normalizeYAML(doc), &leaves)
		}
	}
	// llm_headers as stored: host -> header -> value.
	headerConfigs := map[string]map[string]string{
		"gateway.example.test": {
			"x-portkey-config":     "pc-team-1a2b3c",
			"x-portkey-provider":   "@openai-prod",
			"openai-organization":  "org-" + mixed(24),
			"openai-project":       "proj_" + mixed(24),
			"anthropic-version":    "2023-06-01",
			"anthropic-beta":       "prompt-caching-2024-07-31",
			"x-team":               "platform-sandbox",
			"x-request-source":     "https://console.example.test/runs/0f6c2f5e-8d7a-4a3b-9c1e-2b7d4e6f8a90",
			"x-forwarded-user":     "svc-wardyn-runner",
			"x-gateway-deployment": "gpt-4o-2024-08-06",
		},
	}
	for _, hs := range headerConfigs {
		for k, v := range hs {
			leaves = append(leaves, k, v)
		}
	}
	if len(leaves) < 100 {
		t.Fatalf("only %d stored strings examined: the fixture set shrank", len(leaves))
	}
	for _, s := range leaves {
		wantName, wantFound := legacyMatch(s)
		if gotName, gotFound := MatchSecretFormat(s); gotName != wantName || gotFound != wantFound {
			t.Errorf("stored value %q: MatchSecretFormat = %q,%v; the original catalog said %q,%v", s, gotName, gotFound, wantName, wantFound)
		}
	}
	// What the original catalog refused is still refused, under the same name.
	for name, sample := range legacySamples() {
		if got, found := MatchSecretFormat(sample.text); !found || got != name {
			t.Errorf("%s sample: MatchSecretFormat = %q,%v after the upgrade", name, got, found)
		}
	}
}

// normalizeYAML turns yaml.v3's map[string]any / map[any]any results into map[string]any.
func normalizeYAML(v any) any {
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			x[k] = normalizeYAML(e)
		}
		return x
	case map[any]any:
		m := map[string]any{}
		for k, e := range x {
			m[fmt.Sprint(k)] = normalizeYAML(e)
		}
		return m
	case []any:
		for i, e := range x {
			x[i] = normalizeYAML(e)
		}
	}
	return v
}

// TestGitleaksRefusalCoversProviderPrefixes shows what the pinned list adds: each credential is
// refused under its own id, and a generic assignment is not refused (it is only a prompt finding).
func TestGitleaksRefusalCoversProviderPrefixes(t *testing.T) {
	for want, text := range map[string]string{
		"gitlab-pat":         cat("glpat", "-", mixed(20)),
		"anthropic-api-key":  cat("sk-ant-", "api03-", mixed(93), "AA"),
		"npm-access-token":   cat("npm", "_", mixed(36)),
		"pypi-upload-token":  cat("pypi-", "AgEIcHlwaS5vcmc", mixed(60)),
		"sendgrid-api-token": cat("SG", ".", mixed(22), ".", mixed(43)),
	} {
		if got, found := MatchSecretFormat("token " + text); !found || got != want {
			t.Errorf("MatchSecretFormat(%s sample) = %q,%v", want, got, found)
		}
	}
	for _, text := range []string{cat(`api_key = "`, mixed(24), `"`), cat("datadog_api_key=", strings.ToLower(mixed(40)))} {
		if got, found := MatchSecretFormat(text); found {
			t.Errorf("MatchSecretFormat(%q) = %q: a keyword-then-value rule must not refuse", text, got)
		}
	}
}

// TestGitleaksMaskingUnchanged: the field-path mask masks what it always masked, in the same way, and
// leaves ordinary paths alone; the finding sample stays the placeholder.
func TestGitleaksMaskingUnchanged(t *testing.T) {
	legacyMask := func(path string) string {
		for _, rule := range secretRules {
			path = rule.re.ReplaceAllString(path, maskedPlaceholder)
		}
		return path
	}
	paths := []string{"messages[0].content", "tools[2].input_schema.properties.path", "metadata.user_id", "a.b.c"}
	for _, s := range legacySamples() {
		paths = append(paths, "headers."+s.text, "x["+s.text+"].y")
	}
	for _, p := range paths {
		if got, want := maskFormats(p), legacyMask(p); got != want {
			t.Errorf("maskFormats(%q) = %q, the original mask gave %q", p, got, want)
		}
	}
	if got := maskFormats(cat("keys.glpat", "-", mixed(20))); strings.Contains(got, mixed(20)) {
		t.Errorf("a pinned-prefix key is not masked: %q", got)
	}
	for _, f := range scanText(cat("x ", legacySamples()["github-pat"].text)) {
		if f.Sample != maskedPlaceholder {
			t.Errorf("finding sample %q, want the placeholder", f.Sample)
		}
	}
}

func leafBody(leaves []string) []byte {
	b, _ := json.Marshal(map[string]any{"leaves": leaves})
	return b
}

// TestGitleaksLatencyAndScanLimits: a body of ordinary spans up to the scan budget is scanned with all
// vendored rules inside a bound far above the measured cost; a span over the per-span cap and
// spans past the budget stay fail-open (skipped, never blocking), as the limits require.
func TestGitleaksLatencyAndScanLimits(t *testing.T) {
	var spans []string
	total := 0
	for total < 3<<20 {
		for _, text := range ordinaryFiles(t) {
			spans = append(spans, text)
			total += len(text)
		}
	}
	eng := patternsEngine(t, "block", "high")
	start := time.Now()
	res, _, err := eng.ScanRequest(ChannelGeneric, leafBody(spans))
	elapsed := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	t.Logf("scanned %d bytes of ordinary spans in %v (%d findings)", total, elapsed, len(res.Findings))
	// The bound is the request path's: 20 s in a normal build (1.3 s measured for this body). Under -race the same scan
	// took 91 s, so a race build holds it to 5 minutes, which still catches a rule that runs away.
	bound := 20 * time.Second
	if raceDetector {
		bound = 5 * time.Minute
	}
	if elapsed > bound {
		t.Errorf("scanning %d bytes took %v: the vendored rules have become too slow for the request path", total, elapsed)
	}
	if eng.ShouldBlock(res) {
		t.Errorf("ordinary content blocked at block_min_severity=high: %+v", res.Findings)
	}

	secret := cat("glpat", "-", mixed(20))
	// Over the per-span cap: not scanned, recorded, fail-open.
	small := patternsEngine(t, "block", "high")
	small.maxBytes = 64
	r1, _, _ := small.ScanRequest(ChannelGeneric, leafBody([]string{secret + strings.Repeat(" pad", 40)}))
	if !r1.Skipped || r1.SkipReason != "span_oversize" || len(r1.Findings) != 0 || small.ShouldBlock(r1) {
		t.Errorf("oversize span: %+v blocked=%v", r1, small.ShouldBlock(r1))
	}
	// Past the total budget: later spans are not scanned, recorded, fail-open.
	budget := patternsEngine(t, "block", "high")
	budget.maxTotalScanBytes = 200
	r2, _, _ := budget.ScanRequest(ChannelGeneric, leafBody([]string{strings.Repeat("x ", 150), secret}))
	if !r2.Skipped || r2.SkipReason != "scan_budget" || len(r2.Findings) != 0 || budget.ShouldBlock(r2) {
		t.Errorf("past the budget: %+v blocked=%v", r2, budget.ShouldBlock(r2))
	}
	// Within the limits the same secret is found and blocks.
	r3, _, _ := patternsEngine(t, "block", "high").ScanRequest(ChannelGeneric, leafBody([]string{"use " + secret}))
	if len(r3.Findings) == 0 || !patternsEngine(t, "block", "high").ShouldBlock(r3) {
		t.Errorf("an in-limit vendored-rule secret must block: %+v", r3)
	}
}

// TestGitleaksHighFindingAfterTheFindingsCapStillBlocks: past the findings cap, low-severity noise
// is dropped (fail-open, findings_capped) but a high-severity finding from a vendored rule that
// arrives after the cap is kept and blocks.
func TestGitleaksHighFindingAfterTheFindingsCapStillBlocks(t *testing.T) {
	noise := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf(`api_key = "%s%04d"`, mixed(20), i)
		}
		return out
	}
	eng := patternsEngine(t, "block", "high")
	n := eng.maxFindings + 100

	quiet, _, _ := eng.ScanRequest(ChannelGeneric, leafBody(noise(n)))
	if !quiet.FindingsCapped || quiet.SkipReason != "findings_capped" {
		t.Fatalf("the noise did not hit the cap (capped=%v reason=%q, %d findings): the fixture proves nothing",
			quiet.FindingsCapped, quiet.SkipReason, len(quiet.Findings))
	}
	if eng.ShouldBlock(quiet) {
		t.Error("capped low-severity noise alone must not block (over-cap spans stay fail-open)")
	}

	secret := cat("glpat", "-", mixed(20))
	res, _, _ := eng.ScanRequest(ChannelGeneric, leafBody(append(noise(n), secret)))
	if !res.FindingsCapped {
		t.Fatal("the cap did not fire")
	}
	kept := false
	for _, f := range res.Findings {
		kept = kept || (f.Detector == "regex:gitlab-pat" && f.Severity == SevHigh)
	}
	if !kept || !eng.ShouldBlock(res) {
		t.Errorf("a high finding after the cap must be kept and block: kept=%v blocked=%v", kept, eng.ShouldBlock(res))
	}
}

// TestGitleaksGenericRulesAreReportOnly: a block-mode policy that blocks today does not start blocking on
// a generic match. With block_min_severity unset, a keyword-then-value hit is reported but the request
// goes through, while a provider's prefixed token and an original-catalog format still block; a policy
// that sets block_min_severity to "info" opts the generic rules in.
func TestGitleaksGenericRulesAreReportOnly(t *testing.T) {
	generic := cat(`api_key = "`, mixed(24), `"`)
	scan := func(blockMin, text string) (Result, bool) {
		eng := patternsEngine(t, "block", blockMin)
		res, _, err := eng.ScanRequest(ChannelGeneric, leafBody([]string{"please use " + text}))
		if err != nil {
			t.Fatal(err)
		}
		return res, eng.ShouldBlock(res)
	}
	for _, unset := range []string{"", "low"} {
		res, blocked := scan(unset, generic)
		if got := detectorSet(res.Findings)["regex:generic-api-key"]; got != SevInfo {
			t.Errorf("block_min_severity %q: generic finding severity %q, want it reported as info (findings %+v)", unset, got, res.Findings)
		}
		if blocked {
			t.Errorf("block_min_severity %q: a generic api_key assignment blocked", unset)
		}
		for name, text := range map[string]string{
			"prefixed provider token": cat("glpat", "-", mixed(20)),
			"private key header":      cat("-----BEGIN ", "OPENSSH PRIVATE KEY-----"),
			"original aws format":     legacySamples()["aws-access-key-id"].text,
			"original jwt format":     legacySamples()["jwt"].text,
		} {
			if _, blocked := scan(unset, text); !blocked {
				t.Errorf("block_min_severity %q: %s did not block", unset, name)
			}
		}
	}
	if _, blocked := scan("info", generic); !blocked {
		t.Error(`block_min_severity "info" must opt the generic rules in`)
	}
	if _, blocked := scan("medium", generic); blocked {
		t.Error("block_min_severity medium must not block a report-only finding")
	}
	// Alert mode reports the same finding and never blocks.
	alert := patternsEngine(t, "alert", "")
	ares, _, _ := alert.ScanRequest(ChannelGeneric, leafBody([]string{generic}))
	if detectorSet(ares.Findings)["regex:generic-api-key"] != SevInfo || alert.ShouldBlock(ares) {
		t.Errorf("alert mode: %+v", ares.Findings)
	}
}
