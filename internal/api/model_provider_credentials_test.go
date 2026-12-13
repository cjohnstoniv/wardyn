// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/broker"
	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/secretmask"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// credentialSite is a providers block with UIDs minted, the way a stored one
// always carries them.
func credentialSite(ps ...types.ModelProvider) types.SiteConfig {
	block := normalizeModelProviders(providerBlock(ps...))
	assignModelProviderUIDs(block, nil)
	return types.SiteConfig{ModelProviders: block}
}

func openAIProvider() types.ModelProvider {
	return types.ModelProvider{ID: "openai", Kind: types.ModelProviderOpenAIAPIKey,
		Harnesses: []types.ProviderHarness{{Harness: "codex-cli"}}}
}

// providerRows counts every row, in every namespace, held under uid.
func providerRows(mem *memSecrets, uid string) int {
	memSecretsMu.Lock()
	defer memSecretsMu.Unlock()
	n := 0
	for _, rows := range append([]map[string][]byte{mem.m}, slices.Collect(maps.Values(mem.owned))...) {
		for name := range rows {
			if strings.HasPrefix(name, providerSecretPrefix+uid+"-") {
				n++
			}
		}
	}
	return n
}

func lastAuditData(t *testing.T, audit *recRecorder, action string) map[string]any {
	t.Helper()
	var d map[string]any
	for _, ev := range audit.snapshot() {
		if ev.Action == action {
			d = nil
			if err := json.Unmarshal(ev.Data, &d); err != nil {
				t.Fatal(err)
			}
		}
	}
	if d == nil {
		t.Fatalf("no %s event", action)
	}
	return d
}

// TestProviderCredentialOwnNamespace: a person's key lands in their own
// namespace under the provider's UID — never the operator's, admins included —
// is audited without its value, and is read back only by its owner.
func TestProviderCredentialOwnNamespace(t *testing.T) {
	site := credentialSite(keyProvider("anthropic", "claude-code"), openAIProvider(), ssoProvider())
	uid := site.ModelProviders.Providers[0].UID
	cs := &capStore{grants: []types.CapabilityGrant{{
		SubjectType: types.CapabilitySubjectAll, Capability: capAgent, Value: "codex-cli", Effect: types.CapabilityDeny,
	}}}
	srv := modelProvidersStatusSrv(t, site, cs)
	mem := srv.cfg.Secrets.(*memSecrets)
	audit := srv.cfg.Audit.(*recRecorder)
	member := ssoSession(t, "sub-member", "member@corp.example", oidc.RoleUser)
	const key = "sk-ant-member-own-key-0001"

	w := doSSO(t, srv, http.MethodPut, "/api/v1/model-providers/anthropic/credential", member, `{"value":" `+key+`\n"}`)
	if w.Code != http.StatusNoContent {
		t.Fatalf("PUT = %d; body=%s", w.Code, w.Body.String())
	}
	owners := slices.Collect(maps.Keys(mem.owned))
	if len(owners) != 1 || owners[0] == "" {
		t.Fatalf("namespaces written = %q, want exactly the member's own", owners)
	}
	owner := owners[0]
	if got := string(mem.owned[owner][providerSecretName(uid, providerKeyPart)]); got != key {
		t.Errorf("stored %q, want the trimmed key under the provider's UID", got)
	}
	if len(mem.m) != 0 {
		t.Errorf("the operator namespace holds %v, want nothing", slices.Collect(maps.Keys(mem.m)))
	}
	d := lastAuditData(t, audit, "model_provider.credential.write")
	if d["provider"] != "anthropic" || d["owner"] != owner || len(d) != 2 {
		t.Errorf("model_provider.credential.write = %v, want exactly {provider, owner}", d)
	}
	for _, ev := range audit.snapshot() {
		if strings.Contains(string(ev.Data), key) {
			t.Errorf("%s carries the key", ev.Action)
		}
	}

	t.Run("only its owner reads it back", func(t *testing.T) {
		ctx := context.Background()
		if raw, found, err := srv.ownSecret(ctx, owner, providerSecretName(uid, providerKeyPart)); err != nil || !found || string(raw) != key {
			t.Errorf("owner's read = (%q, %v, %v), want the key", raw, found, err)
		}
		if _, found, _ := srv.ownSecret(ctx, "sub-other", providerSecretName(uid, providerKeyPart)); found {
			t.Error("another person read the member's key")
		}
	})

	t.Run("an admin's own key lands under their subject, not the operator namespace", func(t *testing.T) {
		admin := ssoSession(t, "sub-admin", "admin@corp.example", oidc.RoleAdmin)
		w := doSSO(t, srv, http.MethodPut, "/api/v1/model-providers/anthropic/credential", admin, `{"value":"sk-ant-admin-own-key-0001"}`)
		if w.Code != http.StatusNoContent {
			t.Fatalf("PUT = %d; body=%s", w.Code, w.Body.String())
		}
		if len(mem.m) != 0 || len(mem.owned) != 2 {
			t.Errorf("operator rows %v, namespaces %d — want none and two", slices.Collect(maps.Keys(mem.m)), len(mem.owned))
		}
	})

	t.Run("delete removes only the caller's own", func(t *testing.T) {
		w := doSSO(t, srv, http.MethodDelete, "/api/v1/model-providers/anthropic/credential", member, "")
		if w.Code != http.StatusNoContent {
			t.Fatalf("DELETE = %d; body=%s", w.Code, w.Body.String())
		}
		if _, ok := mem.owned[owner][providerSecretName(uid, providerKeyPart)]; ok {
			t.Error("the member's key survived their DELETE")
		}
		if providerRows(mem, uid) != 1 {
			t.Error("the member's DELETE reached the admin's key")
		}
		if d := lastAuditData(t, audit, "model_provider.credential.delete"); d["provider"] != "anthropic" || d["owner"] != owner {
			t.Errorf("model_provider.credential.delete = %v", d)
		}
	})

	t.Run("delete needs no grant: a withdrawn agent never strands a key", func(t *testing.T) {
		w := doSSO(t, srv, http.MethodDelete, "/api/v1/model-providers/openai/credential", member, "")
		if w.Code != http.StatusNoContent {
			t.Fatalf("DELETE = %d; body=%s", w.Code, w.Body.String())
		}
	})
}

// unavailablePutSecrets forces Put to answer secretstore.ErrUnavailable, as an
// external store answers while sealed or unreachable — the same failure
// unavailableSecrets (injection_test.go) forces on a READ. Its own For
// returns itself so the owner-scoped .For(owner).Put(...) the key door calls
// keeps the override.
type unavailablePutSecrets struct{ *memSecrets }

func (unavailablePutSecrets) Put(context.Context, string, []byte) error {
	return fmt.Errorf("vault PUT wardyn/data/x: 503 sealed: %w", secretstore.ErrUnavailable)
}
func (u unavailablePutSecrets) For(string) secretstore.Store { return u }

// TestPutProviderCredential_StoreUnavailable pins design packet F's
// KEY_DOOR.SAVE_UNAVAILABLE canon: a transient store failure on save is its
// OWN 503, distinct from mpcNoStore (no store configured at all) and from a
// generic writeServerError 500. RED with the errors.Is(secretstore.ErrUnavailable)
// branch dropped from handlePutProviderCredential.
func TestPutProviderCredential_StoreUnavailable(t *testing.T) {
	site := credentialSite(keyProvider("anthropic", "claude-code"))
	srv := modelProvidersStatusSrv(t, site, &capStore{})
	srv.cfg.Secrets = unavailablePutSecrets{&memSecrets{m: map[string][]byte{}}}
	srv.router = srv.routes()
	member := ssoSession(t, "sub-member", "member@corp.example", oidc.RoleUser)
	w := doSSO(t, srv, http.MethodPut, "/api/v1/model-providers/anthropic/credential", member, `{"value":"sk-ant-member-own-key-0001"}`)
	if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), keyDoorSaveUnavailable) {
		t.Fatalf("PUT = %d %s, want 503 with the KEY_DOOR.SAVE_UNAVAILABLE canon", w.Code, w.Body.String())
	}
}

// TestProviderCredentialRefusals: every refusal writes nothing, anywhere.
func TestProviderCredentialRefusals(t *testing.T) {
	site := credentialSite(keyProvider("anthropic", "claude-code"), openAIProvider(), ssoProvider())
	cs := &capStore{grants: []types.CapabilityGrant{{
		SubjectType: types.CapabilitySubjectAll, Capability: capAgent, Value: "codex-cli", Effect: types.CapabilityDeny,
	}}}
	member := ssoSession(t, "sub-member", "member@corp.example", oidc.RoleUser)
	for _, tc := range []struct {
		name, path, body string
		admin            bool
		want             int
	}{
		{"an unknown provider", "nope", `{"value":"sk-ant-member-own-key-0001"}`, false, http.StatusNotFound},
		{"a provider for an agent the person is denied", "openai", `{"value":"sk-member-own-key-0001"}`, false, http.StatusNotFound},
		{"a sign-in provider", "bedrock-prod", `{"value":"sk-member-own-key-0001"}`, false, http.StatusUnprocessableEntity},
		{"an empty value", "anthropic", `{"value":"   "}`, false, http.StatusBadRequest},
		{"a value too short to mask", "anthropic", `{"value":"short"}`, false, http.StatusBadRequest},
		{"the admin token under OIDC, which is not a person", "anthropic", `{"value":"sk-ant-admin-token-key-01"}`, true, http.StatusUnprocessableEntity},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := modelProvidersStatusSrv(t, site, cs)
			mem := srv.cfg.Secrets.(*memSecrets)
			path := "/api/v1/model-providers/" + tc.path + "/credential"
			var w *httptest.ResponseRecorder
			if tc.admin {
				w = do(t, srv, http.MethodPut, path, adminToken, tc.body)
			} else {
				w = doSSO(t, srv, http.MethodPut, path, member, tc.body)
			}
			if w.Code != tc.want {
				t.Fatalf("PUT = %d, want %d; body=%s", w.Code, tc.want, w.Body.String())
			}
			if len(mem.m) != 0 || len(mem.owned) != 0 {
				t.Errorf("a refused PUT wrote %v / %v", mem.m, mem.owned)
			}
		})
	}

	t.Run("no provider block: the door does not answer", func(t *testing.T) {
		srv := modelProvidersStatusSrv(t, types.SiteConfig{}, &capStore{})
		if w := doSSO(t, srv, http.MethodPut, "/api/v1/model-providers/anthropic/credential", member,
			`{"value":"sk-ant-member-own-key-0001"}`); w.Code != http.StatusNotFound {
			t.Fatalf("PUT = %d, want 404", w.Code)
		}
	})
}

// TestProviderCredentialAvailableTo: the key door stores nothing for a person
// the provider's "Available to" list does not admit — the launch door's own
// capModelProvider check, its audited refusal, and its tiers (a security admin
// is bounded, a super admin exempt). The refusal answers exactly as an unknown
// id does (D-6, #1018). A resolver error refuses too.
func TestProviderCredentialAvailableTo(t *testing.T) {
	site := credentialSite(keyProvider("anthropic", "claude-code"))
	const path, body = "/api/v1/model-providers/anthropic/credential", `{"value":"sk-ant-member-own-key-0001"}`
	restricted := func() *capStore {
		return &capStore{
			restricted: restrictedOne(capModelProvider, "anthropic"),
			grants: []types.CapabilityGrant{{SubjectType: types.CapabilitySubjectUser, Subject: "sub-listed",
				Capability: capModelProvider, Value: "anthropic", Effect: types.CapabilityAllow}},
		}
	}
	for _, tc := range []struct {
		name, sub, email, role string
		want                   int
	}{
		{"listed: stored", "sub-listed", "listed@corp.example", oidc.RoleUser, http.StatusNoContent},
		{"unlisted: refused", "sub-member", "member@corp.example", oidc.RoleUser, http.StatusNotFound},
		{"an unlisted security admin is bounded like the launch door", "sub-sec", "sec@corp.example", oidc.RoleSecurityAdmin, http.StatusNotFound},
		{"a super admin is exempt", "sub-admin", "admin@corp.example", oidc.RoleAdmin, http.StatusNoContent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := modelProvidersStatusSrv(t, site, restricted())
			mem := srv.cfg.Secrets.(*memSecrets)
			w := doSSO(t, srv, http.MethodPut, path, ssoSession(t, tc.sub, tc.email, tc.role), body)
			if w.Code != tc.want {
				t.Fatalf("PUT = %d, want %d; body=%s", w.Code, tc.want, w.Body.String())
			}
			stored := len(mem.owned) != 0 || len(mem.m) != 0
			if tc.want == http.StatusNoContent {
				if !stored {
					t.Fatal("an admitted PUT stored nothing")
				}
				return
			}
			if stored {
				t.Fatalf("a refused PUT wrote %v / %v", mem.m, mem.owned)
			}
			unknown := doSSO(t, modelProvidersStatusSrv(t, credentialSite(openAIProvider()), restricted()), http.MethodPut, path,
				ssoSession(t, tc.sub, tc.email, tc.role), body)
			if unknown.Code != w.Code || unknown.Body.String() != w.Body.String() {
				t.Errorf("refused = %d %s, want an unknown id's %d %s", w.Code, w.Body.String(), unknown.Code, unknown.Body.String())
			}
			if reasons := auditReasons(t, srv, "authz.denied"); !slices.Equal(reasons, []string{"capability_model_provider"}) {
				t.Errorf("authz.denied reasons = %v, want [capability_model_provider]", reasons)
			}
		})
	}

	// DELETE (#1018 F1): a caller holding no key is answered on availability as
	// PUT is, so DELETE is no existence or kind oracle; one whose grant was
	// withdrawn after storing a key can still remove it.
	t.Run("DELETE: a restricted provider the caller holds nothing for reads as absent", func(t *testing.T) {
		both := credentialSite(keyProvider("anthropic", "claude-code"), subProvider("claude"))
		cs := func() *capStore {
			c := restricted()
			c.restricted[capModelProvider]["claude"] = true
			return c
		}
		member := ssoSession(t, "sub-member", "member@corp.example", oidc.RoleUser)
		for _, id := range []string{"anthropic", "claude"} {
			del := "/api/v1/model-providers/" + id + "/credential"
			srv := modelProvidersStatusSrv(t, both, cs())
			w := doSSO(t, srv, http.MethodDelete, del, member, "")
			unknown := doSSO(t, modelProvidersStatusSrv(t, credentialSite(openAIProvider()), cs()), http.MethodDelete, del, member, "")
			if w.Code != http.StatusNotFound || unknown.Code != w.Code || unknown.Body.String() != w.Body.String() {
				t.Errorf("DELETE %s = %d %s, want an unknown id's 404 %s", id, w.Code, w.Body.String(), unknown.Body.String())
			}
			if reasons := auditReasons(t, srv, "authz.denied"); !slices.Equal(reasons, []string{"capability_model_provider"}) {
				t.Errorf("DELETE %s authz.denied reasons = %v, want [capability_model_provider]", id, reasons)
			}
		}
	})

	t.Run("DELETE: a withdrawn grant never strands a stored key", func(t *testing.T) {
		c := restricted()
		srv := modelProvidersStatusSrv(t, site, c)
		mem := srv.cfg.Secrets.(*memSecrets)
		listed := ssoSession(t, "sub-listed", "listed@corp.example", oidc.RoleUser)
		if w := doSSO(t, srv, http.MethodPut, path, listed, body); w.Code != http.StatusNoContent {
			t.Fatalf("PUT = %d %s", w.Code, w.Body.String())
		}
		c.grants = nil // the grant is withdrawn; the key is still stored
		if w := doSSO(t, srv, http.MethodDelete, path, listed, ""); w.Code != http.StatusNoContent {
			t.Fatalf("DELETE with a stored key = %d %s, want 204", w.Code, w.Body.String())
		}
		for owner, rows := range mem.owned {
			if len(rows) != 0 {
				t.Errorf("%s still holds %v after the DELETE", owner, slices.Collect(maps.Keys(rows)))
			}
		}
		if w := doSSO(t, srv, http.MethodDelete, path, listed, ""); w.Code != http.StatusNotFound {
			t.Errorf("DELETE again, holding nothing = %d %s, want the 404 twin", w.Code, w.Body.String())
		}
	})

	t.Run("a resolver error refuses and stores nothing, even for the listed person", func(t *testing.T) {
		cs := restricted()
		cs.restrictErr = errors.New("pg down")
		srv := modelProvidersStatusSrv(t, site, cs)
		mem := srv.cfg.Secrets.(*memSecrets)
		w := doSSO(t, srv, http.MethodPut, path, ssoSession(t, "sub-listed", "listed@corp.example", oidc.RoleUser), body)
		if w.Code < 400 || len(mem.owned) != 0 || len(mem.m) != 0 {
			t.Fatalf("PUT = %d, stored %v / %v; want a refusal and nothing stored", w.Code, mem.m, mem.owned)
		}
	})
}

// TestOwnSecretNeverFallsBackToOperator: the strict read answers absent where
// Store.For(owner).Get would serve the operator's row of the same name.
func TestOwnSecretNeverFallsBackToOperator(t *testing.T) {
	srv, _ := newSiteConfigHarness(t, &fakeSiteConfigStore{})
	mem := &memSecrets{m: map[string][]byte{"shared-name": []byte("operator-value")}}
	srv.cfg.Secrets = mem
	ctx := context.Background()
	if _, found, err := srv.ownSecret(ctx, "alice", "shared-name"); found || err != nil {
		t.Fatalf("alice with no row of her own read (%v, %v), want absent", found, err)
	}
	if _, found, _ := srv.ownSecret(ctx, "", "shared-name"); found {
		t.Fatal("an empty owner read the operator's row")
	}
	_ = mem.For("alice").Put(ctx, "shared-name", []byte("alice-value"))
	if raw, found, err := srv.ownSecret(ctx, "alice", "shared-name"); !found || err != nil || string(raw) != "alice-value" {
		t.Fatalf("alice's own read = (%q, %v, %v), want alice-value", raw, found, err)
	}
	srv.cfg.Secrets = wedgedSecrets{err: errors.New("store down")}
	if _, found, err := srv.ownSecret(ctx, "alice", "shared-name"); found || err == nil {
		t.Fatalf("a wedged store read (%v, %v), want the error, never absent", found, err)
	}
}

// TestProviderSecretNamesReserved is the reserved-name split: every name at the
// generic secrets API and the broker; the sign-in captures at every sink too;
// a key still resolvable at the injection sink.
func TestProviderSecretNamesReserved(t *testing.T) {
	const uid = "0b6f2c9e-5d7a-4c1b-9a3e-2f8d6b4a1c70"
	for _, part := range []string{providerKeyPart, providerOAuthPart, providerSSOPart, providerEntraPart} {
		name := providerSecretName(uid, part)
		if !secretsAPIReserved(name) {
			t.Errorf("%s is writable through the generic secrets API", name)
		}
		if !broker.ReservedSecretName(name) {
			t.Errorf("%s is mintable as a git_pat/ssh_key value", name)
		}
		if got, want := sinkReservedSecret(name), part != providerKeyPart; got != want {
			t.Errorf("sinkReservedSecret(%s) = %v, want %v", name, got, want)
		}
	}
	srv, _ := newSiteConfigHarness(t, &fakeSiteConfigStore{})
	srv.cfg.Secrets = &memSecrets{m: map[string][]byte{}}
	srv.router = srv.routes()
	w := do(t, srv, http.MethodPut, "/api/v1/secrets/"+providerSecretName(uid, providerKeyPart), adminToken, `{"value":"sk-ant-planted-operator-key"}`)
	if w.Code != http.StatusForbidden {
		t.Fatalf("operator PUT /secrets/<provider key> = %d, want 403", w.Code)
	}
}

// TestModelProviderWritesPurgeCredentials is rule 8 on both write doors, in
// both directions: an address change, a kind change and a deletion each remove
// every person's credential for that provider and no other's; a save that
// changes none of them removes nothing.
func TestModelProviderWritesPurgeCredentials(t *testing.T) {
	type door struct {
		path, action string
		wrap         func(string) string
	}
	doors := []door{
		{"/api/v1/model-providers", "model_provider.write", func(b string) string { return b }},
		{"/api/v1/site-config", "site_config.write", func(b string) string { return `{"model_providers":` + b + `}` }},
	}
	cases := []struct {
		name  string
		edit  func(*types.ModelProviders)
		purge []int // indexes of stored providers whose credentials must go
	}{
		{"an identical save", func(*types.ModelProviders) {}, nil},
		{"a moved address", func(b *types.ModelProviders) { b.Providers[0].BaseURL = "https://other.corp.example" }, []int{0}},
		{"a moved harness path", func(b *types.ModelProviders) { b.Providers[0].Harnesses[0].Path = "/v2" }, []int{0}},
		{"a renamed provider only", func(b *types.ModelProviders) { b.Providers[0].Name = "Gateway" }, nil},
		{"a kind change", func(b *types.ModelProviders) { b.Providers[1] = openAIProvider(); b.Providers[1].ID = "anthropic" }, []int{1}},
		{"a deletion", func(b *types.ModelProviders) { b.Providers = b.Providers[:1] }, []int{1}},
	}
	for _, d := range doors {
		for _, tc := range cases {
			t.Run(d.action+"/"+tc.name, func(t *testing.T) {
				site := credentialSite(endpointProvider(), keyProvider("anthropic", "claude-code"))
				fake := &fakeSiteConfigStore{cfg: site}
				srv, audit := newSiteConfigHarness(t, fake)
				mem := &memSecrets{m: map[string][]byte{"anthropic-api-key": []byte("operator-key")}}
				srv.cfg.Secrets = mem
				ctx := context.Background()
				var uids []string
				for _, p := range site.ModelProviders.Providers {
					uids = append(uids, p.UID)
					for _, owner := range []string{"alice", "bob"} {
						_ = mem.For(owner).Put(ctx, providerSecretName(p.UID, providerKeyPart), []byte("k"))
					}
					_ = mem.For("alice").Put(ctx, providerSecretName(p.UID, providerSSOPart), []byte("s"))
				}
				body := normalizeModelProviders(providerBlock(endpointProvider(), keyProvider("anthropic", "claude-code")))
				tc.edit(body)
				raw, _ := json.Marshal(body)

				if w := do(t, srv, http.MethodPut, d.path, adminToken, d.wrap(string(raw))); w.Code != http.StatusOK {
					t.Fatalf("PUT = %d; body=%s", w.Code, w.Body.String())
				}
				for i, uid := range uids {
					want := 3
					if slices.Contains(tc.purge, i) {
						want = 0
					}
					if got := providerRows(mem, uid); got != want {
						t.Errorf("provider %d holds %d credentials after the save, want %d", i, got, want)
					}
				}
				if _, ok := mem.m["anthropic-api-key"]; !ok {
					t.Error("the purge reached an unrelated operator secret")
				}
				if got := lastAuditData(t, audit, d.action)["per_user_credentials_invalidated"]; got != float64(3*len(tc.purge)) {
					t.Errorf("per_user_credentials_invalidated = %v, want %d", got, 3*len(tc.purge))
				}
			})
		}
	}

	t.Run("a site-config save that does not name the block purges nothing", func(t *testing.T) {
		site := credentialSite(endpointProvider())
		srv, _ := newSiteConfigHarness(t, &fakeSiteConfigStore{cfg: site})
		mem := &memSecrets{m: map[string][]byte{}}
		srv.cfg.Secrets = mem
		uid := site.ModelProviders.Providers[0].UID
		_ = mem.For("alice").Put(context.Background(), providerSecretName(uid, providerKeyPart), []byte("k"))
		if w := do(t, srv, http.MethodPut, "/api/v1/site-config", adminToken, `{"scm_hosts":["github.com"]}`); w.Code != http.StatusOK {
			t.Fatalf("PUT = %d; body=%s", w.Code, w.Body.String())
		}
		if providerRows(mem, uid) != 1 {
			t.Error("an unrelated site-config save purged a credential")
		}
	})

	t.Run("a purge that fails refuses the write", func(t *testing.T) {
		for _, d := range doors {
			fake := &fakeSiteConfigStore{cfg: credentialSite(endpointProvider())}
			srv, _ := newSiteConfigHarness(t, fake)
			srv.cfg.Secrets = wedgedSecrets{err: errors.New("store down")}
			body := normalizeModelProviders(providerBlock(endpointProvider()))
			body.Providers[0].BaseURL = "https://other.corp.example"
			raw, _ := json.Marshal(body)
			if w := do(t, srv, http.MethodPut, d.path, adminToken, d.wrap(string(raw))); w.Code != http.StatusInternalServerError {
				t.Errorf("%s: PUT = %d, want 500", d.path, w.Code)
			} else if !strings.Contains(w.Body.String(), "Save it again to finish removing them") || !strings.Contains(w.Body.String(), "the change was not saved") {
				// #2127: the failure says nothing was saved and that saving again finishes the purge.
				t.Errorf("%s: body %s does not tell the person to save again", d.path, w.Body.String())
			}
			if fake.putSeen != nil {
				t.Errorf("%s: the block was saved although its credentials were not purged", d.path)
			}
		}
	})
}

// TestModelProviderPurgeForgetsMaskedSignIns (#1001): a purge lets go of the
// process-wide mask copies of every holder's credential for the purged
// provider, as erasing any credential does. A captured AWS sign-in's refresh
// token and client secret carry no expiry of their own, so without that they
// stayed masked until the daemon restarted; now they leave the global set one
// sweep grace after the purge. Another provider's are kept.
func TestModelProviderPurgeForgetsMaskedSignIns(t *testing.T) {
	site := credentialSite(ssoProvider(), keyProvider("anthropic", "claude-code"))
	srv, _ := newSiteConfigHarness(t, &fakeSiteConfigStore{cfg: site})
	mem := &memSecrets{m: map[string][]byte{}}
	srv.cfg.Secrets = mem
	reg := secretmask.NewRegistry()
	srv.cfg.MaskRegistry = reg
	now := time.Now().UTC()
	srv.cfg.Now = func() time.Time { return now }
	ctx := context.Background()
	sso := providerSecretName(site.ModelProviders.Providers[0].UID, providerSSOPart)
	key := providerSecretName(site.ModelProviders.Providers[1].UID, providerKeyPart)
	var purged []string
	for _, owner := range []string{"alice", "bob"} {
		if err := mem.For(owner).Put(ctx, sso, []byte("{}")); err != nil {
			t.Fatal(err)
		}
		values := []string{owner + "-sso-access-token-0001", owner + "-sso-refresh-token-0001", owner + "-sso-client-secret-0001"}
		reg.MergeGlobalUntil(0, owner, sso, now.Add(time.Hour), []byte(values[0]), []byte(values[1]), []byte(values[2]))
		purged = append(purged, values...)
	}
	if err := mem.For("alice").Put(ctx, key, []byte("sk-ant-alice-kept-0001")); err != nil {
		t.Fatal(err)
	}
	reg.AddGlobal(0, "alice", key, now, []byte("sk-ant-alice-kept-0001"))

	raw, _ := json.Marshal(normalizeModelProviders(providerBlock(keyProvider("anthropic", "claude-code"))))
	if w := do(t, srv, http.MethodPut, "/api/v1/model-providers", adminToken, string(raw)); w.Code != http.StatusOK {
		t.Fatalf("PUT = %d; body=%s", w.Code, w.Body.String())
	}
	now = now.Add(time.Hour + RunSecretGrace + time.Minute)
	srv.SweepRunSecrets(ctx)
	for _, v := range purged {
		if masksValue(reg, v) {
			t.Errorf("%s is still masked process-wide after its provider was purged", v)
		}
	}
	if !masksValue(reg, "sk-ant-alice-kept-0001") {
		t.Error("a purge let go of another provider's credential")
	}
}

// A person's disconnect deletes their sign-in under the site-config lock and then asks the authority to revoke
// the refresh token with no lock held: another site-config write completes while the authority holds the
// request, and the disconnect answers 204 once it lets go.
func TestDeleteProviderCredential_RevocationRunsWithoutTheSiteConfigLock(t *testing.T) {
	f := newOIDCFlow(t, types.OIDCBindingNone)
	f.capture(t, oidcPersonSub)
	blob, found := f.stored(t, oidcPersonSub)
	if !found || blob.RefreshToken == "" {
		t.Fatal("setup: no stored sign-in")
	}

	pause, reached, release := oidcPauseFirst("/revoke")
	var revoked atomic.Value
	gate := func(r *http.Request) {
		if r.URL.Path == "/revoke" {
			_ = r.ParseForm()
			revoked.Store(r.PostForm.Get("token"))
		}
		pause(r)
	}
	f.gate.Store(&gate)

	r := httptest.NewRequest(http.MethodDelete, "/model-providers/"+f.row.ID+"/credential", nil)
	r = r.WithContext(withOIDCHuman(r.Context(), oidcPersonSub))
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		f.mux.ServeHTTP(w, r)
		done <- w
	}()
	oidcWait(t, reached, "the disconnect to reach the authority's revocation endpoint")

	_, unlock, free := f.srv.tryLock(context.Background(), db.SiteConfigLockClass)
	if !free {
		t.Fatal("the site-config lock is held while the authority holds the revocation request")
	}
	unlock()
	if _, found := f.stored(t, oidcPersonSub); found {
		t.Error("the sign-in is still stored while the revocation is in flight")
	}

	close(release)
	select {
	case w := <-done:
		if w.Code != http.StatusNoContent {
			t.Fatalf("DELETE = %d %s, want 204", w.Code, w.Body.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the disconnect never answered")
	}
	if got, _ := revoked.Load().(string); got != blob.RefreshToken {
		t.Errorf("the authority was asked to revoke %q, want the stored refresh token", got)
	}
}
