// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// More run-input tests on real Postgres: who may use the doors, the BYOI order of selftest, staging and task, person
// erasure, the delete cascade, and a count that cannot be read. Guarded by WARDYN_TEST_PG.

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// switchOn stores the run-inputs switch on, keeping the rest of the site config.
func switchOn(t *testing.T, pg store.PG) {
	t.Helper()
	ctx := context.Background()
	sc, err := pg.GetSiteConfig(ctx)
	if err != nil {
		t.Fatal(err)
	}
	on := true
	if sc.FeatureSwitches == nil {
		sc.FeatureSwitches = &types.SiteFeatureSwitches{}
	}
	sc.FeatureSwitches.RunInputs = &types.RunInputsFeature{Enabled: &on}
	if _, err := pg.PutSiteConfig(ctx, sc); err != nil {
		t.Fatal(err)
	}
}

// A person with a session and a service identity each upload, bind an input in a create, and delete another.
func TestRunInputs_PersonalAndServicePositives(t *testing.T) {
	e := newSvcEnv(t)
	switchOn(t, e.st)
	e.h.srv.cfg.Runner = exitingRunner{&fakeRunner{}}
	e.mustCreate(t, svcName, svcSponsor)
	tok := e.mustMint(t, e.sponsor, svcName)
	pol := e.plainPolicy(t, "inputs-pol")
	callers := map[string]func(method, path, body string) *httptest.ResponseRecorder{
		"session member": func(method, path, body string) *httptest.ResponseRecorder {
			return doSSO(t, e.h.srv, method, path, e.sponsor, body)
		},
		"service identity": func(method, path, body string) *httptest.ResponseRecorder {
			return e.as(t, tok.Token, method, path, body)
		},
	}
	for name, call := range callers {
		t.Run(name, func(t *testing.T) {
			var up struct{ ID uuid.UUID }
			w := call(http.MethodPost, "/api/v1/run-inputs?name="+strings.ReplaceAll(name, " ", "-")+".bin", "bytes")
			if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &up) != nil {
				t.Fatalf("upload = %d %s", w.Code, w.Body)
			}
			b, _ := json.Marshal([]uuid.UUID{up.ID})
			w = call(http.MethodPost, "/api/v1/runs", `{"agent":"`+types.AssistantHarness+`","task":"t","policy_id":"`+pol+`","inputs":`+string(b)+`}`)
			if w.Code != http.StatusCreated {
				t.Fatalf("create with the input = %d %s", w.Code, w.Body)
			}
			var gone struct{ ID uuid.UUID }
			w = call(http.MethodPost, "/api/v1/run-inputs?name=spare.bin", "x")
			if w.Code != http.StatusCreated || json.Unmarshal(w.Body.Bytes(), &gone) != nil {
				t.Fatalf("second upload = %d %s", w.Code, w.Body)
			}
			if w := call(http.MethodDelete, "/api/v1/run-inputs/"+gone.ID.String(), ""); w.Code != http.StatusNoContent {
				t.Errorf("delete = %d %s, want 204", w.Code, w.Body)
			}
		})
	}
}

// A portal's delegated token cannot name inputs in a create or a preflight: 403 run_inputs_delegated, before any
// lookup, so an id that exists and one that does not get the same body.
func TestRunInputs_DelegatedCreateAndPreflightRefused(t *testing.T) {
	e := newDelegationPG(t)
	switchOn(t, e.st)
	portal, cred := e.registerPortal(t, delegGroup)
	e.storePersonSecret(t)
	strict := e.storePolicy(t, "strict", "x", true)
	tok := e.delegate(t, portal, cred, delegPerson, delegPersonEmail, delegGroup)
	up := doSSO(t, e.h.srv, http.MethodPost, "/api/v1/run-inputs?name=a.bin", e.admin, "x")
	var real struct{ ID uuid.UUID }
	if up.Code != http.StatusCreated || json.Unmarshal(up.Body.Bytes(), &real) != nil {
		t.Fatalf("upload = %d %s", up.Code, up.Body)
	}
	for _, path := range []string{"/api/v1/runs", "/api/v1/runs/preflight"} {
		body := func(id uuid.UUID) string {
			return `{"agent":"` + types.AssistantHarness + `","task":"t","policy_id":"` + strict + `","inputs":["` + id.String() + `"]}`
		}
		known := do(t, e.h.srv, http.MethodPost, path, tok, body(real.ID))
		unknown := do(t, e.h.srv, http.MethodPost, path, tok, body(uuid.New()))
		wantReason(t, known, http.StatusForbidden, reasonRunInputsDelegated)
		wantReason(t, unknown, http.StatusForbidden, reasonRunInputsDelegated)
		if known.Body.String() != unknown.Body.String() {
			t.Errorf("%s: an existing id answered %q, an unknown id %q: they must match", path, known.Body, unknown.Body)
		}
	}
}

// A BYOI run with an input runs its selftest, then the staging, then the task, in that order.
func TestStageRunInputs_BYOIAfterSelftest(t *testing.T) {
	e := newInputsEnv(t, true)
	run := e.seeded("tester", types.RunRunning, "x")
	run.Task = "do the work"
	e.srv.startAgentsOrIdle(context.Background(), run, nil, "ref", "wardyn-byoi/img", false, runnerExecution{}, nil, nil)
	deadline := time.Now().Add(10 * time.Second)
	for {
		e.sr.mu.Lock()
		n := len(e.sr.argvs)
		e.sr.mu.Unlock()
		if n >= 3 || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	e.sr.mu.Lock()
	defer e.sr.mu.Unlock()
	if len(e.sr.argvs) < 3 {
		t.Fatalf("execs = %q, want the selftest, the staging and the task", e.sr.argvs)
	}
	if got, want := strings.Join(e.sr.argvs[0], " "), strings.Join(runner.SelftestArgv(), " "); got != want {
		t.Errorf("first exec = %q, want the selftest %q", got, want)
	}
	if a := e.sr.argvs[1]; len(a) < 4 || a[3] != "wardyn-stage-inputs" {
		t.Errorf("second exec = %q, want the staging", a)
	}
	if a := e.sr.argvs[2]; len(a) > 3 && a[3] == "wardyn-stage-inputs" {
		t.Errorf("third exec = %q, want the task", a)
	}
	if got := strings.Join(e.sr.log[:4], " "); got != "exec wait exec wait" {
		t.Errorf("calls = %q, want the selftest and its wait before the staging and its wait", got)
	}
}

// Person erasure deletes unbound and bound inputs and says how many; a run that still starts afterwards finds fewer
// rows than its count and fails closed.
func TestEraseRunTasks_DeletesRunInputs_pg(t *testing.T) {
	e := newInputsEnv(t, true)
	ctx := context.Background()
	if _, err := e.pg.InsertRunInput(ctx, store.RunInput{Owner: "tester", Name: "unbound", Size: 1, SHA256: strings.Repeat("a", 64),
		ExpiresAt: time.Now().Add(time.Hour)}, []byte("x"), 32, 64<<20); err != nil {
		t.Fatal(err)
	}
	queued := e.seeded("tester", types.RunQueued, "x")
	running := e.seeded("tester", types.RunRunning, "x")
	other := e.seeded("someone-else", types.RunRunning, "x")
	out, err := e.srv.eraseRunTasks(ctx, "tester")
	if err != nil {
		t.Fatal(err)
	}
	m, ok := out.(map[string]any)
	if !ok || m["run_inputs_deleted"] != int64(3) {
		t.Errorf("out = %v, want run_inputs_deleted 3", out)
	}
	if n := e.count(`SELECT count(*) FROM run_inputs WHERE owner = $1`, "tester"); n != 0 {
		t.Errorf("%d of the person's inputs stayed", n)
	}
	if n := e.count(`SELECT count(*) FROM run_inputs WHERE run_id = $1`, other.ID); n != 1 {
		t.Errorf("another person's input count = %d, want it untouched", n)
	}
	// A run promoted from the queue after the erase reads fewer rows than its count and fails closed.
	if e.srv.stageRunInputs(ctx, running, "ref") || e.state(running.ID) != types.RunFailed {
		t.Error("a run whose inputs were erased started")
	}
	if n := e.count(`SELECT input_count FROM agent_runs WHERE id = $1`, queued.ID); n != 1 {
		t.Errorf("the queued run's input_count = %d, want it kept", n)
	}
}

// Deleting a run row deletes the inputs bound to it.
func TestRunInputs_CascadeOnRunDelete_pg(t *testing.T) {
	e := newInputsEnv(t, true)
	run := e.seeded("tester", types.RunCompleted, "x")
	if _, err := e.pool.Exec(context.Background(), `DELETE FROM agent_runs WHERE id = $1`, run.ID); err != nil {
		t.Fatal(err)
	}
	if n := e.count(`SELECT count(*) FROM run_inputs WHERE run_id = $1`, run.ID); n != 0 {
		t.Errorf("%d inputs outlived their run", n)
	}
}

// countFails is a store whose input count cannot be read.
type countFails struct{ store.PG }

func (countFails) RunInputCount(context.Context, uuid.UUID) (int, error) {
	return 0, errors.New("no database")
}

// A run whose input count cannot be read does not start its task: the step is count.
func TestStageRunInputs_CountReadErrorFailsClosed(t *testing.T) {
	e := newInputsEnv(t, true)
	run := e.seeded("tester", types.RunRunning, "x")
	srv := e.otherServer(func(c *Config) { c.Store = countFails{e.pg} })
	if srv.stageRunInputs(context.Background(), run, "ref") {
		t.Fatal("staging reported success with an unreadable count")
	}
	for _, c := range e.sr.calls() {
		if c == "exec" {
			t.Error("the sandbox was exec'd")
		}
	}
	if e.state(run.ID) != types.RunFailed {
		t.Errorf("state = %s, want FAILED", e.state(run.ID))
	}
	rows := e.audits("run.input.stage")
	if len(rows) != 1 || !strings.Contains(string(rows[0].Data), `"step":"count"`) {
		t.Errorf("audit rows = %+v, want one failure with step count", rows)
	}
}
