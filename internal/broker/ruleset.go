// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package broker

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	gh "github.com/google/go-github/v88/github"
)

// refNamespaceGlob is the ref_name pattern an operator must EXCLUDE from the
// ruleset for a governed run to keep pushing. Run branches are
// refs/heads/wardyn/<run-id>/... (proxy.BranchNSPrefix), so the exclude must
// reach at least two segments deep.
//
// The trailing "/*" is load-bearing: GitHub's fnmatch-style "*" never crosses
// "/", and a trailing "**" behaves like "*" (only "**/" is recursive), so
// "refs/heads/wardyn/**" would exclude nothing a run actually pushes and the
// ruleset would refuse every governed push at GitHub itself.
const refNamespaceGlob = "refs/heads/wardyn/**/*"

// Ref-confinement probes for VerifyRefRuleset. GitHub's "rules for a branch"
// endpoint answers for a branch NAME whether or not it exists, so every probe
// is a pure read that creates nothing.
//
// The outside probes are deliberately synthetic: an unenumerable name returns
// rules only when ref_name.include is genuinely broad. There are three, at one,
// two and three components, because "*" never crosses "/": an include of
// refs/heads/* covers only the first, and an exclude of refs/heads/*/* opens
// only the second. refProbeInside sits two segments deep inside the
// run namespace, checking that ref_name.exclude actually took at the depth runs
// push to.
//
// ponytail: three sampled names, not a glob evaluator; a ruleset whose patterns
// leave some other name open (a deeper exclude, say) can still pass.
const (
	refProbeOutside       = "probe-wardyn-ref-confinement"
	refProbeOutsideTwo    = "probe-wardyn-ref-confinement/nested"
	refProbeOutsideNested = "probe-wardyn-ref-confinement/nested/probe"
	refProbeInside        = "wardyn/00000000-0000-0000-0000-000000000000/probe"
)

// refProbesOutside are the outside names every one of which must carry all three rules.
var refProbesOutside = []string{refProbeOutside, refProbeOutsideTwo, refProbeOutsideNested}

// refRevokeTimeout bounds the best-effort hand-back of the probe token. Short:
// nothing waits on it and its failure changes no verdict.
const refRevokeTimeout = 3 * time.Second

// VerifyRefRuleset reports whether GITHUB ITSELF confines this App's writes
// on repo ("owner/name") to the run branch namespace, with an
// operator-readable detail either way.
//
// SECURITY / TRUST BOUNDARY: this is the one mechanism that bounds the TOKEN
// rather than the route — an installation token cannot self-restrict to a ref
// prefix, so Wardyn's own branch-namespace enforcement (the git-broker
// route's receive-pack parser) is the whole of the confinement until a
// repository ruleset exists. A ruleset survives the token escaping the
// proxy; the parser does not.
//
// Three kinds of read decide it:
//   - At EACH sampled name outside the namespace, "creation", "update" AND
//     "deletion" must be in force (deletion counts: a leaked token could
//     otherwise still `git push --delete origin main`).
//   - Every ruleset backing those rules, at any sample, must report current_user_can_bypass
//     == "never"; any other value means the caller is exempt from the very
//     rule the confinement rests on, which looks like confinement but isn't.
//   - INSIDE the namespace neither "creation" nor "update" may be in force,
//     or the ruleset would refuse the run's own pushes.
//
// The detail also reports, read only, any GitHub push ruleset that restricts file paths for every
// pusher (file_path_restriction: active, no bypass actor, current_user_can_bypass "never", on a
// private or internal repository), via internal/forgerules. It never changes the verdict, and Wardyn
// never writes a ruleset: the operator authors it, and the push rules in the proxy keep deciding.
//
// Limits, stated because the caller grades security on this answer: it samples
// named branches and does not prove every include or exclude pattern; the
// bypass field's behavior for a GitHub App token is unconfirmed, so an absent
// field or any read error is graded "unknown", never "unconfined". Covers
// BRANCHES via RULESETS only — refs/tags/* stays open to a leaked token, and
// classic branch protection doesn't surface here, so a repo protected that
// way still reports unconfined.
func (m *githubMinter) VerifyRefRuleset(ctx context.Context, repo string) (bool, string, error) {
	owner, names, err := splitRepos([]string{repo})
	if err != nil {
		return false, "", err
	}
	name := names[0]
	// metadata:read is the least both reads need; every App holds it
	// mandatorily, so this asks for nothing new.
	tok, _, err := m.MintInstallationToken(ctx, []string{repo}, map[string]string{"metadata": "read"}, defaultMaxTTL)
	if err != nil {
		return false, "", fmt.Errorf("broker: mint metadata token for ruleset read: %w", err)
	}
	c, err := m.tokenClient(tok)
	if err != nil {
		return false, "", fmt.Errorf("broker: build github client: %w", err)
	}
	// Probe token is minted outside Broker.mint (no audit trail) and lives ~1h
	// regardless of TTL, so hand it back once done. Best effort: a failed
	// revoke must not turn a good verdict into "unknown"; WithoutCancel keeps
	// it working after the caller's ctx expires.
	defer func() {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), refRevokeTimeout)
		defer cancel()
		_, _ = c.Apps.RevokeInstallationToken(rctx)
	}()

	var rulesets []int64
	for _, probe := range refProbesOutside {
		outside, err := readRefRules(ctx, c, owner, name, probe)
		if err != nil {
			return false, "", err
		}
		if missing := missingRules(outside); missing != "" {
			return false, fmt.Sprintf(
				"%s: GitHub reports no %s rule in force at refs/heads/%s, outside %s, so a minted token that escapes the proxy can still push there.",
				repo, missing, probe, refNamespaceGlob), nil
		}
		for _, id := range outside.rulesets {
			if !slices.Contains(rulesets, id) {
				rulesets = append(rulesets, id)
			}
		}
	}
	if bypassers, err := bypassableRulesets(ctx, c, owner, name, rulesets); err != nil {
		return false, "", err
	} else if len(bypassers) > 0 {
		return false, fmt.Sprintf(
			"%s: ruleset %s reports current_user_can_bypass other than \"never\", so the caller of this read is not held to the rules the confinement rests on — the rule list is there but does not bind.",
			repo, strings.Join(bypassers, ", ")), nil
	}

	inside, err := readRefRules(ctx, c, owner, name, refProbeInside)
	if err != nil {
		return false, "", err
	}
	if inside.creation || inside.update {
		return false, fmt.Sprintf(
			"%s: the ruleset is also in force inside the run namespace (probed refs/heads/%s), so it would refuse the run's own pushes. Add %s to the ruleset's ref_name.exclude.",
			repo, refProbeInside, refNamespaceGlob), nil
	}
	note := filePathNote(ctx, c, owner, name)
	return true, fmt.Sprintf(
		"%s: at the sampled branches refs/heads/%s, refs/heads/%s and refs/heads/%s outside %s, creation, update and deletion are restricted, nothing is in force at refs/heads/%s inside it, and every ruleset behind those rules reports current_user_can_bypass \"never\". "+
			"This checks those named branches, not every name the ruleset's patterns could leave open. Branches only — a branch ruleset does not bound refs/tags/*, so a leaked token can still create, move or delete tags.",
		repo, refProbeOutside, refProbeOutsideTwo, refProbeOutsideNested, refNamespaceGlob, refProbeInside) + noteSuffix(note), nil
}

// noteSuffix is the file-path sentence set off from the verdict, or nothing.
func noteSuffix(note string) string {
	if note == "" {
		return ""
	}
	return " File paths (read only, not part of this verdict): " + note
}

// refRuleState is what one rules/branches read tells the verifier: which of
// the three write-bounding rule types are in force, and which rulesets put
// them there.
type refRuleState struct {
	creation, update, deletion bool
	rulesets                   []int64
}

// maxRulePages bounds the pages of one branch's rules read; a list that runs past it is an
// error, never a partial answer graded confined.
const maxRulePages = 10

// readRefRules reads the rules in force for one branch name, across every page GitHub returns.
func readRefRules(ctx context.Context, c *gh.Client, owner, repo, branch string) (refRuleState, error) {
	var st refRuleState
	// A rule with no ruleset_id decodes as 0 and is kept, not skipped —
	// skipping would grade "confined" on a rule whose bypass nobody checked.
	seen := make(map[int64]bool)
	add := func(id int64) {
		if !seen[id] {
			seen[id] = true
			st.rulesets = append(st.rulesets, id)
		}
	}
	opts := &gh.ListOptions{PerPage: 100}
	for range maxRulePages {
		// branch may contain slashes (refProbeInside does); GitHub reads the whole
		// path remainder as the branch name, so it needs no escaping.
		rules, resp, err := c.Repositories.ListRulesForBranch(ctx, owner, repo, branch, opts)
		if err != nil {
			return refRuleState{}, fmt.Errorf("broker: read branch rules for %s/%s@%s: %w", owner, repo, branch, err)
		}
		if rules != nil {
			st.creation = st.creation || len(rules.Creation) > 0
			st.update = st.update || len(rules.Update) > 0
			st.deletion = st.deletion || len(rules.Deletion) > 0
			for _, r := range rules.Creation {
				add(r.GetRulesetID())
			}
			for _, r := range rules.Update {
				add(r.GetRulesetID())
			}
			for _, r := range rules.Deletion {
				add(r.GetRulesetID())
			}
		}
		if resp == nil || resp.NextPage == 0 {
			return st, nil
		}
		opts.Page = resp.NextPage
	}
	return refRuleState{}, fmt.Errorf("broker: branch rules for %s/%s@%s run past %d pages", owner, repo, branch, maxRulePages)
}

// bypassableRulesets names the rulesets among ids whose current_user_can_bypass
// isn't "never" — the ones this caller is exempt from. Fails CLOSED: a read
// error or absent field is an error, never an empty "all good" result.
// includesParents must be true, since org-level rulesets 404 without it.
func bypassableRulesets(ctx context.Context, c *gh.Client, owner, repo string, ids []int64) ([]string, error) {
	var bypassers []string
	for _, id := range ids {
		rs, _, err := c.Repositories.GetRuleset(ctx, owner, repo, id, true)
		if err != nil {
			return nil, fmt.Errorf("broker: read ruleset %d on %s/%s for its bypass mode: %w", id, owner, repo, err)
		}
		mode := rs.GetCurrentUserCanBypass()
		if mode == nil {
			return nil, fmt.Errorf("broker: ruleset %d on %s/%s returned no current_user_can_bypass, so this App's bypass is unverifiable", id, owner, repo)
		}
		if *mode != gh.BypassModeNever {
			bypassers = append(bypassers, fmt.Sprintf("%d (%s)", id, *mode))
		}
	}
	return bypassers, nil
}

// missingRules names the absent restricting rule types, or "" when all three
// are in force. deletion counts because it is a write.
func missingRules(st refRuleState) string {
	var missing []string
	if !st.creation {
		missing = append(missing, "creation")
	}
	if !st.update {
		missing = append(missing, "update")
	}
	if !st.deletion {
		missing = append(missing, "deletion")
	}
	return strings.Join(missing, "/")
}
