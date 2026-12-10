// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// r3PlainStore answers the reads the member run pipeline makes with "nothing
// configured", so Config.DefaultPolicy IS the caller's ceiling and the only
// variable in the test below is the request body.
type r3PlainStore struct {
	unsupportedRunStore
}

func (r3PlainStore) ResolveGovernanceUnit(context.Context, []string, []string, string) (*types.GovernanceUnit, types.CapabilitySubjectType, error) {
	return nil, "", nil
}
func (r3PlainStore) HasGroupTierMemberships(context.Context) (bool, error) { return false, nil }
func (r3PlainStore) ListCapabilityGrants(context.Context) ([]types.CapabilityGrant, error) {
	return nil, nil
}
func (r3PlainStore) ListGroupDenyGrants(context.Context, string) ([]types.CapabilityGrant, error) {
	return nil, nil
}
func (r3PlainStore) ListCapabilityGrantsFor(context.Context, []string, []string, string) ([]types.CapabilityGrant, error) {
	return nil, nil
}
func (r3PlainStore) GetCapabilityEnforcement(context.Context) (map[string]bool, error) {
	return nil, nil
}

func (r3PlainStore) ListCapabilityRestrictions(context.Context) (map[string]map[string]bool, error) {
	return map[string]map[string]bool{}, nil
}
func (r3PlainStore) ListWorkspaces(context.Context) ([]types.Workspace, error) { return nil, nil }
func (r3PlainStore) GetSiteConfig(context.Context) (types.SiteConfig, error) {
	return types.SiteConfig{}, nil
}

// GetRun answers "no such run": GET /approvals' Decidable projection reads a member's runs, and the
// embedded nil store.Store would panic where a real store answers not found (#2604).
func (r3PlainStore) GetRun(context.Context, uuid.UUID) (types.AgentRun, error) {
	return types.AgentRun{}, store.ErrNotFound
}

// countingSecretStore counts the OWNER-scoped List calls the member pipeline
// makes — the read ownsSecret performs. It is a count, not a stopwatch: the
// defect is "one member's request body chooses how many Postgres round trips the
// handler makes", and the count is that exactly.
type countingSecretStore struct {
	owner     string
	operator  []string
	own       map[string][]string
	ownerList *atomic.Int64
	opList    *atomic.Int64
}

func newCountingSecretStore(operator []string, own map[string][]string) *countingSecretStore {
	return &countingSecretStore{operator: operator, own: own, ownerList: &atomic.Int64{}, opList: &atomic.Int64{}}
}

func (c *countingSecretStore) Name() string { return "counting" }
func (c *countingSecretStore) Put(context.Context, string, []byte) error {
	return nil
}
func (c *countingSecretStore) Get(context.Context, string) ([]byte, error) {
	return []byte("v"), nil
}
func (c *countingSecretStore) Delete(context.Context, string) error { return nil }
func (c *countingSecretStore) List(context.Context) ([]string, error) {
	if c.owner == "" {
		c.opList.Add(1)
		return c.operator, nil
	}
	c.ownerList.Add(1)
	return c.own[c.owner], nil
}
func (c *countingSecretStore) DeleteEverywhere(context.Context, []string) (int, error) {
	return 0, nil
}
func (c *countingSecretStore) Holders(context.Context, []string) (map[string][]string, error) {
	return nil, nil
}
func (c *countingSecretStore) For(owner string) secretstore.Store {
	cp := *c
	cp.owner = owner
	return &cp
}

// r3GrantScope is the scope of the i-th grant: the member's OWN secret, bound
// for a host of its own. Each grant gets its own host because a run carries
// one credential per host (credentialHostRefusal): the same grant repeated n
// times is refused at the door, and a refused request stops before the later
// phases whose reads this law is also about.
func r3GrantScope(t *testing.T, i int) json.RawMessage {
	t.Helper()
	scope, err := json.Marshal(map[string]string{
		"host": fmt.Sprintf("svc%d.corp.example", i), "secret_name": "alice-model-key", "header": "X-Api-Key",
	})
	if err != nil {
		t.Fatal(err)
	}
	return scope
}

// r3Grants is n api_key grants, each naming the member's own secret for its
// own host. The deployment lists the same pairings, which is what lets a
// member's inline policy keep them (filterUserGrants).
func r3Grants(t *testing.T, n int) []types.GrantSpec {
	t.Helper()
	grants := make([]types.GrantSpec, 0, n)
	for i := 0; i < n; i++ {
		grants = append(grants, types.GrantSpec{Kind: types.GrantAPIKey, Scope: r3GrantScope(t, i)})
	}
	return grants
}

// r3MemberPreflightBody builds a member inline_policy carrying those n grants
// — every one a name the operator does not hold, so each is one the pipeline
// has to ask the member's own namespace about.
func r3MemberPreflightBody(t *testing.T, n int) string {
	t.Helper()
	spec := types.RunPolicySpec{
		MinConfinementClass: types.CC2,
		AllowedDomains:      []string{"api.anthropic.com", "*.corp.example"},
		EligibleGrants:      r3Grants(t, n),
	}
	body, err := json.Marshal(map[string]any{"agent": "claude-code", "task": "t", "inline_policy": spec})
	if err != nil {
		t.Fatal(err)
	}
	return string(body)
}

// TestOwnedSecretReadsAreFlatInCallerInput is the growth law for the half
// capBatch did not close.
//
// capBatch made the egress loop's store reads flat in len(allowed_domains) and
// maxAllowedDomainsPerSpec capped that list — but the member pipeline's OTHER
// caller-sized list, spec.eligible_grants, has no cap at all and buys an
// UNMEMOIZED For(owner).List per grant at three separate sites
// (filterUserGrants' 6c own-key arm, narrowUserInlinePolicy's ownership
// exemption, validateInlineSecretRefs' unknown-name arm). So "per-request cost
// stays O(1) store reads regardless of body content" was still false: it just
// moved lists.
//
// The assertion is CONSTANCY, not a budget: the owner-scoped read count must not
// depend on len(EligibleGrants) at all. Every n is a request the door ADMITS,
// with all n grants kept, so the count covers the whole door and not only the
// phases ahead of a refusal.
func TestOwnedSecretReadsAreFlatInCallerInput(t *testing.T) {
	run := func(t *testing.T, n int) (int64, int) {
		t.Helper()
		h := newHarness(t)
		cfg := baseTestConfig(h, r3PlainStore{})
		cfg.OIDC = &oidc.Authenticator{}
		cfg.DefaultPolicy = types.RunPolicySpec{
			MinConfinementClass: types.CC2,
			AllowedDomains:      []string{"api.anthropic.com", "*.corp.example"},
			EligibleGrants:      r3Grants(t, n),
		}
		sec := newCountingSecretStore(nil, map[string][]string{
			"sub-gov-bob": {"alice-model-key"},
		})
		cfg.Secrets = sec
		srv := New(cfg)
		member := ssoSession(t, "sub-gov-bob", "bob@corp.example", oidc.RoleUser)
		w := doSSO(t, srv, http.MethodPost, "/api/v1/runs/preflight", member, r3MemberPreflightBody(t, n))
		if w.Code != http.StatusOK {
			t.Fatalf("n=%d: preflight = %d, want 200; body=%s", n, w.Code, w.Body.String())
		}
		// The grants were kept, not dropped on the way: a request that lost
		// them would read the same at every n for the wrong reason.
		body := w.Body.String()
		if dropped := strings.Count(body, "dropped api_key grant"); dropped != 0 || !strings.Contains(body, `"secret:alice-model-key"`) {
			if len(body) > 2000 {
				body = body[:2000]
			}
			t.Fatalf("n=%d: the member pipeline dropped %d of the grants, or Review lists no row for their secret: %s", n, dropped, body)
		}
		return sec.ownerList.Load(), w.Code
	}

	base, _ := run(t, 1)
	if base == 0 {
		t.Fatal("n=1 made no owner-scoped read: the fixture no longer reaches a site that asks whose the secret is")
	}
	for _, n := range []int{10, 200, 2000} {
		got, _ := run(t, n)
		if got != base {
			t.Errorf("n=%d: owner-scoped secret List calls = %d, want %d (the n=1 count) — a member's "+
				"request body must not choose how many store round trips one request makes", n, got, base)
		}
	}
	if base > 2 {
		t.Errorf("even n=1 made %d owner-scoped reads; the pipeline should resolve the owner's names once per request", base)
	}
}

// TestMemberPipelineOwnedSecretReadsPerSite pins the THREE sibling
// per-grant ownsSecret loops capBatch left standing, asserted one at a time.
//
// The end-to-end pin above proves the request installs a memo; this proves each
// site consults it, so a future edit that reverts ONE of them fails here naming
// which. Each loop is driven with n=1 and n=400 grants and must make the same
// number of owner-scoped reads.
func TestMemberPipelineOwnedSecretReadsPerSite(t *testing.T) {
	apiKeyGrants := func(n int) []types.GrantSpec {
		out := make([]types.GrantSpec, 0, n)
		for i := 0; i < n; i++ {
			out = append(out, types.GrantSpec{
				Kind:  types.GrantAPIKey,
				Scope: json.RawMessage(`{"host":"api.anthropic.com","secret_name":"alice-model-key","header":"X-Api-Key"}`),
			})
		}
		return out
	}

	build := func(t *testing.T) (*Server, *countingSecretStore, context.Context) {
		t.Helper()
		h := newHarness(t)
		cfg := baseTestConfig(h, r3PlainStore{})
		cfg.OIDC = &oidc.Authenticator{}
		cfg.DefaultPolicy = types.RunPolicySpec{
			MinConfinementClass: types.CC2,
			AllowedDomains:      []string{"api.anthropic.com"},
			EligibleGrants: []types.GrantSpec{{
				Kind:  types.GrantAPIKey,
				Scope: json.RawMessage(`{"host":"api.anthropic.com","secret_name":"operator-key","header":"X-Api-Key"}`),
			}},
		}
		sec := newCountingSecretStore(nil, map[string][]string{"sub-gov-bob": {"alice-model-key"}})
		cfg.Secrets = sec
		srv := New(cfg)
		// One memo for the whole resolution — exactly what resolveRunPolicy
		// installs for a real request.
		return srv, sec, withOwnedSecretMemo(withCeilingMemo(govMemberCtx([]string{"eng"}, false)))
	}

	sites := map[string]func(t *testing.T, srv *Server, ctx context.Context, n int){
		"filterUserGrants": func(t *testing.T, srv *Server, ctx context.Context, n int) {
			kept, _, code, err := srv.filterUserGrants(ctx, "sub-gov-bob", []string{"api.anthropic.com"}, apiKeyGrants(n))
			if err != nil {
				t.Fatalf("n=%d: code=%d %v", n, code, err)
			}
			if len(kept) != n {
				t.Fatalf("n=%d: kept %d grants, want %d — a loop that stopped running proves nothing", n, len(kept), n)
			}
		},
		"narrowUserInlinePolicy": func(t *testing.T, srv *Server, ctx context.Context, n int) {
			spec := types.RunPolicySpec{MinConfinementClass: types.CC2, EligibleGrants: apiKeyGrants(n)}
			if _, _, err := srv.narrowUserInlinePolicy(ctx, "sub-gov-bob", &spec); err != nil {
				t.Fatalf("n=%d: %v", n, err)
			}
			if len(spec.EligibleGrants) != n {
				t.Fatalf("n=%d: kept %d grants, want %d", n, len(spec.EligibleGrants), n)
			}
		},
		"validateInlineSecretRefs": func(t *testing.T, srv *Server, ctx context.Context, n int) {
			spec := types.RunPolicySpec{MinConfinementClass: types.CC2, EligibleGrants: apiKeyGrants(n)}
			if code, err := srv.validateInlineSecretRefs(ctx, "sub-gov-bob", "sub-gov-bob", spec); err != nil {
				t.Fatalf("n=%d: code=%d %v", n, code, err)
			}
		},
	}

	for name, drive := range sites {
		t.Run(name, func(t *testing.T) {
			srv, sec, ctx := build(t)
			drive(t, srv, ctx, 1)
			one := sec.ownerList.Load()

			srv, sec, ctx = build(t)
			drive(t, srv, ctx, 400)
			many := sec.ownerList.Load()

			if one != many {
				t.Errorf("owner-scoped secret List calls: n=1 -> %d, n=400 -> %d; want equal — %s must resolve the "+
					"owner's names once per request, not once per caller-supplied grant", one, many, name)
			}
			if one > 1 {
				t.Errorf("%s made %d owner-scoped reads for a single grant, want at most 1", name, one)
			}
		})
	}
}

func (f r3PlainStore) ListMembershipsFor(ctx context.Context, users, groups []string, userType string) ([]store.MembershipMatch, error) {
	return membershipsFromResolve(f.ResolveGovernanceUnit(ctx, users, groups, userType))
}
