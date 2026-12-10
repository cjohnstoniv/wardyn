// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"slices"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/setup"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// refRulesetCheck grades one GitHub ref-confinement probe. Pure: the outbound
// call and its cache live in Server.githubRefRulesetCheck.
//
// NEVER "fail" — the row is advisory, and grading a security regression from a
// network error is exactly the failure mode this check has to avoid. err (any
// error: timeout, rate limit, a 403 on the read permission, a repo the
// installation cannot see, a ruleset whose bypass mode could not be read) is
// "info"/unknown; an unconfined repo is "warn".
func refRulesetCheck(repo string, confined bool, detail string, err error) SetupCheck {
	const (
		id    = "github_ref_ruleset"
		label = "GitHub ref confinement (token-side)"
		fix   = "Create the ruleset on the repo — the runnable `gh api` invocation is in docs/POLICIES.md under \"Bound the token itself: a GitHub ruleset\". It needs admin on the repo, which Wardyn does not have."
	)
	switch {
	case err != nil:
		return SetupCheck{
			ID: id, Label: label, Status: "info",
			Detail: "Could not read GitHub's rules for " + repo + ", so ref confinement is UNKNOWN — not known-bad: " + err.Error() +
				" Both reads it makes — the branch rules and the ruleset's bypass mode — are documented to need only Metadata: read, which every GitHub App holds; Wardyn has not confirmed that against a live installation." +
				" GHES is not supported here — the broker always talks to api.github.com.",
			Fix: fix,
		}
	case !confined:
		return SetupCheck{
			ID: id, Label: label, Status: "warn",
			Detail: detail +
				" Wardyn's own branch-namespace enforcement still holds on the brokered route by default (the receive-pack parser refuses any ref outside refs/heads/wardyn/<run-id>/, unless WARDYN_GIT_BROKER_ENFORCE_BRANCH_NS=false); a ruleset is what would also hold for a token that escaped the proxy." +
				" This reads RULESETS only — classic branch protection also bounds a token but does not appear in that endpoint, so a repo protected that way is graded here as unconfined.",
			Fix: fix,
		}
	default:
		return SetupCheck{
			ID: id, Label: label, Status: "ok",
			Detail: detail +
				" Graded for " + repo + " only — the checklist probes one repo, while the WARDYN_GITHUB_REQUIRE_REF_RULESET gate grades every repo in the grant." +
				" The bypass part of that verdict is read from current_user_can_bypass, which GitHub returns to the caller making the request; whether it is computed meaningfully for a GitHub App installation token is not something Wardyn has confirmed.",
		}
	}
}

// firstBrokeredRepoRunScan bounds firstBrokeredRepoFromRuns to the N most
// recent runs — a fixed window, not a COUNT/EXISTS query (ponytail: widen it
// if a real install's brokered runs turn out to sit consistently deeper).
const firstBrokeredRepoRunScan = 20

// firstBrokeredRepoFromRuns is firstBrokeredRepo's fallback for the common
// case its own doc describes: shipped policies template scope.repos: [], so
// the repo actually brokered for a run usually comes from the run's declared
// --repo / workspace repos at CREATE time instead (augmentGitBrokerGrants,
// runs_create.go), unioned into the git-broker map only when the run also
// held a github_token grant — never recorded back onto the policy.
//
// This mirrors that exact pair of facts on the most recent runs: a declared
// repo Wardyn resolves as a github.com clone (gitBrokerKeyFromSlug), AND an
// actual github_token grant on that run (its persisted CredentialGrant rows,
// not guessed from Repo being non-empty). So it can't over-claim a repo that
// was only ever cloned read-only with no credential at all — a run with no
// repo, or a repo but no github grant, contributes nothing to the broker map
// either, and is skipped here the same way.
//
// Only run.Repo (the legacy single-repo field) is scanned; a run brokered
// purely through workspace_repos, with no legacy --repo, falls through to "".
// Bounded to firstBrokeredRepoRunScan runs — at the SQL level when the store
// is a store.Pager (indexed, newest-first), else in Go over the unbounded
// (but still newest-first) List — so an install with a GitHub App configured
// and a long run history that never touches GitHub can't turn this
// (5-minute-cached) check into a store round trip per run.
func (s *Server) firstBrokeredRepoFromRuns(ctx context.Context) string {
	if s.cfg.Store == nil {
		return ""
	}
	var runs []types.AgentRun
	var err error
	if pg, ok := s.cfg.Store.(store.Pager); ok {
		runs, err = pg.ListRunsPage(ctx, store.Page{Limit: firstBrokeredRepoRunScan})
	} else {
		runs, err = s.cfg.Store.ListRuns(ctx) // newest-first; only test doubles lack Pager
	}
	if err != nil {
		return ""
	}
	for i, run := range runs {
		if i >= firstBrokeredRepoRunScan {
			break
		}
		key := gitBrokerKeyFromSlug(run.Repo)
		if key == "" {
			continue // no repo, or not a github.com slug/URL
		}
		if grants, gerr := s.cfg.Store.ListGrantsByRun(ctx, run.ID); gerr == nil &&
			slices.ContainsFunc(grants, func(g types.CredentialGrant) bool { return g.Spec.Kind == types.GrantGitHubToken }) {
			return key
		}
	}
	return ""
}

// scmProviderCheck grades the SCM credential posture against the safest-path
// ladder (GitHub App > fine-grained PAT > deploy key > classic PAT/gh token >
// personal SSH key). NEVER a gate: warn means "a safer option exists", not
// "broken" — the configured lane still clones fine, and public repos need no
// SCM credential at all. Grading:
//   - GitHub App configured        -> ok   (brokered ≤1h scoped tokens; the only
//     rung Wardyn itself can expire — nothing safer to recommend)
//   - any ssh-key-<host> secret    -> warn (a STANDING key, held by the run's proxy,
//     that Wardyn can neither scope nor expire; auto-used by every future SSH clone)
//   - git-pat-<host> only          -> info (could already be a fine-grained
//     rung-2 token — server-side we cannot tell it from a classic one, so no
//     warn; the detail carries the upgrade hint instead)
//   - nothing configured           -> info (+ posture-aware Fix when the host
//     shows loose habits: gh CLI login, credential.helper store/cache,
//     ~/.git-credentials, ~/.netrc)
//
// a secret-NAME prefix scan, not a grant-usage check (grants are
// per-run, not standing config) — the <host-slug> convention (dots→hyphens,
// e.g. git-pat-github-com) is the contract the ScmProviderStep UI follows.
// patResidencyNote is what the scm_provider row says about a stored PAT: the PAT broker (the default) sets it at
// the proxy, and WARDYN_GIT_PAT_BROKER=off restores the in-sandbox lane where it is minted into the agent's process.
func patResidencyNote(patBrokerOff bool) string {
	if patBrokerOff {
		return "minted into the sandbox for each clone (resident while git runs), because the PAT broker is off; turn it back on (WARDYN_GIT_PAT_BROKER) to keep the PAT at the proxy."
	}
	return "set at the proxy for each clone and never resident."
}

func scmProviderCheck(githubApp bool, secretNames []string, posture setup.SCMPosture, patBrokerOff bool) SetupCheck {
	var pats, sshKeys []string
	for _, n := range secretNames {
		switch {
		case strings.HasPrefix(n, "git-pat-"):
			pats = append(pats, n)
		case strings.HasPrefix(n, "ssh-key-"):
			sshKeys = append(sshKeys, n)
		}
	}
	loosePosture := posture.GhCLI || posture.GitCredentialsFile || posture.Netrc ||
		strings.HasPrefix(posture.CredentialHelper, "store") || strings.HasPrefix(posture.CredentialHelper, "cache")
	switch {
	case githubApp:
		via := append([]string{"GitHub App"}, pats...)
		detail := "Safest lane configured: the GitHub App mints a brokered, ≤1h, contents-scoped token per run — the only SCM credential Wardyn itself can expire. (" + strings.Join(via, ", ") + ")"
		if len(sshKeys) > 0 {
			// Honesty: the App does NOT retire a standing ssh-key-* secret —
			// SSH-protocol clones still auto-use it, resident, with no prompt.
			detail += " Note: standing SSH key secret(s) also present (" + strings.Join(sshKeys, ", ") + ") — the App doesn't retire them; delete if unused."
		}
		return SetupCheck{
			ID: "scm_provider", Label: "SCM provider credentials", Status: "ok",
			Detail: detail,
		}
	case len(sshKeys) > 0:
		detail := "SSH key secret(s) configured (" + strings.Join(sshKeys, ", ") + "): a STANDING credential, held by the run's proxy for each clone, that Wardyn can neither scope nor expire. It works — a safer rung exists."
		if len(pats) > 0 {
			detail += " PAT secret(s) also present (" + strings.Join(pats, ", ") + "): those are " + patResidencyNote(patBrokerOff)
		}
		return SetupCheck{
			ID: "scm_provider", Label: "SCM provider credentials", Status: "warn",
			Detail: detail,
			Fix:    "Prefer a GitHub App (brokered, expirable) or a fine-grained repo-scoped PAT (github.com/settings/personal-access-tokens/new → Contents: Read-only). If SSH, make it a single-repo read-only deploy key, not a personal identity.",
		}
	case len(pats) > 0:
		return SetupCheck{
			ID: "scm_provider", Label: "SCM provider credentials", Status: "info",
			Detail: "PAT secret(s) configured (" + strings.Join(pats, ", ") + "), " + patResidencyNote(patBrokerOff) + " If it is a classic whole-account PAT, re-issue it fine-grained + repo-scoped + short-expiry; a GitHub App is safer still.",
		}
	case loosePosture:
		return SetupCheck{
			ID: "scm_provider", Label: "SCM provider credentials", Status: "info",
			Detail: "No SCM credential configured yet (optional). Host posture note: this machine keeps broad or plaintext git credentials (gh CLI session, credential.helper store/cache, ~/.git-credentials or ~/.netrc) — Wardyn never reads them.",
			Fix:    "For private repos, prefer a GitHub App or a fine-grained repo-scoped PAT stored as git-pat-<host-slug> (e.g. git-pat-github-com) — or generate a read-only deploy key (make setup offers this).",
		}
	default:
		return SetupCheck{
			ID: "scm_provider", Label: "SCM provider credentials", Status: "info",
			Detail: "No SCM credential configured yet (optional): cloning a private GitHub/Azure DevOps repo needs a GitHub App, a git-pat-<host-slug> secret (HTTPS/PAT), or an ssh-key-<host-slug> secret (SSH) referenced from a matching grant.",
			Fix:    "Add a secret named git-pat-github-com / git-pat-dev-azure-com (or your GHES/ADO-Server host's slug) under Secrets and reference it from a git_pat grant — or configure a GitHub App.",
		}
	}
}

// hostProxyCheck summarizes host-proxy detection as a single non-blocking
// "info" row — the HostProxy field itself carries the full per-source detail
// the Host Proxy step renders. Always "info": detection never blocks setup,
// it only surfaces what's already configured on the host so the step can
// suggest matching settings.
//
// blind is true when this wardynd is containerized AND no host-side detection
// was seeded in: every tier (shell profiles, git, tool configs, OS/PAC) is then
// structurally unreachable, so an empty result must say "couldn't look there"
// rather than assert "nothing is there". Same honesty rule as vaultKVMDetail.
func hostProxyCheck(d setup.HostProxyDetection, blind bool) SetupCheck {
	var found []string
	if d.HTTPProxy != nil || d.HTTPSProxy != nil || d.AllProxy != nil {
		found = append(found, "an env/shell/OS proxy setting")
	}
	if d.GitProxy != nil {
		found = append(found, "a git config proxy")
	}
	if len(d.ToolConfigs) > 0 {
		names := make([]string, len(d.ToolConfigs))
		for i, tc := range d.ToolConfigs {
			names[i] = tc.Tool
		}
		found = append(found, "tool configs ("+strings.Join(names, ", ")+")")
	}
	if d.PAC != nil {
		found = append(found, "a PAC/WPAD auto-config URL (cannot be resolved automatically)")
	}
	if len(found) == 0 {
		if blind {
			return SetupCheck{
				ID: "host_proxy", Label: "Host proxy", Status: "info",
				Detail: "Detection ran inside the wardynd container, so it only sees this container's environment — not your host's shell profiles, git config, per-tool configs, or OS/PAC proxy settings. That is \"couldn't look there\", not \"nothing is there\".",
				Fix:    "If your host uses a corporate proxy, store its URL as a secret and reference it below — or re-run `make setup` (it detects on the host and seeds the result in).",
			}
		}
		return SetupCheck{
			ID: "host_proxy", Label: "Host proxy", Status: "info",
			Detail: "No host-side proxy configuration detected (env vars, shell profiles, git config, tool configs, or OS proxy settings).",
		}
	}
	detail := "Detected " + strings.Join(found, "; ") + "."
	if d.HasCredentials {
		detail += " A detected proxy carries an embedded credential — store it as a secret rather than a plain URL."
	}
	// A loopback-bound proxy is reachable from host processes but from nothing
	// else: a sandbox's 127.0.0.1 is its own, and on a VM-backed Docker host the
	// runtime VM cannot reach the host's loopback either. Chaining sandbox egress
	// through it therefore cannot work, and the failure lands late (at the first
	// approved request) rather than at setup — so say it here, where the operator
	// is still configuring. Warn, not fail: detection is never a gate, and a
	// host-mode wardynd on the same machine CAN use it.
	if a := d.LoopbackBound(); len(a) > 0 {
		return SetupCheck{
			ID: "host_proxy", Label: "Host proxy", Status: "warn",
			Detail: detail + " " + strings.Join(a, ", ") + " is bound to loopback, which a sandbox cannot reach (its 127.0.0.1 is its own; a VM-backed Docker host can't reach the host's loopback either). Chaining sandbox egress through it will fail to connect.",
			Fix:    "Point the upstream proxy at an address the sandbox can reach: run `wardyn setup proxy-relay <listen-port> <proxy-port>` on the host and store http://<host-gateway>:<listen-port> as the upstream-proxy secret — see docs/adoption/loopback-only-forward-proxy.md.",
		}
	}
	return SetupCheck{ID: "host_proxy", Label: "Host proxy", Status: "info", Detail: detail}
}
