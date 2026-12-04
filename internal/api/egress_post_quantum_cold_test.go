// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Every cold path (a revive, a move onto the server, an MCP sandbox made again) runs on the floor pqColdFloor
// gives, over (site read ok/failed) x (stored ""/require) x (site report/require) x (image proven/unproven):
// a failed read refuses with roster_unreadable; else the floor is require when either is, and a require floor
// on an unproven server image refuses with post_quantum_proxy_unproven, before any claim, mint or stop.
func TestPostQuantumColdPathsTable(t *testing.T) {
	proven := runner.ReleaseProxyRepo + ":" + postQuantumProxyRelease
	requireSite := withEgressBaseline(types.SiteConfig{}, egressBaselineBody{TLSPostQuantum: proxy.PostQuantumRequire})
	for _, readOK := range []bool{true, false} {
		for _, stored := range []string{"", proxy.PostQuantumRequire} {
			for _, siteReq := range []bool{false, true} {
				for _, image := range []string{proven, "wardyn-proxy:dev"} {
					name := fmt.Sprintf("read=%v stored=%q site_require=%v image=%s", readOK, stored, siteReq, image)
					site := types.SiteConfig{}
					if siteReq {
						site = requireSite
					}
					fake := &fakeSiteConfigStore{cfg: site}
					if !readOK {
						fake.getErr = errors.New("pool is down")
					}
					cfg := baseTestConfig(newHarness(t), fake)
					cfg.ProxyImage = image
					srv := New(cfg)
					run := types.AgentRun{ID: uuid.New(), State: types.RunRunning}
					floor := ""
					if stored != "" || siteReq {
						floor = proxy.PostQuantumRequire
					}
					want := ""
					switch {
					case !readOK:
						want = reasonRosterUnreadable
					case floor != "" && image != proven:
						want = reasonPostQuantumProxyUnproven
					}

					pc := &proxy.Config{TLSPostQuantum: stored}
					re := srv.reviveEgressPosture(context.Background(), run, pc)
					if got := reasonOfRevive(re); got != want || want == "" && pc.TLSPostQuantum != floor {
						t.Errorf("revive %s: reason %q setting %q, want %q %q", name, got, pc.TLSPostQuantum, want, floor)
					}

					if readOK {
						if got := pqColdFloor(stored, site); got != floor {
							t.Errorf("move floor %s: %q, want %q", name, got, floor)
						}
						if got := reasonOfMove(srv.moveServerPQRefusal(floor)); got != want {
							t.Errorf("move %s: reason %q, want %q", name, got, want)
						}
					} else if _, rf, err := srv.movePQFloor(context.Background(), run); err != nil || reasonOfMove(rf) != want {
						t.Errorf("move %s: %+v %v, want %q", name, rf, err, want)
					}

					if want == "" {
						continue // the MCP build goes on to its mint, which this server has no store for
					}
					def := types.ComponentDefinition{MCP: &types.ComponentMCP{Launch: &types.ComponentMCPLaunch{}}}
					_, err := srv.buildMCPSandbox(context.Background(), run, "img", mcpServer{key: "k", def: def}, mcpPolicy{pq: mcpPQOf{stored: stored}}, mcpOwn{}, mcpTestRelaySHA)
					wantErr := errPQProxyUnproven
					if !readOK {
						wantErr = errEgressPostureUnread
					}
					if !errors.Is(err, wantErr) || !readOK && !errors.Is(err, errMCPSandboxStore) {
						t.Errorf("MCP %s: %v, want %v", name, err, wantErr)
					}
				}
			}
		}
	}
}

func reasonOfRevive(re *reviveError) string {
	if re == nil {
		return ""
	}
	return re.reason
}

func reasonOfMove(rf *moveRefusal) string {
	if rf == nil {
		return ""
	}
	return rf.reason
}

// A person's Restart of an MCP server on an unproven server image, once the organisation requires post-quantum
// egress, answers 409 post_quantum_proxy_unproven and makes nothing; the watcher's restart fails the row with that
// cause. On a proven image the restart's proxy is raised to require.
func TestMCPRestartUnderRequireNeedsAProvenProxy(t *testing.T) {
	requireSite := withEgressBaseline(types.SiteConfig{}, egressBaselineBody{TLSPostQuantum: proxy.PostQuantumRequire})

	f := newMCPRestartFixture(t)
	f.srv.cfg.ProxyImage = "wardyn-proxy:dev"
	f.st.site = requireSite
	w := f.mcpRouteCall(t, f.srv.handleRestartRunMCPServer, http.MethodPost, "files", "restart")
	if w.Code != http.StatusConflict || errorReason(w) != reasonPostQuantumProxyUnproven || f.sbx.count("create") != 1 {
		t.Fatalf("restart = %d %s, creates %d; want 409 %s and none", w.Code, w.Body.String(), f.sbx.count("create"), reasonPostQuantumProxyUnproven)
	}

	f = newMCPRestartFixture(t)
	f.srv.cfg.ProxyImage = "wardyn-proxy:dev"
	f.st.site = requireSite
	f.crash()
	f.pass()
	if row := f.st.mcpRowsMem.get(0); row.State != store.MCPSandboxFailed || row.LastCause != reasonPostQuantumProxyUnproven || f.sbx.count("create") != 1 {
		t.Fatalf("auto restart: row %s (%q), creates %d; want failed with %s and none", row.State, row.LastCause, f.sbx.count("create"), reasonPostQuantumProxyUnproven)
	}

	f = newMCPRestartFixture(t)
	f.srv.cfg.ProxyImage = runner.ReleaseProxyRepo + ":" + postQuantumProxyRelease
	f.st.site = requireSite
	f.crash()
	f.pass()
	row := f.st.mcpRowsMem.get(0)
	if row.State != store.MCPSandboxReady || f.sbx.count("create") != 2 {
		t.Fatalf("proven image: row %s, creates %d; want it restarted", row.State, f.sbx.count("create"))
	}
	if cfg, err := f.srv.openMCPProxyConfig(row); err != nil || cfg.TLSPostQuantum != proxy.PostQuantumRequire {
		t.Fatalf("restarted proxy config: %q, %v; want require", cfg.TLSPostQuantum, err)
	}
}

// A revive's config is raised and checked in reviveSourceConfig, before its claim, through reviveEgressPosture.
func TestReviveSourceConfigRaisesThePostQuantumFloor(t *testing.T) {
	src, err := os.ReadFile("run_revive.go")
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(src), "s.reviveEgressPosture(ctx, run, s.reviveADOSignIn(run, cfg))"); n != 1 {
		t.Fatalf("run_revive.go calls reviveEgressPosture on the revived config %d times, want once", n)
	}
}
