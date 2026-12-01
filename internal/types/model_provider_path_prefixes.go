// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package types

import (
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/egress"
)

// MaxProviderPathPrefixes is the most path_prefixes one provider may list.
const MaxProviderPathPrefixes = 8

// NormalizeProviderPathPrefix trims spaces and one trailing slash, the same rule base_url gets on write.
func NormalizeProviderPathPrefix(p string) string {
	return strings.TrimSuffix(strings.TrimSpace(p), "/")
}

// ProviderPathPrefixRefusal is why a provider's path_prefixes cannot be stored, or nil. Each prefix is
// a path only (egress.PathPrefixRefusal), already normalised, listed once, and overlaps neither another
// prefix nor base_url's own path: a prefix inside another, or inside base_url's path, adds nothing, and
// base_url at the host's root would narrow nothing. Only a custom_endpoint lists any.
func ProviderPathPrefixRefusal(p ModelProvider) error {
	if len(p.PathPrefixes) == 0 {
		return nil
	}
	if p.Kind != ModelProviderCustomEndpoint {
		return fmt.Errorf("path_prefixes applies only to a custom_endpoint provider")
	}
	if len(p.PathPrefixes) > MaxProviderPathPrefixes {
		return fmt.Errorf("path_prefixes: %d prefixes, at most %d", len(p.PathPrefixes), MaxProviderPathPrefixes)
	}
	if p.GatewayIdentity != nil {
		return fmt.Errorf("path_prefixes cannot be combined with gateway_identity: the run identity token goes only under base_url, and the proxy refuses a call on that host outside it")
	}
	u, err := url.Parse(p.BaseURL)
	if err != nil {
		return fmt.Errorf("path_prefixes: base_url does not parse")
	}
	if port := u.Port(); port != "" {
		if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
			return fmt.Errorf("path_prefixes: base_url's port %q is not from 1 to 65535, and the credential is bound to it", port)
		}
	}
	base := strings.TrimSuffix(u.Path, "/")
	if base != "" && egress.PathPrefixRefusal(base) != "" {
		return fmt.Errorf("path_prefixes: base_url's path %q cannot anchor them: it %s", base, egress.PathPrefixRefusal(base))
	}
	// The decoded path is checked above; its spelling must be the same bytes, so the path the proxy matches
	// is the one base_url was typed with (an escape such as %2F decodes to a different path).
	if u.RawPath != "" || strings.TrimSuffix(u.EscapedPath(), "/") != base {
		return fmt.Errorf("path_prefixes: base_url's path %q cannot anchor them: it must be spelled without percent escapes", u.EscapedPath())
	}
	for i, pre := range p.PathPrefixes {
		if why := egress.PathPrefixRefusal(pre); why != "" {
			return fmt.Errorf("path_prefixes[%d] %q %s", i, pre, why)
		}
		if pathsOverlap(pre, base) {
			if base == "" {
				return fmt.Errorf("path_prefixes[%d] %q: base_url has no path, so the brokered route already reaches every path on its host; give base_url the API's own path to list others", i, pre)
			}
			return fmt.Errorf("path_prefixes[%d] %q overlaps base_url's path %q", i, pre, base)
		}
		if j := slices.IndexFunc(p.PathPrefixes[:i], func(o string) bool { return pathsOverlap(pre, o) }); j >= 0 {
			if p.PathPrefixes[j] == pre {
				return fmt.Errorf("path_prefixes[%d] %q is listed twice", i, pre)
			}
			return fmt.Errorf("path_prefixes[%d] %q overlaps path_prefixes[%d] %q", i, pre, j, p.PathPrefixes[j])
		}
	}
	return nil
}

// pathsOverlap reports whether one of a and b is the other or lies under it on whole segments; "" is the
// host's root, which every path lies under.
func pathsOverlap(a, b string) bool {
	return egress.UnderPathPrefix(a, b) || egress.UnderPathPrefix(b, a)
}

// CredentialPathPrefixes is the paths a provider's credential rule is narrowed to: base_url's path and
// its path_prefixes. Nil when it lists no prefix, which leaves the rule as it was: every path on the host.
func CredentialPathPrefixes(p ModelProvider) []string {
	if len(p.PathPrefixes) == 0 {
		return nil
	}
	u, err := url.Parse(p.BaseURL)
	if err != nil {
		return nil
	}
	return append([]string{strings.TrimSuffix(u.Path, "/")}, p.PathPrefixes...)
}
