// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
)

// The previous-release proxy loads a config only while port_rule is absent
// (internal/api proxy_config_skew_test.go), so off must be sent as no key.
func TestEgressPortRuleOffIsNoKey(t *testing.T) {
	if got := egressPortRule(proxy.PortRuleOff); got != "" {
		t.Fatalf("egressPortRule(off) = %q, want no key", got)
	}
	if got := egressPortRule(proxy.PortRuleOn); got != proxy.PortRuleOn {
		t.Fatalf("egressPortRule(on) = %q", got)
	}
}

// WARDYN_EGRESS_REASON_PATTERNS: an invalid entry and a ported one refuse to boot, naming the variable and the
// entry; an empty value is no patterns (CHECK j). The old boot reads no such variable and starts.
func TestEgressReasonPatternsFromEnv(t *testing.T) {
	for _, bad := range []string{"*.ex*ample.com", "files.example:443"} {
		_, err := egressReasonPatternsFromEnv(bad)
		if err == nil || !strings.Contains(err.Error(), "WARDYN_EGRESS_REASON_PATTERNS") || !strings.Contains(err.Error(), strings.Split(bad, ":")[0]) {
			t.Errorf("%q: err = %v, want a refusal naming the variable and the entry", bad, err)
		}
	}
	if got, err := egressReasonPatternsFromEnv(""); err != nil || got != nil {
		t.Errorf("empty: %v, %v; want no patterns", got, err)
	}
	if got, err := egressReasonPatternsFromEnv("files.example, *.corp.example"); err != nil || len(got) != 2 {
		t.Errorf("two patterns: %v, %v", got, err)
	}
}
