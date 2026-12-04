// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package broker

import (
	"context"
	"time"

	gh "github.com/google/go-github/v88/github"

	"github.com/cjohnstoniv/wardyn/internal/forgerules"
)

// filePathReadTimeout bounds the whole file-path read. It is extra to the confinement verdict and
// advisory, so it must not hold up the setup page.
const filePathReadTimeout = 3 * time.Second

// maxPushRulesets bounds the push rulesets read, one request each.
const maxPushRulesets = 10

// filePathNote reads the repository's visibility and push rulesets and says, in a sentence, which
// file paths GitHub itself refuses for every pusher. VERIFY ONLY: three GETs, no write. It returns ""
// on any read failure or when there is nothing to say, because the verdict it rides on does not
// depend on it; Wardyn's own push_rules decide every push either way.
func filePathNote(ctx context.Context, c *gh.Client, owner, repo string) string {
	ctx, cancel := context.WithTimeout(ctx, filePathReadTimeout)
	defer cancel()
	vis, rulesets, err := readPushRulesets(ctx, c, owner, repo)
	if err != nil {
		return ""
	}
	return forgerules.Describe(forgerules.Grade(vis, rulesets, nil))
}

// readPushRulesets is the repository's visibility and every active push-target ruleset, bypass
// actors and restricted file paths included. includes_parents is true, since the organisation-level
// rulesets an operator most likely relies on 404 without it.
func readPushRulesets(ctx context.Context, c *gh.Client, owner, repo string) (string, []forgerules.Ruleset, error) {
	r, _, err := c.Repositories.Get(ctx, owner, repo)
	if err != nil {
		return "", nil, err
	}
	vis := r.GetVisibility()
	if vis == "" && r.GetPrivate() {
		vis = "private"
	}
	list, _, err := c.Repositories.GetAllRulesets(ctx, owner, repo, &gh.RepositoryListRulesetsOptions{
		IncludesParents: gh.Ptr(true), ListOptions: gh.ListOptions{PerPage: 100}})
	if err != nil {
		return "", nil, err
	}
	var out []forgerules.Ruleset
	for _, s := range list {
		if s.Target == nil || *s.Target != gh.RulesetTargetPush || s.Enforcement != gh.RulesetEnforcementActive {
			continue
		}
		if len(out) == maxPushRulesets {
			break
		}
		rs, _, err := c.Repositories.GetRuleset(ctx, owner, repo, s.GetID(), true)
		if err != nil {
			return "", nil, err
		}
		g := forgerules.Ruleset{ID: s.GetID(), Name: rs.Name, Target: "push", Enforcement: string(rs.Enforcement),
			// GitHub leaves the field out for a reader without write access; a nil slice is unknown, not empty.
			BypassKnown: rs.BypassActors != nil, BypassActors: len(rs.BypassActors)}
		if m := rs.CurrentUserCanBypass; m != nil {
			g.CanBypass = string(*m)
		}
		if rs.Rules != nil && rs.Rules.FilePathRestriction != nil {
			g.FilePaths = rs.Rules.FilePathRestriction.RestrictedFilePaths
		}
		out = append(out, g)
	}
	return vis, out, nil
}
