// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runneragent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire/runnertest"
)

const (
	stageMarkerOut = "WARDYN-MARKER-OUT"
	stageMarkerErr = "WARDYN-MARKER-ERR"
)

// stageSub stands in for a Docker driver's ExecStream: it records each exec and answers a fixed exit code, writing a
// marker on both streams, or fails with an error whose text carries the marker.
type stageSub struct {
	*runnertest.Fake
	mu    sync.Mutex
	specs []runner.ExecSpec
	exit  int
	fail  error
}

func (s *stageSub) ExecStream(_ context.Context, _ string, spec runner.ExecSpec) (*runner.ExecSession, error) {
	s.mu.Lock()
	s.specs = append(s.specs, spec)
	fail, exit := s.fail, s.exit
	s.mu.Unlock()
	if fail != nil {
		return nil, fail
	}
	return &runner.ExecSession{Stdout: strings.NewReader(stageMarkerOut), Stderr: strings.NewReader(stageMarkerErr),
		Wait: func() (int, error) { return exit, nil }, Close: func() error { return nil }}, nil
}

func (s *stageSub) execs() []runner.ExecSpec {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]runner.ExecSpec(nil), s.specs...)
}

type stageRig struct {
	d     *Dispatcher
	sub   *stageSub
	ref   string
	runID uuid.UUID
	gen   uuid.UUID
	id    string
}

// newStageRig is a dispatcher whose CheckStageInputs admits only gen and names runID, over a sandbox created with
// inputBytes.
func newStageRig(t *testing.T, inputBytes int64) *stageRig {
	t.Helper()
	r := &stageRig{sub: &stageSub{Fake: runnertest.NewFake()}, runID: uuid.New(), gen: uuid.New(), id: uuid.NewString()}
	d, err := newTestDispatcher(Config{RunnerID: r.id, Substrate: r.sub,
		BeforeCreate: func(context.Context, runner.SandboxSpec) error { return nil },
		Created:      func(context.Context, runner.SandboxSpec, string) error { return nil },
		CheckStageInputs: func(_ context.Context, _ string, g uuid.UUID) (uuid.UUID, error) {
			if g != r.gen {
				return uuid.Nil, errors.New("input staging generation is not the lease's unattempted execution")
			}
			return r.runID, nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	r.d = d
	sb, err := r.sub.CreateSandbox(t.Context(), runner.SandboxSpec{RunID: r.runID, RunnerID: r.id, InputBytes: inputBytes})
	if err != nil {
		t.Fatal(err)
	}
	r.ref = sb.Ref
	d.awaitStage(sb.Ref, runner.SandboxSpec{InputBytes: inputBytes})
	return r
}

func (r *stageRig) call(gen uuid.UUID, count int, extra map[string]any) (any, error) {
	m := map[string]any{"ref": placement.RunnerRefPrefix(r.id) + r.ref, "execution_generation": gen, "count": count}
	for k, v := range extra {
		m[k] = v
	}
	raw, _ := json.Marshal(m)
	return r.d.stageInputs(context.Background(), raw)
}

// The staging is owed once, and only to a sandbox created with the volume.
func TestStageInputs_OnlyOnceAndOnlyWhenOwed(t *testing.T) {
	r := newStageRig(t, 1<<20)
	if _, err := r.call(r.gen, 1, nil); err != nil {
		t.Fatalf("first staging = %v", err)
	}
	if _, err := r.call(r.gen, 1, nil); err == nil || !strings.Contains(err.Error(), "owes no input staging") {
		t.Fatalf("second staging = %v, want refused", err)
	}
	none := newStageRig(t, 0)
	if _, err := none.call(none.gen, 1, nil); err == nil || !strings.Contains(err.Error(), "owes no input staging") {
		t.Fatalf("staging of a sandbox without the volume = %v, want refused", err)
	}
	if n := len(r.sub.execs()) + len(none.sub.execs()); n != 1 {
		t.Errorf("%d execs, want exactly the first staging's", n)
	}
}

// A nil or mismatched generation is refused before anything is exec'd, and leaves the staging owed.
func TestStageInputs_GenerationChecked(t *testing.T) {
	r := newStageRig(t, 1<<20)
	for name, g := range map[string]uuid.UUID{"nil": uuid.Nil, "mismatched": uuid.New()} {
		if _, err := r.call(g, 1, nil); err == nil {
			t.Errorf("%s generation admitted", name)
		}
	}
	if n := len(r.sub.execs()); n != 0 {
		t.Fatalf("a refused staging exec'd %d times", n)
	}
	if _, err := r.call(r.gen, 1, nil); err != nil {
		t.Errorf("the lease's generation after refusals = %v", err)
	}
}

// The argv carries the binding's run id whatever the org sends: the args have no such field, and an extra one is
// ignored.
func TestStageInputs_RunIDFromBinding(t *testing.T) {
	r := newStageRig(t, 1<<20)
	other := uuid.New()
	if _, err := r.call(r.gen, 2, map[string]any{"run_id": other.String(), "argv": []string{"/bin/sh", "-c", "id"}}); err != nil {
		t.Fatal(err)
	}
	execs := r.sub.execs()
	if len(execs) != 1 {
		t.Fatalf("%d execs, want 1", len(execs))
	}
	want := runner.StageInputsArgv(r.runID, 2)
	if strings.Join(execs[0].Argv, "\x00") != strings.Join(want, "\x00") {
		t.Errorf("argv = %q, want %q", execs[0].Argv, want)
	}
	if strings.Contains(strings.Join(execs[0].Argv, " "), other.String()) {
		t.Error("the org's run id reached the argv")
	}
	if execs[0].AgentDir != runner.InputsMount+"/"+r.runID.String() {
		t.Errorf("AgentDir = %q", execs[0].AgentDir)
	}
}

func TestStageInputs_CountBounds(t *testing.T) {
	for _, tc := range []struct {
		count int
		ok    bool
	}{{-1, false}, {0, false}, {1, true}, {4, true}, {5, false}} {
		r := newStageRig(t, 1<<20)
		_, err := r.call(r.gen, tc.count, nil)
		if (err == nil) != tc.ok {
			t.Errorf("count %d: err = %v, want ok=%v", tc.count, err, tc.ok)
		}
		if !tc.ok && len(r.sub.execs()) != 0 {
			t.Errorf("count %d exec'd", tc.count)
		}
	}
}

// Neither stream's content, nor the text of a failure, reaches the runner's log, the reply or the error.
func TestStageInputs_MarkerNeverLogged(t *testing.T) {
	var logs bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(prev) })

	r := newStageRig(t, 1<<20)
	r.sub.exit = 15
	res, err := r.call(r.gen, 1, nil)
	if err != nil || res.(runnerwire.StageInputsResult).ExitCode != 15 {
		t.Fatalf("staging = %v, %v; want exit 15", res, err)
	}
	r2 := newStageRig(t, 1<<20)
	r2.sub.fail = errors.New("exec failed: " + stageMarkerOut + " " + stageMarkerErr)
	_, err = r2.call(r2.gen, 1, nil)
	if err == nil || !strings.Contains(err.Error(), "run inputs could not be staged: exec_failed") {
		t.Fatalf("failed staging = %v, want the class", err)
	}
	reply, _ := json.Marshal(res)
	for _, s := range []string{logs.String(), string(reply), err.Error()} {
		if strings.Contains(s, stageMarkerOut) || strings.Contains(s, stageMarkerErr) {
			t.Errorf("a marker escaped: %q", s)
		}
	}
	if !strings.Contains(logs.String(), "exec_failed") {
		t.Errorf("the class was not logged: %q", logs.String())
	}
}

// The runner advertises staging only with the check that binds it to the generation.
func TestStagesInputs_CapsFollowSubstrate(t *testing.T) {
	check := func(context.Context, string, uuid.UUID) (uuid.UUID, error) { return uuid.Nil, nil }
	for name, tc := range map[string]struct {
		check func(context.Context, string, uuid.UUID) (uuid.UUID, error)
		want  bool
	}{"with the check": {check, true}, "without it": {nil, false}} {
		d, err := newTestDispatcher(Config{RunnerID: uuid.NewString(), Substrate: &stageSub{Fake: runnertest.NewFake()},
			BeforeCreate:     func(context.Context, runner.SandboxSpec) error { return nil },
			Created:          func(context.Context, runner.SandboxSpec, string) error { return nil },
			CheckStageInputs: tc.check})
		if err != nil {
			t.Fatal(err)
		}
		if got := d.StagesInputs(); got != tc.want {
			t.Errorf("%s: StagesInputs = %v, want %v", name, got, tc.want)
		}
	}
}
