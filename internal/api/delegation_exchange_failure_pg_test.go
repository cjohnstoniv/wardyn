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

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// mintFails is the Postgres store whose delegated-token write cannot complete.
type mintFails struct{ PG store.PG }

func (mintFails) MintDelegatedToken(context.Context, types.DelegatedToken, string, time.Time) (types.DelegatedToken, error) {
	return types.DelegatedToken{}, errors.New("dial tcp 10.0.0.9:5432: connection refused")
}

// TestDelegation_ConsoleExchangeFailuresAudited: each read or write of this server that fails on the
// console-issuer exchange after the person's token verified keeps its reply, mints nothing and records
// one delegation.exchange failure row naming the portal, the person, the OAuth code and the step, with
// nothing of the error.
func TestDelegation_ConsoleExchangeFailuresAudited(t *testing.T) {
	fail := errors.New("dial tcp 10.0.0.9:5432: connection refused")
	for _, tc := range []struct {
		name   string
		set    func(*delegationPG)
		groups []string
		status int
		code   string
		cause  string
	}{
		{"revocation order", func(e *delegationPG) { e.h.srv.cfg.SessionRevocations = failingRevocations{seqErr: fail} },
			[]string{delegGroup}, http.StatusServiceUnavailable, "temporarily_unavailable", "revocation_order_lookup"},
		{"session revocation", func(e *delegationPG) { e.h.srv.cfg.SessionRevocations = failingRevocations{readErr: fail} },
			[]string{delegGroup}, http.StatusServiceUnavailable, "temporarily_unavailable", "session_revocation_lookup"},
		{"sign-in record", func(e *delegationPG) { e.h.srv.cfg.Store = overPG(groupsWriteFails{PG: e.st}) },
			[]string{delegGroup}, http.StatusServiceUnavailable, "temporarily_unavailable", "sign_in_record_write"},
		{"refused record narrowing", func(e *delegationPG) { e.h.srv.cfg.Store = overPG(narrowFails{PG: e.st}) },
			[]string{"ops"}, http.StatusServiceUnavailable, "temporarily_unavailable", "refused_record_narrowing"},
		{"token write", func(e *delegationPG) { e.h.srv.cfg.Store = overPG(mintFails{PG: e.st}) },
			[]string{delegGroup}, http.StatusInternalServerError, "server_error", "mint_delegated_token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newDelegationPG(t)
			id, cred := e.registerPortal(t, delegGroup)
			e.delegate(t, id, cred, delegPerson, delegPersonEmail, delegGroup)
			tok := e.subjectToken(t, delegPerson, delegPersonEmail, tc.groups, nil)
			tokens, rowsBefore := e.delegatedTokenCount(t), len(e.rows("delegation.exchange"))
			tc.set(e)
			w := e.exchange(t, id, cred, tok)
			if w.Code != tc.status || !strings.Contains(w.Body.String(), `"`+tc.code+`"`) {
				t.Fatalf("exchange = %d %s, want %d %s", w.Code, w.Body, tc.status, tc.code)
			}
			if n := e.delegatedTokenCount(t); n != tokens {
				t.Errorf("delegated tokens %d -> %d: a failed exchange minted one", tokens, n)
			}
			rows := e.rows("delegation.exchange")[rowsBefore:]
			if len(rows) != 1 {
				t.Fatalf("delegation.exchange rows = %+v, want one", rows)
			}
			var data map[string]any
			if err := json.Unmarshal(rows[0].Data, &data); err != nil {
				t.Fatal(err)
			}
			if rows[0].Outcome != "failure" || rows[0].Actor != delegateActor(id) || rows[0].Target != delegPerson ||
				data["reason"] != tc.code || data["cause"] != tc.cause {
				t.Fatalf("row = %+v %v, want failure by the portal on the person with reason %s, cause %s", rows[0], data, tc.code, tc.cause)
			}
			if strings.Contains(string(rows[0].Data), "10.0.0.9") {
				t.Errorf("row %s carries the error", rows[0].Data)
			}
		})
	}
}
