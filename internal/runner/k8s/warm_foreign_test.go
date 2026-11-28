// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"errors"
	"maps"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

// requireUntouched fails unless no pod delete was sent and the pod named name still has uid.
func requireUntouched(t *testing.T, cs *fake.Clientset, name, uid string) {
	t.Helper()
	if dels := deletesOf(cs, "pods"); len(dels) != 0 {
		t.Fatalf("%d pod deletes, want none: %v", len(dels), warmSeq(cs))
	}
	got, err := cs.Tracker().Get(podsGVR, testNamespace, name)
	if err != nil || string(got.(*corev1.Pod).UID) != uid {
		t.Fatalf("stored pod %s: %v, %v; want UID %s", name, got, err, uid)
	}
}

// requireBackedOffNoCreate fails unless pool is backed off and a second pass makes no create.
func requireBackedOffNoCreate(t *testing.T, d *Driver, cs *fake.Clientset, pool string) {
	t.Helper()
	if !d.warmBackedOff(pool) {
		t.Fatalf("pool %s is not backed off", pool)
	}
	cs.ClearActions()
	d.reconcileWarmPools(context.Background())
	if n := countOf(warmSeq(cs), "create pods"); n != 0 {
		t.Fatalf("second pass made %d creates, want none (backoff)", n)
	}
}

// requireUIDAndVersion fails unless the delete named uid and resourceVersion rv.
func requireUIDAndVersion(t *testing.T, del clienttesting.DeleteAction, uid, rv string) {
	t.Helper()
	p := del.GetDeleteOptions().Preconditions
	if p == nil || p.UID == nil || string(*p.UID) != uid || p.ResourceVersion == nil || *p.ResourceVersion != rv {
		t.Fatalf("delete of %s has preconditions %+v, want UID %s and resourceVersion %s", del.GetName(), p, uid, rv)
	}
}

// builtPlaceholder is placeholder 0 of p as warmPlaceholderPod builds it.
func builtPlaceholder(t *testing.T, d *Driver, p WarmPool) *corev1.Pod {
	t.Helper()
	pod, err := d.warmPlaceholderPod(context.Background(), p, testNamespace, 0)
	if err != nil {
		t.Fatalf("build a placeholder: %v", err)
	}
	return pod
}

// changedAfterFirstGet stands in for a controller: right after the first get of a pod returns it, change rewrites the
// stored pod, which keeps its UID, so a delete bound to that read carries an old resourceVersion.
func changedAfterFirstGet(cs *fake.Clientset, change func(*corev1.Pod)) {
	done := false
	cs.PrependReactor("get", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		obj, err := cs.Tracker().Get(podsGVR, a.GetNamespace(), a.(clienttesting.GetAction).GetName())
		if err != nil || done {
			return true, obj, err
		}
		done = true
		later := obj.(*corev1.Pod).DeepCopy()
		change(later)
		if err := cs.Tracker().Update(podsGVR, later, a.GetNamespace()); err != nil {
			return true, nil, err
		}
		return true, obj, nil
	})
}

// requirePolicyKept fails unless the stored policy of the deny name still has uid and labels, and the deny-all shape
// exactly when exact is true.
func requirePolicyKept(t *testing.T, cs *fake.Clientset, uid string, labels map[string]string, exact bool) {
	t.Helper()
	got, err := cs.Tracker().Get(netPolsGVR, testNamespace, warmDenyPolicy)
	if err != nil {
		t.Fatalf("stored policy: %v", err)
	}
	np := got.(*networkingv1.NetworkPolicy)
	if string(np.UID) != uid || !maps.Equal(np.Labels, labels) || warmDenyHolds(np) != exact {
		t.Fatalf("stored policy UID %s, labels %v, deny-all shape %t; want %s, %v and %t", np.UID, np.Labels, warmDenyHolds(np), uid, labels, exact)
	}
}

// foreignDenyLabelSets are the label sets that leave a policy of the deny name another owner's: neither of Wardyn's two
// labels, and each one alone.
var foreignDenyLabelSets = []struct {
	name   string
	labels map[string]string
}{
	{"no-labels", nil},
	{"managed-only", map[string]string{labelManaged: "true"}},
	{"component-only", map[string]string{labelComponent: componentWarm}},
}

// foreignDenyIsLeftAlone seeds one placeholder and a policy of the deny name carrying labels, of the exact deny-all
// shape or with an allow-all egress rule, runs one pass, and expects the placeholder deleted by UID alone, the policy
// kept as it was, no policy and no placeholder made, and the not-made-by-Wardyn report.
func foreignDenyIsLeftAlone(t *testing.T, labels map[string]string, exact bool) {
	t.Helper()
	p := warmTestPool("a", 1)
	d, cs := warmTestDriver(t, p)
	honourPodDeletePreconditions(cs)
	seedPlaceholder(t, d, cs, p, 0, func(pod *corev1.Pod) { pod.UID, pod.ResourceVersion = "warm-uid-10", "2" })
	foreign := warmDenyPolicyObject(testNamespace)
	foreign.UID, foreign.Labels = "np-foreign", labels
	if !exact {
		foreign.Spec.Egress = []networkingv1.NetworkPolicyEgressRule{{}}
	}
	if err := cs.Tracker().Add(foreign); err != nil {
		t.Fatal(err)
	}
	cs.ClearActions()
	d.reconcileWarmPools(context.Background())
	seq := warmSeq(cs)
	for _, a := range []string{"delete networkpolicies", "create networkpolicies", "create pods"} {
		if n := countOf(seq, a); n != 0 {
			t.Fatalf("%d %q, want none: %v", n, a, seq)
		}
	}
	// the placeholder still goes: its owner can change a policy Wardyn did not make at any time
	dels := deletesOf(cs, "pods")
	if len(dels) != 1 {
		t.Fatalf("%d pod deletes, want 1: %v", len(dels), seq)
	}
	requireUIDOnly(t, dels[0], "warm-uid-10")
	requirePolicyKept(t, cs, "np-foreign", labels, exact)
	if err := d.ensureWarmDeny(context.Background(), testNamespace, nil); err == nil || !strings.Contains(err.Error(), "was not made by Wardyn") {
		t.Fatalf("ensureWarmDeny: %v, want the not-made-by-Wardyn report", err)
	}
}

func TestWarmReconcileLeavesAForeignPodHoldingTheName(t *testing.T) {
	d, cs := warmTestDriver(t, warmTestPool("a", 1))
	honourPodDeletePreconditions(cs)
	seedDeny(t, cs)
	foreign := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "wardyn-warm-a-0", Namespace: testNamespace, UID: "foreign-uid", Labels: map[string]string{"app": "billing"}},
		Spec: corev1.PodSpec{
			Containers: []corev1.Container{{Name: "app", Image: "other.example/app:1"}},
			Volumes:    []corev1.Volume{{Name: "kube-api-access"}},
		},
	}
	if err := cs.Tracker().Add(foreign); err != nil {
		t.Fatal(err)
	}
	cs.ClearActions()
	d.reconcileWarmPools(context.Background())
	requireInOrder(t, warmSeq(cs), "create pods", "get pods")
	requireUntouched(t, cs, "wardyn-warm-a-0", "foreign-uid")
	requireBackedOffNoCreate(t, d, cs, "a")
}

func TestWarmCreateReplacesOurStalePlaceholderHoldingTheName(t *testing.T) {
	p := warmTestPool("a", 1)
	d, cs := warmTestDriver(t, p)
	honourPodDeletePreconditions(cs)
	seedPlaceholder(t, d, cs, p, 0, func(pod *corev1.Pod) {
		pod.UID, pod.ResourceVersion = "warm-uid-8", "4"
		pod.Spec.Volumes = []corev1.Volume{{Name: "v"}}
	})
	cs.ClearActions()
	if err := d.createWarmPod(context.Background(), testNamespace, p, builtPlaceholder(t, d, p)); err == nil {
		t.Fatal("createWarmPod accepted our stale placeholder holding the name")
	}
	requireInOrder(t, warmSeq(cs), "create pods", "get pods", "delete pods")
	dels := deletesOf(cs, "pods")
	if len(dels) != 1 {
		t.Fatalf("%d pod deletes, want 1: %v", len(dels), warmSeq(cs))
	}
	requireUIDAndVersion(t, dels[0], "warm-uid-8", "4")
	requirePodGone(t, cs, "wardyn-warm-a-0")
	if err := d.createWarmPod(context.Background(), testNamespace, p, builtPlaceholder(t, d, p)); err != nil {
		t.Fatalf("the create after the stale placeholder went: %v", err)
	}
}

func TestWarmReconcileLeavesAnotherPoolsPodHoldingTheName(t *testing.T) {
	a, b := warmTestPool("a", 1), warmTestPool("b", 0)
	d, cs := warmTestDriver(t, a, b)
	honourPodDeletePreconditions(cs)
	seedDeny(t, cs)
	seedPlaceholder(t, d, cs, a, 0, func(pod *corev1.Pod) {
		pod.UID, pod.ResourceVersion = "warm-uid-9", "3"
		pod.Labels[labelWarmPool] = "b" // pool b is configured, so the unconfigured-pool sweep keeps it
	})
	cs.ClearActions()
	d.reconcileWarmPools(context.Background())
	requireInOrder(t, warmSeq(cs), "create pods", "get pods")
	requireUntouched(t, cs, "wardyn-warm-a-0", "warm-uid-9")
	requireBackedOffNoCreate(t, d, cs, "a")
}

func TestWarmReconcileLeavesAPlaceholderStrippedOfItsWarmLabel(t *testing.T) {
	p := warmTestPool("a", 1)
	d, cs := warmTestDriver(t, p)
	honourPodDeletePreconditions(cs)
	seedDeny(t, cs)
	seedPlaceholder(t, d, cs, p, 0, func(pod *corev1.Pod) {
		pod.UID, pod.ResourceVersion = "warm-uid-6", "9"
		delete(pod.Labels, labelComponent) // the list does not see it, and without the label it is not judged as ours
	})
	cs.ClearActions()
	d.reconcileWarmPools(context.Background())
	requireInOrder(t, warmSeq(cs), "create pods", "get pods")
	requireUntouched(t, cs, "wardyn-warm-a-0", "warm-uid-6")
	requireBackedOffNoCreate(t, d, cs, "a")
}

func TestWarmCreateSparesAPodMovedToAnotherPoolBeforeItsDelete(t *testing.T) {
	p := warmTestPool("a", 1)
	d, cs := warmTestDriver(t, p)
	honourPodDeletePreconditions(cs)
	seedPlaceholder(t, d, cs, p, 0, func(pod *corev1.Pod) {
		pod.UID, pod.ResourceVersion = "warm-uid-11", "5"
		pod.Spec.Volumes = []corev1.Volume{{Name: "v"}}
	})
	changedAfterFirstGet(cs, func(pod *corev1.Pod) { pod.Labels[labelWarmPool], pod.ResourceVersion = "b", "6" })
	cs.ClearActions()
	if err := d.createWarmPod(context.Background(), testNamespace, p, builtPlaceholder(t, d, p)); err == nil {
		t.Fatal("createWarmPod accepted a stale placeholder holding the name")
	}
	requireInOrder(t, warmSeq(cs), "create pods", "get pods", "delete pods", "get pods")
	dels := deletesOf(cs, "pods")
	if len(dels) != 1 {
		t.Fatalf("%d pod deletes, want 1: %v", len(dels), warmSeq(cs))
	}
	requireUIDAndVersion(t, dels[0], "warm-uid-11", "5")
	got, err := cs.Tracker().Get(podsGVR, testNamespace, "wardyn-warm-a-0")
	if err != nil || got.(*corev1.Pod).UID != "warm-uid-11" || got.(*corev1.Pod).Labels[labelWarmPool] != "b" {
		t.Fatalf("stored pod %v, %v; want UID warm-uid-11 in pool b", got, err)
	}
}

func TestWarmCreateRereadsAPlaceholderChangedBeforeItsDelete(t *testing.T) {
	p := warmTestPool("a", 1)
	d, cs := warmTestDriver(t, p)
	honourPodDeletePreconditions(cs)
	seedPlaceholder(t, d, cs, p, 0, func(pod *corev1.Pod) {
		pod.UID, pod.ResourceVersion = "warm-uid-12", "5"
		pod.Spec.Volumes = []corev1.Volume{{Name: "v"}}
	})
	changedAfterFirstGet(cs, func(pod *corev1.Pod) { pod.ResourceVersion = "6" }) // a status write: both labels stay
	cs.ClearActions()
	if err := d.createWarmPod(context.Background(), testNamespace, p, builtPlaceholder(t, d, p)); err == nil {
		t.Fatal("createWarmPod accepted a stale placeholder holding the name")
	}
	requireInOrder(t, warmSeq(cs), "create pods", "get pods", "delete pods", "get pods", "delete pods")
	dels := deletesOf(cs, "pods")
	if len(dels) != 2 {
		t.Fatalf("%d pod deletes, want 2: %v", len(dels), warmSeq(cs))
	}
	requireUIDAndVersion(t, dels[0], "warm-uid-12", "5")
	requireUIDAndVersion(t, dels[1], "warm-uid-12", "6")
	requirePodGone(t, cs, "wardyn-warm-a-0")
}

func TestWarmDenySameNameWithoutWardynsLabelsIsLeftAlone(t *testing.T) {
	for _, tc := range foreignDenyLabelSets {
		t.Run(tc.name, func(t *testing.T) { foreignDenyIsLeftAlone(t, tc.labels, false) })
	}
}

func TestWarmDenyExactShapeWithoutWardynsLabelsIsLeftAlone(t *testing.T) {
	for _, tc := range foreignDenyLabelSets {
		t.Run(tc.name, func(t *testing.T) { foreignDenyIsLeftAlone(t, tc.labels, true) })
	}
}

func TestWarmDenyReadBackRefusesAForeignPolicyOfTheExactShape(t *testing.T) {
	d, cs := warmTestDriver(t, warmTestPool("a", 1))
	raced := map[string]string{"app": "billing"}
	made := false
	cs.PrependReactor("create", "networkpolicies", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if made {
			return false, nil, nil
		}
		made = true
		// another owner's policy of the exact deny-all shape takes the name between this pass's read and its create
		foreign := warmDenyPolicyObject(testNamespace)
		foreign.UID, foreign.Labels = "np-raced", raced
		if err := cs.Tracker().Create(netPolsGVR, foreign, a.GetNamespace()); err != nil {
			return true, nil, err
		}
		return true, nil, apierrors.NewAlreadyExists(netPolsGVR.GroupResource(), warmDenyPolicy)
	})
	err := d.ensureWarmDeny(context.Background(), testNamespace, nil)
	if err == nil || !strings.Contains(err.Error(), "was not made by Wardyn") {
		t.Fatalf("ensureWarmDeny: %v, want the not-made-by-Wardyn report from the read back", err)
	}
	d.reconcileWarmPools(context.Background())
	seq := warmSeq(cs)
	for _, a := range []string{"delete networkpolicies", "create pods"} {
		if n := countOf(seq, a); n != 0 {
			t.Fatalf("%d %q, want none: %v", n, a, seq)
		}
	}
	requirePolicyKept(t, cs, "np-raced", raced, true)
}

func TestWarmCreateLeavesAPodThatConflictsTwiceToALaterPass(t *testing.T) {
	p := warmTestPool("a", 1)
	d, cs := warmTestDriver(t, p)
	seedPlaceholder(t, d, cs, p, 0, func(pod *corev1.Pod) {
		pod.UID, pod.ResourceVersion = "warm-uid-13", "5"
		pod.Spec.Volumes = []corev1.Volume{{Name: "v"}}
	})
	cs.PrependReactor("delete", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewConflict(podsGVR.GroupResource(), "wardyn-warm-a-0", errors.New("changed"))
	})
	cs.ClearActions()
	err := d.createWarmPod(context.Background(), testNamespace, p, builtPlaceholder(t, d, p))
	if err == nil || !strings.Contains(err.Error(), "changed twice") {
		t.Fatalf("createWarmPod: %v, want the changed-twice report", err)
	}
	seq := warmSeq(cs)
	if gets, dels := countOf(seq, "get pods"), countOf(seq, "delete pods"); gets != 2 || dels != 2 {
		t.Fatalf("%d gets and %d deletes, want 2 and 2: %v", gets, dels, seq)
	}
	got, gerr := cs.Tracker().Get(podsGVR, testNamespace, "wardyn-warm-a-0")
	if gerr != nil || got.(*corev1.Pod).UID != "warm-uid-13" {
		t.Fatalf("stored pod %v, %v; want UID warm-uid-13", got, gerr)
	}
}
