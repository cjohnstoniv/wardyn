// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// childGitHubStore is a child rig's store with the component seam a launch's components are admitted through.
type childGitHubStore struct {
	*childHandlerStore
	fakeComponentStore
}

var _ store.ComponentStore = (*childGitHubStore)(nil)

// childGitHubGrant is the github_token grant the owner's ceiling and the deployment's hold: contents at read, with the
// shipped default's empty repository list.
var childGitHubGrant = types.GrantSpec{Kind: types.GrantGitHubToken, Scope: json.RawMessage(`{"repos":[],"permissions":{"contents":"read"}}`)}

// newChildGitHubRig is a child rig whose owner's ceiling, and the deployment's, hold childGitHubGrant, and whose parent's
// create body carries extra.
func newChildGitHubRig(t *testing.T, extra string) *childHandlerRig {
	t.Helper()
	return newChildHandlerRigWith(t, func(srv *Server, st *childHandlerStore) {
		grants := append(slices.Clone(st.capStore.govProfile.Ceiling.EligibleGrants), childGitHubGrant)
		st.capStore.govProfile.Ceiling.EligibleGrants = grants
		srv.cfg.DefaultPolicy.EligibleGrants = grants
		srv.cfg.Store = &childGitHubStore{childHandlerStore: st}
	}, extra)
}

// brokeredRepos is the repositories run id's stored proxy config has its git broker serve.
func (r *childHandlerRig) brokeredRepos(t *testing.T, id uuid.UUID) []string {
	t.Helper()
	raw, err := r.srv.loadRunProxyConfig(context.Background(), id)
	if err != nil {
		t.Fatalf("read run %s's proxy config: %v", id, err)
	}
	var cfg struct {
		GitGrants map[string]uuid.UUID `json:"git_grants"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("decode run %s's proxy config: %v", id, err)
	}
	return slices.Sorted(maps.Keys(cfg.GitGrants))
}

// githubGrantScopes is the scopes of spec's github_token grants, sorted.
func githubGrantScopes(spec types.RunPolicySpec) []string {
	var out []string
	for _, g := range spec.EligibleGrants {
		if g.Kind == types.GrantGitHubToken {
			out = append(out, string(g.Scope))
		}
	}
	slices.Sort(out)
	return out
}

// A child started under a parent whose GitHub access the git broker serves, from a built-in GitHub component or from
// the policy's own github_token grant, is created and dispatched with its parent's GitHub access: the parent's dispatch
// confined GitHub to the broker route, and that confinement is not read as GitHub walled off for the child, neither at
// its built-in component's admission nor where its dispatch re-asserts the ceiling's denies. Its dispatched policy is
// still held to its parent's, and passes.
func TestChildRunUnderABrokeredGitHubParent(t *testing.T) {
	for name, tc := range map[string]struct {
		extra string
		repo  string // a repository the parent's broker serves
	}{
		"a built-in GitHub component":     {`,"components":[{"builtin":"github","org":"octocat","repos":["octocat/Spoon-Knife"]}]`, "octocat/spoon-knife"},
		"the policy's github_token grant": {"", "octocat/hello-world"},
	} {
		t.Run(name, func(t *testing.T) {
			rig := newChildGitHubRig(t, tc.extra)
			parentEnv := rig.envelope(t, rig.parent)
			parentRepos := rig.brokeredRepos(t, rig.parent)
			if !slices.Contains(parentRepos, tc.repo) {
				t.Fatalf("the parent's broker serves %v, want %s among them", parentRepos, tc.repo)
			}
			if !slices.Contains(parentEnv.DeniedDomains, "github.com") {
				t.Fatalf("the parent's envelope does not deny github.com, so its dispatch did not confine it: %v", parentEnv.DeniedDomains)
			}

			code, raw := rig.startChild(t)
			var got childRunCreated
			if err := json.Unmarshal(raw, &got); err != nil || code != http.StatusCreated {
				t.Fatalf("start the child = %d %v: %s", code, err, raw)
			}
			rig.waitState(t, got.ID, types.RunRunning)
			for _, action := range []string{"run.create", "run.policy.resolve"} {
				for _, ev := range rig.rows(got.ID, action, "failure") {
					t.Errorf("the child has a %s failure row: %s", action, ev.Data)
				}
			}
			childEnv := rig.envelope(t, got.ID)
			if field, wider := policyWiderAt(withoutResolvedSecretValues(childEnv), withoutResolvedSecretValues(parentEnv)); wider {
				t.Errorf("the child's dispatched policy is wider than its parent's at %s", field)
			}
			if c, p := githubGrantScopes(childEnv), githubGrantScopes(parentEnv); len(p) == 0 || !slices.Equal(c, p) {
				t.Errorf("the child's github_token grants = %v, want its parent's %v", c, p)
			}
			if c := rig.brokeredRepos(t, got.ID); !slices.Equal(c, parentRepos) {
				t.Errorf("the child's broker serves %v, want its parent's %v", c, parentRepos)
			}
			for _, host := range parentEnv.DeniedDomains {
				if !slices.Contains(childEnv.DeniedDomains, host) {
					t.Errorf("the child's envelope does not deny %s, which its parent's does: %v", host, childEnv.DeniedDomains)
				}
			}
		})
	}
}

// A child under a parent brokered through the policy's github_token grant whose own policy drops that grant has no
// broker lane, so its dispatch confines nothing: it still denies every host its parent's confinement denied, and is
// created and dispatched.
func TestChildRunWithoutTheGitHubGrantUnderABrokeredParent(t *testing.T) {
	rig := newChildGitHubRig(t, "")
	parentEnv := rig.envelope(t, rig.parent)
	if !slices.Contains(parentEnv.DeniedDomains, "github.com") {
		t.Fatalf("the parent's envelope does not deny github.com, so its dispatch did not confine it: %v", parentEnv.DeniedDomains)
	}
	// The model credential stays; only the github_token grant goes.
	modelKey, err := json.Marshal(types.GrantSpec{Kind: types.GrantAPIKey,
		Scope: mustJSON(map[string]string{"host": "api.anthropic.com", "secret_name": govCorpSecret})})
	if err != nil {
		t.Fatal(err)
	}
	body := `{"task":"t","policy_overlay":{"eligible_grants":[` + string(modelKey) + `]}}`
	w := doSSO(t, rig.srv, http.MethodPost, "/api/v1/runs/"+rig.parent.String()+"/children", ovCookie(t), body)
	var got childRunCreated
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || w.Code != http.StatusCreated {
		t.Fatalf("start the child = %d %v: %s", w.Code, err, w.Body.String())
	}
	rig.waitState(t, got.ID, types.RunRunning)
	for _, action := range []string{"run.create", "run.policy.resolve"} {
		for _, ev := range rig.rows(got.ID, action, "failure") {
			t.Errorf("the child has a %s failure row: %s", action, ev.Data)
		}
	}
	childEnv := rig.envelope(t, got.ID)
	if s := githubGrantScopes(childEnv); len(s) != 0 {
		t.Errorf("the child holds github_token grants %v, want none", s)
	}
	for _, host := range parentEnv.DeniedDomains {
		if !slices.Contains(childEnv.DeniedDomains, host) {
			t.Errorf("the child's envelope does not deny %s, which its parent's does: %v", host, childEnv.DeniedDomains)
		}
	}
}

// The meet reads a parent's denies without the git broker's confinement only while its broker serves repositories,
// and keeps every other deny, a live deny of a broker host included; a child whose own broker serves nothing denies
// the set-aside hosts again at dispatch.
func TestChildRunMeetSpecDropsOnlyTheBrokerConfinement(t *testing.T) {
	denies := []string{"*.githubusercontent.com", "api.github.com", "codeload.github.com", "corp.internal", "github.com", "ssh.github.com"}
	spec := types.RunPolicySpec{DeniedDomains: slices.Clone(denies)}
	if got, aside := childRunMeetSpec(spec, childRunParentConfig{}); !slices.Equal(got.DeniedDomains, denies) || aside != nil {
		t.Errorf("with no broker lane the meet reads denies %v and sets aside %v, want %v and none", got.DeniedDomains, aside, denies)
	}
	pc := childRunParentConfig{GitGrants: map[string]uuid.UUID{"octocat/hello-world": uuid.New()}, LiveDenies: []string{"github.com"}}
	got, aside := childRunMeetSpec(spec, pc)
	if !slices.Equal(got.DeniedDomains, []string{"corp.internal", "github.com"}) {
		t.Errorf("with a broker lane the meet reads denies %v, want corp.internal and the live github.com", got.DeniedDomains)
	}
	wantAside := []string{"*.githubusercontent.com", "api.github.com", "codeload.github.com", "ssh.github.com"}
	if !slices.Equal(aside, wantAside) {
		t.Errorf("with a broker lane the meet sets aside %v, want %v", aside, wantAside)
	}
	if !slices.Equal(spec.DeniedDomains, denies) {
		t.Errorf("childRunMeetSpec changed its argument's denies to %v", spec.DeniedDomains)
	}

	c := &childRunCreate{brokerDenies: aside}
	child := types.RunPolicySpec{DeniedDomains: []string{"corp.internal"}}
	if added := c.denyUnbrokered(&child, map[string]uuid.UUID{"octocat/hello-world": uuid.New()}); added != nil {
		t.Errorf("a child whose broker serves repositories was denied %v again", added)
	}
	if added := (*childRunCreate)(nil).denyUnbrokered(&child, nil); added != nil {
		t.Errorf("a run that is not a child's was denied %v", added)
	}
	if added := c.denyUnbrokered(&child, nil); !slices.Equal(added, wantAside) || !slices.Equal(child.DeniedDomains, append([]string{"corp.internal"}, wantAside...)) {
		t.Errorf("a child whose broker serves nothing was denied %v, policy denies %v, want %v added", added, child.DeniedDomains, wantAside)
	}
}
