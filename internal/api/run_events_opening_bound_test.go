// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"
)

// TestRunEvents_OpeningBoundCoversAStalledBearerRead: an issuer portal's event stream bounds its opening from the
// bearer read, so a stalled read ends at the bound and answers the retryable 503, not after the client gives up.
func TestRunEvents_OpeningBoundCoversAStalledBearerRead(t *testing.T) {
	h := newExchHarness(t)
	d, cred := h.seedPortal(nil)
	tok, _ := portalToken(t, h.exchange(t, d.ID, cred, "subject-token", nil))

	issuerAdmitWaitNS.Store(int64(100 * time.Millisecond))
	t.Cleanup(func() { issuerAdmitWaitNS.Store(0) })
	h.ps.byRawHook = func(ctx context.Context) { <-ctx.Done() }

	// The request's own context ends after 3 s, so a read that is never bounded fails the test instead of hanging it.
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	r := httptest.NewRequest(http.MethodGet, "/api/v1/runs/"+uuid.NewString()+"/events", nil).WithContext(ctx)
	r.Header.Set("Authorization", "Bearer "+tok)
	r.Host, r.RemoteAddr = "127.0.0.1", "127.0.0.1:54321"
	handler := panicFails(t, h.srv.Handler())
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		done <- w
	}()
	select {
	case w := <-done:
		var body struct {
			Reason string `json:"reason"`
		}
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		if w.Code != http.StatusServiceUnavailable || body.Reason != reasonTokenLookupUnavailable {
			t.Fatalf("stalled bearer read = %d %s, want 503 %s", w.Code, w.Body.String(), reasonTokenLookupUnavailable)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the stalled bearer read was not ended by the opening bound within 2 s")
	}
}
