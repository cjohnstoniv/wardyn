// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	clienttesting "k8s.io/client-go/testing"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// gateRelRig is a held run whose agent pod is stored as an API server stores one: Pending, with a
// creation time and a resourceVersion, which the fake keeps none of.
type gateRelRig struct {
	t    *testing.T
	d    *Driver
	cs   *fake.Clientset
	g    *gateFake
	spec runner.SandboxSpec
	sb   runner.Sandbox
	e    *heldPod
	rel  runner.GateRelease
}

const gateRelGeneration = 7

func newGateRelRig(t *testing.T) *gateRelRig {
	t.Helper()
	gateShortTeardownWait(t)
	d, cs, g := newGateDriver(t, Config{})
	spec := gateHeldSpec()
	sb := gateCreateHeld(t, d, cs, spec)
	changeAgentPod(t, cs, sb.Ref, func(p *corev1.Pod) {
		p.Status.Phase, p.ResourceVersion, p.CreationTimestamp = corev1.PodPending, "100", metav1.Now()
	})
	e := gateEntry(d, spec.RunID)
	if e == nil {
		t.Fatal("no entry for the held pod")
	}
	return &gateRelRig{t: t, d: d, cs: cs, g: g, spec: spec, sb: sb, e: e,
		rel: runner.GateRelease{Ref: sb.Ref, PodUID: sb.GateUID, PolicyGeneration: gateRelGeneration}}
}

func (r *gateRelRig) change(f func(*corev1.Pod)) { changeAgentPod(r.t, r.cs, r.sb.Ref, f) }

func (r *gateRelRig) patches() int {
	_, _, n := r.g.counts()
	return n
}

func (r *gateRelRig) flags() (released, patchUnknown, ending bool) {
	r.e.mu.Lock()
	defer r.e.mu.Unlock()
	return r.e.released, r.e.patchUnknown, r.e.ending
}

func (r *gateRelRig) stored() *corev1.Pod {
	r.t.Helper()
	obj, err := r.cs.Tracker().Get(podsGVR, testNamespace, r.sb.Ref)
	if err != nil {
		r.t.Fatalf("get the agent pod: %v", err)
	}
	return obj.(*corev1.Pod)
}

// release releases the pod and fails the test unless that answers nil.
func (r *gateRelRig) release() {
	r.t.Helper()
	if err := r.d.ReleaseGate(context.Background(), r.rel); err != nil {
		r.t.Fatalf("ReleaseGate = %v, want nil", err)
	}
}

// running reports every container of the released pod Running.
func (r *gateRelRig) running() {
	r.change(func(p *corev1.Pod) {
		p.Status.Phase = corev1.PodRunning
		p.Status.ContainerStatuses = nil
		for _, c := range p.Spec.Containers {
			p.Status.ContainerStatuses = append(p.Status.ContainerStatuses,
				corev1.ContainerStatus{Name: c.Name, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}})
		}
	})
}

// onGet runs f at the nth read of the agent pod from now on; a non-nil error is that read's answer.
func (r *gateRelRig) onGet(n int, f func() error) {
	count := 0
	r.cs.PrependReactor("get", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if a.(clienttesting.GetAction).GetName() != r.sb.Ref {
			return false, nil, nil
		}
		if count++; count != n {
			return false, nil, nil
		}
		err := f()
		return err != nil, nil, err
	})
}

// handoffRead is the ordinal of the handoff's read among the agent pod reads of an Await: one read for
// the main container's wait, one for each extra's, then the handoff's own.
func (r *gateRelRig) handoffRead() int { return 2 + len(r.e.extras) }

// gateRelNotReleased reports whether err is ErrGateNotReleased.
func gateRelNotReleased(err error) bool { return errors.Is(err, runner.ErrGateNotReleased) }

// TestGateReleasable_ValueList is P5: each wrong field alone ends the release with ErrGateNotReleased,
// sends no patch, and tears the sandbox down once through its entry.
func TestGateReleasable_ValueList(t *testing.T) {
	past := func(r *gateRelRig) time.Time {
		return time.Now().Add(-(r.d.cfg.StartTimeout + r.d.cfg.CapacityWait + gateHoldSlack + time.Minute))
	}
	for _, tc := range []struct {
		name, field string
		before      func(r *gateRelRig)
	}{
		{"another pod holds the name", "metadata.uid", func(r *gateRelRig) { gateReplaceAgentPod(r.t, r.cs, r.sb.Ref, true) }},
		{"being deleted", "metadata.deletionTimestamp", func(r *gateRelRig) {
			r.change(func(p *corev1.Pod) { now := metav1.Now(); p.DeletionTimestamp = &now })
		}},
		{"gate removed by another writer", "spec.schedulingGates", func(r *gateRelRig) { r.change(func(p *corev1.Pod) { p.Spec.SchedulingGates = nil }) }},
		{"a foreign gate added", "spec.schedulingGates", func(r *gateRelRig) {
			r.change(func(p *corev1.Pod) {
				p.Spec.SchedulingGates = append(p.Spec.SchedulingGates, corev1.PodSchedulingGate{Name: "other.example/gate"})
			})
		}},
		{"annotation no longer held", "metadata.annotations", func(r *gateRelRig) {
			r.change(func(p *corev1.Pod) { p.Annotations[gateAnnotation] = gateReleasedPrefix + "3" })
		}},
		{"bound to a node", "spec.nodeName", func(r *gateRelRig) { r.change(func(p *corev1.Pod) { p.Spec.NodeName = "node-1" }) }},
		{"phase past Pending", "status.phase", func(r *gateRelRig) { r.change(func(p *corev1.Pod) { p.Status.Phase = corev1.PodRunning }) }},
		{"phase unset", "status.phase", func(r *gateRelRig) { r.change(func(p *corev1.Pod) { p.Status.Phase = "" }) }},
		{"PodScheduled true", "status.conditions", func(r *gateRelRig) {
			r.change(func(p *corev1.Pod) {
				p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionTrue}}
			})
		}},
		{"a container running", "status.containerStatuses", func(r *gateRelRig) {
			r.change(func(p *corev1.Pod) {
				p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: mainContainerName, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}
			})
		}},
		{"a container terminated", "status.containerStatuses", func(r *gateRelRig) {
			r.change(func(p *corev1.Pod) {
				p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: mainContainerName, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}}}
			})
		}},
		{"an init container running", "status.containerStatuses", func(r *gateRelRig) {
			r.change(func(p *corev1.Pod) {
				p.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: "init", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}
			})
		}},
		{"the run's labels gone", "metadata.labels", func(r *gateRelRig) {
			r.change(func(p *corev1.Pod) { p.Labels = map[string]string{"app": "relabelled"} })
		}},
		{"an image changed during the hold", "spec.containers", func(r *gateRelRig) {
			r.change(func(p *corev1.Pod) { p.Spec.Containers[0].Image = "registry.example/swapped:1" })
		}},
		{"a container added", "spec.containers", func(r *gateRelRig) {
			r.change(func(p *corev1.Pod) {
				p.Spec.Containers = append(p.Spec.Containers, corev1.Container{Name: "late", Image: "registry.example/late:1"})
			})
		}},
		{"an init container added", "spec.initContainers", func(r *gateRelRig) {
			r.change(func(p *corev1.Pod) {
				p.Spec.InitContainers = append(p.Spec.InitContainers, corev1.Container{Name: "late-init", Image: "registry.example/init:1"})
			})
		}},
		{"past the bound", "the hold's time bound", func(r *gateRelRig) {
			r.change(func(p *corev1.Pod) { p.CreationTimestamp = metav1.NewTime(past(r)) })
		}},
		{"no creation time", "the hold's time bound", func(r *gateRelRig) { r.change(func(p *corev1.Pod) { p.CreationTimestamp = metav1.Time{} }) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newGateRelRig(t)
			tc.before(r)
			r.cs.ClearActions()
			err := r.d.ReleaseGate(context.Background(), r.rel)
			if !gateRelNotReleased(err) || !strings.Contains(err.Error(), tc.field) {
				t.Errorf("ReleaseGate = %v, want ErrGateNotReleased naming %s", err, tc.field)
			}
			if n := r.patches(); n != 0 {
				t.Errorf("%d patches sent, want none", n)
			}
			if released, _, ending := r.flags(); released || !ending {
				t.Errorf("released = %v, ending = %v; want not released and torn down through the entry", released, ending)
			}
		})
	}

	t.Run("the pod cannot be read", func(t *testing.T) {
		r := newGateRelRig(t)
		if err := r.cs.Tracker().Delete(podsGVR, testNamespace, r.sb.Ref); err != nil {
			t.Fatalf("delete the pod: %v", err)
		}
		if err := r.d.ReleaseGate(context.Background(), r.rel); !gateRelNotReleased(err) || r.patches() != 0 {
			t.Errorf("ReleaseGate = %v with %d patches, want ErrGateNotReleased and none", err, r.patches())
		}
	})

	t.Run("every field holds, just inside the bound", func(t *testing.T) {
		r := newGateRelRig(t)
		r.change(func(p *corev1.Pod) {
			p.CreationTimestamp = metav1.NewTime(past(r).Add(2 * time.Minute))
		})
		r.release()
		if released, _, ending := r.flags(); !released || ending {
			t.Errorf("released = %v, ending = %v; want released and not torn down", released, ending)
		}
		if n := r.patches(); n != 1 {
			t.Errorf("%d patches sent, want 1", n)
		}
	})
}

// TestReleaseGate_PatchBody: the patch is exactly the tests of the pod's identity, state and gate, then
// the annotation write and the gate's removal, and the stored pod shows the release.
func TestReleaseGate_PatchBody(t *testing.T) {
	r := newGateRelRig(t)
	r.cs.ClearActions()
	r.release()

	var ops []struct {
		Op, Path string
		Value    json.RawMessage
	}
	for _, a := range r.cs.Actions() {
		if pa, ok := a.(clienttesting.PatchAction); ok && strings.HasPrefix(pa.GetName(), agentPodNamePrefix) {
			if ops != nil {
				t.Fatal("more than one patch of the agent pod")
			}
			if err := json.Unmarshal(pa.GetPatch(), &ops); err != nil {
				t.Fatalf("decode the patch: %v", err)
			}
		}
	}
	want := []struct{ op, path, value string }{
		{"test", "/metadata/uid", `"` + r.sb.GateUID + `"`},
		{"test", "/metadata/resourceVersion", `"100"`},
		{"test", "/spec/schedulingGates", `[{"name":"wardyn.dev/readback"}]`},
		{"test", "/metadata/annotations/wardyn.dev~1readback-gate", `"held"`},
		{"replace", "/metadata/annotations/wardyn.dev~1readback-gate", `"released-7"`},
		{"remove", "/spec/schedulingGates", ""},
	}
	if len(ops) != len(want) {
		t.Fatalf("patch has %d ops, want %d: %+v", len(ops), len(want), ops)
	}
	for i, w := range want {
		if ops[i].Op != w.op || ops[i].Path != w.path || string(ops[i].Value) != w.value {
			t.Errorf("patch op %d = %s %s %s, want %s %s %s", i, ops[i].Op, ops[i].Path, ops[i].Value, w.op, w.path, w.value)
		}
	}
	if p := r.stored(); len(p.Spec.SchedulingGates) != 0 || p.Annotations[gateAnnotation] != gateReleasedPrefix+"7" {
		t.Errorf("stored pod gates %+v, annotation %q; want none and released-7", p.Spec.SchedulingGates, p.Annotations[gateAnnotation])
	}
	if st, err := r.d.Status(context.Background(), r.sb.Ref); err != nil || st.GateState != "released" {
		t.Errorf("Status = %+v, %v; want GateState released", st, err)
	}
	if err := r.d.ReleaseGate(context.Background(), r.rel); err == nil || gateRelNotReleased(err) {
		t.Errorf("a second ReleaseGate = %v, want an unknown outcome", err)
	}
	if n := r.patches(); n != 1 {
		t.Errorf("%d patches sent after a second release, want 1", n)
	}
}

// TestReleaseGate_UnknownWithoutAPatch is P11's rows that nothing here can prove: no entry, another UID,
// a pod already released, an earlier unanswered patch. Each answers an error that is not
// ErrGateNotReleased, sends no patch and tears nothing down.
func TestReleaseGate_UnknownWithoutAPatch(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(r *gateRelRig, rel *runner.GateRelease)
	}{
		{"no entry", func(r *gateRelRig, rel *runner.GateRelease) { rel.Ref = agentPodName(uuid.New()) }},
		{"not an agent pod's ref", func(r *gateRelRig, rel *runner.GateRelease) { rel.Ref = "someone-elses-pod" }},
		{"another UID", func(r *gateRelRig, rel *runner.GateRelease) { rel.PodUID = "another-uid" }},
		{"already released", func(r *gateRelRig, rel *runner.GateRelease) {
			r.e.mu.Lock()
			r.e.released = true
			r.e.mu.Unlock()
		}},
		{"an earlier patch's answer unknown", func(r *gateRelRig, rel *runner.GateRelease) {
			r.e.mu.Lock()
			r.e.patchUnknown = true
			r.e.mu.Unlock()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newGateRelRig(t)
			rel := r.rel
			tc.change(r, &rel)
			r.cs.ClearActions()
			err := r.d.ReleaseGate(context.Background(), rel)
			if err == nil || gateRelNotReleased(err) {
				t.Errorf("ReleaseGate = %v, want an error that is not ErrGateNotReleased", err)
			}
			if n := r.patches(); n != 0 {
				t.Errorf("%d patches sent, want none", n)
			}
			if _, _, ending := r.flags(); ending || gatePodUID(t, r.cs, r.sb.Ref) != gateUID(1) {
				t.Error("the release tore the sandbox down, want it left to the caller")
			}
		})
	}
}

// TestReleaseGate_RacingATeardown: a teardown that set ending first sends no patch and gives
// ErrGateNotReleased; a patch that is out holds the entry's mutex, so a teardown that begins meanwhile
// waits for its answer and deletes after it.
func TestReleaseGate_RacingATeardown(t *testing.T) {
	t.Run("the teardown first", func(t *testing.T) {
		r := newGateRelRig(t)
		r.e.beginTeardown()
		r.cs.ClearActions()
		if err := r.d.ReleaseGate(context.Background(), r.rel); !gateRelNotReleased(err) {
			t.Errorf("ReleaseGate = %v, want ErrGateNotReleased", err)
		}
		if n := r.patches(); n != 0 {
			t.Errorf("%d patches sent after a teardown began, want none", n)
		}
	})

	t.Run("the patch first", func(t *testing.T) {
		r := newGateRelRig(t)
		zero := int64(0)
		var (
			heldDuringPatch atomic.Bool
			tornDown        = make(chan error, 1)
		)
		r.g.set(func(g *gateFake) {
			g.beforePatch = func() {
				if r.e.mu.TryLock() {
					r.e.mu.Unlock()
					return // the entry's mutex was free while a patch was out
				}
				heldDuringPatch.Store(true)
				go func() { tornDown <- r.d.teardownRunHeld(context.Background(), r.spec.RunID, nil, r.e, &zero) }()
				time.Sleep(50 * time.Millisecond)
			}
		})
		r.cs.ClearActions()
		r.release()
		if !heldDuringPatch.Load() {
			t.Error("the entry's mutex was free while the patch was out")
		}
		if err := <-tornDown; err != nil {
			t.Errorf("the teardown that began during the patch = %v, want nil", err)
		}
		patchAt, deleteAt := -1, -1
		for i, a := range r.cs.Actions() {
			switch {
			case a.GetVerb() == "patch" && patchAt < 0 && a.GetResource().Resource == "pods":
				patchAt = i
			case (a.GetVerb() == "delete" || a.GetVerb() == "delete-collection") && deleteAt < 0 && a.GetResource().Resource == "pods":
				deleteAt = i
			}
		}
		if patchAt < 0 || deleteAt < patchAt {
			t.Errorf("patch at %d, pod delete at %d; want the delete after the patch", patchAt, deleteAt)
		}
		if released, _, ending := r.flags(); !released || !ending {
			t.Errorf("released = %v, ending = %v; want the release recorded and the teardown begun", released, ending)
		}
		if gatePodUID(t, r.cs, r.sb.Ref) != "" || gateEntry(r.d, r.spec.RunID) != nil {
			t.Error("the pod or its entry stayed after the teardown completed")
		}
	})
}

// TestReleaseGate_PatchOutcomes is P11's patch rows, S3's refusals that re-read as bound, S4b's teardown
// during a release, and S14's answer lost after the patch applied.
func TestReleaseGate_PatchOutcomes(t *testing.T) {
	const (
		wantNil = iota
		wantNotReleased
		wantUnknown
	)
	bump := func(r *gateRelRig, n int, more ...func(*corev1.Pod)) {
		r.change(func(p *corev1.Pod) {
			p.ResourceVersion = fmt.Sprint(200 + n)
			for _, f := range more {
				f(p)
			}
		})
	}
	timeout := apierrors.NewTimeoutError("the server timed out", 1)
	for _, tc := range []struct {
		name string
		// script sets the fake's script; cancel ends the caller's context; reads makes later reads fail.
		script   func(r *gateRelRig, cancel func(), reads *atomic.Bool)
		want     int
		patches  int
		released bool // the entry's released flag
		unknown  bool // the entry's patchUnknown flag
		torn     bool // a teardown ran through the entry
		contains string
	}{
		{name: "the patch applies", want: wantNil, patches: 1, released: true},
		{name: "a refusal (forbidden)", want: wantNotReleased, patches: 1, torn: true, script: func(r *gateRelRig, _ func(), _ *atomic.Bool) {
			r.g.set(func(g *gateFake) {
				g.patchErr = apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, r.sb.Ref, errors.New("no patch verb"))
			})
		}},
		{name: "a test op fails on every attempt", want: wantNotReleased, patches: ungateAttempts, torn: true, script: func(r *gateRelRig, _ func(), _ *atomic.Bool) {
			n := 0
			r.g.set(func(g *gateFake) { g.beforePatch = func() { n++; bump(r, n) } })
		}},
		{name: "a resourceVersion conflict, then the pod still holds", want: wantNil, patches: 2, released: true, script: func(r *gateRelRig, _ func(), _ *atomic.Bool) {
			n := 0
			r.g.set(func(g *gateFake) {
				g.beforePatch = func() {
					if n++; n == 1 {
						bump(r, n)
					}
				}
			})
		}},
		{name: "a resourceVersion conflict that re-reads as bound", want: wantNotReleased, patches: 1, torn: true, contains: "spec.nodeName", script: func(r *gateRelRig, _ func(), _ *atomic.Bool) {
			r.g.set(func(g *gateFake) {
				g.beforePatch = func() { bump(r, 1, func(p *corev1.Pod) { p.Spec.NodeName = "node-1" }) }
			})
		}},
		{name: "the gate removed by another writer during the patch", want: wantNotReleased, patches: 1, torn: true, contains: "spec.schedulingGates", script: func(r *gateRelRig, _ func(), _ *atomic.Bool) {
			r.g.set(func(g *gateFake) {
				g.beforePatch = func() { bump(r, 1, func(p *corev1.Pod) { p.Spec.SchedulingGates = nil }) }
			})
		}},
		{name: "a teardown deleted the pod during the patch (S4b)", want: wantNotReleased, patches: 1, torn: true, script: func(r *gateRelRig, _ func(), _ *atomic.Bool) {
			r.g.set(func(g *gateFake) {
				g.beforePatch = func() {
					if err := r.cs.Tracker().Delete(podsGVR, testNamespace, r.sb.Ref); err != nil {
						r.t.Errorf("delete the pod: %v", err)
					}
				}
			})
		}},
		{name: "a teardown replaced the pod during the patch (S4b)", want: wantNotReleased, patches: 1, torn: true, contains: "metadata.uid", script: func(r *gateRelRig, _ func(), _ *atomic.Bool) {
			r.g.set(func(g *gateFake) { g.beforePatch = func() { gateReplaceAgentPod(r.t, r.cs, r.sb.Ref, true) } })
		}},
		{name: "a teardown began deleting the pod during the patch (S4b)", want: wantNotReleased, patches: 1, torn: true, contains: "metadata.deletionTimestamp", script: func(r *gateRelRig, _ func(), _ *atomic.Bool) {
			r.g.set(func(g *gateFake) {
				g.beforePatch = func() { bump(r, 1, func(p *corev1.Pod) { now := metav1.Now(); p.DeletionTimestamp = &now }) }
			})
		}},
		{name: "a timeout after the patch applied (S14)", want: wantNil, patches: 1, released: true, unknown: true, script: func(r *gateRelRig, _ func(), _ *atomic.Bool) {
			r.g.set(func(g *gateFake) { g.lateErr = timeout })
		}},
		{name: "a 5xx before the patch applied", want: wantUnknown, patches: 1, unknown: true, torn: true, script: func(r *gateRelRig, _ func(), _ *atomic.Bool) {
			r.g.set(func(g *gateFake) { g.patchErr = apierrors.NewInternalError(errors.New("etcd is down")) })
		}},
		{name: "a timeout and the fresh read fails", want: wantUnknown, patches: 1, unknown: true, torn: true, script: func(r *gateRelRig, _ func(), reads *atomic.Bool) {
			r.g.set(func(g *gateFake) {
				g.lateErr = timeout
				g.beforePatch = func() { reads.Store(true) }
			})
		}},
		{name: "the caller's deadline mid-patch, not applied", want: wantUnknown, patches: 1, unknown: true, torn: true, script: func(r *gateRelRig, cancel func(), _ *atomic.Bool) {
			r.g.set(func(g *gateFake) {
				g.patchErr = context.DeadlineExceeded
				g.beforePatch = cancel
			})
		}},
		{name: "the caller's deadline mid-patch, applied", want: wantNil, patches: 1, released: true, unknown: true, script: func(r *gateRelRig, cancel func(), _ *atomic.Bool) {
			r.g.set(func(g *gateFake) {
				g.lateErr = context.DeadlineExceeded
				g.beforePatch = cancel
			})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newGateRelRig(t)
			var reads atomic.Bool
			r.cs.PrependReactor("get", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
				if reads.Load() && a.(clienttesting.GetAction).GetName() == r.sb.Ref {
					return true, nil, errors.New("the API server did not answer")
				}
				return false, nil, nil
			})
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.script != nil {
				tc.script(r, cancel, &reads)
			}
			r.cs.ClearActions()
			err := r.d.ReleaseGate(ctx, r.rel)
			switch {
			case tc.want == wantNil && err != nil:
				t.Errorf("ReleaseGate = %v, want nil", err)
			case tc.want == wantNotReleased && !gateRelNotReleased(err):
				t.Errorf("ReleaseGate = %v, want ErrGateNotReleased", err)
			case tc.want == wantUnknown && (err == nil || gateRelNotReleased(err)):
				t.Errorf("ReleaseGate = %v, want an error that is not ErrGateNotReleased", err)
			}
			if err != nil && tc.contains != "" && !strings.Contains(err.Error(), tc.contains) {
				t.Errorf("ReleaseGate = %v, want it to name %q", err, tc.contains)
			}
			if n := r.patches(); n != tc.patches {
				t.Errorf("%d patches sent, want %d", n, tc.patches)
			}
			released, unknown, ending := r.flags()
			if released != tc.released || unknown != tc.unknown || ending != tc.torn {
				t.Errorf("released = %v, patchUnknown = %v, ending = %v; want %v, %v, %v", released, unknown, ending, tc.released, tc.unknown, tc.torn)
			}
		})
	}
}

// gateRelStall is a clientset whose pod deletes stand for an API server that never answers:
// it records the context it was given and fails at once, so the test does not wait out the bound.
type gateRelStall struct {
	kubernetes.Interface
	seen func(ctx context.Context)
}

func (s gateRelStall) CoreV1() corev1client.CoreV1Interface {
	return gateRelStallCore{s.Interface.CoreV1(), s.seen}
}

type gateRelStallCore struct {
	corev1client.CoreV1Interface
	seen func(ctx context.Context)
}

func (c gateRelStallCore) Pods(ns string) corev1client.PodInterface {
	return gateRelStallPods{c.CoreV1Interface.Pods(ns), c.seen}
}

type gateRelStallPods struct {
	corev1client.PodInterface
	seen func(ctx context.Context)
}

func (p gateRelStallPods) DeleteCollection(ctx context.Context, _ metav1.DeleteOptions, _ metav1.ListOptions) error {
	p.seen(ctx)
	return errors.New("the API server did not answer")
}

func (p gateRelStallPods) Delete(ctx context.Context, _ string, _ metav1.DeleteOptions) error {
	p.seen(ctx)
	return errors.New("the API server did not answer")
}

// TestReleaseGate_FailTeardownIsBounded is S14's stalled teardown: the teardown after an error runs on
// a context of its own that the caller's cancellation does not cut and gateFailTimeout bounds, so the
// release returns within its own deadline plus that bound whatever the API server does.
func TestReleaseGate_FailTeardownIsBounded(t *testing.T) {
	r := newGateRelRig(t)
	r.change(func(p *corev1.Pod) { p.Spec.NodeName = "node-1" }) // P5 fails, so the release tears down
	var calls int
	var deadline time.Time
	hasDeadline, ctxErr := true, error(nil)
	r.d.clientset = gateRelStall{Interface: r.d.clientset, seen: func(ctx context.Context) {
		dl, ok := ctx.Deadline()
		if calls == 0 || dl.Before(deadline) {
			deadline = dl
		}
		hasDeadline = hasDeadline && ok
		if err := ctx.Err(); err != nil {
			ctxErr = err
		}
		calls++
	}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // the caller's deadline has passed

	start := time.Now()
	err := r.d.ReleaseGate(ctx, r.rel)
	if !gateRelNotReleased(err) {
		t.Errorf("ReleaseGate = %v, want ErrGateNotReleased", err)
	}
	if calls == 0 {
		t.Fatal("the teardown never reached a pod delete")
	}
	if ctxErr != nil {
		t.Errorf("the teardown's context was cut by the caller's cancellation: %v", ctxErr)
	}
	if left := deadline.Sub(start); !hasDeadline || left <= 0 || left > gateFailTimeout {
		t.Errorf("the teardown's deadline is %v away (set %v), want within %v", left, hasDeadline, gateFailTimeout)
	}
	if gateEntry(r.d, r.spec.RunID) != r.e {
		t.Error("the entry was removed by a teardown that failed")
	}
}

// await is AwaitGatedStart for the rig's pod, with no waiting callback.
func (r *gateRelRig) await() (*runner.SandboxWhere, error) {
	return r.d.AwaitGatedStart(context.Background(), r.rel, nil)
}

// TestAwaitGatedStart_Handoff is P13: a start is reported only when the waits pass, the read after
// them shows the created pod, and no teardown began; only then is the entry removed.
func TestAwaitGatedStart_Handoff(t *testing.T) {
	t.Run("no entry, another UID or an unreleased pod", func(t *testing.T) {
		r := newGateRelRig(t)
		for name, rel := range map[string]runner.GateRelease{
			"no entry":     {Ref: agentPodName(uuid.New()), PodUID: r.rel.PodUID},
			"another UID":  {Ref: r.rel.Ref, PodUID: "another-uid"},
			"not released": r.rel,
		} {
			where, err := r.d.AwaitGatedStart(context.Background(), rel, nil)
			if !errors.Is(err, runner.ErrGateGone) || where != nil {
				t.Errorf("%s: AwaitGatedStart = %v, %v; want ErrGateGone and no start", name, where, err)
			}
		}
		if _, _, ending := r.flags(); ending || gatePodUID(t, r.cs, r.sb.Ref) != gateUID(1) || gateEntry(r.d, r.spec.RunID) != r.e {
			t.Error("a refused Await tore the sandbox down or removed its entry")
		}
	})

	t.Run("every check holds", func(t *testing.T) {
		r := newGateRelRig(t)
		r.release()
		r.running()
		if _, err := r.await(); err != nil {
			t.Fatalf("AwaitGatedStart = %v, want a start", err)
		}
		if gateEntry(r.d, r.spec.RunID) != nil {
			t.Error("the entry stayed after the start was reported")
		}
		if err := r.d.KillSandbox(context.Background(), r.sb.Ref); err != nil {
			t.Fatalf("a later stop = %v", err)
		}
		if pods, policies := gateRunObjects(t, r.cs, r.spec.RunID); pods != 0 || policies != 0 {
			t.Errorf("left %d pods and %d NetworkPolicies, want none", pods, policies)
		}
	})

	t.Run("the pod cannot be read after the waits", func(t *testing.T) {
		r := newGateRelRig(t)
		r.release()
		r.running()
		boom := errors.New("the API server did not answer")
		r.onGet(r.handoffRead(), func() error { return boom })
		where, err := r.await()
		if !errors.Is(err, boom) || where != nil {
			t.Errorf("AwaitGatedStart = %v, %v; want the read's error and no start", where, err)
		}
		if _, _, ending := r.flags(); !ending {
			t.Error("the failed Await did not tear the sandbox down through its entry")
		}
	})

	t.Run("the containers never start", func(t *testing.T) {
		r := newGateRelRig(t)
		r.release()
		r.e.clock.startTimeout = time.Nanosecond
		where, err := r.await()
		if err == nil || errors.Is(err, runner.ErrGateGone) || where != nil {
			t.Errorf("AwaitGatedStart = %v, %v; want the wait's error and no start", where, err)
		}
		if _, _, ending := r.flags(); !ending || gatePodUID(t, r.cs, r.sb.Ref) != "" {
			t.Error("the failed Await did not tear the sandbox down")
		}
	})

	t.Run("a replacement under the name, ready", func(t *testing.T) {
		r := newGateRelRig(t)
		r.release()
		r.running()
		repl := gateReplaceAgentPod(t, r.cs, r.sb.Ref, true)
		where, err := r.await()
		if !errors.Is(err, runner.ErrGateGone) || where != nil {
			t.Errorf("AwaitGatedStart = %v, %v; want ErrGateGone and no start", where, err)
		}
		if gatePodUID(t, r.cs, r.sb.Ref) != repl {
			t.Error("the replacement was deleted")
		}
		if _, policies := gateRunObjects(t, r.cs, r.spec.RunID); policies == 0 {
			t.Error("the NetworkPolicies went while a pod with the run's labels exists")
		}
		if gateEntry(r.d, r.spec.RunID) != r.e {
			t.Error("the entry was removed by an Await that reported no start")
		}
	})

	t.Run("a teardown began before the handoff", func(t *testing.T) {
		r := newGateRelRig(t)
		r.release()
		r.running()
		for _, verb := range []string{"delete", "delete-collection"} {
			r.cs.PrependReactor(verb, "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
				return true, nil, errors.New("the teardown cannot finish") // the entry stays
			})
		}
		r.onGet(r.handoffRead(), func() error { r.e.beginTeardown(); return nil })
		where, err := r.await()
		if !errors.Is(err, runner.ErrGateGone) || where != nil {
			t.Errorf("AwaitGatedStart = %v, %v; want ErrGateGone and no start", where, err)
		}
		if gateEntry(r.d, r.spec.RunID) != r.e || gatePodUID(t, r.cs, r.sb.Ref) != gateUID(1) {
			t.Error("the entry or the pod was removed although a teardown began first")
		}
	})

	t.Run("a teardown begins just after the handoff", func(t *testing.T) {
		r := newGateRelRig(t)
		r.release()
		r.running()
		if _, err := r.await(); err != nil {
			t.Fatalf("AwaitGatedStart = %v, want a start", err)
		}
		zero := int64(0)
		if err := r.d.teardownRunHeld(context.Background(), r.spec.RunID, nil, r.e, &zero); err != nil {
			t.Fatalf("the teardown that loaded the entry before the handoff = %v, want nil", err)
		}
		if gatePodUID(t, r.cs, r.sb.Ref) != "" || gateEntry(r.d, r.spec.RunID) != nil {
			t.Error("the pod or the entry stayed")
		}
	})
}

// TestAwaitGatedStart_StopRacingReplacement is S18: a stop that fails on a same-label replacement sets
// ending and keeps the entry; an Await whose waits pass on the replacement reports no start, and a retried
// stop keeps the created UID's path.
func TestAwaitGatedStart_StopRacingReplacement(t *testing.T) {
	ctx := context.Background()
	t.Run("a stop that fails, then an Await on the replacement", func(t *testing.T) {
		r := newGateRelRig(t)
		r.release()
		r.running()
		repl := gateReplaceAgentPod(t, r.cs, r.sb.Ref, true)
		if err := r.d.StopSandbox(ctx, r.sb.Ref); err == nil {
			t.Fatal("StopSandbox = nil with a replacement present")
		}
		if _, _, ending := r.flags(); !ending {
			t.Fatal("the failed stop did not set ending")
		}
		where, err := r.await()
		if !errors.Is(err, runner.ErrGateGone) || where != nil {
			t.Errorf("AwaitGatedStart = %v, %v; want ErrGateGone and no start", where, err)
		}
		if gateEntry(r.d, r.spec.RunID) != r.e {
			t.Error("the entry was removed")
		}
		if err := r.d.KillSandbox(ctx, r.sb.Ref); err == nil {
			t.Error("the retried stop = nil with a replacement present")
		}
		if gatePodUID(t, r.cs, r.sb.Ref) != repl {
			t.Error("the replacement was deleted")
		}
		if _, policies := gateRunObjects(t, r.cs, r.spec.RunID); policies == 0 {
			t.Error("the NetworkPolicies went while the replacement exists")
		}
	})

	t.Run("the handoff first, then the stop", func(t *testing.T) {
		r := newGateRelRig(t)
		r.release()
		r.running()
		if _, err := r.await(); err != nil {
			t.Fatalf("AwaitGatedStart = %v, want a start", err)
		}
		if err := r.d.StopSandbox(ctx, r.sb.Ref); err != nil {
			t.Fatalf("StopSandbox = %v, want nil", err)
		}
		if pods, policies := gateRunObjects(t, r.cs, r.spec.RunID); pods != 0 || policies != 0 {
			t.Errorf("left %d pods and %d NetworkPolicies, want none", pods, policies)
		}
	})
}

// TestAwaitGatedStart_ResumesStartClock: the hold does not consume the start budget. One clock times
// both ends, and the Await moves its beginning on by the length of the hold.
func TestAwaitGatedStart_ResumesStartClock(t *testing.T) {
	r := newGateRelRig(t)
	r.release()
	r.running()
	const used, hold = 20 * time.Second, 10 * time.Minute
	base := time.Now()
	now := base.Add(used + hold)
	r.e.clock.now = func() time.Time { return now }
	r.e.clock.begin, r.e.pausedAt = base, base.Add(used)
	if r.e.clock.expired() == nil {
		t.Fatal("the hold did not outlast the start budget, so the test proves nothing")
	}
	if _, err := r.await(); err != nil {
		t.Fatalf("AwaitGatedStart = %v, want a start", err)
	}
	if elapsed := r.e.clock.now().Sub(r.e.clock.begin); elapsed != used {
		t.Errorf("elapsed on the start clock = %v, want %v: the hold's %v counted", elapsed, used, hold)
	}
	if err := r.e.clock.expired(); err != nil {
		t.Errorf("the start clock is expired after the hold: %v", err)
	}
}

// TestAwaitGatedStart_DriveClaimsRechecked: the drive claims the create judged are checked again once the
// containers run; a claim replaced during the hold ends the start.
func TestAwaitGatedStart_DriveClaimsRechecked(t *testing.T) {
	for _, tc := range []struct {
		name    string
		claim   k8stypes.UID
		wantErr bool
	}{
		{"the claim is the one judged", "claim-uid", false},
		{"the claim was replaced", "claim-made-again", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newGateRelRig(t)
			r.e.claims = []k8stypes.UID{"claim-uid"}
			r.change(func(p *corev1.Pod) {
				p.Spec.Volumes = append(p.Spec.Volumes, corev1.Volume{Name: driveVolumeNameAt(0), VolumeSource: corev1.VolumeSource{
					PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{ClaimName: "drive-claim"}}})
			})
			pvc := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "drive-claim", Namespace: testNamespace, UID: tc.claim}}
			if _, err := r.cs.CoreV1().PersistentVolumeClaims(testNamespace).Create(context.Background(), pvc, metav1.CreateOptions{}); err != nil {
				t.Fatalf("create the claim: %v", err)
			}
			r.release()
			r.running()
			where, err := r.await()
			if (err != nil) != tc.wantErr || (err != nil && (!errors.Is(err, errDriveClaimVanished) || where != nil)) {
				t.Errorf("AwaitGatedStart = %v, %v; want error %v", where, err, tc.wantErr)
			}
			if _, _, ending := r.flags(); ending != tc.wantErr {
				t.Errorf("torn down = %v, want %v", ending, tc.wantErr)
			}
		})
	}
}
