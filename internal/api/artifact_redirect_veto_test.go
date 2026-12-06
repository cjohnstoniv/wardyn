// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// vetoGrantStore is a minimal store.Store whose CreateGrant always succeeds —
// enough for planArtifactRedirect's grant-authoring path without a real DB.
type vetoGrantStore struct{ store.Store }

func (vetoGrantStore) CreateGrant(_ context.Context, g types.CredentialGrant) (types.CredentialGrant, error) {
	return g, nil
}

// newVetoRedirectServer builds a Server wired for planArtifactRedirect: the
// named secret exists, grant creation succeeds, and an audit recorder
// captures every run.artifact.redirect event.
func newVetoRedirectServer(secretName string) (*Server, *recRecorder) {
	rec := &recRecorder{}
	s := &Server{cfg: Config{
		Store:   vetoGrantStore{},
		Secrets: &memSecrets{m: map[string][]byte{secretName: []byte("tok")}},
		Audit:   rec,
		Now:     time.Now,
	}}
	return s, rec
}

// TestPlanArtifactRedirect_ToGatewayRefused: a redirect whose To names a
// model provider's own gateway host is refused — a colliding row would swap
// an artifact token onto model traffic via buildInjector's last-write-wins
// byHost map.
func TestPlanArtifactRedirect_ToGatewayRefused(t *testing.T) {
	s, rec := newVetoRedirectServer("corp-token")
	sc := types.SiteConfig{
		ModelProviders: &types.ModelProviders{Providers: []types.ModelProvider{{
			ID: "corp-gw", UID: "uid-gw", Kind: types.ModelProviderCustomEndpoint, BaseURL: "https://llm-gateway.corp.internal",
		}}},
		EgressRedirects: []types.EgressRedirect{
			{From: "registry.example.com", To: "llm-gateway.corp.internal", TokenSecretRef: "corp-token"},
		},
	}
	run := types.AgentRun{ID: uuid.New()}
	plan := s.planArtifactRedirect(context.Background(), run, sc, []string{"registry.example.com"}, nil, "")
	if len(plan.injections) != 0 {
		t.Fatalf("a redirect To the gateway must not author an injection, got %+v", plan.injections)
	}
	if len(plan.mitmHosts) != 0 {
		t.Fatalf("a redirect To the gateway must not become MITM-eligible, got %v", plan.mitmHosts)
	}
	assertRefusalAudited(t, rec, "llm-gateway.corp.internal")
}

// TestPlanArtifactRedirect_ToPublicProviderRefused: a redirect whose To names
// the public provider host directly (the latent collision this veto's other
// half closes) is refused the same way.
func TestPlanArtifactRedirect_ToPublicProviderRefused(t *testing.T) {
	s, rec := newVetoRedirectServer("corp-token")
	sc := types.SiteConfig{EgressRedirects: []types.EgressRedirect{
		{From: "registry.example.com", To: "api.anthropic.com", TokenSecretRef: "corp-token"},
	}}
	run := types.AgentRun{ID: uuid.New()}
	plan := s.planArtifactRedirect(context.Background(), run, sc, []string{"registry.example.com"}, nil, "")
	if len(plan.injections) != 0 {
		t.Fatalf("a redirect To api.anthropic.com must not author an injection, got %+v", plan.injections)
	}
	assertRefusalAudited(t, rec, "api.anthropic.com")
}

// TestPlanArtifactRedirect_ToBedrockHostRefused pins B1, the reject-direction
// sibling of the accept-direction check: this veto is a REJECT test, but it consulted the
// anthropic/openai-only isModelProviderHost, so a redirect whose To named the
// Bedrock lane's data/control host (or a provider's bedrock.base_url) was
// still allowed to author an artifact-token injection — and buildInjector's
// byHost map is last-write-wins, so that row could swap the artifact token onto
// the run's Bedrock traffic, which a Bedrock provider's bearer lane
// (authorBedrockBearerInjection) injects proxy-side.
//
// RED on the base tree: the two bedrock rows plan an injection. The
// Bedrock-disabled row is here so a fix that simply refused every amazonaws.com
// host could not pass.
func TestPlanArtifactRedirect_ToBedrockHostRefused(t *testing.T) {
	for _, tc := range []struct {
		name          string
		bedrockRegion string // "" = no Bedrock provider
		bedrockBase   string
		to            string
		refused       bool
	}{
		{"bedrock data plane", "us-east-1", "", "bedrock-runtime.us-east-1.amazonaws.com", true},
		{"bedrock control plane", "us-east-1", "", "bedrock.us-east-1.amazonaws.com", true},
		{
			"provider bedrock.base_url override host", "us-east-1",
			"https://vpce-abc.bedrock-runtime.us-east-1.vpce.amazonaws.com",
			"vpce-abc.bedrock-runtime.us-east-1.vpce.amazonaws.com", true,
		},
		{"bedrock host with Bedrock disabled still plans", "", "", "bedrock-runtime.us-east-1.amazonaws.com", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, rec := newVetoRedirectServer("corp-token")
			sc := types.SiteConfig{EgressRedirects: []types.EgressRedirect{
				{From: "registry.example.com", To: tc.to, TokenSecretRef: "corp-token"},
			}}
			if tc.bedrockRegion != "" {
				sc.ModelProviders = &types.ModelProviders{Providers: []types.ModelProvider{{
					ID: "bedrock", UID: "uid-bedrock", Kind: types.ModelProviderBedrockBearer,
					Bedrock: &types.BedrockSettings{Region: tc.bedrockRegion, BaseURL: tc.bedrockBase},
				}}}
			}
			run := types.AgentRun{ID: uuid.New()}
			plan := s.planArtifactRedirect(context.Background(), run, sc, []string{"registry.example.com"}, nil, "")
			if tc.refused {
				if len(plan.injections) != 0 {
					t.Fatalf("a redirect To %q must not author an injection, got %+v", tc.to, plan.injections)
				}
				if len(plan.mitmHosts) != 0 {
					t.Fatalf("a redirect To %q must not become MITM-eligible, got %v", tc.to, plan.mitmHosts)
				}
				assertRefusalAudited(t, rec, tc.to)
				return
			}
			if len(plan.injections) != 1 {
				t.Fatalf("with Bedrock disabled the redirect must still plan an injection, got %+v", plan.injections)
			}
		})
	}
}

// TestPlanArtifactRedirect_UnrelatedToStillPlans: the veto is narrow — an
// ordinary corp-mirror redirect unrelated to any model-provider host still
// plans normally.
func TestPlanArtifactRedirect_UnrelatedToStillPlans(t *testing.T) {
	s, _ := newVetoRedirectServer("corp-token")
	sc := types.SiteConfig{EgressRedirects: []types.EgressRedirect{
		{From: "registry.npmjs.org", To: "artifactory.corp", TokenSecretRef: "corp-token", Ecosystem: "npm"},
	}}
	run := types.AgentRun{ID: uuid.New()}
	plan := s.planArtifactRedirect(context.Background(), run, sc, []string{"registry.npmjs.org"}, nil, "")
	if len(plan.injections) != 1 {
		t.Fatalf("an unrelated redirect must still plan an injection, got %+v", plan.injections)
	}
	if len(plan.mitmHosts) != 1 || plan.mitmHosts[0] != "artifactory.corp:443" {
		t.Fatalf("an unrelated redirect must still become MITM-eligible, got %v", plan.mitmHosts)
	}
}

// assertRefusalAudited checks that exactly one run.artifact.redirect audit
// event fired, naming host, and that no injection-shaped success event rode
// along with it.
func assertRefusalAudited(t *testing.T, rec *recRecorder, host string) {
	t.Helper()
	var found bool
	for _, ev := range rec.snapshot() {
		if ev.Action != "run.artifact.redirect" {
			continue
		}
		if ev.Outcome == "success" {
			t.Fatalf("a vetoed redirect must never reach the success/injection audit, got %+v", ev)
		}
		found = true
	}
	if !found {
		t.Fatalf("expected a run.artifact.redirect audit event for the refused host %q, got %+v", host, rec.snapshot())
	}
}

// A second token-bearing redirect to a host already carrying one, on another port,
// gets no injection of its own and the plan says so in a denied row (the audit table stores only
// success, failure and denied); the same port is silent.
func TestPlanArtifactRedirect_SecondPortOfATokenHostIsAudited(t *testing.T) {
	for _, tc := range []struct {
		name, second string
		wantRow      bool
	}{{"another port", "mirror.corp.example:8443", true}, {"the same port", "mirror.corp.example", false}} {
		t.Run(tc.name, func(t *testing.T) {
			s, rec := newVetoRedirectServer("corp-token")
			sc := types.SiteConfig{EgressRedirects: []types.EgressRedirect{
				{From: "a.example.com", To: "mirror.corp.example", TokenSecretRef: "corp-token"},
				{From: "b.example.com", To: tc.second, TokenSecretRef: "corp-token"},
			}}
			plan := s.planArtifactRedirect(context.Background(), types.AgentRun{ID: uuid.New()}, sc, []string{"a.example.com", "b.example.com"}, nil, "")
			if len(plan.injections) != 1 {
				t.Fatalf("injections = %d, want the first redirect's alone", len(plan.injections))
			}
			var denied int
			for _, ev := range rec.snapshot() {
				if ev.Action == "run.artifact.redirect" && ev.Outcome == "denied" {
					denied++
				}
			}
			if (denied == 1) != tc.wantRow || denied > 1 {
				t.Errorf("denied rows = %d, want a row=%v", denied, tc.wantRow)
			}
			// #2118: the token is never handed to the second port, and the row refuses it by name.
			if len(plan.mitmHosts) != 1 || plan.mitmHosts[0] != "mirror.corp.example:443" {
				t.Errorf("mitmHosts = %v, want only mirror.corp.example:443 (the second port carries no token)", plan.mitmHosts)
			}
			if tc.wantRow {
				want := fmt.Sprintf(redirectSecondPortRefusal, 443, 8443)
				var found bool
				for _, ev := range rec.snapshot() {
					found = found || ev.Action == "run.artifact.redirect" && ev.Outcome == "denied" && strings.Contains(string(ev.Data), want)
				}
				if !found {
					t.Errorf("no denied row with the refusal %q in %+v", want, rec.snapshot())
				}
				if want != "Refused: another redirect for this host on port 443 carries a token, and a token is injected per host, never per host:port, "+
					"so the redirect on port 8443 is not applied: it gets no mirror entry, no tool config and no token, and the public "+
					"hosts it replaces are not allowed through it (an ecosystem's public hosts are denied on every run unless another redirect gives that "+
					"ecosystem a mirror on the run); give each mirror its own host" {
					t.Errorf("refusal text drifted: %q", want)
				}
			}
		})
	}
}

// #2118: a refused second port gets no allow entry either. The injection is keyed by bare host and a cleartext
// request is admitted on any authored port, so an entry for the second port would carry the first port's token.
// A second redirect without a token is not a token host's second port and keeps its entry.
func TestSubstituteArtifactEgress_SecondPortOfATokenHostGetsNoAllowEntry(t *testing.T) {
	first, second := "http://h.corp.example:8081", "http://h.corp.example:8082"
	redirects := func(secondToken string) types.SiteConfig {
		return types.SiteConfig{EgressRedirects: []types.EgressRedirect{
			{From: "a.example.com", To: first, TokenSecretRef: "corp-token"},
			{From: "b.example.com", To: second, TokenSecretRef: secondToken},
		}}
	}
	in := []string{"a.example.com", "b.example.com"}
	e1, e2 := redirectToEntry("h.corp.example", first), redirectToEntry("h.corp.example", second)
	got := substituteArtifactEgress(in, redirects("corp-token"))
	if !slices.Contains(got, e1) || slices.Contains(got, e2) || !slices.Contains(got, "b.example.com") {
		t.Errorf("egress = %v, want %q, no %q, and the refused redirect's From left alone", got, e1, e2)
	}
	if got := substituteArtifactEgress(in, redirects("")); !slices.Contains(got, e1) || !slices.Contains(got, e2) {
		t.Errorf("a second redirect with no token: egress = %v, want both %q and %q", got, e1, e2)
	}
}

// listFailSecrets is a secret store whose List fails, as a transient backend
// error would.
type listFailSecrets struct{ secretstore.Store }

func (listFailSecrets) List(context.Context) ([]string, error) {
	return nil, errors.New("backend unavailable")
}

// A transient failure listing the secret store must not be audited as a missing
// secret (#2777): the denied row says the store could not be listed, and the run
// still degrades to redirect-only.
func TestPlanArtifactRedirect_SecretListFailureIsNotAMissingSecret(t *testing.T) {
	s, rec := newVetoRedirectServer("corp-token")
	s.cfg.Secrets = listFailSecrets{Store: s.cfg.Secrets}
	sc := types.SiteConfig{EgressRedirects: []types.EgressRedirect{
		{From: "registry.example.com", To: "mirror.corp.example", TokenSecretRef: "corp-token"},
	}}
	plan := s.planArtifactRedirect(context.Background(), types.AgentRun{ID: uuid.New()}, sc, []string{"registry.example.com"}, nil, "")
	if len(plan.injections) != 0 {
		t.Fatalf("no token may inject when the store cannot be listed, got %+v", plan.injections)
	}
	var detail string
	for _, ev := range rec.snapshot() {
		if ev.Action == "run.artifact.redirect" && ev.Outcome == "denied" {
			detail = string(ev.Data)
		}
	}
	if !strings.Contains(detail, "could not be listed") || strings.Contains(detail, "not found") {
		t.Fatalf("denied row must name the list failure, not a missing secret; got %q", detail)
	}
}
