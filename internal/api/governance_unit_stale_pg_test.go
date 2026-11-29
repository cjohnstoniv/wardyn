// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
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

// TestPG_GovernanceUnitExpectedUpdatedAt_PutAndDryRun holds the PUT and the dry run that previews it to the same
// precondition: a version the unit has moved past, or a version of a unit deleted since, is the 409; the unit's
// current version, or no version, goes through. A PUT may create at its id here (WARDYN_GOVERNANCE_UNIT_PUT_EXISTING_ONLY
// off), so the dry run must not preview a deleted unit as created again either. A deleted unit's id is retired, so no
// version there is the 404 too, while an id never used still takes a create.
//
// Guarded by WARDYN_TEST_PG: skipped cleanly when unset, must PASS when set.
func TestPG_GovernanceUnitExpectedUpdatedAt_PutAndDryRun(t *testing.T) {
	pool := throwawayPGPool(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	h := newHarness(t)
	cfg := baseTestConfig(h, pg)
	cfg.GovernanceUnitPutCreates = true
	srv := New(cfg)

	fields := func(name string, expected *time.Time) string {
		out := `"name":"` + name + `","ceiling":{"min_confinement_class":"CC2"},"limits":{"max_concurrent_runs":2}`
		if expected != nil {
			out += `,"expected_updated_at":"` + expected.Format(time.RFC3339Nano) + `"`
		}
		return out
	}
	routes := []struct {
		name string
		send func(id uuid.UUID, unit string, expected *time.Time) *httptest.ResponseRecorder
	}{
		{"PUT", func(id uuid.UUID, unit string, expected *time.Time) *httptest.ResponseRecorder {
			return do(t, srv, http.MethodPut, "/api/v1/governance/units/"+id.String(), adminToken, `{`+fields(unit, expected)+`}`)
		}},
		{"dry run", func(id uuid.UUID, unit string, expected *time.Time) *httptest.ResponseRecorder {
			return do(t, srv, http.MethodPost, "/api/v1/governance/dry-run", adminToken, `{"target":"unit","id":"`+id.String()+`",`+fields(unit, expected)+`}`)
		}},
	}
	create := func(name string) (uuid.UUID, time.Time) {
		t.Helper()
		w := do(t, srv, http.MethodPost, "/api/v1/governance/units", adminToken, `{`+fields(name, nil)+`}`)
		var resp governanceUnitResponse
		if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &resp) != nil {
			t.Fatalf("POST %s = %d %s", name, w.Code, w.Body.String())
		}
		got, err := pg.GetGovernanceUnit(ctx, resp.Unit.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got.ID, got.UpdatedAt
	}
	current := func(id uuid.UUID) time.Time {
		t.Helper()
		got, err := pg.GetGovernanceUnit(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return got.UpdatedAt
	}
	want := func(route, what string, w *httptest.ResponseRecorder, code int) {
		t.Helper()
		if w.Code != code || (code == http.StatusConflict && wireReason(t, w) != reasonGovernanceUnitStale) {
			t.Fatalf("%s naming %s = %d %s, want %d", route, what, w.Code, w.Body.String(), code)
		}
	}

	for _, rt := range routes {
		unit := "stale-" + strings.ReplaceAll(rt.name, " ", "-")
		id, read := create(unit)
		// Another administrator saves the unit after that read.
		if w := do(t, srv, http.MethodPut, "/api/v1/governance/units/"+id.String(), adminToken, `{`+fields(unit, nil)+`,"contact":null}`); w.Code != http.StatusOK {
			t.Fatalf("the other save = %d %s", w.Code, w.Body.String())
		}
		if current(id).Equal(read) {
			t.Fatal("the other save left updated_at as it was; the stale case proves nothing")
		}
		want(rt.name, "a version the unit has moved past", rt.send(id, unit, &read), http.StatusConflict)
		now := current(id)
		want(rt.name, "the unit's current version", rt.send(id, unit, &now), http.StatusOK)
		want(rt.name, "no version", rt.send(id, unit, nil), http.StatusOK)

		// A unit deleted after the read: refused with a version, and not created again; refused without one too, as
		// its id is retired. A create by PUT at an id never used still goes through.
		gone, goneRead := create(unit + "-gone")
		if w := do(t, srv, http.MethodDelete, "/api/v1/governance/units/"+gone.String(), adminToken, ""); w.Code != http.StatusNoContent {
			t.Fatalf("DELETE = %d %s", w.Code, w.Body.String())
		}
		want(rt.name, "a version of a unit deleted since", rt.send(gone, unit+"-gone", &goneRead), http.StatusConflict)
		if _, err := pg.GetGovernanceUnit(ctx, gone); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("%s: after the refusal the deleted unit reads err=%v, want it still absent", rt.name, err)
		}
		if w := rt.send(gone, unit+"-gone", nil); w.Code != http.StatusNotFound || wireReason(t, w) != reasonGovernanceUnitNotFoundByID {
			t.Fatalf("%s naming no version, at a deleted unit's id = %d %s, want 404 %s", rt.name, w.Code, w.Body.String(), reasonGovernanceUnitNotFoundByID)
		}
		if _, err := pg.GetGovernanceUnit(ctx, gone); !errors.Is(err, store.ErrNotFound) {
			t.Fatalf("%s: after the 404 the deleted unit reads err=%v, want it still absent", rt.name, err)
		}
		want(rt.name, "no version, at an id never used", rt.send(uuid.New(), unit+"-fresh", nil), http.StatusOK)
	}
}
