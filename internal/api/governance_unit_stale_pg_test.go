// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestPG_GovernanceUnitPut_ExpectedUpdatedAt runs the two-administrator case against Postgres: A reads the unit, B
// tightens its quota, and A's rename from the older read would put the old quota back. A PUT naming the updated_at it
// read is refused once the unit was saved since; one naming the current updated_at is written; one naming none is
// written as before, so an older client keeps today's behaviour. With a PUT allowed to create at its id
// (WARDYN_GOVERNANCE_UNIT_PUT_EXISTING_ONLY off), a PUT naming a version does not bring back a unit deleted since the
// read, while one naming none still creates.
//
// Guarded by WARDYN_TEST_PG: skipped cleanly when unset, must PASS when set.
func TestPG_GovernanceUnitPut_ExpectedUpdatedAt(t *testing.T) {
	pool := throwawayPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	h := newHarness(t)
	cfg := baseTestConfig(h, pg)
	cfg.GovernanceUnitPutCreates = true
	srv := New(cfg)

	write := func(method, path, body string) (types.GovernanceUnit, int, string, string) {
		t.Helper()
		w := do(t, srv, method, path, adminToken, body)
		var resp governanceUnitResponse
		_ = json.Unmarshal(w.Body.Bytes(), &resp)
		reason := ""
		if w.Code >= 400 {
			reason = wireReason(t, w)
		}
		return resp.Unit.GovernanceUnit, w.Code, reason, w.Body.String()
	}
	body := func(name string, runs int, expected *time.Time) string {
		out := `{"name":"` + name + `","ceiling":{"min_confinement_class":"CC2"},"limits":{"max_concurrent_runs":` + strconv.Itoa(runs) + `}`
		if expected != nil {
			out += `,"expected_updated_at":"` + expected.Format(time.RFC3339Nano) + `"`
		}
		return out + `}`
	}
	stored := func(id types.GovernanceUnit) types.GovernanceUnit {
		t.Helper()
		got, err := pg.GetGovernanceUnit(ctx, id.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}

	created, code, _, out := write(http.MethodPost, "/api/v1/governance/units", body("team-a", 3, nil))
	if code != http.StatusCreated {
		t.Fatalf("POST = %d %s", code, out)
	}
	path := "/api/v1/governance/units/" + created.ID.String()
	aRead := stored(created).UpdatedAt // A reads the unit.

	// B, from a read as current as A's, tightens the quota: the current version is accepted.
	tightened, code, _, out := write(http.MethodPut, path, body("team-a", 1, &aRead))
	if code != http.StatusOK || tightened.Limits.MaxConcurrentRuns != 1 {
		t.Fatalf("PUT naming the current updated_at = %d %s, want 200 with the quota at 1", code, out)
	}

	// A renames from the older read, carrying the old quota: refused, and nothing is written.
	if _, code, reason, out := write(http.MethodPut, path, body("team-a-renamed", 3, &aRead)); code != http.StatusConflict || reason != reasonGovernanceUnitStale {
		t.Fatalf("PUT naming a stale updated_at = %d %s, want 409 %s", code, out, reasonGovernanceUnitStale)
	}
	if got := stored(created); got.Name != "team-a" || got.Limits.MaxConcurrentRuns != 1 {
		t.Fatalf("after the refused PUT the unit is %q with quota %d, want team-a with 1", got.Name, got.Limits.MaxConcurrentRuns)
	}

	// A reads again and renames on what is there now: accepted.
	fresh := stored(created).UpdatedAt
	if got, code, _, out := write(http.MethodPut, path, body("team-a-renamed", 1, &fresh)); code != http.StatusOK || got.Name != "team-a-renamed" {
		t.Fatalf("PUT from a fresh read = %d %s, want 200", code, out)
	}

	// An older client names no version: written as before, whatever was saved since.
	if got, code, _, out := write(http.MethodPut, path, body("team-a", 2, nil)); code != http.StatusOK || got.Limits.MaxConcurrentRuns != 2 {
		t.Fatalf("PUT naming no updated_at = %d %s, want 200 with the quota at 2", code, out)
	}

	// Another administrator deletes the unit after A's last read: A's PUT naming that read is refused, and the unit
	// stays deleted.
	last := stored(created).UpdatedAt
	if w := do(t, srv, http.MethodDelete, path, adminToken, ""); w.Code != http.StatusNoContent {
		t.Fatalf("DELETE = %d %s", w.Code, w.Body.String())
	}
	if _, code, reason, out := write(http.MethodPut, path, body("team-a", 3, &last)); code != http.StatusConflict || reason != reasonGovernanceUnitStale {
		t.Fatalf("PUT naming a read of a deleted unit = %d %s, want 409 %s", code, out, reasonGovernanceUnitStale)
	}
	if _, err := pg.GetGovernanceUnit(ctx, created.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("after the refused PUT the deleted unit reads err=%v, want it still absent", err)
	}

	// A PUT naming no version still creates at the id it names, as this switch allows.
	free := uuid.New()
	if got, code, _, out := write(http.MethodPut, "/api/v1/governance/units/"+free.String(), body("team-b", 3, nil)); code != http.StatusOK || got.ID != free {
		t.Fatalf("PUT naming no updated_at at a free id = %d %s, want 200 creating the unit there", code, out)
	}
}
