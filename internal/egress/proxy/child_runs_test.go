// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
)

// childRunCP records the child-run calls that reach a stand-in control plane. The proxy's own token renewer also
// calls it, so only paths under the internal child-run route are kept.
type childRunCP struct {
	mu    sync.Mutex
	calls []childRunCall
}

type childRunCall struct{ method, path, auth, body string }

func (c *childRunCP) handler(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/v1/internal/runs/children") {
		b, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		c.calls = append(c.calls, childRunCall{r.Method, r.URL.Path, r.Header.Get("Authorization"), string(b)})
		c.mu.Unlock()
	}
	_, _ = w.Write([]byte(`{}`))
}

func (c *childRunCP) seen() []childRunCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]childRunCall(nil), c.calls...)
}

func newChildRunProxy(t *testing.T) (*Proxy, *childRunCP, func()) {
	t.Helper()
	cp := &childRunCP{}
	srv := httptest.NewServer(http.HandlerFunc(cp.handler))
	p, _ := newLocalRouteProxy(t, "http://wardynd.test:8080", "RUNTOK", upstreamAddr(srv), nil, nil)
	return p, cp, srv.Close
}

func TestChildRunStartRelaysBodyWithRunToken(t *testing.T) {
	cp := &childRunCP{}
	srv := httptest.NewServer(http.HandlerFunc(cp.handler))
	defer srv.Close()
	p, buf := newLocalRouteProxy(t, "http://wardynd.test:8080", "RUNTOK", upstreamAddr(srv), nil, nil)
	const body = `{"task":"summarise","x":[1, 2]}`
	req := mustLocalReq(t, http.MethodPost, routeChildRuns, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer SANDBOX-SMUGGLED")
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("answer = %d, want 200", rec.Code)
	}
	got := cp.seen()
	if len(got) != 1 {
		t.Fatalf("control plane saw %d child-run calls, want 1", len(got))
	}
	if g := got[0]; g.method != http.MethodPost || g.path != "/api/v1/internal/runs/children" ||
		g.body != body || g.auth != "Bearer RUNTOK" {
		t.Fatalf("control plane saw %+v", g)
	}
	if d := lastDecision(t, buf); d.RuleSource != ruleSourceChildRun || d.Decision != egress.Allow {
		t.Fatalf("decision = %+v, want %s allow", d, ruleSourceChildRun)
	}
}

func TestChildRunStatusAndKillPaths(t *testing.T) {
	p, cp, closeCP := newChildRunProxy(t)
	defer closeCP()
	id := uuid.NewString()
	for _, tc := range []struct{ method, path, want string }{
		{http.MethodGet, routeChildRuns + "/" + id, "/api/v1/internal/runs/children/" + id},
		{http.MethodPost, routeChildRuns + "/" + id + "/kill", "/api/v1/internal/runs/children/" + id + "/kill"},
	} {
		before := len(cp.seen())
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, mustLocalReq(t, tc.method, tc.path, nil))
		got := cp.seen()
		if rec.Code != http.StatusOK || len(got) != before+1 {
			t.Fatalf("%s %s answered %d with %d new calls", tc.method, tc.path, rec.Code, len(got)-before)
		}
		if g := got[len(got)-1]; g.method != tc.method || g.path != tc.want || g.auth != "Bearer RUNTOK" || g.body != "" {
			t.Fatalf("%s %s: control plane saw %+v, want path %s", tc.method, tc.path, g, tc.want)
		}
	}
}

func TestChildRunRefusesBadPaths(t *testing.T) {
	p, cp, closeCP := newChildRunProxy(t)
	defer closeCP()
	id := uuid.NewString()
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, routeChildRuns + "/x"},
		{http.MethodGet, routeChildRuns + "/../" + id},
		{http.MethodPost, routeChildRuns + "/" + id + "/kill/extra"},
		{http.MethodPost, routeChildRuns + "/" + id + "/other"},
		{http.MethodPost, routeChildRuns + "/" + id},
		{http.MethodGet, routeChildRuns},
		{http.MethodGet, routeChildRuns + "/" + id + "/kill"},
		{http.MethodPost, routeChildRuns + "/"},
	} {
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, mustLocalReq(t, tc.method, tc.path, strings.NewReader("{}")))
		if rec.Code != http.StatusNotFound {
			t.Errorf("%s %s answered %d, want 404", tc.method, tc.path, rec.Code)
		}
	}
	if got := cp.seen(); len(got) != 0 {
		t.Errorf("a refused path reached the control plane: %+v", got)
	}
}

func TestChildRunBodyCap(t *testing.T) {
	cp := &childRunCP{}
	srv := httptest.NewServer(http.HandlerFunc(cp.handler))
	defer srv.Close()
	p, buf := newLocalRouteProxy(t, "http://wardynd.test:8080", "RUNTOK", upstreamAddr(srv), nil, nil)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, mustLocalReq(t, http.MethodPost, routeChildRuns, strings.NewReader(strings.Repeat("a", maxChildRunBody+1))))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("answer = %d, want 413", rec.Code)
	}
	if d := lastDecision(t, buf); d.RuleSource != ruleSourceChildRun || d.Decision != egress.Deny {
		t.Fatalf("decision = %+v, want %s deny", d, ruleSourceChildRun)
	}
	if got := cp.seen(); len(got) != 0 {
		t.Errorf("an oversize body was forwarded: %+v", got)
	}
}
