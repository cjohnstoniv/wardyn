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
	workloadRunIn := func(t *testing.T, runIn string) {
		t.Helper()
		if _, err := e.pool.Exec(ctx, `INSERT INTO workloads (owner, name, source, run_in, intent, digest, created_by)
			VALUES ('sub-reuse', $1, 'api', $2, '{}', 'seed', 'seed')`, "reuse-"+uuid.NewString()[:8], runIn); err != nil {
			t.Fatal(err)
		}
	}
	// In a form the launch still reads as the id: braced, upper case, padded.
	workload := func(t *testing.T, id uuid.UUID) { workloadRunIn(t, " {"+strings.ToUpper(id.String())+"} ") }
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

	// A workload's run_in in each form: a create at the id, direct or held, is refused exactly when the
	// launch would read run_in as that id, and goes through when it would not.
	for _, f := range runInForms {
		t.Run("run_in "+f.name, func(t *testing.T) {
			old := uuid.New()
			workloadRunIn(t, f.form(old))
			want := runInParsesTo(f.form(old), old)
			w := e.admin(http.MethodPut, unitPath(old), profileBody("reuse-form-"+old.String()[:8], "pypi.org"))
			if refused := w.Code == http.StatusNotFound && errorReason(w) == reasonGovernanceUnitNotFoundByID; refused != want ||
				(!want && w.Code != http.StatusOK) {
				t.Fatalf("direct create, run_in %q = %d %s; want refused %v", f.form(old), w.Code, w.Body, want)
			}

			later := uuid.New()
			ch := e.pending(e.call(e.alice, http.MethodPut, unitPath(later), profileBody("reuse-form-held-"+later.String()[:8], "pypi.org")))
			workloadRunIn(t, f.form(later))
			want = runInParsesTo(f.form(later), later)
			w = e.call(e.bob, http.MethodPost, "/api/v1/governance/changes/"+ch.ID.String()+"/approve", "")
			if refused := w.Code == http.StatusNotFound && errorReason(w) == reasonGovernanceUnitNotFoundByID; refused != want ||
				(!want && w.Code != http.StatusOK) {
				t.Fatalf("approving a held create, run_in %q = %d %s; want refused %v", f.form(later), w.Code, w.Body, want)
			}
			if _, err := e.pg.GetGovernanceUnit(ctx, later); (err == nil) == want {
				t.Fatalf("unit at %s after the approval: %v; want it made %v", later, err, !want)
			}
		})
	}
}

// runInForms are run_in selectors built from an id: the forms uuid.Parse takes by length, values close to
// them that it refuses, and padding strings.TrimSpace strips. Whether each names the id is never written
// here; runInParsesTo derives it from the launch's own read.
var runInForms = []struct {
	name string
	form func(uuid.UUID) string
}{
	{"36", uuid.UUID.String},
	{"36 upper case", func(id uuid.UUID) string { return strings.ToUpper(id.String()) }},
	{"38 braces", func(id uuid.UUID) string { return "{" + id.String() + "}" }},
	{"38 other outer bytes", func(id uuid.UUID) string { return "<" + id.String() + ">" }},
	{"38 hex outer bytes", func(id uuid.UUID) string { return "a" + id.String() + "f" }},
	{"45 urn lower case", func(id uuid.UUID) string { return "urn:uuid:" + id.String() }},
	{"45 urn upper case", func(id uuid.UUID) string { return "URN:UUID:" + strings.ToUpper(id.String()) }},
	{"45 another prefix", func(id uuid.UUID) string { return "urn:uuix:" + id.String() }},
	{"32", func(id uuid.UUID) string { return strings.ReplaceAll(id.String(), "-", "") }},
	{"padded", func(id uuid.UUID) string { return " \t" + id.String() + "\n\u00a0\u3000" }},
	{"padded 38", func(id uuid.UUID) string { return "\u2028{" + id.String() + "}\v" }},
	{"non-hex digit", func(id uuid.UUID) string { return id.String()[:35] + "g" }},
	{"hyphen moved", func(id uuid.UUID) string { s := id.String(); return s[:8] + s[9:13] + "-" + s[13:] }},
	{"37", func(id uuid.UUID) string { return "{" + id.String() }},
	{"multi-byte outer", func(id uuid.UUID) string { return "\u00e9" + id.String() }},
}

// runInParsesTo is whether a launch reads run_in v as id: runInFromRequest's own read.
func runInParsesTo(v string, id uuid.UUID) bool {
	got, err := uuid.Parse(strings.TrimSpace(v))
	return err == nil && got == id
}
