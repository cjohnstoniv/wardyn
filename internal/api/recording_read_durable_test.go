// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// receiptRecorder answers a recording.read row's Record with err, as the store write and the spool do: nil is a row
// written, an error wrapping audit.ErrSpooled a row the spool holds, any other error a row both lost. Every other
// row is rec's.
type receiptRecorder struct {
	rec *recRecorder
	err error
}

func (r receiptRecorder) Record(ctx context.Context, ev types.AuditEvent) error {
	if r.err == nil || ev.Action != auditRecordingRead {
		return r.rec.Record(ctx, ev)
	}
	return r.err
}

// TestRecordingReadAudit_ReceiptMustBeDurable: an admin's replay of another person's run is served only when its
// recording.read row was written or held by the spool. When both lost it, the replay answers 503 with a retry and
// none of the recording.
func TestRecordingReadAudit_ReceiptMustBeDurable(t *testing.T) {
	storeDown := errors.New("audit store unavailable")
	for _, tc := range []struct {
		name string
		err  error
		want int
	}{
		{name: "the store wrote the row", err: nil, want: http.StatusOK},
		{name: "the spool holds the row", err: fmt.Errorf("%w: %w", audit.ErrSpooled, storeDown), want: http.StatusOK},
		{name: "the store and the spool both failed", err: storeDown, want: http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, rec, _, path := replayAuditServer(t, "sub-member", true)
			srv.cfg.Audit = receiptRecorder{rec: rec, err: tc.err}
			w := doSSO(t, srv, http.MethodGet, path, replayAdmin(t), "")
			if w.Code != tc.want {
				t.Fatalf("replay = %d %s, want %d", w.Code, w.Body.String(), tc.want)
			}
			if tc.want == http.StatusOK {
				if !strings.Contains(w.Body.String(), `{"version":2}`) {
					t.Fatalf("served replay body %q, want the recording", w.Body.String())
				}
				return
			}
			if strings.Contains(w.Body.String(), `"version"`) || w.Header().Get("Content-Type") == "application/x-asciicast" {
				t.Fatalf("a replay with no receipt sent recording bytes: %q (%s)", w.Body.String(), w.Header().Get("Content-Type"))
			}
			if w.Header().Get("Retry-After") == "" || !strings.HasPrefix(w.Body.String(), "Wardyn could not record this replay") {
				t.Fatalf("a replay with no receipt = Retry-After %q body %q, want a retryable refusal", w.Header().Get("Retry-After"), w.Body.String())
			}
		})
	}
}
