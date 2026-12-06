// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/remote"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// egress.tls.post_quantum rides the egress-baseline declaration: report is stored as nothing, require round-trips,
// any other value is refused, and a change is audited before and after.
func TestEgressBaselineCarriesTLSPostQuantum(t *testing.T) {
	for in, want := range map[string]string{"": "", proxy.PostQuantumReport: proxy.PostQuantumReport, proxy.PostQuantumRequire: proxy.PostQuantumRequire} {
		got, err := normalizeEgressBaselineBody(egressBaselineBody{TLSPostQuantum: in})
		if err != nil || got.TLSPostQuantum != want {
			t.Errorf("tls_post_quantum %q: got %q, %v", in, got.TLSPostQuantum, err)
		}
	}
	if _, err := normalizeEgressBaselineBody(egressBaselineBody{TLSPostQuantum: "only"}); err == nil {
		t.Error("an unknown tls_post_quantum was accepted")
	}
	sc := withEgressBaseline(types.SiteConfig{}, egressBaselineBody{TLSPostQuantum: proxy.PostQuantumRequire})
	if sc.EgressPostQuantum() != proxy.PostQuantumRequire || egressBaselineState(sc).TLSPostQuantum != proxy.PostQuantumRequire {
		t.Fatalf("require did not round-trip: %+v", sc.Egress)
	}
	if cleared := withEgressBaseline(sc, egressBaselineBody{}); cleared.Egress != nil {
		t.Fatalf("report left an egress block: %+v", cleared.Egress)
	}
	data := egressBaselineAuditData(egressBaselineState(types.SiteConfig{}), egressBaselineState(sc))
	if data["tls_post_quantum_before"] != proxy.PostQuantumReport || data["tls_post_quantum_after"] != proxy.PostQuantumRequire {
		t.Fatalf("audit data = %v", data)
	}
	if _, ok := egressBaselineAuditData(egressBaselineState(sc), egressBaselineState(sc))["tls_post_quantum_after"]; ok {
		t.Fatal("an unchanged setting is in the audit data")
	}
	// The default state hashes as it did before the field existed.
	if computeETag(egressBaselineState(types.SiteConfig{})) != computeETag(egressBaselineBody{BaselineHosts: []string{}, InternalHostSuffixes: []string{}}) {
		t.Fatal("the default state's hash changed")
	}
}

// PUT /site-config never changes egress.tls.post_quantum: a document silent about it carries it forward, and one
// that names another value is refused.
func TestPutSiteConfigNeverChangesTLSPostQuantum(t *testing.T) {
	stored := withEgressBaseline(types.SiteConfig{}, egressBaselineBody{BaselineHosts: []string{"a.example"}, TLSPostQuantum: proxy.PostQuantumRequire})
	silent := types.SiteConfig{Egress: &types.SiteEgress{BaselineHosts: []string{"a.example"}}}
	if msg := inlineBaselineRefusal(silent, stored); msg != "" {
		t.Fatalf("a document silent about tls was refused: %s", msg)
	}
	lowered := types.SiteConfig{Egress: &types.SiteEgress{BaselineHosts: []string{"a.example"}, TLS: &types.SiteEgressTLS{PostQuantum: proxy.PostQuantumReport}}}
	if msg := inlineBaselineRefusal(lowered, stored); !strings.Contains(msg, "egress.tls.post_quantum") {
		t.Fatalf("lowering through PUT /site-config: %q", msg)
	}
}

// An explicit report on PUT /site-config is what a stored nothing means, so it is accepted either way round.
func TestPutSiteConfigAcceptsAnExplicitReport(t *testing.T) {
	report := types.SiteConfig{Egress: &types.SiteEgress{TLS: &types.SiteEgressTLS{PostQuantum: proxy.PostQuantumReport}}}
	if msg := inlineBaselineRefusal(report, types.SiteConfig{}); msg != "" {
		t.Fatalf("an explicit report over a stored nothing was refused: %s", msg)
	}
	if msg := inlineBaselineRefusal(types.SiteConfig{Egress: &types.SiteEgress{TLS: &types.SiteEgressTLS{}}}, report); msg != "" {
		t.Fatalf("an empty tls block over a stored report was refused: %s", msg)
	}
	require := types.SiteConfig{Egress: &types.SiteEgress{TLS: &types.SiteEgressTLS{PostQuantum: proxy.PostQuantumRequire}}}
	if msg := inlineBaselineRefusal(require, types.SiteConfig{}); !strings.Contains(msg, "egress.tls.post_quantum") {
		t.Fatalf("require over a stored nothing: %q", msg)
	}
}

// An MCP sandbox's proxy carries egress.tls.post_quantum as the run's proxy does, and the proxy accepts it there.
func TestMCPSandboxProxyCarriesTLSPostQuantum(t *testing.T) {
	s := &Server{}
	for _, pq := range []string{"", proxy.PostQuantumRequire} {
		b, err := s.renderMCPProxyConfig(types.AgentRun{ID: uuid.New()}, types.RunPolicySpec{}, "tok", nil, nil, mcpTestRelaySHA, mcpOwn{}, pq)
		if err != nil {
			t.Fatal(err)
		}
		var pc proxy.Config
		if err := json.Unmarshal(b, &pc); err != nil || pc.TLSPostQuantum != pq {
			t.Fatalf("pq %q: config carries %q (%v)", pq, pc.TLSPostQuantum, err)
		}
		if strings.Contains(string(b), "tls_post_quantum") != (pq != "") {
			t.Fatalf("pq %q: key presence wrong in %s", pq, b)
		}
	}
}

// An unreadable site configuration refuses every run before its spec is built, on every placement: the default
// (stored blank), remote, and a run bound to a person's runner. Each is failed with the named reason.
func TestDispatchRefusesAnUnreadablePostQuantumPosture(t *testing.T) {
	runner := uuid.New()
	for name, run := range map[string]types.AgentRun{
		"default placement": {ID: uuid.New(), State: types.RunStarting},
		"remote":            {ID: uuid.New(), State: types.RunStarting, Placement: types.PlacementRemote},
		"a person's runner": {ID: uuid.New(), State: types.RunStarting, Placement: types.PlacementLocal, RunnerID: &runner},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			st := &dispatchFailStore{}
			srv := New(Config{Identity: h.idp, Audit: h.audit, Store: st})
			if srv.refuseEgressPosture(context.Background(), run, types.SiteConfig{}, nil) {
				t.Fatal("a readable site configuration was refused")
			}
			if !srv.refuseEgressPosture(context.Background(), run, types.SiteConfig{}, errors.New("pool is down")) || !st.failed {
				t.Fatal("an unreadable site configuration did not fail the run")
			}
			rows := govCovAudits(h, "run.dispatch")
			if len(rows) != 1 || rows[0].Outcome != "failure" || !strings.Contains(string(rows[0].Data), `"reason":"`+reasonRosterUnreadable+`"`) {
				t.Fatalf("run.dispatch rows = %+v, want one failure naming %s", rows, reasonRosterUnreadable)
			}
		})
	}
}

// dispatchRun reads the site configuration once, and nothing but the gVisor monitoring ask and the guest sensor's
// secrets (which an unread snapshot leaves unminted, guestSensorSecrets) use that snapshot before the posture check
// refuses an unread one; the proxy config takes the posture only after the check.
func TestDispatchRunUsesTheSnapshotForNothingButTheGvisorAskAndTheGuestSensorBeforeThePostureCheck(t *testing.T) {
	src, err := os.ReadFile("runs_dispatch.go")
	if err != nil {
		t.Fatal(err)
	}
	body := string(src)
	const readStmt, ask, sensor = "siteCfg, siteCfgErr := s.siteConfigForDispatch(ctx)", "s.gvisorMonitorRequested(run, siteCfg, siteCfgErr)",
		"s.guestSensorSecrets(run, siteCfg, siteCfgErr)"
	read := strings.Index(body, readStmt)
	check := strings.Index(body, "if s.refuseEgressPosture(ctx, run, siteCfg, siteCfgErr) {")
	use := strings.Index(body, "TLSPostQuantum: siteCfg.EgressPostQuantum()")
	if read < 0 || check < read || use < check || strings.Count(body, "s.siteConfigForDispatch(ctx)") != 1 ||
		strings.Contains(strings.Replace(strings.Replace(body[read+len(readStmt):check], ask, "", 1), sensor, "", 1), "siteCfg") {
		t.Fatal("dispatchRun must read the site configuration once, use the snapshot for nothing but the gVisor ask and the " +
			"guest sensor's secrets before refusing an unread posture, and take the proxy config's posture only after that refusal")
	}
}

// An MCP sandbox build reads the site configuration before it mints the proxy's token, and a failed read is a
// store error, so the watcher tries the restart again instead of failing the row.
func TestBuildMCPSandboxRefusesAnUnreadablePosture(t *testing.T) {
	h := newHarness(t)
	st := &alwaysFailSiteConfigStore{}
	srv := New(baseTestConfig(h, st))
	def := types.ComponentDefinition{MCP: &types.ComponentMCP{Launch: &types.ComponentMCPLaunch{}}}
	_, err := srv.buildMCPSandbox(context.Background(), types.AgentRun{ID: uuid.New()}, "img", mcpServer{key: "k", def: def}, mcpPolicy{}, mcpOwn{}, mcpTestRelaySHA)
	if !errors.Is(err, errMCPSandboxStore) || st.calls.Load() == 0 {
		t.Fatalf("err = %v, want errMCPSandboxStore from the site-config read", err)
	}
}

// An omitted tls_post_quantum keeps what is stored, so a console edit of the host lists, or a change held before
// the field existed, never lowers require; only an explicit report lowers it.
func TestEgressBaselineOmittedPostQuantumKeepsRequire(t *testing.T) {
	require := egressBaselineBody{TLSPostQuantum: proxy.PostQuantumRequire}
	for name, tc := range map[string]struct{ in, stored, want string }{
		"omitted keeps require":    {"", proxy.PostQuantumRequire, proxy.PostQuantumRequire},
		"omitted keeps report":     {"", "", ""},
		"explicit report lowers":   {proxy.PostQuantumReport, proxy.PostQuantumRequire, ""},
		"explicit require raises":  {proxy.PostQuantumRequire, "", proxy.PostQuantumRequire},
		"a held pre-field payload": {"", require.TLSPostQuantum, proxy.PostQuantumRequire},
	} {
		got := keepStoredPostQuantum(egressBaselineBody{TLSPostQuantum: tc.in}, egressBaselineBody{TLSPostQuantum: tc.stored})
		if got.TLSPostQuantum != tc.want {
			t.Errorf("%s: got %q, want %q", name, got.TLSPostQuantum, tc.want)
		}
	}

	// The console's PUT names only the host lists.
	srv, fake, _ := egressBaselineServer(t, withEgressBaseline(types.SiteConfig{}, require))
	sec := ssoSession(t, "sub-s", "s@corp.example", oidc.RoleSecurityAdmin)
	if w := doSSO(t, srv, http.MethodPut, egressBaselinePath, sec, `{"baseline_hosts":["llm.corp.example"],"internal_host_suffixes":[]}`); w.Code != http.StatusOK {
		t.Fatalf("console edit = %d %s", w.Code, w.Body)
	}
	if fake.cfg.EgressPostQuantum() != proxy.PostQuantumRequire {
		t.Fatalf("a host edit lowered require: stored %q", fake.cfg.EgressPostQuantum())
	}
	if w := doSSO(t, srv, http.MethodPut, egressBaselinePath, sec, `{"baseline_hosts":["llm.corp.example"],"internal_host_suffixes":[],"tls_post_quantum":"report"}`); w.Code != http.StatusOK ||
		fake.cfg.EgressPostQuantum() != "" {
		t.Fatalf("explicit report = %d, stored %q, want it lowered", w.Code, fake.cfg.EgressPostQuantum())
	}
}

// require reaches a runner only when its caps carry tls_post_quantum: an rc.12 runner (hybrid-capable, but it never
// names the setting) and a current runner whose proxy image is not proven to enforce it are each refused on create,
// revive and move with runner_proxy_setting_unsupported, before anything starts; report asks nothing of either.
func TestPostQuantumRequireNeedsTheRunnerCapability(t *testing.T) {
	require := runner.ProxyConfig{TLSPostQuantum: proxy.PostQuantumRequire}
	rc12 := runnerwire.Caps{Version: "0.11.0-rc.12", ProxySettings: []string{runnerwire.ProxySettingRunInputs, runnerwire.ProxySettingADOCLITenant}}
	unproven := runnerwire.Caps{Version: "0.11.0-rc.13", ProxySettings: []string{runnerwire.ProxySettingRunInputs}}
	current := runnerwire.Caps{Version: "0.11.0-rc.13", ProxySettings: []string{runnerwire.ProxySettingTLSPostQuantum}}
	for name, tc := range map[string]struct {
		caps  runnerwire.Caps
		image bool
	}{"an rc.12 runner": {rc12, false}, "a current runner on an unproven proxy image": {unproven, true}} {
		err := remote.CheckProxySettings(tc.caps, require)
		var pe *remote.ProxySettingError
		if !errors.As(err, &pe) || pe.Setting != runnerwire.ProxySettingTLSPostQuantum || pe.ProxyImage != tc.image {
			t.Fatalf("%s: create = %v, want a tls_post_quantum refusal (proxy image %v)", name, err, tc.image)
		}
		if _, reason := sandboxCreateFailure(err); reason != reasonRunnerProxySetting {
			t.Errorf("%s: create reason %q", name, reason)
		}
		if re := proxySettingRunnerRefusal(tc.caps, true, require); re == nil || re.reason != reasonRunnerProxySetting {
			t.Errorf("%s: revive = %+v, want %s", name, re, reasonRunnerProxySetting)
		}
		if got := missingProxySetting(require, tc.caps); got != runnerwire.ProxySettingTLSPostQuantum {
			t.Errorf("%s: move names %q", name, got)
		}
		if remote.CheckProxySettings(tc.caps, runner.ProxyConfig{}) != nil || missingProxySetting(runner.ProxyConfig{}, tc.caps) != "" {
			t.Errorf("%s: report was refused", name)
		}
	}
	if remote.CheckProxySettings(current, require) != nil || proxySettingRunnerRefusal(current, true, require) != nil || missingProxySetting(require, current) != "" {
		t.Fatal("a runner that carries tls_post_quantum was refused")
	}
}

// On this server's own substrate require needs the configured proxy image proven a release image no older than
// postQuantumProxyRelease (runner.ProxyImageLoads): a development build's image, a mirror or operator image by tag,
// and an older release are refused at dispatch, at a revive and for an MCP sandbox, each before anything is made;
// report asks nothing of the image, and a runner's run is left to its caps.
func TestPostQuantumRequireNeedsAProvenServerProxyImage(t *testing.T) {
	requireSite := withEgressBaseline(types.SiteConfig{}, egressBaselineBody{TLSPostQuantum: proxy.PostQuantumRequire})
	requireCfg := &proxy.Config{TLSPostQuantum: proxy.PostQuantumRequire}
	runnerID := uuid.New()
	for image, proven := range map[string]bool{
		"":                 false,
		"wardyn-proxy:dev": false,
		"registry.corp.example/wardyn-proxy:0.11.0-rc.13": false,
		runner.ReleaseProxyRepo + ":0.11.0-rc.12":         false,
		runner.ReleaseProxyRepo + ":0.11.0-rc.13":         true,
		runner.ReleaseProxyRepo + ":0.11.0":               true,
	} {
		h := newHarness(t)
		st := &dispatchFailStore{}
		srv := New(Config{Identity: h.idp, Audit: h.audit, Store: st, ProxyImage: image})
		run := types.AgentRun{ID: uuid.New(), State: types.RunStarting}

		if got := srv.refuseEgressPosture(context.Background(), run, requireSite, nil); got == proven || st.failed == proven {
			t.Errorf("%q: dispatch refused=%v failed=%v, want refused=%v", image, got, st.failed, !proven)
		}
		if rows := govCovAudits(h, "run.dispatch"); !proven && (len(rows) != 1 ||
			!strings.Contains(string(rows[0].Data), `"reason":"`+reasonPostQuantumProxyUnproven+`"`)) {
			t.Errorf("%q: run.dispatch rows = %+v, want one naming %s", image, rows, reasonPostQuantumProxyUnproven)
		}
		re := srv.reviveProxySettingRunnerRefusal(run, requireCfg)
		if (re == nil) != proven || re != nil && re.reason != reasonPostQuantumProxyUnproven {
			t.Errorf("%q: revive = %+v, want refused=%v with %s", image, re, !proven, reasonPostQuantumProxyUnproven)
		}
		if srv.refuseEgressPosture(context.Background(), run, types.SiteConfig{}, nil) || srv.reviveProxySettingRunnerRefusal(run, &proxy.Config{}) != nil {
			t.Errorf("%q: report was refused", image)
		}
		bound := run
		bound.RunnerID = &runnerID
		if srv.refuseEgressPosture(context.Background(), bound, requireSite, nil) {
			t.Errorf("%q: a runner's run was judged by the server's image, not its runner's caps", image)
		}

		if proven {
			continue // the MCP build goes on to its mint, which this server has no store for
		}
		fake := &fakeSiteConfigStore{cfg: requireSite}
		cfg := baseTestConfig(newHarness(t), fake)
		cfg.ProxyImage = image
		def := types.ComponentDefinition{MCP: &types.ComponentMCP{Launch: &types.ComponentMCPLaunch{}}}
		_, err := New(cfg).buildMCPSandbox(context.Background(), run, "img", mcpServer{key: "k", def: def}, mcpPolicy{}, mcpOwn{}, mcpTestRelaySHA)
		if !errors.Is(err, errPQProxyUnproven) {
			t.Errorf("%q: MCP build = %v, want errPQProxyUnproven before the mint", image, err)
		}
	}
}

// A move onto this server's own substrate asks moveServerPQRefusal before anything stops, and a stored require
// config reaches it (localStoredSpec carries the setting); a proven image refuses nothing and reads nothing.
func TestMoveOntoTheServerChecksThePostQuantumProxy(t *testing.T) {
	f, err := parser.ParseFile(token.NewFileSet(), "run_move_policy.go", nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	for _, d := range f.Decls {
		if fn, ok := d.(*ast.FuncDecl); ok && fn.Name.Name == "moveCapsRefusal" {
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if c, ok := n.(*ast.CallExpr); ok {
					if sel, ok := c.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "moveServerPQRefusal" {
						calls++
					}
				}
				return true
			})
		}
	}
	if calls != 1 {
		t.Fatalf("moveCapsRefusal calls moveServerPQRefusal %d times, want once (the server destination)", calls)
	}
	if got := localStoredSpec(proxy.Config{TLSPostQuantum: proxy.PostQuantumRequire}).ProxyConfig.TLSPostQuantum; got != proxy.PostQuantumRequire {
		t.Fatalf("a stored require config reads as %q", got)
	}
	cfg := baseTestConfig(newHarness(t), &fakeSiteConfigStore{})
	cfg.ProxyImage = runner.ReleaseProxyRepo + ":" + postQuantumProxyRelease
	srv := New(cfg)
	if rf := srv.moveServerPQRefusal(proxy.PostQuantumRequire); rf != nil {
		t.Fatalf("a proven image: %+v", rf)
	}
}

// A pooled run placed on a named executor of this deployment (RunnerPoolExecutor, no runner) starts its sidecar on
// one of the server's own substrates, so it is held to the server's image as an unpooled run is: refused at
// dispatch, at a revive and for an MCP sandbox on an unproven image, admitted on a proven one. A run bound to a
// connected runner whose caps carry tls_post_quantum is admitted whatever the server's image.
func TestPostQuantumRequirePooledExecutorRunNeedsTheServerImage(t *testing.T) {
	requireSite := withEgressBaseline(types.SiteConfig{}, egressBaselineBody{TLSPostQuantum: proxy.PostQuantumRequire})
	requireCfg := &proxy.Config{TLSPostQuantum: proxy.PostQuantumRequire}
	pool := uuid.New()
	for _, executor := range []string{"docker", "k8s"} {
		for image, proven := range map[string]bool{"wardyn-proxy:dev": false, runner.ReleaseProxyRepo + ":" + postQuantumProxyRelease: true} {
			h := newHarness(t)
			st := &dispatchFailStore{}
			srv := New(Config{Identity: h.idp, Audit: h.audit, Store: st, ProxyImage: image})
			run := types.AgentRun{ID: uuid.New(), State: types.RunStarting, RunnerPoolID: &pool, RunnerPoolExecutor: executor}
			if got := srv.refuseEgressPosture(context.Background(), run, requireSite, nil); got == proven || st.failed == proven {
				t.Errorf("%s on %q: dispatch refused=%v failed=%v, want refused=%v", executor, image, got, st.failed, !proven)
			}
			if re := srv.reviveProxySettingRunnerRefusal(run, requireCfg); (re == nil) != proven {
				t.Errorf("%s on %q: revive = %+v, want refused=%v", executor, image, re, !proven)
			}
			if proven {
				continue
			}
			cfg := baseTestConfig(newHarness(t), &fakeSiteConfigStore{cfg: requireSite})
			cfg.ProxyImage = image
			def := types.ComponentDefinition{MCP: &types.ComponentMCP{Launch: &types.ComponentMCPLaunch{}}}
			if _, err := New(cfg).buildMCPSandbox(context.Background(), run, "img", mcpServer{key: "k", def: def}, mcpPolicy{}, mcpOwn{}, mcpTestRelaySHA); !errors.Is(err, errPQProxyUnproven) {
				t.Errorf("%s on %q: MCP build = %v, want errPQProxyUnproven", executor, image, err)
			}
		}
	}

	// The control: a connected personal runner that carries the setting, on a server with an unproven image.
	h := newHarness(t)
	srv := New(Config{Identity: h.idp, Audit: h.audit, Store: &dispatchFailStore{}, ProxyImage: "wardyn-proxy:dev"})
	id := uuid.New()
	data, err := json.Marshal(runnerwire.Caps{Version: postQuantumProxyRelease, ProxySettings: []string{runnerwire.ProxySettingTLSPostQuantum}})
	if err != nil {
		t.Fatal(err)
	}
	sub := remote.New(id.String(), &capsTransport{online: true}, remote.Options{})
	sub.HandleEvent(runnerwire.Event{Kind: runnerwire.EventCaps, Data: data})
	srv.runnerStreams.subsMu.Lock()
	if srv.runnerStreams.subs == nil {
		srv.runnerStreams.subs = map[uuid.UUID]runnerEndpoint{}
	}
	srv.runnerStreams.subs[id] = runnerEndpoint{sub: sub, link: &remote.Link{}}
	srv.runnerStreams.subsMu.Unlock()
	bound := types.AgentRun{ID: uuid.New(), State: types.RunStarting, Placement: types.PlacementLocal, RunnerID: &id}
	if !srv.pqProxyProven(bound) || srv.refuseEgressPosture(context.Background(), bound, requireSite, nil) ||
		srv.reviveProxySettingRunnerRefusal(bound, requireCfg) != nil {
		t.Fatal("a connected runner that carries tls_post_quantum was refused")
	}
	gone := bound
	other := uuid.New()
	gone.RunnerID = &other
	if srv.pqProxyProven(gone) {
		t.Fatal("a runner not connected was taken as proven")
	}
}
