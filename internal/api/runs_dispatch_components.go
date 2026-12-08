// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"maps"
	"net"
	"net/http"
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/ghscope"
	"github.com/cjohnstoniv/wardyn/internal/hostrules"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Dispatch of a run's components. The component gate (applyRunComponents)
// already turned each one into allowed domains and grants on the run's policy,
// so most of a component reaches the sandbox through the phases that carry any
// policy. Three things are left for dispatch, and they live here:
//
//   - the proxy must TERMINATE a header host's TLS to set the header at all, so
//     each one becomes an interception entry and the run gets its per-run CA;
//   - a component's plain config becomes sandbox environment;
//   - the gate's "one credential per host" rule is asked again over everything
//     dispatch authored, because dispatch reads a later site config than the
//     gate did and authors credentials the gate cannot see.

// componentHeaderPort is the one port a component's header is delivered on: the
// host's standard TLS port. The proxy keys a credential by bare host, so a
// header bound to another port could not be told from this one.
const componentHeaderPort = "443"

// componentDispatch is what dispatch needs of a run's components beyond the
// policy the gate already expanded them into. Authored from the gate's
// decision about the run OWNER's own selection — never from the sandbox, the
// agent, or a request body taken verbatim. The zero value is a run without
// components, and adds nothing anywhere.
type componentDispatch struct {
	// HeaderHosts is the bare host of every header delivery, over TLS or not:
	// the hosts dispatch's credential re-check answers for.
	HeaderHosts []string
	// MITMHosts is "host:443" for every header delivery that requires TLS.
	// Each is paired with the injection rule of the grant the gate authored for
	// the same host; an entry whose rule a later phase dropped is dropped too.
	MITMHosts []string
	// Config is each component's plain, non-secret environment, in the order
	// the components were attached. The gate refused a key two of them share.
	Config []componentConfig
	// GitHubAPI is the GitHub CLI door's grant, written at create once the
	// run's repositories are known (persistGitHubCLIGrants); nil without one.
	GitHubAPI *proxy.GitHubAPIGrant
	// AWSCLI is the run's AWS CLI row, nil when it attached none (authorAWSCLI).
	AWSCLI *awsCLIDispatch
	// AzureCLI is the run's Azure CLI row, nil when it attached none (authorAzureCLI).
	AzureCLI *azureCLIDispatch
	// KubectlCLI is the run's kubectl row, nil when it attached none (authorKubectlCLI).
	KubectlCLI *kubectlCLIDispatch
	// MCP is each MCP server, which the broker route alone reaches (run_mcp.go).
	MCP []componentMCP
}

// dispatchWith is dispatch with the GitHub CLI door create wrote.
func (c runComponents) dispatchWith(githubAPI *proxy.GitHubAPIGrant) componentDispatch {
	d := c.dispatch()
	d.GitHubAPI = githubAPI
	return d
}

// componentConfig is one component's plain config, and what a record about it
// may say: an organisation's keys are the admin's content, a person's are
// described by position and count alone.
type componentConfig struct {
	ordinal     int
	source      string
	selfDefined bool
	env         map[string]string
}

// dispatch is the part of the gate's decision that dispatch acts on. A header
// an organisation's component delivers over plain HTTP gets no interception
// entry: there is no TLS to terminate, and the proxy sets it on the plain lane.
//
// A remote MCP server's header gets no interception entry either: the broker
// sets it on the request it re-originates. A server that starts from a command
// adds neither: its headers and its config are its own sandbox's
// (takeMCPServerSecrets), never the agent's.
func (c runComponents) dispatch() componentDispatch {
	d := componentDispatch{AWSCLI: c.awsCLI(), AzureCLI: c.azureCLI(), KubectlCLI: c.kubectlCLI()}
	keys := mcpServerKeys(c.attached)
	row := -1 // the run_components ordinal: a built-in writes no row (persistRunComponents)
	for i, a := range c.attached {
		if a.builtin == nil {
			row++
		}
		def := a.snapshot.Definition
		switch {
		case def.RemoteMCP():
			server, _ := types.MCPURLDestination(def.MCP.URL)
			m := componentMCP{Ordinal: row, Key: keys[i], URL: def.MCP.URL, Host: server.Host,
				Harnesses: a.snapshot.MCPHarnesses, Credentialed: len(def.Secrets) > 0, ToolPins: def.MCP.ToolPins}
			if snap := a.snapshot; def.MCP.GatewayAudience != "" && !snap.SelfDefined && snap.Owner == "" && snap.ComponentID != nil {
				m.GatewayAudience, m.GatewayUID = def.MCP.GatewayAudience, gatewayMCPUID(*snap.ComponentID, snap.Version)
			}
			d.MCP = append(d.MCP, m)
		case def.LocalMCP():
			m := componentMCP{Ordinal: row, Key: keys[i], Harnesses: a.snapshot.MCPHarnesses,
				Launch: def.MCP.Launch, EnvNames: componentEnvNames(def), ToolPins: def.MCP.ToolPins}
			for _, sec := range def.Secrets {
				if sec.Delivery.Mode == types.ComponentDeliveryHeader {
					m.Headers = append(m.Headers, mcpHeaderSecret{Host: sec.Delivery.Host, SecretName: sec.SecretName})
				}
			}
			d.MCP = append(d.MCP, m)
			continue // its header hosts and its config are its own sandbox's, never the agent's
		}
		for _, sec := range def.Secrets {
			del := sec.Delivery
			if del.Mode != types.ComponentDeliveryHeader {
				continue
			}
			d.HeaderHosts = append(d.HeaderHosts, del.Host)
			if !del.PlainHTTP && !def.RemoteMCP() {
				d.MITMHosts = append(d.MITMHosts, net.JoinHostPort(del.Host, componentHeaderPort))
			}
		}
		if len(def.Config) > 0 {
			d.Config = append(d.Config, componentConfig{ordinal: i, source: a.source, selfDefined: a.snapshot.SelfDefined, env: maps.Clone(def.Config)})
		}
	}
	return d
}

// componentEnvNames is the variables a component writes into the sandbox: its
// env secrets' and its config's names.
func componentEnvNames(def types.ComponentDefinition) []string {
	var names []string
	for _, sec := range def.Secrets {
		if sec.Delivery.Mode == types.ComponentDeliveryEnv {
			names = append(names, sec.Delivery.Var)
		}
	}
	return append(names, slices.Sorted(maps.Keys(def.Config))...)
}

// componentReplacesEnv is the tool variables dispatch sets as defaults (a toolchain's temp and cache directories, npm's included)
// whose value a component's replaces. componentMergesEnv are the JVM options, where the component's options come first
// and dispatch's follow after a space: the JVM keeps the last -D of a property, so Wardyn's proxy properties stay
// authoritative on a conflict while the component's heap and other options still apply. Both apply only over
// dispatch's own value and only for an organisation's component: a person's own saved or inline component never
// changes a value dispatch set. A later component never writes over a name an earlier one wrote. The proxy and trust variables are in neither list, and GOPROXY and
// GOSUMDB are not either: a value already set for them is never replaced, only the site's artifact redirect sets
// them. The proxy and trust names are refused when a component is written (types.ValidComponentEnvName).
var (
	componentReplacesEnv = map[string]bool{"GOTMPDIR": true, "GOCACHE": true, "GOMODCACHE": true, types.NpmCacheEnv: true}
	componentMergesEnv   = map[string]bool{"MAVEN_OPTS": true, "GRADLE_OPTS": true}
)

// componentEnvValue is the value a component's v for name k leaves in the sandbox environment, given the one there
// (cur), whether a component already wrote k and whether the component is an organisation's; ok is false when v is
// left out. A name dispatch left unset is v.
func componentEnvValue(k, cur, v string, written, org bool) (value string, ok bool) {
	switch {
	case cur == "":
		return v, true
	case written || !org:
		return "", false
	case componentReplacesEnv[k]:
		return v, true
	case componentMergesEnv[k]:
		return v + " " + cur, true
	}
	return "", false
}

// applyComponentConfigEnv writes the components' plain config into the sandbox
// environment. It runs after every platform writer and immediately before
// resolveEnvSecretGrants, and holds a key to that lane's rules: it never
// replaces a variable dispatch already set to a non-empty value (the proxy
// variables, the trust bundle, a toolchain's), except the tool variables of componentReplacesEnv, which a
// organisation component's value replaces, and componentMergesEnv, which it extends. A name a component wrote is never
// written by a later one. It never sets a WARDYN_* or model-provider variable. The gate refused the names it could
// at all three doors; this is the same question asked where the value is written, where the platform's own
// variables are known.
//
// A key left out is audited, one row per component (run.component_config.drop):
// the person asked for a variable and is not getting it. The row names the
// keys of an organisation's component and only counts a person's.
func (s *Server) applyComponentConfigEnv(ctx context.Context, run types.AgentRun, config []componentConfig, sandboxEnv map[string]string) (orgConfigKeys []string) {
	written := map[string]bool{} // the names a component has written, which a later component never writes over
	for _, c := range config {
		var dropped []string
		for _, k := range slices.Sorted(maps.Keys(c.env)) {
			v, ok := componentEnvValue(k, sandboxEnv[k], c.env[k], written[k], c.source == componentSourceOrg)
			if !(validEnvVarName(k) || k == types.NpmCacheEnv) || strings.HasPrefix(k, "WARDYN_") || modelEnvNames[k] || !ok {
				dropped = append(dropped, k)
				continue
			}
			sandboxEnv[k], written[k] = v, true
			if !c.selfDefined {
				orgConfigKeys = append(orgConfigKeys, k)
			}
		}
		if len(dropped) == 0 {
			continue
		}
		data := map[string]any{
			"ordinal": c.ordinal, "source": c.source, "dropped": len(dropped),
			"note": "these variables are set by the platform, or are ones a component may not set; the component's value was left out",
		}
		if !c.selfDefined {
			data["keys"] = dropped
		}
		s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.component_config.drop",
			run.ID.String(), "success", mustJSON(data)))
	}
	return orgConfigKeys
}

// componentMITMHost is the bare host of an interception entry dispatch()
// authored.
func componentMITMHost(entry string) string {
	if host, _, err := net.SplitHostPort(entry); err == nil {
		return host
	}
	return entry
}

// pruneUnpaired drops every component interception entry whose host no longer
// has an injection rule. Interception exists only to set that header: a phase
// that withheld the credential (the model-credential strip, the ceiling
// re-assertion) must not leave the proxy reading a person-chosen host's
// traffic for nothing.
func (c *componentDispatch) pruneUnpaired(injections []runner.InjectionGrant) {
	c.MITMHosts = slices.DeleteFunc(c.MITMHosts, func(entry string) bool {
		return !slices.ContainsFunc(injections, func(in runner.InjectionGrant) bool {
			return hostEqual(in.Rule.Host, componentMITMHost(entry))
		})
	})
}

// credentialedHost is one host the proxy will put a credential on for this
// run, and the grant that credential comes from.
type credentialedHost struct {
	grant uuid.UUID
	host  string
}

// overlaps reports whether two credentials land on one host. The comparison is
// the gate's (types.Destination.OverlapsAtAnyPort): the proxy keys a credential
// by bare host, so a port never tells two apart. A host that does not parse is
// compared as written, so nothing escapes the comparison by being malformed.
func (c credentialedHost) overlaps(o credentialedHost) bool {
	cd, cerr := types.ParseDestination(c.host)
	od, oerr := types.ParseDestination(o.host)
	if cerr != nil || oerr != nil {
		return hostEqual(c.host, o.host)
	}
	return cd.OverlapsAtAnyPort(od)
}

// credentialHostCollision finds two credentials dispatch authored for one
// host, over the FINAL composition: every injection rule — a policy's api_key
// grants, a component's header deliveries, the model provider's, the Azure
// DevOps lane's, a redirect's token, the AWS access-portal host of a Bedrock
// sign-in — every git_pat grant whose forge API the proxy credentials on
// the intercepted connection, and the GitHub CLI door's host. The door is one
// lane however many owners its grants cover, so it is listed once. These are
// exactly what the proxy is handed, so the answer here and the proxy's own
// refusal at boot cannot differ.
func credentialHostCollision(injections []runner.InjectionGrant, patGrants map[string]proxy.PATGrant, githubAPI *proxy.GitHubAPIGrant) (grants []uuid.UUID, found bool) {
	hosts := make([]credentialedHost, 0, len(injections)+len(patGrants)+1)
	for _, in := range injections {
		for _, h := range in.Rule.Hosts() { // each of a model provider's alias hosts carries its credential too
			hosts = append(hosts, credentialedHost{grant: in.GrantID, host: h})
		}
	}
	for _, host := range slices.Sorted(maps.Keys(patGrants)) {
		if g := patGrants[host]; g.API {
			hosts = append(hosts, credentialedHost{grant: g.GrantID, host: host})
		}
	}
	if githubAPI != nil && len(githubAPI.Grants) > 0 {
		first := slices.Sorted(maps.Keys(githubAPI.Grants))[0]
		hosts = append(hosts, credentialedHost{grant: githubAPI.Grants[first], host: ghscope.APIHost})
	}
	if i, j, found := firstCredentialCollision(hosts); found {
		return []uuid.UUID{hosts[i].grant, hosts[j].grant}, true
	}
	return nil, false
}

// firstCredentialCollision is the one pairwise comparison, for the doors and
// for dispatch: the first two entries that land on one host.
func firstCredentialCollision(hosts []credentialedHost) (first, second int, found bool) {
	for i, h := range hosts {
		if j := slices.IndexFunc(hosts[:i], h.overlaps); j >= 0 {
			return j, i, true
		}
	}
	return 0, 0, false
}

// admissionCredentialHosts is the credentials a run's policy and the site
// config already bind to a host before any component is admitted — what
// dispatch would hand the proxy, read at the door:
//
//   - the policy's api_key grants (an approval-gated one is never injected);
//   - the policy's git_pat grants whose forge API the proxy credentials;
//   - the per-person Azure DevOps lane's hosts, when it resolves for subject;
//   - the target of each redirect that carries a token, once per host: one
//     mirror behind several ecosystems is one credential. A redirect with no
//     token authors no credential, so its target is not listed here (a
//     component's header there is the component gate's own refusal). Nor is
//     one whose target the lane carries (laneCarriesHost): dispatch leaves
//     that redirect's token out, so there is one credential on the host.
//
// A grant whose scope names no host binds nothing and is not listed.
func admissionCredentialHosts(spec types.RunPolicySpec, sc types.SiteConfig, repo, owner string) []credentialedHost {
	var hosts []credentialedHost
	add := func(host string) {
		if strings.TrimSpace(host) != "" {
			hosts = append(hosts, credentialedHost{host: host})
		}
	}
	for _, g := range spec.EligibleGrants {
		switch g.Kind {
		case types.GrantAPIKey:
			if !g.RequiresApproval {
				add(apiKeyGrantScopeHost(g.Scope))
			}
		case types.GrantGitPAT:
			if pat, err := types.DecodeGitPATScope(g.Scope); err == nil && pat.API {
				add(pat.Host)
			}
		}
	}
	laneHosts := resolvedLaneHosts(resolveADOEntraRun(sc, spec.WorkspaceRepos, repo, owner))
	for _, h := range laneHosts {
		add(h)
	}
	var mirrors []string
	for _, red := range sc.EgressRedirects {
		host := hostrules.HostOf(red.To)
		if (red.TokenSecretRef == "" && red.TokenIntegrationRef == "") || unsafeRedirectReason(red) != "" || laneCarriesHost(laneHosts, host) ||
			slices.ContainsFunc(mirrors, func(m string) bool { return hostEqual(m, host) }) {
			continue
		}
		mirrors = append(mirrors, host)
		add(host)
	}
	return hosts
}

// laneCarriesHost reports whether host is one the per-person Azure DevOps lane
// credentials on this run. laneHosts is the resolved lane's hosts
// (resolveADOEntraRun), nil for a run the lane does not resolve for.
//
// It is the one precedence rule between the lane and a token-bearing redirect
// whose target is a lane host — a package feed on an Azure DevOps host used as
// a mirror. The lane takes the host: its credential is the person's own,
// scoped by the capabilities of the run, and the proxy already judges every
// request to a lane host as the lane's. The doors ask it here and dispatch
// asks it in planArtifactRedirect, both from the same resolved pair, so they
// cannot decide differently.
func laneCarriesHost(laneHosts []string, host string) bool {
	h := credentialedHost{host: host}
	return slices.ContainsFunc(laneHosts, func(l string) bool { return h.overlaps(credentialedHost{host: l}) })
}

// resolvedLaneHosts is the lane's hosts for a run it resolves for, and none
// for a run it does not.
func resolvedLaneHosts(ado adoEntraRun, on bool) []string {
	if !on {
		return nil
	}
	return ado.laneHosts()
}

// The three doors' refusal of a run whose policy
// and deployment bind two credentials to one host. It names no host: either
// credential may be one an admin configured.
const credentialHostCollisionRefusal = "Two of this run's credentials are bound to the same host, and a host carries only one. " +
	"Remove one of them from the run's policy; if neither is yours, ask your admin — the second may come from a redirect or a Git provider your organisation set up."

// credentialHostRefusal is the one-credential-per-host rule at the three run
// doors, for every run: with or without components. Dispatch asks it again
// over what it authored (settleCredentialHosts), and the proxy refuses a
// config that breaks it; a run that would die there is refused here, where
// the person can still change it.
//
// It reads the site config for every run, a policy with no credential
// included: the Azure DevOps lane and a redirect's token are credentials no
// policy names, and they can land on one host between themselves (a package
// feed on an Azure DevOps host that is also a redirect's target).
//
// repo is the run's own repository (req.Repo), which the lane serves beside its
// workspace repositories.
func (s *Server) credentialHostRefusal(r *http.Request, spec types.RunPolicySpec, repo string) *runRefusal {
	var sc types.SiteConfig
	if s.cfg.Store != nil {
		var err error
		if sc, err = s.cfg.Store.GetSiteConfig(r.Context()); err != nil {
			return runServerError("get site config", err)
		}
	}
	hosts := admissionCredentialHosts(spec, sc, repo, adoLaneOwnerOf(r))
	if _, _, found := firstCredentialCollision(hosts); !found {
		return nil
	}
	return runError(http.StatusUnprocessableEntity, reasonCredentialHostCollision, credentialHostCollisionRefusal)
}

// componentHostCollision is the gate's own collision question, asked again at
// dispatch: does a component's header host overlap a destination that carries
// a credential from another source — as credentialedDestinations lists them,
// from the site config dispatch read and for the run's owner. That set is
// wider than the injection rules: it holds a redirect's target whether or not
// it has a token, and the public hosts a redirect stands in for, which
// dispatch has already swapped out of the run's allowlist.
//
// The components' own grants are left out of the policy first, as the gate
// asked before it added them; two of THEM on one host are two injection rules,
// which credentialHostCollision finds.
func componentHostCollision(c componentDispatch, site types.SiteConfig, policy types.RunPolicySpec, repo, owner string,
	injections []runner.InjectionGrant,
) (grants []uuid.UUID, found bool) {
	if len(c.HeaderHosts) == 0 {
		return nil, false
	}
	policy.EligibleGrants = slices.DeleteFunc(slices.Clone(policy.EligibleGrants), func(g types.GrantSpec) bool {
		return g.Kind == types.GrantAPIKey && slices.ContainsFunc(c.HeaderHosts, func(h string) bool { return hostEqual(h, apiKeyGrantScopeHost(g.Scope)) })
	})
	others := credentialedDestinations(site, policy, repo, owner)
	for _, host := range c.HeaderHosts {
		d, err := types.ParseDestination(host)
		if err == nil && !slices.ContainsFunc(others, d.OverlapsAtAnyPort) {
			continue
		}
		// The component's own grant, when its rule is still on the run.
		grants = []uuid.UUID{}
		for _, in := range injections {
			if hostEqual(in.Rule.Host, host) {
				grants = append(grants, in.GrantID)
			}
		}
		return grants, true
	}
	return nil, false
}

// credentialHostCollisionHint is the failed run's own sentence. It names no
// host: the run row is not erased with a person's components, and the host may
// be one a person typed into theirs.
const credentialHostCollisionHint = "This run was not launched: two of its credentials are bound to the same host, and a host carries only one. " +
	"Remove one of them — a component's header, a policy's credential, or a redirect for that host — and start a new run."

// settleCredentialHosts closes dispatch's credential composition, for every
// run and not only one with components. It returns the proxy's git_pat
// allowlist (scopedPATGrants), drops the component interception entries left
// without a rule, and fails the run closed when two credentials are bound to
// one host. It runs below every phase that authors or withholds a credential
// and above the ProxyConfig snapshot. ok=false means the run is already FAILED.
//
// The gate refused every collision it could see. This is the same comparison
// over what dispatch actually authored, which the gate could not see: a
// redirect or a provider an admin added since, and credentials whose host only
// dispatch learns. Without it the proxy refuses the config at boot
// (buildInjector) and the run dies with a sidecar error instead of a reason.
// The audit row names the grants involved, never the host (the run's own
// grant rows carry it).
func (s *Server) settleCredentialHosts(ctx context.Context, run types.AgentRun, p *dispatchParams, policy types.RunPolicySpec,
	site types.SiteConfig, rows []types.CredentialGrant, injections, unbound []runner.InjectionGrant,
) (map[string]proxy.PATGrant, bool) {
	patGrants, ok := s.scopedPATGrants(ctx, run, *p, rows)
	if !ok {
		return nil, false
	}
	p.Components.pruneUnpaired(injections)
	// The ones withheld as unbound (reassertCeilingDenies) are counted too, as the proxy would have counted them.
	composed := slices.Concat(injections, unbound)
	grants, found := componentHostCollision(p.Components, site, policy, p.ADOLaneRepo, adoLaneOwnerOfRun(ctx, run), composed)
	if !found {
		grants, found = credentialHostCollision(composed, patGrants, p.Components.GitHubAPI)
	}
	if !found {
		return patGrants, true
	}
	s.failAndRevoke(ctx, run.ID, types.RunStarting, credentialHostCollisionHint)
	s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.create",
		run.ID.String(), "failure", mustJSON(map[string]any{
			"error":     "credential host collision: two credentials are bound to one host",
			"reason":    reasonCredentialHostCollision,
			"grant_ids": grants,
		})))
	return nil, false
}
