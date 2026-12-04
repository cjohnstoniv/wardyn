// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// recordingOutputRowStore keeps a run row's recording_output; err fails the write.
type recordingOutputRowStore struct {
	store.Store
	out map[uuid.UUID]types.RecordingOutput
	err error
	cas []types.RunState
}

func (s *recordingOutputRowStore) SetRunRecordingOutput(_ context.Context, id uuid.UUID, o types.RecordingOutput) error {
	if s.err != nil {
		return s.err
	}
	s.out[id] = o
	return nil
}

func (s *recordingOutputRowStore) UpdateRunStateIf(_ context.Context, _ uuid.UUID, from, to types.RunState) (bool, error) {
	s.cas = append(s.cas, from, to)
	return false, nil
}

// TestApplyRecordingOutput: a run is recording-only by its policy, or by a binding ceiling's whatever its policy says,
// and starts so only where it is recorded, a container, and on a target that advertises it, its choice stored first.
// Anything else fails before the create, never started streaming; stream is untouched.
func TestApplyRecordingOutput(t *testing.T) {
	only, old, gone := uuid.New(), uuid.New(), uuid.New()
	facts := map[string]runner.TargetFacts{only.String(): {Records: true, RecordingOnly: true}, old.String(): {Records: true}}
	ceilingOnly := dispatchCeiling{recordingOutput: types.RecordingOutputOnly, recordingBound: true}
	for _, tc := range []struct {
		name     string
		runner   uuid.UUID
		policy   types.RecordingOutput
		ceiling  dispatchCeiling
		mutate   func(*types.AgentRun)
		storeErr error
		want     types.RecordingOutput // "" for stream; the run started unless refused
		refused  bool
	}{
		{name: "stream is unchanged", runner: old},
		{name: "policy asks, runner advertises it", runner: only, policy: types.RecordingOutputOnly, want: types.RecordingOutputOnly},
		{name: "a binding ceiling raises a streaming policy", runner: only, policy: types.RecordingOutputStream, ceiling: ceilingOnly, want: types.RecordingOutputOnly},
		{name: "an operator's run is not bound", runner: old, ceiling: dispatchCeiling{recordingOutput: types.RecordingOutputOnly}},
		{name: "runner older than the setting", runner: old, policy: types.RecordingOutputOnly, refused: true},
		{name: "runner whose facts cannot be read", runner: gone, policy: types.RecordingOutputOnly, refused: true},
		{name: "run not recorded", runner: only, policy: types.RecordingOutputOnly, refused: true,
			mutate: func(r *types.AgentRun) { r.NotRecorded = types.NotRecordedRunnerDeclined }},
		{name: "a VM", runner: only, policy: types.RecordingOutputOnly, refused: true,
			mutate: func(r *types.AgentRun) { r.MachineKind = types.MachineLinuxVM }},
		{name: "the choice cannot be stored", runner: only, policy: types.RecordingOutputOnly, refused: true,
			storeErr: errors.New("store: set run recording output: connection reset by peer")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := &recordingOutputRowStore{out: map[uuid.UUID]types.RecordingOutput{}, err: tc.storeErr}
			audit := &recRecorder{}
			srv := New(Config{Audit: audit, AdminToken: adminToken, RecordingStore: fsRecordingStore(t), Store: st,
				Runner: &poolRunner{fakeRunner: &fakeRunner{}, runnerFacts: facts}})
			run := types.AgentRun{ID: uuid.New(), RunnerID: &tc.runner}
			if tc.mutate != nil {
				tc.mutate(&run)
			}
			var spec runner.SandboxSpec
			ok := srv.applyRecordingOutput(context.Background(), &run, &spec, types.RunPolicySpec{RecordingOutput: tc.policy}, tc.ceiling)
			if tc.refused {
				if ok || spec.RecordingOnly || len(st.cas) != 2 || st.cas[1] != types.RunFailed {
					t.Fatalf("ok=%v spec.RecordingOnly=%v transitions %v, want refused before the create", ok, spec.RecordingOnly, st.cas)
				}
				if !auditHasReason(audit, reasonRecordingOnlyRefused) {
					t.Errorf("audit = %+v, want a run.create failure with reason %s", audit.snapshot(), reasonRecordingOnlyRefused)
				}
				return
			}
			if !ok || spec.RecordingOnly != (tc.want == types.RecordingOutputOnly) || st.out[run.ID] != tc.want || run.RecordingOutput != tc.want {
				t.Fatalf("ok=%v spec.RecordingOnly=%v stored %q run %q, want %q", ok, spec.RecordingOnly, st.out[run.ID], run.RecordingOutput, tc.want)
			}
		})
	}
}

func auditHasReason(a *recRecorder, reason string) bool {
	for _, ev := range a.snapshot() {
		if ev.Action == "run.create" && ev.Outcome == "failure" && string(ev.Data) == `{"reason":"`+reason+`"}` {
			return true
		}
	}
	return false
}

// TestRecordingOnly_OutputIsReadFromTheRecording: a recording-only run keeps no stdout tail even on a runner that
// captures, so its output read takes the recording, source recording, with completeness apart from the source: a
// whole or partial cast reads incomplete (a recording never vouches the output whole), a missing one is a capture gap,
// and an erased one is never served. The same run streaming keeps its tail.
func TestRecordingOnly_OutputIsReadFromTheRecording(t *testing.T) {
	recordingOnly := func(f *outputFixture) {
		f.run.RecordingOutput = types.RecordingOutputOnly
		f.st.mu.Lock()
		f.st.run.RecordingOutput = types.RecordingOutputOnly
		f.st.mu.Unlock()
	}
	newRun := func(t *testing.T) (*outputFixture, *outputRecordingStore) {
		f, rs := newRecordingOutputFixture(t, func(c *Config) { c.Runner.(*outputRunner).execOutputUncaptured = false })
		recordingOnly(f)
		return f, rs
	}

	stream := newOutputFixture(t, func(c *Config) { c.RecordingStore = fsRecordingStore(t) })
	if stream.srv.openExecOutput(stream.run, false) == nil {
		t.Fatal("a streaming run on a capturing runner got no tail")
	}
	f, _ := newRun(t)
	if w := f.srv.openExecOutput(f.run, false); w != nil {
		t.Fatalf("a recording-only run got a tail: %T", w)
	}

	for _, tc := range []struct{ name, cast, want string }{
		{"whole cast", partsHeader + `[0,"o","first\n"]` + "\n" + `[1,"o","second\n"]` + "\n", "first\nsecond\n"},
		{"partial cast", partsHeader + `[0,"o","first\n"]` + "\n", "first\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, rs := newRun(t)
			saveOutputCast(t, rs, f.run.ID, tc.cast)
			f.srv.FinishRunOutput(t.Context(), f.run.ID)
			if code, got := f.get(t); code != http.StatusOK || got.Output != tc.want || got.Source != recordingOutputSource ||
				!got.Incomplete || !got.Complete || got.CaptureGap {
				t.Fatalf("read = %d %+v, want %q from the recording, incomplete", code, got, tc.want)
			}
			if _, err := f.mem.EraseRecordingRunOutputs(t.Context(), []uuid.UUID{f.run.ID}); err != nil {
				t.Fatal(err)
			}
			if code, got := f.get(t); code == http.StatusOK && got.Output != "" {
				t.Fatalf("after erasure read = %d %+v, want nothing served", code, got)
			}
		})
	}
	t.Run("missing cast", func(t *testing.T) {
		f, _ := newRun(t)
		f.srv.FinishRunOutput(t.Context(), f.run.ID)
		if r := f.finalRow(t); !r.CaptureGap || r.Source != recordingOutputSource || !r.Incomplete || len(r.Output) != 0 {
			t.Fatalf("row = %+v, want a recording gap", r)
		}
	})
}
