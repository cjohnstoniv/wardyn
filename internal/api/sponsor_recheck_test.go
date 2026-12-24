// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"net/http"
	"net/url"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/livebus"
)

// TestSponsorsChanged_EndsAnOpenAppSocketAtOnce: a former sponsor's open app socket ends when the sponsorship does,
// long before its next tick, with one not_authorized row. A sponsor who still is one keeps theirs.
func TestSponsorsChanged_EndsAnOpenAppSocketAtOnce(t *testing.T) {
	rig := newLimitWatchRig(t)
	setSupportWatch(t, time.Hour, limitWatchWait)
	st := &sponsorUIStore{uiMemStore: rig.store}
	st.still.Store(true)
	rig.srv.cfg.Store = st
	rig.run.CreatedBy = "service:ci-bot"
	rig.store.putRun(rig.run)
	rec := rig.enter(url.Values{"run": {rig.run.ID.String()}, "app": {"code"}, "ticket": {rig.ticket(rig.run.ID, "sponsor-sub", oidc.RoleUser)}})
	var cookie *http.Cookie
	for _, c := range rec.Result().Cookies() {
		if c.Name == uiCookieName {
			cookie = c
		}
	}
	if rec.Code != http.StatusFound || cookie == nil {
		t.Fatalf("enter with a sponsor's ticket: %d %s, want 302 and a cookie", rec.Code, rec.Body.String())
	}
	conn, br := rig.upgradeSocket("code", cookie)
	if !echoes(conn, br) {
		t.Fatal("the socket carried nothing")
	}
	rig.srv.sponsorsChanged()
	if !echoes(conn, br) {
		t.Fatal("a sponsor who still is one lost the socket")
	}
	st.still.Store(false)
	rig.srv.sponsorsChanged()
	if !closesWithin(conn, br, limitWatchBound) {
		t.Fatal("the socket outlived the sponsorship")
	}
	if n := waitRows(rig.uiHarness, "ui.authorize", uiDeniedReasonNotAuthorized, 1); n != 1 {
		t.Fatalf("ui.authorize denied not_authorized rows = %d, want 1", n)
	}
}

// TestSponsorsChanged_ChecksAnOpenTerminalAtOnce: the terminal's re-check runs when a sponsorship ends, not at its
// next tick, and a refusal ends it.
func TestSponsorsChanged_ChecksAnOpenTerminalAtOnce(t *testing.T) {
	h := newUIHarness(t, okBackend())
	h.srv.authorityTest = attachAuthorityTimings{every: time.Hour, lookup: time.Second}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ended := make(chan bool, 1)
	h.srv.holdAuthorityOn(ctx, h.run.ID, testBudget(h.srv, time.Minute, time.Second),
		func(context.Context) error { return errAttachAuthorityEnded }, func(spent bool) { ended <- spent })
	h.srv.sponsorsChanged()
	select {
	case spent := <-ended:
		if spent {
			t.Error("the terminal ended on its budget, want the refusal")
		}
	case <-time.After(limitWatchBound):
		t.Fatal("the terminal was not re-checked when the sponsorship ended")
	}
}

// TestSponsorChangeNotice_WakesOtherReplicasOnly: another replica's notice wakes this one's sessions, and its own,
// already acted on, does not.
func TestSponsorChangeNotice_WakesOtherReplicasOnly(t *testing.T) {
	h := newUIHarness(t, okBackend())
	moved := h.srv.sponsorMoves.next()
	h.srv.onSponsorChangeNotice(livebus.Message{Kind: livebus.KindSponsorChange, Origin: h.srv.replicaName()})
	if woken(moved) {
		t.Error("this replica's own notice woke its sessions again")
	}
	h.srv.onSponsorChangeNotice(livebus.Message{Kind: livebus.KindSponsorChange, Origin: "another"})
	if !woken(moved) {
		t.Error("another replica's notice did not wake this one's sessions")
	}
}

func woken(moved <-chan struct{}) bool {
	select {
	case <-moved:
		return true
	default:
		return false
	}
}
