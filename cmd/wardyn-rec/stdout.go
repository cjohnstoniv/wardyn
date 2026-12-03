// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/recording"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// stdoutPoll is how long the copy waits at the end of the cast before reading it again. A var so tests can shorten it.
var stdoutPoll = 200 * time.Millisecond

// takeStdoutAsk reports whether the launcher asked for the recorded output on stdout (types.RecorderStdoutEnv), and
// removes the request from this process's environment: the agent and any wardyn-rec it starts must not inherit it.
func takeStdoutAsk() bool {
	asked := os.Getenv(types.RecorderStdoutEnv) == "1"
	_ = os.Unsetenv(types.RecorderStdoutEnv)
	return asked
}

// startStdoutCopy writes types.RecorderStdoutLine to w, then copies cast's output payloads to w as asciinema appends
// them, with the decoder the control plane runs on the uploaded cast (recording.CopyOutput), so the two read alike.
// finish, called once asciinema has exited, copies what is left and returns.
func startStdoutCopy(cast string, w io.Writer) (finish func()) {
	_, _ = fmt.Fprintln(w, types.RecorderStdoutLine)
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		f := &castFollower{path: cast, stop: stop}
		defer f.close()
		if err := recording.CopyOutput(context.Background(), w, f); err != nil {
			fmt.Fprintln(os.Stderr, "wardyn-rec: copying the recorded output to stdout stopped:", err)
		}
	}()
	return func() { close(stop); <-done }
}

// castFollower reads a file that is still being written: at its end it waits stdoutPoll and reads again, until stop is
// closed; it then reads on to the end once more and reports io.EOF. A file not created yet reads as empty.
type castFollower struct {
	path    string
	stop    <-chan struct{}
	f       *os.File
	stopped bool
}

func (c *castFollower) Read(p []byte) (int, error) {
	for {
		if c.f == nil {
			f, err := os.Open(c.path)
			if err == nil {
				c.f = f
				continue
			}
			if !errors.Is(err, os.ErrNotExist) {
				return 0, err
			}
		} else if n, err := c.f.Read(p); n > 0 || !errors.Is(err, io.EOF) {
			return n, err
		}
		if c.stopped {
			return 0, io.EOF
		}
		select {
		case <-c.stop:
			c.stopped = true
		case <-time.After(stdoutPoll):
		}
	}
}

func (c *castFollower) close() {
	if c.f != nil {
		_ = c.f.Close()
	}
}
