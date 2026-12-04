// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"context"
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

// exitBox is the exit code a run's row holds, as store.PG.SetRunExitCode writes it: once, and only on a run that has ended.
type exitBox struct {
	mu    sync.Mutex
	code  *int
	specs map[uuid.UUID][]byte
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

func (s exitRecordingStore) SetRunExitCode(_ context.Context, _ uuid.UUID, code int) (bool, error) {
	s.box.mu.Lock()
	defer s.box.mu.Unlock()
	if !s.State().IsTerminal() || s.box.code != nil {
		return false, nil
	}
	s.box.code = &code
	return true, nil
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
