// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	nodev1 "k8s.io/api/node/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// proveClasses marks every pinned class proven in every runs namespace, as a passed class canary would: the
// common case for tests that are not exercising the class canary, as newTestDriver's enforcing reactor is
// for the general one. The tests below clear it.
func proveClasses(d *Driver) {
	v := &classVerdicts{byKey: map[classKey]classVerdict{}}
	for _, c := range pinnedCanaryClasses {
		if d.cfg.ConfinementRuntimes[c] == "" {
			continue
		}
		for _, ns := range d.cfg.Namespaces {
			v.byKey[classKey{class: c, ns: ns}] = classVerdict{nsVerdict: nsVerdict{state: netPolProven, verdictAt: d.now()}}
		}
	}
	d.classNetPol.Store(v)
}

// classCanaryScript scripts each canary pod by the RuntimeClass it runs under ("" is the general canary).
// Phase A connects; phase B, told by the deny-all policy created just before its pod, exits with the
// RuntimeClass's code (1, blocked, unless set); a stuck RuntimeClass's container never starts. Reactors only:
// a reactor that called the clientset back would deadlock on the fake's lock.
type classCanaryScript struct {
	mu     sync.Mutex
	phaseB map[string]int32
	stuck  map[string]bool
	denied map[string]bool     // canary suffixes with a deny-all policy
	rcOf   map[string]string   // canary pod name -> RuntimeClass name
	pods   []*corev1.Pod       // every canary pod created, in order
	byRC   map[string][]string // canary pod names per RuntimeClass
}

func installClassCanaryScript(cs *fake.Clientset) *classCanaryScript {
	s := &classCanaryScript{phaseB: map[string]int32{}, stuck: map[string]bool{}, denied: map[string]bool{},
		rcOf: map[string]string{}, byRC: map[string][]string{}}
	cs.PrependReactor("create", "networkpolicies", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if np, ok := a.(clienttesting.CreateAction).GetObject().(*networkingv1.NetworkPolicy); ok && strings.HasPrefix(np.Name, "wardyn-egress-canary-netpol-") {
			s.mu.Lock()
			s.denied[strings.TrimPrefix(np.Name, "wardyn-egress-canary-netpol-")] = true
			s.mu.Unlock()
		}
		return false, nil, nil
	})
	cs.PrependReactor("create", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if pod, ok := a.(clienttesting.CreateAction).GetObject().(*corev1.Pod); ok && strings.HasPrefix(pod.Name, "wardyn-egress-canary-") {
			rc := ""
			if pod.Spec.RuntimeClassName != nil {
				rc = *pod.Spec.RuntimeClassName
			}
			s.mu.Lock()
			s.rcOf[pod.Name] = rc
			s.byRC[rc] = append(s.byRC[rc], pod.Name)
			s.pods = append(s.pods, pod.DeepCopy())
			s.mu.Unlock()
		}
		return false, nil, nil
	})
	cs.PrependReactor("get", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		ga, ok := a.(clienttesting.GetAction)
		if !ok || !strings.HasPrefix(ga.GetName(), "wardyn-egress-canary-") {
			return false, nil, nil
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		name := ga.GetName()
		rc := s.rcOf[name]
		state := corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}}
		switch {
		case s.stuck[rc]:
			state = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff", Message: "test: image not found"}}
		case s.denied[strings.TrimPrefix(name, "wardyn-egress-canary-")]:
			code, set := s.phaseB[rc]
			if !set {
				code = 1
			}
			state.Terminated.ExitCode = code
		}
		return true, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: a.GetNamespace()},
			Status:     corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: canaryContainerName, State: state}}},
		}, nil
	})
	return s
}

// set scripts rc's next checks: phaseB is phase B's exit code, stuck a container that never starts.
func (s *classCanaryScript) set(rc string, phaseB int32, stuck bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.phaseB[rc], s.stuck[rc] = phaseB, stuck
}

func (s *classCanaryScript) podsOf(rc string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.byRC[rc])
}

// classCheckOf is c's entry in cls.ClassNetworkPolicyChecks.
func classCheckOf(t *testing.T, cls []runner.ClassNetPolCheck, c types.ConfinementClass) runner.ClassNetPolCheck {
	t.Helper()
	for _, chk := range cls {
		if chk.Class == c {
			return chk
		}
	}
	t.Fatalf("ClassNetworkPolicyChecks = %+v, no entry for %s", cls, c)
	return runner.ClassNetPolCheck{}
}

// TestClassCanary_RunsUnderTheClassOnItsNodes: a pinned class's canary pods take its RuntimeClass and its
// scheduling, so they land on that class's nodes; until the first check finishes the class reads with no
// verdict and is still offered (a create waits for the check), and a passing check proves it.
func TestClassCanary_RunsUnderTheClassOnItsNodes(t *testing.T) {
	ctx := context.Background()
	d, cs := newTestDriver(t, Config{ConfinementRuntimes: map[types.ConfinementClass]string{types.CC2: "gvisor"}})
	tol := corev1.Toleration{Key: "sandbox", Operator: corev1.TolerationOpEqual, Value: "gvisor", Effect: corev1.TaintEffectNoSchedule}
	rc := &nodev1.RuntimeClass{ObjectMeta: metav1.ObjectMeta{Name: "gvisor"}, Handler: "runsc",
		Scheduling: &nodev1.Scheduling{NodeSelector: map[string]string{"pool": "gvisor"}, Tolerations: []corev1.Toleration{tol}}}
	if _, err := cs.NodeV1().RuntimeClasses().Create(ctx, rc, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	d.classNetPol.Store(nil)
	s := installClassCanaryScript(cs)

	cls, err := d.Classes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !containsClass(cls.Classes, types.CC2) {
		t.Errorf("before its first check: Classes = %v, want CC2 still offered", cls.Classes)
	}
	if got := classCheckOf(t, cls.ClassNetworkPolicyChecks, types.CC2); got.Verdict != "" {
		t.Errorf("before its first check: CC2 verdict = %q, want none", got.Verdict)
	}

	d.recheckClasses(ctx, true)
	if len(s.pods) != 2 {
		t.Fatalf("class canary pods = %d, want 2 (phase A and phase B)", len(s.pods))
	}
	for _, p := range s.pods {
		if p.Spec.RuntimeClassName == nil || *p.Spec.RuntimeClassName != "gvisor" {
			t.Errorf("canary pod %s RuntimeClassName = %v, want gvisor", p.Name, p.Spec.RuntimeClassName)
		}
		if p.Spec.NodeSelector["pool"] != "gvisor" {
			t.Errorf("canary pod %s NodeSelector = %v, want the class's pool=gvisor", p.Name, p.Spec.NodeSelector)
		}
		if !containsToleration(p.Spec.Tolerations, tol) {
			t.Errorf("canary pod %s Tolerations = %v, want the class's %v", p.Name, p.Spec.Tolerations, tol)
		}
	}
	cls, err = d.Classes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !containsClass(cls.Classes, types.CC2) {
		t.Errorf("after a passing check: Classes = %v, want CC2", cls.Classes)
	}
	if got := classCheckOf(t, cls.ClassNetworkPolicyChecks, types.CC2); got.Verdict != runner.NetPolEnforced || got.At.IsZero() {
		t.Errorf("after a passing check: CC2 check = %+v, want enforced with its time", got)
	}
	// The first pass runs only checks that have not run.
	d.recheckClasses(ctx, true)
	if n := s.podsOf("gvisor"); n != 2 {
		t.Errorf("a second first pass made canary pods: %d, want still 2", n)
	}
}

func containsToleration(ts []corev1.Toleration, want corev1.Toleration) bool {
	for _, t := range ts {
		if t == want {
			return true
		}
	}
	return false
}

// TestClassCanary_WithdrawsOnlyTheFailingClass: a class whose canary shows egress through a deny-all policy is
// left out of Classes and its creates are refused with the class and the reason; the other pinned class and
// CC1 keep starting.
func TestClassCanary_WithdrawsOnlyTheFailingClass(t *testing.T) {
	ctx := context.Background()
	d, cs := newTestDriver(t, Config{ConfinementRuntimes: map[types.ConfinementClass]string{types.CC2: "gvisor", types.CC3: "kata"}})
	mustCreateRuntimeClass(t, cs, "gvisor", "runsc")
	mustCreateRuntimeClass(t, cs, "kata", "kata-qemu")
	d.classNetPol.Store(nil)
	s := installClassCanaryScript(cs)
	s.set("kata", 0, false) // phase B connected: not enforced on the Kata nodes

	d.recheckClasses(ctx, true)
	cls, err := d.Classes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !containsClass(cls.Classes, types.CC1) || !containsClass(cls.Classes, types.CC2) || containsClass(cls.Classes, types.CC3) {
		t.Errorf("Classes = %v, want CC1 and CC2 offered and CC3 withdrawn", cls.Classes)
	}
	if _, ok := cls.Resolved[types.CC3]; ok {
		t.Errorf("Resolved = %v, still names the withdrawn CC3", cls.Resolved)
	}
	if got := classCheckOf(t, cls.ClassNetworkPolicyChecks, types.CC3); got.Verdict != runner.NetPolRefused {
		t.Errorf("CC3 check = %+v, want refused", got)
	}
	if got := classCheckOf(t, cls.ClassNetworkPolicyChecks, types.CC2); got.Verdict != runner.NetPolEnforced {
		t.Errorf("CC2 check = %+v, want enforced", got)
	}
	if !cls.NetworkPolicy {
		t.Error("NetworkPolicy = false: a class's failure must not move the general verdict")
	}
	if err := d.netPolRefusal(testNamespace); err != nil {
		t.Errorf("general refusal = %v, want nil", err)
	}

	installProxyIPReactor(t, cs, "10.244.0.31")
	installAgentRunningReactor(t, cs)
	spec := testSandboxSpec()
	spec.ConfinementClass = types.CC3
	_, err = d.CreateSandbox(ctx, spec)
	if !errors.Is(err, errNetPolNotProven) {
		t.Fatalf("CreateSandbox(CC3) = %v, want errNetPolNotProven", err)
	}
	for _, want := range []string{"CC3", `"kata"`, "deny-all", "other classes keep starting"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("CC3 refusal %q does not name %s", err, want)
		}
	}
	spec = testSandboxSpec()
	spec.ConfinementClass = types.CC2
	if _, err := d.CreateSandbox(ctx, spec); err != nil {
		t.Fatalf("CreateSandbox(CC2) with CC3 withdrawn: %v", err)
	}
	if !d.classReady(testNamespace, types.CC2) || d.classReady(testNamespace, types.CC3) || !d.classReady(testNamespace, types.CC1) {
		t.Error("classReady: want CC1 and CC2 ready, CC3 not")
	}
}

// TestClassCanary_RecheckMovesTheClassVerdict: the re-check covers each class by the namespace verdict's
// rules. Egress through a deny-all policy withdraws the class at once; checks that prove nothing move it only
// after repeated ones; proof restores it. Each change calls the verdict hook.
func TestClassCanary_RecheckMovesTheClassVerdict(t *testing.T) {
	ctx := context.Background()
	d, cs := newTestDriver(t, Config{ConfinementRuntimes: map[types.ConfinementClass]string{types.CC3: "kata"}})
	mustCreateRuntimeClass(t, cs, "kata", "kata-qemu")
	d.classNetPol.Store(nil)
	s := installClassCanaryScript(cs)
	var mu sync.Mutex
	calls := 0
	d.OnNetPolChange(func() { mu.Lock(); calls++; mu.Unlock() })
	called := func() int { mu.Lock(); defer mu.Unlock(); return calls }
	offered := func() bool {
		t.Helper()
		cls, err := d.Classes(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return containsClass(cls.Classes, types.CC3)
	}
	key := classKey{class: types.CC3, ns: testNamespace}

	d.recheckClasses(ctx, true)
	if v, _ := d.classVerdict(key); v.state != netPolProven || !offered() {
		t.Fatalf("first check: state %s offered %v, want proven and offered", v.state, offered())
	}
	if called() == 0 {
		t.Error("the first verdict did not call the hook")
	}

	s.set("kata", 0, false)
	before := called()
	d.recheckClasses(ctx, false)
	if v, _ := d.classVerdict(key); v.state != netPolUnenforced || offered() {
		t.Fatalf("after an escape: state %s offered %v, want not enforced and withdrawn", v.state, offered())
	}
	if called() == before {
		t.Error("the change to not enforced did not call the hook")
	}

	s.set("kata", 1, true) // the container never starts: proves nothing
	for i := 1; i <= canaryRecheckStrikes; i++ {
		d.recheckClasses(ctx, false)
		if offered() {
			t.Fatalf("check %d that proved nothing offered the class again after an escape", i)
		}
	}
	if v, _ := d.classVerdict(key); v.state != netPolNotProven || v.reason == "" {
		t.Errorf("after %d checks that proved nothing: state %s reason %q, want not proven with a reason", canaryRecheckStrikes, v.state, v.reason)
	}

	s.set("kata", 1, false)
	d.recheckClasses(ctx, false)
	if v, _ := d.classVerdict(key); v.state != netPolProven || !offered() {
		t.Fatalf("after proof: state %s offered %v, want proven and offered again", v.state, offered())
	}

	// One check that proves nothing against a proven class does not move it.
	s.set("kata", 1, true)
	d.recheckClasses(ctx, false)
	if v, _ := d.classVerdict(key); v.state != netPolProven || v.strikes != 1 || !offered() {
		t.Errorf("one check that proved nothing: state %s strikes %d offered %v, want still proven, 1 strike, offered", v.state, v.strikes, offered())
	}
}

// TestClassCanary_FirstCreateWaitsForTheCheck: a create of a pinned class with no finished check runs the
// check first, and starts only on proof; a check that cannot tell refuses it before any run object exists.
func TestClassCanary_FirstCreateWaitsForTheCheck(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name  string
		stuck bool
	}{{"proof starts it", false}, {"no proof refuses it", true}} {
		t.Run(tc.name, func(t *testing.T) {
			d, cs := newTestDriver(t, Config{ConfinementRuntimes: map[types.ConfinementClass]string{types.CC2: "gvisor"}})
			mustCreateRuntimeClass(t, cs, "gvisor", "runsc")
			d.classNetPol.Store(nil)
			installProxyIPReactor(t, cs, "10.244.0.32")
			installAgentRunningReactor(t, cs)
			s := installClassCanaryScript(cs)
			s.set("gvisor", 1, tc.stuck)
			spec := testSandboxSpec()
			spec.ConfinementClass = types.CC2
			_, err := d.CreateSandbox(ctx, spec)
			if n := s.podsOf("gvisor"); n == 0 {
				t.Fatal("the create ran no class canary")
			}
			if _, done := d.classVerdict(classKey{class: types.CC2, ns: testNamespace}); !done {
				t.Error("the create's check left no verdict")
			}
			if !tc.stuck {
				if err != nil {
					t.Fatalf("CreateSandbox(CC2) after a passing first check: %v", err)
				}
				return
			}
			if !errors.Is(err, errNetPolNotProven) || !strings.Contains(err.Error(), "CC2") {
				t.Fatalf("CreateSandbox(CC2) after a check that could not tell = %v, want a CC2 errNetPolNotProven refusal", err)
			}
			pods, lerr := cs.CoreV1().Pods(testNamespace).List(ctx, metav1.ListOptions{})
			if lerr != nil {
				t.Fatal(lerr)
			}
			for _, p := range pods.Items {
				if !strings.HasPrefix(p.Name, "wardyn-egress-canary-") {
					t.Errorf("a refused create left pod %s", p.Name)
				}
			}
		})
	}
}

// TestClassCanary_CreateWaitIsBoundedByItsContext: a create of a class whose check is running elsewhere waits
// for that check no longer than its own ctx, and is refused when it cannot get to run the check.
func TestClassCanary_CreateWaitIsBoundedByItsContext(t *testing.T) {
	d, cs := newTestDriver(t, Config{ConfinementRuntimes: map[types.ConfinementClass]string{types.CC2: "gvisor"}})
	mustCreateRuntimeClass(t, cs, "gvisor", "runsc")
	d.classNetPol.Store(nil)
	installProxyIPReactor(t, cs, "10.244.0.32")
	installAgentRunningReactor(t, cs)
	s := installClassCanaryScript(cs)
	if !d.classLocks.acquire(context.Background(), types.CC2) { // a check of CC2 that is still running
		t.Fatal("could not take the CC2 slot")
	}
	defer d.classLocks.release(types.CC2)

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	spec := testSandboxSpec()
	spec.ConfinementClass = types.CC2
	start := time.Now()
	_, err := d.CreateSandbox(ctx, spec)
	if took := time.Since(start); took > 5*time.Second {
		t.Errorf("the create waited %v on another check, want about its 50ms ctx", took)
	}
	if !errors.Is(err, errNetPolNotProven) || !strings.Contains(err.Error(), "did not finish") {
		t.Fatalf("CreateSandbox(CC2) with the check unable to run = %v, want an errNetPolNotProven refusal saying the check did not finish", err)
	}
	if n := s.podsOf("gvisor"); n != 0 {
		t.Errorf("%d class canary pods ran without the slot", n)
	}
}

// TestClassCanary_SizedForAVMRuntime: a pinned class's canary pod asks the smallest agent's size, requests equal to
// limits, where the general canary keeps 50m and 32 MiB; and it never sets spec.overhead, which RuntimeClass
// admission adds and refuses on a pod that already carries one.
func TestClassCanary_SizedForAVMRuntime(t *testing.T) {
	ctx := context.Background()
	d, cs := newTestDriver(t, Config{ConfinementRuntimes: map[types.ConfinementClass]string{types.CC2: "gvisor", types.CC3: "kata-vm-isolation"}})
	overhead := func(cpu, mem string) *nodev1.Overhead {
		return &nodev1.Overhead{PodFixed: corev1.ResourceList{corev1.ResourceCPU: resource.MustParse(cpu), corev1.ResourceMemory: resource.MustParse(mem)}}
	}
	for _, rc := range []*nodev1.RuntimeClass{
		{ObjectMeta: metav1.ObjectMeta{Name: "gvisor"}, Handler: "runsc", Overhead: overhead("50m", "64Mi")},
		{ObjectMeta: metav1.ObjectMeta{Name: "kata-vm-isolation"}, Handler: "kata", Overhead: overhead("250m", "600Mi")},
	} {
		if _, err := cs.NodeV1().RuntimeClasses().Create(ctx, rc, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	d.classNetPol.Store(nil)
	s := installClassCanaryScript(cs)

	d.recheckClasses(ctx, true)
	if _, err := d.runEgressCanary(ctx, testNamespace); err != nil {
		t.Fatal(err)
	}
	var classPods, generalPods int
	for _, p := range s.pods {
		r := p.Spec.Containers[0].Resources
		rc, wantCPU, wantMem := "", agentFloorCPUMillis, agentFloorMemoryMiB*1024*1024
		if p.Spec.RuntimeClassName == nil {
			generalPods++
			wantCPU, wantMem = 50, 32*1024*1024
		} else {
			classPods++
			rc = *p.Spec.RuntimeClassName
		}
		if r.Requests.Cpu().MilliValue() != wantCPU || r.Limits.Cpu().MilliValue() != wantCPU ||
			r.Requests.Memory().Value() != wantMem || r.Limits.Memory().Value() != wantMem {
			t.Errorf("canary pod %s (RuntimeClass %q) resources = %+v, want %dm and %d bytes, requests equal to limits", p.Name, rc, r, wantCPU, wantMem)
		}
		if p.Spec.Overhead != nil {
			t.Errorf("canary pod %s sets spec.overhead %v: RuntimeClass admission adds it and refuses a pod that already has one", p.Name, p.Spec.Overhead)
		}
	}
	if classPods != 4 || generalPods != 2 {
		t.Fatalf("canary pods: %d class, %d general; want 4 (both phases of CC2 and of CC3) and 2", classPods, generalPods)
	}
}

// TestClassCanary_BootsWhereTheVMIsSizedFromLimits is the 0.11.2 field report: a runtime that sizes its VM from the
// pod's memory limit boots no guest under 128 MiB (AKS Pod Sandboxing's documented floor), so a canary at 32 MiB
// never starts and the class is withdrawn for the canary's size alone.
func TestClassCanary_BootsWhereTheVMIsSizedFromLimits(t *testing.T) {
	ctx := context.Background()
	d, cs := newTestDriver(t, Config{ConfinementRuntimes: map[types.ConfinementClass]string{types.CC3: "kata-vm-isolation"}})
	mustCreateRuntimeClass(t, cs, "kata-vm-isolation", "kata")
	d.classNetPol.Store(nil)
	s := installClassCanaryScript(cs)
	floor := resource.MustParse("128Mi")
	cs.PrependReactor("create", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		pod, ok := a.(clienttesting.CreateAction).GetObject().(*corev1.Pod)
		if ok && pod.Spec.RuntimeClassName != nil && *pod.Spec.RuntimeClassName == "kata-vm-isolation" &&
			pod.Spec.Containers[0].Resources.Limits.Memory().Cmp(floor) < 0 {
			s.set("kata-vm-isolation", 1, true) // the guest never boots
		}
		return false, nil, nil
	})

	d.recheckClasses(ctx, true)
	cls, err := d.Classes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !containsClass(cls.Classes, types.CC3) {
		t.Errorf("Classes = %v, want CC3 offered: its canary must boot where the VM is sized from the pod's limits", cls.Classes)
	}
	if got := classCheckOf(t, cls.ClassNetworkPolicyChecks, types.CC3); got.Verdict != runner.NetPolEnforced {
		t.Errorf("CC3 check = %+v, want enforced", got)
	}
}

// TestClassCanary_TimeoutNamesTheSandboxFailure: a class canary pod whose sandbox the runtime will not create stays in
// ContainerCreating until the wait runs out; the refusal then quotes the kubelet's FailedCreatePodSandBox message for
// that pod, so the cause is named, and the class is withdrawn as before.
func TestClassCanary_TimeoutNamesTheSandboxFailure(t *testing.T) {
	old := classCanaryWaitTimeout
	classCanaryWaitTimeout = 400 * time.Millisecond
	defer func() { classCanaryWaitTimeout = old }()
	ctx := context.Background()
	d, cs := newTestDriver(t, Config{ConfinementRuntimes: map[types.ConfinementClass]string{types.CC3: "kata-vm-isolation"}})
	mustCreateRuntimeClass(t, cs, "kata-vm-isolation", "kata")
	d.classNetPol.Store(nil)
	const podUID = "canary-uid-1"
	cs.PrependReactor("create", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if p, ok := a.(clienttesting.CreateAction).GetObject().(*corev1.Pod); ok && strings.HasPrefix(p.Name, "wardyn-egress-canary-") {
			p.UID = podUID // the API server assigns one; the fake does not
		}
		return false, nil, nil
	})
	cs.PrependReactor("get", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		ga, ok := a.(clienttesting.GetAction)
		if !ok || !strings.HasPrefix(ga.GetName(), "wardyn-egress-canary-") {
			return false, nil, nil
		}
		return true, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: ga.GetName(), Namespace: a.GetNamespace()},
			Status: corev1.PodStatus{Phase: corev1.PodPending, ContainerStatuses: []corev1.ContainerStatus{{Name: canaryContainerName,
				State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}}}}}}, nil
	})
	cs.PrependReactor("list", "events", func(a clienttesting.Action) (bool, runtime.Object, error) {
		name, _ := a.(clienttesting.ListAction).GetListRestrictions().Fields.RequiresExactMatch("involvedObject.name")
		return true, &corev1.EventList{Items: []corev1.Event{
			sandboxEvent(name, podUID, "failed to create shim task: create container timeout", metav1.Now())}}, nil
	})

	d.recheckClasses(ctx, true)
	err := d.classNetPolRefusal(ctx, testNamespace, types.CC3)
	if !errors.Is(err, errNetPolNotProven) {
		t.Fatalf("classNetPolRefusal(CC3) = %v, want errNetPolNotProven", err)
	}
	if want := `the cluster reported FailedCreatePodSandBox: "failed to create shim task: create container timeout"`; !strings.Contains(err.Error(), want) {
		t.Errorf("CC3 refusal %q does not quote the sandbox failure %s", err, want)
	}
}

// sandboxScenario scripts a canary pod the cluster reports a sandbox failure for. The driver's clock is a fake that
// moves step at each read of the pod, so the minutes pass in polls; at is how far it has moved from the test's start.
type sandboxScenario struct {
	step time.Duration
	// event is the failure event's count and last time (an offset from the start) at at; fail makes the events read
	// fail; none leaves the pod with no event.
	event func(at time.Duration) (count int32, last time.Duration, fail, none bool)
	// status is the pod's status at at; handled false leaves the pod to the class's script, which runs it to its end.
	status func(at time.Duration) (st corev1.PodStatus, handled bool)
}

type sandboxRun struct {
	clock atomic.Int64 // ns since the start
	lists atomic.Int64 // reads of the pod's events
}

const sandboxTestUID = "canary-uid-1"

// pendingPod is a pod still in ContainerCreating, with ip as its pod IP ("" for none).
func pendingPod(ip string) corev1.PodStatus {
	return corev1.PodStatus{Phase: corev1.PodPending, PodIP: ip, ContainerStatuses: []corev1.ContainerStatus{{Name: canaryContainerName,
		State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}}}}}
}

func runningPod() corev1.PodStatus {
	return corev1.PodStatus{Phase: corev1.PodRunning, ContainerStatuses: []corev1.ContainerStatus{{Name: canaryContainerName,
		State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}}}
}

// installSandboxScenario puts sc on d and cs: the clock, the canary pods' UID and status, and the events. Install it
// after installClassCanaryScript, which it falls through to.
func installSandboxScenario(d *Driver, cs *fake.Clientset, sc sandboxScenario) *sandboxRun {
	r := &sandboxRun{}
	base := time.Now()
	d.now = func() time.Time { return base.Add(time.Duration(r.clock.Load())) }
	cs.PrependReactor("create", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if p, ok := a.(clienttesting.CreateAction).GetObject().(*corev1.Pod); ok && strings.HasPrefix(p.Name, "wardyn-egress-canary-") {
			p.UID = sandboxTestUID // the API server assigns one; the fake does not
		}
		return false, nil, nil
	})
	cs.PrependReactor("get", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		ga, ok := a.(clienttesting.GetAction)
		if !ok || !strings.HasPrefix(ga.GetName(), "wardyn-egress-canary-") {
			return false, nil, nil
		}
		st, handled := sc.status(time.Duration(r.clock.Add(int64(sc.step))))
		if !handled {
			return false, nil, nil
		}
		return true, &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: ga.GetName(), Namespace: a.GetNamespace(), UID: sandboxTestUID}, Status: st}, nil
	})
	cs.PrependReactor("list", "events", func(a clienttesting.Action) (bool, runtime.Object, error) {
		r.lists.Add(1)
		name, _ := a.(clienttesting.ListAction).GetListRestrictions().Fields.RequiresExactMatch("involvedObject.name")
		count, last, fail, none := sc.event(time.Duration(r.clock.Load()))
		if fail {
			return true, nil, errors.New("test: events unavailable")
		}
		if none {
			return true, &corev1.EventList{}, nil
		}
		e := sandboxEvent(name, sandboxTestUID, "failed to create shim task: create container timeout", metav1.NewTime(base.Add(last)))
		e.Count = count
		return true, &corev1.EventList{Items: []corev1.Event{e}}, nil
	})
	return r
}

// advancing is an event whose count rises with the clock, every 10 seconds, until stopAt (0: never).
func advancing(stopAt time.Duration) func(time.Duration) (int32, time.Duration, bool, bool) {
	return func(at time.Duration) (int32, time.Duration, bool, bool) {
		if stopAt > 0 && at > stopAt {
			at = stopAt
		}
		return int32(at/(10*time.Second)) + 1, at, false, false
	}
}

// endsAt is a status that holds the pod in ContainerCreating (with ip) until at, then leaves it to the class's script.
func endsAt(end time.Duration, ip string) func(time.Duration) (corev1.PodStatus, bool) {
	return func(at time.Duration) (corev1.PodStatus, bool) {
		if at >= end {
			return corev1.PodStatus{}, false
		}
		return pendingPod(ip), true
	}
}

// checkSandboxScenario runs one class check of CC3 under sc and returns the driver; the class script runs the pod once sc leaves it.
func checkSandboxScenario(t *testing.T, sc sandboxScenario) (*Driver, *sandboxRun) {
	t.Helper()
	d, cs := newTestDriver(t, Config{ConfinementRuntimes: map[types.ConfinementClass]string{types.CC3: "kata-vm-isolation"}})
	mustCreateRuntimeClass(t, cs, "kata-vm-isolation", "kata")
	d.classNetPol.Store(nil)
	installClassCanaryScript(cs)
	r := installSandboxScenario(d, cs, sc)
	d.recheckClasses(context.Background(), true)
	return d, r
}

// wantCC3Proven fails unless the check ended with CC3's canary proving enforcement: nothing ended its wait early.
func wantCC3Proven(t *testing.T, d *Driver) {
	t.Helper()
	cls, err := d.Classes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !containsClass(cls.Classes, types.CC3) {
		t.Errorf("Classes = %v, want CC3 offered: its wait must not have ended early", cls.Classes)
	}
	if got := classCheckOf(t, cls.ClassNetworkPolicyChecks, types.CC3); got.Verdict != runner.NetPolEnforced {
		t.Errorf("CC3 check = %+v, want enforced", got)
	}
}

// TestClassCanary_SandboxFailureThatRecursEndsTheWaitEarly: while a class canary pod waits to start, a
// FailedCreatePodSandBox the cluster keeps reporting (its count rising at each read) for a minute with the pod still
// not running ends the phase at once, indeterminate, quoting the message, not after the five minutes. The class is
// withdrawn as for any check that proved nothing.
func TestClassCanary_SandboxFailureThatRecursEndsTheWaitEarly(t *testing.T) {
	old := classCanaryWaitTimeout
	classCanaryWaitTimeout = 20 * time.Second // a failure to end early shows as the timeout, in seconds
	defer func() { classCanaryWaitTimeout = old }()
	d, cs := newTestDriver(t, Config{ConfinementRuntimes: map[types.ConfinementClass]string{types.CC3: "kata-vm-isolation"}})
	mustCreateRuntimeClass(t, cs, "kata-vm-isolation", "kata")
	d.classNetPol.Store(nil)
	installSandboxScenario(d, cs, sandboxScenario{step: 10 * time.Second, event: advancing(0), status: endsAt(time.Hour, "")})

	start := time.Now()
	d.recheckClasses(context.Background(), true)
	if took := time.Since(start); took > 10*time.Second {
		t.Errorf("the check took %s: the wait ran on to its timeout instead of ending early", took)
	}
	err := d.classNetPolRefusal(context.Background(), testNamespace, types.CC3)
	if !errors.Is(err, errNetPolNotProven) {
		t.Fatalf("classNetPolRefusal(CC3) = %v, want errNetPolNotProven", err)
	}
	for _, want := range []string{"keeps reporting FailedCreatePodSandBox", `"failed to create shim task: create container timeout"`, "phase A"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("CC3 refusal %q does not contain %q", err, want)
		}
	}
	if strings.Contains(err.Error(), "timed out") {
		t.Errorf("CC3 refusal %q ended by the timeout, not early", err)
	}
	cls, err := d.Classes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if containsClass(cls.Classes, types.CC3) {
		t.Errorf("Classes = %v, want CC3 withdrawn: an early end proves nothing", cls.Classes)
	}
}

// TestClassCanary_SandboxFailureThatDoesNotRecurDoesNotEndTheWait: each reset of the early end leaves the wait to run
// on to the pod's start. Without the reset the wait would end at about 70 seconds, before the pod starts, so the
// class is proven only if nothing ended the wait.
func TestClassCanary_SandboxFailureThatDoesNotRecurDoesNotEndTheWait(t *testing.T) {
	sec := func(n int) time.Duration { return time.Duration(n) * time.Second }
	for _, tc := range []struct {
		name string
		sc   sandboxScenario
	}{
		{"a static event, the pod Running after 90 seconds", sandboxScenario{step: sec(10),
			event: func(time.Duration) (int32, time.Duration, bool, bool) { return 3, 0, false, false },
			status: func(at time.Duration) (corev1.PodStatus, bool) {
				switch {
				case at < sec(90):
					return pendingPod(""), true
				case at < sec(100):
					return runningPod(), true
				}
				return corev1.PodStatus{}, false
			}}},
		{"an event that advances and then stops for more than 30 seconds", sandboxScenario{step: sec(10), event: advancing(sec(30)), status: endsAt(sec(150), "")}},
		{"a pod IP appearing", sandboxScenario{step: sec(10), event: advancing(0), status: func(at time.Duration) (corev1.PodStatus, bool) {
			ip := ""
			if at >= sec(40) {
				ip = "10.0.0.7"
			}
			return endsAt(sec(150), ip)(at)
		}}},
		// Reads 1-7 end the wait at 70 seconds; the pod read again after the read for the quote (at 80) is Running.
		{"the pod starting during the reads of its events", sandboxScenario{step: sec(10), event: advancing(0),
			status: func(at time.Duration) (corev1.PodStatus, bool) {
				switch {
				case at < sec(80):
					return pendingPod(""), true
				case at < sec(100):
					return runningPod(), true
				}
				return corev1.PodStatus{}, false
			}}},
		{"one failed read of the events", sandboxScenario{step: sec(10), status: endsAt(sec(100), ""),
			event: func(at time.Duration) (int32, time.Duration, bool, bool) {
				count, last, _, _ := advancing(0)(at)
				return count, last, at == sec(40), false
			}}},
		{"an event that is gone for one read", sandboxScenario{step: sec(10), status: endsAt(sec(100), ""),
			event: func(at time.Duration) (int32, time.Duration, bool, bool) {
				count, last, _, _ := advancing(0)(at)
				return count, last, false, at == sec(40)
			}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, _ := checkSandboxScenario(t, tc.sc)
			wantCC3Proven(t, d)
		})
	}
}

// TestClassCanary_SandboxFailureDoesNotEndTheGeneralCanary: the general canary never ends its wait early, whatever
// the events say, and does not read them while it waits (it reads them once after a timeout, which this wait is not).
func TestClassCanary_SandboxFailureDoesNotEndTheGeneralCanary(t *testing.T) {
	d, cs := newTestDriver(t, Config{})
	installClassCanaryScript(cs)
	r := installSandboxScenario(d, cs, sandboxScenario{step: 10 * time.Second, event: advancing(0), status: endsAt(150*time.Second, "")})
	verdict, err := d.runEgressCanary(context.Background(), testNamespace)
	if err != nil || verdict != canaryEnforced {
		t.Fatalf("runEgressCanary = %v, %v; want enforced: a stuck general canary is left to its own timeout", verdict, err)
	}
	if n := r.lists.Load(); n != 0 {
		t.Errorf("%d reads of the pod's events, want 0", n)
	}
}

// TestClassCanary_SandboxFailureEventsAreReadAtMostEveryFiveSeconds: with the clock moving a second at each poll, a
// pod held for 20 seconds has its events read at seconds 1, 6, 11 and 16, not at each poll.
func TestClassCanary_SandboxFailureEventsAreReadAtMostEveryFiveSeconds(t *testing.T) {
	_, r := checkSandboxScenario(t, sandboxScenario{step: time.Second, event: advancing(0), status: endsAt(20*time.Second, "")})
	if n := r.lists.Load(); n != 4 {
		t.Errorf("%d reads of the pod's events in 20 seconds of polls at one-second steps, want 4", n)
	}
}

// TestClassCanary_SandboxFailureThatIsGoneAtTheLastReadDoesNotEndTheWait: the wait reads the events once more for the
// message to quote. If that read finds none (the event was deleted in between), nothing ends and the count restarts.
func TestClassCanary_SandboxFailureThatIsGoneAtTheLastReadDoesNotEndTheWait(t *testing.T) {
	var reads atomic.Int64
	// Reads 1-7 (10 s apart) end the wait at the seventh; the eighth is the read for the quote.
	event := func(at time.Duration) (int32, time.Duration, bool, bool) {
		count, last, _, _ := advancing(0)(at)
		return count, last, false, reads.Add(1) == 8
	}
	d, _ := checkSandboxScenario(t, sandboxScenario{step: 10 * time.Second, event: event, status: endsAt(100*time.Second, "")})
	if n := reads.Load(); n < 8 {
		t.Fatalf("%d reads of the events, want at least 8: the wait never reached the read for the quote", n)
	}
	wantCC3Proven(t, d)
}

// TestSandboxWatch_Observe pins sandboxWatch's rule read by read: an advance is a later last time even at the same
// count, and a failure that goes quiet for more than 30 seconds and then resumes counts from a new first sighting.
func TestSandboxWatch_Observe(t *testing.T) {
	base := time.Now()
	sec := func(n int) time.Time { return base.Add(time.Duration(n) * time.Second) }
	type read struct {
		at    int
		count int32
		last  int // seconds after base
		want  bool
	}
	for _, tc := range []struct {
		name  string
		reads []read
	}{
		{"the last time moves at a constant count", []read{
			{0, 1, 0, false}, {20, 1, 20, false}, {40, 1, 40, false}, {50, 1, 40, false}, {60, 1, 60, true}}},
		{"a failure that went quiet and resumed restarts from a new first sighting", []read{
			{0, 1, 0, false}, {10, 2, 10, false}, {20, 3, 20, false},
			{60, 3, 20, false}, // quiet for 40 s: starts over here
			{70, 4, 70, false}, // without the restart: first seen 70 s ago, advanced three times, last 0 s ago
			{80, 5, 80, false}, {90, 6, 90, false}, {100, 7, 100, false}, {110, 8, 110, false},
			{120, 9, 120, true}}},
		{"two advances are needed", []read{
			{0, 1, 0, false}, {30, 2, 30, false}, {60, 2, 30, false}, {70, 2, 30, false}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var w sandboxWatch
			for _, r := range tc.reads {
				got := w.observe(sec(r.at), sandboxFailure{count: r.count, last: sec(r.last)}, true, nil, time.Minute)
				if got != r.want {
					t.Fatalf("read at %ds (count %d, last %ds) = %v, want %v", r.at, r.count, r.last, got, r.want)
				}
			}
		})
	}
	t.Run("no event or a read error starts over", func(t *testing.T) {
		var w sandboxWatch
		w.observe(sec(0), sandboxFailure{count: 1, last: sec(0)}, true, nil, time.Minute)
		w.observe(sec(10), sandboxFailure{count: 2, last: sec(10)}, true, nil, time.Minute)
		if w.observe(sec(20), sandboxFailure{}, false, errors.New("test"), time.Minute); !w.first.IsZero() {
			t.Errorf("a read error left %+v", w)
		}
	})
}

// TestNewestSandboxFailure: the newest event of the pod's UID wins; a series' count and last observation stand in for
// the event's own; another pod's or UID's events and other reasons are not read.
func TestNewestSandboxFailure(t *testing.T) {
	d, cs := newTestDriver(t, Config{})
	base := time.Now()
	ev := func(name string, uid k8stypes.UID, reason string, count int32, at time.Time) *corev1.Event {
		return &corev1.Event{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
			InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: "p", UID: uid}, Reason: reason, Count: count, LastTimestamp: metav1.NewTime(at)}
	}
	older := ev("older", "u1", "FailedCreatePodSandBox", 9, base.Add(-time.Minute))
	series := ev("series", "u1", "FailedCreatePodSandBox", 1, base.Add(-time.Hour)) // its own fields are older
	series.Series = &corev1.EventSeries{Count: 5, LastObservedTime: metav1.NewMicroTime(base)}
	for _, e := range []*corev1.Event{older, series,
		ev("otheruid", "u2", "FailedCreatePodSandBox", 99, base.Add(time.Hour)),
		ev("otherreason", "u1", "Pulling", 99, base.Add(time.Hour))} {
		if _, err := cs.CoreV1().Events(testNamespace).Create(context.Background(), e, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	f, ok, err := d.newestSandboxFailure(context.Background(), testNamespace, "p", "u1")
	if err != nil || !ok {
		t.Fatalf("newestSandboxFailure = %+v, %v, %v; want an event", f, ok, err)
	}
	if f.count != 5 || !f.last.Equal(base) {
		t.Errorf("newestSandboxFailure = %+v, want the series' count 5 and its last observation", f)
	}
	if _, ok, _ := d.newestSandboxFailure(context.Background(), testNamespace, "p", "u3"); ok {
		t.Error("an event of another UID was read")
	}
}
