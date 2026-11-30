// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// assistantTokenStore is the assistant fake with the in-memory token store's token methods, so a token minted
// through the real route authenticates the next request.
type assistantTokenStore struct {
	*assistantToolSpy
	tok *tokenMemStore
}

func (s *assistantTokenStore) CreateAPIToken(ctx context.Context, t types.APIToken, raw string) (types.APIToken, error) {
	return s.tok.CreateAPIToken(ctx, t, raw)
}

func (s *assistantTokenStore) GetAPITokenByRaw(ctx context.Context, raw string) (types.APIToken, error) {
	return s.tok.GetAPITokenByRaw(ctx, raw)
}

func (s *assistantTokenStore) TouchAPIToken(ctx context.Context, id uuid.UUID, now time.Time) error {
	return s.tok.TouchAPIToken(ctx, id, now)
}

func (s *assistantTokenStore) ListAPITokensByPrincipal(ctx context.Context, p string) ([]types.APIToken, error) {
	return s.tok.ListAPITokensByPrincipal(ctx, p)
}

func (s *assistantTokenStore) ListAPITokens(ctx context.Context) ([]types.APIToken, error) {
	return s.tok.ListAPITokens(ctx)
}

func (s *assistantTokenStore) RevokeAPIToken(ctx context.Context, id uuid.UUID, principal string, now time.Time) (types.APIToken, error) {
	return s.tok.RevokeAPIToken(ctx, id, principal, now)
}

// assistantTokenEnv is a server whose site has the assistant on for compose and review, served over SSO and over
// tokens.
type assistantTokenEnv struct {
	t   *testing.T
	srv *Server
	st  *assistantTokenStore
	h   *harness
}

func newAssistantTokenEnv(t *testing.T) *assistantTokenEnv {
	t.Helper()
	site, _ := assistantTwoProviders()
	site.Assistant.Review = true
	site.Assistant.Providers[0].Review, site.Assistant.Providers[1].Review = true, true
	spy := &assistantToolSpy{assistantFake: newAssistantFake(site)}
	srv, h := assistantSessionServer(t, spy.assistantFake)
	st := &assistantTokenStore{assistantToolSpy: spy, tok: newTokenMemStore()}
	// The assistant token mint reads the database's other sessions (assistant_token_peers.go); here there are none.
	srv.cfg.Store = &assistantPeerStore{assistantTokenStore: st}
	return &assistantTokenEnv{t: t, srv: srv, st: st, h: h}
}

func (e *assistantTokenEnv) person() (sub string, cookie *http.Cookie) {
	sub = "sub-token-" + uuid.NewString()
	return sub, ssoSession(e.t, sub, sub+"@corp.example", oidc.RoleUser)
}

// mintKind mints a token of kind through POST /me/tokens as the cookie's person.
func (e *assistantTokenEnv) mintKind(cookie *http.Cookie, kind string) *httptest.ResponseRecorder {
	e.t.Helper()
	return doSSO(e.t, e.srv, http.MethodPost, "/api/v1/me/tokens", cookie, `{"name":"agent","kind":"`+kind+`"}`)
}

// mint is the plaintext of a minted token of kind.
func (e *assistantTokenEnv) mint(cookie *http.Cookie, kind string) string {
	e.t.Helper()
	w := e.mintKind(cookie, kind)
	if w.Code != http.StatusCreated {
		e.t.Fatalf("mint %s = %d %s, want 201", kind, w.Code, w.Body)
	}
	var created types.APIToken
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		e.t.Fatal(err)
	}
	return created.Token
}

// seedToken stores a token row of kind for person, as a mint or a CLI sign-in would, and returns its plaintext.
func (e *assistantTokenEnv) seedToken(person, kind, role string) string {
	e.t.Helper()
	raw := apiTokenPrefix + strings.ReplaceAll(uuid.NewString(), "-", "")
	row := types.APIToken{ID: uuid.New(), Principal: person, Email: person + "@corp.example", Role: role, UserType: types.UserTypeStandard,
		Groups: []string{}, GroupsTruncated: new(bool), Name: kind, Kind: kind, CreatedAt: time.Now().UTC()}
	if _, err := e.st.tok.CreateAPIToken(context.Background(), row, raw); err != nil {
		e.t.Fatal(err)
	}
	return raw
}

func (e *assistantTokenEnv) as(token, method, path, body string) *httptest.ResponseRecorder {
	e.t.Helper()
	return do(e.t, e.srv, method, path, token, body)
}

// denied is the authz.denied rows recorded so far.
func (e *assistantTokenEnv) denied() []types.AuditEvent {
	var out []types.AuditEvent
	for _, ev := range e.h.audit.snapshot() {
		if ev.Action == "authz.denied" {
			out = append(out, ev)
		}
	}
	return out
}

// assistantNarrowingBody is a narrowing_check call on a new run draft.
const assistantNarrowingBody = `{"purpose":"compose","target":{"kind":"run","id":"new"},"args":{"target_kind":"run","draft":{"min_confinement_class":"CC2"}}}`

func assistantToolsPath(name string) string { return "/api/v1/assistant/tools/" + name }

// Every route outside the allow-list answers 403 assistant_scope for an assistant token, and records exactly one
// authz.denied row whose actor is the token's owner, never the admin token. A name that is not a tool name, a
// path with any percent-encoding and a path that is not a route's own are refused or answered by the router.
func TestAssistantTokenScopeRefusals(t *testing.T) {
	e := newAssistantTokenEnv(t)
	person, cookie := e.person()
	token := e.mint(cookie, types.APITokenKindAssistant)
	for _, c := range []struct{ name, method, path, body string }{
		{"mint a token", http.MethodPost, "/api/v1/me/tokens", `{"name":"x"}`},
		{"approve a change", http.MethodPost, "/api/v1/governance/changes/" + uuid.NewString() + "/approve", `{}`},
		{"list runs", http.MethodGet, "/api/v1/runs", ""},
		{"assistant settings", http.MethodPut, "/api/v1/assistant/settings", `{}`},
		{"start a session", http.MethodPost, "/api/v1/assistant/sessions", `{}`},
		{"the checks strip", http.MethodPost, "/api/v1/assistant/checks", `{}`},
		{"who am i", http.MethodGet, "/api/v1/me", ""},
		{"dot dot", http.MethodPost, assistantToolsPath(".."), `{}`},
		{"an encoded slash", http.MethodPost, assistantToolsPath("read%2Fx"), `{}`},
		{"an encoded letter", http.MethodPost, assistantToolsPath("rea%64"), `{}`},
		{"a capital", http.MethodPost, assistantToolsPath("Read"), `{}`},
		{"a leading dash", http.MethodPost, assistantToolsPath("-read"), `{}`},
		{"a leading underscore", http.MethodPost, assistantToolsPath("_read"), `{}`},
		{"a 64-character name", http.MethodPost, assistantToolsPath(strings.Repeat("a", 64)), `{}`},
	} {
		before := len(e.denied())
		w := e.as(token, c.method, c.path, c.body)
		wantReason(t, w, http.StatusForbidden, "assistant_scope")
		rows := e.denied()
		if len(rows) != before+1 {
			t.Errorf("%s: %d authz.denied rows, want %d", c.name, len(rows), before+1)
			continue
		}
		if ev := rows[len(rows)-1]; ev.Actor != person || ev.Actor == adminTokenPrincipal || ev.ActorType != types.ActorHuman {
			t.Errorf("%s: row actor = %q (%s), want the token's owner %q as a person", c.name, ev.Actor, ev.ActorType, person)
		}
	}
}

// What an assistant token reaches: the tool list, one tool call and the person's availability. A name the scope
// check lets through but no tool has gets the dispatcher's own 404, and build_files gets the dispatcher's 403 on
// this route, with no read of any record.
func TestAssistantTokenScopePasses(t *testing.T) {
	e := newAssistantTokenEnv(t)
	_, cookie := e.person()
	token := e.mint(cookie, types.APITokenKindAssistant)

	w := e.as(token, http.MethodGet, "/api/v1/assistant/tools", "")
	if w.Code != http.StatusOK {
		t.Fatalf("tool list = %d %s, want 200", w.Code, w.Body)
	}
	var tools []types.AssistantToolSpec
	if err := json.Unmarshal(w.Body.Bytes(), &tools); err != nil || len(tools) == 0 {
		t.Fatalf("tool list = %s: %v", w.Body, err)
	}
	for _, tool := range tools {
		if tool.Name == types.AssistantToolBuildFiles {
			t.Errorf("the tool list offers %s: it reads files only a session's person confirmed", tool.Name)
		}
	}
	// The review list is read by tool name: the other tools' input schemas carry a "draft" property.
	review := e.as(token, http.MethodGet, "/api/v1/assistant/tools?purpose=review", "")
	var reviewTools []types.AssistantToolSpec
	if review.Code != http.StatusOK || json.Unmarshal(review.Body.Bytes(), &reviewTools) != nil || len(reviewTools) == 0 {
		t.Errorf("review tool list = %d %s, want 200 with tools", review.Code, review.Body)
	}
	for _, tool := range reviewTools {
		if tool.Name == types.AssistantToolDraft {
			t.Errorf("the review tool list offers %s", tool.Name)
		}
	}
	wantReason(t, e.as(token, http.MethodGet, "/api/v1/assistant/tools?purpose=other", ""), http.StatusBadRequest, reasonInvalidRequestBody)
	if w := e.as(token, http.MethodGet, "/api/v1/me/assistant?purpose=compose", ""); w.Code == http.StatusForbidden && strings.Contains(w.Body.String(), "assistant_scope") {
		t.Errorf("GET /me/assistant = %d %s, want the route's own answer", w.Code, w.Body)
	}

	if w := e.as(token, http.MethodPost, assistantToolsPath(types.AssistantToolNarrowingCheck), assistantNarrowingBody); w.Code != http.StatusOK {
		t.Errorf("narrowing_check = %d %s, want 200: the scope rule admits every tool name", w.Code, w.Body)
	}
	if w := e.as(token, http.MethodPost, assistantToolsPath("read?x=1"), `{"purpose":"compose","target":{"kind":"run","id":"new"},"args":{"kind":"templates"}}`); w.Code != http.StatusOK {
		t.Errorf("read with a query = %d %s, want 200: the query is not the path", w.Code, w.Body)
	}
	before := e.st.all()
	wantReason(t, e.as(token, http.MethodPost, assistantToolsPath(types.AssistantToolBuildFiles), assistantNarrowingBody), http.StatusForbidden, reasonAssistantToolRefused)
	if e.st.all() != before {
		t.Errorf("build_files read %d records before it was refused", e.st.all()-before)
	}
	for _, name := range []string{"read_x", "read-x", strings.Repeat("a", 63)} {
		wantReason(t, e.as(token, http.MethodPost, assistantToolsPath(name), `{}`), http.StatusNotFound, reasonAssistantToolUnknown)
	}
}

// The router answers before any authentication for a path that is not a route's own, so the answer carries no
// reason and writes no audit row; a request under a base path is served only under it.
func TestAssistantTokenScopeRouterAnswers(t *testing.T) {
	e := newAssistantTokenEnv(t)
	_, cookie := e.person()
	token := e.mint(cookie, types.APITokenKindAssistant)
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/assistant/tools/"},
		{http.MethodPost, "/api/v1/assistant/tools/a/b"},
		{http.MethodGet, "/api/v1/ASSISTANT/tools"},
	} {
		before := len(e.denied())
		w := e.as(token, c.method, c.path, `{}`)
		if w.Code != http.StatusNotFound || strings.Contains(w.Body.String(), "assistant_scope") || len(e.denied()) != before {
			t.Errorf("%s %s = %d %s (%d new denied rows), want the router's 404 with no reason and no row", c.method, c.path, w.Code, w.Body, len(e.denied())-before)
		}
	}
	// HEAD on the list is not a route of its own; chi answers it before the token is read.
	before := len(e.denied())
	if w := e.as(token, http.MethodHead, "/api/v1/assistant/tools", ""); w.Code != http.StatusMethodNotAllowed || len(e.denied()) != before {
		t.Errorf("HEAD /api/v1/assistant/tools = %d (%d new denied rows), want chi's 405 with no row", w.Code, len(e.denied())-before)
	}

	e.srv.cfg.BasePath = "/wardyn"
	if w := e.as(token, http.MethodGet, "/wardyn/api/v1/assistant/tools", ""); w.Code != http.StatusOK {
		t.Errorf("GET under the base path = %d %s, want 200", w.Code, w.Body)
	}
	if w := e.as(token, http.MethodGet, "/api/v1/assistant/tools", ""); w.Code != http.StatusNotFound {
		t.Errorf("GET outside the base path = %d, want underBasePath's 404", w.Code)
	}
}

// Every tool's name passes the scope rule, so a later tool whose name the rule refuses fails here. The relay's
// own pattern keeps guarding the list itself.
func TestAssistantTokenScopeAdmitsEveryToolName(t *testing.T) {
	for _, spec := range types.AssistantToolSpecs() {
		rc := chi.NewRouteContext()
		rc.URLParams.Add("name", spec.Name)
		rc.RoutePatterns = []string{"/api/v1/assistant/tools/{name}"}
		r := httptest.NewRequest(http.MethodPost, assistantToolsPath(spec.Name), nil)
		r = r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, rc))
		if d, ok := assistantTokenScope(r); !ok {
			t.Errorf("tool %q is refused by the scope rule: %+v", spec.Name, d)
		}
	}
}

// A path with any percent-encoding refuses a tool name the pattern would otherwise admit, so the RawPath rule
// holds on its own, not only through the name shape.
func TestAssistantTokenScopeRefusesAnEncodedPath(t *testing.T) {
	rc := chi.NewRouteContext()
	rc.URLParams.Add("name", "read")
	rc.RoutePatterns = []string{"/api/v1/assistant/tools/{name}"}
	for _, c := range []struct {
		raw  string
		want bool
	}{{"", true}, {"/api/v1/assistant/tools/rea%64", false}} {
		r := httptest.NewRequest(http.MethodPost, assistantToolsPath("read"), nil)
		r.URL.RawPath = c.raw
		r = r.WithContext(context.WithValue(r.Context(), chi.RouteCtxKey, rc))
		if d, ok := assistantTokenScope(r); ok != c.want {
			t.Errorf("RawPath %q with the name read: admitted %v (%+v), want %v", c.raw, ok, d, c.want)
		}
	}
}

// Both tool routes answer every credential that publishes a person, as that person: a session at the tier the
// tool context gives it, a user view and a cli_access token as a member, an api, cli_admin or assistant token.
// The admin token is no person and is refused before any read.
func TestAssistantToolCaller(t *testing.T) {
	e := newAssistantTokenEnv(t)
	person, cookie := e.person()
	admin := "sub-sec-" + uuid.NewString()
	userView := signedSessionCookie(mustJSONBytes(t, oidc.Session{V: oidc.SessionCodecVersion, Sub: admin, Email: admin + "@corp.example",
		Role: oidc.RoleSecurityAdmin, UserType: types.UserTypeStandard, Expiry: time.Now().UTC().Add(time.Hour), Groups: []string{}, MemberMode: true}))
	for _, c := range []struct {
		name  string
		token string
		sess  *http.Cookie
	}{
		{"console session", "", cookie},
		{"a security admin's user view", "", userView},
		{"api token", e.mint(cookie, types.APITokenKindAPI), nil},
		{"a security admin's cli_access token", e.seedToken(admin, types.APITokenKindCLIAccess, oidc.RoleSecurityAdmin), nil},
		{"cli_admin token", e.seedToken(admin, types.APITokenKindCLIAdmin, oidc.RoleSecurityAdmin), nil},
		{"assistant token", e.mint(cookie, types.APITokenKindAssistant), nil},
	} {
		for _, route := range []struct{ method, path, body string }{
			{http.MethodGet, "/api/v1/assistant/tools", ""},
			{http.MethodPost, assistantToolsPath(types.AssistantToolNarrowingCheck), assistantNarrowingBody},
		} {
			var w *httptest.ResponseRecorder
			if c.sess != nil {
				w = doSSO(t, e.srv, route.method, route.path, c.sess, route.body)
			} else {
				w = e.as(c.token, route.method, route.path, route.body)
			}
			if w.Code != http.StatusOK {
				t.Errorf("%s %s %s = %d %s, want 200", c.name, route.method, route.path, w.Code, w.Body)
			}
		}
	}
	_ = person
	before := e.st.all()
	for _, route := range []struct{ method, path, body string }{
		{http.MethodGet, "/api/v1/assistant/tools", ""},
		{http.MethodPost, assistantToolsPath(types.AssistantToolNarrowingCheck), assistantNarrowingBody},
	} {
		// The first refusal of assistantPersonCtx, with its own sentence: not the tool context's refusal, which
		// carries the same reason in other words.
		got := wantReason(t, e.as(adminToken, route.method, route.path, route.body), http.StatusForbidden, reasonAssistantRoleDenied)
		if got.Error != assistantPersonOnlySentence {
			t.Errorf("%s %s with the admin token: %q, want assistantPersonCtx's own %q", route.method, route.path, got.Error, assistantPersonOnlySentence)
		}
	}
	if e.st.all() != before {
		t.Errorf("the admin token's calls read %d records before they were refused", e.st.all()-before)
	}
}

// assistantPersonOnlySentence is what assistantPersonCtx answers a request with no signed-in human.
const assistantPersonOnlySentence = "The assistant's checks answer a signed-in person only."

// A unit target is read at the tier the unit routes sit behind, whichever credential asks: a member, through a
// console session or an assistant token, is refused unit_scope_denied before the unit is read; a security admin
// passes and reads the unit. The assistant token carries its holder's role as stamped, and no more.
func TestAssistantToolCallerTier(t *testing.T) {
	e := newAssistantTokenEnv(t)
	unit := types.GovernanceUnit{ID: uuid.New(), Name: "tier-unit", Ceiling: types.RunPolicySpec{AllowedDomains: []string{"pypi.org"}, MinConfinementClass: types.CC2}}
	e.st.fresh = true
	e.st.govProfile, e.st.govGraph = &unit, []types.GovernanceUnit{unit}
	body := `{"purpose":"compose","target":{"kind":"unit","id":"` + unit.ID.String() + `"},"args":{"kind":"target"}}`
	path := assistantToolsPath(types.AssistantToolRead)

	_, member := e.person()
	wantReason(t, doSSO(t, e.srv, http.MethodPost, path, member, body), http.StatusForbidden, "unit_scope_denied")
	wantReason(t, e.as(e.mint(member, types.APITokenKindAssistant), http.MethodPost, path, body), http.StatusForbidden, "unit_scope_denied")

	sec := "sub-sec-tier-" + uuid.NewString()
	secCookie := ssoSession(t, sec, sec+"@corp.example", oidc.RoleSecurityAdmin)
	if w := doSSO(t, e.srv, http.MethodPost, path, secCookie, body); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "tier-unit") {
		t.Errorf("a security admin's read of a unit = %d %s, want 200 with the unit", w.Code, w.Body)
	}
	if w := e.as(e.mint(secCookie, types.APITokenKindAssistant), http.MethodPost, path, body); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "tier-unit") {
		t.Errorf("a security admin's assistant token reading a unit = %d %s, want 200 with the unit", w.Code, w.Body)
	}

	// The two callers clamped to a member are refused as a member is: a security admin's cli_access token and a
	// security admin's session in the user view.
	userView := signedSessionCookie(mustJSONBytes(t, oidc.Session{V: oidc.SessionCodecVersion, Sub: sec, Email: sec + "@corp.example",
		Role: oidc.RoleSecurityAdmin, UserType: types.UserTypeStandard, Expiry: time.Now().UTC().Add(time.Hour), Groups: []string{}, MemberMode: true}))
	wantReason(t, e.as(e.seedToken(sec, types.APITokenKindCLIAccess, oidc.RoleSecurityAdmin), http.MethodPost, path, body), http.StatusForbidden, "unit_scope_denied")
	wantReason(t, doSSO(t, e.srv, http.MethodPost, path, userView, body), http.StatusForbidden, "unit_scope_denied")
}

func mustJSONBytes(t *testing.T, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A call names a purpose that pairs with its target, and a draft is refused under review.
func TestAssistantTokenToolCallRefusals(t *testing.T) {
	e := newAssistantTokenEnv(t)
	_, cookie := e.person()
	token := e.mint(cookie, types.APITokenKindAssistant)
	call := func(name, body string) *httptest.ResponseRecorder {
		return e.as(token, http.MethodPost, assistantToolsPath(name), body)
	}
	change := uuid.NewString()
	wantReason(t, call("read", `{"purpose":"compose","target":{"kind":"change","id":"`+change+`"},"args":{"kind":"target"}}`), http.StatusBadRequest, reasonAssistantPurposeTargetMismatch)
	wantReason(t, call("read", `{"purpose":"review","target":{"kind":"run","id":"new"},"args":{"kind":"target"}}`), http.StatusBadRequest, reasonAssistantPurposeTargetMismatch)
	wantReason(t, call("read", `{"target":{"kind":"run","id":"new"}}`), http.StatusBadRequest, reasonAssistantPurposeTargetMismatch)
	wantReason(t, call("draft", `{"purpose":"review","target":{"kind":"change","id":"`+change+`"},"args":{}}`), http.StatusForbidden, reasonAssistantToolRefused)
	wantReason(t, call("read", `{"purpose":"compose","target":{"kind":"unit","id":"new"}}`), http.StatusBadRequest, reasonInvalidRequestBody)
	wantReason(t, call("read", `{"purpose":"compose","target":{"kind":"run","id":"new"},"extra":1}`), http.StatusBadRequest, reasonInvalidRequestBody)
}

// The organisation's switch stops a call at once, and a mint while both purposes are off.
func TestAssistantTokenToolCallAvailability(t *testing.T) {
	e := newAssistantTokenEnv(t)
	_, cookie := e.person()
	token := e.mint(cookie, types.APITokenKindAssistant)
	if w := e.as(token, http.MethodPost, assistantToolsPath(types.AssistantToolNarrowingCheck), assistantNarrowingBody); w.Code != http.StatusOK {
		t.Fatalf("a call with the assistant on = %d %s, want 200", w.Code, w.Body)
	}
	e.st.site.Assistant.Compose = false
	wantReason(t, e.as(token, http.MethodPost, assistantToolsPath(types.AssistantToolNarrowingCheck), assistantNarrowingBody), http.StatusConflict, reasonAssistantOff)
	if w := e.mintKind(cookie, types.APITokenKindAssistant); w.Code != http.StatusCreated {
		t.Errorf("mint with review still on = %d %s, want 201", w.Code, w.Body)
	}
	e.st.site.Assistant.Review = false
	wantReason(t, e.mintKind(cookie, types.APITokenKindAssistant), http.StatusConflict, reasonAssistantOff)
	if w := e.mintKind(cookie, types.APITokenKindAPI); w.Code != http.StatusCreated {
		t.Errorf("an api token with the assistant off = %d %s, want 201", w.Code, w.Body)
	}
}

// POST /me/tokens with kind assistant answers a signed-in person only. A token of any kind is refused, the
// inbound kind by its own surface, the assistant kind by its allow-list and the admin token for being no person.
// The service identity door shares apiTokenMintKind, which still refuses the kind.
func TestAssistantTokenMintDoor(t *testing.T) {
	e := newAssistantTokenEnv(t)
	person, cookie := e.person()
	w := e.mintKind(cookie, types.APITokenKindAssistant)
	if w.Code != http.StatusCreated {
		t.Fatalf("mint from a console session = %d %s, want 201", w.Code, w.Body)
	}
	var created types.APIToken
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil || created.ExpiresAt == nil {
		t.Errorf("created = %+v (%v), want an expiry", created, err)
	}
	// The answer does not carry the kind (types.APIToken.Kind is json:"-"), so the stored row says it.
	rows, err := e.st.tok.ListAPITokensByPrincipal(context.Background(), person)
	if err != nil || len(rows) != 1 || rows[0].ID != created.ID || rows[0].Kind != types.APITokenKindAssistant {
		t.Errorf("stored rows = %+v (%v), want the one row, of kind assistant", rows, err)
	}
	body := `{"name":"again","kind":"assistant"}`
	wantReason(t, e.as(e.mint(cookie, types.APITokenKindAPI), http.MethodPost, "/api/v1/me/tokens", body), http.StatusForbidden, reasonAPITokenFromAPIToken)
	wantReason(t, e.as(e.seedToken(person, types.APITokenKindCLIAccess, oidc.RoleUser), http.MethodPost, "/api/v1/me/tokens", body), http.StatusForbidden, reasonAPITokenFromAPIToken)
	if w := e.as(e.seedToken(person, types.APITokenKindInbound, oidc.RoleUser), http.MethodPost, "/api/v1/me/tokens", body); w.Code != http.StatusUnauthorized {
		t.Errorf("mint from an inbound token = %d %s, want the inbound surface's 401", w.Code, w.Body)
	}
	wantReason(t, e.as(created.Token, http.MethodPost, "/api/v1/me/tokens", body), http.StatusForbidden, "assistant_scope")
	wantReason(t, e.as(adminToken, http.MethodPost, "/api/v1/me/tokens", body), http.StatusForbidden, reasonAPITokenNoHuman)

	rec := httptest.NewRecorder()
	if _, ok := apiTokenMintKind(rec, types.APITokenKindAssistant); ok || rec.Code != http.StatusBadRequest ||
		!strings.Contains(rec.Body.String(), "kind: must be api or inbound") {
		t.Errorf("the service identity door's kind check = %d %s, want 400 \"kind: must be api or inbound\"", rec.Code, rec.Body)
	}
}

// The kinds the console offers are the ones the closed set names.
func TestAssistantTokenKindIsInTheClosedSet(t *testing.T) {
	if !slices.Contains(types.APITokenKinds, types.APITokenKindAssistant) {
		t.Errorf("APITokenKinds = %v, want the assistant kind in it", types.APITokenKinds)
	}
}

// A role-mapping demotion revokes an assistant token as it does an api token: the sweep filters on revoked rows
// only, never on the kind.
func TestAssistantTokenIsRevokedByDemotion(t *testing.T) {
	const demoted = "eng-team"
	answerable, now, mapping := false, time.Now().UTC(), uuid.New()
	st := &roleMapTokenStore{toks: []types.APIToken{
		{ID: uuid.New(), Principal: "sub-alice", Email: "alice@corp.example", Role: string(oidc.RoleAdmin),
			Groups: []string{demoted}, GroupsTruncated: &answerable, Kind: types.APITokenKindAssistant, CreatedAt: now},
		{ID: uuid.New(), Principal: "sub-bob", Email: "bob@corp.example", Role: string(oidc.RoleUser),
			Groups: []string{demoted}, GroupsTruncated: &answerable, Kind: types.APITokenKindAssistant, CreatedAt: now},
	}}
	st.rows = []types.RoleMapping{{ID: mapping, Value: demoted, Role: oidc.RoleAdmin}}
	cfg := baseTestConfig(newHarness(t), st)
	cfg.OIDC = newAccessAuth(t, map[string]string{"chart-admin": oidc.RoleAdmin}, oidc.RoleUser, nil, &st.roleMapStore)
	srv := New(cfg)
	if w := do(t, srv, http.MethodDelete, "/api/v1/access/mappings/"+mapping.String()+"?acknowledge_access_change=true", adminToken, ""); w.Code != http.StatusNoContent {
		t.Fatalf("delete = %d, want 204; body=%s", w.Code, w.Body)
	}
	live := st.liveRoles()
	if _, still := live["sub-alice"]; still {
		t.Errorf("a demoted holder's assistant token is still live: %v", live)
	}
	if got, still := live["sub-bob"]; !still || got != string(oidc.RoleUser) {
		t.Errorf("a member's assistant token was revoked by someone else's demotion: %v", live)
	}
}

// A token whose stamped role is empty reads as a member, never as an operator, whatever the person's latest
// sign-in says, and still answers the tool routes.
func TestAssistantTokenEmptyRoleReadsAsMember(t *testing.T) {
	e := newAssistantTokenEnv(t)
	for _, fresh := range []string{oidc.RoleSecurityAdmin, oidc.RoleAdmin, oidc.RoleUser} {
		if got, denied := e.srv.assistantEffectiveRole("", fresh, false); denied || got != oidc.RoleUser {
			t.Errorf("effective role of an empty stamp against fresh %q = %q (denied %v), want %q", fresh, got, denied, oidc.RoleUser)
		}
	}
	token := e.seedToken("sub-empty-role-"+uuid.NewString(), types.APITokenKindAssistant, "")
	if w := e.as(token, http.MethodGet, "/api/v1/assistant/tools", ""); w.Code != http.StatusOK {
		t.Errorf("tool list on an empty stamped role = %d %s, want 200", w.Code, w.Body)
	}
}

// A unit that rules out every provider stops a mint and a call alike, 409 assistant_unit_denies, as it stops the
// checks strip.
func TestAssistantTokenUnitDenies(t *testing.T) {
	e := newAssistantTokenEnv(t)
	person, cookie := e.person()
	token := e.mint(cookie, types.APITokenKindAssistant)
	for _, p := range []string{"a", "b"} {
		e.st.capStore.grants = append(e.st.capStore.grants, types.CapabilityGrant{ID: uuid.New(), SubjectType: types.CapabilitySubjectUser,
			Subject: person + "@corp.example", Capability: capModelProvider, Value: p, Effect: types.CapabilityDeny, CreatedBy: "seed"})
	}
	wantReason(t, e.as(token, http.MethodPost, assistantToolsPath(types.AssistantToolNarrowingCheck), assistantNarrowingBody), http.StatusConflict, reasonAssistantUnitDenies)
	wantReason(t, e.mintKind(cookie, types.APITokenKindAssistant), http.StatusConflict, reasonAssistantUnitDenies)
	if w := e.mintKind(cookie, types.APITokenKindAPI); w.Code != http.StatusCreated {
		t.Errorf("an api token while the unit denies the assistant = %d %s, want 201", w.Code, w.Body)
	}
}

// An api token reaches what it reached before the kind existed: the scope check is the assistant kind's alone.
func TestAssistantTokenKeepsTheAPIKindsRoutes(t *testing.T) {
	e := newAssistantTokenEnv(t)
	_, cookie := e.person()
	token := e.mint(cookie, types.APITokenKindAPI)
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/api/v1/me"},
		{http.MethodGet, "/api/v1/runs"},
		{http.MethodGet, "/api/v1/me/tokens"},
		{http.MethodGet, "/api/v1/me/assistant?purpose=compose"},
		{http.MethodGet, "/api/v1/assistant/tools"},
	} {
		w := e.as(token, c.method, c.path, "")
		if w.Code == http.StatusUnauthorized || strings.Contains(w.Body.String(), "assistant_scope") {
			t.Errorf("api token %s %s = %d %s, want the route's own answer", c.method, c.path, w.Code, w.Body)
		}
	}
	if n := len(e.denied()); n != 0 {
		t.Errorf("%d authz.denied rows for an api token's reads, want none", n)
	}
}

// assistantServiceStore answers one service identity, sponsored by its person, on top of the token store.
type assistantServiceStore struct {
	*assistantTokenStore
	store.ServiceIdentityStore // only GetServiceIdentity is asked
	svc                        types.ServiceIdentity
}

func (s *assistantServiceStore) GetServiceIdentity(_ context.Context, name string) (types.ServiceIdentity, error) {
	if name != s.svc.Name {
		return types.ServiceIdentity{}, store.ErrNotFound
	}
	return s.svc, nil
}

// The service identity door still refuses the kind: its sponsor mints through POST
// /me/service-identities/{name}/tokens and gets the 400 of an unknown kind, with nothing stored.
func TestAssistantTokenServiceDoorRefusesTheKind(t *testing.T) {
	e := newAssistantTokenEnv(t)
	person, cookie := e.person()
	e.srv.cfg.Store = &assistantServiceStore{assistantTokenStore: e.st, svc: types.ServiceIdentity{Name: "nightly", Sponsor: person}}
	wantReason(t, doSSO(t, e.srv, http.MethodPost, "/api/v1/me/service-identities/nightly/tokens", cookie, `{"name":"agent","kind":"assistant"}`),
		http.StatusBadRequest, reasonInvalidRequestBody)
	if rows, err := e.st.tok.ListAPITokens(context.Background()); err != nil || len(rows) != 0 {
		t.Errorf("stored rows = %+v (%v), want none", rows, err)
	}
}
