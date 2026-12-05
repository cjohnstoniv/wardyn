// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"context"
	"maps"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/egress/domainmatch"
)

// mitmSet is what decides whether a CONNECT is TLS-terminated: whether the proxy has a CA, whether
// the built-in LLM hosts are intended for MITM, the compiled host and port tables, the hosts a
// via_org route covers, and the hosts the policy's host rule sets name.
type mitmSet struct {
	ca     bool
	llm    bool
	hosts  map[string]bool
	ports  map[string]int
	viaOrg map[string]bool
	rules  map[string]bool
	// azureLoginOnly: the door is the Entra half its key admits (loginDoorAdmits)
	azureLoginOnly bool
}

// mitmSetOf compiles the set the proxy built from this config: the tables newProxy builds
// (buildMITMTables), the via_org hosts, and each host a host rule set names, as Policy.namesRuleHost
// reads them. A host only a sealed outer set names has no interception entry, so it is any port.
func (c *Config) mitmSetOf() mitmSet {
	t := buildMITMTables(c.MITMHosts, canonicalPATGrants(c.PATGrants), c.GitHubAPI, c.AzureARM, c.ADOGrant.CLITenant(), c.AWSSigV4, c.KubeAPI)
	viaOrg := make(map[string]bool, len(c.ViaOrgRoutes))
	for _, r := range c.ViaOrgRoutes {
		viaOrg[hostKey(r.Host)] = true
	}
	rules := map[string]bool{}
	for _, s := range c.Policy.HostRules {
		for _, r := range s.Rules {
			rules[r.Host] = true
		}
	}
	return mitmSet{ca: c.MITMCACertPEM != "" && c.MITMCAKeyPEM != "", llm: c.MITMLLM, hosts: t.hosts, ports: t.ports, viaOrg: viaOrg, rules: rules, azureLoginOnly: t.arm != nil && !t.arm.resourceManager}
}

func (m mitmSet) portAllowed(host string, port int) bool {
	cport := m.ports[hostKey(host)]
	return cport == 0 || cport == port
}

// terminates is the rule of the three places the proxy terminates TLS: a via_org host on any port
// (serveViaOrg), and handleConnect's two branches, each needing the port the entry names: a
// compiled host (a built-in LLM name is not one there) or a host rule host, or a built-in LLM host
// with MITMLLM on. All need a CA.
func (m mitmSet) terminates(host string, port int) bool {
	h := hostKey(host)
	if !m.ca {
		return false
	}
	if m.viaOrg[h] {
		return true
	}
	if !m.portAllowed(h, port) {
		return false
	}
	return m.terminatesHost(h)
}

// terminatesHost is terminates without the port: whether the host is terminated on the port its
// entry names (any port when the entry names none).
func (m mitmSet) terminatesHost(h string) bool {
	if m.rules[h] {
		return true // handleConnect opens a rule host before its LLM branch
	}
	if h == anthropicHost || h == openaiHost {
		return m.llm
	}
	return m.hosts[h]
}

// terminatesAnyPort reports whether the proxy terminates h on at least one port.
func (m mitmSet) terminatesAnyPort(h string) bool {
	return m.ca && (m.viaOrg[h] || m.terminatesHost(h))
}

// terminatedHost is one host the proxy terminates, and the one port it is scoped to (0: any port).
type terminatedHost struct {
	host string
	port int
}

// String is the host as TerminatedHosts lists it: host, or host:port with an IPv6 literal bracketed.
func (t terminatedHost) String() string {
	if t.port == 0 {
		return t.host
	}
	return net.JoinHostPort(t.host, strconv.Itoa(t.port))
}

// terminated lists every host the proxy terminates, on any port or scoped to one, in String order.
func (m mitmSet) terminated() []terminatedHost {
	if !m.ca {
		return nil
	}
	var out []terminatedHost
	add := func(h string) {
		if m.viaOrg[h] {
			out = append(out, terminatedHost{host: h})
			return
		}
		out = append(out, terminatedHost{host: h, port: m.ports[h]})
	}
	for h := range m.viaOrg {
		add(h)
	}
	for h := range m.hosts {
		if m.terminatesHost(h) {
			add(h)
		}
	}
	for h := range m.rules {
		add(h)
	}
	for _, h := range []string{anthropicHost, openaiHost} {
		if m.llm {
			add(h)
		}
	}
	slices.SortFunc(out, func(a, b terminatedHost) int { return strings.Compare(a.String(), b.String()) })
	return slices.Compact(out)
}

// TerminatesTLS reports whether a run with this config has its proxy open a CONNECT to host:port
// (terminate its TLS) rather than tunnel it unread. It is the decision of the three places the proxy
// terminates (handleConnect's corp or rule host and built-in LLM host branches, and a via_org route) over the
// tables newProxy compiles, pinned against them by TestTerminatesTLSMatchesHandleConnect.
func (c *Config) TerminatesTLS(host string, port int) bool {
	return c.mitmSetOf().terminates(host, port)
}

// TerminatedHosts lists every host a run with this config has its proxy terminate, sorted: host when it
// is terminated on any port (a via_org host, a compiled host with no port, or a rule host only a sealed
// outer set names), host:port when
// a compiled host is scoped to one ([host]:port for an IPv6 literal). It is empty without a CA.
func (c *Config) TerminatedHosts() []string {
	out := []string{}
	for _, t := range c.mitmSetOf().terminated() {
		out = append(out, t.String())
	}
	return out
}

// TerminatedOutside lists, in TerminatedHosts order, the hosts the run's proxy would open on a port no
// allowed_domains entry names for them: a via_org host (ServeHTTP routes it before any policy decision), the Entra host of an Azure DevOps grant's CLI sign-in where the proxy's own decision admits it by key (loginDoorAdmits),
// or a terminated host the proxy's own CONNECT decision (gateConnect) does not refuse there, so one it
// admits or holds for first-use approval and opens once approved. A host the proxy refuses on every such
// port (a denied host, a host the allowlist lacks when it asks nobody, a port the port rule closes) is not
// listed. An entry names a host on its own port, or on every port when it has none; a wildcard entry
// names the hosts it matches. A host terminated on any port is checked on outsideProbePorts.
func (c *Config) TerminatedOutside(allowed []string) []string {
	m := c.mitmSetOf()
	pol := CompilePolicy(c.Policy)
	gate := builtinEvaluator{p: pol}
	portRule := effectivePortRule(c.VM, c.PortRule)
	canAsk := pol.FirstUseMode().RaisesApproval()
	out := []string{}
	for _, t := range m.terminated() {
		host, ports := t.host, c.outsideProbePorts()
		if t.port != 0 {
			ports = []int{t.port}
		}
		if slices.ContainsFunc(ports, func(port int) bool {
			if entryNames(allowed, host, port) {
				return false
			}
			req := egress.Request{Host: host, Port: port, Method: http.MethodConnect}
			cg := gateConnect(context.Background(), req, gate, pol, portRule)
			return m.viaOrg[host] || loginDoorAdmits(m.azureLoginOnly, req, cg) || cg.outcome(canAsk) != connectRefuse
		}) {
			out = append(out, t.String())
		}
	}
	return out
}

// entryNames reports whether an allowed_domains entry names host on port: an exact entry for host or a
// wildcard matching it, with no port or with that port.
func entryNames(allowed []string, host string, port int) bool {
	return slices.ContainsFunc(allowed, func(entry string) bool {
		exact, wild, eport := domainmatch.Classify(entry)
		return (exact == host || wild != "" && domainmatch.MatchWild(host, []string{wild})) && (eport == 0 || eport == port)
	})
}

// outsideProbePorts is every port on which the CONNECT decision for a host can differ: 80, 443, each port
// an allowed_domains or denied_domains entry names, and one port none names, which stands for all the
// others (the policy and the port rule decide them alike).
func (c *Config) outsideProbePorts() []int {
	named := map[int]bool{80: true, 443: true}
	for _, d := range slices.Concat(c.Policy.AllowedDomains, c.Policy.DeniedDomains) {
		if _, _, p := domainmatch.Classify(d); p > 0 {
			named[p] = true
		}
	}
	other := 1
	for named[other] {
		other++
	}
	named[other] = true
	return slices.Sorted(maps.Keys(named))
}

// InspectsEntry reports whether one allowed_domains entry is Inspected: the proxy terminates the
// host it names (a bare entry names every port, so any port the proxy terminates it on counts), or, for
// a wildcard, terminates any host under it.
func (c *Config) InspectsEntry(entry string) bool {
	m := c.mitmSetOf()
	exact, wild, port := domainmatch.Classify(entry)
	if wild == "" {
		if port == 0 {
			return m.terminatesAnyPort(hostKey(exact))
		}
		return m.terminates(exact, port)
	}
	candidates := make([]string, 0, len(m.hosts)+len(m.viaOrg)+2)
	for h := range m.hosts {
		candidates = append(candidates, h)
	}
	for h := range m.viaOrg {
		candidates = append(candidates, h)
	}
	for h := range m.rules {
		candidates = append(candidates, h)
	}
	candidates = append(candidates, anthropicHost, openaiHost)
	for _, h := range candidates {
		if !domainmatch.MatchWild(h, []string{wild}) {
			continue
		}
		// A bare wildcard allows every port, so any port the proxy terminates the host on is inside it.
		if port == 0 && m.terminatesAnyPort(h) || port != 0 && m.terminates(h, port) {
			return true
		}
	}
	return false
}

// InspectedSubset says how much of an Inspected allowed_domains entry the proxy opens. partial is true when
// some destination the entry allows is tunneled unread: a wildcard, which allows hosts the proxy does not
// open beside the ones it does, and a host with no port that the proxy opens on one port only. subset is
// then the destinations that are opened, as TerminatedHosts lists them, sorted. An entry that is not
// Inspected, or whose every destination is opened (a host and port named, a host opened on any port),
// is not partial and has no subset.
func (c *Config) InspectedSubset(entry string) (subset []string, partial bool) {
	m := c.mitmSetOf()
	exact, wild, port := domainmatch.Classify(entry)
	if wild == "" {
		h := hostKey(exact)
		if port != 0 || !m.terminatesAnyPort(h) || m.viaOrg[h] || m.ports[h] == 0 {
			return nil, false
		}
		return []string{terminatedHost{host: h, port: m.ports[h]}.String()}, true
	}
	for _, t := range m.terminated() {
		if !domainmatch.MatchWild(t.host, []string{wild}) {
			continue
		}
		if port != 0 && !m.terminates(t.host, port) {
			continue
		}
		subset = append(subset, t.String())
	}
	if len(subset) == 0 {
		return nil, false
	}
	return subset, true
}
