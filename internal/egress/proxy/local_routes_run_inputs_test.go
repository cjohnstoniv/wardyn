// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"net/http"
	"net/http/httptest"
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
