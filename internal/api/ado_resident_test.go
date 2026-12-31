// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The two runner_resident opt-ins ride the existing super-admin ADO row write:
// an own_pat row cannot opt in, the sandbox one can no longer be turned on, and
// the write's audit row names the rows that hold each.
func TestADOResident_SandboxOptInCannotBeTurnedOn(t *testing.T) {
	row := func(mutate func(*types.ADOEntraConfig)) string {
		raw, _ := json.Marshal(entraRow(func(r *types.GitProvider) { mutate(r.Entra) }))
		return `{"git":[` + string(raw) + `]}`
	}
	for name, body := range map[string]string{
		"sandbox without runner_resident": row(func(c *types.ADOEntraConfig) { c.RunnerResidentSandbox = true }),
		"own_pat row":                     row(func(c *types.ADOEntraConfig) { c.TokenMode, c.RunnerResident = types.ADOTokenModeOwnPAT, true }),
	} {
		fake := &fakeProvidersStore{fakeSiteConfigStore: &fakeSiteConfigStore{}}
		srv, _ := newProvidersHarness(t, fake)
		if w := do(t, srv, http.MethodPut, "/api/v1/workspace-providers", adminToken, body); w.Code != http.StatusBadRequest || fake.putSeen != nil ||
			!strings.Contains(w.Body.String(), "runner_resident") {
			t.Fatalf("%s: PUT = %d %s written=%v, want 400 and nothing stored", name, w.Code, w.Body.String(), fake.putSeen != nil)
		}
	}
	both := row(func(c *types.ADOEntraConfig) { c.RunnerResident, c.RunnerResidentSandbox = true, true })

	// Turning the second on is refused on the providers door and dropped on the site-config door, which a boot
	// file re-applies; neither newly stores it.
	fake := &fakeProvidersStore{fakeSiteConfigStore: &fakeSiteConfigStore{}}
	srv, _ := newProvidersHarness(t, fake)
	if w := do(t, srv, http.MethodPut, "/api/v1/workspace-providers", adminToken, both); w.Code != http.StatusBadRequest || fake.putSeen != nil ||
		!strings.Contains(w.Body.String(), "runner_resident_sandbox") {
		t.Fatalf("turning the sandbox choice on: PUT = %d %s", w.Code, w.Body.String())
	}
	if w := do(t, srv, http.MethodPut, "/api/v1/site-config", adminToken, `{"workspace_providers":`+both+`}`); w.Code != http.StatusOK || fake.putSeen == nil {
		t.Fatalf("site-config PUT = %d %s", w.Code, w.Body.String())
	}
	if e := fake.putSeen.WorkspaceProviders.Git[0].Entra; e.RunnerResidentSandbox || !e.RunnerResident {
		t.Fatalf("site-config stored %+v, want runner_resident alone", e)
	}

	// A connection stored with it on is written back as it is, at both doors.
	var stored types.WorkspaceProviders
	if err := json.Unmarshal([]byte(both), &stored); err != nil {
		t.Fatal(err)
	}
	for path, c := range map[string]struct{ body, action string }{
		"/api/v1/workspace-providers": {both, "workspace_provider.write"},
		"/api/v1/site-config":         {`{"workspace_providers":` + both + `}`, "site_config.write"},
	} {
		fake = &fakeProvidersStore{fakeSiteConfigStore: &fakeSiteConfigStore{cfg: types.SiteConfig{WorkspaceProviders: &stored}}}
		srv, audit := newProvidersHarness(t, fake)
		if w := do(t, srv, http.MethodPut, path, adminToken, c.body); w.Code != http.StatusOK || fake.putSeen == nil {
			t.Fatalf("%s beside a stored true: PUT = %d %s", path, w.Code, w.Body.String())
		}
		var data struct {
			Resident []string `json:"runner_resident"`
			Sandbox  []string `json:"runner_resident_sandbox"`
		}
		rows := audit.snapshot()
		i := slices.IndexFunc(rows, func(ev types.AuditEvent) bool { return ev.Action == c.action })
		if i < 0 || json.Unmarshal(rows[i].Data, &data) != nil || !slices.Equal(data.Resident, []string{"ado"}) || !slices.Equal(data.Sandbox, []string{"ado"}) {
			t.Fatalf("%s data = %+v", c.action, data)
		}
	}
}

// The opt-in is the admitting connection's, never the deployment's: another
// row's opt-in (here a disabled one listed first) leaves this run refused.
func TestADOResident_OptInIsPerConnection(t *testing.T) {
	const repo = "https://dev.azure.com/acme/proj/_git/app"
	other := entraRow(func(r *types.GitProvider) {
		r.ID, r.BaseURLs, r.Disabled, r.Entra.RunnerResident = "other", []string{"https://dev.azure.com/other"}, true, true
	})
	this := entraRow(func(r *types.GitProvider) { r.Entra.TokenMode = types.ADOTokenModeMintedPAT })
	sc := types.SiteConfig{WorkspaceProviders: &types.WorkspaceProviders{Git: []types.GitProvider{other, this}}}
	admitted := func() *placement.Refusal {
		t.Helper()
		a, ok := adoEntraRunForRepo(sc, repo, "alice")
		if !ok {
			t.Fatal("the row does not admit its own repository")
		}
		origin, err := (&Server{}).localADOOrigin(context.Background(), "alice", a)
		if err != nil {
			t.Fatal(err)
		}
		_, r := placement.LocalEligibility(placement.LocalPlan{
			CredentialIntents: []placement.CredentialIntent{{Field: "ProxyConfig.ADOGrant[" + a.rowID + "]", Origin: origin}},
			Delivery:          placement.DeliveryPolicy{Classes: map[string]placement.ClassPolicy{placement.ClassADOMintedPAT: {Mode: placement.ModeRunnerResident}}},
			Posture:           &types.RunnerPosture{OS: "linux"},
			Trust:             types.RunnerTrustPersonal,
			OwnerKind:         types.RunnerOwnerPerson,
		})
		return r
	}
	if r := admitted(); r == nil || r.Reason != placement.ReasonPlacementCredential || !strings.Contains(r.Detail, "opted in") {
		t.Fatalf("another connection's opt-in: %+v, want this run refused for its own opt-in", r)
	}
	// Opted in, the run is admitted (option L).
	sc.WorkspaceProviders.Git[1].Entra.RunnerResident = true
	if r := admitted(); r != nil {
		t.Fatalf("this connection opted in: %v", r)
	}
}
