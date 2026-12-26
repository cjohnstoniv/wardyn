// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"math"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/recording"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerpool"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestApplyRunRecording_UnknownFactsAreNotADecline: a runner whose facts cannot be read now is asked to
// record and the run is not marked; only a runner known not to record marks it runner_declined.
func TestApplyRunRecording_UnknownFactsAreNotADecline(t *testing.T) {
	fs, err := recording.NewFSStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	declines, records, unknown := uuid.New(), uuid.New(), uuid.New()
	s := &Server{cfg: Config{RecordingStore: fs, Runner: &poolRunner{fakeRunner: &fakeRunner{}, runnerFacts: map[string]runner.TargetFacts{
		declines.String(): {Records: false}, records.String(): {Records: true},
	}}}}
	for _, tc := range []struct {
		name   string
		runner uuid.UUID
		want   types.RunNotRecorded
	}{{"known not to record", declines, types.NotRecordedRunnerDeclined}, {"records", records, ""}, {"facts unknown", unknown, ""}} {
		run := types.AgentRun{ID: uuid.New(), RunnerID: &tc.runner}
		var spec runner.SandboxSpec
		if !s.applyRunRecording(context.Background(), &run, &spec, types.RecordingChoice{}) {
			t.Fatalf("%s: dispatch refused with no required setting", tc.name)
		}
		if spec.Record == nil || !*spec.Record || run.NotRecorded != tc.want {
			t.Fatalf("%s: record=%v not_recorded=%q, want true %q", tc.name, spec.Record, run.NotRecorded, tc.want)
		}
	}
}

// recordingReadFake answers the two recording-policy reads from fields, so a read can fail.
type recordingReadFake struct {
	unsupportedRunStore
	store.RunnerPoolStore
	org     types.RunnerPoolDefaults
	orgErr  error
	pool    types.RunnerPool
	poolErr error
}

func (f *recordingReadFake) GetRunnerPoolOrgDefaults(context.Context) (types.RunnerPoolDefaults, error) {
	return f.org, f.orgErr
}

func (f *recordingReadFake) GetRunnerPool(context.Context, uuid.UUID) (types.RunnerPool, error) {
	return f.pool, f.poolErr
}

// TestRecordingRequired_AnUnreadableSettingIsRequired: a run known not to record is held when the
// organisation's or its pool's recording requirement cannot be read, never started unrecorded.
func TestRecordingRequired_AnUnreadableSettingIsRequired(t *testing.T) {
	boom := errors.New("connection reset")
	poolID := uuid.New()
	for _, tc := range []struct {
		name     string
		fake     recordingReadFake
		pooled   bool
		wantPool string
		want     bool
	}{
		{"org read fails", recordingReadFake{orgErr: boom}, false, "", true},
		{"org read fails, pooled run", recordingReadFake{orgErr: boom}, true, "", true},
		{"pool read fails", recordingReadFake{poolErr: boom}, true, "", true},
		{"pool is gone", recordingReadFake{poolErr: store.ErrNotFound}, true, "", false},
		{"nothing required", recordingReadFake{pool: types.RunnerPool{Name: "ci"}}, true, "ci", false},
		{"pool requires", recordingReadFake{pool: types.RunnerPool{Name: "ci", Recording: types.RecordingRequired}}, true, "ci", true},
	} {
		s := &Server{cfg: Config{Store: &tc.fake}}
		run := types.AgentRun{ID: uuid.New()}
		if tc.pooled {
			run.RunnerPoolID = &poolID
		}
		pool, required, readErr := s.recordingRequired(context.Background(), run)
		if required != tc.want || pool != tc.wantPool {
			t.Errorf("%s: recordingRequired = (%q, %v), want (%q, %v)", tc.name, pool, required, tc.wantPool, tc.want)
		}
		if wantRead := tc.fake.orgErr != nil || tc.fake.poolErr != nil && !errors.Is(tc.fake.poolErr, store.ErrNotFound); (readErr != nil) != wantRead {
			t.Errorf("%s: readErr = %v, want an error exactly when a setting could not be read (%v)", tc.name, readErr, wantRead)
		}
	}
}

// TestRecordingHold_NamesAnUnreadableSetting: a run held because the setting could not be read says
// so and keeps the reason the setting would have given; a run held by a known setting keeps its sentence.
func TestRecordingHold_NamesAnUnreadableSetting(t *testing.T) {
	boom := errors.New("connection reset")
	reason, msg := recordingHold(false, "ci", boom)
	if reason != placement.ReasonRunnerRecordingOff || msg != runnerpool.RecordingSettingUnreadableMsg() {
		t.Errorf("unreadable: = (%s, %q), want runner_recording_off with the could-not-read sentence", reason, msg)
	}
	if reason, _ := recordingHold(true, "", boom); reason != placement.ReasonRecordingStoreOff {
		t.Errorf("unreadable, store off: reason = %s, want recording_store_off", reason)
	}
	reason, msg = recordingHold(false, "ci", nil)
	if reason != placement.ReasonRunnerRecordingOff || msg != runnerpool.RunnerRecordingOffMsg("ci") {
		t.Errorf("known setting: = (%s, %q), want the pool's sentence", reason, msg)
	}
}

// flakyRecorder is a runner whose capabilities cannot be read for the first fails reads, as a reconnecting
// runner's cannot.
type flakyRecorder struct {
	runner.Runner
	reads *int
	fails int
}

func (f flakyRecorder) Capabilities(context.Context) (runner.Capabilities, error) {
	if *f.reads++; *f.reads <= f.fails {
		return runner.Capabilities{}, errors.New("reconnecting")
	}
	return runner.Capabilities{SessionRecording: true}, nil
}

// hangingCapabilities is a runner that answers no capabilities read: it returns when the read's context ends.
type hangingCapabilities struct{ runner.Runner }

func (hangingCapabilities) Capabilities(ctx context.Context) (runner.Capabilities, error) {
	<-ctx.Done()
	return runner.Capabilities{}, ctx.Err()
}

// TestAwaitTargetRecords: facts that come back are used; facts that never do stay unknown once the limit is over,
// whether each read fails at once or hangs.
func TestAwaitTargetRecords(t *testing.T) {
	wait, limit := recordingFactsWait, recordingFactsLimit
	t.Cleanup(func() { recordingFactsWait, recordingFactsLimit = wait, limit })
	recordingFactsWait = time.Millisecond
	for _, tc := range []struct {
		name  string
		rn    runner.Runner
		limit time.Duration
		known bool
	}{
		{"back after two reads", flakyRecorder{reads: new(int), fails: 2}, time.Minute, true},
		{"never back", flakyRecorder{reads: new(int), fails: math.MaxInt}, 50 * time.Millisecond, false},
		{"a read that hangs", hangingCapabilities{}, 50 * time.Millisecond, false},
	} {
		recordingFactsLimit = tc.limit
		s := &Server{cfg: Config{Runner: tc.rn}}
		if records, known := s.awaitTargetRecords(context.Background(), types.AgentRun{}); records != tc.known || known != tc.known {
			t.Errorf("%s = records %v, known %v; want both %v", tc.name, records, known, tc.known)
		}
	}
}
