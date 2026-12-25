// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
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

const (
	ctlName    = "ctl-bot"
	ctlPrin    = "service:ctl-bot"
	ctlSponsor = "sec"
	ctlTarget  = "work-bot"
)

// ctlEnv is a service identity deployment with an identity controller, ctl-bot, sponsored by the security admin sec
// and holding the wdk_ token tok, and an ordinary identity, work-bot, sponsored by a member.
type ctlEnv struct {
	svcEnv
	tok string
}

func newCtlEnv(t *testing.T) ctlEnv {
	t.Helper()
	e := newSvcEnv(t)
	e.bind(t, ctlSponsor, "https://idp.example", "", "")
	if si := e.createController(t, ctlName, ctlSponsor); !si.Controller {
		t.Fatalf("create with controller:true answered %+v, want controller", si)
	}
	e.mustCreate(t, ctlTarget, svcSponsor)
	w := e.mintReq(t, e.sec, ctlName, `{"name":"ctl","ttl_seconds":3600}`)
	var tok types.APIToken
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &tok) != nil || !strings.HasPrefix(tok.Token, controllerTokenPrefix) {
		t.Fatalf("mint a controller token: %d %s, want 201 with a %s token", w.Code, w.Body.String(), controllerTokenPrefix)
	}
	return ctlEnv{svcEnv: e, tok: tok.Token}
}

// createController has the security admin create the identity controller name, sponsored by sponsor.
func (e svcEnv) createController(t *testing.T, name, sponsor string) types.ServiceIdentity {
	t.Helper()
	w := doSSO(t, e.h.srv, http.MethodPost, "/api/v1/service-identities", e.sec,
		`{"name":"`+name+`","sponsor":"`+sponsor+`","controller":true}`)
	var si types.ServiceIdentity
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &si) != nil {
		t.Fatalf("create controller %s: %d %s, want 201", name, w.Code, w.Body.String())
	}
	return si
}

func (e ctlEnv) patch(t *testing.T, name, body string) *httptest.ResponseRecorder {
	t.Helper()
	return e.as(t, e.tok, http.MethodPatch, "/api/v1/service-identities/"+name, body)
}

func (e ctlEnv) del(t *testing.T, name string) *httptest.ResponseRecorder {
	t.Helper()
	return e.as(t, e.tok, http.MethodDelete, "/api/v1/service-identities/"+name, "")
}

func (e ctlEnv) stored(t *testing.T, name string) types.ServiceIdentity {
	t.Helper()
	si, err := e.st.GetServiceIdentity(context.Background(), name)
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return si
}

// rows are the audit rows of action, and data the decoded data of one.
func (e ctlEnv) rows(action string) []types.AuditEvent { return e.auditRows(action) }

func ctlData(t *testing.T, ev types.AuditEvent) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(ev.Data, &m); err != nil {
		t.Fatalf("decode %s data %q: %v", ev.Action, ev.Data, err)
	}
	return m
}

// lastRow is the newest row of action whose actor is actor.
func (e ctlEnv) lastRow(t *testing.T, action, actor string) map[string]any {
	t.Helper()
	rows := e.rows(action)
	for i := len(rows) - 1; i >= 0; i-- {
		if rows[i].Actor == actor {
			return ctlData(t, rows[i])
		}
	}
	t.Fatalf("no %s row by %s in %d rows", action, actor, len(rows))
	return nil
}

func controlReceiptOf(t *testing.T, w *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var m map[string]any
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &m) != nil {
		t.Fatalf("want a 200 receipt, got %d %s", w.Code, w.Body.String())
	}
	for k := range m {
		if !slices.Contains([]string{"name", "state", "suspended_at", "retired_at"}, k) {
			t.Errorf("the receipt carries %q: %s", k, w.Body.String())
		}
	}
	return m
}

// TestIdentityController_AllowListRouteWalk: with a controller's wdk_ token every human-authenticated route answers
// 403 service_scope except the three on controllerAllowed, and controllerAllowed is exactly those three.
func TestIdentityController_AllowListRouteWalk(t *testing.T) {
	e := newCtlEnv(t)
	human := map[routeClass]bool{classAdmin: true, classSecurity: true, classUnit: true, classMember: true, classOwner: true}
	seen := map[string]bool{}
	err := chi.Walk(e.h.srv.router, func(method, route string, _ http.Handler, _ ...func(http.Handler) http.Handler) error {
		key := method + " " + route
		rc, ok := routeMatrix[key]
		if !ok || !human[rc.class] {
			return nil
		}
		path := route
		for strings.Contains(path, "{") {
			i, j := strings.Index(path, "{"), strings.Index(path, "}")
			path = path[:i] + uuid.NewString() + path[j+1:]
		}
		w := e.as(t, e.tok, method, path, `{}`)
		scoped := w.Code == http.StatusForbidden && respReason(w) == "service_scope"
		if controllerAllowed[key] {
			seen[key] = true
			if scoped {
				t.Errorf("%s is on the controller allow-list and answered service_scope", key)
			}
		} else if !scoped {
			t.Errorf("%s is off the controller allow-list and answered %d %s, want 403 service_scope", key, w.Code, strings.TrimSpace(w.Body.String()))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"DELETE /api/v1/service-identities/{name}", "GET /api/v1/me", "PATCH /api/v1/service-identities/{name}"}
	if got := slices.Sorted(maps.Keys(controllerAllowed)); !slices.Equal(got, want) {
		t.Errorf("the controller allow-list = %v, want exactly %v", got, want)
	}
	for key := range controllerAllowed {
		if !seen[key] {
			t.Errorf("controller allow-list entry %q matches no registered human route", key)
		}
	}
}

// 1: a suspend answers the receipt, records the controller as the suspender, ends the target's live run and its
// tokens, and writes the update row with the scope and the controller's sponsor.
func TestIdentityController_SuspendAnswersAReceipt(t *testing.T) {
	e := newCtlEnv(t)
	tgt := e.mustMint(t, e.sponsor, ctlTarget)
	run, _ := e.serviceRunRunning(t, tgt)
	m := controlReceiptOf(t, e.patch(t, ctlTarget, `{"suspended":true}`))
	if m["name"] != ctlTarget || m["state"] != string(types.ServiceIdentitySuspended) || m["suspended_at"] == nil {
		t.Errorf("receipt = %v, want work-bot suspended with suspended_at", m)
	}
	if got := e.stored(t, ctlTarget); got.SuspendedBy != ctlPrin || got.SuspendedAt == nil {
		t.Errorf("stored suspension = %+v, want suspended_by %s", got, ctlPrin)
	}
	if got, err := e.st.GetRun(context.Background(), run.ID); err != nil || got.State != types.RunKilled {
		t.Errorf("the target's live run = %+v, %v, want KILLED", got.State, err)
	}
	var killed bool
	for _, ev := range e.rows("run.kill") {
		if ev.Actor == ctlPrin && ctlData(t, ev)["reason"] == killReasonServiceSuspended {
			killed = true
		}
	}
	if !killed {
		t.Errorf("no run.kill row by %s with reason %s", ctlPrin, killReasonServiceSuspended)
	}
	row := e.lastRow(t, "service_identity.update", ctlPrin)
	if row["scope"] != identityControlScope || row["sponsor"] != ctlSponsor {
		t.Errorf("update row data = %v, want scope %s and sponsor %s", row, identityControlScope, ctlSponsor)
	}
	for _, ev := range e.rows("service_identity.update") {
		if ev.Actor == ctlPrin && (ev.Target != "service:"+ctlTarget || ev.ActorType != types.ActorService) {
			t.Errorf("update row = target %q actor type %q, want service:%s and %s", ev.Target, ev.ActorType, ctlTarget, types.ActorService)
		}
	}
	if w := e.as(t, tgt.Token, http.MethodGet, "/api/v1/me", ""); w.Code != http.StatusUnauthorized {
		t.Errorf("the suspended target's next call: %d, want 401", w.Code)
	}
}

// 2: each field other than suspended, alone and beside suspended, is refused 403 identity_control_field naming the
// field; nothing changes and no run ends.
func TestIdentityController_RefusesEveryOtherField(t *testing.T) {
	e := newCtlEnv(t)
	run, _ := e.serviceRunRunning(t, e.mustMint(t, e.sponsor, ctlTarget))
	before := e.stored(t, ctlTarget)
	for field, frag := range map[string]string{
		"sponsor":           `"sponsor":"` + svcSponsor2 + `"`,
		"sponsor_cap":       `"sponsor_cap":false`,
		"prewrapped_prefix": `"prewrapped_prefix":"registry.example/team/*"`,
		"description":       `"description":"changed"`,
	} {
		null := `"` + field + `":null`
		for _, body := range []string{`{` + frag + `}`, `{` + frag + `,"suspended":true}`, `{` + null + `}`, `{` + null + `,"suspended":true}`} {
			w := e.patch(t, ctlTarget, body)
			if w.Code != http.StatusForbidden || respReason(w) != "identity_control_field" {
				t.Errorf("PATCH %s: %d %s, want 403 identity_control_field", body, w.Code, w.Body.String())
			}
			if got := e.lastRow(t, "authz.denied", ctlPrin)["field"]; got != field {
				t.Errorf("PATCH %s: denied row field = %v, want %s", body, got, field)
			}
		}
	}
	if after := e.stored(t, ctlTarget); after.Sponsor != before.Sponsor || after.SponsorCap != before.SponsorCap ||
		after.PrewrappedPrefix != before.PrewrappedPrefix || after.Description != before.Description || after.SuspendedAt != nil {
		t.Errorf("a refused PATCH changed the identity: before %+v after %+v", before, after)
	}
	if got, err := e.st.GetRun(context.Background(), run.ID); err != nil || got.State != types.RunRunning {
		t.Errorf("a refused PATCH ended the run: %v, %v", got.State, err)
	}
}

// 3: the flag cannot be sent, an unknown field is a 400, and an empty body is service_identity_patch_empty.
func TestIdentityController_PatchShape(t *testing.T) {
	e := newCtlEnv(t)
	for _, body := range []string{`{"controller":true}`, `{"nope":1}`, `{"controller":false,"suspended":true}`} {
		if w := e.patch(t, ctlTarget, body); w.Code != http.StatusBadRequest {
			t.Errorf("PATCH %s: %d %s, want 400", body, w.Code, w.Body.String())
		}
	}
	if w := e.patch(t, ctlTarget, `{}`); w.Code != http.StatusBadRequest || respReason(w) != reasonServiceIdentityPatchEmpty {
		t.Errorf("PATCH {}: %d %s, want 400 %s", w.Code, w.Body.String(), reasonServiceIdentityPatchEmpty)
	}
	if got := e.stored(t, ctlTarget); got.SuspendedAt != nil || got.Controller {
		t.Errorf("a refused PATCH changed the identity: %+v", got)
	}
}

// 4: a controller resumes only its own suspension.
func TestIdentityController_ResumesOnlyItsOwnSuspension(t *testing.T) {
	e := newCtlEnv(t)
	sec := func(body string) *httptest.ResponseRecorder {
		return doSSO(t, e.h.srv, http.MethodPatch, "/api/v1/service-identities/"+ctlTarget, e.sec, body)
	}
	// Its own: resumed.
	e.patch(t, ctlTarget, `{"suspended":true}`)
	if m := controlReceiptOf(t, e.patch(t, ctlTarget, `{"suspended":false}`)); m["state"] != string(types.ServiceIdentityActive) {
		t.Errorf("resume of its own suspension: receipt %v, want active", m)
	}
	// A security admin's: refused, and still suspended.
	if w := sec(`{"suspended":true}`); w.Code != http.StatusOK {
		t.Fatalf("security admin suspend: %d %s", w.Code, w.Body.String())
	}
	if w := e.patch(t, ctlTarget, `{"suspended":false}`); w.Code != http.StatusForbidden || respReason(w) != "identity_control_resume" {
		t.Errorf("resume of a security admin's suspension: %d %s, want 403 identity_control_resume", w.Code, w.Body.String())
	}
	if e.stored(t, ctlTarget).SuspendedAt == nil {
		t.Error("a refused resume lifted the suspension")
	}
	if w := sec(`{"suspended":false}`); w.Code != http.StatusOK {
		t.Fatalf("security admin resume: %d %s", w.Code, w.Body.String())
	}
	// A controller's suspension that a security admin suspends again is the security admin's now, with the time kept.
	e.patch(t, ctlTarget, `{"suspended":true}`)
	first := e.stored(t, ctlTarget)
	if w := sec(`{"suspended":true}`); w.Code != http.StatusOK {
		t.Fatalf("security admin re-suspend: %d %s", w.Code, w.Body.String())
	}
	if w := e.patch(t, ctlTarget, `{"suspended":false}`); w.Code != http.StatusForbidden || respReason(w) != "identity_control_resume" {
		t.Errorf("resume after a take-over: %d %s, want 403 identity_control_resume", w.Code, w.Body.String())
	}
	if got := e.stored(t, ctlTarget); got.SuspendedAt == nil || !got.SuspendedAt.Equal(*first.SuspendedAt) || got.SuspendedBy == ctlPrin {
		t.Errorf("after the take-over: %+v, want the same suspended_at and a suspender that is not %s", got, ctlPrin)
	}
	// An active identity: a resume is today's no-op 200.
	if w := sec(`{"suspended":false}`); w.Code != http.StatusOK {
		t.Fatalf("security admin resume: %d %s", w.Code, w.Body.String())
	}
	if m := controlReceiptOf(t, e.patch(t, ctlTarget, `{"suspended":false}`)); m["state"] != string(types.ServiceIdentityActive) {
		t.Errorf("resume of an active identity: receipt %v, want active", m)
	}
}

// 5: another identity controller, and itself, are refused as targets by PATCH and DELETE.
func TestIdentityController_NeverTargetsAController(t *testing.T) {
	e := newCtlEnv(t)
	e.createController(t, "ctl-two", ctlSponsor)
	for _, name := range []string{"ctl-two", ctlName} {
		for _, w := range []*httptest.ResponseRecorder{e.patch(t, name, `{"suspended":true}`), e.del(t, name)} {
			if w.Code != http.StatusForbidden || respReason(w) != "identity_control_target" {
				t.Errorf("a controller targeting %s: %d %s, want 403 identity_control_target", name, w.Code, w.Body.String())
			}
		}
		if got := e.stored(t, name); got.SuspendedAt != nil || got.RetiredAt != nil {
			t.Errorf("%s changed: %+v", name, got)
		}
	}
	if got := e.lastRow(t, "authz.denied", ctlPrin)["target"]; got != ctlName {
		t.Errorf("denied row target = %v, want %s", got, ctlName)
	}
}

// 6: a retire answers the receipt, revokes the target's tokens, marks the row with the scope and erases its credentials;
// a second DELETE is a 200.
func TestIdentityController_Retire(t *testing.T) {
	e := newCtlEnv(t)
	tgt := e.mustMint(t, e.sponsor, ctlTarget)
	m := controlReceiptOf(t, e.del(t, ctlTarget))
	if m["state"] != string(types.ServiceIdentityRetired) || m["retired_at"] == nil {
		t.Errorf("receipt = %v, want retired with retired_at", m)
	}
	if w := e.as(t, tgt.Token, http.MethodGet, "/api/v1/me", ""); w.Code != http.StatusUnauthorized {
		t.Errorf("the retired target's token: %d, want 401", w.Code)
	}
	if row := e.lastRow(t, "service_identity.retire", ctlPrin); row["scope"] != identityControlScope || row["sponsor"] != ctlSponsor {
		t.Errorf("retire row data = %v, want scope %s and sponsor %s", row, identityControlScope, ctlSponsor)
	}
	if e.h.srv.cfg.Secrets == nil {
		t.Fatal("the test deployment has no secret store, so credential.erase could not be asserted")
	}
	e.lastRow(t, "credential.erase", ctlPrin)
	if w := e.del(t, ctlTarget); w.Code != http.StatusOK {
		t.Errorf("second DELETE: %d %s, want 200", w.Code, w.Body.String())
	}
}

// 7: an ordinary service token reaches neither route.
func TestIdentityController_OrdinaryTokenRefused(t *testing.T) {
	e := newCtlEnv(t)
	tgt := e.mustMint(t, e.sponsor, ctlTarget)
	for _, m := range []string{http.MethodPatch, http.MethodDelete} {
		if w := e.as(t, tgt.Token, m, "/api/v1/service-identities/"+ctlName, `{"suspended":true}`); w.Code != http.StatusForbidden || respReason(w) != "service_scope" {
			t.Errorf("%s with an ordinary service token: %d %s, want 403 service_scope", m, w.Code, w.Body.String())
		}
	}
}

// 8: a member is refused at the security tier, and a security admin gets today's full body with no scope in the row.
func TestIdentityController_PersonsKeepTheirTiers(t *testing.T) {
	e := newCtlEnv(t)
	if w := doSSO(t, e.h.srv, http.MethodPatch, "/api/v1/service-identities/"+ctlTarget, e.mem, `{"suspended":true}`); w.Code != http.StatusForbidden || respReason(w) != "security_admin_surface" {
		t.Errorf("a member's PATCH: %d %s, want 403 security_admin_surface", w.Code, w.Body.String())
	}
	if w := doSSO(t, e.h.srv, http.MethodDelete, "/api/v1/service-identities/"+ctlTarget, e.mem, ""); w.Code != http.StatusForbidden || respReason(w) != "security_admin_surface" {
		t.Errorf("a member's DELETE: %d %s, want 403 security_admin_surface", w.Code, w.Body.String())
	}
	w := doSSO(t, e.h.srv, http.MethodPatch, "/api/v1/service-identities/"+ctlTarget, e.sec, `{"suspended":true}`)
	var si types.ServiceIdentity
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &si) != nil || si.Description == "" || si.Sponsor != svcSponsor || si.State != types.ServiceIdentitySuspended {
		t.Fatalf("a security admin's PATCH: %d %s, want the full record", w.Code, w.Body.String())
	}
	if row := e.lastRow(t, "service_identity.update", "sec"); row["scope"] != nil {
		t.Errorf("a security admin's update row carries scope %v", row["scope"])
	}
}

// 9: only a security operator mints an identity controller's token, and never an inbound one.
func TestIdentityController_Mint(t *testing.T) {
	e := newCtlEnv(t)
	e.createController(t, "ctl-member", svcSponsor)
	if w := e.mintReq(t, e.sponsor, "ctl-member", `{"name":"ctl","ttl_seconds":3600}`); w.Code != http.StatusForbidden || respReason(w) != reasonIdentityControlMintTier {
		t.Errorf("a member sponsor's mint: %d %s, want 403 %s", w.Code, w.Body.String(), reasonIdentityControlMintTier)
	}
	if w := e.mintReq(t, e.sec, ctlName, `{"name":"ib","ttl_seconds":3600,"kind":"inbound"}`); w.Code != http.StatusUnprocessableEntity || respReason(w) != reasonIdentityControlInbound {
		t.Errorf("an inbound mint: %d %s, want 422 %s", w.Code, w.Body.String(), reasonIdentityControlInbound)
	}
	var minted bool
	for _, ev := range e.rows("service_identity.token.create") {
		minted = minted || ctlData(t, ev)["controller"] == true
	}
	if !minted {
		t.Error("no service_identity.token.create row carries controller true")
	}
}

// 10: a token's prefix must agree with whether its owner is a controller, whichever way it disagrees, on both surfaces.
func TestIdentityController_PrefixMatchesOwner(t *testing.T) {
	e := newCtlEnv(t)
	ageFreshSponsorships(t, e.pool)
	insert := func(name, sponsor, raw string) {
		t.Helper()
		si := e.stored(t, name)
		exp := time.Now().Add(time.Hour)
		row := types.APIToken{ID: uuid.New(), Principal: si.Principal(), Role: oidc.RoleUser, UserType: si.UserType, Groups: []string{},
			GroupsTruncated: new(bool), Name: "direct", CreatedAt: time.Now(), ExpiresAt: &exp, Kind: types.APITokenKindAPI}
		if _, err := e.st.CreateServiceToken(context.Background(), name, sponsor, apiTokenMaxPerPrincipal, row, raw); err != nil {
			t.Fatalf("insert a token of %s: %v", name, err)
		}
	}
	wdnOfController := apiTokenPrefix + strings.Repeat("a", 64)
	wdkOfOrdinary := controllerTokenPrefix + strings.Repeat("b", 64)
	insert(ctlName, ctlSponsor, wdnOfController)
	insert(ctlTarget, svcSponsor, wdkOfOrdinary)
	for what, raw := range map[string]string{"a wdn_ token of a controller": wdnOfController, "a wdk_ token of an ordinary identity": wdkOfOrdinary} {
		if _, verdict := e.verify(raw, false); verdict != tokenRefused {
			t.Errorf("%s: verdict %v, want tokenRefused", what, verdict)
		}
		if w := e.as(t, raw, http.MethodGet, "/api/v1/me", ""); w.Code != http.StatusUnauthorized {
			t.Errorf("%s on GET /me: %d, want 401", what, w.Code)
		}
	}
	if v, verdict := e.verify(e.tok, false); verdict != tokenVerified || v.service == nil || !v.service.Controller {
		t.Errorf("the controller's own wdk_ token: verdict %v, want tokenVerified", verdict)
	}
	if _, verdict := e.verify(e.tok, true); verdict != tokenRefused {
		t.Errorf("a wdk_ token on the inbound surface: verdict %v, want tokenRefused", verdict)
	}
	// The app gateway's own prefix gate takes wdn_ bearers only: a wdk_ bearer is not answered early, whichever
	// way verifyAPIToken would judge it, while a wdn_ bearer is (here a 401, as the token is unknown).
	relay := func(raw string) (answered bool, code int) {
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("Authorization", "Bearer "+raw)
		rec := httptest.NewRecorder()
		return e.h.srv.uiRelayAnsweredEarly(rec, req, uuid.New(), "app"), rec.Code
	}
	if answered, code := relay(e.tok); answered {
		t.Errorf("the app gateway answered a wdk_ bearer early with %d, want it left to the cookie path", code)
	}
	if answered, _ := relay(apiTokenPrefix + strings.Repeat("c", 64)); !answered {
		t.Error("the app gateway did not answer an unknown wdn_ bearer: the prefix gate this test relies on has moved")
	}
}

// 11: GET /me answers a controller its three routes and no reads, and its service block reads no store.
func TestIdentityController_Me(t *testing.T) {
	e := newCtlEnv(t)
	w := e.as(t, e.tok, http.MethodGet, "/api/v1/me", "")
	var body struct {
		Service meServiceReach `json:"service"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &body) != nil {
		t.Fatalf("GET /me with a controller token: %d %s, want 200", w.Code, w.Body.String())
	}
	want := []string{"DELETE /api/v1/service-identities/{name}", "GET /api/v1/me", "PATCH /api/v1/service-identities/{name}"}
	if got := body.Service; got.Name != ctlName || !slices.Equal(got.Routes, want) || len(got.Presets) != 0 || len(got.Workspaces) != 0 || got.PrewrappedPrefix != "" {
		t.Errorf("service block = %+v, want %s with routes %v and nothing else", got, ctlName, want)
	}
	if !strings.Contains(w.Body.String(), `"presets":[]`) || !strings.Contains(w.Body.String(), `"workspaces":[]`) {
		t.Errorf("presets and workspaces must be empty lists on the wire: %s", w.Body.String())
	}
	// A store that cannot be read at all still answers: the block reads nothing.
	srv := &Server{cfg: Config{Store: store.Store(nil)}}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/me", nil)
	ctlRow := types.ServiceIdentity{Name: ctlName, Sponsor: ctlSponsor, SponsorSince: time.Now(), Controller: true}
	req = req.WithContext(withServiceAdmitted(req.Context(), ctlRow, ctlRow.Sponsor, ctlRow.SponsorSince))
	if reach, err := srv.meServiceReach(req); err != nil || !slices.Equal(reach.Routes, want) {
		t.Errorf("meServiceReach with no store = %+v, %v, want the three routes", reach, err)
	}
}

// 12: a controller is no workload's identity and holds no inbound trust.
func TestIdentityController_NoBindingNoTrust(t *testing.T) {
	e := newInbEnv(t)
	e.bind(t, ctlSponsor, "https://idp.example", "", "")
	e.createController(t, ctlName, svcSponsor)
	ageFreshSponsorships(t, e.pool)
	org, err := e.st.CreateRunnerPool(context.Background(), types.RunnerPool{ID: uuid.New(), Name: "Platform", Scope: types.RunnerPoolOrganization}, "test")
	if err != nil {
		t.Fatal(err)
	}
	w := doSSO(t, e.h.srv, http.MethodPost, "/api/v1/workload-bindings", e.sec, `{"pool":"`+org.Name+`","namespace":"apps","service":"`+ctlName+`"}`)
	if w.Code != http.StatusUnprocessableEntity || respReason(w) != reasonWorkloadBindingInvalid {
		t.Errorf("a binding naming a controller: %d %s, want 422 %s", w.Code, w.Body.String(), reasonWorkloadBindingInvalid)
	}
	e.switchOn(t)
	for _, held := range []bool{false, true} {
		if held {
			t.Setenv(envGovernanceSecondHuman, "1")
		}
		w := e.createTrust(t, e.sec, trustBody("ctl-trust", ctlName, "repo:acme/x", ""))
		if w.Code != http.StatusUnprocessableEntity || respReason(w) != reasonInboundTrustControllerIdentity {
			t.Errorf("a trust on a controller (held=%v): %d %s, want 422 %s", held, w.Code, w.Body.String(), reasonInboundTrustControllerIdentity)
		}
	}
	if n := e.trustCount(t); n != 0 {
		t.Errorf("trusts after the refusals = %d, want 0", n)
	}
}

// 13: a held create of a controller shows the flag in the diff and applies it, and the base hash of an identity
// carries no controller key.
func TestIdentityController_HeldCreate(t *testing.T) {
	e := newSvcGovEnv(t)
	e.on(t)
	e.bind(t, ctlSponsor, "https://idp.example", "", "")
	w := doSSO(t, e.h.srv, http.MethodPost, "/api/v1/service-identities", e.sec, `{"name":"`+ctlName+`","sponsor":"`+ctlSponsor+`","controller":true}`)
	ch := e.held(t, w)
	if !strings.Contains(string(ch.Diff), `"controller"`) {
		t.Errorf("the diff view does not show the controller flag: %s", ch.Diff)
	}
	if w := e.decide(t, e.sec2, ch.ID); w.Code != http.StatusOK {
		t.Fatalf("approve: %d %s", w.Code, w.Body.String())
	}
	if got := e.stored(t, ctlName); !got.Controller {
		t.Errorf("the applied create is %+v, want a controller", got)
	}
	var created bool
	for _, ev := range e.audits("service_identity.create") {
		created = created || ctlData(t, ev)["controller"] == true
	}
	if !created {
		t.Error("the applied create's row does not carry controller true")
	}
	b, err := json.Marshal(serviceIdentityBaseOf(types.ServiceIdentity{Name: ctlName, Sponsor: ctlSponsor, Controller: true}))
	if err != nil || strings.Contains(string(b), "controller") {
		t.Errorf("the base of an identity controller = %s (%v), want no controller key so every base hash is unchanged", b, err)
	}
}

// 14: a controller suspended after its token was admitted has its write refused, and the target is unchanged. The
// admitted context is replayed through the handler and the store.
func TestIdentityController_ActingRowIsReadAtTheWrite(t *testing.T) {
	e := newCtlEnv(t)
	ctl := e.stored(t, ctlName)
	if w := doSSO(t, e.h.srv, http.MethodPatch, "/api/v1/service-identities/"+ctlName, e.sec, `{"suspended":true}`); w.Code != http.StatusOK {
		t.Fatalf("suspend the controller: %d %s", w.Code, w.Body.String())
	}
	ctx := withHumanIdentity(context.Background(), ctlPrin, "", oidc.RoleUser, ctl.UserType, []string{}, false)
	ctx = withServiceAdmitted(ctx, ctl, ctl.Sponsor, ctl.SponsorSince)
	rctx := chi.NewRouteContext()
	rctx.URLParams.Add("name", ctlTarget)
	ctx = context.WithValue(ctx, chi.RouteCtxKey, rctx)
	for _, method := range []string{http.MethodPatch, http.MethodDelete} {
		body := ""
		if method == http.MethodPatch {
			body = `{"suspended":true}`
		}
		rec := httptest.NewRecorder()
		e.h.srv.handleControlServiceIdentity(rec, httptest.NewRequest(method, "/api/v1/service-identities/"+ctlTarget, strings.NewReader(body)).WithContext(ctx))
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s by a controller suspended since admission: %d %s, want 401", method, rec.Code, rec.Body.String())
		}
	}
	yes := true
	_, err := e.st.UpdateServiceIdentity(store.WithActingController(context.Background(), ctlName, ctl.SponsorSince), ctlTarget,
		store.ServiceIdentityChange{Suspended: &yes, By: ctlPrin, TargetNotController: true})
	if !errors.Is(err, store.ErrIdentityDeactivated) {
		t.Errorf("the store write of a suspended controller: %v, want ErrIdentityDeactivated", err)
	}
	if got := e.stored(t, ctlTarget); got.SuspendedAt != nil || got.RetiredAt != nil {
		t.Errorf("the target changed: %+v", got)
	}
}
