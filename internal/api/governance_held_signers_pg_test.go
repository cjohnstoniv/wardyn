// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// A held governance write is judged against the site's image signers again when it is approved, under the
// site-config lock a signer removal takes, and the dry run refuses an unknown signer as the write does.
//
// Guarded by WARDYN_TEST_PG (throwawayPGPool): skipped cleanly when unset, must PASS when set.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// signerProfileBody is a standalone profile write that requires the named image signers.
func signerProfileBody(name string, signers ...string) string {
	b, _ := json.Marshal(map[string]any{
		"name":    name,
		"ceiling": map[string]any{"allowed_domains": []string{"pypi.org"}, "min_confinement_class": "CC2"},
		"limits":  map[string]any{"required_image_signers": signers},
	})
	return string(b)
}

// setSiteSigners replaces the site's image signers with the named ones, as an operator's site-config save does.
func (e *govEnv) setSiteSigners(names ...string) {
	e.t.Helper()
	admission := &types.SiteImageAdmission{Mode: "audit"}
	for _, n := range names {
		admission.Signers = append(admission.Signers, admissionSigner(n))
	}
	if _, err := e.pg.PutSiteConfig(context.Background(), types.SiteConfig{Images: &types.SiteImages{Admission: admission}}); err != nil {
		e.t.Fatalf("site config with signers %v: %v", names, err)
	}
}

// holdSignerRestriction holds a restriction create that requires signer. A create is held only when it names
// allowed_domains, so it names one.
func (e *govEnv) holdSignerRestriction(signer string) types.GovernanceChange {
	e.t.Helper()
	return e.pending(e.call(e.alice, http.MethodPost, "/api/v1/governance/restrictions", restrictionJSON(e.t, types.RestrictionWrite{
		Name: "held-signer-restriction", Spec: types.RestrictionSpec{AllowedDomains: strs("pypi.org")},
		Limits:  types.RestrictionLimits{RequiredImageSigners: strs(signer)},
		Members: []types.RestrictionMember{userMember("sub-held-signer")},
	})))
}

// holdSignerProfile holds a profile create that requires signer: a create is always held.
func (e *govEnv) holdSignerProfile(signer string) types.GovernanceChange {
	e.t.Helper()
	return e.pending(e.call(e.alice, http.MethodPost, "/api/v1/governance/units", signerProfileBody("held-signer-profile", signer)))
}

// restrictionsStored is how many restrictions the store holds.
func (e *govEnv) restrictionsStored() []types.Restriction {
	e.t.Helper()
	rs, err := e.pg.ListRestrictions(context.Background())
	if err != nil {
		e.t.Fatal(err)
	}
	return rs
}

// profileStored reports whether the held profile create's id has a stored row.
func (e *govEnv) profileStored(ch types.GovernanceChange) bool {
	e.t.Helper()
	id, err := uuid.Parse(ch.TargetKey)
	if err != nil {
		e.t.Fatalf("target key %q: %v", ch.TargetKey, err)
	}
	_, err = e.pg.GetGovernanceUnit(context.Background(), id)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		e.t.Fatal(err)
	}
	return err == nil
}

// A held profile write and a held restriction write that name a signer the site no longer defines refuse when
// approved, as a fresh write does, and write nothing; with the signer still defined, both approve.
func TestPG_GovernanceHeldWriteRefusedWhenItsSignerLeavesTheSite(t *testing.T) {
	t.Run("signer removed while the changes wait", func(t *testing.T) {
		e := newGovEnv(t)
		e.setSiteSigners("corp-ci")
		profile, restriction := e.holdSignerProfile("corp-ci"), e.holdSignerRestriction("corp-ci")
		e.setSiteSigners()

		w := e.call(e.bob, http.MethodPost, approvePath(profile.ID), "")
		if w.Code != http.StatusBadRequest || wireReason(t, w) != reasonGovernanceUnitRequestInvalid {
			t.Errorf("approving the profile after its signer left = %d %s, want 400 %s", w.Code, w.Body, reasonGovernanceUnitRequestInvalid)
		}
		w = e.call(e.bob, http.MethodPost, approvePath(restriction.ID), "")
		if w.Code != http.StatusUnprocessableEntity || wireReason(t, w) != reasonRestrictionInvalid {
			t.Errorf("approving the restriction after its signer left = %d %s, want 422 %s", w.Code, w.Body, reasonRestrictionInvalid)
		}
		if e.profileStored(profile) {
			t.Error("the refused approval wrote the profile")
		}
		if rs := e.restrictionsStored(); len(rs) != 0 {
			t.Errorf("the refused approval wrote the restriction: %+v", rs)
		}
	})

	t.Run("control: signer still defined", func(t *testing.T) {
		e := newGovEnv(t)
		e.setSiteSigners("corp-ci")
		profile, restriction := e.holdSignerProfile("corp-ci"), e.holdSignerRestriction("corp-ci")

		e.approve(profile.ID)
		e.approve(restriction.ID)
		if !e.profileStored(profile) {
			t.Error("the approved profile was not written")
		}
		if rs := e.restrictionsStored(); len(rs) != 1 {
			t.Errorf("restrictions after the approval = %+v, want the one held", rs)
		}
	})
}

// An approval that waits for a site-config save in progress reads the signers after it: a signer removed by the
// save the approval waited for refuses the approval, and with no removal the approval writes. The save is a
// transaction of its own holding the site-config lock, as PUT /site-config does. Every restriction approval takes
// that lock, as a profile approval does.
func TestPG_GovernanceHeldSignerApprovalConcurrentWithSignerRemoval(t *testing.T) {
	cases := []struct {
		name       string
		hold       func(e *govEnv) types.GovernanceChange
		remove     bool
		wantCode   int
		wantReason string
		check      func(t *testing.T, e *govEnv, ch types.GovernanceChange)
	}{
		{"restriction", func(e *govEnv) types.GovernanceChange { return e.holdSignerRestriction("corp-ci") }, true,
			http.StatusUnprocessableEntity, reasonRestrictionInvalid,
			func(t *testing.T, e *govEnv, _ types.GovernanceChange) {
				if rs := e.restrictionsStored(); len(rs) != 0 {
					t.Errorf("the refused approval wrote the restriction: %+v", rs)
				}
			}},
		{"profile", func(e *govEnv) types.GovernanceChange { return e.holdSignerProfile("corp-ci") }, true,
			http.StatusBadRequest, reasonGovernanceUnitRequestInvalid,
			func(t *testing.T, e *govEnv, ch types.GovernanceChange) {
				if e.profileStored(ch) {
					t.Error("the refused approval wrote the profile")
				}
			}},
		{"restriction, signer still defined", func(e *govEnv) types.GovernanceChange { return e.holdSignerRestriction("corp-ci") }, false,
			http.StatusOK, "",
			func(t *testing.T, e *govEnv, _ types.GovernanceChange) {
				rs := e.restrictionsStored()
				if len(rs) != 1 || rs[0].Limits.RequiredImageSigners == nil || len(*rs[0].Limits.RequiredImageSigners) != 1 || (*rs[0].Limits.RequiredImageSigners)[0] != "corp-ci" {
					t.Errorf("stored restrictions = %+v, want the one naming corp-ci", rs)
				}
			}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newGovEnv(t)
			ctx := context.Background()
			// No connection is held yet: the signer and the held change go through the API and the store.
			e.setSiteSigners("corp-ci")
			ch := c.hold(e)

			// The site-config save, frozen before its commit, on a pool of its own: this goroutine probes
			// e.pool while it holds the lock (WARDYN_TEST_POOL_GUARD).
			holdPool, err := pgxpool.New(ctx, e.pool.Config().ConnString())
			if err != nil {
				t.Fatal(err)
			}
			defer holdPool.Close()
			tx, err := holdPool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback(context.WithoutCancel(ctx)) //nolint:errcheck // a no-op after Commit
			var holder int32
			if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&holder); err != nil {
				t.Fatal(err)
			}
			k := db.NewLockKey(db.SiteConfigLockClass)
			if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1, $2)`, k.Class, k.Obj); err != nil {
				t.Fatal(err)
			}

			done := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				done <- e.call(e.bob, http.MethodPost, approvePath(ch.ID), "")
			}()
			waitFor(t, "the approval to wait for the site-config lock", func() bool {
				if !c.remove {
					return len(done) > 0 || blockedBy(t, e.pool, holder, "%pg_advisory_lock(%")
				}
				select {
				case w := <-done:
					t.Fatalf("the approval decided while a site-config write held its lock: %d %s", w.Code, w.Body)
				default:
				}
				return blockedBy(t, e.pool, holder, "%pg_advisory_lock(%")
			})

			if c.remove {
				sc, err := store.GetSiteConfigQ(ctx, tx)
				if err != nil {
					t.Fatal(err)
				}
				sc.Images.Admission.Signers = nil
				if _, err := store.PutSiteConfigQ(ctx, tx, sc); err != nil {
					t.Fatal(err)
				}
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}

			w := <-done
			if w.Code != c.wantCode || (c.wantReason != "" && wireReason(t, w) != c.wantReason) {
				t.Errorf("the approval = %d %s, want %d %s", w.Code, w.Body, c.wantCode, c.wantReason)
			}
			c.check(t, e, ch)
		})
	}
}

// The profile write and the dry run of the same profile give the same answer for a required image signer: an
// unknown one is refused 400 by both, a defined one by neither.
func TestPG_GovernanceUnitSignersSameAnswerOnWriteAndDryRun(t *testing.T) {
	e := newGovEnv(t)
	e.setSiteSigners("corp-ci")
	unit := e.seedProfile("signers-same-answer", "pypi.org")
	path := "/api/v1/governance/units/" + unit.ID.String()
	dryRun := func(signer string) *httptest.ResponseRecorder {
		var body map[string]any
		if err := json.Unmarshal([]byte(signerProfileBody("signers-same-answer", signer)), &body); err != nil {
			t.Fatal(err)
		}
		body["target"], body["id"] = "unit", unit.ID
		raw, _ := json.Marshal(body)
		return e.call(e.alice, http.MethodPost, "/api/v1/governance/dry-run", string(raw))
	}

	for _, c := range []struct {
		signer  string
		refused bool
	}{{"ghost", true}, {"corp-ci", false}} {
		for name, w := range map[string]*httptest.ResponseRecorder{
			"PUT":     e.call(e.alice, http.MethodPut, path, signerProfileBody("signers-same-answer", c.signer)),
			"dry run": dryRun(c.signer),
		} {
			switch {
			case c.refused && (w.Code != http.StatusBadRequest || wireReason(t, w) != reasonGovernanceUnitRequestInvalid):
				t.Errorf("%s with the unknown signer %q = %d %s, want 400 %s", name, c.signer, w.Code, w.Body, reasonGovernanceUnitRequestInvalid)
			case !c.refused && w.Code == http.StatusBadRequest:
				t.Errorf("%s with the defined signer %q = %d %s, want anything but 400", name, c.signer, w.Code, w.Body)
			}
		}
	}
}
