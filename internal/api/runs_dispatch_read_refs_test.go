// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

func readRefsGrantRow(id uuid.UUID, scope string) types.CredentialGrant {
	return types.CredentialGrant{ID: id, Spec: types.GrantSpec{Kind: types.GrantGitHubToken, Scope: json.RawMessage(scope)}}
}

func TestGitReadRefs(t *testing.T) {
	a, b := uuid.New(), uuid.New()
	grants := map[string]uuid.UUID{"acme/app": a, "acme/web": a, "acme/lib": b}
	rows := []types.CredentialGrant{
		readRefsGrantRow(a, `{"repos":["acme/app"],"read_refs":["refs/heads/*"]}`), // maps acme/web too, with none listed
		readRefsGrantRow(b, `{"repos":["Acme/Lib","acme/app"]}`),                   // lists acme/app: no read_refs, so it does not widen
		{ID: uuid.New(), Spec: types.GrantSpec{Kind: types.GrantAPIKey, Scope: json.RawMessage(`{"read_refs":["refs/heads/x"]}`)}},
	}
	got := gitReadRefs(rows, grants)
	want := map[string][]string{"acme/app": {"refs/heads/*"}, "acme/web": {"refs/heads/*"}}
	if len(got) != len(want) {
		t.Fatalf("gitReadRefs = %v, want %v (acme/lib is not ref-scoped)", got, want)
	}
	for repo, refs := range want {
		if !slices.Equal(got[repo], refs) {
			t.Errorf("gitReadRefs[%s] = %v, want %v", repo, got[repo], refs)
		}
	}

	t.Run("two grants on one repository are met", func(t *testing.T) {
		rows := []types.CredentialGrant{
			readRefsGrantRow(a, `{"repos":["acme/app"],"read_refs":["refs/heads/*","refs/tags/v1"]}`),
			readRefsGrantRow(b, `{"repos":["acme/app"],"read_refs":["refs/heads/main"]}`),
		}
		got := gitReadRefs(rows, map[string]uuid.UUID{"acme/app": a})
		if !slices.Equal(got["acme/app"], []string{"refs/heads/main"}) {
			t.Fatalf("gitReadRefs = %v, want only refs/heads/main", got)
		}
	})
	t.Run("a grant the ceiling withholds still narrows", func(t *testing.T) {
		kept := readRefsGrantRow(a, `{"repos":["acme/app"]}`)
		withheld := readRefsGrantRow(b, `{"repos":["acme/app"],"read_refs":["refs/heads/main"]}`)
		grants := map[string]uuid.UUID{"acme/app": a}
		if got := gitReadRefs([]types.CredentialGrant{kept}, grants); got != nil {
			t.Fatalf("gitReadRefs over the kept rows = %v, want nil (the premise: no narrowing left)", got)
		}
		got := gitReadRefs([]types.CredentialGrant{kept, withheld}, grants)
		if !slices.Equal(got["acme/app"], []string{"refs/heads/main"}) {
			t.Fatalf("gitReadRefs over every stored row = %v, want only refs/heads/main", got)
		}
	})
	t.Run("an undecodable scope reads nothing", func(t *testing.T) {
		got := gitReadRefs([]types.CredentialGrant{readRefsGrantRow(a, `{"repos":["acme/app"],"read_refs":"main"}`)}, map[string]uuid.UUID{"acme/app": a})
		refs, ok := got["acme/app"]
		if !ok || len(refs) != 0 {
			t.Fatalf("gitReadRefs = %v, want acme/app ref-scoped with nothing readable", got)
		}
	})
	t.Run("none ref-scoped is a nil map", func(t *testing.T) {
		got := gitReadRefs([]types.CredentialGrant{readRefsGrantRow(a, `{"repos":["acme/app"]}`)}, map[string]uuid.UUID{"acme/app": a})
		if got != nil {
			t.Fatalf("gitReadRefs = %v, want nil", got)
		}
	})
}

// An operator ceiling's read_refs survives the repo-list widening that Record Mode's grounding does.
func TestWidenCeilingRepoAllowlistKeepsReadRefs(t *testing.T) {
	ceiling := types.RunPolicySpec{EligibleGrants: []types.GrantSpec{
		{Kind: types.GrantGitHubToken, Scope: json.RawMessage(`{"permissions":{"contents":"read"},"read_refs":["refs/heads/main"]}`)},
	}}
	out := widenCeilingRepoAllowlist(ceiling, []string{"acme/app"})
	var sc struct {
		Repos    []string  `json:"repos"`
		ReadRefs *[]string `json:"read_refs"`
	}
	if err := json.Unmarshal(out.EligibleGrants[0].Scope, &sc); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(sc.Repos, []string{"acme/app"}) || sc.ReadRefs == nil || !slices.Equal(*sc.ReadRefs, []string{"refs/heads/main"}) {
		t.Fatalf("widened scope = %s, want the repo added and read_refs kept", out.EligibleGrants[0].Scope)
	}
}

// A built-in GitHub component's grant takes the ceiling's read_refs through the clamp and keeps them.
func TestBuiltinGitHubGrantKeepsCeilingReadRefs(t *testing.T) {
	f := newComponentFixture(t)
	ceiling := governanceCeiling{Spec: types.RunPolicySpec{EligibleGrants: []types.GrantSpec{{Kind: types.GrantGitHubToken, TTLSeconds: 1800,
		Scope: json.RawMessage(`{"repos":[],"permissions":{"contents":"read"},"read_refs":["refs/heads/main"]}`)}}}}
	g, ok := f.srv.builtinGitHubGrant(httptest.NewRequest("POST", "/api/v1/runs", nil), ceiling, []string{"acme/app"}, "read")
	if !ok {
		t.Fatal("builtinGitHubGrant refused a read grant under a read ceiling")
	}
	var sc struct {
		ReadRefs *[]string `json:"read_refs"`
	}
	if err := json.Unmarshal(g.Scope, &sc); err != nil {
		t.Fatal(err)
	}
	if sc.ReadRefs == nil || !slices.Equal(*sc.ReadRefs, []string{"refs/heads/main"}) {
		t.Fatalf("built-in grant scope = %s, want the ceiling's read_refs", g.Scope)
	}
}

// Dispatch turns a github_token grant's read_refs into the run proxy's GitReadRefs.
func TestDispatchCarriesGitReadRefs(t *testing.T) {
	fr := &fakeRunner{}
	srv, st, _, run := dispatchTeardownFixture(t, fr, types.RunPending)
	run.Task = "" // no agent exec: this is about composition
	grantID := uuid.New()
	st.grants = []types.CredentialGrant{readRefsGrantRow(grantID, `{"repos":["acme/app"],"permissions":{"contents":"read"},"read_refs":["refs/heads/main"]}`)}
	srv.dispatchRun(context.Background(), run, ceilingForDispatch(governanceCeiling{}, adoEntraUngraded(), bedrockCredUngraded()), dispatchParams{
		RunToken: "run-token", Image: "wardyn/claude-code:latest",
		Policy:             types.RunPolicySpec{AllowedDomains: []string{"api.anthropic.com", "github.com"}, MinConfinementClass: types.CC1},
		FirstGitHubGrantID: &grantID,
		GitGrants:          map[string]uuid.UUID{"acme/app": grantID},
	})
	if got := fr.lastSpec.ProxyConfig.GitReadRefs; !slices.Equal(got["acme/app"], []string{"refs/heads/main"}) || len(got) != 1 {
		t.Fatalf("spec.ProxyConfig.GitReadRefs = %v, want acme/app -> refs/heads/main", got)
	}
}

// The organisation's engine decodes the sealed proxy config, so GitReadRefs reaches it.
func TestViaOrgEngineConfigKeepsGitReadRefs(t *testing.T) {
	srv, ls, _, run := localDispatchFixture(t, types.PlacementLocal)
	ctx := context.Background()
	grant := readRefsGrantRow(uuid.New(), `{"repos":["acme/app"],"read_refs":["refs/heads/main"]}`)
	grant.RunID, grant.Delivery = run.ID, types.GrantDeliveryViaOrg
	ls.dispatchTestStore.grants = []types.CredentialGrant{grant}
	pc := runner.ProxyConfig{RunToken: "run-token", ControlPlaneURL: "http://127.0.0.1:9",
		GitGrants:    map[string]uuid.UUID{"acme/app": grant.ID},
		GitReadRefs:  map[string][]string{"acme/app": {"refs/heads/main"}},
		ViaOrgRoutes: []proxy.ViaOrgRoute{{GrantID: grant.ID, Host: githubHost}}}
	if err := srv.keepRunProxyConfig(ctx, run.ID, pc); err != nil {
		t.Fatal(err)
	}
	cfg, err := srv.viaOrgEngineConfig(ctx, run.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.GitReadRefs["acme/app"]; !slices.Equal(got, []string{"refs/heads/main"}) {
		t.Fatalf("engine GitReadRefs = %v, want the stored scope", cfg.GitReadRefs)
	}
}

// A revived run keeps its ref scope: the stored proxy config carries it.
func TestLocalStoredSpecKeepsGitReadRefs(t *testing.T) {
	want := map[string][]string{"acme/app": {"refs/heads/main"}}
	if got := localStoredSpec(proxy.Config{GitReadRefs: want}).ProxyConfig.GitReadRefs; !slices.Equal(got["acme/app"], want["acme/app"]) {
		t.Fatalf("localStoredSpec GitReadRefs = %v, want %v", got, want)
	}
}
