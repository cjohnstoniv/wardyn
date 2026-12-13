// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The co-sponsor routes of a service identity and what they change on the routes beside them: an added person
// mints and lists tokens, keeps the identity active, and a removal ends their tokens and, once they have signed
// out, their runs.

const coSponsorPath = "/api/v1/service-identities/"

// coSponsorEnv is svcEnv with the identity svcName, sponsored by svcSponsor and aged, so a co-sponsor row granted
// under its sponsorship is never moved by a later mint's aging of fresh sponsorships.
type coSponsorEnv struct{ svcEnv }

func newCoSponsorEnv(t *testing.T) coSponsorEnv {
	t.Helper()
	e := coSponsorEnv{svcEnv: newSvcEnv(t)}
	e.mustCreate(t, svcName, svcSponsor)
	ageSponsorships(t, e.pool)
	// The rig's own pool holds sessions with no release label, which the co-sponsor peer guard reads as too old.
	e.h.srv.cfg.Store = overPG(apiRunsPeers{PG: e.st, sessions: []store.DBClientSession{peerSession("wardynd/0.12.0-rc.1/wardyn-0-aaaa1111")}})
	return e
}

// add has the security admin add person; the new co-sponsor's own mint is later than the row.
func (e coSponsorEnv) add(t *testing.T, name, person string) *httptest.ResponseRecorder {
	t.Helper()
	w := doSSO(t, e.h.srv, http.MethodPost, coSponsorPath+name+"/sponsors", e.sec, `{"sponsor":`+string(mustJSON(person))+`}`)
	time.Sleep(25 * time.Millisecond)
	return w
}

// remove has the security admin remove the person whose path segment is segment, already escaped.
func (e coSponsorEnv) remove(t *testing.T, name, segment string) *httptest.ResponseRecorder {
	t.Helper()
	return doSSO(t, e.h.srv, http.MethodDelete, coSponsorPath+name+"/sponsors/"+segment, e.sec, "")
}

func (e coSponsorEnv) mustAdd(t *testing.T, name, person string) types.ServiceIdentity {
	t.Helper()
	w := e.add(t, name, person)
	var si types.ServiceIdentity
	if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &si) != nil {
		t.Fatalf("add %s as a co-sponsor: %d %s, want 201", person, w.Code, w.Body.String())
	}
	return si
}

func (e coSponsorEnv) stored(t *testing.T, name string) types.ServiceIdentity {
	t.Helper()
	si, err := e.st.GetServiceIdentity(context.Background(), name)
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return si
}

func coSponsorNames(si types.ServiceIdentity) []string {
	var out []string
	for _, c := range si.CoSponsors {
		out = append(out, c.Sponsor)
	}
	return out
}

// lastData is the decoded data of the newest row of action, outcome included in the match.
func (e coSponsorEnv) lastData(t *testing.T, action, outcome string) map[string]any {
	t.Helper()
	rows := e.auditRows(action)
	for i := len(rows) - 1; i >= 0; i-- {
		if rows[i].Outcome == outcome {
			return ctlData(t, rows[i])
		}
	}
	t.Fatalf("no %s row with outcome %s in %d rows", action, outcome, len(rows))
	return nil
}

// A controller's token, and an ordinary service's, are refused at both routes by the allow-lists, and nothing changes.
func TestControllerTokenRefusedAtSponsorRoutes(t *testing.T) {
	e := newCtlEnv(t)
	plain := e.mustMint(t, e.sponsor, ctlTarget)
	for _, tok := range []string{e.tok, plain.Token} {
		for _, c := range []struct{ method, path, body string }{
			{http.MethodPost, coSponsorPath + ctlTarget + "/sponsors", `{"sponsor":"` + svcSponsor2 + `"}`},
			{http.MethodDelete, coSponsorPath + ctlTarget + "/sponsors/" + svcSponsor, ""},
		} {
			w := e.as(t, tok, c.method, c.path, c.body)
			if w.Code != http.StatusForbidden || respReason(w) != "service_scope" {
				t.Errorf("%s %s by a service token: %d %s, want 403 service_scope", c.method, c.path, w.Code, w.Body.String())
			}
		}
	}
	if got := e.stored(t, ctlTarget); got.Sponsor != svcSponsor || len(got.CoSponsors) != 0 {
		t.Errorf("after the refused calls the identity is %+v, want %s alone", got, svcSponsor)
	}
}

// A co-sponsor mints, lists and revokes the identity's tokens, a token's JSON shows who minted it, and a person who
// is no sponsor still gets the missing identity's answer.
func TestCoSponsorMintsAndListsTokens(t *testing.T) {
	e := newCoSponsorEnv(t)
	if si := e.mustAdd(t, svcName, svcSponsor2); len(si.CoSponsors) != 1 || si.CoSponsors[0].Sponsor != svcSponsor2 {
		t.Fatalf("the add answered %+v, want %s as its one co-sponsor", si, svcSponsor2)
	}
	tok := e.mustMint(t, e.sponsor2, svcName)
	if tok.Sponsor != svcSponsor2 {
		t.Errorf("the co-sponsor's token records sponsor %q, want %s", tok.Sponsor, svcSponsor2)
	}
	if w := e.as(t, tok.Token, http.MethodGet, "/api/v1/me", ""); w.Code != http.StatusOK {
		t.Errorf("the co-sponsor's token: GET /me = %d (auth.fail %q), want 200", w.Code, e.lastAuthFail())
	}
	own := e.mustMint(t, e.sponsor, svcName)
	for _, as := range []*http.Cookie{e.sponsor, e.sponsor2} {
		w := doSSO(t, e.h.srv, http.MethodGet, "/api/v1/me/service-identities/"+svcName+"/tokens", as, "")
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), tok.ID.String()) || !strings.Contains(w.Body.String(), own.ID.String()) {
			t.Errorf("token list as a sponsor: %d %s, want both tokens", w.Code, w.Body.String())
		}
		w = doSSO(t, e.h.srv, http.MethodGet, "/api/v1/me/service-identities", as, "")
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), svcName) {
			t.Errorf("GET /me/service-identities as a sponsor: %d %s, want the identity listed", w.Code, w.Body.String())
		}
	}
	if w := doSSO(t, e.h.srv, http.MethodDelete, "/api/v1/me/service-identities/"+svcName+"/tokens/"+own.ID.String(), e.sponsor2, ""); w.Code != http.StatusNoContent {
		t.Errorf("a co-sponsor revokes the sponsor's token: %d %s, want 204", w.Code, w.Body.String())
	}
	if w := e.mintReq(t, e.other, svcName, `{"name":"x"}`); w.Code != http.StatusNotFound || respReason(w) != reasonServiceIdentityNotFound {
		t.Errorf("a non-sponsor's mint: %d %s, want 404 %s", w.Code, w.Body.String(), reasonServiceIdentityNotFound)
	}
}

// The identity stays active while any sponsor's session is live, and a sponsor whose session is cut may not mint
// while the other still can.
func TestStateActiveWhileAnySponsorLive(t *testing.T) {
	e := newCoSponsorEnv(t)
	e.mustAdd(t, svcName, svcSponsor2)
	state := func() types.ServiceIdentityState {
		t.Helper()
		w := doSSO(t, e.h.srv, http.MethodGet, coSponsorPath+svcName, e.sec, "")
		var si types.ServiceIdentity
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &si) != nil {
			t.Fatalf("GET the identity: %d %s", w.Code, w.Body.String())
		}
		return si.State
	}
	if got := state(); got != types.ServiceIdentityActive {
		t.Fatalf("state with both sponsors signed in = %q, want active", got)
	}
	// A cut before now does not revoke a session issued at now, so the sponsors are taken away by deactivation, one
	// at a time.
	deactivate := func(who string) {
		t.Helper()
		if _, err := e.pool.Exec(t.Context(), `UPDATE principal_identities SET deactivated_at = now() WHERE principal = $1`, who); err != nil {
			t.Fatal(err)
		}
	}
	deactivate(svcSponsor)
	if got := state(); got != types.ServiceIdentityActive {
		t.Errorf("state with the sponsor deactivated and the co-sponsor live = %q, want active", got)
	}
	if w := e.mintReq(t, e.sponsor2, svcName, `{"name":"ci","ttl_seconds":3600}`); w.Code != http.StatusCreated {
		t.Errorf("the live co-sponsor's mint: %d %s, want 201", w.Code, w.Body.String())
	}
	deactivate(svcSponsor2)
	if got := state(); got != types.ServiceIdentitySponsorInactive {
		t.Errorf("state with every sponsor cut = %q, want %q", got, types.ServiceIdentitySponsorInactive)
	}
}

// On a capped identity a person whose access cannot be read is refused, the answer carries the cause, and the denied
// row names them.
func TestAddRefusedWhenCapUnresolvable(t *testing.T) {
	e := newSvcEnv(t)
	// The rig's own pool holds sessions with no release label, which the co-sponsor peer guard reads as too old.
	e.h.srv.cfg.Store = overPG(apiRunsPeers{PG: e.st, sessions: []store.DBClientSession{peerSession("wardynd/0.12.0-rc.1/wardyn-0-aaaa1111")}})
	w := doSSO(t, e.h.srv, http.MethodPost, "/api/v1/service-identities", e.sec, `{"name":"`+svcName+`","sponsor":"`+svcSponsor+`","sponsor_cap":true}`)
	if w.Code != http.StatusCreated {
		t.Fatalf("create a capped identity: %d %s", w.Code, w.Body.String())
	}
	// svcSponsor2 is bound but has no recorded sign-in.
	w = coSponsorEnv{svcEnv: e}.add(t, svcName, svcSponsor2)
	var body struct{ Reason, Detail string }
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != http.StatusUnprocessableEntity ||
		body.Reason != reasonServiceIdentitySponsorCapUnresolved || body.Detail != sponsorCauseNoSignIn {
		t.Fatalf("add of an unreadable person: %d %s, want 422 %s with detail %s", w.Code, w.Body.String(), reasonServiceIdentitySponsorCapUnresolved, sponsorCauseNoSignIn)
	}
	got := coSponsorEnv{svcEnv: e}.lastData(t, "service_identity.sponsor.add", "denied")
	if got["reason"] != reasonServiceIdentitySponsorCapUnresolved || got["cause"] != sponsorCauseNoSignIn || got["sponsor_blocking"] != svcSponsor2 {
		t.Errorf("the denied row's data = %v, want the reason, cause %s and sponsor_blocking %s", got, sponsorCauseNoSignIn, svcSponsor2)
	}
	if si := (coSponsorEnv{svcEnv: e}).stored(t, svcName); len(si.CoSponsors) != 0 {
		t.Errorf("the refused add left co-sponsors %v", coSponsorNames(si))
	}
}

// capTurnsOnBeforeTheFirstWrite turns the identity's sponsor cap on just before the first governance write, as a
// PATCH would between a route's admission read and its locked write.
type capTurnsOnBeforeTheFirstWrite struct {
	apiRunsPeers
	name string
	done *bool
}

func (s capTurnsOnBeforeTheFirstWrite) WriteGovernance(ctx context.Context, fn func(store.Querier) error) error {
	if !*s.done {
		*s.done = true
		if _, err := s.PG.Pool.Exec(ctx, `UPDATE service_identities SET sponsor_cap = true WHERE name = $1`, s.name); err != nil {
			return err
		}
	}
	return s.PG.WriteGovernance(ctx, fn)
}

// An add admitted while the cap was off is rolled back when the cap is on in the locked row, and is admitted again
// against the cap: an unreadable person is refused 422 and the sponsors stay as they were.
func TestAddAdmittedAgainWhenTheCapTurnsOnMidWrite(t *testing.T) {
	e := newCoSponsorEnv(t)
	done := false
	e.h.srv.cfg.Store = overPG(capTurnsOnBeforeTheFirstWrite{
		apiRunsPeers: apiRunsPeers{PG: e.st, sessions: []store.DBClientSession{peerSession("wardynd/0.12.0-rc.1/wardyn-0-aaaa1111")}},
		name:         svcName, done: &done})
	w := e.add(t, svcName, svcSponsor2)
	if w.Code != http.StatusUnprocessableEntity || errorReason(w) != reasonServiceIdentitySponsorCapUnresolved {
		t.Fatalf("add during a cap turn-on: %d %s, want 422 %s", w.Code, w.Body.String(), reasonServiceIdentitySponsorCapUnresolved)
	}
	if si := e.stored(t, svcName); len(si.CoSponsors) != 0 || !si.SponsorCap {
		t.Errorf("stored identity: co-sponsors %v cap %v, want none and the cap on", coSponsorNames(si), si.SponsorCap)
	}
}

// addsACoSponsorAfterTheFirstRead adds person as a co-sponsor of the identity just after the first read of it, as a
// direct add would between a PATCH's check of the co-sponsors and its write.
type addsACoSponsorAfterTheFirstRead struct {
	apiRunsPeers
	name, person string
	done         *bool
}

func (s addsACoSponsorAfterTheFirstRead) GetServiceIdentity(ctx context.Context, name string) (types.ServiceIdentity, error) {
	si, err := s.PG.GetServiceIdentity(ctx, name)
	if err != nil || *s.done || name != s.name {
		return si, err
	}
	*s.done = true
	err = s.PG.WriteGovernance(ctx, func(q store.Querier) error {
		_, err := store.AddServiceIdentitySponsorQ(ctx, q, s.name, s.person)
		return err
	})
	return si, err
}

// A PATCH that turns the cap on commits only against the co-sponsors it checked: one added after the check makes it
// a 409, and the identity keeps the cap off with the new co-sponsor.
func TestCapTurnOnRefusedWhenACoSponsorIsAddedAfterTheCheck(t *testing.T) {
	e := newCoSponsorEnv(t)
	done := false
	e.h.srv.cfg.Store = overPG(addsACoSponsorAfterTheFirstRead{
		apiRunsPeers: apiRunsPeers{PG: e.st, sessions: []store.DBClientSession{peerSession("wardynd/0.12.0-rc.1/wardyn-0-aaaa1111")}},
		name:         svcName, person: svcSponsor2, done: &done})
	w := doSSO(t, e.h.srv, http.MethodPatch, coSponsorPath+svcName, e.sec, `{"sponsor_cap":true}`)
	if w.Code != http.StatusConflict || errorReason(w) != reasonServiceIdentitySponsorsChanged {
		t.Fatalf("turn the cap on after a co-sponsor was added: %d %s, want 409 %s", w.Code, w.Body.String(), reasonServiceIdentitySponsorsChanged)
	}
	if si := e.stored(t, svcName); si.SponsorCap || len(si.CoSponsors) != 1 {
		t.Errorf("stored identity: cap %v, co-sponsors %v, want the cap off and the one added co-sponsor", si.SponsorCap, coSponsorNames(si))
	}
	if w := doSSO(t, e.h.srv, http.MethodPatch, coSponsorPath+svcName, e.sec, `{"sponsor_cap":true}`); w.Code != http.StatusUnprocessableEntity ||
		errorReason(w) != reasonServiceIdentitySponsorCapUnresolved {
		t.Errorf("the same PATCH sent again: %d %s, want 422 %s", w.Code, w.Body.String(), reasonServiceIdentitySponsorCapUnresolved)
	}
}

// A PATCH turning the cap on is refused while a co-sponsor's access cannot be read, the answer names no one and
// the denied row names the co-sponsor; an identity with no co-sponsor turns it on as before.
func TestCapTurnOnRefusedWhileCoSponsorUnresolvable(t *testing.T) {
	e := newCoSponsorEnv(t)
	e.mustAdd(t, svcName, svcSponsor2)
	w := doSSO(t, e.h.srv, http.MethodPatch, coSponsorPath+svcName, e.sec, `{"sponsor_cap":true}`)
	var body struct{ Error, Reason string }
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil || w.Code != http.StatusUnprocessableEntity || body.Reason != reasonServiceIdentitySponsorCapUnresolved {
		t.Fatalf("turn the cap on with an unreadable co-sponsor: %d %s, want 422 %s", w.Code, w.Body.String(), reasonServiceIdentitySponsorCapUnresolved)
	}
	if strings.Contains(w.Body.String(), svcSponsor2) || strings.Contains(w.Body.String(), svcSponsor) {
		t.Errorf("the answer %s names a sponsor", w.Body.String())
	}
	got := e.lastData(t, "service_identity.update", "denied")
	if got["reason"] != reasonServiceIdentitySponsorCapUnresolved || got["cause"] != sponsorCauseNoSignIn || got["sponsor_blocking"] != svcSponsor2 {
		t.Errorf("the denied row's data = %v, want the reason, cause %s and sponsor_blocking %s", got, sponsorCauseNoSignIn, svcSponsor2)
	}
	if e.stored(t, svcName).SponsorCap {
		t.Error("the refused PATCH turned the cap on")
	}
	e.mustCreate(t, "alone-bot", svcSponsor)
	if w := doSSO(t, e.h.srv, http.MethodPatch, coSponsorPath+"alone-bot", e.sec, `{"sponsor_cap":true}`); w.Code != http.StatusOK {
		t.Errorf("turn the cap on with no co-sponsor: %d %s, want 200 as before", w.Code, w.Body.String())
	}
}

// A PATCH that turns the cap on and hands the identity to another sponsor does not read the co-sponsors, since the
// hand-over ends them; one that names the current sponsor hands nothing over and still reads them.
func TestCapTurnOnWithAHandOverSkipsTheCoSponsors(t *testing.T) {
	e := newCoSponsorEnv(t)
	e.mustAdd(t, svcName, svcSponsor2)
	if w := doSSO(t, e.h.srv, http.MethodPatch, coSponsorPath+svcName, e.sec, `{"sponsor":"`+svcSponsor+`","sponsor_cap":true}`); w.Code != http.StatusUnprocessableEntity ||
		respReason(w) != reasonServiceIdentitySponsorCapUnresolved {
		t.Fatalf("turn the cap on naming the current sponsor: %d %s, want 422 %s", w.Code, w.Body.String(), reasonServiceIdentitySponsorCapUnresolved)
	}
	w := doSSO(t, e.h.srv, http.MethodPatch, coSponsorPath+svcName, e.sec, `{"sponsor":"`+svcSponsor2+`","sponsor_cap":true}`)
	if w.Code != http.StatusOK {
		t.Fatalf("turn the cap on with a hand-over: %d %s, want 200", w.Code, w.Body.String())
	}
	got := e.stored(t, svcName)
	if !got.SponsorCap || got.Sponsor != svcSponsor2 || len(got.CoSponsors) != 0 {
		t.Errorf("after the PATCH: cap %v, sponsor %q, co-sponsors %v, want the cap on, %s and none", got.SponsorCap, got.Sponsor, coSponsorNames(got), svcSponsor2)
	}
	if rows := e.auditRows("service_identity.update"); len(rows) == 0 || rows[len(rows)-1].Outcome != "success" {
		t.Errorf("service_identity.update rows %+v, want the last one a success", rows)
	}
}

// Adding a co-sponsor to an identity that already has the most is refused, and adds no one.
func TestAddSponsorPastTheLimitRefused(t *testing.T) {
	e := newCoSponsorEnv(t)
	for i := range types.MaxServiceCoSponsors {
		person := fmt.Sprintf("limit-sub-%d", i)
		e.bind(t, person, "https://idp.example", "", "")
		e.mustAdd(t, svcName, person)
	}
	e.bind(t, "limit-sub-over", "https://idp.example", "", "")
	w := e.add(t, svcName, "limit-sub-over")
	if w.Code != http.StatusUnprocessableEntity || respReason(w) != reasonServiceIdentitySponsorLimit {
		t.Fatalf("add past the limit: %d %s, want 422 %s", w.Code, w.Body.String(), reasonServiceIdentitySponsorLimit)
	}
	if got := coSponsorNames(e.stored(t, svcName)); len(got) != types.MaxServiceCoSponsors || slices.Contains(got, "limit-sub-over") {
		t.Errorf("co-sponsors after the refusal = %v, want the %d added before it", got, types.MaxServiceCoSponsors)
	}
}

// A principal with a '/' or a '|' in it, percent-encoded in the path, is the one removed.
func TestRemoveSponsorPathUnescaped(t *testing.T) {
	e := newCoSponsorEnv(t)
	const person = "auth0|team/ops"
	e.bind(t, person, "https://idp.example", "", "")
	e.mustAdd(t, svcName, person)
	if got := coSponsorNames(e.stored(t, svcName)); len(got) != 1 || got[0] != person {
		t.Fatalf("co-sponsors after the add = %v, want %q", got, person)
	}
	w := e.remove(t, svcName, "auth0%7Cteam%2Fops")
	if w.Code != http.StatusOK {
		t.Fatalf("remove %q: %d %s, want 200", person, w.Code, w.Body.String())
	}
	if got := coSponsorNames(e.stored(t, svcName)); len(got) != 0 {
		t.Errorf("co-sponsors after the remove = %v, want none", got)
	}
	if data := e.lastData(t, "service_identity.sponsor.remove", "success"); data["sponsor"] != person {
		t.Errorf("the remove row names %v, want %q", data["sponsor"], person)
	}
}

// Each store refusal has its own reason and status.
func TestSponsorRoutesAnswerEachRefusal(t *testing.T) {
	e := newCoSponsorEnv(t)
	e.mustAdd(t, svcName, svcSponsor2)
	for _, c := range []struct {
		name, method, path, body string
		status                   int
		reason                   string
	}{
		{"already the sponsor", http.MethodPost, "/sponsors", `{"sponsor":"` + svcSponsor + `"}`, http.StatusConflict, reasonServiceIdentitySponsorExists},
		{"already a co-sponsor", http.MethodPost, "/sponsors", `{"sponsor":"` + svcSponsor2 + `"}`, http.StatusConflict, reasonServiceIdentitySponsorExists},
		{"unbound person", http.MethodPost, "/sponsors", `{"sponsor":"nobody-sub"}`, http.StatusUnprocessableEntity, reasonServiceIdentitySponsorInvalid},
		{"service principal", http.MethodPost, "/sponsors", `{"sponsor":"service:other"}`, http.StatusUnprocessableEntity, reasonServiceIdentitySponsorInvalid},
		{"unknown field", http.MethodPost, "/sponsors", `{"sponsor":"x","extra":1}`, http.StatusBadRequest, reasonInvalidRequestBody},
		{"not a sponsor", http.MethodDelete, "/sponsors/other-sub", "", http.StatusNotFound, reasonServiceIdentitySponsorNotFound},
	} {
		w := doSSO(t, e.h.srv, c.method, coSponsorPath+svcName+c.path, e.sec, c.body)
		if w.Code != c.status || respReason(w) != c.reason {
			t.Errorf("%s: %d %s, want %d %s", c.name, w.Code, w.Body.String(), c.status, c.reason)
		}
	}
	if w := doSSO(t, e.h.srv, http.MethodPost, coSponsorPath+"missing-bot/sponsors", e.sec, `{"sponsor":"`+svcSponsor2+`"}`); w.Code != http.StatusNotFound || respReason(w) != reasonServiceIdentityNotFound {
		t.Errorf("add to a missing identity: %d %s, want 404 %s", w.Code, w.Body.String(), reasonServiceIdentityNotFound)
	}
	if w := doSSO(t, e.h.srv, http.MethodPost, coSponsorPath+svcName+"/sponsors", e.mem, `{"sponsor":"`+svcSponsor2+`"}`); w.Code != http.StatusForbidden {
		t.Errorf("a member's add: %d, want 403", w.Code)
	}
	// Removing the sponsor promotes the co-sponsor; with no one left to take over, the next removal is refused.
	w := e.remove(t, svcName, svcSponsor)
	var after types.ServiceIdentity
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &after) != nil || after.Sponsor != svcSponsor2 || len(after.CoSponsors) != 0 {
		t.Fatalf("remove the sponsor: %d %s, want 200 with %s as the sponsor", w.Code, w.Body.String(), svcSponsor2)
	}
	if data := e.lastData(t, "service_identity.sponsor.remove", "success"); data["sponsor"] != svcSponsor || data["sponsor_to"] != svcSponsor2 {
		t.Errorf("the remove row's data = %v, want sponsor %s and sponsor_to %s", data, svcSponsor, svcSponsor2)
	}
	if w := e.remove(t, svcName, svcSponsor2); w.Code != http.StatusConflict || respReason(w) != reasonServiceIdentitySponsorLast {
		t.Errorf("remove the last sponsor: %d %s, want 409 %s", w.Code, w.Body.String(), reasonServiceIdentitySponsorLast)
	}
}

// coSponsorRun is a running run the co-sponsor's token started, whose recorded author is the co-sponsor.
func (e coSponsorEnv) coSponsorRun(t *testing.T, as *http.Cookie, author string) types.AgentRun {
	t.Helper()
	run, _ := e.serviceRunRunning(t, e.mustMint(t, as, svcName))
	if run.HumanAuthor != author {
		t.Fatalf("the run's author = %q, want %q", run.HumanAuthor, author)
	}
	return run
}

func (e coSponsorEnv) runState(t *testing.T, run types.AgentRun) types.RunState {
	t.Helper()
	got, err := e.st.GetRun(context.Background(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	return got.State
}

// A co-sponsor who has signed out loses their runs at the removal, with a run.kill row of the sponsor-inactive
// reason, and the sponsor's own run carries on.
func TestRemoveEndsRunsOfSignedOutSponsor(t *testing.T) {
	e := newCoSponsorEnv(t)
	e.mustAdd(t, svcName, svcSponsor2)
	theirs, bystander := e.coSponsorRun(t, e.sponsor2, svcSponsor2), e.coSponsorRun(t, e.sponsor, svcSponsor)
	if err := e.rev.RevokeSub(t.Context(), svcSponsor2); err != nil {
		t.Fatal(err)
	}
	if w := e.remove(t, svcName, svcSponsor2); w.Code != http.StatusOK {
		t.Fatalf("remove the signed-out co-sponsor: %d %s, want 200", w.Code, w.Body.String())
	}
	if got := e.runState(t, theirs); got != types.RunKilled {
		t.Errorf("the signed-out co-sponsor's run is %s, want KILLED", got)
	}
	if got := e.runState(t, bystander); got != types.RunRunning {
		t.Errorf("the sponsor's run is %s, want RUNNING", got)
	}
	data := e.lastData(t, "service_identity.sponsor.remove", "success")
	if data["runs_ended"] != float64(1) || data["tokens_revoked"] != float64(1) {
		t.Errorf("the remove row's data = %v, want runs_ended 1 and tokens_revoked 1", data)
	}
	var killed bool
	for _, ev := range e.auditRows("run.kill") {
		killed = killed || (ctlData(t, ev)["reason"] == killReasonServiceSponsorInactive && ev.Actor == "sec")
	}
	if !killed {
		t.Errorf("no run.kill row by sec with reason %s", killReasonServiceSponsorInactive)
	}
}

// A co-sponsor whose session is live loses only their tokens; their runs carry on under the sponsor.
func TestRemoveKeepsRunsOfLiveSponsor(t *testing.T) {
	e := newCoSponsorEnv(t)
	e.mustAdd(t, svcName, svcSponsor2)
	theirs := e.coSponsorRun(t, e.sponsor2, svcSponsor2)
	if w := e.remove(t, svcName, svcSponsor2); w.Code != http.StatusOK {
		t.Fatalf("remove the live co-sponsor: %d %s, want 200", w.Code, w.Body.String())
	}
	if got := e.runState(t, theirs); got != types.RunRunning {
		t.Errorf("the live co-sponsor's run is %s, want RUNNING", got)
	}
	data := e.lastData(t, "service_identity.sponsor.remove", "success")
	if data["runs_ended"] != float64(0) || data["tokens_revoked"] != float64(1) {
		t.Errorf("the remove row's data = %v, want runs_ended 0 and tokens_revoked 1", data)
	}
	if w := doSSO(t, e.h.srv, http.MethodGet, "/api/v1/me/service-identities/"+svcName+"/tokens", e.sponsor2, ""); w.Code != http.StatusNotFound {
		t.Errorf("the removed co-sponsor lists tokens: %d, want 404", w.Code)
	}
}

// The PATCH and retire answers carry the co-sponsors, and a hand-over, which ends them, carries none.
func TestPatchAnswerCarriesCoSponsors(t *testing.T) {
	e := newCoSponsorEnv(t)
	e.mustAdd(t, svcName, svcSponsor2)
	answer := func(w *httptest.ResponseRecorder) types.ServiceIdentity {
		t.Helper()
		var si types.ServiceIdentity
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &si) != nil {
			t.Fatalf("answer: %d %s, want 200", w.Code, w.Body.String())
		}
		return si
	}
	if got := coSponsorNames(answer(doSSO(t, e.h.srv, http.MethodPatch, coSponsorPath+svcName, e.sec, `{"description":"renamed"}`))); len(got) != 1 || got[0] != svcSponsor2 {
		t.Errorf("the PATCH answer's co-sponsors = %v, want %s", got, svcSponsor2)
	}
	if got := coSponsorNames(answer(doSSO(t, e.h.srv, http.MethodGet, coSponsorPath+svcName, e.sec, ""))); len(got) != 1 || got[0] != svcSponsor2 {
		t.Errorf("the GET answer's co-sponsors = %v, want %s", got, svcSponsor2)
	}
	if got := coSponsorNames(answer(doSSO(t, e.h.srv, http.MethodDelete, coSponsorPath+svcName, e.sec, ""))); len(got) != 1 || got[0] != svcSponsor2 {
		t.Errorf("the retire answer's co-sponsors = %v, want %s", got, svcSponsor2)
	}
	e.mustCreate(t, "hand-bot", svcSponsor)
	ageSponsorships(t, e.pool)
	e.mustAdd(t, "hand-bot", svcSponsor2)
	if got := coSponsorNames(answer(doSSO(t, e.h.srv, http.MethodPatch, coSponsorPath+"hand-bot", e.sec, `{"sponsor":"`+svcSponsor2+`"}`))); len(got) != 0 {
		t.Errorf("the hand-over answer's co-sponsors = %v, want none", got)
	}
}
