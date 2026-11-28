// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package offline

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/google/uuid"
)

// kindSub is a localSub that declares which machine kinds it can enumerate (runner.KindCoverer).
type kindSub struct {
	*localSub
	covers map[types.MachineKind]bool
}

func (s *kindSub) CoversKind(k types.MachineKind) bool { return s.covers[k.Normalize()] }

// createKind is createLocalAs for a run of the given machine kind.
func createKind(t *testing.T, m *Manager, org time.Time, kind types.MachineKind) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	id := uuid.New()
	if err := m.Lease(ctx, runnerwire.Lease{RunID: id, TokenRenewedAt: org, EndsAt: org.Add(3 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	spec := runner.SandboxSpec{RunID: id, MachineKind: kind}
	if err := m.BeforeCreate(ctx, spec); err != nil {
		t.Fatal(err)
	}
	if err := m.Created(ctx, spec, id.String()); err != nil {
		t.Fatal(err)
	}
	return id
}

// presentOf reads the inventory and answers each run's SandboxPresent.
func presentOf(t *testing.T, m *Manager) map[uuid.UUID]bool {
	t.Helper()
	rows, err := allState(t.Context(), m)
	if err != nil {
		t.Fatal(err)
	}
	out := make(map[uuid.UUID]bool, len(rows))
	for _, row := range rows {
		out[row.RunID] = row.SandboxPresent
	}
	return out
}

func (s *localSub) statusCalls() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.statuses
}

func (s *localSub) setStatus(st runner.Status) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.status = st
}

func TestObserveRunReportsUncoveredKindAsPresent(t *testing.T) {
	m, sub, _, org := managerFixture(t)
	m.sub = &kindSub{localSub: sub, covers: map[types.MachineKind]bool{types.MachineMacOSVM: false}}
	sub.setStatus(runner.Status{State: types.RunStopped})
	id := createKind(t, m, org, types.MachineMacOSVM)
	before := sub.statusCalls()
	if present := presentOf(t, m); !present[id] {
		t.Fatal("a macOS VM run the substrate cannot enumerate read absent")
	}
	if after := sub.statusCalls(); after != before {
		t.Fatalf("an uncovered kind was probed: %d Status calls, want %d", after, before)
	}
}

// A Windows VM run has no agent exec, so its exit is never recorded: the QEMU container's exit reaches
// the organisation only as an absent sandbox. The Docker driver reads an exited Windows VM as stopped
// with no exit code, which is absent here; the shape it had before (stopped with an exit code) reads
// present, a recorded exit still to be sent that never comes.
func TestObserveWindowsRunExitedReportsGone(t *testing.T) {
	m, sub, _, org := managerFixture(t)
	m.sub = &kindSub{localSub: sub, covers: map[types.MachineKind]bool{types.MachineWindowsVM: true}}
	sub.setStatus(runner.Status{State: types.RunStopped, Message: "the Windows VM has exited"})
	id := createKind(t, m, org, types.MachineWindowsVM)
	if presentOf(t, m)[id] {
		t.Fatal("an exited Windows VM (stopped, no exit code) read present")
	}
	zero := 0
	sub.setStatus(runner.Status{State: types.RunStopped, ExitCode: &zero})
	if !presentOf(t, m)[id] {
		t.Fatal("stopped with an exit code no longer reads present: the observer changed under the Windows mapping")
	}
	sub.setStatus(runner.Status{State: types.RunRunning})
	if !presentOf(t, m)[id] {
		t.Fatal("a running Windows VM read absent")
	}
}

func TestObserveRunReportsCoveredGoneKindAbsent(t *testing.T) {
	m, sub, _, org := managerFixture(t)
	m.sub = &kindSub{localSub: sub, covers: map[types.MachineKind]bool{types.MachineMacOSVM: true}}
	sub.setStatus(runner.Status{State: types.RunStopped})
	id := createKind(t, m, org, types.MachineMacOSVM)
	if presentOf(t, m)[id] {
		t.Fatal("a covered macOS VM run whose sandbox is gone read present")
	}
	sub.setStatus(runner.Status{State: types.RunRunning})
	if !presentOf(t, m)[id] {
		t.Fatal("a covered running macOS VM run read absent")
	}
}

func TestObserveRunTreatsUndeclaredSubstrateAsContainerOrLinuxVM(t *testing.T) {
	m, sub, _, org := managerFixture(t)
	sub.setStatus(runner.Status{State: types.RunStopped})
	unset := createKind(t, m, org, "")
	container := createKind(t, m, org, types.MachineContainer)
	linux := createKind(t, m, org, types.MachineLinuxVM)
	mac := createKind(t, m, org, types.MachineMacOSVM)
	present := presentOf(t, m)
	for name, id := range map[string]uuid.UUID{"unset": unset, "container": container, "linux_vm": linux} {
		if present[id] {
			t.Errorf("%s run with a gone sandbox read present on a substrate that declares no kinds", name)
		}
	}
	if !present[mac] {
		t.Error("macos_vm run read absent on a substrate that declares no kinds")
	}
}

func TestObserveRunReportsARecordedExitAsPresent(t *testing.T) {
	m, sub, _, org := managerFixture(t)
	sub.setStatus(runner.Status{State: types.RunStopped})
	id := createKind(t, m, org, types.MachineContainer)
	setExit := func(acked bool) {
		t.Helper()
		m.mu.Lock()
		defer m.mu.Unlock()
		r := m.state.Runs[id]
		r.Exit = &runnerwire.AgentExit{Generation: r.Generation, Ref: placement.RunnerRefPrefix(m.runnerID.String()) + r.Ref, Code: 0, ObservedAt: m.now().UTC()}
		r.ExitAcked = acked
		m.state.Runs[id] = r
		if err := m.save(); err != nil {
			t.Fatal(err)
		}
	}
	setExit(false)
	if !presentOf(t, m)[id] {
		t.Fatal("a run holding an unacknowledged exit read absent")
	}
	setExit(true)
	if presentOf(t, m)[id] {
		t.Fatal("a run whose exit was acknowledged and whose sandbox is gone read present")
	}
}

// agentSub answers each ref's agent status itself, as the Docker driver does per run.
type agentSub struct {
	*localSub
	agents map[string]func() (runner.Status, error)
}

func (s *agentSub) AgentStatus(_ context.Context, ref, _ string) (runner.Status, error) {
	return s.agents[ref]()
}

// executed gives a run a recorded guest execution, as an Exec the organisation made would.
func executed(t *testing.T, m *Manager, id uuid.UUID) {
	t.Helper()
	generation := executionIntent(t, m, id, time.Time{}, runnerwire.MethodExec)
	if err := m.AfterRefCall(t.Context(), runnerwire.MethodExec, id.String(), "exec-"+id.String(), generation); err != nil {
		t.Fatal(err)
	}
}

// One reconnect holds a Linux VM kept with VM support off (a recorded guest exec and a live container,
// the guest unknown) and an unrelated healthy sandbox. The inventory completes, the VM is present with
// no agent state, and the sandbox reconciles as usual. A real container ambiguity still aborts it.
func TestInventoryKeepsRetainedVMWithVMSupportOffBesideHealthySandbox(t *testing.T) {
	m, sub, _, org := managerFixture(t)
	vm := createKind(t, m, org, types.MachineLinuxVM)
	healthy := createLocal(t, m, org)
	executed(t, m, vm)
	executed(t, m, healthy)
	unknownGuest := func() (runner.Status, error) {
		return runner.Status{Message: "the VM's guest can't be reached while Linux VM sandboxes are off"}, nil
	}
	ambiguous := func() (runner.Status, error) {
		return runner.Status{}, errors.New("docker: agent exec not found but container still running (ambiguous)")
	}
	agents := map[string]func() (runner.Status, error){
		vm.String():      unknownGuest,
		healthy.String(): func() (runner.Status, error) { return runner.Status{State: types.RunRunning}, nil },
	}
	m.sub = &agentSub{localSub: sub, agents: agents}

	rows, err := allState(t.Context(), m)
	if err != nil {
		t.Fatalf("the inventory aborted: %v", err)
	}
	byID := map[uuid.UUID]runnerwire.RunState{}
	for _, row := range rows {
		byID[row.RunID] = row
	}
	if row := byID[vm]; !row.SandboxPresent || row.AgentState != "" || row.ExitCode != nil {
		t.Fatalf("the retained VM = present %v, agent state %q, exit %v; want present with an unknown agent", row.SandboxPresent, row.AgentState, row.ExitCode)
	}
	if row := byID[healthy]; !row.SandboxPresent || row.AgentState != string(types.RunRunning) {
		t.Fatalf("the healthy sandbox = present %v, agent state %q; want present and running", row.SandboxPresent, row.AgentState)
	}

	agents[healthy.String()] = ambiguous
	if _, err := allState(t.Context(), m); err == nil {
		t.Fatal("a real container ambiguity no longer aborts the inventory")
	}
}
