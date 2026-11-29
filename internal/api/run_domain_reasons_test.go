// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const reasonSentinel = "SENTINEL-REASON-1769"

// TestDispatchDomainReasons (CHECK h): what run.policy.resolve records from the ceiling dispatch holds. A wildcard
// the boundary and the unit both give a reason lists both; a served shared host with no layer reason is listed with
// none; a narrow entry is not listed; a run with no broad entry records an empty, present list. The old code has
// no domain_reasons key on the envelope at all.
func TestDispatchDomainReasons(t *testing.T) {
	unit := uuid.New()
	c := governanceCeiling{
		boundary: &types.Boundary{Mode: types.BoundaryHardLimits, DomainReasons: map[string]string{drWild: "boundary reason"}},
		Unit:     &ResolvedUnit{ID: unit, Chain: []unitLink{{ID: unit, DomainReasons: map[string]string{drWild: "unit reason", drNarrow: "narrow"}}}},
	}
	srv := &Server{}
	layers := ceilingForDispatch(c, adoEntraUngraded(), bedrockCredUngraded()).reasonLayers
	got := srv.dispatchDomainReasons([]string{drNarrow, "s3.amazonaws.com", drWild}, layers)
	want := []dispatchDomainReason{
		{Entry: drWild, Reasons: []dispatchDomainReasonLayer{{Layer: "boundary", Reason: "boundary reason"}, {Layer: "unit", UnitID: &unit, Reason: "unit reason"}}},
		{Entry: "s3.amazonaws.com", Reasons: []dispatchDomainReasonLayer{}},
	}
	if string(mustJSON(got)) != string(mustJSON(want)) {
		t.Fatalf("recorded %s, want %s", mustJSON(got), mustJSON(want))
	}
	none := effectivePolicyDatum{dispatchDomainReasonsField: dispatchDomainReasonsField{DomainReasons: srv.dispatchDomainReasons([]string{drNarrow}, layers)}}
	if !strings.Contains(string(mustJSON(none)), `"domain_reasons":[]`) {
		t.Errorf("a run with no broad entry records %s, want domain_reasons: []", mustJSON(none))
	}
	if strings.Contains(string(mustJSON(effectivePolicyDatum{})), "domain_reasons") {
		t.Error("an envelope with no record carries a domain_reasons key")
	}
}

// TestWithRecordedReasons (CHECK i2, guards): walls reads the record and never classifies again. An entry the
// record lists is required with its reasons; one it does not list, and every path of an envelope with no record,
// carries neither field (both pass on the old code by construction, beside the first assertion, which does not).
func TestWithRecordedReasons(t *testing.T) {
	record := []dispatchDomainReason{{Entry: "files.example", Reasons: []dispatchDomainReasonLayer{}},
		{Entry: drWild, Reasons: []dispatchDomainReasonLayer{{Layer: "boundary", Reason: "r"}}}}
	paths := runWallsPaths(types.RunPolicySpec{AllowedDomains: []string{"files.example", drWild, "other.example"}})
	withRecordedReasons(paths, &record)
	if !paths[0].ReasonRequired || len(paths[0].Reasons) != 0 || !paths[1].ReasonRequired || len(paths[1].Reasons) != 1 || paths[1].Reasons[0].Reason != "r" {
		t.Errorf("recorded paths = %+v", paths)
	}
	if paths[2].ReasonRequired || paths[2].Reasons != nil {
		t.Errorf("an entry the record does not list = %+v, want neither field", paths[2])
	}
	bare := runWallsPaths(types.RunPolicySpec{AllowedDomains: []string{drWild}})
	withRecordedReasons(bare, nil)
	if raw := string(mustJSON(bare)); strings.Contains(raw, "reason") {
		t.Errorf("a pre-reasons envelope's paths = %s, want no reason fields", raw)
	}
}

// TestAuditWithholdsDomainReasonsBelowSecurity (CHECK k, A5): the run's owner reads run.policy.resolve, and a row
// under its legacy name run.policy.effective, without domain_reasons on GET /audit and on the export, with the key
// named in redacted_fields and no byte of the sentinel; a security admin and a super admin read it. The old code
// serves the owner the sentinel.
func TestAuditWithholdsDomainReasonsBelowSecurity(t *testing.T) {
	run := uuid.New()
	data := mustJSON(map[string]any{"allowed_domains": []string{drWild},
		"domain_reasons": []dispatchDomainReason{{Entry: drWild, Reasons: []dispatchDomainReasonLayer{{Layer: "unit", Reason: reasonSentinel}}}}})
	st := &auditScopeStore{runs: map[uuid.UUID]types.AgentRun{run: {ID: run, CreatedBy: auditMemberSub}}}
	st.auditByRun = map[uuid.UUID][]types.AuditEvent{run: {
		{ID: uuid.New(), RunID: &run, Action: "run.policy.resolve", Outcome: "success", Data: data},
		{ID: uuid.New(), RunID: &run, Action: "run.policy.effective", Outcome: "success", Data: data},
	}}
	cfg := baseTestConfig(newHarness(t), st)
	cfg.OIDC = &oidc.Authenticator{}
	srv := New(cfg)
	owner := ssoSession(t, auditMemberSub, "member@corp.example", oidc.RoleUser)
	for _, path := range []string{"/api/v1/audit?run_id=" + run.String(), "/api/v1/audit/export?run_id=" + run.String()} {
		w := doSSO(t, srv, http.MethodGet, path, owner, "")
		if w.Code != http.StatusOK || strings.Contains(w.Body.String(), reasonSentinel) {
			t.Fatalf("owner %s = %d, carries the sentinel: %s", path, w.Code, w.Body)
		}
		var rows []types.AuditEvent
		if strings.HasPrefix(path, "/api/v1/audit/export") {
			dec := json.NewDecoder(strings.NewReader(w.Body.String()))
			for dec.More() {
				var ev types.AuditEvent
				if err := dec.Decode(&ev); err != nil {
					t.Fatalf("decode the export: %v", err)
				}
				rows = append(rows, ev)
			}
		} else if err := json.Unmarshal(w.Body.Bytes(), &rows); err != nil {
			t.Fatalf("decode GET /audit: %v", err)
		}
		if len(rows) != 2 {
			t.Fatalf("owner %s: %d rows, want 2", path, len(rows))
		}
		for _, ev := range rows {
			var d struct {
				Redacted []string        `json:"redacted_fields"`
				Reasons  json.RawMessage `json:"domain_reasons"`
			}
			if err := json.Unmarshal(ev.Data, &d); err != nil || d.Reasons != nil || !slices.Contains(d.Redacted, "domain_reasons") {
				t.Errorf("owner %s %s data = %s, want domain_reasons withheld and named", path, ev.Action, ev.Data)
			}
		}
	}
	for _, c := range []*http.Cookie{
		ssoSession(t, "sub-sec", "sec@corp.example", oidc.RoleSecurityAdmin),
		ssoSession(t, "sub-admin", "admin@corp.example", oidc.RoleAdmin),
	} {
		for _, path := range []string{"/api/v1/audit?run_id=" + run.String(), "/api/v1/audit/export?run_id=" + run.String()} {
			if w := doSSO(t, srv, http.MethodGet, path, c, ""); w.Code != http.StatusOK || strings.Count(w.Body.String(), reasonSentinel) != 2 {
				t.Errorf("%s %s = %d %s, want both rows with the sentinel", c.Value[:8], path, w.Code, w.Body)
			}
		}
	}
	// A unit admin's audit view serves allow-listed keys only, and domain_reasons is not one.
	if v := unitView(st.auditByRun[run][0]); strings.Contains(string(mustJSON(v)), reasonSentinel) {
		t.Errorf("the unit view carries the sentinel: %s", mustJSON(v))
	}
}

// TestWithoutGovernanceDetailKeepsOtherRedactions: the withheld key joins redacted_fields the host projection
// already wrote, and a row with no reasons is served as it was.
func TestWithoutGovernanceDetailKeepsOtherRedactions(t *testing.T) {
	evs := []types.AuditEvent{
		{Action: "run.policy.resolve", Data: json.RawMessage(`{"domain_reasons":[],"redacted_fields":["workspace_mounts.source"]}`)},
		{Action: "run.policy.resolve", Data: json.RawMessage(`{"allowed_domains":["a.example"]}`)},
	}
	out := withoutGovernanceDetail(evs)
	if string(out[0].Data) != `{"redacted_fields":["domain_reasons","workspace_mounts.source"]}` {
		t.Errorf("projected %s", out[0].Data)
	}
	if string(out[1].Data) != `{"allowed_domains":["a.example"]}` {
		t.Errorf("a row with no reasons changed: %s", out[1].Data)
	}
	if !strings.Contains(string(evs[0].Data), "domain_reasons\":[]") {
		t.Error("the projection edited the caller's slice")
	}
}
