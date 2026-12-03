// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A custom_endpoint provider can list path_prefixes: more paths on base_url's own scheme, host and port
// that get the same person's credential, for a gateway serving a second API family under one token. The
// rules are types.ProviderPathPrefixRefusal's; a refusal carries its own reason so a client can tell it
// from the rest of the block's checks. The prefixes add no host: the run's allowlist already holds
// base_url's host for the provider's grant (resolveProviderLane's unionAllowedDomains).

// providerReasonError is a write refusal from validateModelProviders that names its own reason in place
// of site_config_invalid.
type providerReasonError struct {
	reason string
	err    error
}

func (e providerReasonError) Error() string { return e.err.Error() }
func (e providerReasonError) Unwrap() error { return e.err }

// providerRefusalReason is the reason a validateModelProviders error names, or fallback.
func providerRefusalReason(err error, fallback string) string {
	var re providerReasonError
	if errors.As(err, &re) {
		return re.reason
	}
	return fallback
}

// normalizeProviderPathPrefixes trims each prefix the way base_url is trimmed; none is nil, as absent.
func normalizeProviderPathPrefixes(mp *types.ModelProvider) {
	for i := range mp.PathPrefixes {
		mp.PathPrefixes[i] = types.NormalizeProviderPathPrefix(mp.PathPrefixes[i])
	}
	if len(mp.PathPrefixes) == 0 {
		mp.PathPrefixes = nil
	}
}

// validateProviderPathPrefixes refuses path_prefixes that break a rule, and on a row that lists them a
// harness path whose brokered path could never carry the credential (types.BrokeredHarnessPathRefusal),
// with model_provider_path_prefix_invalid and the field each names.
func validateProviderPathPrefixes(mp types.ModelProvider) error {
	if err := types.ProviderPathPrefixRefusal(mp); err != nil {
		return providerReasonError{reason: reasonModelProviderPathPrefixInvalid,
			err: atField("path_prefixes", fmt.Errorf("model_providers: %q: %w", mp.ID, err))}
	}
	for _, h := range mp.Harnesses {
		if err := types.BrokeredHarnessPathRefusal(mp, h.Path); err != nil {
			return providerReasonError{reason: reasonModelProviderPathPrefixInvalid,
				err: atField("harnesses."+h.Harness+".path", fmt.Errorf("model_providers: %q: harness %q: %w", mp.ID, h.Harness, err))}
		}
	}
	return nil
}

// pathPrefixesAddress is a provider's path_prefixes as one string, sorted, for the address rule: a prefix
// changes where each person's credential is sent, and their order changes nothing. "" with none.
func pathPrefixesAddress(p types.ModelProvider) string {
	return strings.Join(slices.Sorted(slices.Values(p.PathPrefixes)), "\n")
}

// providerOriginPort is base_url's effective port, the one port a rule with path_prefixes is bound to
// (egress.InjectionRule.Port): the same host:port the run's proxy terminates TLS for (addPathPrefixMITM).
// 0 for a base_url with none, which the write path never stores.
func providerOriginPort(p types.ModelProvider) int {
	_, port, err := net.SplitHostPort(gatewayHostPort(p.BaseURL))
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(port)
	return n
}

// providerKeyScopeHolds reports whether a key grant's scope still matches the live row. The proxy keeps the
// rule and the extra headers dispatch gave the run for the whole run, while a person's key can be saved again
// after an edit purged it, so a resolve must not hand a new key to an old scope. Every custom_endpoint grant
// carries the row's providerKeyScopeDigest from dispatch (providerKeyGrantScope), and holds only while the live
// row's is the same: a prefix or alias host removed or added, base_url's scheme, host, port or path moved, or an extra header
// added (the first included), edited or removed (the last included) refuses it, since a gateway may route on
// one. Nothing else moves it, so a harness added or a model changed leaves a running run's credential as it
// is; which edits purge the stored keys is providerAddressChanged's, unchanged. A grant without one is another
// kind's, or a custom_endpoint grant dispatched before this check: it holds only while the live row lists no
// prefix or alias host, the rule such grants always had, so an upgrade stops no running run.
func providerKeyScopeHolds(rec providerGrantSnapshot, p types.ModelProvider) bool {
	if rec.ScopeDigest == "" {
		return len(p.PathPrefixes) == 0 && len(p.AliasHosts) == 0
	}
	return rec.ScopeDigest == providerKeyScopeDigest(p)
}

// providerKeyScopeDigest digests where a custom_endpoint key grant sends the credential: base_url (its
// scheme, host, port and path), the prefixes, sorted, and the extra headers in providerAddressChanged's form
// (extraHeadersAddress), which the run's proxy sends beside it and a gateway may route on. Empty lists digest
// as empty strings, so a row with neither still has a digest and its first header or prefix moves it. ""
// (no digest) for every other kind, which lists neither. The alias hosts, sorted, are appended only on a row
// that lists any.
func providerKeyScopeDigest(p types.ModelProvider) string {
	if p.Kind != types.ModelProviderCustomEndpoint {
		return ""
	}
	parts := []string{p.BaseURL, pathPrefixesAddress(p), extraHeadersAddress(p)}
	if len(p.AliasHosts) > 0 { // appended only with alias hosts, so no alias-free row's digest moves
		parts = append(parts, aliasHostsAddress(p))
	}
	sum := sha256.Sum256(mustJSON(parts))
	return hex.EncodeToString(sum[:])
}

// addPathPrefixMITM records the gateway of lane l when its provider lists path_prefixes, for
// ProxyConfig.MITMHosts: a direct call to a prefix is HTTPS to that host, which the proxy can add the
// credential to only inside a connection it terminates. The injection rule's path_prefixes
// (providerKeyGrantScope) keep the credential to base_url's path and the prefixes there; every other
// path on the host is forwarded without it. Every other lane adds nothing.
func (d *providerDispatch) addPathPrefixMITM(l providerKeyLane) {
	if l.provider.Kind != types.ModelProviderCustomEndpoint || len(l.provider.PathPrefixes) == 0 {
		return
	}
	// Spelled as the grant's host is (gatewayHost), so a laptop plan keeps it beside its injection; once per
	// host, though two harnesses share the provider.
	if hp := gatewayHostPort(l.provider.BaseURL); hp != "" && !slices.Contains(d.prefixMITMHosts, hp) {
		d.prefixMITMHosts = append(d.prefixMITMHosts, hp)
	}
}
