// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/egress"
)

// A ref-scoped answer whose filter read its closing flush is a complete transfer even when the forge then keeps its
// stream open: the bounded read-on closes the body, and the row still records that the client got the whole answer,
// with every byte the forge sent.
func TestRefScopeTransferCompleteWhenForgeHoldsOpen(t *testing.T) {
	for name, tc := range map[string]struct {
		answer string
		ask    func(h *refScopeHarness) *httptest.ResponseRecorder
	}{
		"ls-refs": {lsRefsLines(tipMain + " refs/heads/main"), func(h *refScopeHarness) *httptest.ResponseRecorder {
			return h.post(v2Request("ls-refs", v2Caps, []string{"symrefs"}), "version=2", nil)
		}},
		"push advert": {pushAdvert(tipMain + " refs/heads/main"), func(h *refScopeHarness) *httptest.ResponseRecorder {
			return h.receiveAdvert("version=2")
		}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newRefScopeHarness(t, scopeMainRelease, func(forgeReq) (int, string) { return http.StatusOK, tc.answer })
			h.forge.holdOpen(t)
			rec := tc.ask(h)
			if rec.Code != http.StatusOK || rec.Body.Len() == 0 {
				t.Fatalf("answer = %d with %d bytes, want the filtered answer", rec.Code, rec.Body.Len())
			}
			rows := transferRows(t, h.buf)
			if len(rows) != 1 {
				t.Fatalf("transfer rows = %+v, want one", rows)
			}
			got := rows[0].GitTransfer
			if got.Ending != egress.GitTransferComplete || got.AuditOutcome() == "failure" || got.BytesIn != int64(len(tc.answer)) {
				t.Fatalf("transfer = %+v (outcome %q), want complete with the %d bytes the forge sent", *got, got.AuditOutcome(), len(tc.answer))
			}
		})
	}
}
