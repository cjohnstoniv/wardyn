// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/egressreason"
)

// egressReasonPatternsFromEnv reads WARDYN_EGRESS_REASON_PATTERNS, the deployment's hosts beside the built-in list
// whose governance allowlist entries need a written reason. An invalid value refuses to boot, naming the entry.
func egressReasonPatternsFromEnv(v string) ([]string, error) {
	patterns, err := egressreason.ParsePatterns(v)
	if err != nil {
		return nil, fmt.Errorf("invalid WARDYN_EGRESS_REASON_PATTERNS: %w", err)
	}
	return patterns, nil
}

// exitOnBadPortRule refuses to boot on a WARDYN_EGRESS_PORT_RULE the proxy
// would refuse, rather than start every container run's sidecar on a value
// it cannot load.
func exitOnBadPortRule(f *bootFlags) {
	if v := *f.egressPortRule; v == "" || !proxy.ValidPortRule(v) {
		fmt.Fprintf(flag.CommandLine.Output(), "invalid WARDYN_EGRESS_PORT_RULE=%q: want off, dry_run or on\n", v)
		os.Exit(2)
	}
}

// egressPortRule is the run proxy's port_rule for a validated knob: off is
// the key left out, so a proxy image older than the rule still loads the
// config.
func egressPortRule(v string) string {
	if v == proxy.PortRuleOff {
		return ""
	}
	return v
}

// modelUsageOffFromEnv reads WARDYN_MODEL_USAGE. Counting model tokens is on by default (unset, empty or
// "on"); "off" is the admin's opt-out. Any other value refuses to boot, so a typo never counts when the
// admin meant off. Run proxies get the same variable through runner.ProxySidecarEnvKnobs.
func modelUsageOffFromEnv(v string) bool {
	switch v {
	case "", "on":
		return false
	case "off":
		return true
	}
	fmt.Fprintf(flag.CommandLine.Output(), "invalid WARDYN_MODEL_USAGE=%q: want on or off\n", v)
	os.Exit(2)
	return false
}
