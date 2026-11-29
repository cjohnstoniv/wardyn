// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

// The stop path reads the run's record of the proxy pod from the evidence store more than once, and a redraw between
// two reads (proxy_redraw.go) can leave the record closed (gone) or another pod's. A stop never writes onto, or
// dereferences, a record that is not the pod it read.

import (
	"context"
	"encoding/json"
	"errors"
	"runtime"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// redrawnOnLoad is the evidence store with one redraw landing at a chosen read: once armed, the first load made by
// the driver functions named in at (innermost first, as the stack shows them) first replaces the proxy's record with
// another pod's (a new UID, no witness, finalizer not off), or closes it (drop), as a redraw would between two of the
// stop's own reads. A read is named by its callers rather than counted, so a change to how many loads a pass makes
// cannot move the hook off the site under test.
type redrawnOnLoad struct {
	*memEvidence
	t     *testing.T
	mu    sync.Mutex
	at    []string
	drop  bool
	armed bool
	fired bool
}

const redrawnUID = "uid-redrawn"

func (s *redrawnOnLoad) arm(drop bool, at ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.at, s.drop, s.armed, s.fired = at, drop, true, false
}

func (s *redrawnOnLoad) LoadEvidence(id uuid.UUID) ([]byte, error) {
	s.mu.Lock()
	fire := s.armed && loadedBy(s.at)
	if fire {
		s.armed, s.fired = false, true
	}
	s.mu.Unlock()
	if fire {
		ev := s.memEvidence.get(s.t, id)
		if s.drop {
			delete(ev.Pods, componentProxy)
		} else {
			cp := *ev.Pods[componentProxy]
			cp.UID, cp.Witness, cp.FinalizerOff = redrawnUID, nil, false
			ev.Pods[componentProxy] = &cp
		}
		b, err := json.Marshal(ev)
		if err != nil {
			s.t.Fatal(err)
		}
		if err := s.memEvidence.SaveEvidence(id, b); err != nil {
			s.t.Fatal(err)
		}
	}
	return s.memEvidence.LoadEvidence(id)
}

func (s *redrawnOnLoad) requireFired(t *testing.T) {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.fired {
		t.Fatalf("the redraw hook never fired: no load was made by %v", s.at)
	}
}

// loadedBy reports whether the driver methods on the calling goroutine's stack, innermost first, start with names.
func loadedBy(names []string) bool {
	pcs := make([]uintptr, 48)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(1, pcs)])
	var got []string
	for {
		f, more := frames.Next()
		if _, after, ok := strings.Cut(f.Function, "(*Driver)."); ok {
			name, _, _ := strings.Cut(after, ".") // a closure is "checkOnce.func2": the function it is in
			got = append(got, name)
		}
		if !more {
			break
		}
	}
	if len(got) < len(names) {
		return false
	}
	for i, n := range names {
		if got[i] != n {
			return false
		}
	}
	return true
}

// redrawRig is a runner with a bound proxy pod, its evidence store the redrawing one.
func redrawRig(t *testing.T) (*runnerHarness, *redrawnOnLoad) {
	t.Helper()
	h := newRunnerHarness(t)
	h.boundProxy(t)
	store := &redrawnOnLoad{memEvidence: h.ev, t: t}
	h.d.cfg.Evidence = store
	return h, store
}

// noPanic turns a nil dereference of a closed record into a named failure instead of the end of the package's test
// binary, which would hide every other test in it.
func noPanic(t *testing.T) {
	t.Helper()
	if r := recover(); r != nil {
		t.Fatalf("a redrawn record panicked: %v", r)
	}
}

// proxyRecord is the proxy's record in the stored evidence.
func proxyRecord(h *runnerHarness, t *testing.T) *podEvidence {
	t.Helper()
	return h.ev.get(t, h.runID).Pods[componentProxy]
}

func TestStopProxy_ARedrawnRecordIsNeverWritten(t *testing.T) {
	ctx := context.Background()
	t.Run("A: a vanished pod's finalizer mark", func(t *testing.T) {
		defer noPanic(t)
		h, store := redrawRig(t)
		if err := h.cs.Tracker().Delete(podsGVR, testNamespace, proxyPodName(h.runID)); err != nil {
			t.Fatal(err)
		}
		if _, err := h.d.mutate(h.runID, func(ev *runEvidence) (bool, error) {
			ev.Pods[componentProxy].Witness = &witness{Arm: armTerminal, PodUID: "uid-proxy-1"}
			return true, nil
		}); err != nil {
			t.Fatal(err)
		}
		store.arm(false, "mutateLocked", "mutate", "checkOnce")
		done, err := h.d.checkOnce(ctx, h.runID, componentProxy, proxyPodName(h.runID))
		store.requireFired(t)
		if done || !errors.Is(err, errRedrawnPod) {
			t.Errorf("checkOnce = %v, %v; want not done and errRedrawnPod", done, err)
		}
		if pe := proxyRecord(h, t); pe == nil || pe.UID != redrawnUID || pe.FinalizerOff {
			t.Errorf("the replacing pod's record = %+v, want it untouched", pe)
		}
	})
	t.Run("B: the record closed after the read", func(t *testing.T) {
		defer noPanic(t)
		h, store := redrawRig(t)
		store.arm(true, "mutateLocked", "mutate", "loadEvidence", "nameList", "checkOnce")
		done, err := h.d.checkOnce(ctx, h.runID, componentProxy, proxyPodName(h.runID))
		store.requireFired(t)
		if done || !errors.Is(err, errRedrawnPod) {
			t.Errorf("checkOnce = %v, %v; want not done and errRedrawnPod", done, err)
		}
	})
	t.Run("C: the witness save", func(t *testing.T) {
		defer noPanic(t)
		h, store := redrawRig(t)
		h.onDelete = func(p *corev1.Pod) { terminate(p, "containerd://p1") }
		store.arm(false, "mutateLocked", "checkOnce")
		if err := h.d.StopProxy(ctx, agentPodName(h.runID)); err == nil {
			t.Error("StopProxy completed over a record a redraw replaced")
		}
		store.requireFired(t)
		if pe := proxyRecord(h, t); pe == nil || pe.UID != redrawnUID || pe.Witness != nil {
			t.Errorf("the replacing pod's record = %+v, want no witness", pe)
		}
	})
	for _, drop := range []bool{false, true} {
		name := "D: the finalizer mark, record replaced"
		if drop {
			name = "D: the finalizer mark, record closed"
		}
		t.Run(name, func(t *testing.T) {
			defer noPanic(t)
			h, store := redrawRig(t)
			pod, err := h.d.clientset.CoreV1().Pods(testNamespace).Get(ctx, proxyPodName(h.runID), metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			store.arm(drop, "mutateLocked", "mutate", "removeFinalizer")
			done, err := h.d.removeFinalizer(ctx, h.runID, componentProxy, pod)
			store.requireFired(t)
			if done || !errors.Is(err, errRedrawnPod) {
				t.Errorf("removeFinalizer = %v, %v; want not done and errRedrawnPod", done, err)
			}
			if pe := proxyRecord(h, t); !drop && (pe == nil || pe.UID != redrawnUID || pe.FinalizerOff) {
				t.Errorf("the replacing pod's record = %+v, want its finalizer not marked off", pe)
			}
		})
	}
}
