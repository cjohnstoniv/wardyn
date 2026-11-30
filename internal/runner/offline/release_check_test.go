// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package offline

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/runneragent"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/google/uuid"
)

// releasingSub is the manager's substrate as a runner.GateReleaser that counts the release verbs it gets
// and runs during, when set, inside each one before it answers success.
type releasingSub struct {
	*localSub
	released, awaited int
	during            func()
}

func (s *releasingSub) ReleaseGate(context.Context, runner.GateRelease) error {
	s.released++
	if s.during != nil {
		s.during()
	}
	return nil
}

func (s *releasingSub) AwaitGatedStart(context.Context, runner.GateRelease, func(string)) (*runner.SandboxWhere, error) {
	s.awaited++
	if s.during != nil {
		s.during()
	}
	return &runner.SandboxWhere{Node: "node-a"}, nil
}

// releaseLatch is a run state refusesExecution refuses, set on a live run, with the words its refusal names.
type releaseLatch struct {
	name, why string
	set       func(m *Manager, id uuid.UUID, elapsed *time.Duration)
}

var releaseLatches = []releaseLatch{
	{"contained by the org", "organisation contained", editRun(func(r *localRun) { r.Containment = &types.RunnerMutationFailure{} })},
	{"contained by a local operator", "local operator", editRun(func(r *localRun) { r.LocalContain = &runnerwire.LocalContain{Scope: "run"} })},
	{"offline", "offline", func(m *Manager, _ uuid.UUID, _ *time.Duration) { m.mu.Lock(); m.online = false; m.mu.Unlock() }},
	{"revoked", "revoked", func(m *Manager, _ uuid.UUID, _ *time.Duration) { m.mu.Lock(); m.state.Revoked = true; m.mu.Unlock() }},
	{"quarantined", "quarantined", editRun(func(r *localRun) { r.Quarantine = &types.RunnerQuarantine{ID: uuid.New()} })},
	{"failing", "failing", editRun(func(r *localRun) { r.MutationFailure = &types.RunnerMutationFailure{} })},
	{"lease past", "lease is past", func(_ *Manager, _ uuid.UUID, elapsed *time.Duration) { *elapsed = 4 * time.Hour }},
}

func editRun(edit func(*localRun)) func(*Manager, uuid.UUID, *time.Duration) {
	return func(m *Manager, id uuid.UUID, _ *time.Duration) {
		m.mu.Lock()
		defer m.mu.Unlock()
		r := m.state.Runs[id]
		edit(&r)
		m.state.Runs[id] = r
	}
}

// releaseRig is a live, saved run under a manager and a dispatcher wired as runnerRuntimeWith wires them,
// over a substrate that can release a held agent.
type releaseRig struct {
	m       *Manager
	sub     *releasingSub
	d       *runneragent.Dispatcher
	peer    *runnerwire.Peer
	id      uuid.UUID
	ref     string
	elapsed *time.Duration
	org     time.Time
}

func newReleaseRig(t *testing.T) *releaseRig {
	t.Helper()
	m, sub, elapsed, org := managerFixture(t)
	id := createLocal(t, m, org)
	saveIfDirty(t, m)
	rs := &releasingSub{localSub: sub}
	runnerID := uuid.NewString()
	d, err := runneragent.New(runneragent.Config{
		RunnerID: runnerID, Substrate: rs, HoldsSandbox: m.HoldsSandbox, Covered: m.CoversRef,
		BeforeCreate: m.BeforeCreate, Created: m.Created, CreateFailed: m.CreateFailed,
		BeforeRefCall: m.BeforeRefCall, AfterRefCall: m.AfterRefCall, CheckSelftest: m.CheckSelftest, CheckRelease: m.CheckRelease,
		MutationFinished: m.MutationFinished, ExecutionResult: m.ExecutionResult,
	})
	if err != nil {
		t.Fatal(err)
	}
	a, b := runnerwire.Loopback()
	t.Cleanup(func() { b.Close() })
	peer := runnerwire.NewPeer(a, runnerwire.PeerConfig{})
	t.Cleanup(peer.Close)
	return &releaseRig{m: m, sub: rs, d: d, peer: peer, id: id, ref: placement.RunnerRefPrefix(runnerID) + id.String(), elapsed: elapsed, org: org}
}

func saveIfDirty(t *testing.T, m *Manager) {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.ensureDurable(); err != nil {
		t.Fatal(err)
	}
}

func (rig *releaseRig) call(t *testing.T, method string) error {
	t.Helper()
	data, err := runnerwire.Marshal(runner.GateRelease{Ref: rig.ref, PodUID: "uid-1", PolicyGeneration: 1})
	if err != nil {
		t.Fatal(err)
	}
	_, err = rig.d.Call(t.Context(), rig.peer, 1, method, data)
	return err
}

func (rig *releaseRig) stateBytes(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(rig.m.dir, "offline", "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func (rig *releaseRig) dirty() bool {
	rig.m.mu.Lock()
	defer rig.m.mu.Unlock()
	return rig.m.dirty
}

// refusedNaming fails the test unless err is a plain refusal whose message holds every one of words.
func refusedNaming(t *testing.T, what string, err error, words ...string) {
	t.Helper()
	var we *runnerwire.Error
	if !errors.As(err, &we) || we.Code != runnerwire.CodeRefused {
		t.Fatalf("%s = %v; want a plain refusal", what, err)
	}
	for _, w := range words {
		if !strings.Contains(we.Message, w) {
			t.Fatalf("%s = %v; want it to name %q", what, err, w)
		}
	}
}

var gateVerbs = []string{runnerwire.MethodReleaseGate, runnerwire.MethodAwaitGatedStart}

// A held agent is neither released nor awaited on a run the runner would give no execution: each latch is
// a plain refusal that names it, the substrate gets no call, and nothing is recorded.
func TestReleaseRefusedOnEveryExecutionLatch(t *testing.T) {
	for _, latch := range releaseLatches {
		for _, method := range gateVerbs {
			t.Run(latch.name+" "+method, func(t *testing.T) {
				rig := newReleaseRig(t)
				latch.set(rig.m, rig.id, rig.elapsed)
				before := rig.stateBytes(t)
				refusedNaming(t, method+" on a run "+latch.name, rig.call(t, method), latch.why)
				if rig.sub.released+rig.sub.awaited != 0 {
					t.Fatalf("the substrate saw %d releases and %d awaits; want none", rig.sub.released, rig.sub.awaited)
				}
				if rig.dirty() || !bytes.Equal(before, rig.stateBytes(t)) {
					t.Fatal("the release check recorded something")
				}
			})
		}
	}
}

// With no latch set, both verbs reach the substrate once and answer success.
func TestReleaseAdmittedOnALiveRun(t *testing.T) {
	for _, method := range gateVerbs {
		t.Run(method, func(t *testing.T) {
			rig := newReleaseRig(t)
			if err := rig.call(t, method); err != nil {
				t.Fatalf("%s on a live run = %v", method, err)
			}
			if rig.sub.released+rig.sub.awaited != 1 {
				t.Fatalf("the substrate saw %d releases and %d awaits; want one call", rig.sub.released, rig.sub.awaited)
			}
		})
	}
}

// A latch that lands while the substrate call runs turns its success into a refusal that says the release
// may already have applied, never into the success.
func TestReleaseRefusedWhenALatchLandsDuringTheCall(t *testing.T) {
	for _, latch := range []releaseLatch{releaseLatches[0], releaseLatches[1], releaseLatches[6]} {
		for _, method := range gateVerbs {
			t.Run(latch.name+" "+method, func(t *testing.T) {
				rig := newReleaseRig(t)
				rig.sub.during = func() { latch.set(rig.m, rig.id, rig.elapsed) }
				refusedNaming(t, method+" with the run "+latch.name+" during the call", rig.call(t, method), "while "+method+" ran", "may already be released", latch.why)
				if rig.sub.released+rig.sub.awaited != 1 {
					t.Fatalf("the substrate saw %d releases and %d awaits; want one call", rig.sub.released, rig.sub.awaited)
				}
			})
		}
	}
}

// A lease the runner holds in memory but failed to save refuses both verbs, with no substrate call and no
// write; once the next save succeeds, the release is admitted.
func TestReleaseRefusedWhileTheRunnersStateIsUnsaved(t *testing.T) {
	for _, method := range gateVerbs {
		t.Run(method, func(t *testing.T) {
			rig := newReleaseRig(t)
			// A non-empty state.tmp directory makes every save fail at its first step, whoever runs the test.
			blocker := filepath.Join(rig.m.dir, "offline", "state.tmp")
			if err := os.MkdirAll(filepath.Join(blocker, "keep"), 0700); err != nil {
				t.Fatal(err)
			}
			lease := runnerwire.Lease{RunID: rig.id, TokenRenewedAt: rig.org, EndsAt: rig.org.Add(3 * time.Hour)}
			if err := rig.m.Lease(t.Context(), lease); err == nil {
				t.Fatal("the lease saved through a blocked state file")
			}
			if !rig.dirty() {
				t.Fatal("a failed save left the state marked saved")
			}
			refusedNaming(t, method+" with the state unsaved", rig.call(t, method), "not yet saved")
			if rig.sub.released+rig.sub.awaited != 0 || !rig.dirty() {
				t.Fatalf("the substrate saw %d calls, dirty %v; want none and the save still pending", rig.sub.released+rig.sub.awaited, rig.dirty())
			}
			if err := os.RemoveAll(blocker); err != nil {
				t.Fatal(err)
			}
			saveIfDirty(t, rig.m)
			if err := rig.call(t, method); err != nil {
				t.Fatalf("%s after the save = %v", method, err)
			}
			if rig.sub.released+rig.sub.awaited != 1 {
				t.Fatalf("the substrate saw %d calls after the save; want one", rig.sub.released+rig.sub.awaited)
			}
		})
	}
}

// CheckRelease refuses exactly when refusesExecution does, the two latches the dispatcher rows cannot reach
// (a failed creation, a containment-only identity) included.
func TestCheckReleaseMatchesRefusesExecution(t *testing.T) {
	rows := append([]releaseLatch{
		{"none", "", func(*Manager, uuid.UUID, *time.Duration) {}},
		{"failed creation", "creation failed", editRun(func(r *localRun) { r.FailedCreation = true })},
		{"containment only", "containment only", editRun(func(r *localRun) { r.ContainmentOnly = true })},
	}, releaseLatches...)
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			m, _, elapsed, org := managerFixture(t)
			id := createLocal(t, m, org)
			saveIfDirty(t, m)
			row.set(m, id, elapsed)
			err := m.CheckRelease(t.Context(), id.String())
			m.mu.Lock()
			refuses := m.refusesExecution(id, m.state.Runs[id])
			m.mu.Unlock()
			if (err != nil) != refuses || refuses != (row.why != "") {
				t.Fatalf("CheckRelease = %v, refusesExecution = %v; want both to refuse: %v", err, refuses, row.why != "")
			}
			if err != nil && !strings.Contains(err.Error(), row.why) {
				t.Fatalf("CheckRelease = %v; want it to name %q", err, row.why)
			}
		})
	}
	m, _, _, _ := managerFixture(t)
	if err := m.CheckRelease(t.Context(), "unbound"); err == nil {
		t.Fatal("CheckRelease admitted a ref with no durable binding")
	}
}
