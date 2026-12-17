// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// recordingOutputRowStore keeps a run row's recording_output; err fails the write.
type recordingOutputRowStore struct {
	unsupportedRunStore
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

// recordingTestFits declares the most a runner may for the "older" and "newer" targets, so a runner's limits
// (fitRefusal) refuse neither and only recording-only decides.
func recordingTestFits() map[string]runnerFit {
	most := types.RunnerAmounts{CPUMillis: types.RunnerPoolCPUMillisMax, MemoryMiB: types.RunnerPoolMemoryMiBMax, DiskMiB: types.RunnerPoolDiskMiBMax}
	fit := runnerFit{limits: &types.RunnerLimits{RunsAtOnce: types.RemoteRunnerMaxRunsCeiling, Total: most, PerRun: most}}
	return map[string]runnerFit{"older": fit, "newer": fit}
}

// TestRecordingOnlyPlacement: placement holds a recording-only run, by its policy or a binding ceiling, to the targets
// that advertise it, whichever order a mixed pool lists them in; a pool with none eligible refuses it as a capability.
// An operator's ceiling binds nothing, and a streaming run takes either target.
func TestRecordingOnlyPlacement(t *testing.T) {
	only := types.RunPolicySpec{RecordingOutput: types.RecordingOutputOnly}
	member := governanceCeiling{Spec: only}
	for _, tc := range []struct {
		name   string
		policy types.RunPolicySpec
		c      governanceCeiling
		want   bool
	}{
		{"policy asks", only, governanceCeiling{}, true},
		{"a member's ceiling asks", types.RunPolicySpec{RecordingOutput: types.RecordingOutputStream}, member, true},
		{"an operator's ceiling binds nothing", types.RunPolicySpec{}, governanceCeiling{Spec: only, Operator: true}, false},
		{"stream", types.RunPolicySpec{}, governanceCeiling{}, false},
	} {
		if got := recordingOnlyDemand(tc.policy, tc.c); got != tc.want {
			t.Errorf("%s: recordingOnlyDemand = %v, want %v", tc.name, got, tc.want)
		}
	}
	older := poolTarget{id: "older", facts: runner.TargetFacts{Records: true}}
	newer := poolTarget{id: "newer", facts: runner.TargetFacts{Records: true, RecordingOnly: true}}
	d := placementDemand{recordingOnly: true, fits: recordingTestFits()}
	for _, order := range [][]poolTarget{{older, newer}, {newer, older}} {
		if got, reason := eligibleTargets(order, d); len(got) != 1 || got[0].id != "newer" {
			t.Errorf("pool %s,%s: eligible %v (%q), want newer alone", order[0].id, order[1].id, got, reason)
		}
	}
	if got, reason := eligibleTargets([]poolTarget{older, older}, d); len(got) != 0 || reason != placement.ReasonPlacementCapability {
		t.Errorf("pool with none eligible: %v, %q; want none, %q", got, reason, placement.ReasonPlacementCapability)
	}
	if got, _ := eligibleTargets([]poolTarget{older, newer}, placementDemand{fits: recordingTestFits()}); len(got) != 2 {
		t.Errorf("a streaming run's eligible targets = %v, want both", got)
	}
}

// TestReviveBelowRecordingOutput: a run that streams is refused its revive, before anything restarts, once its owner's
// profile requires recording-only; a recording-only run, or a profile that does not require it, revives.
func TestReviveBelowRecordingOutput(t *testing.T) {
	for _, tc := range []struct {
		name    string
		run     types.RecordingOutput
		floor   types.RecordingOutput
		refused bool
	}{
		{"profile tightened after the run streamed", "", types.RecordingOutputOnly, true},
		{"recording-only run under the tightened profile", types.RecordingOutputOnly, types.RecordingOutputOnly, false},
		{"profile asks nothing", "", "", false},
		{"profile streams", "", types.RecordingOutputStream, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			audit := &recRecorder{}
			srv := New(Config{Audit: audit, AdminToken: adminToken})
			run := types.AgentRun{ID: uuid.New(), RecordingOutput: tc.run}
			rerr := srv.reviveBelowRecordingOutput(context.Background(), run, ownerCeiling{recordingOutput: tc.floor}, types.ActorHuman, "owner@example.com")
			if (rerr != nil) != tc.refused {
				t.Fatalf("refusal = %+v, want refused %v", rerr, tc.refused)
			}
			if rerr != nil && (rerr.status != http.StatusConflict || rerr.reason != reasonRecordingOnlyRefused || len(audit.snapshot()) != 1) {
				t.Fatalf("refusal = %+v with %d audit rows, want 409 %s and one denied row", rerr, len(audit.snapshot()), reasonRecordingOnlyRefused)
			}
		})
	}
}

// startSpy is a SandboxStarter that counts its starts and the recording-only mark each carried.
type startSpy struct{ starts, marked int }

func (s *startSpy) StartSandbox(ctx context.Context, _ string) error {
	s.starts++
	if runner.RecordingOnlyOf(ctx) {
		s.marked++
	}
	return nil
}

// TestRecordingOnlyRestart: a recording-only run's revive restarts only where its runner still advertises
// recording-only, and the start carries the mark the runner's own session is judged on; a runner downgraded since the
// run started is refused before anything restarts. A streaming run restarts there unmarked.
func TestRecordingOnlyRestart(t *testing.T) {
	downgraded, current := uuid.New(), uuid.New()
	srv := New(Config{Audit: &recRecorder{}, AdminToken: adminToken, Runner: &poolRunner{fakeRunner: &fakeRunner{},
		runnerFacts: map[string]runner.TargetFacts{downgraded.String(): {Records: true}, current.String(): {Records: true, RecordingOnly: true}}}})
	spy := &startSpy{}
	run := types.AgentRun{ID: uuid.New(), RunnerID: &downgraded, RecordingOutput: types.RecordingOutputOnly, SandboxRef: "sb"}
	if err := srv.startRevivedAgent(context.Background(), spy, run); !errors.Is(err, errRecordingOnlyRestart) || spy.starts != 0 {
		t.Fatalf("restart on a downgraded runner = %v after %d starts, want refused before any", err, spy.starts)
	}
	ctx, err := srv.recordingOnlyRestart(context.Background(), types.AgentRun{RunnerID: &current, RecordingOutput: types.RecordingOutputOnly})
	if err != nil || !runner.RecordingOnlyOf(ctx) {
		t.Fatalf("restart on a current runner = %v, marked %v; want allowed and marked", err, runner.RecordingOnlyOf(ctx))
	}
	ctx, err = srv.recordingOnlyRestart(context.Background(), types.AgentRun{RunnerID: &downgraded})
	if err != nil || runner.RecordingOnlyOf(ctx) {
		t.Fatalf("a streaming run's restart = %v, marked %v; want allowed unmarked", err, runner.RecordingOnlyOf(ctx))
	}
}

// TestSponsorRecordingOutputFloorRefusesRevive: a capped service's sponsor that newly requires recording-only, with
// the service's own profile unchanged, refuses the revive of its kept streaming run, as the sponsor's ceiling binds
// its create (composer.OverlayOf); a sponsor that streams changes nothing.
func TestSponsorRecordingOutputFloorRefusesRevive(t *testing.T) {
	srv := New(Config{Audit: &recRecorder{}, AdminToken: adminToken})
	run := types.AgentRun{ID: uuid.New(), CreatedBy: types.ServicePrincipalPrefix + "ci-bot"}
	only := governanceCeiling{Spec: types.RunPolicySpec{RecordingOutput: types.RecordingOutputOnly}}
	c := ownerCeiling{}.withSponsorDenies(only)
	if rerr := srv.reviveBelowRecordingOutput(context.Background(), run, c, types.ActorHuman, "reviver"); rerr == nil || rerr.reason != reasonRecordingOnlyRefused {
		t.Fatalf("revive under a sponsor that requires recording-only = %+v, want %s", rerr, reasonRecordingOnlyRefused)
	}
	c = ownerCeiling{}.withSponsorDenies(governanceCeiling{Spec: types.RunPolicySpec{RecordingOutput: types.RecordingOutputStream}})
	if rerr := srv.reviveBelowRecordingOutput(context.Background(), run, c, types.ActorHuman, "reviver"); rerr != nil {
		t.Fatalf("revive under a streaming sponsor = %+v, want allowed", rerr)
	}
}

// presetStore serves one launch preset and one stored policy.
type presetStore struct {
	unsupportedRunStore
	preset types.LaunchPreset
	policy types.RunPolicy
}

func (s *presetStore) GetLaunchPreset(_ context.Context, name string) (types.LaunchPreset, error) {
	if name != s.preset.Name {
		return types.LaunchPreset{}, store.ErrNotFound
	}
	return s.preset, nil
}

func (s *presetStore) GetPolicy(_ context.Context, id uuid.UUID) (types.RunPolicy, error) {
	if id != s.policy.ID {
		return types.RunPolicy{}, store.ErrNotFound
	}
	return s.policy, nil
}

// TestQueueRecordingOnly: a waiting run whose launch preset (a template) alone asks for recording-only is held to the
// pool's compatible runner, whichever order a mixed pool lists them in, whether its launch stored the answer or was
// queued by an older build that stored none (resolved from the preset, or a stored policy). A binding ceiling raises a
// stored false; a launch that asks nothing takes either runner.
func TestQueueRecordingOnly(t *testing.T) {
	policyID := uuid.New()
	st := &presetStore{
		preset: types.LaunchPreset{Name: "only", Request: json.RawMessage(`{"inline_policy":{"recording_output":"recording-only"}}`)},
		policy: types.RunPolicy{ID: policyID, Spec: types.RunPolicySpec{RecordingOutput: types.RecordingOutputOnly}},
	}
	srv := New(Config{Audit: &recRecorder{}, AdminToken: adminToken, Store: st})
	yes, no := true, false
	member := governanceCeiling{Spec: types.RunPolicySpec{RecordingOutput: types.RecordingOutputOnly}}
	operatorOnly := governanceCeiling{Spec: member.Spec, Operator: true} // the default policy, with no floor
	for _, tc := range []struct {
		name   string
		req    createRunRequest
		launch queuedLaunch
		c      governanceCeiling
		want   bool
	}{
		{"stored from the template", createRunRequest{Preset: "only"}, queuedLaunch{RecordingOnly: &yes}, governanceCeiling{}, true},
		{"older build, template only", createRunRequest{Preset: "only"}, queuedLaunch{}, governanceCeiling{}, true},
		{"older build, stored policy", createRunRequest{PolicyID: &policyID}, queuedLaunch{}, governanceCeiling{}, true},
		{"stored false, ceiling now binds", createRunRequest{}, queuedLaunch{RecordingOnly: &no}, member, true},
		{"older build, asks nothing", createRunRequest{}, queuedLaunch{}, governanceCeiling{}, false},
		{"older build, overlay on a recording-only default", createRunRequest{PolicyOverlay: json.RawMessage(`{"max_holds":2}`)}, queuedLaunch{}, operatorOnly, true},
		{"older build, names nothing, recording-only default", createRunRequest{}, queuedLaunch{}, operatorOnly, true},
		{"older build, overlay streams over the default", createRunRequest{PolicyOverlay: json.RawMessage(`{"recording_output":"stream"}`)}, queuedLaunch{}, operatorOnly, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := srv.queueRecordingOnly(context.Background(), tc.req, tc.launch, tc.c)
			if err != nil || got != tc.want {
				t.Fatalf("queueRecordingOnly = %v, %v; want %v", got, err, tc.want)
			}
			older := poolTarget{id: "older", facts: runner.TargetFacts{Records: true}}
			newer := poolTarget{id: "newer", facts: runner.TargetFacts{Records: true, RecordingOnly: true}}
			for _, order := range [][]poolTarget{{older, newer}, {newer, older}} {
				eligible, _ := eligibleTargets(order, placementDemand{recordingOnly: got, fits: recordingTestFits()})
				if tc.want && (len(eligible) != 1 || eligible[0].id != "newer") || !tc.want && len(eligible) != 2 {
					t.Errorf("pool %s,%s: eligible %v, want newer alone %v", order[0].id, order[1].id, eligible, tc.want)
				}
			}
		})
	}
}

// TestValidateRecordingOutput: a policy write takes stream, recording-only or none, refuses any other value (a typo
// never streams), and refuses recording-only under recording: off. An unknown value that still reached dispatch is
// recording-only, refused where it cannot be honoured.
func TestValidateRecordingOutput(t *testing.T) {
	for _, tc := range []struct {
		level types.RecordingLevel
		o     types.RecordingOutput
		ok    bool
	}{
		{"", "", true},
		{types.RecordingTerminal, types.RecordingOutputStream, true},
		{types.RecordingTerminal, types.RecordingOutputOnly, true},
		{types.RecordingOff, types.RecordingOutputStream, true},
		{types.RecordingOff, types.RecordingOutputOnly, false},
		{types.RecordingTerminal, "recording_only", false},
		{types.RecordingTerminal, "Stream", false},
	} {
		if err := validateRecordingOutput(tc.level, tc.o); (err == nil) != tc.ok {
			t.Errorf("validateRecordingOutput(%q, %q) = %v, want ok %v", tc.level, tc.o, err, tc.ok)
		}
	}
	if !recordingOnlyDemand(types.RunPolicySpec{RecordingOutput: "recording_only"}, governanceCeiling{Operator: true}) {
		t.Error("an unknown value placed as stream, want recording-only")
	}
	st := &recordingOutputRowStore{out: map[uuid.UUID]types.RecordingOutput{}}
	old := uuid.New()
	srv := New(Config{Audit: &recRecorder{}, AdminToken: adminToken, RecordingStore: fsRecordingStore(t), Store: st,
		Runner: &poolRunner{fakeRunner: &fakeRunner{}, runnerFacts: map[string]runner.TargetFacts{old.String(): {Records: true}}}})
	run := types.AgentRun{ID: uuid.New(), RunnerID: &old}
	var spec runner.SandboxSpec
	if srv.applyRecordingOutput(context.Background(), &run, &spec, types.RunPolicySpec{RecordingOutput: "recording_only"}, dispatchCeiling{}) {
		t.Error("an unknown value at dispatch started on a runner that cannot take recording-only")
	}
}

// TestSidecarPolicyDropsRecordingOutput: the proxy is never sent where a recorded run's output is kept (a previous
// proxy refuses the key).
func TestSidecarPolicyDropsRecordingOutput(t *testing.T) {
	if got := sidecarPolicy(types.RunPolicySpec{RecordingOutput: types.RecordingOutputOnly}, dispatchParams{}); got.RecordingOutput != "" {
		t.Fatalf("sidecar policy carries recording_output %q", got.RecordingOutput)
	}
}
