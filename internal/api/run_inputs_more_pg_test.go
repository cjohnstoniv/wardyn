// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// More run-input tests on real Postgres: who may use the doors, the BYOI order of selftest, staging and task, person
// erasure, the delete cascade, and a count that cannot be read. Guarded by WARDYN_TEST_PG.

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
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
	e.h.srv.cfg.Runner = newStageRunner()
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
	if got := strings.Join(e.sr.log[:4], " "); got != "exec wait stream wait" { // the staging is its own unrecorded stream, never the generic exec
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
	if e.stage(running) || e.state(running.ID) != types.RunFailed {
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

// flakyCount is a store whose input count fails on the calls named, and counts how often it is asked.
type flakyCount struct {
	PG                  store.PG
	failFrom, failUntil int // 1-based call numbers; every call in [failFrom, failUntil] errors
	calls               *int
}

func (f flakyCount) RunInputCount(ctx context.Context, id uuid.UUID) (int, error) {
	*f.calls++
	if *f.calls >= f.failFrom && *f.calls <= f.failUntil {
		return 0, errors.New("no database")
	}
	return f.PG.RunInputCount(ctx, id)
}

// A single unreadable count ends the run before anything is claimed: nothing is staged, no exec is made, and the
// refusal is the count's own step, not a placement one.
func TestRunInputs_UnreadableCountRefusesBeforeClaim(t *testing.T) {
	e := newInputsEnv(t, true)
	run := e.seeded("tester", types.RunPending, "x")
	run.InputCount = 0
	n := 0
	srv := e.otherServer(func(c *Config) { c.Store = overPG(flakyCount{PG: e.pg, failFrom: 1, failUntil: 1, calls: &n}) })
	if srv.runInputsPlaceable(context.Background(), &run) {
		t.Fatal("a run whose count could not be read was placed")
	}
	if e.state(run.ID) != types.RunFailed || len(e.sr.calls()) != 0 {
		t.Errorf("state = %s, calls = %v, want FAILED and no exec", e.state(run.ID), e.sr.calls())
	}
	rows := e.audits("run.input.stage")
	if len(rows) != 1 || !strings.Contains(string(rows[0].Data), `"step":"count"`) {
		t.Errorf("audit rows = %+v, want one failure with step count", rows)
	}
}

// The count is read once: after a good read, the environment and the staging use it and ask the store nothing, so a
// later transient error cannot start a task without its inputs.
func TestRunInputs_CountReadOnceThenCarried(t *testing.T) {
	e := newInputsEnv(t, true)
	run := e.seeded("tester", types.RunPending, "x")
	run.InputCount = 0
	n := 0
	srv := e.otherServer(func(c *Config) { c.Store = overPG(flakyCount{PG: e.pg, failFrom: 2, failUntil: 100, calls: &n}) })
	if !srv.runInputsPlaceable(context.Background(), &run) || run.InputCount != 1 {
		t.Fatalf("placeable with count %d, want true and 1", run.InputCount)
	}
	env := map[string]string{}
	srv.applyRunInputsEnv(env, run)
	if env["WARDYN_INPUTS_DIR"] == "" {
		t.Error("the environment did not name the inputs folder")
	}
	if !srv.stageRunInputs(context.Background(), run, "ref", runnerExecution{}) {
		t.Error("staging refused though the count was read")
	}
	if n != 1 {
		t.Errorf("the store was asked for the count %d times, want once", n)
	}
}

// A queued run reloaded from the store has no count of its own: dispatch reads the durable one, and a reloaded run on
// a substrate that cannot stage is refused before it is claimed.
func TestRunInputs_ReloadedQueuedRunReadsDurableCount(t *testing.T) {
	e := newInputsEnv(t, true)
	queued := e.seeded("tester", types.RunQueued, "x")
	reloaded, err := e.pg.GetRun(context.Background(), queued.ID)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.InputCount != 0 {
		t.Fatalf("a reloaded run carries count %d before dispatch reads it", reloaded.InputCount)
	}
	e.srv.cfg.Runner = routedTo{e.sr.exitingRunner.fakeRunner, "localtmux"}
	// Dispatch sees the run after the queue promoted it, so the row is PENDING when the refusal ends it.
	if _, err := e.pool.Exec(context.Background(), `UPDATE agent_runs SET state = 'PENDING' WHERE id = $1`, queued.ID); err != nil {
		t.Fatal(err)
	}
	reloaded.State = types.RunPending
	if e.srv.runInputsPlaceable(context.Background(), &reloaded) {
		t.Fatal("a reloaded run with inputs was placed on a substrate that cannot stage")
	}
	if reloaded.InputCount != 1 || e.state(queued.ID) != types.RunFailed || len(e.sr.calls()) != 0 {
		t.Errorf("count = %d, state = %s, calls = %v; want the durable 1, FAILED and no exec", reloaded.InputCount, e.state(queued.ID), e.sr.calls())
	}
}

// Staging goes through its own unrecorded stream, never the generic exec, and what the image prints on either of its
// streams reaches no log and no audit row.
func TestStageRunInputs_UsesUnrecordedStreamAndKeepsOutputOut(t *testing.T) {
	logs := &safeBuf{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	const marker = "STAGE-DIAGNOSTIC-MARKER-5e2a"
	e := newInputsEnv(t, true)
	e.sr.marker = marker
	e.sr.code = 13
	run := e.seeded("tester", types.RunRunning, "x")
	if e.stage(run) {
		t.Fatal("staging reported success on exit 13")
	}
	for _, c := range e.sr.calls() {
		if c == "exec" {
			t.Error("staging used the generic exec, which a recorder wraps and an output sink reads")
		}
	}
	events, _ := json.Marshal(e.h.audit.snapshot())
	if strings.Contains(logs.String(), marker) || strings.Contains(string(events), marker) {
		t.Error("the image's staging output reached a log or an audit row")
	}
}

// A denied fetch is audited under the input's canonical id, or a fixed word when the path text is no id, in both
// denied branches; no other caller text reaches the row.
func TestInternalRunInput_DeniedAuditTargetIsBounded(t *testing.T) {
	e := newInputsEnv(t, true)
	own := e.seeded("tester", types.RunRunning, "x")
	other := e.seeded("tester", types.RunRunning, "x")
	tok, theirs := runToken(t, e.srv, own.ID), runToken(t, e.srv, other.ID)
	upper := "AAAAAAAA-BBBB-CCCC-DDDD-EEEEEEEEEEEE"
	for _, tc := range []struct{ name, token, input, want string }{
		{"other run, invalid id", theirs, "not-an-id%3Cscript%3E", invalidInputTarget},
		{"other run, upper-case id", theirs, upper, strings.ToLower(upper)},
		{"own run, invalid id", tok, "not-an-id%3Cscript%3E", invalidInputTarget},
		{"own run, id that is not kept", tok, upper, strings.ToLower(upper)},
	} {
		before := len(e.audits("run.input.fetch"))
		w := do(t, e.srv, http.MethodGet, "/api/v1/internal/run-inputs/"+own.ID.String()+"/"+tc.input, tc.token, "")
		if w.Code != http.StatusForbidden && w.Code != http.StatusNotFound {
			t.Errorf("%s: %d, want a refusal", tc.name, w.Code)
		}
		rows := e.audits("run.input.fetch")
		if len(rows) != before+1 {
			t.Fatalf("%s: %d new audit rows, want 1", tc.name, len(rows)-before)
		}
		if got := rows[len(rows)-1]; got.Target != tc.want || got.Outcome != "denied" {
			t.Errorf("%s: row target %q outcome %q, want %q denied", tc.name, got.Target, got.Outcome, tc.want)
		}
	}
}

// A capability change between the pre-claim screen and the create can route the run to another substrate. Staging then
// asks the sandbox's own substrate and ends the run: nothing is staged into a container the task will not run in, and
// no task starts.
func TestStageRunInputs_RefusesWhenTheSandboxIsOnAnotherSubstrate(t *testing.T) {
	for name, set := range map[string]func(*stageRunner){
		"rerouted to k8s":            func(r *stageRunner) { r.refSubstrate = "k8s" },
		"rerouted to an unknown":     func(r *stageRunner) { r.refSubstrate = "something-else" },
		"the ref cannot be resolved": func(r *stageRunner) { r.refSubstrate, r.refErr = "docker", errors.New("no such ref") },
	} {
		t.Run(name, func(t *testing.T) {
			e := newInputsEnv(t, true)
			run := e.seeded("tester", types.RunRunning, "x") // staging ends a run that is RUNNING
			run.InputCount = 0
			if !e.srv.runInputsPlaceable(context.Background(), &run) {
				t.Fatal("the pre-claim screen refused a Docker run")
			}
			set(e.sr) // the capability cache changed between the screen and the create
			if e.stage(run) {
				t.Fatal("staging went on for a sandbox on another substrate")
			}
			for _, c := range e.sr.calls() {
				if c == "stream" || c == "exec" {
					t.Errorf("calls = %v: the sandbox was exec'd", e.sr.calls())
				}
			}
			if e.state(run.ID) != types.RunFailed || e.staged(run.ID) {
				t.Errorf("state = %s, staged = %v, want FAILED and not staged", e.state(run.ID), e.staged(run.ID))
			}
			rows := e.audits("run.input.stage")
			if len(rows) != 1 || !strings.Contains(string(rows[0].Data), `"step":"runner"`) {
				t.Errorf("audit rows = %+v, want one failure with step runner", rows)
			}
		})
	}
}
