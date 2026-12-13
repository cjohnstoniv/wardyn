// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// clockedRuleStore is the rule fixture's store with a database clock that answers at.
type clockedRuleStore struct {
	*ruleStore
	fixedDBClock
}

// An until decision's bounds are the database's clock's, not this server's: with the two an hour apart the
// bound follows the database.
func TestValidateDecisionScope_UntilFollowsTheDatabaseClock(t *testing.T) {
	f := newRuleFix(t)
	dbAt := time.Now().UTC().Add(-2 * time.Hour) // far from the server's own clock
	f.srv.cfg.Store = clockedRuleStore{ruleStore: f.st, fixedDBClock: fixedDBClock{at: dbAt}}
	f.srv.cfg.Now = func() time.Time { return dbAt.Add(time.Hour) }
	for _, tc := range []struct {
		name    string
		expires time.Time
		want    bool
	}{
		{"a future expiry on the database's clock", dbAt.Add(30 * time.Minute), true},
		{"a past expiry on the database's clock", dbAt.Add(-time.Minute), false},
		{"beyond the cap on the database's clock", dbAt.Add(maxDecisionUntil + time.Hour), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodPost, "/api/v1/approvals/x/approve", nil)
			if got := f.srv.validateDecisionScope(w, r, types.ScopeUntil, &tc.expires); got != tc.want {
				t.Errorf("validateDecisionScope = %t (%d %s), want %t", got, w.Code, w.Body.String(), tc.want)
			}
		})
	}
}

// A person's until approve that lapsed on the database's clock no longer undoes their deny, whatever this
// server's clock says.
func TestPersonDeniedHost_UntilLapseFollowsTheDatabaseClock(t *testing.T) {
	const host = "registry.npmjs.org"
	f := newRuleFix(t)
	until := time.Now().UTC().Add(time.Hour)
	deniedAt, approvedAt := until.Add(-3*time.Hour), until.Add(-2*time.Hour)
	denyID, approveID := uuid.New(), uuid.New()
	f.aps.byID[denyID] = types.ApprovalRequest{ID: denyID, RunID: f.run.ID, Kind: types.ApprovalEgressDomain, State: types.ApprovalDenied,
		DecisionScope: types.ScopeRun, RequestedScope: json.RawMessage(ruleEgressScope), DecidedAt: &deniedAt, DecidedBy: "sub-person", RequestedAt: deniedAt}
	f.aps.byID[approveID] = types.ApprovalRequest{ID: approveID, RunID: f.run.ID, Kind: types.ApprovalEgressDomain, State: types.ApprovalApproved,
		DecisionScope: types.ScopeUntil, DecisionExpiresAt: &until, RequestedScope: json.RawMessage(ruleEgressScope),
		DecidedAt: &approvedAt, DecidedBy: "sub-person", RequestedAt: approvedAt}
	f.srv.cfg.Now = func() time.Time { return until.Add(-30 * time.Minute) } // this server: the approve still stands

	for _, tc := range []struct {
		name       string
		dbAt       time.Time
		wantDenied bool
	}{
		{"the database says the until still stands", until.Add(-time.Minute), false},
		{"the database says the until lapsed", until.Add(time.Minute), true},
	} {
		f.srv.cfg.Store = clockedRuleStore{ruleStore: f.st, fixedDBClock: fixedDBClock{at: tc.dbAt}}
		denied, _, err := f.srv.personDeniedHost(context.Background(), f.run.ID, host, "")
		if err != nil || denied != tc.wantDenied {
			t.Errorf("%s: personDeniedHost = %t, %v; want %t", tc.name, denied, err, tc.wantDenied)
		}
	}
}
