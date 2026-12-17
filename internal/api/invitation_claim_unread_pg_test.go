// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// lostClaimStore answers every claim as having lost its race: beforeLose runs first (a revoke that wins), and each
// read of an invitation after the first fails when failReads is set.
type lostClaimStore struct {
	PG         store.PG
	beforeLose func(id uuid.UUID)
	failReads  bool
	reads      atomic.Int32
}

func (s *lostClaimStore) ClaimInvitation(_ context.Context, c store.InvitationClaim) (store.InvitationClaimed, error) {
	if s.beforeLose != nil {
		s.beforeLose(c.ID)
	}
	return store.InvitationClaimed{}, store.ErrInvitationNotPending
}

func (s *lostClaimStore) GetInvitation(ctx context.Context, id uuid.UUID, target string) (types.Invitation, error) {
	if s.reads.Add(1) > 1 && s.failReads {
		return types.Invitation{}, errors.New("read failed")
	}
	return s.PG.GetInvitation(ctx, id, target)
}

// TestInvitation_LostClaimWithAnUnreadStateNamesNoState: a claim that loses to a revoke and cannot read the
// invitation again answers 409 and audits the denial with no state, since none was read; when the state can be
// read it is named, as before.
func TestInvitation_LostClaimWithAnUnreadStateNamesNoState(t *testing.T) {
	e := newInviteEnv(t)
	for _, tc := range []struct {
		name      string
		failReads bool
		wantState string
		wantError string
	}{
		{"the state could not be read", true, "", "this invitation is no longer pending"},
		{"control: the state was read", false, string(types.InvitationRevoked), "this invitation is revoked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inv := e.mustInvite(t, `{}`)
			ls := &lostClaimStore{PG: store.NewPG(e.pool), failReads: tc.failReads}
			ls.beforeLose = func(id uuid.UUID) {
				if _, err := e.st.RevokeInvitation(context.Background(), id, "sec", time.Now()); err != nil {
					t.Errorf("revoke: %v", err)
				}
			}
			e.h.srv.cfg.Store = overPG(ls)
			t.Cleanup(func() { e.h.srv.cfg.Store = store.NewPG(e.pool) })
			before := len(e.auditRows("invitation.claim"))

			w := e.claim(t, e.pat, inv.ID)
			if w.Code != http.StatusConflict || inviteReason(w) != reasonInvitationNotPending {
				t.Fatalf("%d %s, want 409 invitation_not_pending", w.Code, w.Body.String())
			}
			var body map[string]any
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if got, ok := body["state"]; ok != (tc.wantState != "") || (ok && got != tc.wantState) {
				t.Errorf("body state = %v (present %v), want %q only when it was read", got, ok, tc.wantState)
			}
			if body["error"] != tc.wantError {
				t.Errorf("body error = %v, want %q", body["error"], tc.wantError)
			}
			rows := e.auditRows("invitation.claim")
			if len(rows) != before+1 || rows[len(rows)-1].Outcome != "denied" {
				t.Fatalf("invitation.claim rows = %+v, want one new denied row", rows)
			}
			data := auditData(t, rows[len(rows)-1])
			if got, ok := data["state"]; (ok != (tc.wantState != "")) || (ok && got != tc.wantState) {
				t.Errorf("audit datum = %v, want state %q only when it was read", data, tc.wantState)
			}
		})
	}
}
