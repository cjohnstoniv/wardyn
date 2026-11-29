// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// notStartedTask makes run a task run whose agent has not started: not interactive, a task, no agent exec id.
func notStartedTask(run *types.AgentRun) {
	run.Task, run.Interactive, run.AgentExecID = "fix the failing test", false, ""
}

// withRunFields changes the harness's run in its store.
func (e *execHarness) withRunFields(set func(*types.AgentRun)) {
	e.ast.mu.Lock()
	defer e.ast.mu.Unlock()
	run := e.ast.runs[e.id]
	set(&run)
	e.ast.runs[e.id] = run
}

// On Kubernetes, a command into a task run whose agent has not started is refused with 409 run_exec_unavailable and
// its own sentence before the runner is called, and its run.command.exec row says why. A started agent (an exec id,
// the exec-less one included), an interactive run, a run with no task and another substrate take the command as
// before. A background run is refused like any other task run.
func TestRunExec_OnKubernetesACommandWaitsForTheAgentToStart(t *testing.T) {
	for _, tc := range []struct {
		name    string
		target  string
		set     func(*types.AgentRun)
		refused bool
	}{
		{"kubernetes, its agent not started", "k8s", func(*types.AgentRun) {}, true},
		{"kubernetes, a Linux VM, its agent not started", "k8s", func(r *types.AgentRun) { r.MachineKind = types.MachineLinuxVM }, true},
		{"kubernetes, its agent started", "k8s", func(r *types.AgentRun) { r.AgentExecID = "wardyn-agent" }, false},
		{"kubernetes, an exec-less agent", "k8s", func(r *types.AgentRun) { r.AgentExecID = runner.MainProcessExecID }, false},
		{"kubernetes, an interactive run", "k8s", func(r *types.AgentRun) { r.Interactive = true }, false},
		{"kubernetes, no task", "k8s", func(r *types.AgentRun) { r.Task = "" }, false},
		{"kubernetes, a background run", "k8s", func(r *types.AgentRun) { r.Experience = types.ExperienceBackground }, true},
		{"docker, its agent not started", "docker", func(*types.AgentRun) {}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newExecHarness(t, func(runner.ExecSpec) (*runner.ExecSession, error) { return fakeExecSession("ok", "", 0), nil })
			e.srv.cfg.RunnerTarget = tc.target
			e.withRunFields(func(r *types.AgentRun) { notStartedTask(r); tc.set(r) })
			w := e.execWithin(t, `{"command":"true"}`, 10*time.Second)
			if !tc.refused {
				if res := execResult(t, w); res.ExitCode != 0 || e.execs.Load() != 1 {
					t.Fatalf("result = %+v after %d execs, want the command run once", res, e.execs.Load())
				}
				return
			}
			if w.Code != http.StatusConflict || wireReason(t, w) != reasonRunExecUnavailable || execError(t, w) != runExecAgentNotStartedMsg {
				t.Fatalf("POST /exec = %d %s, want 409 %s with %q", w.Code, w.Body, reasonRunExecUnavailable, runExecAgentNotStartedMsg)
			}
			if n := e.execs.Load(); n != 0 {
				t.Errorf("ExecStream was called %d times, want 0", n)
			}
			if rows := execRows(e.h.audit.snapshot(), "run.command.exec"); len(rows) != 1 || rows[0].Outcome != "failure" ||
				!strings.Contains(string(rows[0].Data), "has not started yet") {
				t.Errorf("run.command.exec rows = %v, want one failure row naming the refusal", rows)
			}
		})
	}
}

// agentStartFilesStore makes the env's run a task run whose agent has not started, then applies set.
type agentStartFilesStore struct {
	*envelopeStore
	set func(*types.AgentRun)
}

func (s *agentStartFilesStore) GetRun(ctx context.Context, id uuid.UUID) (types.AgentRun, error) {
	run, err := s.envelopeStore.GetRun(ctx, id)
	notStartedTask(&run)
	s.set(&run)
	return run, err
}

// An upload into a task run whose agent has not started names the transfer folder to the substrate
// (runner.ExecSpec.AgentDir). A Kubernetes refusal of it (runner.ErrAgentDirNotMounted) answers 409
// desktop_transfer_unavailable, saying nothing was sent, and writes the upload's failure row. A started agent, an
// interactive run, a run with no task and a download name no folder.
func TestDesktopFiles_AnUploadBeforeTheAgentStartsNamesTheTransferFolder(t *testing.T) {
	for _, tc := range []struct {
		name     string
		set      func(*types.AgentRun)
		download bool
		refuse   bool
		want     string
	}{
		{name: "its agent not started", set: func(*types.AgentRun) {}, want: "/home/agent/Transfers"},
		{name: "its agent not started, the folder off the agent's volumes", set: func(*types.AgentRun) {}, refuse: true, want: "/home/agent/Transfers"},
		{name: "its agent started", set: func(r *types.AgentRun) { r.AgentExecID = "wardyn-agent" }},
		{name: "an interactive run", set: func(r *types.AgentRun) { r.Interactive = true }},
		{name: "no task", set: func(r *types.AgentRun) { r.Task = "" }},
		{name: "a download before the agent starts", set: func(*types.AgentRun) {}, download: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newDesktopFilesEnv(t, &types.DesktopControls{Download: types.TransferAllowed})
			e.srv.cfg.Store = &agentStartFilesStore{envelopeStore: e.srv.cfg.Store.(*envelopeStore), set: tc.set}
			var mu sync.Mutex
			var dirs []string
			e.srv.cfg.Runner = &sshFakeRunner{execFn: func(spec runner.ExecSpec) (*runner.ExecSession, error) {
				mu.Lock()
				dirs = append(dirs, spec.AgentDir)
				mu.Unlock()
				if tc.refuse && spec.AgentDir != "" {
					return nil, fmt.Errorf("k8s: exec stream: %w", runner.ErrAgentDirNotMounted)
				}
				return e.folder.exec(spec)
			}}
			method, name, body, want := http.MethodPut, "notes.csv", fileSentinel, http.StatusOK
			if tc.download {
				method, name, body = http.MethodGet, "agent-report.csv", ""
			}
			if tc.refuse {
				want = http.StatusConflict
			}
			w := doSSO(t, e.srv, method, e.path(name), e.ses["owner"], body)
			mu.Lock()
			got := slices.Clone(dirs)
			mu.Unlock()
			if w.Code != want || !slices.Equal(got, []string{tc.want}) {
				t.Fatalf("%s %s = %d %s, named %q; want %d and [%s]", method, name, w.Code, w.Body, got, want, tc.want)
			}
			if !tc.refuse {
				return
			}
			if !strings.Contains(w.Body.String(), reasonDesktopTransferUnavailable) || !strings.Contains(w.Body.String(), "Nothing was sent") {
				t.Errorf("the refusal = %s, want %s saying nothing was sent", w.Body, reasonDesktopTransferUnavailable)
			}
			if _, ok := e.folder.files["notes.csv"]; ok {
				t.Errorf("the refused upload reached the transfer folder")
			}
			if rows := e.transferRows("upload"); len(rows) != 1 || rows[0].Outcome != "failure" {
				t.Errorf("upload rows = %+v, want one failure row", rows)
			}
		})
	}
}
