// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// Run inputs by reference on real Postgres: the upload and delete doors, the atomic bind at create, the refusals,
// the server's staging before the task, and the rollback note's query. Guarded by WARDYN_TEST_PG.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

var inputsRunBody = `{"agent":"` + types.AssistantHarness + `","task":"t","inline_policy":{"min_confinement_class":"CC1","allow_all_egress":true}`

// stageRunner records every exec, staging stream and wait the server makes, in order, and answers the staging stream
// as told. The staging stream writes marker on both of its streams.
type stageRunner struct {
	exitingRunner
	mu        sync.Mutex
	log       []string
	argvs     [][]string
	code      int
	streamErr error
	waitErr   error
	hang      bool
	marker    string
	// refSubstrate and refErr answer SubstrateNameOfRef; empty is docker.
	refSubstrate string
	refErr       error
}

func newStageRunner() *stageRunner { return &stageRunner{exitingRunner: exitingRunner{&fakeRunner{}}} }

func (r *stageRunner) note(what string, argv []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.log = append(r.log, what)
	if argv != nil {
		r.argvs = append(r.argvs, append([]string(nil), argv...))
	}
}

// Exec is the generic exec: the selftest and the task. Staging must never come through it.
func (r *stageRunner) Exec(_ context.Context, _ string, argv []string) (string, error) {
	r.note("exec", argv)
	return "exec-id", nil
}

func (r *stageRunner) Wait(context.Context, string) (int, error) {
	r.note("wait", nil)
	return 0, nil
}

// ExecStream is the staging session: its own exec, whose exit is the one its Wait answers.
func (r *stageRunner) ExecStream(ctx context.Context, _ string, spec runner.ExecSpec) (*runner.ExecSession, error) {
	r.note("stream", spec.Argv)
	r.mu.Lock()
	err, code, werr, hang, marker := r.streamErr, r.code, r.waitErr, r.hang, r.marker
	r.mu.Unlock()
	if err != nil {
		return nil, err
	}
	return &runner.ExecSession{
		Stdin: stageSessionStdin{io.Discard}, Stdout: strings.NewReader(marker), Stderr: strings.NewReader(marker),
		Wait: func() (int, error) {
			r.note("wait", nil)
			if hang {
				<-ctx.Done()
				return -1, ctx.Err()
			}
			return code, werr
		},
		Close: func() error { return nil },
	}, nil
}

type stageSessionStdin struct{ io.Writer }

// Name is the Docker driver's, the one substrate that stages inputs.
func (*stageRunner) Name() string { return "docker" }

// SubstrateNameOfRef is the substrate holding the sandbox: Docker unless a test says the run was rerouted.
func (r *stageRunner) SubstrateNameOfRef(context.Context, string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.refSubstrate == "" {
		return "docker", nil
	}
	return r.refSubstrate, r.refErr
}

func (stageSessionStdin) Close() error { return nil }

func (r *stageRunner) StopSandbox(context.Context, string) error {
	r.note("stop", nil)
	return nil
}

func (r *stageRunner) calls() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.log...)
}

type inputsEnv struct {
	*govEnv
	sr *stageRunner
}

func newInputsEnv(t *testing.T, on bool) *inputsEnv {
	t.Helper()
	sr := newStageRunner()
	e := &inputsEnv{govEnv: newGovEnvOn(t, throwawayPGPool(t), func(c *Config) { c.Runner = sr }), sr: sr}
	if on {
		e.setSwitch(true)
	}
	return e
}

func (e *inputsEnv) setSwitch(on bool) {
	e.t.Helper()
	if _, err := e.pg.PutSiteConfig(context.Background(), types.SiteConfig{
		FeatureSwitches: &types.SiteFeatureSwitches{RunInputs: &types.RunInputsFeature{Enabled: &on}}}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *inputsEnv) upload(c *http.Cookie, name string, body []byte) *httptest.ResponseRecorder {
	e.t.Helper()
	path := "/api/v1/run-inputs"
	if name != "" {
		path += "?name=" + name
	}
	if c == nil {
		return do(e.t, e.srv, http.MethodPost, path, adminToken, string(body))
	}
	return doSSO(e.t, e.srv, http.MethodPost, path, c, string(body))
}

func (e *inputsEnv) uploaded(c *http.Cookie, name string, body []byte) uuid.UUID {
	e.t.Helper()
	w := e.upload(c, name, body)
	if w.Code != http.StatusCreated {
		e.t.Fatalf("upload %s = %d %s", name, w.Code, w.Body)
	}
	var got struct{ ID uuid.UUID }
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		e.t.Fatal(err)
	}
	return got.ID
}

func (e *inputsEnv) createWith(ids ...any) *httptest.ResponseRecorder {
	e.t.Helper()
	b, _ := json.Marshal(ids)
	return e.admin(http.MethodPost, "/api/v1/runs", inputsRunBody+`,"inputs":`+string(b)+`}`)
}

func (e *inputsEnv) count(query string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.pool.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

// seeded stores one input of owner and a run of that owner holding it in state, as a create would have bound it.
func (e *inputsEnv) seeded(owner string, state types.RunState, data string) types.AgentRun {
	e.t.Helper()
	ctx := context.Background()
	in, err := e.pg.InsertRunInput(ctx, store.RunInput{Owner: owner, Name: "in.bin", Size: int64(len(data)), SHA256: strings.Repeat("a", 64),
		ExpiresAt: time.Now().Add(time.Hour)}, []byte(data), 32, 64<<20)
	if err != nil {
		e.t.Fatal(err)
	}
	id := uuid.New()
	run := types.AgentRun{ID: id, CreatedBy: owner, Agent: types.AssistantHarness, ConfinementClass: types.CC2, State: state,
		SPIFFEID: "spiffe://wardyn.local/agent-run/" + id.String(), RunnerTarget: "docker", InputIDs: []uuid.UUID{in.ID}}
	if _, err := e.pg.CreateRun(ctx, run); err != nil {
		e.t.Fatal(err)
	}
	run.InputCount, run.InputSubstrate = 1, "docker" // as dispatch reads them once before the claim
	return run
}

// stage is staging a run as dispatch would run it, with the count already read.
func (e *inputsEnv) stage(run types.AgentRun) bool {
	return e.srv.stageRunInputs(context.Background(), run, "ref", runnerExecution{})
}

func (e *inputsEnv) state(id uuid.UUID) types.RunState {
	e.t.Helper()
	r, err := e.pg.GetRun(context.Background(), id)
	if err != nil {
		e.t.Fatal(err)
	}
	return r.State
}

func (e *inputsEnv) staged(id uuid.UUID) bool {
	return e.count(`SELECT count(*) FROM agent_runs WHERE id = $1 AND inputs_staged_at IS NOT NULL`, id) == 1
}

func TestRunInputUpload_OwnerQuotaAndCaps(t *testing.T) {
	e := newInputsEnv(t, true)
	if w := e.upload(nil, "a.bin", []byte("x")); w.Code != http.StatusCreated {
		t.Fatalf("upload = %d %s", w.Code, w.Body)
	}
	if w := e.upload(nil, "big.bin", make([]byte, 8<<20+1)); w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("8 MiB + 1 = %d, want 413", w.Code)
	}
	if w := e.upload(nil, "e.bin", nil); w.Code != http.StatusBadRequest {
		t.Errorf("empty = %d, want 400", w.Code)
	}
	wantReason(t, e.upload(nil, "bad%2Fname", []byte("x")), http.StatusBadRequest, reasonRunInputNameInvalid)
	for i := 1; i < maxUnboundRunInputs; i++ {
		e.uploaded(nil, fmt.Sprintf("n%d", i), []byte("x"))
	}
	wantReason(t, e.upload(nil, "over", []byte("x")), http.StatusTooManyRequests, reasonRunInputQuota)

	b := newInputsEnv(t, true)
	for i := 0; i < 8; i++ {
		if w := b.upload(nil, fmt.Sprintf("m%d", i), make([]byte, 8<<20)); w.Code != http.StatusCreated {
			t.Fatalf("8 MiB upload %d = %d", i, w.Code)
		}
	}
	wantReason(t, b.upload(nil, "m9", []byte("x")), http.StatusTooManyRequests, reasonRunInputQuota)
}

func TestRunInputUpload_FeatureOff(t *testing.T) {
	e := newInputsEnv(t, true)
	id := e.uploaded(nil, "a.bin", []byte("x"))
	other := e.uploaded(nil, "b.bin", []byte("y"))
	e.setSwitch(false)
	wantReason(t, e.upload(nil, "c.bin", []byte("x")), http.StatusForbidden, reasonRunInputsOff)
	wantReason(t, e.createWith(id), http.StatusUnprocessableEntity, reasonRunInputsOff)
	if w := e.admin(http.MethodDelete, "/api/v1/run-inputs/"+other.String(), ""); w.Code != http.StatusNoContent {
		t.Errorf("delete with the switch off = %d, want 204", w.Code)
	}
	// A run that already holds inputs is still staged with the switch off.
	run := e.seeded("tester", types.RunRunning, "x")
	if !e.stage(run) || !e.staged(run.ID) {
		t.Error("a bound run was not staged with the switch off")
	}
}

func TestRunCreate_BindsInputsAtomically(t *testing.T) {
	e := newInputsEnv(t, true)
	id := e.uploaded(nil, "a.bin", []byte("x"))
	w := e.createWith(id)
	if w.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", w.Code, w.Body)
	}
	var first createRunResponse
	if err := json.Unmarshal(w.Body.Bytes(), &first); err != nil {
		t.Fatal(err)
	}
	if n := e.count(`SELECT input_count FROM agent_runs WHERE id = $1`, first.ID); n != 1 {
		t.Errorf("input_count = %d, want 1", n)
	}
	runs := e.count(`SELECT count(*) FROM agent_runs`)
	wantReason(t, e.createWith(id), http.StatusUnprocessableEntity, reasonRunInputUnavailable)
	if got := e.count(`SELECT count(*) FROM agent_runs`); got != runs {
		t.Errorf("a refused create left %d run rows, want %d", got, runs)
	}
}

func TestRunCreate_InputNotOwned(t *testing.T) {
	e := newInputsEnv(t, true)
	mine := e.uploaded(e.super, "a.bin", []byte("x"))
	foreign := e.createWith(mine)
	unknown := e.createWith(uuid.New())
	wantReason(t, foreign, http.StatusUnprocessableEntity, reasonRunInputUnavailable)
	if !bytes.Equal(foreign.Body.Bytes(), unknown.Body.Bytes()) {
		t.Errorf("another person's id answered %q, an unknown id %q: they must be the same", foreign.Body, unknown.Body)
	}
}

func TestRunCreate_InputRefusals(t *testing.T) {
	e := newInputsEnv(t, true)
	id := e.uploaded(nil, "a.bin", []byte("x"))
	post := func(extra string, ids ...uuid.UUID) *httptest.ResponseRecorder {
		b, _ := json.Marshal(ids)
		return e.admin(http.MethodPost, "/api/v1/runs", `{"agent":"`+types.AssistantHarness+`",`+extra+`"inline_policy":{"min_confinement_class":"CC1","allow_all_egress":true},"inputs":`+string(b)+`}`)
	}
	wantReason(t, post(`"task":"t","interactive":true,`, id), http.StatusUnprocessableEntity, reasonRunInputUnsupported)
	// Placement judges the machine kind first: this deployment has no registered runner offering a Linux VM, so that
	// refusal answers before the inputs one, and either way no run is created.
	wantReason(t, post(`"task":"t","machine_kind":"linux_vm",`, id), http.StatusUnprocessableEntity, "placement_capability")
	wantReason(t, post(``, id), http.StatusUnprocessableEntity, reasonRunInputUnsupported)
	var five []uuid.UUID
	for i := 0; i < maxRunInputsPerRun+1; i++ {
		five = append(five, e.uploaded(nil, fmt.Sprintf("f%d", i), []byte("x")))
	}
	wantReason(t, post(`"task":"t",`, five...), http.StatusUnprocessableEntity, reasonRunInputInvalid)
	wantReason(t, post(`"task":"t",`, id, id), http.StatusUnprocessableEntity, reasonRunInputInvalid)
	dup := e.uploaded(nil, "a.bin", []byte("y"))
	wantReason(t, post(`"task":"t",`, id, dup), http.StatusUnprocessableEntity, reasonRunInputNameDup)
	var big []uuid.UUID
	for i := 0; i < 3; i++ {
		big = append(big, e.uploaded(nil, fmt.Sprintf("big%d", i), make([]byte, 6<<20)))
	}
	wantReason(t, post(`"task":"t",`, big...), http.StatusUnprocessableEntity, reasonRunInputInvalid)
	if n := e.count(`SELECT count(*) FROM agent_runs`); n != 0 {
		t.Errorf("a refusal left %d run rows", n)
	}
}

func TestRunInputDelete_OnlyOwnerUnbound(t *testing.T) {
	e := newInputsEnv(t, true)
	mine := e.uploaded(e.super, "a.bin", []byte("x"))
	wantReason(t, e.admin(http.MethodDelete, "/api/v1/run-inputs/"+mine.String(), ""), http.StatusNotFound, reasonRunInputNotFound)
	bound := e.seeded("tester", types.RunPending, "x")
	in, err := e.pg.ListRunInputs(context.Background(), bound.ID)
	if err != nil || len(in) != 1 {
		t.Fatalf("bound inputs = %v, %v", in, err)
	}
	wantReason(t, e.admin(http.MethodDelete, "/api/v1/run-inputs/"+in[0].ID.String(), ""), http.StatusNotFound, reasonRunInputNotFound)
	if w := doSSO(t, e.srv, http.MethodDelete, "/api/v1/run-inputs/"+mine.String(), e.super, ""); w.Code != http.StatusNoContent {
		t.Errorf("the owner's delete = %d, want 204", w.Code)
	}
}

func TestStageRunInputs_NoInputsNoExec(t *testing.T) {
	e := newInputsEnv(t, true)
	id := uuid.New()
	run := types.AgentRun{ID: id, CreatedBy: "tester", Agent: types.AssistantHarness, ConfinementClass: types.CC2, State: types.RunRunning,
		SPIFFEID: "spiffe://wardyn.local/agent-run/" + id.String(), RunnerTarget: "docker"}
	if _, err := e.pg.CreateRun(context.Background(), run); err != nil {
		t.Fatal(err)
	}
	env := map[string]string{}
	if !e.srv.runInputsPlaceable(context.Background(), &run) || !e.stage(run) {
		t.Fatal("a run with no inputs was refused")
	}
	if got := e.sr.calls(); len(got) != 0 {
		t.Errorf("calls = %v, want none", got)
	}
	if _, ok := env["WARDYN_INPUTS_DIR"]; ok {
		t.Error("WARDYN_INPUTS_DIR set for a run with no inputs")
	}
}

func TestStageRunInputs_RunsBeforeTaskAndWaits(t *testing.T) {
	e := newInputsEnv(t, true)
	run := e.seeded("tester", types.RunRunning, "x")
	env := map[string]string{}
	e.srv.applyRunInputsEnv(env, run)
	if env["WARDYN_INPUTS_DIR"] != "/run/wardyn-inputs/"+run.ID.String() {
		t.Errorf("env = %v", env)
	}
	if !e.stage(run) {
		t.Fatal("staging refused")
	}
	if got := fmt.Sprint(e.sr.calls()); got != "[stream wait]" {
		t.Errorf("calls = %s, want the stream, then its wait", got)
	}
	want := runner.StageInputsArgv(run.ID, 1)
	if got := e.sr.argvs[0]; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("argv = %q, want exactly the script, the run id and the count", got)
	}
	if !e.staged(run.ID) {
		t.Error("inputs_staged_at not set after a clean wait")
	}
}

func TestStageRunInputs_FailsClosed(t *testing.T) {
	cases := []struct {
		name string
		step string
		set  func(*inputsEnv, *types.AgentRun)
	}{
		{"exit 10", "tools", func(e *inputsEnv, _ *types.AgentRun) { e.sr.code = 10 }},
		{"exit 11", "tmpfs", func(e *inputsEnv, _ *types.AgentRun) { e.sr.code = 11 }},
		{"exit 12", "dir", func(e *inputsEnv, _ *types.AgentRun) { e.sr.code = 12 }},
		{"exit 13", "fetch", func(e *inputsEnv, _ *types.AgentRun) { e.sr.code = 13 }},
		{"exit 14", "manifest", func(e *inputsEnv, _ *types.AgentRun) { e.sr.code = 14 }},
		{"exit 15", "verify", func(e *inputsEnv, _ *types.AgentRun) { e.sr.code = 15 }},
		{"stream error", "exec", func(e *inputsEnv, _ *types.AgentRun) { e.sr.streamErr = errors.New("boom") }},
		{"wait error", "exec", func(e *inputsEnv, _ *types.AgentRun) { e.sr.waitErr = errors.New("boom") }},
		{"timeout", "exec", func(e *inputsEnv, _ *types.AgentRun) { e.sr.hang = true }},
		{"rows deleted", "rows", func(e *inputsEnv, r *types.AgentRun) {
			if _, err := e.pool.Exec(context.Background(), `DELETE FROM run_inputs WHERE run_id = $1`, r.ID); err != nil {
				e.t.Fatal(err)
			}
		}},
		{"runner set", "runner", func(_ *inputsEnv, r *types.AgentRun) { id := uuid.New(); r.RunnerID = &id }},
		{"exec-less sandbox", "exec", func(e *inputsEnv, _ *types.AgentRun) { e.sr.streamErr = runner.ErrExecStreamUnsupported }},
	}
	old := runInputStageTimeout
	runInputStageTimeout = 50 * time.Millisecond
	t.Cleanup(func() { runInputStageTimeout = old })
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newInputsEnv(t, true)
			run := e.seeded("tester", types.RunRunning, "x")
			tc.set(e, &run)
			if e.stage(run) {
				t.Fatal("staging reported success")
			}
			if tc.step == "rows" || tc.step == "runner" {
				for _, c := range e.sr.calls() {
					if c == "stream" || c == "exec" {
						t.Errorf("the sandbox was exec'd for %s", tc.name)
					}
				}
			}
			if got := e.sr.calls(); len(got) == 0 || got[len(got)-1] != "stop" {
				t.Errorf("calls = %v, want the sandbox stopped last", got)
			}
			if st := e.state(run.ID); st != types.RunFailed {
				t.Errorf("state = %s, want FAILED", st)
			}
			if e.staged(run.ID) {
				t.Error("inputs_staged_at set on a failure")
			}
			rows := e.audits("run.input.stage")
			if len(rows) != 1 || rows[0].Outcome != "failure" || !strings.Contains(string(rows[0].Data), `"step":"`+tc.step+`"`) {
				t.Errorf("audit rows = %+v, want one failure naming step %s", rows, tc.step)
			}
		})
	}
}

// markFails makes the staged stamp fail, as a database that went away between the wait and the write.
type markFails struct {
	PG    store.PG
	calls *int
}

func (m markFails) MarkRunInputsStaged(context.Context, uuid.UUID) error {
	*m.calls++
	return errors.New("no database")
}

func TestStageRunInputs_MarkWriteFailsClosed(t *testing.T) {
	e := newInputsEnv(t, true)
	run := e.seeded("tester", types.RunRunning, "x")
	n := 0
	srv := e.otherServer(func(c *Config) { c.Store = overPG(markFails{PG: e.pg, calls: &n}) })
	if srv.stageRunInputs(context.Background(), run, "ref", runnerExecution{}) {
		t.Fatal("staging reported success with the stamp unwritten")
	}
	if n != 2 {
		t.Errorf("the stamp was tried %d times, want 2", n)
	}
	if got := e.sr.calls(); fmt.Sprint(got) != "[stream wait stop]" {
		t.Errorf("calls = %v, want the one staging stream and then the stop, no task", got)
	}
	if e.state(run.ID) != types.RunFailed {
		t.Error("run not FAILED")
	}
	rows := e.audits("run.input.stage")
	if len(rows) != 1 || !strings.Contains(string(rows[0].Data), `"step":"mark"`) {
		t.Errorf("audit rows = %+v, want one failure with step mark", rows)
	}
}

// TestRunInputs_DowngradeQueryListsEveryUnstagedState_pg runs the SQL the docs page gives for a downgrade.
func TestRunInputs_DowngradeQueryListsEveryUnstagedState_pg(t *testing.T) {
	page, err := os.ReadFile("../../docs/operations/run-inputs.md")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile("(?s)```sql\n(.*?)```").FindSubmatch(page)
	if m == nil {
		t.Fatal("the docs page has no sql block")
	}
	query := strings.TrimSuffix(strings.TrimSpace(string(m[1])), ";")
	e := newInputsEnv(t, true)
	want := map[uuid.UUID]bool{}
	for _, st := range []types.RunState{types.RunQueued, types.RunPending, types.RunStarting, types.RunRunning, types.RunWaiting} {
		want[e.seeded("tester", st, "x").ID] = true
	}
	staged := e.seeded("tester", types.RunRunning, "x")
	if _, err := e.pool.Exec(context.Background(), `UPDATE agent_runs SET inputs_staged_at = now() WHERE id = $1`, staged.ID); err != nil {
		t.Fatal(err)
	}
	e.seeded("tester", types.RunCompleted, "x")
	e.seeded("tester", types.RunFailed, "x")
	none := uuid.New()
	if _, err := e.pg.CreateRun(context.Background(), types.AgentRun{ID: none, CreatedBy: "tester", Agent: types.AssistantHarness, ConfinementClass: types.CC2,
		State: types.RunRunning, SPIFFEID: "spiffe://wardyn.local/agent-run/" + none.String(), RunnerTarget: "docker"}); err != nil {
		t.Fatal(err)
	}
	rows, err := e.pool.Query(context.Background(), query)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[uuid.UUID]bool{}
	for rows.Next() {
		var id uuid.UUID
		var st string
		if err := rows.Scan(&id, &st); err != nil {
			t.Fatal(err)
		}
		got[id] = true
	}
	if len(got) != len(want) {
		t.Errorf("the query listed %d runs, want %d (one per unstaged state)", len(got), len(want))
	}
	for id := range want {
		if !got[id] {
			t.Errorf("the query missed unstaged run %s", id)
		}
	}
}

func TestStageRunInputs_RehydratedRunKeepsCount_pg(t *testing.T) {
	e := newInputsEnv(t, true)
	run := e.seeded("tester", types.RunQueued, "x")
	if _, err := e.pool.Exec(context.Background(), `DELETE FROM run_inputs WHERE run_id = $1`, run.ID); err != nil {
		t.Fatal(err)
	}
	reloaded, err := e.pg.GetRun(context.Background(), run.ID)
	if err != nil {
		t.Fatal(err)
	}
	// Dispatch sees the run after the queue promoted it, so the row is PENDING when the refusal ends it.
	if _, err := e.pool.Exec(context.Background(), `UPDATE agent_runs SET state = 'PENDING' WHERE id = $1`, run.ID); err != nil {
		t.Fatal(err)
	}
	reloaded.State = types.RunPending
	// Dispatch reads the durable count, finds fewer rows than it, and fails the run before it is claimed.
	if e.srv.runInputsPlaceable(context.Background(), &reloaded) {
		t.Fatal("a reloaded run whose rows are gone was placed")
	}
	if reloaded.InputCount != 1 || e.state(run.ID) != types.RunFailed {
		t.Errorf("count = %d, state = %s; want the durable 1 and FAILED", reloaded.InputCount, e.state(run.ID))
	}
	if n := e.count(`SELECT input_count FROM agent_runs WHERE id = $1`, run.ID); n != 1 {
		t.Errorf("input_count = %d after the rows went, want it kept at 1", n)
	}
}

func TestRunInputs_BindRollsBackWithInsert(t *testing.T) {
	e := newInputsEnv(t, true)
	ctx := context.Background()
	in, err := e.pg.InsertRunInput(ctx, store.RunInput{Owner: "tester", Name: "a", Size: 1, SHA256: strings.Repeat("a", 64), ExpiresAt: time.Now().Add(time.Hour)}, []byte("x"), 32, 64<<20)
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.New()
	run := types.AgentRun{ID: id, CreatedBy: "someone-else", Agent: types.AssistantHarness, ConfinementClass: types.CC2, State: types.RunPending,
		SPIFFEID: "spiffe://wardyn.local/agent-run/" + id.String(), RunnerTarget: "docker", InputIDs: []uuid.UUID{in.ID}}
	if _, err := e.pg.CreateRun(ctx, run); !errors.Is(err, store.ErrRunInputUnavailable) {
		t.Fatalf("CreateRun err = %v, want ErrRunInputUnavailable", err)
	}
	if e.count(`SELECT count(*) FROM agent_runs WHERE id = $1`, id) != 0 {
		t.Error("the run row stayed")
	}
	if e.count(`SELECT count(*) FROM run_inputs WHERE id = $1 AND run_id IS NULL`, in.ID) != 1 {
		t.Error("the input did not stay unbound")
	}
}

func TestRunInputs_QuotaUnderLock(t *testing.T) {
	e := newInputsEnv(t, true)
	ctx := context.Background()
	var wg sync.WaitGroup
	var mu sync.Mutex
	ok, refused := 0, 0
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := e.pg.InsertRunInput(ctx, store.RunInput{Owner: "tester", Name: fmt.Sprint("n", i), Size: 1, SHA256: strings.Repeat("a", 64),
				ExpiresAt: time.Now().Add(time.Hour)}, []byte("x"), 32, 64<<20)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				ok++
			case errors.Is(err, store.ErrRunInputQuota):
				refused++
			default:
				t.Errorf("insert: %v", err)
			}
		}(i)
	}
	wg.Wait()
	if ok != 32 || refused != 8 {
		t.Errorf("stored %d and refused %d, want 32 and 8 under concurrency", ok, refused)
	}
}

func TestDeleteSpentRunInputs(t *testing.T) {
	e := newInputsEnv(t, true)
	ctx := context.Background()
	ended := e.seeded("tester", types.RunCompleted, "x")
	live := e.seeded("tester", types.RunRunning, "x")
	old, err := e.pg.InsertRunInput(ctx, store.RunInput{Owner: "tester", Name: "old", Size: 1, SHA256: strings.Repeat("a", 64), ExpiresAt: time.Now().Add(time.Hour)}, []byte("x"), 32, 64<<20)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, `UPDATE run_inputs SET expires_at = now() - interval '1 minute' WHERE id = $1`, old.ID); err != nil {
		t.Fatal(err)
	}
	unbound, bound, err := e.pg.DeleteSpentRunInputs(ctx, 500)
	if err != nil || unbound != 1 || bound != 1 {
		t.Fatalf("DeleteSpentRunInputs = %d, %d, %v; want 1 unbound and 1 bound", unbound, bound, err)
	}
	if e.count(`SELECT count(*) FROM run_inputs WHERE run_id = $1`, ended.ID) != 0 || e.count(`SELECT count(*) FROM run_inputs WHERE run_id = $1`, live.ID) != 1 {
		t.Error("the ended run's input stayed, or the live run's went")
	}
}

// A sweep that cannot take every spent input takes the oldest upload first, so a backlog clears in the order it grew.
func TestDeleteSpentRunInputs_OldestFirst(t *testing.T) {
	e := newInputsEnv(t, true)
	ctx := context.Background()
	var ids []uuid.UUID
	for _, name := range []string{"first", "second"} {
		in, err := e.pg.InsertRunInput(ctx, store.RunInput{Owner: "tester", Name: name, Size: 1, SHA256: strings.Repeat("a", 64), ExpiresAt: time.Now().Add(time.Hour)}, []byte("x"), 32, 64<<20)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, in.ID)
	}
	// The older upload is the second inserted: the sweep must go by age, not by insertion.
	if _, err := e.pool.Exec(ctx, `UPDATE run_inputs SET expires_at = now() - interval '1 minute', created_at = now() - interval '2 hours' WHERE id = $1`, ids[1]); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, `UPDATE run_inputs SET expires_at = now() - interval '1 minute', created_at = now() - interval '1 hour' WHERE id = $1`, ids[0]); err != nil {
		t.Fatal(err)
	}
	if unbound, _, err := e.pg.DeleteSpentRunInputs(ctx, 1); err != nil || unbound != 1 {
		t.Fatalf("DeleteSpentRunInputs(1) = %d, %v; want 1", unbound, err)
	}
	if e.count(`SELECT count(*) FROM run_inputs WHERE id = $1`, ids[1]) != 0 || e.count(`SELECT count(*) FROM run_inputs WHERE id = $1`, ids[0]) != 1 {
		t.Error("the sweep took the newer upload first")
	}
}

func TestRunInputs_DeletedWithRunAndPerson(t *testing.T) {
	e := newInputsEnv(t, true)
	ctx := context.Background()
	run := e.seeded("tester", types.RunCompleted, "x")
	e.seeded("tester", types.RunRunning, "x")
	n, err := e.pg.DeleteRunInputsOf(ctx, "tester")
	if err != nil || n != 2 {
		t.Fatalf("DeleteRunInputsOf = %d, %v; want 2", n, err)
	}
	if got := e.count(`SELECT count(*) FROM run_inputs`); got != 0 {
		t.Errorf("%d inputs left", got)
	}
	if c := e.count(`SELECT input_count FROM agent_runs WHERE id = $1`, run.ID); c != 1 {
		t.Errorf("input_count = %d, want it to outlive the rows", c)
	}
}

func TestInternalRunInput_OwnRunOnly(t *testing.T) {
	e := newInputsEnv(t, true)
	own := e.seeded("tester", types.RunRunning, "own-bytes")
	other := e.seeded("tester", types.RunRunning, "other-bytes")
	ins, err := e.pg.ListRunInputs(context.Background(), own.ID)
	if err != nil || len(ins) != 1 {
		t.Fatalf("inputs = %v, %v", ins, err)
	}
	tok := runToken(t, e.srv, own.ID)
	manifest := do(t, e.srv, http.MethodGet, "/api/v1/internal/run-inputs/"+own.ID.String(), tok, "")
	if manifest.Code != http.StatusOK || strings.Count(manifest.Body.String(), "\n") != 1 || !strings.HasPrefix(manifest.Body.String(), ins[0].ID.String()+"\t9\t") {
		t.Errorf("manifest = %d %q", manifest.Code, manifest.Body)
	}
	if w := do(t, e.srv, http.MethodGet, "/api/v1/internal/run-inputs/"+own.ID.String()+"/"+ins[0].ID.String(), tok, ""); w.Code != http.StatusOK || w.Body.String() != "own-bytes" {
		t.Errorf("bytes = %d %q", w.Code, w.Body)
	}
	// Another run's token reads neither the manifest nor the bytes, and the bytes door leaves a denied row.
	theirs := runToken(t, e.srv, other.ID)
	wantReason(t, do(t, e.srv, http.MethodGet, "/api/v1/internal/run-inputs/"+own.ID.String(), theirs, ""), http.StatusForbidden, "run_id_mismatch")
	wantReason(t, do(t, e.srv, http.MethodGet, "/api/v1/internal/run-inputs/"+own.ID.String()+"/"+ins[0].ID.String(), theirs, ""), http.StatusForbidden, "run_id_mismatch")
	denied := 0
	for _, ev := range e.audits("run.input.fetch") {
		if ev.Outcome == "denied" {
			denied++
		}
	}
	if denied != 1 {
		t.Errorf("denied run.input.fetch rows = %d, want 1", denied)
	}
	// A terminal run's token is refused.
	if _, err := e.pool.Exec(context.Background(), `UPDATE agent_runs SET state = 'COMPLETED', updated_at = now() - interval '1 hour' WHERE id = $1`, own.ID); err != nil {
		t.Fatal(err)
	}
	if w := do(t, e.srv, http.MethodGet, "/api/v1/internal/run-inputs/"+own.ID.String(), tok, ""); w.Code == http.StatusOK {
		t.Errorf("a terminal run's token read the manifest: %d", w.Code)
	}
}

// A run whose default route lands on a substrate that does not stage inputs is refused at create and at preflight, before a
// row or a sandbox exists, and a run that reaches dispatch there is failed before any sandbox is made.
func TestRunInputs_UnstagingSubstrateRefusedAtCreatePreflightAndDispatch(t *testing.T) {
	e := newInputsEnv(t, true)
	e.srv.cfg.Runner = routedTo{e.sr.exitingRunner.fakeRunner, "localtmux"}
	id := e.uploaded(nil, "a.bin", []byte("x"))
	// The organisation's default pool places the run, and its only candidate is the substrate that cannot stage.
	wantReason(t, e.createWith(id), http.StatusUnprocessableEntity, "placement_capability")
	b, _ := json.Marshal([]uuid.UUID{id})
	wantReason(t, e.admin(http.MethodPost, "/api/v1/runs/preflight", inputsRunBody+`,"inputs":`+string(b)+`}`),
		http.StatusUnprocessableEntity, "placement_capability")
	if n := e.count(`SELECT count(*) FROM agent_runs`); n != 0 {
		t.Errorf("a refused create left %d run rows", n)
	}
	run := e.seeded("tester", types.RunPending, "x")
	if e.srv.runInputsPlaceable(context.Background(), &run) {
		t.Fatal("dispatch went on for a run with inputs on a substrate that cannot stage them")
	}
	if e.state(run.ID) != types.RunFailed {
		t.Errorf("state = %s, want FAILED before any sandbox", e.state(run.ID))
	}
	if got := e.sr.calls(); len(got) != 0 && got[0] != "stop" {
		t.Errorf("calls = %v, want no exec", got)
	}
}

// safeBuf is a log sink two goroutines may write at once.
type safeBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *safeBuf) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *safeBuf) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func TestRunInputs_NoSecretsInLogsAuditOrRunJSON(t *testing.T) {
	logs := &safeBuf{}
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })
	e := newInputsEnv(t, true)
	const marker, name = "SECRET-MARKER-9f3c", "marker-name-7d1e.bin"
	body := []byte("bytes carrying " + marker)
	sum := sha256.Sum256(body)
	digest := hex.EncodeToString(sum[:])
	id := e.uploaded(nil, name, body)
	w := e.createWith(id)
	if w.Code != http.StatusCreated {
		t.Fatalf("create = %d %s", w.Code, w.Body)
	}
	var run createRunResponse
	if err := json.Unmarshal(w.Body.Bytes(), &run); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(20 * time.Second)
	for !e.staged(run.ID) {
		if time.Now().After(deadline) {
			t.Fatal("the run was not staged in time")
		}
		time.Sleep(50 * time.Millisecond)
	}
	tok := runToken(t, e.srv, run.ID)
	do(t, e.srv, http.MethodGet, "/api/v1/internal/run-inputs/"+run.ID.String(), tok, "")
	do(t, e.srv, http.MethodGet, "/api/v1/internal/run-inputs/"+run.ID.String()+"/"+id.String(), tok, "")
	if _, err := e.pool.Exec(context.Background(), `UPDATE agent_runs SET state = 'COMPLETED' WHERE id = $1`, run.ID); err != nil {
		t.Fatal(err)
	}
	e.srv.sweepRunInputs(context.Background(), e.pg)
	detail := e.admin(http.MethodGet, "/api/v1/runs/"+run.ID.String(), "").Body.String()
	events, _ := json.Marshal(e.h.audit.snapshot())
	for where, text := range map[string]string{"the logs": logs.String(), "the audit rows": string(events), "the run JSON": detail} {
		for what, secret := range map[string]string{"the bytes": marker, "the name": name, "the sha256": digest, "the run token": tok} {
			if strings.Contains(text, secret) {
				t.Errorf("%s hold %s", where, what)
			}
		}
	}
}

func TestRunInputSweep_ExpiresAndDeletesBound(t *testing.T) {
	e := newInputsEnv(t, true)
	ctx := context.Background()
	ended := e.seeded("tester", types.RunCompleted, "x")
	live := e.seeded("tester", types.RunRunning, "x")
	old := e.uploaded(nil, "old.bin", []byte("x"))
	if _, err := e.pool.Exec(ctx, `UPDATE run_inputs SET expires_at = now() - interval '1 minute' WHERE id = $1`, old); err != nil {
		t.Fatal(err)
	}
	e.srv.sweepRunInputs(ctx, e.pg)
	if e.count(`SELECT count(*) FROM run_inputs WHERE id = $1`, old) != 0 || e.count(`SELECT count(*) FROM run_inputs WHERE run_id = $1`, ended.ID) != 0 {
		t.Error("an expired or spent input stayed")
	}
	if e.count(`SELECT count(*) FROM run_inputs WHERE run_id = $1`, live.ID) != 1 {
		t.Error("a live run's input was swept")
	}
	rows := e.audits("run.input.expire")
	if len(rows) != 1 || !strings.Contains(string(rows[0].Data), `"bound":1`) || !strings.Contains(string(rows[0].Data), `"unbound":1`) {
		t.Errorf("expire rows = %+v, want one with 1 bound and 1 unbound", rows)
	}
}
