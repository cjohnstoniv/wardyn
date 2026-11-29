// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
)

// TestTimeRoute_AnAbortedRequestIsStillTimed: a handler that panics http.ErrAbortHandler, which the Recoverer
// re-panics to the server, is counted in wardyn_http_request_seconds under its route pattern, in the order
// routes.go installs the two.
func TestTimeRoute_AnAbortedRequestIsStillTimed(t *testing.T) {
	h := newHarness(t)
	r := chi.NewRouter()
	r.Use(h.srv.timeRoute)
	r.Use(middleware.Recoverer)
	const pattern = "/aborted/{id}"
	r.Get(pattern, func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) })
	func() {
		defer func() { _ = recover() }() // the abort reaches here, as it reaches net/http's server
		panicFails(t, r).ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/aborted/7", nil))
	}()
	w := do(t, h.srv, http.MethodGet, "/metrics", adminToken, "")
	if w.Code != http.StatusOK {
		t.Fatalf("/metrics = %d, want 200", w.Code)
	}
	want := `wardyn_http_request_seconds_count{route="` + pattern + `"} 1`
	if !strings.Contains(w.Body.String(), want) {
		t.Errorf("/metrics has no %q after an aborted request", want)
	}
}
