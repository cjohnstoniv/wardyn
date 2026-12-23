// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package types

import (
	"fmt"
	"slices"
	"strings"
)

// GitRunBranchRoot is the root of every run's push branch namespace. It must match proxy.BranchNSPrefix.
// No ref under it is ever readable: another run with the same scope could plant a forbidden object there.
const GitRunBranchRoot = "refs/heads/wardyn/"

// maxGitHubReadRefs bounds one read_refs list.
const maxGitHubReadRefs = 64

// ValidateGitHubReadRefs checks a github_token grant's read_refs list: at most 64 entries, each an exact ref or a
// `prefix/*` pattern under refs/heads/ or refs/tags/. An empty list is valid and means no ref is readable.
func ValidateGitHubReadRefs(refs []string) error {
	if len(refs) > maxGitHubReadRefs {
		return fmt.Errorf("read_refs has %d entries, at most %d are allowed", len(refs), maxGitHubReadRefs)
	}
	for _, e := range refs {
		if err := validateGitHubReadRef(e); err != nil {
			return err
		}
	}
	return nil
}

func validateGitHubReadRef(e string) error {
	if !strings.HasPrefix(e, "refs/heads/") && !strings.HasPrefix(e, "refs/tags/") {
		return fmt.Errorf("read_refs entry %q must start with refs/heads/ or refs/tags/", e)
	}
	if strings.HasPrefix(e, GitRunBranchRoot) {
		return fmt.Errorf("read_refs entry %q: refs under refs/heads/wardyn/ are run branch namespaces and are never readable", e)
	}
	lit := e
	if strings.Contains(e, "*") {
		if strings.Count(e, "*") != 1 || !strings.HasSuffix(e, "/*") {
			return fmt.Errorf("read_refs entry %q: a * is allowed only as a final /* segment", e)
		}
		lit = strings.TrimSuffix(e, "/*")
	}
	if strings.Contains(lit, "..") || strings.Contains(lit, "//") || strings.Contains(lit, "@{") ||
		strings.ContainsAny(lit, " ~^:?[\\") || strings.IndexFunc(lit, func(r rune) bool { return r < 0x20 || r == 0x7f }) >= 0 ||
		strings.HasSuffix(lit, "/") || strings.HasSuffix(lit, ".") || strings.HasSuffix(lit, ".lock") {
		return fmt.Errorf("read_refs entry %q is not a valid git ref or ref prefix", e)
	}
	// git refuses a component that starts with a dot or ends with .lock anywhere in the name, not only the last.
	for _, c := range strings.Split(lit, "/") {
		if strings.HasPrefix(c, ".") || strings.HasSuffix(c, ".lock") {
			return fmt.Errorf("read_refs entry %q is not a valid git ref or ref prefix", e)
		}
	}
	return nil
}

// GitHubReadRefAllowed reports whether ref may be read under the read_refs list: never a ref under
// GitRunBranchRoot, true when an entry equals ref, or when an entry `P/*` matches a ref longer than `P/`.
func GitHubReadRefAllowed(refs []string, ref string) bool {
	if strings.HasPrefix(ref, GitRunBranchRoot) {
		return false
	}
	for _, e := range refs {
		if p, ok := strings.CutSuffix(e, "/*"); ok {
			if strings.HasPrefix(ref, p+"/") && len(ref) > len(p)+1 {
				return true
			}
		} else if e == ref {
			return true
		}
	}
	return false
}

// readRefCovers reports whether entry x reads every ref that entry y reads.
func readRefCovers(x, y string) bool {
	if x == y {
		return true
	}
	p, ok := strings.CutSuffix(x, "/*")
	if !ok {
		return false
	}
	if q, ok := strings.CutSuffix(y, "/*"); ok {
		return q == p || strings.HasPrefix(q, p+"/")
	}
	return strings.HasPrefix(y, p+"/") && len(y) > len(p)+1
}

// MeetGitHubReadRefs is the narrower of two read_refs lists (nil = unscoped, so the other list stands). Of two
// entries where one covers the other the narrower is kept. The result is sorted, deduplicated and may be empty.
func MeetGitHubReadRefs(a, b *[]string) *[]string {
	if a == nil {
		return b
	}
	if b == nil {
		return a
	}
	out := []string{}
	for _, x := range *a {
		for _, y := range *b {
			switch {
			case readRefCovers(x, y):
				out = append(out, y)
			case readRefCovers(y, x):
				out = append(out, x)
			}
		}
	}
	slices.Sort(out)
	out = slices.Compact(out)
	return &out
}

// GitHubReadRefsWithin reports whether the list p stays inside the ceiling c: no ceiling (c nil) allows any p;
// a nil p (every ref) under a ceiling does not; otherwise every p entry must be covered by some c entry.
func GitHubReadRefsWithin(p, c *[]string) error {
	if c == nil {
		return nil
	}
	if p == nil {
		return fmt.Errorf("read_refs is not set, so every ref would be readable, beyond the allowed list")
	}
	for _, e := range *p {
		if !slices.ContainsFunc(*c, func(ceil string) bool { return readRefCovers(ceil, e) }) {
			return fmt.Errorf("read_refs entry %q is outside the allowed list", e)
		}
	}
	return nil
}

// GitHubReadRefPrefixes is the ref prefixes a read of the list needs to see: an exact entry as itself, `P/*` as `P/`.
func GitHubReadRefPrefixes(refs []string) []string {
	out := make([]string, 0, len(refs))
	for _, e := range refs {
		if p, ok := strings.CutSuffix(e, "/*"); ok {
			e = p + "/"
		}
		out = append(out, e)
	}
	return out
}
