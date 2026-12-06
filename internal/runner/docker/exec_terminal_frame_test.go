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

// A recorded exec asks its recorder to frame the terminal copy and reads the frame: a copy that ends with the closing
// line is stored without the lines and ends the drain cleanly; one that opened framed and did not close (the recorder
// lost output, stopped, or the container went away) ends the drain in termframe.ErrUnconfirmed, with the note at the
// end of the output, so the run's output is stored incomplete. A recorder that frames nothing is passed as it is.
func TestExec_ARecordedExecReadsTheRecordersFrame(t *testing.T) {
	open, closing := types.RecorderStdoutLine+"\r\n", types.RecorderStdoutEndLine+"\r\n"
	for _, tc := range []struct {
		name, stream, want string
		err                error
	}{
		{"closed", open + "done\r\n" + closing, "done\r\n", nil},
		{"unclosed", open + "part", "part" + termframe.Note, termframe.ErrUnconfirmed},
		{"unframed", "done\r\n", "done\r\n", nil},
	} {
		f := newFakeDocker()
		f.images["busybox:latest"] = true
		f.execAttachConn = &bufConn{r: bytes.NewReader([]byte(tc.stream))}
		d := newWithClient(f, Config{ProxyImage: "wardyn-proxy:dev", Record: true})
		out := &drainSpyBuffer{}
		spec := testSpec()
		spec.ExecOutput = out
		sb, err := d.CreateSandbox(context.Background(), spec)
		if err != nil {
			t.Fatalf("%s: CreateSandbox: %v", tc.name, err)
		}
		if _, err := d.Exec(context.Background(), sb.Ref, []string{"agent-run", "task"}); err != nil {
			t.Fatalf("%s: Exec: %v", tc.name, err)
		}
		if env := f.lastExecOpts.Env; !slices.Contains(env, types.RecorderTerminalEnv+"=1") {
			t.Errorf("%s: exec env = %v, want the frame asked for", tc.name, env)
		}
		var endErr error
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			_, ended, err := out.counts()
			if ended == 1 {
				endErr = err
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("%s: the drain never ended", tc.name)
			}
		}
		if !errors.Is(endErr, tc.err) || (tc.err == nil) != (endErr == nil) {
			t.Errorf("%s: the drain ended with %v, want %v", tc.name, endErr, tc.err)
		}
		out.waitFor(t, tc.want)
	}
}

// An unrecorded exec is neither asked to frame nor read as framed: its stream is the agent's own.
func TestExec_AnUnrecordedExecIsNotFramed(t *testing.T) {
	f := newFakeDocker()
	f.images["busybox:latest"] = true
	stream := types.RecorderStdoutLine + "\r\nthe agent's own words\r\n"
	f.execAttachConn = &bufConn{r: bytes.NewReader([]byte(stream))}
	d := newTestDriver(f)
	out := &drainSpyBuffer{}
	spec := testSpec()
	spec.ExecOutput = out
	sb, err := d.CreateSandbox(context.Background(), spec)
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	if _, err := d.Exec(context.Background(), sb.Ref, []string{"agent-run", "task"}); err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if env := f.lastExecOpts.Env; len(env) != 0 {
		t.Errorf("exec env = %v, want none", env)
	}
	out.waitFor(t, stream)
}
