// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"fmt"

	"github.com/cjohnstoniv/wardyn/internal/egress"
)

// validateInjectionPathPrefixes holds each injection rule's path_prefixes to egress.PathPrefixRefusal at
// load, so a malformed prefix fails the run's config rather than narrowing the credential to a path no
// request can spell. A rule's prefixes narrow its credential (egress.InjectionRule.AllowsInjection);
// they never add a host, which still passes the allowlist on its own.
func (c *Config) validateInjectionPathPrefixes() error {
	for _, inj := range c.Injection {
		for i, p := range inj.PathPrefixes {
			if why := egress.PathPrefixRefusal(p); why != "" {
				return fmt.Errorf("config: injection rule for %q: path_prefixes[%d] %q %s", inj.Host, i, p, why)
			}
		}
		// A port binds a rule with path prefixes or alias hosts (validateInjectionAliasHosts); on any other it is refused.
		if (inj.Port != 0 || len(inj.PathPrefixes) > 0) && ((len(inj.PathPrefixes) == 0 && len(inj.AliasHosts) == 0) || inj.Port < 1 || inj.Port > 65535) {
			return fmt.Errorf("config: injection rule for %q: port %d: path_prefixes or alias_hosts, and a port from 1 to 65535, go together", inj.Host, inj.Port)
		}
	}
	return nil
}
