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
	"github.com/cjohnstoniv/wardyn/internal/policyref"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestAuditWithholdsRestrictionIDBelowSecurity: a run.policy.resolve row stores the id of the restriction that decided
// a knob, beside its name. The run's owner reads the row without the id, with provenance.restriction_id named in
// redacted_fields and the name kept; a security admin reads it whole.
func TestAuditWithholdsRestrictionIDBelowSecurity(t *testing.T) {
	id := uuid.New().String()
	run := uuid.New()
	data := mustJSON(effectivePolicyDatum{Provenance: knobProvenance{
		"denied_domains":  {Layer: policyref.LayerRestriction, Name: "visible-name", RestrictionID: id},
		"allowed_domains": {Layer: policyref.LayerDeployment},
	}})
	if !strings.Contains(string(data), id) {
		t.Fatalf("the stored row %s does not carry the restriction id", data)
	}
	st := &auditScopeStore{runs: map[uuid.UUID]types.AgentRun{run: {ID: run, CreatedBy: auditMemberSub}}}
	st.auditByRun = map[uuid.UUID][]types.AuditEvent{run: {{ID: uuid.New(), RunID: &run, Action: "run.policy.resolve", Outcome: "success", Data: data}}}
	cfg := baseTestConfig(newHarness(t), st)
	cfg.OIDC = &oidc.Authenticator{}
	srv := New(cfg)
	path := "/api/v1/audit?run_id=" + run.String()
	owner := doSSO(t, srv, http.MethodGet, path, ssoSession(t, auditMemberSub, "member@corp.example", oidc.RoleUser), "")
	if owner.Code != http.StatusOK || strings.Contains(owner.Body.String(), id) || !strings.Contains(owner.Body.String(), "visible-name") {
		t.Fatalf("owner read = %d %s, want the name and no restriction id", owner.Code, owner.Body)
	}
	var rows []types.AuditEvent
	if err := json.Unmarshal(owner.Body.Bytes(), &rows); err != nil || len(rows) != 1 {
		t.Fatalf("decode the owner's read: %v (%d rows)", err, len(rows))
	}
	var d struct {
		Redacted []string `json:"redacted_fields"`
	}
	if json.Unmarshal(rows[0].Data, &d) != nil || !slices.Contains(d.Redacted, "provenance.restriction_id") {
		t.Errorf("owner row data = %s, want provenance.restriction_id named in redacted_fields", rows[0].Data)
	}
	for _, c := range []*http.Cookie{
		ssoSession(t, "sub-sec", "sec@corp.example", oidc.RoleSecurityAdmin),
	} {
		if w := doSSO(t, srv, http.MethodGet, path, c, ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), id) {
			t.Errorf("security read = %d %s, want the row whole", w.Code, w.Body)
		}
	}
}

// TestWithoutGovernanceDetailKeepsRowsWithoutIDs: a row whose provenance has no restriction id is served as it was.
func TestWithoutGovernanceDetailKeepsRowsWithoutIDs(t *testing.T) {
	in := `{"provenance":{"allowed_domains":{"layer":"deployment"}}}`
	out := withoutGovernanceDetail([]types.AuditEvent{{Action: "run.policy.resolve", Data: json.RawMessage(in)}})
	if string(out[0].Data) != in {
		t.Errorf("projected %s, want %s", out[0].Data, in)
	}
}
