// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// advanceOnExchangeSuccess is the audit recorder of an exchange that is slow after its mint: recording the
// delegation.exchange success row, the last blocking step before the reply, moves the test clock on by advance.
type advanceOnExchangeSuccess struct {
	*recRecorder
	offset  *atomic.Int64
	advance time.Duration
}

func (a *advanceOnExchangeSuccess) Record(ctx context.Context, ev types.AuditEvent) error {
	if ev.Action == "delegation.exchange" && ev.Outcome == "success" {
		a.offset.Add(int64(a.advance))
	}
	return a.recRecorder.Record(ctx, ev)
}

// TestPortalExchange_ExpiresInCountsTheWaitBeforeTheReply: expires_in is the grant's life at the reply, so a wait
// between the mint and the reply is counted, and a grant that ended in that wait is refused with no bearer.
func TestPortalExchange_ExpiresInCountsTheWaitBeforeTheReply(t *testing.T) {
	run := func(t *testing.T, advance time.Duration) (*exchHarness, *httptest.ResponseRecorder) {
		t.Helper()
		h := newExchHarness(t)
		var offset atomic.Int64
		h.srv.cfg.Now = func() time.Time { return time.Now().Add(time.Duration(offset.Load())) }
		h.srv.cfg.Audit = &advanceOnExchangeSuccess{recRecorder: h.rec, offset: &offset, advance: advance}
		d, cred := h.seedPortal(nil)
		h.ver.subj.GrantEnd = time.Now().Add(time.Hour) // the grant's own 300 s ttl comes first
		return h, h.exchange(t, d.ID, cred, "subject-token", nil)
	}

	t.Run("a 60 s wait is counted", func(t *testing.T) {
		_, w := run(t, 60*time.Second)
		_, out := portalToken(t, w)
		if in := int(out["expires_in"].(float64)); in < 238 || in > 240 {
			t.Errorf("expires_in = %d after a 60 s wait on a 300 s grant, want 238-240", in)
		}
	})

	t.Run("a grant that ended in the wait is refused", func(t *testing.T) {
		h, w := run(t, 400*time.Second)
		if w.Code != http.StatusServiceUnavailable || oauthCode(w) != "temporarily_unavailable" {
			t.Fatalf("exchange = %d %s, want 503 temporarily_unavailable", w.Code, w.Body.String())
		}
		var body map[string]any
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		if _, ok := body["access_token"]; ok || strings.Contains(w.Body.String(), delegatedTokenPrefix) {
			t.Errorf("the refusal carries a bearer: %s", w.Body.String())
		}
		rows := h.exchangeRows()
		if len(rows) != 2 || rows[0].Outcome != "success" || rows[1].Outcome != "failure" {
			t.Fatalf("delegation.exchange rows = %d, want a success row then a failure row", len(rows))
		}
		minted, withheld := portalRowData(t, rows[0]), portalRowData(t, rows[1])
		if withheld["cause"] != "grant_reply" || withheld["grant"] == nil || withheld["grant"] != minted["grant"] {
			t.Errorf("failure row = %v, want cause grant_reply naming the success row's grant %v", withheld, minted["grant"])
		}
	})

	t.Run("control: no wait", func(t *testing.T) {
		_, w := run(t, 0)
		_, out := portalToken(t, w)
		if in := int(out["expires_in"].(float64)); in < 299 || in > 300 {
			t.Errorf("expires_in = %d with no wait on a 300 s grant, want 299-300", in)
		}
	})
}
