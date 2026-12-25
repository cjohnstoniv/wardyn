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
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Held co-sponsor writes: an add, and a removal from an identity with a sponsor cap, wait for a second security
// admin as op put, with a payload an older server refuses. A connected server older than the co-sponsor floor
// refuses the adds, a co-sponsor's token and a co-sponsor's trust confirm.

const (
	peerCurrent = "wardynd/0.12.0-rc.1/wardyn-0-aaaa1111"
	peerOld     = "wardynd/0.11.2/wardyn-1-bbbb2222"
	thirdSub    = "sponsor3-sub"
)

// heldSponsorEnv is the co-sponsor rig with a second security admin to approve what the first proposes.
type heldSponsorEnv struct {
	coSponsorEnv
	sec2 *http.Cookie
}

func newHeldSponsorEnv(t *testing.T) heldSponsorEnv {
	t.Helper()
	e := heldSponsorEnv{coSponsorEnv: newCoSponsorEnv(t)}
	e.bind(t, "sec2", "https://idp.example", "", "")
	e.bind(t, thirdSub, "https://idp.example", "", "")
	e.sec2 = accessSession(t, "sec2", "sec2@corp.example", oidc.RoleSecurityAdmin, []string{})
	return e
}

func (e heldSponsorEnv) on(t *testing.T) { t.Setenv(envGovernanceSecondHuman, "1") }

// peers sets the database sessions the peer guard reads; none is a deployment with a single replica.
func (e heldSponsorEnv) peers(labels ...string) {
	var sessions []store.DBClientSession
	for _, l := range labels {
		sessions = append(sessions, peerSession(l))
	}
	e.h.srv.cfg.Store = overPG(apiRunsPeers{PG: e.st, sessions: sessions})
}

// capOn turns the sponsor cap on in the row; the PATCH route would refuse it, since the co-sponsor's access cannot be read here.
func (e heldSponsorEnv) capOn(t *testing.T) {
	t.Helper()
	if _, err := e.pool.Exec(context.Background(), `UPDATE service_identities SET sponsor_cap = true WHERE name = $1`, svcName); err != nil {
		t.Fatal(err)
	}
}

// held reads the pending change out of a 202, failing unless the write was held as op put.
func (e heldSponsorEnv) held(t *testing.T, w *httptest.ResponseRecorder) types.GovernanceChange {
	t.Helper()
	var body struct {
		PendingChange types.GovernanceChange `json:"pending_change"`
	}
	if w.Code != http.StatusAccepted || json.Unmarshal(w.Body.Bytes(), &body) != nil || body.PendingChange.ID == uuid.Nil {
		t.Fatalf("want the write held (202 pending_change), got %d %s", w.Code, w.Body.String())
	}
	if ch := body.PendingChange; ch.TargetKind != govKindServiceIdentity || ch.Op != "put" || ch.TargetKey != svcName {
		t.Fatalf("held change is %s %s on %s, want %s put on %s", ch.TargetKind, ch.Op, ch.TargetKey, govKindServiceIdentity, svcName)
	}
	// The payload stays server-side (never in the 202), so the change is read back from the store.
	stored, err := e.st.GetGovernanceChange(context.Background(), body.PendingChange.ID)
	if err != nil {
		t.Fatalf("read the held change: %v", err)
	}
	return stored
}

func (e heldSponsorEnv) approve(t *testing.T, as *http.Cookie, id uuid.UUID) *httptest.ResponseRecorder {
	t.Helper()
	return doSSO(t, e.h.srv, http.MethodPost, "/api/v1/governance/changes/"+id.String()+"/approve", as, "")
}

func (e heldSponsorEnv) deactivate(t *testing.T, principal string) {
	t.Helper()
	if _, err := e.pool.Exec(context.Background(), `UPDATE principal_identities SET deactivated_at = now() WHERE principal = $1`, principal); err != nil {
		t.Fatal(err)
	}
}

func payloadIs(t *testing.T, ch types.GovernanceChange, want string) {
	t.Helper()
	if !samePayload(ch.Payload, []byte(want)) {
		t.Errorf("held payload %s, want %s", ch.Payload, want)
	}
}

// An add is held as op put and changes nothing until a second security admin approves it; the approval writes the
// row, with the approver as its actor.
func TestAddSponsorHeldAsPutAndApplied(t *testing.T) {
	e := newHeldSponsorEnv(t)
	e.on(t)
	ch := e.held(t, e.add(t, svcName, svcSponsor2))
	payloadIs(t, ch, `{"add_sponsor":"`+svcSponsor2+`"}`)
	if got := coSponsorNames(e.stored(t, svcName)); len(got) != 0 {
		t.Fatalf("co-sponsors before the approval = %v, want none", got)
	}
	if w := e.approve(t, e.sec2, ch.ID); w.Code != http.StatusOK {
		t.Fatalf("approve: %d %s, want 200", w.Code, w.Body.String())
	}
	if got := coSponsorNames(e.stored(t, svcName)); len(got) != 1 || got[0] != svcSponsor2 {
		t.Errorf("co-sponsors after the approval = %v, want %s", got, svcSponsor2)
	}
	rows := e.auditRows("service_identity.sponsor.add")
	if len(rows) != 1 || rows[0].Outcome != "success" || rows[0].Actor != "sec2" || ctlData(t, rows[0])["sponsor"] != svcSponsor2 {
		t.Errorf("sponsor.add rows %+v, want one success by the approver naming %s", rows, svcSponsor2)
	}
}

// A removal is held only from an identity with the sponsor cap, and only with the second-human switch on.
func TestRemoveSponsorHeldOnlyWhenCapped(t *testing.T) {
	for _, c := range []struct {
		name         string
		capped, on   bool
		wantHeld     bool
		wantStillOne bool
	}{
		{"capped, switch on", true, true, true, true},
		{"uncapped, switch on", false, true, false, false},
		{"capped, switch off", true, false, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newHeldSponsorEnv(t)
			e.mustAdd(t, svcName, svcSponsor2)
			if c.capped {
				e.capOn(t)
			}
			if c.on {
				e.on(t)
			}
			moved := e.h.srv.sponsorMoves.next()
			w := e.remove(t, svcName, svcSponsor2)
			if woken(moved) == c.wantHeld {
				t.Errorf("open sessions re-checked = %v, want %v", c.wantHeld, !c.wantHeld)
			}
			if !c.wantHeld {
				if w.Code != http.StatusOK {
					t.Fatalf("remove: %d %s, want 200 (direct)", w.Code, w.Body.String())
				}
			} else {
				ch := e.held(t, w)
				payloadIs(t, ch, `{"remove_sponsor":"`+svcSponsor2+`"}`)
			}
			if got := len(e.stored(t, svcName).CoSponsors) == 1; got != c.wantStillOne {
				t.Errorf("co-sponsor still there = %v, want %v", got, c.wantStillOne)
			}
		})
	}
	t.Run("approved removal applies and ends nothing it should keep", func(t *testing.T) {
		e := newHeldSponsorEnv(t)
		e.mustAdd(t, svcName, svcSponsor2)
		tok := e.mustMint(t, e.sponsor2, svcName)
		e.capOn(t)
		e.on(t)
		ch := e.held(t, e.remove(t, svcName, svcSponsor2))
		moved := e.h.srv.sponsorMoves.next()
		if w := e.approve(t, e.sec2, ch.ID); w.Code != http.StatusOK {
			t.Fatalf("approve: %d %s, want 200", w.Code, w.Body.String())
		}
		if !woken(moved) {
			t.Error("the approved removal re-checked no open session")
		}
		if got := e.stored(t, svcName); len(got.CoSponsors) != 0 || got.Sponsor != svcSponsor {
			t.Errorf("after the approval: sponsor %q, co-sponsors %v, want %s alone", got.Sponsor, coSponsorNames(got), svcSponsor)
		}
		var revoked bool
		if err := e.pool.QueryRow(context.Background(), `SELECT revoked_at IS NOT NULL FROM api_tokens WHERE id = $1`, tok.ID).Scan(&revoked); err != nil || !revoked {
			t.Errorf("the removed co-sponsor's token revoked = %v (%v), want true", revoked, err)
		}
		if data := e.lastData(t, "service_identity.sponsor.remove", "success"); data["sponsor"] != svcSponsor2 || data["runs_ended"] == nil {
			t.Errorf("sponsor.remove row data %v, want sponsor %s and runs_ended", data, svcSponsor2)
		}
	})
}

// The admin token writes both directly, and each write leaves the break-glass row beside its own.
func TestSponsorWritesAdminTokenBypass(t *testing.T) {
	e := newHeldSponsorEnv(t)
	e.on(t)
	if w := do(t, e.h.srv, http.MethodPost, coSponsorPath+svcName+"/sponsors", adminToken, `{"sponsor":"`+svcSponsor2+`"}`); w.Code != http.StatusCreated {
		t.Fatalf("admin-token add: %d %s, want 201", w.Code, w.Body.String())
	}
	e.capOn(t)
	if w := do(t, e.h.srv, http.MethodDelete, coSponsorPath+svcName+"/sponsors/"+svcSponsor2, adminToken, ""); w.Code != http.StatusOK {
		t.Fatalf("admin-token removal: %d %s, want 200", w.Code, w.Body.String())
	}
	if rows := e.auditRows("governance.change.bypass"); len(rows) != 2 {
		t.Errorf("governance.change.bypass rows: %d, want 2", len(rows))
	}
}

// An older server decodes a put as a PATCH and its strict decoder refuses both names, so it cannot apply them.
func TestOlderApplyOfPutRefuses(t *testing.T) {
	for _, payload := range []string{`{"add_sponsor":"alice"}`, `{"remove_sponsor":"alice"}`} {
		var req updateServiceIdentityRequest
		if err := decodeHeldPayload(json.RawMessage(payload), &req); err == nil {
			t.Errorf("decoding %s as a PATCH succeeded, want an unknown-field error", payload)
		}
		var change serviceSponsorChange
		if err := decodeHeldPayload(json.RawMessage(payload), &change); err != nil {
			t.Errorf("decoding %s as a co-sponsor change: %v", payload, err)
		}
	}
	for _, payload := range []json.RawMessage{json.RawMessage(`{"add_sponsor":"a","remove_sponsor":"b"}`), json.RawMessage(`{}`)} {
		if _, err := applyServiceSponsorChange(nil, httptest.NewRequest(http.MethodGet, "/", nil), nil, types.GovernanceChange{Payload: payload}); err == nil {
			t.Errorf("applying %s succeeded, want a 400", payload)
		}
	}
}

// The held diff lists the co-sponsors before and after, so the approver sees who joins or leaves.
func TestHeldPutCarriesBeforeAfterCoSponsors(t *testing.T) {
	diff := func(t *testing.T, ch types.GovernanceChange) (before, after serviceIdentityDiffView, changed []string) {
		t.Helper()
		var body governanceDiffBody
		if err := json.Unmarshal(ch.Diff, &body); err != nil || json.Unmarshal(body.Before, &before) != nil || json.Unmarshal(body.After, &after) != nil {
			t.Fatalf("decode the diff %s: %v", ch.Diff, err)
		}
		return before, after, body.Changed
	}
	t.Run("add", func(t *testing.T) {
		e := newHeldSponsorEnv(t)
		e.on(t)
		before, after, changed := diff(t, e.held(t, e.add(t, svcName, svcSponsor2)))
		if len(before.CoSponsors) != 0 || !slices.Equal(after.CoSponsors, []string{svcSponsor2}) || !slices.Equal(changed, []string{"co_sponsors"}) {
			t.Errorf("add diff: before %v, after %v, changed %v, want none, [%s], [co_sponsors]", before.CoSponsors, after.CoSponsors, changed, svcSponsor2)
		}
	})
	t.Run("removal", func(t *testing.T) {
		e := newHeldSponsorEnv(t)
		e.mustAdd(t, svcName, svcSponsor2)
		e.capOn(t)
		e.on(t)
		before, after, changed := diff(t, e.held(t, e.remove(t, svcName, svcSponsor2)))
		if !slices.Equal(before.CoSponsors, []string{svcSponsor2}) || len(after.CoSponsors) != 0 || !slices.Equal(changed, []string{"co_sponsors"}) {
			t.Errorf("removal diff: before %v, after %v, changed %v, want [%s], none, [co_sponsors]", before.CoSponsors, after.CoSponsors, changed, svcSponsor2)
		}
	})
}

// Co-sponsors are on the diff view only: the base hash of every identity, a co-sponsored one included, is what it
// was before co-sponsors existed.
func TestHeldPutBaseHashUnchangedForExistingChanges(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	si := types.ServiceIdentity{Name: "bot", Sponsor: "alice", CreatedAt: at, SponsorSince: at.Add(time.Second)}
	const want = `{"name":"bot","created_at":"2026-01-02T03:04:05Z","sponsor":"alice","sponsor_since":"2026-01-02T03:04:06Z"}`
	if got := string(mustJSON(serviceIdentityBaseOf(si))); got != want {
		t.Fatalf("base of an identity = %s, want %s", got, want)
	}
	co := si
	co.CoSponsors = []types.ServiceSponsorship{{Sponsor: "bob", Since: at}}
	if got := string(mustJSON(serviceIdentityBaseOf(co))); got != want {
		t.Errorf("base of a co-sponsored identity = %s, want %s", got, want)
	}
	if computeETag(serviceIdentityBaseOf(si)) != computeETag(serviceIdentityBaseOf(co)) {
		t.Error("a co-sponsor changed the base hash")
	}
}

// While a replica older than the floor is connected, an add (direct, held and at the approval), a co-sponsor's
// token and a co-sponsor's trust confirm are refused with a 503 that names no replica; the primary sponsor's are not.
func TestAddSponsorRefusedWhilePeerTooOld(t *testing.T) {
	check := func(t *testing.T, step string, w *httptest.ResponseRecorder, reason, retry string) {
		t.Helper()
		if w.Code != http.StatusServiceUnavailable || respReason(w) != reason || w.Header().Get("Retry-After") != retry {
			t.Errorf("%s: %d %s Retry-After %q, want 503 %s %q", step, w.Code, w.Body.String(), w.Header().Get("Retry-After"), reason, retry)
		}
		if strings.Contains(w.Body.String(), "0.11.2") || strings.Contains(w.Body.String(), "wardyn-1-bbbb2222") {
			t.Errorf("%s: the refusal names a replica: %s", step, w.Body.String())
		}
	}
	t.Run("direct and held add", func(t *testing.T) {
		e := newHeldSponsorEnv(t)
		e.peers(peerCurrent, peerOld)
		check(t, "an older replica, direct add", e.add(t, svcName, svcSponsor2), reasonServiceIdentitySponsorsPeerTooOld, "60")
		e.on(t)
		check(t, "an older replica, proposed add", e.add(t, svcName, svcSponsor2), reasonServiceIdentitySponsorsPeerTooOld, "60")
		e.h.srv.cfg.Store = overPG(apiRunsPeers{PG: e.st, err: context.DeadlineExceeded})
		check(t, "unreadable sessions", e.add(t, svcName, svcSponsor2), reasonServiceIdentitySponsorsPeersUnreadable, "")
		if got := coSponsorNames(e.stored(t, svcName)); len(got) != 0 {
			t.Errorf("co-sponsors after the refusals = %v, want none", got)
		}
		if rows := e.auditRows("governance.change.propose"); len(rows) != 0 {
			t.Errorf("%d proposals after a refused add, want none", len(rows))
		}
	})
	t.Run("apply", func(t *testing.T) {
		e := newHeldSponsorEnv(t)
		e.peers(peerCurrent)
		e.on(t)
		ch := e.held(t, e.add(t, svcName, svcSponsor2))
		e.peers(peerCurrent, peerOld)
		check(t, "approval", e.approve(t, e.sec2, ch.ID), reasonServiceIdentitySponsorsPeerTooOld, "60")
		if got := coSponsorNames(e.stored(t, svcName)); len(got) != 0 {
			t.Fatalf("a refused approval added %v", got)
		}
		e.peers(peerCurrent)
		if w := e.approve(t, e.sec2, ch.ID); w.Code != http.StatusOK {
			t.Fatalf("approve once the replica is gone: %d %s, want 200", w.Code, w.Body.String())
		}
		if got := coSponsorNames(e.stored(t, svcName)); len(got) != 1 {
			t.Errorf("co-sponsors after the approval = %v, want one", got)
		}
	})
	t.Run("co-sponsor mint and confirm", func(t *testing.T) {
		e := newHeldSponsorEnv(t)
		e.mustAdd(t, svcName, svcSponsor2)
		e.peers(peerCurrent, peerOld)
		check(t, "the co-sponsor's mint", e.mintReqUnaged(t, e.sponsor2, svcName, `{"name":"ci","ttl_seconds":3600}`), reasonServiceIdentitySponsorsPeerTooOld, "60")
		confirm := coSponsorMePath + svcName + "/inbound-trusts/" + uuid.NewString() + "/confirm"
		check(t, "the co-sponsor's confirm", doSSO(t, e.h.srv, http.MethodPost, confirm, e.sponsor2, ""), reasonServiceIdentitySponsorsPeerTooOld, "60")
		if w := e.mintReqUnaged(t, e.sponsor, svcName, `{"name":"ci","ttl_seconds":3600}`); w.Code != http.StatusCreated {
			t.Errorf("the sponsor's own mint: %d %s, want 201", w.Code, w.Body.String())
		}
		if w := doSSO(t, e.h.srv, http.MethodPost, confirm, e.sponsor, ""); w.Code == http.StatusServiceUnavailable {
			t.Errorf("the sponsor's own confirm: %d %s, want no peer refusal", w.Code, w.Body.String())
		}
		// A removal only narrows the set, so it ignores the peers.
		if w := e.remove(t, svcName, svcSponsor2); w.Code != http.StatusOK {
			t.Errorf("removal with an older replica connected: %d %s, want 200", w.Code, w.Body.String())
		}
	})
}

const coSponsorMePath = "/api/v1/me/service-identities/"

// The removal an approver saw leaves B as the sponsor. When B is deactivated before the approval, the removal would
// promote someone else, so the decision is stale: no token is revoked and no sponsor row changes.
func TestHeldRemoveStaleWhenPromotionChanged(t *testing.T) {
	e := newHeldSponsorEnv(t)
	e.mustAdd(t, svcName, svcSponsor2)
	e.mustAdd(t, svcName, thirdSub)
	tok := e.mustMint(t, e.sponsor, svcName)
	e.capOn(t)
	e.on(t)
	ch := e.held(t, e.remove(t, svcName, svcSponsor))
	if reviewed, ok := reviewedSponsorOf(ch.Diff); !ok || reviewed != svcSponsor2 {
		t.Fatalf("the reviewed sponsor = %q (%v), want %s", reviewed, ok, svcSponsor2)
	}
	e.deactivate(t, svcSponsor2)
	if w := e.approve(t, e.sec2, ch.ID); w.Code != http.StatusConflict || respReason(w) != reasonGovernanceChangeStale {
		t.Fatalf("approve: %d %s, want 409 %s", w.Code, w.Body.String(), reasonGovernanceChangeStale)
	}
	got := e.stored(t, svcName)
	if got.Sponsor != svcSponsor || !slices.Equal(coSponsorNames(got), []string{svcSponsor2, thirdSub}) {
		t.Errorf("after the stale decision: sponsor %q, co-sponsors %v, want %s with %s and %s", got.Sponsor, coSponsorNames(got), svcSponsor, svcSponsor2, thirdSub)
	}
	var revoked bool
	if err := e.pool.QueryRow(context.Background(), `SELECT revoked_at IS NOT NULL FROM api_tokens WHERE id = $1`, tok.ID).Scan(&revoked); err != nil || revoked {
		t.Errorf("the sponsor's token revoked = %v (%v), want false", revoked, err)
	}
	if rows := e.auditRows("service_identity.sponsor.remove"); len(rows) != 0 {
		t.Errorf("%d sponsor.remove rows after a stale decision, want none", len(rows))
	}
}

// sponsorRunsUnreadable is the co-sponsor rig's store whose read of a service's live runs fails, so a removal's run
// sweep cannot run after the removal has committed.
type sponsorRunsUnreadable struct{ apiRunsPeers }

func (sponsorRunsUnreadable) ListNonTerminalRunsBy(context.Context, string) ([]types.AgentRun, error) {
	return nil, errors.New("the runs cannot be read")
}

func (sponsorRunsUnreadable) ListRunsToEndBy(context.Context, string) ([]types.AgentRun, error) {
	return nil, errors.New("the runs cannot be read")
}

// runsUnreadable makes the rig's run reads fail from here on.
func (e heldSponsorEnv) runsUnreadable() {
	e.h.srv.cfg.Store = overPG(sponsorRunsUnreadable{apiRunsPeers{PG: e.st, sessions: []store.DBClientSession{peerSession(peerCurrent)}}})
}

// An approved removal whose run sweep fails is applied all the same: the approval's 200 says runs_end_failed with the
// removal's remedy, and the sponsor.remove row says so too.
func TestApprovedSponsorRemovalSaysWhenItsRunsWereNotEnded(t *testing.T) {
	e := newHeldSponsorEnv(t)
	e.mustAdd(t, svcName, svcSponsor2)
	e.capOn(t)
	e.on(t)
	ch := e.held(t, e.remove(t, svcName, svcSponsor2))
	e.runsUnreadable()
	w := e.approve(t, e.sec2, ch.ID)
	var body struct {
		RunsEndFailed bool   `json:"runs_end_failed"`
		Detail        string `json:"detail"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &body) != nil || !body.RunsEndFailed || body.Detail != serviceSponsorRemovalRunsUnread {
		t.Fatalf("approve with the run sweep failing = %d %s, want 200 with runs_end_failed and %q", w.Code, w.Body.String(), serviceSponsorRemovalRunsUnread)
	}
	if got := coSponsorNames(e.stored(t, svcName)); len(got) != 0 {
		t.Errorf("co-sponsors after the approval = %v, want none", got)
	}
	if data := e.lastData(t, "service_identity.sponsor.remove", "success"); data["runs_end_failed"] != true || data["runs_left"] == nil {
		t.Errorf("sponsor.remove row data %v, want runs_end_failed and runs_left", data)
	}
}

// A direct removal whose run sweep fails has committed, and a repeat answers not-found, so its 500 names the
// removal's remedy and says runs_end_failed, and the sponsor.remove row says so too.
func TestDirectSponsorRemovalNamesTheRemedyWhenItsRunsWereNotEnded(t *testing.T) {
	e := newHeldSponsorEnv(t)
	e.mustAdd(t, svcName, svcSponsor2)
	e.runsUnreadable()
	w := e.remove(t, svcName, svcSponsor2)
	var body struct {
		Error         string `json:"error"`
		Reason        string `json:"reason"`
		RunsEndFailed bool   `json:"runs_end_failed"`
	}
	if w.Code != http.StatusInternalServerError || json.Unmarshal(w.Body.Bytes(), &body) != nil || body.Error != serviceSponsorRemovalRunsUnread ||
		body.Reason != reasonInternalError || !body.RunsEndFailed {
		t.Fatalf("remove with the run sweep failing = %d %s, want 500 %s %q with runs_end_failed", w.Code, w.Body.String(), reasonInternalError, serviceSponsorRemovalRunsUnread)
	}
	if got := coSponsorNames(e.stored(t, svcName)); len(got) != 0 {
		t.Errorf("co-sponsors after the removal = %v, want none", got)
	}
	if data := e.lastData(t, "service_identity.sponsor.remove", "success"); data["runs_end_failed"] != true || data["runs_left"] == nil {
		t.Errorf("sponsor.remove row data %v, want runs_end_failed and runs_left", data)
	}
}

// sponsorRunKillFails is the co-sponsor rig's store whose read of a run fails, so a removal's sweep lists the
// removed person's live run but cannot end it.
type sponsorRunKillFails struct{ apiRunsPeers }

func (sponsorRunKillFails) GetRun(context.Context, uuid.UUID) (types.AgentRun, error) {
	return types.AgentRun{}, errors.New("the run cannot be read")
}

// runKillFails makes the rig's kill of any run fail from here on, the run list still reading.
func (e heldSponsorEnv) runKillFails() {
	e.h.srv.cfg.Store = overPG(sponsorRunKillFails{apiRunsPeers{PG: e.st, sessions: []store.DBClientSession{peerSession(peerCurrent)}}})
}

// signedOutRun is a live run of the co-sponsor, who has since signed out, so a removal's sweep is to end it.
func (e heldSponsorEnv) signedOutRun(t *testing.T) types.AgentRun {
	t.Helper()
	run := e.coSponsorRun(t, e.sponsor2, svcSponsor2)
	if err := e.rev.RevokeSub(t.Context(), svcSponsor2); err != nil {
		t.Fatal(err)
	}
	return run
}

// A direct removal whose sweep knows the run it could not end answers 500 with the sentence that points at the
// audit row's runs_left, and that row names the run.
func TestDirectSponsorRemovalNamesTheRunsItCouldNotEnd(t *testing.T) {
	e := newHeldSponsorEnv(t)
	e.mustAdd(t, svcName, svcSponsor2)
	run := e.signedOutRun(t)
	e.runKillFails()
	w := e.remove(t, svcName, svcSponsor2)
	var body struct {
		Error         string `json:"error"`
		RunsEndFailed bool   `json:"runs_end_failed"`
	}
	if w.Code != http.StatusInternalServerError || json.Unmarshal(w.Body.Bytes(), &body) != nil || body.Error != serviceSponsorRemovalRunsNotEnded || !body.RunsEndFailed {
		t.Fatalf("remove with a run left = %d %s, want 500 %q with runs_end_failed", w.Code, w.Body.String(), serviceSponsorRemovalRunsNotEnded)
	}
	data := e.lastData(t, "service_identity.sponsor.remove", "success")
	if data["runs_end_failed"] != true || !slices.Equal(anyStrings(data["runs_left"]), []string{run.ID.String()}) {
		t.Errorf("sponsor.remove row data %v, want runs_end_failed and runs_left [%s]", data, run.ID)
	}
}

// An approved removal whose sweep knows the run it could not end answers with the sentence that points at the audit
// row's runs_left, not the one for an unreadable run list.
func TestApprovedSponsorRemovalNamesTheRunsItCouldNotEnd(t *testing.T) {
	e := newHeldSponsorEnv(t)
	e.mustAdd(t, svcName, svcSponsor2)
	run := e.signedOutRun(t)
	e.capOn(t)
	e.on(t)
	ch := e.held(t, e.remove(t, svcName, svcSponsor2))
	e.runKillFails()
	w := e.approve(t, e.sec2, ch.ID)
	var body struct {
		RunsEndFailed bool   `json:"runs_end_failed"`
		Detail        string `json:"detail"`
	}
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &body) != nil || !body.RunsEndFailed || body.Detail != serviceSponsorRemovalRunsNotEnded {
		t.Fatalf("approve with a run left = %d %s, want 200 with runs_end_failed and %q", w.Code, w.Body.String(), serviceSponsorRemovalRunsNotEnded)
	}
	data := e.lastData(t, "service_identity.sponsor.remove", "success")
	if !slices.Equal(anyStrings(data["runs_left"]), []string{run.ID.String()}) {
		t.Errorf("sponsor.remove row runs_left %v, want [%s]", data["runs_left"], run.ID)
	}
}

// capOnAfterFirstRead is the co-sponsor rig's store whose first read of an identity is followed by turnOn, as a
// PATCH turning the sponsor cap on that commits between a removal's choice of a direct write and its lock.
type capOnAfterFirstRead struct {
	apiRunsPeers
	once   sync.Once
	turnOn func()
}

func (c *capOnAfterFirstRead) GetServiceIdentity(ctx context.Context, name string) (types.ServiceIdentity, error) {
	si, err := c.PG.GetServiceIdentity(ctx, name)
	c.once.Do(c.turnOn)
	return si, err
}

// A removal that chose a direct write from an identity without the cap, and finds the cap on under the identity's
// lock, rolls back and is held as the capped removal it now is.
func TestSponsorRemovalHeldWhenTheCapTurnsOnBeforeTheLock(t *testing.T) {
	e := newHeldSponsorEnv(t)
	e.mustAdd(t, svcName, svcSponsor2)
	e.on(t)
	e.h.srv.cfg.Store = overPG(&capOnAfterFirstRead{apiRunsPeers: apiRunsPeers{PG: e.st, sessions: []store.DBClientSession{peerSession(peerCurrent)}},
		turnOn: func() { e.capOn(t) }})
	ch := e.held(t, e.remove(t, svcName, svcSponsor2))
	payloadIs(t, ch, `{"remove_sponsor":"`+svcSponsor2+`"}`)
	if got := coSponsorNames(e.stored(t, svcName)); len(got) != 1 || got[0] != svcSponsor2 {
		t.Errorf("co-sponsors while the removal is held = %v, want %s", got, svcSponsor2)
	}
	if rows := e.auditRows("service_identity.sponsor.remove"); len(rows) != 0 {
		t.Errorf("%d sponsor.remove rows for a held removal, want none", len(rows))
	}
}

// The admin token's removal that chose a direct write from an identity without the cap, and finds the cap on under the
// identity's lock, rolls back and retries as the break-glass write it is: the removal is written with its own audit row
// and the bypass row, and no approval is created.
func TestAdminTokenSponsorRemovalWrittenWhenTheCapTurnsOnBeforeTheLock(t *testing.T) {
	e := newHeldSponsorEnv(t)
	e.mustAdd(t, svcName, svcSponsor2)
	e.on(t)
	e.h.srv.cfg.Store = overPG(&capOnAfterFirstRead{apiRunsPeers: apiRunsPeers{PG: e.st, sessions: []store.DBClientSession{peerSession(peerCurrent)}},
		turnOn: func() { e.capOn(t) }})
	if w := do(t, e.h.srv, http.MethodDelete, coSponsorPath+svcName+"/sponsors/"+svcSponsor2, adminToken, ""); w.Code != http.StatusOK {
		t.Fatalf("admin-token removal: %d %s, want 200", w.Code, w.Body.String())
	}
	if got := coSponsorNames(e.stored(t, svcName)); len(got) != 0 {
		t.Errorf("co-sponsors after the removal = %v, want none", got)
	}
	if rows := e.auditRows("service_identity.sponsor.remove"); len(rows) != 1 || rows[0].Outcome != "success" || ctlData(t, rows[0])["sponsor"] != svcSponsor2 {
		t.Errorf("sponsor.remove rows %+v, want one success naming %s", rows, svcSponsor2)
	}
	if rows := e.auditRows("governance.change.bypass"); len(rows) != 1 {
		t.Errorf("governance.change.bypass rows: %d, want 1", len(rows))
	}
	if rows := e.auditRows("governance.change.propose"); len(rows) != 0 {
		t.Errorf("%d proposals for an admin-token removal, want none", len(rows))
	}
}
