// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// stubAsciinemaCopy is a stand-in for asciinema that writes a valid cast and something on its own stdout. Its second
// half waits for the file named by RELEASE, so a test can look at the copy while the recorder is still running.
const stubAsciinemaCopy = `#!/bin/sh
# rec -q -c <cmd> <cast>
cast=$5
printf '%s\n' '{"version": 2, "width": 80, "height": 24}' '[0.1, "o", "first\r\n"]' > "$cast"
if [ -n "$RELEASE" ]; then while [ ! -e "$RELEASE" ]; do sleep 0.05; done; fi
printf '%s\n' '[0.2, "i", "typed"]' '[0.3, "o", "second\r\n"]' >> "$cast"
echo "the stub's own stdout"
`

const (
	castHeader = `{"version": 2, "width": 80, "height": 24}` + "\n"
	marker     = types.RecorderStdoutLine + "\n"
	endMarker  = types.RecorderStdoutEndLine + "\n"
)

// lockedBuffer is a bytes.Buffer that the copy goroutine and the test can use at once.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func waitFor(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func shortPoll(t *testing.T) {
	t.Helper()
	old := stdoutPoll
	stdoutPoll = 10 * time.Millisecond
	t.Cleanup(func() { stdoutPoll = old })
}

func appendFile(t *testing.T, path, s string) {
	t.Helper()
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(s); err != nil {
		t.Fatal(err)
	}
}

func TestStdoutCopy_FollowsTheCastLive(t *testing.T) {
	shortPoll(t)
	cast := filepath.Join(t.TempDir(), "run.cast")
	var out lockedBuffer
	finish := startStdoutCopy(cast, &out, "") // the cast does not exist yet
	appendFile(t, cast, castHeader+`[0.1, "o", "first\r\n"]`+"\n")
	waitFor(t, "the first event", func() bool { return out.String() == marker+"first\r\n" })
	appendFile(t, cast, `[0.2, "i", "typed"]`+"\n"+`[0.3, "o", "second\r\n"]`+"\n")
	finish()
	if got, want := out.String(), marker+"first\r\nsecond\r\n"+endMarker; got != want {
		t.Fatalf("copy = %q, want %q", got, want)
	}
}

func TestStdoutCopy_ReadsToTheEndAfterStop(t *testing.T) {
	shortPoll(t)
	cast := filepath.Join(t.TempDir(), "run.cast")
	appendFile(t, cast, castHeader+`[0.1, "o", "a"]`+"\n"+`[0.2, "o", "b\r\n"]`+"\n"+`[0.3, "o", "c"]`+"\n")
	var out lockedBuffer
	startStdoutCopy(cast, &out, "")()
	if got, want := out.String(), marker+"ab\r\nc"+endMarker; got != want {
		t.Fatalf("copy = %q, want %q", got, want)
	}
}

// A cast that stops decoding, or ends in the middle of an event, ends the copy without the closing line, so a reader
// takes the output as incomplete; a cast read to its end gets the closing line.
func TestStdoutCopy_ClosingLineOnlyAfterTheWholeCast(t *testing.T) {
	shortPoll(t)
	for _, c := range []struct {
		name, cast, want string
	}{
		{"whole", castHeader + `[0.1, "o", "a"]` + "\n", marker + "a" + endMarker},
		{"no events", castHeader, marker + endMarker},
		{"ends inside an event", castHeader + `[0.1, "o", "a"]` + "\n" + `[0.2, "o", "b`, marker + "a"},
		{"an event that does not decode", castHeader + `[0.1, "o", "a"]` + "\n" + "not json\n" + `[0.3, "o", "c"]` + "\n", marker + "a"},
		{"no header", "", marker},
		{"a header that is not a cast", "{}\n", marker},
	} {
		t.Run(c.name, func(t *testing.T) {
			cast := filepath.Join(t.TempDir(), "run.cast")
			if c.cast != "" {
				appendFile(t, cast, c.cast)
			}
			var out lockedBuffer
			startStdoutCopy(cast, &out, "")()
			if got := out.String(); got != c.want {
				t.Fatalf("copy = %q, want %q", got, c.want)
			}
		})
	}
}

// blockedWriter takes nothing until release is closed.
type blockedWriter struct {
	release chan struct{}
	lockedBuffer
}

func (b *blockedWriter) Write(p []byte) (int, error) {
	<-b.release
	return b.lockedBuffer.Write(p)
}

// A stdout nobody reads holds back neither the start of the recording nor its end: startStdoutCopy and finish both
// return within their bounds, and the closing line is not written by then.
func TestStdoutCopy_ABlockedStdoutIsBounded(t *testing.T) {
	shortPoll(t)
	oldMarker, oldJoin := stdoutMarkerWait, stdoutJoinWait
	stdoutMarkerWait, stdoutJoinWait = 50*time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() { stdoutMarkerWait, stdoutJoinWait = oldMarker, oldJoin })
	cast := filepath.Join(t.TempDir(), "run.cast")
	appendFile(t, cast, castHeader+`[0.1, "o", "a"]`+"\n")
	w := &blockedWriter{release: make(chan struct{})}
	t.Cleanup(func() { close(w.release) })
	start := time.Now()
	finish := startStdoutCopy(cast, w, "")
	finish()
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("a blocked stdout held the copy for %v", took)
	}
	if got := w.String(); got != "" {
		t.Fatalf("a blocked stdout was written %q", got)
	}
}

// On the plain-log path a stdout nobody reads holds back neither the start of the copy, nor the agent's recording to the
// log, nor the copy's end: the log gets the whole output and the closing line is not written.
func TestLogCopy_ABlockedStdoutIsBounded(t *testing.T) {
	shortPoll(t)
	oldMarker, oldJoin := stdoutMarkerWait, stdoutJoinWait
	stdoutMarkerWait, stdoutJoinWait = 50*time.Millisecond, 50*time.Millisecond
	t.Cleanup(func() { stdoutMarkerWait, stdoutJoinWait = oldMarker, oldJoin })
	log := filepath.Join(t.TempDir(), "run.log")
	w := &blockedWriter{release: make(chan struct{})}
	t.Cleanup(func() { close(w.release) })
	start := time.Now()
	finish := startLogCopy(log, w, "", nil)
	res, err := recordToLog(log, []string{"sh", "-c", "head -c 200000 /dev/zero; printf done"}, nil, nil)
	if err != nil || res.code != 0 {
		t.Fatalf("recordToLog = %+v, %v", res, err)
	}
	finish()
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("a blocked stdout held the recording for %v", took)
	}
	if b, err := os.ReadFile(log); err != nil || len(b) != 200004 || !strings.HasSuffix(string(b), "done") {
		t.Fatalf("log holds %d bytes (err %v), want the whole 200004", len(b), err)
	}
	if got := w.String(); got != "" {
		t.Fatalf("a blocked stdout was written %q", got)
	}
}

// The whole recorder on the plain-log path, with a stdout pipe nobody reads and more output than the pipe holds: it
// still records, delivers the whole log and exits, and the copy it left on stdout has no closing line.
func TestRun_StdoutAskedLogFallbackBlockedStdout(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	outDir := t.TempDir()
	args := []string{"-cast-dir", t.TempDir(), "-run", "run-1", "-asciinema", "definitely-not-a-real-binary-xyz",
		"-out-dir", outDir, "--", "sh", "-c", "head -c 300000 /dev/zero; printf done"}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	c := exec.Command(exe, "-test.run=^TestRecHelper$") //nolint:gosec
	c.Env = append(os.Environ(), "WARDYN_REC_TEST_ARGS="+strings.Join(args, "\x1f"), types.RecorderStdoutEnv+"=1")
	var stderr lockedBuffer
	c.Stdout, c.Stderr = w, &stderr
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	exited := make(chan error, 1)
	go func() { exited <- c.Wait() }()
	select {
	case err := <-exited:
		if err != nil {
			t.Fatalf("wardyn-rec child: %v (stderr %q)", err, stderr.String())
		}
	case <-time.After(stdoutMarkerWait + stdoutJoinWait + 20*time.Second):
		_ = c.Process.Kill()
		t.Fatalf("a stdout nobody reads held the recorder past its bounds (stderr %q)", stderr.String())
	}
	if b, err := os.ReadFile(filepath.Join(outDir, "run-1.log")); err != nil || len(b) != 300004 {
		t.Fatalf("delivered log holds %d bytes (err %v), want the whole 300004", len(b), err)
	}
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(out); !strings.HasPrefix(got, marker) || strings.Contains(got, types.RecorderStdoutEndLine) {
		t.Fatalf("stdout holds %d bytes, want the marker first and no closing line", len(got))
	}
	if !strings.Contains(stderr.String(), "its copy is incomplete") {
		t.Fatalf("stderr = %q, want the copy reported incomplete", stderr.String())
	}
}

// startRec runs wardyn-rec's run() in a child process (see TestRecHelper) with stdout piped and stderr kept apart.
func startRec(t *testing.T, env []string, args ...string) (*exec.Cmd, io.Reader, *bytes.Buffer) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	c := exec.Command(exe, "-test.run=^TestRecHelper$") //nolint:gosec
	c.Env = append(append(os.Environ(), "WARDYN_REC_TEST_ARGS="+strings.Join(args, "\x1f")), env...)
	stderr := &bytes.Buffer{}
	c.Stderr = stderr
	pipe, err := c.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Process.Kill() })
	return c, pipe, stderr
}

func writeCopyStub(t *testing.T) string {
	t.Helper()
	stub := filepath.Join(t.TempDir(), "asciinema")
	if err := os.WriteFile(stub, []byte(stubAsciinemaCopy), 0o700); err != nil {
		t.Fatal(err)
	}
	return stub
}

func finishRec(t *testing.T, c *exec.Cmd, stderr *bytes.Buffer) {
	t.Helper()
	if err := c.Wait(); err != nil {
		t.Fatalf("wardyn-rec child: %v (stderr %q)", err, stderr.String())
	}
}

func TestRun_StdoutAskedIsLive(t *testing.T) {
	release := filepath.Join(t.TempDir(), "release")
	c, pipe, stderr := startRec(t, []string{types.RecorderStdoutEnv + "=1", "RELEASE=" + release},
		"-cast-dir", t.TempDir(), "-run", "run-1", "-asciinema", writeCopyStub(t),
		"-out-dir", t.TempDir(), "--", "sh", "-c", "true")
	br := bufio.NewReader(pipe)
	want := marker + "first\r\n"
	got := make([]byte, len(want))
	// The stub is still waiting for release, so this read can only be satisfied by the live copy.
	if _, err := io.ReadFull(br, got); err != nil || string(got) != want {
		t.Fatalf("before release: got %q (err %v), want %q; stderr %q", got, err, want, stderr.String())
	}
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	rest, err := io.ReadAll(br)
	if err != nil {
		t.Fatal(err)
	}
	if want := "second\r\n" + endMarker; string(rest) != want {
		t.Fatalf("after release: got %q, want %q", rest, want)
	}
	finishRec(t, c, stderr)
}

func TestRun_StdoutNotAskedIsUnchanged(t *testing.T) {
	c, pipe, stderr := startRec(t, nil,
		"-cast-dir", t.TempDir(), "-run", "run-1", "-asciinema", writeCopyStub(t),
		"-out-dir", t.TempDir(), "--", "sh", "-c", "true")
	out, err := io.ReadAll(pipe)
	if err != nil {
		t.Fatal(err)
	}
	finishRec(t, c, stderr)
	if got := string(out); strings.Contains(got, types.RecorderStdoutLine) || strings.Contains(got, "first") ||
		!strings.Contains(got, "the stub's own stdout\n") {
		t.Fatalf("stdout = %q, want the stub's own line and no copy", got)
	}
}

func TestRun_StdoutAskedLogFallback(t *testing.T) {
	c, pipe, stderr := startRec(t, []string{types.RecorderStdoutEnv + "=1"},
		"-cast-dir", t.TempDir(), "-run", "run-1", "-asciinema", "definitely-not-a-real-binary-xyz",
		"--", "sh", "-c", "printf 'hello\\n'")
	out, err := io.ReadAll(pipe)
	if err != nil {
		t.Fatal(err)
	}
	finishRec(t, c, stderr)
	if got, want := string(out), marker+"hello\n"+endMarker; got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}
}

func TestRun_StdoutAskedNoDeliveryStillCopies(t *testing.T) {
	c, pipe, stderr := startRec(t, []string{types.RecorderStdoutEnv + "=1"},
		"-cast-dir", t.TempDir(), "-run", "run-1", "-asciinema", writeCopyStub(t),
		"--", "sh", "-c", "true")
	out, err := io.ReadAll(pipe)
	if err != nil {
		t.Fatal(err)
	}
	finishRec(t, c, stderr)
	if got, want := string(out), marker+"first\r\nsecond\r\n"+endMarker; got != want {
		t.Fatalf("stdout = %q, want %q", got, want)
	}
}

// With the seal asked for, both lines end with one random word of the recorder's own, on both recording paths, and the
// agent finds neither the word nor the request in its environment.
func TestRun_StdoutSealed(t *testing.T) {
	seals := map[string]bool{}
	for name, bin := range map[string]string{"asciinema": writeCopyStub(t), "plain log": "definitely-not-a-real-binary-xyz"} {
		c, pipe, stderr := startRec(t, []string{types.RecorderStdoutEnv + "=1", types.RecorderSealEnv + "=1"},
			"-cast-dir", t.TempDir(), "-run", "run-1", "-asciinema", bin, "--", "sh", "-c", "env")
		out, err := io.ReadAll(pipe)
		if err != nil {
			t.Fatal(err)
		}
		finishRec(t, c, stderr)
		first, rest, _ := strings.Cut(string(out), "\n")
		seal, ok := strings.CutPrefix(first, types.RecorderStdoutLine+" ")
		body, closed := strings.CutSuffix(rest, types.RecorderStdoutEndLine+" "+seal+"\n")
		if !ok || len(seal) < 26 || !closed || seals[seal] {
			t.Fatalf("%s: stdout = %q, want both lines sealed with one fresh word", name, out)
		}
		if strings.Contains(body, seal) || strings.Contains(body, types.RecorderSealEnv) {
			t.Errorf("%s: the agent's environment held the seal or its request: %q", name, body)
		}
		seals[seal] = true
	}
}

// stubAsciinemaNested is the copy stub that also reports what its environment holds and runs a nested wardyn-rec,
// as an agent that starts one would: both inherit what the recorder passed on.
const stubAsciinemaNested = stubAsciinemaCopy + `printf '%s' "${WARDYN_REC_STDOUT-unset}" > "$ENV_OUT"
WARDYN_REC_TEST_ARGS="$NESTED_ARGS" "$NESTED_EXE" -test.run='^TestRecHelper$' > "$NESTED_OUT"
`

// The request is read once and not passed on: the agent sees no WARDYN_REC_STDOUT, so a wardyn-rec it starts prints no
// second marker and copies nothing of its own to the stdout it shares with this one.
func TestRun_StdoutAskIsNotInherited(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	stub := filepath.Join(dir, "asciinema")
	if err := os.WriteFile(stub, []byte(stubAsciinemaNested), 0o700); err != nil {
		t.Fatal(err)
	}
	envOut, nestedOut := filepath.Join(dir, "env"), filepath.Join(dir, "nested")
	nested := strings.Join([]string{"-cast-dir", t.TempDir(), "-run", "run-2", "-asciinema", "definitely-not-a-real-binary-xyz",
		"--", "sh", "-c", "printf 'hi\\n'"}, "\x1f")
	c, pipe, stderr := startRec(t, []string{
		types.RecorderStdoutEnv + "=1", "ENV_OUT=" + envOut, "NESTED_OUT=" + nestedOut, "NESTED_EXE=" + exe, "NESTED_ARGS=" + nested,
	}, "-cast-dir", t.TempDir(), "-run", "run-1", "-asciinema", stub, "-out-dir", t.TempDir(), "--", "sh", "-c", "true")
	out, err := io.ReadAll(pipe)
	if err != nil {
		t.Fatal(err)
	}
	finishRec(t, c, stderr)
	if got, want := string(out), marker+"first\r\nsecond\r\n"+endMarker; got != want {
		t.Fatalf("stdout = %q, want one marker and the copy %q", got, want)
	}
	if got, _ := os.ReadFile(envOut); string(got) != "unset" {
		t.Fatalf("the agent's environment held WARDYN_REC_STDOUT = %q, want it unset", got)
	}
	if got, _ := os.ReadFile(nestedOut); string(got) != "hi\n" {
		t.Fatalf("a nested wardyn-rec printed %q, want its agent's output and no marker", got)
	}
}

// Nothing else this process writes lands ahead of the marker, even with an upload that cannot succeed and stdout and
// stderr on one stream, as a container log has them.
func TestRun_StdoutMarkerComesFirst(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"-cast-dir", t.TempDir(), "-run", "run-1", "-asciinema", writeCopyStub(t),
		"-upload-url", "http://127.0.0.1:1/rec", "--", "sh", "-c", "true"}
	c := exec.Command(exe, "-test.run=^TestRecHelper$") //nolint:gosec
	c.Env = append(os.Environ(), "WARDYN_REC_TEST_ARGS="+strings.Join(args, "\x1f"), types.RecorderStdoutEnv+"=1")
	var both lockedBuffer
	c.Stdout, c.Stderr = &both, &both
	if err := c.Run(); err != nil && !strings.Contains(both.String(), "wardyn-rec:") {
		t.Fatalf("child: %v\n%s", err, both.String())
	}
	if got := both.String(); !strings.HasPrefix(got, marker) {
		t.Fatalf("output = %q, want it to open with the marker", got)
	}
}

// Output a process the agent left running writes after the agent exits is in the log when recordToLog returns, so a
// copy that ends with the closing line holds it.
func TestRecordToLog_LogOnlyWaitsForALeftRunningProcess(t *testing.T) {
	log := filepath.Join(t.TempDir(), "r.log")
	res, err := recordToLog(log, []string{"sh", "-c", "(sleep 1; echo late) & echo now"}, nil, nil)
	if err != nil || res.code != 0 || res.cut {
		t.Fatalf("recordToLog = %+v, %v", res, err)
	}
	b, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	if got := string(b); got != "now\nlate\n" {
		t.Fatalf("log = %q, want the left-running process's line too", got)
	}
}

// A process the agent leaves running that never closes the agent's output does not hold recordToLog: past agentPipeWait
// it returns, with the agent's own exit code, and says the log is incomplete; the copy then has no closing line.
func TestRecordToLog_AHeldOpenPipeIsBoundedAndMarksTheCopyIncomplete(t *testing.T) {
	shortPoll(t)
	oldWait := agentPipeWait
	agentPipeWait = 200 * time.Millisecond
	t.Cleanup(func() { agentPipeWait = oldWait })
	for _, tc := range []struct {
		name, script string
		code         int
	}{{"success", "(sleep 3) & echo now", 0}, {"failure", "(sleep 3) & echo now; exit 7", 7}} {
		t.Run(tc.name, func(t *testing.T) {
			log := filepath.Join(t.TempDir(), "r.log")
			var out lockedBuffer
			var cut atomic.Bool
			finish := startLogCopy(log, &out, "", &cut)
			start := time.Now()
			res, err := recordToLog(log, []string{"sh", "-c", tc.script}, nil, nil)
			if err != nil || res.code != tc.code || !res.cut {
				t.Fatalf("recordToLog = %+v, %v; want %d, cut", res, err, tc.code)
			}
			if took := time.Since(start); took > 2*time.Second {
				t.Fatalf("a held-open pipe held recordToLog for %v", took)
			}
			cut.Store(true)
			finish()
			if got := out.String(); got != marker+"now\n" {
				t.Fatalf("copy = %q, want the output so far and no closing line", got)
			}
		})
	}
}

// A log that cannot be written (a full disk: /dev/full) is a failed recording, never a clean one: recordToLog reports it
// with the agent's own exit status and says the output is cut, so the copy has no closing line.
func TestRecordToLog_ALogThatCannotBeWrittenIsReported(t *testing.T) {
	for _, tc := range []struct {
		name, script string
		code         int
	}{{"success", "echo hi", 0}, {"failure", "echo hi; exit 5", 5}} {
		t.Run(tc.name, func(t *testing.T) {
			res, err := recordToLog("/dev/full", []string{"sh", "-c", tc.script}, nil, nil)
			var lost *logCopyError
			if !errors.As(err, &lost) || res.code != tc.code || !res.cut {
				t.Fatalf("recordToLog = %+v, %v; want the agent's status %d, cut, and a *logCopyError", res, err, tc.code)
			}
		})
	}
}

// The same through the whole recorder, on the plain-log path without the copy: an agent that ran to its end is a failed
// recorder (status 1, nothing hidden), and an agent that failed keeps its own status.
func TestRun_ALogThatCannotBeWrittenKeepsTheAgentStatus(t *testing.T) {
	for _, tc := range []struct {
		name, script string
		code         int
	}{{"success", "echo hi", 1}, {"failure", "echo hi; exit 5", 5}} {
		t.Run(tc.name, func(t *testing.T) {
			castDir := t.TempDir()
			if err := os.Symlink("/dev/full", filepath.Join(castDir, "run-1.log")); err != nil {
				t.Fatal(err)
			}
			c, pipe, stderr := startRec(t, nil, "-cast-dir", castDir, "-run", "run-1", "-asciinema", "definitely-not-a-real-binary-xyz",
				"--", "sh", "-c", tc.script)
			_, _ = io.Copy(io.Discard, pipe)
			var ee *exec.ExitError
			if err := c.Wait(); !errors.As(err, &ee) || ee.ExitCode() != tc.code {
				t.Fatalf("wardyn-rec child = %v, want status %d (stderr %q)", err, tc.code, stderr.String())
			}
			if !strings.Contains(stderr.String(), "recording is incomplete") {
				t.Fatalf("stderr = %q, want the failed write reported", stderr.String())
			}
		})
	}
}

// slowWriter takes every write, each after a pause.
type slowWriter struct {
	pause time.Duration
	lockedBuffer
}

func (w *slowWriter) Write(p []byte) (int, error) {
	time.Sleep(w.pause)
	return w.lockedBuffer.Write(p)
}

// A stdout that is slow but takes everything is waited for: far more output than the mirror's queue holds reaches it
// whole, and nothing is reported lost. (On a Docker exec the mirror is the stored run output tail.)
func TestRecordToLog_ASlowMirrorReceivesEveryByte(t *testing.T) {
	log := filepath.Join(t.TempDir(), "r.log")
	w := &slowWriter{pause: 5 * time.Millisecond}
	done := make(chan struct{})
	var res logRun
	var err error
	go func() {
		defer close(done)
		res, err = recordToLog(log, []string{"sh", "-c", "head -c 2000000 /dev/zero | tr '\\0' x; printf done"}, w, nil)
	}()
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		t.Fatal("recordToLog did not return")
	}
	if err != nil || res.code != 0 || res.cut || res.mirrorLost {
		t.Fatalf("recordToLog = %+v, %v; want a clean exit, nothing cut and nothing lost", res, err)
	}
	b, rerr := os.ReadFile(log)
	if rerr != nil || len(b) != 2000004 {
		t.Fatalf("log holds %d bytes (err %v), want 2000004", len(b), rerr)
	}
	if got := w.String(); got != string(b) {
		t.Fatalf("the slow mirror received %d bytes, the log holds %d", len(got), len(b))
	}
}

// A copy that has finished is never called cut, even when the bound has passed before endCopy asks: stderr's endCopy
// runs on the bound stdout's may have used up. Likewise a mirror that has taken everything is never called lost.
func TestLogPipe_AFinishedCopyIsNotCutByAnExpiredBound(t *testing.T) {
	var log lockedBuffer
	p, err := startLogPipe(&log, nil, make(chan struct{}))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.w.WriteString("all of it"); err != nil {
		t.Fatal(err)
	}
	_ = p.w.Close()
	select {
	case <-p.copied:
	case <-time.After(10 * time.Second):
		t.Fatal("the copy did not end")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for i := 0; i < 50; i++ { // the select would otherwise pick the expired bound about half the time
		if cut, lost := p.endCopy(ctx), p.drainMirror(ctx); cut || lost {
			t.Fatalf("endCopy, drainMirror = cut %v, lost %v on a drained pipe, want neither", cut, lost)
		}
	}
	if got := log.String(); got != "all of it" {
		t.Fatalf("log = %q", got)
	}
}

// slowExitScript writes far more than the mirror's queue and the agent's pipe hold together, so the agent's last write
// waits on a slow mirror and it exits with the queue full, the copy waiting for room, and output still in the pipe.
const slowExitScript = "head -c 1048576 /dev/zero | tr '\\0' x; printf done"

// recordSlowExit runs slowExitScript under recordToLog with w as the mirror, within the test's own outer bound.
func recordSlowExit(t *testing.T, w io.Writer) (logRun, string) {
	t.Helper()
	log := filepath.Join(t.TempDir(), "r.log")
	type outcome struct {
		res logRun
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := recordToLog(log, []string{"sh", "-c", slowExitScript}, w, nil)
		done <- outcome{res, err}
	}()
	var o outcome
	select {
	case o = <-done:
	case <-time.After(90 * time.Second):
		t.Fatal("recordToLog did not return")
	}
	if o.err != nil || o.res.code != 0 {
		t.Fatalf("recordToLog = %+v, %v; want a clean exit", o.res, o.err)
	}
	b, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	return o.res, string(b)
}

// A slow mirror at the agent's exit neither cuts the recording nor keeps output from the log: once the agent has exited
// the copy stops waiting for the mirror and takes the rest of the pipe into the log at once, well inside the bound on
// the pipe, whatever the mirror still holds. Here the drain's cap is shorter than the mirror's backlog, so the mirror is
// given up and holds a prefix of the log.
func TestRecordToLog_ASlowMirrorAtExitNeverCutsTheLog(t *testing.T) {
	oldWait, oldCap := agentPipeWait, mirrorDrainCap
	agentPipeWait, mirrorDrainCap = 300*time.Millisecond, 400*time.Millisecond
	t.Cleanup(func() { agentPipeWait, mirrorDrainCap = oldWait, oldCap })
	w := &slowWriter{pause: 150 * time.Millisecond}
	res, log := recordSlowExit(t, w)
	if res.cut || len(log) != 1048580 || !strings.HasSuffix(log, "done") {
		t.Fatalf("cut %v, log holds %d bytes; want the whole 1048580 and nothing cut", res.cut, len(log))
	}
	if got := w.String(); !res.mirrorLost || !strings.HasPrefix(log, got) || len(got) == len(log) {
		t.Fatalf("mirror lost %v with %d of %d bytes; want it given up at the cap, holding a prefix of the log", res.mirrorLost, len(got), len(log))
	}
}

// A mirror that drains steadily is waited for past the bound on the agent's pipe: the drain after the agent's exit ends
// on the mirror's inactivity, not on that bound, so a backlog that takes many times the bound to drain arrives whole.
func TestRecordToLog_AMirrorDrainingPastThePipeBoundCompletes(t *testing.T) {
	oldWait := agentPipeWait
	agentPipeWait = 300 * time.Millisecond
	t.Cleanup(func() { agentPipeWait = oldWait })
	w := &slowWriter{pause: 100 * time.Millisecond}
	res, log := recordSlowExit(t, w)
	if res.cut || res.mirrorLost || len(log) != 1048580 {
		t.Fatalf("cut %v, mirror lost %v, log holds %d bytes; want the whole 1048580, nothing cut and nothing lost", res.cut, res.mirrorLost, len(log))
	}
	if got := w.String(); got != log {
		t.Fatalf("the mirror received %d bytes, the log holds %d", len(got), len(log))
	}
}

// Asked to frame its terminal copy (types.RecorderTerminalEnv), the plain-log recorder opens it with the first line and
// closes it with the last only when the copy holds every byte of the log: a stdout nobody reads, which the copy gives
// up on, gets the first line and never the last, so the runner reads the copy as incomplete. The agent does not
// inherit the ask.
func TestRun_TheTerminalFrameClosesOnlyOnAWholeCopy(t *testing.T) {
	for _, stalled := range []bool{false, true} {
		env := []string{types.RecorderTerminalEnv + "=1"} // a stdout that is read keeps the default bounds
		if stalled {
			env = append(env, "WARDYN_REC_TEST_STALL_WAIT=100ms", "WARDYN_REC_TEST_PIPE_WAIT=200ms")
		}
		exe, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		castDir := t.TempDir()
		args := []string{"-cast-dir", castDir, "-run", "run-1", "-asciinema", "definitely-not-a-real-binary-xyz",
			"--", "sh", "-c", "printf '%s:' \"${" + types.RecorderTerminalEnv + "-unset}\"; head -c 2000000 /dev/zero; printf done"}
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		c := exec.Command(exe, "-test.run=^TestRecHelper$") //nolint:gosec
		c.Env = append(append(os.Environ(), "WARDYN_REC_TEST_ARGS="+strings.Join(args, "\x1f")), env...)
		var stderr bytes.Buffer
		c.Stdout, c.Stderr = w, &stderr
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		_ = w.Close()
		var got []byte
		read := make(chan struct{})
		go func() {
			defer close(read)
			if !stalled {
				got, _ = io.ReadAll(r)
			}
		}()
		if stalled { // nobody reads the recorder's stdout until it has exited
			<-read
		}
		if err := waitWithin(t, c, 30*time.Second); err != nil {
			t.Fatalf("stalled %v: wardyn-rec child = %v (stderr %q)", stalled, err, stderr.String())
		}
		if stalled {
			got, _ = io.ReadAll(r) // what the pipe took before the copy was given up
		} else {
			<-read
		}
		_ = r.Close()
		if b, err := os.ReadFile(filepath.Join(castDir, "run-1.log")); err != nil || len(b) != 2000010 {
			t.Fatalf("stalled %v: log holds %d bytes (err %v), want the whole 2000010", stalled, len(b), err)
		}
		opening, closing := types.RecorderStdoutLine+"\n", types.RecorderStdoutEndLine+"\n"
		if !bytes.HasPrefix(got, []byte(opening+"unset:")) {
			t.Fatalf("stalled %v: stdout opens %q, want the first line, then the agent's output without the ask", stalled, got[:min(len(got), 64)])
		}
		if closed := bytes.HasSuffix(got, []byte("done"+closing)); closed == stalled {
			t.Errorf("stalled %v: stdout of %d bytes ends %q; the last line must close a whole copy only", stalled, len(got), got[max(0, len(got)-64):])
		}
		if !stalled && len(got) != len(opening)+2000010+len(closing) {
			t.Errorf("stdout holds %d bytes, want the frame around the whole log", len(got))
		}
	}
}

// With the copy asked for (types.RecorderStdoutEnv, the Kubernetes runner's ask) and a stdout and stderr that are one
// pipe nobody reads, the copy's first-line wait and its join give up and say so best effort: the recorder still
// delivers the whole log and exits with the agent's status.
func TestRun_StdoutAskedBlockedStdoutAndStderrKeepDeliveryAndStatus(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	outDir := t.TempDir()
	args := []string{"-cast-dir", t.TempDir(), "-run", "run-1", "-asciinema", "definitely-not-a-real-binary-xyz",
		"-out-dir", outDir, "--", "sh", "-c", "echo now; exit 3"}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	fillPipe(t, w)
	c := exec.Command(exe, "-test.run=^TestRecHelper$") //nolint:gosec
	c.Env = append(os.Environ(), "WARDYN_REC_TEST_ARGS="+strings.Join(args, "\x1f"), types.RecorderStdoutEnv+"=1",
		"WARDYN_REC_TEST_MARKER_WAIT=200ms", "WARDYN_REC_TEST_JOIN_WAIT=200ms")
	c.Stdout, c.Stderr = w, w
	start := time.Now()
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	var ee *exec.ExitError
	if err := waitWithin(t, c, 30*time.Second); !errors.As(err, &ee) || ee.ExitCode() != 3 {
		t.Fatalf("wardyn-rec child = %v, want the agent's status 3", err)
	}
	if took := time.Since(start); took > 8*time.Second {
		t.Fatalf("the copy's diagnostics held the recorder for %v", took)
	}
	if b, err := os.ReadFile(filepath.Join(outDir, "run-1.log")); err != nil || string(b) != "now\n" {
		t.Fatalf("delivered log = %q (err %v), want the agent's output", b, err)
	}
}

// A delivery that fails with a stderr nobody reads holds the recorder no longer than a diagnostic may: it exits with
// the agent's status.
func TestRun_AFailedDeliveryWithABlockedStderrKeepsTheStatus(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	notADir := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(notADir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	args := []string{"-cast-dir", t.TempDir(), "-run", "run-1", "-asciinema", "definitely-not-a-real-binary-xyz",
		"-out-dir", notADir, "--", "sh", "-c", "exit 3"}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	fillPipe(t, w)
	c := exec.Command(exe, "-test.run=^TestRecHelper$") //nolint:gosec
	c.Env = append(os.Environ(), "WARDYN_REC_TEST_ARGS="+strings.Join(args, "\x1f"))
	c.Stderr = w
	start := time.Now()
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	var ee *exec.ExitError
	if err := waitWithin(t, c, 30*time.Second); !errors.As(err, &ee) || ee.ExitCode() != 3 {
		t.Fatalf("wardyn-rec child = %v, want the agent's status 3", err)
	}
	if took := time.Since(start); took > 8*time.Second {
		t.Fatalf("the failed delivery's diagnostic held the recorder for %v", took)
	}
}

// An error the recorder reports, with a stderr nobody reads, holds it no longer than a diagnostic may: it exits 1 all
// the same, whether run says the error itself (an agent that cannot start, a flag the parser rejects, with its usage)
// or main does (a missing -run).
func TestRun_AnErrorWithABlockedStderrStillExits1(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for name, args := range map[string][]string{
		"the agent cannot start": {"-cast-dir", t.TempDir(), "-run", "run-1", "-asciinema", "definitely-not-a-real-binary-xyz",
			"--", "definitely-not-a-real-agent-xyz"},
		"main reports run's error":     {"-cast-dir", t.TempDir(), "--", "true"},
		"the parser rejects a flag":    {"-nosuchflag"},
		"the parser is asked for help": {"-help"},
	} {
		t.Run(name, func(t *testing.T) {
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			fillPipe(t, w)
			c := exec.Command(exe, "-test.run=^TestRecHelper$") //nolint:gosec
			c.Env = append(os.Environ(), "WARDYN_REC_TEST_ARGS="+strings.Join(args, "\x1f"))
			c.Stderr = w
			start := time.Now()
			if err := c.Start(); err != nil {
				t.Fatal(err)
			}
			_ = w.Close()
			var ee *exec.ExitError
			if err := waitWithin(t, c, 30*time.Second); !errors.As(err, &ee) || ee.ExitCode() != 1 {
				t.Fatalf("wardyn-rec child = %v, want status 1", err)
			}
			if took := time.Since(start); took > 8*time.Second {
				t.Fatalf("the error's diagnostic held the recorder for %v", took)
			}
		})
	}
}

// The agent starts with SIGPIPE at its default: the recorder catches it (Notify), which exec resets, rather than
// ignoring it, which the agent would inherit.
func TestRecordToLog_TheAgentDoesNotInheritAnIgnoredSIGPIPE(t *testing.T) {
	log := filepath.Join(t.TempDir(), "r.log")
	res, err := recordToLog(log, []string{"sh", "-c", "grep SigIgn /proc/self/status"}, nil, nil)
	if err != nil || res.code != 0 {
		t.Fatalf("recordToLog = %+v, %v", res, err)
	}
	b, rerr := os.ReadFile(log)
	if rerr != nil {
		t.Fatal(rerr)
	}
	mask, perr := strconv.ParseUint(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(b)), "SigIgn:")), 16, 64)
	if perr != nil {
		t.Fatalf("log = %q: %v", b, perr)
	}
	if mask&(1<<(uint(syscall.SIGPIPE)-1)) != 0 {
		t.Fatalf("SigIgn = %#x: the agent inherited an ignored SIGPIPE", mask)
	}
}

// A stdout that never takes what is written to it never holds back the log, the agent or the wait for the agent's pipe: with
// far more output than the mirror's queue and the pipe's buffer together hold, the agent still runs to its end, the log
// holds every byte, and the result says the recording is whole and only the terminal copy lost output. The outer
// timeout is the test's own, independent of the recorder's bounds.
func TestRecordToLog_AStalledMirrorNeverBackPressuresTheLog(t *testing.T) {
	oldWait, oldStall := agentPipeWait, mirrorStallWait
	agentPipeWait, mirrorStallWait = 200*time.Millisecond, 100*time.Millisecond
	t.Cleanup(func() { agentPipeWait, mirrorStallWait = oldWait, oldStall })
	log := filepath.Join(t.TempDir(), "r.log")
	w := &blockedWriter{release: make(chan struct{})}
	t.Cleanup(func() { close(w.release) })
	type outcome struct {
		res logRun
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := recordToLog(log, []string{"sh", "-c", "head -c 4000000 /dev/zero; printf done"}, w, nil)
		done <- outcome{res, err}
	}()
	select {
	case o := <-done:
		if o.err != nil || o.res.code != 0 || o.res.cut || !o.res.mirrorLost {
			t.Fatalf("recordToLog = %+v, %v; want a clean exit, a whole recording and a lost mirror", o.res, o.err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("a stalled stdout held the agent or the recorder")
	}
	if b, err := os.ReadFile(log); err != nil || len(b) != 4000004 || !strings.HasSuffix(string(b), "done") {
		t.Fatalf("log holds %d bytes (err %v), want the whole 4000004", len(b), err)
	}
}

// waitWithin waits for c, killing it and failing the test when it has not ended within d.
func waitWithin(t *testing.T, c *exec.Cmd, d time.Duration) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	select {
	case err := <-done:
		return err
	case <-time.After(d):
		_ = c.Process.Kill()
		<-done
		t.Fatalf("the recorder was still running after %v", d)
		return nil
	}
}

// fillPipe writes to w, in non-blocking mode, until the pipe is full (EAGAIN), whatever its capacity, and leaves w
// blocking again, so the next write of its holder blocks.
func fillPipe(t *testing.T, w *os.File) {
	t.Helper()
	fd := int(w.Fd()) // Fd leaves the file in blocking mode; the mode set next is on the shared open file
	if err := syscall.SetNonblock(fd, true); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 4096)
	for {
		if _, err := syscall.Write(fd, buf); err != nil {
			if !errors.Is(err, syscall.EAGAIN) {
				t.Fatal(err)
			}
			break
		}
	}
	if err := syscall.SetNonblock(fd, false); err != nil {
		t.Fatal(err)
	}
}

// With -recording-only a process the agent left running that holds the output open, and a stderr that is closed or that
// nobody reads, hold neither the delivery nor the agent's own exit status: the diagnostic is best effort.
func TestRun_RecordingOnlyHeldPipeDiagnosticNeverHoldsDelivery(t *testing.T) {
	for _, stderr := range []string{"closed", "full"} {
		t.Run(stderr, func(t *testing.T) {
			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			outDir := t.TempDir()
			args := []string{"-recording-only", "-cast-dir", t.TempDir(), "-run", "run-1", "-asciinema", "definitely-not-a-real-binary-xyz",
				"-out-dir", outDir, "--", "sh", "-c", "(sleep 3) & echo now; exit 3"}
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			if stderr == "closed" {
				_ = r.Close()
			} else {
				defer r.Close()
				fillPipe(t, w)
			}
			c := exec.Command(exe, "-test.run=^TestRecHelper$") //nolint:gosec
			c.Env = append(os.Environ(), "WARDYN_REC_TEST_ARGS="+strings.Join(args, "\x1f"), "WARDYN_REC_TEST_PIPE_WAIT=200ms")
			c.Stdout, c.Stderr = w, w
			start := time.Now()
			if err := c.Start(); err != nil {
				t.Fatal(err)
			}
			_ = w.Close()
			var ee *exec.ExitError
			if err := waitWithin(t, c, 30*time.Second); !errors.As(err, &ee) || ee.ExitCode() != 3 {
				t.Fatalf("wardyn-rec child = %v, want the agent's status 3", err)
			}
			if took := time.Since(start); took > 8*time.Second {
				t.Fatalf("the diagnostic held the recorder for %v", took)
			}
			if b, err := os.ReadFile(filepath.Join(outDir, "run-1.log")); err != nil || string(b) != "now\n" {
				t.Fatalf("delivered log = %q (err %v), want the output so far", b, err)
			}
		})
	}
}

// On the plain-log path, with no copy asked for, the agent's output is mirrored to the recorder's own stdout and stderr: a
// real closed stdout and stderr end only that mirror. The recorder is not killed by SIGPIPE, delivers the whole log and
// exits with the agent's status.
func TestRun_PlainLogClosedStdoutAndStderrKeepDeliveryAndStatus(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	outDir := t.TempDir()
	args := []string{"-cast-dir", t.TempDir(), "-run", "run-1", "-asciinema", "definitely-not-a-real-binary-xyz",
		"-out-dir", outDir, "--", "sh", "-c", "echo out; echo err >&2; exit 4"}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Close()
	c := exec.Command(exe, "-test.run=^TestRecHelper$") //nolint:gosec
	c.Env = append(os.Environ(), "WARDYN_REC_TEST_ARGS="+strings.Join(args, "\x1f"))
	c.Stdout, c.Stderr = w, w
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	var ee *exec.ExitError
	if err := waitWithin(t, c, 30*time.Second); !errors.As(err, &ee) || ee.ExitCode() != 4 {
		t.Fatalf("wardyn-rec child = %v, want the agent's status 4, not a signal", err)
	}
	if b, err := os.ReadFile(filepath.Join(outDir, "run-1.log")); err != nil || (string(b) != "out\nerr\n" && string(b) != "err\nout\n") {
		t.Fatalf("delivered log = %q (err %v), want both lines", b, err)
	}
}

// A stdout whose reader is gone before the recorder writes ends only the copy: the task runs, wardyn-rec exits with the
// task's status, and the recording is delivered whole.
func TestRun_StdoutAskedClosedStdoutEndsOnlyTheCopy(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	outDir, ran := t.TempDir(), filepath.Join(t.TempDir(), "ran")
	args := []string{"-cast-dir", t.TempDir(), "-run", "run-1", "-asciinema", "definitely-not-a-real-binary-xyz",
		"-out-dir", outDir, "--", "sh", "-c", "printf done; : >" + ran}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Close()
	c := exec.Command(exe, "-test.run=^TestRecHelper$") //nolint:gosec
	c.Env = append(os.Environ(), "WARDYN_REC_TEST_ARGS="+strings.Join(args, "\x1f"), types.RecorderStdoutEnv+"=1")
	var stderr lockedBuffer
	c.Stdout, c.Stderr = w, &stderr
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	if err := c.Wait(); err != nil {
		t.Fatalf("wardyn-rec child with a closed stdout: %v (stderr %q)", err, stderr.String())
	}
	if _, err := os.Stat(ran); err != nil {
		t.Fatalf("the task did not run: %v (stderr %q)", err, stderr.String())
	}
	if b, err := os.ReadFile(filepath.Join(outDir, "run-1.log")); err != nil || string(b) != "done" {
		t.Fatalf("delivered log = %q (err %v), want the task's output", b, err)
	}
}

// startClosedStreams starts wardyn-rec's run() in a child process whose stdout, and with stderr set its stderr too, is a
// pipe whose reader is already gone: every write the child makes there fails with a broken pipe.
func startClosedStreams(t *testing.T, stderr bool, args ...string) *exec.Cmd {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	_ = r.Close()
	c := exec.Command(exe, "-test.run=^TestRecHelper$") //nolint:gosec
	c.Env = append(os.Environ(), "WARDYN_REC_TEST_ARGS="+strings.Join(args, "\x1f"), types.RecorderStdoutEnv+"=1")
	c.Stdout = w
	if stderr {
		c.Stderr = w
	}
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	_ = w.Close()
	return c
}

// With asciinema, a stdout and a stderr whose readers are gone end only the copy: the recorder exits cleanly and
// delivers the whole cast.
func TestRun_StdoutAskedClosedStdoutAndStderrAsciinema(t *testing.T) {
	outDir := t.TempDir()
	c := startClosedStreams(t, true, "-cast-dir", t.TempDir(), "-run", "run-1", "-asciinema", writeCopyStub(t),
		"-out-dir", outDir, "--", "sh", "-c", "true")
	if err := c.Wait(); err != nil {
		t.Fatalf("wardyn-rec child with closed stdout and stderr: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(outDir, "run-1.cast")); err != nil || !strings.Contains(string(b), "second") {
		t.Fatalf("delivered cast = %q (err %v), want the whole cast", b, err)
	}
}

// With asciinema, a stdout whose reader goes away after the first line, in the middle of the copy, ends only the copy:
// no closing line follows, and the recorder exits cleanly and delivers the whole cast.
func TestRun_StdoutAskedClosedMidCopyAsciinema(t *testing.T) {
	release, outDir := filepath.Join(t.TempDir(), "release"), t.TempDir()
	c, pipe, stderr := startRec(t, []string{types.RecorderStdoutEnv + "=1", "RELEASE=" + release},
		"-cast-dir", t.TempDir(), "-run", "run-1", "-asciinema", writeCopyStub(t),
		"-out-dir", outDir, "--", "sh", "-c", "true")
	want := marker + "first\r\n"
	got := make([]byte, len(want))
	// The stub waits for release, so these bytes are the live copy's first line and the cast's first output.
	if _, err := io.ReadFull(pipe, got); err != nil || string(got) != want {
		t.Fatalf("before release: got %q (err %v), want %q; stderr %q", got, err, want, stderr.String())
	}
	if err := pipe.(io.Closer).Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	finishRec(t, c, stderr)
	if b, err := os.ReadFile(filepath.Join(outDir, "run-1.cast")); err != nil || !strings.Contains(string(b), "second") {
		t.Fatalf("delivered cast = %q (err %v), want the whole cast; stderr %q", b, err, stderr.String())
	}
}

// On the plain-log path, a task that exits non-zero with stdout and stderr both gone still runs to its end: wardyn-rec
// exits with the task's status, not a broken pipe's, and delivers the task's output.
func TestRun_StdoutAskedClosedStreamsKeepTaskExitStatus(t *testing.T) {
	outDir := t.TempDir()
	c := startClosedStreams(t, true, "-cast-dir", t.TempDir(), "-run", "run-1", "-asciinema", "definitely-not-a-real-binary-xyz",
		"-out-dir", outDir, "--", "sh", "-c", "printf done; exit 7")
	var ee *exec.ExitError
	if err := c.Wait(); !errors.As(err, &ee) || ee.ExitCode() != 7 {
		t.Fatalf("wardyn-rec child exit = %v, want status 7", err)
	}
	if b, err := os.ReadFile(filepath.Join(outDir, "run-1.log")); err != nil || string(b) != "done" {
		t.Fatalf("delivered log = %q (err %v), want the task's output", b, err)
	}
}

// Under -recording-only nothing the agent writes reaches stdout or stderr, whatever WARDYN_REC_STDOUT asks: the
// delivered recording alone holds it, on the asciinema path and on the plain-log fallback.
func TestRun_RecordingOnlyKeepsStdoutAndStderrEmpty(t *testing.T) {
	for _, tc := range []struct{ name, asciinema, agent, want string }{
		{"asciinema", "", "true", "first"},
		{"log fallback", "definitely-not-a-real-binary-xyz", "printf 'hello\\n'; printf 'oops\\n' >&2", "hello\noops\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bin := tc.asciinema
			if bin == "" {
				bin = writeCopyStub(t)
			}
			outDir := t.TempDir()
			c, pipe, stderr := startRec(t, []string{types.RecorderStdoutEnv + "=1"},
				"-recording-only", "-cast-dir", t.TempDir(), "-run", "run-1", "-asciinema", bin,
				"-out-dir", outDir, "--", "sh", "-c", tc.agent)
			out, err := io.ReadAll(pipe)
			if err != nil {
				t.Fatal(err)
			}
			finishRec(t, c, stderr)
			if len(out) != 0 || strings.Contains(stderr.String(), "hello") || strings.Contains(stderr.String(), "oops") {
				t.Fatalf("stdout = %q, stderr = %q; want nothing of the agent's", out, stderr.String())
			}
			ext := ".cast"
			if tc.asciinema != "" {
				ext = ".log"
			}
			if b, err := os.ReadFile(filepath.Join(outDir, "run-1"+ext)); err != nil || !strings.Contains(string(b), tc.want) {
				t.Fatalf("recording = %q (%v), want it to hold %q", b, err, tc.want)
			}
		})
	}
}
