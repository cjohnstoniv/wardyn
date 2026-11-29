// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// failingAuditRecorder fails every row without spooling it: the row is lost.
type failingAuditRecorder struct{}

func (failingAuditRecorder) Record(context.Context, types.AuditEvent) error {
	return errors.New("the audit store is down")
}

// TestDecisionLatency_OnlyAcceptedRowsAreTimed: a decision whose audit row was not accepted answers 503 and is
// not in wardyn_egress_decision_record_seconds; one the audit spool holds, and one written, answer 202
// (answerDecisionPost) and are.
func TestDecisionLatency_OnlyAcceptedRowsAreTimed(t *testing.T) {
	post := func(h *harness) int {
		t.Helper()
		body, _ := json.Marshal(egress.DecisionLog{
			Request:  egress.Request{Host: "allowed.test", Port: 443, Method: http.MethodConnect, Time: time.Now().Add(-time.Second)},
			Decision: egress.Allow, RuleSource: "policy:allowed",
		})
		return do(t, h.srv, http.MethodPost, "/api/v1/internal/decisions", h.mintRunToken(t, uuid.New()), string(body)).Code
	}
	counted := func(h *harness) bool {
		t.Helper()
		w := do(t, h.srv, http.MethodGet, "/metrics", adminToken, "")
		return strings.Contains(w.Body.String(), `wardyn_egress_decision_record_seconds_count{decision="allow"} 1`)
	}
	for _, tc := range []struct {
		name     string
		recorder audit.Recorder
		wantCode int
		want     bool
	}{
		{"row not accepted", failingAuditRecorder{}, http.StatusServiceUnavailable, false},
		{"row held by the spool", &spoolOnlyRecorder{}, http.StatusAccepted, true},
		{"row written", nil, http.StatusAccepted, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			if tc.recorder != nil {
				h.srv.cfg.Audit = tc.recorder
			}
			if code := post(h); code != tc.wantCode {
				t.Fatalf("decision post = %d, want %d", code, tc.wantCode)
			}
			if got := counted(h); got != tc.want {
				t.Errorf("decision counted = %v, want %v", got, tc.want)
			}
		})
	}
}
