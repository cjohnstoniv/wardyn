// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestDelegation_TypeRemadeBetweenChoiceAndMint pauses an exchange between the sign-in that chose the
// person's custom user type and the mint. A delete and a remake of the same id in that pause refuse the
// exchange as an unknown type and mint nothing; an ordinary edit in it, and an unchanged type, mint.
func TestDelegation_TypeRemadeBetweenChoiceAndMint(t *testing.T) {
	e := newDelegationPG(t)
	ctx := context.Background()
	typ := "xchg-" + uuid.NewString()[:8]
	if _, err := e.st.CreateUserType(ctx, types.UserType{ID: typ, Name: "Exchange " + typ}); err != nil {
		t.Fatal(err)
	}
	auth, err := oidc.New(ctx, oidc.Config{
		IssuerURL: e.iss, ClientID: "wardyn-client", ClientSecret: "secret", RedirectURL: "http://localhost/auth/callback",
		RoleMap: map[string]string{delegPersonEmail: typ}, DefaultRole: oidc.RoleUser, UserTypes: e.st,
	}, accessTestHMACKey)
	if err != nil {
		t.Fatal(err)
	}
	e.h.srv.cfg.OIDC = auth
	e.h.srv.router = e.h.srv.routes()
	portal, cred := e.registerPortal(t, delegGroup)
	pause := func(fn func()) {
		exchangeBeforeMintHook.Store(&fn)
		t.Cleanup(func() { exchangeBeforeMintHook.Store(nil) })
	}
	exchange := func() (int, string) {
		w := e.exchange(t, portal, cred, e.subjectToken(t, delegPerson, delegPersonEmail, []string{delegGroup}, nil))
		return w.Code, w.Body.String()
	}
	dropTokens := func() {
		if _, err := e.pool.Exec(ctx, `DELETE FROM delegated_tokens WHERE user_type = $1`, typ); err != nil {
			t.Fatal(err)
		}
	}

	if code, body := exchange(); code != http.StatusOK {
		t.Fatalf("control exchange = %d %s, want 200", code, body)
	}
	dropTokens()

	pause(func() {
		ut, err := e.st.GetUserType(ctx, typ)
		if err == nil {
			ut.Name, ut.Priority = "Renamed "+typ, ut.Priority+2
			_, err = e.st.UpdateUserType(ctx, ut)
		}
		if err != nil {
			t.Error(err)
		}
	})
	if code, body := exchange(); code != http.StatusOK {
		t.Fatalf("exchange over an ordinary edit = %d %s, want 200", code, body)
	}
	dropTokens()

	pause(func() {
		if err := e.st.DeleteUserType(ctx, typ); err != nil {
			t.Error(err)
		}
		if _, err := e.st.CreateUserType(ctx, types.UserType{ID: typ, Name: "Remade " + typ}); err != nil {
			t.Error(err)
		}
	})
	before := e.delegatedTokenCount(t)
	code, body := exchange()
	if code != http.StatusBadRequest || !strings.Contains(body, `"invalid_grant"`) {
		t.Fatalf("exchange over a remade type = %d %s, want 400 invalid_grant", code, body)
	}
	if after := e.delegatedTokenCount(t); after != before {
		t.Fatalf("delegated tokens %d -> %d: the refused exchange minted one", before, after)
	}
	rows := e.rows("delegation.exchange")
	last := rows[len(rows)-1]
	var data struct {
		Reason string `json:"reason"`
	}
	if err := json.Unmarshal(last.Data, &data); err != nil || last.Outcome != "denied" || data.Reason != oidc.DenialUserTypeUnknown {
		t.Fatalf("last exchange row = %s %s, want denied with reason %s", last.Outcome, last.Data, oidc.DenialUserTypeUnknown)
	}

	exchangeBeforeMintHook.Store(nil)
	if code, body := exchange(); code != http.StatusOK {
		t.Fatalf("a fresh exchange against the remade type = %d %s, want 200", code, body)
	}
}
