// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"net/http"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestDecidersProjectionNamesTheEffectiveCap: a PENDING egress row names the widest scope decide accepts for it,
// not only a max_scope the rule sets: run under a rule that sets none (decide refuses always under any rule), the
// rule's own cap when it sets one, once while a security caller's rules cannot be read, and no cap where no rule
// governs. A credential row keeps the rule's own cap.
func TestDecidersProjectionNamesTheEffectiveCap(t *testing.T) {
	for _, tc := range []struct {
		name   string
		rules  []types.DeciderRule
		broken string
		egress any
	}{
		{name: "a rule with no cap", rules: []types.DeciderRule{dcRule(types.DeciderKindEgressDomain, types.DeciderUnitAdmins)}, egress: string(types.ScopeRun)},
		{name: "a rule capped at until", rules: []types.DeciderRule{withMaxScope(dcRule(types.DeciderKindEgressDomain, types.DeciderUnitAdmins), types.ScopeUntil)}, egress: string(types.ScopeUntil)},
		{name: "a rule for another kind", rules: []types.DeciderRule{dcRule(types.DeciderKindCredential, types.DeciderUnitAdmins)}, egress: nil},
		{name: "rules that cannot be read", rules: []types.DeciderRule{dcRule(types.DeciderKindEgressDomain, types.DeciderUnitAdmins)}, broken: "rules", egress: string(types.ScopeOnce)},
		{name: "a unit tree that cannot be read", rules: []types.DeciderRule{dcRule(types.DeciderKindEgressDomain, types.DeciderUnitAdmins)}, broken: "unit tree", egress: string(types.ScopeOnce)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDCFix(t)
			f.st.setRules(f.root.ID, tc.rules...)
			if tc.broken != "" {
				dcUnreadable[tc.broken](f.st)
			}
			ap := f.hold(types.DeciderKindEgressDomain)
			cred := f.hold(types.DeciderKindCredential)
			w, rows := f.inbox(dcSecurity(t, dcSec), "?state=PENDING")
			if w.Code != http.StatusOK {
				t.Fatalf("list: %d %s", w.Code, w.Body)
			}
			byID := map[string]map[string]any{}
			for _, r := range rows {
				byID[r["id"].(string)] = r
			}
			if r, ok := byID[ap.ID.String()]; !ok || r["max_scope"] != tc.egress {
				t.Errorf("egress row max_scope %v (listed %v), want %v", r["max_scope"], ok, tc.egress)
			}
			if r, ok := byID[cred.ID.String()]; ok && r["max_scope"] != nil {
				t.Errorf("credential row max_scope %v, want the rule's own (none)", r["max_scope"])
			}
		})
	}
}

func withMaxScope(r types.DeciderRule, s types.ApprovalScope) types.DeciderRule {
	r.MaxScope = s
	return r
}
