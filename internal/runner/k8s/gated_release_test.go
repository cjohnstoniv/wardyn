// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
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
	return newGateRelRigFor(t, Config{}, gateHeldSpec())
}

// newGateRelRigFor is newGateRelRig for a driver under cfg and a held run of spec.
func newGateRelRigFor(t *testing.T, cfg Config, spec runner.SandboxSpec) *gateRelRig {
	t.Helper()
	gateShortTeardownWait(t)
	d, cs, g := newGateDriver(t, cfg)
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

// gateMayHaveStarted is the sentence a release that found the hold gone carries.
const gateMayHaveStarted = "the containers may have started before Wardyn checked it"

// gateRelNotReleased reports whether err is ErrGateNotReleased.
func gateRelNotReleased(err error) bool { return errors.Is(err, runner.ErrGateNotReleased) }

// A held pod with the read-only root's seed container releases: the create's record of its init containers and the
// read-back both carry it, so the comparison finds no difference (spec.initContainers).
func TestGatedReleaseAcceptsSeededPod(t *testing.T) {
	spec := gateHeldSpec()
	spec.Image = verifiedTag
	r := newGateRelRigFor(t, Config{ReadOnlyRoot: true,
		ReadOnlyRootTestImages: map[string][]string{verifiedTag: {"/tmp", "/var/tmp", "/home/agent"}},
		ReadOnlyRootTestSeed:   map[string]string{verifiedTag: "/home/agent"}}, spec)
	if want := homeSeedName + "=" + verifiedTag; !slices.Contains(r.e.initImages, want) {
		t.Fatalf("the held pod's recorded init containers = %v, want %s among them", r.e.initImages, want)
	}
	if got := containerImages(r.stored().Spec.InitContainers); !slices.Equal(got, r.e.initImages) {
		t.Fatalf("stored init containers = %v, recorded %v", got, r.e.initImages)
	}
	r.release()
	if p := r.stored(); len(p.Spec.SchedulingGates) != 0 || p.Annotations[gateAnnotation] != gateReleasedPrefix+"7" {
		t.Errorf("stored pod gates %+v, annotation %q; want none and released-7", p.Spec.SchedulingGates, p.Annotations[gateAnnotation])
	}
}

// TestGateReleasable_ValueList is P5: each wrong field alone ends the release with ErrGateNotReleased,
// sends no patch, and tears the sandbox down once through its entry. A field that shows the hold gone
// (lost) also carries ErrGateHoldLost and says the containers may have started; the others do not.
func TestGateReleasable_ValueList(t *testing.T) {
	past := func(r *gateRelRig) time.Time {
		return time.Now().Add(-(r.d.cfg.StartTimeout + r.d.cfg.CapacityWait + gateHoldSlack + time.Minute))
	}
	for _, tc := range []struct {
		name, field string
		lost        bool // the pod no longer shows its hold: ErrGateHoldLost beside ErrGateNotReleased
		before      func(r *gateRelRig)
	}{
		{"another pod holds the name", "metadata.uid", false, func(r *gateRelRig) { gateReplaceAgentPod(r.t, r.cs, r.sb.Ref, true) }},
		{"being deleted", "metadata.deletionTimestamp", false, func(r *gateRelRig) {
			r.change(func(p *corev1.Pod) { now := metav1.Now(); p.DeletionTimestamp = &now })
		}},
		{"gate removed by another writer", "spec.schedulingGates", true, func(r *gateRelRig) { r.change(func(p *corev1.Pod) { p.Spec.SchedulingGates = nil }) }},
		{"a foreign gate added", "spec.schedulingGates", false, func(r *gateRelRig) {
			r.change(func(p *corev1.Pod) {
				p.Spec.SchedulingGates = append(p.Spec.SchedulingGates, corev1.PodSchedulingGate{Name: "other.example/gate"})
			})
		}},
		{"annotation no longer held", "metadata.annotations", true, func(r *gateRelRig) {
			r.change(func(p *corev1.Pod) { p.Annotations[gateAnnotation] = gateReleasedPrefix + "3" })
		}},
		{"bound to a node", "spec.nodeName", true, func(r *gateRelRig) { r.change(func(p *corev1.Pod) { p.Spec.NodeName = "node-1" }) }},
		{"phase past Pending", "status.phase", true, func(r *gateRelRig) { r.change(func(p *corev1.Pod) { p.Status.Phase = corev1.PodRunning }) }},
		{"phase unset", "status.phase", false, func(r *gateRelRig) { r.change(func(p *corev1.Pod) { p.Status.Phase = "" }) }},
		{"phase unset and bound", "spec.nodeName", true, func(r *gateRelRig) {
			r.change(func(p *corev1.Pod) { p.Status.Phase, p.Spec.NodeName = "", "node-1" })
		}},
		{"phase Unknown", "status.phase", false, func(r *gateRelRig) { r.change(func(p *corev1.Pod) { p.Status.Phase = corev1.PodUnknown }) }},
		{"phase Succeeded", "status.phase", true, func(r *gateRelRig) { r.change(func(p *corev1.Pod) { p.Status.Phase = corev1.PodSucceeded }) }},
		{"PodScheduled true", "status.conditions", true, func(r *gateRelRig) {
			r.change(func(p *corev1.Pod) {
				p.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionTrue}}
			})
		}},
		{"a container running", "status.containerStatuses", true, func(r *gateRelRig) {
			r.change(func(p *corev1.Pod) {
				p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: mainContainerName, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}
			})
		}},
		{"a container terminated", "status.containerStatuses", true, func(r *gateRelRig) {
			r.change(func(p *corev1.Pod) {
				p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: mainContainerName, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}}}}
			})
		}},
		{"an init container running", "status.containerStatuses", true, func(r *gateRelRig) {
			r.change(func(p *corev1.Pod) {
				p.Status.InitContainerStatuses = []corev1.ContainerStatus{{Name: "init", State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}
			})
		}},
		{"being deleted after it bound", "spec.nodeName", true, func(r *gateRelRig) {
			r.change(func(p *corev1.Pod) { now := metav1.Now(); p.DeletionTimestamp, p.Spec.NodeName = &now, "node-1" })
		}},
		{"the run's labels gone", "metadata.labels", false, func(r *gateRelRig) {
			r.change(func(p *corev1.Pod) { p.Labels = map[string]string{"app": "relabelled"} })
		}},
		{"an image changed during the hold", "spec.containers", false, func(r *gateRelRig) {
			r.change(func(p *corev1.Pod) { p.Spec.Containers[0].Image = "registry.example/swapped:1" })
		}},
		{"a container added", "spec.containers", false, func(r *gateRelRig) {
			r.change(func(p *corev1.Pod) {
				p.Spec.Containers = append(p.Spec.Containers, corev1.Container{Name: "late", Image: "registry.example/late:1"})
			})
		}},
		{"an init container added", "spec.initContainers", false, func(r *gateRelRig) {
			r.change(func(p *corev1.Pod) {
				p.Spec.InitContainers = append(p.Spec.InitContainers, corev1.Container{Name: "late-init", Image: "registry.example/init:1"})
			})
		}},
		{"past the bound", "the hold's time bound", false, func(r *gateRelRig) {
			r.change(func(p *corev1.Pod) { p.CreationTimestamp = metav1.NewTime(past(r)) })
		}},
		{"no creation time", "the hold's time bound", false, func(r *gateRelRig) { r.change(func(p *corev1.Pod) { p.CreationTimestamp = metav1.Time{} }) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newGateRelRig(t)
			tc.before(r)
			r.cs.ClearActions()
			err := r.d.ReleaseGate(context.Background(), r.rel)
			if !gateRelNotReleased(err) || !strings.Contains(err.Error(), tc.field) {
				t.Errorf("ReleaseGate = %v, want ErrGateNotReleased naming %s", err, tc.field)
			}
			if lost := errors.Is(err, runner.ErrGateHoldLost); lost != tc.lost || lost != strings.Contains(fmt.Sprint(err), gateMayHaveStarted) {
				t.Errorf("ReleaseGate = %v: hold lost %v, want %v, with %q exactly when lost", err, lost, tc.lost, gateMayHaveStarted)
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

// A release the API server refuses with 403 refuses the next held start at once, and names the namespace in one Warn
// line; the run itself still fails at its release. A 422 is no permission answer and invalidates nothing.
func TestReleaseGate_ForbiddenInvalidatesGatedStart(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     func(ref string) error
		refused bool
	}{
		{name: "forbidden", refused: true, err: func(ref string) error {
			return apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, ref, errors.New("no patch verb"))
		}},
		{name: "invalid", err: func(ref string) error {
			return apierrors.NewInvalid(schema.GroupKind{Kind: "Pod"}, ref, nil)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			buf := captureGateLog(t)
			r := newGateRelRig(t)
			if held, _, refuses := gateAnswer(t, r.d); !held || refuses {
				t.Fatalf("before the release: held = %v, preflight refuses = %v", held, refuses)
			}
			buf.reset()
			perr := tc.err(r.sb.Ref)
			r.g.set(func(g *gateFake) { g.patchErr = perr })
			if err := r.d.ReleaseGate(context.Background(), r.rel); !gateRelNotReleased(err) {
				t.Fatalf("ReleaseGate = %v, want ErrGateNotReleased", err)
			}
			held, reason, refuses := gateAnswer(t, r.d)
			if held == tc.refused || refuses != tc.refused {
				t.Fatalf("after the release: held = %v, preflight refuses = %v, want refused = %v", held, refuses, tc.refused)
			}
			warns := buf.lines("WARN", "can no longer be held for the policy readback")
			if !tc.refused {
				if warns != 0 {
					t.Errorf("%d Warn lines for a 422, want none: %s", warns, buf.String())
				}
				return
			}
			if !strings.Contains(reason, "a missing pods: patch grant or an admission policy") || !strings.Contains(reason, testNamespace) {
				t.Errorf("reason %q, want it to name the missing grant or admission policy and the namespace", reason)
			}
			if warns != 1 || !strings.Contains(buf.String(), testNamespace) {
				t.Errorf("%d Warn lines, want 1 naming %q: %s", warns, testNamespace, buf.String())
			}
		})
	}
}

// gateRelCall is one pod read or delete the driver sent, with the context it was given.
type gateRelCall struct {
	kind         string // "get", "delete" or "delete-collection"
	at, deadline time.Time
	hasDeadline  bool
	ctxErr       error
	afterPatch   bool
}

// gateRelRecorder is a clientset that records the context of every pod read and delete. A delete answers
// as an API server that does not: at once with an error, or, when pending, only when its context ends. A
// read after the patch can be made slow.
type gateRelRecorder struct {
	kubernetes.Interface
	mu         sync.Mutex
	calls      []gateRelCall
	afterPatch bool
	pending    bool
	getDelay   time.Duration
}

func (g *gateRelRecorder) record(ctx context.Context, kind string) (afterPatch bool) {
	dl, ok := ctx.Deadline()
	g.mu.Lock()
	defer g.mu.Unlock()
	g.calls = append(g.calls, gateRelCall{kind: kind, at: time.Now(), deadline: dl, hasDeadline: ok, ctxErr: ctx.Err(), afterPatch: g.afterPatch})
	return g.afterPatch
}

// answer is a delete's answer: the context's end when pending, else an immediate error.
func (g *gateRelRecorder) answer(ctx context.Context) error {
	if g.pending {
		<-ctx.Done()
		return ctx.Err()
	}
	return errors.New("the API server did not answer")
}

// patched marks the patch as sent, for the calls that follow.
func (g *gateRelRecorder) patched() {
	g.mu.Lock()
	g.afterPatch = true
	g.mu.Unlock()
}

// kinds lists the calls of the given kinds, after the patch or before it.
func (g *gateRelRecorder) kinds(after bool, kinds ...string) []gateRelCall {
	g.mu.Lock()
	defer g.mu.Unlock()
	var out []gateRelCall
	for _, c := range g.calls {
		if c.afterPatch == after && slices.Contains(kinds, c.kind) {
			out = append(out, c)
		}
	}
	return out
}

func (g *gateRelRecorder) CoreV1() corev1client.CoreV1Interface {
	return gateRelRecCore{g.Interface.CoreV1(), g}
}

type gateRelRecCore struct {
	corev1client.CoreV1Interface
	g *gateRelRecorder
}

func (c gateRelRecCore) Pods(ns string) corev1client.PodInterface {
	return gateRelRecPods{c.CoreV1Interface.Pods(ns), c.g}
}

type gateRelRecPods struct {
	corev1client.PodInterface
	g *gateRelRecorder
}

func (p gateRelRecPods) Get(ctx context.Context, name string, opts metav1.GetOptions) (*corev1.Pod, error) {
	if p.g.record(ctx, "get") && p.g.getDelay > 0 {
		time.Sleep(p.g.getDelay)
	}
	return p.PodInterface.Get(ctx, name, opts)
}

func (p gateRelRecPods) DeleteCollection(ctx context.Context, _ metav1.DeleteOptions, _ metav1.ListOptions) error {
	p.g.record(ctx, "delete-collection")
	return p.g.answer(ctx)
}

func (p gateRelRecPods) Delete(ctx context.Context, _ string, _ metav1.DeleteOptions) error {
	p.g.record(ctx, "delete")
	return p.g.answer(ctx)
}

// record installs a recorder under the rig's driver.
func (r *gateRelRig) record() *gateRelRecorder {
	rec := &gateRelRecorder{Interface: r.d.clientset}
	r.d.clientset = rec
	return rec
}

// gateRelCheckDeletes fails the test unless there is a delete, each on a live context that ends within
// gateFailTimeout of the moment the delete observed it. It returns them.
func gateRelCheckDeletes(t *testing.T, rec *gateRelRecorder, after bool) []gateRelCall {
	t.Helper()
	dels := rec.kinds(after, "delete", "delete-collection")
	if len(dels) == 0 {
		t.Fatal("the teardown never reached a pod delete")
	}
	for _, c := range dels {
		if left := c.deadline.Sub(c.at); c.ctxErr != nil || !c.hasDeadline || left <= 0 || left > gateFailTimeout {
			t.Errorf("a pod %s ran on a context with error %v, deadline %v away (set %v); want a live one ending within %v",
				c.kind, c.ctxErr, left, c.hasDeadline, gateFailTimeout)
		}
	}
	return dels
}

// TestReleaseGate_FailTeardownIsBounded is S14's stalled teardown: the teardown after an error runs on a
// context of its own that the caller's cancellation does not cut and gateFailTimeout bounds, measured at
// the delete that observes it, and the whole call stays inside that bound.
func TestReleaseGate_FailTeardownIsBounded(t *testing.T) {
	r := newGateRelRig(t)
	r.change(func(p *corev1.Pod) { p.Spec.NodeName = "node-1" }) // P5 fails, so the release tears down
	rec := r.record()
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // the caller's deadline has passed

	start := time.Now()
	err := r.d.ReleaseGate(ctx, r.rel)
	if !gateRelNotReleased(err) {
		t.Errorf("ReleaseGate = %v, want ErrGateNotReleased", err)
	}
	gateRelCheckDeletes(t, rec, false)
	if took := time.Since(start); took > gateFailTimeout {
		t.Errorf("ReleaseGate took %v, want within %v", took, gateFailTimeout)
	}
	if gateEntry(r.d, r.spec.RunID) != r.e {
		t.Error("the entry was removed by a teardown that failed")
	}
}

// TestReleaseGate_PendingDeleteIsCut: a delete that never answers is cut by the teardown's own deadline,
// not by the caller's cancellation, and the release returns when it passes. The bound is shortened.
func TestReleaseGate_PendingDeleteIsCut(t *testing.T) {
	prev := gateFailWithin
	gateFailWithin = 300 * time.Millisecond
	t.Cleanup(func() { gateFailWithin = prev })
	r := newGateRelRig(t)
	r.change(func(p *corev1.Pod) { p.Spec.NodeName = "node-1" })
	rec := r.record()
	rec.pending = true
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	start := time.Now()
	err := r.d.ReleaseGate(ctx, r.rel)
	took := time.Since(start)
	if !gateRelNotReleased(err) {
		t.Errorf("ReleaseGate = %v, want ErrGateNotReleased", err)
	}
	dels := rec.kinds(false, "delete", "delete-collection")
	if len(dels) == 0 || dels[0].ctxErr != nil {
		t.Fatalf("pod deletes %+v, want one on a live context", dels)
	}
	if took < 250*time.Millisecond || took > 10*time.Second {
		t.Errorf("ReleaseGate took %v with a delete that never answers, want it cut at about %v", took, gateFailWithin)
	}
}

// TestReleaseGate_LostAnswerSharesOneDeadline is the bound across the caller's deadline: a patch that
// ends at the caller's deadline, the fresh read that settles it and the failure teardown all end by one
// absolute time, the caller's deadline plus gateFailTimeout, even when the read is slow.
func TestReleaseGate_LostAnswerSharesOneDeadline(t *testing.T) {
	r := newGateRelRig(t)
	rec := r.record()
	rec.getDelay = 1500 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	deadline, _ := ctx.Deadline()
	r.g.set(func(g *gateFake) {
		g.patchErr = context.DeadlineExceeded // the patch ends at the caller's deadline, not applied
		g.beforePatch = func() { <-ctx.Done(); rec.patched() }
	})

	err := r.d.ReleaseGate(ctx, r.rel)
	if err == nil || gateRelNotReleased(err) {
		t.Fatalf("ReleaseGate = %v, want an unknown outcome", err)
	}
	reads := rec.kinds(true, "get")
	if len(reads) == 0 || reads[0].ctxErr != nil {
		t.Fatalf("reads after the patch %+v, want one on a live context", reads)
	}
	dels := gateRelCheckDeletes(t, rec, true)
	for _, d := range dels {
		if over := d.deadline.Sub(deadline) - gateFailTimeout; over > 200*time.Millisecond {
			t.Errorf("a delete may run %v past the caller's deadline plus %v, want one shared deadline", over, gateFailTimeout)
		}
		if reads[0].deadline.After(d.deadline) {
			t.Errorf("the settling read ends at %v, after the teardown's %v", reads[0].deadline, d.deadline)
		}
	}
}

// TestReleaseGate_OverlappingCalls: one call owns the release. An overlapping call answers an unknown
// outcome, sends no patch and tears nothing down, whether the owner's patch applies or is unresolved.
func TestReleaseGate_OverlappingCalls(t *testing.T) {
	for _, tc := range []struct {
		name         string
		script       func(g *gateFake)
		wantOwnerNil bool
		wantReleased bool
		wantTorn     bool
	}{
		{"the first patch applies", func(*gateFake) {}, true, true, false},
		{"the first patch is unresolved", func(g *gateFake) { g.patchErr = apierrors.NewInternalError(errors.New("etcd is down")) }, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newGateRelRig(t)
			var second error
			r.g.set(func(g *gateFake) {
				tc.script(g)
				g.beforePatch = func() { second = r.d.ReleaseGate(context.Background(), r.rel) } // while the first patch is out
			})
			err := r.d.ReleaseGate(context.Background(), r.rel)
			if (err == nil) != tc.wantOwnerNil || gateRelNotReleased(err) {
				t.Errorf("the first ReleaseGate = %v, want nil %v and not ErrGateNotReleased", err, tc.wantOwnerNil)
			}
			if !errors.Is(second, errGateBusy) || gateRelNotReleased(second) {
				t.Errorf("the overlapping ReleaseGate = %v, want the in-progress error, an unknown outcome", second)
			}
			if n := r.patches(); n != 1 {
				t.Errorf("%d patches sent, want 1", n)
			}
			if released, _, ending := r.flags(); released != tc.wantReleased || ending != tc.wantTorn {
				t.Errorf("released = %v, ending = %v; want %v, %v", released, ending, tc.wantReleased, tc.wantTorn)
			}
			if tc.wantReleased && gatePodUID(t, r.cs, r.sb.Ref) != gateUID(1) {
				t.Error("a call tore down the pod that was released")
			}
		})
	}

	t.Run("concurrent callers", func(t *testing.T) {
		r := newGateRelRig(t)
		const callers = 8
		errs := make([]error, callers)
		var wg sync.WaitGroup
		for i := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs[i] = r.d.ReleaseGate(context.Background(), r.rel)
			}()
		}
		wg.Wait()
		nils := 0
		for _, err := range errs {
			if err == nil {
				nils++
			} else if gateRelNotReleased(err) {
				t.Errorf("a call answered ErrGateNotReleased for a pod that was released: %v", err)
			}
		}
		if nils != 1 || r.patches() != 1 {
			t.Errorf("%d calls answered nil with %d patches, want one of each", nils, r.patches())
		}
		if released, _, ending := r.flags(); !released || ending || gatePodUID(t, r.cs, r.sb.Ref) != gateUID(1) {
			t.Errorf("released = %v, ending = %v; want released and left standing", released, ending)
		}
	})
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

// TestAwaitGatedStart_OverlappingAwaits: one await owns the entry. An overlapping await answers the
// in-progress error at once, not ErrGateGone, which is for a pod that is gone (answered once the entry is
// removed): it does not resume the clock, hand off or clean up, so the clock resumes once and
// the owner's start is reported.
func TestAwaitGatedStart_OverlappingAwaits(t *testing.T) {
	t.Run("one waiter is blocked in its waits", func(t *testing.T) {
		r := newGateRelRig(t)
		r.release()
		r.running()
		const used, hold = 20 * time.Second, 10 * time.Minute
		base := time.Now()
		now := base.Add(used + hold)
		r.e.clock.now = func() time.Time { return now }
		r.e.clock.begin, r.e.pausedAt = base, base.Add(used)

		var second error
		var secondWhere *runner.SandboxWhere
		var beginAtSecond, beginAfterSecond time.Time
		r.onGet(1, func() error { // the owner's first wait is reading the pod
			beginAtSecond = r.e.clock.begin
			secondWhere, second = r.d.AwaitGatedStart(context.Background(), r.rel, nil)
			beginAfterSecond = r.e.clock.begin
			return nil
		})
		if _, err := r.await(); err != nil {
			t.Fatalf("the owner's AwaitGatedStart = %v, want a start", err)
		}
		if !errors.Is(second, errGateBusy) || errors.Is(second, runner.ErrGateGone) || secondWhere != nil {
			t.Errorf("the overlapping AwaitGatedStart = %v, %v; want the in-progress error, not ErrGateGone, and no start", secondWhere, second)
		}
		if !beginAtSecond.Equal(beginAfterSecond) {
			t.Error("the overlapping await moved the start clock")
		}
		if elapsed := r.e.clock.now().Sub(r.e.clock.begin); elapsed != used {
			t.Errorf("elapsed on the start clock = %v, want %v: the clock resumed more than once", elapsed, used)
		}
		if gateEntry(r.d, r.spec.RunID) != nil {
			t.Error("the entry stayed after the owner's start was reported")
		}
		if gatePodUID(t, r.cs, r.sb.Ref) != gateUID(1) {
			t.Error("the overlapping await tore the started pod down")
		}
		if _, _, ending := r.flags(); ending {
			t.Error("a teardown ran through the entry")
		}
	})

	t.Run("after the start was reported", func(t *testing.T) {
		r := newGateRelRig(t)
		r.release()
		r.running()
		if _, err := r.await(); err != nil {
			t.Fatalf("AwaitGatedStart = %v, want a start", err)
		}
		if _, err := r.await(); !errors.Is(err, runner.ErrGateGone) || errors.Is(err, errGateBusy) {
			t.Errorf("a second AwaitGatedStart after the handoff = %v, want ErrGateGone", err)
		}
		if gatePodUID(t, r.cs, r.sb.Ref) != gateUID(1) {
			t.Error("the second await tore the started pod down")
		}
	})

	t.Run("concurrent callers", func(t *testing.T) {
		r := newGateRelRig(t)
		r.release()
		r.running()
		const callers = 8
		errs := make([]error, callers)
		var wg sync.WaitGroup
		for i := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				_, errs[i] = r.await()
			}()
		}
		wg.Wait()
		starts := 0
		for _, err := range errs {
			switch {
			case err == nil:
				starts++
			case !errors.Is(err, runner.ErrGateGone) && !errors.Is(err, errGateBusy):
				t.Errorf("an await answered %v, want a start, the in-progress error or ErrGateGone", err)
			}
		}
		if starts != 1 {
			t.Errorf("%d awaits reported a start, want 1", starts)
		}
		if _, _, ending := r.flags(); ending || gatePodUID(t, r.cs, r.sb.Ref) != gateUID(1) || gateEntry(r.d, r.spec.RunID) != nil {
			t.Error("the awaits tore the started pod down, or left its entry")
		}
	})
}

// TestReleaseGate_OverdueDeadlineBoundsCleanup: when the caller's deadline has already passed by the time a
// failure is seen, the read that settles a lost answer and the failure teardown both end by that deadline
// plus the allowance, not by the allowance from the time of the failure. The teardown's context is still
// its own: live, and not cut by the caller's cancellation.
func TestReleaseGate_OverdueDeadlineBoundsCleanup(t *testing.T) {
	for _, tc := range []struct {
		name   string
		script func(r *gateRelRig, rec *gateRelRecorder)
	}{
		{"a field of the pod is wrong", func(r *gateRelRig, _ *gateRelRecorder) {
			r.change(func(p *corev1.Pod) { p.Spec.NodeName = "node-1" })
		}},
		{"the patch's answer is lost", func(r *gateRelRig, rec *gateRelRecorder) {
			r.g.set(func(g *gateFake) {
				g.patchErr = context.DeadlineExceeded
				g.beforePatch = rec.patched
			})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newGateRelRig(t)
			rec := r.record()
			tc.script(r, rec)
			overdue := time.Now().Add(-10 * time.Second)
			ctx, cancel := context.WithDeadline(context.Background(), overdue)
			defer cancel()

			if err := r.d.ReleaseGate(ctx, r.rel); err == nil {
				t.Fatal("ReleaseGate = nil, want an error")
			}
			wantLimit := overdue.Add(gateFailTimeout)
			dels := gateRelCheckDeletes(t, rec, tc.name != "a field of the pod is wrong")
			for _, d := range dels {
				if !d.deadline.Equal(wantLimit) {
					t.Errorf("a pod %s ends at %v, want the overdue deadline plus %v = %v", d.kind, d.deadline, gateFailTimeout, wantLimit)
				}
			}
			for _, rd := range rec.kinds(true, "get") {
				if rd.deadline.After(wantLimit) {
					t.Errorf("a read ends at %v, after %v", rd.deadline, wantLimit)
				}
			}
		})
	}
}

// runnerHeldCreate is a held create on a runner of a run with no extra containers, against a stand-in proxy,
// its agent pod then stored as an API server stores one: Pending, with a creation time and a resourceVersion.
// A node named node is in the cluster before the create, when set.
func runnerHeldCreate(t *testing.T, node string) (*runnerHarness, runner.GateRelease) {
	t.Helper()
	gateShortTeardownWait(t)
	px := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(px.Close)
	h := newRunnerHarness(t)
	if node != "" {
		h.node(t, node, "uid-"+node, "m1", "s1", "10.0.0.5")
	}
	h.d.cfg.ProxyImage = "registry.example/wardyn-proxy:pinned"
	h.d.cfg.Sink = &fakeSink{h: h}
	h.d.cfg.ControlPlaneRelay = func(*url.URL) (string, error) { return "10.96.0.40", nil }
	installProbedProxyReactor(h, px.Listener.Addr().String(), nil)
	installGateFake(h.cs)
	setGatedStart(h.d, "")
	spec := testSandboxSpec()
	spec.RunID, spec.GateAgent = h.runID, true
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sb, err := h.d.CreateSandbox(ctx, spec)
	if err != nil || sb.GateUID == "" {
		t.Fatalf("held CreateSandbox on a runner = %+v, %v; want a held sandbox", sb, err)
	}
	changeAgentPod(t, h.cs, sb.Ref, func(p *corev1.Pod) {
		p.Status.Phase, p.ResourceVersion, p.CreationTimestamp = corev1.PodPending, "100", metav1.Now()
	})
	return h, runner.GateRelease{Ref: sb.Ref, PodUID: sb.GateUID, PolicyGeneration: gateRelGeneration}
}

// hasBracket reports whether reads of the pod named name go through its node-evidence bracket.
func hasBracket(d *Driver, name string) bool {
	_, ok := d.brackets.Load(name)
	return ok
}

// TestHeldBracket_RunnerLifetime: on a runner, the held agent pod's node-evidence bracket outlives the held
// create, so the release and the wait read the pod through it while it binds; an await refused before the
// release keeps it. The start's handoff, a refused release and a teardown each end it.
func TestHeldBracket_RunnerLifetime(t *testing.T) {
	t.Run("through the release to the handoff", func(t *testing.T) {
		h, rel := runnerHeldCreate(t, "")
		if !hasBracket(h.d, rel.Ref) {
			t.Fatal("no bracket for the held agent pod once the create returned")
		}
		if hasBracket(h.d, proxyPodName(h.runID)) {
			t.Error("the proxy pod's bracket outlived the create")
		}
		if err := h.d.ReleaseGate(context.Background(), rel); err != nil {
			t.Fatalf("ReleaseGate = %v, want nil", err)
		}
		if !hasBracket(h.d, rel.Ref) {
			t.Fatal("the release ended the bracket before the pod could bind")
		}
		changeAgentPod(t, h.cs, rel.Ref, func(p *corev1.Pod) {
			p.Status.Phase = corev1.PodRunning
			p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: mainContainerName, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}
		})
		if _, err := h.d.AwaitGatedStart(context.Background(), rel, nil); err != nil {
			t.Fatalf("AwaitGatedStart = %v, want a start", err)
		}
		if hasBracket(h.d, rel.Ref) || gateEntry(h.d, h.runID) != nil {
			t.Error("the handoff left the bracket or the entry")
		}
	})

	t.Run("an await before the release keeps it for the binding", func(t *testing.T) {
		h, rel := runnerHeldCreate(t, "n1")
		if _, err := h.d.AwaitGatedStart(context.Background(), rel, nil); !errors.Is(err, runner.ErrGateGone) {
			t.Fatalf("AwaitGatedStart before the release = %v, want ErrGateGone", err)
		}
		if !hasBracket(h.d, rel.Ref) || gateEntry(h.d, h.runID) == nil {
			t.Fatal("an await refused before the release ended the bracket or the entry")
		}
		if err := h.d.ReleaseGate(context.Background(), rel); err != nil {
			t.Fatalf("ReleaseGate = %v, want nil", err)
		}
		changeAgentPod(t, h.cs, rel.Ref, func(p *corev1.Pod) {
			p.Spec.NodeName, p.Status.Phase = "n1", corev1.PodRunning
			p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: mainContainerName, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}
		})
		if _, err := h.d.AwaitGatedStart(context.Background(), rel, nil); err != nil {
			t.Fatalf("AwaitGatedStart = %v, want a start", err)
		}
		if pe := h.ev.get(t, h.runID).Pods[componentAgent]; pe == nil || pe.NodeName != "n1" || pe.PostBind == nil {
			t.Errorf("agent pod evidence %+v; want the binding to n1 read through the bracket", pe)
		}
		if hasBracket(h.d, rel.Ref) {
			t.Error("the handoff left the bracket")
		}
	})

	t.Run("a refused release", func(t *testing.T) {
		h, rel := runnerHeldCreate(t, "")
		changeAgentPod(t, h.cs, rel.Ref, func(p *corev1.Pod) { p.Labels = map[string]string{"app": "relabelled"} })
		if err := h.d.ReleaseGate(context.Background(), rel); !gateRelNotReleased(err) {
			t.Fatalf("ReleaseGate = %v, want ErrGateNotReleased", err)
		}
		if hasBracket(h.d, rel.Ref) {
			t.Error("the refused release's teardown left the bracket")
		}
	})

	t.Run("a teardown during the hold", func(t *testing.T) {
		h, rel := runnerHeldCreate(t, "")
		_ = h.d.KillSandbox(context.Background(), rel.Ref) // the bracket ends whatever the teardown answers
		if hasBracket(h.d, rel.Ref) {
			t.Error("the teardown left the bracket")
		}
	})
}
