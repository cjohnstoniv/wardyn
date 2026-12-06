// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"net/http"
	"testing"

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
}
