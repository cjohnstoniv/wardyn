// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package docker

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/recording/termframe"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// frameCases are a recorded agent's terminal streams: closed by a recorder that confirmed its copy whole, opened framed
// by a recorder that did not (it lost output, stopped, or the container went away), and unframed, from an image whose
// recorder predates the frame, which is stored as before.
var frameCases = []struct {
	name, stream, want string
	err                error
}{
	{"closed", types.RecorderStdoutLine + "\r\ndone\r\n" + types.RecorderStdoutEndLine + "\r\n", "done\r\n", nil},
	{"unclosed", types.RecorderStdoutLine + "\r\npart", "part" + termframe.Note, termframe.ErrUnconfirmed},
	{"older recorder", "done\r\n", "done\r\n", nil},
}

// waitDrainEnd waits for out's one drain to end and returns its error.
func waitDrainEnd(t *testing.T, name string, out *drainSpyBuffer) error {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if _, ended, err := out.counts(); ended == 1 {
			return err
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s: the drain never ended", name)
		}
	}
}

// An exec-less (krun) agent's recorder is its container's main process, and that container's log is the run's output,
// as an exec's stream is: the recorder is asked to frame it, and the follow reads the frame.
func TestExecLess_ARecordedMainProcessReadsTheRecordersFrame(t *testing.T) {
	for _, tc := range frameCases {
		f := newFakeDocker()
		f.info = infoWithRuntimes("krun")
		f.images["busybox:latest"] = true
		d := newWithClient(f, Config{ProxyImage: "wardyn-proxy:dev", Record: true})
		out := &drainSpyBuffer{}
		spec := testSpec()
		spec.ConfinementClass = types.CC3
		spec.ExecOutput = out
		sb, err := d.CreateSandbox(context.Background(), spec)
		if err != nil {
			t.Fatalf("%s: CreateSandbox: %v", tc.name, err)
		}
		f.mu.Lock()
		f.logs = map[string][]byte{sb.Ref: []byte(tc.stream)}
		f.mu.Unlock()
		if _, err := d.Exec(context.Background(), sb.Ref, []string{"agent-run", "task"}); err != nil {
			t.Fatalf("%s: Exec (main process): %v", tc.name, err)
		}
		f.mu.Lock()
		env := f.containers[sb.Ref].cfg.Env
		f.mu.Unlock()
		if !slices.Contains(env, types.RecorderTerminalEnv+"=1") {
			t.Errorf("%s: main-process env = %v, want the frame asked for", tc.name, env)
		}
		if endErr := waitDrainEnd(t, tc.name, out); !errors.Is(endErr, tc.err) || (tc.err == nil) != (endErr == nil) {
			t.Errorf("%s: the drain ended with %v, want %v", tc.name, endErr, tc.err)
		}
		out.waitFor(t, tc.want)
	}
}

// An unrecorded exec-less agent is neither asked to frame nor read as framed: its log is the agent's own.
func TestExecLess_AnUnrecordedMainProcessIsNotFramed(t *testing.T) {
	f := newFakeDocker()
	f.info = infoWithRuntimes("krun")
	f.images["busybox:latest"] = true
	d := newTestDriver(f)
	out := &drainSpyBuffer{}
	spec := testSpec()
	spec.ConfinementClass = types.CC3
	spec.ExecOutput = out
	sb, err := d.CreateSandbox(context.Background(), spec)
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	stream := types.RecorderStdoutLine + "\r\nthe agent's own words\r\n"
	f.mu.Lock()
	f.logs = map[string][]byte{sb.Ref: []byte(stream)}
	f.mu.Unlock()
	if _, err := d.Exec(context.Background(), sb.Ref, []string{"agent-run", "task"}); err != nil {
		t.Fatalf("Exec (main process): %v", err)
	}
	f.mu.Lock()
	env := f.containers[sb.Ref].cfg.Env
	f.mu.Unlock()
	if slices.Contains(env, types.RecorderTerminalEnv+"=1") {
		t.Errorf("main-process env = %v, want no frame asked for", env)
	}
	if endErr := waitDrainEnd(t, "unrecorded", out); endErr != nil {
		t.Errorf("the drain ended with %v, want a clean EOF", endErr)
	}
	out.waitFor(t, stream)
}

// A restarted driver reads the frame of a log whose container asked for it, so recovered output is judged as the
// followed output was; a container an older runner created asked for none, and its log is read as it is.
func TestRecoverOutput_ReadsTheFrameTheContainerAskedFor(t *testing.T) {
	for _, tc := range frameCases {
		f := newFakeDocker()
		f.info = infoWithRuntimes("krun")
		f.images["busybox:latest"] = true
		d := newWithClient(f, Config{ProxyImage: "wardyn-proxy:dev", Record: true})
		spec := testSpec()
		spec.ConfinementClass = types.CC3
		sb, err := d.CreateSandbox(context.Background(), spec)
		if err != nil {
			t.Fatalf("%s: CreateSandbox: %v", tc.name, err)
		}
		if _, err := d.Exec(context.Background(), sb.Ref, []string{"agent-run", "task"}); err != nil {
			t.Fatalf("%s: Exec (main process): %v", tc.name, err)
		}
		f.mu.Lock()
		f.logs = map[string][]byte{sb.Ref: []byte(tc.stream)}
		f.mu.Unlock()
		out := &bytes.Buffer{}
		err = newTestDriver(f).RecoverOutput(context.Background(), sb.Ref, out)
		if !errors.Is(err, tc.err) || (tc.err == nil) != (err == nil) || out.String() != tc.want {
			t.Errorf("%s: recovered %q, %v; want %q, %v", tc.name, out.String(), err, tc.want, tc.err)
		}

		// The same log in a container that never asked: an older runner created it.
		f.mu.Lock()
		f.containers[sb.Ref].cfg.Env = slices.DeleteFunc(slices.Clone(f.containers[sb.Ref].cfg.Env),
			func(e string) bool { return e == types.RecorderTerminalEnv+"=1" })
		f.mu.Unlock()
		out = &bytes.Buffer{}
		if err := newTestDriver(f).RecoverOutput(context.Background(), sb.Ref, out); err != nil || out.String() != tc.stream {
			t.Errorf("%s, older runner: recovered %q, %v; want the log as it is", tc.name, out.String(), err)
		}
	}
}
