// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// asciinema writes its own diagnostics to stderr. With wardyn-rec's stderr a pipe nobody reads and already full, a
// child handed that stderr directly blocks on its first write and the recorder waits on it for ever: the run still
// ends with the agent's exit status, and with no wait on stderr.
func TestRunAsciinema_FullStderrDoesNotHoldTheRecorder(t *testing.T) {
	prevGrace := asciinemaStderrGrace
	asciinemaStderrGrace = 50 * time.Millisecond
	t.Cleanup(func() { asciinemaStderrGrace = prevGrace })

	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	prevStderr := os.Stderr
	os.Stderr = pw
	t.Cleanup(func() { os.Stderr = prevStderr; _ = pr.Close(); _ = pw.Close() })
	chunk := make([]byte, 4096)
	for {
		_ = pw.SetWriteDeadline(time.Now().Add(50 * time.Millisecond))
		if _, err := pw.Write(chunk); err != nil {
			break // the pipe is full
		}
	}
	_ = pw.SetWriteDeadline(time.Time{})

	dir := t.TempDir()
	stub := filepath.Join(dir, "asciinema")
	// rec -q -c <cmd> <cast>: write far more than a pipe holds to stderr, record the agent's status, exit 0.
	script := "#!/bin/sh\nhead -c 524288 /dev/zero | tr '\\0' x >&2\nprintf 3 > \"${5%.cast}.exit\"\n"
	if err := os.WriteFile(stub, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	type result struct {
		code int
		err  error
	}
	res := make(chan result, 1)
	go func() {
		code, err := runAsciinema(stub, filepath.Join(dir, "run.cast"), []string{"true"}, nil)
		res <- result{code, err}
	}()
	select {
	case r := <-res:
		if r.err != nil || r.code != 3 {
			t.Fatalf("runAsciinema = %d, %v; want the agent's status 3", r.code, r.err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("runAsciinema is held by a child blocked on a full stderr")
	}
}
