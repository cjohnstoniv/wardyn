// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package egresslist

import (
	"bytes"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/egressreason"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Knob is the one policy field a source feeds.
type Knob string

const (
	KnobAllowed Knob = "allowed_domains"
	KnobDenied  Knob = "denied_domains"
)

// MaxDeniedListEntries bounds a denied list. There is no denied_domains cap to reuse, and every run of a bound
// target carries the whole list in its proxy config, so a source may not grow that config without limit.
const MaxDeniedListEntries = 1024

// List is a parsed list. Entries are lower-cased and sorted; Reasons holds the reason of each entry that has
// one. Revision is egress.ListRevision over the canonical lines ("entry" or "entry # reason"), so a changed
// reason is a new revision and reordered lines are not.
type List struct {
	Entries  []string
	Reasons  map[string]string
	Revision string
}

// Parse reads a list body for knob. A line is blank, a comment starting with "#", "<entry>" or
// "<entry> # <reason>"; anything else is parse_invalid at its line. Entries must be valid domain entries and
// appear once. An allowed list holds at most types.MaxAllowedDomainsPerSpec entries, and an entry that
// egressreason.NeedsReason under patterns must carry a reason (reason_required). A denied list holds at most
// MaxDeniedListEntries entries; its reasons are kept here but not stored on a target. The first line holding
// an entry past the cap is too_many_entries at that line, with the cap: once the line's encoding is checked, the
// count comes before its entry, duplicate and reason checks, so a malformed entry after the cap does not hide it;
// a comment or blank line past the cap is not an entry. No entries is
// empty_list. A leading UTF-8 byte order mark, which some editors write, is dropped.
func Parse(body []byte, knob Knob, patterns []string) (List, error) {
	body = bytes.TrimPrefix(body, []byte("\xef\xbb\xbf"))
	limit := map[Knob]int{KnobAllowed: types.MaxAllowedDomainsPerSpec, KnobDenied: MaxDeniedListEntries}[knob]
	if limit == 0 {
		return List{}, failure(ClassParseInvalid)
	}
	classifier := egressreason.NewClassifier(patterns)
	out := List{Reasons: map[string]string{}}
	var canonical []string
	seen := map[string]bool{}
	for i, raw := range bytes.Split(body, []byte("\n")) {
		line := i + 1
		if !utf8.Valid(raw) || bytes.IndexByte(raw, 0) >= 0 {
			return List{}, &Error{Class: ClassParseInvalid, Line: line}
		}
		text := strings.TrimSpace(string(raw))
		if text == "" || strings.HasPrefix(text, "#") {
			continue
		}
		if len(out.Entries) == limit {
			return List{}, &Error{Class: ClassTooManyEntries, Line: line, Limit: limit}
		}
		entry, rest := text, ""
		if j := strings.IndexFunc(text, unicode.IsSpace); j >= 0 {
			entry, rest = text[:j], text[j:]
		}
		entry = strings.ToLower(entry)
		reason := ""
		if rest = strings.TrimSpace(rest); rest != "" {
			after, ok := strings.CutPrefix(rest, "#")
			if !ok {
				return List{}, &Error{Class: ClassParseInvalid, Line: line}
			}
			reason = strings.TrimSpace(after)
		}
		if proxy.ValidDomainEntry(entry) != nil || seen[entry] {
			return List{}, &Error{Class: ClassParseInvalid, Line: line}
		}
		if reason != "" && egressreason.ValidReason(reason) != nil {
			return List{}, &Error{Class: ClassParseInvalid, Line: line}
		}
		if knob == KnobAllowed && reason == "" && classifier.NeedsReason(entry) {
			return List{}, &Error{Class: ClassReasonRequired, Line: line}
		}
		out.Entries = append(out.Entries, entry)
		seen[entry] = true
		if reason != "" {
			out.Reasons[entry] = reason
			canonical = append(canonical, entry+" # "+reason)
		} else {
			canonical = append(canonical, entry)
		}
	}
	if len(out.Entries) == 0 {
		return List{}, failure(ClassEmptyList)
	}
	slices.Sort(out.Entries)
	out.Revision = egress.ListRevision(canonical)
	return out, nil
}
