// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Suspending a service identity ends its waiting runs as well as its running ones (#3790): the sign-out
// dialog's "Also suspend these services" box tells the admin so, and the PATCH is the one it sends.

// killReasons are the reasons of the run.kill rows written for run so far.
func (e svcEnv) killReasons(t *testing.T, run uuid.UUID) []string {
	t.Helper()
	var out []string
	for _, ev := range e.h.audit.snapshot() {
		if ev.Action != "run.kill" || ev.RunID == nil || *ev.RunID != run {
			continue
		}
		var d struct {
			Reason string `json:"reason"`
		}
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			t.Fatalf("run.kill data %s: %v", ev.Data, err)
		}
		out = append(out, d.Reason)
	}
	return out
}

func (e svcEnv) runState(t *testing.T, id uuid.UUID) types.RunState {
	t.Helper()
	run, err := e.st.GetRun(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return run.State
}

func TestPG_SuspendEndsQueuedRunsAsWellAsRunning(t *testing.T) {
	e := newSponsorEnv(t)
	waiting := e.seedRun(t, svcPrin, func(r *types.AgentRun) { r.State, r.SandboxRef, r.Interactive = types.RunQueued, "", false })
	running := e.seedRun(t, svcPrin, nil)
	bystander := e.seedRun(t, bossPrn, func(r *types.AgentRun) { r.State, r.SandboxRef, r.Interactive = types.RunQueued, "", false })

	if w := doSSO(t, e.h.srv, http.MethodPatch, "/api/v1/service-identities/"+svcName, e.sec, `{"suspended":true}`); w.Code != http.StatusOK {
		t.Fatalf("PATCH suspended = %d %s, want 200", w.Code, w.Body.String())
	}

	for name, id := range map[string]uuid.UUID{"queued": waiting.ID, "running": running.ID} {
		if got := e.runState(t, id); got != types.RunKilled {
			t.Errorf("the identity's %s run = %s after the suspend, want KILLED", name, got)
		}
		if got := e.killReasons(t, id); len(got) != 1 || got[0] != killReasonServiceSuspended {
			t.Errorf("run.kill rows for the %s run = %v, want one with reason %s", name, got, killReasonServiceSuspended)
		}
	}
	if got := e.runState(t, bystander.ID); got != types.RunQueued {
		t.Errorf("another identity's queued run = %s, want QUEUED", got)
	}

	// A resume brings back no run that ended.
	if w := doSSO(t, e.h.srv, http.MethodPatch, "/api/v1/service-identities/"+svcName, e.sec, `{"suspended":false}`); w.Code != http.StatusOK {
		t.Fatalf("PATCH resume = %d %s, want 200", w.Code, w.Body.String())
	}
	if got := e.runState(t, waiting.ID); got != types.RunKilled {
		t.Errorf("the killed queued run = %s after a resume, want KILLED", got)
	}
}

// A waiting run the suspend's kill missed (queued as the suspend landed) is refused at its start while the
// identity is suspended, and starts once it is resumed: the start reads the identity as the PATCH leaves it.
func TestPG_QueuedRunTheSuspendMissedIsRefusedUntilResumed(t *testing.T) {
	e := newSponsorEnv(t)
	si, err := e.st.GetServiceIdentity(t.Context(), svcName)
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(10 * time.Millisecond)
	queuedAt := time.Now()
	time.Sleep(10 * time.Millisecond)
	owner := serviceAuthority(si, svcSponsor)
	live := func() bool {
		t.Helper()
		ok, err := e.h.srv.queueOwnerLive(t.Context(), owner, queuedAt)
		if err != nil {
			t.Fatal(err)
		}
		return ok
	}
	set := func(suspended bool) {
		t.Helper()
		if _, err := e.st.UpdateServiceIdentity(t.Context(), svcName, store.ServiceIdentityChange{Suspended: &suspended, By: "sec"}); err != nil {
			t.Fatal(err)
		}
	}

	if !live() {
		t.Fatal("control: a queued run of an active identity must be live at its start")
	}
	set(true) // the store change alone, which ends no run: the kill the PATCH makes is what this stands in for missing
	if live() {
		t.Error("a queued run's start while its identity is suspended is live, want refused")
	}
	set(false)
	if !live() {
		t.Error("a queued run's start after the identity is resumed is refused, want live")
	}
}

// GET /service-identities?sponsor= lists only the identities that person sponsors: it is what the sign-out dialog
// reads. Without it, or with it empty, every identity is listed.
func TestPG_ListServiceIdentitiesNarrowsBySponsor(t *testing.T) {
	e := newSvcEnv(t)
	e.mustCreate(t, "bot-a1", svcSponsor)
	e.mustCreate(t, "bot-a2", svcSponsor)
	e.mustCreate(t, "bot-b1", svcSponsor2)
	list := func(query string) []string {
		t.Helper()
		w := doSSO(t, e.h.srv, http.MethodGet, "/api/v1/service-identities"+query, e.sec, "")
		if w.Code != http.StatusOK {
			t.Fatalf("GET /service-identities%s = %d %s, want 200", query, w.Code, w.Body.String())
		}
		var out []types.ServiceIdentity
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		names := make([]string, 0, len(out))
		for _, si := range out {
			names = append(names, si.Name)
		}
		return names
	}
	for query, want := range map[string][]string{
		"?sponsor=" + svcSponsor:  {"bot-a1", "bot-a2"},
		"?sponsor=" + svcSponsor2: {"bot-b1"},
		"?sponsor=nobody":         {},
		"":                        {"bot-a1", "bot-a2", "bot-b1"},
		"?sponsor=":               {"bot-a1", "bot-a2", "bot-b1"},
	} {
		if got := list(query); !slices.Equal(got, want) {
			t.Errorf("GET /service-identities%s = %v, want %v", query, got, want)
		}
	}
}

// A run an earlier release killed whose teardown failed carries no teardown owed mark. Migration 0712 marks it from
// what the database still shows (its sandbox never confirmed stopped) and leaves a killed run with nothing unfinished
// alone, so the first suspend after the upgrade tears the unfinished one down again and clears its mark.
func TestPG_FirstSuspendAfterTheUpgradeFinishesAnEarlierFailedTeardown(t *testing.T) {
	e := newSponsorEnv(t)
	left := e.seedRun(t, svcPrin, func(r *types.AgentRun) { r.State = types.RunKilled })
	done := e.seedRun(t, svcPrin, func(r *types.AgentRun) { r.State, r.SandboxRef = types.RunKilled, "" })
	owed := func(id uuid.UUID) bool {
		t.Helper()
		var set bool
		if err := e.pool.QueryRow(t.Context(), `SELECT teardown_owed_at IS NOT NULL FROM agent_runs WHERE id = $1`, id).Scan(&set); err != nil {
			t.Fatal(err)
		}
		return set
	}
	if owed(left.ID) || owed(done.ID) {
		t.Fatal("a seeded run is marked before the migration runs")
	}
	sql, err := os.ReadFile("../db/migrations/0712_agent_runs_teardown_owed.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(t.Context(), string(sql)); err != nil {
		t.Fatalf("running the migration: %v", err)
	}
	if !owed(left.ID) || owed(done.ID) {
		t.Fatalf("after the migration: unfinished run owed %v, finished run owed %v; want true and false", owed(left.ID), owed(done.ID))
	}

	if w := doSSO(t, e.h.srv, http.MethodPatch, "/api/v1/service-identities/"+svcName, e.sec, `{"suspended":true}`); w.Code != http.StatusOK {
		t.Fatalf("PATCH suspended = %d %s, want 200", w.Code, w.Body.String())
	}
	if got := e.killReasons(t, left.ID); len(got) != 1 || got[0] != killReasonServiceSuspended {
		t.Errorf("run.kill rows for the unfinished run = %v, want one with reason %s", got, killReasonServiceSuspended)
	}
	if got := e.killReasons(t, done.ID); len(got) != 0 {
		t.Errorf("run.kill rows for the finished run = %v, want none", got)
	}
	if owed(left.ID) || e.runState(t, left.ID) != types.RunKilled {
		t.Errorf("after the suspend the unfinished run is owed %v in state %s; want not owed and KILLED", owed(left.ID), e.runState(t, left.ID))
	}
}

// A service run whose runner is revoked is sent no stop when a suspend or retire ends it, as the sweep's recovery
// sends none: its sandbox went with the runner, which no longer answers. Otherwise every repeat fails on the
// unreachable runner and the mark never clears. Two ways in: a run an earlier release's runner revocation left KILLED
// with its ref set, which migration 0712 marks; and a run this release marked when its stop failed, whose runner is
// revoked after. endServiceRuns returning no error is what lets the suspend and the retire answer 200.
func TestPG_EndServiceRunsSendsNoStopToARevokedRunner(t *testing.T) {
	const svc = "service:ops-bot"
	for _, tc := range []struct {
		name       string
		backfilled bool
	}{{"marked by the upgrade", true}, {"marked by a failed stop, runner revoked after", false}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAdmissionFixture(t)
			audit := &syncAudit{}
			unrouted := &unroutedKillRunner{fakeRunner: &fakeRunner{}}
			f.srv.cfg.Audit, f.srv.cfg.Runner = audit, unrouted
			exec := func(sql string, args ...any) {
				t.Helper()
				if _, err := f.pool.Exec(f.ctx, sql, args...); err != nil {
					t.Fatal(err)
				}
			}
			revoke := func() {
				t.Helper()
				if _, err := f.st.RevokeRunner(f.ctx, f.rn.ID, time.Now().UTC(), "admin@example.com", ""); err != nil {
					t.Fatalf("revoke the runner: %v", err)
				}
			}
			owed := func() bool {
				t.Helper()
				var set bool
				if err := f.pool.QueryRow(f.ctx, `SELECT teardown_owed_at IS NOT NULL FROM agent_runs WHERE id = $1`, f.run.ID).Scan(&set); err != nil {
					t.Fatal(err)
				}
				return set
			}
			exec(`UPDATE agent_runs SET created_by = $2 WHERE id = $1`, f.run.ID, svc)
			r := httptest.NewRequest(http.MethodPatch, "/api/v1/service-identities/ops-bot", nil).WithContext(withOIDCHuman(f.ctx, "sub-secadmin"))
			if tc.backfilled {
				exec(`UPDATE agent_runs SET state = 'KILLED', ended_at = now() WHERE id = $1`, f.run.ID)
				revoke()
				sql, err := os.ReadFile("../db/migrations/0712_agent_runs_teardown_owed.sql")
				if err != nil {
					t.Fatal(err)
				}
				exec(string(sql))
			} else {
				if _, err := f.srv.endServiceRuns(r, svc, killReasonServiceSuspended); err == nil {
					t.Fatal("the first end succeeded with the runner unreachable")
				}
				revoke()
			}
			if !owed() {
				t.Fatal("the run is not marked teardown owed before the repeat")
			}

			stops := unrouted.kills.Load()
			if left, err := f.srv.endServiceRuns(r, svc, killReasonServiceSuspended); err != nil || len(left) != 0 {
				t.Fatalf("the repeat = %v, %v; want no run left and no error", left, err)
			}
			if got := unrouted.kills.Load(); got != stops {
				t.Errorf("stops sent to the revoked runner on the repeat = %d, want none", got-stops)
			}
			if owed() {
				t.Error("the run is still marked teardown owed after the repeat")
			}
			kills := audit.eventsFor(f.run.ID, "run.kill")
			if len(kills) == 0 || kills[len(kills)-1].Outcome != "success" {
				t.Fatalf("run.kill rows = %+v, want the repeat's last one a success", kills)
			}
			if data := leaseAuditData(t, kills[len(kills)-1]); data["sandbox_stop"] != "runner_revoked" || data["reason"] != killReasonServiceSuspended {
				t.Errorf("the repeat's run.kill data = %v, want sandbox_stop runner_revoked and reason %s", data, killReasonServiceSuspended)
			}
		})
	}
}
