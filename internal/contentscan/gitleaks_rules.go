// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package contentscan

import (
	_ "embed"
	"fmt"
	"math"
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

// maxGitleaksCandidates is how many matches of one rule in one span are judged on the first pass. A
// rule that excuses all of them (look-alikes under its entropy floor, documented examples) is judged
// again over the rest of the span, up to maxGitleaksDeepCandidates matches and maxGitleaksLineWork
// bytes of line text, so a real token behind any number of decoys that fit the bounds is still found.
// A span that outruns those bounds is reported as incomplete (hitIncomplete), never as a clean miss and
// never as a hit on a candidate that was excused. The scan's own byte limits (defaultMaxScanBytes) still
// bound the regex itself.
const (
	maxGitleaksCandidates     = 32
	maxGitleaksDeepCandidates = 4096
	maxGitleaksLineWork       = 8 << 20
)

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
	"1password-service-account-token", "adobe-client-secret", "age-secret-key", "age-secret-key-pq",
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
	// needsLine is set when an allowlist of the rule or the file judges the line around a match.
	needsLine bool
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

// loadGitleaks compiles the vendored rules and Wardyn's own (gitleaks_wardyn_rules.go) once, on first
// use, so a process that never scans does not pay for 200 regexps. It panics on a file it cannot read: the data is embedded and every test loads it.
var loadGitleaks = sync.OnceValue(func() *gitleaksSet {
	set, err := compileGitleaks(gitleaksTOML + wardynGitleaksTOML)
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
		// gitleaks refuses a secret group its regex does not have; an import that kept one would judge the
		// whole match instead, and a non-finite entropy floor would excuse or flag everything.
		if tr.secretGroup > re.NumSubexp() {
			return nil, fmt.Errorf("rule %s: secretGroup %d, but the regex has %d groups", tr.id, tr.secretGroup, re.NumSubexp())
		}
		if math.IsNaN(tr.entropy) || math.IsInf(tr.entropy, 0) {
			return nil, fmt.Errorf("rule %s: entropy %v is not a finite number", tr.id, tr.entropy)
		}
		rule := gitleaksRule{
			id: tr.id, name: tr.id, re: re, keywords: tr.keywords, entropy: tr.entropy,
			group: tr.secretGroup, severity: ruleSeverity[tr.id], refusal: refusal[tr.id],
		}
		if alias, ok := gitleaksAlias[tr.id]; ok {
			rule.name = alias
		}
		rule.needsLine = global.target == "line"
		if contextPrefixed(tr.regex) {
			rule.window = maxMatchLen(re)
		}
		for _, ta := range tr.allowlists {
			al, err := compileAllow(ta)
			if err != nil {
				return nil, fmt.Errorf("rule %s allowlist: %w", tr.id, err)
			}
			rule.allow = append(rule.allow, al)
			rule.needsLine = rule.needsLine || al.target == "line"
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

// incompleteRule names a rule whose pass was cut short by its bounds, as the findings of the same rule
// name it (the aliased name, not the gitleaks id), with the severity a hit of it would carry.
type incompleteRule struct {
	name     string
	severity Severity
}

// hitState is how a rule's pass over one span ended. hitIncomplete is not a detector's negative: the
// rule still had candidates (or line work) the bounds did not allow it to judge.
type hitState int

const (
	hitNone hitState = iota
	hitFound
	hitIncomplete
)

// judge reports whether candidate m survives the rule's entropy floor and the global and rule
// allowlists, judged the way gitleaks judges a finding, and the span of its secret (its capture
// group), never wider than the match. work counts the line bytes the allowlists were run on.
func (g *gitleaksSet) judge(r *gitleaksRule, text string, m []int, work *int) (start, end int, hit bool) {
	start, end = m[0], m[1]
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
	secret := text[start:end]
	if r.entropy != 0 && shannonEntropy(secret) <= r.entropy {
		return start, end, false
	}
	match := strings.Trim(text[m[0]:m[1]], "\n")
	line := ""
	if r.needsLine {
		line = lineAround(text, m[0], m[1])
		*work += len(line)
	}
	return start, end, !(g.global.allows(secret, match, line) || anyAllows(r.allow, secret, match, line))
}

// firstHit returns the span of the first candidate of the rule that survives judge. When the first
// maxGitleaksCandidates are all excused it judges the rest of the span, bounded as the constants say;
// a pass cut short by a bound returns hitIncomplete.
func (g *gitleaksSet) firstHit(r *gitleaksRule, text, lower string) (int, int, hitState) {
	cands := r.candidates(text, lower, maxGitleaksCandidates)
	judged, work := 0, 0
	for pass := 0; ; pass++ {
		for _, m := range cands[judged:] {
			// The line-work bound applies to the deep pass only: the first maxGitleaksCandidates are always
			// judged, as they were before the deep pass existed.
			if pass > 0 && work > maxGitleaksLineWork {
				return 0, 0, hitIncomplete
			}
			if start, end, ok := g.judge(r, text, m, &work); ok {
				return start, end, hitFound
			}
			if pass == 0 {
				work = 0
			}
		}
		judged = len(cands)
		if pass > 0 || len(cands) < maxGitleaksCandidates {
			// Fewer candidates than the bound is a complete pass; a deep pass that filled its bound is not.
			if pass > 0 && len(cands) > maxGitleaksDeepCandidates {
				return 0, 0, hitIncomplete
			}
			return 0, 0, hitNone
		}
		cands = r.candidates(text, lower, maxGitleaksDeepCandidates+1)
	}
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
// false to stop. refusalOnly limits it to the pinned refusal rules. It returns the rules whose pass was
// incomplete (see hitIncomplete) and found no hit: their result is "not fully examined", not a negative.
func (g *gitleaksSet) scan(text string, refusalOnly bool, fn func(r *gitleaksRule, start, end int) bool) (incomplete []incompleteRule) {
	lower := asciiLower(text)
	for i := range g.rules {
		r := &g.rules[i]
		if (refusalOnly && !r.refusal) || !r.hasKeyword(lower) {
			continue
		}
		start, end, state := g.firstHit(r, text, lower)
		switch {
		case state == hitIncomplete:
			incomplete = append(incomplete, incompleteRule{name: r.name, severity: r.severity})
		case state == hitFound && !fn(r, start, end):
			return incomplete
		}
	}
	return incomplete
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

// candidates returns up to limit matches of the rule in text, as absolute submatch
// indexes. A windowed rule is run only around its keyword hits, each window reaching back for the
// prefix and forward for the longest possible match; this finds what a whole-span run finds, in a
// fraction of the time, so long as the rule's own words are among its keywords, which holds for
// every rule in the file. ponytail: more keyword hits than maxKeywordHits in one span fall back to
// the whole-span run.
func (r *gitleaksRule) candidates(text, lower string, limit int) [][]int {
	if r.window == 0 {
		return r.re.FindAllStringSubmatchIndex(text, limit)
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
				return r.re.FindAllStringSubmatchIndex(text, limit)
			}
			pos := at + i
			wins = append(wins, win{max(0, pos-reach), min(len(text), pos+len(k)+r.window+reach)})
			at = pos + 1
		}
	}
	sort.Slice(wins, func(a, b int) bool { return wins[a].from < wins[b].from })
	var out [][]int
	for i := 0; i < len(wins) && len(out) < limit; {
		w := wins[i]
		for i++; i < len(wins) && wins[i].from <= w.to; i++ {
			w.to = max(w.to, wins[i].to)
		}
		for _, m := range r.re.FindAllStringSubmatchIndex(text[w.from:w.to], limit-len(out)) {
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
