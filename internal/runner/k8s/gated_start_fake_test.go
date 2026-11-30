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
	"testing"

	"github.com/google/uuid"
	authzv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"k8s.io/apimachinery/pkg/version"
	fakediscovery "k8s.io/client-go/discovery/fake"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// gateFake makes the fake clientset answer an agent pod's create and JSON patch, and a pods
// delete-collection with a field selector, as an API server does. The fake alone stores a dry-run
// create, stamps no UID, answers a failed patch test op with a plain error, not Invalid, and ignores a
// delete-collection's field selector.
type gateFake struct {
	cs *fake.Clientset

	mu sync.Mutex
	// dryRun adjusts the dry-run create's answer (what admission would store). created adjusts the
	// real create's pod before it is stored and answered.
	dryRun, created func(*corev1.Pod)
	// dryRunErr is the dry-run create's error.
	dryRunErr error
	// createErr is the real create's error. With createCommits the pod is stored first: a create
	// that committed and whose answer was lost. noUID answers the stored pod without its UID.
	createErr     error
	createCommits bool
	noUID         bool
	// patchErr is answered to a patch without applying it. lateErr is answered after the patch
	// applied: an answer that did not arrive. beforePatch, when set, runs before either.
	patchErr, lateErr error
	beforePatch       func()

	dryRuns, creates, patches int
	// bulkDeleted names each pod a delete-collection with a field selector deleted, in order.
	bulkDeleted []string
}

// installGateFake prepends gateFake's reactors; every other object falls through to the fake.
func installGateFake(cs *fake.Clientset) *gateFake {
	g := &gateFake{cs: cs}
	cs.PrependReactor("create", "pods", g.create)
	cs.PrependReactor("patch", "pods", g.patch)
	cs.PrependReactor("delete-collection", "pods", g.deleteCollection)
	return g
}

// gateUID is the UID gateFake stamps on its nth real create.
func gateUID(n int) k8stypes.UID { return k8stypes.UID(fmt.Sprintf("gate-uid-%d", n)) }

func (g *gateFake) create(a clienttesting.Action) (bool, runtime.Object, error) {
	ca, ok := a.(clienttesting.CreateActionImpl)
	if !ok {
		return false, nil, nil
	}
	in, ok := ca.GetObject().(*corev1.Pod)
	if !ok || !strings.HasPrefix(in.Name, agentPodNamePrefix) {
		return false, nil, nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	out := in.DeepCopy()
	if len(ca.CreateOptions.DryRun) > 0 {
		g.dryRuns++
		if g.dryRunErr != nil {
			return true, nil, g.dryRunErr
		}
		if g.dryRun != nil {
			g.dryRun(out)
		}
		return true, out, nil
	}
	g.creates++
	out.UID = gateUID(g.creates)
	if g.created != nil {
		g.created(out)
	}
	if g.createErr != nil && !g.createCommits {
		return true, nil, g.createErr
	}
	if err := g.cs.Tracker().Create(podsGVR, out, a.GetNamespace()); err != nil {
		return true, nil, err
	}
	if g.createErr != nil {
		return true, nil, g.createErr
	}
	stored, err := g.cs.Tracker().Get(podsGVR, a.GetNamespace(), out.Name)
	if err != nil {
		return true, nil, err
	}
	answer := stored.(*corev1.Pod).DeepCopy()
	if g.noUID {
		answer.UID = ""
	}
	return true, answer, nil
}

func (g *gateFake) patch(a clienttesting.Action) (bool, runtime.Object, error) {
	pa, ok := a.(clienttesting.PatchActionImpl)
	if !ok || !strings.HasPrefix(pa.GetName(), agentPodNamePrefix) || pa.GetPatchType() != k8stypes.JSONPatchType {
		return false, nil, nil
	}
	g.mu.Lock()
	g.patches++
	refuse, late, before := g.patchErr, g.lateErr, g.beforePatch
	g.mu.Unlock()
	if before != nil {
		before()
	}
	if refuse != nil {
		return true, nil, refuse
	}
	_, obj, err := clienttesting.ObjectReaction(g.cs.Tracker())(a)
	var status apierrors.APIStatus
	switch {
	case err != nil && !errors.As(err, &status): // a failed test op
		return true, nil, apierrors.NewInvalid(schema.GroupKind{Kind: "Pod"}, pa.GetName(),
			field.ErrorList{field.Invalid(field.NewPath("metadata"), "", err.Error())})
	case err != nil:
		return true, nil, err
	case late != nil:
		return true, nil, late
	}
	return true, obj, nil
}

// deleteCollection deletes the pods both selectors match; one with no field selector falls through.
func (g *gateFake) deleteCollection(a clienttesting.Action) (bool, runtime.Object, error) {
	dc, ok := a.(clienttesting.DeleteCollectionActionImpl)
	if !ok || dc.GetListOptions().FieldSelector == "" {
		return false, nil, nil
	}
	lsel, err := labels.Parse(dc.GetListOptions().LabelSelector)
	if err != nil {
		return true, nil, err
	}
	fsel, err := fields.ParseSelector(dc.GetListOptions().FieldSelector)
	if err != nil {
		return true, nil, err
	}
	obj, err := g.cs.Tracker().List(podsGVR, corev1.SchemeGroupVersion.WithKind("Pod"), a.GetNamespace())
	if err != nil {
		return true, nil, err
	}
	for _, p := range obj.(*corev1.PodList).Items {
		if !lsel.Matches(labels.Set(p.Labels)) || !fsel.Matches(fields.Set{"metadata.name": p.Name, "metadata.namespace": p.Namespace}) {
			continue
		}
		if err := g.cs.Tracker().Delete(podsGVR, p.Namespace, p.Name); err != nil {
			return true, nil, err
		}
		g.mu.Lock()
		g.bulkDeleted = append(g.bulkDeleted, p.Name)
		g.mu.Unlock()
	}
	return true, nil, nil
}

// bulk lists the pods deleted by a delete-collection with a field selector.
func (g *gateFake) bulk() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.bulkDeleted...)
}

// counts reads the create and patch counts.
func (g *gateFake) counts() (dryRuns, creates, patches int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.dryRuns, g.creates, g.patches
}

// set changes the fake's script under its lock.
func (g *gateFake) set(f func(g *gateFake)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	f(g)
}

// gateServerVersion sets the version the fake discovery answers, or its error when err is set.
func gateServerVersion(cs *fake.Clientset, major, minor string, err error) {
	cs.Discovery().(*fakediscovery.FakeDiscovery).FakedServerVersion = &version.Info{Major: major, Minor: minor}
	if err != nil {
		cs.PrependReactor("get", "version", func(clienttesting.Action) (bool, runtime.Object, error) { return true, nil, err })
	}
}

// gateAllowPodPatch answers the pods: patch access reviews: allowed except in denied, or reviewErr.
func gateAllowPodPatch(cs *fake.Clientset, denied map[string]bool, reviewErr error) {
	cs.PrependReactor("create", "selfsubjectaccessreviews", func(a clienttesting.Action) (bool, runtime.Object, error) {
		in := a.(clienttesting.CreateAction).GetObject().(*authzv1.SelfSubjectAccessReview)
		ra := in.Spec.ResourceAttributes
		if ra == nil || ra.Resource != "pods" || ra.Verb != "patch" {
			return false, nil, nil
		}
		if reviewErr != nil {
			return true, nil, reviewErr
		}
		out := in.DeepCopy()
		out.Status.Allowed = !denied[ra.Namespace]
		return true, out, nil
	})
}

// newGateDriver is newTestDriver on a cluster that can hold an agent pod (Kubernetes 1.31, pods: patch
// allowed), with gateFake installed and pod delete preconditions honoured.
func newGateDriver(t *testing.T, cfg Config) (*Driver, *fake.Clientset, *gateFake) {
	t.Helper()
	cs := fake.NewClientset()
	installCanaryReactor(t, cs, false)
	installDeleteCollectionSupport(t, cs)
	installServiceIPReactor(cs)
	honourPodDeletePreconditions(cs)
	gateServerVersion(cs, "1", "31", nil)
	gateAllowPodPatch(cs, nil, nil)
	g := installGateFake(cs)
	if len(cfg.Namespaces) == 0 {
		cfg.Namespaces = []string{testNamespace}
	}
	if cfg.ProxyImage == "" {
		cfg.ProxyImage = "wardyn/wardyn-proxy:test"
	}
	d, err := newWithClient(context.Background(), cs, testRestConfig(), cfg)
	if err != nil {
		t.Fatalf("newWithClient: %v", err)
	}
	return d, cs, g
}

// gateHeldSpec is a run with two extra containers whose agent pod is created held. The run is sized
// so the agent keeps more than its floor once the extras are taken out.
func gateHeldSpec() runner.SandboxSpec {
	spec := testSandboxSpec()
	spec.Resources.MemoryMiB = 1024
	spec.Containers = twoExtras()
	spec.GateAgent = true
	return spec
}

// gateCreateHeld creates spec's sandbox held on d and fails the test on an error.
func gateCreateHeld(t *testing.T, d *Driver, cs *fake.Clientset, spec runner.SandboxSpec) runner.Sandbox {
	t.Helper()
	installProxyIPReactor(t, cs, "10.244.0.31")
	sb, err := d.CreateSandbox(context.Background(), spec)
	if err != nil {
		t.Fatalf("CreateSandbox held: %v", err)
	}
	return sb
}

// gateEntry is the run's stored entry, or nil.
func gateEntry(d *Driver, runID uuid.UUID) *heldPod {
	v, _ := d.gates.Load(runID)
	e, _ := v.(*heldPod)
	return e
}
