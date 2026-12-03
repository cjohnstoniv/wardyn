// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// Run inputs where the sandbox is not on this server's default substrate: a reroute between the pre-claim screen and
// the create, an exec-less (krun) runtime, and a registered runner's generation-bound staging call.

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/remote"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// flippingRunner answers both questions about the substrate from one name, so a test can change the resolver and the
// sandbox's own substrate together, as a capability change that reroutes a create does.
type flippingRunner struct {
	*stageRunner
	mu   sync.Mutex
	name string
}

func (r *flippingRunner) set(name string) { r.mu.Lock(); r.name = name; r.mu.Unlock() }
func (r *flippingRunner) get() string     { r.mu.Lock(); defer r.mu.Unlock(); return r.name }
func (r *flippingRunner) Name() string    { return r.get() }
func (r *flippingRunner) SubstrateNameFor(context.Context, string, types.ConfinementClass) (string, error) {
	return r.get(), nil
}
func (r *flippingRunner) SubstrateNameOfRef(context.Context, string) (string, error) {
	return r.get(), nil
}

// The expected substrate is the one the pre-claim screen saw. A reroute is refused even when the resolver changed with
// the sandbox and the new substrate stages inputs too: nothing is staged and no task starts.
func TestStageRunInputs_RerouteRefusedWhenResolverAndRefBothChange(t *testing.T) {
	for _, to := range []string{"k8s", "mystery"} {
		t.Run(to, func(t *testing.T) {
			e := newInputsEnv(t, true)
			fr := &flippingRunner{stageRunner: e.sr, name: "docker"}
			e.srv.cfg.Runner = fr
			run := e.seeded("tester", types.RunRunning, "x") // staging ends a run that is RUNNING
			run.InputCount, run.InputSubstrate = 0, ""
			if !e.srv.runInputsPlaceable(context.Background(), &run) || run.InputSubstrate != "docker" {
				t.Fatalf("the screen refused a Docker run, or carried %q", run.InputSubstrate)
			}
			fr.set(to) // the resolver and the created sandbox both moved
			if e.stage(run) {
				t.Fatal("staging went on after a reroute")
			}
			for _, c := range e.sr.calls() {
				if c == "stream" || c == "exec" {
					t.Errorf("calls = %v: the sandbox was exec'd", e.sr.calls())
				}
			}
			if e.state(run.ID) != types.RunFailed || e.staged(run.ID) {
				t.Errorf("state = %s, staged = %v, want FAILED and not staged", e.state(run.ID), e.staged(run.ID))
			}
		})
	}
}

// A stock krun runtime, with no BYOI image anywhere, is refused at create with the unsupported reason, and a capability
// lookup that fails at staging time fails closed.
func TestRunInputs_ExecLessRuntimeRefusedAtCreateAndStaging(t *testing.T) {
	e := newInputsEnv(t, true)
	fake := e.sr.exitingRunner.fakeRunner
	fake.capsResolved = map[types.ConfinementClass]string{types.CC1: "oci/krun", types.CC2: "oci/krun", types.CC3: "oci/krun"}
	id := e.uploaded(nil, "a.bin", []byte("x"))
	// Every launch goes through the organisation's default pool, whose only candidate here resolves to krun, so the
	// refusal is placement's.
	wantReason(t, e.createWith(id), http.StatusUnprocessableEntity, "placement_capability")
	if n := e.count(`SELECT count(*) FROM agent_runs`); n != 0 {
		t.Errorf("a refused create left %d run rows", n)
	}

	fake.capsResolved = nil
	run := e.seeded("tester", types.RunRunning, "x")
	fake.capsErr = errors.New("capability probe failed")
	if e.stage(run) {
		t.Fatal("staging went on though the runtime could not be established")
	}
	if got := e.sr.calls(); strings.Contains(strings.Join(got, ","), "stream") {
		t.Errorf("calls = %v: the sandbox was exec'd", got)
	}
}

// twoExecutors is a deployment with two local executors that disagree about exec at one class. Each answers for itself; the
// aggregate capabilities (fakeRunner.capsResolved) answer for neither.
type twoExecutors struct {
	*stageRunner
	byExec map[string]runner.TargetFacts
}

func (r *twoExecutors) RunnerFacts(string) (runner.TargetFacts, bool) {
	return runner.TargetFacts{}, false
}
func (r *twoExecutors) ExecutorFacts(_ context.Context, name string) (runner.TargetFacts, bool) {
	f, ok := r.byExec[name]
	return f, ok
}
func (r *twoExecutors) SubstrateNameFor(_ context.Context, executor string, _ types.ConfinementClass) (string, error) {
	return executor, nil
}

// Staging asks the executor the run is bound to, not the deployment's first answer for the class: with docker holding an
// exec and k8s not at one class, a run pinned to either is judged on its own executor, whatever the aggregate says.
func TestStageRunInputs_PinnedExecutorJudgedOnItsOwnFacts(t *testing.T) {
	for _, tc := range []struct {
		pinned    string
		aggregate string // what the deployment's first-substrate-wins label says for the class
		wantStage bool
	}{
		{"docker", "oci/krun", true},
		{"k8s", "oci/runsc", false},
	} {
		t.Run(tc.pinned, func(t *testing.T) {
			e := newInputsEnv(t, true)
			e.sr.exitingRunner.fakeRunner.capsResolved = map[types.ConfinementClass]string{types.CC2: tc.aggregate}
			tw := &twoExecutors{stageRunner: e.sr, byExec: map[string]runner.TargetFacts{
				"docker": {StagesInputs: true},
				"k8s":    {StagesInputs: true, ExecLessClasses: []types.ConfinementClass{types.CC2}},
			}}
			tw.refSubstrate = tc.pinned
			e.srv.cfg.Runner = tw
			run := e.seeded("tester", types.RunRunning, "x")
			run.RunnerPoolExecutor, run.InputSubstrate = tc.pinned, tc.pinned
			if got := e.stage(run); got != tc.wantStage {
				t.Fatalf("staging on %s = %v, want %v", tc.pinned, got, tc.wantStage)
			}
			if streamed := strings.Contains(strings.Join(e.sr.calls(), ","), "stream"); streamed != tc.wantStage {
				t.Errorf("calls = %v: exec'd = %v, want %v", e.sr.calls(), streamed, tc.wantStage)
			}
		})
	}
}

// A pool places a run with inputs on the member that stages them at a runtime with an exec, through create and preflight,
// and answers placement_capability when no member does.
func TestPlacement_MixedCapPoolPicksTheCapableMember(t *testing.T) {
	e := newPlacementEnv(t)
	on := true
	if _, err := e.pg.PutSiteConfig(context.Background(), types.SiteConfig{Runners: &types.RunnerSettings{Enabled: true},
		FeatureSwitches: &types.SiteFeatureSwitches{RunInputs: &types.RunInputsFeature{Enabled: &on}}}); err != nil {
		t.Fatal(err)
	}
	pool := e.createPool("Mixed", types.RunnerPoolOrganization)
	all := []types.ConfinementClass{types.CC1, types.CC2, types.CC3}
	e.runner.execFacts["alpha"] = runner.TargetFacts{Classes: all, StagesInputs: true}
	e.runner.execFacts["beta"] = runner.TargetFacts{Classes: all}
	e.runner.execFacts["gamma"] = runner.TargetFacts{Classes: all, StagesInputs: true, ExecLessClasses: []types.ConfinementClass{types.CC3}}
	// A member must be an executor the deployment runs, so after its facts, and one with a remote_runners row: the
	// env's boot made rows only for alpha and beta.
	e.ensureRemoteRunners()
	e.addExecutors(pool.ID, "alpha", "beta", "gamma")
	body := func(cc string) string {
		return runBody(`"confinement_class":"` + cc + `","runner_pool_id":"` + pool.ID.String() + `","inputs":["` + uuid.NewString() + `"]`)
	}
	// Alpha is the only member that can take CC3 with inputs, so a run is never refused for placement.
	for _, door := range placementDoors {
		w := e.call(e.person, http.MethodPost, door, body("CC3"))
		if strings.Contains(w.Body.String(), string(placement.ReasonPlacementCapability)) {
			t.Errorf("%s: a pool with a capable member answered %d %s", door, w.Code, w.Body)
		}
	}
	e.runner.execFacts["alpha"] = runner.TargetFacts{Classes: all}
	got := map[string]*httptest.ResponseRecorder{}
	for _, door := range placementDoors {
		got[door] = e.call(e.person, http.MethodPost, door, body("CC3"))
	}
	sameEverywhere(t, "no member can stage inputs at CC3", got, http.StatusUnprocessableEntity, string(placement.ReasonPlacementCapability))
}

// runnerStager is a registered runner's staging as the server sees it: the call, the context it rode, and the facts the
// runner advertised.
type runnerStager struct {
	*stageRunner
	runnerID uuid.UUID
	code     int
	err      error
	ctx      context.Context
	runID    uuid.UUID
	count    int
}

func (r *runnerStager) StageInputs(ctx context.Context, _ string, runID uuid.UUID, count int) (int, error) {
	r.note("stage_inputs", nil)
	r.mu.Lock()
	r.ctx, r.runID, r.count = ctx, runID, count
	r.mu.Unlock()
	return r.code, r.err
}

func (r *runnerStager) RunnerFacts(id string) (runner.TargetFacts, bool) {
	if id != r.runnerID.String() {
		return runner.TargetFacts{}, false
	}
	return runner.TargetFacts{Classes: []types.ConfinementClass{types.CC1, types.CC2, types.CC3}, StagesInputs: true}, true
}

func (r *runnerStager) ExecutorFacts(context.Context, string) (runner.TargetFacts, bool) {
	return runner.TargetFacts{}, false
}

// A registered runner's staging rides the task's unspent Exec generation under its own operation, and every refusal ends
// the run before the task: no exec, the sandbox stopped, FAILED, not stamped, and one audit row naming the runner and
// only a class, never the runner's own words.
func TestStageRunInputs_RunnerCallSuccessAndFailClosed(t *testing.T) {
	const marker = "MARKER-RUNNER-TEXT-9d2"
	rid := uuid.New()
	gen := uuid.New()
	cases := map[string]struct {
		code    int
		err     error
		ok      bool
		class   string
		wantRow string
	}{
		"success":                  {0, nil, true, "", ""},
		"the route is missing":     {13, nil, false, "", `"step":"fetch"`},
		"no tmpfs":                 {11, nil, false, "", `"step":"tmpfs"`},
		"a size mismatch":          {15, nil, false, "", `"step":"verify"`},
		"the runner is offline":    {0, runner.ErrRunnerOffline, false, "runner_offline", `"class":"runner_offline"`},
		"an older runner":          {0, runnerwire.Refuse("%s", remote.StageInputsUnsupportedMsg), false, "refused", `"class":"refused"`},
		"a generation refusal":     {0, errRunnerExecutionUnbound, false, "exec_failed", `"class":"exec_failed"`},
		"a runner's cause text":    {0, errors.New(marker), false, "exec_failed", `"class":"exec_failed"`},
		"a stage error with class": {0, &runner.StageError{Class: "timeout"}, false, "timeout", `"class":"timeout"`},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			e := newInputsEnv(t, true)
			rs := &runnerStager{stageRunner: e.sr, runnerID: rid, code: tc.code, err: tc.err}
			e.srv.cfg.Runner = rs
			run := e.seeded("tester", types.RunRunning, "x")
			run.RunnerID = &rid
			exec := runnerExecution{runnerID: rid, runID: run.ID, generation: gen, operation: runnerwire.MethodExec}
			if got := e.srv.stageRunInputs(context.Background(), run, "ref", exec); got != tc.ok {
				t.Fatalf("stageRunInputs = %v, want %v", got, tc.ok)
			}
			if rs.count != 1 || rs.runID != run.ID {
				t.Errorf("the call got run %s count %d", rs.runID, rs.count)
			}
			bound, ok := rs.ctx.Value(runnerExecutionKey{}).(runnerExecution)
			if !ok || bound.operation != runnerwire.MethodStageInputs || bound.generation != gen {
				t.Errorf("the call's execution = %+v (%v), want the task's generation under %s", bound, ok, runnerwire.MethodStageInputs)
			}
			calls := strings.Join(e.sr.calls(), ",")
			if strings.Contains(calls, "exec") || strings.Contains(calls, "stream") {
				t.Errorf("calls = %s: staging or the task went through a generic exec", calls)
			}
			rows := e.audits("run.input.stage")
			if len(rows) != 1 || !strings.Contains(string(rows[0].Data), rid.String()) {
				t.Fatalf("audit rows = %+v, want one naming runner %s", rows, rid)
			}
			if tc.ok {
				if !e.staged(run.ID) || e.state(run.ID) != types.RunRunning || !strings.Contains(string(rows[0].Data), `"count":1`) {
					t.Errorf("a clean staging: staged = %v, state = %s, row = %s", e.staged(run.ID), e.state(run.ID), rows[0].Data)
				}
				return
			}
			if !strings.Contains(calls, "stop") || e.state(run.ID) != types.RunFailed || e.staged(run.ID) {
				t.Errorf("calls = %s, state = %s, staged = %v; want the sandbox stopped, FAILED and not staged", calls, e.state(run.ID), e.staged(run.ID))
			}
			if !strings.Contains(string(rows[0].Data), tc.wantRow) {
				t.Errorf("row = %s, want %s", rows[0].Data, tc.wantRow)
			}
			if strings.Contains(string(rows[0].Data), marker) || strings.Contains(fmt.Sprint(e.h.audit.snapshot()), marker) {
				t.Error("the runner's own text reached an audit row")
			}
		})
	}
}

// A run on a runner that advertised no staging, or an exec-less class, is not staged: the check is made again at staging.
func TestStageRunInputs_RunnerWithoutStagingOrExecLessIsRefused(t *testing.T) {
	rid := uuid.New()
	e := newInputsEnv(t, true)
	rs := &runnerStager{stageRunner: e.sr, runnerID: uuid.New()} // another runner's facts: this one is unknown
	e.srv.cfg.Runner = rs
	run := e.seeded("tester", types.RunRunning, "x")
	run.RunnerID = &rid
	if e.stage(run) {
		t.Fatal("a run on a runner with no advertised facts was staged")
	}
	if rs.count != 0 {
		t.Error("the runner was called")
	}
}
