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

// Only a stale-credential bound the proxies do not use as written is warned about at boot.
func TestWarnBadStaleCredentialMax(t *testing.T) {
	for v, want := range map[string]bool{"": false, "0": false, "30s": false, "15m": false, "30": true, "-1m": true, "1h": true} {
		logs := captureSlog(t)
		warnBadStaleCredentialMax(v)
		if got := strings.Contains(logs.String(), "WARDYN_PROXY_STALE_CREDENTIAL_MAX is not a duration"); got != want {
			t.Errorf("%q: warned %v, want %v", v, got, want)
		}
	}
}
