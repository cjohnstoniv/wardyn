// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A narrowed git_pat grant narrows the RUN, and only the PAT broker can enforce
// it (the proxy's /wardyn/git/ route, pat_scope.go there). Dispatch therefore
// carries each winning grant's scope to the proxy, and refuses the run when the
// narrowing could not be enforced: a narrowing that cannot bind would read as a
// boundary and be none.

// patNarrowingEnv is what the three refusals read beyond the grants themselves.
// Dispatch and Review fill it from the same sources, so they answer alike.
type patNarrowingEnv struct {
	brokerOn bool // WARDYN_GIT_PAT_BROKER is not off
	// residentRefused is whether a PAT the broker-off lane would put in the
	// sandbox is refused: on a member's run, and on every run while
	// WARDYN_GIT_PAT_BROKER_OFF_REFUSED is set (residentPATRefused).
	residentRefused bool
	retireOff       bool // WARDYN_GIT_PAT_BROKER_OFF_REFUSED, for the refusal's sentence
	// brokered is whether the run has a GitHub-brokered forge (its github_token
	// grant seeds the broker map): its git_pat grant for that forge is withheld.
	brokered bool
	site     types.SiteConfig
	// bbsAPI is whether the Bitbucket Server API door is on (WARDYN_GIT_PAT_API_BITBUCKET_SERVER).
	bbsAPI bool
	// adoHosts are the hosts the run's Azure DevOps gate covers, which
	// serveADOGit handles before the broker's scope checks.
	adoHosts []string
}

// patNarrowingRefusal returns the reason and a sentence (it opens on the grant,
// so the caller adds its own lead) for the first git_pat
// grant in grants whose narrowing the run could not enforce, or "" when none.
// grants is the run's eligible grants, as specs.
func patNarrowingRefusal(grants []types.GrantSpec, env patNarrowingEnv) (reason, detail string) {
	for _, g := range grants {
		if g.Kind != types.GrantGitPAT {
			continue
		}
		sc, err := types.DecodeGitPATScope(g.Scope)
		if err != nil {
			continue
		}
		switch {
		case sc.Narrowed() && !env.brokerOn:
			return reasonGitPATNarrowingNeedsBroker, fmt.Sprintf(
				"The git_pat grant for %s sets repos, access or api, and that narrowing is enforced only by the PAT broker, which is off (WARDYN_GIT_PAT_BROKER). Without it the PAT is resident in the sandbox and nothing narrows it.", sc.Host)
		case sc.API && sc.Forge == types.PATForgeBitbucketServer && !env.bbsAPI:
			return reasonGitPATAPIForgeDisabled, fmt.Sprintf(
				"The git_pat grant for %s sets api for bitbucket_server, and that forge's API door is off on this deployment (WARDYN_GIT_PAT_API_BITBUCKET_SERVER).", sc.Host)
		case sc.Narrowed() && patSSHKeyFor(grants, sc.Host):
			return reasonGitPATNarrowingSSHConflict, fmt.Sprintf(
				"The git_pat grant for %s sets repos, access or api, and the run also holds an ssh_key for the same forge. SSH is a second push path the broker cannot see, so the narrowing would not bind.", sc.Host)
		case sc.SetsAnyAxis() && patNarrowingHostUnsupported(env, sc.Host):
			return reasonGitPATNarrowingUnsupportedHost, fmt.Sprintf(
				"The git_pat grant for %s sets repos, access, api or forge, and that host is served by another lane (Azure DevOps, or a GitHub-brokered forge) that does not read those fields.", sc.Host)
		}
	}
	return "", ""
}

// residentPATRefused is patNarrowingEnv.residentRefused: a member's run never
// holds a PAT the broker-off lane would mint into the sandbox (0.10.0), and
// retireOff extends that to operators' runs.
func residentPATRefused(operator, retireOff bool) bool {
	return !operator || retireOff
}

// brokerOffPATRefusal refuses the first git_pat grant the broker-off lane would
// mint into the sandbox while env.residentRefused holds; "" when none. A host
// another lane serves (Azure DevOps, a GitHub-brokered forge) never reaches that
// lane. grants excludes runner_resident rows: that lane is the pool's own
// delivery choice, governed by the resident-class rules, not by this switch.
func brokerOffPATRefusal(grants []types.GrantSpec, env patNarrowingEnv) (reason, detail string) {
	if env.brokerOn || !env.residentRefused {
		return "", ""
	}
	why := "only an administrator's run may hold a PAT in its sandbox. Ask your administrator to turn the broker back on"
	if env.retireOff {
		why = "this deployment refuses a PAT in the sandbox on every run (WARDYN_GIT_PAT_BROKER_OFF_REFUSED)"
	}
	for _, g := range grants {
		if g.Kind != types.GrantGitPAT {
			continue
		}
		sc, err := types.DecodeGitPATScope(g.Scope)
		if err != nil || patNarrowingHostUnsupported(env, sc.Host) {
			continue
		}
		return reasonGitPATBrokerOffResident, fmt.Sprintf(
			"The git_pat grant for %s would put the PAT in the sandbox, because the PAT broker is off on this deployment (WARDYN_GIT_PAT_BROKER), and %s.", sc.Host, why)
	}
	return "", ""
}

// refusesEveryPush reports whether the run's push rules set deny_all: the policy's own block, the
// base rules of an entry with no set, or any entry's set.
func refusesEveryPush(policy types.RunPolicySpec, base *types.PushRulesSpec, sets []types.PushRuleSet) bool {
	return (policy.PushRules != nil && policy.PushRules.DenyAll) || (base != nil && base.DenyAll) ||
		slices.ContainsFunc(sets, func(s types.PushRuleSet) bool { return s.Rules.DenyAll })
}

// denyAllForgeHosts is proxy.Config.ForgeHosts: the code hosts the proxy refuses while the run
// refuses every push (types.DenyAllForgeHosts, never empty, so a runner that does not name
// forge_hosts is refused the run), nil when it does not.
func denyAllForgeHosts(policy types.RunPolicySpec, sets []types.PushRuleSet, site types.SiteConfig, rows []types.CredentialGrant) []string {
	if !refusesEveryPush(policy, nil, sets) {
		return nil
	}
	return types.DenyAllForgeHosts(site, patGrantSpecs(rows))
}

// pushDenyAllSecrets is the preview's push_deny_all_secrets: the run refuses every push and carries
// an environment or file secret of its own, which Wardyn can't read.
func pushDenyAllSecrets(spec types.RunPolicySpec, sets []types.PushRuleSet) bool {
	return refusesEveryPush(spec, nil, sets) && slices.ContainsFunc(spec.EligibleGrants, func(g types.GrantSpec) bool {
		return g.Kind == types.GrantEnvSecret || g.Kind == types.GrantFileSecret
	})
}

// pushDenyAllRefusal refuses a run that refuses every push but would hold a credential that pushes
// around the broker, where deny_all is enforced: a git_pat the broker-off lane puts in the sandbox,
// a runner_resident one included, or an ssh_key. A credential withheld because its forge is
// GitHub-brokered (dropBrokeredGrants) pushes nowhere, so it is not refused. "" when none.
func pushDenyAllRefusal(denyAll bool, grants []types.GrantSpec, brokerOn, brokered bool) (reason, detail string) {
	if !denyAll {
		return "", ""
	}
	for _, g := range grants {
		switch g.Kind {
		case types.GrantGitPAT:
			sc, err := types.DecodeGitPATScope(g.Scope)
			if brokerOn || (err == nil && brokered && brokeredForgeHost(sc.Host)) {
				continue
			}
			return reasonPushDenyAllResidentPAT, "This run refuses every push, but this install gives runs their git token " +
				"directly, so pushes can't be stopped. Ask your admin to turn the git token broker on."
		case types.GrantSSHKey:
			host, _, _, _, err := sshKeyScopeFields(g.Scope)
			if err == nil && brokered && brokeredForgeSSHHost(host) {
				continue
			}
			return reasonPushDenyAllSSHKey, "This run refuses every push, but it holds an SSH key, and a push over SSH " +
				"can't be stopped. Launch without the SSH key, or without the setting that refuses every push."
		}
	}
	return "", ""
}

// brokeredLaneSpecs is the specs of rows the broker-off lane would serve: every
// row but a runner_resident one.
func brokeredLaneSpecs(rows []types.CredentialGrant) []types.GrantSpec {
	return patGrantSpecs(slices.DeleteFunc(slices.Clone(rows), func(r types.CredentialGrant) bool {
		return r.Delivery == types.GrantDeliveryResident
	}))
}

// patSSHKeyFor reports whether grants hold an ssh_key for the same forge as
// host. Both fold through sshOver443Endpoint, so github.com and
// ssh.github.com are one forge.
func patSSHKeyFor(grants []types.GrantSpec, host string) bool {
	want, ok := sshOver443Endpoint(host)
	if !ok {
		return false
	}
	return slices.ContainsFunc(grants, func(g types.GrantSpec) bool {
		if g.Kind != types.GrantSSHKey {
			return false
		}
		sshHost, _, _, _, err := sshKeyScopeFields(g.Scope)
		if err != nil {
			return false
		}
		got, ok := sshOver443Endpoint(sshHost)
		return ok && got == want
	})
}

// patNarrowingHostUnsupported reports whether host is served by a lane that
// ignores the narrowing axes: an Azure DevOps host or one the run's Azure
// DevOps gate covers (handlePATBroker hands it to serveADOGit first), or a
// brokered forge's host (its PAT is withheld).
func patNarrowingHostUnsupported(env patNarrowingEnv, host string) bool {
	return adoGrantHost(env.site, host) ||
		slices.ContainsFunc(env.adoHosts, func(h string) bool { return hostEqual(h, host) }) ||
		(env.brokered && brokeredForgeHost(host))
}

// patAPIDoor reports whether any git_pat grant among rows sets api: true. Its
// forge host is then terminated by the proxy, which needs the per-run MITM CA.
func patAPIDoor(rows []types.CredentialGrant) bool {
	return slices.ContainsFunc(rows, func(r types.CredentialGrant) bool {
		if r.Spec.Kind != types.GrantGitPAT {
			return false
		}
		sc, err := types.DecodeGitPATScope(r.Spec.Scope)
		return err == nil && sc.API
	})
}

// patGrantSpecs is the specs of a run's stored grants.
func patGrantSpecs(rows []types.CredentialGrant) []types.GrantSpec {
	out := make([]types.GrantSpec, len(rows))
	for i, r := range rows {
		out[i] = r.Spec
	}
	return out
}

// dispatchBrokeredPATIDs is the git_pat grant ids among rows for a run brokered for PATs (patGrantIDsOf), nil for any
// other run.
func dispatchBrokeredPATIDs(brokered bool, rows []types.CredentialGrant) []uuid.UUID {
	if !brokered {
		return nil
	}
	return patGrantIDsOf(rows)
}

// patGrantIDsOf is every git_pat grant id among rows (brokeredPATGrantIDs'
// set), nil when there is none.
func patGrantIDsOf(rows []types.CredentialGrant) []uuid.UUID {
	var ids []uuid.UUID
	for _, g := range rows {
		if g.Spec.Kind == types.GrantGitPAT {
			ids = append(ids, g.ID)
		}
	}
	return ids
}

// errPATScopeRowMissing is a winning grant id with no stored row.
var errPATScopeRowMissing = errors.New("git_pat grant has no stored row to read its scope from")

// scopePATGrants adds each grant's narrowing to the broker allowlist from the
// run's stored grant rows. Only a narrowed grant carries any, so an unnarrowed
// grant renders as it always did. A winning id with no row is an error: its
// scope is unknown, and an unknown scope must not read as an unnarrowed one.
func scopePATGrants(grants map[string]proxy.PATGrant, rows []types.CredentialGrant) error {
	for host, g := range grants {
		i := slices.IndexFunc(rows, func(r types.CredentialGrant) bool {
			return r.ID == g.GrantID && r.Spec.Kind == types.GrantGitPAT
		})
		if i < 0 {
			return fmt.Errorf("%w: host %q, grant %s", errPATScopeRowMissing, host, g.GrantID)
		}
		sc, err := types.DecodeGitPATScope(rows[i].Spec.Scope)
		if err != nil {
			return fmt.Errorf("git_pat grant %s scope: %w", g.GrantID, err)
		}
		if !sc.Narrowed() {
			continue
		}
		g.Repos, g.API = sc.Repos, sc.API
		if sc.Access == types.PATAccessRead {
			g.Access = sc.Access
		}
		if sc.Forge != types.PATForgeGeneric {
			g.Forge = sc.Forge
		}
		grants[host] = g
	}
	return nil
}

// enforceablePATNarrowing is false, with the run already failed, when a
// narrowed git_pat grant could not be enforced (patNarrowingRefusal). rows is the
// one ListGrantsByRun read dispatch makes.
func (s *Server) enforceablePATNarrowing(ctx context.Context, run types.AgentRun, p dispatchParams,
	rows []types.CredentialGrant, site types.SiteConfig, adoRun adoEntraRun, adoInject, operator bool,
) bool {
	env := s.patNarrowingEnvOf(p.PATBroker, operator, p.GitGrants, site, adoRun, adoInject)
	if reason, detail := brokerOffPATRefusal(brokeredLaneSpecs(rows), env); reason != "" {
		return s.refusePATDispatch(ctx, run, reason, "This run was not launched: "+detail)
	}
	denyAll := refusesEveryPush(p.Policy, nil, p.PushRuleSets)
	if reason, detail := pushDenyAllRefusal(denyAll, patGrantSpecs(rows), env.brokerOn, env.brokered); reason != "" {
		return s.refusePATDispatch(ctx, run, reason, "This run was not launched: "+detail)
	}
	if reason, detail := patNarrowingRefusal(patGrantSpecs(rows), env); reason != "" {
		return s.refusePATDispatch(ctx, run, reason, "This run was not launched: "+detail)
	}
	return true
}

// patNarrowingEnvOf is the env dispatch and revive both fill: the broker
// switch, the run's brokered-forge map, the site config and the run's Azure
// DevOps lane as resolveADOEntraRun decided it.
func (s *Server) patNarrowingEnvOf(brokerOn, operator bool, gitGrants map[string]uuid.UUID, site types.SiteConfig, adoRun adoEntraRun, adoOn bool) patNarrowingEnv {
	env := patNarrowingEnv{brokerOn: brokerOn, brokered: len(gitGrants) > 0, site: site, bbsAPI: patAPIBitbucketOn(),
		residentRefused: residentPATRefused(operator, s.cfg.RefuseGitPATBrokerOff), retireOff: s.cfg.RefuseGitPATBrokerOff}
	if adoOn {
		env.adoHosts = adoRun.laneHosts()
	}
	return env
}

// scopedPATGrants is the proxy's git_pat allowlist for the run, each narrowed
// grant carrying its scope from the stored row, or ok=false with the run already
// failed because a winning grant's scope could not be read. It reads p after the
// ceiling re-assertion has dropped a denied host's lane, so a dropped lane stays
// dropped.
func (s *Server) scopedPATGrants(ctx context.Context, run types.AgentRun, p dispatchParams,
	rows []types.CredentialGrant,
) (map[string]proxy.PATGrant, bool) {
	grants := patBrokerGrants(p.GitPATGrants, p.PATBroker)
	if err := scopePATGrants(grants, rows); err != nil {
		return nil, s.refusePATDispatch(ctx, run, "",
			"This run was not launched: a git_pat grant's scope could not be read, so what it is narrowed to is unknown: "+err.Error())
	}
	return grants, true
}

// refusePATDispatch fails the run with the sentence and audits it on run.create,
// the shape every dispatch-time lane refusal takes. reason is "" for a refusal
// that has no wire reason. It returns false so a caller can
// `return …, s.refusePATDispatch(…)`.
func (s *Server) refusePATDispatch(ctx context.Context, run types.AgentRun, reason, detail string) bool {
	s.failAndRevoke(ctx, run.ID, types.RunStarting, detail)
	data := map[string]any{"error": "git_pat narrowing: " + cmp.Or(reason, "scope unreadable"), "detail": detail}
	if reason != "" {
		data["reason"] = reason
	}
	s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.create",
		run.ID.String(), "failure", mustJSON(data)))
	return false
}

// patNarrowingAtDoor is dispatch's refusal asked at Review (POST /runs/preflight),
// from the spec's grants and the site snapshot the autonomy gate read, so a
// person hears it before the run rather than as a FAILED badge. "" when none.
// Whether the run is brokered is whether create would key the git broker for
// any repository, as dispatch reads it (len(GitGrants) > 0): a wired
// github_token grant's own repositories, or the declared github.com clones
// beside one (githubCLIRepos derives exactly those keys).
//
// operator is the ceiling's operator bit dispatch reads too. A pooled run is not
// asked the broker-off refusal here: a pool may deliver its git_pat
// runner_resident, which only dispatch knows, and dispatch still refuses it.
func (s *Server) patNarrowingAtDoor(r *http.Request, req createRunRequest, spec types.RunPolicySpec, site types.SiteConfig, operator, pooled bool) (reason, detail string) {
	env := patNarrowingEnv{brokerOn: !s.cfg.DisableGitPATBroker, site: site, bbsAPI: patAPIBitbucketOn(),
		residentRefused: residentPATRefused(operator, s.cfg.RefuseGitPATBrokerOff), retireOff: s.cfg.RefuseGitPATBrokerOff}
	env.brokered = len(githubCLIRepos(req, spec, site)) > 0
	if lane, on := resolveADOEntraRun(site, spec.WorkspaceRepos, req.Repo, adoLaneOwnerOf(r)); on {
		env.adoHosts = lane.laneHosts()
	}
	if reason, detail := brokerOffPATRefusal(spec.EligibleGrants, env); reason != "" && !pooled {
		return reason, detail
	}
	if reason, detail := pushDenyAllRefusal(refusesEveryPush(spec, nil, nil), spec.EligibleGrants, env.brokerOn, env.brokered); reason != "" {
		return reason, detail
	}
	return patNarrowingRefusal(spec.EligibleGrants, env)
}
