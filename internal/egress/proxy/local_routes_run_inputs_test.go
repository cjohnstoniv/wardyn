// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
)

func TestBrokerRunInput_RelaysWithRunToken(t *testing.T) {
	runID, inputID := uuid.NewString(), uuid.NewString()
	for _, tc := range []struct{ name, rest, body string }{
		{"manifest", runID, inputID + "\t3\tsum\tname\n"},
		{"bytes", runID + "/" + inputID, "abc"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotAuth, gotPath, gotMethod string
			cp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotAuth, gotPath, gotMethod = r.Header.Get("Authorization"), r.URL.Path, r.Method
				_, _ = w.Write([]byte(tc.body))
			}))
			defer cp.Close()
			p, buf := newLocalRouteProxy(t, "http://wardynd.test:8080", "RUNTOK", upstreamAddr(cp), nil, nil)
			p.runInputs = true
			req := mustLocalReq(t, http.MethodGet, routeRunInputs+tc.rest, nil)
			req.Header.Set("Authorization", "Bearer SANDBOX-SMUGGLED")
			rec := httptest.NewRecorder()
			p.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK || rec.Body.String() != tc.body {
				t.Fatalf("answer = %d %q, want 200 %q", rec.Code, rec.Body.String(), tc.body)
			}
			if gotAuth != "Bearer RUNTOK" || gotMethod != http.MethodGet || gotPath != "/api/v1/internal/run-inputs/"+tc.rest {
				t.Fatalf("control plane saw %s %s with %q", gotMethod, gotPath, gotAuth)
			}
			if d := lastDecision(t, buf); d.RuleSource != ruleSourceRunInput || d.Decision != egress.Allow {
				t.Fatalf("decision = %+v, want %s allow", d, ruleSourceRunInput)
			}
		})
	}
}

func TestBrokerRunInput_BadIDs404(t *testing.T) {
	called := false
	cp := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
	defer cp.Close()
	p, _ := newLocalRouteProxy(t, "http://wardynd.test:8080", "RUNTOK", upstreamAddr(cp), nil, nil)
	p.runInputs = true
	id := uuid.NewString()
	for _, rest := range []string{"", "x", id + "/", id + "/x", id + "/" + id + "/" + id, "../" + id, id + "/..%2f" + id} {
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, mustLocalReq(t, http.MethodGet, routeRunInputs+rest, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("%q answered %d, want 404", rest, rec.Code)
		}
	}
	if called {
		t.Error("a malformed path reached the control plane")
	}
}

// An MCP sandbox's proxy serves neither the manifest nor the bytes of a run's inputs: it answers the unknown-route 404
// and never reaches the control plane, so a server behind it cannot read what the run's task was given.
func TestBrokerRunInput_RefusedOnMCPProxy(t *testing.T) {
	reached := false
	var mu sync.Mutex
	// The proxy's own token renewer also calls the control plane; only a run-inputs call counts as the route reaching it.
	cp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v1/internal/run-inputs/") {
			mu.Lock()
			reached = true
			mu.Unlock()
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	t.Cleanup(cp.Close)
	runID, inputID := uuid.NewString(), uuid.NewString()
	cfg, err := LoadConfigBytes(fmt.Appendf(nil, `{"run_id":%q,"control_plane_url":%q,"run_token":"t","control_plane_audience":"wardyn-mcp-sandbox",`+
		`"mcp_relay_inbound":{"listen":"10.77.0.5:3130","token_sha256":"`+mcpRelayDigest+`","upstream":"10.88.0.3:8765"}}`, uuid.New(), cp.URL))
	if err != nil {
		t.Fatal(err)
	}
	noDial := func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("no network in this test")
	}
	srv, err := newServer(context.Background(), cfg, cp.Client(), &bytes.Buffer{}, serverHooks{dial: noDial, res: publicResolver{}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
	for _, rest := range []string{runID, runID + "/" + inputID} {
		rec := httptest.NewRecorder()
		srv.http.Handler.ServeHTTP(rec, mustLocalReq(t, http.MethodGet, routeRunInputs+rest, nil))
		if rec.Code != http.StatusNotFound || rec.Body.String() != "unknown brokered route\n" {
			t.Errorf("GET %s%s = %d %q, want 404 unknown brokered route", routeRunInputs, rest, rec.Code, rec.Body.String())
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if reached {
		t.Error("the control plane was reached through an MCP sandbox's proxy")
	}
}

// A proxy of a run created without inputs has no such door: the route answers 404 and the control plane is never asked.
func TestBrokerRunInput_404WithoutRunInputs(t *testing.T) {
	called := false
	cp := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { called = true }))
	defer cp.Close()
	p, _ := newLocalRouteProxy(t, "http://wardynd.test:8080", "RUNTOK", upstreamAddr(cp), nil, nil)
	p.runInputs = false
	runID := uuid.NewString()
	for _, rest := range []string{runID, runID + "/" + uuid.NewString()} {
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, mustLocalReq(t, http.MethodGet, routeRunInputs+rest, nil))
		if rec.Code != http.StatusNotFound {
			t.Errorf("%q answered %d, want 404", rest, rec.Code)
		}
	}
	if called {
		t.Error("a run without inputs reached the control plane")
	}
}
