// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// chainReceiptRecorder fails the recording.read row with err (when set) and records every other row.
type chainReceiptRecorder struct {
	rec *sshTestRecorder
	err error
}

func (c *chainReceiptRecorder) Record(ctx context.Context, ev types.AuditEvent) error {
	if ev.Action == auditRecordingRead && c.err != nil {
		return c.err
	}
	return c.rec.Record(ctx, ev)
}

// TestRecordingChain_ReceiptMustBeDurable: an admin's check of another person's recording returns its result
// only once the recording.read row for it is written or held by the audit spool; when neither accepts it the
// check answers 503 audit_unavailable and no result.
func TestRecordingChain_ReceiptMustBeDurable(t *testing.T) {
	spooled := fmt.Errorf("%w: %w", audit.ErrSpooled, errors.New("audit store unavailable"))
	failed := errors.New("audit store unavailable")
	cases := []struct {
		name     string
		who      string
		err      error
		noAudit  bool
		wantCode int
		wantRows int
	}{
		{"the store wrote the row", "admin", nil, false, http.StatusOK, 1},
		{"the spool holds the row", "admin", spooled, false, http.StatusOK, 0},
		{"neither accepted the row", "admin", failed, false, http.StatusServiceUnavailable, 0},
		{"no recorder is configured", "admin", nil, true, http.StatusOK, 0},
		{"an owner's own run needs no row", "owner", failed, false, http.StatusOK, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, run, rec, ses := entryServer(t, false)
			srv.cfg.Store = &rangeStore{Store: srv.cfg.Store, found: true, rng: store.AuditChainRange{OK: true}}
			srv.cfg.Audit = &chainReceiptRecorder{rec: rec, err: tc.err}
			if tc.noAudit {
				srv.cfg.Audit = nil
			}
			key := run.ID.String() + "~desktop-" + uuid.NewString()
			path := "/api/v1/runs/" + run.ID.String() + "/recording-chain?key=" + url.QueryEscape(key) + "&from=" + url.QueryEscape(time.Now().UTC().Add(-time.Hour).Format(time.RFC3339))

			w := doSSO(t, srv, http.MethodGet, path, ses[tc.who], "")
			if w.Code != tc.wantCode {
				t.Fatalf("%s: %d %s, want %d", tc.name, w.Code, w.Body.String(), tc.wantCode)
			}
			body := w.Body.String()
			if tc.wantCode == http.StatusOK {
				if !strings.Contains(body, `"ok":true`) {
					t.Fatalf("%s: body %s, want the chain result", tc.name, body)
				}
			} else {
				if got := wireReason(t, w); got != reasonAuditUnavailable {
					t.Fatalf("%s: reason %q, want %q", tc.name, got, reasonAuditUnavailable)
				}
				if w.Header().Get("Retry-After") == "" {
					t.Fatalf("%s: no Retry-After", tc.name)
				}
				if strings.Contains(body, `"ok"`) || strings.Contains(body, "first_seq") {
					t.Fatalf("%s: the refusal carries the result: %s", tc.name, body)
				}
			}
			if got := chainReadRows(rec, run.ID); len(got) != tc.wantRows {
				t.Fatalf("%s: recording.read rows = %+v, want %d", tc.name, got, tc.wantRows)
			}
		})
	}
}
