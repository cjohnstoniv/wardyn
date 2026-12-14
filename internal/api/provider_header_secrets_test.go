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

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/broker"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A custom_endpoint provider's extra header can take its value from the organisation's secret store. The rows below
// pin the save rules, the address rule, the boundary knob, what dispatch authors and the sink's checks.

const secretHeaderUID = "0b5e7c1a-3d2f-4e6a-9b8c-1f2e3d4c5b6a"

func secretHeaderProvider() types.ModelProvider {
	p := mpKeyProvider("corp-gw", secretHeaderUID, types.ModelProviderCustomEndpoint, types.ProviderHarness{Harness: "claude-code", Path: "/anthropic"})
	p.BaseURL, p.Auth = "https://gw.corp.example", &types.ProviderAuth{Header: "Authorization", Format: "Bearer %s"}
	p.ExtraHeaders = []types.ProviderHeader{{Name: "X-Upstream-Key", Secret: types.ProviderHeaderSecretShared}}
	return p
}

func secretHeaderKnob(entries ...types.BoundarySecretHeader) *[]types.BoundarySecretHeader {
	return &entries
}

func TestProviderHeaderSecret_SaveRules(t *testing.T) {
	with := func(edit func(*types.ModelProvider)) types.ModelProvider {
		p := secretHeaderProvider()
		edit(&p)
		return p
	}
	for _, tc := range []struct {
		name string
		p    types.ModelProvider
		want string // "" accepted, "*" any refusal; else a substring of the refusal
	}{
		{"shared", with(func(*types.ModelProvider) {}), ""},
		{"a person's own value", with(func(p *types.ModelProvider) { p.ExtraHeaders[0].Secret = types.ProviderHeaderSecretPerson }), "not available"},
		{"a service grant's value", with(func(p *types.ModelProvider) { p.ExtraHeaders[0].Secret = types.ProviderHeaderSecretServiceGrant }), "not available"},
		{"an unknown source", with(func(p *types.ModelProvider) { p.ExtraHeaders[0].Secret = "vault" }), "secret"},
		{"a value beside the source", with(func(p *types.ModelProvider) { p.ExtraHeaders[0].Value = "abc" }), "value"},
		{"a plain-http gateway", with(func(p *types.ModelProvider) { p.BaseURL = "http://gw.corp.example" }), "https"},
		{"a request id name", with(func(p *types.ModelProvider) { p.ExtraHeaders[0].Name = "X-Request-Id" }), "request id"},
		{"the gateway's own auth header", with(func(p *types.ModelProvider) { p.ExtraHeaders[0].Name = "Authorization" }), "*"},
		{"a duplicate of a plain header", with(func(p *types.ModelProvider) {
			p.ExtraHeaders = append(p.ExtraHeaders, types.ProviderHeader{Name: "x-upstream-key", Value: "v"})
		}), "x-upstream-key"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := checkSecretProviderHeaders(tc.p, nil)
			if tc.want == "" && err != nil {
				t.Fatalf("refused: %v", err)
			}
			if tc.want == "*" && err == nil {
				t.Fatal("accepted, want a refusal")
			}
			if tc.want != "" && tc.want != "*" && (err == nil || !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(tc.want))) {
				t.Fatalf("err = %v, want a refusal naming %q", err, tc.want)
			}
		})
	}
}

// A secret row is a part of the address: making a header secret, re-sourcing it or removing it purges people's
// stored credentials, as any header edit does; the same rows in another order do not.
func TestProviderHeaderSecret_IsAPartOfTheAddress(t *testing.T) {
	base := secretHeaderProvider()
	for name, edit := range map[string]func(*types.ModelProvider){
		"made plain": func(p *types.ModelProvider) {
			p.ExtraHeaders[0] = types.ProviderHeader{Name: "X-Upstream-Key", Value: "v"}
		},
		"re-sourced": func(p *types.ModelProvider) { p.ExtraHeaders[0].Secret = types.ProviderHeaderSecretPerson },
		"renamed":    func(p *types.ModelProvider) { p.ExtraHeaders[0].Name = "X-Other-Key" },
		"removed":    func(p *types.ModelProvider) { p.ExtraHeaders = nil },
		"one beside": func(p *types.ModelProvider) { p.ExtraHeaders = append(p.ExtraHeaders, provHdr("X-Team", "a")) },
		"one secret+": func(p *types.ModelProvider) {
			p.ExtraHeaders = append(p.ExtraHeaders, types.ProviderHeader{Name: "X-B", Secret: "shared"})
		},
	} {
		next := secretHeaderProvider()
		edit(&next)
		if !providerAddressChanged(base, next) || providerAddressDigest(base) == providerAddressDigest(next) {
			t.Errorf("%s: the address did not move", name)
		}
	}
	two := secretHeaderProvider()
	two.ExtraHeaders = append(two.ExtraHeaders, provHdr("X-Team", "a"))
	swapped := secretHeaderProvider()
	swapped.ExtraHeaders = []types.ProviderHeader{provHdr("X-Team", "a"), swapped.ExtraHeaders[0]}
	if providerAddressChanged(two, swapped) {
		t.Error("the same rows in another order moved the address")
	}
}

func TestProviderHeaderSecret_BoundaryKnob(t *testing.T) {
	const host, header = "gw.corp.example", "X-Upstream-Key"
	for _, tc := range []struct {
		name string
		knob *[]types.BoundarySecretHeader
		want bool
	}{
		{"absent allows none", nil, false},
		{"empty allows none", secretHeaderKnob(), false},
		{"the host", secretHeaderKnob(types.BoundarySecretHeader{Host: host}), true},
		{"the host and header, in another case", secretHeaderKnob(types.BoundarySecretHeader{Host: host, Header: "x-upstream-key"}), true},
		{"another header", secretHeaderKnob(types.BoundarySecretHeader{Host: host, Header: "X-Other"}), false},
		{"another host", secretHeaderKnob(types.BoundarySecretHeader{Host: "gw2.corp.example"}), false},
		{"the source listed", secretHeaderKnob(types.BoundarySecretHeader{Host: host, Sources: []string{"shared"}}), true},
		{"another source only", secretHeaderKnob(types.BoundarySecretHeader{Host: host, Sources: []string{"person"}}), false},
	} {
		if got := secretHeaderCovered(tc.knob, host, header, types.ProviderHeaderSecretShared); got != tc.want {
			t.Errorf("%s: covered = %v, want %v", tc.name, got, tc.want)
		}
	}

	for _, tc := range []struct {
		name string
		list []types.BoundarySecretHeader
		ok   bool
	}{
		{"a host", []types.BoundarySecretHeader{{Host: "gw.corp.example"}}, true},
		{"an IP", []types.BoundarySecretHeader{{Host: "10.0.0.7"}}, true},
		{"an upper-case host", []types.BoundarySecretHeader{{Host: "GW.corp.example"}}, false},
		{"a wildcard", []types.BoundarySecretHeader{{Host: "*.corp.example"}}, false},
		{"a host with a port", []types.BoundarySecretHeader{{Host: "gw.corp.example:443"}}, false},
		{"a bad header name", []types.BoundarySecretHeader{{Host: "gw.corp.example", Header: "X Bad"}}, false},
		{"an unknown source", []types.BoundarySecretHeader{{Host: "gw.corp.example", Sources: []string{"vault"}}}, false},
		{"a repeated source", []types.BoundarySecretHeader{{Host: "gw.corp.example", Sources: []string{"shared", "shared"}}}, false},
		{"65 entries", slices.Repeat([]types.BoundarySecretHeader{{Host: "gw.corp.example"}}, 65), false},
	} {
		if err := validateBoundarySecretHeaders(&tc.list); (err == nil) != tc.ok {
			t.Errorf("%s: err = %v, want ok=%v", tc.name, err, tc.ok)
		}
	}
	if err := validateBoundarySecretHeaders(nil); err != nil {
		t.Errorf("an absent knob was refused: %v", err)
	}
}

// headerBoundaryStore is bearerGuardStore with a boundary.
type headerBoundaryStore struct {
	*bearerGuardStore
	b types.Boundary
}

func (s headerBoundaryStore) GetBoundary(context.Context) (types.Boundary, error) { return s.b, nil }

// secretHeaderDispatch dispatches a run on secretHeaderProvider and returns the header's authored grant and rule.
func secretHeaderDispatch(t *testing.T, p types.ModelProvider) (*harness, *memSecrets, *bearerGuardStore, dispatchLLMPlan, types.CredentialGrant) {
	t.Helper()
	st := &bearerGuardStore{
		run:  types.AgentRun{ID: uuid.New(), Agent: "claude-code", CreatedBy: mpOwner, ModelProviderID: p.ID},
		site: types.SiteConfig{ModelProviders: providerBlock(p)},
	}
	h, sec := bearerGuardHarness(t, st)
	if err := sec.For(mpOwner).Put(context.Background(), providerSecretName(p.UID, providerKeyPart), []byte(mpOwnerKey)); err != nil {
		t.Fatal(err)
	}
	plan, _, grants, ok := mpDispatch(t, h, st, &types.RunPolicySpec{}, nil)
	if !ok || len(grants) != 2 || len(plan.llmSecretHeaders) != 1 {
		t.Fatalf("dispatch ok=%v grants=%d headers=%d, want the key grant and one header grant", ok, len(grants), len(plan.llmSecretHeaders))
	}
	var hg types.CredentialGrant
	for _, g := range grants {
		if providerHeaderGrant(g.Spec) {
			hg = g
		}
	}
	return h, sec, st, plan, hg
}

// Dispatch authors one grant per shared header beside the key grant: the key grant's host, format %s, TLS
// required, the header's own store name, and the header and its source in the snapshot.
func TestProviderHeaderSecret_DispatchAuthorsOneGrantBesideTheKey(t *testing.T) {
	p := secretHeaderProvider()
	_, _, _, plan, g := secretHeaderDispatch(t, p)
	sc := grantScope(t, g)
	name := providerHeaderSecretName(p.UID, providerHeaderPartOrg, "X-Upstream-Key")
	if sc["host"] != "gw.corp.example" || sc["header"] != "X-Upstream-Key" || sc["format"] != "%s" || sc["require_tls"] != true || sc["secret_name"] != name {
		t.Fatalf("header grant scope = %v", sc)
	}
	snap, _ := sc["snapshot"].(map[string]any)
	if snap["header"] != "X-Upstream-Key" || snap["header_source"] != "shared" || snap["provider_uid"] != p.UID {
		t.Errorf("snapshot = %v, want the header, its source and the provider", snap)
	}
	if cfg := providerSecretHeaderConfigs(plan.llmSecretHeaders); len(cfg) != 1 || cfg[0].SecretName != name || cfg[0].GrantID != g.ID {
		t.Errorf("proxy config = %+v", cfg)
	}
	if !strings.HasPrefix(name, types.ProviderHeaderSecretPrefix) || len(name) != 86 {
		t.Errorf("store name %q (%d bytes)", name, len(name))
	}
}

// A run goes with every header and its credential, or not at all: the boundary knob absent, the header grant
// withheld, its host withheld or the gateway's credential dropped each stop it.
func TestProviderHeaderSecret_WithheldStopsTheRun(t *testing.T) {
	p := secretHeaderProvider()
	h, _, st, plan, _ := secretHeaderDispatch(t, p)
	key := []runner.InjectionGrant{{GrantID: uuid.New(), Rule: plan.llmSecretHeaders[0].cfg.InjectionRule}}
	key[0].Rule.Header, key[0].Rule.SecretName = "Authorization", providerSecretName(p.UID, providerKeyPart)
	allowed := types.Boundary{Mode: types.BoundaryNoLimits, Spec: types.BoundarySpec{ProviderSecretHeaders: secretHeaderKnob(types.BoundarySecretHeader{Host: "gw.corp.example"})}}
	ctx := context.Background()
	for _, tc := range []struct {
		name       string
		b          types.Boundary
		w          withholding
		injections []runner.InjectionGrant
		withheld   bool
	}{
		{"allowed", allowed, withholding{}, key, false},
		{"allowed in hard_limits", types.Boundary{Mode: types.BoundaryHardLimits, Spec: allowed.Spec}, withholding{}, key, false},
		{"knob absent", types.Boundary{Mode: types.BoundaryNoLimits}, withholding{}, key, true},
		{"the credential dropped", allowed, withholding{}, nil, true},
		{"the host withheld", allowed, withholding{deny: []string{"gw.corp.example"}}, key, true},
		{"the grant withheld by kind", allowed, withholding{layers: []sealLayer{{withheldGrants: []types.GrantSpec{{Kind: types.GrantAPIKey}}}}}, key, true},
		{"eligible_grants names nothing, which no header grant needs", allowed, withholding{layers: []sealLayer{{grants: &[]types.GrantSpec{}}}}, key, false},
	} {
		h.srv.cfg.Store = headerBoundaryStore{st, tc.b}
		if _, got := h.srv.withheldSecretHeader(ctx, tc.w, tc.injections, plan.llmSecretHeaders); got != tc.withheld {
			t.Errorf("%s: withheld = %v, want %v", tc.name, got, tc.withheld)
		}
	}
}

// putHeaderRecord stores the organisation's value of p's header as the PUT route writes it.
func putHeaderRecord(t *testing.T, sec *memSecrets, p types.ModelProvider, baseURL, value string) {
	t.Helper()
	raw, err := json.Marshal(providerHeaderRecord{V: 1, BaseURL: baseURL, AliasHosts: p.AliasHosts, Header: "X-Upstream-Key", Value: value})
	if err != nil {
		t.Fatal(err)
	}
	sec.m[providerHeaderSecretName(p.UID, providerHeaderPartOrg, "X-Upstream-Key")] = raw
}

// The sink answers the stored value only when the boundary allows the header and the record was written for the
// live provider's address; each miss fails closed with a secret.read failure row naming its reason.
func TestProviderHeaderSecret_Sink(t *testing.T) {
	p := secretHeaderProvider()
	allowed := types.Boundary{Mode: types.BoundaryHardLimits, Spec: types.BoundarySpec{ProviderSecretHeaders: secretHeaderKnob(types.BoundarySecretHeader{Host: "gw.corp.example"})}}
	const value = "hdr-value-7f3a9c2e1b"
	for _, tc := range []struct {
		name   string
		b      types.Boundary
		setup  func(*memSecrets, *bearerGuardStore)
		status int
		reason string
	}{
		{"served", allowed, func(sec *memSecrets, _ *bearerGuardStore) { putHeaderRecord(t, sec, p, p.BaseURL, value) }, http.StatusOK, ""},
		{"knob absent", types.Boundary{Mode: types.BoundaryNoLimits}, func(sec *memSecrets, _ *bearerGuardStore) { putHeaderRecord(t, sec, p, p.BaseURL, value) },
			http.StatusForbidden, reasonBoundarySecretHeader},
		{"value absent", allowed, func(*memSecrets, *bearerGuardStore) {}, http.StatusFailedDependency, "header_value_absent"},
		{"stored for another gateway", allowed, func(sec *memSecrets, _ *bearerGuardStore) {
			putHeaderRecord(t, sec, p, "https://old.corp.example", value)
		},
			http.StatusFailedDependency, "header_value_absent"},
		{"the header no longer secret", allowed, func(sec *memSecrets, st *bearerGuardStore) {
			putHeaderRecord(t, sec, p, p.BaseURL, value)
			live := secretHeaderProvider()
			live.ExtraHeaders[0] = types.ProviderHeader{Name: "X-Upstream-Key", Value: "plain"}
			st.site = types.SiteConfig{ModelProviders: providerBlock(live)}
		}, http.StatusForbidden, "provider_changed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, sec, st, _, g := secretHeaderDispatch(t, p)
			tc.setup(sec, st)
			h.srv.cfg.Store = headerBoundaryStore{st, tc.b}
			rule, err := injectionRuleFromScope(g.Spec.Scope)
			if err != nil {
				t.Fatal(err)
			}
			h.broker.minted = broker.Minted{Kind: types.GrantAPIKey, JTI: "hdr", Injection: &rule}
			rr := do(t, h.srv, http.MethodGet, "/api/v1/internal/injection/"+g.ID.String(), h.mintRunToken(t, st.run.ID), "")
			if rr.Code != tc.status {
				t.Fatalf("status = %d %s, want %d", rr.Code, rr.Body.String(), tc.status)
			}
			ev := lastAuditEvent(t, h.audit.events, "secret.read")
			var d struct{ Reason, Source, Header string }
			_ = json.Unmarshal(ev.Data, &d)
			if d.Source != "provider_header" || d.Reason != tc.reason {
				t.Errorf("secret.read = %s, want source provider_header and reason %q", ev.Data, tc.reason)
			}
			for _, e := range h.audit.snapshot() {
				if strings.Contains(string(e.Data), value) {
					t.Errorf("audit row %s carries the value: %s", e.Action, e.Data)
				}
			}
			body := rr.Body.String()
			if tc.status == http.StatusOK {
				var resp injectionResponse
				_ = json.Unmarshal(rr.Body.Bytes(), &resp)
				if resp.Value != value || resp.Header != "X-Upstream-Key" || resp.Host != "gw.corp.example" {
					t.Errorf("answer = %+v", resp)
				}
			} else if strings.Contains(body, value) {
				t.Errorf("a refusal carries the value: %s", body)
			}
		})
	}
}

// A provider's purge takes every header value it holds: the organisation's, a service grant's and each person's.
func TestProviderHeaderSecret_PurgeNames(t *testing.T) {
	p := secretHeaderProvider()
	p.ExtraHeaders = append(p.ExtraHeaders, provHdr("X-Team", "a"))
	names := providerHeaderSecretNames(p)
	for _, h := range []string{"X-Upstream-Key", "X-Team"} {
		for _, part := range []string{providerHeaderPartOrg, providerHeaderPartSvc, providerHeaderPartOwn} {
			if !slices.Contains(names, providerHeaderSecretName(p.UID, part, h)) {
				t.Errorf("%s %s is not purged", h, part)
			}
		}
	}
	if own := providerHeaderOwnNames(p); len(own) != 2 || !slices.Contains(names, own[0]) {
		t.Errorf("own names = %v", own)
	}
	p.UID = "uid-hand-written"
	if providerHeaderSecretNames(p) != nil || providerHeaderOwnNames(p) != nil {
		t.Error("a hand-written uid produced store names")
	}
}

// The value routes: 404 for no provider, 409 for an undeclared header or a body written for another gateway, 400
// for a short value, write then rotate, and an idempotent delete. Neither the answer nor any audit row carries the
// value, and the provider read reports the value stored without it.
func TestProviderHeaderSecret_Routes(t *testing.T) {
	p := secretHeaderProvider()
	st := &bearerGuardStore{site: types.SiteConfig{ModelProviders: providerBlock(p)}}
	h, sec := bearerGuardHarness(t, st)
	const value = "hdr-route-value-5d1c8e"
	path := "/api/v1/model-providers/" + p.ID + "/headers/X-Upstream-Key/secret"
	body := func(base, v string) string { return putBodyJSON(t, map[string]string{"base_url": base, "value": v}) }
	for _, tc := range []struct {
		name, method, path, body string
		status                   int
		reason                   string
	}{
		{"no provider", http.MethodPut, "/api/v1/model-providers/nope/headers/X-Upstream-Key/secret", body(p.BaseURL, value), http.StatusNotFound, ""},
		{"not declared", http.MethodPut, "/api/v1/model-providers/" + p.ID + "/headers/X-Other/secret", body(p.BaseURL, value), http.StatusConflict, reasonHeaderSecretNotDeclared},
		{"another gateway", http.MethodPut, path, body("https://old.corp.example", value), http.StatusConflict, reasonHeaderSecretDestinationChanged},
		{"a short value", http.MethodPut, path, body(p.BaseURL, "ab"), http.StatusBadRequest, reasonSecretValueTooShort},
		{"write", http.MethodPut, path, body(p.BaseURL, value), http.StatusNoContent, ""},
		{"rotate", http.MethodPut, path, body(p.BaseURL, value+"-2"), http.StatusNoContent, ""},
		{"delete", http.MethodDelete, path, "", http.StatusNoContent, ""},
		{"delete again", http.MethodDelete, path, "", http.StatusNoContent, ""},
	} {
		rr := do(t, h.srv, tc.method, tc.path, adminToken, tc.body)
		if rr.Code != tc.status || (tc.reason != "" && !strings.Contains(rr.Body.String(), tc.reason)) {
			t.Fatalf("%s: %d %s, want %d %s", tc.name, rr.Code, rr.Body.String(), tc.status, tc.reason)
		}
		if strings.Contains(rr.Body.String(), value) {
			t.Errorf("%s: the answer carries the value", tc.name)
		}
		if tc.name == "write" {
			rec, ok := parseProviderHeaderRecord(sec.m[providerHeaderSecretName(p.UID, providerHeaderPartOrg, "X-Upstream-Key")])
			if !ok || rec.Value != value || !rec.destinationMatches(p, "x-upstream-key") {
				t.Fatalf("stored record = %+v ok=%v", rec, ok)
			}
			read := do(t, h.srv, http.MethodGet, "/api/v1/model-providers", adminToken, "")
			if read.Code != http.StatusOK || strings.Contains(read.Body.String(), value) || !strings.Contains(read.Body.String(), `"stored":true`) {
				t.Errorf("provider read = %d %s, want stored:true and no value", read.Code, read.Body.String())
			}
		}
	}
	ops := []string{}
	for _, e := range h.audit.snapshot() {
		if strings.Contains(string(e.Data), value) {
			t.Errorf("audit row %s carries the value: %s", e.Action, e.Data)
		}
		if e.Action == "model_provider.header_secret.write" && e.Outcome == "success" {
			var d struct{ Operation string }
			_ = json.Unmarshal(e.Data, &d)
			ops = append(ops, d.Operation)
		}
	}
	if !slices.Equal(ops, []string{"write", "rotate"}) {
		t.Errorf("write operations = %v, want [write rotate]", ops)
	}
}
