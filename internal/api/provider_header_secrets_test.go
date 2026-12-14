// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/broker"
	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/secretmask"
	"github.com/cjohnstoniv/wardyn/internal/store"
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

// headerBoundaryStore is bearerGuardStore with a boundary, or a boundary read that fails with err.
type headerBoundaryStore struct {
	*bearerGuardStore
	b   types.Boundary
	err error
}

var _ store.BoundaryStore = headerBoundaryStore{}

func (s headerBoundaryStore) GetBoundary(context.Context) (types.Boundary, error) { return s.b, s.err }

func (s headerBoundaryStore) PutBoundary(context.Context, types.BoundaryWrite, string) (types.Boundary, error) {
	return s.b, nil
}

// allowsHosts is a boundary in mode whose provider_secret_headers lists hosts.
func allowsHosts(mode types.BoundaryMode, hosts ...string) types.Boundary {
	var knob []types.BoundarySecretHeader
	for _, h := range hosts {
		knob = append(knob, types.BoundarySecretHeader{Host: h})
	}
	return types.Boundary{Mode: mode, Spec: types.BoundarySpec{ProviderSecretHeaders: &knob}}
}

const secretHeaderValue = "hdr-value-7f3a9c2e1b"

// putHeaderRecord stores the organisation's value of p's header as the PUT route writes it.
func putHeaderRecord(t *testing.T, sec *memSecrets, p types.ModelProvider, baseURL, value string) {
	t.Helper()
	raw, err := json.Marshal(providerHeaderRecord{V: 1, BaseURL: baseURL, AliasHosts: p.AliasHosts, Header: "X-Upstream-Key", Value: value})
	if err != nil {
		t.Fatal(err)
	}
	sec.m[providerHeaderSecretName(p.UID, providerHeaderPartOrg, "X-Upstream-Key")] = raw
}

// secretHeaderDispatch dispatches a run on p, with the person's key and the organisation's header value stored, and
// returns the header's authored grant.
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
	putHeaderRecord(t, sec, p, p.BaseURL, secretHeaderValue) // the launch refuses a provider whose value is not stored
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

// The launch refuses a provider whose header value is not stored, or whose header names a source this release does
// not serve, before any grant is authored.
func TestProviderHeaderSecret_LaunchRefusals(t *testing.T) {
	p := secretHeaderProvider()
	st := &bearerGuardStore{
		run:  types.AgentRun{ID: uuid.New(), Agent: "claude-code", CreatedBy: mpOwner, ModelProviderID: p.ID},
		site: types.SiteConfig{ModelProviders: providerBlock(p)},
	}
	h, sec := bearerGuardHarness(t, st)
	if err := sec.For(mpOwner).Put(context.Background(), providerSecretName(p.UID, providerKeyPart), []byte(mpOwnerKey)); err != nil {
		t.Fatal(err)
	}
	if _, _, grants, ok := mpDispatch(t, h, st, &types.RunPolicySpec{}, nil); ok || len(grants) != 0 {
		t.Fatalf("a launch with no stored value: ok=%v grants=%d, want it refused before any grant", ok, len(grants))
	}
	ctx := context.Background()
	d, err := h.srv.providerHeaderValueRefusal(ctx, p)
	if err != nil || !strings.Contains(d.msg, "has not stored the value for its X-Upstream-Key header") {
		t.Errorf("no value: %q %v", d.msg, err)
	}
	person := secretHeaderProvider()
	person.ExtraHeaders[0].Secret = types.ProviderHeaderSecretPerson
	if d, err := h.srv.providerHeaderValueRefusal(ctx, person); err != nil || !strings.Contains(d.msg, "does not serve") {
		t.Errorf("an unserved source: %q %v", d.msg, err)
	}
	putHeaderRecord(t, sec, p, p.BaseURL, secretHeaderValue)
	if d, err := h.srv.providerHeaderValueRefusal(ctx, p); err != nil || d.msg != "" {
		t.Errorf("a stored value: %q %v, want no refusal", d.msg, err)
	}
}

// A run on a person's own runner is never given an organisation-held header: the grant is operator held, so
// authoring it there refuses the run with placement_credential and writes no grant.
func TestProviderHeaderSecret_RefusedOnAPersonsRunner(t *testing.T) {
	p := secretHeaderProvider()
	h, _, st, _, _ := secretHeaderDispatch(t, p)
	run := st.run
	run.Placement = types.PlacementLocal
	captured := &captureGrantStore{}
	h.srv.cfg.Store = captured
	if _, ok := h.srv.authorProviderHeaderGrants(context.Background(), run, headerLane(t, p, "claude-code")); ok || len(captured.grants) != 0 {
		t.Fatalf("a person's runner: ok=%v grants=%d, want the run refused and no grant", ok, len(captured.grants))
	}
	ev := lastAuditEvent(t, h.audit.events, "run.create")
	if ev.Outcome != "failure" || !strings.Contains(string(ev.Data), string(placement.ReasonPlacementCredential)) {
		t.Errorf("run.create = %s %s, want a failure naming %s", ev.Outcome, ev.Data, placement.ReasonPlacementCredential)
	}
}

// A run goes with every header and its credential, or not at all: the boundary knob absent or unread, an alias host
// it does not list, the header grant withheld, its host withheld or the gateway's credential dropped each stop it.
func TestProviderHeaderSecret_WithheldStopsTheRun(t *testing.T) {
	p := secretHeaderProvider()
	p.AliasHosts = []string{"gw-alias.corp.example"}
	h, _, st, plan, _ := secretHeaderDispatch(t, p)
	key := []runner.InjectionGrant{{GrantID: uuid.New(), Rule: plan.llmSecretHeaders[0].cfg.InjectionRule}}
	key[0].Rule.Header, key[0].Rule.SecretName = "Authorization", providerSecretName(p.UID, providerKeyPart)
	allowed := allowsHosts(types.BoundaryNoLimits, "gw.corp.example", "gw-alias.corp.example")
	ctx := context.Background()
	for _, tc := range []struct {
		name       string
		b          types.Boundary
		berr       error
		w          withholding
		injections []runner.InjectionGrant
		withheld   bool
	}{
		{"allowed", allowed, nil, withholding{}, key, false},
		{"allowed in hard_limits", allowsHosts(types.BoundaryHardLimits, "gw.corp.example", "gw-alias.corp.example"), nil, withholding{}, key, false},
		{"knob absent", types.Boundary{Mode: types.BoundaryNoLimits}, nil, withholding{}, key, true},
		{"the alias host not listed", allowsHosts(types.BoundaryNoLimits, "gw.corp.example"), nil, withholding{}, key, true},
		{"the boundary unread", allowed, errors.New("boundary read failed"), withholding{}, key, true},
		{"the credential dropped", allowed, nil, withholding{}, nil, true},
		{"the host withheld", allowed, nil, withholding{deny: []string{"gw.corp.example"}}, key, true},
		{"the alias withheld", allowed, nil, withholding{deny: []string{"gw-alias.corp.example"}}, key, true},
		{"the grant withheld by kind", allowed, nil, withholding{layers: []sealLayer{{withheldGrants: []types.GrantSpec{{Kind: types.GrantAPIKey}}}}}, key, true},
		{"eligible_grants names nothing, which no header grant needs", allowed, nil, withholding{layers: []sealLayer{{grants: &[]types.GrantSpec{}}}}, key, false},
	} {
		h.srv.cfg.Store = headerBoundaryStore{st, tc.b, tc.berr}
		if _, got := h.srv.withheldSecretHeader(ctx, tc.w, tc.injections, plan.llmSecretHeaders); got != tc.withheld {
			t.Errorf("%s: withheld = %v, want %v", tc.name, got, tc.withheld)
		}
	}
}

// A revive applies the same rules to the stored proxy config: the header's grant or host withheld, its gateway's
// credential gone, or the boundary no longer listing every host of its rule refuses it with provider_header_withheld.
func TestProviderHeaderSecret_ReviveRefusals(t *testing.T) {
	rule := egress.InjectionRule{Host: "gw.corp.example", Header: "X-Upstream-Key", Format: "%s", RequireTLS: true, AliasHosts: []string{"gw-alias.corp.example"},
		SecretName: providerHeaderSecretName(secretHeaderUID, providerHeaderPartOrg, "X-Upstream-Key")}
	cfgWith := func(credential bool) *proxy.Config {
		cfg := &proxy.Config{LLMSecretHeaders: []proxy.InjectionConfig{{InjectionRule: rule, GrantID: uuid.New()}}}
		if credential {
			cfg.Injection = []proxy.InjectionConfig{{InjectionRule: egress.InjectionRule{Host: "gw.corp.example", Header: "Authorization", Format: "Bearer %s",
				SecretName: providerSecretName(secretHeaderUID, providerKeyPart)}, GrantID: uuid.New()}}
		}
		return cfg
	}
	for _, tc := range []struct {
		name    string
		cfg     *proxy.Config
		w       withholding
		refused bool
	}{
		{"kept", cfgWith(true), withholding{}, false},
		{"the credential gone", cfgWith(false), withholding{}, true},
		{"the alias withheld", cfgWith(true), withholding{deny: []string{"gw-alias.corp.example"}}, true},
		{"the grant withheld by kind", cfgWith(true), withholding{layers: []sealLayer{{withheldGrants: []types.GrantSpec{{Kind: types.GrantAPIKey}}}}}, true},
	} {
		if rerr := secretHeadersReviveRefusal(tc.cfg, tc.w); (rerr != nil) != tc.refused || (rerr != nil && rerr.reason != reasonProviderHeaderWithheld) {
			t.Errorf("%s: %+v, want refused=%v", tc.name, rerr, tc.refused)
		}
	}

	h := newHarness(t)
	srv := New(baseTestConfig(h, nil))
	for _, tc := range []struct {
		name    string
		b       types.Boundary
		berr    error
		refused bool
	}{
		{"every host listed", allowsHosts(types.BoundaryNoLimits, "gw.corp.example", "gw-alias.corp.example"), nil, false},
		{"the alias not listed", allowsHosts(types.BoundaryHardLimits, "gw.corp.example"), nil, true},
		{"knob absent", types.Boundary{Mode: types.BoundaryNoLimits}, nil, true},
		{"the boundary unread", types.Boundary{}, errors.New("boundary read failed"), true},
	} {
		srv.cfg.Store = headerBoundaryStore{&bearerGuardStore{}, tc.b, tc.berr}
		if rerr := srv.secretHeadersKnobRefusal(context.Background(), cfgWith(true)); (rerr != nil) != tc.refused || (rerr != nil && rerr.reason != reasonProviderHeaderWithheld) {
			t.Errorf("%s: %+v, want refused=%v", tc.name, rerr, tc.refused)
		}
	}
	if rerr := srv.secretHeadersKnobRefusal(context.Background(), &proxy.Config{}); rerr != nil {
		t.Errorf("a run with no secret header: %+v", rerr)
	}
}

// sinkCase is one resolve of the header grant: edit changes the fixture first, and grant, when set, names the grant
// the proxy asks for.
type sinkCase struct {
	name   string
	b      types.Boundary
	berr   error
	edit   func(t *testing.T, h *harness, sec *memSecrets, st *bearerGuardStore, g *types.CredentialGrant)
	status int
	reason string // "" with 200; else the secret.read failure row's reason, or the answer's for step 7
}

// setSnapshotOwner rewrites the stored header grant's snapshot owner.
func setSnapshotOwner(t *testing.T, st *bearerGuardStore, id uuid.UUID, owner string) {
	t.Helper()
	for i, g := range st.grants {
		if g.ID != id {
			continue
		}
		sc := grantScope(t, g)
		snap, _ := sc["snapshot"].(map[string]any)
		snap["owner_subject"] = owner
		st.grants[i].Spec.Scope = mustJSON(sc)
	}
}

// The sink answers the stored value only for the grant dispatch authored, for the run's owner, when the boundary
// allows the header on every host it goes to and the record was written for the live provider's address, and only
// once the value is on the run's masking record. Each miss fails closed, naming its reason. An unread boundary is
// answered by the live withholding check before this arm (liveWithholding), so it is pinned at dispatch and revive.
func TestProviderHeaderSecret_Sink(t *testing.T) {
	p := secretHeaderProvider()
	p.AliasHosts = []string{"gw-alias.corp.example"}
	allowed := allowsHosts(types.BoundaryHardLimits, "gw.corp.example", "gw-alias.corp.example")
	nameOf := providerHeaderSecretName(p.UID, providerHeaderPartOrg, "X-Upstream-Key")
	noop := func(*testing.T, *harness, *memSecrets, *bearerGuardStore, *types.CredentialGrant) {}
	for _, tc := range []sinkCase{
		{"served", allowed, nil, noop, http.StatusOK, ""},
		{"served in no_limits", allowsHosts(types.BoundaryNoLimits, "gw.corp.example", "gw-alias.corp.example"), nil, noop, http.StatusOK, ""},
		{"served on a row that signs people in", allowed, nil, func(_ *testing.T, _ *harness, _ *memSecrets, st *bearerGuardStore, _ *types.CredentialGrant) {
			live := p
			live.OIDC = &types.ProviderOIDC{Issuer: "https://login.corp.example", ClientID: "wardyn"}
			st.site = types.SiteConfig{ModelProviders: providerBlock(live)}
		}, http.StatusOK, ""},
		{"step 1: a grant dispatch did not author", allowed, nil, func(_ *testing.T, _ *harness, _ *memSecrets, _ *bearerGuardStore, g *types.CredentialGrant) {
			g.ID = uuid.New()
		}, http.StatusForbidden, "missing_scope_snapshot"},
		{"step 2: another owner's grant", allowed, nil, func(t *testing.T, _ *harness, _ *memSecrets, st *bearerGuardStore, g *types.CredentialGrant) {
			setSnapshotOwner(t, st, g.ID, "someone-else")
		}, http.StatusForbidden, "owner_mismatch"},
		{"step 3: the header no longer secret", allowed, nil, func(_ *testing.T, _ *harness, _ *memSecrets, st *bearerGuardStore, _ *types.CredentialGrant) {
			live := p
			live.ExtraHeaders = []types.ProviderHeader{{Name: "X-Upstream-Key", Value: "plain"}}
			st.site = types.SiteConfig{ModelProviders: providerBlock(live)}
		}, http.StatusForbidden, "provider_changed"},
		{"step 5: knob absent", types.Boundary{Mode: types.BoundaryNoLimits}, nil, noop, http.StatusForbidden, reasonBoundarySecretHeader},
		{"step 5: the alias not listed", allowsHosts(types.BoundaryHardLimits, "gw.corp.example"), nil, noop, http.StatusForbidden, reasonBoundarySecretHeader},
		{"step 6: value absent", allowed, nil, func(_ *testing.T, _ *harness, sec *memSecrets, _ *bearerGuardStore, _ *types.CredentialGrant) {
			delete(sec.m, nameOf)
		}, http.StatusFailedDependency, "header_value_absent"},
		{"step 6: stored for another gateway", allowed, nil, func(t *testing.T, _ *harness, sec *memSecrets, _ *bearerGuardStore, _ *types.CredentialGrant) {
			putHeaderRecord(t, sec, p, "https://old.corp.example", secretHeaderValue)
		}, http.StatusFailedDependency, "header_value_absent"},
		{"step 7: the value cannot be masked", allowed, nil, func(_ *testing.T, h *harness, _ *memSecrets, _ *bearerGuardStore, _ *types.CredentialGrant) {
			reg := secretmask.NewRegistry()
			reg.SetBackend(&gapCovMaskBackend{putRunErr: errors.New("mask commit refused")})
			h.srv.cfg.MaskRegistry = reg
		}, authz.EffectUnavailable.Status(), string(authz.ReasonMaskStateUnavailable)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, sec, st, _, g := secretHeaderDispatch(t, p)
			rule, err := injectionRuleFromScope(g.Spec.Scope)
			if err != nil {
				t.Fatal(err)
			}
			tc.edit(t, h, sec, st, &g)
			h.srv.cfg.Store = headerBoundaryStore{st, tc.b, tc.berr}
			h.broker.minted = broker.Minted{Kind: types.GrantAPIKey, JTI: "hdr", Injection: &rule}
			rr := do(t, h.srv, http.MethodGet, "/api/v1/internal/injection/"+g.ID.String(), h.mintRunToken(t, st.run.ID), "")
			if rr.Code != tc.status {
				t.Fatalf("status = %d %s, want %d", rr.Code, rr.Body.String(), tc.status)
			}
			for _, e := range h.audit.snapshot() {
				if strings.Contains(string(e.Data), secretHeaderValue) {
					t.Errorf("audit row %s carries the value: %s", e.Action, e.Data)
				}
			}
			if strings.HasPrefix(tc.name, "step 7") {
				if errorReasonOf(rr.Body.String()) != tc.reason || strings.Contains(rr.Body.String(), secretHeaderValue) {
					t.Errorf("answer = %s, want %s and no value", rr.Body.String(), tc.reason)
				}
				return
			}
			ev := lastAuditEvent(t, h.audit.events, "secret.read")
			var d struct{ Reason, Source string }
			_ = json.Unmarshal(ev.Data, &d)
			if d.Source != "provider_header" || d.Reason != tc.reason {
				t.Errorf("secret.read = %s, want source provider_header and reason %q", ev.Data, tc.reason)
			}
			if tc.status != http.StatusOK {
				if strings.Contains(rr.Body.String(), secretHeaderValue) {
					t.Errorf("a refusal carries the value: %s", rr.Body.String())
				}
				return
			}
			var resp injectionResponse
			_ = json.Unmarshal(rr.Body.Bytes(), &resp)
			if resp.Value != secretHeaderValue || resp.Header != "X-Upstream-Key" || resp.Host != "gw.corp.example" {
				t.Errorf("answer = %+v", resp)
			}
		})
	}
}

// A save is judged on every host the header goes to: listing base_url's host alone does not admit an alias, and a
// save that only adds an alias to a stored header is judged again.
func TestProviderHeaderSecret_SaveJudgesEveryHost(t *testing.T) {
	stored := secretHeaderProvider()
	next := secretHeaderProvider()
	next.AliasHosts = []string{"gw-alias.corp.example"}
	baseOnly := allowsHosts(types.BoundaryHardLimits, "gw.corp.example")
	miss := uncoveredSecretHeaders(baseOnly.Spec.ProviderSecretHeaders, providerBlock(next), nil)
	if len(miss) != 1 || miss[0] != [3]string{"corp-gw", "X-Upstream-Key", "gw-alias.corp.example"} {
		t.Fatalf("uncovered = %v, want the alias host alone", miss)
	}
	h := newHarness(t)
	srv := New(baseTestConfig(h, headerBoundaryStore{&bearerGuardStore{}, baseOnly, nil}))
	for _, tc := range []struct {
		name    string
		next    types.ModelProvider
		refused bool
	}{
		{"unchanged", stored, false},
		{"an alias added", next, true},
	} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPut, "/api/v1/model-providers", nil)
		if got := srv.refuseUncoveredSecretHeaders(w, r, providerBlock(tc.next), providerBlock(stored), ""); got != tc.refused {
			t.Errorf("%s: refused = %v, want %v (%d %s)", tc.name, got, tc.refused, w.Code, w.Body.String())
		}
		if tc.refused && (w.Code != http.StatusConflict || errorReasonOf(w.Body.String()) != reasonBoundarySecretHeader || !strings.Contains(w.Body.String(), "gw-alias.corp.example")) {
			t.Errorf("%s: answer = %d %s", tc.name, w.Code, w.Body.String())
		}
	}
	every := allowsHosts(types.BoundaryNoLimits, "gw.corp.example", "gw-alias.corp.example")
	if miss := uncoveredSecretHeaders(every.Spec.ProviderSecretHeaders, providerBlock(next), nil); len(miss) != 0 {
		t.Errorf("every host listed: uncovered = %v", miss)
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
// for a short value, write then rotate, and a delete whose row says whether a value was there. Neither the answer
// nor any audit row carries the value, and the provider read reports the value stored without it.
func TestProviderHeaderSecret_Routes(t *testing.T) {
	p := secretHeaderProvider()
	h, sec := bearerGuardHarness(t, &bearerGuardStore{site: types.SiteConfig{ModelProviders: providerBlock(p)}})
	srv, audit := h.srv, h.audit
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
		rr := do(t, srv, tc.method, tc.path, adminToken, tc.body)
		if rr.Code != tc.status || (tc.reason != "" && errorReasonOf(rr.Body.String()) != tc.reason) {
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
			read := do(t, srv, http.MethodGet, "/api/v1/model-providers", adminToken, "")
			var got types.ModelProvidersRead
			if read.Code != http.StatusOK || json.Unmarshal(read.Body.Bytes(), &got) != nil || strings.Contains(read.Body.String(), value) {
				t.Fatalf("provider read = %d %s, want 200 and no value", read.Code, read.Body.String())
			}
			if hs := got.HeaderSecrets[p.ID]; len(hs) != 1 || hs[0].Name != "X-Upstream-Key" || hs[0].Source != "shared" || !hs[0].Stored {
				t.Errorf("header_secrets = %+v, want the header stored", got.HeaderSecrets)
			}
		}
	}
	var ops []string
	var deleted []bool
	for _, e := range audit.snapshot() {
		if strings.Contains(string(e.Data), value) {
			t.Errorf("audit row %s carries the value: %s", e.Action, e.Data)
		}
		var d struct {
			Operation string
			Stored    bool
		}
		_ = json.Unmarshal(e.Data, &d)
		switch {
		case e.Action == "model_provider.header_secret.write" && e.Outcome == "success":
			ops = append(ops, d.Operation)
		case e.Action == "model_provider.header_secret.delete":
			deleted = append(deleted, d.Stored)
		}
	}
	if !slices.Equal(ops, []string{"write", "rotate"}) {
		t.Errorf("write operations = %v, want [write rotate]", ops)
	}
	if !slices.Equal(deleted, []bool{true, false}) {
		t.Errorf("delete rows' stored = %v, want [true false]: the second delete removed nothing", deleted)
	}
}
