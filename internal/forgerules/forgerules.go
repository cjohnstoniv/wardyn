// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Package forgerules grades a forge's own push rules against Wardyn's push_rules.deny_paths.
//
// VERIFY ONLY. Wardyn never writes a ruleset: an operator authors a GitHub push ruleset with a
// file_path_restriction rule, and this package reads what GitHub reports and says which of the
// run's deny patterns that ruleset also refuses. The pack parser in internal/egress/proxy stays the
// push decision and runs on every push whatever this package answers; the answer is evidence on
// the push row, never a reason to skip a check.
//
// A GitHub push ruleset refuses a push for EVERY pusher, a fork's included (a push ruleset applies
// across the repository's fork network), and exists only on private and internal repositories. A
// deny pattern counts as backed only when all of these hold:
//   - the repository is private or internal;
//   - the ruleset targets pushes, is active (not evaluate or disabled), has no bypass actor, and
//     reports current_user_can_bypass "never" for the reader, so nobody is exempt from it;
//   - the pattern is plain (letters, digits, "._-+@~=,", "*" and "**" as a whole segment) and a
//     file_path_restriction entry spells it exactly: this compares spellings, it does not run
//     GitHub's matcher, so a pattern only an operator's different spelling would cover stays
//     Wardyn's alone;
//
// Everything else (an unrepresentable pattern, a read that failed, a ruleset with a bypass actor,
// a require_review_paths hold) is left to Wardyn's own decision.
//
// A read can be incomplete: the first page of the rulesets list, or the cap on rulesets fetched in
// full, may have left rulesets unseen. Then a pattern no inspected ruleset spells is UNKNOWN, not
// "Wardyn's rules alone": the result says there was no observed match among the inspected rulesets.
package forgerules

import (
	"fmt"
	"slices"
	"strings"
)

// Ruleset is one GitHub ruleset as read, reduced to what the grading needs.
type Ruleset struct {
	ID          int64
	Name        string
	Target      string // "push" is the only target file_path_restriction exists on
	Enforcement string // "active" is the only enforcing value
	// BypassKnown is whether GitHub returned a bypass_actors field at all. It leaves the field out for
	// a reader without write access to the ruleset, and an absent list must not read as an empty one.
	BypassKnown bool
	// BypassActors is how many bypass actors the ruleset lists. Any exempts someone from it.
	BypassActors int
	// CanBypass is current_user_can_bypass as GitHub reported it; "" when absent.
	CanBypass string
	// FilePaths is every restricted_file_paths entry of its file_path_restriction rules.
	FilePaths []string
}

// Evidence is the grading of one repository's rulesets against a deny list.
type Evidence struct {
	// RulesetIDs are the rulesets that back at least one deny pattern (every usable ruleset when
	// no deny list was given), in ascending order.
	RulesetIDs []int64
	// Backed are the deny patterns a usable ruleset also refuses; Unbacked the rest, which only
	// Wardyn's own decision covers. When the read was incomplete the rest are Unknown instead, and
	// Unbacked stays empty: a ruleset that was not read may back them.
	Backed, Unbacked, Unknown []string
	// Incomplete says why the read did not cover every ruleset ("" when it did). Inspected is how many
	// rulesets were read in full.
	Incomplete string
	Inspected  int
	// Skipped says, per ruleset or for the repository, why something does not count.
	Skipped []string
	// Usable are the usable rulesets' restricted paths, for a deny-list-free description.
	Usable []Ruleset
}

// Verified reports whether at least one deny pattern is backed.
func (e Evidence) Verified() bool { return len(e.Backed) > 0 }

// Grade grades rulesets for a repository of the given visibility ("private", "internal", "public";
// "" is unknown) against deny, the run's deny_paths. deny may be nil to grade the rulesets alone.
func Grade(visibility string, rulesets []Ruleset, deny []string) Evidence {
	return GradeRead(visibility, rulesets, deny, "")
}

// GradeRead is Grade for a read that may not have covered every ruleset: incomplete is the reason it
// did not ("" for a complete read). A repository whose visibility rules push rulesets out is graded
// the same either way, since no ruleset could apply.
func GradeRead(visibility string, rulesets []Ruleset, deny []string, incomplete string) Evidence {
	e := Evidence{Incomplete: incomplete, Inspected: len(rulesets)}
	if visibility != "private" && visibility != "internal" {
		e.Skipped = append(e.Skipped, fmt.Sprintf("the repository is %s, and GitHub push rulesets apply to private and internal repositories only", cmpUnknown(visibility)))
		e.Unbacked = slices.Clone(deny)
		e.Incomplete = "" // no ruleset could apply, so what was not read changes nothing
		return e
	}
	spellings := map[string]int64{}
	for _, rs := range rulesets {
		if why := unusable(rs); why != "" {
			e.Skipped = append(e.Skipped, fmt.Sprintf("ruleset %d: %s", rs.ID, why))
			continue
		}
		if len(rs.FilePaths) == 0 {
			continue
		}
		e.Usable = append(e.Usable, rs)
		for _, p := range rs.FilePaths {
			if _, dup := spellings[p]; !dup {
				spellings[p] = rs.ID
			}
		}
	}
	ids := map[int64]bool{}
	for _, d := range deny {
		id, ok := backedBy(spellings, d)
		if !ok {
			if incomplete != "" {
				e.Unknown = append(e.Unknown, d)
			} else {
				e.Unbacked = append(e.Unbacked, d)
			}
			continue
		}
		e.Backed = append(e.Backed, d)
		ids[id] = true
	}
	if deny == nil {
		for _, rs := range e.Usable {
			ids[rs.ID] = true
		}
	}
	for id := range ids {
		e.RulesetIDs = append(e.RulesetIDs, id)
	}
	slices.Sort(e.RulesetIDs)
	return e
}

func cmpUnknown(v string) string {
	if v == "" {
		return "of unknown visibility"
	}
	return v
}

// unusable says why a ruleset does not bind every pusher, or "" when it does.
func unusable(rs Ruleset) string {
	switch {
	case rs.Target != "push":
		return "it does not target pushes"
	case rs.Enforcement != "active":
		return fmt.Sprintf("its enforcement is %q, not active", rs.Enforcement)
	case !rs.BypassKnown:
		return "GitHub did not return its bypass_actors, so whether someone is exempt is unknown"
	case rs.BypassActors > 0:
		return "it lists a bypass actor, so some pusher is exempt from it"
	case rs.CanBypass != "never":
		return fmt.Sprintf("current_user_can_bypass is %q, not \"never\"", rs.CanBypass)
	}
	return ""
}

// backedBy reports the ruleset whose restricted path spells deny exactly as the policy reads it
// (types.DenyPathSegments: a leading "/" dropped, a trailing "/" meaning "/**"). The entry as
// written does not count by itself: "secrets/" or "/x/**" is not a spelling GitHub's matcher is
// known to read the same way.
func backedBy(spellings map[string]int64, deny string) (int64, bool) {
	norm, ok := Normalize(deny)
	if !ok {
		return 0, false
	}
	id, hit := spellings[norm]
	return id, hit
}

// Normalize is a deny entry as the policy reads it, and false when the entry is not plain enough to
// compare with a forge's spelling (see the package comment).
func Normalize(deny string) (string, bool) {
	p := strings.TrimPrefix(deny, "/")
	if strings.HasSuffix(p, "/") {
		p += "**"
	}
	if p == "" {
		return "", false
	}
	for seg := range strings.SplitSeq(p, "/") {
		if seg == "" || seg == "." || seg == ".." || (strings.Contains(seg, "**") && seg != "**") {
			return "", false
		}
		for _, r := range seg {
			if !plainRune(r) {
				return "", false
			}
		}
	}
	return p, true
}

func plainRune(r rune) bool {
	return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("._-+@~=,*", r)
}

// Describe is an operator-readable sentence for the setup checklist: what GitHub's push rulesets
// say about file paths for this repository, from a grading with no deny list.
func Describe(e Evidence) string {
	if len(e.Usable) == 0 {
		if e.Incomplete != "" {
			// Not a negative: only the rulesets that were read are known to restrict nothing.
			why := ""
			if len(e.Skipped) > 0 {
				why = " (" + strings.Join(e.Skipped, "; ") + ")"
			}
			return fmt.Sprintf("No GitHub push ruleset restricting file paths for every pusher was observed among the %d inspected%s, but the read was incomplete (%s), so whether another exists is unknown.", e.Inspected, why, e.Incomplete)
		}
		if len(e.Skipped) == 0 {
			return ""
		}
		return "No GitHub push ruleset restricts file paths for every pusher (" + strings.Join(e.Skipped, "; ") + ")."
	}
	var parts []string
	for _, rs := range e.Usable {
		parts = append(parts, fmt.Sprintf("%d (%s)", rs.ID, strings.Join(rs.FilePaths, ", ")))
	}
	out := "GitHub push ruleset(s) " + strings.Join(parts, "; ") + " restrict file paths for every pusher: active, no bypass actor, current_user_can_bypass \"never\". " +
		"Wardyn only reads these; its own push_rules still decide every push, and a pattern counts as backed only when a ruleset spells it exactly the same."
	if e.Incomplete != "" {
		out += " The read was incomplete (" + e.Incomplete + "), so other rulesets may exist that were not seen."
	}
	return out
}
