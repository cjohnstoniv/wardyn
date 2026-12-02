// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package types

import (
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
)

// MaxProviderAliasHosts is the most alias_hosts one provider may list.
const MaxProviderAliasHosts = 8

// aliasHostRe is a DNS name of two or more labels: lower-case letters, digits and inner "-", 63 bytes a label.
var aliasHostRe = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// NormalizeProviderAliasHost trims spaces, lower-cases and drops one trailing dot, the rule every alias host
// gets on write.
func NormalizeProviderAliasHost(h string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(h)), ".")
}

// ValidAliasHost reports whether h is a plain host name: two or more labels, at most 253 bytes, and a last
// label holding a letter. So there is no wildcard, "_", port, scheme, path, IPv4 or IPv6 literal.
func ValidAliasHost(h string) bool {
	if len(h) > 253 || !aliasHostRe.MatchString(h) {
		return false
	}
	last := h[strings.LastIndexByte(h, '.')+1:]
	return strings.ContainsFunc(last, func(r rune) bool { return r >= 'a' && r <= 'z' })
}

// VendorModelHost reports whether h is a model vendor's own host: Anthropic's, api.openai.com, a Bedrock
// host, or an Azure OpenAI or AI services host. A cloud load-balancer name under the same clouds is not one.
// It is separate from the api package's isModelProviderHost on purpose: that one also gates an accept and
// must not widen.
func VendorModelHost(h string) bool {
	h = NormalizeProviderAliasHost(h)
	switch {
	case strings.HasSuffix(h, "anthropic.com"), h == "api.openai.com": // the api package's isModelProviderHost set
		return true
	case strings.HasSuffix(h, ".amazonaws.com") && strings.HasPrefix(h, "bedrock"):
		return true
	}
	return slices.ContainsFunc([]string{".openai.azure.com", ".cognitiveservices.azure.com", ".services.ai.azure.com"},
		func(s string) bool { return strings.HasSuffix(h, s) })
}

// ProviderAliasHostRefusal is why a provider's alias_hosts cannot be stored, or nil. Each name is compared
// in its normal form (NormalizeProviderAliasHost). Only a custom_endpoint lists any, never beside
// gateway_identity.
func ProviderAliasHostRefusal(p ModelProvider) error {
	if len(p.AliasHosts) == 0 {
		return nil
	}
	if p.Kind != ModelProviderCustomEndpoint {
		return fmt.Errorf("alias_hosts applies only to a custom_endpoint provider")
	}
	if len(p.AliasHosts) > MaxProviderAliasHosts {
		return fmt.Errorf("alias_hosts: %d host names, at most %d", len(p.AliasHosts), MaxProviderAliasHosts)
	}
	if p.GatewayIdentity != nil {
		return fmt.Errorf("alias_hosts cannot be combined with gateway_identity: the run identity token goes only to base_url's host")
	}
	base := ""
	if u, err := url.Parse(p.BaseURL); err == nil {
		base = NormalizeProviderAliasHost(u.Hostname())
	}
	seen := make([]string, 0, len(p.AliasHosts))
	for i, raw := range p.AliasHosts {
		h := NormalizeProviderAliasHost(raw)
		switch {
		case !ValidAliasHost(h):
			return fmt.Errorf(`alias_hosts[%d] %q is not a host name: lower-case letters, digits, "-" and "." in two or more labels; no wildcard, IP address, port, scheme or path, since it takes base_url's scheme and port`, i, raw)
		case h == base:
			return fmt.Errorf("alias_hosts[%d] %q is base_url's own host", i, raw)
		case slices.Contains(seen, h):
			return fmt.Errorf("alias_hosts[%d] %q is listed twice", i, raw)
		case VendorModelHost(h):
			return fmt.Errorf("alias_hosts[%d] %q is a model vendor's host, not another name of this gateway", i, raw)
		}
		seen = append(seen, h)
	}
	return nil
}
