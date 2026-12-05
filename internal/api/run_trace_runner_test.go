// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/remote"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// tracedStoredConfig is a stored run proxy config of a traced run.
func tracedStoredConfig() proxy.Config {
	return proxy.Config{Trace: &proxy.TraceConfig{TraceID: "0af7651916cd43dd8448eb211c80319c", ExportSpans: true}}
}

// capsNaming is the caps of a runner that names every run proxy setting but those in lacking, with the proxy image it
// proved trace on whenever it names trace.
func capsNaming(lacking ...string) runnerwire.Caps {
	c := runnerwire.Caps{ProxySettings: slices.DeleteFunc(slices.Clone(runnerwire.ProxySettings), func(s string) bool {
		return slices.Contains(lacking, s)
	})}
	if !slices.Contains(lacking, runnerwire.ProxySettingTrace) {
		c.TraceProxyImage = "ghcr.io/cjohnstoniv/wardyn-proxy:0.11.0-rc.12"
	}
	return c
}

// A traced run's revive is refused, before its claim and with the create's reason, on a connected runner whose caps
// do not name trace; one that names it admits the revive.
func TestReviveRefusesTraceOnARunnerWithoutIt(t *testing.T) {
	cfg := tracedStoredConfig()
	pc := runner.ProxySettingsOf(cfg)
	if pc.Trace == nil {
		t.Fatal("the stored config's trace did not reach the proxy config the revive checks")
	}
	rerr := proxySettingRunnerRefusal(capsNaming(runnerwire.ProxySettingTrace), true, pc)
	if rerr == nil || rerr.reason != reasonRunnerProxySetting || !strings.Contains(rerr.msg, "too old for trace") {
		t.Fatalf("refusal = %+v, want %s naming trace", rerr, reasonRunnerProxySetting)
	}
	if rerr := proxySettingRunnerRefusal(capsNaming(), true, pc); rerr != nil {
		t.Errorf("a runner naming trace was refused: %+v", rerr)
	}
	if rerr := proxySettingRunnerRefusal(capsNaming(runnerwire.ProxySettingTrace), true, runner.ProxySettingsOf(proxy.Config{})); rerr != nil {
		t.Errorf("an untraced run was refused: %+v", rerr)
	}
}

// A traced run's move to a runner whose caps do not name trace is refused naming trace.
func TestMoveRefusesTraceToARunnerWithoutIt(t *testing.T) {
	pc := runner.ProxySettingsOf(tracedStoredConfig())
	if got := missingProxySetting(pc, capsNaming(runnerwire.ProxySettingTrace)); got != runnerwire.ProxySettingTrace {
		t.Errorf("missing setting = %q, want %q", got, runnerwire.ProxySettingTrace)
	}
	if got := missingProxySetting(pc, capsNaming()); got != "" {
		t.Errorf("a runner naming trace is missing %q", got)
	}
}

// connectCapsRunner gives s a runner session that delivered caps, the way scrubServer does, and returns its id.
func connectCapsRunner(t *testing.T, s *Server, caps runnerwire.Caps) uuid.UUID {
	t.Helper()
	data, err := json.Marshal(caps)
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.New()
	sub := remote.New(id.String(), &capsTransport{online: true}, remote.Options{})
	sub.HandleEvent(runnerwire.Event{Kind: runnerwire.EventCaps, Data: data})
	s.runnerStreams.subsMu.Lock()
	defer s.runnerStreams.subsMu.Unlock()
	if s.runnerStreams.subs == nil {
		s.runnerStreams.subs = map[uuid.UUID]runnerEndpoint{}
	}
	s.runnerStreams.subs[id] = runnerEndpoint{sub: sub, link: &remote.Link{}}
	return id
}

// capsAt is capsNaming(lacking...) at release v.
func capsAt(v string, lacking ...string) runnerwire.Caps {
	c := capsNaming(lacking...)
	c.Version = v
	return c
}

// traceDropRows is the run.trace.drop rows rec holds.
func traceDropRows(rec *seamRecorder) []types.AuditEvent {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(rec.rows), func(ev types.AuditEvent) bool { return ev.Action != "run.trace.drop" })
}

// A traced run on a connected runner whose caps do not name trace is dispatched without call tracing, with the cause;
// any other run carries its trace. Choosing writes nothing: the row waits for the claim (runTraceStart).
func TestDispatchTraceDrop(t *testing.T) {
	rec := &seamRecorder{}
	srv := New(Config{Audit: rec, AdminToken: adminToken})
	current := connectCapsRunner(t, srv, capsAt("0.11.0-rc.12", runnerwire.ProxySettingTrace))
	older := connectCapsRunner(t, srv, capsAt("0.11.0-rc.10", runnerwire.ProxySettingTrace))
	capable := connectCapsRunner(t, srv, capsNaming())
	absent := uuid.New()
	for id, cause := range map[uuid.UUID]string{current: traceDropProxyImage, older: traceDropRunnerVersion} {
		run := tracedRun()
		run.RunnerID = &id
		if got := srv.dispatchTraceDrop(run); got != cause {
			t.Errorf("drop cause = %q, want %q", got, cause)
		}
	}
	untraced := types.AgentRun{ID: uuid.New(), RunnerID: &current}
	keeps := []types.AgentRun{tracedRun(), tracedRun(), tracedRun(), untraced}
	keeps[0].RunnerID, keeps[1].RunnerID = &capable, &absent
	for _, run := range keeps {
		if got := srv.dispatchTraceDrop(run); got != "" {
			t.Errorf("run on %v (trace %q): drop cause = %q, want none", run.RunnerID, run.TraceID, got)
		}
	}
	if rows := traceDropRows(rec); len(rows) != 0 {
		t.Errorf("choosing wrote %d run.trace.drop rows", len(rows))
	}
}

// A dropped run keeps its trace id, so it gets run.trace.start and then one run.trace.drop row naming the cause, and
// its proxy and sandbox get no trace context; a run that carries its trace gets the start row alone.
func TestRunTraceStartRecordsTheDrop(t *testing.T) {
	for _, cause := range []string{traceDropProxyImage, traceDropRunnerVersion, ""} {
		rec := &seamRecorder{}
		srv := New(Config{Audit: rec, AdminToken: adminToken})
		run := tracedRun()
		run.TraceDropCause = cause
		srv.runTraceStart(context.Background(), run)
		rec.mu.Lock()
		rows := slices.Clone(rec.rows)
		rec.mu.Unlock()
		want := []string{"run.trace.start"}
		if cause != "" {
			want = append(want, "run.trace.drop")
		}
		var got []string
		for _, ev := range rows {
			got = append(got, ev.Action)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("cause %q: rows %v, want %v", cause, got, want)
		}
		if cause == "" {
			if proxyTrace(run, true, true) == nil || srv.applyRunTraceEnv(run, "", false, map[string]string{}) == nil {
				t.Error("a run that carries its trace lost its trace context")
			}
			continue
		}
		var data struct{ Cause, Note string }
		if err := json.Unmarshal(rows[1].Data, &data); err != nil || rows[1].Outcome != "success" || data.Cause != cause ||
			strings.Contains(data.Note, "proxy image cannot carry trace") != (cause == traceDropProxyImage) {
			t.Errorf("drop row %s %s (%v), want success with cause %s and its note", rows[1].Outcome, rows[1].Data, err, cause)
		}
		env := map[string]string{}
		if proxyTrace(run, true, true) != nil || srv.applyRunTraceEnv(run, "http://proxy", true, env) != nil || len(env) != 0 ||
			srv.runTraceExport(run, types.RunPolicySpec{}) {
			t.Errorf("cause %q: a dropped run kept trace context (env %v)", cause, env)
		}
	}
}

// The run.trace.drop note offers the release-digest remedy only when the run's runner is known to be at 0.11.0-rc.12
// or later; an rc.11 runner, which refuses any digest, and a runner gone from this server get the upgrade hint.
func TestRunTraceStartDropNoteDigestRemedy(t *testing.T) {
	rec := &seamRecorder{}
	srv := New(Config{Audit: rec, AdminToken: adminToken})
	rc12 := connectCapsRunner(t, srv, capsAt("0.11.0-rc.12", runnerwire.ProxySettingTrace))
	rc11 := connectCapsRunner(t, srv, capsAt("0.11.0-rc.11", runnerwire.ProxySettingTrace))
	gone := uuid.New()
	for _, c := range []struct {
		id     uuid.UUID
		digest bool
	}{{rc12, true}, {rc11, false}, {gone, false}} {
		run := tracedRun()
		run.RunnerID, run.TraceDropCause = &c.id, traceDropProxyImage
		srv.runTraceStart(context.Background(), run)
	}
	rows := traceDropRows(rec)
	if len(rows) != 3 {
		t.Fatalf("%d run.trace.drop rows, want 3", len(rows))
	}
	for i, digest := range []bool{true, false, false} {
		var data struct{ Note string }
		if err := json.Unmarshal(rows[i].Data, &data); err != nil || strings.Contains(data.Note, "by the release digest)") != digest ||
			strings.Contains(data.Note, "upgrade its wardyn-runnerd to 0.11.0-rc.12") == digest {
			t.Errorf("row %d note %q (%v), want the digest remedy %v", i, data.Note, err, digest)
		}
	}
}

// The create response warns about a traced run its runner will start without call tracing, naming the cause.
func TestTraceDropWarning(t *testing.T) {
	srv := New(Config{Audit: &seamRecorder{}, AdminToken: adminToken})
	current := connectCapsRunner(t, srv, capsAt("0.11.0-rc.12", runnerwire.ProxySettingTrace))
	capable := connectCapsRunner(t, srv, capsNaming())
	run := tracedRun()
	run.RunnerID = &current
	w := srv.traceDropWarning(run)
	if len(w) != 1 || !strings.Contains(w[0], "starts without call tracing") || !strings.Contains(w[0], "proxy image cannot carry trace") {
		t.Errorf("warning = %q, want one naming the proxy image", w)
	}
	if !strings.Contains(w[0], "by the release digest)") {
		t.Errorf("a current runner's warning %q lost its release digest remedy", w)
	}
	rc11 := connectCapsRunner(t, srv, capsAt("0.11.0-rc.11", runnerwire.ProxySettingTrace))
	run.RunnerID = &rc11
	if w := srv.traceDropWarning(run); len(w) != 1 || !strings.Contains(w[0], "proxy image cannot carry trace") ||
		strings.Contains(w[0], "by the release digest)") || !strings.Contains(w[0], "upgrade its wardyn-runnerd to 0.11.0-rc.12") {
		t.Errorf("an rc.11 runner's warning = %q, want the upgrade hint and no digest remedy", w)
	}
	run.RunnerID = &capable
	if w := srv.traceDropWarning(run); w != nil {
		t.Errorf("a runner naming trace got warning %q", w)
	}
}

// A move's refusal names the proxy image on a current runner and the runner's version on an older one.
func TestMoveProxySettingSentence(t *testing.T) {
	want := "The destination runner cannot take this run, because this runner's proxy image cannot carry trace"
	if got := moveProxySettingSentence(capsAt("0.11.0-rc.12", runnerwire.ProxySettingTrace), runnerwire.ProxySettingTrace); !strings.HasPrefix(got, want) {
		t.Errorf("current runner: %q, want it to start %q", got, want)
	}
	if got := moveProxySettingSentence(capsAt("0.11.0-rc.11", runnerwire.ProxySettingTrace), runnerwire.ProxySettingTrace); !strings.HasPrefix(got, want) ||
		strings.Contains(got, "by the release digest)") || !strings.Contains(got, "upgrade its wardyn-runnerd to 0.11.0-rc.12") {
		t.Errorf("rc.11 runner: %q, want the upgrade hint and no digest remedy", got)
	}
	want = "The destination runner's wardyn-runnerd is too old for trace; upgrade it."
	if got := moveProxySettingSentence(capsAt("0.11.0-rc.10", runnerwire.ProxySettingTrace), runnerwire.ProxySettingTrace); got != want {
		t.Errorf("older runner: %q, want %q", got, want)
	}
}

// Dispatch stores no trace in the proxy config of a traced run whose connected runner cannot carry it, so its proxy
// exports no traced calls, and writes its run.trace.start and run.trace.drop rows; a runner naming trace gets the run's
// own trace id and the start row alone.
func TestDispatch_TraceDroppedOnARunnerThatCannotCarryIt(t *testing.T) {
	for _, carries := range []bool{false, true} {
		srv, ls, audit, run := localDispatchFixture(t, types.PlacementLocal)
		lacking := []string{runnerwire.ProxySettingTrace}
		if carries {
			lacking = nil
		}
		runnerID := connectCapsRunner(t, srv, capsAt("0.11.0-rc.12", lacking...))
		run.RunnerID, run.TraceID = &runnerID, tracedRun().TraceID
		ls.dispatchTestStore.run, ls.dispatchTestStore.state = run, types.RunPending
		srv.cfg.Store = siteConfigDispatchStore{localDispatchStore: ls, sc: &types.SiteConfig{}}
		srv.cfg.ControlPlaneURL = "http://127.0.0.1:9"
		ctx := context.Background()
		srv.dispatchRun(ctx, run, ceilingForDispatch(governanceCeiling{}, adoEntraUngraded(), bedrockCredUngraded()), dispatchParams{
			RunToken: "run-token", Image: "busybox:latest", Interactive: true,
			Policy: types.RunPolicySpec{AllowedDomains: []string{"example.com"}, MinConfinementClass: types.CC1},
		})
		raw, err := srv.loadRunProxyConfig(ctx, run.ID)
		if err != nil {
			t.Fatalf("carries %v: the run's proxy config was not stored: %v (%q)", carries, err, ls.dispatchTestStore.FailureHint())
		}
		cfg, err := proxy.LoadConfigBytes(raw)
		if err != nil {
			t.Fatal(err)
		}
		switch {
		case !carries && cfg.Trace != nil:
			t.Errorf("a runner that cannot carry trace got trace %+v", cfg.Trace)
		case carries && (cfg.Trace == nil || cfg.Trace.TraceID != run.TraceID):
			t.Errorf("a runner naming trace got trace %+v, want trace id %s", cfg.Trace, run.TraceID)
		}
		var starts, drops int
		for _, ev := range audit.snapshot() {
			if ev.RunID == nil || *ev.RunID != run.ID {
				continue
			}
			switch ev.Action {
			case "run.trace.start":
				starts++
			case "run.trace.drop":
				drops++
			}
		}
		if wantDrops := map[bool]int{false: 1, true: 0}[carries]; starts != 1 || drops != wantDrops {
			t.Errorf("carries %v: %d run.trace.start and %d run.trace.drop rows, want 1 and %d", carries, starts, drops, wantDrops)
		}
	}
}
