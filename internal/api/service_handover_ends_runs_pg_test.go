// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/identity"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Handing a service identity to a new sponsor ends its running runs as a suspend does, so no run started under the
// outgoing sponsor goes on minting under the incoming one; a mint that lands before the kill does refuses such a run.

const handoverBystander = "other-bot"

// handoverRuns starts a RUNNING run of the service identity and one of a second identity the same sponsor has.
func (e svcGovEnv) handoverRuns(t *testing.T) (run, bystander types.AgentRun) {
	t.Helper()
	e.mustCreate(t, svcName, svcSponsor)
	e.mustCreate(t, handoverBystander, svcSponsor)
	run, _ = e.serviceRunRunning(t, e.mustMint(t, e.sponsor, svcName))
	bystander, _ = e.serviceRunRunning(t, e.mustMint(t, e.sponsor, handoverBystander))
	return run, bystander
}

// wantEnded asserts the identity's run is KILLED with one run.kill row naming reason, and the bystander is RUNNING.
func (e svcGovEnv) wantEnded(t *testing.T, run, bystander types.AgentRun, what, reason string) {
	t.Helper()
	if got := e.runState(t, run.ID); got != types.RunKilled {
		t.Errorf("the identity's run after %s = %s, want KILLED", what, got)
	}
	if got := e.killReasons(t, run.ID); len(got) != 1 || got[0] != reason {
		t.Errorf("run.kill rows for the identity's run after %s = %v, want one with reason %s", what, got, reason)
	}
	if got := e.runState(t, bystander.ID); got != types.RunRunning {
		t.Errorf("another identity's run after %s = %s, want RUNNING", what, got)
	}
}

func TestPG_SponsorHandoverEndsTheIdentitysRuns(t *testing.T) {
	e := newSvcGovEnv(t)
	run, bystander := e.handoverRuns(t)
	moved := e.h.srv.sponsorMoves.next()

	// A PATCH that names the current sponsor moves nothing, ends nothing and re-checks no open session.
	for _, body := range []string{`{"sponsor":"` + svcSponsor + `"}`, `{"sponsor":"` + svcSponsor + `","description":"d"}`} {
		if w := e.patch(t, e.sec, svcName, body); w.Code != http.StatusOK {
			t.Fatalf("PATCH %s = %d %s, want 200", body, w.Code, w.Body.String())
		}
	}
	if got := e.runState(t, run.ID); got != types.RunRunning {
		t.Fatalf("the identity's run after a PATCH that names its current sponsor = %s, want RUNNING", got)
	}
	if got := e.killReasons(t, run.ID); len(got) != 0 {
		t.Fatalf("run.kill rows after a no-op sponsor PATCH = %v, want none", got)
	}
	if woken(moved) {
		t.Error("a no-op sponsor PATCH re-checked the open sessions")
	}

	if w := e.patch(t, e.sec, svcName, `{"sponsor":"`+svcSponsor2+`"}`); w.Code != http.StatusOK {
		t.Fatalf("hand-over = %d %s, want 200", w.Code, w.Body.String())
	}
	if !woken(moved) {
		t.Error("the hand-over re-checked no open session")
	}
	e.wantEnded(t, run, bystander, "the hand-over", killReasonServiceSponsorChanged)
}

// A PATCH that suspends and hands over at once ends the runs as a suspend.
func TestPG_SuspendWithHandoverEndsTheRunsAsASuspend(t *testing.T) {
	e := newSvcGovEnv(t)
	run, bystander := e.handoverRuns(t)
	if w := e.patch(t, e.sec, svcName, `{"suspended":true,"sponsor":"`+svcSponsor2+`"}`); w.Code != http.StatusOK {
		t.Fatalf("suspend with hand-over = %d %s, want 200", w.Code, w.Body.String())
	}
	e.wantEnded(t, run, bystander, "the suspend with hand-over", killReasonServiceSuspended)
}

// A held hand-over ends the runs when it is approved, not while it waits; a no-op sponsor PATCH is not held and ends none.
func TestPG_HeldSponsorHandoverEndsTheIdentitysRunsOnApproval(t *testing.T) {
	e := newSvcGovEnv(t)
	run, bystander := e.handoverRuns(t)
	e.on(t)

	if w := e.patch(t, e.sec, svcName, `{"sponsor":"`+svcSponsor+`","description":"d"}`); w.Code != http.StatusOK {
		t.Fatalf("no-op sponsor PATCH with the second human on = %d %s, want 200 (not held)", w.Code, w.Body.String())
	}
	ch := e.held(t, e.patch(t, e.sec, svcName, `{"sponsor":"`+svcSponsor2+`"}`))
	if got := e.runState(t, run.ID); got != types.RunRunning {
		t.Fatalf("the identity's run while the hand-over is held = %s, want RUNNING", got)
	}
	if w := e.decide(t, e.sec2, ch.ID); w.Code != http.StatusOK {
		t.Fatalf("approve = %d %s, want 200", w.Code, w.Body.String())
	}
	e.wantEnded(t, run, bystander, "the approved hand-over", killReasonServiceSponsorChanged)
}

// A run the hand-over's kill has not reached yet (or a store change that ends none) mints nothing: the gateway
// identity, the run identity's renewal, an MCP sandbox's token and a revive refuse it, as a lease renewal and a
// resume do. The recovery and the MCP token renewal ask the same liveRunSponsor (their doors' own tests:
// TestRecover_ServiceReplayReadsStandingFirst, TestMCPRenewRefusesAHandedOverServiceRun).
func TestPG_MintsRefuseARunStartedBeforeTheHandover(t *testing.T) {
	e := newSvcEnv(t)
	e.mustCreate(t, svcName, svcSponsor)
	run, runToken := e.serviceRunRunning(t, e.mustMint(t, e.sponsor, svcName))
	claims := &identity.Claims{Sub: svcPrin, RunID: run.ID}
	renew := func() int {
		return do(t, e.h.srv, http.MethodPost, "/api/v1/internal/token/renew", runToken, "").Code
	}

	if sponsor, ref := e.h.srv.gatewayMintPerson(context.Background(), claims, run); ref != nil || sponsor != svcSponsor {
		t.Fatalf("control: gateway mint before the hand-over = %q, %+v, want the sponsor and no refusal", sponsor, ref)
	}
	if got := renew(); got != http.StatusOK {
		t.Fatalf("control: renew before the hand-over = %d, want 200", got)
	}
	if _, err := e.h.srv.mintMCPSandboxToken(context.Background(), run); err != nil {
		t.Fatalf("control: MCP sandbox token before the hand-over: %v", err)
	}

	to := svcSponsor2 // the store's change alone ends no run
	if _, err := e.st.UpdateServiceIdentity(context.Background(), svcName, store.ServiceIdentityChange{Sponsor: &to, By: "sec"}); err != nil {
		t.Fatal(err)
	}

	if _, ref := e.h.srv.gatewayMintPerson(context.Background(), claims, run); ref == nil || ref.status != http.StatusForbidden ||
		ref.reason != reasonServiceIdentityInactive || ref.msg != gatewayHandedOverMsg {
		t.Errorf("gateway mint after the hand-over: %+v, want 403 %s %q", ref, reasonServiceIdentityInactive, gatewayHandedOverMsg)
	}
	if got := renew(); got != http.StatusForbidden {
		t.Errorf("renew after the hand-over = %d, want 403", got)
	}
	var denied []string
	for _, ev := range e.h.audit.snapshot() {
		if ev.Action == "identity.renew" && ev.Outcome == "denied" {
			denied = append(denied, dataOf(t, ev)["reason"].(string))
		}
	}
	if len(denied) != 1 || denied[0] != "service_sponsor_changed" {
		t.Errorf("identity.renew denied reasons = %v, want [service_sponsor_changed]", denied)
	}
	if _, rerr := e.h.srv.reviveMintIdentity(context.Background(), run); rerr == nil || rerr.status != http.StatusConflict || rerr.reason != reasonServiceIdentityInactive {
		t.Errorf("revive after the hand-over: %+v, want 409 %s", rerr, reasonServiceIdentityInactive)
	}
	if _, err := e.h.srv.mintMCPSandboxToken(context.Background(), run); !errors.Is(err, errServiceHandedOver) {
		t.Errorf("MCP sandbox token after the hand-over: %v, want %v", err, errServiceHandedOver)
	}
}

// An identity suspended and handed over in one change (or a hand-over while suspended) gives its earlier run no
// token under the new sponsor: every door refuses it as suspended.
func TestPG_MintsRefuseASuspendedHandedOverIdentitysRun(t *testing.T) {
	e := newSvcEnv(t)
	e.mustCreate(t, svcName, svcSponsor)
	run, runToken := e.serviceRunRunning(t, e.mustMint(t, e.sponsor, svcName))
	to, suspend := svcSponsor2, true // the store's change alone ends no run
	if _, err := e.st.UpdateServiceIdentity(context.Background(), svcName, store.ServiceIdentityChange{Sponsor: &to, Suspended: &suspend, By: "sec"}); err != nil {
		t.Fatal(err)
	}

	claims := &identity.Claims{Sub: svcPrin, RunID: run.ID}
	if _, ref := e.h.srv.gatewayMintPerson(context.Background(), claims, run); ref == nil || ref.status != http.StatusForbidden || ref.msg != gatewayServiceMsg {
		t.Errorf("gateway mint: %+v, want 403 %q", ref, gatewayServiceMsg)
	}
	if w := do(t, e.h.srv, http.MethodPost, "/api/v1/internal/token/renew", runToken, ""); w.Code != http.StatusForbidden || respReason(w) != reasonServiceIdentityInactive {
		t.Errorf("renew = %d %s, want 403 %s", w.Code, w.Body.String(), reasonServiceIdentityInactive)
	}
	var denied []string
	for _, ev := range e.h.audit.snapshot() {
		if ev.Action == "identity.renew" && ev.Outcome == "denied" {
			denied = append(denied, dataOf(t, ev)["reason"].(string))
		}
	}
	if len(denied) != 1 || denied[0] != "service_identity_suspended" {
		t.Errorf("identity.renew denied reasons = %v, want [service_identity_suspended]", denied)
	}
	// The recovery and the MCP token renewal refuse what liveRunSponsor refuses, with this audit reason.
	if _, err := e.h.srv.liveRunSponsor(context.Background(), run); !errors.Is(err, errServiceSuspended) {
		t.Errorf("liveRunSponsor: %v, want %v", err, errServiceSuspended)
	} else if audit, _, refused := serviceRunRefusal(err); !refused || audit != "service_identity_suspended" {
		t.Errorf("serviceRunRefusal = %q, %v; want service_identity_suspended, refused", audit, refused)
	}
	if _, err := e.h.srv.mintMCPSandboxToken(context.Background(), run); !errors.Is(err, errServiceSuspended) {
		t.Errorf("MCP sandbox token: %v, want %v", err, errServiceSuspended)
	}
	if _, rerr := e.h.srv.reviveMintIdentity(context.Background(), run); rerr == nil || rerr.status != http.StatusConflict || rerr.reason != reasonServiceIdentityInactive {
		t.Errorf("revive: %+v, want 409 %s", rerr, reasonServiceIdentityInactive)
	}
}

// Removing the sponsor promotes a co-sponsor without moving sponsor_since, so a run started before the promotion is
// not handed over: it renews, and the gateway mint and liveRunSponsor carry the promoted sponsor.
func TestPG_MintsKeepARunStartedBeforeAPromotion(t *testing.T) {
	e := newSvcEnv(t)
	e.mustCreate(t, svcName, svcSponsor)
	run, runToken := e.serviceRunRunning(t, e.mustMint(t, e.sponsor, svcName))
	// The rig's own pool holds sessions with no release label, which the co-sponsor peer guard reads as too old.
	e.h.srv.cfg.Store = overPG(apiRunsPeers{PG: e.st, sessions: []store.DBClientSession{peerSession("wardynd/0.12.0-rc.1/wardyn-0-aaaa1111")}})
	if w := doSSO(t, e.h.srv, http.MethodPost, "/api/v1/service-identities/"+svcName+"/sponsors", e.sec, `{"sponsor":"`+svcSponsor2+`"}`); w.Code != http.StatusCreated {
		t.Fatalf("add the co-sponsor = %d %s, want 201", w.Code, w.Body.String())
	}
	if w := doSSO(t, e.h.srv, http.MethodDelete, "/api/v1/service-identities/"+svcName+"/sponsors/"+svcSponsor, e.sec, ""); w.Code != http.StatusOK {
		t.Fatalf("remove the sponsor = %d %s, want 200", w.Code, w.Body.String())
	}
	if got := e.runState(t, run.ID); got != types.RunRunning {
		t.Fatalf("the run after the promotion = %s, want RUNNING", got)
	}
	claims := &identity.Claims{Sub: svcPrin, RunID: run.ID}
	if sponsor, ref := e.h.srv.gatewayMintPerson(context.Background(), claims, run); ref != nil || sponsor != svcSponsor2 {
		t.Errorf("gateway mint after the promotion = %q, %+v, want %s and no refusal", sponsor, ref, svcSponsor2)
	}
	if got := do(t, e.h.srv, http.MethodPost, "/api/v1/internal/token/renew", runToken, "").Code; got != http.StatusOK {
		t.Errorf("renew after the promotion = %d, want 200", got)
	}
	if sponsor, err := e.h.srv.liveRunSponsor(context.Background(), run); err != nil || sponsor != svcSponsor2 {
		t.Errorf("liveRunSponsor after the promotion = %q, %v, want %s", sponsor, err, svcSponsor2)
	}
}
