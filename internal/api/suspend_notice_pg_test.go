// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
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
	if !holds() {
		t.Error("a repeat suspension dropped the caches")
	}
	if got := suspendObservations(t, l.h.srv); got != 1 {
		t.Errorf("suspend observations after a repeat suspension = %v, want still 1", got)
	}
}

// activeOnce reads the identity as still active the first time, as a suspension does when another one deactivates
// the person between its read and its step one.
type activeOnce struct {
	portalLifecycleStore
	read bool
}

func (a *activeOnce) GetIdentity(ctx context.Context, id uuid.UUID) (store.PrincipalIdentity, error) {
	ident, err := a.portalLifecycleStore.GetIdentity(ctx, id)
	if !a.read {
		a.read, ident.DeactivatedAt = true, nil
	}
	return ident, err
}

// Of two overlapping suspensions, the one whose locked step one finds the person already deactivated cut nothing,
// so it records no second suspend observation and drops no cache.
func TestOverlappingSuspensionNotObserved_PG(t *testing.T) {
	l := newPortalLife(t)
	principal, _ := l.signIn(t, "u1")
	id := l.ident(t, principal).ID
	if w := l.post(t, l.admin, principal, "suspend", ""); w.Code != http.StatusOK {
		t.Fatalf("suspend = %d %s", w.Code, w.Body.String())
	}
	if got := suspendObservations(t, l.h.srv); got != 1 {
		t.Fatalf("suspend observations after the first suspension = %v, want 1", got)
	}
	holds := warmReusedSessions(l.h.srv)
	o := portalOrigin(types.ActorHuman, "root")
	if err := l.h.srv.runPortalSuspension(withActor(context.Background(), o.actorType, o.actor), &activeOnce{portalLifecycleStore: l.st}, id, o, 0, nil); err != nil {
		t.Fatalf("overlapping suspension: %v", err)
	}
	if !holds() {
		t.Error("an overlapping suspension dropped the caches")
	}
	if got := suspendObservations(t, l.h.srv); got != 1 {
		t.Errorf("suspend observations after an overlapping suspension = %v, want still 1", got)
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
	if !holds() {
		t.Error("a purge of a suspended person dropped the caches")
	}
	if got := suspendObservations(t, l.h.srv); got != 1 {
		t.Errorf("suspend observations after the purge = %v, want still 1", got)
	}
}
