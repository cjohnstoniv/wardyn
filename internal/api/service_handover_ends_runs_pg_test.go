// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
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

func (e svcGovEnv) wantEnded(t *testing.T, run, bystander types.AgentRun, what string) {
	t.Helper()
	if got := e.runState(t, run.ID); got != types.RunKilled {
		t.Errorf("the identity's run after %s = %s, want KILLED", what, got)
	}
	if got := e.killReasons(t, run.ID); len(got) != 1 || got[0] != killReasonServiceSuspended {
		t.Errorf("run.kill rows for the identity's run after %s = %v, want one with reason %s", what, got, killReasonServiceSuspended)
	}
	if got := e.runState(t, bystander.ID); got != types.RunRunning {
		t.Errorf("another identity's run after %s = %s, want RUNNING", what, got)
	}
}

func TestPG_SponsorHandoverEndsTheIdentitysRuns(t *testing.T) {
	e := newSvcGovEnv(t)
	run, bystander := e.handoverRuns(t)

	// A PATCH that names the current sponsor moves nothing and ends nothing.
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

	if w := e.patch(t, e.sec, svcName, `{"sponsor":"`+svcSponsor2+`"}`); w.Code != http.StatusOK {
		t.Fatalf("hand-over = %d %s, want 200", w.Code, w.Body.String())
	}
	e.wantEnded(t, run, bystander, "the hand-over")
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
	e.wantEnded(t, run, bystander, "the approved hand-over")
}

// A run the hand-over's kill has not reached yet (or a store change that ends none) mints nothing: the gateway
// identity, the run identity's renewal and a revive refuse it, as a lease renewal and a resume do.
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
}
