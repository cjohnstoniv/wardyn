// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/remote"
	"github.com/cjohnstoniv/wardyn/internal/runner/substrate"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// createCapture is a runner session that keeps each create it is sent and answers it with an error.
type createCapture struct {
	sent []runnerwire.CreateSandboxArgs
}

func (c *createCapture) Online() bool { return true }
func (c *createCapture) Call(_ context.Context, _ string, args, _ any, _ ...runnerwire.CallOption) error {
	if a, ok := args.(runnerwire.CreateSandboxArgs); ok {
		c.sent = append(c.sent, a)
	}
	return errors.New("createCapture: no runner")
}
func (c *createCapture) TakeStream(uint32) (*runnerwire.Stream, error) {
	return nil, errors.New("createCapture: no streams")
}
func (c *createCapture) SetHandler(remote.Handler) {}

// The trace is decided on the runner's caps before the claim, which carry it; the session that takes the create
// reports caps that do not. The run takes the drop path on that session's caps: the runner is sent no trace and no
// trace context, the stored proxy config loses its trace key, and one run.trace.drop row names the session's cause.
func TestTraceDropAtCreate_CapsChangeAfterTheDecision(t *testing.T) {
	srv, _, audit, run := localDispatchFixture(t, types.PlacementLocal)
	run.TraceID = tracedRun().TraceID
	decided := connectCapsRunner(t, srv, capsAt("0.11.0-rc.12"))
	run.RunnerID = &decided
	if cause := srv.dispatchTraceDrop(run); cause != "" {
		t.Fatalf("the caps before the claim drop the trace (%q), want them to carry it", cause)
	}
	ctx := context.Background()
	own := map[string]string{"WARDYN_PROXY_URL": "http://wardyn-proxy:3128", "OTEL_RESOURCE_ATTRIBUTES": "service.name=app"}
	env := maps.Clone(own)
	srv.applyRunTraceEnv(run, "http://wardyn-proxy:3128", true, env)
	pc := runner.ProxyConfig{RunToken: "run-token", Trace: proxyTrace(run, true, false)}
	if err := srv.keepRunProxyConfig(ctx, run.ID, pc); err != nil {
		t.Fatal(err)
	}

	session := capsAt("0.11.0-rc.12", runnerwire.ProxySettingTrace)
	session.Support = substrate.ClassSupport{Classes: []types.ConfinementClass{types.CC1}}
	data, err := json.Marshal(session)
	if err != nil {
		t.Fatal(err)
	}
	tr := &createCapture{}
	sub := remote.New(decided.String(), tr, remote.Options{})
	sub.HandleEvent(runnerwire.Event{Kind: runnerwire.EventCaps, Data: data})
	_, err = sub.CreateSandbox(srv.withTraceDrop(ctx, run), runner.SandboxSpec{RunID: run.ID, Image: "img", Env: env, ProxyConfig: pc})
	if len(tr.sent) != 1 {
		t.Fatalf("create = %v after %d sends, want the create sent once", err, len(tr.sent))
	}
	if sent := tr.sent[0].Spec; sent.ProxyConfig.Trace != nil || sent.TraceProxyImage != "" || !maps.Equal(sent.Env, own) {
		t.Errorf("the runner was sent trace %+v, image %q and env %v; want no trace and env %v", sent.ProxyConfig.Trace, sent.TraceProxyImage, sent.Env, own)
	}
	raw, err := srv.loadRunProxyConfig(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	var stored proxy.Config
	if err := json.Unmarshal(raw, &stored); err != nil || stored.Trace != nil || stored.RunToken != "run-token" {
		t.Errorf("stored config %s (%v), want its run token and no trace", raw, err)
	}
	var drops []types.AuditEvent
	for _, ev := range audit.snapshot() {
		if ev.Action == "run.trace.drop" {
			drops = append(drops, ev)
		}
	}
	var d struct{ Cause, Note string }
	if len(drops) != 1 || json.Unmarshal(drops[0].Data, &d) != nil || drops[0].Outcome != "success" || d.Cause != traceDropProxyImage ||
		!strings.Contains(d.Note, "proxy image cannot carry trace") {
		t.Fatalf("drop rows %+v, want one success row with cause %s naming the proxy image", drops, traceDropProxyImage)
	}
}

// A run that carries no trace, or a refusal of another setting, leaves the create to be refused as before.
func TestWithTraceDrop_OnlyATracedRunsTrace(t *testing.T) {
	srv := New(Config{Audit: &seamRecorder{}, AdminToken: adminToken})
	ctx := context.Background()
	if runner.TraceDropFrom(srv.withTraceDrop(ctx, types.AgentRun{})) != nil {
		t.Error("an untraced run got a trace fallback")
	}
	drop := runner.TraceDropFrom(srv.withTraceDrop(ctx, tracedRun()))
	if drop == nil {
		t.Fatal("a traced run got no trace fallback")
	}
	why := remote.NewProxySettingError(capsNaming(), runnerwire.ProxySettingHostRules)
	spec := runner.SandboxSpec{ProxyConfig: runner.ProxyConfig{Trace: &proxy.TraceConfig{TraceID: tracedRun().TraceID}}}
	if err := drop(&spec, why); !errors.Is(err, why) || spec.ProxyConfig.Trace == nil {
		t.Errorf("drop for %v = %v, trace %+v; want the refusal back and the trace kept", why, err, spec.ProxyConfig.Trace)
	}
}

// dropRunTraceEnv undoes applyRunTraceEnv: the env is what it was before, whatever the component set, except a
// component's own wardyn.* resource attributes, which the run's trace had already replaced. A component's exporter on
// another host keeps its values even on Wardyn's route, and a run never traced keeps its env as it is.
func TestDropRunTraceEnv(t *testing.T) {
	srv := New(Config{AdminToken: adminToken})
	run := tracedRun()
	const proxyURL = "http://wardyn-proxy:3128"
	for _, c := range []struct {
		name   string
		export bool
		env    map[string]string
	}{
		{"empty", true, map[string]string{"WARDYN_PROXY_URL": proxyURL}},
		{"component attributes", true, map[string]string{"WARDYN_PROXY_URL": proxyURL, "OTEL_RESOURCE_ATTRIBUTES": "service.name=app,team=x"}},
		{"component exporter without export", false, map[string]string{"WARDYN_PROXY_URL": proxyURL, "OTEL_EXPORTER_OTLP_TRACES_ENDPOINT": "https://otel.example/v1/traces"}},
		{"component exporter on another host with Wardyn's route", false, map[string]string{"WARDYN_PROXY_URL": proxyURL,
			"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT": "http://collector.example:3128" + runTraceOTLPRoute, "OTEL_EXPORTER_OTLP_TRACES_PROTOCOL": "http/protobuf",
			"OTEL_EXPORTER_OTLP_TRACES_COMPRESSION": "none"}},
	} {
		env := maps.Clone(c.env)
		srv.applyRunTraceEnv(run, proxyURL, c.export, env)
		if maps.Equal(env, c.env) {
			t.Fatalf("%s: applyRunTraceEnv changed nothing", c.name)
		}
		dropRunTraceEnv(run, env)
		if !maps.Equal(env, c.env) {
			t.Errorf("%s: env after the drop %v, want %v", c.name, env, c.env)
		}
	}
	dropRunTraceEnv(run, nil) // a stored spec with no env
	untraced := tracedRun()
	untraced.TraceID = ""
	own := map[string]string{"WARDYN_PROXY_URL": proxyURL, "TRACEPARENT": "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01",
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT": runTraceExporterEnv(proxyURL)[0][1], "OTEL_RESOURCE_ATTRIBUTES": "wardyn.run_id=" + untraced.ID.String()}
	env := maps.Clone(own)
	dropRunTraceEnv(untraced, env)
	if !maps.Equal(env, own) {
		t.Errorf("a run never traced: env after the drop %v, want it untouched %v", env, own)
	}
}
