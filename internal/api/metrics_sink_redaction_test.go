// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"net/http"
	"strings"
	"testing"
)

// TestMetricsSinkRedactionConfig: no series without audit sinks, and one series per sink with its rules' digest.
func TestMetricsSinkRedactionConfig(t *testing.T) {
	h := newHarness(t)
	w := do(t, New(baseTestConfig(h, nil)), http.MethodGet, "/metrics", adminToken, "")
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), "wardyn_audit_sink_redaction_config") {
		t.Fatalf("/metrics = %d, with the redaction gauge present with no sinks:\n%s", w.Code, w.Body)
	}
	cfg := baseTestConfig(h, nil)
	cfg.AuditSinkRedaction = map[string]string{"webhook": "0123456789ab", "file": "none"}
	body := do(t, New(cfg), http.MethodGet, "/metrics", adminToken, "").Body.String()
	for _, want := range []string{
		"# TYPE wardyn_audit_sink_redaction_config gauge\n",
		"\nwardyn_audit_sink_redaction_config{sink=\"file\",digest=\"none\"} 1\n",
		"\nwardyn_audit_sink_redaction_config{sink=\"webhook\",digest=\"0123456789ab\"} 1\n",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("/metrics body missing %q:\n%s", want, body)
		}
	}
}
