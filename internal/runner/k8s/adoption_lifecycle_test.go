// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

var configMapsGVR = schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}

// governedRig is a driver with one governed namespace (adoptionTestNS) beside the runs namespace.
type governedRig struct {
	d  *Driver
	cs *fake.Clientset
}

func newGovernedRig(t *testing.T) *governedRig {
	t.Helper()
	d, cs := newTestDriver(t, Config{})
	d.cfg.AdoptionNamespaces = []string{adoptionTestNS}
	return &governedRig{d: d, cs: cs}
}

// governedPod makes a governed pod of the run in the governed namespace. A gated pod carries the adoption gate.
func (r *governedRig) governedPod(t *testing.T, id uuid.UUID, name string, gated bool, phase corev1.PodPhase) {
	t.Helper()
	p := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: adoptionTestNS, Labels: wardynLabels(id, componentAdopted, nil)},
		Status:     corev1.PodStatus{Phase: phase},
	}
	if gated {
		p.Spec.SchedulingGates = []corev1.PodSchedulingGate{{Name: adoptionGate}}
	}
	if _, err := r.cs.CoreV1().Pods(adoptionTestNS).Create(context.Background(), p, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

// governedObjects makes the run's NetworkPolicy and the two ConfigMaps in the governed namespace.
func (r *governedRig) governedObjects(t *testing.T, id uuid.UUID) {
	t.Helper()
	np := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: adoptedNetPolName(id), Namespace: adoptionTestNS, Labels: wardynLabels(id, componentAdopted, nil)},
		Spec:       adoptedNetPolSpec(id, testNamespace),
	}
	if _, err := r.cs.NetworkingV1().NetworkPolicies(adoptionTestNS).Create(context.Background(), np, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{adoptionEnvConfigMapName(id), adoptionCAConfigMapName(id)} {
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: adoptionTestNS, Labels: wardynLabels(id, componentAdopted, nil)}}
		if _, err := r.cs.CoreV1().ConfigMaps(adoptionTestNS).Create(context.Background(), cm, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
}

func (r *governedRig) count(t *testing.T, gvr schema.GroupVersionResource, kind string) int {
	t.Helper()
	list, err := r.cs.Tracker().List(gvr, schema.GroupVersionKind{Group: gvr.Group, Version: gvr.Version, Kind: kind}, adoptionTestNS)
	if err != nil {
		t.Fatal(err)
	}
	return meta.LenList(list)
}

// podsLeft counts the run's governed pods straight from the tracker, so a reactor may call it: a call through the
// clientset from inside a reactor would wait on the fake's own lock.
func (r *governedRig) podsLeft(t *testing.T, id uuid.UUID) int {
	t.Helper()
	list, err := r.cs.Tracker().List(podsGVR, schema.GroupVersionKind{Version: "v1", Kind: "Pod"}, adoptionTestNS)
	if err != nil {
		t.Error(err)
		return 0
	}
	n := 0
	for _, p := range list.(*corev1.PodList).Items {
		if p.Labels[labelRun] == id.String() && p.Labels[labelComponent] == componentAdopted {
			n++
		}
	}
	return n
}

// podsIn is how many pods of the run are left in the governed namespace.
func (r *governedRig) podsIn(t *testing.T, id uuid.UUID) int {
	t.Helper()
	pods, err := r.cs.CoreV1().Pods(adoptionTestNS).List(context.Background(), metav1.ListOptions{LabelSelector: adoptedPodSelector(id)})
	if err != nil {
		t.Fatal(err)
	}
	return len(pods.Items)
}

func (r *governedRig) netPolExists(t *testing.T, id uuid.UUID) bool {
	t.Helper()
	_, err := r.cs.NetworkingV1().NetworkPolicies(adoptionTestNS).Get(context.Background(), adoptedNetPolName(id), metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	return err == nil
}

// holdPodDelete makes a delete of the run's governed pods answer success and remove nothing, as a pod held by its
// grace period does. release removes them.
func (r *governedRig) holdPodDelete() (release func(t *testing.T, id uuid.UUID)) {
	r.cs.PrependReactor("delete-collection", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if a.GetNamespace() == adoptionTestNS {
			return true, nil, nil
		}
		return false, nil, nil
	})
	return func(t *testing.T, id uuid.UUID) {
		t.Helper()
		pods, err := r.cs.CoreV1().Pods(adoptionTestNS).List(context.Background(), metav1.ListOptions{LabelSelector: adoptedPodSelector(id)})
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range pods.Items {
			if err := r.cs.Tracker().Delete(podsGVR, adoptionTestNS, p.Name); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// recordCalls notes every call that changes or lists pods, ConfigMaps and NetworkPolicies, in order, and falls
// through to the tracker. check, when set, runs on each call before it is noted.
func recordCalls(cs *fake.Clientset, check func(verb, resource, ns string)) (calls func() []string) {
	var mu sync.Mutex
	var got []string
	cs.PrependReactor("*", "*", func(a clienttesting.Action) (bool, runtime.Object, error) {
		switch a.GetResource().Resource {
		case "pods", "configmaps", "networkpolicies", "secrets":
		default:
			return false, nil, nil
		}
		if check != nil {
			check(a.GetVerb(), a.GetResource().Resource, a.GetNamespace())
		}
		mu.Lock()
		got = append(got, a.GetVerb()+" "+a.GetResource().Resource+" "+a.GetNamespace())
		mu.Unlock()
		return false, nil, nil
	})
	return func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), got...)
	}
}

func indexOf(calls []string, want string) int {
	for i, c := range calls {
		if c == want {
			return i
		}
	}
	return -1
}

// TestTeardownAdoptedPodsBeforeNetPols: a governed run's pods go and are waited on before its ConfigMaps and its
// NetworkPolicy, and all of that before the runs namespace's objects. While the pod still lists, no NetworkPolicy
// delete is sent.
func TestTeardownAdoptedPodsBeforeNetPols(t *testing.T) {
	r := newGovernedRig(t)
	spec := createdSandbox(t, r.d, r.cs)
	id := spec.RunID
	// The governed run has no agent pod in the runs namespace.
	if err := r.cs.CoreV1().Pods(testNamespace).Delete(context.Background(), agentPodName(id), metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	r.governedPod(t, id, "platform-pod", false, corev1.PodRunning)
	r.governedObjects(t, id)
	release := r.holdPodDelete()

	var netPolWhilePodListed bool
	calls := recordCalls(r.cs, func(verb, resource, ns string) {
		if ns == adoptionTestNS && resource == "networkpolicies" && verb == "delete" && r.podsLeft(t, id) > 0 {
			netPolWhilePodListed = true
		}
	})
	r.cs.ClearActions()
	go func() { // the kubelet finishes after a moment
		time.Sleep(3 * k8sPollInterval)
		release(t, id)
	}()

	zero := int64(0)
	if err := r.d.teardownByRunID(context.Background(), id, &zero); err != nil {
		t.Fatalf("teardownByRunID: %v", err)
	}
	if netPolWhilePodListed {
		t.Fatal("the governed NetworkPolicy was deleted while a governed pod of the run still listed")
	}
	got := calls()
	order := []string{
		"delete-collection pods " + adoptionTestNS,
		"delete-collection configmaps " + adoptionTestNS,
		"delete networkpolicies " + adoptionTestNS,
		"delete-collection pods " + testNamespace,
		"delete-collection networkpolicies " + testNamespace,
	}
	prev := -1
	for _, want := range order {
		i := indexOf(got, want)
		if i < 0 || i < prev {
			t.Fatalf("call %q at %d, after index %d; calls: %v", want, i, prev, got)
		}
		prev = i
	}
	if r.podsIn(t, id) != 0 || r.netPolExists(t, id) || r.count(t, configMapsGVR, "ConfigMap") != 0 {
		t.Fatal("governed objects left after teardown")
	}
	if got := runObjectCounts(t, r.cs, id); got != (runObjects{}) {
		t.Fatalf("runs namespace objects left: %+v", got)
	}
}

// TestTeardownAdoptedWaitFailureKeepsNetPol: the governed pod never goes, so teardown fails and the NetworkPolicy
// stays, as do the runs namespace's objects.
func TestTeardownAdoptedWaitFailureKeepsNetPol(t *testing.T) {
	r := newGovernedRig(t)
	prev := teardownWaitFor
	teardownWaitFor = func(*int64) time.Duration { return 300 * time.Millisecond }
	t.Cleanup(func() { teardownWaitFor = prev })
	id := uuid.New()
	r.governedPod(t, id, "platform-pod", false, corev1.PodRunning)
	r.governedObjects(t, id)
	r.holdPodDelete()

	zero := int64(0)
	err := r.d.teardownByRunID(context.Background(), id, &zero)
	if err == nil {
		t.Fatal("teardown succeeded with a governed pod that never went")
	}
	if !r.netPolExists(t, id) {
		t.Fatal("the governed NetworkPolicy was deleted while the pod was still there")
	}
	if n := r.count(t, configMapsGVR, "ConfigMap"); n != 2 {
		t.Fatalf("%d ConfigMaps left, want both kept", n)
	}
}

// TestKillSandboxReachesAdoptedPods: a kill by the run's sandbox ref, with no agent pod in the runs namespace,
// deletes the governed pod.
func TestKillSandboxReachesAdoptedPods(t *testing.T) {
	r := newGovernedRig(t)
	id := uuid.New()
	r.governedPod(t, id, "platform-pod", false, corev1.PodRunning)
	r.governedObjects(t, id)

	if err := r.d.KillSandbox(context.Background(), agentPodName(id)); err != nil {
		t.Fatalf("KillSandbox: %v", err)
	}
	if r.podsIn(t, id) != 0 || r.netPolExists(t, id) {
		t.Fatal("the governed pod or its NetworkPolicy survived the kill")
	}
}

// TestTeardownNonAdoptedIgnoresBrokenGovernedNamespace: a run with nothing in a governed namespace still ends when
// that namespace cannot be read, and the failure is logged. A namespace that holds no policy of the run is no
// failure either.
func TestTeardownNonAdoptedIgnoresBrokenGovernedNamespace(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error // nil: every governed namespace answers not found
	}{
		{"forbidden", apierrors.NewForbidden(schema.GroupResource{Resource: "networkpolicies"}, "x", errors.New("no"))},
		{"server error", apierrors.NewInternalError(errors.New("boom"))},
		{"not found everywhere", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, cs := newTestDriver(t, Config{})
			d.cfg.AdoptionNamespaces = []string{adoptionTestNS}
			spec := createdSandbox(t, d, cs)
			if tc.err != nil {
				cs.PrependReactor("get", "networkpolicies", func(a clienttesting.Action) (bool, runtime.Object, error) {
					if a.GetNamespace() == adoptionTestNS {
						return true, nil, tc.err
					}
					return false, nil, nil
				})
			}
			if err := d.KillSandbox(context.Background(), agentPodName(spec.RunID)); err != nil {
				t.Fatalf("KillSandbox: %v", err)
			}
			assertRunObjectsGone(t, cs, spec.RunID)
		})
	}
}

// twoNamespaceRun is a governed run whose pod, ConfigMaps and NetworkPolicy are in team-b, the second of two governed
// namespaces, beside its proxy pod, Secret and NetworkPolicies in the runs namespace. It has no agent pod there. The
// first governed namespace, team-a, answers 403 to a delete of pods when refuse is set.
func twoNamespaceRun(t *testing.T, refuse bool) (d *Driver, cs *fake.Clientset, id uuid.UUID, own string) {
	t.Helper()
	own = "team-b"
	d, cs = newTestDriver(t, Config{})
	d.cfg.AdoptionNamespaces = []string{adoptionTestNS, own}
	spec := createdSandbox(t, d, cs)
	id = spec.RunID
	ctx := context.Background()
	if err := cs.CoreV1().Pods(testNamespace).Delete(ctx, agentPodName(id), metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "platform-pod", Namespace: own, Labels: wardynLabels(id, componentAdopted, nil)},
		Status:     corev1.PodStatus{Phase: corev1.PodRunning},
	}
	if _, err := cs.CoreV1().Pods(own).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	np := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: adoptedNetPolName(id), Namespace: own, Labels: wardynLabels(id, componentAdopted, nil)},
		Spec:       adoptedNetPolSpec(id, testNamespace),
	}
	if _, err := cs.NetworkingV1().NetworkPolicies(own).Create(ctx, np, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{adoptionEnvConfigMapName(id), adoptionCAConfigMapName(id)} {
		cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: own, Labels: wardynLabels(id, componentAdopted, nil)}}
		if _, err := cs.CoreV1().ConfigMaps(own).Create(ctx, cm, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	if refuse {
		cs.PrependReactor("delete-collection", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
			if a.GetNamespace() == adoptionTestNS {
				return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "", errors.New("no deletecollection here"))
			}
			return false, nil, nil
		})
	}
	return d, cs, id, own
}

// TestTeardownGovernedRunGoesOnPastARefusingNamespace: a governed run in the second of two governed namespaces still
// has everything removed when the first refuses the pod delete (a 403): its pod, ConfigMaps and NetworkPolicy there,
// and its proxy pod, Secret and NetworkPolicies in the runs namespace. The run's own namespace is torn down before
// the refusing one, and the refusal is returned, so the kill is not reported as done.
func TestTeardownGovernedRunGoesOnPastARefusingNamespace(t *testing.T) {
	d, cs, id, own := twoNamespaceRun(t, true)
	ctx := context.Background()
	calls := recordCalls(cs, nil)
	cs.ClearActions()

	zero := int64(0)
	err := d.teardownByRunID(ctx, id, &zero)
	if err == nil || !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), adoptionTestNS) {
		t.Fatalf("teardownByRunID = %v, want the refusing namespace's Forbidden error", err)
	}
	if errors.Is(err, runner.ErrTeardownConfirming) {
		t.Fatalf("a refusal reads as stopping: %v", err)
	}
	pods, perr := cs.CoreV1().Pods(own).List(ctx, metav1.ListOptions{LabelSelector: adoptedPodSelector(id)})
	if perr != nil || len(pods.Items) != 0 {
		t.Fatalf("the run's pods in %s: %v, %v, want none", own, pods, perr)
	}
	if _, gerr := cs.NetworkingV1().NetworkPolicies(own).Get(ctx, adoptedNetPolName(id), metav1.GetOptions{}); !apierrors.IsNotFound(gerr) {
		t.Fatalf("the run's NetworkPolicy in %s: get = %v, want gone", own, gerr)
	}
	cms, lerr := cs.CoreV1().ConfigMaps(own).List(ctx, metav1.ListOptions{})
	if lerr != nil || len(cms.Items) != 0 {
		t.Fatalf("ConfigMaps left in %s: %v, %v", own, cms, lerr)
	}
	assertRunObjectsGone(t, cs, id)
	got := calls()
	ownCall, refusedCall := indexOf(got, "delete-collection pods "+own), indexOf(got, "delete-collection pods "+adoptionTestNS)
	if ownCall < 0 || refusedCall < 0 || ownCall > refusedCall {
		t.Fatalf("the run's own namespace must be torn down before the refusing one; calls: %v", got)
	}
}

// TestTeardownGovernedRunStoppingBesideARefusal: the run's own namespace still has its pod stopping (not a failure)
// while another governed namespace refuses. The answer is the failure, never "stopping", which the API would retry
// without recording an error; with no refusal beside it the same run reads as stopping.
func TestTeardownGovernedRunStoppingBesideARefusal(t *testing.T) {
	for _, tc := range []struct {
		name     string
		refusal  bool
		stopping bool
	}{
		{"stopping beside a refusal", true, false},
		{"stopping alone", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, cs, id, own := twoNamespaceRun(t, tc.refusal)
			ctx := context.Background()
			prev := teardownWaitFor
			teardownWaitFor = func(*int64) time.Duration { return time.Second }
			t.Cleanup(func() { teardownWaitFor = prev })
			// The pod in the run's own namespace is held by its grace period: deleted, not yet gone.
			cs.PrependReactor("delete-collection", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
				return a.GetNamespace() == own, nil, nil
			})
			pod, err := cs.CoreV1().Pods(own).Get(ctx, "platform-pod", metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			now := metav1.Now()
			pod.DeletionTimestamp = &now
			if _, err := cs.CoreV1().Pods(own).Update(ctx, pod, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}

			zero := int64(0)
			err = d.teardownByRunID(ctx, id, &zero)
			if err == nil {
				t.Fatal("teardownByRunID answered nil with a pod still stopping")
			}
			if got := errors.Is(err, runner.ErrTeardownConfirming); got != tc.stopping {
				t.Fatalf("errors.Is(ErrTeardownConfirming) = %v, want %v: %v", got, tc.stopping, err)
			}
			if tc.refusal && !apierrors.IsForbidden(err) {
				t.Fatalf("the refusal is missing from %v", err)
			}
		})
	}
}

// TestWaitAdopted: the released governed pod's end is the run's.
func TestWaitAdopted(t *testing.T) {
	failed := func(codes ...int32) func(*corev1.Pod) {
		return func(p *corev1.Pod) {
			p.Status.Phase = corev1.PodFailed
			for i, c := range codes {
				p.Status.ContainerStatuses = append(p.Status.ContainerStatuses, corev1.ContainerStatus{
					Name: fmt.Sprintf("c%d", i), State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: c}},
				})
			}
		}
	}
	for _, tc := range []struct {
		name string
		run  func(t *testing.T, r *governedRig, id uuid.UUID) // arranges the pods, after Wait began
		want int
	}{
		{"succeeded", func(t *testing.T, r *governedRig, id uuid.UUID) {
			r.governedPod(t, id, "platform-pod", false, corev1.PodSucceeded)
		}, 0},
		{"failed with an exit code", func(t *testing.T, r *governedRig, id uuid.UUID) {
			r.governedPod(t, id, "platform-pod", false, corev1.PodPending)
			setPodStatus(t, r.cs, adoptionTestNS, "platform-pod", func(s *corev1.PodStatus) {
				p := &corev1.Pod{}
				failed(0, 3, 5)(p)
				*s = p.Status
			})
		}, 3},
		{"failed with no exit code", func(t *testing.T, r *governedRig, id uuid.UUID) {
			r.governedPod(t, id, "platform-pod", false, corev1.PodFailed)
		}, 1},
		{"deleted from outside", func(t *testing.T, r *governedRig, id uuid.UUID) {
			r.governedPod(t, id, "platform-pod", false, corev1.PodRunning)
			go func() {
				time.Sleep(3 * k8sPollInterval)
				_ = r.cs.Tracker().Delete(podsGVR, adoptionTestNS, "platform-pod")
			}()
		}, notFoundExitCode},
		{"released pod deleted while a held replacement exists", func(t *testing.T, r *governedRig, id uuid.UUID) {
			r.governedPod(t, id, "platform-pod", false, corev1.PodRunning)
			r.governedPod(t, id, "replacement", true, corev1.PodPending)
			go func() {
				time.Sleep(3 * k8sPollInterval)
				_ = r.cs.Tracker().Delete(podsGVR, adoptionTestNS, "platform-pod")
			}()
		}, notFoundExitCode},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newGovernedRig(t)
			id := uuid.New()
			r.governedObjects(t, id)
			tc.run(t, r, id)
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			got, err := r.d.Wait(ctx, agentPodName(id))
			if err != nil {
				t.Fatalf("Wait: %v", err)
			}
			if got != tc.want {
				t.Fatalf("Wait = %d, want %d", got, tc.want)
			}
		})
	}
}

// TestStatusAdoptedGateState: Status of a governed run reads its governed pod, with the gate state.
func TestStatusAdoptedGateState(t *testing.T) {
	for _, tc := range []struct {
		name      string
		pods      func(t *testing.T, r *governedRig, id uuid.UUID)
		wantState types.RunState
		wantGate  string
		wantMsg   string
	}{
		{"held", func(t *testing.T, r *governedRig, id uuid.UUID) {
			r.governedPod(t, id, "platform-pod", true, corev1.PodPending)
		}, types.RunStarting, "held", "pod: Pending"}, // a starting pod's message says what it waits on (waitingReason)
		{"released and running", func(t *testing.T, r *governedRig, id uuid.UUID) {
			r.governedPod(t, id, "platform-pod", false, corev1.PodRunning)
		}, types.RunRunning, "released", ""},
		{"released pod wins over a held one", func(t *testing.T, r *governedRig, id uuid.UUID) {
			r.governedPod(t, id, "aaa-held", true, corev1.PodPending)
			r.governedPod(t, id, "platform-pod", false, corev1.PodRunning)
		}, types.RunRunning, "released", ""},
		{"no pod", func(t *testing.T, r *governedRig, id uuid.UUID) {}, types.RunStopped, "", "adopted pod not found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newGovernedRig(t)
			id := uuid.New()
			r.governedObjects(t, id)
			tc.pods(t, r, id)
			st, err := r.d.Status(context.Background(), agentPodName(id))
			if err != nil {
				t.Fatalf("Status: %v", err)
			}
			if st.State != tc.wantState || st.GateState != tc.wantGate || st.Message != tc.wantMsg {
				t.Fatalf("Status = %+v, want state %s gate %q message %q", st, tc.wantState, tc.wantGate, tc.wantMsg)
			}
		})
	}
}

// TestSweepFindsAdoptedLeftovers: a governed run's NetworkPolicy, left with no pod anywhere, names an orphan, and
// the sweep tears the governed objects down.
func TestSweepFindsAdoptedLeftovers(t *testing.T) {
	r := newGovernedRig(t)
	id := uuid.New()
	r.governedPod(t, id, "platform-pod", false, corev1.PodRunning)
	r.governedObjects(t, id)
	live := uuid.New()
	r.governedObjects(t, live)

	swept, err := r.d.SweepOrphanedSandboxes(context.Background(), time.Minute, func(runID uuid.UUID) bool { return runID == id })
	if err != nil {
		t.Fatalf("SweepOrphanedSandboxes: %v", err)
	}
	if swept != 1 {
		t.Fatalf("swept %d runs, want 1", swept)
	}
	if r.podsIn(t, id) != 0 || r.netPolExists(t, id) {
		t.Fatal("the orphan's governed pod or NetworkPolicy survived the sweep")
	}
	if !r.netPolExists(t, live) {
		t.Fatal("the sweep removed the NetworkPolicy of a live run")
	}
	// The namespace's default-deny survives, even with a run id label, as a policy made by hand may carry.
	plain, labelled := adoptionDefaultDeny(adoptionTestNS), adoptionDefaultDeny(adoptionTestNS)
	plain.Name, labelled.Name = adoptionDefaultDenyName, adoptionDefaultDenyName+"-labelled"
	labelled.Labels = wardynLabels(id, componentAdopted, nil)
	for _, np := range []*networkingv1.NetworkPolicy{plain, labelled} {
		if _, err := r.cs.NetworkingV1().NetworkPolicies(adoptionTestNS).Create(context.Background(), np, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.d.SweepOrphanedSandboxes(context.Background(), time.Minute, alwaysOrphan); err != nil {
		t.Fatalf("second sweep: %v", err)
	}
	for _, name := range []string{plain.Name, labelled.Name} {
		if _, err := r.cs.NetworkingV1().NetworkPolicies(adoptionTestNS).Get(context.Background(), name, metav1.GetOptions{}); err != nil {
			t.Fatalf("default-deny policy %s did not survive the sweep: %v", name, err)
		}
	}
}

// TestSweepGoesOnPastAnUnreadableGovernedNamespace: a governed namespace whose NetworkPolicies cannot be read is named
// in the sweep's error, and the orphans found in the runs namespace are still reclaimed. A run that also holds governed
// objects there keeps its governed pod and NetworkPolicy until a sweep can read the namespace.
func TestSweepGoesOnPastAnUnreadableGovernedNamespace(t *testing.T) {
	r := newGovernedRig(t)
	ordinary := createdSandbox(t, r.d, r.cs)
	governed := createdSandbox(t, r.d, r.cs)
	agePodsOfRun(t, r.cs, ordinary.RunID, time.Hour)
	agePodsOfRun(t, r.cs, governed.RunID, time.Hour)
	r.governedPod(t, governed.RunID, "platform-pod", false, corev1.PodRunning)
	r.governedObjects(t, governed.RunID)
	var broken atomic.Bool
	broken.Store(true)
	r.cs.PrependReactor("*", "networkpolicies", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if broken.Load() && a.GetNamespace() == adoptionTestNS {
			return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "networkpolicies"}, "", errors.New("no"))
		}
		return false, nil, nil
	})

	swept, err := r.d.SweepOrphanedSandboxes(context.Background(), time.Minute, alwaysOrphan)
	if err == nil || !strings.Contains(err.Error(), `"`+adoptionTestNS+`"`) {
		t.Errorf("SweepOrphanedSandboxes error = %v, want one naming %q", err, adoptionTestNS)
	}
	if swept != 2 {
		t.Errorf("swept %d runs, want 2", swept)
	}
	assertRunObjectsGone(t, r.cs, ordinary.RunID)
	assertRunObjectsGone(t, r.cs, governed.RunID)
	broken.Store(false)
	if !r.netPolExists(t, governed.RunID) || r.podsIn(t, governed.RunID) != 1 {
		t.Fatal("the governed pod or NetworkPolicy went while its namespace could not be read")
	}

	if swept, err = r.d.SweepOrphanedSandboxes(context.Background(), time.Minute, alwaysOrphan); err != nil || swept != 1 {
		t.Fatalf("second sweep = %d, %v, want 1, nil", swept, err)
	}
	if r.netPolExists(t, governed.RunID) || r.podsIn(t, governed.RunID) != 0 {
		t.Fatal("the governed objects survived a sweep that could read their namespace")
	}
}

// TestTeardownAdoptedGatedReplacement: a controller makes a deleted pod again at once, gated and with no node. Such
// a pod never ran, so teardown does not wait on it; a replacement that is ungated, has a node, or has lost Wardyn's
// gate to another controller's, may have run and does block, and the NetworkPolicy stays.
func TestTeardownAdoptedGatedReplacement(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mutate  func(p *corev1.Pod)
		wantErr bool
	}{
		{"gated, no node", func(p *corev1.Pod) {
			p.Spec.SchedulingGates = []corev1.PodSchedulingGate{{Name: adoptionGate}}
		}, false},
		{"released", func(p *corev1.Pod) { p.Status.Phase = corev1.PodRunning }, true},
		{"released, held only by another controller's gate", func(p *corev1.Pod) {
			p.Spec.SchedulingGates = []corev1.PodSchedulingGate{{Name: "other.example/gate"}}
		}, true},
		{"gated with a node", func(p *corev1.Pod) {
			p.Spec.SchedulingGates = []corev1.PodSchedulingGate{{Name: adoptionGate}}
			p.Spec.NodeName = "node-1"
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newGovernedRig(t)
			prev := teardownWaitFor
			teardownWaitFor = func(*int64) time.Duration { return 300 * time.Millisecond }
			t.Cleanup(func() { teardownWaitFor = prev })
			id := uuid.New()
			r.governedPod(t, id, "platform-pod", false, corev1.PodRunning)
			r.governedObjects(t, id)
			// A delete of the run's pods removes them and makes the replacement. It works on the tracker, as a call
			// through the clientset from inside a reactor would wait on the fake's own lock.
			r.cs.PrependReactor("delete-collection", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
				if a.GetNamespace() != adoptionTestNS {
					return false, nil, nil
				}
				if err := r.cs.Tracker().Delete(podsGVR, adoptionTestNS, "platform-pod"); err != nil && !apierrors.IsNotFound(err) {
					t.Error(err)
				}
				repl := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "replacement", Namespace: adoptionTestNS, Labels: wardynLabels(id, componentAdopted, nil)}}
				tc.mutate(repl)
				if err := r.cs.Tracker().Add(repl); err != nil && !apierrors.IsAlreadyExists(err) {
					t.Error(err)
				}
				return true, nil, nil
			})

			zero := int64(0)
			err := r.d.teardownByRunID(context.Background(), id, &zero)
			if tc.wantErr {
				if err == nil {
					t.Fatal("teardown succeeded with a replacement pod that may have run")
				}
				if !r.netPolExists(t, id) {
					t.Fatal("the governed NetworkPolicy was deleted while a pod that may have run was still there")
				}
				return
			}
			if err != nil {
				t.Fatalf("teardownByRunID: %v", err)
			}
			if r.netPolExists(t, id) || r.count(t, configMapsGVR, "ConfigMap") != 0 {
				t.Fatal("governed objects left after teardown")
			}
		})
	}
}

// failNetPolGetOnce makes the first read of any NetworkPolicy in the governed namespace answer a server error.
func failNetPolGetOnce(cs *fake.Clientset) *atomic.Int32 {
	var calls atomic.Int32
	cs.PrependReactor("get", "networkpolicies", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if a.GetNamespace() == adoptionTestNS && calls.Add(1) == 1 {
			return true, nil, apierrors.NewInternalError(errors.New("boom"))
		}
		return false, nil, nil
	})
	return &calls
}

// TestWaitAdoptedSurvivesFailedNamespaceRead: one failed read of the governed namespace is retried, not read as a
// run with no pod: Wait answers the governed pod's own end, and nothing was deleted.
func TestWaitAdoptedSurvivesFailedNamespaceRead(t *testing.T) {
	r := newGovernedRig(t)
	id := uuid.New()
	r.governedObjects(t, id)
	r.governedPod(t, id, "platform-pod", false, corev1.PodSucceeded)
	calls := failNetPolGetOnce(r.cs)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	got, err := r.d.Wait(ctx, agentPodName(id))
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if got != 0 {
		t.Fatalf("Wait = %d, want 0 (the released pod succeeded)", got)
	}
	if n := calls.Load(); n < 2 {
		t.Fatalf("the namespace was read %d times, want a retry after the failed read", n)
	}
	if r.podsIn(t, id) != 1 || !r.netPolExists(t, id) {
		t.Fatal("a failed namespace read deleted the governed pod or its NetworkPolicy")
	}
}

// TestStatusAdoptedFailedNamespaceRead: a failed read of the governed namespace is an error, not "sandbox not
// found", and the next read answers the governed pod's state.
func TestStatusAdoptedFailedNamespaceRead(t *testing.T) {
	r := newGovernedRig(t)
	id := uuid.New()
	r.governedObjects(t, id)
	r.governedPod(t, id, "platform-pod", false, corev1.PodRunning)
	failNetPolGetOnce(r.cs)

	if st, err := r.d.Status(context.Background(), agentPodName(id)); err == nil {
		t.Fatalf("Status answered %+v on a failed namespace read, want an error", st)
	}
	st, err := r.d.Status(context.Background(), agentPodName(id))
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if st.State != types.RunRunning || st.GateState != "released" {
		t.Fatalf("Status = %+v, want running and released", st)
	}
}
