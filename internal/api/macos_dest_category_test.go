// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/identity"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A macOS VM run's refusal of one of Apple's service hosts names that destination, whoever asked: the task's own
// request and the guest's relayed one to the same name are tagged the same, and so is a vmnet relay drop that refuses
// a flow to a listed name for what it is. A vmnet drop that names only an address or nothing, an SNI or Host
// mismatch on a listed name (a possible spoof), a host off the list, a refusal that is not of a destination class,
// and every refusal of a run of another kind carry no dest_category.
func TestDecisionEvents_MacOSRefusalNamesTheDestination(t *testing.T) {
	h := newHarness(t)
	srv, _ := callEndServer(h, &batchDoorStore{}, false)
	claims := &identity.Claims{RunID: uuid.New(), SPIFFEID: "spiffe://wardyn.local/run/x"}
	deny := func(host, rule string, relayed bool) egress.DecisionLog {
		return egress.DecisionLog{Request: egress.Request{Host: host, Port: 443, Relayed: relayed}, Decision: egress.Deny, RuleSource: rule}
	}
	cases := []struct {
		name   string
		dl     egress.DecisionLog
		tagged bool
	}{
		{"task request", deny("gdmf.apple.com", egress.RuleSourcePolicyDenied, false), true},
		{"guest request", deny("gdmf.apple.com", egress.RuleSourcePolicyDenied, true), true},
		{"not on the allow list", deny("mesu.apple.com", egress.RuleSourceDefaultDeny, false), true},
		{"vmnet udp, an address", deny("17.253.144.10", "vmnet:udp", true), false},
		{"vmnet dropped frame, no name", deny("", "vmnet:dropped-frame", true), false},
		{"vmnet first flight to a listed name", deny("gdmf.apple.com", "vmnet:first-flight-timeout", true), true},
		{"vmnet tunnel limit on a listed name", deny("gdmf.apple.com", "vmnet:tunnel-limit", true), true},
		{"vmnet sni mismatch on a listed name", deny("gdmf.apple.com", "vmnet:sni-mismatch", true), false},
		{"vmnet host mismatch on a listed name", deny("gdmf.apple.com", "vmnet:host-mismatch", true), false},
		{"host off the list", deny("courier.push.apple.com", egress.RuleSourcePolicyDenied, true), false},
		{"refused after the list allowed it", deny("gdmf.apple.com", "builtin:dial-failed", false), false},
		{"allowed", egress.DecisionLog{Request: egress.Request{Host: "gdmf.apple.com", Port: 443}, Decision: egress.Allow, RuleSource: egress.RuleSourcePolicyAllowed}, false},
	}
	for _, kind := range []types.MachineKind{types.MachineMacOSVM, types.MachineLinuxVM, types.MachineWindowsVM, types.MachineContainer} {
		ctx := contextWithLiveRun(context.Background(), &types.AgentRun{ID: claims.RunID, State: types.RunRunning, MachineKind: kind})
		for _, c := range cases {
			ev, _ := srv.decisionEvents(ctx, claims, "", c.dl)
			got, _ := callRowData(t, *ev)["dest_category"].(string)
			want := ""
			if kind == types.MachineMacOSVM && c.tagged {
				want = egress.DestCategoryAppleSystemService
			}
			if got != want {
				t.Errorf("%s, %s: dest_category %q, want %q", kind, c.name, got, want)
			}
		}
	}
	// No run from the liveness gate: nothing is tagged.
	ev, _ := srv.decisionEvents(context.Background(), claims, "", cases[0].dl)
	if _, ok := callRowData(t, *ev)["dest_category"]; ok {
		t.Error("a decision with no gate run carries dest_category")
	}
}

// The tag is by destination and refusal class even for a name the run's policy covers: an explicit
// deny of a listed host the operator also allows, and a default-deny of a listed host on a port its allow does not
// cover, are tagged too, so the opt-in filter hides them. The proxy's own evaluator decides each verdict here.
func TestDecisionEvents_MacOSCoveredNameRefusalsAreTagged(t *testing.T) {
	h := newHarness(t)
	srv, _ := callEndServer(h, &batchDoorStore{}, false)
	claims := &identity.Claims{RunID: uuid.New(), SPIFFEID: "spiffe://wardyn.local/run/x"}
	ctx := contextWithLiveRun(context.Background(), &types.AgentRun{ID: claims.RunID, State: types.RunRunning, MachineKind: types.MachineMacOSVM})
	for _, c := range []struct {
		name string
		spec types.RunPolicySpec
		port int
		want egress.HostVerdict
		rule string
	}{
		{"allow plus explicit deny", types.RunPolicySpec{AllowedDomains: []string{"gdmf.apple.com"}, DeniedDomains: []string{"gdmf.apple.com"}},
			443, egress.VerdictDeny, egress.RuleSourcePolicyDenied},
		{"port the allow does not cover", types.RunPolicySpec{AllowedDomains: []string{"gdmf.apple.com:443"}},
			8443, egress.VerdictUnknown, egress.RuleSourceDefaultDeny},
	} {
		spec := c.spec
		spec.DeniedDomains = appendMacOSBootDenials(types.MachineMacOSVM, spec)
		req := egress.Request{Host: "gdmf.apple.com", Port: c.port}
		v, err := proxy.NewBuiltinEvaluator(spec).EvaluateHost(context.Background(), req)
		if err != nil || v != c.want {
			t.Fatalf("%s: verdict %q (%v), want %q", c.name, v, err, c.want)
		}
		ev, _ := srv.decisionEvents(ctx, claims, "", egress.DecisionLog{Request: req, Decision: egress.Deny, RuleSource: c.rule})
		if got := callRowData(t, *ev)["dest_category"]; got != egress.DestCategoryAppleSystemService {
			t.Errorf("%s: dest_category %v, want %q", c.name, got, egress.DestCategoryAppleSystemService)
		}
	}
}

// ?exclude_dest_category= is an opt-in on both read paths and the export: the default view serves every row, the
// opt-in leaves out the rows tagged apple_system_service (a destination filter, so the task's own refused request
// to a listed host goes too), and any other value is a 400.
func TestAuditFilter_ExcludeDestCategoryIsOptIn(t *testing.T) {
	h := newHarness(t)
	row := func(data string) types.AuditEvent {
		return types.AuditEvent{ID: uuid.New(), ActorType: types.ActorAgent, Actor: "spiffe://wardyn.local/run/x",
			Action: "egress.deny", Outcome: "denied", Data: json.RawMessage(data)}
	}
	tagged := `{"host":"gdmf.apple.com","rule_source":"policy:denied","dest_category":"apple_system_service"}`
	events := append(auditFilterFixture(), row(tagged), row(tagged),
		row(`{"host":"17.253.144.10","rule_source":"vmnet:udp"}`), row(`{"host":"example.com","rule_source":"policy:default-deny"}`))
	untagged := func(got []types.AuditEvent) bool {
		return !slices.ContainsFunc(got, func(e types.AuditEvent) bool {
			var d map[string]any
			return json.Unmarshal(e.Data, &d) == nil && d["dest_category"] != nil
		})
	}
	for _, tc := range []struct {
		name  string
		store store.Store
	}{
		{"pager", &pagerFake{recentAudit: events}},
		{"fetch-all fallback", &nonPagerAuditStore{events: events}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := New(baseTestConfig(h, tc.store))
			if got := getAuditEvents(t, srv, ""); len(got) != len(events) {
				t.Errorf("default view: got %d events, want all %d", len(got), len(events))
			}
			if got := getAuditEvents(t, srv, "?exclude_dest_category=apple_system_service"); len(got) != len(events)-2 || !untagged(got) {
				t.Errorf("?exclude_dest_category=: got %+v, want the %d untagged rows", got, len(events)-2)
			}
			for _, bad := range []string{"apple", "APPLE_SYSTEM_SERVICE", "unknown"} {
				w := do(t, srv, http.MethodGet, "/api/v1/audit?exclude_dest_category="+bad, adminToken, "")
				var eb struct{ Reason string }
				_ = json.Unmarshal(w.Body.Bytes(), &eb)
				if w.Code != http.StatusBadRequest || eb.Reason != reasonAuditInvalidDestCategory {
					t.Errorf("?exclude_dest_category=%s: %d %s, want 400 %s", bad, w.Code, w.Body.String(), reasonAuditInvalidDestCategory)
				}
			}
		})
	}
	srv := New(baseTestConfig(h, &pagerFake{recentAudit: events}))
	w := do(t, srv, http.MethodGet, "/api/v1/audit/export?exclude_dest_category=apple_system_service", adminToken, "")
	if lines := ndjsonLines(t, w.Body.Bytes()); len(lines) != len(events)-2 || !untagged(lines) {
		t.Fatalf("export with the opt-in = %+v, want the %d untagged rows", lines, len(events)-2)
	}
}
