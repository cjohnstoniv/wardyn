// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	nodev1 "k8s.io/api/node/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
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
