// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/remote"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/tracectx"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// withTraceDrop is ctx carrying a traced run's fallback for its create (runner.WithTraceDrop). dispatchTraceDrop read
// the runner's caps before the claim; the remote substrate calls this, before it sends, when the session the create is
// pinned to cannot carry the trace after all (why, that session's refusal), so the run starts without call tracing
// instead of failing, on the caps of the session that takes it. It takes the trace out of the spec the substrate
// sends and out of the run's stored proxy config, so a revive carries none; the stored sandbox spec is written once,
// before the create, so a move strips its env instead (dropUntracedSpecEnv). It writes the run.trace.drop row after
// the run.trace.start row dispatch already wrote. A run that carries no trace gets none.
func (s *Server) withTraceDrop(ctx context.Context, run types.AgentRun) context.Context {
	if !runCarriesTrace(run) {
		return ctx
	}
	return runner.WithTraceDrop(ctx, func(spec *runner.SandboxSpec, why error) error {
		var e *remote.ProxySettingError
		if !errors.As(why, &e) || e.Setting != runnerwire.ProxySettingTrace {
			return why
		}
		if err := s.dropStoredRunTrace(ctx, run); err != nil {
			return err
		}
		spec.ProxyConfig.Trace = nil
		dropRunTraceEnv(run, spec.Env)
		s.recordTraceDrop(context.WithoutCancel(ctx), run, e)
		return nil
	})
}

// dropStoredRunTrace takes the trace key out of run's stored proxy config, which a revive rebuilds the proxy from and
// a move reads to strip the recorded env (dropUntracedSpecEnv), so failing to rewrite it ends the create. A
// deployment that keeps none has nothing to change.
func (s *Server) dropStoredRunTrace(ctx context.Context, run types.AgentRun) error {
	raw, err := s.loadRunProxyConfig(ctx, run.ID)
	switch {
	case errors.Is(err, errRunProxyConfigNotKept):
		return nil
	case err != nil:
		return fmt.Errorf("read the run's proxy config: %w", err)
	}
	cfg, err := decodeProxyConfigKeys(raw)
	if err != nil {
		return err
	}
	delete(cfg, "trace")
	if raw, err = json.Marshal(cfg); err != nil {
		return fmt.Errorf("encode the run's proxy config: %w", err)
	}
	if err := s.storeRunProxyConfig(ctx, run.ID, raw); err != nil {
		return fmt.Errorf("store the run's proxy config: %w", err)
	}
	return nil
}

// dropUntracedSpecEnv takes run's trace context out of env, its stored sandbox spec's, when its stored proxy config has
// no trace key: a run whose create dropped the trace. A run with no trace id was never traced, so applyRunTraceEnv
// wrote nothing and env is left as it is. Every reuse of the recorded env reads it through this. A config that cannot
// be read is an error, so the caller refuses rather than sending the env.
func (s *Server) dropUntracedSpecEnv(ctx context.Context, run types.AgentRun, env map[string]string) error {
	if run.TraceID == "" {
		return nil
	}
	raw, err := s.loadRunProxyConfig(ctx, run.ID)
	if err != nil {
		return fmt.Errorf("read the run's proxy config: %w", err)
	}
	cfg, err := decodeProxyConfigKeys(raw)
	if err != nil {
		return err
	}
	if _, traced := cfg["trace"]; !traced {
		dropRunTraceEnv(run, env)
	}
	return nil
}

// decodeProxyConfigKeys is a stored proxy config's top-level keys.
func decodeProxyConfigKeys(raw []byte) (map[string]json.RawMessage, error) {
	var cfg map[string]json.RawMessage
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("decode the run's proxy config: %w", err)
	}
	return cfg, nil
}

// dropRunTraceEnv takes out of env what applyRunTraceEnv put there for run: its run span's TRACEPARENT, the OTLP trace
// exporter variables while each holds the value Wardyn writes for the run's proxy (runTraceExporterEnv of the env's
// WARDYN_PROXY_URL, which no component may set), and the wardyn.run_id member of OTEL_RESOURCE_ATTRIBUTES (the
// variable goes when nothing else is left in it). A run with no trace id was never given any, so env is left as it is.
// With export off, a component's own exporter values stay; with export on, applyRunTraceEnv replaced them with the
// proxy's, so they go too.
func dropRunTraceEnv(run types.AgentRun, env map[string]string) {
	if run.TraceID == "" {
		return
	}
	if env["TRACEPARENT"] == tracectx.Traceparent(run.TraceID, tracectx.RunSpanID(run.TraceID, run.ID)) {
		delete(env, "TRACEPARENT")
	}
	if exp := runTraceExporterEnv(env["WARDYN_PROXY_URL"]); env["WARDYN_PROXY_URL"] != "" && env[exp[0][0]] == exp[0][1] {
		for _, kv := range exp {
			if env[kv[0]] == kv[1] {
				delete(env, kv[0])
			}
		}
	}
	attrs := env["OTEL_RESOURCE_ATTRIBUTES"]
	switch rest, cut := strings.CutSuffix(attrs, "wardyn.run_id="+run.ID.String()); {
	case !cut:
	case rest == "":
		delete(env, "OTEL_RESOURCE_ATTRIBUTES")
	default:
		env["OTEL_RESOURCE_ATTRIBUTES"] = strings.TrimSuffix(rest, ",")
	}
}
