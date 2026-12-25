// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"sync/atomic"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/recording"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// stdoutPoll is how long the copy waits at the end of the cast before reading it again. A var so tests can shorten it.
var stdoutPoll = 200 * time.Millisecond

// stdoutMarkerWait is how long the recorder waits for the marker line to be taken before it starts the agent's recording:
// a stdout nobody reads must not hold the recorder back. stdoutJoinWait is how long finish waits for the copy to end
// before the recorder goes on to upload and exit; the end line is then not written, so the output reads incomplete.
// Vars so tests can shorten them.
var (
	stdoutMarkerWait = 2 * time.Second
	stdoutJoinWait   = 10 * time.Second
)

// takeStdoutAsk reports whether the launcher asked for the recorded output on stdout (types.RecorderStdoutEnv), and
// removes the request from this process's environment: the agent and any wardyn-rec it starts must not inherit it.
func takeStdoutAsk() bool {
	asked := os.Getenv(types.RecorderStdoutEnv) == "1"
	_ = os.Unsetenv(types.RecorderStdoutEnv)
	return asked
}

// takeSealAsk is the seal of the stdout copy, a space and a random word, when the launcher asked for one
// (types.RecorderSealEnv), else "". It removes the request from this process's environment, as takeStdoutAsk does.
func takeSealAsk() string {
	asked := os.Getenv(types.RecorderSealEnv) == "1"
	_ = os.Unsetenv(types.RecorderSealEnv)
	if !asked {
		return ""
	}
	return " " + rand.Text()
}

// takeTerminalAsk reports whether the launcher asked for the terminal copy to be framed (types.RecorderTerminalEnv), and
// removes the request from this process's environment, as takeStdoutAsk does.
func takeTerminalAsk() bool {
	asked := os.Getenv(types.RecorderTerminalEnv) == "1"
	_ = os.Unsetenv(types.RecorderTerminalEnv)
	return asked
}

// writeMarkerLine writes line to stdout, from a goroutine waited for at most stdoutMarkerWait, and reports whether it
// was written in that time: a terminal that does not take it holds the recorder no longer. One written later, after the
// wait, can only make a framed stream read as incomplete.
func writeMarkerLine(line string) bool {
	done := make(chan error, 1)
	go func() {
		_, err := fmt.Fprintln(os.Stdout, line)
		done <- err
	}()
	select {
	case err := <-done:
		return err == nil
	case <-time.After(stdoutMarkerWait):
		return false
	}
}

// startStdoutCopy writes types.RecorderStdoutLine to w, then copies cast's output payloads to w as asciinema appends
// them, with the decoder the control plane runs on the uploaded cast (recording.CopyOutput), so the two read alike, and
// last types.RecorderStdoutEndLine when the whole cast was copied. Every write to w is made by the copy's own goroutine, so
// a w that blocks stalls neither this call (past stdoutMarkerWait) nor finish (past stdoutJoinWait): the end line is then
// missing, which a reader takes as incomplete. A cast that does not decode ends the copy without the end line too.
// Both marker lines end with seal (takeSealAsk). finish, called once asciinema has exited, copies what is left and returns.
func startStdoutCopy(cast string, w io.Writer, seal string) (finish func()) {
	return startFollowCopy(cast, w, seal, nil, func(w io.Writer, r io.Reader) error {
		return recording.CopyOutput(context.Background(), w, r)
	})
}

// startLogCopy is startStdoutCopy for the plain log written when asciinema is absent: the log's bytes are copied to w
// as they are, with the same marker lines and the same bounds, so a w that blocks holds back neither the agent's
// recording to the log nor its delivery. finish, called once the agent has exited, copies what is left and returns.
// A cut set before finish is called says the log lacks output (recordToLog gave up on a process that held the agent's
// output open): the closing line is then not written, so the output reads incomplete.
func startLogCopy(log string, w io.Writer, seal string, cut *atomic.Bool) (finish func()) {
	return startFollowCopy(log, w, seal, cut, func(w io.Writer, r io.Reader) error {
		_, err := io.Copy(w, r)
		return err
	})
}

// startFollowCopy runs the copy startStdoutCopy and startLogCopy describe, with copyOut moving path's content to w. A
// non-nil cut that is set when the copy has read to the end of path withholds the closing line. The caller's waits say
// on stderr when they give up, best effort (warnBestEffort): a stderr backed up with the stdout cannot hold the caller.
func startFollowCopy(path string, w io.Writer, seal string, cut *atomic.Bool, copyOut func(io.Writer, io.Reader) error) (finish func()) {
	stop, done, marked := make(chan struct{}), make(chan struct{}), make(chan struct{})
	poll := stdoutPoll // read here, not in the copy's goroutine, which can outlive a test that set it
	go func() {
		defer close(done)
		_, err := fmt.Fprintln(w, types.RecorderStdoutLine+seal)
		close(marked)
		if err != nil {
			fmt.Fprintln(os.Stderr, "wardyn-rec: writing the recorded output's first line to stdout failed:", err)
			return
		}
		f := &castFollower{path: path, stop: stop, poll: poll}
		defer f.close()
		if err := copyOut(w, f); err != nil {
			fmt.Fprintln(os.Stderr, "wardyn-rec: copying the recorded output to stdout stopped:", err)
			return
		}
		if cut != nil && cut.Load() {
			return
		}
		if _, err := fmt.Fprintln(w, types.RecorderStdoutEndLine+seal); err != nil {
			fmt.Fprintln(os.Stderr, "wardyn-rec: writing the recorded output's last line to stdout failed:", err)
		}
	}()
	select {
	case <-marked:
	case <-time.After(stdoutMarkerWait):
		warnBestEffort("wardyn-rec: stdout did not take the recorded output's first line; going on without waiting")
	}
	return func() {
		close(stop)
		select {
		case <-done:
		case <-time.After(stdoutJoinWait):
			warnBestEffort("wardyn-rec: stdout did not take the rest of the recorded output; its copy is incomplete")
		}
	}
}

// castFollower reads a file that is still being written: at its end it waits poll and reads again, until stop is
// closed; it then reads on to the end once more and reports io.EOF. A file not created yet reads as empty.
type castFollower struct {
	path    string
	stop    <-chan struct{}
	poll    time.Duration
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
		case <-time.After(c.poll):
		}
	}
}

func (c *castFollower) close() {
	if c.f != nil {
		_ = c.f.Close()
	}
}
