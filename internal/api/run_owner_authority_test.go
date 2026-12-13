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
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const ownerEmail = "owner@corp.example"

// newOwnerFixture is newReviveFixture's lost run with SSO mounted, launched
// with an agent, one workspace, and one repo on the github provider row
// capProviderSite configures. It returns the workspace id.
func newOwnerFixture(t *testing.T) (*reviveFixture, uuid.UUID) {
	t.Helper()
	f := newReviveFixture(t)
	f.srv.cfg.OIDC = &oidc.Authenticator{}
	f.srv.router = f.srv.routes()
	ws := uuid.New()
	f.st.run.WorkspaceIDs = []uuid.UUID{ws}
	f.st.site = capProviderSite()
	f.editConfig(t, func(c *proxy.Config) {
		c.Policy.WorkspaceRepos = []types.WorkspaceRepo{{Repo: capProviderRepo, Target: "/home/agent/work/app"}}
	})
	return f, ws
}

func (f *reviveFixture) editConfig(t *testing.T, edit func(*proxy.Config)) {
	t.Helper()
	c, err := proxy.LoadConfigBytes(f.rs.cfg)
	if err != nil {
		t.Fatalf("fixture config: %v", err)
	}
	edit(c)
	if f.rs.cfg, err = json.Marshal(c); err != nil {
		t.Fatal(err)
	}
}

// reviveAs POSTs the revive as the run's owner (a member session) or, with a
// nil cookie, as the admin token.
func (f *reviveFixture) reviveAs(t *testing.T, owner bool) (int, string) {
	t.Helper()
	path := "/api/v1/runs/" + f.run.ID.String() + "/revive"
	if !owner {
		w := do(t, f.srv, http.MethodPost, path, adminToken, "")
		return w.Code, w.Body.String()
	}
	w := doSSO(t, f.srv, http.MethodPost, path, ssoSession(t, f.run.CreatedBy, ownerEmail, oidc.RoleUser), "")
	return w.Code, w.Body.String()
}

// assertReviveRefused: the refusal left the run lost with its proxy stopped,
// and is audited as run.revive denied with reason.
func (f *reviveFixture) assertReviveRefused(t *testing.T, reason string) {
	t.Helper()
	if len(f.rr.replaced) != 0 {
		t.Error("a refused revive replaced the proxy")
	}
	if lostAt, _ := f.st.lost(); lostAt == nil {
		t.Error("a refused revive cleared the lost mark")
	}
	var reasons []string
	for _, ev := range f.audit.eventsFor(f.run.ID, "run.revive") {
		if ev.Outcome == "denied" {
			reasons = append(reasons, leaseAuditData(t, ev)["reason"].(string))
		}
	}
	if !slices.Equal(reasons, []string{reason}) {
		t.Errorf("run.revive denied reasons = %v, want [%s]", reasons, reason)
	}
}

// TestRevive_RechecksOwnerGrants: for each launch door the run can be read
// back for, revoking the owner's grant (a deny row on their email, the allow
// withdrawn from an enforced kind, or the value made available to another
// user type only) refuses the revive, naming the kind, whether the owner or an
// admin asks. With the grant in place, or the value available to the owner's
// stamped type, both revive.
func TestRevive_RechecksOwnerGrants(t *testing.T) {
	policyID := uuid.New()
	for _, door := range []struct{ kind, value, named string }{
		{capAgent, "claude-code", "claude-code"},
		{capWorkspace, "", ""}, // the fixture's workspace id
		{capWorkspaceProvider, capProviderRowID, "this deployment's github provider"},
		{capModelProvider, "private-provider", "private-provider"},
		{capPolicy, policyID.String(), policyID.String()},
	} {
		for _, caller := range []struct {
			name  string
			owner bool
		}{{"owner", true}, {"admin", false}} {
			for _, rev := range []struct {
				name     string
				revoked  bool
				restrict bool // "Available to" restricts the value
				caps     func(sub, value string) []types.CapabilityGrant
			}{
				{"deny row on the owner's email", true, false, func(_, v string) []types.CapabilityGrant {
					return []types.CapabilityGrant{grant(types.CapabilitySubjectUser, ownerEmail, door.kind, v, types.CapabilityDeny)}
				}},
				{"allow withdrawn", true, false, func(string, string) []types.CapabilityGrant { return nil }},
				{"still granted", false, false, func(sub, v string) []types.CapabilityGrant {
					return []types.CapabilityGrant{grant(types.CapabilitySubjectUser, sub, door.kind, v, types.CapabilityAllow)}
				}},
				{"available to another type only", true, true, func(_, v string) []types.CapabilityGrant {
					return []types.CapabilityGrant{grant(types.CapabilitySubjectUserType, "contractor", door.kind, v, types.CapabilityAllow)}
				}},
				{"available to the owner's type", false, true, func(_, v string) []types.CapabilityGrant {
					return []types.CapabilityGrant{grant(types.CapabilitySubjectUserType, types.UserTypeStandard, door.kind, v, types.CapabilityAllow)}
				}},
			} {
				t.Run(door.kind+"/"+caller.name+"/"+rev.name, func(t *testing.T) {
					f, ws := newOwnerFixture(t)
					value, named := door.value, door.named
					switch door.kind {
					case capWorkspace:
						value, named = ws.String(), ws.String()
					case capModelProvider:
						f.st.run.ModelProviderID = value
						f.st.site.ModelProviders = providerBlock(keyProvider(value, "claude-code")) // the provider itself still exists
					case capPolicy:
						f.st.run.PolicyID = &policyID
					}
					f.st.caps = rev.caps(f.run.CreatedBy, value)
					f.st.enf = map[string]bool{door.kind: true}
					if rev.restrict {
						// The owner's session resolves as the built-in type; an
						// admin's revive reads the same type off the stamp.
						f.st.run.UserType = types.UserTypeStandard
						f.st.restricted = map[string]map[string]bool{door.kind: {value: true}}
					}
					code, body := f.reviveAs(t, caller.owner)
					if !rev.revoked {
						if code != http.StatusOK {
							t.Fatalf("revive with the grant in place = %d %s, want 200", code, body)
						}
						return
					}
					want := "the " + door.kind + " capability for " + named
					if code != http.StatusForbidden || !strings.Contains(body, want) {
						t.Fatalf("revive = %d %s; want 403 naming %q", code, body, want)
					}
					if strings.Contains(body, "https://github.com/acme") || (door.kind == capWorkspaceProvider && strings.Contains(body, capProviderRowID)) {
						t.Errorf("refusal %s discloses the provider row", body)
					}
					f.assertReviveRefused(t, "capability_"+door.kind)
				})
			}
		}
	}
}

// TestRevive_FailsClosedOnGrantsStoreError: capAllowedForSub must refuse a
// revive when the capability-grants store cannot be read, never treat the
// error as an implicit allow — an outage must not silently grant a
// capability the owner may since have lost.
func TestRevive_FailsClosedOnGrantsStoreError(t *testing.T) {
	f := newReviveFixture(t)
	f.st.grantsErr = errors.New("grants store: connection reset")
	code, body := f.reviveAs(t, false) // a non-owner admin
	if code != http.StatusServiceUnavailable {
		t.Fatalf("revive with the grants store erroring = %d %s, want 503", code, body)
	}
	f.assertReviveRefused(t, reasonReviveOwnerAuthorityUnreadable)
}

// membersUnreadableStore is poolReviveStore whose pool membership cannot be read.
type membersUnreadableStore struct{ *poolReviveStore }

func (membersUnreadableStore) ListRunnerPoolMembers(context.Context, uuid.UUID) ([]types.RunnerPoolMember, error) {
	return nil, errors.New("members unreadable")
}

// TestRevive_AnUnreadableRunnerPoolMembershipIsAuditedOnce: a revive whose runner pool membership cannot be read
// answers 503 owner_unverifiable and writes exactly one run.revive denied row naming that reason.
func TestRevive_AnUnreadableRunnerPoolMembershipIsAuditedOnce(t *testing.T) {
	const rid = "laptop-farm"
	f, _ := newOwnerFixture(t)
	f.reviveInPool(&store.RunnerPoolCatalogueRow{Pool: types.RunnerPool{Name: "Mine", Scope: types.RunnerPoolUser, Owner: f.run.CreatedBy}}, rid,
		map[string]types.RemoteRunner{rid: {ID: rid, PeoplePools: types.PeoplePoolsEveryone}})
	f.srv.cfg.Store = membersUnreadableStore{f.srv.cfg.Store.(*poolReviveStore)}
	if code, body := f.reviveAs(t, false); code != http.StatusServiceUnavailable {
		t.Fatalf("revive = %d %s, want 503", code, body)
	}
	f.assertReviveRefused(t, reasonOwnerUnverifiable)
}

// TestRevive_AnAdminCannotRuleOutTheOwnersGroups: an admin's revive knows the
// owner by sub alone, so a group deny covering the run's agent refuses it
// even though no row names the owner.
func TestRevive_AnAdminCannotRuleOutTheOwnersGroups(t *testing.T) {
	f, _ := newOwnerFixture(t)
	f.st.caps = []types.CapabilityGrant{grant(types.CapabilitySubjectGroup, "contractors", capAgent, "claude-code", types.CapabilityDeny)}
	if code, body := f.reviveAs(t, false); code != http.StatusForbidden {
		t.Fatalf("revive = %d %s, want 403", code, body)
	}
	f.assertReviveRefused(t, "capability_"+capAgent)
}

// TestRevive_HonoursAvailableTo (#903 x #893): a value restricted by
// "Available to" counts as enforced, and only an allow naming it lets the owner
// in; a wildcard allow names nobody. An admin's revive, which knows the owner
// by sub alone, must answer as the owner's own revive does.
func TestRevive_HonoursAvailableTo(t *testing.T) {
	for _, tc := range []struct {
		name     string
		enforced bool
		caps     func(sub string) []types.CapabilityGrant
		want     int
	}{
		{"restricted, switch off, no allow", false, func(string) []types.CapabilityGrant { return nil }, http.StatusForbidden},
		{"restricted, wildcard allow for all", true, func(string) []types.CapabilityGrant {
			return []types.CapabilityGrant{grant(types.CapabilitySubjectAll, "", capAgent, capWildcard, types.CapabilityAllow)}
		}, http.StatusForbidden},
		{"restricted, allow naming the value for the owner", true, func(sub string) []types.CapabilityGrant {
			return []types.CapabilityGrant{grant(types.CapabilitySubjectUser, sub, capAgent, "claude-code", types.CapabilityAllow)}
		}, http.StatusOK},
	} {
		for _, owner := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/owner=%v", tc.name, owner), func(t *testing.T) {
				f, _ := newOwnerFixture(t)
				f.st.caps = tc.caps(f.run.CreatedBy)
				f.st.enf = map[string]bool{capAgent: tc.enforced}
				f.st.restricted = map[string]map[string]bool{capAgent: {"claude-code": true}}
				if code, body := f.reviveAs(t, owner); code != tc.want {
					t.Fatalf("revive = %d %s, want %d", code, body, tc.want)
				}
				if tc.want == http.StatusForbidden {
					f.assertReviveRefused(t, "capability_"+capAgent)
				}
			})
		}
	}
}

// ownerUserTypes are the user types the #1019 fixtures' GetUserType finds;
// unreadableUserType is one it cannot read.
var ownerUserTypes = []string{"contractor", "partner"}

const unreadableUserType = "unreadable"

func getOwnerUserType(id string) (types.UserType, error) {
	if id == unreadableUserType {
		return types.UserType{}, errors.New("user types store: connection reset")
	}
	if slices.Contains(ownerUserTypes, id) {
		return types.UserType{ID: id}, nil
	}
	return types.UserType{}, store.ErrNotFound
}

// userTypeReviveStore and userTypeLeaseStore are the revive and end-wait
// fixtures' stores with ownerUserTypes.
type userTypeReviveStore struct{ *reviveStore }

func (userTypeReviveStore) GetUserType(_ context.Context, id string) (types.UserType, error) {
	return getOwnerUserType(id)
}

type userTypeLeaseStore struct{ *leaseStore }

func (userTypeLeaseStore) GetUserType(_ context.Context, id string) (types.UserType, error) {
	return getOwnerUserType(id)
}

// TestReviveRestartExtend_AnAdminCountsTheOwnersStampedUserType (#1019): an admin's
// revive, restart with current limits or extension knows the owner by sub and
// by the user type stamped on the run, so an allow row for that type lets the
// owner's restricted value in. Another type, a stamp naming a type deleted
// since, or no stamp (a pre-0080 run, which is not the built-in type) is
// refused, and a type store that cannot answer refuses as unanswerable.
func TestReviveRestartExtend_AnAdminCountsTheOwnersStampedUserType(t *testing.T) {
	otherAdmin := ssoSession(t, "sub-other-admin", "admin@corp.example", oidc.RoleAdmin)
	for _, tc := range []struct {
		name, stamp string
		want        int // revive and extend; a restart's result is ok only at 200
	}{
		{"owner stamped the allowed type", "contractor", http.StatusOK},
		{"owner stamped another type", "partner", http.StatusForbidden},
		{"stamped type deleted", "contractor-old", http.StatusForbidden},
		{"no stamp", "", http.StatusForbidden},
		{"type store unreadable", unreadableUserType, http.StatusServiceUnavailable},
	} {
		want := tc.want
		// arrange restricts the agent to user type allow rows: the allowed
		// type's, plus the stamped type's own where only its lookup should
		// refuse (deleted, unreadable), or the built-in type's for no stamp.
		arrange := func(st *leaseStore) {
			st.run.UserType = tc.stamp
			st.caps = []types.CapabilityGrant{grant(types.CapabilitySubjectUserType, "contractor", capAgent, "claude-code", types.CapabilityAllow)}
			extra := tc.stamp
			if extra == "" {
				extra = types.UserTypeStandard
			}
			if extra != "contractor" && extra != "partner" {
				st.caps = append(st.caps, grant(types.CapabilitySubjectUserType, extra, capAgent, "claude-code", types.CapabilityAllow))
			}
			st.enf = map[string]bool{capAgent: true}
			st.restricted = map[string]map[string]bool{capAgent: {"claude-code": true}}
		}
		t.Run("revive/"+tc.name, func(t *testing.T) {
			f, _ := newOwnerFixture(t)
			f.srv.cfg.Store = userTypeReviveStore{f.rs}
			arrange(f.st)
			code, body := f.reviveAs(t, false)
			if code != want {
				t.Fatalf("admin revive = %d %s, want %d", code, body, want)
			}
			switch want {
			case http.StatusForbidden:
				f.assertReviveRefused(t, "capability_"+capAgent)
			case http.StatusServiceUnavailable:
				if !strings.Contains(body, "re-check the run owner's authority") || strings.Contains(body, "resolve user type") || len(f.rr.replaced) != 0 {
					t.Errorf("revive = %s, replaced %d; want the fixed message, no driver text and the proxy kept", body, len(f.rr.replaced))
				}
			}
		})
		t.Run("restart/"+tc.name, func(t *testing.T) {
			f, _ := newOwnerFixture(t)
			f.srv.cfg.Store = userTypeReviveStore{f.rs}
			arrange(f.st)
			f.st.run.LostAt, f.st.run.LostReason = nil, ""
			w := doSSO(t, f.srv, http.MethodPost, "/api/v1/admin/runs/restart", otherAdmin, `{"run_ids":["`+f.run.ID.String()+`"]}`)
			var out struct {
				Results []adminRestartResult `json:"results"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != http.StatusOK || len(out.Results) != 1 {
				t.Fatalf("restart = %d %s (%v), want 200 with one result", w.Code, w.Body.String(), err)
			}
			wantErr := map[int]string{http.StatusForbidden: "the agent capability for claude-code", http.StatusServiceUnavailable: "re-check the run owner's authority"}[want]
			if r := out.Results[0]; r.OK != (want == http.StatusOK) || !strings.Contains(r.Error, wantErr) {
				t.Fatalf("result = %+v; want ok=%v, error naming %q", r, want == http.StatusOK, wantErr)
			}
		})
		t.Run("extend/"+tc.name, func(t *testing.T) {
			f := newEndWaitFixture(t, types.RunLimits{MaxEndAheadSec: 30 * 86400})
			f.srv.cfg.Store = userTypeLeaseStore{f.st}
			arrange(f.st)
			if code, _ := f.patch(t, otherAdmin, endsAtBody(f.now.Add(7*24*time.Hour))); code != want {
				t.Fatalf("admin extend = %d, want %d", code, want)
			}
		})
	}
}

// modelCredFixture is newOwnerFixture whose surviving artifactory.corp.example
// injection is an api_key grant on artifactory-token, held by an enabled
// integration and present in the operator's namespace.
func newModelCredFixture(t *testing.T) (*reviveFixture, *memSecrets) {
	t.Helper()
	f, _ := newOwnerFixture(t)
	c, err := proxy.LoadConfigBytes(f.rs.cfg)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(c.Injection, func(in proxy.InjectionConfig) bool { return in.Host == "artifactory.corp.example" })
	f.st.credGrants = []types.CredentialGrant{{ID: c.Injection[i].GrantID, RunID: f.run.ID,
		Spec: apiKeyGrantSpec("artifactory.corp.example", "artifactory-token")}}
	f.st.site.Integrations = []types.Integration{{ID: "artifactory", Name: "Artifactory", Kind: types.IntegrationKindGitHost,
		Secrets: []types.IntegrationSecret{{Role: "api_key", SecretName: "artifactory-token"}}}}
	sec := &memSecrets{m: map[string][]byte{"artifactory-token": []byte("art-test")}}
	f.srv.cfg.Secrets = sec
	return f, sec
}

// TestRevive_RefusesChangedOrDeletedProvider: the api_key credential the
// revived proxy would inject is re-checked up front. (One on a model host is
// stripped before this check unless the run's provider authored it:
// TestPG_ReviveStripsAModelCredentialNoProviderAuthored.) Its secret erased from every
// namespace the injection sink reads, or the integration holding it disabled,
// refuses the revive naming the host, instead of a proxy whose first model
// call fails. Either namespace the sink reads (the owner's, then the
// operator's) is enough, and an integration deleted with its secret kept is
// not detectable here: the run row does not name its integration.
func TestRevive_RefusesChangedOrDeletedProvider(t *testing.T) {
	for _, tc := range []struct {
		name    string
		arrange func(*reviveFixture, *memSecrets)
		reason  string
	}{
		{"unchanged", func(*reviveFixture, *memSecrets) {}, ""},
		{"credential erased", func(_ *reviveFixture, sec *memSecrets) { delete(sec.m, "artifactory-token") }, "model_credential_erased"},
		{"integration disabled", func(f *reviveFixture, _ *memSecrets) { f.st.site.Integrations[0].Disabled = true }, "model_provider_disabled"},
		{"integration deleted, secret kept", func(f *reviveFixture, _ *memSecrets) { f.st.site.Integrations = nil }, ""},
		{"the owner's own key kept, the operator's erased", func(f *reviveFixture, sec *memSecrets) {
			if err := sec.For(f.run.CreatedBy).Put(context.Background(), "artifactory-token", []byte("art-own")); err != nil {
				t.Fatal(err)
			}
			delete(sec.m, "artifactory-token")
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, sec := newModelCredFixture(t)
			tc.arrange(f, sec)
			code, body := f.reviveAs(t, true)
			if tc.reason == "" {
				if code != http.StatusOK {
					t.Fatalf("revive = %d %s, want 200", code, body)
				}
				return
			}
			if code != http.StatusConflict || !strings.Contains(body, "artifactory.corp.example") {
				t.Fatalf("revive = %d %s; want 409 naming the host", code, body)
			}
			f.assertReviveRefused(t, tc.reason)
		})
	}
}

// TestReviveRestartExtend_RefuseAGoneOrDisabledModelProvider (#1081): a run
// carrying a credential its model provider authored is refused up front when
// that provider was deleted since launch (or deleted and re-created under the
// same id, a new UID) or turned off, by a revive, an admin restart and an
// extension alike, instead of a proxy whose first model call the injection
// sink refuses. With the provider as it was, all three go ahead. A run
// dispatched before 0.8.2 carries no provider-authored grant (its legacy key is
// stripped on revive), yet its deleted or turned-off provider still refuses it
// up front.
func TestReviveRestartExtend_RefuseAGoneOrDisabledModelProvider(t *testing.T) {
	const uid = "0b6f2c9e-5d7a-4c1b-9a3e-2f8d6b4a1c70"
	provider := func(edit func(*types.ModelProvider)) []types.ModelProvider {
		p := keyProvider("anthropic", "claude-code")
		p.UID = uid
		edit(&p)
		return []types.ModelProvider{p}
	}
	for _, tc := range []struct {
		name      string
		providers []types.ModelProvider
		legacy    bool // the grant was authored before 0.8.2: no snapshot, the operator's key
		reason    string
	}{
		{"present and on", provider(func(*types.ModelProvider) {}), false, ""},
		{"deleted", nil, false, "model_provider_gone"},
		{"re-created under the same id", provider(func(p *types.ModelProvider) { p.UID = "5d0c1f7a-2b9e-4e3d-8a6c-1f4b7e9d2c30" }), false, "model_provider_gone"},
		{"turned off", provider(func(p *types.ModelProvider) { p.Disabled = true }), false, "model_provider_disabled"},
		{"pre-0.8.2 run, present", provider(func(*types.ModelProvider) {}), true, ""},
		{"pre-0.8.2 run, deleted", nil, true, "model_provider_gone"},
		{"pre-0.8.2 run, turned off", provider(func(p *types.ModelProvider) { p.Disabled = true }), true, "model_provider_disabled"},
	} {
		arrange := func(st *leaseStore) {
			st.run.ModelProviderID = "anthropic"
			st.site.ModelProviders = &types.ModelProviders{Providers: tc.providers}
			scope := map[string]any{"host": "api.anthropic.com", "secret_name": providerSecretName(uid, providerKeyPart),
				"snapshot": providerGrantSnapshot{ProviderUID: uid, OwnerSubject: st.run.CreatedBy}}
			if tc.legacy {
				scope = map[string]any{"host": "api.anthropic.com", "secret_name": "anthropic-api-key"}
			}
			st.credGrants = []types.CredentialGrant{{ID: uuid.New(), RunID: st.run.ID,
				Spec: types.GrantSpec{Kind: types.GrantAPIKey, Scope: mustJSON(scope)}}}
		}
		// reviveArrange also has the stored proxy config inject that grant, from
		// the owner's own key, as dispatch left it.
		reviveArrange := func(t *testing.T, f *reviveFixture) {
			arrange(f.st)
			f.editConfig(t, func(c *proxy.Config) {
				c.Injection = append(c.Injection, proxy.InjectionConfig{GrantID: f.st.credGrants[0].ID,
					InjectionRule: egress.InjectionRule{Host: "api.anthropic.com", Header: "x-api-key", Format: "%s"}})
			})
			sec := &memSecrets{m: map[string][]byte{}}
			if err := sec.For(f.run.CreatedBy).Put(context.Background(), providerSecretName(uid, providerKeyPart), []byte("sk-ant-own")); err != nil {
				t.Fatal(err)
			}
			f.srv.cfg.Secrets = sec
		}
		t.Run("revive/"+tc.name, func(t *testing.T) {
			f, _ := newOwnerFixture(t)
			reviveArrange(t, f)
			code, body := f.reviveAs(t, true)
			if tc.reason == "" {
				if code != http.StatusOK {
					t.Fatalf("revive = %d %s, want 200", code, body)
				}
				return
			}
			if code != http.StatusConflict || !strings.Contains(body, tc.reason) {
				t.Fatalf("revive = %d %s; want 409 %s", code, body, tc.reason)
			}
			f.assertReviveRefused(t, tc.reason)
			if drops := f.audit.eventsFor(f.run.ID, "run.injection.drop"); len(drops) != 0 {
				t.Errorf("a refused revive audited %d injection drops, want none", len(drops))
			}
		})
		t.Run("restart/"+tc.name, func(t *testing.T) {
			f, _ := newOwnerFixture(t)
			reviveArrange(t, f)
			f.st.run.LostAt, f.st.run.LostReason = nil, ""
			w := do(t, f.srv, http.MethodPost, "/api/v1/admin/runs/restart", adminToken, `{"run_ids":["`+f.run.ID.String()+`"]}`)
			var out struct {
				Results []adminRestartResult `json:"results"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != http.StatusOK || len(out.Results) != 1 {
				t.Fatalf("restart = %d %s (%v), want 200 with one result", w.Code, w.Body.String(), err)
			}
			if r := out.Results[0]; r.OK != (tc.reason == "") || r.Reason != tc.reason {
				t.Fatalf("result = %+v; want ok=%v reason %q", r, tc.reason == "", tc.reason)
			}
		})
		t.Run("extend/"+tc.name, func(t *testing.T) {
			f := newEndWaitFixture(t, types.RunLimits{MaxEndAheadSec: 30 * 86400})
			arrange(f.st)
			code, _ := f.patch(t, ownerSession(t), endsAtBody(f.now.Add(7*24*time.Hour)))
			want := map[bool]int{true: http.StatusOK, false: http.StatusConflict}[tc.reason == ""]
			if code != want {
				t.Fatalf("extend = %d, want %d", code, want)
			}
			if tc.reason == "" {
				return
			}
			rows := f.rows(t, "run.end.set")
			if len(rows) != 1 || rows[0].Outcome != "denied" || leaseAuditData(t, rows[0])["reason"] != tc.reason {
				t.Errorf("run.end.set rows = %+v; want one denied with reason %s", rows, tc.reason)
			}
		})
	}
}

// TestRevive_DoesNotReuseAStaleRenderedConfig: the deployment-wide parts of the
// rendered config come from the current configuration, and the internal-host
// lift only narrows. A site config that cannot be read refuses rather than
// reuse the rendered copy.
func TestRevive_DoesNotReuseAStaleRenderedConfig(t *testing.T) {
	oldCA, _, err := generateRunCA(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	newCA, _, err := generateRunCA(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	kept := types.InternalHost{HostSuffix: "kept.corp.example", CIDRs: []string{"10.0.0.0/8"}}
	stale := func(t *testing.T) *reviveFixture {
		f, _ := newOwnerFixture(t)
		f.editConfig(t, func(c *proxy.Config) {
			c.UpstreamProxyURL = "http://old-corp-proxy.example:3128"
			c.UpstreamProxyNoProxy = []string{"old.corp.example"}
			c.TrustedCAPEM = string(oldCA)
			c.LLMUpstreams = map[string]string{"api.anthropic.com": "https://old-gw.corp.example"}
			c.InternalHosts = []types.InternalHost{{HostSuffix: "gone.corp.example"}, kept}
		})
		f.st.site.UpstreamProxyNoProxy = []string{"new.corp.example"}
		f.st.site.InternalHosts = []types.InternalHost{kept, {HostSuffix: "new.corp.example"}}
		f.srv.cfg.TrustedCAPEM = string(newCA)
		return f
	}

	f := stale(t)
	if code, body := f.reviveAs(t, false); code != http.StatusOK {
		t.Fatalf("revive = %d %s, want 200", code, body)
	}
	c := f.newConfig(t)
	if c.UpstreamProxyURL != "" || !slices.Equal(c.UpstreamProxyNoProxy, []string{"new.corp.example"}) ||
		c.TrustedCAPEM != string(newCA) || !maps.Equal(c.LLMUpstreams, map[string]string{"api.anthropic.com": "https://old-gw.corp.example"}) {
		t.Errorf("revived config upstream %q no_proxy %v model upstreams %v (trusted CA current: %v); want the current deployment's, and the run's own provider upstreams unchanged",
			c.UpstreamProxyURL, c.UpstreamProxyNoProxy, c.LLMUpstreams, c.TrustedCAPEM == string(newCA))
	}
	if len(c.InternalHosts) != 1 || c.InternalHosts[0].HostSuffix != kept.HostSuffix {
		t.Errorf("internal hosts = %+v; want only the one still configured, never one added since", c.InternalHosts)
	}

	f = stale(t)
	f.st.siteErr = errors.New("site config unreadable")
	if code, body := f.reviveAs(t, false); code != http.StatusServiceUnavailable {
		t.Fatalf("revive with the site config unreadable = %d %s, want 503", code, body)
	}
	if len(f.rr.replaced) != 0 {
		t.Error("a revive that could not read the site config replaced the proxy with the rendered copy")
	}
}

// profileStore gives the end-wait fixture's store a profile list.
type profileStore struct {
	*leaseStore
	profiles []types.GovernanceUnit
}

func (s *profileStore) ListGovernanceMemberships(context.Context) ([]types.GovernanceMembership, error) {
	return allRowsFor(s.profiles), nil
}

func (s *profileStore) ListGovernanceUnits(context.Context) ([]types.GovernanceUnit, error) {
	return s.profiles, nil
}

// TestPatchRunEnds_RechecksOwnerStillResolves: moving a run's end later, or to
// No end, keeps its sandbox and credentials alive, so it re-checks its owner's
// authority as a revive does: the captured profile must still exist and the
// run's launch doors must still be open to the owner, whoever asks. Moving
// the end earlier needs neither.
func TestPatchRunEnds_RechecksOwnerStillResolves(t *testing.T) {
	week := func(f *endWaitFixture) string { return endsAtBody(f.now.Add(7 * 24 * time.Hour)) }
	soon := func(f *endWaitFixture) string { return endsAtBody(f.now.Add(time.Hour)) }
	noEnd := func(*endWaitFixture) string { return `{"ends_at":null}` }
	admin := func(t *testing.T) *http.Cookie {
		return ssoSession(t, "sub-admin", "admin@corp.example", oidc.RoleAdmin)
	}
	agentDenied := func(_ *endWaitFixture, st *profileStore) {
		st.caps = []types.CapabilityGrant{grant(types.CapabilitySubjectUser, ownerEmail, capAgent, "claude-code", types.CapabilityDeny)}
	}
	providerDenied := func(_ *endWaitFixture, st *profileStore) {
		st.run.ModelProviderID = "private-provider"
		st.caps = []types.CapabilityGrant{grant(types.CapabilitySubjectAll, "", capModelProvider, "private-provider", types.CapabilityDeny)}
	}
	policyDenied := func(_ *endWaitFixture, st *profileStore) {
		id := uuid.New()
		st.run.PolicyID = &id
		st.caps = []types.CapabilityGrant{grant(types.CapabilitySubjectAll, "", capPolicy, id.String(), types.CapabilityDeny)}
	}
	profileGone := func(_ *endWaitFixture, st *profileStore) { st.profiles = nil }
	placementDenied := func(_ *endWaitFixture, st *profileStore) {
		st.run.Placement = types.PlacementLocal
		st.profiles[0].Limits.DenyPlacements = []types.Placement{types.PlacementLocal}
	}
	macBaseDenied := func(_ *endWaitFixture, st *profileStore) {
		st.run.MachineKind = types.MachineMacOSVM
		st.run.VMMachine = &types.VMMachine{MacOSBase: "xcode-16"}
		st.profiles[0].Limits.AllowedMacOSBases = []string{types.MacOSStandardBase}
	}
	for _, tc := range []struct {
		name    string
		as      func(*testing.T) *http.Cookie
		body    func(*endWaitFixture) string
		arrange func(*endWaitFixture, *profileStore)
		code    int
		reason  string
	}{
		{"extend, profile gone", ownerSessionAs, week, profileGone, http.StatusConflict, "unit_gone"},
		{"extend, agent denied", ownerSessionAs, week, agentDenied, http.StatusForbidden, "capability_agent"},
		{"extend by a super admin, agent denied", admin, week, agentDenied, http.StatusForbidden, "capability_agent"},
		{"no end, agent denied", ownerSessionAs, noEnd, agentDenied, http.StatusForbidden, "capability_agent"},
		{"extend, model provider denied", ownerSessionAs, week, providerDenied, http.StatusForbidden, "capability_model_provider"},
		{"extend, policy denied", ownerSessionAs, week, policyDenied, http.StatusForbidden, "capability_policy"},
		{"extend, placement denied", ownerSessionAs, week, placementDenied, http.StatusForbidden, "placement_denied"},
		{"no end, placement denied", ownerSessionAs, noEnd, placementDenied, http.StatusForbidden, "placement_denied"},
		{"extend, macOS base denied", ownerSessionAs, week, macBaseDenied, http.StatusForbidden, "placement_denied"},
		{"no end, macOS base denied", ownerSessionAs, noEnd, macBaseDenied, http.StatusForbidden, "placement_denied"},
		{"shorten, placement denied", ownerSessionAs, soon, placementDenied, http.StatusOK, ""},
		{"shorten, macOS base denied", ownerSessionAs, soon, macBaseDenied, http.StatusOK, ""},
		{"extend, still granted", ownerSessionAs, week, func(*endWaitFixture, *profileStore) {}, http.StatusOK, ""},
		{"shorten, agent denied", ownerSessionAs, soon, agentDenied, http.StatusOK, ""},
		{"shorten, model provider denied", ownerSessionAs, soon, providerDenied, http.StatusOK, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newEndWaitFixture(t, types.RunLimits{MaxEndAheadSec: 30 * 86400, AllowNoEnd: true, UserChangesLimits: true})
			profile := types.GovernanceUnit{ID: uuid.New(), Name: "contractors"}
			f.st.run.UnitID = &profile.ID
			st := &profileStore{leaseStore: f.st, profiles: []types.GovernanceUnit{profile}}
			f.srv.cfg.Store = st
			tc.arrange(f, st)
			code, _ := f.patch(t, tc.as(t), tc.body(f))
			if code != tc.code {
				t.Fatalf("PATCH = %d, want %d", code, tc.code)
			}
			if tc.reason == "" {
				return
			}
			if end, _ := f.stored(); end == nil || !end.Equal(f.end) {
				t.Errorf("stored end = %v; a refused change moved it", end)
			}
			rows := f.rows(t, "run.end.set")
			if len(rows) != 1 || rows[0].Outcome != "denied" || leaseAuditData(t, rows[0])["reason"] != tc.reason {
				t.Errorf("run.end.set rows = %+v; want one denied row, reason %s", rows, tc.reason)
			}
		})
	}
}

func ownerSessionAs(t *testing.T) *http.Cookie {
	return ssoSession(t, endWaitOwner, ownerEmail, oidc.RoleUser)
}

// TestPersistedDoorsClassifyEveryKind: every capability kind is either
// re-checked for the owner at revive, restart and extension, a launch door the
// run row cannot be read back for, or not a launch door at all. A new kind
// fails here until it is classified, and a run recording every recoverable id
// yields exactly the re-checked kinds.
func TestPersistedDoorsClassifyEveryKind(t *testing.T) {
	// capComponent and capFeature are read back from the run's component
	// snapshot, not the run row: an organisation's component by its id, and a
	// component the owner defined by the one feature value that is a launch
	// door, custom_component (ssh_key and api_token gate no launch).
	rechecked := []string{capAgent, capWorkspace, capWorkspaceProvider, capModelProvider, capPolicy, capComponent, capFeature}
	unrecoverable := []string{capImage}
	notALaunchDoor := []string{capEgressHost, capSecret}
	for _, kind := range capabilityKinds {
		n := 0
		for _, set := range [][]string{rechecked, unrecoverable, notALaunchDoor} {
			if slices.Contains(set, kind) {
				n++
			}
		}
		if n != 1 {
			t.Errorf("capability kind %q is in %d of rechecked/unrecoverable/notALaunchDoor; classify it in exactly one", kind, n)
		}
	}

	policyID := uuid.New()
	run := types.AgentRun{Agent: "claude-code", WorkspaceIDs: []uuid.UUID{uuid.New()},
		ModelProviderID: "private-provider", PolicyID: &policyID}
	orgComponent := uuid.New()
	comps := []types.RunComponent{{ComponentID: &orgComponent}, {SelfDefined: true, Erased: true}}
	var got []string
	for _, d := range persistedLaunchDoors(run, []types.GitProvider{{ID: capProviderRowID, Kind: "github"}}, comps) {
		got = append(got, d.kind)
		if d.kind == capFeature && d.value != featureCustomComponent {
			t.Errorf("the feature door asks about %q, want only %q", d.value, featureCustomComponent)
		}
		if reason := capabilityLostReason(d.kind); reason == reasonOwnerCapabilityUnknown {
			t.Errorf("a closed %s door has no reason of its own", d.kind)
		}
	}
	if !slices.Equal(slices.Sorted(slices.Values(got)), slices.Sorted(slices.Values(rechecked))) {
		t.Errorf("persistedLaunchDoors kinds = %v, want exactly %v", got, rechecked)
	}
	if capabilityLostReason(capComponent) != reasonOwnerCapabilityComponent || capabilityLostReason(capFeature) != reasonOwnerCapabilityComponent {
		t.Errorf("a closed component door answers %q / %q, want %q for both", capabilityLostReason(capComponent), capabilityLostReason(capFeature), reasonOwnerCapabilityComponent)
	}
	if got := persistedLaunchDoors(types.AgentRun{Agent: "claude-code"}, nil, nil); slices.ContainsFunc(got, func(d door) bool {
		return d.kind == capModelProvider || d.kind == capPolicy || d.kind == capComponent || d.kind == capFeature
	}) {
		t.Errorf("a legacy row (no model provider, no policy, no components) yields %v; want none of those doors", got)
	}
}

// TestRecheck_AnAdminOwnedRunIsHeldToItsOwnersSubRows pins the by-sub rule for
// an owner who launched as an admin, exempt at the launch gate: another
// admin's revive, restart with current limits or extension knows the owner by
// sub alone, not by role, so under an enforced kind with no `all` or
// owner-sub allow row it is refused. The owner's own session, or an allow row
// for the owner's sub, passes.
func TestRecheck_AnAdminOwnedRunIsHeldToItsOwnersSubRows(t *testing.T) {
	otherAdmin := ssoSession(t, "sub-other-admin", "admin@corp.example", oidc.RoleAdmin)
	for _, tc := range []struct {
		name     string
		byOwner  bool
		subAllow bool
		code     int
	}{
		{"by its owner", true, false, http.StatusOK},
		{"by another admin", false, false, http.StatusForbidden},
		{"by another admin, allow row for the owner's sub", false, true, http.StatusOK},
	} {
		caps := func(owner string) []types.CapabilityGrant {
			if !tc.subAllow {
				return nil
			}
			return []types.CapabilityGrant{grant(types.CapabilitySubjectUser, owner, capAgent, "claude-code", types.CapabilityAllow)}
		}
		t.Run("revive "+tc.name, func(t *testing.T) {
			f, _ := newOwnerFixture(t)
			f.st.run.UnitID = nil // a super admin captures none
			f.st.caps, f.st.enf = caps(f.run.CreatedBy), map[string]bool{capAgent: true}
			as := otherAdmin
			if tc.byOwner {
				as = ssoSession(t, f.run.CreatedBy, ownerEmail, oidc.RoleAdmin)
			}
			w := doSSO(t, f.srv, http.MethodPost, "/api/v1/runs/"+f.run.ID.String()+"/revive", as, "")
			if w.Code != tc.code {
				t.Fatalf("revive = %d %s, want %d", w.Code, w.Body.String(), tc.code)
			}
			if tc.code != http.StatusOK {
				f.assertReviveRefused(t, "capability_"+capAgent)
			}
		})
		t.Run("extend "+tc.name, func(t *testing.T) {
			f := newEndWaitFixture(t, types.RunLimits{MaxEndAheadSec: 30 * 86400})
			f.st.caps, f.st.enf = caps(endWaitOwner), map[string]bool{capAgent: true}
			as := otherAdmin
			if tc.byOwner {
				as = ssoSession(t, endWaitOwner, ownerEmail, oidc.RoleAdmin)
			}
			if code, _ := f.patch(t, as, endsAtBody(f.now.Add(7*24*time.Hour))); code != tc.code {
				t.Fatalf("PATCH = %d, want %d", code, tc.code)
			}
		})
	}
	t.Run("restart with current limits by another admin", func(t *testing.T) {
		f, _ := newOwnerFixture(t)
		f.st.run.LostAt, f.st.run.LostReason, f.st.run.UnitID = nil, "", nil
		f.st.enf = map[string]bool{capAgent: true}
		w := doSSO(t, f.srv, http.MethodPost, "/api/v1/admin/runs/restart", otherAdmin, `{"run_ids":["`+f.run.ID.String()+`"]}`)
		var out struct {
			Results []adminRestartResult `json:"results"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != http.StatusOK {
			t.Fatalf("restart = %d %s (%v), want 200", w.Code, w.Body.String(), err)
		}
		if len(out.Results) != 1 || out.Results[0].OK || !strings.Contains(out.Results[0].Error, "the agent capability for claude-code") {
			t.Fatalf("results = %+v; want the admin-owned run refused naming the agent capability", out.Results)
		}
		if len(f.rr.replaced) != 0 {
			t.Error("a refused restart replaced the proxy")
		}
	})
}

// TestRecheck_OperatorOwnedIsTheRecordedFlagNotTheName: another admin's revive
// of a run the admin token created (operator_owned recorded at create) skips
// the owner re-check, while a person's run whose created_by is merely spelled
// "admin-token" is held to the owner's rows like any other (#1162).
func TestRecheck_OperatorOwnedIsTheRecordedFlagNotTheName(t *testing.T) {
	otherAdmin := ssoSession(t, "sub-other-admin", "admin@corp.example", oidc.RoleAdmin)
	for _, tc := range []struct {
		name          string
		operatorOwned bool
		code          int
	}{
		{"admin-token run", true, http.StatusOK},
		{"person's run named like the admin token", false, http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := newOwnerFixture(t)
			f.st.run.CreatedBy, f.st.run.OperatorOwned = adminTokenPrincipal, tc.operatorOwned
			f.st.run.UnitID = nil
			f.st.enf = map[string]bool{capAgent: true}
			w := doSSO(t, f.srv, http.MethodPost, "/api/v1/runs/"+f.run.ID.String()+"/revive", otherAdmin, "")
			if w.Code != tc.code {
				t.Fatalf("revive = %d %s, want %d", w.Code, w.Body.String(), tc.code)
			}
			if tc.code != http.StatusOK {
				f.assertReviveRefused(t, "capability_"+capAgent)
			}
		})
	}
}

// grantCountStore is the end-wait fixture's store counting its reads of the grant list.
type grantCountStore struct {
	*leaseStore
	reads *int
}

func (s grantCountStore) ListCapabilityGrants(ctx context.Context) ([]types.CapabilityGrant, error) {
	*s.reads++
	return s.leaseStore.ListCapabilityGrants(ctx)
}

// TestOwnerCapabilityRefusal_ReadsTheGrantListOnceForANonOwner: a recheck of a run with an agent, a model provider
// and several workspaces, as an admin knows the owner, reads the deployment's grant list once and answers as each
// door's own read did; an unreadable list still refuses the check.
func TestOwnerCapabilityRefusal_ReadsTheGrantListOnceForANonOwner(t *testing.T) {
	f := newEndWaitFixture(t, types.RunLimits{MaxEndAheadSec: 30 * 86400})
	run := f.st.run
	run.Agent, run.ModelProviderID = "claude-code", "private-provider"
	run.WorkspaceIDs = []uuid.UUID{uuid.New(), uuid.New(), uuid.New()}
	f.st.caps = []types.CapabilityGrant{
		grant(types.CapabilitySubjectAll, "", capAgent, run.Agent, types.CapabilityAllow),
		grant(types.CapabilitySubjectAll, "", capModelProvider, run.ModelProviderID, types.CapabilityAllow),
	}
	for _, id := range run.WorkspaceIDs {
		f.st.caps = append(f.st.caps, grant(types.CapabilitySubjectAll, "", capWorkspace, id.String(), types.CapabilityAllow))
	}
	reads := 0
	f.srv.cfg.Store = grantCountStore{f.st, &reads}

	ref, err := f.srv.ownerCapabilityRefusal(context.Background(), run, false, nil)
	if err != nil || ref != nil {
		t.Fatalf("recheck = %+v, %v; want it passed", ref, err)
	}
	if reads != 1 {
		t.Errorf("grant list reads = %d, want 1 for %d doors", reads, 2+len(run.WorkspaceIDs))
	}

	f.st.caps = append(f.st.caps, grant(types.CapabilitySubjectAll, "", capWorkspace, run.WorkspaceIDs[2].String(), types.CapabilityDeny))
	if ref, err = f.srv.ownerCapabilityRefusal(context.Background(), run, false, nil); err != nil || ref == nil || ref.reason != reasonOwnerCapabilityWorkspace {
		t.Errorf("recheck with the last workspace denied = %+v, %v; want the workspace refusal", ref, err)
	}
	f.st.grantsErr = errors.New("grants store: connection reset")
	if _, err = f.srv.ownerCapabilityRefusal(context.Background(), run, false, nil); err == nil {
		t.Error("recheck with the grant list unreadable passed")
	}
}
