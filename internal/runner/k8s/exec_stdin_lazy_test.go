// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/google/uuid"
	"k8s.io/client-go/tools/remotecommand"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// lazyExec records the stream options it ran with; with echo it copies its stdin to stdout first, then it writes out.
type lazyExec struct {
	ran  chan remotecommand.StreamOptions
	echo bool
	out  string
}

func newLazyExec(echo bool, out string) *lazyExec {
	return &lazyExec{ran: make(chan remotecommand.StreamOptions, 1), echo: echo, out: out}
}

func (e *lazyExec) StreamWithContext(_ context.Context, opts remotecommand.StreamOptions) error {
	e.ran <- opts
	if e.echo && opts.Stdin != nil {
		if _, err := io.Copy(opts.Stdout, opts.Stdin); err != nil {
			return err
		}
	}
	if e.out == "" {
		return nil // an empty pipe write would wait for a reader
	}
	_, err := io.WriteString(opts.Stdout, e.out)
	return err
}

func (e *lazyExec) Stream(opts remotecommand.StreamOptions) error {
	return e.StreamWithContext(context.Background(), opts)
}

const lazyOut = "uid=1000\nbody=x\nbytes=1\n"

// lazyRig is an ExecStream whose stdin and bare executors are told apart.
func lazyRig(t *testing.T) (sess *runner.ExecSession, piped, bare *lazyExec) {
	t.Helper()
	d, cs := newTestDriver(t, Config{})
	ref := createAgentPodFixture(t, cs, uuid.New(), "wardyn/conformance-agent:local", nil)
	piped, bare = newLazyExec(true, lazyOut), newLazyExec(true, lazyOut)
	d.execFactory = func(_, _ string, _ []string, stdin, _ bool) (remotecommand.Executor, error) {
		if stdin {
			return piped, nil
		}
		return bare, nil
	}
	sess, err := d.ExecStream(context.Background(), ref, runner.ExecSpec{Argv: []string{"sh", "-c", "probe"}})
	if err != nil {
		t.Fatalf("ExecStream: %v", err)
	}
	t.Cleanup(func() { _ = sess.Close() })
	go func() { _, _ = io.Copy(io.Discard, sess.Stderr) }()
	return sess, piped, bare
}

// A caller that closes stdin before writing sends no input, so the exec runs with no stdin at all and no stdin close
// ever reaches the substrate (under Kata, one would end the output after its first read), and every line arrives.
func TestExecStream_StdinClosedFirstRunsWithNoStdin(t *testing.T) {
	sess, piped, bare := lazyRig(t)
	if err := sess.Stdin.Close(); err != nil {
		t.Fatalf("Stdin.Close: %v", err)
	}
	out, err := io.ReadAll(sess.Stdout)
	if err != nil || string(out) != lazyOut {
		t.Fatalf("stdout = %q, %v; want every line, %q", out, err, lazyOut)
	}
	select {
	case opts := <-bare.ran:
		if opts.Stdin != nil {
			t.Error("the exec ran with a stdin, though the caller closed it before writing")
		}
	default:
		t.Fatal("the exec without a stdin never ran")
	}
	if len(piped.ran) != 0 {
		t.Error("the exec with a stdin ran too")
	}
	if code, err := sess.Wait(); code != 0 || err != nil {
		t.Errorf("Wait = %d, %v; want 0, nil", code, err)
	}
	if _, err := sess.Stdin.Write([]byte("late")); err == nil {
		t.Error("a write after the close succeeded")
	}
}

// A caller that writes gets the exec with a stdin, and its input reaches the process before the close does.
func TestExecStream_StdinWrittenRunsWithStdin(t *testing.T) {
	sess, piped, bare := lazyRig(t)
	if _, err := sess.Stdin.Write([]byte("in\n")); err != nil {
		t.Fatalf("Stdin.Write: %v", err)
	}
	if err := sess.Stdin.Close(); err != nil {
		t.Fatalf("Stdin.Close: %v", err)
	}
	out, err := io.ReadAll(sess.Stdout)
	if err != nil || string(out) != "in\n"+lazyOut {
		t.Fatalf("stdout = %q, %v; want the input echoed, then the lines", out, err)
	}
	if len(bare.ran) != 0 {
		t.Error("the exec without a stdin ran")
	}
	if opts := <-piped.ran; opts.Stdin == nil {
		t.Error("the exec with a stdin ran without one")
	}
}

// A caller that only reads still gets its output: the stream starts with a stdin once the wait has passed.
func TestLazyStdinStream_ReaderAloneStartsWithStdin(t *testing.T) {
	piped, bare := newLazyExec(false, lazyOut), newLazyExec(false, lazyOut)
	s := newLazyStdinStream(context.Background(), piped, bare, 10*time.Millisecond)
	defer func() { _ = s.close() }()
	go func() { _, _ = io.Copy(io.Discard, s.stderrR) }()
	out, err := io.ReadAll(s.stdoutR)
	if err != nil || string(out) != lazyOut {
		t.Fatalf("stdout = %q, %v; want %q", out, err, lazyOut)
	}
	if len(bare.ran) != 0 || len(piped.ran) != 1 {
		t.Errorf("ran: with a stdin %d, without %d; want 1 and 0", len(piped.ran), len(bare.ran))
	}
}

// Wait on a stream not started yet starts it with a stdin; Close on one makes no exec at all.
func TestLazyStdinStream_WaitStartsAndCloseCancels(t *testing.T) {
	piped, bare := newLazyExec(false, ""), newLazyExec(false, "")
	s := newLazyStdinStream(context.Background(), piped, bare, time.Hour)
	if _, err := s.wait(); err != nil || len(piped.ran) != 1 {
		t.Fatalf("wait = %v with %d execs with a stdin; want nil and 1", err, len(piped.ran))
	}
	piped, bare = newLazyExec(false, ""), newLazyExec(false, "")
	s = newLazyStdinStream(context.Background(), piped, bare, time.Hour)
	_ = s.close()
	if _, err := s.wait(); !errors.Is(err, context.Canceled) {
		t.Errorf("wait after a close before the start = %v, want context.Canceled", err)
	}
	if len(piped.ran)+len(bare.ran) != 0 {
		t.Error("a stream closed before it started made an exec")
	}
}
