// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package placement

import (
	"fmt"
	"maps"
	"net"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/hostrules"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// entrySource names the table rows of one field. Production passes Entries;
// a test passes a fixture table, which is how a row for a field that does not
// exist yet is proven to enforce.
type entrySource func(structName, field string) []Entry

// ruleSet is what the table says about one field, read from every row of it.
// Enforcement follows this and nothing else: a row added to Table is
// enforced without anyone editing a field list.
type ruleSet struct{ credential, gated, notSent, strip bool }

func rulesOf(rows []Entry) ruleSet {
	var r ruleSet
	for _, e := range rows {
		switch e.Rule {
		case RuleDelivery, RuleViaOrgRefuse, RuleNotConfigured, RuleOwnerOnlyOwn, RuleResidentViaOrg:
			r.credential = true
		case RuleRefuse, RuleBound:
			r.gated = true
		case RuleNotSent:
			r.notSent = true
		case RuleStrip:
			if e.Class != ClassComposite {
				r.strip = true
			}
		default:
			r.gated = !e.Rule.known() || r.gated // an unknown rule is gated with no gate: it refuses
		}
	}
	return r
}

// otelResourceAttributes is the one variable Wardyn writes into after an organisation component may have: its value
// mixes the component's own members with the run's wardyn.run_id.
const otelResourceAttributes = "OTEL_RESOURCE_ATTRIBUTES"

// StripOrgEnv deletes the variables an organisation component's config set from env, which a laptop-bound copy
// may not carry. OTEL_RESOURCE_ATTRIBUTES is rebuilt from the one member Wardyn wrote, wardyn.run_id=<runID>, and
// deleted when it holds none, or when the run is not traced (traced comes from dispatch's own state, never from the
// value): then the whole value is the component's.
func StripOrgEnv(env map[string]string, keys []string, runID uuid.UUID, traced bool) {
	for _, key := range keys {
		if key == otelResourceAttributes {
			own := "wardyn.run_id=" + runID.String()
			if traced && runID != uuid.Nil && slices.Contains(strings.Split(env[key], ","), own) {
				env[key] = own
				continue
			}
		}
		delete(env, key)
	}
}

// stripper narrows a laptop-bound copy for one RuleStrip row, keyed
// "Struct.Field[.Path]". A strip row with no stripper refuses.
type stripper func(p LocalPlan, s *runner.SandboxSpec)

var strippers = map[string]stripper{
	"SandboxSpec.Env": func(p LocalPlan, s *runner.SandboxSpec) {
		s.Env = maps.Clone(s.Env)
		StripOrgEnv(s.Env, p.OrgConfigKeys, s.RunID, s.ProxyConfig.Trace != nil)
	},
	// A laptop-bound proxy is never this daemon's Kubernetes proxy, so it presents no run certificate.
	"ProxyConfig.ControlPlanePeerID": func(_ LocalPlan, s *runner.SandboxSpec) { s.ProxyConfig.ControlPlanePeerID = "" },
	// Every interception entry needs an own admitted injection or a via_org
	// destination; an org-only interception entry must not silently retain
	// authority after credentials strip.
	"ProxyConfig.MITMHosts": func(_ LocalPlan, s *runner.SandboxSpec) {
		s.ProxyConfig.MITMHosts = slices.DeleteFunc(slices.Clone(s.ProxyConfig.MITMHosts), func(host string) bool {
			h := hostrules.HostOf(host)
			return !slices.ContainsFunc(s.ProxyConfig.Injection, func(in runner.InjectionGrant) bool { return slices.Contains(in.Rule.Hosts(), h) }) && // any name of a rule
				!slices.ContainsFunc(s.ProxyConfig.ViaOrgRoutes, func(r proxy.ViaOrgRoute) bool { return h == r.Host })
		})
	},
	// A via_org Azure DevOps grant's gate runs in the organisation's engine: the laptop copy keeps none, so its proxy
	// forwards /wardyn/git/ for the grant's hosts instead of serving it. Dispatch keeps it in the sealed row only.
	"ProxyConfig.ADOGrant": func(p LocalPlan, s *runner.SandboxSpec) {
		if viaOrgPath(p, "ProxyConfig.ADOGrant") {
			s.ProxyConfig.ADOGrant = nil
		}
	},
	// Every grant left in the policy was proven own and OwnerOnly, or via_org,
	// by the credential classification that ran first. A via_org grant leaves
	// the policy and keeps only its grant id and host (stripViaOrg).
	"ProxyConfig.Policy.EligibleGrants": stripViaOrg,
	"ProxyConfig.Policy.LLMInspection.WorkspaceSecretValues": func(_ LocalPlan, s *runner.SandboxSpec) {
		if li := s.ProxyConfig.Policy.LLMInspection; li != nil {
			li.WorkspaceSecretValues = nil
		}
	},
	"ProxyConfig.Policy.LLMInspection.WorkspaceSecretNames": func(_ LocalPlan, s *runner.SandboxSpec) {
		if li := s.ProxyConfig.Policy.LLMInspection; li != nil {
			li.WorkspaceSecretNames = nil
		}
	},
}

// stripViaOrg reduces every via_org grant of the laptop copy (design §7.3): the
// policy drops the grant, an injection becomes a ViaOrgRoutes entry naming its
// grant and host (the rule and its secret name stay at the organisation) and
// its host is also kept in MITMHosts (viaOrgMITMHosts); the runner's proxy
// serves the route from ViaOrgRoutes (serveViaOrg), not from that entry, so a
// revive that prunes it changes nothing. A GitHub grant keeps its repository
// allowlist (no credential) and gains a github.com route for /wardyn/gh/. It
// runs on the Policy field, ahead of MITMHosts, so that stripper sees the routes.
func stripViaOrg(p LocalPlan, s *runner.SandboxSpec) {
	pc := &s.ProxyConfig
	pc.Policy.EligibleGrants = deleteIndexed(pc.Policy.EligibleGrants, func(i int) bool {
		return viaOrgPath(p, indexed("ProxyConfig.Policy.EligibleGrants", i))
	})
	var routes []proxy.ViaOrgRoute
	routed := func(i int) bool {
		path := indexed("ProxyConfig.Injection", i)
		return viaOrgPath(p, path) || residentFillPath(p, path)
	}
	for i, in := range pc.Injection {
		if routed(i) {
			routes = append(routes, proxy.ViaOrgRoute{GrantID: in.GrantID, Host: in.Rule.Host})
			pc.MITMHosts = viaOrgMITMHosts(pc.MITMHosts, in)
		}
	}
	pc.Injection = deleteIndexed(pc.Injection, routed)
	for repo, id := range pc.GitGrants {
		if viaOrgPath(p, "ProxyConfig.GitGrants["+repo+"]") {
			routes = append(routes, proxy.ViaOrgRoute{GrantID: id, Host: viaOrgGitHubHost})
		}
	}
	if len(routes) == 0 {
		return
	}
	routes = append(routes, pc.ViaOrgRoutes...)
	slices.SortFunc(routes, func(a, b proxy.ViaOrgRoute) int {
		return cmpString(a.GrantID.String()+" "+a.Host, b.GrantID.String()+" "+b.Host)
	})
	pc.ViaOrgRoutes = slices.Compact(routes)
}

// viaOrgMITMHosts is hosts with the interception entry kept for a via_org injection's destination (the runner's proxy
// serves the route from ViaOrgRoutes, not from this entry). An Azure DevOps
// credential's host keeps the entry production wrote for it (host:443, which scopes it to the TLS port): a bare
// entry would mean any port, so it adds none beside one and writes the :443 spelling when it finds none.
func viaOrgMITMHosts(hosts []string, in runner.InjectionGrant) []string {
	host := in.Rule.Host
	if in.Rule.SecretName != types.ADOEntraAccessTokenSecret {
		if slices.Contains(hosts, host) {
			return hosts
		}
		return append(slices.Clip(hosts), host)
	}
	if slices.ContainsFunc(hosts, func(h string) bool { return hostrules.HostOf(h) == host }) {
		return hosts
	}
	return append(slices.Clip(hosts), net.JoinHostPort(host, adoMITMPort))
}

// adoMITMPort is the one port an Azure DevOps host is intercepted on (the dispatch lane's adoEntraHostPort).
const adoMITMPort = "443"

// residentFillPath reports whether the admitted injection at path is a
// runner_resident class's placeholder fill (RuleResidentViaOrg), which is
// served via_org like a via_org grant.
func residentFillPath(p LocalPlan, path string) bool {
	o, ok := p.Origins[path]
	rows := matchingRows(Entries(StructProxyConfig, "Injection"), o)
	return ok && len(rows) > 0 && rows[0].Rule == RuleResidentViaOrg
}

// deleteIndexed is a copy of in without the elements drop names by index; in
// itself when none is dropped.
func deleteIndexed[T any](in []T, drop func(int) bool) []T {
	var out []T
	dropped := false
	for i, v := range in {
		if drop(i) {
			dropped = true
			continue
		}
		out = append(out, v)
	}
	if !dropped {
		return in
	}
	return out
}

// laptopLocalModel reports whether base is a local model server the admin allowed on
// laptop runners (LocalModelSettings.AllowOnLaptopRunners) and the candidate is a
// person's own runner: its relay then reaches the server on that computer alone.
func laptopLocalModel(p LocalPlan, base string) bool {
	s, ok := p.Spec.ProxyConfig.LocalModels[base]
	return ok && s.AllowOnLaptopRunners && p.OwnerKind == types.RunnerOwnerPerson
}

// laptopGateway reports whether base is a gateway an admin allowed on a person's managed runner
// (ModelProvider.AllowPersonCredentialOnLaptopRunners, carried as LLMLaptopGateways) and the candidate is a person's own
// runner that the organisation marks as a managed device: the run reaches that gateway with the person's own credential.
func laptopGateway(p LocalPlan, base string) bool {
	return slices.Contains(p.Spec.ProxyConfig.LLMLaptopGateways, base) &&
		p.OwnerKind == types.RunnerOwnerPerson && p.Trust == types.RunnerTrustManagedDevice
}

// laptopGatewayHosts is the host key of each LLMUpstreams base that laptopGateway admits: the key a provider's extra
// headers are filed under (lower-cased Hostname).
func laptopGatewayHosts(p LocalPlan) []string {
	var hosts []string
	for _, base := range p.Spec.ProxyConfig.LLMUpstreams {
		if !laptopGateway(p, base) {
			continue
		}
		if u, err := url.Parse(base); err == nil {
			hosts = append(hosts, strings.ToLower(u.Hostname()))
		}
	}
	return hosts
}

// unadmittedGatewayBases is each LLMUpstreams base that neither laptopGateway nor laptopLocalModel admits, which a
// refused header set belongs to.
func unadmittedGatewayBases(p LocalPlan) []string {
	var bases []string
	for _, base := range p.Spec.ProxyConfig.LLMUpstreams {
		if !laptopGateway(p, base) && !laptopLocalModel(p, base) {
			bases = append(bases, base)
		}
	}
	return bases
}

// gatewayIdentityDetail is the refusal of a run's identity routes on a runner, as a person reads it:
// every MCP server and model provider that sends the identity, by the name the run knows it by, and
// where they can run instead.
func gatewayIdentityDetail(routes []proxy.GatewayIdentityRoute) string {
	var servers, providers []string
	for _, rt := range routes {
		switch {
		case rt.MCPKey != "" && !slices.Contains(servers, rt.MCPKey):
			servers = append(servers, rt.MCPKey)
		case rt.MCPKey == "" && !slices.Contains(providers, rt.ProviderID):
			providers = append(providers, rt.ProviderID)
		}
	}
	var what []string
	if len(servers) > 0 {
		what = append(what, plural("MCP server", servers)+" "+nameList(servers))
	}
	if len(providers) > 0 {
		what = append(what, plural("model provider", providers)+" "+nameList(providers))
	}
	verb, they, them := "sends", "it runs", "it"
	if len(servers)+len(providers) > 1 {
		verb, they, them = "send", "they run", "them"
	}
	return "The " + strings.Join(what, " and the ") + " " + verb + " your organisation's run identity, so " + they +
		" only on your organisation's remote-hosted runners. Remove " + them + " from this run, or run this on a remote-hosted runner."
}

// gatewayRefusal is the refusal of a model gateway's address or headers on a runner. The address is the
// organisation's network and is never sent, so the sentence names the vendor hosts the run would reach, not the
// gateway, and says where the run can go instead. gateway holds the hosts routed through a gateway and
// localModel the hosts routed to a local model server: only when every host is the latter can the
// allow_on_laptop_runners flag remedy it, and only on a person's own runner. bases are the gateway addresses
// refused, which choose the one remedy a person's own runner is told: a base no admin flagged
// (LLMLaptopGateways) needs allow_person_credential_on_laptop_runners, and a flagged one needs the runner marked
// as a company-managed device; a flagged base on a managed runner has no remedy to name.
func gatewayRefusal(p LocalPlan, field string, gateway, localModel, bases []string) *Refusal {
	vendors := slices.Sorted(slices.Values(append(slices.Clone(gateway), localModel...)))
	via := ""
	if len(vendors) > 0 {
		via = " (" + strings.Join(vendors, ", ") + ")"
	}
	runnerKind := "a runner of this kind"
	switch p.OwnerKind {
	case types.RunnerOwnerPerson:
		runnerKind = "a person's own runner"
	case types.RunnerOwnerOrg:
		runnerKind = "a self-hosted runner"
	}
	detail := "Your organisation sends this run's model calls" + via + " through its own gateway, which is not sent to " + runnerKind +
		", so it runs only on your organisation's remote-hosted runners. " +
		"Run this on a remote-hosted runner, or ask an administrator for a model provider that calls the vendor directly."
	if len(localModel) == 0 && p.OwnerKind == types.RunnerOwnerPerson {
		flagged := len(bases) > 0 && !slices.ContainsFunc(bases, func(b string) bool {
			return !slices.Contains(p.Spec.ProxyConfig.LLMLaptopGateways, b)
		})
		switch {
		case !flagged:
			detail += " The model provider needs an administrator to allow it on laptop runners (allow_person_credential_on_laptop_runners)."
		case p.Trust != types.RunnerTrustManagedDevice:
			detail += " The model provider is allowed on laptop runners, but this runner needs to be marked as a company-managed device."
		}
	}
	if len(gateway) == 0 && len(localModel) > 0 {
		detail = "Your organisation sends this run's model calls" + via + " to a local model server, which is not sent to " + runnerKind + ". "
		if p.OwnerKind == types.RunnerOwnerPerson {
			detail += "Ask an administrator to turn on allow_on_laptop_runners for that server, or run this on a remote-hosted runner."
		} else {
			detail += "Run this on a remote-hosted runner."
		}
	}
	r := refuse(ReasonPlacementCredential, field, detail)
	r.named = true
	return r
}

// plural is noun for one name, nouns for more.
func plural(noun string, names []string) string {
	if len(names) > 1 {
		return noun + "s"
	}
	return noun
}

// nameList quotes names and joins them as a list reads: "a", "a" and "b", "a", "b" and "c".
func nameList(names []string) string {
	q := make([]string, len(names))
	for i, n := range names {
		q[i] = strconv.Quote(n)
	}
	if len(q) == 1 {
		return q[0]
	}
	return strings.Join(q[:len(q)-1], ", ") + " and " + q[len(q)-1]
}

// viaOrgGitHubHost is the destination of a brokered GitHub grant's /wardyn/gh/ route.
const viaOrgGitHubHost = "github.com"

// gates check a RuleRefuse or RuleBound field against the runner, keyed
// "Struct.Field". A gated field with no gate refuses.
var gates = map[string]func(LocalPlan) *Refusal{
	"SandboxSpec.Mounts": func(p LocalPlan) *Refusal {
		for i, m := range p.Spec.Mounts {
			path := indexed("SandboxSpec.Mounts", i)
			if !m.MemberAuthored {
				return refuse(ReasonPlacementCapability, path, "operator host mounts cannot be sent to a local runner")
			}
			if !p.VerifiedLocalPaths[path] {
				return refuse(ReasonPlacementLocalPath, path, "local path is not bound to this runner's allowed roots")
			}
		}
		return nil
	},
	"SandboxSpec.Drives": func(p LocalPlan) *Refusal {
		for i, d := range p.Spec.Drives {
			path := indexed("SandboxSpec.Drives", i)
			if d.Backend == types.DriveBackendMacDisk {
				// A person's disk drive is a file on the Mac it is kept on, sent nowhere else.
				if !p.VerifiedLocalPaths[path] {
					return refuse(ReasonPlacementLocalPath, path, "disk drive is not kept on this runner")
				}
				continue
			}
			if d.Namespace != "" {
				// An administrator's claim kept on an organisation cluster runner: verified only on that runner, in the
				// namespace its place names, and never on a person's own runner.
				if d.Backend != types.DriveBackendK8sPVCStatic || p.OwnerKind != types.RunnerOwnerOrg || !p.VerifiedLocalPaths[path] {
					return refuse(ReasonPlacementCapability, path, "drive is not kept on this organisation runner")
				}
				continue
			}
			if d.Backend != types.DriveBackendHostPath {
				return refuse(ReasonPlacementCapability, path, "organisation storage cannot be sent to a local runner")
			}
			if !p.VerifiedLocalPaths[path] {
				return refuse(ReasonPlacementLocalPath, path, "drive path is not bound to this runner's allowed roots")
			}
		}
		return nil
	},
	// The organisation's App token never leaves the organisation's proxy.
	"ProxyConfig.GitHubAPI": func(p LocalPlan) *Refusal {
		if p.Spec.ProxyConfig.GitHubAPI != nil {
			return refuse(ReasonPlacementCredential, "ProxyConfig.GitHubAPI", "the GitHub CLI's App token cannot be sent to a local runner")
		}
		return nil
	},
	// The gateway table is the organisation's network and is never sent; a run
	// that needs it is refused rather than left to dial the vendor host.
	// The exceptions are a laptop local model's own entry (laptopLocalModel) and a flagged
	// provider's gateway on a person's managed runner (laptopGateway).
	"ProxyConfig.LLMUpstreams": func(p LocalPlan) *Refusal {
		// The GatewayIdentity gate refuses this run later in the walk and names the server or provider; deferring lets that refusal answer.
		if len(p.Spec.ProxyConfig.GatewayIdentity) > 0 {
			return nil
		}
		var gateway, localModel, bases []string
		for _, vendor := range slices.Sorted(maps.Keys(p.Spec.ProxyConfig.LLMUpstreams)) {
			base := p.Spec.ProxyConfig.LLMUpstreams[vendor]
			switch _, isModel := p.Spec.ProxyConfig.LocalModels[base]; {
			case laptopLocalModel(p, base), laptopGateway(p, base):
			case isModel:
				localModel = append(localModel, vendor)
			default:
				gateway, bases = append(gateway, vendor), append(bases, base)
			}
		}
		if len(gateway)+len(localModel) > 0 {
			return gatewayRefusal(p, "ProxyConfig.LLMUpstreams", gateway, localModel, bases)
		}
		return nil
	},
	// The token on these routes comes from the organisation's control plane
	// through a mint no runner relays, so a run that needs it is refused. Create,
	// Review and dispatch all ask this gate, so the refusal names the route's
	// server or provider rather than the field (Refusal.Sentence).
	// Gates earlier in the walk defer to it while it has routes, so it must stay unconditional.
	"ProxyConfig.GatewayIdentity": func(p LocalPlan) *Refusal {
		if routes := p.Spec.ProxyConfig.GatewayIdentity; len(routes) > 0 {
			r := refuse(ReasonPlacementCredential, "ProxyConfig.GatewayIdentity", gatewayIdentityDetail(routes))
			r.named = true
			return r
		}
		return nil
	},
	// The headers set on a provider's gateway belong with the gateway's address, which is never sent.
	"ProxyConfig.LLMHeaders": func(p LocalPlan) *Refusal {
		// The GatewayIdentity gate refuses this run later in the walk and names the server or provider; deferring lets that refusal answer.
		if len(p.Spec.ProxyConfig.GatewayIdentity) > 0 {
			return nil
		}
		admitted := laptopGatewayHosts(p)
		for host := range p.Spec.ProxyConfig.LLMHeaders {
			if !slices.Contains(admitted, host) {
				return gatewayRefusal(p, "ProxyConfig.LLMHeaders", nil, nil, unadmittedGatewayBases(p))
			}
		}
		return nil
	},
	// A gateway's secret-backed headers are values the organisation holds: root on a person's machine could read
	// them from its runner, so a run carrying any is refused there, even where its gateway is admitted.
	"ProxyConfig.LLMSecretHeaders": func(p LocalPlan) *Refusal {
		if len(p.Spec.ProxyConfig.LLMSecretHeaders) == 0 {
			return nil
		}
		return refuse(ReasonPlacementCredential, "ProxyConfig.LLMSecretHeaders", "a model provider's gateway header whose value the organisation holds is never sent to a person's runner")
	},
	// A local model server is the organisation's or the laptop host's network,
	// never sent with the run, unless the admin allowed it on laptop runners (#2957).
	"ProxyConfig.LocalModels": func(p LocalPlan) *Refusal {
		for u := range p.Spec.ProxyConfig.LocalModels {
			if !laptopLocalModel(p, u) {
				return refuse(ReasonPlacementCredential, "ProxyConfig.LocalModels", "credential variant has no permitted local rule")
			}
		}
		return nil
	},
	// Desktop sign-ins run on the organisation's own Docker runner only
	// (signinTarget), so dispatch never sets either field on a local run.
	"SandboxSpec.DesktopSignins": func(p LocalPlan) *Refusal {
		if p.Spec.DesktopSignins {
			return refuse(ReasonPlacementCapability, "SandboxSpec.DesktopSignins", "desktop sign-ins run on the organisation's own runner only")
		}
		return nil
	},
	// A GPU is handed in only by the organisation's own executor (stepGPU binds a GPU run to one), so dispatch
	// never sets it on a local run.
	"SandboxSpec.Resources": func(p LocalPlan) *Refusal {
		if p.Spec.Resources.GPU != types.GPUNone {
			return refuse(ReasonPlacementCapability, "SandboxSpec.Resources.GPU", "a GPU is given only on the organisation's own executor")
		}
		return nil
	},
	"ProxyConfig.DesktopSignins": func(p LocalPlan) *Refusal {
		if p.Spec.ProxyConfig.DesktopSignins {
			return refuse(ReasonPlacementCredential, "ProxyConfig.DesktopSignins", "the sign-in listener's credential is checked by the organisation's control plane")
		}
		return nil
	},
	// The Resource Manager token is redeemed and held on the organisation's side.
	"ProxyConfig.AzureARM": func(p LocalPlan) *Refusal {
		if p.Spec.ProxyConfig.AzureARM != nil {
			return refuse(ReasonPlacementCredential, "ProxyConfig.AzureARM", "the Azure CLI's token cannot be sent to a local runner")
		}
		return nil
	},
	// The cluster token is minted and held on the organisation's side.
	"ProxyConfig.KubeAPI": func(p LocalPlan) *Refusal {
		if p.Spec.ProxyConfig.KubeAPI != nil {
			return refuse(ReasonPlacementCredential, "ProxyConfig.KubeAPI", "kubectl's cluster token cannot be sent to a local runner")
		}
		return nil
	},
}

// CredentialPaths enumerates every present value of a field the table classifies
// as credential-bearing, plus grant eligibility (approval-gated grants are
// absent from Injection). Sorted keys make refusals stable.
func CredentialPaths(s runner.SandboxSpec) []string {
	return credentialPaths(Entries, s)
}

func credentialPaths(entries entrySource, s runner.SandboxSpec) []string {
	out := structPaths(entries, StructSandboxSpec, "SandboxSpec", reflect.ValueOf(s))
	out = append(out, structPaths(entries, StructProxyConfig, "ProxyConfig", reflect.ValueOf(s.ProxyConfig))...)
	for i := range s.ProxyConfig.Policy.EligibleGrants {
		out = append(out, indexed("ProxyConfig.Policy.EligibleGrants", i))
	}
	return out
}

func structPaths(entries entrySource, structName, prefix string, v reflect.Value) []string {
	var out []string
	for i := range v.NumField() {
		f := v.Type().Field(i)
		if !f.IsExported() || !rulesOf(entries(structName, f.Name)).credential {
			continue
		}
		out = append(out, elementPaths(prefix+"."+f.Name, v.Field(i), func(e reflect.Value) bool {
			return nonCredentialElement(structName, f.Name, e)
		})...)
	}
	return out
}

// nonCredentialElement is the one element-level exception: managed settings
// files are platform-authored and allowed; only an AgentOwned file is a secret.
func nonCredentialElement(structName, field string, e reflect.Value) bool {
	return structName == StructSandboxSpec && field == "ManagedFiles" && !e.FieldByName("AgentOwned").Bool()
}

func elementPaths(path string, v reflect.Value, skip func(reflect.Value) bool) []string {
	var out []string
	switch v.Kind() {
	case reflect.Map:
		keys := v.MapKeys()
		slices.SortFunc(keys, func(a, b reflect.Value) int { return cmpString(fmt.Sprint(a.Interface()), fmt.Sprint(b.Interface())) })
		for _, k := range keys {
			if !skip(v.MapIndex(k)) {
				out = append(out, path+"["+fmt.Sprint(k.Interface())+"]")
			}
		}
	case reflect.Slice, reflect.Array:
		for i := range v.Len() {
			if !skip(v.Index(i)) {
				out = append(out, path+"["+strconv.Itoa(i)+"]")
			}
		}
	default:
		if !v.IsZero() {
			out = append(out, path)
		}
	}
	return out
}

func cmpString(a, b string) int {
	switch {
	case a < b:
		return -1
	case a > b:
		return 1
	}
	return 0
}

// enforceTable applies every non-credential row to a copy of the spec and
// returns it: gated fields (refuse or bound) need a registered gate, not_sent
// fields are zeroed unless they are never marshalled, and strip rows run their
// stripper. A rule with nothing implementing it refuses; it is never skipped.
func enforceTable(entries entrySource, p LocalPlan) (runner.SandboxSpec, *Refusal) {
	s := p.Spec
	s.ProxyConfig.Policy = s.ProxyConfig.Policy.Clone()
	if r := enforceStruct(entries, p, &s, StructSandboxSpec, "SandboxSpec", reflect.ValueOf(&s).Elem()); r != nil {
		return runner.SandboxSpec{}, r
	}
	if r := enforceStruct(entries, p, &s, StructProxyConfig, "ProxyConfig", reflect.ValueOf(&s.ProxyConfig).Elem()); r != nil {
		return runner.SandboxSpec{}, r
	}
	return s, nil
}

func enforceStruct(entries entrySource, p LocalPlan, s *runner.SandboxSpec, structName, prefix string, v reflect.Value) *Refusal {
	for i := range v.NumField() {
		f := v.Type().Field(i)
		if !f.IsExported() {
			continue
		}
		rows := entries(structName, f.Name)
		rs, key, field := rulesOf(rows), structName+"."+f.Name, v.Field(i)
		if field.IsZero() && !slices.ContainsFunc(rows, func(e Entry) bool { return e.Path != "" }) {
			continue
		}
		if rs.gated {
			gate, ok := gates[key]
			if !ok {
				return refuse(ReasonPlacementCapability, prefix+"."+f.Name, "no local enforcement is implemented for this field")
			}
			if r := gate(p); r != nil {
				return r
			}
		}
		if rs.notSent && f.Tag.Get("json") != "-" {
			field.SetZero()
		}
		if r := applyStrips(rows, key, prefix+"."+f.Name, p, s); r != nil {
			return r
		}
	}
	return nil
}

func applyStrips(rows []Entry, key, path string, p LocalPlan, s *runner.SandboxSpec) *Refusal {
	for _, e := range rows {
		if e.Rule != RuleStrip || e.Class == ClassComposite {
			continue
		}
		k := key
		if e.Path != "" {
			k += "." + e.Path
		}
		fn, ok := strippers[k]
		if !ok {
			return refuse(ReasonPlacementCredential, path, "no local strip is implemented for this field")
		}
		fn(p, s)
	}
	return nil
}
