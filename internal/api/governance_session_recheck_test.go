// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
)

// TestRecheckLiveSessionRefusesACutSession: a session signed out, revoked or unreadable after it authenticated is
// refused inside the decision with the answer its next request would get and an auth.fail row; the withdraw's and
// the take-back's read refuses it too; an intact session passes.
func TestRecheckLiveSessionRefusesACutSession(t *testing.T) {
	const sub = "sub-session-recheck"
	cases := []struct {
		name       string
		cut        func(rev *attachRevocations)
		wantStatus int
		wantReason string
	}{
		{"intact", func(*attachRevocations) {}, 0, ""},
		{"signed out", func(rev *attachRevocations) { _ = rev.CutSessions(context.Background(), sub) }, http.StatusUnauthorized, sessionRevoked},
		{"revoked", func(rev *attachRevocations) { _ = rev.RevokeSub(context.Background(), sub) }, http.StatusUnauthorized, sessionRevoked},
		{"unreadable", func(rev *attachRevocations) { rev.setFail(1 << 30) }, http.StatusServiceUnavailable, sessionRevocationUnavailable},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rev := newAttachRevocations()
			s, h := govCovServer(t, &govCovStore{}, func(cfg *Config) { cfg.SessionRevocations = rev })
			r := govCovHumanReq(http.MethodPost, "/x", sub, "alice@corp.example", oidc.RoleSecurityAdmin)
			r = r.WithContext(oidc.WithAuthorityEpoch(oidc.WithRevocationSeq(r.Context(), sub, rev.current()), 0))
			c.cut(rev)

			err := s.recheckApprover(r.Context(), r, &govCovQuerier{}, governanceChangeKinds[govKindGrant])
			tok, tokenErr := s.recheckLiveToken(r.Context(), &govCovQuerier{})
			if tok != nil {
				t.Fatalf("recheckLiveToken returned a token %+v for a session caller, want nil", tok)
			}
			if c.wantStatus == 0 {
				if err != nil || tokenErr != nil {
					t.Fatalf("intact session: recheckApprover = %v, recheckLiveToken = %v, want nil and nil", err, tokenErr)
				}
				return
			}
			for name, got := range map[string]error{"recheckApprover": err, "recheckLiveToken": tokenErr} {
				var refusal *govRefusal
				if !errors.As(got, &refusal) {
					t.Fatalf("%s = %v, want a *govRefusal", name, got)
				}
				w := httptest.NewRecorder()
				refusal.write(w, r)
				if w.Code != c.wantStatus || errorReason(w) != c.wantReason {
					t.Errorf("%s answered %d %q, want %d %q", name, w.Code, errorReason(w), c.wantStatus, c.wantReason)
				}
			}
			rows := govCovAudits(h, "auth.fail")
			if len(rows) < 1 {
				t.Errorf("auth.fail rows = %d, want at least 1", len(rows))
			}
			for _, ev := range rows {
				if got, _ := leaseAuditData(t, ev)["reason"].(string); got != c.wantReason {
					t.Errorf("auth.fail row reason = %q, want %q", got, c.wantReason)
				}
			}
		})
	}
}
