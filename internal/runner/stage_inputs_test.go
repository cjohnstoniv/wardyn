// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

type stageStreamer struct {
	start func(ctx context.Context) (*ExecSession, error)
	spec  *ExecSpec
}

func (s stageStreamer) ExecStream(ctx context.Context, _ string, spec ExecSpec) (*ExecSession, error) {
	if s.spec != nil {
		*s.spec = spec
	}
	return s.start(ctx)
}

type nopWC struct{ io.Writer }

func (nopWC) Close() error { return nil }

// Both streams are drained into nowhere, concurrently (each holds far more than a pipe takes), and the answer is
// the exit code alone: the marker both streams carry is in no returned value.
func TestStageViaExecStream_DiscardsBothStreams(t *testing.T) {
	const marker = "STAGE-MARKER-4b1d"
	big := strings.Repeat(marker+"\n", 200000)
	for _, code := range []int{0, 15} {
		outR, outW := io.Pipe()
		errR, errW := io.Pipe()
		r := stageStreamer{start: func(context.Context) (*ExecSession, error) {
			go func() { _, _ = io.WriteString(outW, big); _ = outW.Close() }()
			go func() { _, _ = io.WriteString(errW, big); _ = errW.Close() }()
			return &ExecSession{Stdin: nopWC{&bytes.Buffer{}}, Stdout: outR, Stderr: errR,
				Wait: func() (int, error) { return code, nil }, Close: func() error { return nil }}, nil
		}}
		done := make(chan struct{})
		var got int
		var err error
		go func() { got, err = StageViaExecStream(context.Background(), r, "ref", uuid.New(), 1); close(done) }()
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			t.Fatal("a full pipe stalled the staging")
		}
		if err != nil || got != code {
			t.Errorf("code %d: answered %d, %v", code, got, err)
		}
		if strings.Contains(fmt.Sprint(got, err), marker) {
			t.Error("the marker was returned")
		}
	}
}

func TestStageViaExecStream_ErrorClasses(t *testing.T) {
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	for name, tc := range map[string]struct {
		ctx   context.Context
		start error
		wait  error
		want  string
	}{
		"timeout":           {cancelled, errors.New("boom"), nil, "timeout"},
		"gone":              {context.Background(), fmt.Errorf("%w: SECRET-RUNTIME-TEXT", ErrSandboxGone), nil, "sandbox_gone"},
		"unsupported":       {context.Background(), ErrExecStreamUnsupported, nil, "exec_unsupported"},
		"other at start":    {context.Background(), errors.New("SECRET-RUNTIME-TEXT"), nil, "exec_failed"},
		"other at the wait": {context.Background(), nil, errors.New("SECRET-RUNTIME-TEXT"), "exec_failed"},
	} {
		t.Run(name, func(t *testing.T) {
			r := stageStreamer{start: func(context.Context) (*ExecSession, error) {
				if tc.start != nil {
					return nil, tc.start
				}
				return &ExecSession{Stdout: strings.NewReader(""), Stderr: strings.NewReader(""),
					Wait: func() (int, error) { return -1, tc.wait }, Close: func() error { return nil }}, nil
			}}
			_, err := StageViaExecStream(tc.ctx, r, "ref", uuid.New(), 1)
			var se *StageError
			if !errors.As(err, &se) || se.Class != tc.want {
				t.Fatalf("err = %v, want class %s", err, tc.want)
			}
			if strings.Contains(err.Error(), "SECRET-RUNTIME-TEXT") {
				t.Errorf("the runtime's text reached the error: %q", err)
			}
		})
	}
}

// The exec is the one built-in staging command, confined to the run's own folder, and the exit code is passed through.
func TestStageViaExecStream_SetsAgentDirAndDrains(t *testing.T) {
	runID := uuid.New()
	var got ExecSpec
	r := stageStreamer{spec: &got, start: func(context.Context) (*ExecSession, error) {
		return &ExecSession{Stdout: strings.NewReader("out"), Stderr: strings.NewReader("err"),
			Wait: func() (int, error) { return 13, nil }, Close: func() error { return nil }}, nil
	}}
	code, err := StageViaExecStream(context.Background(), r, "ref", runID, 3)
	if err != nil || code != 13 {
		t.Fatalf("answered %d, %v; want 13, nil", code, err)
	}
	if want := StageInputsArgv(runID, 3); !slices.Equal(got.Argv, want) {
		t.Errorf("argv = %q, want %q", got.Argv, want)
	}
	if want := "/run/wardyn-inputs/" + runID.String(); got.AgentDir != want {
		t.Errorf("AgentDir = %q, want %q", got.AgentDir, want)
	}
	if got.Argv[4] != runID.String() || got.Argv[5] != "3" {
		t.Errorf("argv carries run %q and count %q", got.Argv[4], got.Argv[5])
	}
}
