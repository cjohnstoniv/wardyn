// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"cmp"
	"fmt"
	"maps"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/armscope"
	"github.com/cjohnstoniv/wardyn/internal/ghscope"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// aliasOrigin is the endpoint an alias host is another name of: its rule's host (a provider's base_url host)
// and its rule's port. The port is set on every alias rule (validateInjectionAliasHosts).
type aliasOrigin struct {
	host string
	port int
}

// injectionHosts is every name an injection rule's credential goes to: its host, then its alias hosts. Every
// host collision check iterates it, so an alias meets the same one-credential-per-host refusals as its host.
func injectionHosts(inj InjectionConfig) []string { return inj.Hosts() }

// validateInjectionAliasHosts holds each injection rule's alias_hosts to the rules a model provider's grant
// meets at dispatch: plain host names, distinct from the rule's host and each other, on a TLS-bound rule with
// a port, whose host is a configured gateway's, and never on a pinned, placeholder, Azure DevOps or CLI rule.
// AliasOrigins is held to the same names (validateAliasOrigins), and no alias is a gateway's own host.
func (c *Config) validateInjectionAliasHosts() error {
	if err := c.validateAliasOrigins(); err != nil {
		return err
	}
	for _, inj := range c.Injection {
		if len(inj.AliasHosts) == 0 {
			continue
		}
		if c.hasGatewayRouteAt(inj.Host, inj.Port) {
			return fmt.Errorf("config: injection rule for %q: alias_hosts cannot be combined with a gateway_identity route on the rule's host and port: the run identity token goes only to that host", inj.Host)
		}
		if len(inj.AliasHosts) > types.MaxProviderAliasHosts {
			return fmt.Errorf("config: injection rule for %q: alias_hosts: %d host names, at most %d", inj.Host, len(inj.AliasHosts), types.MaxProviderAliasHosts)
		}
		seen := []string{hostKey(inj.Host)}
		for i, a := range inj.AliasHosts {
			if !types.ValidAliasHost(a) {
				return fmt.Errorf("config: injection rule for %q: alias_hosts[%d] %q is not a host name", inj.Host, i, a)
			}
			if slices.Contains(seen, hostKey(a)) {
				return fmt.Errorf("config: injection rule for %q: alias_hosts[%d] %q is its own host or listed twice", inj.Host, i, a)
			}
			if c.isLLMGatewayHost(a) || types.VendorModelHost(hostKey(a)) {
				return fmt.Errorf("config: injection rule for %q: alias_hosts[%d] %q is an llm_upstreams or model vendor's host; a gateway's own host is no other gateway's alias", inj.Host, i, a)
			}
			if c.hasGatewayRouteAt(a, inj.Port) {
				return fmt.Errorf("config: injection rule for %q: alias_hosts[%d] %q has a gateway_identity route on its own host and port %d: the run identity token goes only to that route's host", inj.Host, i, a, inj.Port)
			}
			if o, ok := c.AliasOrigins[hostKey(a)]; ok && o != net.JoinHostPort(hostKey(inj.Host), strconv.Itoa(inj.Port)) {
				return fmt.Errorf("config: injection rule for %q: alias_hosts[%d] %q has alias_origins %q, not this rule's host and port", inj.Host, i, a, o)
			}
			seen = append(seen, hostKey(a))
		}
		switch {
		case !inj.RequireTLS || inj.Port < 1 || inj.Port > 65535:
			return fmt.Errorf("config: injection rule for %q: alias_hosts needs require_tls and a port from 1 to 65535", inj.Host)
		case !c.httpsUpstreamAt(inj.Host, inj.Port):
			return fmt.Errorf("config: injection rule for %q: alias_hosts needs an https llm_upstreams entry on the rule's host and port %d", inj.Host, inj.Port)
		case inj.Placeholder != "" || inj.PinPath != "" || len(inj.PinQuery) > 0 || len(inj.PinRoutes) > 0:
			return fmt.Errorf("config: injection rule for %q: alias_hosts cannot be combined with placeholder, pin_path, pin_query or pin_routes", inj.Host)
		case inj.SecretName == types.ADOEntraAccessTokenSecret || strings.HasPrefix(inj.SecretName, types.CLISecretPrefix):
			return fmt.Errorf("config: injection rule for %q: alias_hosts cannot carry an Azure DevOps or CLI sign-in", inj.Host)
		}
	}
	return nil
}

// hasGatewayRouteAt reports whether a gateway_identity route is on host and port. The proxy matches a route on
// the request's raw host (gatewayRouteFor), so an alias of that host would carry its credential with no
// identity token and no off-route refusal.
func (c *Config) hasGatewayRouteAt(host string, port int) bool {
	return slices.ContainsFunc(c.GatewayIdentity, func(rt GatewayIdentityRoute) bool {
		return hostKey(rt.Host) == hostKey(host) && rt.Port == port
	})
}

// validateAliasOrigins holds each alias_origins entry to an alias rule's names: a plain host name, keyed in its
// normal form, that is no gateway's own host, mapped to host:port of an llm_upstreams host on a port from 1 to
// 65535.
func (c *Config) validateAliasOrigins() error {
	perOrigin := map[string]int{}
	for _, a := range slices.Sorted(maps.Keys(c.AliasOrigins)) {
		o := c.AliasOrigins[a]
		host, port, err := net.SplitHostPort(o)
		n, perr := strconv.Atoi(port)
		switch {
		case !types.ValidAliasHost(a) || a != hostKey(a):
			return fmt.Errorf("config: alias_origins: %q is not a host name in its normal form", a)
		case c.isLLMGatewayHost(a) || types.VendorModelHost(a):
			return fmt.Errorf("config: alias_origins: %q is an llm_upstreams or model vendor's host; a gateway's own host is no other gateway's alias", a)
		case err != nil || perr != nil || n < 1 || n > 65535 || host != hostKey(host):
			return fmt.Errorf("config: alias_origins: %q maps to %q, not host:port with a port from 1 to 65535", a, o)
		case !c.httpsUpstreamAt(host, n):
			return fmt.Errorf("config: alias_origins: %q maps to %q, which is no https llm_upstreams entry's host and port", a, o)
		case c.hasGatewayRouteAt(a, n):
			return fmt.Errorf("config: alias_origins: %q has a gateway_identity route on its own host and port %d: the run identity token goes only to that route's host", a, n)
		case c.hasGatewayRouteAt(host, n):
			return fmt.Errorf("config: alias_origins: %q maps to %q, which has a gateway_identity route: the run identity token goes only to that host", a, o)
		}
		// Counted by the parsed endpoint, so no spelling of the same port (":0443") opens a second count.
		endpoint := net.JoinHostPort(host, strconv.Itoa(n))
		if perOrigin[endpoint]++; perOrigin[endpoint] > types.MaxProviderAliasHosts {
			return fmt.Errorf("config: alias_origins: more than %d host names map to %q", types.MaxProviderAliasHosts, endpoint)
		}
	}
	return c.validateAliasOriginOwners()
}

// validateAliasOriginOwners refuses an alias_origins name that another credential, door or gate owns. An entry
// kept after its grant was withheld has no rule left for the per-rule checks (the doors', the gates' and the
// injector's one entry per name) to walk, yet its name still joins provider classification, routing-header
// stripping and the endpoint's extra headers. Every entry is checked; a declared alias meets the same owners.
func (c *Config) validateAliasOriginOwners() error {
	owners := c.aliasNameOwners()
	for _, a := range slices.Sorted(maps.Keys(c.AliasOrigins)) {
		if who, ok := owners[a]; ok {
			return fmt.Errorf("config: alias_origins: %q is %s; a host carries one credential", a, who)
		}
	}
	return nil
}

// aliasNameOwners maps each host another credential, door or gate in the config owns to who owns it: each
// injection rule's own host, the GitHub CLI, Azure CLI and kubectl doors' hosts, the hosts and gateways
// aws_sigv4 re-signs for, each MCP server's host, each Azure gate host, each pat_grants host (keyed by host), the
// Azure DevOps grant's hosts, each via_org route's host, and github.com for a run with git_grants (keyed by repo).
// A resident mint's host is left out: it is an SSH signing destination, not an HTTPS one.
func (c *Config) aliasNameOwners() map[string]string {
	out := map[string]string{}
	add := func(h, who string) {
		if k := hostKey(h); k != "" && out[k] == "" {
			out[k] = who
		}
	}
	for i, inj := range c.Injection {
		add(inj.Host, fmt.Sprintf("injection[%d]'s host", i))
	}
	if c.GitHubAPI != nil {
		add(ghscope.APIHost, "the GitHub CLI door's host")
	}
	if c.AzureARM != nil || c.ADOGrant.CLITenant() != "" {
		add(AzureLoginHost, "the Azure CLI sign-in host")
	}
	if c.AzureARM != nil {
		add(armscope.Host, "the Azure CLI door's host")
	}
	if g := c.KubeAPI; g != nil {
		add(g.Host, "the kubectl door's host")
	}
	if g := c.AWSSigV4; g != nil {
		for _, h := range g.Hosts {
			add(h, "a host aws_sigv4 re-signs for")
		}
		for _, gw := range g.Gateways {
			add(gw.Host, "an aws_sigv4 gateway")
		}
	}
	for i, s := range c.MCPServers {
		if d, err := types.MCPURLDestination(s.URL); err == nil && s.Relay == nil {
			add(d.Host, fmt.Sprintf("mcp_servers[%d]'s host", i))
		}
	}
	for i, g := range c.AzureGates {
		add(g.Host, fmt.Sprintf("azure_gates[%d]'s host", i))
	}
	for _, h := range slices.Sorted(maps.Keys(c.PATGrants)) {
		add(h, "a pat_grants host")
	}
	if c.ADOGrant != nil {
		for _, h := range c.ADOGrant.Hosts {
			add(h, "an Azure DevOps grant's host")
		}
	}
	for i, r := range c.ViaOrgRoutes {
		add(r.Host, fmt.Sprintf("via_org_routes[%d]'s host", i))
	}
	if len(c.GitGrants) > 0 { // keyed by repository: the broker's one destination is github.com
		add(githubHost, "the git broker's host")
	}
	return out
}

// httpsUpstreamAt reports whether some llm_upstreams entry is https on host at port (443 when the URL names
// none): the one endpoint an alias rule's credential may be bound to, since the rule rides TLS on that port.
func (c *Config) httpsUpstreamAt(host string, port int) bool {
	want := hostKey(host)
	for _, raw := range c.LLMUpstreams {
		u, err := url.Parse(raw)
		if err != nil || u.Scheme != "https" || !sameHostIP(hostKey(u.Hostname()), want) {
			continue
		}
		if p, perr := strconv.Atoi(cmp.Or(u.Port(), "443")); perr == nil && p == port {
			return true
		}
	}
	return false
}

// compileAliasOrigins maps each alias host (hostKey) to its origin's host and port: each injection rule's alias
// hosts to the rule's host and port, then each alias_origins entry (validated to agree with a rule that lists
// the same name). Nil when there are none.
func compileAliasOrigins(rules []InjectionConfig, origins map[string]string) map[string]aliasOrigin {
	var out map[string]aliasOrigin
	for a, o := range origins {
		host, port, _ := net.SplitHostPort(o)
		n, _ := strconv.Atoi(port)
		if out == nil {
			out = make(map[string]aliasOrigin)
		}
		out[hostKey(a)] = aliasOrigin{host: hostKey(host), port: n}
	}
	for _, r := range rules {
		for _, a := range r.AliasHosts {
			if out == nil {
				out = make(map[string]aliasOrigin)
			}
			out[hostKey(a)] = aliasOrigin{host: hostKey(r.Host), port: r.Port}
		}
	}
	return out
}

// aliasPatterns matches each alias host, with any port, word-bounded as gatewayPatterns matches a gateway's
// host name: an alias is topology the sandbox never sees.
func aliasPatterns(origins map[string]aliasOrigin) []*regexp.Regexp {
	out := make([]*regexp.Regexp, 0, len(origins))
	for _, a := range slices.Sorted(maps.Keys(origins)) {
		// Any case, and an absolute name's trailing dot: DNS and TLS errors spell the name as they met it.
		out = append(out, regexp.MustCompile(`(?i)\b`+regexp.QuoteMeta(a)+`\b\.?(:\d{1,5})?`))
	}
	return out
}

// originHost is the provider's base_url host an alias host is a name of (Config.Injection[].AliasHosts), or
// host itself. Everything that asks "is this a provider's gateway, and how is it shown" asks about the origin;
// the dial vet (llmRouteTarget) never does, so an alias takes the ordinary egress vet.
func (p *Proxy) originHost(host string) string {
	if o, ok := p.aliasOrigin[hostKey(host)]; ok {
		return o.host
	}
	return host
}

// providerOrigin reports whether host is a configured gateway's host or one of its alias hosts: the upstream
// leg's test for the gateway header strip and the provider's extra headers.
func (p *Proxy) providerOrigin(host string) bool {
	_, ok := p.gatewayVendorOf(p.originHost(host))
	return ok
}

// providerAddr is the provider-address key of host:port, through the origin.
func (p *Proxy) providerAddr(host string, port int) string {
	return localModelKey(p.originHost(host), port)
}

// isAliasHost reports whether host is an alias host of some injection rule.
func (p *Proxy) isAliasHost(host string) bool {
	_, ok := p.aliasOrigin[hostKey(host)]
	return ok
}

// sandboxHost is host as an answer to the sandbox shows it: redactedEndpoint for an alias host, else host.
// The decision log keeps the real host.
func (p *Proxy) sandboxHost(host string) string {
	if p.isAliasHost(host) {
		return redactedEndpoint
	}
	return host
}

// extraHeadersTarget reports whether host:port over tls is one configured gateway endpoint's own leg.
// For base_url's host: some llmUpstreams entry has host as its host, port as its port, and https exactly
// when tls. For an alias host: tls, port equal to the alias's own rule port (aliasOrigin.port), and an
// llmUpstreams entry at exactly the origin host, that port, and https. Another upstream on the same host
// at another port never qualifies an alias it does not own.
func (p *Proxy) extraHeadersTarget(host string, port int, tls bool) bool {
	if o, ok := p.aliasOrigin[hostKey(host)]; ok {
		return tls && port == o.port && p.upstreamEndpoint(o.host, o.port, true)
	}
	return p.upstreamEndpoint(host, port, tls)
}

// upstreamEndpoint reports whether some llmUpstreams entry is exactly host, port and (https == tls).
func (p *Proxy) upstreamEndpoint(host string, port int, tls bool) bool {
	h := strings.TrimSuffix(strings.ToLower(host), ".")
	for _, u := range p.llmUpstreams {
		if sameHostIP(u.host, h) && u.port == port && u.tls == tls {
			return true
		}
	}
	return false
}
