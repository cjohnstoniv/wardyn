// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"net/http"
	"testing"
)

// A portal suspension by the admin route cuts the sessions this replica reuses once, and records one suspend
// observation; a resume of the same suspension (the sweeper's) records none and cuts nothing again.
func TestPortalSuspensionObserves_PG(t *testing.T) {
	l := newPortalLife(t)
	principal, _ := l.signIn(t, "u1")
	id := l.ident(t, principal).ID
	holds := warmReusedSessions(l.h.srv)

	if w := l.post(t, l.admin, principal, "suspend", ""); w.Code != http.StatusOK {
		t.Fatalf("suspend = %d %s", w.Code, w.Body.String())
	}
	if holds() {
		t.Error("a cache still holds a session after the suspension")
	}
	if got := suspendObservations(t, l.h.srv); got != 1 {
		t.Fatalf("suspend observations = %v, want 1", got)
	}

	holds = warmReusedSessions(l.h.srv)
	resumeOf := l.ident(t, principal).DeactivatedAt
	if resumeOf == nil {
		t.Fatal("the person is not deactivated after the suspension")
	}
	if err := l.h.srv.runPortalSuspension(context.Background(), l.st, id, portalSweepOrigin(), 0, resumeOf); err != nil {
		t.Fatalf("resume the suspension: %v", err)
	}
	if !holds() {
		t.Error("a resumed suspension dropped the caches")
	}
	if got := suspendObservations(t, l.h.srv); got != 1 {
		t.Errorf("suspend observations after a resume = %v, want still 1", got)
	}
}
