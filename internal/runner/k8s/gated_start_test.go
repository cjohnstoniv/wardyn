// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// gateShortTeardownWait shortens teardown's wait for the run's pods, so a pod that is never deleted ends
// the wait quickly.
func gateShortTeardownWait(t *testing.T) {
	t.Helper()
	prev := teardownWaitFor
	teardownWaitFor = func(*int64) time.Duration { return 300 * time.Millisecond }
	t.Cleanup(func() { teardownWaitFor = prev })
}

// gateRunObjects counts the run's pods and NetworkPolicies in the test namespace.
func gateRunObjects(t *testing.T, cs *fake.Clientset, runID uuid.UUID) (pods, policies int) {
	t.Helper()
	opts := metav1.ListOptions{LabelSelector: labelRun + "=" + runID.String()}
	p, err := cs.CoreV1().Pods(testNamespace).List(context.Background(), opts)
	if err != nil {
		t.Fatalf("list pods: %v", err)
	}
	n, err := cs.NetworkingV1().NetworkPolicies(testNamespace).List(context.Background(), opts)
	if err != nil {
		t.Fatalf("list network policies: %v", err)
	}
	return len(p.Items), len(n.Items)
}

// gateDeleteOrder is the action index of the first delete of the agent pod under uid, and of the first
// NetworkPolicy delete-collection; -1 for one that did not happen.
func gateDeleteOrder(cs *fake.Clientset, uid k8stypes.UID) (podDelete, policyDelete int) {
	podDelete, policyDelete = -1, -1
	for i, a := range cs.Actions() {
		switch {
		case a.GetVerb() == "delete" && a.GetResource().Resource == "pods" && podDelete < 0:
			da := a.(clienttesting.DeleteAction)
			if p := da.GetDeleteOptions().Preconditions; strings.HasPrefix(da.GetName(), agentPodNamePrefix) && p != nil && p.UID != nil && *p.UID == uid {
				podDelete = i
			}
		case a.GetVerb() == "delete-collection" && a.GetResource().Resource == "networkpolicies" && policyDelete < 0:
			policyDelete = i
		}
	}
	return podDelete, policyDelete
}

// gatePodLabelDeletes lists the label selectors of every pods delete-collection.
func gatePodLabelDeletes(cs *fake.Clientset) []string {
	var out []string
	for _, a := range cs.Actions() {
		if a.GetVerb() == "delete-collection" && a.GetResource().Resource == "pods" {
			out = append(out, a.(clienttesting.DeleteCollectionActionImpl).GetListOptions().LabelSelector)
		}
	}
	return out
}

// gateSparesAgents fails the test when a pods delete-collection could reach an agent pod: each must leave
// out the agent label and the agent's name.
func gateSparesAgents(t *testing.T, cs *fake.Clientset) {
	t.Helper()
	n := 0
	for _, a := range cs.Actions() {
		if a.GetVerb() != "delete-collection" || a.GetResource().Resource != "pods" {
			continue
		}
		n++
		opts := a.(clienttesting.DeleteCollectionActionImpl).GetListOptions()
		if !strings.Contains(opts.LabelSelector, labelComponent+"!="+componentAgent) || !strings.HasPrefix(opts.FieldSelector, "metadata.name!="+agentPodNamePrefix) {
			t.Errorf("pods delete-collection %q / %q reaches agent pods", opts.LabelSelector, opts.FieldSelector)
		}
	}
	if n == 0 {
		t.Fatal("no pods delete-collection ran")
	}
}

// gateDropComponent removes the component label from the pod under name, keeping the run's label.
func gateDropComponent(t *testing.T, cs *fake.Clientset, name string) {
	t.Helper()
	obj, err := cs.Tracker().Get(podsGVR, testNamespace, name)
	if err != nil {
		t.Fatalf("get %s: %v", name, err)
	}
	pod := obj.(*corev1.Pod).DeepCopy()
	delete(pod.Labels, labelComponent)
	if err := cs.Tracker().Update(podsGVR, pod, testNamespace); err != nil {
		t.Fatalf("relabel %s: %v", name, err)
	}
}

// gateReplaceAgentPod replaces the agent pod under ref with another pod of its name and a new UID, with
// the run's labels (sameLabels) or none of them.
func gateReplaceAgentPod(t *testing.T, cs *fake.Clientset, ref string, sameLabels bool) k8stypes.UID {
	t.Helper()
	obj, err := cs.Tracker().Get(podsGVR, testNamespace, ref)
	if err != nil {
		t.Fatalf("get the agent pod: %v", err)
	}
	repl := obj.(*corev1.Pod).DeepCopy()
	repl.UID, repl.ResourceVersion = "replacement-uid", ""
	if !sameLabels {
		repl.Labels = map[string]string{"app": "someone-else"}
	}
	if err := cs.Tracker().Delete(podsGVR, testNamespace, ref); err != nil {
		t.Fatalf("delete the agent pod: %v", err)
	}
	if err := cs.Tracker().Create(podsGVR, repl, testNamespace); err != nil {
		t.Fatalf("create the replacement: %v", err)
	}
	return repl.UID
}

// gatePodUID is the UID of the pod under name, or "" when there is none.
func gatePodUID(t *testing.T, cs *fake.Clientset, name string) k8stypes.UID {
	t.Helper()
	obj, err := cs.Tracker().Get(podsGVR, testNamespace, name)
	if apierrors.IsNotFound(err) {
		return ""
	}
	if err != nil {
		t.Fatalf("get pod %s: %v", name, err)
	}
	return obj.(*corev1.Pod).UID
}

// TestGatedStartSupported_ValueList: the hold is advertised only off the agent-sandbox backend, on
// Kubernetes 1.30 or later, and in server mode with pods: patch allowed in every namespace. A false
// answer logs its reason once at Info and never fails boot.
func TestGatedStartSupported_ValueList(t *testing.T) {
	var buf strings.Builder
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	const second = "wardyn-runs-b"
	for _, tc := range []struct {
		name         string
		runnerMode   bool
		agentSandbox bool
		major, minor string
		versionErr   error
		denied       map[string]bool
		reviewErr    error
		want         bool
	}{
		{name: "runner mode on 1.31 reads no review", runnerMode: true, major: "1", minor: "31", reviewErr: errors.New("no review is read in runner mode"), want: true},
		{name: "server mode allowed on 1.31", major: "1", minor: "31", want: true},
		{name: "server mode on 1.29", major: "1", minor: "29"},
		{name: "1 and 30+", major: "1", minor: "30+", want: true},
		{name: "version read error", major: "1", minor: "31", versionErr: errors.New("discovery is down")},
		{name: "one namespace denied", major: "1", minor: "31", denied: map[string]bool{second: true}},
		{name: "review error", major: "1", minor: "31", reviewErr: errors.New("the review was refused")},
		{name: "agent sandbox", agentSandbox: true, major: "1", minor: "31"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, cs := newTestDriver(t, Config{})
			gateServerVersion(cs, tc.major, tc.minor, tc.versionErr)
			gateAllowPodPatch(cs, tc.denied, tc.reviewErr)
			d.cfg.Namespaces = []string{testNamespace, second}
			d.cfg.AgentSandbox = tc.agentSandbox
			if tc.runnerMode {
				d.cfg.RunnerID = "runner-1"
			}
			buf.Reset()
			if got := d.gatedStartSupported(context.Background()); got != tc.want {
				t.Fatalf("gatedStartSupported = %v, want %v (reason %q)", got, tc.want, d.gatedStartRefusal(context.Background()))
			}
			logged := strings.Count(buf.String(), "cannot be held for the policy readback here")
			if want := map[bool]int{true: 0, false: 1}[tc.want]; logged != want || (logged == 1 && !strings.Contains(buf.String(), "level=INFO")) {
				t.Errorf("logged %d Info lines, want %d: %s", logged, want, buf.String())
			}
		})
	}
}

// TestGatedStart_BootAdvertises: boot reads the cluster once, and Classes reports what it read.
func TestGatedStart_BootAdvertises(t *testing.T) {
	d, _, _ := newGateDriver(t, Config{})
	support, err := d.Classes(context.Background())
	if err != nil {
		t.Fatalf("Classes: %v", err)
	}
	if !d.gatedStart || !support.GatedStart {
		t.Errorf("on 1.31 with pods: patch: gatedStart = %v, Classes GatedStart = %v, want both true", d.gatedStart, support.GatedStart)
	}
	plain, _ := newTestDriver(t, Config{})
	if support, err = plain.Classes(context.Background()); err != nil || support.GatedStart {
		t.Errorf("with no readable version: Classes GatedStart = %v (err %v), want false", support.GatedStart, err)
	}
}

// TestCreateSandbox_GateAgentRefusedBeforeAnything: a held start on the agent-sandbox backend, or on a
// cluster that cannot hold, is refused in preflight, before any object exists.
func TestCreateSandbox_GateAgentRefusedBeforeAnything(t *testing.T) {
	for _, tc := range []struct {
		name         string
		agentSandbox bool
		gatedStart   bool
	}{
		{name: "agent-sandbox backend", agentSandbox: true, gatedStart: true},
		{name: "cluster cannot hold", gatedStart: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, cs, g := newGateDriver(t, Config{})
			d.cfg.AgentSandbox, d.gatedStart = tc.agentSandbox, tc.gatedStart
			cs.ClearActions()
			_, err := d.CreateSandbox(context.Background(), gateHeldSpec())
			if !errors.Is(err, runner.ErrGatedStartUnsupported) {
				t.Fatalf("CreateSandbox = %v, want ErrGatedStartUnsupported", err)
			}
			for _, a := range cs.Actions() {
				if a.GetVerb() == "create" {
					t.Errorf("refused held start still created %s", a.GetResource().Resource)
				}
			}
			if dry, creates, _ := g.counts(); dry+creates != 0 {
				t.Errorf("agent pod creates = %d dry, %d real, want none", dry, creates)
			}
		})
	}
}

// TestCreateSandbox_HeldAgentPod: the agent pod is dry-run then created held, the entry records it with
// a container admission added, the sandbox is returned with its UID and no wait on the agent, and
// Status reads the hold.
func TestCreateSandbox_HeldAgentPod(t *testing.T) {
	d, cs, g := newGateDriver(t, Config{})
	sidecar := func(p *corev1.Pod) {
		p.Spec.Containers = append(p.Spec.Containers, corev1.Container{Name: "mesh", Image: "registry.example/mesh:1"})
	}
	g.set(func(g *gateFake) { g.dryRun, g.created = sidecar, sidecar })
	spec := gateHeldSpec()
	cs.ClearActions()
	sb := gateCreateHeld(t, d, cs, spec)

	if dry, creates, _ := g.counts(); dry != 1 || creates != 1 {
		t.Fatalf("agent pod creates = %d dry, %d real, want 1 and 1", dry, creates)
	}
	var order []bool // DryRun set, per agent pod create, in order
	for _, a := range cs.Actions() {
		if ca, ok := a.(clienttesting.CreateActionImpl); ok && a.GetResource().Resource == "pods" && strings.HasPrefix(ca.GetObject().(*corev1.Pod).Name, agentPodNamePrefix) {
			order = append(order, len(ca.CreateOptions.DryRun) > 0)
		}
	}
	if !slices.Equal(order, []bool{true, false}) {
		t.Errorf("agent pod creates (dry run?) = %v, want [true false]", order)
	}
	if sb.GateUID != string(gateUID(1)) || sb.Where != nil {
		t.Errorf("sandbox GateUID = %q, Where = %+v; want %q and no Where", sb.GateUID, sb.Where, gateUID(1))
	}
	obj, err := cs.Tracker().Get(podsGVR, testNamespace, sb.Ref)
	if err != nil {
		t.Fatalf("get the agent pod: %v", err)
	}
	pod := obj.(*corev1.Pod)
	if len(pod.Spec.SchedulingGates) != 1 || pod.Spec.SchedulingGates[0].Name != readbackGate || pod.Annotations[gateAnnotation] != gateHeld {
		t.Errorf("stored pod gates %+v, annotation %q; want the readback gate and held", pod.Spec.SchedulingGates, pod.Annotations[gateAnnotation])
	}
	e := gateEntry(d, spec.RunID)
	if e == nil {
		t.Fatal("no entry stored for the held pod")
	}
	if e.uid != sb.GateUID || e.ns != testNamespace || e.name != sb.Ref || e.pausedAt.IsZero() {
		t.Errorf("entry %s/%s uid %q pausedAt %v; want %s/%s %q, paused", e.ns, e.name, e.uid, e.pausedAt, testNamespace, sb.Ref, sb.GateUID)
	}
	if !slices.Equal(e.images, containerImages(pod.Spec.Containers)) || !slices.Contains(e.images, "mesh=registry.example/mesh:1") {
		t.Errorf("entry images = %v, want the created pod's %v with the admitted sidecar", e.images, containerImages(pod.Spec.Containers))
	}
	if !slices.Equal(e.extras, []string{"kernel", "mcp"}) {
		t.Errorf("entry extras = %v, want [kernel mcp]", e.extras)
	}

	st, err := d.Status(context.Background(), sb.Ref)
	if err != nil || st.State != types.RunStarting || st.GateState != "held" {
		t.Errorf("Status = %+v, %v; want STARTING and GateState held", st, err)
	}
	pod = pod.DeepCopy()
	pod.Annotations[gateAnnotation] = gateReleasedPrefix + "4"
	if err := cs.Tracker().Update(podsGVR, pod, testNamespace); err != nil {
		t.Fatalf("update the pod: %v", err)
	}
	if st, err = d.Status(context.Background(), sb.Ref); err != nil || st.GateState != "released" {
		t.Errorf("Status after the release = %+v, %v; want GateState released", st, err)
	}
}

// TestGateStateOf: only the gate annotation decides, and any other pod reads empty.
func TestGateStateOf(t *testing.T) {
	for in, want := range map[string]string{"": "", gateHeld: "held", "released-3": "released", "released-": "released", "Held": "", "other": ""} {
		pod := &corev1.Pod{}
		if in != "" {
			pod.Annotations = map[string]string{gateAnnotation: in}
		}
		if got := gateStateOf(pod); got != want {
			t.Errorf("gateStateOf(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestCreateSandbox_HeldDryRunChecked: the dry run's answer must be held exactly; otherwise no agent
// pod is created and the create's own label teardown removes the rest.
func TestCreateSandbox_HeldDryRunChecked(t *testing.T) {
	for _, tc := range []struct {
		name   string
		adjust func(*corev1.Pod)
	}{
		{name: "gate stripped", adjust: func(p *corev1.Pod) { p.Spec.SchedulingGates = nil }},
		{name: "foreign gate added", adjust: func(p *corev1.Pod) {
			p.Spec.SchedulingGates = append(p.Spec.SchedulingGates, corev1.PodSchedulingGate{Name: "example.com/other"})
		}},
		{name: "node name set", adjust: func(p *corev1.Pod) { p.Spec.NodeName = "node-a" }},
		{name: "annotation not held", adjust: func(p *corev1.Pod) { p.Annotations[gateAnnotation] = "released-1" }},
		{name: "all hold"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, cs, g := newGateDriver(t, Config{})
			installProxyIPReactor(t, cs, "10.244.0.31")
			g.set(func(g *gateFake) { g.dryRun = tc.adjust })
			spec := gateHeldSpec()
			_, err := d.CreateSandbox(context.Background(), spec)
			_, creates, _ := g.counts()
			if tc.adjust == nil {
				if err != nil || creates != 1 {
					t.Fatalf("CreateSandbox = %v with %d real creates, want nil and 1", err, creates)
				}
				return
			}
			if err == nil || creates != 0 {
				t.Fatalf("CreateSandbox = %v with %d real creates, want an error and none", err, creates)
			}
			if !strings.Contains(err.Error(), "this run did not start") || !strings.Contains(err.Error(), "Wardyn did not create it") {
				t.Errorf("error %q, want it to say the run did not start and no pod was created", err)
			}
			if pods, policies := gateRunObjects(t, cs, spec.RunID); pods != 0 || policies != 0 {
				t.Errorf("left %d pods and %d NetworkPolicies, want the label teardown to remove them", pods, policies)
			}
			if gateEntry(d, spec.RunID) != nil {
				t.Error("an entry was stored for a pod never created")
			}
		})
	}
}

// TestCreateSandbox_HeldCreateChecked: the real create's answer is recorded before it is checked, so a
// pod that is not held, or answered with no UID, is torn down by its UID, with the NetworkPolicies after it.
func TestCreateSandbox_HeldCreateChecked(t *testing.T) {
	for _, tc := range []struct {
		name   string
		script func(*gateFake)
		// checked: the hold check of the real answer failed, so the pod may have started.
		checked bool
	}{
		{name: "gate stripped", checked: true, script: func(g *gateFake) { g.created = func(p *corev1.Pod) { p.Spec.SchedulingGates = nil } }},
		{name: "foreign gate added", checked: true, script: func(g *gateFake) {
			g.created = func(p *corev1.Pod) {
				p.Spec.SchedulingGates = append(p.Spec.SchedulingGates, corev1.PodSchedulingGate{Name: "example.com/other"})
			}
		}},
		{name: "node name set", checked: true, script: func(g *gateFake) { g.created = func(p *corev1.Pod) { p.Spec.NodeName = "node-a" } }},
		{name: "annotation not held", checked: true, script: func(g *gateFake) {
			g.created = func(p *corev1.Pod) { p.Annotations[gateAnnotation] = "released-1" }
		}},
		{name: "phase past pending", checked: true, script: func(g *gateFake) { g.created = func(p *corev1.Pod) { p.Status.Phase = corev1.PodRunning } }},
		{name: "no UID in the answer", script: func(g *gateFake) { g.noUID = true }},
		{name: "ambiguous create found ours", script: func(g *gateFake) {
			g.createErr, g.createCommits = apierrors.NewTimeoutError("the create's answer was lost", 1), true
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, cs, g := newGateDriver(t, Config{})
			installProxyIPReactor(t, cs, "10.244.0.31")
			g.set(tc.script)
			spec := gateHeldSpec()
			cs.ClearActions()
			_, err := d.CreateSandbox(context.Background(), spec)
			if err == nil {
				t.Fatal("CreateSandbox = nil, want an error")
			}
			if tc.checked && (strings.Contains(err.Error(), "did not start") || !strings.Contains(err.Error(), "may have started before Wardyn checked it")) {
				t.Errorf("error %q, want it to say the pod may have started, never that the run did not", err)
			}
			podDelete, policyDelete := gateDeleteOrder(cs, gateUID(1))
			if podDelete < 0 || policyDelete < podDelete {
				t.Errorf("agent pod delete by its UID at %d, NetworkPolicies at %d; want the pod first", podDelete, policyDelete)
			}
			gateSparesAgents(t, cs)
			if pods, policies := gateRunObjects(t, cs, spec.RunID); pods != 0 || policies != 0 {
				t.Errorf("left %d pods and %d NetworkPolicies, want none", pods, policies)
			}
			if gateEntry(d, spec.RunID) != nil {
				t.Error("the entry stayed after a teardown that completed")
			}
		})
	}
}

// TestCreateSandbox_HeldAmbiguousCreateNotOurs: a create whose fate is unknown and whose read finds no
// held pod of this run deletes nothing; a pod that commits later is reclaimed with the rest by the
// run-id teardown the orphan sweep runs.
func TestCreateSandbox_HeldAmbiguousCreateNotOurs(t *testing.T) {
	for _, tc := range []string{"found not ours", "not found", "read error"} {
		t.Run(tc, func(t *testing.T) {
			d, cs, g := newGateDriver(t, Config{})
			installProxyIPReactor(t, cs, "10.244.0.31")
			g.set(func(g *gateFake) { g.createErr = apierrors.NewServiceUnavailable("etcd is slow") })
			spec := gateHeldSpec()
			name := agentPodName(spec.RunID)
			switch tc {
			case "found not ours":
				foreign := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace, UID: "foreign-uid", Labels: map[string]string{"app": "someone-else"}}}
				if err := cs.Tracker().Create(podsGVR, foreign, testNamespace); err != nil {
					t.Fatalf("create the foreign pod: %v", err)
				}
			case "read error":
				cs.PrependReactor("get", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
					if a.(clienttesting.GetAction).GetName() == name {
						return true, nil, apierrors.NewServiceUnavailable("read refused")
					}
					return false, nil, nil
				})
			}
			if _, err := d.CreateSandbox(context.Background(), spec); err == nil {
				t.Fatal("CreateSandbox = nil, want an error")
			}
			if pods, policies := gateRunObjects(t, cs, spec.RunID); pods == 0 || policies == 0 {
				t.Errorf("left %d pods and %d NetworkPolicies, want the run's objects untouched", pods, policies)
			}
			if gateEntry(d, spec.RunID) != nil {
				t.Error("an entry was stored for a pod that is not ours")
			}
			if tc == "found not ours" && gatePodUID(t, cs, name) != "foreign-uid" {
				t.Error("the foreign pod under the agent's name was deleted")
			}
			if tc != "not found" {
				return
			}
			late := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace, UID: "late-uid",
				Labels: wardynLabels(spec.RunID, componentAgent, nil), Annotations: map[string]string{gateAnnotation: gateHeld}}}
			if err := cs.Tracker().Create(podsGVR, late, testNamespace); err != nil {
				t.Fatalf("commit the late pod: %v", err)
			}
			zero := int64(0)
			if err := d.teardownByRunID(context.Background(), spec.RunID, &zero); err != nil {
				t.Fatalf("run-id teardown: %v", err)
			}
			if pods, policies := gateRunObjects(t, cs, spec.RunID); pods != 0 || policies != 0 {
				t.Errorf("after the run-id teardown %d pods and %d NetworkPolicies left, want none", pods, policies)
			}
		})
	}
}

// TestHeldTeardown_SameLabelReplacement: with a pod of the run's labels and another UID under the held
// pod's name, the failure teardown, the control plane's stop and kill by ref, a retry and two overlapping
// stops all go through the entry: no label delete reaches an agent pod, the replacement survives, and the
// NetworkPolicies and the entry stay. Once it is gone one more stop completes, and a duplicate after that
// deletes nothing.
func TestHeldTeardown_SameLabelReplacement(t *testing.T) {
	gateShortTeardownWait(t)
	d, cs, _ := newGateDriver(t, Config{})
	spec := gateHeldSpec()
	sb := gateCreateHeld(t, d, cs, spec)
	e := gateEntry(d, spec.RunID)
	repl := gateReplaceAgentPod(t, cs, sb.Ref, true)
	ctx := context.Background()
	cs.ClearActions()

	if err := d.failGated(ctx, spec.RunID, e); err == nil {
		t.Error("failGated = nil with a replacement present, want the wait's error")
	}
	if err := d.StopSandbox(ctx, sb.Ref); err == nil {
		t.Error("StopSandbox = nil with a replacement present")
	}
	if err := d.KillSandbox(ctx, sb.Ref); err == nil {
		t.Error("KillSandbox (the retry) = nil with a replacement present")
	}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i, stop := range []func(context.Context, string) error{d.StopSandbox, d.KillSandbox} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = stop(ctx, sb.Ref)
		}()
	}
	wg.Wait()
	if errs[0] == nil || errs[1] == nil {
		t.Errorf("overlapping stops = %v, %v; want both to fail", errs[0], errs[1])
	}
	gateSparesAgents(t, cs)
	if got := gatePodUID(t, cs, sb.Ref); got != repl {
		t.Errorf("pod under the name has UID %q, want the replacement %q kept", got, repl)
	}
	if _, policies := gateRunObjects(t, cs, spec.RunID); policies == 0 {
		t.Error("the NetworkPolicies were deleted while a pod of the run's labels exists")
	}
	if gateEntry(d, spec.RunID) != e || !e.ending {
		t.Error("the entry was removed, or not marked ending, by a teardown that failed")
	}

	if err := cs.Tracker().Delete(podsGVR, testNamespace, sb.Ref); err != nil {
		t.Fatalf("remove the replacement: %v", err)
	}
	if err := d.StopSandbox(ctx, sb.Ref); err != nil {
		t.Fatalf("StopSandbox after the replacement went: %v", err)
	}
	if pods, policies := gateRunObjects(t, cs, spec.RunID); pods != 0 || policies != 0 {
		t.Errorf("left %d pods and %d NetworkPolicies, want none", pods, policies)
	}
	if gateEntry(d, spec.RunID) != nil {
		t.Error("the entry stayed after a teardown that completed")
	}
	if err := d.StopSandbox(ctx, sb.Ref); err != nil {
		t.Errorf("a duplicate stop = %v, want nil", err)
	}
	if pods, policies := gateRunObjects(t, cs, spec.RunID); pods != 0 || policies != 0 {
		t.Errorf("after a duplicate stop %d pods and %d NetworkPolicies, want none", pods, policies)
	}
}

// TestHeldTeardown_Cleanup: the teardown's other cases through the entry, and without it.
func TestHeldTeardown_Cleanup(t *testing.T) {
	ctx := context.Background()
	zero := int64(0)
	for _, tc := range []struct {
		name string
		// before changes the cluster after the held create and returns the ref to stop; spares is a pod
		// name that must survive.
		before   func(t *testing.T, d *Driver, cs *fake.Clientset, spec runner.SandboxSpec, sb runner.Sandbox) (spares string)
		wantErr  bool
		policies bool // NetworkPolicies still there afterwards
		entry    bool // the entry still stored afterwards
		byUID    bool // the created pod deleted by its UID before the NetworkPolicies
	}{
		{name: "label drift of the created pod", byUID: true, before: func(t *testing.T, _ *Driver, cs *fake.Clientset, _ runner.SandboxSpec, sb runner.Sandbox) string {
			obj, err := cs.Tracker().Get(podsGVR, testNamespace, sb.Ref)
			if err != nil {
				t.Fatalf("get: %v", err)
			}
			pod := obj.(*corev1.Pod).DeepCopy()
			pod.Labels = map[string]string{"app": "relabelled"}
			if err := cs.Tracker().Update(podsGVR, pod, testNamespace); err != nil {
				t.Fatalf("relabel: %v", err)
			}
			return ""
		}},
		{name: "component label dropped on the created pod", byUID: true, before: func(t *testing.T, _ *Driver, cs *fake.Clientset, _ runner.SandboxSpec, sb runner.Sandbox) string {
			gateDropComponent(t, cs, sb.Ref)
			return ""
		}},
		{name: "component label dropped on a same-label replacement", wantErr: true, policies: true, entry: true, before: func(t *testing.T, _ *Driver, cs *fake.Clientset, _ runner.SandboxSpec, sb runner.Sandbox) string {
			gateReplaceAgentPod(t, cs, sb.Ref, true)
			gateDropComponent(t, cs, sb.Ref)
			return sb.Ref
		}},
		{name: "drifted-label pod with another UID under the name", before: func(t *testing.T, _ *Driver, cs *fake.Clientset, _ runner.SandboxSpec, sb runner.Sandbox) string {
			gateReplaceAgentPod(t, cs, sb.Ref, false)
			return sb.Ref
		}},
		{name: "another agent pod of the run under another name", wantErr: true, policies: true, entry: true, before: func(t *testing.T, _ *Driver, cs *fake.Clientset, spec runner.SandboxSpec, _ runner.Sandbox) string {
			other := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "rogue-agent", Namespace: testNamespace, UID: "rogue-uid", Labels: wardynLabels(spec.RunID, componentAgent, nil)}}
			if err := cs.Tracker().Create(podsGVR, other, testNamespace); err != nil {
				t.Fatalf("create: %v", err)
			}
			return "rogue-agent"
		}},
		{name: "no entry in this process", before: func(t *testing.T, d *Driver, _ *fake.Clientset, spec runner.SandboxSpec, _ runner.Sandbox) string {
			d.gates.CompareAndDelete(spec.RunID, gateEntry(d, spec.RunID)) // as another replica, or after a restart
			return ""
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			gateShortTeardownWait(t)
			d, cs, g := newGateDriver(t, Config{})
			spec := gateHeldSpec()
			sb := gateCreateHeld(t, d, cs, spec)
			spares := tc.before(t, d, cs, spec, sb)
			hadEntry := gateEntry(d, spec.RunID) != nil
			cs.ClearActions()
			err := d.KillSandbox(ctx, sb.Ref)
			if (err != nil) != tc.wantErr {
				t.Fatalf("KillSandbox = %v, want error %v", err, tc.wantErr)
			}
			if hadEntry {
				gateSparesAgents(t, cs)
				if slices.Contains(g.bulk(), sb.Ref) {
					t.Errorf("the bulk delete reached the held pod's name: %v", g.bulk())
				}
			} else if sels := gatePodLabelDeletes(cs); len(sels) == 0 || strings.Contains(sels[0], "!=") {
				t.Errorf("with no entry the pods delete-collection selectors are %v, want today's run label", sels)
			}
			if spares != "" && gatePodUID(t, cs, spares) == "" {
				t.Errorf("pod %s was deleted", spares)
			}
			if _, policies := gateRunObjects(t, cs, spec.RunID); (policies > 0) != tc.policies {
				t.Errorf("NetworkPolicies left = %d, want kept %v", policies, tc.policies)
			}
			if (gateEntry(d, spec.RunID) != nil) != tc.entry {
				t.Errorf("entry stored = %v, want %v", gateEntry(d, spec.RunID) != nil, tc.entry)
			}
			if tc.byUID {
				if podDelete, policyDelete := gateDeleteOrder(cs, gateUID(1)); podDelete < 0 || policyDelete < podDelete {
					t.Errorf("created pod delete by UID at %d, NetworkPolicies at %d; want the pod first", podDelete, policyDelete)
				}
			}
		})
	}

	t.Run("two overlapping stops through one entry", func(t *testing.T) {
		d, cs, _ := newGateDriver(t, Config{})
		spec := gateHeldSpec()
		sb := gateCreateHeld(t, d, cs, spec)
		e := gateEntry(d, spec.RunID)
		cs.ClearActions()
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i := range errs {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs[i] = d.teardownRunHeld(ctx, spec.RunID, nil, e, &zero)
			}()
		}
		wg.Wait()
		if errs[0] != nil || errs[1] != nil {
			t.Fatalf("overlapping teardowns = %v, %v; want both nil (NotFound and Conflict read as gone)", errs[0], errs[1])
		}
		gateSparesAgents(t, cs)
		if pods, policies := gateRunObjects(t, cs, spec.RunID); pods != 0 || policies != 0 || gatePodUID(t, cs, sb.Ref) != "" {
			t.Errorf("left %d pods and %d NetworkPolicies, want none", pods, policies)
		}
		if gateEntry(d, spec.RunID) != nil {
			t.Error("the entry stayed after both teardowns completed")
		}
	})
}

// TestCreateSandbox_HeldConflictKeepsTheName: a create refused because a pod of the run's agent labels
// already holds the agent's name, at the dry run or at the real create, rolls back only this attempt's
// objects. That pod is kept, and so are the NetworkPolicies while it exists.
func TestCreateSandbox_HeldConflictKeepsTheName(t *testing.T) {
	for _, tc := range []string{"dry run conflicts", "real create conflicts"} {
		t.Run(tc, func(t *testing.T) {
			gateShortTeardownWait(t)
			d, cs, g := newGateDriver(t, Config{})
			installProxyIPReactor(t, cs, "10.244.0.31")
			spec := gateHeldSpec()
			name := agentPodName(spec.RunID)
			there := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace, UID: "there-uid", Labels: wardynLabels(spec.RunID, componentAgent, nil)}}
			if err := cs.Tracker().Create(podsGVR, there, testNamespace); err != nil {
				t.Fatalf("create the pod holding the name: %v", err)
			}
			if tc == "dry run conflicts" {
				g.set(func(g *gateFake) { g.dryRunErr = apierrors.NewAlreadyExists(podsGVR.GroupResource(), name) })
			}
			cs.ClearActions()
			if _, err := d.CreateSandbox(context.Background(), spec); err == nil {
				t.Fatal("CreateSandbox = nil, want the conflict")
			}
			if got := gatePodUID(t, cs, name); got != "there-uid" {
				t.Errorf("pod under the agent's name has UID %q, want the one already there kept", got)
			}
			if got := gatePodUID(t, cs, proxyPodName(spec.RunID)); got != "" {
				t.Errorf("this attempt's proxy pod is still there (UID %q)", got)
			}
			if _, policies := gateRunObjects(t, cs, spec.RunID); policies == 0 {
				t.Error("the NetworkPolicies were deleted while a pod of the run's agent labels exists")
			}
			gateSparesAgents(t, cs)
			if gateEntry(d, spec.RunID) != nil {
				t.Error("an entry was stored for a pod this attempt did not create")
			}
		})
	}
}

// TestHeldTeardown_RunnerDriftKeepsEntryAndPolicies: in runner mode the teardown through the entry is
// teardownRunner, which refuses an agent pod without this runner's labels; the failed teardown keeps the
// NetworkPolicies and the entry, marked ending.
func TestHeldTeardown_RunnerDriftKeepsEntryAndPolicies(t *testing.T) {
	h := newRunnerHarness(t)
	h.createRunObjects(t)
	h.agentPod(t)
	ctx := context.Background()
	ref := agentPodName(h.runID)
	pod, err := h.cs.CoreV1().Pods(testNamespace).Get(ctx, ref, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	delete(pod.Labels, runner.LabelRunnerID)
	if _, err := h.cs.CoreV1().Pods(testNamespace).Update(ctx, pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	e := &heldPod{ns: testNamespace, name: ref, uid: string(pod.UID)}
	h.d.gates.Store(h.runID, e)
	gateShortTeardownWait(t)
	h.cs.ClearActions()
	if err := h.d.KillSandbox(ctx, ref); err == nil {
		t.Fatal("KillSandbox = nil for an agent pod without this runner's labels")
	}
	noPoliciesDropped(t, h)
	if n, err := h.cs.NetworkingV1().NetworkPolicies(testNamespace).List(ctx, metav1.ListOptions{}); err != nil || len(n.Items) != 2 {
		t.Errorf("NetworkPolicies after the refused teardown: %v, %v; want both kept", n, err)
	}
	if gateEntry(h.d, h.runID) != e || !e.ending {
		t.Error("the entry was removed, or not marked ending, by a teardown that failed")
	}
}

// TestCreateSandbox_RunnerHeldConflictKeepsTheName: on a runner, a held start refused because a pod with
// this run's and this runner's labels already holds the agent's name, at the dry run or at the real
// create, never deletes that pod; the NetworkPolicies are kept while it exists.
func TestCreateSandbox_RunnerHeldConflictKeepsTheName(t *testing.T) {
	for _, tc := range []string{"dry run conflicts", "real create conflicts"} {
		t.Run(tc, func(t *testing.T) {
			gateShortTeardownWait(t)
			h, spec := runnerCreateHarness(t)
			h.agentPod(t) // this run's and this runner's labels, under the agent's name, UID uid-agent-1
			g := installGateFake(h.cs)
			h.d.gatedStart = true
			spec.GateAgent = true
			name := agentPodName(spec.RunID)
			if tc == "dry run conflicts" {
				g.set(func(g *gateFake) { g.dryRunErr = apierrors.NewAlreadyExists(podsGVR.GroupResource(), name) })
			}
			h.cs.ClearActions()
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if _, err := h.d.CreateSandbox(ctx, spec); err == nil {
				t.Fatal("CreateSandbox = nil, want the conflict")
			}
			if got := gatePodUID(t, h.cs, name); got != "uid-agent-1" {
				t.Errorf("pod under the agent's name has UID %q, want the one already there kept", got)
			}
			for _, a := range h.cs.Actions() {
				if a.GetVerb() == "delete" && a.GetResource().Resource == "pods" && a.(clienttesting.DeleteAction).GetName() == name {
					t.Error("the rollback sent a delete for the pod at the agent's name")
				}
			}
			noPoliciesDropped(t, h)
			if n, err := h.cs.NetworkingV1().NetworkPolicies(testNamespace).List(context.Background(), metav1.ListOptions{}); err != nil || len(n.Items) == 0 {
				t.Errorf("NetworkPolicies after the rollback: %v, %v; want them kept", n, err)
			}
			if gateEntry(h.d, spec.RunID) != nil {
				t.Error("an entry was stored for a pod this attempt did not create")
			}
		})
	}
}

// TestHeldTeardown_RunnerNameOnlyNeverDeletesAgent: a runner's rollback of a held start that made no agent
// pod finds nothing at the agent's name at its first read, and a pod with this run's and this runner's
// labels there at a later one. It sends no delete for that pod, and keeps it and the NetworkPolicies.
func TestHeldTeardown_RunnerNameOnlyNeverDeletesAgent(t *testing.T) {
	h := newRunnerHarness(t)
	h.createRunObjects(t)
	gateShortTeardownWait(t)
	name := agentPodName(h.runID)
	reads := 0
	h.cs.PrependReactor("get", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if a.(clienttesting.GetAction).GetName() != name {
			return false, nil, nil
		}
		reads++
		if reads > 1 {
			return false, nil, nil
		}
		late := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace, UID: "uid-agent-late",
			Labels: wardynLabels(h.runID, componentAgent, map[string]string{runner.LabelRunnerID: testRunnerID})}}
		if err := h.cs.Tracker().Create(podsGVR, late, testNamespace); err != nil {
			t.Errorf("create the late pod: %v", err)
		}
		return true, nil, apierrors.NewNotFound(podsGVR.GroupResource(), name)
	})
	h.cs.ClearActions()
	zero := int64(0)
	if err := h.d.teardownRunHeld(context.Background(), h.runID, nil, gatedHoldName(testNamespace, h.runID), &zero); err == nil {
		t.Fatal("teardown = nil with a pod of the run's labels at the agent's name")
	}
	if reads == 0 {
		t.Fatal("the rollback never read the agent's name")
	}
	for _, a := range h.cs.Actions() {
		if (a.GetVerb() == "delete" && a.GetResource().Resource == "pods" && a.(clienttesting.DeleteAction).GetName() == name) ||
			(a.GetVerb() == "delete-collection" && a.GetResource().Resource == "pods") {
			t.Errorf("the rollback sent %s on pods (%v)", a.GetVerb(), a)
		}
	}
	noPoliciesDropped(t, h)
	if got := gatePodUID(t, h.cs, name); got != "uid-agent-late" {
		t.Errorf("pod at the agent's name has UID %q, want the late one kept", got)
	}
}
