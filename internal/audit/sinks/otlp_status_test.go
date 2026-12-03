// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package sinks_test

import (
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/audit/sinks"
)

func TestOTLPConfig_SandboxTracesNeedsTraces(t *testing.T) {
	t.Parallel()
	_, err := sinks.ParseSinks([]byte(`{"otlp":{"endpoint":"https://c","sandbox_traces":true}}`))
	if err == nil {
		t.Fatal("sandbox_traces without traces booted; want a refusal")
	}
	const want = "sinks.otlp: sandbox_traces needs traces: true"
	if got := err.Error(); !strings.Contains(got, want) {
		t.Fatalf("error %q does not contain %q", got, want)
	}
	if _, err := sinks.ParseSinks([]byte(`{"otlp":{"endpoint":"https://c","traces":true,"sandbox_traces":true}}`)); err != nil {
		t.Fatalf("sandbox_traces with traces was refused: %v", err)
	}
}

func TestFanout_ExportsSpansAndRelays(t *testing.T) {
	t.Parallel()
	fanOf := func(t *testing.T, cfg string) *sinks.Fanout {
		t.Helper()
		got, err := sinks.ParseSinks([]byte(cfg))
		if err != nil {
			t.Fatalf("ParseSinks(%s): %v", cfg, err)
		}
		return sinks.NewFanout(got...)
	}
	other := sinks.NewFanout([]audit.Sink{}...)
	var nilFan *sinks.Fanout
	for name, tc := range map[string]struct {
		f             *sinks.Fanout
		spans, relays bool
	}{
		"no otlp sink":    {other, false, false},
		"traces alone":    {fanOf(t, `{"otlp":{"endpoint":"https://c","traces":true}}`), true, false},
		"traces and both": {fanOf(t, `{"otlp":{"endpoint":"https://c","traces":true,"sandbox_traces":true}}`), true, true},
		"logs only":       {fanOf(t, `{"otlp":{"endpoint":"https://c"}}`), false, false},
		"nil fanout":      {nilFan, false, false},
	} {
		if got := tc.f.ExportsSpans(); got != tc.spans {
			t.Errorf("%s: ExportsSpans = %v, want %v", name, got, tc.spans)
		}
		if got := tc.f.RelaysSandboxSpans(); got != tc.relays {
			t.Errorf("%s: RelaysSandboxSpans = %v, want %v", name, got, tc.relays)
		}
	}
}
