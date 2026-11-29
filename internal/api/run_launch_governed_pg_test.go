// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"net/http"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// governedWant checks a run's LaunchGoverned against want, reading nil first so a missing record fails the check
// instead of panicking.
func governedWant(t *testing.T, what string, got *bool, want bool) {
	t.Helper()
	if got == nil {
		t.Errorf("%s: LaunchGoverned is nil, want %v", what, want)
	} else if *got != want {
		t.Errorf("%s: LaunchGoverned = %v, want %v", what, *got, want)
	}
}

// TestPG_LaunchRecordsWhetherItWasGoverned: POST /runs records launch_governed false for the admin token and for an
// SSO admin while admin runs are not governed, and true for a member, read back from the row.
func TestPG_LaunchRecordsWhetherItWasGoverned(t *testing.T) {
	e := newGovEnv(t)
	body := endBody("background", "")
	governedWant(t, "admin token", createdRunOf(t, e.pg, e.admin(http.MethodPost, "/api/v1/runs", body)).LaunchGoverned, false)
	governedWant(t, "SSO admin", createdRunOf(t, e.pg, e.call(e.super, http.MethodPost, "/api/v1/runs", body)).LaunchGoverned, false)
	governedWant(t, "member", createdRunOf(t, e.pg, e.call(e.user, http.MethodPost, "/api/v1/runs", body)).LaunchGoverned, true)
}

// TestPG_QueueStartRecordsWhetherItWasGoverned: a queued run's start records its own governance over the enqueue's:
// an SSO admin demoted to the user tier while the run waited starts governed; one still an admin starts ungoverned;
// a member starts governed.
func TestPG_QueueStartRecordsWhetherItWasGoverned(t *testing.T) {
	ctx := context.Background()
	seedAdmin := func(e *queueEnv) {
		t.Helper()
		if _, err := e.pg.UpsertRoleMapping(ctx, types.RoleMapping{Value: "super@corp.example", Role: oidc.RoleAdmin, CreatedBy: "seed"}); err != nil {
			t.Fatal(err)
		}
	}
	t.Run("admin still", func(t *testing.T) {
		e := newQueueEnv(t)
		pool := e.cappedPool("Busy", 1)
		seedAdmin(e)
		occupant := e.occupy(pool)
		q := e.queuedLaunch(e.super, pool, "")
		governedWant(t, "waiting row", e.run(q.ID).LaunchGoverned, false)
		e.free(occupant)
		governedWant(t, "started run", e.waitStarted(q.ID).LaunchGoverned, false)
	})
	t.Run("demoted", func(t *testing.T) {
		e := newQueueEnv(t)
		pool := e.cappedPool("Busy", 1)
		seedAdmin(e)
		occupant := e.occupy(pool)
		q := e.queuedLaunch(e.super, pool, "")
		governedWant(t, "waiting row", e.run(q.ID).LaunchGoverned, false)
		if _, err := e.pg.UpsertRoleMapping(ctx, types.RoleMapping{Value: "super@corp.example", Role: oidc.RoleUser, CreatedBy: "seed"}); err != nil {
			t.Fatal(err)
		}
		e.free(occupant)
		governedWant(t, "started run", e.waitStarted(q.ID).LaunchGoverned, true)
	})
	t.Run("member", func(t *testing.T) {
		e := newQueueEnv(t)
		pool := e.cappedPool("Busy", 1)
		waiting, occupant := e.waitingPerson(pool, "")
		governedWant(t, "waiting row", waiting.LaunchGoverned, true)
		e.free(occupant)
		governedWant(t, "started run", e.waitStarted(waiting.ID).LaunchGoverned, true)
	})
}
