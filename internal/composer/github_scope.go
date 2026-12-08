// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package composer

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// clampGitHubScope intersects a proposed github scope's repos+permissions down to the ceiling's:
// permissions never raised above the ceiling's, repos absent from the ceiling dropped. read_refs is met
// with the ceiling's: a proposal without it takes the ceiling's, one with it keeps only what the ceiling covers.
func clampGitHubScope(proposed, ceiling json.RawMessage, warns *[]string) json.RawMessage {
	type ghScope struct {
		Repos       []string          `json:"repos"`
		Permissions map[string]string `json:"permissions"`
		ReadRefs    *[]string         `json:"read_refs,omitempty"`
	}
	var p, c ghScope
	_ = json.Unmarshal(proposed, &p)
	if len(ceiling) > 0 {
		_ = json.Unmarshal(ceiling, &c)
	}
	// SECURITY (RBAC-bypass): an empty ceiling repo list is deny-all, not "any repo". A hand-authored
	// inline_policy has no grounding step, so skipping this intersection under the shipped default.json
	// ceiling ("repos": []) would let a member's arbitrary repo list survive verbatim.
	allowed := toSet(c.Repos)
	kept, dropped := partition(p.Repos, func(r string) bool { return allowed[strings.ToLower(strings.TrimSpace(r))] })
	if len(dropped) > 0 {
		*warns = append(*warns, fmt.Sprintf("github grant: dropped %d repo(s) outside operator scope", len(dropped)))
	}
	p.Repos = kept
	// Deny-by-default (M6): an absent/empty ceiling permission map grants none; every proposed permission is dropped, never raised.
	for perm, lvl := range p.Permissions {
		cl, ok := c.Permissions[perm]
		if !ok {
			*warns = append(*warns, fmt.Sprintf("github grant: dropped permission %q (not in operator policy)", perm))
			delete(p.Permissions, perm)
			continue
		}
		if permRank(lvl) > permRank(cl) {
			*warns = append(*warns, fmt.Sprintf("github grant: permission %q clamped %s→%s", perm, lvl, cl))
			p.Permissions[perm] = cl
		}
	}
	met := types.MeetGitHubReadRefs(p.ReadRefs, c.ReadRefs)
	if c.ReadRefs != nil && (p.ReadRefs == nil || !slices.Equal(*p.ReadRefs, *met)) {
		*warns = append(*warns, "github grant: read_refs narrowed to the operator's")
	}
	p.ReadRefs = met
	b, err := json.Marshal(p)
	if err != nil {
		return proposed
	}
	return b
}

// GitHubScopeWithin reports whether a proposed github_token scope stays inside a ceiling's, by the
// same rules clampGitHubScope enforces (ceiling repo list is an allowlist, empty = deny-all; an
// absent permission is ungrantable; a present one bounds the level by permRank) — one shared copy so
// accept-here can't drift from widen-there. An absent read_refs under a ceiling that has one is not within
// it (the clamp gives it the ceiling's); a present one must be covered by the ceiling's.
//
// Differs in one way: an undecodable scope is an error here, not empty, since a comparator reading
// "no constraint" would fail open (the clamp instead intersects toward empty, fail-closed).
func GitHubScopeWithin(proposed, ceiling json.RawMessage) error {
	type ghScope struct {
		Repos       []string          `json:"repos"`
		Permissions map[string]string `json:"permissions"`
		ReadRefs    *[]string         `json:"read_refs,omitempty"`
	}
	var p, c ghScope
	if len(proposed) > 0 {
		if err := json.Unmarshal(proposed, &p); err != nil {
			return fmt.Errorf("github scope is not decodable: %w", err)
		}
	}
	if len(ceiling) > 0 {
		if err := json.Unmarshal(ceiling, &c); err != nil {
			return fmt.Errorf("the deployment ceiling's github scope is not decodable: %w", err)
		}
	}
	allowed := toSet(c.Repos)
	for _, r := range p.Repos {
		if !allowed[strings.ToLower(strings.TrimSpace(r))] {
			return fmt.Errorf("github repo %q is outside the deployment ceiling's repo scope", r)
		}
	}
	for perm, lvl := range p.Permissions {
		cl, ok := c.Permissions[perm]
		if !ok {
			return fmt.Errorf("github permission %q is not in the deployment ceiling's permissions", perm)
		}
		if permRank(lvl) > permRank(cl) {
			return fmt.Errorf("github permission %q at %q is above the deployment ceiling's %q", perm, lvl, cl)
		}
	}
	if err := types.GitHubReadRefsWithin(p.ReadRefs, c.ReadRefs); err != nil {
		return fmt.Errorf("github read_refs: %w", err)
	}
	return nil
}

func permRank(level string) int {
	switch strings.ToLower(strings.TrimSpace(level)) {
	case "admin":
		return 3
	case "write":
		return 2
	case "read":
		return 1
	default:
		return 0
	}
}
