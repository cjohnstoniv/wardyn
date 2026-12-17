// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/groundtruth"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/secretmask"
	"github.com/cjohnstoniv/wardyn/internal/secretstore/kek"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const (
	guestSensorEventsPath  = "/api/v1/internal/guest-sensor"
	guestSensorSilencePath = "/api/v1/internal/guest-sensor/silence"
	guestFixtureKey        = "proxy-key-fixture-0123456789abcdefghijklmn"
)

// guestSensorStore is a gatewayStore whose proxy-config read can be made to fail.
type guestSensorStore struct {
	*gatewayStore
	readErr error
}

func (s *guestSensorStore) GetRunProxyConfig(ctx context.Context, id uuid.UUID) ([]byte, error) {
	if s.readErr != nil {
		return nil, s.readErr
	}
	return s.gatewayStore.GetRunProxyConfig(ctx, id)
}

type guestSensorFixture struct {
	h     *harness
	srv   *Server
	st    *guestSensorStore
	run   types.AgentRun
	token string
}

// newGuestSensorFixture is a Linux VM run with both secrets sealed, as dispatch leaves it, and its run token.
func newGuestSensorFixture(t *testing.T, state types.RunState) *guestSensorFixture {
	t.Helper()
	h := newHarness(t)
	run := types.AgentRun{ID: uuid.New(), CreatedBy: "alice@example.com", State: state, MachineKind: types.MachineLinuxVM,
		CreatedAt: time.Now().Add(-time.Minute)}
	st := &guestSensorStore{gatewayStore: &gatewayStore{run: run, sealed: map[uuid.UUID][]byte{}, fakeDelegateStore: newFakeDelegateStore()}}
	cfg := baseTestConfig(h, st)
	cfg.RunConfigKey = make([]byte, kek.DEKSize)
	cfg.MaskRegistry = secretmask.NewRegistry()
	f := &guestSensorFixture{h: h, srv: New(cfg), st: st, run: run, token: h.mintRunToken(t, run.ID)}
	f.seal(t, `{"guest_sensor_token":"guest-token-fixture","guest_sensor_proxy_key":"`+guestFixtureKey+`"}`)
	return f
}

func (f *guestSensorFixture) seal(t *testing.T, cfg string) {
	t.Helper()
	if err := f.srv.storeRunProxyConfig(context.Background(), f.run.ID, []byte(cfg)); err != nil {
		t.Fatal(err)
	}
}

// post sends body to path with the run's bearer and, when key is not empty, the proxy-key header.
func (f *guestSensorFixture) post(t *testing.T, path, key, body string) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+f.token)
	if key != "" {
		r.Header.Set(headerGuestSensorProxy, key)
	}
	r.Host, r.RemoteAddr = "127.0.0.1", "127.0.0.1:54321"
	w := httptest.NewRecorder()
	panicFails(t, f.srv.Handler()).ServeHTTP(deadlineRecorder{w}, r)
	return w
}

// rows are the kernel.guest_* rows recorded.
func (f *guestSensorFixture) rows() []types.AuditEvent {
	var out []types.AuditEvent
	for _, ev := range f.h.audit.snapshot() {
		if strings.HasPrefix(ev.Action, "kernel.guest_") {
			out = append(out, ev)
		}
	}
	return out
}

func guestBatch(events ...string) string { return `{"events":[` + strings.Join(events, ",") + `]}` }

func guestExec(args string) string {
	return `{"action":"kernel.process.exec","outcome":"success","target":"/usr/bin/env","data":{"stream":"ebpf","arguments":` + guestQuote(args) + `}}`
}

func guestQuote(s string) string { b, _ := json.Marshal(s); return string(b) }

func TestGuestSensorIngest_RefusesUnassignedRun(t *testing.T) {
	for name, mutate := range map[string]func(*testing.T, *guestSensorFixture){
		"not a linux vm": func(_ *testing.T, f *guestSensorFixture) {
			f.st.gatewayStore.set(func(s *gatewayStore) { s.run.MachineKind = "" })
		},
		"no secrets sealed": func(t *testing.T, f *guestSensorFixture) { f.seal(t, `{}`) },
		"token only":        func(t *testing.T, f *guestSensorFixture) { f.seal(t, `{"guest_sensor_token":"guest-token-fixture"}`) },
		"nothing kept":      func(_ *testing.T, f *guestSensorFixture) { f.st.readErr = errRunProxyConfigNotKept },
	} {
		f := newGuestSensorFixture(t, types.RunRunning)
		mutate(t, f)
		for _, path := range []string{guestSensorEventsPath, guestSensorSilencePath} {
			body := guestBatch(guestExec("x"))
			if path == guestSensorSilencePath {
				body = `{"since":"2026-12-01T00:00:00Z","reason":"no_heartbeat"}`
			}
			if w := f.post(t, path, guestFixtureKey, body); w.Code != http.StatusForbidden {
				t.Errorf("%s %s: code %d, want 403: %s", name, path, w.Code, w.Body.String())
			}
		}
		if n := len(f.rows()); n != 0 {
			t.Errorf("%s: %d rows written for an unassigned run", name, n)
		}
	}
}

func TestGuestSensorIngest_ProxyKeyRequired(t *testing.T) {
	f := newGuestSensorFixture(t, types.RunRunning)
	for name, key := range map[string]string{"none": "", "wrong": "not-the-key", "prefix": guestFixtureKey[:10]} {
		if w := f.post(t, guestSensorEventsPath, key, guestBatch(guestExec("x"))); w.Code != http.StatusForbidden {
			t.Errorf("%s: code %d, want 403", name, w.Code)
		}
	}
	if len(f.rows()) != 0 {
		t.Fatal("rows were written without the proxy key")
	}
	if w := f.post(t, guestSensorEventsPath, guestFixtureKey, guestBatch(guestExec("x"))); w.Code != http.StatusAccepted {
		t.Fatalf("with the key: code %d: %s", w.Code, w.Body.String())
	}
}

// A run whose create dropped the sensor still has both secrets sealed (the config is kept before the create),
// but its proxy was never given the key: the run bearer alone, from the guest or anywhere, is refused on both doors.
func TestGuestSensorIngest_DowngradedRunBearerOnly(t *testing.T) {
	f := newGuestSensorFixture(t, types.RunRunning)
	if w := f.post(t, guestSensorEventsPath, "", guestBatch(guestExec("x"))); w.Code != http.StatusForbidden {
		t.Errorf("events with the bearer only: %d", w.Code)
	}
	if w := f.post(t, guestSensorSilencePath, "", `{"since":"2026-12-01T00:00:00Z","reason":"no_heartbeat"}`); w.Code != http.StatusForbidden {
		t.Errorf("silence with the bearer only: %d", w.Code)
	}
	if len(f.rows()) != 0 {
		t.Fatal("a bearer-only call wrote a row")
	}
}

func TestGuestSensorIngest_ProbeAcceptedDuringCreate(t *testing.T) {
	f := newGuestSensorFixture(t, types.RunPending)
	w := f.post(t, guestSensorEventsPath, guestFixtureKey, `{"probe":true,"events":[`+guestExec("wardyn-sensor-probe-x")+`]}`)
	if w.Code != http.StatusAccepted {
		t.Fatalf("code %d: %s", w.Code, w.Body.String())
	}
	var actions []string
	for _, ev := range f.rows() {
		actions = append(actions, ev.Action)
	}
	if strings.Join(actions, ",") != "kernel.guest_process.exec,kernel.guest_sensor.probe" {
		t.Fatalf("rows %v: the events first, the probe row after them", actions)
	}
}

func TestGuestSensorIngest_AssignmentReadFailure503(t *testing.T) {
	f := newGuestSensorFixture(t, types.RunRunning)
	f.st.readErr = errors.New("the database is down")
	for _, path := range []string{guestSensorEventsPath, guestSensorSilencePath} {
		if w := f.post(t, path, guestFixtureKey, guestBatch(guestExec("x"))); w.Code != http.StatusServiceUnavailable {
			t.Errorf("%s: code %d, want 503", path, w.Code)
		}
	}
	if len(f.rows()) != 0 {
		t.Fatal("a row was written while the assignment could not be read")
	}
}

func TestGuestSensorIngest_StrictBodyRefusesExtraFields(t *testing.T) {
	f := newGuestSensorFixture(t, types.RunRunning)
	for name, body := range map[string]string{
		"top level": `{"events":[],"run_id":"` + uuid.NewString() + `"}`,
		"in event":  `{"events":[{"action":"kernel.process.exec","outcome":"success","target":"x","data":{},"actor":"admin"}]}`,
		"device id": `{"events":[{"action":"kernel.process.exec","outcome":"success","target":"x","data":{},"device_id":"d"}]}`,
		"not json":  `{"events":`,
	} {
		if w := f.post(t, guestSensorEventsPath, guestFixtureKey, body); w.Code != http.StatusBadRequest {
			t.Errorf("%s: code %d, want 400", name, w.Code)
		}
	}
	if len(f.rows()) != 0 {
		t.Fatal("a refused body wrote a row")
	}
}

func TestGuestSensorIngest_RunFromTokenNeverBody(t *testing.T) {
	f := newGuestSensorFixture(t, types.RunRunning)
	other := uuid.New()
	ev := `{"action":"kernel.process.exec","outcome":"success","target":"/bin/x","data":{"stream":"ebpf","run_id":"` + other.String() + `","pod":"ns/other"}}`
	if w := f.post(t, guestSensorEventsPath, guestFixtureKey, guestBatch(ev)); w.Code != http.StatusAccepted {
		t.Fatalf("code %d: %s", w.Code, w.Body.String())
	}
	rows := f.rows()
	if len(rows) != 1 || rows[0].RunID == nil || *rows[0].RunID != f.run.ID {
		t.Fatalf("rows %+v: the run is the token's", rows)
	}
	if strings.Contains(string(rows[0].Data), other.String()) || strings.Contains(string(rows[0].Data), "ns/other") {
		t.Fatalf("data carries a field the guest chose: %s", rows[0].Data)
	}
}

func TestGuestSensorIngest_ForcedFields(t *testing.T) {
	f := newGuestSensorFixture(t, types.RunRunning)
	ev := `{"action":"kernel.network.connect","outcome":"bogus","target":"10.0.0.9:443","data":{"subtype":"network.connect","dst":"10.0.0.9:443"}}`
	if w := f.post(t, guestSensorEventsPath, guestFixtureKey, guestBatch(ev)); w.Code != http.StatusAccepted {
		t.Fatalf("code %d: %s", w.Code, w.Body.String())
	}
	got := f.rows()[0]
	if got.Action != groundtruth.ActionGuestNetworkConnect || got.ActorType != types.ActorAgent || got.Outcome != "success" || got.Target != "10.0.0.9:443" {
		t.Fatalf("row %+v", got)
	}
	var data groundtruth.EventData
	if err := json.Unmarshal(got.Data, &data); err != nil || data.Stream != groundtruth.StreamGuest || data.Correlation != groundtruth.CorrelationMapped {
		t.Fatalf("data %s (%v)", got.Data, err)
	}
}

func TestGuestSensorIngest_DataAllowlist(t *testing.T) {
	f := newGuestSensorFixture(t, types.RunRunning)
	ev := `{"action":"kernel.file.write","outcome":"success","target":"/etc/passwd","data":{"stream":"ebpf","path":"/etc/passwd","node":"n","pod":"p","container_id":"c","evil":"x","correlation":"exact"}}`
	if w := f.post(t, guestSensorEventsPath, guestFixtureKey, guestBatch(ev)); w.Code != http.StatusAccepted {
		t.Fatalf("code %d", w.Code)
	}
	var data map[string]any
	if err := json.Unmarshal(f.rows()[0].Data, &data); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"evil", "node", "pod", "container_id"} {
		if _, ok := data[k]; ok {
			t.Errorf("data kept %q: %v", k, data)
		}
	}
	if data["stream"] != groundtruth.StreamGuest || data["correlation"] != string(groundtruth.CorrelationMapped) || data["path"] != "/etc/passwd" {
		t.Errorf("data %v", data)
	}
}

func TestGuestSensorIngest_PingRowNumbersOnly(t *testing.T) {
	f := newGuestSensorFixture(t, types.RunRunning)
	ping := `{"action":"kernel.sensor.ping","outcome":"success","target":"anything","data":{"dropped_total":3,"observed_total":9,"message":"hello","observed_by_kind":{"kernel.process.exec":4,"x":"y"}}}`
	if w := f.post(t, guestSensorEventsPath, guestFixtureKey, guestBatch(ping)); w.Code != http.StatusAccepted {
		t.Fatalf("code %d: %s", w.Code, w.Body.String())
	}
	row := f.rows()[0]
	if row.Action != groundtruth.ActionGuestSensorPing || row.Target != "" || strings.Contains(string(row.Data), "hello") {
		t.Fatalf("ping row %+v", row)
	}
}

func TestGuestSensorIngest_RefusesUnmappedAction(t *testing.T) {
	f := newGuestSensorFixture(t, types.RunRunning)
	for _, action := range []string{"kernel.sensor.bypass", "kernel.guest_process.exec", "kernel.guest_sensor.silence", "credential.mint", ""} {
		ev := `{"action":"` + action + `","outcome":"success","target":"x","data":{}}`
		if w := f.post(t, guestSensorEventsPath, guestFixtureKey, guestBatch(guestExec("ok"), ev)); w.Code != http.StatusBadRequest {
			t.Errorf("%q: code %d, want 400", action, w.Code)
		}
	}
	if len(f.rows()) != 0 {
		t.Fatal("a batch with a refused action still wrote rows")
	}
}

func TestGuestSensorIngest_MasksArgvAndTarget(t *testing.T) {
	f := newGuestSensorFixture(t, types.RunRunning)
	const secret = "alphaBravo charlieDelta"
	if err := f.srv.cfg.MaskRegistry.Add(f.run.ID, []byte(secret)); err != nil {
		t.Fatal(err)
	}
	ev := `{"action":"kernel.process.exec","outcome":"success","target":"/usr/bin/` + secret + `","data":{"stream":"ebpf","arguments":"--password=` + secret + ` --host db"}}`
	if w := f.post(t, guestSensorEventsPath, guestFixtureKey, guestBatch(ev)); w.Code != http.StatusAccepted {
		t.Fatalf("code %d: %s", w.Code, w.Body.String())
	}
	got := f.rows()[0]
	if strings.Contains(got.Target, "alphaBravo") || strings.Contains(string(got.Data), "alphaBravo") || strings.Contains(string(got.Data), "charlieDelta") {
		t.Fatalf("the run's secret is in the row: target %q data %s", got.Target, got.Data)
	}
}

// guestFailingAudit refuses every write once armed.
type guestFailingAudit struct {
	inner interface {
		Record(context.Context, types.AuditEvent) error
	}
	fail bool
}

func (a *guestFailingAudit) Record(ctx context.Context, ev types.AuditEvent) error {
	if a.fail {
		return errors.New("the audit store is down")
	}
	return a.inner.Record(ctx, ev)
}

func TestGuestSensorIngest_WriteFailure502(t *testing.T) {
	f := newGuestSensorFixture(t, types.RunRunning)
	f.srv.cfg.Audit = &guestFailingAudit{inner: f.h.audit, fail: true}
	w := f.post(t, guestSensorEventsPath, guestFixtureKey, `{"probe":true,"events":[`+guestExec("p")+`]}`)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("code %d, want 502: a write that failed is never 2xx", w.Code)
	}
}

func TestGuestSensorSilence_Results(t *testing.T) {
	body := `{"since":"2026-12-01T00:00:00Z","reason":"no_heartbeat"}`
	hold := `{"since":"2026-12-01T00:00:00Z","reason":"no_heartbeat","hold":true}`
	paused := time.Now().Add(-time.Minute)
	ended := time.Now().Add(-time.Hour)
	for name, tc := range map[string]struct {
		run      func(*types.AgentRun)
		body     string
		code     int
		wantRow  bool
		wantBody string
	}{
		"live writes one row": {func(*types.AgentRun) {}, body, http.StatusCreated, true, `"recorded":true`},
		"live hold asks only": {func(*types.AgentRun) {}, hold, http.StatusOK, false, `"state":"live"`},
		"paused":              {func(r *types.AgentRun) { r.PausedAt = &paused }, body, http.StatusOK, false, `"state":"paused"`},
		"paused hold":         {func(r *types.AgentRun) { r.PausedAt = &paused }, hold, http.StatusOK, false, `"state":"paused"`},
		"over":                {func(r *types.AgentRun) { r.State, r.EndedAt, r.UpdatedAt = types.RunCompleted, &ended, time.Now() }, body, http.StatusOK, false, `"state":"over"`},
	} {
		f := newGuestSensorFixture(t, types.RunRunning)
		f.st.gatewayStore.set(func(s *gatewayStore) { tc.run(&s.run) })
		w := f.post(t, guestSensorSilencePath, guestFixtureKey, tc.body)
		if w.Code != tc.code || !strings.Contains(w.Body.String(), tc.wantBody) {
			t.Errorf("%s: %d %s", name, w.Code, w.Body.String())
		}
		if got := len(f.rows()) == 1; got != tc.wantRow || (tc.wantRow && f.rows()[0].Action != groundtruth.ActionGuestSensorSilent) {
			t.Errorf("%s: rows %d, want row=%v", name, len(f.rows()), tc.wantRow)
		}
	}
	f := newGuestSensorFixture(t, types.RunRunning)
	for name, bad := range map[string]string{"no reason": `{"since":"2026-12-01T00:00:00Z"}`, "no since": `{"reason":"no_heartbeat"}`,
		"other reason": `{"since":"2026-12-01T00:00:00Z","reason":"x"}`, "extra field": `{"since":"2026-12-01T00:00:00Z","reason":"no_heartbeat","run_id":"x"}`} {
		if w := f.post(t, guestSensorSilencePath, guestFixtureKey, bad); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", name, w.Code)
		}
	}
}

func guestSwitchSite(on bool) types.SiteConfig {
	return types.SiteConfig{FeatureSwitches: &types.SiteFeatureSwitches{GuestKernelSensor: &types.GuestKernelSensorFeature{Enabled: &on}}}
}

func TestDispatch_GuestSensorTokenOnlyLinuxVMWithSwitch(t *testing.T) {
	for name, tc := range map[string]struct {
		kind types.MachineKind
		on   bool
		want bool
	}{
		"linux vm, switch on":  {types.MachineLinuxVM, true, true},
		"linux vm, switch off": {types.MachineLinuxVM, false, false},
		"macos vm":             {types.MachineMacOSVM, true, false},
		"container":            {"", true, false},
	} {
		h := newHarness(t)
		st := &gatewayStore{site: guestSwitchSite(tc.on), sealed: map[uuid.UUID][]byte{}, fakeDelegateStore: newFakeDelegateStore()}
		srv := New(baseTestConfig(h, st))
		sc, serr := srv.siteConfigForDispatch(context.Background())
		token, key := srv.guestSensorSecrets(types.AgentRun{ID: uuid.New(), MachineKind: tc.kind}, sc, serr)
		if got := token != "" && key != ""; got != tc.want || (token == "") != (key == "") {
			t.Errorf("%s: token %q key %q, want secrets=%v", name, token, key, tc.want)
		}
		if tc.want && (len(token) != 43 || len(key) != 43 || token == key) {
			t.Errorf("%s: secrets must be two distinct 43-character values: %q %q", name, token, key)
		}
	}
}

// firstSiteReadFailsStore is gatewayStore whose first site config read fails, as a dropped connection does; reads
// counts every read.
type firstSiteReadFailsStore struct {
	*gatewayStore
	reads atomic.Int32
}

func (s *firstSiteReadFailsStore) GetSiteConfig(ctx context.Context) (types.SiteConfig, error) {
	if s.reads.Add(1) == 1 {
		return types.SiteConfig{}, errors.New("store: connection reset by peer")
	}
	return s.gatewayStore.GetSiteConfig(ctx)
}

// A Linux VM run's guest-sensor decision comes from the dispatch's one retried site config snapshot: a first read
// that fails and a retry that succeeds leave the sensor on, the decision makes no read of its own, and a snapshot
// that stays unread reads the sensor as off.
func TestDispatch_GuestSensorDecisionUsesTheDispatchSnapshot(t *testing.T) {
	h := newHarness(t)
	st := &firstSiteReadFailsStore{gatewayStore: &gatewayStore{site: guestSwitchSite(true), sealed: map[uuid.UUID][]byte{}, fakeDelegateStore: newFakeDelegateStore()}}
	srv := New(baseTestConfig(h, st))
	run := types.AgentRun{ID: uuid.New(), MachineKind: types.MachineLinuxVM}
	sc, err := srv.siteConfigForDispatch(context.Background())
	token, key := srv.guestSensorSecrets(run, sc, err)
	if token == "" || key == "" {
		t.Errorf("the first read failed and the retry read the sensor on: token %q key %q, want both secrets", token, key)
	}
	if reads := st.reads.Load(); reads != 2 {
		t.Errorf("site config reads = %d, want the snapshot's two (the failed read and its retry) and none of the decision's own", reads)
	}
	if token, key := srv.guestSensorSecrets(run, types.SiteConfig{}, errors.New("unread")); token != "" || key != "" {
		t.Errorf("an unread snapshot minted token %q key %q, want none", token, key)
	}
}

func TestAuditGuestSensorStart_States(t *testing.T) {
	for name, tc := range map[string]struct {
		sb       runner.Sandbox
		wantRow  bool
		outcome  string
		reporter string
	}{
		"no token":      {runner.Sandbox{}, false, "", ""},
		"ready":         {runner.Sandbox{GuestSensor: runner.GuestSensorReady}, true, "success", "guest_agent"},
		"failed":        {runner.Sandbox{GuestSensor: runner.GuestSensorFailed, GuestSensorReason: "probe_not_seen"}, true, "failure", "guest_agent"},
		"unsupported":   {runner.Sandbox{GuestSensor: runner.GuestSensorUnsupported, GuestSensorReason: "runner_unsupported"}, true, "failure", "runner"},
		"agent too old": {runner.Sandbox{GuestSensor: runner.GuestSensorAbsent, GuestSensorReason: "guest_agent_too_old"}, true, "failure", "runner"},
		"no image":      {runner.Sandbox{GuestSensor: runner.GuestSensorAbsent, GuestSensorReason: "no_sensor_in_image"}, true, "failure", "guest_agent"},
	} {
		h := newHarness(t)
		run := types.AgentRun{ID: uuid.New(), MachineKind: types.MachineLinuxVM}
		h.srv.auditGuestSensorStart(context.Background(), run, tc.sb)
		var rows []types.AuditEvent
		for _, ev := range h.audit.snapshot() {
			if ev.Action == groundtruth.ActionGuestSensorStart {
				rows = append(rows, ev)
			}
		}
		if (len(rows) == 1) != tc.wantRow || len(rows) > 1 {
			t.Errorf("%s: %d rows", name, len(rows))
			continue
		}
		if !tc.wantRow {
			continue
		}
		var data struct {
			State, Reason, ReportedBy string
			Stream                    string
		}
		var raw map[string]any
		_ = json.Unmarshal(rows[0].Data, &raw)
		data.State, _ = raw["state"].(string)
		data.ReportedBy, _ = raw["reported_by"].(string)
		data.Stream, _ = raw["stream"].(string)
		if rows[0].Outcome != tc.outcome || data.ReportedBy != tc.reporter || data.State != tc.sb.GuestSensor || data.Stream != groundtruth.StreamGuest {
			t.Errorf("%s: outcome %q data %v", name, rows[0].Outcome, raw)
		}
	}
}

func TestLocalStoredSpec_CarriesGuestSensorToken(t *testing.T) {
	cfg := proxy.Config{GuestSensorToken: "guest-token-fixture", GuestSensorProxyKey: guestFixtureKey}
	spec := localStoredSpec(cfg)
	if spec.ProxyConfig.GuestSensorToken != cfg.GuestSensorToken || spec.ProxyConfig.GuestSensorProxyKey != cfg.GuestSensorProxyKey || spec.ProxyConfig.GuestSensorToken == "" {
		t.Fatalf("a revived run's stored spec lost its sensor keys: %+v", spec.ProxyConfig)
	}
}

// A VM's kernel is not the host's, so a workspace record of a VM run says the host's kernel sensor was blind to it,
// whatever class it ran in.
func TestWorkspaceRecord_KernelSensorBlindForVM(t *testing.T) {
	h := newHarness(t)
	runID, wsID := uuid.New(), uuid.New()
	fake := &recordStore{
		run: types.AgentRun{ID: runID, WorkspaceID: &wsID, Task: "workspace record",
			State: types.RunCompleted, ConfinementClass: types.CC1, MachineKind: types.MachineLinuxVM},
		importStateFake: importStateFake{ws: recordingWorkspace(wsID, runID, "build")},
		events:          []types.AuditEvent{egressAllowEvent(runID, "registry.npmjs.org")},
	}
	New(baseTestConfig(h, fake)).reconcileRecordRun(context.Background(), runID)
	if res := fake.savedResult(t, "build"); !res.KernelSensorBlind {
		t.Error("a Linux VM run's record must surface kernel_sensor_blind")
	}
}

// A runner's reply is vetted at dispatch: a run that asked for no sensor records no start row, however the reply
// answers, and a reply outside the fixed vocabulary records only the fixed invalid_runner_response.
func TestSandboxConfirmed_VetsTheRunnersSensorReply(t *testing.T) {
	forged := runner.GuestSensorReasonAgentTooOld + " <b>forged</b>"
	for name, tc := range map[string]struct {
		token     string
		state     string
		reason    string
		wantRow   bool
		wantState string
		wantWhy   string
	}{
		"no sensor asked, ready answered": {"", runner.GuestSensorReady, "", false, "", ""},
		"no sensor asked, runner reason":  {"", runner.GuestSensorUnsupported, "runner_unsupported", false, "", ""},
		"asked, forged reason":            {"tok", runner.GuestSensorAbsent, forged, true, runner.GuestSensorFailed, runner.GuestSensorReasonInvalidRunner},
		"asked, oversized reason":         {"tok", runner.GuestSensorFailed, strings.Repeat("Z", 1<<16), true, runner.GuestSensorFailed, runner.GuestSensorReasonInvalidRunner},
		"asked, a guest's real failure":   {"tok", runner.GuestSensorFailed, "probe_not_seen", true, runner.GuestSensorFailed, "probe_not_seen"},
	} {
		g := newGateRig(t, store.ProxyStartExpected, false)
		g.sb.GuestSensor, g.sb.GuestSensorReason = tc.state, tc.reason
		spec := runner.SandboxSpec{GateAgent: true} // the rig's sandbox is a held one
		spec.ProxyConfig.GuestSensorToken = tc.token
		done := make(chan bool, 1)
		go func() {
			done <- g.srv.sandboxConfirmed(context.Background(), g.createCtx, g.d.run, spec, &g.sb, g.start, gateDrives, nil)
		}()
		g.d.answered(t)
		postLoaded(t, g.srv, g.d.run.ID, g.d.jti, fakeProxyConfigSHA256)
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: sandboxConfirmed did not return", name)
		}
		var rows []types.AuditEvent
		for _, ev := range g.d.audit.snapshot() {
			if ev.Action == groundtruth.ActionGuestSensorStart {
				rows = append(rows, ev)
			}
		}
		if (len(rows) == 1) != tc.wantRow || len(rows) > 1 {
			t.Errorf("%s: %d start rows", name, len(rows))
			continue
		}
		if !tc.wantRow {
			continue
		}
		var raw map[string]any
		_ = json.Unmarshal(rows[0].Data, &raw)
		if raw["state"] != tc.wantState || raw["reason"] != tc.wantWhy || strings.Contains(string(rows[0].Data), "forged") {
			t.Errorf("%s: row data %v", name, raw)
		}
	}
}
