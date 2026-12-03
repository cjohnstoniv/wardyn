// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"maps"
	"net/http"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A move replays the run's recorded env, which dispatch wrote before the create. A run whose create dropped its
// trace has no trace key in its stored proxy config, so the destination is sent no trace context; a traced run's
// move keeps it. A proxy config that cannot be read refuses the move before anything is sent.
func TestMove_TraceEnvFollowsTheStoredProxyConfig(t *testing.T) {
	traceVars := []string{"TRACEPARENT", "OTEL_RESOURCE_ATTRIBUTES", "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT",
		"OTEL_EXPORTER_OTLP_TRACES_PROTOCOL", "OTEL_EXPORTER_OTLP_TRACES_COMPRESSION"}
	setup := func(t *testing.T, keepTrace bool) *moveFixture {
		t.Helper()
		f := newMoveFixture(t)
		f.st.mu.Lock()
		f.st.run.TraceID = tracedRun().TraceID
		f.st.mu.Unlock()
		f.run = f.current(t)
		env := map[string]string{"WARDYN_RUN_ID": f.run.ID.String(), "WARDYN_PROXY_URL": "http://wardyn-proxy:3128"}
		f.srv.applyRunTraceEnv(f.run, "http://wardyn-proxy:3128", true, env)
		f.record(t, runSandboxSpecRecord{Image: "ghcr.io/example/agent:1", ConfinementClass: types.CC1, Interactive: true, Env: env})
		if keepTrace {
			var cfg map[string]json.RawMessage
			f.rs.mu.Lock()
			err := json.Unmarshal(f.rs.cfg, &cfg)
			if err == nil {
				cfg["trace"], err = json.Marshal(proxyTrace(f.run, true, false))
			}
			if err == nil {
				f.rs.cfg, err = json.Marshal(cfg)
			}
			f.rs.mu.Unlock()
			if err != nil {
				t.Fatal(err)
			}
		}
		return f
	}
	t.Run("dropped at create", func(t *testing.T) {
		f := setup(t, false)
		if code, body := f.move(t, "org"); code != http.StatusAccepted || f.only(t).State != types.MoveCommitted {
			t.Fatalf("move = %d %s, want 202 and committed", code, body)
		}
		if env := f.mr.lastImport().Env; !maps.Equal(env, map[string]string{"WARDYN_RUN_ID": f.run.ID.String(), "WARDYN_PROXY_URL": "http://wardyn-proxy:3128"}) {
			t.Errorf("destination env %v, want no trace context", env)
		}
	})
	t.Run("traced", func(t *testing.T) {
		f := setup(t, true)
		if code, body := f.move(t, "org"); code != http.StatusAccepted || f.only(t).State != types.MoveCommitted {
			t.Fatalf("move = %d %s, want 202 and committed", code, body)
		}
		env := f.mr.lastImport().Env
		for _, k := range traceVars {
			if env[k] == "" {
				t.Errorf("destination env lacks %s: %v", k, env)
			}
		}
	})
	t.Run("config unreadable", func(t *testing.T) {
		f := setup(t, false)
		f.rs.mu.Lock()
		f.rs.dropped = true
		f.rs.mu.Unlock()
		if code, body := f.move(t, "org"); code != http.StatusServiceUnavailable || f.mr.importCount() != 0 {
			t.Fatalf("move = %d %s after %d imports, want 503 and nothing sent", code, body, f.mr.importCount())
		}
	})
}
