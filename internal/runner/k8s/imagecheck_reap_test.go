// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	clienttesting "k8s.io/client-go/testing"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// seedImageCheckObjects puts an attempt's check pod (Pending, never scheduled) and its NetworkPolicy in ns, labelled as
// the check labels them.
func seedImageCheckObjects(t *testing.T, cs *fake.Clientset, ns string, attempt uuid.UUID) {
	t.Helper()
	labels := wardynLabels(attempt, componentImageCheck, nil)
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "wardyn-imagecheck-" + attempt.String() + "-amd64", Namespace: ns, Labels: labels},
		Status:     corev1.PodStatus{Phase: corev1.PodPending},
	}
	pol := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: "wardyn-imagecheck-netpol-" + attempt.String(), Namespace: ns, Labels: labels},
	}
	if _, err := cs.CoreV1().Pods(ns).Create(context.Background(), pod, metav1.CreateOptions{}); err != nil {
		t.Fatalf("seed pod in %s: %v", ns, err)
	}
	if _, err := cs.NetworkingV1().NetworkPolicies(ns).Create(context.Background(), pol, metav1.CreateOptions{}); err != nil {
		t.Fatalf("seed policy in %s: %v", ns, err)
	}
}

// imageCheckObjectCounts is how many pods and NetworkPolicies of the attempt ns holds.
func imageCheckObjectCounts(t *testing.T, cs *fake.Clientset, ns string, attempt uuid.UUID) (pods, policies int) {
	t.Helper()
	sel := metav1.ListOptions{LabelSelector: labelRun + "=" + attempt.String()}
	p, err := cs.CoreV1().Pods(ns).List(context.Background(), sel)
	if err != nil {
		t.Fatalf("list pods in %s: %v", ns, err)
	}
	n, err := cs.NetworkingV1().NetworkPolicies(ns).List(context.Background(), sel)
	if err != nil {
		t.Fatalf("list policies in %s: %v", ns, err)
	}
	return len(p.Items), len(n.Items)
}

// podDeleteGraces is the grace period of every pod delete or delete-collection the fake recorded, nil when unset.
func podDeleteGraces(cs *fake.Clientset) []*int64 {
	var out []*int64
	for _, a := range cs.Actions() {
		if a.GetResource().Resource != "pods" {
			continue
		}
		switch da := a.(type) {
		case clienttesting.DeleteAction:
			out = append(out, da.GetDeleteOptions().GracePeriodSeconds)
		case clienttesting.DeleteCollectionActionImpl:
			out = append(out, da.DeleteOptions.GracePeriodSeconds)
		}
	}
	return out
}

// shortTeardownWait shortens how long a teardown waits for the pods to go, so a pod the fake never removes fails fast.
func shortTeardownWait(t *testing.T) {
	t.Helper()
	prev := teardownWaitFor
	teardownWaitFor = func(*int64) time.Duration { return 300 * time.Millisecond }
	t.Cleanup(func() { teardownWaitFor = prev })
}

func TestReapPrewrappedImageCheck_PendingPodAndWait(t *testing.T) {
	ctx := context.Background()

	t.Run("a Pending pod and its policy", func(t *testing.T) {
		d, cs := newTestDriver(t, Config{})
		attempt := uuid.New()
		seedImageCheckObjects(t, cs, testNamespace, attempt)
		cs.ClearActions()

		if err := d.ReapPrewrappedImageCheck(ctx, attempt, testNamespace); err != nil {
			t.Fatalf("ReapPrewrappedImageCheck = %v, want nil", err)
		}
		// Read before the counts below: their own lists are recorded by the fake too.
		acts := cs.Actions()
		graces := podDeleteGraces(cs)
		if pods, pols := imageCheckObjectCounts(t, cs, testNamespace, attempt); pods != 0 || pols != 0 {
			t.Fatalf("left %d pod(s) and %d polic(ies), want none", pods, pols)
		}
		if len(graces) == 0 {
			t.Fatal("the reap deleted no pod")
		}
		for _, g := range graces {
			if g == nil || *g < 1 {
				t.Errorf("a pod was deleted with grace %v, want at least 1 s", g)
			}
		}
		// The pods went first, the wait saw them gone, and only then did the policy go.
		podDeleted, listed, polDeleted := -1, -1, -1
		for i, a := range acts {
			switch r := a.GetResource().Resource; {
			case r == "pods" && strings.HasPrefix(a.GetVerb(), "delete") && podDeleted < 0:
				podDeleted = i
			case r == "pods" && a.GetVerb() == "list" && podDeleted >= 0 && listed < 0:
				listed = i
			case r == "networkpolicies" && strings.HasPrefix(a.GetVerb(), "delete"):
				polDeleted = i
			}
		}
		if podDeleted < 0 || listed < podDeleted || polDeleted < listed {
			t.Fatalf("order: pod delete at %d, pod list at %d, policy delete at %d; want pods, then the list, then the policy",
				podDeleted, listed, polDeleted)
		}
	})

	t.Run("a pod the fake leaves in place", func(t *testing.T) {
		shortTeardownWait(t)
		d, cs := newTestDriver(t, Config{})
		attempt := uuid.New()
		seedImageCheckObjects(t, cs, testNamespace, attempt)
		// A pod delete that is answered and does nothing: the pod stays, as one a kubelet has not yet stopped does.
		cs.PrependReactor("delete-collection", "pods", func(clienttesting.Action) (bool, runtime.Object, error) {
			return true, nil, nil
		})

		if err := d.ReapPrewrappedImageCheck(ctx, attempt, testNamespace); err == nil {
			t.Fatal("ReapPrewrappedImageCheck = nil with a pod still listed, want an error")
		}
		if pods, pols := imageCheckObjectCounts(t, cs, testNamespace, attempt); pods != 1 || pols != 1 {
			t.Fatalf("left %d pod(s) and %d polic(ies), want 1 and 1: the policy stays while a pod does", pods, pols)
		}
	})

	t.Run("nothing left", func(t *testing.T) {
		d, _ := newTestDriver(t, Config{})
		if err := d.ReapPrewrappedImageCheck(ctx, uuid.New(), testNamespace); err != nil {
			t.Fatalf("ReapPrewrappedImageCheck of an attempt with nothing left = %v, want nil", err)
		}
	})

	t.Run("runner mode", func(t *testing.T) {
		d, cs := newTestDriver(t, Config{})
		d.cfg.RunnerID = "runner-1"
		attempt := uuid.New()
		seedImageCheckObjects(t, cs, testNamespace, attempt)
		cs.ClearActions()

		if err := d.ReapPrewrappedImageCheck(ctx, attempt, testNamespace); !errors.Is(err, runner.ErrNoPrewrappedReaper) {
			t.Fatalf("ReapPrewrappedImageCheck in runner mode = %v, want runner.ErrNoPrewrappedReaper", err)
		}
		if acts := cs.Actions(); len(acts) != 0 {
			t.Fatalf("runner mode touched the cluster: %v", acts)
		}
		if pods, pols := imageCheckObjectCounts(t, cs, testNamespace, attempt); pods != 1 || pols != 1 {
			t.Fatalf("left %d pod(s) and %d polic(ies), want 1 and 1", pods, pols)
		}
	})
}

func TestContainAndReapPrewrappedImageCheck_NamespaceBound(t *testing.T) {
	ctx := context.Background()

	t.Run("a namespace this driver does not serve", func(t *testing.T) {
		d, cs := newTestDriver(t, Config{Namespaces: []string{"b"}})
		attempt := uuid.New()
		seedImageCheckObjects(t, cs, "a", attempt)
		cs.ClearActions()

		if err := d.ContainPrewrappedImageCheck(ctx, attempt, "a"); !errors.Is(err, runner.ErrPlacementNotServed) {
			t.Errorf("ContainPrewrappedImageCheck in a = %v, want runner.ErrPlacementNotServed", err)
		}
		if err := d.ReapPrewrappedImageCheck(ctx, attempt, "a"); !errors.Is(err, runner.ErrPlacementNotServed) {
			t.Errorf("ReapPrewrappedImageCheck in a = %v, want runner.ErrPlacementNotServed", err)
		}
		if err := d.ReapPrewrappedImageCheck(ctx, attempt, ""); !errors.Is(err, runner.ErrPlacementNotServed) {
			t.Errorf("ReapPrewrappedImageCheck in \"\" = %v, want runner.ErrPlacementNotServed", err)
		}
		if acts := cs.Actions(); len(acts) != 0 {
			t.Errorf("an unserved namespace touched the cluster: %v", acts)
		}
		if pods, pols := imageCheckObjectCounts(t, cs, "a", attempt); pods != 1 || pols != 1 {
			t.Errorf("a holds %d pod(s) and %d polic(ies), want 1 and 1", pods, pols)
		}
	})

	t.Run("two namespaces served, the reap is in one", func(t *testing.T) {
		d, cs := newTestDriver(t, Config{Namespaces: []string{"b", "a"}})
		attempt := uuid.New()
		seedImageCheckObjects(t, cs, "a", attempt)
		seedImageCheckObjects(t, cs, "b", attempt)

		if err := d.ReapPrewrappedImageCheck(ctx, attempt, "a"); err != nil {
			t.Fatalf("ReapPrewrappedImageCheck in a = %v, want nil", err)
		}
		if pods, pols := imageCheckObjectCounts(t, cs, "a", attempt); pods != 0 || pols != 0 {
			t.Errorf("a holds %d pod(s) and %d polic(ies), want none", pods, pols)
		}
		if pods, pols := imageCheckObjectCounts(t, cs, "b", attempt); pods != 1 || pols != 1 {
			t.Errorf("b holds %d pod(s) and %d polic(ies), want its 1 and 1 untouched", pods, pols)
		}
	})

	t.Run("one namespace served", func(t *testing.T) {
		d, cs := newTestDriver(t, Config{Namespaces: []string{"a"}})
		attempt := uuid.New()
		seedImageCheckObjects(t, cs, "a", attempt)

		if err := d.ReapPrewrappedImageCheck(ctx, attempt, "a"); err != nil {
			t.Fatalf("ReapPrewrappedImageCheck in a = %v, want nil", err)
		}
		if pods, pols := imageCheckObjectCounts(t, cs, "a", attempt); pods != 0 || pols != 0 {
			t.Errorf("a holds %d pod(s) and %d polic(ies), want none", pods, pols)
		}
	})
}

func TestContainPrewrappedImageCheck_PodsOnly(t *testing.T) {
	d, cs := newTestDriver(t, Config{})
	attempt := uuid.New()
	seedImageCheckObjects(t, cs, testNamespace, attempt)
	cs.ClearActions()

	if err := d.ContainPrewrappedImageCheck(context.Background(), attempt, testNamespace); err != nil {
		t.Fatalf("ContainPrewrappedImageCheck = %v, want nil", err)
	}
	// Read before the counts below: their own lists are recorded by the fake too.
	acts := cs.Actions()
	if pods, pols := imageCheckObjectCounts(t, cs, testNamespace, attempt); pods != 0 || pols != 1 {
		t.Fatalf("left %d pod(s) and %d polic(ies), want 0 and 1: the policy stays", pods, pols)
	}
	graces := podDeleteGraces(cs)
	if len(graces) != 1 || graces[0] == nil || *graces[0] < 1 {
		t.Errorf("pod delete graces = %v, want exactly one delete with grace at least 1 s", graces)
	}
	// One pods delete-collection and nothing else: no list, get or watch (no wait), and no NetworkPolicy call.
	if len(acts) != 1 || acts[0].GetVerb() != "delete-collection" || acts[0].GetResource().Resource != "pods" {
		t.Errorf("actions = %v, want one pods delete-collection", acts)
	}
}

func TestCheckPrewrappedImageKeepingPolicy_LeavesPolicy(t *testing.T) {
	d, cs := newTestDriver(t, Config{ImagePullSecret: "regcred"})
	created := scriptImageCheckPods(t, cs, func(string) corev1.PodStatus { return terminated(0, "") })
	var podSpecs []corev1.PodSpec
	var mu sync.Mutex
	cs.PrependReactor("create", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
		if p, ok := action.(clienttesting.CreateAction).GetObject().(*corev1.Pod); ok && strings.HasPrefix(p.Name, "wardyn-imagecheck-") {
			mu.Lock()
			podSpecs = append(podSpecs, *p.Spec.DeepCopy())
			mu.Unlock()
		}
		return false, nil, nil
	})
	attempt := uuid.New()
	want := []runner.ImageArchVerdict{{Arch: "amd64", Code: runner.ImageCheckPassed}, {Arch: "arm64", Code: runner.ImageCheckPassed}}
	// The driver's boot canary made and deleted its own pods: only the check's calls are counted below.
	cs.ClearActions()

	got := d.CheckPrewrappedImageKeepingPolicy(context.Background(), attempt, checkRef)

	if !slices.Equal(got, want) {
		t.Fatalf("verdicts = %+v, want both passed", got)
	}
	if len(*created) != 3 || !strings.HasPrefix((*created)[0], "networkpolicies/") {
		t.Fatalf("creates = %v, want the attempt's NetworkPolicy first, then two pods", *created)
	}
	if len(podSpecs) != 2 {
		t.Fatalf("created %d check pods, want 2", len(podSpecs))
	}
	for _, sp := range podSpecs {
		c := sp.Containers[0]
		switch {
		case c.Image != checkRef || len(c.Command) != 3 || c.Command[2] != runner.ImageCheckScript:
			t.Errorf("container %q %v, want the pinned ref run with the check script", c.Image, c.Command)
		case sp.ActiveDeadlineSeconds == nil || *sp.ActiveDeadlineSeconds != 600:
			t.Errorf("activeDeadlineSeconds %v, want 600", sp.ActiveDeadlineSeconds)
		case sp.AutomountServiceAccountToken == nil || *sp.AutomountServiceAccountToken:
			t.Error("service account token mounted")
		case len(sp.ImagePullSecrets) != 1 || sp.ImagePullSecrets[0].Name != "regcred":
			t.Errorf("pull secrets %v, want regcred", sp.ImagePullSecrets)
		}
	}
	// Each pod is deleted after its verdict, never by force; the policy is what stays.
	deleted := 0
	for _, a := range cs.Actions() {
		if da, ok := a.(clienttesting.DeleteAction); ok && a.GetResource().Resource == "pods" {
			deleted++
			if g := da.GetDeleteOptions().GracePeriodSeconds; g == nil || *g < 1 {
				t.Errorf("a check pod was deleted with grace %v, want at least 1 s", g)
			}
		}
	}
	if deleted != 2 {
		t.Errorf("%d pod delete(s), want one per architecture", deleted)
	}
	if pods, pols := imageCheckObjectCounts(t, cs, testNamespace, attempt); pods != 0 || pols != 1 {
		t.Fatalf("after the keeping check: %d pod(s) and %d polic(ies), want 0 and 1", pods, pols)
	}

	// The same fake, the unkept check: the policy goes.
	other := uuid.New()
	d.CheckPrewrappedImage(context.Background(), other, checkRef)
	if pods, pols := imageCheckObjectCounts(t, cs, testNamespace, other); pods != 0 || pols != 0 {
		t.Fatalf("after CheckPrewrappedImage: %d pod(s) and %d polic(ies), want none", pods, pols)
	}
}

func TestPrewrappedCheckNamespace(t *testing.T) {
	d, _ := newTestDriver(t, Config{Namespaces: []string{"first", "second"}})
	if got := d.PrewrappedCheckNamespace(); got != "first" {
		t.Errorf("server mode: PrewrappedCheckNamespace = %q, want the first configured namespace", got)
	}
	d.cfg.RunnerID = "runner-1"
	if got := d.PrewrappedCheckNamespace(); got != "" {
		t.Errorf("runner mode: PrewrappedCheckNamespace = %q, want \"\"", got)
	}
}

// stallPodDeletes is a clientset whose check-pod DELETE blocks, outside the fake clientset's own lock (its reactor
// chain holds one mutex for a whole call, so a blocking reactor would stall every other call too), until release is
// closed. It ignores its context, as a client that does not honour cancellation would. Every blocked call is
// counted in inflight, so a test joins them before reading the fake.
type stallPodDeletes struct {
	kubernetes.Interface
	entered  chan string
	release  chan struct{}
	inflight sync.WaitGroup
}

func (c *stallPodDeletes) CoreV1() corev1client.CoreV1Interface {
	return stallCore{CoreV1Interface: c.Interface.CoreV1(), c: c}
}

type stallCore struct {
	corev1client.CoreV1Interface
	c *stallPodDeletes
}

func (s stallCore) Pods(ns string) corev1client.PodInterface {
	return stallPods{PodInterface: s.CoreV1Interface.Pods(ns), c: s.c}
}

type stallPods struct {
	corev1client.PodInterface
	c *stallPodDeletes
}

func (p stallPods) Delete(ctx context.Context, name string, opts metav1.DeleteOptions) error {
	if !strings.HasPrefix(name, "wardyn-imagecheck-") {
		return p.PodInterface.Delete(ctx, name, opts)
	}
	p.c.inflight.Add(1)
	defer p.c.inflight.Done()
	p.c.entered <- name
	<-p.c.release
	return p.PodInterface.Delete(ctx, name, opts)
}

// A check pod's early delete is best effort: one that stalls after the verdict must not hold the check call
// (and with it the service path's slot) open, and the policy stays for the fenced reap. Both architectures' deletes
// stall, so neither call is helped by the other; once released, the stalled deletes still land.
func TestCheckPrewrappedImageKeepingPolicy_StalledPodDeleteIsBounded(t *testing.T) {
	old := imageCheckPodDeleteBound
	imageCheckPodDeleteBound = 100 * time.Millisecond
	t.Cleanup(func() { imageCheckPodDeleteBound = old })
	d, cs := newTestDriver(t, Config{})
	scriptImageCheckPods(t, cs, func(string) corev1.PodStatus { return terminated(0, "") })
	stall := &stallPodDeletes{Interface: cs, entered: make(chan string, 8), release: make(chan struct{})}
	var once sync.Once
	releaseAll := func() { once.Do(func() { close(stall.release) }) }
	t.Cleanup(func() { releaseAll(); stall.inflight.Wait() })
	d.clientset = stall
	attempt := uuid.New()
	done := make(chan []runner.ImageArchVerdict, 1)
	go func() { done <- d.CheckPrewrappedImageKeepingPolicy(context.Background(), attempt, checkRef) }()

	select {
	case got := <-done:
		if len(got) != 2 || got[0].Code != runner.ImageCheckPassed || got[1].Code != runner.ImageCheckPassed {
			t.Fatalf("verdicts = %+v, want both passed", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the check call stayed open on a stalled pod delete")
	}
	// Received, not counted with len: the receive orders each delete's inflight.Add before the Wait below.
	for i := range 2 {
		select {
		case <-stall.entered:
		case <-time.After(time.Second):
			t.Fatalf("%d stalled delete(s) entered, want one per architecture", i)
		}
	}
	releaseAll()
	stall.inflight.Wait()
	if pods, pols := imageCheckObjectCounts(t, cs, testNamespace, attempt); pods != 0 || pols != 1 {
		t.Fatalf("after the stalled deletes landed: %d pod(s) and %d polic(ies), want 0 and the attempt's one", pods, pols)
	}
}
