// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/store"
)

// A unit delete refused for live runs is a 409 with its own reason, which names how many.
func TestWriteUnitDeleteErrorLiveRunsIs409WithItsOwnReason(t *testing.T) {
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodDelete, "/api/v1/governance/units/x", nil)
	if !(&Server{}).writeUnitDeleteError(w, r, &store.ErrUnitHasLiveRuns{Count: 2}) {
		t.Fatal("the refusal was not answered")
	}
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), reasonGovernanceUnitHasLiveRuns) ||
		!strings.Contains(w.Body.String(), "2 live run(s)") {
		t.Errorf("answer = %d %s, want 409 %s naming 2 runs", w.Code, w.Body, reasonGovernanceUnitHasLiveRuns)
	}
}
