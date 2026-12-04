// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package contentscan

import (
	_ "embed"
	"fmt"
	"regexp"
	"regexp/syntax"
	"sort"
	"strings"
	"sync"
	"unicode/utf8"
)

// gitleaksTOML is gitleaks v8's rule file, byte for byte (gitleaks/SOURCE.txt names the release and
// its hashes, gitleaks/LICENSE is its MIT notice). Wardyn compiles the rules into its own detector
// rather than linking the gitleaks module, which would add a CLI and config stack to the proxy.
//
//go:embed gitleaks/gitleaks.toml
var gitleaksTOML string

// maxGitleaksCandidates bounds how many matches of one rule in one span are tried, so a span of
// near-misses cannot turn one rule into an unbounded loop. The scan's own byte limits
// (defaultMaxScanBytes) still bound the regex itself. When all of that many candidates are excused,
// the rule reports the last one rather than giving up: a real token cannot hide behind decoys, and a
// span with that many look-alikes is worth a finding on its own.
const maxGitleaksCandidates = 32

// gitleaksAlias maps a gitleaks rule id to the id Wardyn's own catalog has always used for the same
// kind of secret. A finding for such a rule carries the old id (detector "regex:<old id>"), so audit
// rows, dashboards and the format name MatchSecretFormat reports keep their names. Both patterns run
// and the span yields one finding. A gitleaks id that matches an old id letter for letter (github-pat,
// github-fine-grained-pat, jwt) needs no row.
var gitleaksAlias = map[string]string{
	"aws-access-token":             "aws-access-key-id",
	"gcp-api-key":                  "google-api-key",
	"github-app-token":             "github-pat",
	"github-oauth":                 "github-pat",
	"github-refresh-token":         "github-pat",
	"private-key":                  "private-key-pem",
	"slack-app-token":              "slack-token",
	"slack-bot-token":              "slack-token",
	"slack-config-access-token":    "slack-token",
	"slack-config-refresh-token":   "slack-token",
	"slack-legacy-bot-token":       "slack-token",
	"slack-legacy-token":           "slack-token",
	"slack-legacy-workspace-token": "slack-token",
	"slack-user-token":             "slack-token",
	"slack-webhook-url":            "slack-webhook",
	"stripe-access-token":          "stripe-key",
}

// refusalRuleIDs is the pinned list of gitleaks rules the refusal callers use (MatchSecretFormat,
// and the field-path mask): a template field, an extra gateway header or an image record's user is
// refused outright when it matches one. Each rule starts with a provider's own fixed prefix, so a
// value that matches is a credential and an ordinary one almost never does. That is the same
// high-precision contract the original catalog had (see secretRule). The generic and
// keyword-then-value rules stay out: they run on prompts, where severity decides what blocks, and
// would turn a refusal into a guess on a stored field.
var refusalRuleIDs = []string{
	"1password-service-account-token", "adobe-client-secret", "age-secret-key",
	"airtable-personnal-access-token", "alibaba-access-key-id", "anthropic-admin-api-key", "anthropic-api-key",
	"artifactory-api-key", "aws-access-token", "aws-amazon-bedrock-api-key-long-lived",
	"aws-amazon-bedrock-api-key-short-lived", "clojars-api-token", "cloudflare-origin-ca-key",
	"databricks-api-token", "digitalocean-access-token", "digitalocean-pat", "digitalocean-refresh-token",
	"doppler-api-token", "duffel-api-token", "dynatrace-api-token", "easypost-api-token",
	"easypost-test-api-token", "facebook-page-access-token", "flutterwave-encryption-key",
	"flutterwave-public-key", "flutterwave-secret-key", "flyio-access-token", "frameio-api-token",
	"gcp-api-key", "github-app-token", "github-fine-grained-pat", "github-oauth", "github-pat",
	"github-refresh-token", "gitlab-cicd-job-token", "gitlab-deploy-token", "gitlab-feature-flag-client-token",
	"gitlab-feed-token", "gitlab-incoming-mail-token", "gitlab-kubernetes-agent-token",
	"gitlab-oauth-app-secret", "gitlab-pat", "gitlab-pat-routable", "gitlab-ptt", "gitlab-rrt",
	"gitlab-runner-authentication-token", "gitlab-runner-authentication-token-routable", "gitlab-scim-token",
	"gitlab-session-cookie", "grafana-api-key", "grafana-cloud-api-token", "grafana-service-account-token",
	"harness-api-key", "hashicorp-tf-api-token", "heroku-api-key-v2", "huggingface-access-token",
	"huggingface-organization-api-token", "infracost-api-token", "intra42-client-secret", "jwt",
	"linear-api-key", "maxmind-license-key", "microsoft-teams-webhook", "notion-api-token", "npm-access-token",
	"openai-api-key", "openshift-user-token", "perplexity-api-key", "planetscale-api-token",
	"planetscale-oauth-token", "planetscale-password", "postman-api-token", "prefect-api-token", "private-key",
	"pulumi-api-token", "pypi-upload-token", "readme-api-token", "rubygems-api-token", "scalingo-api-token",
	"sendgrid-api-token", "sendinblue-api-token", "sentry-org-token", "sentry-user-token",
	"settlemint-application-access-token", "settlemint-personal-access-token",
	"settlemint-service-access-token", "shippo-api-token", "shopify-access-token",
	"shopify-custom-access-token", "shopify-private-app-access-token", "shopify-shared-secret",
	"slack-app-token", "slack-bot-token", "slack-config-access-token", "slack-config-refresh-token",
	"slack-legacy-bot-token", "slack-legacy-token", "slack-legacy-workspace-token", "slack-user-token",
	"slack-webhook-url", "stripe-access-token", "vault-batch-token",
}

// gitleaksRule is one compiled rule from the vendored file.
type gitleaksRule struct {
	id       string
	name     string // gitleaksAlias[id], else id: the detector name
	re       *regexp.Regexp
	keywords []string
	entropy  float64
	group    int // secretGroup; 0 means the first non-empty capture group, else the whole match
	// window, when above 0, is the longest text the rule can match: the rule starts with a
	// keyword-context prefix, so it is run only around keyword hits, not over the whole span.
	window   int
	allow    []gitleaksAllow
	severity Severity
	refusal  bool
}

// gitleaksAllow is one allowlist of a rule, or the file's global one. Only what a text span can be
// judged on is read: a path or commit criterion cannot hold, because a prompt has neither.
type gitleaksAllow struct {
	regexes []*regexp.Regexp
	stop    []string
	target  string // "", "match" or "line": what regexes are tested against; "" is the secret
	and     bool
	hasPath bool
}

type gitleaksSet struct {
	rules  []gitleaksRule
	global gitleaksAllow
}

// loadGitleaks compiles the vendored rules once, on first use, so a process that never scans does not
// pay for 200 regexps. It panics on a file it cannot read: the data is embedded and every test loads it.
var loadGitleaks = sync.OnceValue(func() *gitleaksSet {
	set, err := compileGitleaks(gitleaksTOML)
	if err != nil {
		panic("contentscan: " + err.Error())
	}
	return set
})

func compileGitleaks(src string) (*gitleaksSet, error) {
	doc, err := parseGitleaksTOML(src)
	if err != nil {
		return nil, err
	}
	global, err := compileAllow(doc.global)
	if err != nil {
		return nil, fmt.Errorf("global allowlist: %w", err)
	}
	set := &gitleaksSet{global: global}
	refusal := make(map[string]bool, len(refusalRuleIDs))
	for _, id := range refusalRuleIDs {
		refusal[id] = true
	}
	for _, tr := range doc.rules {
		// A rule that names a file path only applies to files of that name; a span has no file name.
		if tr.regex == "" || tr.path != "" {
			continue
		}
		re, err := regexp.Compile(tr.regex)
		if err != nil {
			return nil, fmt.Errorf("rule %s: %w", tr.id, err)
		}
		rule := gitleaksRule{
			id: tr.id, name: tr.id, re: re, keywords: tr.keywords, entropy: tr.entropy,
			group: tr.secretGroup, severity: ruleSeverity[tr.id], refusal: refusal[tr.id],
		}
		if alias, ok := gitleaksAlias[tr.id]; ok {
			rule.name = alias
		}
		if contextPrefixed(tr.regex) {
			rule.window = maxMatchLen(re)
		}
		for _, ta := range tr.allowlists {
			al, err := compileAllow(ta)
			if err != nil {
				return nil, fmt.Errorf("rule %s allowlist: %w", tr.id, err)
			}
			rule.allow = append(rule.allow, al)
		}
		set.rules = append(set.rules, rule)
	}
	return set, nil
}

func compileAllow(ta tomlAllow) (gitleaksAllow, error) {
	al := gitleaksAllow{
		stop:    ta.stopwords,
		target:  ta.regexTarget,
		and:     strings.EqualFold(ta.condition, "AND"),
		hasPath: len(ta.paths) > 0,
	}
	for _, expr := range ta.regexes {
		re, err := regexp.Compile(expr)
		if err != nil {
			return al, err
		}
		al.regexes = append(al.regexes, re)
	}
	return al, nil
}

// allows reports whether the allowlist excuses a finding, by gitleaks' own rule: with condition OR
// (the default) a matching regex or stopword excuses it, with AND every criterion the list has must hold.
func (a gitleaksAllow) allows(secret, match, line string) bool {
	target := secret
	switch a.target {
	case "match":
		target = match
	case "line":
		target = line
	}
	reHit := false
	for _, re := range a.regexes {
		if secret != "" && re.MatchString(target) {
			reHit = true
			break
		}
	}
	stopHit := false
	if len(a.stop) > 0 && secret != "" {
		lower := strings.ToLower(secret)
		for _, w := range a.stop {
			if strings.Contains(lower, w) {
				stopHit = true
				break
			}
		}
	}
	if !a.and {
		return reHit || stopHit
	}
	// A span has no file path, so a path criterion never holds.
	return !a.hasPath && (len(a.regexes) == 0 || reHit) && (len(a.stop) == 0 || stopHit)
}

// hasKeyword is gitleaks' prefilter: a rule runs only on text that contains one of its keywords
// (lower case in the file; lower is the text lower-cased by asciiLower).
func (r *gitleaksRule) hasKeyword(lower string) bool {
	if len(r.keywords) == 0 {
		return true
	}
	for _, k := range r.keywords {
		if strings.Contains(lower, k) {
			return true
		}
	}
	return false
}

// firstHit returns the span of the first candidate of the rule that survives its entropy floor and
// the global and rule allowlists, judged the way gitleaks judges a finding. The span is the secret
// itself (its capture group), never wider than the match. When all maxGitleaksCandidates candidates
// are excused it still reports a hit, and the span is the last look-alike tried, not a real token's
// offset.
func (g *gitleaksSet) firstHit(r *gitleaksRule, text, lower string) (int, int, bool) {
	cands := r.candidates(text, lower)
	lastStart, lastEnd := 0, 0
	for _, m := range cands {
		start, end := m[0], m[1]
		if r.group > 0 && 2*r.group+1 < len(m) && m[2*r.group] >= 0 {
			start, end = m[2*r.group], m[2*r.group+1]
		} else if r.group == 0 {
			for i := 2; i+1 < len(m); i += 2 {
				if m[i] >= 0 && m[i+1] > m[i] {
					start, end = m[i], m[i+1]
					break
				}
			}
		}
		lastStart, lastEnd = start, end
		secret := text[start:end]
		if r.entropy != 0 && shannonEntropy(secret) <= r.entropy {
			continue
		}
		match := strings.Trim(text[m[0]:m[1]], "\n")
		line := lineAround(text, m[0], m[1])
		if g.global.allows(secret, match, line) || anyAllows(r.allow, secret, match, line) {
			continue
		}
		return start, end, true
	}
	if len(cands) >= maxGitleaksCandidates {
		return lastStart, lastEnd, true
	}
	return 0, 0, false
}

func anyAllows(list []gitleaksAllow, secret, match, line string) bool {
	for _, a := range list {
		if a.allows(secret, match, line) {
			return true
		}
	}
	return false
}

// lineAround returns the line(s) of text that contain [start, end).
func lineAround(text string, start, end int) string {
	from := strings.LastIndexByte(text[:start], '\n') + 1
	to := len(text)
	if i := strings.IndexByte(text[end:], '\n'); i >= 0 {
		to = end + i
	}
	return text[from:to]
}

// scan calls fn once per rule that has a surviving hit in text, with the span of the hit; fn returns
// false to stop. refusalOnly limits it to the pinned refusal rules.
func (g *gitleaksSet) scan(text string, refusalOnly bool, fn func(r *gitleaksRule, start, end int) bool) {
	lower := asciiLower(text)
	for i := range g.rules {
		r := &g.rules[i]
		if (refusalOnly && !r.refusal) || !r.hasKeyword(lower) {
			continue
		}
		if start, end, ok := g.firstHit(r, text, lower); ok && !fn(r, start, end) {
			return
		}
	}
}

// maskRefusal replaces every match of a pinned refusal rule in s, whole match and without the
// entropy and allowlist checks: a mask must not leave a credential-shaped key in the audit stream
// because it was excused as an example.
func (g *gitleaksSet) maskRefusal(s string) string {
	lower := asciiLower(s)
	for i := range g.rules {
		r := &g.rules[i]
		if r.refusal && r.hasKeyword(lower) {
			s = r.re.ReplaceAllString(s, maskedPlaceholder)
		}
	}
	return s
}

// asciiLower lower-cases ASCII letters only, so every byte offset in the result is an offset in s.
func asciiLower(s string) string {
	for i := 0; i < len(s); i++ {
		if c := s[i]; c >= 'A' && c <= 'Z' {
			b := []byte(s)
			for j := i; j < len(b); j++ {
				if b[j] >= 'A' && b[j] <= 'Z' {
					b[j] += 'a' - 'A'
				}
			}
			return string(b)
		}
	}
	return s
}

// contextPrefixed reports whether a rule opens with gitleaks' keyword-context prefix
// ([\w.-]{0,50}? then the provider's word), the shape that costs a regex engine a scan of
// the whole span for every rule.
func contextPrefixed(expr string) bool {
	return strings.HasPrefix(expr, `(?i)[\w.-]{0,50}?`) || strings.HasPrefix(expr, `[\w.-]{0,50}?`)
}

// maxMatchLen is the most bytes re can match, or 0 when it has no bound.
func maxMatchLen(re *regexp.Regexp) int {
	parsed, err := syntax.Parse(re.String(), syntax.Perl)
	if err != nil {
		return 0
	}
	n, ok := maxLen(parsed)
	if !ok {
		return 0
	}
	return n
}

func maxLen(re *syntax.Regexp) (int, bool) {
	switch re.Op {
	case syntax.OpLiteral:
		return len(re.Rune) * utf8.UTFMax, true
	case syntax.OpCharClass, syntax.OpAnyChar, syntax.OpAnyCharNotNL:
		return utf8.UTFMax, true
	case syntax.OpStar, syntax.OpPlus:
		return 0, false
	case syntax.OpRepeat:
		if re.Max < 0 {
			return 0, false
		}
		n, ok := maxLen(re.Sub[0])
		return n * re.Max, ok
	case syntax.OpConcat, syntax.OpAlternate, syntax.OpCapture, syntax.OpQuest:
		total, ok := 0, true
		for _, sub := range re.Sub {
			n, subOK := maxLen(sub)
			ok = ok && subOK
			if re.Op == syntax.OpAlternate {
				total = max(total, n)
			} else {
				total += n
			}
		}
		return total, ok
	}
	return 0, true
}

// candidates returns up to maxGitleaksCandidates matches of the rule in text, as absolute submatch
// indexes. A windowed rule is run only around its keyword hits, each window reaching back for the
// prefix and forward for the longest possible match; this finds what a whole-span run finds, in a
// fraction of the time, so long as the rule's own words are among its keywords, which holds for
// every rule in the file. ponytail: more keyword hits than maxKeywordHits in one span fall back to
// the whole-span run.
func (r *gitleaksRule) candidates(text, lower string) [][]int {
	if r.window == 0 {
		return r.re.FindAllStringSubmatchIndex(text, maxGitleaksCandidates)
	}
	const reach, maxKeywordHits = 2*50 + 16, 4096
	type win struct{ from, to int }
	var wins []win
	for _, k := range r.keywords {
		for at := 0; ; {
			i := strings.Index(lower[at:], k)
			if i < 0 {
				break
			}
			if len(wins) >= maxKeywordHits {
				return r.re.FindAllStringSubmatchIndex(text, maxGitleaksCandidates)
			}
			pos := at + i
			wins = append(wins, win{max(0, pos-reach), min(len(text), pos+len(k)+r.window+reach)})
			at = pos + 1
		}
	}
	sort.Slice(wins, func(a, b int) bool { return wins[a].from < wins[b].from })
	var out [][]int
	for i := 0; i < len(wins) && len(out) < maxGitleaksCandidates; {
		w := wins[i]
		for i++; i < len(wins) && wins[i].from <= w.to; i++ {
			w.to = max(w.to, wins[i].to)
		}
		for _, m := range r.re.FindAllStringSubmatchIndex(text[w.from:w.to], maxGitleaksCandidates-len(out)) {
			for j := range m {
				if m[j] >= 0 {
					m[j] += w.from
				}
			}
			out = append(out, m)
		}
	}
	return out
}
