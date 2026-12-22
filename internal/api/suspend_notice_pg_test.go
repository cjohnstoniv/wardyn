// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"net/http"
	"testing"
)

// A portal suspension by the admin route cuts the sessions this replica reuses once, so the person's request that
// passed before it is refused after it, and records one suspend observation; a resume of the same suspension (the
// sweeper's) records none and cuts nothing again.
func TestPortalSuspensionObserves_PG(t *testing.T) {
	l := newPortalLife(t)
	principal, bearer := l.signIn(t, "u1")
	id := l.ident(t, principal).ID
	if got := l.meCode(t, bearer); got != http.StatusOK {
		t.Fatalf("GET /me before the suspension = %d, want 200", got)
	}
	holds := warmReusedSessions(l.h.srv)

	if w := l.post(t, l.admin, principal, "suspend", ""); w.Code != http.StatusOK {
		t.Fatalf("suspend = %d %s", w.Code, w.Body.String())
	}
	wantDropped(t, holds, "after the suspension")
	if got := l.meCode(t, bearer); got != http.StatusUnauthorized {
		t.Errorf("GET /me after the suspension = %d, want 401", got)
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
	wantKept(t, holds, "after a resumed suspension")
	if got := suspendObservations(t, l.h.srv); got != 1 {
		t.Errorf("suspend observations after a resume = %v, want still 1", got)
	}
}

// A second suspension of a person already suspended cuts nothing, so it records no suspend observation.
func TestRepeatSuspensionNotObserved_PG(t *testing.T) {
	l := newPortalLife(t)
	principal, _ := l.signIn(t, "u1")
	if w := l.post(t, l.admin, principal, "suspend", ""); w.Code != http.StatusOK {
		t.Fatalf("suspend = %d %s", w.Code, w.Body.String())
	}
	if got := suspendObservations(t, l.h.srv); got != 1 {
		t.Fatalf("suspend observations after the first suspension = %v, want 1", got)
	}
	holds := warmReusedSessions(l.h.srv)
	if w := l.post(t, l.admin, principal, "suspend", ""); w.Code != http.StatusOK {
		t.Fatalf("repeat suspend = %d %s", w.Code, w.Body.String())
	}
	wantKept(t, holds, "after a repeat suspension")
	if got := suspendObservations(t, l.h.srv); got != 1 {
		t.Errorf("suspend observations after a repeat suspension = %v, want still 1", got)
	}
}

// A purge of a person already suspended cuts nothing: the suspension that came first recorded the time.
func TestPurgeOfSuspendedNotObserved_PG(t *testing.T) {
	l := newPortalLife(t)
	principal, _ := l.signIn(t, "u1")
	if w := l.post(t, l.admin, principal, "suspend", ""); w.Code != http.StatusOK {
		t.Fatalf("suspend = %d %s", w.Code, w.Body.String())
	}
	holds := warmReusedSessions(l.h.srv)
	if w := l.post(t, l.admin, principal, "purge", ""); w.Code != http.StatusOK {
		t.Fatalf("purge = %d %s", w.Code, w.Body.String())
	}
	wantKept(t, holds, "after a purge of a suspended person")
	if got := suspendObservations(t, l.h.srv); got != 1 {
		t.Errorf("suspend observations after the purge = %v, want still 1", got)
	}
}
