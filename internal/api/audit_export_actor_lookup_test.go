// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"errors"
	"net/http"
	"testing"
)

// An actor or target filter whose subject lookup fails before the first byte is the export's own 503
// audit_export_read_failed, with the fixed message and none of the lookup's error text; a malformed filter stays a
// 400.
func TestAuditExportSubjectLookupFailureIsTheReadFailure(t *testing.T) {
	cfg := baseTestConfig(newHarness(t), &pagerFake{})
	cfg.AuditUnsealer = actorTranslatorStub{err: errors.New("directory down")}
	srv := New(cfg)
	for _, query := range []string{"?actor=alice", "?target=alice"} {
		w := do(t, srv, http.MethodGet, "/api/v1/audit/export"+query, adminToken, "")
		b := wantReason(t, w, http.StatusServiceUnavailable, reasonAuditExportReadFailed)
		if b.Error != "the audit store could not be read; nothing was exported" {
			t.Errorf("%s: body %q, want the fixed message", query, w.Body)
		}
	}
	if w := do(t, srv, http.MethodGet, "/api/v1/audit/export?actor=alice&since=nope", adminToken, ""); w.Code != http.StatusBadRequest {
		t.Errorf("a malformed filter with a failing lookup = %d %s, want 400", w.Code, w.Body)
	}
}
