// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// drResolve is a run.policy.resolve row serving allowed, with the reason record (nil: an envelope from before it).
func drResolve(allowed []string, record *[]dispatchDomainReason) pvRow {
	return pvRow{action: "run.policy.resolve", data: effectivePolicyDatum{RunPolicySpec: types.RunPolicySpec{AllowedDomains: allowed},
		dispatchDomainReasonsField: dispatchDomainReasonsField{DomainReasons: record}}}
}

// drWallsPath is the run's path for entry as srv serves route B to c.
func drWallsPath(t *testing.T, srv *Server, c *http.Cookie, runID uuid.UUID, entry string) (RunWallsPath, string) {
	t.Helper()
	w := doSSO(t, srv, http.MethodGet, buildPath(runWallsPattern, runID.String()), c, "")
	var body RunWalls
	if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &body) != nil {
		t.Fatalf("GET run walls = %d %s", w.Code, w.Body)
	}
	for _, p := range body.Paths {
		if p.Entry == entry {
			return p, w.Body.String()
		}
	}
	t.Fatalf("run walls has no path %s: %s", entry, w.Body)
	return RunWallsPath{}, ""
}

// TestRunWallsReasonsFromTheRecord (CHECK i, i2, k): the security projection shows the reasons the run started with
// after the unit's reason was edited, and the owner's has neither field nor the sentinel. A restart with a changed
// pattern list changes nothing in either direction, and an envelope from before reasons shows neither field under
// either list. The old code serves no reason fields at all, so the security assertions fail there; the owner and
// "neither field" assertions are guards that pass on it by construction.
func TestRunWallsReasonsFromTheRecord(t *testing.T) {
	e := newGovEnvOn(t, throwawayPGPool(t))
	const owner = "sub-walls-reason-owner"
	ownerCookie := ssoSession(t, owner, "reason-owner@corp.example", oidc.RoleUser)
	created := time.Now().UTC().Add(-time.Minute)
	u := drSeedUnit(t, e, "dr-walls", nil, []string{drWild}, map[string]string{drWild: reasonSentinel})

	edited := runWallsPGRun(t, e, owner, &u.ID, created, nil)
	runWallsPGRows(t, e, edited.ID, drResolve([]string{drWild}, &[]dispatchDomainReason{{Entry: drWild,
		Reasons: []dispatchDomainReasonLayer{{Layer: "unit", UnitID: &u.ID, Reason: reasonSentinel}}}}))
	u.DomainReasons = map[string]string{drWild: "edited after the run started"}
	if _, err := e.pg.UpsertGovernanceUnit(context.Background(), u); err != nil {
		t.Fatal(err)
	}
	p, _ := drWallsPath(t, e.srv, e.alice, edited.ID, drWild)
	if !p.ReasonRequired || len(p.Reasons) != 1 || p.Reasons[0].Reason != reasonSentinel || p.Reasons[0].Layer != "unit" ||
		p.Reasons[0].UnitID == nil || *p.Reasons[0].UnitID != u.ID {
		t.Errorf("security path = %+v, want the reason recorded at dispatch", p)
	}
	p, raw := drWallsPath(t, e.srv, ownerCookie, edited.ID, drWild)
	if p.ReasonRequired || p.Reasons != nil || strings.Contains(raw, reasonSentinel) || strings.Contains(raw, "reason_required") {
		t.Errorf("owner walls = %+v, want neither field and no sentinel: %s", p, raw)
	}

	noPatterns := e.srv
	withFiles := e.otherServer(func(c *Config) { c.EgressReasonPatterns = []string{"files.example"} })
	withOther := e.otherServer(func(c *Config) { c.EgressReasonPatterns = []string{"other.example"} })

	files := runWallsPGRun(t, e, owner, nil, created, nil)
	runWallsPGRows(t, e, files.ID, drResolve([]string{"files.example"}, &[]dispatchDomainReason{{Entry: "files.example", Reasons: []dispatchDomainReasonLayer{}}}))
	if p, _ := drWallsPath(t, noPatterns, e.alice, files.ID, "files.example"); !p.ReasonRequired {
		t.Errorf("a run dispatched with files.example a shared host, read with no patterns = %+v, want reason_required", p)
	}
	other := runWallsPGRun(t, e, owner, nil, created, nil)
	runWallsPGRows(t, e, other.ID, drResolve([]string{"other.example"}, &[]dispatchDomainReason{}))
	if p, _ := drWallsPath(t, withOther, e.alice, other.ID, "other.example"); p.ReasonRequired || p.Reasons != nil {
		t.Errorf("a run dispatched with no patterns, read with other.example a shared host = %+v, want not required", p)
	}
	legacy := runWallsPGRun(t, e, owner, nil, created, nil)
	runWallsPGRows(t, e, legacy.ID, drResolve([]string{drWild, "files.example"}, nil))
	for _, srv := range []*Server{noPatterns, withFiles} {
		for _, entry := range []string{drWild, "files.example"} {
			if p, _ := drWallsPath(t, srv, e.alice, legacy.ID, entry); p.ReasonRequired || p.Reasons != nil {
				t.Errorf("a pre-reasons envelope's %s = %+v, want neither field", entry, p)
			}
		}
	}
}

// TestDomainReasonsBoundaryOverlappingWriters (CHECK f, CX pair): writer 1 holds the boundary target lock and writes
// a reason on the legacy wildcard; writer 2, a PUT changing the limits and omitting the map, starts while writer 1
// is open and is seen waiting on a lock before writer 1 commits. Without If-Match writer 2 re-reads and keeps
// writer 1's reason; with an If-Match from before writer 1 it is 412. On the old code writer 2 read the boundary
// unlocked, waited only at its upsert, and wrote the wildcard back with no reason.
func TestDomainReasonsBoundaryOverlappingWriters(t *testing.T) {
	for _, withIfMatch := range []bool{false, true} {
		t.Run(map[bool]string{false: "no If-Match", true: "If-Match from before"}[withIfMatch], func(t *testing.T) {
			e := newGovEnvOn(t, throwawayPGPool(t))
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			allowed := []string{drWild, drNarrow}
			if _, err := e.pg.PutBoundary(ctx, types.BoundaryWrite{Mode: types.BoundaryNoLimits, Spec: types.BoundarySpec{AllowedDomains: &allowed},
				DomainReasons: &map[string]string{drNarrow: "narrow"}}, "seed"); err != nil {
				t.Fatal(err)
			}
			_, etag := drServedBoundary(t, e)

			// Writer 1 is on a pool of its own: this goroutine polls e.pool while it holds the lock (WARDYN_TEST_POOL_GUARD).
			holdPool, err := pgxpool.New(ctx, e.pool.Config().ConnString())
			if err != nil {
				t.Fatal(err)
			}
			defer holdPool.Close()
			tx, err := holdPool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(context.Background()) }()
			if err := store.LockGovernanceTarget(ctx, tx, govKindBoundary); err != nil {
				t.Fatal(err)
			}
			one := map[string]string{drWild: "writer one", drNarrow: "narrow"}
			if _, err := store.PutBoundaryQ(ctx, tx, types.BoundaryWrite{Mode: types.BoundaryNoLimits,
				Spec: types.BoundarySpec{AllowedDomains: &allowed}, DomainReasons: &one}, "writer-1"); err != nil {
				t.Fatal(err)
			}
			var pid1 int
			if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid1); err != nil {
				t.Fatal(err)
			}

			done := make(chan *httptest.ResponseRecorder, 1)
			h := panicFails(t, e.srv.Handler())
			go func() {
				r := httptest.NewRequest(http.MethodPut, "/api/v1/governance/boundary", strings.NewReader(drBoundaryBody(allowed, nil, 600))).WithContext(ctx)
				if withIfMatch {
					r.Header.Set("If-Match", etag)
				}
				r.AddCookie(e.alice)
				w := httptest.NewRecorder()
				h.ServeHTTP(w, r)
				done <- w
			}()
			for waiting := false; !waiting; {
				select {
				case w := <-done:
					t.Fatalf("writer 2 returned %d %s without waiting on a lock", w.Code, w.Body)
				case <-ctx.Done():
					t.Fatal("writer 2 was never seen waiting on a lock")
				default:
				}
				var n int
				if err := e.pool.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database()
					AND wait_event_type = 'Lock' AND pid <> pg_backend_pid() AND pid <> $1`, pid1).Scan(&n); err != nil {
					t.Fatal(err)
				}
				waiting = n > 0
				time.Sleep(10 * time.Millisecond)
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			var w *httptest.ResponseRecorder
			select {
			case w = <-done:
			case <-ctx.Done():
				t.Fatal("writer 2 did not return")
			}
			want := http.StatusOK
			if withIfMatch {
				want = http.StatusPreconditionFailed
			}
			if w.Code != want {
				t.Fatalf("writer 2 = %d %s, want %d", w.Code, w.Body, want)
			}
			if got := drBoundaryColumn(t, e); !maps.Equal(got, one) {
				t.Errorf("reasons after both writers = %v, want writer one's %v", got, one)
			}
		})
	}
}

// A unit admin reading GET /audit with no run_id gets the rows of a run they created in the member view,
// and that view withholds the run.policy.resolve row's domain_reasons, as the owner's own trail does. The
// same row of another person's run in the unit goes through the unit view, which never serves the key.
// A security admin still reads the reasons.
func TestDomainReasonsUnitFeedOwnRunWithheld(t *testing.T) {
	e := newUnitAuditEnv(t)
	record := map[string]any{"allowed_domains": []string{drWild},
		"domain_reasons": []dispatchDomainReason{{Entry: drWild, Reasons: []dispatchDomainReasonLayer{{Layer: "unit", Reason: reasonSentinel}}}}}
	e.seedRow(&e.runOwnA, "run.policy.resolve", e.runOwnA.String(), record)
	e.seedRow(&e.runA, "run.policy.resolve", e.runA.String(), record)

	w := e.call(e.adminA, http.MethodGet, "/api/v1/audit", "")
	if w.Code != http.StatusOK || strings.Contains(w.Body.String(), reasonSentinel) {
		t.Fatalf("a unit admin's feed: %d, holds the reason = %v", w.Code, strings.Contains(w.Body.String(), reasonSentinel))
	}
	feed := uaRows(t, "/api/v1/audit", w)
	for name, run := range map[string]uuid.UUID{"their own run": e.runOwnA, "another person's run": e.runA} {
		row, ok := uaRow(feed, run, "run.policy.resolve")
		if !ok {
			t.Fatalf("%s: the unit feed has no run.policy.resolve row", name)
		}
		if _, has := uaDataKeys(t, row)["domain_reasons"]; has {
			t.Errorf("%s: the unit feed serves domain_reasons: %s", name, row.Data)
		}
	}
	if own, _ := uaRow(feed, e.runOwnA, "run.policy.resolve"); !strings.Contains(string(own.Data), drWild) {
		t.Errorf("their own run's row lost the rest of the member view: %s", own.Data)
	}
	if body := e.call(e.adminA, http.MethodGet, "/api/v1/audit?run_id="+e.runOwnA.String(), "").Body.String(); strings.Contains(body, reasonSentinel) {
		t.Errorf("a unit admin's own run's trail serves the reason")
	}
	if body := e.call(e.alice, http.MethodGet, "/api/v1/audit?run_id="+e.runOwnA.String(), "").Body.String(); !strings.Contains(body, reasonSentinel) {
		t.Errorf("a security admin's read of the run lost the reason")
	}
}
