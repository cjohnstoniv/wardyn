// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"io"
	"os"
	"strings"
	"testing"
)

// TestRunToken_NeverPrintedInUsage is the wardyn-rec half of the fix. `-run-token`
// took its default from os.Getenv("WARDYN_RUN_TOKEN"); flag captures whatever
// default it is handed as Flag.DefValue, and the FlagSet's usage block —
// printed on -help and on ANY parse error — renders a non-empty string default
// as `(default "…")`, putting the live run token into whatever collects this
// sidecar's stderr. The flag still reads the env; only the printed DEFAULT
// changed.
func TestRunToken_NeverPrintedInUsage(t *testing.T) {
	const secret = "wrt_SUPER_SECRET_RUN_TOKEN_9f3a"
	t.Setenv("WARDYN_RUN_TOKEN", secret)

	for _, args := range [][]string{{"-help"}, {"-nosuchflag"}} {
		stderr := captureStderr(t, func() {
			if err := run(args); err == nil {
				t.Errorf("run(%v) = nil, want a flag error", args)
			}
		})
		if strings.Contains(stderr, secret) {
			t.Errorf("run(%v) printed the run token to stderr:\n%s", args, stderr)
		}
		// The usage is still said in full on a stderr that takes it.
		if !strings.Contains(stderr, "Usage of wardyn-rec") || !strings.Contains(stderr, "-run-token") {
			t.Errorf("run(%v) said no usage on stderr:\n%s", args, stderr)
		}
	}
}

// captureStderr runs fn with os.Stderr redirected and returns what it wrote.
// run() says the FlagSet's usage block on os.Stderr best effort, resolved at
// write time, so swapping it here captures the usage block.
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	return captureFile(t, &os.Stderr, fn)
}

// captureFile runs fn with *f (os.Stdout or os.Stderr) redirected to a pipe and returns what it wrote.
func captureFile(t *testing.T, f **os.File, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("pipe: %v", err)
	}
	saved := *f
	*f = w
	done := make(chan string, 1)
	go func() {
		var buf bytes.Buffer
		_, _ = io.Copy(&buf, r)
		done <- buf.String()
	}()
	fn()
	*f = saved
	_ = w.Close()
	out := <-done
	_ = r.Close()
	return out
}
