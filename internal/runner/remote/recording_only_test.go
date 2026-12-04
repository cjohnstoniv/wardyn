// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package remote

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// recordingCaps is a runner's caps that record per run, and keep a run's output in its recording only when only.
func recordingCaps(only, moves bool) runnerwire.Caps {
	c := doorCaps(runnerwire.ProxySettings)
	c.Support.SessionRecording, c.Support.RecordPerRun, c.Support.RecordingOnly = true, true, only
	c.MoveState = moves
	return c
}

func recordingOnlySpec() runner.SandboxSpec {
	return runner.SandboxSpec{RunID: uuid.New(), Image: "img", ConfinementClass: types.CC1, RecordingOnly: true}
}

func isRecordingOnlyRefusal(err error) bool {
	return err != nil && strings.Contains(err.Error(), RecordingOnlyRefused)
}

// A recording-only create is judged on the caps of the session it is sent on, not on the facts dispatch read. A
// session that does recording-only, replaced before the send by an older runner's that does not, gets nothing (the
// create is refused as the runner being offline); the retry is refused on the replacement's own caps and never sent,
// so the older runner never decodes the spec as streaming. A streaming create still goes to it.
func TestRecordingOnlyCreateJudgedOnThePinnedSession(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	link := &Link{}
	sub := New(uuid.NewString(), link, Options{})
	newer := attachBound(t, ctx, sub, link, recordingCaps(true, false))
	if f, ok := sub.Advertised(); !ok || !f.RecordingOnly {
		t.Fatalf("Advertised = %+v, %v; want RecordingOnly before the handoff", f, ok)
	}
	replaced := hookReplace(t, ctx, sub, link, recordingCaps(false, false))
	_, err := sub.CreateSandbox(ctx, recordingOnlySpec())
	judgedSendHook = nil
	if !errors.Is(err, runner.ErrRunnerOffline) || *replaced == nil {
		t.Fatalf("create across the handoff = %v (hook ran %v), want the runner offline", err, *replaced != nil)
	}
	older := *replaced
	if n := newer.reached(runnerwire.MethodCreateSandbox) + older.reached(runnerwire.MethodCreateSandbox); n != 0 {
		t.Fatalf("the create judged on the replaced session reached a runner %d times", n)
	}
	if _, err := sub.CreateSandbox(ctx, recordingOnlySpec()); !isRecordingOnlyRefusal(err) {
		t.Fatalf("the retry = %v, want the replacement's caps to refuse recording-only", err)
	}
	if n := older.reached(runnerwire.MethodCreateSandbox); n != 0 {
		t.Fatalf("the refused retry reached the older runner %d times", n)
	}
	stream := recordingOnlySpec()
	stream.RecordingOnly = false
	if _, err := sub.CreateSandbox(ctx, stream); err != nil || older.reached(runnerwire.MethodCreateSandbox) != 1 {
		t.Fatalf("a streaming create on the older runner = %v, reached %d; want sent once", err, older.reached(runnerwire.MethodCreateSandbox))
	}
}

// A recording-only create on a session that does it is sent.
func TestRecordingOnlyCreateSentWhereThePinnedSessionDoesIt(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	link := &Link{}
	sub := New(uuid.NewString(), link, Options{})
	b := attachBound(t, ctx, sub, link, recordingCaps(true, false))
	if _, err := sub.CreateSandbox(ctx, recordingOnlySpec()); err != nil || b.reached(runnerwire.MethodCreateSandbox) != 1 {
		t.Fatalf("create = %v, reached %d; want sent once", err, b.reached(runnerwire.MethodCreateSandbox))
	}
}

// A recording-only move's import is judged on the session it is sent on, as a create is: refused as offline across a
// handoff to an older runner, then refused on the older runner's own caps, before any carried file is read.
func TestRecordingOnlyImportJudgedOnThePinnedSession(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	link := &Link{}
	sub := New(uuid.NewString(), link, Options{})
	attachBound(t, ctx, sub, link, recordingCaps(true, true))
	replaced := hookReplace(t, ctx, sub, link, recordingCaps(false, true))
	set := runner.CarriedSet{Roots: []string{"/home/agent/work"}}
	carried := &countedReader{}
	_, _, err := sub.ImportSandbox(ctx, recordingOnlySpec(), set, 1<<20, carried)
	judgedSendHook = nil
	if !errors.Is(err, runner.ErrRunnerOffline) || !errors.Is(err, runner.ErrMoveCreate) || carried.reads != 0 || *replaced == nil {
		t.Fatalf("import across the handoff = %v after %d carried reads, want the runner offline at the create stage", err, carried.reads)
	}
	_, _, err = sub.ImportSandbox(ctx, recordingOnlySpec(), set, 1<<20, carried)
	if !isRecordingOnlyRefusal(err) || !errors.Is(err, runner.ErrMoveCreate) || carried.reads != 0 {
		t.Fatalf("the retry = %v after %d carried reads, want the older runner's caps to refuse recording-only", err, carried.reads)
	}
	if n := (*replaced).reached(runnerwire.MethodMoveImport); n != 0 {
		t.Fatalf("the older runner received %d imports", n)
	}
}

// A recording-only run's revive Start (runner.WithRecordingOnly) is judged on the session it is sent on: across a
// handoff to a runner downgraded below the setting it is refused as offline, then on the older runner's own caps, and
// never sent. A streaming run's Start still goes to it.
func TestRecordingOnlyStartJudgedOnThePinnedSession(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	link := &Link{}
	sub := New(uuid.NewString(), link, Options{})
	ref := placement.RunnerRefPrefix(sub.RunnerID()) + "sb"
	newer := attachBound(t, ctx, sub, link, recordingCaps(true, false))
	replaced := hookReplace(t, ctx, sub, link, recordingCaps(false, false))
	only := runner.WithRecordingOnly(ctx)
	err := sub.StartSandbox(only, ref)
	judgedSendHook = nil
	if !errors.Is(err, runner.ErrRunnerOffline) || *replaced == nil {
		t.Fatalf("start across the handoff = %v (hook ran %v), want the runner offline", err, *replaced != nil)
	}
	older := *replaced
	if err := sub.StartSandbox(only, ref); !isRecordingOnlyRefusal(err) {
		t.Fatalf("the retry = %v, want the downgraded runner's caps to refuse recording-only", err)
	}
	if n := newer.reached(runnerwire.MethodStart) + older.reached(runnerwire.MethodStart); n != 0 {
		t.Fatalf("a recording-only start reached a runner %d times", n)
	}
	_ = sub.StartSandbox(ctx, ref) // this test runner answers no start; only its arrival is counted
	if n := older.reached(runnerwire.MethodStart); n != 1 {
		t.Fatalf("a streaming start reached the older runner %d times, want 1", n)
	}
}

// A recording-only run's agent Exec (runner.WithRecordingOnly, as dispatch marks it) is judged on the session it is
// sent on: a session that passed to an older runner after the create is refused, as offline across the handoff and
// then on the older runner's own caps, so it never runs wardyn-rec with the output copied to the container log. A
// streaming run's Exec still goes to it.
func TestRecordingOnlyExecJudgedOnThePinnedSession(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	link := &Link{}
	sub := New(uuid.NewString(), link, Options{})
	ref := placement.RunnerRefPrefix(sub.RunnerID()) + "sb"
	argv := []string{"/usr/local/bin/agent-run", "task"}
	newer := attachBound(t, ctx, sub, link, recordingCaps(true, false))
	replaced := hookReplace(t, ctx, sub, link, recordingCaps(false, false))
	only := runner.WithRecordingOnly(ctx)
	_, err := sub.Exec(only, ref, argv)
	judgedSendHook = nil
	if !errors.Is(err, runner.ErrRunnerOffline) || *replaced == nil {
		t.Fatalf("exec across the handoff = %v (hook ran %v), want the runner offline", err, *replaced != nil)
	}
	older := *replaced
	if _, err := sub.Exec(only, ref, argv); !isRecordingOnlyRefusal(err) {
		t.Fatalf("the retry = %v, want the older runner's caps to refuse recording-only", err)
	}
	if n := newer.reached(runnerwire.MethodExec) + older.reached(runnerwire.MethodExec); n != 0 {
		t.Fatalf("a recording-only exec reached a runner %d times", n)
	}
	_, _ = sub.Exec(ctx, ref, argv) // this test runner answers no exec; only its arrival is counted
	if n := older.reached(runnerwire.MethodExec); n != 1 {
		t.Fatalf("a streaming exec reached the older runner %d times, want 1", n)
	}
}
