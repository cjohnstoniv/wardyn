// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestPG_GovernanceUnitCreateAtANamedID: with PUT creation on, a create at a fresh id goes through, directly
// and held, while a create at an id an old portal pin or a pool use policy's unit subject still names is the
// PUT's 404, directly and when a held create is approved after the name appeared.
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
		if err == nil {
			_, err = e.pg.PutRunnerPoolUsePolicy(ctx, p.ID, nil,
				[]types.RunnerPoolSubject{{SubjectType: types.RunnerPoolSubjectUnit, Subject: id.String()}}, "admin")
		}
		if err != nil {
			t.Fatal(err)
		}
	}

	if w := e.admin(http.MethodPut, unitPath(uuid.New()), profileBody("reuse-fresh", "pypi.org")); w.Code != http.StatusOK {
		t.Fatalf("direct create at a fresh id = %d %s, want 200", w.Code, w.Body)
	}
	held := e.pending(e.call(e.alice, http.MethodPut, unitPath(uuid.New()), profileBody("reuse-held-fresh", "pypi.org")))
	e.approve(held.ID)

	for name, seed := range map[string]func(*testing.T, uuid.UUID){"portal pin": pinned, "pool use policy": poolNamed} {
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
