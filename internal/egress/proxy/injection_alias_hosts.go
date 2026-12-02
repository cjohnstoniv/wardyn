// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strings"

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
func (c *Config) validateInjectionAliasHosts() error {
	for _, inj := range c.Injection {
		if len(inj.AliasHosts) == 0 {
			continue
		}
		seen := []string{hostKey(inj.Host)}
		for i, a := range inj.AliasHosts {
			if !types.ValidAliasHost(a) {
				return fmt.Errorf("config: injection rule for %q: alias_hosts[%d] %q is not a host name", inj.Host, i, a)
			}
			if slices.Contains(seen, hostKey(a)) {
				return fmt.Errorf("config: injection rule for %q: alias_hosts[%d] %q is its own host or listed twice", inj.Host, i, a)
			}
			seen = append(seen, hostKey(a))
		}
		switch {
		case !inj.RequireTLS || inj.Port < 1 || inj.Port > 65535:
			return fmt.Errorf("config: injection rule for %q: alias_hosts needs require_tls and a port from 1 to 65535", inj.Host)
		case !c.isLLMGatewayHost(inj.Host):
			return fmt.Errorf("config: injection rule for %q: alias_hosts needs a host that is an llm_upstreams entry's", inj.Host)
		case inj.Placeholder != "" || inj.PinPath != "" || len(inj.PinQuery) > 0 || len(inj.PinRoutes) > 0:
			return fmt.Errorf("config: injection rule for %q: alias_hosts cannot be combined with placeholder, pin_path, pin_query or pin_routes", inj.Host)
		case inj.SecretName == types.ADOEntraAccessTokenSecret || strings.HasPrefix(inj.SecretName, types.CLISecretPrefix):
			return fmt.Errorf("config: injection rule for %q: alias_hosts cannot carry an Azure DevOps or CLI sign-in", inj.Host)
		}
	}
	return nil
}

// compileAliasOrigins maps each alias host (hostKey) to its rule's host and port. Nil when no rule has any.
func compileAliasOrigins(rules []InjectionConfig) map[string]aliasOrigin {
	var out map[string]aliasOrigin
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
		out = append(out, regexp.MustCompile(`\b`+regexp.QuoteMeta(a)+`\b(:\d{1,5})?`))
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
