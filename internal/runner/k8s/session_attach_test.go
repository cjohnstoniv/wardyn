// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/tools/remotecommand"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// fakeExecutor is the test double Driver.execFactory hands back instead of a
// real SPDY/WebSocket executor (which would dial an apiserver the fake
// clientset never runs). It records newExecutor's own call args
// (podName/container/cmd/stdin/tty) AND, separately, the remotecommand.
// StreamOptions the k8sStream goroutine actually builds when it runs — the
// two are distinct facts about distinct call sites, so a test can pin each on
// its own.
type fakeExecutor struct {
	podName, container string
	cmd                []string
	stdinArg, ttyArg   bool

	mu        sync.Mutex
	started   bool
	gotTTY    bool
	gotStdin  bool
	gotStdout bool
	gotStderr bool
	resizes   chan remotecommand.TerminalSize
	silent    bool // true: never write output, like an exec upgrade that hangs
}

func newFakeExecutor() *fakeExecutor {
	return &fakeExecutor{resizes: make(chan remotecommand.TerminalSize, 8)}
}

// execFactory is a Driver.execFactory value bound to this fake.
func (f *fakeExecutor) execFactory(podName, container string, cmd []string, stdin, tty bool) (remotecommand.Executor, error) {
	f.podName, f.container, f.cmd, f.stdinArg, f.ttyArg = podName, container, cmd, stdin, tty
	return f, nil
}

func (f *fakeExecutor) StreamWithContext(ctx context.Context, opts remotecommand.StreamOptions) error {
	f.mu.Lock()
	f.started = true
	f.gotTTY = opts.Tty
	f.gotStdin = opts.Stdin != nil
	f.gotStdout = opts.Stdout != nil
	f.gotStderr = opts.Stderr != nil
	f.mu.Unlock()

	// Drain the size queue for as long as the stream is "connected", the same
	// way a real executor would forward TerminalSize events — so Resize
	// (which pushes into k8sStream.sizeQ) is observable from outside.
	if opts.TerminalSizeQueue != nil {
		go func() {
			for {
				sz := opts.TerminalSizeQueue.Next()
				if sz == nil {
					return
				}
				select {
				case f.resizes <- *sz:
				case <-ctx.Done():
					return
				}
			}
		}()
	}

	if !f.silent && opts.Stdout != nil {
		go func() { _, _ = opts.Stdout.Write([]byte("$ ")) }() // the shell's first output
	}
	<-ctx.Done() // "connected" until Close cancels the stream context
	return nil
}

func (f *fakeExecutor) Stream(opts remotecommand.StreamOptions) error {
	return f.StreamWithContext(context.Background(), opts)
}

func (f *fakeExecutor) snapshot() (tty, stdin, stdout, stderr bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.gotTTY, f.gotStdin, f.gotStdout, f.gotStderr
}

func (f *fakeExecutor) waitStarted(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		f.mu.Lock()
		started := f.started
		f.mu.Unlock()
		if started {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("fakeExecutor.StreamWithContext never started")
}

// TestAttach_RejectsEmptyRef pins Attach("") erroring before any pod lookup.
func TestAttach_RejectsEmptyRef(t *testing.T) {
	d, _ := newTestDriver(t, Config{})
	if _, err := d.Attach(context.Background(), "", runner.AttachOptions{}); err == nil {
		t.Error("Attach with empty ref must error")
	}
}

// TestAttach_MissingPodProducesGetPodSentence pins the wording Attach uses
// when the sandbox ref names no pod: callers (and operators reading logs)
// key off "get pod" to tell this apart from other Attach failures.
func TestAttach_MissingPodProducesGetPodSentence(t *testing.T) {
	d, _ := newTestDriver(t, Config{})
	_, err := d.Attach(context.Background(), "does-not-exist", runner.AttachOptions{})
	if err == nil {
		t.Fatal("Attach against a missing pod must error")
	}
	if !strings.Contains(err.Error(), "get pod") {
		t.Errorf("Attach error = %q, want it to contain the %q sentence", err.Error(), "get pod")
	}
}

// TestAttach_ResolveExecContainerPicksAgentWhenEphemeralExists pins
// resolveExecContainer's choice directly (no Driver involved): the ephemeral
// "wardyn-agent" exec container when Exec has already added one, else the
// pod's main placeholder container.
func TestAttach_ResolveExecContainerPicksAgentWhenEphemeralExists(t *testing.T) {
	withEphemeral := &corev1.Pod{Spec: corev1.PodSpec{
		EphemeralContainers: []corev1.EphemeralContainer{
			{EphemeralContainerCommon: corev1.EphemeralContainerCommon{Name: execContainerName}},
		},
	}}
	if got := resolveExecContainer(withEphemeral); got != execContainerName {
		t.Errorf("resolveExecContainer with an ephemeral %q container = %q, want %q", execContainerName, got, execContainerName)
	}

	noEphemeral := &corev1.Pod{}
	if got := resolveExecContainer(noEphemeral); got != mainContainerName {
		t.Errorf("resolveExecContainer with no ephemeral container = %q, want %q", got, mainContainerName)
	}
}

// Attach opens in the agent's container while it runs and is refused once it has ended, with no exec started: the main
// container shows other files and processes than the agent's.
func TestAttach_RefusedOnceTheAgentsContainerEnded(t *testing.T) {
	d, cs := newTestDriver(t, Config{})
	fe := newFakeExecutor()
	d.execFactory = fe.execFactory
	if _, err := d.Attach(context.Background(), agentDirPod(t, d, cs, agentEnded), runner.AttachOptions{}); !errors.Is(err, errAttachAgentEnded) || fe.container != "" {
		t.Fatalf("Attach = %v in container %q, want errAttachAgentEnded and no exec", err, fe.container)
	}
	sess, err := d.Attach(context.Background(), agentDirPod(t, d, cs, agentRunning), runner.AttachOptions{})
	if err != nil {
		t.Fatalf("Attach while the agent runs: %v", err)
	}
	defer sess.Close()
	if fe.container != execContainerName {
		t.Errorf("exec container = %q, want %q", fe.container, execContainerName)
	}
}

// TestAttach_ShellScriptKeepsFallbackChainAndTermExport pins the parts of
// attachShellScript that are spelled out here, NOT built from the script itself
// (or from any shared constant the production code also uses) — a test that
// compared the constant to a value derived from the constant would keep passing
// even if the tmux/bash/sh chain or the TERM export were deleted, per issue
// #130's warning. The tmux branch's own content (version gate and settings
// chain) is pinned in internal/runner and must be embedded verbatim.
func TestAttach_ShellScriptKeepsFallbackChainAndTermExport(t *testing.T) {
	const head = `export TERM=xterm-256color LANG=C.UTF-8 LC_ALL=C.UTF-8
if command -v tmux >/dev/null 2>&1; then `
	const tail = `; elif command -v bash >/dev/null 2>&1; then exec bash -i; else exec /bin/sh -i; fi`
	if !strings.HasPrefix(attachShellScript, head) || !strings.HasSuffix(attachShellScript, tail) {
		t.Errorf("attachShellScript =\n%s\nwant prefix\n%s\nand suffix\n%s", attachShellScript, head, tail)
	}
	if !strings.Contains(attachShellScript, runner.TmuxAttachSh) {
		t.Error("attachShellScript does not embed runner.TmuxAttachSh")
	}
}

// TestAttach_ExecSemanticsResizeAndClose drives Attach end to end through the
// execFactory seam: no live cluster, the fake clientset backs the pod Get and
// the fakeExecutor stands in for the SPDY/WebSocket exec. Pins the exec
// semantics (TTY on, stdin on, stderr off — read from the recorded
// StreamOptions the k8sStream goroutine actually builds, never compared
// against the code's own choice), that Resize reaches the terminal size
// queue, and that Close is idempotent.
func TestAttach_ExecSemanticsResizeAndClose(t *testing.T) {
	d, cs := newTestDriver(t, Config{})
	runID := uuid.New()
	ref := createAgentPodFixture(t, cs, runID, "wardyn/agent-claude:local", nil)

	fe := newFakeExecutor()
	d.execFactory = fe.execFactory

	sess, err := d.Attach(context.Background(), ref, runner.AttachOptions{Cols: 80, Rows: 24})
	if err != nil {
		t.Fatalf("Attach: %v", err)
	}

	// newExecutor's own call args: resolved against the recorded argv, never
	// attachShellScript compared to itself.
	if fe.podName != ref {
		t.Errorf("executor podName = %q, want %q", fe.podName, ref)
	}
	if fe.container != mainContainerName {
		t.Errorf("executor container = %q, want %q (no ephemeral exec container exists yet)", fe.container, mainContainerName)
	}
	wantCmd := []string{"/bin/sh", "-c", attachShellScript}
	if !slices.Equal(fe.cmd, wantCmd) {
		t.Errorf("executor cmd = %v, want %v", fe.cmd, wantCmd)
	}
	if !fe.stdinArg || !fe.ttyArg {
		t.Errorf("newExecutor(stdin=%v, tty=%v), want both true", fe.stdinArg, fe.ttyArg)
	}

	fe.waitStarted(t)
	tty, stdin, stdout, stderr := fe.snapshot()
	if !tty || !stdin || !stdout || stderr {
		t.Errorf("StreamOptions = {Tty:%v Stdin:%v Stdout:%v Stderr:%v}, want {true true true false}", tty, stdin, stdout, stderr)
	}

	// Attach seeds the initial PTY size from AttachOptions.
	select {
	case sz := <-fe.resizes:
		if sz.Width != 80 || sz.Height != 24 {
			t.Errorf("initial size = %+v, want 80x24", sz)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("initial resize never reached the size queue")
	}

	if err := sess.Resize(context.Background(), 120, 40); err != nil {
		t.Errorf("Resize: %v", err)
	}
	select {
	case sz := <-fe.resizes:
		if sz.Width != 120 || sz.Height != 40 {
			t.Errorf("resize = %+v, want 120x40", sz)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Resize never reached the size queue")
	}

	if err := sess.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	if err := sess.Close(); err != nil {
		t.Errorf("second Close must be idempotent, got %v", err)
	}
}

// A Kubernetes exec connects in the background, so Attach must not report a
// session until the stream has spoken: with a hung upgrade it returns only when
// its context ends, and the stream it started is closed.
func TestAttach_WaitsForTheExecToConnect(t *testing.T) {
	d, cs := newTestDriver(t, Config{})
	ref := createAgentPodFixture(t, cs, uuid.New(), "wardyn/agent-claude:local", nil)
	fe := newFakeExecutor()
	fe.silent = true
	d.execFactory = fe.execFactory

	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	start := time.Now()
	sess, err := d.Attach(ctx, ref, runner.AttachOptions{Cols: 80, Rows: 24})
	if err == nil {
		_ = sess.Close()
		t.Fatal("Attach returned a session for an exec that never connected")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("Attach err = %v, want the context deadline", err)
	}
	if time.Since(start) < 100*time.Millisecond {
		t.Errorf("Attach returned after %v, before its context ended", time.Since(start))
	}
}

// An exec that fails while connecting is an Attach error, not a session whose
// reads fail later.
func TestAttach_ExecThatFailsToConnectIsAnError(t *testing.T) {
	d, cs := newTestDriver(t, Config{})
	ref := createAgentPodFixture(t, cs, uuid.New(), "wardyn/agent-claude:local", nil)
	d.execFactory = func(string, string, []string, bool, bool) (remotecommand.Executor, error) {
		return errExecutor{errors.New("unable to upgrade connection: container not found")}, nil
	}
	if _, err := d.Attach(context.Background(), ref, runner.AttachOptions{}); !errors.Is(err, runner.ErrSandboxGone) {
		t.Errorf("Attach err = %v, want runner.ErrSandboxGone", err)
	}
}

// errExecutor is an executor whose stream fails the way an exec into a pod torn
// down under the read does.
type errExecutor struct{ err error }

func (e errExecutor) StreamWithContext(context.Context, remotecommand.StreamOptions) error {
	return e.err
}
func (e errExecutor) Stream(remotecommand.StreamOptions) error { return e.err }

// TestExecStream_SandboxGone: a pod that is gone, at the pod Get or on the exec
// upgrade ("container not found" is the kubelet's text, no typed error), is
// runner.ErrSandboxGone; any other stream failure is not.
func TestExecStream_SandboxGone(t *testing.T) {
	d, cs := newTestDriver(t, Config{})
	ref := createAgentPodFixture(t, cs, uuid.New(), "wardyn/agent-claude:local", nil)
	spec := runner.ExecSpec{Argv: []string{"true"}}

	if _, err := d.ExecStream(context.Background(), "no-such-pod", spec); !errors.Is(err, runner.ErrSandboxGone) {
		t.Errorf("ExecStream on a missing pod = %v, want runner.ErrSandboxGone", err)
	}

	for _, tc := range []struct {
		name string
		err  error
		gone bool
	}{
		{"container not found", errors.New(`Internal error occurred: unable to upgrade connection: container not found ("wardyn-agent")`), true},
		{"pod not found", errors.New("unable to upgrade connection: pod not found"), true},
		{"dropped connection", errors.New("websocket: close 1006 (abnormal closure)"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d.execFactory = func(string, string, []string, bool, bool) (remotecommand.Executor, error) {
				return errExecutor{tc.err}, nil
			}
			sess, err := d.ExecStream(context.Background(), ref, spec)
			if err != nil {
				t.Fatalf("ExecStream: %v", err)
			}
			defer sess.Close()
			_, werr := sess.Wait()
			if got := errors.Is(werr, runner.ErrSandboxGone); got != tc.gone {
				t.Errorf("Wait err = %v, ErrSandboxGone = %v, want %v", werr, got, tc.gone)
			}
			_, rerr := io.ReadAll(sess.Stdout)
			if got := errors.Is(rerr, runner.ErrSandboxGone); got != tc.gone {
				t.Errorf("Stdout err = %v, ErrSandboxGone = %v, want %v", rerr, got, tc.gone)
			}
		})
	}
}

// sendingExecutor is an exec whose process sends without end, and which returns its context's error once that
// context ends, as client-go's SPDY and WebSocket executors do while a copy is still parked.
type sendingExecutor struct{}

func (sendingExecutor) StreamWithContext(ctx context.Context, opts remotecommand.StreamOptions) error {
	go func() {
		chunk := []byte(strings.Repeat("x", 4096))
		for {
			if _, err := opts.Stdout.Write(chunk); err != nil {
				return
			}
		}
	}()
	<-ctx.Done()
	return ctx.Err()
}
func (e sendingExecutor) Stream(opts remotecommand.StreamOptions) error {
	return e.StreamWithContext(context.Background(), opts)
}

// TestExecStream_CloseEndsWaitWithStdoutUnread: a reader that stops reading a sending exec (the SSH forward whose
// channel refused a write) leaves the stream's copy parked on the unread pipe, so Wait can end only through Close.
// Close must end it.
func TestExecStream_CloseEndsWaitWithStdoutUnread(t *testing.T) {
	d, cs := newTestDriver(t, Config{})
	ref := createAgentPodFixture(t, cs, uuid.New(), "wardyn/agent-claude:local", nil)
	d.execFactory = func(string, string, []string, bool, bool) (remotecommand.Executor, error) {
		return sendingExecutor{}, nil
	}
	sess, err := d.ExecStream(context.Background(), ref, runner.ExecSpec{Argv: []string{"socat", "-", "TCP:127.0.0.1:9999"}})
	if err != nil {
		t.Fatalf("ExecStream: %v", err)
	}
	if _, err := io.ReadFull(sess.Stdout, make([]byte, 1024)); err != nil {
		t.Fatalf("read stdout: %v", err)
	}
	waited := make(chan error, 1)
	go func() { _, werr := sess.Wait(); waited <- werr }()
	select {
	case werr := <-waited:
		t.Fatalf("Wait returned before Close, with stdout unread: %v", werr)
	case <-time.After(100 * time.Millisecond):
	}
	if err := sess.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	select {
	case werr := <-waited:
		if !errors.Is(werr, context.Canceled) {
			t.Errorf("Wait after Close = %v, want the stream's cancel", werr)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Wait still blocked after Close with stdout unread")
	}
}
