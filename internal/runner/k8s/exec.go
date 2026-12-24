// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// byoiImagePrefix marks a BYOI (bring-your-own-image) run — mirrors
// internal/api/runs_dispatch.go's own `strings.HasPrefix(image, "wardyn-byoi/")`
// check. Re-derived here (not imported: internal/api is outside this
// package's build tag) so Exec can refuse it BEFORE creating any ephemeral
// container, entirely at the substrate seam.
const byoiImagePrefix = "wardyn-byoi/"

const (
	execWaitPollInterval = 1 * time.Second
	// execWaitMaxProbeErrors mirrors docker's waitMaxProbeErrors BUDGET
	// (~1 minute), not its raw number: docker polls at 200ms so 300 errors is
	// ~1 minute there; this package polls at 1s, so the same budget is 60.
	// A transient error is NOT "the agent exited" and must not surface as one.
	execWaitMaxProbeErrors = 60
)

// notFoundExitCode is what Wait reports when the pod vanishes without ever
// showing a terminated exec status ("pod NotFound is authoritative
// completion"). Non-zero (routes to FAILED, not a false COMPLETED): most of
// the time this is our own KillSandbox having already deleted the pod, so the
// run is already KILLED and this value is never written — but on the rarer
// path where the pod disappeared for some other reason (node drain, an
// external delete) while still RUNNING, reporting failure is the honest
// choice: Wardyn must never claim a vanished sandbox as a false success.
const notFoundExitCode = -1

// Exec launches the agent process as an ephemeral container named
// "wardyn-agent" (execContainerName) on the sandbox ref. THREE hard API facts
// drive this shape:
//   - the ephemeral container's OWN securityContext must carry the full
//     restricted set — Pod Security Standards admission checks ephemeral
//     containers, not just the pod;
//   - it must NOT set Resources — the apiserver rejects a resource request on
//     an ephemeral container (pod-level bounding only);
//   - ephemeral containers are ADD-ONLY, so this is one-shot per ref: a
//     second Exec and a BYOI image (refused before the first) both fail
//     closed with a clear error rather than a silent no-op or a stale id.
//
// Env is copied from the pod's existing main container spec (ephemeral
// containers inherit nothing), read from the live pod object, so this is
// restart-safe (no in-memory state).
func (d *Driver) Exec(ctx context.Context, ref string, argv []string) (string, error) {
	if strings.HasPrefix(ref, mcpNamePrefix) {
		return "", errMCPNoShell
	}
	if len(argv) == 0 {
		return "", errors.New("k8s: exec: empty argv")
	}
	ns, err := d.refNamespace(ctx, ref)
	if err != nil {
		return "", fmt.Errorf("k8s: exec: %w", err)
	}
	pod, err := d.clientset.CoreV1().Pods(ns).Get(ctx, ref, metav1.GetOptions{})
	if err != nil {
		return "", fmt.Errorf("k8s: exec: get pod %q: %w", ref, err)
	}
	// Under the agent-sandbox backend a gated pod is one its controller made again: the agent would
	// run in a pod Wardyn never checked.
	if d.cfg.AgentSandbox && agentPodGated(pod) {
		return "", fmt.Errorf("k8s: exec: %s", agentPodReplacedMessage)
	}

	main, ok := findContainer(pod.Spec.Containers, mainContainerName)
	if !ok {
		return "", fmt.Errorf("k8s: exec: sandbox %q has no %q container", ref, mainContainerName)
	}
	// BYOI refusal BEFORE any ephemeral container is created — see
	// errBYOIUnsupported's doc for why this must happen on the FIRST Exec
	// call, not merely the second.
	if strings.HasPrefix(main.Image, byoiImagePrefix) {
		return "", errBYOIUnsupported
	}
	for _, ec := range pod.Spec.EphemeralContainers {
		if ec.Name == execContainerName {
			return "", errSecondExec
		}
	}

	cmd, env := argv, main.Env
	recordingOnly := recordingOnlyPod(pod)
	if recordingOnly && !d.recordsPod(pod) { // unrecorded, the agent's stdout would be the container log itself
		return "", errRecordingOnlyUnrecorded
	}
	if d.recordsPod(pod) {
		runID := uuid.Nil
		if id, perr := uuid.Parse(pod.Labels[labelRun]); perr == nil {
			runID = id
		}
		cmd = recordCmd(runID, argv, recordingOnly)
		// The ephemeral container's stdout is its log, not a terminal: wardyn-rec copies what it records there and
		// copyExecLog reads it. A clone, so the main container's env is never appended to; last, so it wins a duplicate,
		// the image's own value included. A recording-only run's is "0": no copy, whatever the image or main.Env set.
		ask := "1"
		if recordingOnly {
			ask = "0"
		}
		env = append(slices.Clone(main.Env), corev1.EnvVar{Name: types.RecorderSealEnv, Value: ask}, corev1.EnvVar{Name: types.RecorderStdoutEnv, Value: ask})
	}
	if enforcedPod(pod) { // outermost: the policy is checked in this container before anything of the agent's runs
		cmd = enforceCmd(cmd)
	}
	podCopy := pod.DeepCopy()
	podCopy.Spec.EphemeralContainers = append(podCopy.Spec.EphemeralContainers, corev1.EphemeralContainer{
		EphemeralContainerCommon: corev1.EphemeralContainerCommon{
			Name:    execContainerName,
			Image:   main.Image,
			Command: cmd,
			Env:     env, // the main container's, copied (ephemeral containers inherit nothing), plus the recorder's ask
			// The user drive AND the disk budget's scratch volumes, read the
			// same way as Env — from the live pod. Ephemeral containers
			// inherit no mounts either, and the agent's real work happens
			// HERE, not in the idle main container: without this the
			// member's drive would be mounted into a container the agent
			// never touches, and ephemeralScratchVolumes would bound a
			// filesystem it doesn't write. Copying rather than rebuilding
			// keeps the two in step by construction (the apiserver refuses a
			// mount naming a volume the pod lacks). These two sources are the
			// only mounts here — spec.Mounts is refused outright by
			// CreateSandbox — and none may carry a subPath, which the
			// apiserver forbids on an ephemeral container:
			// TestCreateSandbox_NoMountCarriesASubPath pins it.
			VolumeMounts:    main.VolumeMounts,
			SecurityContext: execSecurityContext(&main),
			// Resources deliberately left zero-value: the apiserver rejects a
			// resource request on an ephemeral container.
		},
	})
	if _, err := d.clientset.CoreV1().Pods(ns).UpdateEphemeralContainers(ctx, ref, podCopy, metav1.UpdateOptions{}); err != nil {
		return "", fmt.Errorf("k8s: exec: add ephemeral container: %w", err)
	}
	// A recording-only run's output is read from its recording alone: its log is never copied.
	if w, ok := d.execOutputs.Load(ref); ok && !recordingOnly {
		endDrain := runner.BeginOutputDrain(w.(io.Writer))
		go func() { endDrain(d.followExecOutput(ns, ref, w.(io.Writer))) }()
	}
	return execContainerName, nil
}

// followExecOutput streams the agent exec container's log into w (the run's
// output tail) once the kubelet has started it, until it exits or the pod is
// deleted. Best-effort: a container that never starts, a pod that vanishes or
// a refused log read leaves the tail as far as it got. The log read needs
// `get` on pods/log in the runs namespace. It returns nil when the log was read
// to its end, or when there was none to read (the container never starts), and
// the error that cut the read short otherwise: the tail's owner reads that as
// an incomplete capture. A pod deleted before its log was read to its end,
// before the first read included, is errExecPodGone: the exec was accepted, so
// it may have run and written output. A container that has exited is
// read to its end without following, as RecoverOutput reads it, and a follow
// that ends early is resumed (execLogStream). A recorded exec's log is read
// through copyExecLog.
func (d *Driver) followExecOutput(ns, ref string, w io.Writer) error {
	ctx := context.Background()
	pods := d.clientset.CoreV1().Pods(ns)
	b := d.podBell(ns, ref)
	defer b.stop()
	runEnd, drop := d.execEnd(ref)
	defer drop()
	for errs := 0; ; {
		pod, err := pods.Get(ctx, ref, metav1.GetOptions{})
		if err != nil {
			if isNotFound(err) {
				return errExecPodGone
			}
			if errs++; errs >= execWaitMaxProbeErrors {
				return err
			}
			// A fixed interval, as Wait's: a ring of the pod's bell must not spend the error budget faster than one
			// failed read a second.
			time.Sleep(execWaitPollInterval)
			continue
		}
		errs = 0
		if execContainerNeverStarts(pod) {
			return nil
		}
		if !execContainerStarted(pod) {
			_ = b.sleep(ctx, execWaitPollInterval, podWatchLongResync)
			continue
		}
		follow := !execContainerTerminated(pod)
		rc, err := pods.GetLogs(ref, &corev1.PodLogOptions{Container: execContainerName, Follow: follow}).Stream(ctx)
		if err != nil {
			slog.Warn("wardynd: exec output tail: could not follow the agent's log", slog.String("ref", ref), slog.Any("err", err))
			return err
		}
		log := newExecLogStream(ctx, pods, ref, b, rc, follow, runEnd)
		defer log.close()
		err = copyExecLog(w, log, execRecorded(pod))
		switch {
		case errors.Is(err, errRecorderNoStdout):
			slog.Warn(noStdoutWarning, slog.String("ref", ref))
		case errors.Is(err, errRecorderCutShort), errors.Is(err, errExecLogMoved), errors.Is(err, errExecPodGone):
			slog.Warn("wardynd: exec output tail: "+err.Error(), slog.String("ref", ref))
		}
		return err
	}
}

// execEnd registers the channel Wait closes for ref (wakeExecCopy) and returns it, with the func that drops it once the
// copy is done.
func (d *Driver) execEnd(ref string) (<-chan struct{}, func()) {
	ch := make(chan struct{})
	d.execEnds.Store(ref, ch)
	return ch, func() { d.execEnds.CompareAndDelete(ref, ch) }
}

// wakeExecCopy closes the channel ref's log copy pauses on, if one is registered: Wait has seen the exec exit (or
// given up), so the copy's final read starts at once, inside its owner's drain wait. It needs no pod watch.
func (d *Driver) wakeExecCopy(ref string) {
	if ch, ok := d.execEnds.LoadAndDelete(ref); ok {
		close(ch.(chan struct{}))
	}
}

// execLogUnwatchedWait caps the pause between log reads while the pod watch is not live, below the 5 s its owner
// waits for the copy to end: no change of the pod ends the pause then, and a hop that ends every follow at once ends
// the watch too.
const execLogUnwatchedWait = 2 * time.Second

// execLogMaxFailedReads bounds the log reads in a row that cannot be opened, or that end in an error with nothing new
// read, before a read brings bytes beyond those already read or a followed read opens or stays open
// podWatchLongResync. Opening a read of an exited container's log, and replaying the bytes already read, ends none.
const execLogMaxFailedReads = 5

// errExecLogMoved is a log read again that no longer holds what was read from it before: the kubelet rotated it.
var errExecLogMoved = errors.New("k8s: the agent exec container's log no longer holds the output already read from it (the kubelet rotated it), so its copy cannot resume")

// errExecLogCut is a re-read of an exited container's log that ended before the bytes already read. A read cut there
// reads the same as a log the kubelet rotated, so it is read once more before the log is called moved.
var errExecLogCut = errors.New("k8s: the agent exec container's log read again ended before the output already read from it")

// errExecPodGone is a pod deleted after a log read ended and before its exited container's log was read to its end:
// what the agent wrote after that read may be missing.
var errExecPodGone = errors.New("k8s: the agent pod was deleted before its exec container's log was read to its end")

// execLogStream is the agent exec container's log as one stream, however many log reads it takes. A follow ends when
// the kubelet has read the log to its end after the container exited, but also when the API server, the kubelet or a
// hop between them closes or cuts it while the container runs on, as a follow with nothing to send for minutes can
// be. That end is not the log's: the log is read again from its start, and the bytes already read are skipped once
// their digest matches what was copied. It answers io.EOF only at the log's end: a read of the exited container's log
// that ended cleanly, or a read that ended once the recorder's closing line was copied (closed).
type execLogStream struct {
	ctx context.Context
	// logs opens a read of the exec container's log, followed or not; pod reads the agent pod.
	logs func(follow bool) (io.ReadCloser, error)
	pod  func() (*corev1.Pod, error)
	bell *podBell
	rc   io.ReadCloser
	// follow is whether rc follows the log; cut is how rc ended, once it has.
	follow bool
	cut    error
	// read counts the log's bytes read, and from the count when rc opened; sum is the digest of all of them.
	read, from int64
	sum        hash.Hash
	// failed counts the reads in a row that failed with nothing new read; wait is the pause before the next read,
	// doubled while reads bring nothing new and are not follows that stayed open podWatchLongResync, and opened is
	// when rc opened.
	failed int
	wait   time.Duration
	opened time.Time
	// short is whether the last read of an exited container's log ended before the bytes already read: once is a cut,
	// twice in a row, with no other read between, is a log that has moved.
	short bool
	// runEnd is closed when the run's Wait returns (wakeExecCopy); nil once it has ended a pause.
	runEnd <-chan struct{}
	// closed, which copyExecLog sets for a recorded exec, reports whether the recorder's closing line was copied.
	closed func() bool
}

// newExecLogStream is the log of the agent exec container in pods' pod ref, whose first read, rc, is open.
func newExecLogStream(ctx context.Context, pods corev1client.PodInterface, ref string, bell *podBell, rc io.ReadCloser, follow bool, runEnd <-chan struct{}) *execLogStream {
	return &execLogStream{
		ctx: ctx,
		logs: func(follow bool) (io.ReadCloser, error) {
			return pods.GetLogs(ref, &corev1.PodLogOptions{Container: execContainerName, Follow: follow}).Stream(ctx)
		},
		pod:  func() (*corev1.Pod, error) { return pods.Get(ctx, ref, metav1.GetOptions{}) },
		bell: bell, rc: rc, follow: follow, wait: execWaitPollInterval, opened: time.Now(), runEnd: runEnd,
		sum: sha256.New(),
	}
}

func (s *execLogStream) Read(p []byte) (int, error) {
	for {
		if s.cut == nil {
			n, err := s.rc.Read(p)
			s.took(p[:n])
			s.cut = err
			if n > 0 {
				return n, nil
			}
			if err == nil {
				continue
			}
		}
		if err := s.resume(); err != nil {
			return 0, err
		}
	}
}

func (s *execLogStream) close() { _ = s.rc.Close() }

func (s *execLogStream) took(b []byte) {
	s.read += int64(len(b))
	_, _ = s.sum.Write(b)
}

// resume opens the read after the one that ended (s.cut), past the bytes already read, or answers why there is none:
// io.EOF at the log's end, else the error that ends the copy.
func (s *execLogStream) resume() error {
	_ = s.rc.Close()
	clean := errors.Is(s.cut, io.EOF)
	if s.closed != nil && s.closed() || clean && !s.follow {
		return io.EOF
	}
	s.ended(s.read > s.from || s.follow && time.Since(s.opened) >= podWatchLongResync, clean)
	for errs := 0; ; {
		if s.failed >= execLogMaxFailedReads {
			return s.cut
		}
		// Not at once: an exited container shows on the pod a moment after its log ends, and the log keeps what a cut
		// follow has not read yet. After a failed pod read the wait is a fixed interval, as the follower's: a ring of
		// the pod's bell must not spend the error budget faster than one failed read a second.
		if errs > 0 {
			if err := s.sleepFixed(execWaitPollInterval); err != nil {
				return err
			}
		} else if err := s.pause(); err != nil {
			return err
		}
		pod, err := s.pod()
		switch {
		case isNotFound(err):
			return errExecPodGone
		case err != nil:
			if errs++; errs >= execWaitMaxProbeErrors {
				return err
			}
			continue
		}
		errs = 0
		err = s.open(!execContainerTerminated(pod))
		switch {
		case err == nil:
			return nil
		case errors.Is(err, errExecLogMoved):
			return err
		case errors.Is(err, io.EOF):
			s.ended(false, true) // a follow that ended before it caught up
		case errors.Is(err, errExecLogCut):
			// The read that confirms or clears the cut is not a failed read, so earlier failed opens cannot use up the
			// budget before it is made, and it waits no longer than a first read does: it must start inside the time
			// the run's output drain waits for the copy, whatever back-off earlier reads had built up. open ends it
			// with errExecLogMoved when it is cut again.
			s.cut = err
			s.wait = execWaitPollInterval
		default:
			s.cut = err
			s.ended(false, false)
		}
	}
}

// sleepFixed waits d, or until the copy's context ends.
func (s *execLogStream) sleepFixed(d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-s.ctx.Done():
		return s.ctx.Err()
	case <-t.C:
		return nil
	}
}

// pause waits before the next read: wait, at most execLogUnwatchedWait while the pod watch is not live, so reads that
// end at once are not made, and the log hashed again, every second. A change of the pod ends it early, as does, once,
// the end of the run's Wait (runEnd), so the final read starts at once.
func (s *execLogStream) pause() error {
	d := s.wait
	if s.bell.ns == nil || !s.bell.ns.live.Load() {
		d = min(d, execLogUnwatchedWait)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-s.ctx.Done():
		return s.ctx.Err()
	case <-s.bell.ring:
	case <-s.runEnd:
		s.runEnd = nil
	case <-t.C:
	}
	return nil
}

// ended counts a read that ended: one that brought bytes, or a followed read that stayed open podWatchLongResync or
// longer, resets the failed reads and the wait; any other doubles the wait, up to podWatchLongResync, and is a failed
// read when it ended in an error. Time spent open is progress only for a follow, which waits in silence for a
// running container's output: a read of an exited container's log that took as long and brought nothing new did not.
func (s *execLogStream) ended(progress, clean bool) {
	if progress {
		s.failed, s.wait = 0, execWaitPollInterval
		return
	}
	if !clean {
		s.failed++
	}
	s.wait = min(2*s.wait, podWatchLongResync)
}

// open starts a read of the log, following it or not, and skips the bytes already read once their digest matches
// what was copied; a followed read that opens ends the failed reads, but a read of an exited container's log does
// not: replaying the prefix is no progress, so only bytes beyond it (ended) reset the count, however long the read
// stayed open, and an exited log whose suffix always errors gives up after execLogMaxFailedReads. The kubelet keeps
// only a log's newest file after it rotates it, so an exited container's log shorter than what was copied has moved:
// nothing shows whether the copy reached its end. A read that ended during the skip may only have been cut, so the
// first such read is read again (errExecLogCut, which is not a failed read) and the second in a row is the log having
// moved.
func (s *execLogStream) open(follow bool) error {
	wasShort := s.short
	s.short = false // only a short read directly after a short read counts: any other outcome starts over
	rc, err := s.logs(follow)
	if err != nil {
		return err
	}
	again := sha256.New()
	_, err = io.CopyN(again, rc, s.read)
	switch {
	case err == nil && !bytes.Equal(again.Sum(nil), s.sum.Sum(nil)):
		err = errExecLogMoved
	case !follow && errors.Is(err, io.EOF):
		err = errExecLogCut
		if wasShort {
			err = errExecLogMoved
		}
		s.short = true
	}
	if err != nil {
		_ = rc.Close()
		return err
	}
	s.rc, s.follow, s.cut, s.from, s.opened = rc, follow, nil, s.read, time.Now()
	if follow {
		s.failed = 0
	}
	return nil
}

// execContainerNeverStarts reports whether the agent exec container sits in a
// Waiting reason that never resolves (execNeverStartedReasons): it has no log.
func execContainerNeverStarts(pod *corev1.Pod) bool {
	for _, cs := range pod.Status.EphemeralContainerStatuses {
		if cs.Name == execContainerName {
			return cs.State.Waiting != nil && execNeverStartedReasons[cs.State.Waiting.Reason]
		}
	}
	return false
}

// execContainerStarted reports whether the agent exec container has a log to
// read: it is running or has terminated. A Waiting reason that never resolves
// (execNeverStartedReasons) keeps it false; followExecOutput then polls until
// teardown deletes the pod.
func execContainerStarted(pod *corev1.Pod) bool {
	for _, cs := range pod.Status.EphemeralContainerStatuses {
		if cs.Name == execContainerName {
			return cs.State.Running != nil || cs.State.Terminated != nil
		}
	}
	return false
}

// findContainer returns the container named name, if present.
func findContainer(containers []corev1.Container, name string) (corev1.Container, bool) {
	for _, c := range containers {
		if c.Name == name {
			return c, true
		}
	}
	return corev1.Container{}, false
}

// recordCmd wraps argv with the recorder — mirrors docker's recordCmd, but
// simpler: k8s has no RecordingMount config (mounts are impossible on this
// substrate), so delivery is ALWAYS the masked brokered upload, never a
// shared-mount fallback. hostAliases + NO_PROXY + the agent NetworkPolicy
// already permit exactly this route (the agent's only egress peer is the
// proxy on 3128). castDir is a plain "/tmp", but WHAT that path resolves to
// depends on the run's disk budget: unlike docker (one container, one
// filesystem), an ephemeral container inherits no filesystem from the main
// container, so with no budget it writes to its OWN rootfs /tmp (the main
// container's idle-script /tmp/wardyn is not visible here). With disk_mib > 0
// the VolumeMounts copied from the main container carry
// ephemeralScratchVolumes' /tmp emptyDir, making /tmp ONE filesystem shared
// by every container of the SAME run only (an emptyDir lives and dies with
// its pod).
//
// runID mirrors docker's own tolerance for an unresolvable label: recording
// is best-effort, so a missing/corrupt wardyn.run-id label degrades to a
// local-only (never-uploaded) cast rather than failing Exec outright.
//
// The Command IS the bare recorder argv — no shell, no "is wardyn-rec on
// PATH" fallback. Exec calls this only when Config.Record is on; when off,
// Exec runs argv unwrapped and this function is never reached. While Record
// is on, an image that can't honour it must fail closed, not silently
// downgrade to unrecorded, the same fail-closed posture invariant 5
// (runner/substrate's package doc) requires everywhere else. An agent image
// on this substrate MUST ship wardyn-rec (image contract §3); one that
// doesn't fails Exec closed via the normal container-start error path
// (parity with docker). The conformance suite's own agent image
// (deploy/kind/Dockerfile.conformance-agent) exercises this path for real.
func recordCmd(runID uuid.UUID, argv []string, recordingOnly bool) []string {
	uploadURL := ""
	if runID != uuid.Nil {
		uploadURL = fmt.Sprintf("http://wardyn-proxy:%d/wardyn/v1/recordings/%s", runner.ProxyListenPort, runID)
	}
	cmd := runner.RecorderArgv("/tmp", "", uploadURL, runID, argv)
	if recordingOnly {
		// A wardyn-rec that predates the flag refuses it and runs nothing, rather than pass the output through.
		cmd = slices.Insert(cmd, 1, "-recording-only")
	}
	return cmd
}

// waitNoAgentPod is Wait's answer when the agent pod is not found. A governed run has no agent pod: its end is its
// governed pod's. Only a failed read of the governed namespaces is not an answer: it counts against errs like any
// probe error and done is false, so a read that failed once can never end a run that is still there.
func (d *Driver) waitNoAgentPod(ctx context.Context, ref string, errs *int) (code int, done bool, err error) {
	runID, perr := runIDFromAgentPodName(ref)
	if perr != nil || len(d.cfg.AdoptionNamespaces) == 0 {
		return notFoundExitCode, true, nil
	}
	gns, adopted, lerr := d.adoptedNamespace(ctx, runID)
	switch {
	case lerr != nil:
		if *errs++; *errs >= execWaitMaxProbeErrors {
			return 0, false, fmt.Errorf("k8s: exec wait: read governed namespaces (%d consecutive errors): %w", *errs, lerr)
		}
		return 0, false, nil
	case adopted:
		code, err = d.waitAdopted(ctx, gns, runID)
		return code, true, err
	}
	return notFoundExitCode, true, nil
}

// Wait blocks until the ephemeral exec Exec added terminates and returns its
// exit code. Restart-safe by construction: every poll reads live from the
// apiserver, carrying no in-memory exec-id map to lose across a wardynd
// restart (unlike docker's agentExecs map). Errors if Exec was never called for ref.
// When it returns, the log copy of ref starts its final read at once (wakeExecCopy).
func (d *Driver) Wait(ctx context.Context, ref string) (int, error) {
	defer d.wakeExecCopy(ref)
	// Each read is live from the apiserver. Between reads it sleeps on the pod's bell: a change of the pod wakes it at
	// once, and while the pod watch is live the timer is podWatchLongResync.
	ns, err := d.refNamespace(ctx, ref)
	if err != nil {
		return 0, fmt.Errorf("k8s: exec wait: %w", err)
	}
	b := d.podBell(ns, ref)
	defer b.stop()
	errs := 0
	for {
		pod, err := d.clientset.CoreV1().Pods(ns).Get(ctx, ref, metav1.GetOptions{})
		// ponytail: with the agent-sandbox backend on, each poll also reads the Sandbox for its images;
		// skip that while the pod's resourceVersion is unchanged if the read ever shows as load.
		replaced, deleting := false, false
		if err == nil && d.cfg.AgentSandbox {
			replaced, deleting, err = d.agentPodReplaced(ctx, ns, pod)
		}
		switch {
		case deleting:
			// Its Sandbox is being deleted or gone: read as the gone pod below is, so a run Wardyn's
			// own teardown already ended gets no second end, and one ended from outside fails.
			return notFoundExitCode, nil
		case replaced:
			return 0, fmt.Errorf("k8s: exec wait: %s", agentPodReplacedMessage)
		case err == nil:
			errs = 0
			if !slices.ContainsFunc(pod.Spec.EphemeralContainers, func(ec corev1.EphemeralContainer) bool { return ec.Name == execContainerName }) {
				return 0, fmt.Errorf("k8s: exec wait: no agent exec tracked for ref %q (Exec not called?)", ref)
			}
			if code, lost, err := d.enforceLost(ctx, ns, pod); err != nil { // kernel.enforce: the pod is torn down first
				return 0, fmt.Errorf("k8s: exec wait: %w", err)
			} else if lost {
				return code, nil
			}
			if st, done := terminalExecStatus(pod, execContainerName); done {
				if st.ExitCode != nil {
					return *st.ExitCode, nil
				}
				return notFoundExitCode, nil
			}
			for _, cs := range pod.Status.EphemeralContainerStatuses {
				if cs.Name != execContainerName {
					continue
				}
				// Fail closed on a Waiting status the platform will never
				// resolve on its own (terminalWaitingReasons) — the shape a
				// platform admission/policy engine or a missing
				// ephemeral-container feature produces: the container never
				// starts, so polling for Terminated would run out the ctx
				// deadline instead of ever returning. Without this, run.exec
				// still read success and the caller had no way to tell
				// "still starting" from "will never start".
				if w := cs.State.Waiting; w != nil && execNeverStartedReasons[w.Reason] {
					return 0, fmt.Errorf("k8s: exec wait: agent container never started (%s: %s): %w",
						w.Reason, w.Message, runner.ErrExecNeverStarted)
				}
				break
			}
			// Added but not yet terminated (Waiting/Running/no status yet): keep polling.
		case isNotFound(err):
			code, done, lerr := d.waitNoAgentPod(ctx, ref, &errs)
			if done || lerr != nil {
				return code, lerr
			}
		default:
			if errs++; errs >= execWaitMaxProbeErrors {
				return 0, fmt.Errorf("k8s: exec wait: get pod (%d consecutive errors): %w", errs, err)
			}
		}
		if errs > 0 { // an error is retried on the 1 s budget execWaitMaxProbeErrors counts; a ring must not spend it faster
			t := time.NewTimer(execWaitPollInterval)
			select {
			case <-ctx.Done():
				t.Stop()
				return 0, fmt.Errorf("k8s: exec wait: %w", ctx.Err())
			case <-t.C:
			}
			continue
		}
		resync := podWatchLongResync
		if d.cfg.AgentSandbox || enforcedPod(pod) {
			// With the agent-sandbox backend the verdict also rests on the Sandbox (agentPodReplaced), and under
			// kernel.enforce on the run's policy (enforceLost): a change of either rings no pod bell.
			resync = execWaitPollInterval
		}
		if err := b.sleep(ctx, execWaitPollInterval, resync); err != nil {
			return 0, fmt.Errorf("k8s: exec wait: %w", err)
		}
	}
}

// AgentStatus reports the agent's liveness restart-safely: it reads the
// ephemeral container's status straight from the apiserver on every call, so
// there is no in-memory state to lose across a wardynd restart. When
// agentExecID is "" (Exec never ran, or an exec-less path — none exists on
// this substrate today) it falls back to Status, where the pod is the agent.
func (d *Driver) AgentStatus(ctx context.Context, ref, agentExecID string) (runner.Status, error) {
	if agentExecID == "" {
		return d.Status(ctx, ref)
	}
	ns, err := d.refNamespace(ctx, ref)
	if err != nil {
		return runner.Status{}, fmt.Errorf("k8s: agent status: %w", err)
	}
	pod, err := d.clientset.CoreV1().Pods(ns).Get(ctx, ref, metav1.GetOptions{})
	if err != nil {
		if isNotFound(err) {
			return runner.Status{State: types.RunStopped, Message: "agent exec not found"}, nil
		}
		return runner.Status{}, fmt.Errorf("k8s: agent status: get pod: %w", err)
	}
	replacedSt, replaced, err := d.replacedPodStatus(ctx, ns, pod)
	if err != nil {
		return runner.Status{}, fmt.Errorf("k8s: agent status: %w", err)
	}
	if replaced {
		return replacedSt, nil
	}
	if st, done := terminalExecStatus(pod, agentExecID); done {
		return st, nil
	}
	for _, cs := range pod.Status.EphemeralContainerStatuses {
		if cs.Name != agentExecID {
			continue
		}
		if cs.State.Running != nil {
			return runner.Status{State: types.RunRunning}, nil
		}
		if w := cs.State.Waiting; w != nil {
			// Named, not just RunStarting: the one detail an operator has no
			// other way to see — whether the container is still legitimately
			// starting or stuck on a Reason that will never resolve.
			return runner.Status{State: types.RunStarting, Message: waitingMessage(w)}, nil
		}
		return runner.Status{State: types.RunStarting}, nil // no state populated yet
	}
	// Present in Spec but absent from Status is the pre-kubelet window: the
	// apiserver accepted the exec and the kubelet hasn't published its first
	// status yet. Reporting THAT terminal (nil error, so nothing retries)
	// would make sweepRunWatchers/reconcileWatch finalize a healthy
	// just-started run FAILED and tear its sandbox down — avoided here with
	// strictly better evidence available, since the pod Get succeeded. An
	// exec id absent from Spec was never exec'd against this pod; terminal
	// is the right answer there and stays.
	for _, ec := range pod.Spec.EphemeralContainers {
		if ec.Name == agentExecID {
			return runner.Status{State: types.RunStarting, Message: "agent exec accepted; kubelet has not started it yet"}, nil
		}
	}
	return runner.Status{State: types.RunStopped, Message: "agent exec not found"}, nil
}

// execFailure reads how a terminated exec container failed: OOMKilled only for the kubelet's own OOMKilled reason,
// ExitNonZero for any other non-zero exit, and "" for an exit 0. The wording is types.AgentExitReason.Hint's.
func execFailure(t *corev1.ContainerStateTerminated) types.AgentExitReason {
	switch {
	case t.Reason == "OOMKilled":
		return types.ExitOOMKilled
	case t.ExitCode != 0:
		return types.ExitNonZero
	}
	return ""
}

func terminalExecStatus(pod *corev1.Pod, execID string) (runner.Status, bool) {
	for _, cs := range pod.Status.EphemeralContainerStatuses {
		if cs.Name == execID && cs.State.Terminated != nil {
			code := int(cs.State.Terminated.ExitCode)
			st := runner.Status{State: types.RunStopped, ExitCode: &code}
			if why := execFailure(cs.State.Terminated); why != "" {
				hint := why.Hint(code)
				st.State, st.Message, st.FailureHint, st.ExitReason = types.RunFailed, hint, hint, why
			}
			return st, true
		}
	}
	// Eviction or node loss can terminate the pod without an updated exec
	// status. The idle main container's success doesn't prove the task finished.
	switch pod.Status.Phase {
	case corev1.PodFailed:
		return runner.Status{State: types.RunFailed, Message: failureDetail(pod)}, true
	case corev1.PodSucceeded:
		return runner.Status{State: types.RunFailed, Message: "sandbox stopped without an agent exit status"}, true
	default:
		return runner.Status{}, false
	}
}

// execNeverStartedReasons are the Waiting reasons under which the ephemeral
// exec container will never run its process: terminalWaitingReasons minus
// CrashLoopBackOff, because a crash-looping container DID start — its
// process ran and died, a task failure, not ErrExecNeverStarted's "the task
// never ran" (ephemeral containers aren't restarted, so excluded for correctness).
var execNeverStartedReasons = map[string]bool{
	"ImagePullBackOff":           true,
	"ErrImagePull":               true,
	"CreateContainerError":       true,
	"CreateContainerConfigError": true,
	"InvalidImageName":           true,
	"RunContainerError":          true,
}

// waitingMessage words a Waiting container state for AgentStatus: the reason,
// plus the kubelet's message only when it carries one.
func waitingMessage(w *corev1.ContainerStateWaiting) string {
	if w.Message == "" {
		return "waiting: " + w.Reason
	}
	return "waiting: " + w.Reason + ": " + w.Message
}
