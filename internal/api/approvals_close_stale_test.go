// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// closeStaleApprovals is the fake service with CloseStale: it answers closed, or err, and counts its calls and keeps
// the last closer and reason it was given.
type closeStaleApprovals struct {
	*fakeApprovals
	closed types.ApprovalRequest
	err    error
	calls  int
	byType types.ActorType
	by     string
	reason string
}

func (c *closeStaleApprovals) CloseStale(_ context.Context, id uuid.UUID, byType types.ActorType, by, reason string) (types.ApprovalRequest, error) {
	c.calls++
	c.byType, c.by, c.reason = byType, by, reason
	if c.err != nil {
		return types.ApprovalRequest{}, c.err
	}
	return c.closed, nil
}

// TestCloseStaleRoute: POST .../close-stale closes through CloseStale and never decides; a row current again answers
// 409 approval_policy_current; a service without CloseStale answers the same and decides nothing; a decision_scope on
// it is refused before any close; and a deny stays a deny, never a close.
func TestCloseStaleRoute(t *testing.T) {
	h := newHarness(t)
	runID := uuid.New()
	st := &dispatchTestStore{run: types.AgentRun{ID: runID, CreatedBy: "t@example.com"}, state: types.RunRunning}
	fa := newFakeApprovals()
	fa.decideErr = errors.New("a close must not decide") // a Decide here answers 500
	apID := seedPendingApproval(t, fa, runID)
	closed := types.ApprovalRequest{ID: apID, RunID: runID, Kind: types.ApprovalEgressDomain, State: types.ApprovalCancelled,
		DecidedBy: "system", Reason: "policy_changed"}
	const body = `{"reason":"closed"}`
	path := "/api/v1/approvals/" + apID.String() + "/"
	server := func(svc ApprovalService) *Server {
		cfg := baseTestConfig(h, st)
		cfg.Approvals = svc
		cfg.Audit = &syncAudit{}
		return New(cfg)
	}

	closer := &closeStaleApprovals{fakeApprovals: fa, closed: closed}
	if w := do(t, server(closer), http.MethodPost, path+"close-stale", adminToken, body); w.Code != http.StatusOK || closer.calls != 1 {
		t.Fatalf("still stale: %d %s (%d closes); want 200 and one close", w.Code, w.Body.String(), closer.calls)
	}
	if closer.byType != types.ActorSystem || closer.by != adminTokenPrincipal {
		t.Errorf("closer = %s/%s; want the admin token's actor, as its deny has", closer.byType, closer.by)
	}
	if closer.reason != "closed" {
		t.Errorf("reason = %q; want the one the caller typed", closer.reason)
	}

	current := &closeStaleApprovals{fakeApprovals: fa, err: types.ErrApprovalPolicyCurrent}
	if w := do(t, server(current), http.MethodPost, path+"close-stale", adminToken, body); w.Code != http.StatusConflict ||
		policyStampReason(t, w) != reasonApprovalPolicyCurrent {
		t.Errorf("current again: %d %s; want 409 %s", w.Code, w.Body.String(), reasonApprovalPolicyCurrent)
	}

	if w := do(t, server(fa), http.MethodPost, path+"close-stale", adminToken, body); w.Code != http.StatusConflict ||
		policyStampReason(t, w) != reasonApprovalPolicyCurrent {
		t.Errorf("no CloseStale: %d %s; want 409 %s", w.Code, w.Body.String(), reasonApprovalPolicyCurrent)
	}

	for name, b := range map[string]string{
		"a scope":    `{"reason":"r","decision_scope":"once"}`,
		"a deadline": `{"reason":"r","decision_expires_at":"` + time.Now().Add(time.Hour).UTC().Format(time.RFC3339) + `"}`,
	} {
		scoped := &closeStaleApprovals{fakeApprovals: fa, closed: closed}
		if w := do(t, server(scoped), http.MethodPost, path+"close-stale", adminToken, b); w.Code != http.StatusBadRequest || scoped.calls != 0 {
			t.Errorf("close with %s: %d %s (%d closes); want 400 and no close", name, w.Code, w.Body.String(), scoped.calls)
		}
	}

	// Under the four-eyes rule the admin token's close is the break-glass a deny's is, and leaves its row.
	t.Setenv(envEgressSecondHuman, "1")
	audit := &syncAudit{}
	cfg := baseTestConfig(h, st)
	glass := &closeStaleApprovals{fakeApprovals: fa, closed: closed}
	cfg.Approvals, cfg.Audit = glass, audit
	if w := do(t, New(cfg), http.MethodPost, path+"close-stale", adminToken, body); w.Code != http.StatusOK || glass.calls != 1 {
		t.Fatalf("admin-token close under four-eyes: %d %s (%d closes); want 200 and one close", w.Code, w.Body.String(), glass.calls)
	}
	bypassRows := func(a *syncAudit, outcome string) (n int) {
		a.mu.Lock()
		defer a.mu.Unlock()
		for _, ev := range a.events {
			if ev.Action == "approval.second_human.bypass" && ev.Outcome == outcome {
				n++
			}
		}
		return n
	}
	if n := bypassRows(audit, "success"); n != 1 {
		t.Errorf("bypass rows = %d, want 1", n)
	}
	// A break-glass close that closes nothing leaves the bypass's failure row, as a failed deny's does.
	failAudit := &syncAudit{}
	cfg = baseTestConfig(h, st)
	cfg.Approvals, cfg.Audit = &closeStaleApprovals{fakeApprovals: fa, err: types.ErrApprovalPolicyCurrent}, failAudit
	if w := do(t, New(cfg), http.MethodPost, path+"close-stale", adminToken, body); w.Code != http.StatusConflict {
		t.Fatalf("admin-token close of a current row under four-eyes: %d %s; want 409", w.Code, w.Body.String())
	}
	if f, ok := bypassRows(failAudit, "failure"), bypassRows(failAudit, "success"); f != 1 || ok != 0 {
		t.Errorf("bypass rows on a refused close: %d failure, %d success; want 1 and 0", f, ok)
	}
	t.Setenv(envEgressSecondHuman, "")

	deny := &closeStaleApprovals{fakeApprovals: fa, closed: closed}
	if w := do(t, server(deny), http.MethodPost, path+"deny", adminToken, `{"reason":"r","close_stale":true}`); w.Code != http.StatusInternalServerError || deny.calls != 0 {
		t.Errorf("a deny naming close_stale: %d %s (%d closes); want the deny (its Decide here answers 500) and no close", w.Code, w.Body.String(), deny.calls)
	}
}

// closeStaleOver gives a service a CloseStale that answers closed and keeps the closer it was given.
type closeStaleOver struct {
	ApprovalService
	closed types.ApprovalRequest
	byType types.ActorType
	by     string
}

func (c *closeStaleOver) CloseStale(_ context.Context, _ uuid.UUID, byType types.ActorType, by, _ string) (types.ApprovalRequest, error) {
	c.byType, c.by = byType, by
	return c.closed, nil
}

// TestCloseStaleNamesThePerson: a signed-in person's Close hands CloseStale that person, which the approval.cancel
// row then carries as its actor.
func TestCloseStaleNamesThePerson(t *testing.T) {
	f := newScopeFixture(t)
	admin := ssoSession(t, "sub-closer", "closer@corp.example", oidc.RoleAdmin)
	id := f.seedEgress(t, "registry.npmjs.org")
	closer := &closeStaleOver{ApprovalService: f.approval, closed: types.ApprovalRequest{ID: id, RunID: f.runID,
		Kind: types.ApprovalEgressDomain, State: types.ApprovalCancelled, DecidedBy: "system", Reason: "policy_changed"}}
	f.srv.cfg.Approvals = closer
	if w := doSSO(t, f.srv, http.MethodPost, "/api/v1/approvals/"+id.String()+"/close-stale", admin, `{"reason":"closed"}`); w.Code != http.StatusOK {
		t.Fatalf("close: %d %s; want 200", w.Code, w.Body.String())
	}
	if closer.byType != types.ActorHuman || closer.by != "sub-closer" {
		t.Errorf("closer = %s/%s; want human/sub-closer", closer.byType, closer.by)
	}
}
