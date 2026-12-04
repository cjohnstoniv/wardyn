// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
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
			if srv.refuseUnreadEgressPosture(context.Background(), run, nil) {
				t.Fatal("a readable site configuration was refused")
			}
			if !srv.refuseUnreadEgressPosture(context.Background(), run, errors.New("pool is down")) || !st.failed {
				t.Fatal("an unreadable site configuration did not fail the run")
			}
			rows := govCovAudits(h, "run.dispatch")
			if len(rows) != 1 || rows[0].Outcome != "failure" || !strings.Contains(string(rows[0].Data), `"reason":"`+reasonRosterUnreadable+`"`) {
				t.Fatalf("run.dispatch rows = %+v, want one failure naming %s", rows, reasonRosterUnreadable)
			}
		})
	}
}

// dispatchRun refuses on the read itself, before the proxy config takes the posture.
func TestDispatchRunChecksThePostureRightAfterTheRead(t *testing.T) {
	src, err := os.ReadFile("runs_dispatch.go")
	if err != nil {
		t.Fatal(err)
	}
	body := string(src)
	read := strings.Index(body, "siteCfg, siteCfgErr := s.siteConfigForDispatch(ctx)")
	check := strings.Index(body, "if s.refuseUnreadEgressPosture(ctx, run, siteCfgErr) {")
	use := strings.Index(body, "TLSPostQuantum: siteCfg.EgressPostQuantum()")
	if read < 0 || check < 0 || use < 0 || strings.Count(body, "s.siteConfigForDispatch(ctx)") != 1 ||
		strings.TrimSpace(body[read+len("siteCfg, siteCfgErr := s.siteConfigForDispatch(ctx)"):check]) != "" || check > use {
		t.Fatal("dispatchRun must refuse an unread posture on the line after its one site-config read, before the proxy config")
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
