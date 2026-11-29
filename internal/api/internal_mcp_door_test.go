// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/spiffe/go-spiffe/v2/bundle/x509bundle"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// mcpDoorCall sends one request to the MCP door as it arrives off the internal listener, with cs the
// connection's TLS state (nil for none).
func mcpDoorCall(t *testing.T, srv *Server, rq mcpRequest, bearer string, cs *tls.ConnectionState) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(rq.method, rq.path, strings.NewReader(rq.body))
	r.Header.Set("Authorization", "Bearer "+bearer)
	r.TLS = cs
	w := httptest.NewRecorder()
	panicFails(t, srv.Handler()).ServeHTTP(deadlineRecorder{w}, r)
	return w
}

// mcpDoorRefusal is the refusal a door gate wrote, "" when the route's handler answered.
func mcpDoorRefusal(w *httptest.ResponseRecorder) string {
	switch r := mtlsReason(w.Body.Bytes()); r {
	case reasonInternalPeerRequired, reasonInternalPeerInvalid, reasonInternalPeerNotARun, reasonInternalPeerMismatch,
		reasonRunTokenPriorEpoch, reasonMCPSandboxUnknown, reasonInvalidRunToken:
		return r
	}
	return ""
}

// TestMCPDoorRunCertificate: with WARDYN_INTERNAL_MTLS on, an MCP proxy's token is held to the run's
// certificate as internalAuth holds the agent's, on each of its five routes and after the bearer: no
// certificate, one that does not verify, one that is not a run's and another run's are each refused with
// their auth.fail row, and the run's own is served.
func TestMCPDoorRunCertificate(t *testing.T) {
	ca, stranger := newMTLSCA(t, mtlsTrustDomain), newMTLSCA(t, mtlsTrustDomain)
	f := newMCPAuthFixtureWith(t, func(cfg *Config, _ *mcpAuthFixture) {
		cfg.InternalMTLS = &InternalMTLS{Bundles: &mtlsBundles{Source: x509bundle.NewSet(ca.bundle())}, TrustDomain: mtlsTrustDomain}
	})
	now := time.Now().UTC()
	leaf := func(c *mtlsCA, id string) *tls.ConnectionState {
		return mtlsState(mtlsLeaf(t, c, id, now.Add(-time.Minute), now.Add(time.Hour)))
	}
	other := mcpProxyToken(t, f.h, uuid.New())
	for _, tc := range []struct {
		name   string
		cs     *tls.ConnectionState
		code   int
		reason string
	}{
		{"no TLS state", nil, http.StatusUnauthorized, reasonInternalPeerRequired},
		{"TLS with no certificate", &tls.ConnectionState{Version: tls.VersionTLS13}, http.StatusUnauthorized, reasonInternalPeerRequired},
		{"a certificate that does not verify", leaf(stranger, f.tokID.SPIFFEID), http.StatusUnauthorized, reasonInternalPeerInvalid},
		{"a certificate that is not a run's", leaf(ca, "spiffe://"+mtlsTrustDomain+"/wardyn/control-plane"), http.StatusForbidden, reasonInternalPeerNotARun},
		{"another run's certificate", leaf(ca, other.SPIFFEID), http.StatusForbidden, reasonInternalPeerMismatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, rq := range f.fiveRequests() {
				w := mcpDoorCall(t, f.srv, rq, f.tok, tc.cs)
				if w.Code != tc.code || mtlsReason(w.Body.Bytes()) != tc.reason {
					t.Errorf("%s %s = %d %s, want %d %s", rq.method, rq.path, w.Code, w.Body.String(), tc.code, tc.reason)
				}
			}
			if authFailRows(f.h, tc.reason) == 0 {
				t.Errorf("no auth.fail row with reason %s", tc.reason)
			}
		})
	}
	t.Run("the bearer is checked first", func(t *testing.T) {
		w := mcpDoorCall(t, f.srv, f.fiveRequests()[0], f.tok+"x", nil)
		if w.Code != http.StatusUnauthorized || mtlsReason(w.Body.Bytes()) != reasonInvalidRunToken {
			t.Fatalf("a bad bearer with no certificate = %d %s, want 401 %s", w.Code, w.Body.String(), reasonInvalidRunToken)
		}
	})
	t.Run("the run's own certificate", func(t *testing.T) {
		for _, rq := range f.fiveRequests() {
			if w := mcpDoorCall(t, f.srv, rq, f.tok, leaf(ca, f.tokID.SPIFFEID)); mcpDoorRefusal(w) != "" {
				t.Errorf("%s %s = %d %s, want served", rq.method, rq.path, w.Code, w.Body.String())
			}
		}
	})
}

// TestMCPDoorStoppedPauseRefusesToken: while the run is paused with its agent stopped, its MCP proxy's token is
// of the epoch before the pause, so each MCP route but the decision report answers 401 run_token_prior_epoch with
// its auth.fail row; a run whose Resume is starting it, and a live run, are served.
func TestMCPDoorStoppedPauseRefusesToken(t *testing.T) {
	at := time.Now().UTC()
	for _, c := range []struct {
		name    string
		reason  types.PauseReason
		refused bool
	}{
		{"stopped", types.PauseStopped, true},
		{"resuming", types.PauseResuming, false},
		{"not paused", "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			run := types.AgentRun{State: types.RunRunning, UpdatedAt: at, PausedReason: c.reason}
			if c.reason != "" {
				run.PausedAt = &at
			}
			f := newMCPAuthFixtureWith(t, func(cfg *Config, _ *mcpAuthFixture) {
				cfg.Store = mcpRunStateStore{mcpAuthStore: cfg.Store.(mcpAuthStore), run: run}
			})
			for _, rq := range f.fiveRequests() {
				w := mcpDoorCall(t, f.srv, rq, f.tok, nil)
				exempt := rq.path == mcpDecisionsPath
				if c.refused && !exempt {
					if w.Code != http.StatusUnauthorized || mtlsReason(w.Body.Bytes()) != reasonRunTokenPriorEpoch {
						t.Errorf("%s %s = %d %s, want 401 %s", rq.method, rq.path, w.Code, w.Body.String(), reasonRunTokenPriorEpoch)
					}
					continue
				}
				if r := mcpDoorRefusal(w); r != "" {
					t.Errorf("%s %s refused %s (%d), want served", rq.method, rq.path, r, w.Code)
				}
			}
			if got := authFailRows(f.h, reasonRunTokenPriorEpoch); (got > 0) != c.refused {
				t.Errorf("auth.fail rows with %s = %d, want them only for a stopped pause", reasonRunTokenPriorEpoch, got)
			}
		})
	}
}

// mcpProxyTokenOf is the MCP token in the proxy config of the fixture's last created sandbox.
func (f *mcpDispatchFixture) mcpProxyTokenOf(t *testing.T) string {
	t.Helper()
	var pc proxy.Config
	if err := json.Unmarshal(f.lastMCPSpec().ProxyConfig, &pc); err != nil || pc.RunToken == "" {
		t.Fatalf("the last MCP proxy config holds no token: %v", err)
	}
	return pc.RunToken
}

// mcpApprovalRead is a request the MCP door serves to its handler when every gate passes.
var mcpApprovalRead = mcpRequest{http.MethodGet, mcpApprovalsPath + "/" + uuid.NewString(), ""}

// TestStoppedPauseCutsMCPTokenUntilResume: a stopped pause ends the run's MCP server; while it holds, the server's
// token is refused (run_token_prior_epoch) and a person's Restart creates nothing. Resume re-creates the server under
// a fresh token, which is served, and the token from before the pause matches no row again (mcp_sandbox_unknown),
// where a revive after a loss keeps serving it until the grace.
func TestStoppedPauseCutsMCPTokenUntilResume(t *testing.T) {
	f := newMCPReviveFixture(t, false)
	f.srv.cfg.Approvals = newHarness(t).approvals // the approval read the door serves answers not found
	before := f.mcpProxyTokenOf(t)
	if w := mcpDoorCall(t, f.srv, mcpApprovalRead, before, nil); mcpDoorRefusal(w) != "" {
		t.Fatalf("control: the live server's token = %d %s, want served", w.Code, w.Body.String())
	}
	at := time.Now().UTC()
	f.setRun(func(r *types.AgentRun, _ *types.RunState) { r.PausedAt, r.PausedReason = &at, types.PauseStopped })
	f.srv.endRunMCPSandboxes(context.Background(), f.run.ID, mcpEndPaused) // what pauseStop does (TestPauseStopEndsMCPServers)
	if w := mcpDoorCall(t, f.srv, mcpApprovalRead, before, nil); w.Code != http.StatusUnauthorized || mtlsReason(w.Body.Bytes()) != reasonRunTokenPriorEpoch {
		t.Fatalf("during the pause the token = %d %s, want 401 %s", w.Code, w.Body.String(), reasonRunTokenPriorEpoch)
	}
	creates := f.sbx.count("create")
	if w := f.mcpRouteCall(t, f.srv.handleRestartRunMCPServer, http.MethodPost, "files", "restart"); w.Code != http.StatusConflict ||
		mtlsReason(w.Body.Bytes()) != reasonMCPSandboxRunEnded || f.sbx.count("create") != creates {
		t.Fatalf("a Restart during the pause = %d %s, creates %d, want 409 %s and none", w.Code, w.Body.String(),
			f.sbx.count("create")-creates, reasonMCPSandboxRunEnded)
	}

	resumed := time.Now().UTC().Add(time.Second)
	f.setRun(func(r *types.AgentRun, _ *types.RunState) { r.PausedAt, r.PausedReason = &resumed, types.PauseResuming })
	f.revivePhase(t, withPauseResume(context.Background()), context.Background(), true, false)
	row := f.st.mcpRowsMem.get(0)
	if row.State != store.MCPSandboxStarting || row.PrevCPTokenUntil == nil || row.PrevCPTokenUntil.After(time.Unix(0, 0)) {
		t.Fatalf("row after the Resume %+v, want starting with its old token lapsed", row)
	}
	fresh := f.mcpProxyTokenOf(t)
	f.setRun(func(r *types.AgentRun, _ *types.RunState) { r.PausedAt, r.PausedReason = nil, "" })
	f.pass()
	if w := mcpDoorCall(t, f.srv, mcpApprovalRead, fresh, nil); fresh == before || mcpDoorRefusal(w) != "" {
		t.Fatalf("the resumed server's token = %d %s (fresh %v), want a new one served", w.Code, w.Body.String(), fresh != before)
	}
	for _, rq := range append([]mcpRequest{mcpApprovalRead}, (&mcpAuthFixture{grant: f.keyID}).fiveRequests()...) {
		if w := mcpDoorCall(t, f.srv, rq, before, nil); w.Code != http.StatusForbidden || mtlsReason(w.Body.Bytes()) != reasonMCPSandboxUnknown {
			t.Errorf("after the Resume the old token on %s %s = %d %s, want 403 %s", rq.method, rq.path, w.Code, w.Body.String(), reasonMCPSandboxUnknown)
		}
	}

	t.Run("a revive after a loss keeps the old token until the grace", func(t *testing.T) {
		g := newMCPReviveFixture(t, false)
		g.loseRows()
		g.revive(t, false, false)
		if row := g.st.mcpRowsMem.get(0); row.PrevCPTokenUntil == nil || !row.PrevCPTokenUntil.After(time.Now()) {
			t.Fatalf("row %+v, want its old token kept until the grace", row)
		}
	})
}
