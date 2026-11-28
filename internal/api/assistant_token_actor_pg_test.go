// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/assistant"
	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// An assistant token answers as its person does, user type and e-mail included: a person whose only unit
// membership is keyed on their user type reads that unit through the read tool, and a user_type deny grant on a
// host drops that host from the draft the call returns, which is the answer and writes no session event, as the
// person's own checks do. Skips without WARDYN_TEST_PG.
func TestPG_AssistantTokenAnswersAsThePerson(t *testing.T) {
	a := newAssistantPGEnv(t, newUnitAdminEnv(t, false))
	ctx := context.Background()
	if _, err := a.pg.CreateUserType(ctx, types.UserType{ID: "contractor", Name: "Contractor"}); err != nil {
		t.Fatal(err)
	}
	unit := treeChild(t, a.govEnv, uaUnitBody("ua-contractors", a.a.ID, uaDomains("pypi.org"), nil))
	treeMember(t, a.govEnv, unit, types.CapabilitySubjectUserType, "contractor", 1, false)
	if _, err := a.pg.UpsertCapabilityGrant(ctx, types.CapabilityGrant{ID: uuid.New(), SubjectType: types.CapabilitySubjectUserType,
		Subject: "contractor", Capability: capEgressHost, Value: "blocked.example", Effect: types.CapabilityDeny, CreatedBy: "seed"}); err != nil {
		t.Fatal(err)
	}
	const person = "sub-ua-token-contractor"
	email := person + "@corp.example"
	if err := a.pg.PutPrincipalGroups(ctx, person, "", email, []string{}, false, time.Time{}); err != nil {
		t.Fatal(err)
	}
	exp := time.Now().UTC().Add(time.Hour)
	raw := apiTokenPrefix + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := a.pg.CreateAPIToken(ctx, types.APIToken{ID: uuid.New(), Principal: person, Email: email, Role: oidc.RoleUser,
		UserType: "contractor", Groups: []string{}, GroupsTruncated: new(bool), Name: "agent", Kind: types.APITokenKindAssistant,
		ExpiresAt: &exp}, raw); err != nil {
		t.Fatalf("the assistant kind needs migration 0449: %v", err)
	}
	call := func(name, body string) *httptest.ResponseRecorder {
		return do(t, a.srv, http.MethodPost, assistantToolsPath(name), raw, body)
	}
	var unitRead struct {
		Name string `json:"name"`
	}
	assistantDecode(t, call(types.AssistantToolRead, `{"purpose":"compose","target":{"kind":"template","id":"new"},"args":{"kind":"unit"}}`), &unitRead)
	if unitRead.Name != unit.Name {
		t.Errorf("read unit = %q, want %q, the unit keyed on the person's user type", unitRead.Name, unit.Name)
	}
	blocked := assistant.Dropped{Host: "blocked.example", Code: assistant.DropNotGranted, AdminChangeApprovals: 0}
	doc := map[string]any{"api_version": "v1", "kind": "Template",
		"intent": map[string]any{"inline_policy": map[string]any{"allowed_domains": []string{"pypi.org", "blocked.example"}, "min_confinement_class": "CC2"}}}
	args := mustJSONBytes(t, map[string]any{"target_kind": "template", "parts": []map[string]any{{"section": "document", "value": doc}}})
	body := mustJSONBytes(t, map[string]any{"purpose": "compose", "target": map[string]string{"kind": "template", "id": "new"}, "args": json.RawMessage(args)})
	var p assistantProposal
	assistantDecode(t, call(types.AssistantToolDraft, string(body)), &p)
	if !slices.Contains(p.Dropped, blocked) {
		t.Errorf("draft dropped %+v, want %+v", p.Dropped, blocked)
	}
}
