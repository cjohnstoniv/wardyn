// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestDataOutLeavesTheVMDesktopOpen: under review or blocked the built-in VM desktop opens, writes nothing and
// leaves no deny row, while any other web app is still refused.
func TestDataOutLeavesTheVMDesktopOpen(t *testing.T) {
	for _, rule := range []types.TransferRule{types.TransferReview, types.TransferBlocked} {
		t.Run(string(rule), func(t *testing.T) {
			h := newUIHarness(t, okBackend())
			h.store.putEffectivePolicy(h.run.ID, types.RunPolicySpec{DataOut: rule})
			r := httptest.NewRequest(http.MethodPost, "/api/v1/runs/"+h.run.ID.String()+"/ui/"+uiDesktopAppName+"/session", nil)
			w := httptest.NewRecorder()
			if h.srv.refuseAppDataOut(w, r, h.run, uiDesktopAppName) || w.Body.Len() != 0 {
				t.Fatalf("the VM desktop under %s was refused: %d %s", rule, w.Code, w.Body)
			}
			if rows := h.audit.auditRows("run.data_out.deny", "denied"); len(rows) != 0 {
				t.Errorf("run.data_out.deny rows = %+v, want none", rows)
			}
			w = httptest.NewRecorder()
			if !h.srv.refuseAppDataOut(w, r, h.run, "code") || w.Code != http.StatusForbidden {
				t.Errorf("a web app under %s: refused %d, want 403", rule, w.Code)
			}
		})
	}
}
