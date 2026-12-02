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

// firstOutputWithin fails t unless sess's first stdout bytes arrive within d, with stdin never touched.
func firstOutputWithin(t *testing.T, sess *runner.ExecSession, d time.Duration) {
	t.Helper()
	got := make(chan error, 1)
	go func() { _, err := io.ReadFull(sess.Stdout, make([]byte, 2)); got <- err }()
	select {
	case err := <-got:
		if err != nil {
			t.Fatalf("first output: %v", err)
		}
	case <-time.After(d):
		t.Fatalf("no output within %s of ExecStream with stdin untouched: the exec did not start at once", d)
	}
}

// An exec whose caller sends no input starts at once and has no stdin: the executor is built without one and its
// stream carries none, so no stdin close can reach the node (under Kata, one ends the output). The session's Stdin is
// still there: Close is harmless and a Write fails.
func TestExecStream_NoStdinStartsAtOnceWithoutStdin(t *testing.T) {
	d, cs := newTestDriver(t, Config{})
	ref := createAgentPodFixture(t, cs, uuid.New(), "wardyn/conformance-agent:local", nil)
	fe := newFakeExecutor()
	d.execFactory = fe.execFactory
	sess, err := d.ExecStream(context.Background(), ref, runner.ExecSpec{Argv: []string{"sh", "-c", "probe"}, NoStdin: true})
	if err != nil {
		t.Fatalf("ExecStream: %v", err)
	}
	defer func() { _ = sess.Close() }()
	go func() { _, _ = io.Copy(io.Discard, sess.Stderr) }()
	firstOutputWithin(t, sess, 250*time.Millisecond)
	if fe.stdinArg {
		t.Error("the executor was built with a stdin")
	}
	if _, stdin, _, _ := fe.snapshot(); stdin {
		t.Error("the stream ran with a stdin")
	}
	if _, err := sess.Stdin.Write([]byte("x")); !errors.Is(err, io.ErrClosedPipe) {
		t.Errorf("Stdin.Write = %v, want io.ErrClosedPipe", err)
	}
	if err := sess.Stdin.Close(); err != nil {
		t.Errorf("Stdin.Close = %v, want nil", err)
	}
}

// Every other non-TTY exec keeps its stdin and also starts at once.
func TestExecStream_DefaultStartsAtOnceWithStdin(t *testing.T) {
	d, cs := newTestDriver(t, Config{})
	ref := createAgentPodFixture(t, cs, uuid.New(), "wardyn/conformance-agent:local", nil)
	fe := newFakeExecutor()
	d.execFactory = fe.execFactory
	sess, err := d.ExecStream(context.Background(), ref, runner.ExecSpec{Argv: []string{"cat"}})
	if err != nil {
		t.Fatalf("ExecStream: %v", err)
	}
	defer func() { _ = sess.Close() }()
	go func() { _, _ = io.Copy(io.Discard, sess.Stderr) }()
	firstOutputWithin(t, sess, 250*time.Millisecond)
	if !fe.stdinArg {
		t.Error("the executor was built without a stdin")
	}
	if _, stdin, _, _ := fe.snapshot(); !stdin {
		t.Error("the stream ran without a stdin")
	}
}

// delayedExec writes to stdout and stderr only after a pause, in two bursts, then ends.
type delayedExec struct{}

func (delayedExec) StreamWithContext(_ context.Context, opts remotecommand.StreamOptions) error {
	for _, burst := range []string{"1", "2"} {
		time.Sleep(50 * time.Millisecond)
		if _, err := io.WriteString(opts.Stdout, "out"+burst+"\n"); err != nil {
			return err
		}
		if _, err := io.WriteString(opts.Stderr, "err"+burst+"\n"); err != nil {
			return err
		}
	}
	return nil
}

func (e delayedExec) Stream(opts remotecommand.StreamOptions) error {
	return e.StreamWithContext(context.Background(), opts)
}

// A no-input exec whose output comes late, on both streams, keeps all of it while a waiter that started first waits
// on its own: Wait ends only after the exec, and neither stream is cut.
func TestExecStream_NoStdinDelayedOutputWithAnIndependentWaiter(t *testing.T) {
	d, cs := newTestDriver(t, Config{})
	ref := createAgentPodFixture(t, cs, uuid.New(), "wardyn/conformance-agent:local", nil)
	d.execFactory = func(string, string, []string, bool, bool) (remotecommand.Executor, error) { return delayedExec{}, nil }
	sess, err := d.ExecStream(context.Background(), ref, runner.ExecSpec{Argv: []string{"sh", "-c", "probe"}, NoStdin: true})
	if err != nil {
		t.Fatalf("ExecStream: %v", err)
	}
	defer func() { _ = sess.Close() }()
	type waited struct {
		code int
		err  error
	}
	wait := make(chan waited, 1)
	go func() { code, err := sess.Wait(); wait <- waited{code, err} }()
	errOut := make(chan string, 1)
	go func() { b, _ := io.ReadAll(sess.Stderr); errOut <- string(b) }()
	out, err := io.ReadAll(sess.Stdout)
	if err != nil || string(out) != "out1\nout2\n" {
		t.Errorf("stdout = %q, %v; want both bursts", out, err)
	}
	if got := <-errOut; got != "err1\nerr2\n" {
		t.Errorf("stderr = %q, want both bursts", got)
	}
	select {
	case w := <-wait:
		if w.code != 0 || w.err != nil {
			t.Errorf("Wait = %d, %v; want 0, nil", w.code, w.err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the independent Wait never returned")
	}
}
