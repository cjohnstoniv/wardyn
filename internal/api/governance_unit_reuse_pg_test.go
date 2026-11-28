// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestPG_GovernanceUnitCreateAtANamedID: with PUT creation on, a create at a fresh id goes through, directly
// and held, while a create at a retired id, or at one an old portal pin, a pool use policy's unit subject, a
// saved schedule's request or a workload's run_in still names, is the PUT's 404, directly and when a held
// create is approved after the name appeared.
func TestPG_GovernanceUnitCreateAtANamedID(t *testing.T) {
	e := newGovEnv(t)
	e.srv.cfg.GovernanceUnitPutCreates = true
	ctx := context.Background()
	unitPath := func(id uuid.UUID) string { return "/api/v1/governance/units/" + id.String() }
	pinned := func(t *testing.T, id uuid.UUID) {
		t.Helper()
		d, err := e.pg.CreateDelegate(ctx, types.Delegate{ID: uuid.New(), Name: "pin-" + uuid.NewString()[:8],
			IdPClientID: uuid.NewString(), Group: "g"}, "wdp_"+uuid.NewString())
		if err == nil {
			_, err = e.pool.Exec(ctx, `UPDATE delegates SET run_in_under = $2 WHERE id = $1`, d.ID, id)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	poolNamed := func(t *testing.T, id uuid.UUID) {
		t.Helper()
		p, err := e.pg.CreateRunnerPool(ctx, types.RunnerPool{ID: uuid.New(), Name: "reuse-" + uuid.NewString()[:8],
			Scope: types.RunnerPoolOrganization}, "admin")
		if err == nil { // a policy left from before its writes checked that each unit it names exists
			_, err = e.pool.Exec(ctx, `INSERT INTO runner_pool_use_policies (pool_id, subjects, revision, updated_by) VALUES ($1, $2, 1, 'admin')`,
				p.ID, `[{"subject_type":"unit","subject":"`+id.String()+`"}]`)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	// A schedule or workload saved on a release before retired ids were kept, naming a unit deleted since
	// with no run ever started: only its run_in still names the id.
	scheduled := func(t *testing.T, id uuid.UUID) {
		t.Helper()
		now := time.Now()
		if err := e.pg.CreateRunSchedule(ctx, store.RunSchedule{ID: uuid.New(), Owner: "sub-reuse-" + uuid.NewString()[:8], Every: "daily",
			LocalTime: "09:00", TimeZone: "Europe/London", Request: json.RawMessage(`{"agent":"claude-code","run_in":"` + id.String() + `"}`),
			Authority: json.RawMessage(`{"sub":"sub-reuse","groups":null}`), AuthorityAt: now, NextAt: now.Add(time.Hour)}, 100); err != nil {
			t.Fatal(err)
		}
	}
	workload := func(t *testing.T, id uuid.UUID) {
		t.Helper()
		// In a form the launch still reads as the id: braced, upper case, padded.
		if _, err := e.pool.Exec(ctx, `INSERT INTO workloads (owner, name, source, run_in, intent, digest, created_by)
			VALUES ('sub-reuse', $1, 'api', $2, '{}', 'seed', 'seed')`,
			"reuse-"+id.String()[:8], " {"+strings.ToUpper(id.String())+"} "); err != nil {
			t.Fatal(err)
		}
	}
	retired := func(t *testing.T, id uuid.UUID) {
		t.Helper()
		if _, err := e.pool.Exec(ctx, `INSERT INTO retired_governance_units (unit_id) VALUES ($1)`, id); err != nil {
			t.Fatal(err)
		}
	}

	if w := e.admin(http.MethodPut, unitPath(uuid.New()), profileBody("reuse-fresh", "pypi.org")); w.Code != http.StatusOK {
		t.Fatalf("direct create at a fresh id = %d %s, want 200", w.Code, w.Body)
	}
	held := e.pending(e.call(e.alice, http.MethodPut, unitPath(uuid.New()), profileBody("reuse-held-fresh", "pypi.org")))
	e.approve(held.ID)

	for name, seed := range map[string]func(*testing.T, uuid.UUID){"portal pin": pinned, "pool use policy": poolNamed, "saved schedule": scheduled, "workload": workload, "retired": retired} {
		t.Run(name, func(t *testing.T) {
			old := uuid.New()
			seed(t, old)
			w := e.admin(http.MethodPut, unitPath(old), profileBody("reuse-direct-"+old.String()[:8], "pypi.org"))
			if w.Code != http.StatusNotFound || errorReason(w) != reasonGovernanceUnitNotFoundByID {
				t.Fatalf("direct create at a named id = %d %s, want 404 %s", w.Code, w.Body, reasonGovernanceUnitNotFoundByID)
			}

			later := uuid.New()
			ch := e.pending(e.call(e.alice, http.MethodPut, unitPath(later), profileBody("reuse-held-"+later.String()[:8], "pypi.org")))
			seed(t, later)
			w = e.call(e.bob, http.MethodPost, "/api/v1/governance/changes/"+ch.ID.String()+"/approve", "")
			if w.Code != http.StatusNotFound || errorReason(w) != reasonGovernanceUnitNotFoundByID {
				t.Fatalf("approving a held create at a named id = %d %s, want 404 %s", w.Code, w.Body, reasonGovernanceUnitNotFoundByID)
			}
			if _, err := e.pg.GetGovernanceUnit(ctx, later); err == nil {
				t.Fatal("the refused approval created the unit")
			}
		})
	}
}
