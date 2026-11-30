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

// releasingSub is the manager's substrate as a runner.GateReleaser that counts the release verbs it gets.
type releasingSub struct {
	*localSub
	released, awaited int
}

func (s *releasingSub) ReleaseGate(context.Context, runner.GateRelease) error {
	s.released++
	return nil
}

func (s *releasingSub) AwaitGatedStart(context.Context, runner.GateRelease, func(string)) (*runner.SandboxWhere, error) {
	s.awaited++
	return &runner.SandboxWhere{Node: "node-a"}, nil
}

// releaseLatches are the run states refusesExecution refuses, each set on a live run, with the word its
// refusal names.
var releaseLatches = []struct {
	name, why string
	set       func(m *Manager, id uuid.UUID, elapsed *time.Duration)
}{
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

// releaseFixture is a live run under a manager and a dispatcher wired as runnerRuntimeWith wires them, over
// a substrate that can release a held agent.
func releaseFixture(t *testing.T) (*Manager, *releasingSub, *runneragent.Dispatcher, *runnerwire.Peer, uuid.UUID, string, *time.Duration) {
	t.Helper()
	m, sub, elapsed, org := managerFixture(t)
	id := createLocal(t, m, org)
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
	return m, rs, d, peer, id, placement.RunnerRefPrefix(runnerID) + id.String(), elapsed
}

func callGate(t *testing.T, d *runneragent.Dispatcher, peer *runnerwire.Peer, method, ref string) error {
	t.Helper()
	data, err := runnerwire.Marshal(runner.GateRelease{Ref: ref, PodUID: "uid-1", PolicyGeneration: 1})
	if err != nil {
		t.Fatal(err)
	}
	_, err = d.Call(t.Context(), peer, 1, method, data)
	return err
}

func stateBytes(t *testing.T, m *Manager) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(m.dir, "offline", "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A held agent is neither released nor awaited on a run the runner would give no execution: each latch is
// a plain refusal that names it, the substrate gets no call, and nothing is recorded.
func TestReleaseRefusedOnEveryExecutionLatch(t *testing.T) {
	for _, latch := range releaseLatches {
		for _, method := range []string{runnerwire.MethodReleaseGate, runnerwire.MethodAwaitGatedStart} {
			t.Run(latch.name+" "+method, func(t *testing.T) {
				m, rs, d, peer, id, ref, elapsed := releaseFixture(t)
				latch.set(m, id, elapsed)
				m.mu.Lock()
				if m.dirty {
					if err := m.save(); err != nil {
						m.mu.Unlock()
						t.Fatal(err)
					}
				}
				m.mu.Unlock()
				before := stateBytes(t, m)
				err := callGate(t, d, peer, method, ref)
				var we *runnerwire.Error
				if !errors.As(err, &we) || we.Code != runnerwire.CodeRefused || !strings.Contains(we.Message, latch.why) {
					t.Fatalf("%s on a run %s = %v; want a plain refusal naming %q", method, latch.name, err, latch.why)
				}
				if rs.released+rs.awaited != 0 {
					t.Fatalf("the substrate saw %d releases and %d awaits; want none", rs.released, rs.awaited)
				}
				if m.dirty || !bytes.Equal(before, stateBytes(t, m)) {
					t.Fatal("the release check recorded something")
				}
			})
		}
	}
}

// With no latch set, both verbs reach the substrate once.
func TestReleaseAdmittedOnALiveRun(t *testing.T) {
	for _, method := range []string{runnerwire.MethodReleaseGate, runnerwire.MethodAwaitGatedStart} {
		t.Run(method, func(t *testing.T) {
			_, rs, d, peer, _, ref, _ := releaseFixture(t)
			if err := callGate(t, d, peer, method, ref); err != nil {
				t.Fatalf("%s on a live run = %v", method, err)
			}
			if rs.released+rs.awaited != 1 {
				t.Fatalf("the substrate saw %d releases and %d awaits; want one call", rs.released, rs.awaited)
			}
		})
	}
}

// CheckRelease refuses exactly when refusesExecution does, the two latches the dispatcher rows cannot reach
// (a failed creation, a containment-only identity) included.
func TestCheckReleaseMatchesRefusesExecution(t *testing.T) {
	rows := append([]struct {
		name, why string
		set       func(m *Manager, id uuid.UUID, elapsed *time.Duration)
	}{
		{"none", "", func(*Manager, uuid.UUID, *time.Duration) {}},
		{"failed creation", "creation failed", editRun(func(r *localRun) { r.FailedCreation = true })},
		{"containment only", "containment only", editRun(func(r *localRun) { r.ContainmentOnly = true })},
	}, releaseLatches...)
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			m, _, elapsed, org := managerFixture(t)
			id := createLocal(t, m, org)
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
