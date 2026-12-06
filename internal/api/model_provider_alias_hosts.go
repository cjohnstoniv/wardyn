// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A custom_endpoint provider can list alias_hosts: more host names of base_url's own gateway that get the
// same person's or service grant's credential, on base_url's scheme and port, over TLS, on the same paths.
// The rules are types.ProviderAliasHostRefusal's, and a refusal carries its own reason. The grant's rule
// carries them (providerKeyGrantScope), dispatch allowlists and terminates each name (resolveProviderLane,
// addAliasHosts), and the run's proxy files one credential entry under every name.

// errAuthoredAliasHosts is the audit step of a policy api_key grant that carries alias_hosts, which only a
// model provider's dispatch-authored grant does (createRunGrants' backstop).
var errAuthoredAliasHosts = errors.New("api_key scope sets alias_hosts, which only a model provider's grant carries")

// apiKeyScopeHasAliasHosts reports whether an api_key grant scope lists any alias_hosts: a lenient one-field
// decode, so it answers whatever else the scope carries (the strict decode refuses an alias scope without its
// port and require_tls on its own).
func apiKeyScopeHasAliasHosts(scope json.RawMessage) bool {
	var sc struct {
		AliasHosts []string `json:"alias_hosts"`
	}
	return json.Unmarshal(scope, &sc) == nil && len(sc.AliasHosts) > 0
}

// authoredAPIKeyRule decodes policy grant i's api_key scope for validateEligibleGrantMode, refusing alias_hosts
// first. alias_hosts widens where a credential goes, and the ceiling pairing (composer.grantPairing) does not read
// it: it stays dispatch-authored for a model provider's grant. Making it authorable needs it, and the port, in
// grantPairing first. Asked before the strict decode, so the sentence is the same whatever else the scope sets.
func authoredAPIKeyRule(i int, scope json.RawMessage) (egress.InjectionRule, error) {
	if apiKeyScopeHasAliasHosts(scope) {
		return egress.InjectionRule{}, fmt.Errorf("eligible_grants[%d]: api_key scope sets alias_hosts: Wardyn sets it for a model provider's grant, never authored", i)
	}
	rule, err := apiKeyRuleFromScope(scope)
	if err != nil {
		return egress.InjectionRule{}, fmt.Errorf("eligible_grants[%d]: api_key scope invalid: %w", i, err)
	}
	return rule, nil
}

// skipAuthoredAliasHosts reports whether createRunGrants' grant g is a policy api_key grant carrying alias_hosts,
// auditing the skip. alias_hosts is dispatch-authored for a model provider's grant (authorProviderKeyInjection),
// never a policy's: a stored or unvalidated row carrying it is never written, delivered or injected, whether or
// not it needs approval. Read leniently, so a scope the strict decode refuses is caught too.
func (s *Server) skipAuthoredAliasHosts(ctx context.Context, runID, grantID uuid.UUID, g types.GrantSpec) bool {
	if g.Kind != types.GrantAPIKey || !apiKeyScopeHasAliasHosts(g.Scope) {
		return false
	}
	s.recordAudit(ctx, s.auditEvent(&runID, types.ActorSystem, "wardynd", "run.create",
		grantID.String(), "failure", mustJSON(map[string]any{
			"error": auditStep(ctx, auditStepGrantScope, errAuthoredAliasHosts, slog.String("run_id", runID.String())),
		})))
	return true
}

// normalizeProviderAliasHosts puts each alias host in its normal form; none is nil, as absent.
func normalizeProviderAliasHosts(mp *types.ModelProvider) {
	for i := range mp.AliasHosts {
		mp.AliasHosts[i] = types.NormalizeProviderAliasHost(mp.AliasHosts[i])
	}
	if len(mp.AliasHosts) == 0 {
		mp.AliasHosts = nil
	}
}

// validateProviderAliasHosts refuses alias_hosts that break a rule, with model_provider_alias_host_invalid and
// the field alias_hosts: the types rules, then the spelling every proxy host entry is held to.
func validateProviderAliasHosts(mp types.ModelProvider) error {
	err := types.ProviderAliasHostRefusal(mp)
	if err == nil {
		for i, h := range mp.AliasHosts {
			if cerr := proxy.ValidConfigHost(h); cerr != nil {
				err = fmt.Errorf("alias_hosts[%d] %q: %w", i, h, cerr)
				break
			}
		}
	}
	if err != nil {
		return providerReasonError{reason: reasonModelProviderAliasHostInvalid,
			err: atField("alias_hosts", fmt.Errorf("model_providers: %q: %w", mp.ID, err))}
	}
	return nil
}

// validateProviderAliasHostOverlaps refuses an alias host that is a host another row reaches, disabled rows
// included: its own host, a Bedrock row's runtime and control hosts, or another row's alias. A host carries
// one provider's credential.
func validateProviderAliasHostOverlaps(block *types.ModelProviders) error {
	if block == nil {
		return nil
	}
	for _, mp := range block.Providers {
		for i, a := range mp.AliasHosts {
			for _, o := range block.Providers {
				if o.ID == mp.ID {
					continue
				}
				if slices.ContainsFunc(providerReachedHosts(o), func(h string) bool { return h != "" && hostEqual(h, a) }) {
					return providerReasonError{reason: reasonModelProviderAliasHostInvalid,
						err: atField("alias_hosts", fmt.Errorf("model_providers: %q: alias_hosts[%d] %q is also model provider %q's host; a host carries one provider's credential", mp.ID, i, a, o.ID))}
				}
			}
		}
	}
	return nil
}

// providerReachedHosts is every host a provider row reaches: its own, a Bedrock row's runtime and control
// hosts, and its alias hosts.
func providerReachedHosts(p types.ModelProvider) []string {
	hosts := []string{providerHost(p)}
	if b := providerBedrockSettings(p); p.Kind.IsBedrock() && b.Region != "" {
		hosts = append(hosts, providerBedrockRuntimeHost(p), bedrockControlHost(b.Region))
	}
	return append(hosts, p.AliasHosts...)
}

// aliasHostsAddress is a provider's alias_hosts as one string, sorted, for the address rule: a name changes
// where each person's credential is sent, and their order changes nothing. "" with none.
func aliasHostsAddress(p types.ModelProvider) string {
	return strings.Join(slices.Sorted(slices.Values(p.AliasHosts)), "\n")
}

// aliasHostsAuditCounts maps each provider with alias hosts to how many, never a name; nil when none has any.
func aliasHostsAuditCounts(after types.ModelProviders) map[string]int {
	var out map[string]int
	for _, p := range after.Providers {
		if len(p.AliasHosts) == 0 {
			continue
		}
		if out == nil {
			out = map[string]int{}
		}
		out[p.ID] = len(p.AliasHosts)
	}
	return out
}

// addAliasHosts records each alias host of lane l's provider on base_url's port, for ProxyConfig.MITMHosts: a
// direct call to an alias is HTTPS, which the proxy can add the credential to only inside a connection it
// terminates. The grant's rule binds the credential to TLS on that port on every name. Every other lane adds
// nothing.
func (d *providerDispatch) addAliasHosts(l providerKeyLane) {
	if l.provider.Kind != types.ModelProviderCustomEndpoint || len(l.provider.AliasHosts) == 0 {
		return
	}
	port := providerOriginPort(l.provider)
	if port == 0 {
		return
	}
	if d.aliasOrigins == nil {
		d.aliasOrigins = map[string]string{}
	}
	for _, a := range l.provider.AliasHosts {
		if hp := net.JoinHostPort(a, fmt.Sprint(port)); !slices.Contains(d.prefixMITMHosts, hp) {
			d.prefixMITMHosts = append(d.prefixMITMHosts, hp)
		}
		// The alias's gateway for the proxy's classification, which outlives a withheld grant.
		d.aliasOrigins[a] = net.JoinHostPort(strings.TrimSuffix(strings.ToLower(l.host), "."), fmt.Sprint(port))
	}
}

// aliasOriginsFor is ProxyConfig.AliasOrigins: each alias whose gateway is one of the run's llm_upstreams served
// over https on the same host and port (443 when the URL names none), as the proxy requires; nil, so no key is
// written, when none. An alias whose gateway is not an upstream
// of the run is classified as its gateway is: not a model host.
func aliasOriginsFor(origins, upstreams map[string]string) map[string]string {
	var out map[string]string
	for a, o := range origins {
		host, port, _ := net.SplitHostPort(o)
		want, werr := strconv.Atoi(port)
		if werr != nil || !slices.ContainsFunc(slices.Collect(maps.Values(upstreams)), func(raw string) bool { // the proxy's own test (httpsUpstreamAt)
			u, err := url.Parse(raw)
			if err != nil || u.Scheme != "https" || !hostEqual(u.Hostname(), host) {
				return false
			}
			n, perr := strconv.Atoi(cmp.Or(u.Port(), "443")) // parsed, so ":0443" is 443 as the proxy reads it
			return perr == nil && n == want
		}) {
			continue
		}
		if out == nil {
			out = map[string]string{}
		}
		out[a] = o
	}
	return out
}

// pruneWithheldGatewayInterception drops the interception entries of each gateway rule (one with path prefixes or
// alias hosts, whose entries addPathPrefixMITM and addAliasHosts wrote) that the ceiling or the binding check
// withheld, for every name no kept rule still carries: left behind, an entry would have the proxy terminate TLS
// for a host with no credential to set. Every other entry stays.
func pruneWithheldGatewayInterception(before, after []runner.InjectionGrant, entries []string) []string {
	var gone []string
	for _, in := range before {
		if (len(in.Rule.AliasHosts) > 0 || len(in.Rule.PathPrefixes) > 0) &&
			!slices.ContainsFunc(after, func(k runner.InjectionGrant) bool { return k.GrantID == in.GrantID }) {
			gone = append(gone, in.Rule.Hosts()...)
		}
	}
	if len(gone) == 0 {
		return entries
	}
	named := func(rules []string, h string) bool {
		return slices.ContainsFunc(rules, func(n string) bool { return hostEqual(n, h) })
	}
	return slices.DeleteFunc(entries, func(e string) bool {
		h := interceptionEntryHost(e)
		return named(gone, h) && !slices.ContainsFunc(after, func(k runner.InjectionGrant) bool { return named(k.Rule.Hosts(), h) })
	})
}

// keepModelGatewayInterception puts back, in entries (what pruneWithheldGatewayInterception left), the gateway hosts a
// run held to a model list needs interception for (modelGatewayMITMHosts): a withheld grant takes its alias entries
// and its gateway's with it, and a direct call to the gateway is then refused as an opaque model tunnel, where it
// should be read and checked against the list. Only a model-limited run asks; any other run's entries are as
// pruned. A host already in entries, or already intercepted for an Azure lane (plan.azure), is not added again.
func keepModelGatewayInterception(limited bool, plan dispatchLLMPlan, entries []string) []string {
	if !limited {
		return entries
	}
	return append(entries, modelGatewayMITMHosts(plan.llmUpstreams, plan.localModels, slices.Concat(entries, plan.azure.mitmHosts))...)
}
