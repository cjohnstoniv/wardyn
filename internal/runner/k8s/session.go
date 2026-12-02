// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"slices"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/remotecommand"
	k8sexec "k8s.io/client-go/util/exec"
	"k8s.io/streaming/pkg/httpstream"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// attachShellScript mirrors docker session.go's attachShell script
// (tmux persistent session, bash fallback, sh last resort) but reshaped for
// k8s's exec subresource, which has no Env field: TERM/LANG/LC_ALL ride as
// shell-level `export` statements ahead of the chain instead of a separate
// Env list. Duplicated rather than hoisted, since docker's attachShell lives
// in a `//go:build docker` file this package cannot import — keep the two in
// lockstep if the shell chain ever changes.
var attachShellScript = attachShellScriptFor(false)

// attachShellScriptFor is the attach script for one role: an observer's tmux
// client carries ignore-size (runner.TmuxObserverAttachSh), a writer's does not.
func attachShellScriptFor(observer bool) string {
	return `export TERM=xterm-256color LANG=C.UTF-8 LC_ALL=C.UTF-8
if command -v tmux >/dev/null 2>&1; then ` + runner.TmuxAttachShFor(observer) + `; elif command -v bash >/dev/null 2>&1; then exec bash -i; else exec /bin/sh -i; fi`
}

// resolveExecContainer picks the Attach/ExecStream target: the ephemeral
// "wardyn-agent" exec container if Exec already added one (so the session
// shares the real task's environment), else the pod's main placeholder
// container.
func resolveExecContainer(pod *corev1.Pod) string {
	for _, ec := range pod.Spec.EphemeralContainers {
		if ec.Name == execContainerName {
			return execContainerName
		}
	}
	return mainContainerName
}

// execStreamContainer is ExecStream's target: resolveExecContainer's, except for an exec confined to one folder of
// the agent's (agentDir). Before the agent's exec container exists, that exec runs in the pod's main container, and the
// agent's container will mount only what the main container mounts (Exec): a folder on none of those mounts would be
// written where the agent never looks, so the exec is refused (ErrAgentDirNotMounted). Once the agent's exec container
// has ended, which the kubelet no longer runs anything in, the exec runs in the main container when the folder is on a
// volume the two share. Anywhere else the main container shows its own filesystem, not the agent's, so the exec is
// refused (ErrAgentDirUnshared).
func execStreamContainer(pod *corev1.Pod, agentDir string) (string, error) {
	container := resolveExecContainer(pod)
	if container == mainContainerName && agentDir != "" && !mountedInMain(pod, agentDir) {
		return "", runner.ErrAgentDirNotMounted
	}
	if container != execContainerName || agentDir == "" || !agentContainerEnded(pod) {
		return container, nil
	}
	if !sharedWithMain(pod, agentDir) {
		return "", runner.ErrAgentDirUnshared
	}
	return mainContainerName, nil
}

// mountedInMain reports whether dir is on one of the main container's volume mounts, which Exec copies onto the
// agent's exec container, so what is written there before the agent starts is what the agent sees.
func mountedInMain(pod *corev1.Pod, dir string) bool {
	dir = path.Clean(dir)
	if !path.IsAbs(dir) {
		return false
	}
	main, ok := findContainer(pod.Spec.Containers, mainContainerName)
	return ok && slices.ContainsFunc(main.VolumeMounts, func(m corev1.VolumeMount) bool {
		mp := path.Clean(m.MountPath)
		return dir == mp || strings.HasPrefix(dir, mp+"/")
	})
}

// agentContainerEnded reports whether the agent's exec container has terminated.
func agentContainerEnded(pod *corev1.Pod) bool {
	for _, cs := range pod.Status.EphemeralContainerStatuses {
		if cs.Name == execContainerName {
			return cs.State.Terminated != nil
		}
	}
	return false
}

// sharedWithMain reports whether dir, as the agent's exec container sees it, is on a volume the main container
// mounts at the same path: the deepest of the agent container's mounts that holds dir is also the main container's.
// A dir on none of them is the agent container's own filesystem, which no other container sees.
func sharedWithMain(pod *corev1.Pod, dir string) bool {
	dir = path.Clean(dir)
	if !path.IsAbs(dir) {
		return false
	}
	var deepest *corev1.VolumeMount
	for i := range pod.Spec.EphemeralContainers {
		ec := &pod.Spec.EphemeralContainers[i]
		if ec.Name != execContainerName {
			continue
		}
		for j := range ec.VolumeMounts {
			m := &ec.VolumeMounts[j]
			mp := path.Clean(m.MountPath)
			if (dir == mp || strings.HasPrefix(dir, mp+"/")) && (deepest == nil || len(mp) > len(path.Clean(deepest.MountPath))) {
				deepest = m
			}
		}
	}
	main, ok := findContainer(pod.Spec.Containers, mainContainerName)
	if deepest == nil || !ok {
		return false
	}
	return slices.ContainsFunc(main.VolumeMounts, func(m corev1.VolumeMount) bool {
		return m.Name == deepest.Name && path.Clean(m.MountPath) == path.Clean(deepest.MountPath)
	})
}

// Attach opens a new interactive exec (attachShellScript, via the exec
// subresource — not k8s's native "attach" subresource, which targets a pod's
// existing main process rather than starting a fresh one). Mirrors docker's
// Attach: a distinct, human-owned stream, never registered as the tracked
// agent exec. INVARIANT 3: bounded by the sandbox's existing NetworkPolicy
// confinement — no new network path opens; the stream flows apiserver ->
// kubelet -> pod.
func (d *Driver) Attach(ctx context.Context, ref string, opts runner.AttachOptions) (runner.Session, error) {
	if strings.HasPrefix(ref, mcpNamePrefix) {
		return nil, errMCPNoShell
	}
	if ref == "" {
		return nil, errors.New("k8s: attach: empty sandbox ref")
	}
	ns, err := d.refNamespace(ctx, ref)
	if err != nil {
		return nil, fmt.Errorf("k8s: attach: %w", err)
	}
	pod, err := d.clientset.CoreV1().Pods(ns).Get(ctx, ref, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("k8s: attach: get pod %q: %w", ref, err)
	}
	container := resolveExecContainer(pod)

	exec, err := d.newExecutor(ns, ref, container, []string{"/bin/sh", "-c", attachShellScriptFor(opts.Observer)}, true, true)
	if err != nil {
		return nil, err
	}
	stream := newK8sStream(ctx, exec, true)
	if opts.Cols > 0 && opts.Rows > 0 {
		_ = stream.resize(opts.Cols, opts.Rows) // seed the initial PTY size
	}
	// The exec connects in the background. Return only once it has produced its
	// first bytes or ended, so ctx (the caller's prepare timeout) bounds a hung
	// apiserver or kubelet upgrade instead of leaving a ready-looking session
	// whose stream never speaks.
	select {
	case <-stream.ready:
	case <-ctx.Done():
		_ = stream.close()
		return nil, fmt.Errorf("k8s: attach: exec did not connect: %w", ctx.Err())
	}
	select {
	case <-stream.done:
		if stream.exitErr != nil {
			return nil, stream.exitErr
		}
	default:
	}
	return &k8sSession{stream: stream}, nil
}

// k8sSession is the runner.Session backed by a k8sStream over the exec
// subresource with TTY semantics (stdout carries the merged PTY stream).
type k8sSession struct{ stream *k8sStream }

var _ runner.Session = (*k8sSession)(nil)

func (s *k8sSession) Read(p []byte) (int, error)  { return s.stream.stdoutR.Read(p) }
func (s *k8sSession) Write(p []byte) (int, error) { return s.stream.stdinW.Write(p) }

func (s *k8sSession) Resize(_ context.Context, cols, rows uint16) error {
	return s.stream.resize(cols, rows)
}

// Close tears down ONLY this exec stream — never the sandbox, the agent, or
// any sidecar.
func (s *k8sSession) Close() error { return s.stream.close() }

// ExecStream launches spec.Argv inside ref as a fresh, streamable exec via
// the exec subresource — repeatable against the same ref, unlike Exec's
// one-shot ephemeral container. Env rides the same shell-export prefix trick
// Attach uses only when spec.Env is non-empty, so the common case runs argv
// directly with no shell dependency in the target image.
func (d *Driver) ExecStream(ctx context.Context, ref string, spec runner.ExecSpec) (*runner.ExecSession, error) {
	if strings.HasPrefix(ref, mcpNamePrefix) {
		return nil, errMCPNoShell
	}
	if len(spec.Argv) == 0 {
		return nil, errors.New("k8s: exec stream: empty argv")
	}
	ns, err := d.refNamespace(ctx, ref)
	if err != nil {
		return nil, fmt.Errorf("k8s: exec stream: %w", err)
	}
	pod, err := d.clientset.CoreV1().Pods(ns).Get(ctx, ref, metav1.GetOptions{})
	if err != nil {
		return nil, sandboxGoneErr(fmt.Errorf("k8s: exec stream: get pod %q: %w", ref, err))
	}
	container, err := execStreamContainer(pod, spec.AgentDir)
	if err != nil {
		return nil, fmt.Errorf("k8s: exec stream: %w", err)
	}

	cmd := spec.Argv
	if len(spec.Env) > 0 {
		cmd = []string{"/bin/sh", "-c", envWrapScript(spec.Env, spec.Argv)}
	}

	var stream *k8sStream
	var stdin io.WriteCloser
	if spec.TTY {
		exec, err := d.newExecutor(ns, ref, container, cmd, true, true)
		if err != nil {
			return nil, err
		}
		stream = newK8sStream(ctx, exec, true)
		stdin = stream.stdinW
		if spec.Cols > 0 && spec.Rows > 0 {
			_ = stream.resize(spec.Cols, spec.Rows)
		}
	} else {
		// Built before the one with a stdin, so a test seam that records the last build sees the stdin one.
		bare, err := d.newExecutor(ns, ref, container, cmd, false, false)
		if err != nil {
			return nil, err
		}
		withStdin, err := d.newExecutor(ns, ref, container, cmd, true, false)
		if err != nil {
			return nil, err
		}
		stream = newLazyStdinStream(ctx, withStdin, bare, execStdinDecisionWait)
		stdin = lazyStdin{stream}
	}

	// Present, never nil, so callers can read it uniformly without a TTY
	// check — mirrors docker's ExecStream.
	var stderr io.Reader = bytes.NewReader(nil)
	if stream.stderrR != nil {
		stderr = stream.stderrR
	}
	return &runner.ExecSession{
		Stdin:  stdin,
		Stdout: stream.stdoutR,
		Stderr: stderr,
		Resize: stream.resize,
		Wait:   stream.wait,
		Close:  stream.close,
	}, nil
}

// envWrapScript builds `export K='V' ...; exec 'argv0' 'argv1' ...` so
// exec-scoped env survives the exec subresource's lack of an Env field. Every
// value is single-quoted (the standard shQuote trick: an embedded quote is
// closed, backslash-escaped, and reopened), so values containing spaces,
// globs, or shell metacharacters pass through literally rather than
// executing.
func envWrapScript(env []string, argv []string) string {
	var b strings.Builder
	b.WriteString("export")
	for _, kv := range env {
		b.WriteByte(' ')
		if i := strings.IndexByte(kv, '='); i >= 0 {
			b.WriteString(kv[:i+1])
			b.WriteString(shQuote(kv[i+1:]))
		} else {
			b.WriteString(shQuote(kv)) // malformed (no '='): pass through quoted, harmless
		}
	}
	b.WriteString("; exec")
	for _, a := range argv {
		b.WriteByte(' ')
		b.WriteString(shQuote(a))
	}
	return b.String()
}

func shQuote(s string) string { return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'" }

// newExecutor builds the exec-subresource request and wraps it in a
// websocket-primary/SPDY-fallback Executor, the same recipe kubectl exec
// uses. Defers to d.execFactory when set (the test seam) so Attach/ExecStream
// can be driven end to end against a fake remotecommand.Executor: the fake
// clientset backs Pods().Get for container resolution but has no HTTP server
// behind it for the exec subresource itself, so a real dial from a test would
// just fail to connect.
func (d *Driver) newExecutor(ns, podName, container string, cmd []string, stdin, tty bool) (remotecommand.Executor, error) {
	if d.execFactory != nil {
		return d.execFactory(podName, container, cmd, stdin, tty)
	}
	req := d.clientset.CoreV1().RESTClient().Post().
		Namespace(ns).
		Resource("pods").
		Name(podName).
		SubResource("exec").
		VersionedParams(&corev1.PodExecOptions{
			Container: container,
			Command:   cmd,
			Stdin:     stdin,
			Stdout:    true,
			Stderr:    !tty, // TTY merges stderr onto stdout; no separate stream to request
			TTY:       tty,
		}, scheme.ParameterCodec)

	spdyExec, err := remotecommand.NewSPDYExecutor(d.restConfig, http.MethodPost, req.URL())
	if err != nil {
		return nil, fmt.Errorf("k8s: build spdy executor: %w", err)
	}
	wsExec, err := remotecommand.NewWebSocketExecutor(d.restConfig, http.MethodGet, req.URL().String())
	if err != nil {
		return nil, fmt.Errorf("k8s: build websocket executor: %w", err)
	}
	exec, err := remotecommand.NewFallbackExecutor(wsExec, spdyExec, func(err error) bool {
		return httpstream.IsUpgradeFailure(err) || httpstream.IsHTTPSProxyError(err)
	})
	if err != nil {
		return nil, fmt.Errorf("k8s: build fallback executor: %w", err)
	}
	return exec, nil
}

// sandboxGoneErr marks err runner.ErrSandboxGone when it says the pod or its
// container no longer exists: the apiserver's NotFound on the pod, or the
// kubelet's "container not found" / "pod not found" that the exec upgrade
// answers with (an InternalError carrying only text) when a finished run's pod
// is torn down under the read. Any other err comes back unchanged.
func sandboxGoneErr(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	if apierrors.IsNotFound(err) || strings.Contains(msg, "container not found") || strings.Contains(msg, "pod not found") {
		return fmt.Errorf("%w: %w", runner.ErrSandboxGone, err)
	}
	return err
}

// k8sStream bridges remotecommand's push-based StreamWithContext (an
// io.Reader/io.Writer trio, blocking until the exec ends) to the pull-based
// io.Reader/io.WriteCloser shapes runner.Session and runner.ExecSession need
// — an io.Pipe per direction, fed by one background goroutine, mirroring how
// docker's ExecStream bridges its hijacked connection via stdcopy.
type k8sStream struct {
	stdinR  *io.PipeReader
	stdinW  *io.PipeWriter
	stdoutR *io.PipeReader
	stdoutW *io.PipeWriter
	stderrR *io.PipeReader // nil when tty (PTY semantics merge stderr onto stdout)
	stderrW *io.PipeWriter
	tty     bool
	sizeQ   *termSizeQueue
	ctx     context.Context
	cancel  context.CancelFunc
	done    chan struct{}
	// ready closes when the exec has written its first output byte or ended,
	// whichever comes first: the point where Attach knows the stream connected.
	ready     chan struct{}
	readyOnce sync.Once

	// startOnce starts the exec, or ends a stream closed before it started. withStdin and bare are the
	// executors a lazy stream picks between (bare is nil on a stream that starts at once), and decide is
	// the timer that starts a lazy stream with its stdin once execStdinDecisionWait has passed.
	startOnce       sync.Once
	withStdin, bare remotecommand.Executor
	decide          *time.Timer

	// Set once, before done closes; safe to read after <-done (happens-before
	// via the channel).
	exitCode int
	exitErr  error
}

// execStdinDecisionWait is how long a lazy stream waits for its caller to write to stdin or close it
// before it starts the exec with a stdin anyway, so a caller that only reads still gets its output.
const execStdinDecisionWait = time.Second

// newK8sStream starts the background goroutine and returns immediately; the
// exec begins connecting asynchronously.
func newK8sStream(ctx context.Context, exec remotecommand.Executor, tty bool) *k8sStream {
	s := makeK8sStream(ctx, tty)
	s.withStdin = exec
	s.start(true)
	return s
}

// newLazyStdinStream is a non-TTY exec stream that starts only once its caller has shown whether it
// sends input: the first stdin write starts withStdin, a stdin close before any write starts bare (the
// exec gets no stdin at all), and Wait, or wait elapsing first, starts withStdin. A process given no
// stdin reads end of file at once, as it would from a closed empty one, but no close is ever sent for
// it: Kata 3.32's shim (virtcontainers/iostream.go) keeps one closed flag for an exec's stdin, stdout
// and stderr, so once a stdin close reaches it, every later stdout and stderr read fails and the output
// still to come is lost. An exec a caller writes to then closes still loses what follows the close
// under Kata, past the reads already waiting.
func newLazyStdinStream(ctx context.Context, withStdin, bare remotecommand.Executor, wait time.Duration) *k8sStream {
	s := makeK8sStream(ctx, false)
	s.withStdin, s.bare = withStdin, bare
	s.decide = time.AfterFunc(wait, func() { s.start(true) })
	return s
}

func makeK8sStream(ctx context.Context, tty bool) *k8sStream {
	s := &k8sStream{tty: tty, sizeQ: newTermSizeQueue(), done: make(chan struct{}), ready: make(chan struct{})}
	s.stdinR, s.stdinW = io.Pipe()
	s.stdoutR, s.stdoutW = io.Pipe()
	if !tty {
		s.stderrR, s.stderrW = io.Pipe()
	}
	s.ctx, s.cancel = context.WithCancel(ctx)
	return s
}

// start runs the exec once, with a stdin or (bare is set) without one; a second call does nothing.
func (s *k8sStream) start(stdin bool) {
	s.startOnce.Do(func() {
		if s.decide != nil {
			s.decide.Stop()
		}
		exec := s.withStdin
		if !stdin && s.bare != nil {
			exec = s.bare
		} else {
			stdin = true
		}
		go s.run(exec, stdin)
	})
}

func (s *k8sStream) run(exec remotecommand.Executor, stdin bool) {
	opts := remotecommand.StreamOptions{
		Stdout:            readySignal{s.stdoutW, s.markReady},
		Tty:               s.tty,
		TerminalSizeQueue: s.sizeQ,
	}
	if stdin {
		opts.Stdin = s.stdinR
	}
	if !s.tty {
		opts.Stderr = s.stderrW
	}
	err := exec.StreamWithContext(s.ctx, opts)

	var code int
	var streamErr error
	if err != nil {
		var codeErr k8sexec.CodeExitError
		if errors.As(err, &codeErr) {
			code = codeErr.Code
		} else {
			streamErr = sandboxGoneErr(err)
		}
	}
	s.end(code, streamErr)
}

// end records the exec's exit and closes the output pipes (a nil err reads as io.EOF), then done.
func (s *k8sStream) end(code int, err error) {
	s.exitCode, s.exitErr = code, err
	_ = s.stdoutW.CloseWithError(err)
	if s.stderrW != nil {
		_ = s.stderrW.CloseWithError(err)
	}
	close(s.done)
	s.markReady()
}

func (s *k8sStream) markReady() { s.readyOnce.Do(func() { close(s.ready) }) }

// readySignal passes writes to w, calling signal before the first one: the pipe
// write blocks until the session's reader takes it, which happens only after
// Attach has returned, so the signal has to come first.
type readySignal struct {
	w      io.Writer
	signal func()
}

func (r readySignal) Write(p []byte) (int, error) {
	r.signal()
	return r.w.Write(p)
}

// lazyStdin is a lazy stream's ExecSession.Stdin: a write starts the exec with a stdin, and a close
// before any write starts it with none, then both act on the stream's stdin pipe. A write after a
// close fails on the closed pipe either way.
type lazyStdin struct{ s *k8sStream }

func (l lazyStdin) Write(p []byte) (int, error) {
	l.s.start(true)
	return l.s.stdinW.Write(p)
}

func (l lazyStdin) Close() error {
	l.s.start(false)
	return l.s.stdinW.Close()
}

// wait blocks until the exec ends and returns its exit code (0 with a
// non-nil err on a genuine stream failure, e.g. a dropped connection —
// mirrors docker's pollExecExit contract). A lazy stream not started yet
// starts with its stdin, as a caller that waits without closing stdin expects.
func (s *k8sStream) wait() (int, error) {
	s.start(true)
	<-s.done
	return s.exitCode, s.exitErr
}

// resize pushes a new terminal size; degenerate sizes are ignored rather than
// erroring the stream (mirrors docker's Resize).
func (s *k8sStream) resize(cols, rows uint16) error {
	if cols == 0 || rows == 0 {
		return nil
	}
	s.sizeQ.push(cols, rows)
	return nil
}

// close cancels the streaming context (which unwinds StreamWithContext) and
// half-closes stdin. It tears down ONLY this exec stream, never the sandbox.
// A lazy stream closed before it started never starts: it ends as a cut
// stream, with no exec made.
func (s *k8sStream) close() error {
	s.cancel()
	s.startOnce.Do(func() {
		if s.decide != nil {
			s.decide.Stop()
		}
		s.end(0, context.Canceled)
	})
	_ = s.stdinW.Close()
	s.sizeQ.stop()
	return nil
}

// termSizeQueue is a remotecommand.TerminalSizeQueue backed by a buffered
// channel: only the latest pushed size matters, so push drops any
// not-yet-consumed size before enqueueing the new one. stop signals Next to
// return nil (the TerminalSizeQueue "monitoring has stopped" contract)
// without ever closing the data channel — push must stay panic-safe even
// under a concurrent close (Resize and Close can race from different
// goroutines), which closing q.ch outright would not be.
type termSizeQueue struct {
	ch        chan remotecommand.TerminalSize
	done      chan struct{}
	closeOnce sync.Once
}

func newTermSizeQueue() *termSizeQueue {
	return &termSizeQueue{ch: make(chan remotecommand.TerminalSize, 1), done: make(chan struct{})}
}

func (q *termSizeQueue) Next() *remotecommand.TerminalSize {
	select {
	case sz := <-q.ch:
		return &sz
	case <-q.done:
		return nil
	}
}

func (q *termSizeQueue) push(cols, rows uint16) {
	sz := remotecommand.TerminalSize{Width: cols, Height: rows}
	select {
	case <-q.ch: // drop a stale, not-yet-consumed size
	default:
	}
	select {
	case q.ch <- sz:
	case <-q.done:
	default:
	}
}

func (q *termSizeQueue) stop() { q.closeOnce.Do(func() { close(q.done) }) }
