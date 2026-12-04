// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// drainSpyBuffer is an ExecOutput that also implements runner.OutputDrainer.
type drainSpyBuffer struct {
	lockedBuffer
	dmu          sync.Mutex
	begun, ended int
	endErr       error
}

func (d *drainSpyBuffer) BeginDrain() { d.dmu.Lock(); d.begun++; d.dmu.Unlock() }
func (d *drainSpyBuffer) EndDrain(err error) {
	d.dmu.Lock()
	d.ended, d.endErr = d.ended+1, err
	d.dmu.Unlock()
}
func (d *drainSpyBuffer) counts() (begun, ended int, err error) {
	d.dmu.Lock()
	defer d.dmu.Unlock()
	return d.begun, d.ended, d.endErr
}

func (d *drainSpyBuffer) waitEnded(t *testing.T) error {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if _, ended, err := d.counts(); ended == 1 {
			return err
		}
		if time.Now().After(deadline) {
			t.Fatal("the drain never ended")
		}
	}
}

// execRunning and execExited are the agent exec container's status while it runs and once it has exited.
func execRunning(st *corev1.PodStatus) {
	st.EphemeralContainerStatuses = []corev1.ContainerStatus{{
		Name: execContainerName, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
	}}
}

func execExited(st *corev1.PodStatus) {
	st.EphemeralContainerStatuses = []corev1.ContainerStatus{{
		Name: execContainerName, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}},
	}}
}

// TestExec_ReportsTheLogFollowAsADrain: the follow is opened before Exec returns
// and ended once, cleanly, when the exited container's log reaches its end; a
// refused log read ends it with that error; and a container that will never
// start ends it cleanly with no log read, instead of leaving the owner to wait
// out its barrier.
func TestExec_ReportsTheLogFollowAsADrain(t *testing.T) {
	neverStarts := func(st *corev1.PodStatus) {
		st.EphemeralContainerStatuses = []corev1.ContainerStatus{{
			Name: execContainerName, State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}},
		}}
	}
	for _, tc := range []struct {
		name      string
		status    func(*corev1.PodStatus)
		logErr    error
		wantErr   bool
		wantReads int
	}{
		{"log read to its end", execExited, nil, false, 1},
		{"log read refused", execRunning, errors.New("forbidden"), true, 1},
		{"container never starts", neverStarts, nil, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, cs := newTestDriver(t, Config{})
			ref := createAgentPodFixture(t, cs, uuid.New(), "wardyn/agent-claude:local", nil)
			setPodStatus(t, cs, testNamespace, ref, tc.status)
			var mu sync.Mutex
			reads := 0
			cs.PrependReactor("get", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
				if a.GetSubresource() != "log" {
					return false, nil, nil
				}
				mu.Lock()
				reads++
				mu.Unlock()
				if tc.logErr != nil {
					return true, nil, tc.logErr
				}
				return true, &runtime.Unknown{Raw: []byte("ok\n")}, nil
			})
			out := &drainSpyBuffer{}
			d.execOutputs.Store(ref, out)
			if _, err := d.Exec(context.Background(), ref, []string{"/usr/local/bin/agent-run", "task"}); err != nil {
				t.Fatalf("Exec: %v", err)
			}
			if begun, _, _ := out.counts(); begun != 1 {
				t.Fatalf("drains begun when Exec returned = %d, want 1", begun)
			}
			if err := out.waitEnded(t); (err != nil) != tc.wantErr {
				t.Fatalf("drain ended with %v, want error=%v", err, tc.wantErr)
			}
			mu.Lock()
			defer mu.Unlock()
			if reads != tc.wantReads {
				t.Errorf("%d log reads, want %d", reads, tc.wantReads)
			}
		})
	}
}

// TestExec_RecordedLogDropsTheRecorderLine: under the recorder the log opens with wardyn-rec's line, which never reaches
// the tail; a log that does not open with it is not copied and the drain ends errRecorderNoStdout, and one that does not close with the recorder's last line ends errRecorderCutShort, so each reads incomplete.
func TestExec_RecordedLogDropsTheRecorderLine(t *testing.T) {
	for _, tc := range []struct {
		name    string
		log     string
		wantOut string
		wantErr error
	}{
		{"the recorder copies its output", types.RecorderStdoutLine + "\nok\r\n" + types.RecorderStdoutEndLine + "\n", "ok\r\n", nil},
		{"the recorder's copy stops early", types.RecorderStdoutLine + "\nok\r\n", "ok\r\n", errRecorderCutShort},
		{"the recorder makes no copy", "ok\n", "", errRecorderNoStdout},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, cs := newTestDriver(t, Config{Record: true})
			ref := createAgentPodFixture(t, cs, uuid.New(), "wardyn/agent-claude:local", nil)
			setPodStatus(t, cs, testNamespace, ref, execExited)
			cs.PrependReactor("get", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
				if a.GetSubresource() != "log" {
					return false, nil, nil
				}
				return true, &runtime.Unknown{Raw: []byte(tc.log)}, nil
			})
			out := &drainSpyBuffer{}
			d.execOutputs.Store(ref, out)
			if _, err := d.Exec(context.Background(), ref, []string{"/usr/local/bin/agent-run", "task"}); err != nil {
				t.Fatalf("Exec: %v", err)
			}
			if err := out.waitEnded(t); !errors.Is(err, tc.wantErr) || (tc.wantErr == nil && err != nil) {
				t.Fatalf("drain ended with %v, want %v", err, tc.wantErr)
			}
			if out.String() != tc.wantOut {
				t.Errorf("tail holds %q, want %q", out.String(), tc.wantOut)
			}
		})
	}
}

// logReads answers the exec container's log reads with reads[i] for the i-th, the last repeating, and keeps each
// read's options.
func logReads(cs *fake.Clientset, reads ...string) func() []*corev1.PodLogOptions {
	var mu sync.Mutex
	var asked []*corev1.PodLogOptions
	cs.PrependReactor("get", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if a.GetSubresource() != "log" {
			return false, nil, nil
		}
		mu.Lock()
		defer mu.Unlock()
		asked = append(asked, a.(clienttesting.GenericAction).GetValue().(*corev1.PodLogOptions))
		return true, &runtime.Unknown{Raw: []byte(reads[min(len(asked), len(reads))-1])}, nil
	})
	return func() []*corev1.PodLogOptions {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(asked)
	}
}

// TestExec_AFollowCutInASilenceIsResumed: a follow that ends while the agent runs on, as one the API server or a hop
// closes during minutes of silence does, is not the log's end. The copy reads the log again past what it already
// took, so what the agent prints after the silence (a whole answer, printed in its last second) reaches
// the tail once and the drain ends clean. A log that no longer holds what was read (rotated) ends the drain
// errExecLogMoved, with nothing written twice.
func TestExec_AFollowCutInASilenceIsResumed(t *testing.T) {
	const before, answer = "before the agent\r\n", "the answer\r\n"
	head := types.RecorderStdoutLine + "\n" + before
	for _, tc := range []struct {
		name    string
		reads   []string
		wantOut string
		wantErr error
	}{
		{"the follow ends in the silence", []string{head, head + answer + types.RecorderStdoutEndLine + "\n"}, before + answer, nil},
		{"the log was rotated", []string{head, types.RecorderStdoutLine + "\nsomething else entirely\r\n"}, before, errExecLogMoved},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, cs := newTestDriver(t, Config{Record: true})
			ref := createAgentPodFixture(t, cs, uuid.New(), "wardyn/agent-claude:local", nil)
			setPodStatus(t, cs, testNamespace, ref, execRunning)
			asked := logReads(cs, tc.reads...)
			out := &drainSpyBuffer{}
			d.execOutputs.Store(ref, out)
			if _, err := d.Exec(context.Background(), ref, []string{"/usr/local/bin/agent-run", "task"}); err != nil {
				t.Fatalf("Exec: %v", err)
			}
			if err := out.waitEnded(t); !errors.Is(err, tc.wantErr) || (tc.wantErr == nil && err != nil) {
				t.Fatalf("drain ended with %v, want %v", err, tc.wantErr)
			}
			if out.String() != tc.wantOut {
				t.Errorf("tail holds %q, want %q", out.String(), tc.wantOut)
			}
			if opts := asked(); len(opts) != 2 || !opts[0].Follow || !opts[1].Follow {
				t.Errorf("log reads %+v, want two follows of the running container", opts)
			}
		})
	}
}

// An unrecorded exec's log has no closing line, so a follow that ended is the log's end only once the container has
// exited: the copy keeps reading while it runs, and then reads the exited container's log to its end, not followed.
func TestExec_AnUnrecordedFollowEndsOnceTheContainerHasExited(t *testing.T) {
	d, cs := newTestDriver(t, Config{})
	ref := createAgentPodFixture(t, cs, uuid.New(), "wardyn/agent-claude:local", nil)
	setPodStatus(t, cs, testNamespace, ref, execRunning)
	asked := logReads(cs, "before\n", "before\nthe answer\n")
	out := &drainSpyBuffer{}
	d.execOutputs.Store(ref, out)
	if _, err := d.Exec(context.Background(), ref, []string{"/usr/local/bin/agent-run", "task"}); err != nil {
		t.Fatalf("Exec: %v", err)
	}
	for deadline := time.Now().Add(5 * time.Second); out.String() != "before\nthe answer\n"; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("tail holds %q, want the output written after the follow ended", out.String())
		}
	}
	if _, ended, _ := out.counts(); ended != 0 {
		t.Fatal("the drain ended while the container still ran")
	}
	setPodStatus(t, cs, testNamespace, ref, execExited)
	if err := out.waitEnded(t); err != nil {
		t.Fatalf("drain ended with %v, want nil", err)
	}
	if out.String() != "before\nthe answer\n" {
		t.Errorf("tail holds %q, want each byte once", out.String())
	}
	if opts := asked(); len(opts) < 3 || !opts[0].Follow || opts[len(opts)-1].Follow {
		t.Errorf("log reads %+v, want follows while it ran and a last read, not followed, once it exited", opts)
	}
}

// logRead is one read of the exec container's log: body, then err (io.EOF when nil).
type logRead struct {
	body string
	err  error
}

func (r logRead) open() io.ReadCloser {
	if r.err == nil {
		return io.NopCloser(strings.NewReader(r.body))
	}
	return io.NopCloser(io.MultiReader(strings.NewReader(r.body), &failingReader{r.err}))
}

// scriptedLog is an execLogStream whose first read is reads[0], already open, and whose later reads are the rest, the
// last repeating; its pod reads answer pods in turn, the last repeating: "running", "exited" or "gone". Every wait
// ends at once. follows reports whether each later read followed the log.
func scriptedLog(t *testing.T, reads []logRead, pods ...string) (s *execLogStream, follows func() []bool) {
	ring := make(chan struct{})
	close(ring)
	var asked []bool
	np := 0
	s = &execLogStream{
		ctx: t.Context(),
		logs: func(follow bool) (io.ReadCloser, error) {
			asked = append(asked, follow)
			return reads[min(len(asked), len(reads)-1)].open(), nil
		},
		pod: func() (*corev1.Pod, error) {
			state := pods[min(np, len(pods)-1)]
			np++
			pod := &corev1.Pod{}
			switch state {
			case "gone":
				return nil, apierrors.NewNotFound(corev1.Resource("pods"), "agent")
			case "exited":
				execExited(&pod.Status)
			default:
				execRunning(&pod.Status)
			}
			return pod, nil
		},
		bell: &podBell{ring: ring}, rc: reads[0].open(), follow: true, wait: execWaitPollInterval, opened: time.Now(),
		sum: sha256.New(),
	}
	return s, func() []bool { return slices.Clone(asked) }
}

// An unrecorded exec's log read as one stream: a follow that a hop resets again and again in a silence is opened again
// each time; an exited container's log read again whole ends the copy complete; one the kubelet rotated, which holds
// only its newest file, has moved, even when it ends as the copy did; a log read again with other bytes before an
// identical last window has moved; and a pod deleted before its exited log is read to its end ends the copy in an
// error.
func TestExecLogStream_EndsOnlyAtTheLogsEnd(t *testing.T) {
	reset := errors.New("stream reset")
	window := strings.Repeat("w", 4<<10+1)
	cut := func(body string) logRead { return logRead{body, reset} }
	for _, tc := range []struct {
		name        string
		reads       []logRead
		pods        []string
		wantOut     string
		wantErr     error
		wantFollows []bool
	}{
		{"six error cuts in a silence", []logRead{cut("before\n"), cut("before\n"), cut("before\n"), cut("before\n"),
			cut("before\n"), cut("before\n"), {"before\nthe answer\n", nil}},
			[]string{"running", "running", "running", "running", "running", "running", "exited"},
			"before\nthe answer\n", nil, []bool{true, true, true, true, true, true, false}},
		{"an exited log read again whole", []logRead{{"early output\nthe answer\n", nil}, {"early output\nthe answer\n", nil}},
			[]string{"exited"}, "early output\nthe answer\n", nil, []bool{false}},
		{"a rotated exited log that ends as the copy did", []logRead{{"early output\nthe answer\n", nil}, {"the answer\n", nil}},
			[]string{"exited"}, "early output\nthe answer\n", errExecLogMoved, []bool{false}},
		{"a repeated footer after other output", []logRead{{"early output\nthe answer\n", nil}, {"new output\nthe answer\n", nil}},
			[]string{"exited"}, "early output\nthe answer\n", errExecLogMoved, []bool{false}},
		{"other early bytes before the same last window", []logRead{{"AAAA" + window, nil}, {"BBBB" + window + "after\n", nil}},
			[]string{"running"}, "AAAA" + window, errExecLogMoved, []bool{true}},
		{"a pod gone after the follow ended", []logRead{{"before\n", nil}}, []string{"gone"}, "before\n", errExecPodGone, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, follows := scriptedLog(t, tc.reads, tc.pods...)
			out, err := io.ReadAll(s)
			if !errors.Is(err, tc.wantErr) || (tc.wantErr == nil && err != nil) {
				t.Fatalf("read ended with %v, want %v", err, tc.wantErr)
			}
			if string(out) != tc.wantOut {
				t.Errorf("read %q, want %q", out, tc.wantOut)
			}
			if got := follows(); !slices.Equal(got, tc.wantFollows) {
				t.Errorf("later reads followed %v, want %v", got, tc.wantFollows)
			}
		})
	}
}

// Reads that end at once with nothing new double the wait before the next, up to podWatchLongResync, so a hop that
// ends every follow is not read, and the log hashed again, every second; a read that stayed open podWatchLongResync
// or longer, as a follow through a silence does, starts the wait again.
func TestExecLogStream_BacksOffReadsThatEndAtOnce(t *testing.T) {
	for _, tc := range []struct {
		name     string
		first    string
		lasted   bool
		pods     []string
		wantWait time.Duration
	}{
		{"three follows that end at once", "before\n", false, []string{"running", "running", "running", "exited"}, 8 * execWaitPollInterval},
		{"after a follow that stayed open", "", true, []string{"running", "exited"}, 2 * execWaitPollInterval},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := scriptedLog(t, []logRead{{tc.first, nil}}, tc.pods...)
			if tc.lasted {
				s.opened = time.Now().Add(-podWatchLongResync)
			}
			if out, err := io.ReadAll(s); err != nil || string(out) != tc.first {
				t.Fatalf("read %q, %v; want %q, nil", out, err, tc.first)
			}
			if s.wait != tc.wantWait {
				t.Errorf("wait %v, want %v", s.wait, tc.wantWait)
			}
		})
	}
}
