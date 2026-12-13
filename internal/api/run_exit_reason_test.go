// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/secretstore/kek"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/pkg/client"
)

// agentStatusRunner ends the agent with a chosen exit code and answers its status probe with a chosen status.
type agentStatusRunner struct {
	*exitRunner
	status runner.Status
}

func (r *agentStatusRunner) AgentStatus(context.Context, string, string) (runner.Status, error) {
	return r.status, nil
}

// exitBox is the exit code a run's row holds, as store.PG.UpdateRunStateIfExit writes it: with the move to an ended
// state, and the first stands. specErr, when set, is what reading the run's sealed sandbox spec fails with.
type exitBox struct {
	mu      sync.Mutex
	code    *int
	specs   map[uuid.UUID][]byte
	specErr error
}

func (b *exitBox) get() *int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.code
}

// exitRecordingStore is faultHintStore with the run's exit code and sealed sandbox spec kept, as the real store does.
type exitRecordingStore struct {
	faultHintStore
	box *exitBox
}

var _ store.RunSandboxSpecs = exitRecordingStore{}

// UpdateRunStateIfExit is the move and the exit in one step, as the store writes them: there is no separate setter for
// a crash to fall between.
func (s exitRecordingStore) UpdateRunStateIfExit(ctx context.Context, id uuid.UUID, from, to types.RunState, exit *int) (bool, error) {
	s.box.mu.Lock()
	defer s.box.mu.Unlock()
	applied, err := s.faultHintStore.UpdateRunStateIf(ctx, id, from, to)
	if applied && err == nil && to.IsTerminal() && exit != nil && s.box.code == nil {
		code := *exit
		s.box.code = &code
	}
	return applied, err
}

func (s exitRecordingStore) GetRun(ctx context.Context, id uuid.UUID) (types.AgentRun, error) {
	r, err := s.faultHintStore.GetRun(ctx, id)
	r.ExitCode = s.box.get()
	return r, err
}

func (s exitRecordingStore) PutRunSandboxSpec(_ context.Context, id uuid.UUID, sealed []byte) error {
	s.box.mu.Lock()
	defer s.box.mu.Unlock()
	s.box.specs[id] = sealed
	return nil
}

func (s exitRecordingStore) GetRunSandboxSpec(_ context.Context, id uuid.UUID) ([]byte, error) {
	s.box.mu.Lock()
	defer s.box.mu.Unlock()
	if s.box.specErr != nil {
		return nil, s.box.specErr
	}
	if b, ok := s.box.specs[id]; ok {
		return b, nil
	}
	return nil, store.ErrNotFound
}

func newExitReasonRun(t *testing.T, code int, status runner.Status, priorHint string) (*faultRun, *exitBox) {
	t.Helper()
	f := newFaultRun(t, code)
	box := &exitBox{specs: map[uuid.UUID][]byte{}}
	f.srv.cfg.Store = exitRecordingStore{f.st, box}
	f.srv.cfg.RunConfigKey = bytes.Repeat([]byte{7}, kek.DEKSize)
	f.srv.cfg.Runner = &agentStatusRunner{exitRunner: &exitRunner{fakeRunner: &fakeRunner{}, code: code}, status: status}
	if priorHint != "" {
		_ = f.st.SetRunFailureHint(context.Background(), f.id, priorHint)
	}
	return f, box
}

func codeIs(got *int, want *int) bool {
	return (got == nil && want == nil) || (got != nil && want != nil && *got == *want)
}

// probeFailsRunner is agentStatusRunner whose first fails probes status probes answer an error, as a probe that
// timed out does. calls counts every probe.
type probeFailsRunner struct {
	*agentStatusRunner
	fails int
	mu    sync.Mutex
	calls int
}

func (r *probeFailsRunner) AgentStatus(ctx context.Context, ref, execID string) (runner.Status, error) {
	r.mu.Lock()
	r.calls++
	failing := r.calls <= r.fails
	r.mu.Unlock()
	if failing {
		return runner.Status{}, context.DeadlineExceeded
	}
	return r.agentStatusRunner.AgentStatus(ctx, ref, execID)
}

func (r *probeFailsRunner) probes() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.calls
}

// A probe of the agent that fails or times out once is asked again, so the run still carries the driver's reason; one
// that fails twice leaves it with none, after two probes and no more.
func TestStampAgentExitHint_RetriesAFailedProbeOnce(t *testing.T) {
	status := runner.Status{State: types.RunFailed, ExitCode: intp(137), FailureHint: "OOM killed"}
	for _, tc := range []struct {
		name  string
		fails int
		want  string
		calls int
	}{
		{"the first probe fails", 1, "OOM killed", 2},
		{"both probes fail", 2, "", 2},
		{"no probe fails", 0, "OOM killed", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := newExitReasonRun(t, 137, status, "")
			pr := &probeFailsRunner{agentStatusRunner: f.srv.cfg.Runner.(*agentStatusRunner), fails: tc.fails}
			f.srv.cfg.Runner = pr
			f.end(types.RunFailed)
			if got := f.hint(); got != tc.want {
				t.Errorf("failure hint = %q, want %q", got, tc.want)
			}
			if got := pr.probes(); got != tc.calls {
				t.Errorf("probes = %d, want %d", got, tc.calls)
			}
		})
	}
}

// A Kubernetes run whose agent was killed carries the driver's reason as its failure hint, as the run read serves it.
func TestStampAgentExitHint_FailedRunCarriesTheDriversReason(t *testing.T) {
	for _, tc := range []struct {
		name   string
		code   int
		status runner.Status
		prior  string
		want   string
	}{
		{"memory kill", 137, runner.Status{State: types.RunFailed, ExitCode: intp(137), FailureHint: "OOM killed"}, "", "OOM killed"},
		{"exit 3", 3, runner.Status{State: types.RunFailed, ExitCode: intp(3), FailureHint: "exit code 3"}, "", "exit code 3"},
		{"a status of another exit is not this run's reason", 3, runner.Status{State: types.RunFailed, ExitCode: intp(137), FailureHint: "OOM killed"}, "", ""},
		{"a status with no code is not this run's reason", 3, runner.Status{State: types.RunStopped, FailureHint: "agent exec not found"}, "", ""},
		{"a hint the run already has stays", 3, runner.Status{State: types.RunFailed, ExitCode: intp(3), FailureHint: "exit code 3"}, "the model refused it", "the model refused it"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _ := newExitReasonRun(t, tc.code, tc.status, tc.prior)
			f.end(types.RunFailed)
			if got := f.hint(); got != tc.want {
				t.Errorf("failure hint = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestStampAgentExitHint_CompletedRunHasNone(t *testing.T) {
	f, _ := newExitReasonRun(t, 0, runner.Status{State: types.RunStopped, ExitCode: intp(0)}, "")
	f.end(types.RunCompleted)
	if got := f.hint(); got != "" {
		t.Errorf("failure hint = %q on a completed run, want none", got)
	}
}

// The agent's exit is stored by the watcher that wins the run's end: 0 as 0, a real code as itself, a driver's
// negative stand-in as unknown, and Wardyn's own code for a lost kernel policy as unknown.
func TestCompletionWatcher_StoresTheAgentsExitCode(t *testing.T) {
	for _, tc := range []struct {
		name     string
		code     int
		enforced bool
		state    types.RunState
		want     *int
	}{
		{"exit 0", 0, false, types.RunCompleted, intp(0)},
		{"exit 3", 3, false, types.RunFailed, intp(3)},
		{"exit 137", 137, false, types.RunFailed, intp(137)},
		{"synthetic -1 (a vanished pod) is unknown", -1, false, types.RunFailed, nil},
		{"exit 99 on a run with no kernel policy is the agent's own", kernelEnforceLostExit, false, types.RunFailed, intp(kernelEnforceLostExit)},
		{"exit 99 on a run whose kernel policy was lost is Wardyn's", kernelEnforceLostExit, true, types.RunFailed, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, box := newExitReasonRun(t, tc.code, runner.Status{State: types.RunStopped}, "")
			if err := f.srv.storeRunSandboxSpec(context.Background(), f.id, runSandboxSpecRecord{KernelEnforce: tc.enforced}); err != nil {
				t.Fatal(err)
			}
			f.end(tc.state)
			if got := box.get(); !codeIs(got, tc.want) {
				t.Errorf("stored exit code = %v, want %v", got, tc.want)
			}
		})
	}
}

// Exit 99 is the agent's only when the run's policy record says its kernel policy was never lost: verified (a record
// that says so) stores the code, lost (a record that says it was) and unknown (a record that cannot be read) store
// none, and the status's own "exit code 99" hint is copied to neither a lost run nor an end that stored no code.
func TestAgentExitOf_ClassifiesExit99ByThePolicyRecord(t *testing.T) {
	read := errors.New("store: the record could not be read")
	for _, tc := range []struct {
		name     string
		enforced bool
		readErr  error
		want     *int
		verdict  kernelVerdict
	}{
		{"verified", false, nil, intp(kernelEnforceLostExit), kernelEnforceNone},
		{"lost", true, nil, nil, kernelEnforceLostVerdict},
		{"unknown: the read failed", false, read, nil, kernelEnforceUnknown},
		{"unknown: no record", false, store.ErrNotFound, nil, kernelEnforceUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, box := newExitReasonRun(t, kernelEnforceLostExit, runner.Status{State: types.RunStopped}, "")
			if err := f.srv.storeRunSandboxSpec(context.Background(), f.id, runSandboxSpecRecord{KernelEnforce: tc.enforced}); err != nil {
				t.Fatal(err)
			}
			box.mu.Lock()
			box.specErr = tc.readErr
			box.mu.Unlock()
			got, verdict := f.srv.agentExitOf(context.Background(), f.id, kernelEnforceLostExit)
			if !codeIs(got, tc.want) || verdict != tc.verdict {
				t.Errorf("agentExitOf = %v, verdict %v; want %v, verdict %v", got, verdict, tc.want, tc.verdict)
			}
			// The same answer at each end that stores it: the completion watcher, then the reconciler.
			f.end(types.RunFailed)
			if g := box.get(); !codeIs(g, tc.want) {
				t.Errorf("watcher stored exit code = %v, want %v", g, tc.want)
			}
		})
		t.Run(tc.name+" at reconcile", func(t *testing.T) {
			st := runner.Status{State: types.RunFailed, ExitCode: intp(kernelEnforceLostExit), FailureHint: "exit code 99"}
			f, box := newExitReasonRun(t, 0, st, "")
			if err := f.srv.storeRunSandboxSpec(context.Background(), f.id, runSandboxSpecRecord{KernelEnforce: tc.enforced}); err != nil {
				t.Fatal(err)
			}
			box.mu.Lock()
			box.specErr = tc.readErr
			box.mu.Unlock()
			f.srv.reconcileFinalizeExit(context.Background(), f.id, types.RunFailed, "ref", "reconciled exit", st)
			if g := box.get(); !codeIs(g, tc.want) {
				t.Errorf("reconciler stored exit code = %v, want %v", g, tc.want)
			}
			wantHint := "exit code 99"
			if tc.want == nil {
				wantHint = "reconciled exit" // the sweep's own reason, not the generic exit code: lost and unknown alike
			}
			if h := f.hint(); h != wantHint {
				t.Errorf("failure hint = %q, want %q", h, wantHint)
			}
		})
	}
}

// The exit is part of the move that ends the run: a store that is asked to end it has stored the code by the time it
// answers, with no separate write for a crash or an error to come between, and a move another end won stores none.
func TestCasRunStateExit_StoresTheExitWithTheMove(t *testing.T) {
	f, box := newExitReasonRun(t, 3, runner.Status{State: types.RunStopped}, "")
	ctx := context.Background()
	if applied, err := f.srv.casRunStateExit(ctx, f.id, types.RunRunning, types.RunFailed, intp(137)); err != nil || !applied {
		t.Fatalf("casRunStateExit = %v, %v; want applied", applied, err)
	}
	// Nothing after the move ran (no tail, no hint, no audit): the run already reads ended with its code.
	if got := f.st.State(); got != types.RunFailed {
		t.Fatalf("state = %s, want FAILED", got)
	}
	if got := box.get(); !codeIs(got, intp(137)) {
		t.Fatalf("exit code = %v, want 137", got)
	}
	if applied, _ := f.srv.casRunStateExit(ctx, f.id, types.RunRunning, types.RunCompleted, intp(0)); applied {
		t.Fatal("a second end of the same run applied")
	}
	if got := box.get(); !codeIs(got, intp(137)) {
		t.Errorf("exit code = %v after a lost race, want 137 kept", got)
	}
}

// A run that something else ended first (a kill) stores no exit from the watcher that lost the race.
func TestCompletionWatcher_AKilledRunStoresNoExitCode(t *testing.T) {
	f, box := newExitReasonRun(t, 137, runner.Status{State: types.RunFailed, ExitCode: intp(137), FailureHint: "OOM killed"}, "")
	f.st.dispatchTestStore.mu.Lock()
	f.st.dispatchTestStore.state = types.RunKilled
	f.st.dispatchTestStore.mu.Unlock()
	f.srv.startCompletionWatcher(f.id, "ref", "exec")
	time.Sleep(300 * time.Millisecond) // nothing observable ends a watcher that wrote nothing
	if got := box.get(); got != nil {
		t.Errorf("stored exit code = %d on a killed run, want none", *got)
	}
	if h := f.hint(); h != "" {
		t.Errorf("failure hint = %q on a killed run, want none", h)
	}
}

// A run the reconciler ends from the agent's own status stores the exit that status knows, and none from a status
// that knows none (a sandbox that vanished).
func TestReconcileFinalizeExit_StoresTheStatusExit(t *testing.T) {
	for _, tc := range []struct {
		name string
		st   runner.Status
		to   types.RunState
		want *int
	}{
		{"exit 3", runner.Status{State: types.RunFailed, ExitCode: intp(3), FailureHint: "exit code 3"}, types.RunFailed, intp(3)},
		{"exit 0", runner.Status{State: types.RunStopped, ExitCode: intp(0)}, types.RunCompleted, intp(0)},
		{"no exit known", runner.Status{State: types.RunStopped, Message: "agent exec not found"}, types.RunFailed, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, box := newExitReasonRun(t, 0, tc.st, "")
			f.srv.reconcileFinalizeExit(context.Background(), f.id, tc.to, "ref", "reconciled exit", tc.st)
			if got := box.get(); !codeIs(got, tc.want) {
				t.Errorf("stored exit code = %v, want %v", got, tc.want)
			}
			if tc.to == types.RunFailed && tc.want != nil {
				if h := f.hint(); h != "exit code 3" {
					t.Errorf("failure hint = %q, want %q", h, "exit code 3")
				}
			}
		})
	}
}

// The driver's bare exit code gives way to a later reason that names the cause, and "OOM killed" does not.
func TestDriverExitHint_YieldsToASpecificLateReason(t *testing.T) {
	status := runner.Status{State: types.RunFailed, ExitCode: intp(1), FailureHint: "exit code 1"}
	t.Run("bedrock", func(t *testing.T) {
		f, _ := newExitReasonRun(t, 1, status, "")
		f.end(types.RunFailed)
		if h := f.hint(); h != "exit code 1" {
			t.Fatalf("hint = %q before the late row, want the driver's", h)
		}
		f.srv.noteBedrockDataPlaneFault(context.Background(), f.id, "AccessDeniedException")
		if h := f.hint(); h == "exit code 1" || !strings.Contains(h, "AccessDeniedException") {
			t.Fatalf("hint = %q, want the Bedrock reason", h)
		}
	})
	t.Run("azure devops sign-in", func(t *testing.T) {
		f, _ := newExitReasonRun(t, 1, status, "")
		f.end(types.RunFailed)
		f.srv.noteADOBootFailure(context.Background(), f.id, "Azure DevOps sign-in is needed")
		if h := f.hint(); h != "Azure DevOps sign-in is needed" {
			t.Fatalf("hint = %q, want the sign-in reason", h)
		}
	})
	t.Run("an out-of-memory kill is the cause and stays", func(t *testing.T) {
		f, _ := newExitReasonRun(t, 137, runner.Status{State: types.RunFailed, ExitCode: intp(137), FailureHint: "OOM killed"}, "")
		f.end(types.RunFailed)
		f.srv.noteBedrockDataPlaneFault(context.Background(), f.id, "AccessDeniedException")
		f.srv.noteADOBootFailure(context.Background(), f.id, "Azure DevOps sign-in is needed")
		if h := f.hint(); h != "OOM killed" {
			t.Fatalf("hint = %q, want OOM killed kept", h)
		}
	})
}

// GET /runs/{id} serves the stored exit code, and the Go client decodes it from the same body.
func TestGetRun_ServesTheStoredExitCodeToTheClient(t *testing.T) {
	st := newUIMemStore()
	srv := New(baseTestConfig(newHarness(t), st))
	ts := httptest.NewServer(panicFails(t, srv.Handler()))
	t.Cleanup(ts.Close)
	for _, tc := range []struct {
		name string
		code *int
	}{{"exit 137", intp(137)}, {"exit 0", intp(0)}, {"unknown", nil}} {
		run := types.AgentRun{ID: uuid.New(), State: types.RunFailed, ExitCode: tc.code}
		st.putRun(run)
		w := do(t, srv, http.MethodGet, "/api/v1/runs/"+run.ID.String(), adminToken, "")
		if w.Code != http.StatusOK {
			t.Fatalf("%s: GET run = %d: %s", tc.name, w.Code, w.Body.String())
		}
		got, err := client.New(ts.URL, adminToken).GetRun(context.Background(), run.ID)
		if err != nil {
			t.Fatalf("%s: client GetRun: %v", tc.name, err)
		}
		if !codeIs(got.ExitCode, tc.code) {
			t.Errorf("%s: client read exit_code %v, want %v", tc.name, got.ExitCode, tc.code)
		}
	}
}

// The completion watcher's run.complete row names the kernel verdict: exit 99 on an enforced run is
// kernel_enforce_lost, on a run whose record reads plain it is the agent's own code with no reason, and on a run whose
// record cannot be read it is kernel_enforce_unknown with no code stored. An enforced run's other exit is the agent's.
func TestCompletionWatcher_RecordsTheKernelVerdict(t *testing.T) {
	read := errors.New("store: the record could not be read")
	for _, tc := range []struct {
		name       string
		code       int
		enforced   bool
		readErr    error
		wantReason string
		wantStored *int
	}{
		{"enforced and lost", kernelEnforceLostExit, true, nil, reasonKernelEnforceLost, nil},
		{"plain spec, the agent's own 99", kernelEnforceLostExit, false, nil, "", intp(kernelEnforceLostExit)},
		{"spec read error", kernelEnforceLostExit, true, read, reasonKernelEnforceUnknown, nil},
		{"no spec record", kernelEnforceLostExit, false, store.ErrNotFound, reasonKernelEnforceUnknown, nil},
		{"enforced, another exit", 1, true, nil, "", intp(1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, box := newExitReasonRun(t, tc.code, runner.Status{State: types.RunStopped}, "")
			if err := f.srv.storeRunSandboxSpec(context.Background(), f.id, runSandboxSpecRecord{KernelEnforce: tc.enforced}); err != nil {
				t.Fatal(err)
			}
			box.mu.Lock()
			box.specErr = tc.readErr
			box.mu.Unlock()
			f.end(types.RunFailed)
			var data map[string]any
			row := lastAuditEvent(t, f.srv.cfg.Audit.(*recRecorder).snapshot(), "run.complete")
			if err := json.Unmarshal(row.Data, &data); err != nil {
				t.Fatal(err)
			}
			if got, _ := data["reason"].(string); got != tc.wantReason {
				t.Errorf("run.complete reason = %q, want %q (data %v)", got, tc.wantReason, data)
			}
			if !codeIs(box.get(), tc.wantStored) {
				t.Errorf("stored exit code = %v, want %v", box.get(), tc.wantStored)
			}
		})
	}
}
