// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// govCrudStore is the governance half of store.Store over memory, with one
// injectable error per call, so the profile and assignment handlers run with no
// Postgres. Every method it does not define panics through the nil embedded
// Store, which would flag a handler reaching past what these tests set up.
type govCrudStore struct {
	unsupportedRunStore
	profiles    []types.GovernanceUnit
	assignments []types.GovernanceMembership

	listProfilesErr, listAssignmentsErr  error
	upsertProfileErr, deleteProfileErr   error
	upsertAssignmentErr, deleteAssignErr error

	// lastProfile is what UpsertGovernanceUnit was last asked to store.
	lastProfile types.GovernanceUnit
	// existing makes UpsertGovernanceMembership answer an already-stored row's id,
	// which is how the real store says "repointed, not created".
	existing uuid.UUID
	// retired are the ids GovernanceUnitIDNamed answers as a deleted profile's.
	retired map[uuid.UUID]bool
}

// GovernanceUnitIDNamed is the read a create at a caller's id makes on a store with no governance
// transaction: whether the id was retired or something still names it.
func (s *govCrudStore) GovernanceUnitIDNamed(_ context.Context, id uuid.UUID) (bool, error) {
	return s.retired[id], nil
}

// DryRunGovernance runs nothing: a direct delete reads the row it removes for its audit row
// (readDeleteAudit) through a database querier this fake has none of, so the row records no detail;
// governance_delete_audit_pg_test pins what it records.
func (s *govCrudStore) DryRunGovernance(context.Context, func(store.Querier) error) error { return nil }

func (s *govCrudStore) ListGovernanceUnits(context.Context) ([]types.GovernanceUnit, error) {
	return s.profiles, s.listProfilesErr
}

func (s *govCrudStore) GetSiteConfig(context.Context) (types.SiteConfig, error) {
	return types.SiteConfig{}, nil
}

func (s *govCrudStore) ListGovernanceMemberships(context.Context) ([]types.GovernanceMembership, error) {
	return s.assignments, s.listAssignmentsErr
}

func (s *govCrudStore) UpsertGovernanceUnit(_ context.Context, p types.GovernanceUnit) (types.GovernanceUnit, error) {
	s.lastProfile = p
	return p, s.upsertProfileErr
}

// WriteGovernanceUnit is the composed-profile write: build decides the row from every stored
// profile, as the real store does under its graph lock, and the row is then stored at id.
func (s *govCrudStore) WriteGovernanceUnit(ctx context.Context, id uuid.UUID, build store.GovernanceUnitBuild) (types.GovernanceUnit, error) {
	p, err := build(s.profiles, s.assignments)
	if err != nil {
		return types.GovernanceUnit{}, err
	}
	p.ID = id
	return s.UpsertGovernanceUnit(ctx, p)
}

func (s *govCrudStore) DeleteGovernanceUnit(context.Context, uuid.UUID) error {
	return s.deleteProfileErr
}

func (s *govCrudStore) UpsertGovernanceMembership(_ context.Context, a types.GovernanceMembership) (types.GovernanceMembership, error) {
	if s.existing != uuid.Nil {
		a.ID = s.existing
	}
	return a, s.upsertAssignmentErr
}

func (s *govCrudStore) DeleteGovernanceMembership(context.Context, uuid.UUID) (types.GovernanceMembership, error) {
	return types.GovernanceMembership{}, s.deleteAssignErr
}

func govCrudServer(t *testing.T, st *govCrudStore) (*Server, *harness) {
	t.Helper()
	h := newHarness(t)
	return New(baseTestConfig(h, st)), h
}

func govAuditActions(h *harness) []string {
	var out []string
	for _, ev := range h.audit.snapshot() {
		out = append(out, ev.Action)
	}
	return out
}

func TestGovernanceCRUD_GetAnswersBothListsAndNamesTheFailingRead(t *testing.T) {
	pid := uuid.New()
	st := &govCrudStore{
		profiles:    []types.GovernanceUnit{{ID: pid, Name: "interns"}},
		assignments: []types.GovernanceMembership{{ID: uuid.New(), SubjectType: types.CapabilitySubjectAll, UnitID: pid}},
	}
	srv, _ := govCrudServer(t, st)

	w := do(t, srv, http.MethodGet, "/api/v1/governance", adminToken, "")
	if w.Code != http.StatusOK {
		t.Fatalf("GET /governance = %d %s", w.Code, w.Body.String())
	}
	var got governanceResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Units) != 1 || got.Units[0].Name != "interns" || len(got.Memberships) != 1 || got.Memberships[0].UnitID != pid {
		t.Errorf("body = %+v, want the one profile and the one assignment pointing at it", got)
	}

	for name, mutate := range map[string]func(*govCrudStore){
		"profiles":    func(s *govCrudStore) { s.listProfilesErr = errors.New("db down") },
		"assignments": func(s *govCrudStore) { s.listAssignmentsErr = errors.New("db down") },
	} {
		t.Run("a failing "+name+" read", func(t *testing.T) {
			bad := &govCrudStore{}
			mutate(bad)
			srv, _ := govCrudServer(t, bad)
			w := do(t, srv, http.MethodGet, "/api/v1/governance", adminToken, "")
			if w.Code != http.StatusInternalServerError {
				t.Errorf("GET /governance = %d, want 500", w.Code)
			}
			if strings.Contains(w.Body.String(), "db down") {
				t.Errorf("the 500 leaked the driver error: %s", w.Body.String())
			}
		})
	}
}

func TestGovernanceCRUD_ProfileWriteRefusals(t *testing.T) {
	srv, h := govCrudServer(t, &govCrudStore{})
	long := strings.Repeat("n", maxGovernanceUnitNameLen+1)
	for _, c := range []struct{ name, body string }{
		{"an unknown field", `{"name":"x","surprise":1}`},
		{"a blank name", `{"name":"   "}`},
		{"an over-long name", `{"name":"` + long + `"}`},
		{"a control character in the name", `{"name":"a\u0007b"}`},
		{"an eligible grant the deployment never provisioned", `{"name":"x","ceiling":{"min_confinement_class":"CC2","eligible_grants":[{"kind":"github_token"}]}}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := do(t, srv, http.MethodPost, "/api/v1/governance/units", adminToken, c.body)
			if w.Code != http.StatusBadRequest {
				t.Fatalf("POST = %d %s, want 400", w.Code, w.Body.String())
			}
		})
	}
	// The grant bound has its own reason: it is the one refusal a caller fixes
	// by changing the deployment, not the body.
	w := do(t, srv, http.MethodPost, "/api/v1/governance/units", adminToken, `{"name":"x","ceiling":{"min_confinement_class":"CC2","eligible_grants":[{"kind":"github_token"}]}}`)
	if got := errorReason(w); got != reasonGovernanceCeilingInvalid {
		t.Errorf("reason = %q, want %q", got, reasonGovernanceCeilingInvalid)
	}
	if a := govAuditActions(h); len(a) != 0 {
		t.Errorf("a refused write left audit rows %v", a)
	}
}

func TestGovernanceCRUD_ProfileWriteCreatesUpdatesAndAudits(t *testing.T) {
	st := &govCrudStore{}
	srv, h := govCrudServer(t, st)

	w := do(t, srv, http.MethodPost, "/api/v1/governance/units", adminToken, `{"name":"  interns  ","ceiling":{"min_confinement_class":"CC2"},"limits":{"max_concurrent_runs":2}}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("POST = %d %s, want 201", w.Code, w.Body.String())
	}
	var created governanceUnitResponse
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatal(err)
	}
	if created.Unit.Name != "interns" || created.Unit.Limits.MaxConcurrentRuns != 2 || created.Unit.ID == uuid.Nil {
		t.Errorf("created = %+v, want the trimmed name, the cap and a server-minted id", created.Unit)
	}
	if st.lastProfile.CreatedBy == "" {
		t.Error("the store was not told who wrote the profile")
	}

	// PUT names an existing profile's id in the path: the row stored is that id, answered 200.
	st.profiles = append(st.profiles, created.Unit.GovernanceUnit)
	id := created.Unit.ID
	w = do(t, srv, http.MethodPut, "/api/v1/governance/units/"+id.String(), adminToken, `{"name":"interns-2","ceiling":{"min_confinement_class":"CC2"}}`)
	if w.Code != http.StatusOK {
		t.Fatalf("PUT = %d %s, want 200", w.Code, w.Body.String())
	}
	if st.lastProfile.ID != id || st.lastProfile.Name != "interns-2" {
		t.Errorf("stored %+v, want id %s renamed interns-2", st.lastProfile, id)
	}
	if w := do(t, srv, http.MethodPut, "/api/v1/governance/units/not-a-uuid", adminToken, `{"name":"x"}`); w.Code != http.StatusBadRequest || errorReason(w) != reasonInvalidIDParam {
		t.Errorf("PUT with a bad id = %d %s, want 400 %s", w.Code, w.Body.String(), reasonInvalidIDParam)
	}

	var wrote int
	for _, ev := range h.audit.snapshot() {
		if ev.Action == "governance.unit.write" && ev.Outcome == "success" {
			wrote++
		}
	}
	if wrote != 2 {
		t.Errorf("governance.unit.write rows = %d, want one per successful write (2)", wrote)
	}
}

func TestGovernanceCRUD_ProfileWriteStoreFailures(t *testing.T) {
	for _, c := range []struct {
		name string
		err  error
		want int
	}{
		{"a taken name is the caller's to fix", store.ErrConflict, http.StatusConflict},
		{"anything else is the server's", errors.New("boom"), http.StatusInternalServerError},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv, h := govCrudServer(t, &govCrudStore{upsertProfileErr: c.err})
			w := do(t, srv, http.MethodPost, "/api/v1/governance/units", adminToken, `{"name":"x","ceiling":{"min_confinement_class":"CC2"}}`)
			if w.Code != c.want {
				t.Errorf("POST = %d %s, want %d", w.Code, w.Body.String(), c.want)
			}
			if c.want == http.StatusConflict && errorReason(w) != reasonGovernanceUnitNameConflict {
				t.Errorf("reason = %q, want %q", errorReason(w), reasonGovernanceUnitNameConflict)
			}
			if a := govAuditActions(h); len(a) != 0 {
				t.Errorf("a failed write left audit rows %v", a)
			}
		})
	}
}

func TestGovernanceCRUD_ProfileDelete(t *testing.T) {
	id := uuid.New()
	path := "/api/v1/governance/units/" + id.String()
	for _, c := range []struct {
		name   string
		err    error
		want   int
		reason string
		audit  bool
	}{
		{"deleted", nil, http.StatusNoContent, "", true},
		{"unknown", store.ErrNotFound, http.StatusNotFound, reasonGovernanceUnitNotFoundByID, false},
		{"still assigned", store.ErrConflict, http.StatusConflict, reasonGovernanceUnitInUse, false},
		{"store failure", errors.New("boom"), http.StatusInternalServerError, "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv, h := govCrudServer(t, &govCrudStore{deleteProfileErr: c.err})
			w := do(t, srv, http.MethodDelete, path, adminToken, "")
			if w.Code != c.want || (c.reason != "" && errorReason(w) != c.reason) {
				t.Errorf("DELETE = %d %s, want %d %s", w.Code, w.Body.String(), c.want, c.reason)
			}
			got := strings.Join(govAuditActions(h), ",")
			if c.audit != (got == "governance.unit.delete") {
				t.Errorf("audit rows = %q, want delete row: %v", got, c.audit)
			}
		})
	}
	srv, _ := govCrudServer(t, &govCrudStore{})
	if w := do(t, srv, http.MethodDelete, "/api/v1/governance/units/nope", adminToken, ""); w.Code != http.StatusBadRequest {
		t.Errorf("DELETE with a bad id = %d, want 400", w.Code)
	}
}

func TestGovernanceCRUD_AssignmentWrites(t *testing.T) {
	pid := uuid.New()
	body := func(subjectType, subject string) string {
		b, _ := json.Marshal(map[string]any{"subject_type": subjectType, "subject": subject, "unit_id": pid, "priority": 3})
		return string(b)
	}

	t.Run("refusals", func(t *testing.T) {
		srv, h := govCrudServer(t, &govCrudStore{})
		for name, b := range map[string]string{
			"an unknown field":                      `{"subject_type":"user","subject":"a@b.example","unit_id":"` + pid.String() + `","x":1}`,
			"a subject type outside the vocabulary": body("planet", "mars"),
			"no profile":                            `{"subject_type":"user","subject":"a@b.example"}`,
			"a user with no subject":                body("user", "   "),
			"a group that cannot match":             body("group", "café"),
			"an over-long subject":                  body("user", strings.Repeat("a", maxCapabilityGrantFieldLen+1)),
			"a malformed user type id":              body("user_type", "Not A Type!"),
		} {
			w := do(t, srv, http.MethodPost, "/api/v1/governance/memberships", adminToken, b)
			if w.Code != http.StatusBadRequest {
				t.Errorf("%s: POST = %d %s, want 400", name, w.Code, w.Body.String())
			}
		}
		if a := govAuditActions(h); len(a) != 0 {
			t.Errorf("refused assignments left audit rows %v", a)
		}
	})

	t.Run("all drops a caller-supplied subject", func(t *testing.T) {
		srv, h := govCrudServer(t, &govCrudStore{})
		w := do(t, srv, http.MethodPost, "/api/v1/governance/memberships", adminToken, body("all", "everyone-but-really-nobody"))
		if w.Code != http.StatusCreated {
			t.Fatalf("POST = %d %s, want 201", w.Code, w.Body.String())
		}
		var got types.GovernanceMembership
		_ = json.Unmarshal(w.Body.Bytes(), &got)
		if got.Subject != "" || got.SubjectType != types.CapabilitySubjectAll {
			t.Errorf("saved %+v, want the all type with an empty subject", got)
		}
		if a := govAuditActions(h); len(a) != 1 || a[0] != "governance.membership.write" {
			t.Errorf("audit = %v, want one governance.membership.write", a)
		}
	})

	t.Run("a new binding is 201 and a repointed one is 200", func(t *testing.T) {
		srv, _ := govCrudServer(t, &govCrudStore{})
		if w := do(t, srv, http.MethodPost, "/api/v1/governance/memberships", adminToken, body("group", "Eng")); w.Code != http.StatusCreated {
			t.Errorf("new = %d %s, want 201", w.Code, w.Body.String())
		}
		srv, _ = govCrudServer(t, &govCrudStore{existing: uuid.New()})
		if w := do(t, srv, http.MethodPost, "/api/v1/governance/memberships", adminToken, body("group", "Eng")); w.Code != http.StatusOK {
			t.Errorf("repoint = %d %s, want 200", w.Code, w.Body.String())
		}
	})

	t.Run("store failures", func(t *testing.T) {
		srv, _ := govCrudServer(t, &govCrudStore{upsertAssignmentErr: store.ErrNotFound})
		w := do(t, srv, http.MethodPost, "/api/v1/governance/memberships", adminToken, body("group", "Eng"))
		if w.Code != http.StatusNotFound || errorReason(w) != reasonGovernanceUnitNotFoundByID {
			t.Errorf("unknown profile = %d %s, want 404 %s", w.Code, w.Body.String(), reasonGovernanceUnitNotFoundByID)
		}
		srv, _ = govCrudServer(t, &govCrudStore{upsertAssignmentErr: errors.New("boom")})
		if w := do(t, srv, http.MethodPost, "/api/v1/governance/memberships", adminToken, body("group", "Eng")); w.Code != http.StatusInternalServerError {
			t.Errorf("store failure = %d, want 500", w.Code)
		}
	})
}

func TestGovernanceCRUD_AssignmentDelete(t *testing.T) {
	path := "/api/v1/governance/memberships/" + uuid.New().String()
	for _, c := range []struct {
		name  string
		err   error
		want  int
		audit bool
	}{
		{"deleted", nil, http.StatusNoContent, true},
		{"unknown", store.ErrNotFound, http.StatusNotFound, false},
		{"store failure", errors.New("boom"), http.StatusInternalServerError, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv, h := govCrudServer(t, &govCrudStore{deleteAssignErr: c.err})
			if w := do(t, srv, http.MethodDelete, path, adminToken, ""); w.Code != c.want {
				t.Errorf("DELETE = %d %s, want %d", w.Code, w.Body.String(), c.want)
			}
			if got := strings.Join(govAuditActions(h), ","); c.audit != (got == "governance.membership.delete") {
				t.Errorf("audit rows = %q, want delete row: %v", got, c.audit)
			}
		})
	}
	srv, _ := govCrudServer(t, &govCrudStore{})
	if w := do(t, srv, http.MethodDelete, "/api/v1/governance/memberships/nope", adminToken, ""); w.Code != http.StatusBadRequest {
		t.Errorf("DELETE with a bad id = %d, want 400", w.Code)
	}
}

// composedUIAppsStore serves one assigned profile composed on a base: the base lists a UI app and
// the overlay empties ui_apps, which resolves to the base's list together with deny_ui_apps.
type composedUIAppsStore struct {
	govCrudStore
	base, leaf types.GovernanceUnit
}

func (s *composedUIAppsStore) ResolveGovernanceUnit(context.Context, []string, []string, string) (*types.GovernanceUnit, types.CapabilitySubjectType, error) {
	return &s.leaf, types.CapabilitySubjectAll, nil
}

func (s *composedUIAppsStore) GetGovernanceUnitChain(context.Context, uuid.UUID) ([]types.GovernanceUnit, error) {
	return []types.GovernanceUnit{s.leaf, s.base}, nil
}

// TestComposedUIAppsDenial_ReadSurfacesShowTheDenial pins what the two ceiling read surfaces say
// about an overlay that empties ui_apps over a base that lists one: the admin view keeps the base's
// list beside deny_ui_apps, and a member's /policies/default lists no UI apps, since a run under the
// ceiling gets none (boundUIApps).
func TestComposedUIAppsDenial_ReadSurfacesShowTheDenial(t *testing.T) {
	docs := []types.UIApp{{Name: "docs", Port: 8000}}
	base := types.GovernanceUnit{ID: uuid.New(), Name: "base", Ceiling: types.RunPolicySpec{
		AllowedDomains: []string{"pypi.org"}, MinConfinementClass: types.CC2, UIApps: docs}}
	empty := []types.UIApp{}
	domains := []string{"pypi.org"}
	leaf := types.GovernanceUnit{ID: uuid.New(), Name: "leaf", ParentID: &base.ID,
		Overlay: &types.CeilingOverlay{AllowedDomains: &domains, UIApps: &empty}}
	st := &composedUIAppsStore{base: base, leaf: leaf}
	st.profiles = []types.GovernanceUnit{base, leaf}

	h := newHarness(t)
	w := do(t, New(baseTestConfig(h, st)), http.MethodGet, "/api/v1/governance", adminToken, "")
	if w.Code != http.StatusOK {
		t.Fatalf("GET /governance = %d %s", w.Code, w.Body)
	}
	var got governanceResponse
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	var seen bool
	for _, p := range got.Units {
		if p.ID != leaf.ID {
			continue
		}
		seen = true
		if !p.Effective.Limits.DenyUIApps || !reflect.DeepEqual(p.Effective.Ceiling.UIApps, docs) {
			t.Errorf("effective view = ui_apps %+v, deny_ui_apps %v; want the base's list with the denial", p.Effective.Ceiling.UIApps, p.Effective.Limits.DenyUIApps)
		}
	}
	if !seen {
		t.Fatalf("the composed profile is not in the view: %s", w.Body)
	}

	cfg := baseTestConfig(newHarness(t), st)
	cfg.OIDC = &oidc.Authenticator{}
	cfg.DefaultPolicy = govDeployment()
	w = doSSO(t, New(cfg), http.MethodGet, "/api/v1/policies/default", govSession(t, "sub-walled", []string{"eng"}, false), "")
	if w.Code != http.StatusOK {
		t.Fatalf("GET /policies/default = %d %s", w.Code, w.Body)
	}
	var def defaultPolicyResponse
	if err := json.Unmarshal(w.Body.Bytes(), &def); err != nil {
		t.Fatal(err)
	}
	if def.UnitName != "leaf" || len(def.UIApps) != 0 {
		t.Errorf("/policies/default = profile %q, ui_apps %+v; want the composed profile and no UI apps", def.UnitName, def.UIApps)
	}
}

// namedDeleteStore is a store that deletes and names the row in one call, as PG does.
type namedDeleteStore struct {
	*govCrudStore
	name string
}

func (s namedDeleteStore) DeleteGovernanceUnitNamed(context.Context, uuid.UUID) (string, error) {
	return s.name, nil
}

// A direct delete's audit row carries the name the delete itself returned (read in the delete's
// transaction), not a name from an earlier separate read.
func TestGovernanceCRUD_ProfileDeleteAuditNamesTheRowTheDeleteRemoved(t *testing.T) {
	id := uuid.New()
	h := newHarness(t)
	srv := New(baseTestConfig(h, namedDeleteStore{govCrudStore: &govCrudStore{}, name: "interns"}))
	if w := do(t, srv, http.MethodDelete, "/api/v1/governance/units/"+id.String(), adminToken, ""); w.Code != http.StatusNoContent {
		t.Fatalf("DELETE = %d %s, want 204", w.Code, w.Body.String())
	}
	var data string
	for _, ev := range h.audit.snapshot() {
		if ev.Action == "governance.unit.delete" {
			data = string(ev.Data)
		}
	}
	if !strings.Contains(data, `"name":"interns"`) {
		t.Fatalf("delete audit data = %q, want the name the delete returned", data)
	}
}

func (s *composedUIAppsStore) ListMembershipsFor(ctx context.Context, users, groups []string, userType string) ([]store.MembershipMatch, error) {
	return membershipsFromResolve(s.ResolveGovernanceUnit(ctx, users, groups, userType))
}
