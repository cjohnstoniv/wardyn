// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Package egressreason decides whether a governance allowlist entry needs a written reason, and checks the
// reasons a write sends. It decides only that; whether a host is allowed is the proxy's matching, which this
// package never changes.
//
// An entry needs a reason when it is a wildcard ("*.example.com", with or without a port), or an exact entry
// whose host is a shared host, where one tenant's allow reaches every tenant's content on it: BuiltinPatterns
// plus the deployment's WARDYN_EGRESS_REASON_PATTERNS.
package egressreason

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/egress/domainmatch"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// BuiltinPatterns are the shared hosts every deployment treats as needing a reason. Each serves many tenants'
// content by path under the one hostname.
var BuiltinPatterns = []string{
	// Every S3 bucket by path: https://s3.amazonaws.com/<bucket>/<key> (path-style requests,
	// https://docs.aws.amazon.com/AmazonS3/latest/userguide/VirtualHosting.html).
	"s3.amazonaws.com",
	// Every Cloud Storage bucket by path: https://storage.googleapis.com/<bucket>/<object>
	// (https://docs.cloud.google.com/storage/docs/request-endpoints).
	"storage.googleapis.com",
	// Every public GitHub repository's files by path: https://raw.githubusercontent.com/<owner>/<repo>/<ref>/<path>
	// (download_url, https://docs.github.com/en/rest/repos/contents).
	"raw.githubusercontent.com",
	// Every gist's files, secret ones included, by path: https://gist.githubusercontent.com/<owner>/<gist>/raw/...
	// (raw_url, https://docs.github.com/en/rest/gists/gists).
	"gist.githubusercontent.com",
}

// MaxReasonRunes is the longest reason, in runes, after trimming.
const MaxReasonRunes = 300

// ParsePatterns reads WARDYN_EGRESS_REASON_PATTERNS: comma-separated allowlist entries, trimmed and
// lower-cased, each a valid allowlist entry with no port, no duplicates. An empty string is no patterns.
func ParsePatterns(csv string) ([]string, error) {
	if strings.TrimSpace(csv) == "" {
		return nil, nil
	}
	var out []string
	for _, raw := range strings.Split(csv, ",") {
		p := strings.ToLower(strings.TrimSpace(raw))
		if p == "" {
			return nil, fmt.Errorf("an empty entry in %q", csv)
		}
		if err := proxy.ValidDomainEntry(p); err != nil {
			return nil, fmt.Errorf("entry %q: %w", p, err)
		}
		// A ported pattern compiles to a port-qualified exact entry, which never matches the port-less host
		// NeedsReason asks about.
		if _, _, port := domainmatch.Classify(p); port != 0 {
			return nil, fmt.Errorf("entry %q has a port; write the host alone", p)
		}
		if slices.Contains(out, p) {
			return nil, fmt.Errorf("entry %q is listed twice", p)
		}
		out = append(out, p)
	}
	return out, nil
}

// Classifier answers NeedsReason for one pattern list, compiled once.
type Classifier struct{ shared egress.Evaluator }

// NewClassifier compiles BuiltinPatterns plus patterns.
func NewClassifier(patterns []string) Classifier {
	all := append(slices.Clone(BuiltinPatterns), patterns...)
	return Classifier{shared: proxy.NewBuiltinEvaluator(types.RunPolicySpec{AllowedDomains: all})}
}

// NeedsReason reports whether entry needs a written reason. It classifies with the proxy's own normaliser, so
// case, spaces, a trailing dot and a port cannot dodge it.
func (c Classifier) NeedsReason(entry string) bool {
	exact, wild, _ := domainmatch.Classify(entry)
	if wild != "" {
		return true
	}
	if exact == "" {
		return false
	}
	v, err := c.shared.EvaluateHost(context.Background(), egress.Request{Host: exact})
	return err == nil && v == egress.VerdictAllow
}

// NeedsReason reports whether entry needs a written reason under BuiltinPatterns plus patterns.
func NeedsReason(entry string, patterns []string) bool {
	return NewClassifier(patterns).NeedsReason(entry)
}

// ValidReason checks one reason: 1 to MaxReasonRunes runes once trimmed, one line, and no control or bidi
// control character.
func ValidReason(s string) error {
	t := strings.TrimSpace(s)
	if t == "" {
		return fmt.Errorf("the reason is empty")
	}
	if !utf8.ValidString(t) {
		return fmt.Errorf("the reason is not valid UTF-8")
	}
	if n := utf8.RuneCountInString(t); n > MaxReasonRunes {
		return fmt.Errorf("the reason is %d characters; at most %d", n, MaxReasonRunes)
	}
	for _, r := range t {
		switch {
		case r == '\u2028' || r == '\u2029' || unicode.Is(unicode.Cc, r):
			return fmt.Errorf("the reason holds a line break or control character (U+%04X)", r)
		case r == '\u200e' || r == '\u200f' || (r >= '\u202a' && r <= '\u202e') || (r >= '\u2066' && r <= '\u2069'):
			return fmt.Errorf("the reason holds a text-direction control character (U+%04X)", r)
		}
	}
	return nil
}

// RequiredError is the refusal of a write that leaves entries needing a reason without one. Entries is sorted.
type RequiredError struct{ Entries []string }

func (e *RequiredError) Error() string {
	return "these allowlist entries need a written reason (a wildcard or shared host): " + strings.Join(e.Entries, ", ")
}

// InvalidError is the refusal of a reason that fails ValidReason. Entry is its key.
type InvalidError struct {
	Entry string
	Why   string
}

func (e *InvalidError) Error() string {
	return fmt.Sprintf("the reason for %s is not valid: %s", e.Entry, e.Why)
}

// Check applies the reason rule to one allowlist and returns the reasons to store, keyed by the entry as it is
// in next. stored and storedReasons are the list and reasons before the write (empty on a create); next is the
// list after it. nextReasons is the request's map, nil when the request omitted it:
//   - nil keeps the stored reasons, less those of entries next no longer holds. This is the one place an omitted
//     map is filled.
//   - a sent map replaces them; a key naming an entry next does not hold is dropped, not refused.
//
// Every entry of next that needs a reason must have a valid one, except an entry stored with none (legacy). An
// entry stored with a reason that still needs one cannot lose it. A reason on an entry that needs none may stay
// or go. Each kept reason must pass ValidReason and is stored trimmed.
func Check(stored []string, storedReasons map[string]string, next []string, nextReasons *map[string]string, patterns []string) (map[string]string, error) {
	proposed := storedReasons
	if nextReasons != nil {
		proposed = *nextReasons
	}
	c := NewClassifier(patterns)
	out := map[string]string{}
	var missing []string
	var invalid *InvalidError
	for _, e := range next {
		if _, seen := out[e]; seen || slices.Contains(missing, e) {
			continue
		}
		if r, ok := proposed[e]; ok {
			if err := ValidReason(r); err != nil {
				if invalid == nil || e < invalid.Entry {
					invalid = &InvalidError{Entry: e, Why: err.Error()}
				}
				continue
			}
			out[e] = strings.TrimSpace(r)
			continue
		}
		if !c.NeedsReason(e) {
			continue
		}
		_, hadReason := storedReasons[e]
		if slices.Contains(stored, e) && !hadReason {
			continue // legacy: stored before it needed a reason, and never given one
		}
		missing = append(missing, e)
	}
	if invalid != nil {
		return nil, invalid
	}
	if len(missing) > 0 {
		slices.Sort(missing)
		return nil, &RequiredError{Entries: missing}
	}
	return out, nil
}
