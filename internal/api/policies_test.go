// Copyright 2025 The Wardyn Authors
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

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// These tests exercise the admin-gated policy routes WITHOUT a Postgres pool.
// They deliberately cover only the paths that fail closed BEFORE any store call:
// auth gating, body/spec validation (400), and id parsing (400). The happy-path
// store round-trip (list/get/create/update/delete against a real DB) is covered
// by the WARDYN_TEST_PG-gated store test (internal/store/store_policy_pg_test.go).

func TestPolicyRoutesRequireAdminAuth(t *testing.T) {
	h := newHarness(t)
	cases := []struct {
		method, path string
	}{
		{http.MethodGet, "/api/v1/policies"},
		{http.MethodPost, "/api/v1/policies"},
		{http.MethodGet, "/api/v1/policies/" + uuid.New().String()},
		{http.MethodPut, "/api/v1/policies/" + uuid.New().String()},
		{http.MethodDelete, "/api/v1/policies/" + uuid.New().String()},
	}
	for _, c := range cases {
		// No token.
		if w := do(t, h.srv, c.method, c.path, "", ""); w.Code != http.StatusUnauthorized {
			t.Errorf("%s %s no token: code = %d, want 401", c.method, c.path, w.Code)
		}
		// Wrong token.
		if w := do(t, h.srv, c.method, c.path, "wrong", ""); w.Code != http.StatusUnauthorized {
			t.Errorf("%s %s wrong token: code = %d, want 401", c.method, c.path, w.Code)
		}
	}
}

func TestCreatePolicyValidation(t *testing.T) {
	h := newHarness(t)
	cases := []struct {
		name string
		body string
	}{
		{"invalid json", `{not json`},
		{"missing name", `{"spec":{"min_confinement_class":"CC2"}}`},
		{"blank name", `{"name":"   ","spec":{"min_confinement_class":"CC2"}}`},
		{"missing min cc", `{"name":"p","spec":{}}`},
		{"unknown min cc", `{"name":"p","spec":{"min_confinement_class":"CC9"}}`},
		{"unknown grant kind", `{"name":"p","spec":{"min_confinement_class":"CC2","eligible_grants":[{"kind":"weird"}]}}`},
		{"negative ttl", `{"name":"p","spec":{"min_confinement_class":"CC2","eligible_grants":[{"kind":"api_key","ttl_seconds":-1}]}}`},
		{"owner_only on a kind naming no secret", `{"name":"p","spec":{"min_confinement_class":"CC2","eligible_grants":[{"kind":"cloud_sts","owner_only":true}]}}`},
		{"unknown field (typo)", `{"name":"p","spec":{"min_confinement_class":"CC2","allowd_domains":["x"]}}`},
	}
	for _, c := range cases {
		w := do(t, h.srv, http.MethodPost, "/api/v1/policies", adminToken, c.body)
		if w.Code != http.StatusBadRequest {
			t.Errorf("create %q: code = %d, want 400; body=%s", c.name, w.Code, w.Body.String())
		}
	}
}

// TestCreatePolicy_RetiredSentinelRefused: a retired shared-subscription
// sentinel is a reserved name, refused before the policy is stored. (It was
// the one author-time "secret: " refusal validatePolicySpec did not already
// make — a sentinel with no token provider behind it.)
func TestCreatePolicy_RetiredSentinelRefused(t *testing.T) {
	h := newHarness(t)
	body := `{"name":"p","spec":{"min_confinement_class":"CC2","allowed_domains":["api.anthropic.com"],` +
		`"eligible_grants":[{"kind":"api_key","scope":{"host":"api.anthropic.com","secret_name":"` + types.SubscriptionOAuthSecret + `"}}]}}`
	w := do(t, h.srv, http.MethodPost, "/api/v1/policies", adminToken, body)
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "reserved secret name") {
		t.Fatalf("code = %d body=%s, want 400 naming the reserved secret name", w.Code, w.Body.String())
	}
}

func TestUpdatePolicyValidation(t *testing.T) {
	h := newHarness(t)
	id := uuid.New().String()
	// Invalid body must 400 before the store is ever touched (no pool wired here).
	if w := do(t, h.srv, http.MethodPut, "/api/v1/policies/"+id,
		adminToken, `{"name":"p","spec":{"min_confinement_class":"CC9"}}`); w.Code != http.StatusBadRequest {
		t.Errorf("update invalid spec: code = %d, want 400; body=%s", w.Code, w.Body.String())
	}
	// A malformed id is rejected with 400 before any decode/store work.
	if w := do(t, h.srv, http.MethodPut, "/api/v1/policies/not-a-uuid",
		adminToken, `{"name":"p","spec":{"min_confinement_class":"CC2"}}`); w.Code != http.StatusBadRequest {
		t.Errorf("update bad id: code = %d, want 400", w.Code)
	}
}

// TestRedactPolicyForRead is the read-path belt-and-braces: a policy
// read must never echo a raw llm_inspection secret VALUE back to a caller,
// even though validatePolicySpec already refuses to persist one (defense in
// depth against a migration/direct-DB-edit violating that invariant). Names
// are not sensitive the way values are and survive redaction untouched.
func TestRedactPolicyForRead(t *testing.T) {
	p := types.RunPolicy{
		Spec: types.RunPolicySpec{
			MinConfinementClass: types.CC2,
			LLMInspection: &types.LLMInspectionSpec{
				Mode: "alert", DetectSecrets: true,
				WorkspaceSecretNames:  []string{"prod-db-password"},
				WorkspaceSecretValues: []string{"a-value-that-must-never-be-read-back"},
			},
		},
	}
	got := redactPolicyForRead(p, specReadFull)
	if got.Spec.LLMInspection == nil {
		t.Fatal("llm_inspection dropped entirely; want it kept (only values redacted)")
	}
	if len(got.Spec.LLMInspection.WorkspaceSecretValues) != 1 {
		t.Fatalf("expected values replaced by a one-element count placeholder, got %v", got.Spec.LLMInspection.WorkspaceSecretValues)
	}
	if strings.Contains(got.Spec.LLMInspection.WorkspaceSecretValues[0], "must-never-be-read-back") {
		t.Errorf("W12-S1-1: policy read DTO leaked the raw secret value: %v", got.Spec.LLMInspection.WorkspaceSecretValues)
	}
	if len(got.Spec.LLMInspection.WorkspaceSecretNames) != 1 || got.Spec.LLMInspection.WorkspaceSecretNames[0] != "prod-db-password" {
		t.Errorf("names must survive redaction (only values are sensitive), got %v", got.Spec.LLMInspection.WorkspaceSecretNames)
	}
	// The ORIGINAL policy's own LLMInspection must not be mutated in place.
	if p.Spec.LLMInspection.WorkspaceSecretValues[0] != "a-value-that-must-never-be-read-back" {
		t.Errorf("redactPolicyForRead must not mutate the input policy's own LLMInspection, got %q", p.Spec.LLMInspection.WorkspaceSecretValues[0])
	}

	// A policy with no llm_inspection (or no values) passes through unchanged.
	plain := types.RunPolicy{Spec: types.RunPolicySpec{MinConfinementClass: types.CC1}}
	if got := redactPolicyForRead(plain, specReadFull); got.Spec.LLMInspection != nil {
		t.Errorf("a policy with no llm_inspection must pass through unchanged, got %+v", got.Spec.LLMInspection)
	}
}

// TestGetDefaultPolicy pins that the control plane's ceiling policy
// (Config.DefaultPolicy — the same value composer.Clamp bounds a member's
// inline policy against) is readable, redacted the same way a stored
// policy's read path is. "default" is a static route registered ahead of
// /policies/{id}, so it must never fall into parseIDParam's bad-uuid 400.
func TestGetDefaultPolicy(t *testing.T) {
	h := newHarness(t)
	h.srv.cfg.DefaultPolicy = types.RunPolicySpec{
		MinConfinementClass: types.CC2,
		AllowedDomains:      []string{"api.anthropic.com"},
		LLMInspection: &types.LLMInspectionSpec{
			Mode: "alert", DetectSecrets: true,
			WorkspaceSecretValues: []string{"must-never-be-read-back"},
		},
	}
	w := do(t, h.srv, http.MethodGet, "/api/v1/policies/default", adminToken, "")
	if w.Code != http.StatusOK {
		t.Fatalf("code = %d, want 200; body=%s", w.Code, w.Body.String())
	}
	var got types.RunPolicySpec
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if got.MinConfinementClass != types.CC2 {
		t.Errorf("min_confinement_class = %q, want CC2", got.MinConfinementClass)
	}
	if got.LLMInspection == nil || strings.Contains(got.LLMInspection.WorkspaceSecretValues[0], "must-never-be-read-back") {
		t.Errorf("W12-S1-1 redaction not applied to the default-policy read: %+v", got.LLMInspection)
	}
}

// TestGetDefaultPolicyRedactsForMembers: GET /policies/default is
// member-reachable (a member is the one clamped by the ceiling), and the
// ceiling names OPERATOR-only detail — the host paths behind workspace_mounts
// and the stored-secret names on the eligible grants, the very names the
// `secret` capability exists to bound. A member sees the shape they are
// clamped by; an operator still sees the whole thing.
func TestGetDefaultPolicyRedactsForMembers(t *testing.T) {
	h := newHarness(t)
	cfg := baseTestConfig(h, rbacStore{})
	cfg.OIDC = &oidc.Authenticator{}
	cfg.DefaultPolicy = types.RunPolicySpec{
		MinConfinementClass: types.CC2,
		AllowedDomains:      []string{"api.anthropic.com"},
		WorkspaceMounts: []types.WorkspaceMount{
			{Source: "/home/operator/.claude", Target: "/home/agent/.claude"},
		},
		EligibleGrants: []types.GrantSpec{
			{Kind: types.GrantAPIKey, Scope: mustJSON(map[string]any{"host": "api.anthropic.com", "secret_name": "prod-anthropic-key"})},
			{Kind: types.GrantSSHKey, Scope: mustJSON(map[string]any{"host": "github.com", "key_secret_ref": "deploy-key", "known_hosts_secret_ref": "gh-known-hosts"})},
		},
	}
	srv := New(cfg)

	read := func(t *testing.T, sess *http.Cookie) (types.RunPolicySpec, string) {
		t.Helper()
		w := doSSO(t, srv, http.MethodGet, "/api/v1/policies/default", sess, "")
		if w.Code != http.StatusOK {
			t.Fatalf("code = %d, want 200: %s", w.Code, w.Body.String())
		}
		var got types.RunPolicySpec
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatalf("decode: %v", err)
		}
		return got, w.Body.String()
	}

	member, raw := read(t, ssoSession(t, "sub-pol-member", "dev@corp.example", oidc.RoleUser))
	for _, leak := range []string{"/home/operator/.claude", "prod-anthropic-key", "deploy-key", "gh-known-hosts"} {
		if strings.Contains(raw, leak) {
			t.Errorf("member read leaked %q: %s", leak, raw)
		}
	}
	// What a member IS clamped by stays readable — the redaction must not turn
	// the ceiling into a blank page.
	if len(member.AllowedDomains) != 1 || member.MinConfinementClass != types.CC2 {
		t.Errorf("member read lost the ceiling itself: %+v", member)
	}
	if len(member.WorkspaceMounts) != 1 || member.WorkspaceMounts[0].Target != "/home/agent/.claude" {
		t.Errorf("member read lost the mount targets: %+v", member.WorkspaceMounts)
	}
	if len(member.EligibleGrants) != 2 || !strings.Contains(string(member.EligibleGrants[0].Scope), "api.anthropic.com") {
		t.Errorf("member read lost the grant kinds/hosts: %+v", member.EligibleGrants)
	}

	_, adminRaw := read(t, ssoSession(t, "sub-pol-admin", "admin@corp.example", oidc.RoleAdmin))
	for _, want := range []string{"/home/operator/.claude", "prod-anthropic-key", "deploy-key", "gh-known-hosts"} {
		if !strings.Contains(adminRaw, want) {
			t.Errorf("operator read lost %q: %s", want, adminRaw)
		}
	}
	// The config the server holds for its whole life must not have been
	// redacted in place by the member's read.
	if srv.cfg.DefaultPolicy.WorkspaceMounts[0].Source != "/home/operator/.claude" {
		t.Fatalf("a member read mutated Config.DefaultPolicy: %+v", srv.cfg.DefaultPolicy.WorkspaceMounts)
	}
}

// duplicateNamePolicyStore fakes the run_policies.name UNIQUE constraint's
// 23505 failure that store.PG.CreatePolicy now maps to store.ErrConflict.
type duplicateNamePolicyStore struct {
	unsupportedRunStore
}

func (duplicateNamePolicyStore) CreatePolicy(context.Context, types.RunPolicy) (types.RunPolicy, error) {
	return types.RunPolicy{}, store.ErrConflict
}

// GetPolicy answers the create's after-read: the refused insert wrote no row under the new id.
func (duplicateNamePolicyStore) GetPolicy(context.Context, uuid.UUID) (types.RunPolicy, error) {
	return types.RunPolicy{}, store.ErrNotFound
}

// TestCreatePolicyDuplicateName pins that a duplicate policy name must
// surface as a caller-actionable 409, never a blanket 500 (raw driver
// error text).
func TestCreatePolicyDuplicateName(t *testing.T) {
	h := newHarness(t)
	srv := New(baseTestConfig(h, duplicateNamePolicyStore{}))
	w := do(t, srv, http.MethodPost, "/api/v1/policies", adminToken,
		`{"name":"prod","spec":{"min_confinement_class":"CC2"}}`)
	if w.Code != http.StatusConflict {
		t.Fatalf("code = %d, want 409; body=%s", w.Code, w.Body.String())
	}
	if w.Code == http.StatusInternalServerError {
		t.Errorf("must never fall through to the raw-500 path")
	}
}

func TestGetDeletePolicyBadID(t *testing.T) {
	h := newHarness(t)
	// Malformed ids are rejected with 400 before any store call (pool-free).
	if w := do(t, h.srv, http.MethodGet, "/api/v1/policies/not-a-uuid", adminToken, ""); w.Code != http.StatusBadRequest {
		t.Errorf("get bad id: code = %d, want 400", w.Code)
	}
	if w := do(t, h.srv, http.MethodDelete, "/api/v1/policies/not-a-uuid", adminToken, ""); w.Code != http.StatusBadRequest {
		t.Errorf("delete bad id: code = %d, want 400", w.Code)
	}
}

// The scope decoders match keys without regard to case, so a member read strips
// a secret-naming key whatever its spelling.
func TestRedactScopeSecretRefsIgnoresKeyCase(t *testing.T) {
	got := string(redactScopeSecretRefs(json.RawMessage(`{"host":"github.com","Secret_Name":"n","KEY_SECRET_REF":"k"}`)))
	if got != `{"host":"github.com"}` {
		t.Errorf("redactScopeSecretRefs = %s, want only the host kept", got)
	}
}

// A member must not read the operator's llm_inspection.workspace_secret_names on any of the three
// policy reads; an admin still sees them.
func TestPolicyReadsRedactWorkspaceSecretNamesForMembers(t *testing.T) {
	spec := types.RunPolicySpec{
		MinConfinementClass: types.CC2,
		LLMInspection: &types.LLMInspectionSpec{
			Mode: "alert", DetectSecrets: true,
			WorkspaceSecretNames: []string{"prod-db-password", "stripe-key"},
		},
	}
	pol := types.RunPolicy{ID: uuid.New(), Name: "p", Spec: spec}
	names := func(t *testing.T, body []byte, route string) []string {
		t.Helper()
		var rp types.RunPolicy
		switch route {
		case "list":
			var l []types.RunPolicy
			if err := json.Unmarshal(body, &l); err != nil || len(l) != 1 {
				t.Fatalf("list body: %v %s", err, body)
			}
			rp = l[0]
		default: // get and default both carry the spec at the top level or under spec
			if route == "get" {
				if err := json.Unmarshal(body, &rp); err != nil {
					t.Fatalf("get body: %v %s", err, body)
				}
			} else if err := json.Unmarshal(body, &rp.Spec); err != nil {
				t.Fatalf("default body: %v %s", err, body)
			}
		}
		if rp.Spec.LLMInspection == nil {
			t.Fatalf("%s: llm_inspection dropped: %s", route, body)
		}
		return rp.Spec.LLMInspection.WorkspaceSecretNames
	}
	for _, leg := range []struct {
		role string
		want []string
	}{
		{oidc.RoleUser, []string{"<2 name(s) redacted>"}},
		{oidc.RoleAdmin, []string{"prod-db-password", "stripe-key"}},
	} {
		for _, route := range []string{"list", "get", "default"} {
			t.Run(leg.role+"/"+route, func(t *testing.T) {
				h := newHarness(t)
				h.srv.cfg.Store = &policyListStore{capStore: &capStore{}, pols: []types.RunPolicy{pol}}
				h.srv.cfg.DefaultPolicy = spec
				rctx := chi.NewRouteContext()
				rctx.URLParams.Add("id", pol.ID.String())
				ctx := context.WithValue(utCtx(leg.role, "", []string{}), chi.RouteCtxKey, rctx)
				req := httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx)
				w := httptest.NewRecorder()
				switch route {
				case "list":
					h.srv.handleListPolicies(w, req)
				case "get":
					h.srv.handleGetPolicy(w, req)
				default:
					h.srv.handleGetDefaultPolicy(w, req)
				}
				if w.Code != http.StatusOK {
					t.Fatalf("%s = %d: %s", route, w.Code, w.Body.String())
				}
				got := names(t, w.Body.Bytes(), route)
				if strings.Join(got, ",") != strings.Join(leg.want, ",") {
					t.Errorf("%s names = %v, want %v", route, got, leg.want)
				}
			})
		}
	}
	// The stored row and the default are not edited in place.
	if got := spec.LLMInspection.WorkspaceSecretNames; len(got) != 2 || got[0] != "prod-db-password" {
		t.Errorf("redaction edited the source spec: %v", got)
	}
}

// memPolicyStore keeps policies in a map: create, read, update and delete.
type memPolicyStore struct {
	unsupportedRunStore
	rows map[uuid.UUID]types.RunPolicy
}

func (m *memPolicyStore) CreatePolicy(_ context.Context, p types.RunPolicy) (types.RunPolicy, error) {
	m.rows[p.ID] = p
	return p, nil
}

func (m *memPolicyStore) GetPolicy(_ context.Context, id uuid.UUID) (types.RunPolicy, error) {
	p, ok := m.rows[id]
	if !ok {
		return types.RunPolicy{}, store.ErrNotFound
	}
	return p, nil
}

// UpdatePolicy keeps the store's guard: it writes only while updated_at equals seen, and moves it on.
func (m *memPolicyStore) UpdatePolicy(_ context.Context, id uuid.UUID, seen time.Time, name string, spec types.RunPolicySpec) (types.RunPolicy, error) {
	p, ok := m.rows[id]
	if !ok {
		return types.RunPolicy{}, store.ErrNotFound
	}
	if !p.UpdatedAt.Equal(seen) {
		return types.RunPolicy{}, store.ErrPolicyStale
	}
	p.Name, p.Spec, p.UpdatedAt = name, spec, p.UpdatedAt.Add(time.Microsecond)
	m.rows[id] = p
	return p, nil
}

// policyPut is a PUT /policies/{id} body that names the updated_at its caller read.
func policyPut(name string, seen time.Time, spec string) string {
	return `{"name":"` + name + `","expected_updated_at":"` + seen.Format(time.RFC3339Nano) + `","spec":` + spec + `}`
}

// assertStaleSaveRefused is the two-writer case on srv: A and B read one policy, B removes an allowed host
// and saves, then A saves the copy it read. A gets 409 policy_stale and the host stays removed; a save
// naming no updated_at is a 400 policy_revision_required; a save from a fresh read lands.
func assertStaleSaveRefused(t *testing.T, srv *Server) {
	t.Helper()
	name := "stale-" + uuid.NewString()
	spec := func(domains string) string {
		return `{"min_confinement_class":"CC2","allowed_domains":[` + domains + `]}`
	}
	read := func(w *httptest.ResponseRecorder) types.RunPolicy {
		t.Helper()
		var p types.RunPolicy
		if w.Code != http.StatusOK && w.Code != http.StatusCreated {
			t.Fatalf("read = %d %s", w.Code, w.Body.String())
		}
		if err := json.Unmarshal(w.Body.Bytes(), &p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	created := read(do(t, srv, http.MethodPost, "/api/v1/policies", adminToken, `{"name":"`+name+`","spec":`+spec(`"api.anthropic.com","removed.example.com"`)+`}`))
	path := "/api/v1/policies/" + created.ID.String()
	a, b := read(do(t, srv, http.MethodGet, path, adminToken, "")), read(do(t, srv, http.MethodGet, path, adminToken, ""))
	if w := do(t, srv, http.MethodPut, path, adminToken, policyPut(name, b.UpdatedAt, spec(`"api.anthropic.com"`))); w.Code != http.StatusOK {
		t.Fatalf("B's save = %d %s", w.Code, w.Body.String())
	}
	w := do(t, srv, http.MethodPut, path, adminToken, policyPut(name, a.UpdatedAt, spec(`"api.anthropic.com","removed.example.com"`)))
	if w.Code != http.StatusConflict || wireReason(t, w) != reasonPolicyStale {
		t.Fatalf("A's save from the older copy = %d %s, want 409 %s", w.Code, w.Body.String(), reasonPolicyStale)
	}
	w = do(t, srv, http.MethodPut, path, adminToken, `{"name":"`+name+`","spec":`+spec(`"removed.example.com"`)+`}`)
	if w.Code != http.StatusBadRequest || wireReason(t, w) != reasonPolicyRevisionRequired || !strings.Contains(w.Body.String(), "update the CLI or SDK") {
		t.Errorf("a save naming no updated_at = %d %s, want 400 %s telling an older client to update", w.Code, w.Body.String(), reasonPolicyRevisionRequired)
	}
	now := read(do(t, srv, http.MethodGet, path, adminToken, ""))
	if !slices.Equal(now.Spec.AllowedDomains, []string{"api.anthropic.com"}) {
		t.Fatalf("after the refused saves the policy allows %v, want only api.anthropic.com", now.Spec.AllowedDomains)
	}
	if w := do(t, srv, http.MethodPut, path, adminToken, policyPut(name, now.UpdatedAt, spec(`"api.anthropic.com","removed.example.com"`))); w.Code != http.StatusOK {
		t.Errorf("a save from a fresh read = %d %s, want 200", w.Code, w.Body.String())
	}
}

// TestPolicyPut_StaleCopyIsRefused runs the two-writer case on the in-memory policy store.
func TestPolicyPut_StaleCopyIsRefused(t *testing.T) {
	h := newHarness(t)
	assertStaleSaveRefused(t, New(baseTestConfig(h, &memPolicyStore{rows: map[uuid.UUID]types.RunPolicy{}})))
}

func (m *memPolicyStore) DeletePolicy(_ context.Context, id uuid.UUID) error {
	if _, ok := m.rows[id]; !ok {
		return store.ErrNotFound
	}
	delete(m.rows, id)
	return nil
}

// TestPolicyWrites_AuditRowsRecordTheSpec: create records the spec, update records the policy before and after,
// and delete records what was removed, so the trail shows what a policy said before and after each write.
func TestPolicyWrites_AuditRowsRecordTheSpec(t *testing.T) {
	h := newHarness(t)
	srv := New(baseTestConfig(h, &memPolicyStore{rows: map[uuid.UUID]types.RunPolicy{}}))
	data := func(action string) map[string]json.RawMessage {
		t.Helper()
		var out map[string]json.RawMessage
		if err := json.Unmarshal(lastAuditEvent(t, h.audit.snapshot(), action).Data, &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	w := do(t, srv, http.MethodPost, "/api/v1/policies", adminToken, `{"name":"prod","spec":{"min_confinement_class":"CC2","allowed_domains":["a.example.com"]}}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", w.Code, w.Body.String())
	}
	var created types.RunPolicy
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if got := string(data("policy.create")["after"]); !strings.Contains(got, "a.example.com") {
		t.Errorf("policy.create after = %s, want the stored spec", got)
	}

	w = do(t, srv, http.MethodPut, "/api/v1/policies/"+created.ID.String(), adminToken, policyPut("prod2", created.UpdatedAt, `{"min_confinement_class":"CC2","allowed_domains":["b.example.com"]}`))
	if w.Code != http.StatusOK {
		t.Fatalf("update = %d %s", w.Code, w.Body.String())
	}
	upd := data("policy.update")
	if before, after := string(upd["before"]), string(upd["after"]); !strings.Contains(before, "a.example.com") || !strings.Contains(before, `"prod"`) ||
		!strings.Contains(after, "b.example.com") || !strings.Contains(after, `"prod2"`) || strings.Contains(after, "a.example.com") {
		t.Errorf("policy.update before = %s after = %s, want the old and the new name and spec", before, after)
	}
	if w := do(t, srv, http.MethodPut, "/api/v1/policies/"+uuid.NewString(), adminToken, `{"name":"x","spec":{"min_confinement_class":"CC2"}}`); w.Code != http.StatusNotFound {
		t.Errorf("update of an unknown policy = %d, want 404", w.Code)
	}

	if w := do(t, srv, http.MethodDelete, "/api/v1/policies/"+created.ID.String(), adminToken, ""); w.Code != http.StatusNoContent {
		t.Fatalf("delete = %d %s", w.Code, w.Body.String())
	}
	del := data("policy.delete")
	if name, before := string(del["name"]), string(del["before"]); name != `"prod2"` || !strings.Contains(before, "b.example.com") {
		t.Errorf("policy.delete name = %s before = %s, want the removed policy", name, before)
	}
}
