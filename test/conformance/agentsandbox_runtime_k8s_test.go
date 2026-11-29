// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package conformance_test

// agentsandbox_runtime_k8s_test.go is the evidence that a leg's class is real. Classes() advertises a class from the
// RuntimeClass object alone, so a name proves nothing: TestAgentSandboxRuntimeIsReal reads the run's pod, the
// RuntimeClass, the node and the guest's own kernel, and checkClass reads the pod of every run another case makes.
//
// Two switches pick the leg's class: WARDYN_TEST_REQUIRE_CLASS (CC1, CC2 or CC3; the docker suites' name for it) and
// WARDYN_TEST_K8S_RUNTIMECLASS, the RuntimeClass a CC2 or CC3 leg pins. Each leg pins exactly one class besides CC1,
// so the class a case did not ask for stays unadvertised and a refusal case still has something to be refused.

import (
	"bytes"
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/test/conformance"
)

// suiteClass is the class this leg runs at: WARDYN_TEST_REQUIRE_CLASS, CC1 when unset.
func suiteClass() types.ConfinementClass {
	if c := os.Getenv("WARDYN_TEST_REQUIRE_CLASS"); c != "" {
		return types.ConfinementClass(c)
	}
	return types.CC1
}

// suiteRuntimes is the pin the leg gives the driver: its class to WARDYN_TEST_K8S_RUNTIMECLASS for CC2 or CC3 with a
// name, else nil (CC1 needs no RuntimeClass).
func suiteRuntimes() map[types.ConfinementClass]string {
	name := os.Getenv("WARDYN_TEST_K8S_RUNTIMECLASS")
	if c := suiteClass(); name != "" && (c == types.CC2 || c == types.CC3) {
		return map[types.ConfinementClass]string{c: name}
	}
	return nil
}

// dash is "-" for an empty value, the form the class evidence lines are read in.
func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// checkClass requires that the run sb, made from spec, was enforced at the class it asked for and that its agent pod
// carries the RuntimeClass runtimes names for that class (none for a class with no entry). It logs one line either way,
// which scripts/agent-sandbox-class-check.sh reads from the go test JSON.
func checkClass(t *testing.T, cs kubernetes.Interface, ns string, runtimes map[types.ConfinementClass]string, spec runner.SandboxSpec, sb runner.Sandbox) {
	t.Helper()
	if sb.EnforcedClass != spec.ConfinementClass {
		t.Errorf("run %s asked for %s and was enforced at %s", sb.Ref, spec.ConfinementClass, sb.EnforcedClass)
	}
	var runtimeClass, node string
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if pod, err := cs.CoreV1().Pods(ns).Get(ctx, sb.Ref, metav1.GetOptions{}); err != nil {
		t.Errorf("read the agent pod %s/%s to check its class: %v", ns, sb.Ref, err)
	} else {
		if pod.Spec.RuntimeClassName != nil {
			runtimeClass = *pod.Spec.RuntimeClassName
		}
		node = pod.Spec.NodeName
		if want := runtimes[spec.ConfinementClass]; runtimeClass != want {
			t.Errorf("run %s asked for %s: its pod runs under RuntimeClass %q, want %q", sb.Ref, spec.ConfinementClass, runtimeClass, want)
		}
	}
	t.Logf("class evidence: requested=%s enforced=%s runtimeclass=%s node=%s",
		dash(string(spec.ConfinementClass)), dash(string(sb.EnforcedClass)), dash(runtimeClass), dash(node))
}

// TestAgentSandboxRuntimeIsReal makes one run at the leg's class through the backend and reads what actually runs it,
// so a RuntimeClass that is only a name (or a runsc that never booted) fails here. Per class:
//   - CC1: no RuntimeClass, and the guest's kernel is the node's (the control).
//   - CC2: a runsc handler, gVisor's own dmesg, and a guest kernel that is not the node's.
//   - CC3: a kata handler on the isolated node, and a guest kernel that is not the node's.
func TestAgentSandboxRuntimeIsReal(t *testing.T) {
	requireAgentSandbox(t)
	e := newASEnv(t)
	r := agentSandboxRunner(t, e)
	requireStrongestClass(t, r)
	class := suiteClass()
	ctx, cancel := context.WithTimeout(context.Background(), conformance.ASRuntimeLimit)
	defer cancel()

	sb, err := e.startRun(ctx, t, r, uuid.New())
	if err != nil {
		t.Fatalf("CreateSandbox at %s: %v", class, err)
	}
	if sb.EnforcedClass != class {
		t.Fatalf("the run was enforced at %q, want %q", sb.EnforcedClass, class)
	}

	pod, err := e.cs.CoreV1().Pods(e.ns).Get(ctx, sb.Ref, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read the run's agent pod %s: %v", sb.Ref, err)
	}
	owner := metav1.GetControllerOf(pod)
	if owner == nil || owner.Kind != "Sandbox" || owner.APIVersion != asAPIVersion {
		t.Fatalf("the run's pod is not controlled by a Sandbox: controller %+v", owner)
	}
	var where runner.SandboxWhere
	if sb.Where != nil {
		where = *sb.Where
	}

	var runtimeClass string
	if pod.Spec.RuntimeClassName != nil {
		runtimeClass = *pod.Spec.RuntimeClassName
	}
	if want := suiteRuntimes()[class]; runtimeClass != want {
		t.Fatalf("the pod's runtimeClassName is %q, want %q for %s", runtimeClass, want, class)
	}
	if where.RuntimeClass != runtimeClass {
		t.Fatalf("the run recorded RuntimeClass %q, the pod's is %q", where.RuntimeClass, runtimeClass)
	}
	var handler string
	if runtimeClass != "" {
		rc, err := e.cs.NodeV1().RuntimeClasses().Get(ctx, runtimeClass, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("read RuntimeClass %q: %v", runtimeClass, err)
		}
		handler = rc.Handler
	}
	wantPrefix := map[types.ConfinementClass]string{types.CC1: "", types.CC2: "runsc", types.CC3: "kata"}[class]
	if (wantPrefix == "" && handler != "") || !strings.HasPrefix(handler, wantPrefix) {
		t.Fatalf("RuntimeClass %q has handler %q, want %s", runtimeClass, handler, dash(wantPrefix)+"*")
	}
	if where.RuntimeHandler != handler {
		t.Fatalf("the run recorded handler %q, the RuntimeClass's is %q", where.RuntimeHandler, handler)
	}

	node := pod.Spec.NodeName
	if node == "" || where.Node != node {
		t.Fatalf("the pod is on node %q, the run recorded %q", node, where.Node)
	}
	if class == types.CC3 {
		if want := os.Getenv("WARDYN_TEST_K8S_ISOLATED_NODE"); want == "" || node != want {
			t.Fatalf("a CC3 run is on node %q, want the isolated node WARDYN_TEST_K8S_ISOLATED_NODE=%q", node, want)
		}
	}
	n, err := e.cs.CoreV1().Nodes().Get(ctx, node, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read node %s: %v", node, err)
	}
	nodeKernel, nodeRuntime := n.Status.NodeInfo.KernelVersion, n.Status.NodeInfo.ContainerRuntimeVersion
	if nodeKernel == "" || nodeRuntime == "" {
		t.Fatalf("node %s reports kernelVersion %q and containerRuntimeVersion %q", node, nodeKernel, nodeRuntime)
	}

	cs, err := kubernetes.NewForConfig(e.cfg)
	if err != nil {
		t.Fatalf("clientset: %v", err)
	}
	in := func(script string) (string, error) {
		return execInPod(ctx, e.cfg, cs, e.ns, sb.Ref, "agent", []string{"sh", "-c", script}, &bytes.Buffer{})
	}
	out, err := in("uname -r")
	if err != nil {
		t.Fatalf("uname -r in the agent container: %v (output %q)", err, out)
	}
	guestKernel := strings.TrimSpace(out)
	if guestKernel == "" {
		t.Fatalf("uname -r in the agent container printed nothing")
	}
	if same := guestKernel == nodeKernel; same != (class == types.CC1) {
		t.Fatalf("the guest's kernel is %q and node %s's is %q: at %s they must %s", guestKernel, node, nodeKernel, class, map[bool]string{true: "match", false: "differ"}[class == types.CC1])
	}
	dmesg, derr := in("dmesg")
	marker := "none"
	if strings.Contains(dmesg, "gVisor") {
		marker = "gVisor"
	}
	if class == types.CC2 && (derr != nil || marker != "gVisor") {
		t.Fatalf("dmesg in the agent container does not show gVisor (err %v): %q", derr, dmesg)
	}
	if class != types.CC2 && marker != "none" {
		t.Fatalf("dmesg in a %s agent container shows gVisor: %q", class, dmesg)
	}

	if _, err := r.Exec(ctx, sb.Ref, []string{"sh", "-c", apiServerProbeScript}); err != nil {
		t.Fatalf("Exec(apiserver probe): %v", err)
	}
	if code, err := r.Wait(ctx, sb.Ref); err != nil || code != 0 {
		t.Fatalf("the apiserver probe exited %d (Wait err %v), want 0 (90-92: the probe could not run, 93: the apiserver was reached)", code, err)
	}

	t.Logf("runtime evidence: class=%s runtimeclass=%s handler=%s node=%s node_kernel=%s node_runtime=%s guest_kernel=%s marker=%s owner=%s",
		class, dash(runtimeClass), dash(handler), node, nodeKernel, nodeRuntime, guestKernel, marker, owner.Kind)
}
