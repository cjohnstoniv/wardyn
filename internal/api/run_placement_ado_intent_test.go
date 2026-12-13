// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// T12 (ADO-DESIGN-03): a local run's Azure DevOps intent is the one lane
// dispatch would author, from the same inputs: none for a cross-organisation
// run (so delivery policy cannot refuse it for a credential dispatch never
// authors), one for a single organisation, and a lane that is off leaves a
// token redirect onto its hosts as the redirect's own intent.
func TestLocalADOIntentFollowsTheAggregateLane(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/api/v1/runs", nil).WithContext(operatorCtx(adoTestOwner, "m@corp.example", oidc.RoleUser))
	intents := func(t *testing.T, sc types.SiteConfig, req createRunRequest, spec types.RunPolicySpec) []placement.CredentialIntent {
		t.Helper()
		srv := &Server{cfg: Config{Store: &adoTestStore{site: sc}, Secrets: &memSecrets{m: map[string][]byte{feedToken: []byte("v")}}}}
		out, _, _, ref := srv.localCredentialIntents(r, req, spec, runComponents{}, nil, sc)
		if ref != nil {
			t.Fatalf("refused: %+v", ref.body)
		}
		return out
	}
	count := func(in []placement.CredentialIntent, prefix string) int {
		n := 0
		for _, i := range in {
			if strings.HasPrefix(i.Field, prefix) {
				n++
			}
		}
		return n
	}
	ws := types.RunPolicySpec{WorkspaceRepos: []types.WorkspaceRepo{{Repo: adoTestRepo}}}
	if got := intents(t, wideADOSite(), createRunRequest{Repo: adoFabrikamRepo}, ws); count(got, "ProxyConfig.ADOGrant") != 0 {
		t.Errorf("cross-organisation run: intents %+v, want no Azure DevOps intent", got)
	}
	if got := intents(t, wideADOSite(), createRunRequest{Repo: adoTestRepo}, ws); count(got, "ProxyConfig.ADOGrant") != 1 {
		t.Errorf("single-organisation run: intents %+v, want exactly one Azure DevOps intent", got)
	}
	feed := feedSite()
	feed.WorkspaceProviders.Git[0].BaseURLs = []string{"https://dev.azure.com"}
	npm := types.RunPolicySpec{AllowedDomains: []string{"registry.npmjs.org"}}
	if got := intents(t, feed, createRunRequest{Repo: adoFabrikamRepo}, types.RunPolicySpec{AllowedDomains: npm.AllowedDomains, WorkspaceRepos: ws.WorkspaceRepos}); count(got, "ProxyConfig.Injection[egress_redirect:") != 1 {
		t.Errorf("lane off: intents %+v, want the redirect's own intent", got)
	}
	if got := intents(t, feed, createRunRequest{Repo: adoTestRepo}, npm); count(got, "ProxyConfig.Injection[egress_redirect:") != 0 {
		t.Errorf("lane on: intents %+v, want the redirect's token left to the lane", got)
	}
}

// A local run with the AWS CLI is refused at the create-time intent
// step every door runs, not accepted and failed as it starts.
func TestLocalCredentialIntentsRefuseTheAWSCLI(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/api/v1/runs", nil).WithContext(operatorCtx(adoTestOwner, "m@corp.example", oidc.RoleUser))
	id := uuid.New()
	comps := runComponents{attached: []attachedComponent{{snapshot: types.RunComponent{ComponentID: &id,
		Definition: types.ComponentDefinition{CLI: &types.ComponentCLI{Kind: types.CLIKindAWS, AWS: &types.CLIAWS{AccountID: "123456789012"}}}}}}}
	srv := &Server{cfg: Config{Store: &adoTestStore{}}}
	_, _, _, ref := srv.localCredentialIntents(r, createRunRequest{}, types.RunPolicySpec{}, comps, nil, types.SiteConfig{})
	if ref == nil || ref.body.Reason != string(placement.ReasonPlacementCredential) || ref.body.Error != localAWSCLIRefusal {
		t.Fatalf("refusal = %+v, want %s with the AWS CLI sentence", ref, placement.ReasonPlacementCredential)
	}
}

// listFailSecrets is a secret store whose inventory cannot be read.
type listFailSecrets struct{ *memSecrets }

func (listFailSecrets) List(context.Context) ([]string, error) {
	return nil, errors.New("store unavailable")
}

// A redirect that needs an existing listed secret answers a retryable refusal at the placement intents and the
// adopted-run refusal when the inventory cannot be listed. A run no redirect applies to does not read it, and a
// successful listing that lacks the secret still leaves the redirect without an intent.
func TestRedirectIntentsRefuseAnUnreadableSecretInventory(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/api/v1/runs", nil).WithContext(operatorCtx(adoTestOwner, "m@corp.example", oidc.RoleUser))
	feed := feedSite()
	feed.WorkspaceProviders.Git[0].BaseURLs = []string{"https://dev.azure.com"} // lane off: the redirect carries its own token
	npm := types.RunPolicySpec{AllowedDomains: []string{"registry.npmjs.org"}}
	other := types.RunPolicySpec{AllowedDomains: []string{"example.org"}}
	srv := func(sec secretstore.Store) *Server {
		return &Server{cfg: Config{Store: &adoTestStore{site: feed}, Secrets: sec}}
	}
	broken := listFailSecrets{&memSecrets{m: map[string][]byte{feedToken: []byte("v")}}}
	_, _, _, ref := srv(broken).localCredentialIntents(r, createRunRequest{Repo: adoFabrikamRepo}, npm, runComponents{}, nil, feed)
	if ref == nil || ref.status != http.StatusServiceUnavailable || ref.body.Reason != reasonSinkStoreUnavailable {
		t.Errorf("placement intents with an unreadable inventory = %+v, want the retryable 503", ref)
	}
	if ref = srv(broken).adoptedRedirectRefusal(r, createRunRequest{Repo: adoFabrikamRepo}, npm); ref == nil || ref.status != http.StatusServiceUnavailable {
		t.Errorf("adopted refusal with an unreadable inventory = %+v, want the retryable 503", ref)
	}
	if _, _, _, ref = srv(broken).localCredentialIntents(r, createRunRequest{Repo: adoFabrikamRepo}, other, runComponents{}, nil, feed); ref != nil {
		t.Errorf("a run no redirect applies to read the inventory: %+v", ref.body)
	}
	empty := &memSecrets{m: map[string][]byte{}}
	out, _, _, ref := srv(empty).localCredentialIntents(r, createRunRequest{Repo: adoFabrikamRepo}, npm, runComponents{}, nil, feed)
	if ref != nil || slices.ContainsFunc(out, func(i placement.CredentialIntent) bool {
		return strings.HasPrefix(i.Field, "ProxyConfig.Injection[egress_redirect:")
	}) {
		t.Errorf("an empty successful listing: refusal %+v intents %+v, want the redirect left without an intent", ref, out)
	}
}
