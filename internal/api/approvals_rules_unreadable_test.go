// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// listed is GET /approvals<query> as c, by approval id; the status is checked here.
func (f *dcFix) listed(c *http.Cookie, query string) map[string]map[string]any {
	f.t.Helper()
	w, rows := f.inbox(c, query)
	if w.Code != http.StatusOK {
		f.t.Fatalf("GET /approvals%s = %d %s", query, w.Code, w.Body)
	}
	out := map[string]map[string]any{}
	for _, r := range rows {
		out[r["id"].(string)] = r
	}
	return out
}

// TestApprovalRowsSayWhenTheRulesCouldNotBeRead: a PENDING row a deciders rule could govern carries
// rules_unreadable: true when the rules, the unit tree or the run could not be read for the response, so the
// console offers once and not a wider scope; every other row, and every row of an older server, leaves it off.
func TestApprovalRowsSayWhenTheRulesCouldNotBeRead(t *testing.T) {
	flag := func(rows map[string]map[string]any, ap types.ApprovalRequest) any {
		r, ok := rows[ap.ID.String()]
		if !ok {
			t.Fatalf("row %s was not listed", ap.ID)
		}
		return r["rules_unreadable"]
	}

	t.Run("rules read: no field, and a configured once stays the rule's cap", func(t *testing.T) {
		f := newDCFix(t)
		f.st.setRules(f.root.ID, withMaxScope(dcRule(types.DeciderKindEgressDomain, types.DeciderUnitAdmins), types.ScopeOnce))
		eg, plain := f.hold(types.DeciderKindEgressDomain), f.hold("plain")
		for who, c := range map[string]*http.Cookie{"security": dcSecurity(t, dcSec), "owner": dcMember(t, dcOwner)} {
			rows := f.listed(c, "?state=PENDING")
			if v := flag(rows, eg); v != nil {
				t.Errorf("%s, rules readable: rules_unreadable = %v, want the field absent", who, v)
			}
			if flag(rows, plain) != nil {
				t.Errorf("%s: a plain tool call is marked", who)
			}
		}
		if got := f.listed(dcSecurity(t, dcSec), "?state=PENDING")[eg.ID.String()]["max_scope"]; got != string(types.ScopeOnce) {
			t.Errorf("a readable rule capped at once: max_scope = %v, want once", got)
		}
	})

	for name, broken := range map[string]string{"rules": "rules", "unit tree": "unit tree"} {
		t.Run("security caller, "+name+" unreadable", func(t *testing.T) {
			f := newDCFix(t)
			f.st.setRules(f.root.ID, dcRule(types.DeciderKindEgressDomain, types.DeciderUnitAdmins))
			dcUnreadable[broken](f.st)
			eg, cred, plain := f.hold(types.DeciderKindEgressDomain), f.hold(types.DeciderKindCredential), f.hold("plain")
			rows := f.listed(dcSecurity(t, dcSec), "?state=PENDING")
			if flag(rows, eg) != true || flag(rows, cred) != true {
				t.Errorf("egress %v, credential %v: want rules_unreadable true on both", flag(rows, eg), flag(rows, cred))
			}
			if flag(rows, plain) != nil {
				t.Errorf("a plain tool call rules_unreadable = %v, want absent", flag(rows, plain))
			}
			if rows[eg.ID.String()]["max_scope"] != string(types.ScopeOnce) {
				t.Errorf("egress max_scope = %v, want once beside the mark", rows[eg.ID.String()]["max_scope"])
			}
		})
	}

	t.Run("member, rules unreadable", func(t *testing.T) {
		f := newDCFix(t)
		f.st.setRules(f.root.ID, dcRule(types.DeciderKindEgressDomain, types.DeciderUnitAdmins))
		dcUnreadable["rules"](f.st)
		eg, plain := f.hold(types.DeciderKindEgressDomain), f.hold("plain")
		rows := f.listed(dcMember(t, dcOwner), "?state=PENDING")
		if flag(rows, eg) != true {
			t.Errorf("owner's egress row rules_unreadable = %v, want true", flag(rows, eg))
		}
		if flag(rows, plain) != nil {
			t.Errorf("owner's plain tool call rules_unreadable = %v, want absent", flag(rows, plain))
		}
		if rows[eg.ID.String()]["decidable"] != nil {
			t.Errorf("owner's row decidable = %v, want not told", rows[eg.ID.String()]["decidable"])
		}
		if rows[eg.ID.String()]["second_human"] != true {
			t.Errorf("owner's row second_human = %v, want true, as for a security viewer of the same row", rows[eg.ID.String()]["second_human"])
		}
	})

	t.Run("a decided row is never marked", func(t *testing.T) {
		f := newDCFix(t)
		f.st.setRules(f.root.ID, dcRule(types.DeciderKindEgressDomain, types.DeciderUnitAdmins))
		dcUnreadable["rules"](f.st)
		ap := f.hold(types.DeciderKindEgressDomain)
		f.aps.mu.Lock()
		done := f.aps.byID[ap.ID]
		done.State = types.ApprovalApproved
		f.aps.byID[ap.ID] = done
		f.aps.mu.Unlock()
		if v := flag(f.listed(dcSecurity(t, dcSec), "?state=APPROVED"), ap); v != nil {
			t.Errorf("an APPROVED row rules_unreadable = %v, want absent", v)
		}
	})

	t.Run("a legacy host hold is marked and says it takes no once", func(t *testing.T) {
		f := newDCFix(t)
		f.st.setRules(f.root.ID, dcRule(types.DeciderKindEgressDomain, types.DeciderUnitAdmins))
		dcUnreadable["rules"](f.st)
		ap := f.hostHold() // a proxy from before accepts_once
		row := f.listed(dcSecurity(t, dcSec), "?state=PENDING")[ap.ID.String()]
		if row["rules_unreadable"] != true {
			t.Errorf("host hold rules_unreadable = %v, want true", row["rules_unreadable"])
		}
		if hostCallAcceptsOnce(ap) {
			t.Error("the seeded host hold accepts once: it is not a legacy hold")
		}
		// It is decided for the run, which the cap once refuses on either verb: nothing to offer.
		if row["decidable"] != false || row["max_scope"] != nil {
			t.Errorf("legacy host hold decidable = %v, max_scope = %v, want false and none", row["decidable"], row["max_scope"])
		}
		if row["second_human"] != true {
			t.Errorf("host hold second_human = %v, want true while the rules cannot be read", row["second_human"])
		}
	})

	t.Run("a modern host hold takes once, an exact one takes only once", func(t *testing.T) {
		f := newDCFix(t)
		f.st.setRules(f.root.ID, withMaxScope(dcRule(types.DeciderKindEgressDomain, types.DeciderUnitAdmins), types.ScopeUntil))
		modern := f.hostHold()
		modern.RequestedScope = acceptingOnce(t, modern.RequestedScope)
		ex := types.HostCallScope{Host: "api.example.com", Method: "POST", Path: "/admin", HoldSeconds: 90, Exact: &types.HostExactCall{}}
		ex.CallSHA256 = ex.ComputeKey()
		exact := f.hostHold()
		exact.RequestedScope, _ = json.Marshal(ex)
		f.aps.mu.Lock()
		f.aps.byID[modern.ID], f.aps.byID[exact.ID] = modern, exact
		f.aps.mu.Unlock()
		rows := f.listed(dcSecurity(t, dcSec), "?state=PENDING")
		// Neither verb takes until on a host hold: the widest scope open under the cap is once.
		if got := rows[modern.ID.String()]["max_scope"]; got != string(types.ScopeOnce) || rows[modern.ID.String()]["decidable"] != true {
			t.Errorf("modern host hold max_scope = %v, decidable = %v, want once and true under an until cap", got, rows[modern.ID.String()]["decidable"])
		}
		if got := rows[exact.ID.String()]["max_scope"]; got != string(types.ScopeOnce) {
			t.Errorf("exact host hold max_scope = %v, want once", got)
		}
	})

	t.Run("a security caller whose run cannot be read is told nothing to do, the admin token is not", func(t *testing.T) {
		f := newDCFix(t)
		f.st.setRules(f.root.ID, dcRule(types.DeciderKindEgressDomain, types.DeciderUnitAdmins))
		eg := f.hold(types.DeciderKindEgressDomain)
		f.srv.cfg.Store = &decidableRunReadFails{decidersStore: f.st, err: errors.New("run store down")}
		row := f.listed(dcSecurity(t, dcSec), "?state=PENDING")[eg.ID.String()]
		if row["rules_unreadable"] != true || row["decidable"] != false || row["max_scope"] != nil || row["second_human"] != true {
			t.Errorf("row = unreadable %v decidable %v max_scope %v second_human %v, want true, false, none, true",
				row["rules_unreadable"], row["decidable"], row["max_scope"], row["second_human"])
		}
		w := f.decide(dcSecurity(t, dcSec), eg, "approve", "")
		if w.Code != http.StatusServiceUnavailable || wireReason(t, w) != reasonRunUnreadable {
			t.Errorf("the same person's approve: %d %s, want 503 %s", w.Code, w.Body, reasonRunUnreadable)
		}
		if f.row(eg).State != types.ApprovalPending {
			t.Errorf("state %s after the refusal, want PENDING", f.row(eg).State)
		}
		// The admin token's break-glass needs no second person, so its row still offers once. That is the list's
		// "a decision is open", not a promise for both verbs: approve still reads the run for the organisation's
		// restrictions before the bypass (503 when it cannot), and deny does not.
		aw := do(t, f.srv, http.MethodGet, "/api/v1/approvals?state=PENDING", adminToken, "")
		var arows []map[string]any
		if err := json.Unmarshal(aw.Body.Bytes(), &arows); err != nil || len(arows) != 1 {
			t.Fatalf("admin token list = %d %s (%v)", aw.Code, aw.Body, err)
		}
		if arows[0]["decidable"] != true || arows[0]["max_scope"] != string(types.ScopeOnce) {
			t.Errorf("admin token row decidable = %v, max_scope = %v, want true and once", arows[0]["decidable"], arows[0]["max_scope"])
		}
		if w := f.decide(nil, eg, "approve", ""); w.Code != http.StatusServiceUnavailable {
			t.Errorf("the admin token's approve with the run unreadable: %d %s, want 503", w.Code, w.Body)
		}
		if w := f.decide(nil, eg, "deny", ""); w.Code != http.StatusOK {
			t.Errorf("the admin token's deny with the run unreadable: %d %s, want 200", w.Code, w.Body)
		}
	})

	t.Run("member of a run with no unit: stamped, not actionable, and decide refuses", func(t *testing.T) {
		f := newDCFix(t, func(f *dcFix) { f.run.UnitID = nil })
		f.st.setRules(f.root.ID, dcRule(types.DeciderKindEgressDomain, types.DeciderUnitAdmins))
		dcUnreadable["rules"](f.st)
		eg := f.hold(types.DeciderKindEgressDomain)
		owner := dcMember(t, dcOwner)
		row := f.listed(owner, "?state=PENDING")[eg.ID.String()]
		if row["rules_unreadable"] != true || row["decidable"] != nil {
			t.Errorf("owner's row rules_unreadable = %v, decidable = %v, want true and not told", row["rules_unreadable"], row["decidable"])
		}
		w := f.decide(owner, eg, "approve", "")
		if w.Code != http.StatusServiceUnavailable || wireReason(t, w) != reasonDecidersUnreadable {
			t.Errorf("the same person's approve: %d %s, want 503 %s", w.Code, w.Body, reasonDecidersUnreadable)
		}
		if f.row(eg).State != types.ApprovalPending {
			t.Errorf("state %s after the refusal, want PENDING", f.row(eg).State)
		}
	})

	t.Run("a hold no decision can take is left out of Waiting on you and attention, ahead of one that can", func(t *testing.T) {
		f := newDCFix(t)
		f.st.setRules(f.root.ID, withMaxScope(dcRule(types.DeciderKindEgressDomain, types.DeciderUnitAdmins), types.ScopeUntil))
		legacy := f.hostHold() // from a proxy that takes no once: it is decided for the run, which the cap refuses
		time.Sleep(2 * time.Millisecond)
		plain := f.hold(types.DeciderKindEgressDomain)
		viewer := dcSecurity(t, dcSec)
		w, rows := f.inbox(viewer, "?decidable_by=me")
		if w.Code != http.StatusOK || len(rows) != 1 || rows[0]["id"] != plain.ID.String() || rows[0]["decidable"] != true {
			t.Errorf("Waiting on you = %d %s, want only the plain egress hold, decidable", w.Code, w.Body)
		}
		ctx := dcCtx(dcSec, oidc.RoleSecurityAdmin, nil, false)
		if f.mayDecideAs(ctx, legacy) || !f.mayDecideAs(ctx, plain) {
			t.Errorf("mayDecide: legacy host hold %v, plain egress hold %v, want false and true (the attention view reads it)", f.mayDecideAs(ctx, legacy), f.mayDecideAs(ctx, plain))
		}
	})

	t.Run("a legacy host hold on a run with no unit, with the global tree unreadable, takes no place in the list", func(t *testing.T) {
		f := newDCFix(t, func(f *dcFix) { f.run.UnitID = nil })
		f.st.setRules(f.root.ID, dcRule(types.DeciderKindEgressDomain, types.DeciderUnitAdmins))
		dcUnreadable["rules"](f.st)
		now := time.Now().UTC()
		// 499 holds a person can decide, then the legacy hold (older than they), then one more they can: the legacy
		// hold would take the last of the 500 places if it counted, and push the last one out.
		f.seedAged(types.ApprovalEgressDomain, f.run.ID, maxDecidableByMe-1, now)
		legacy := f.hostHold()
		legacy.RequestedAt = now.Add(-time.Second)
		f.aps.mu.Lock()
		f.aps.byID[legacy.ID] = legacy
		f.aps.mu.Unlock()
		f.seedAged(types.ApprovalEgressDomain, f.run.ID, 1, now.Add(-2*time.Second))

		viewer := dcSecurity(t, dcSec) // another security admin than the run's creator
		w, rows := f.inbox(viewer, "?decidable_by=me")
		if w.Code != http.StatusOK || len(rows) != maxDecidableByMe || w.Header().Get("X-Wardyn-Truncated") != "" {
			t.Fatalf("Waiting on you = %d, %d rows, truncated %q, want 200 and the %d plain holds, not cut", w.Code, len(rows), w.Header().Get("X-Wardyn-Truncated"), maxDecidableByMe)
		}
		for _, r := range rows {
			if r["id"] == legacy.ID.String() {
				t.Fatal("the legacy host hold is in Waiting on you")
			}
		}
		if f.mayDecideAs(dcCtx(dcSec, oidc.RoleSecurityAdmin, nil, false), legacy) {
			t.Error("mayDecide (attention's read) is true for the legacy hold")
		}
		// A bodyless decision on a legacy hold is decided for the run (hostCallDecisionRule), and the rules that
		// cannot be read cap it at once: capScopeToRule's refusal, a 403 policy refusal on either verb and not a
		// server failure. wantStatus also checks the row stays PENDING.
		for _, verb := range []string{"approve", "deny"} {
			f.wantStatus(verb+" of the legacy hold", f.decide(viewer, legacy, verb, ""), http.StatusForbidden, "decision_scope_above_rule", legacy)
		}
	})

	t.Run("a run whose only hold is a legacy host hold under a cap below run is not waiting for an admin", func(t *testing.T) {
		f := newDCFix(t)
		f.st.setRules(f.root.ID, withMaxScope(dcRule(types.DeciderKindEgressDomain, types.DeciderUnitAdmins), types.ScopeUntil))
		held := func(ap types.ApprovalRequest) types.ApprovalRequest {
			ap.Held = true
			return ap
		}
		legacy := held(f.hostHold())
		plain := held(f.hold(types.DeciderKindEgressDomain))
		req := httptest.NewRequest(http.MethodGet, "/api/v1/runs", nil).WithContext(dcCtx(dcSec, oidc.RoleSecurityAdmin, nil, false))
		for name, tc := range map[string]struct {
			pending []types.ApprovalRequest
			by      types.AttentionBy
		}{
			"only the legacy hold":         {[]types.ApprovalRequest{legacy}, types.AttentionNone},
			"a hold the viewer can decide": {[]types.ApprovalRequest{legacy, plain}, types.AttentionYou},
			"the viewer's own plain hold":  {[]types.ApprovalRequest{plain}, types.AttentionYou},
		} {
			got := f.srv.attention(req, f.run, tc.pending, true)
			if got == nil || got.Kind != types.AttentionApproval || got.By != tc.by || got.Pending != len(tc.pending) {
				t.Errorf("%s: attention = %+v, want approval by %s with %d pending", name, got, tc.by, len(tc.pending))
			}
		}
		// A member's view of it is the same: no administrator can clear it either.
		member := httptest.NewRequest(http.MethodGet, "/api/v1/runs", nil).WithContext(dcCtx(dcOther, oidc.RoleUser, nil, false))
		if got := f.srv.attention(member, f.run, []types.ApprovalRequest{legacy}, false); got == nil || got.By != types.AttentionNone {
			t.Errorf("member view: attention = %+v, want by none", got)
		}
		// A hold someone can clear says more than one nobody can: the member cannot decide the plain hold, an admin can.
		if got := f.srv.attention(member, f.run, []types.ApprovalRequest{legacy, plain}, false); got == nil || got.By != types.AttentionAdmin {
			t.Errorf("member view of the legacy and plain holds: attention = %+v, want by admin", got)
		}
	})
}
