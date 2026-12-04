// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"

	"github.com/cjohnstoniv/wardyn/internal/enforcegate"
	"github.com/cjohnstoniv/wardyn/internal/groundtruth"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// enforceRig is a driver with WARDYN_K8S_KERNEL_ENFORCE on, over a cluster that serves Tetragon's namespaced policy
// and grants its create, with a fake dynamic client the policies land in.
func enforceRig(t *testing.T, cfg Config) (*Driver, *fake.Clientset, *dynamicfake.FakeDynamicClient) {
	t.Helper()
	cs := fake.NewClientset()
	installCanaryReactor(t, cs, false)
	installDeleteCollectionSupport(t, cs)
	installServiceIPReactor(cs)
	cs.Resources = servedTracingPolicies()
	installAccessReactor(cs, "", nil)
	dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{tracingPoliciesNamespacedGVR: "TracingPolicyNamespacedList"})
	useDynamicClient(t, dyn)
	cfg.KernelEnforce = true
	cfg.Namespaces = []string{testNamespace}
	cfg.ProxyImage = "wardyn/wardyn-proxy:test"
	d, err := newWithClient(context.Background(), cs, testRestConfig(), cfg)
	if err != nil {
		t.Fatalf("newWithClient: %v", err)
	}
	installProxyIPReactor(t, cs, "10.244.0.12")
	installAgentRunningReactor(t, cs)
	cs.ClearActions()
	return d, cs, dyn
}

func servedTracingPolicies() []*metav1.APIResourceList {
	return []*metav1.APIResourceList{{
		GroupVersion: tracingPoliciesNamespacedGVR.GroupVersion().String(),
		APIResources: []metav1.APIResource{{Name: tracingPoliciesNamespacedGVR.Resource, Namespaced: true, Kind: "TracingPolicyNamespaced"}},
	}}
}

func enforceSpec() runner.SandboxSpec {
	spec := testSandboxSpec()
	spec.KernelEnforce = true
	return spec
}

func createdPolicies(t *testing.T, dyn *dynamicfake.FakeDynamicClient) []*unstructured.Unstructured {
	t.Helper()
	var out []*unstructured.Unstructured
	list, err := dyn.Resource(tracingPoliciesNamespacedGVR).Namespace(testNamespace).List(context.Background(), metav1.ListOptions{})
	if err != nil {
		t.Fatalf("list policies: %v", err)
	}
	for i := range list.Items {
		out = append(out, &list.Items[i])
	}
	return out
}

// Override only where the in-kernel selector scopes to one run: the policy is namespaced, selects exactly the run's
// agent pod by podSelector, and is owned by that pod.
func TestKernelEnforce_PolicySelectsOneRunsAgentPod(t *testing.T) {
	d, cs, dyn := enforceRig(t, Config{})
	spec := enforceSpec()
	if _, err := d.CreateSandbox(context.Background(), spec); err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	// The created pod keeps the mark Exec and Wait gate on, past the placement that replaces its labels.
	if pod, err := cs.CoreV1().Pods(testNamespace).Get(context.Background(), agentPodName(spec.RunID), metav1.GetOptions{}); err != nil || !enforcedPod(pod) {
		t.Fatalf("agent pod labels %v (%v): want the kernel.enforce mark", pod.GetLabels(), err)
	}
	pols := createdPolicies(t, dyn)
	if len(pols) != 1 {
		t.Fatalf("%d policies, want 1", len(pols))
	}
	p := pols[0]
	if p.GetKind() != "TracingPolicyNamespaced" || p.GetName() != groundtruth.EnforcePolicyPrefix+spec.RunID.String() || p.GetNamespace() != testNamespace {
		t.Errorf("policy = %s %s/%s", p.GetKind(), p.GetNamespace(), p.GetName())
	}
	sel, _, _ := unstructured.NestedStringMap(p.Object, "spec", "podSelector", "matchLabels")
	if want := map[string]string{labelRun: spec.RunID.String(), labelComponent: componentAgent}; !maps.Equal(sel, want) {
		t.Errorf("podSelector = %v, want exactly %v", sel, want)
	}
	if _, found, _ := unstructured.NestedFieldNoCopy(p.Object, "spec", "hostSelector"); found {
		t.Error("a namespaced policy must carry no hostSelector")
	}
	owners := p.GetOwnerReferences()
	if len(owners) != 1 || owners[0].Kind != "Pod" || owners[0].Name != agentPodName(spec.RunID) {
		t.Errorf("owners = %+v, want the run's agent pod alone", owners)
	}
}

// Kernel preflight: every Override hooks a security_ function with a non-zero error (fmod_ret, 5.7 and later), with
// kprobe_multi off for the policy and the policy in enforce mode; the sentinel's denial posts no event, the loader's
// does, under the loader action's name.
func TestKernelEnforce_PolicyOverridesSecurityHookWithNonZeroError(t *testing.T) {
	pol := enforcePolicy(&corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "wardyn-agent-x", Namespace: testNamespace, UID: "u1"}}, testSandboxSpec().RunID)
	opts, _, _ := unstructured.NestedSlice(pol.Object, "spec", "options")
	got := map[string]string{}
	for _, o := range opts {
		m := o.(map[string]any)
		got[m["name"].(string)] = m["value"].(string)
	}
	if got["disable-kprobe-multi"] != "true" || got["policy-mode"] != "enforce" {
		t.Errorf("options = %v", got)
	}
	kps, _, _ := unstructured.NestedSlice(pol.Object, "spec", "kprobes")
	if len(kps) != 1 {
		t.Fatalf("%d kprobes, want 1", len(kps))
	}
	kp := kps[0].(map[string]any)
	if call := kp["call"].(string); !strings.HasPrefix(call, "security_") || call != groundtruth.EnforceHook || kp["syscall"] != false {
		t.Errorf("hook = %v syscall=%v, want %s, not a syscall", kp["call"], kp["syscall"], groundtruth.EnforceHook)
	}
	if kp["message"] != groundtruth.EnforceLoaderMessage {
		t.Errorf("message = %v", kp["message"])
	}
	sels := kp["selectors"].([]any)
	if len(sels) != 2 {
		t.Fatalf("%d selectors, want 2", len(sels))
	}
	for i, s := range sels {
		sm := s.(map[string]any)
		values := sm["matchArgs"].([]any)[0].(map[string]any)["values"].([]any)
		overrides, noPost := 0, false
		for _, a := range sm["matchActions"].([]any) {
			am := a.(map[string]any)
			switch am["action"] {
			case "Override":
				overrides++
				if am["argError"] == int64(0) {
					t.Errorf("selector %d: Override with argError 0 calls the function (fmod_ret)", i)
				}
			case "NoPost":
				noPost = true
			default:
				t.Errorf("selector %d: unexpected action %v", i, am["action"])
			}
		}
		sentinel := len(values) == 1 && values[0] == "/"+groundtruth.EnforceSentinelName
		if overrides != 1 || noPost != sentinel {
			t.Errorf("selector %d (values %v): overrides=%d noPost=%v; want one Override, NoPost only on the sentinel", i, values, overrides, noPost)
		}
	}
}

// Attach is confirmed before start: the check is the pod's first init container, on the run's image, with the
// sentinel projected executable from the run's Secret, and the main container (whose mounts an ephemeral container
// copies) has it too.
func TestKernelEnforce_AttachCheckIsTheFirstInitContainer(t *testing.T) {
	d, cs, _ := enforceRig(t, Config{})
	spec := enforceSpec()
	spec.ManagedFiles = []runner.ManagedFile{{Path: runner.ChromiumPolicyDir + "/policy.json", Content: []byte("{}")}}
	sb, err := d.CreateSandbox(context.Background(), spec)
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	pod, err := cs.CoreV1().Pods(testNamespace).Get(context.Background(), sb.Ref, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get agent pod: %v", err)
	}
	if len(pod.Spec.InitContainers) < 2 || pod.Spec.InitContainers[0].Name != enforceCheckName {
		t.Fatalf("init containers = %v, want %s first", initNames(pod), enforceCheckName)
	}
	check := pod.Spec.InitContainers[0]
	want := []string{enforceVerifier, "check", "-sentinel", enforceSentinelPath, "-install", enforceBinDir}
	if check.Image != d.cfg.ProxyImage || !slices.Equal(check.Command, want) {
		t.Errorf("check = %s %v, want the verifier from the proxy image", check.Image, check.Command)
	}
	// Read-only everywhere, except the verifier's directory in the check, which installs the gate binary there.
	for _, dir := range []string{enforceSentinelDir, enforceBinDir} {
		if !hasMount(pod.Spec.Containers[0].VolumeMounts, dir) {
			t.Errorf("%s is not mounted read-only in the main container", dir)
		}
	}
	if !hasMount(check.VolumeMounts, enforceSentinelDir) {
		t.Errorf("%s is not mounted read-only in the check", enforceSentinelDir)
	}
	if !slices.ContainsFunc(check.VolumeMounts, func(m corev1.VolumeMount) bool { return m.MountPath == enforceBinDir && !m.ReadOnly }) {
		t.Errorf("%s is not mounted writable in the check, which installs the gate there", enforceBinDir)
	}
	if sel := pod.Spec.NodeSelector[corev1.LabelArchStable]; sel != enforcegate.QualifiedArch {
		t.Errorf("node selector %s = %q, want %q: an enforced pod lands only on the qualified architecture", corev1.LabelArchStable, sel, enforcegate.QualifiedArch)
	}
	vol := slices.IndexFunc(pod.Spec.Volumes, func(v corev1.Volume) bool { return v.Name == enforceVolumeName })
	if vol < 0 || pod.Spec.Volumes[vol].Secret == nil || pod.Spec.Volumes[vol].Secret.SecretName != secretName(spec.RunID) {
		t.Fatal("no sentinel volume from the run's Secret")
	}
	if it := pod.Spec.Volumes[vol].Secret.Items; len(it) != 1 || it[0].Mode == nil || *it[0].Mode != 0o555 {
		t.Errorf("sentinel items = %+v, want one item at 0555", it)
	}
	if !enforcedPod(pod) {
		t.Error("the agent pod is not marked")
	}
	sec, err := cs.CoreV1().Secrets(testNamespace).Get(context.Background(), secretName(spec.RunID), metav1.GetOptions{})
	if err != nil || string(sec.Data[groundtruth.EnforceSentinelName]) != enforceSentinel {
		t.Errorf("run Secret sentinel = %q (%v)", sec.Data[groundtruth.EnforceSentinelName], err)
	}
}

// The agent's own container checks the policy before the agent's command and watches it after: Exec runs the command
// under the installed gate, outermost.
func TestKernelEnforce_ExecWrapsTheAgentCommand(t *testing.T) {
	d, cs, _ := enforceRig(t, Config{})
	sb, err := d.CreateSandbox(context.Background(), enforceSpec())
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	if _, err := d.Exec(context.Background(), sb.Ref, []string{"agent-run", "task"}); err != nil {
		t.Fatalf("Exec: %v", err)
	}
	pod, _ := cs.CoreV1().Pods(testNamespace).Get(context.Background(), sb.Ref, metav1.GetOptions{})
	if len(pod.Spec.EphemeralContainers) != 1 {
		t.Fatalf("%d ephemeral containers", len(pod.Spec.EphemeralContainers))
	}
	cmd := pod.Spec.EphemeralContainers[0].Command
	gate := []string{enforceBinDir + "/" + enforcegate.BinaryName, "gate", "-sentinel", enforceSentinelPath, "--"}
	if len(cmd) < 7 || !slices.Equal(cmd[:5], gate) || !slices.Equal(cmd[len(cmd)-2:], []string{"agent-run", "task"}) {
		t.Errorf("command = %q", cmd)
	}
}

// Off, nothing changes: no policy, no check, no mark, no wrapper, even when the run's own labels name the mark.
func TestKernelEnforce_OffLeavesTheRunAsItWas(t *testing.T) {
	d, cs, dyn := enforceRig(t, Config{})
	spec := testSandboxSpec()
	spec.Labels = map[string]string{labelKernelEnforce: "true"}
	sb, err := d.CreateSandbox(context.Background(), spec)
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	if _, err := d.Exec(context.Background(), sb.Ref, []string{"agent-run"}); err != nil {
		t.Fatalf("Exec: %v", err)
	}
	if n := len(createdPolicies(t, dyn)); n != 0 {
		t.Errorf("%d policies for a run without kernel.enforce", n)
	}
	pod, _ := cs.CoreV1().Pods(testNamespace).Get(context.Background(), sb.Ref, metav1.GetOptions{})
	if enforcedPod(pod) || slices.Contains(initNames(pod), enforceCheckName) || slices.Contains(pod.Spec.EphemeralContainers[0].Command, "gate") {
		t.Error("a run without kernel.enforce was changed")
	}
}

// kernel.enforce: on is refused, before anything of the run exists, wherever it cannot be honoured.
func TestKernelEnforce_RefusedBeforeAnythingExists(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  Config
		edit func(*runner.SandboxSpec)
	}{
		{"CC2", Config{}, func(s *runner.SandboxSpec) { s.ConfinementClass = types.CC2 }},
		{"CC3", Config{}, func(s *runner.SandboxSpec) { s.ConfinementClass = types.CC3 }},
		{"VM", Config{}, func(s *runner.SandboxSpec) { s.MachineKind = types.MachineLinuxVM }},
		{"interactive", Config{}, func(s *runner.SandboxSpec) { s.Interactive = true }},
		{"extras", Config{}, func(s *runner.SandboxSpec) { s.Containers = []runner.ExtraContainer{{Name: "db", Image: "postgres"}} }},
		{"held", Config{}, func(s *runner.SandboxSpec) { s.GateAgent = true }},
		{"run inputs, flag only", Config{}, func(s *runner.SandboxSpec) { s.ProxyConfig.RunInputs = true }},
		{"run inputs, size only", Config{}, func(s *runner.SandboxSpec) { s.InputBytes = 1 }},
		{"arm64-only image", Config{}, func(s *runner.SandboxSpec) { s.ImageArches = []string{"arm64"} }},
		{"no proxy image", Config{}, func(s *runner.SandboxSpec) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, cs, dyn := enforceRig(t, tc.cfg)
			if tc.name == "no proxy image" {
				d.cfg.ProxyImage = ""
			}
			spec := enforceSpec()
			tc.edit(&spec)
			if _, err := d.CreateSandbox(context.Background(), spec); err == nil || !strings.Contains(err.Error(), "kernel.enforce") {
				t.Fatalf("CreateSandbox err = %v, want a kernel.enforce refusal", err)
			}
			for _, a := range cs.Actions() {
				if a.GetVerb() == "create" && a.GetResource().Resource != "selfsubjectaccessreviews" {
					t.Errorf("created %s before refusing", a.GetResource().Resource)
				}
			}
			if len(dyn.Actions()) != 0 {
				t.Errorf("dynamic actions = %v", dyn.Actions())
			}
		})
	}
	d, _ := newTestDriver(t, Config{})
	if _, err := d.CreateSandbox(context.Background(), enforceSpec()); !errors.Is(err, errKernelEnforceOff) {
		t.Errorf("switch off: err = %v, want errKernelEnforceOff", err)
	}
}

// Boot refuses the switch without Tetragon's CRD, without the create verb, and under wardyn-runnerd.
func TestKernelEnforce_BootRefusals(t *testing.T) {
	boot := func(served []*metav1.APIResourceList, deny string, cfg Config) error {
		cs := fake.NewClientset()
		installCanaryReactor(t, cs, false)
		cs.Resources = served
		installAccessReactor(cs, deny, nil)
		useDynamicClient(t, dynamicfake.NewSimpleDynamicClient(runtime.NewScheme()))
		cfg.KernelEnforce, cfg.Namespaces, cfg.ProxyImage = true, []string{testNamespace}, "p"
		_, err := newWithClient(context.Background(), cs, testRestConfig(), cfg)
		return err
	}
	if err := boot(nil, "", Config{}); err == nil || !strings.Contains(err.Error(), "install Tetragon") {
		t.Errorf("no CRD: err = %v", err)
	}
	if err := boot(servedTracingPolicies(), "create tracingpoliciesnamespaced", Config{}); err == nil || !strings.Contains(err.Error(), "does not hold") {
		t.Errorf("no create verb: err = %v", err)
	}
	if err := boot(servedTracingPolicies(), "", Config{}); err != nil {
		t.Errorf("served and granted: err = %v", err)
	}
	d := &Driver{cfg: Config{RunnerID: "r1"}}
	if err := bootKernelEnforce(context.Background(), fake.NewClientset(), d); !errors.Is(err, errKernelEnforceRunner) {
		t.Errorf("runner mode: err = %v", err)
	}
}

// A policy of the same name left by an earlier attempt is waited out, a bounded time, and never replaced.
func TestKernelEnforce_AttachWaitsOutAnEarlierPolicy(t *testing.T) {
	rig := func(refuse int) (*Driver, *int) {
		dyn := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
			map[schema.GroupVersionResource]string{tracingPoliciesNamespacedGVR: "TracingPolicyNamespacedList"})
		n := 0
		dyn.PrependReactor("create", tracingPoliciesNamespacedGVR.Resource, func(k8stesting.Action) (bool, runtime.Object, error) {
			if n < refuse {
				n++
				return true, nil, apierrors.NewAlreadyExists(tracingPoliciesNamespacedGVR.GroupResource(), "earlier")
			}
			return false, nil, nil
		})
		return &Driver{enforceDyn: dyn}, &n
	}
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "agent", Namespace: testNamespace, UID: "pod-uid"}}
	spec := runner.SandboxSpec{RunID: uuid.New(), KernelEnforce: true}

	d, n := rig(1)
	if err := d.attachEnforcePolicy(context.Background(), spec, pod); err != nil || *n != 1 {
		t.Errorf("one AlreadyExists: err %v after %d refusals, want nil after 1", err, *n)
	}
	d, _ = rig(1 << 30)
	ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
	defer cancel()
	if err := d.attachEnforcePolicy(ctx, spec, pod); err == nil {
		t.Error("a policy that never goes: attached, want an error")
	}
}

// On an enforced pod a session runs only in the agent's container while it runs; elsewhere, and on a pod without
// kernel.enforce, nothing changes.
func TestKernelEnforce_SessionOnlyInTheWatchedContainer(t *testing.T) {
	pod := func(enforced bool, agent *corev1.ContainerState) *corev1.Pod {
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Labels: map[string]string{}}}
		if enforced {
			p.Labels[labelKernelEnforce] = "true"
		}
		if agent != nil {
			p.Status.EphemeralContainerStatuses = []corev1.ContainerStatus{{Name: execContainerName, State: *agent}}
		}
		return p
	}
	running := &corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}
	ended := &corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}}
	for _, tc := range []struct {
		name      string
		pod       *corev1.Pod
		container string
		refused   bool
	}{
		{"enforced, agent running", pod(true, running), execContainerName, false},
		{"enforced, before the agent", pod(true, nil), mainContainerName, true},
		{"enforced, agent ended", pod(true, ended), mainContainerName, true},
		{"enforced, agent ended, its container named", pod(true, ended), execContainerName, true},
		{"enforced, main while the agent runs", pod(true, running), mainContainerName, true},
		{"not enforced, main", pod(false, nil), mainContainerName, false},
	} {
		if err := enforcedSessionRefusal(tc.pod, tc.container); (err != nil) != tc.refused {
			t.Errorf("%s: %v, want refused = %v", tc.name, err, tc.refused)
		}
	}
}

func hasMount(ms []corev1.VolumeMount, path string) bool {
	return slices.ContainsFunc(ms, func(m corev1.VolumeMount) bool { return m.MountPath == path && m.ReadOnly })
}

func initNames(pod *corev1.Pod) []string {
	var out []string
	for _, c := range pod.Spec.InitContainers {
		out = append(out, c.Name)
	}
	return out
}

// A multi-architecture image is placed on the qualified architecture only; an image that does not list it is refused
// (above). The constraint is required, so a cluster of several architectures never schedules it elsewhere.
func TestKernelEnforce_PlacedOnTheQualifiedArchOnly(t *testing.T) {
	spec := enforceSpec()
	spec.ImageArches = []string{"arm64", "amd64"}
	if got := enforceArches(spec); !slices.Equal(got, []string{enforcegate.QualifiedArch}) {
		t.Errorf("arches = %v", got)
	}
	spec.KernelEnforce = false
	if got := enforceArches(spec); !slices.Equal(got, spec.ImageArches) {
		t.Errorf("not enforced: arches = %v, want the image's", got)
	}
}

// Loss is the runner's to act on: the agent's container exiting ExitLost, or the run's policy gone, deletes the pod
// and ends Wait with ExitLost. A pod with its policy in place, or not under kernel.enforce, is left alone.
func TestKernelEnforce_LossDeletesThePod(t *testing.T) {
	for _, tc := range []struct {
		name       string
		exit       int32
		dropPolicy bool
		lost       bool
	}{{"agent exited lost", enforcegate.ExitLost, false, true}, {"policy deleted", -1, true, true}, {"policy in place", -1, false, false}, {"agent exited 1", 1, false, false}} {
		t.Run(tc.name, func(t *testing.T) {
			d, cs, dyn := enforceRig(t, Config{})
			sb, err := d.CreateSandbox(context.Background(), enforceSpec())
			if err != nil {
				t.Fatalf("CreateSandbox: %v", err)
			}
			if _, err := d.Exec(context.Background(), sb.Ref, []string{"agent-run"}); err != nil {
				t.Fatalf("Exec: %v", err)
			}
			pod, _ := cs.CoreV1().Pods(testNamespace).Get(context.Background(), sb.Ref, metav1.GetOptions{})
			if tc.exit >= 0 {
				pod.Status.EphemeralContainerStatuses = []corev1.ContainerStatus{{Name: execContainerName,
					State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: tc.exit}}}}
			}
			if tc.dropPolicy {
				if err := dyn.Resource(tracingPoliciesNamespacedGVR).Namespace(testNamespace).Delete(context.Background(),
					groundtruth.EnforcePolicyPrefix+pod.Labels[labelRun], metav1.DeleteOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			code, lost, err := d.enforceLost(context.Background(), testNamespace, pod)
			if err != nil || lost != tc.lost || lost && code != enforcegate.ExitLost {
				t.Fatalf("lost, code, err = %v, %d, %v; want %v", lost, code, err, tc.lost)
			}
			_, err = cs.CoreV1().Pods(testNamespace).Get(context.Background(), sb.Ref, metav1.GetOptions{})
			if gone := apierrors.IsNotFound(err); gone != tc.lost {
				t.Errorf("pod deleted = %v, want %v (%v)", gone, tc.lost, err)
			}
		})
	}
	d, cs, _ := enforceRig(t, Config{})
	sb, err := d.CreateSandbox(context.Background(), testSandboxSpec())
	if err != nil {
		t.Fatal(err)
	}
	pod, _ := cs.CoreV1().Pods(testNamespace).Get(context.Background(), sb.Ref, metav1.GetOptions{})
	if _, lost, _ := d.enforceLost(context.Background(), testNamespace, pod); lost {
		t.Error("a pod not under kernel.enforce read as lost")
	}
}

// The runner's teardown deletes only the pod it observed (its UID), keeps trying through a failed delete, and is done
// only once that pod is gone; a pod already gone, or replaced under its name, is done without touching the new one.
func TestKernelEnforce_TeardownIsConditionalAndRetried(t *testing.T) {
	defer func(w time.Duration) { enforceRetryWait = w }(enforceRetryWait)
	enforceRetryWait = 10 * time.Millisecond
	setup := func(t *testing.T) (*Driver, *fake.Clientset, *corev1.Pod) {
		d, cs, _ := enforceRig(t, Config{})
		sb, err := d.CreateSandbox(context.Background(), enforceSpec())
		if err != nil {
			t.Fatalf("CreateSandbox: %v", err)
		}
		pod, _ := cs.CoreV1().Pods(testNamespace).Get(context.Background(), sb.Ref, metav1.GetOptions{})
		pod.UID = "observed"
		if _, err := cs.CoreV1().Pods(testNamespace).Update(context.Background(), pod, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		// The apiserver's UID precondition, which the fake does not apply.
		cs.PrependReactor("delete", "pods", func(a k8stesting.Action) (bool, runtime.Object, error) {
			pre := a.(k8stesting.DeleteActionImpl).DeleteOptions.Preconditions
			cur, err := cs.Tracker().Get(corev1.SchemeGroupVersion.WithResource("pods"), testNamespace, a.(k8stesting.DeleteActionImpl).Name)
			if err == nil && pre != nil && pre.UID != nil && cur.(*corev1.Pod).UID != *pre.UID {
				return true, nil, apierrors.NewConflict(corev1.Resource("pods"), pod.Name, errors.New("precondition failed: UID"))
			}
			return false, nil, nil
		})
		return d, cs, pod
	}
	deletes := func(cs *fake.Clientset) int {
		n := 0
		for _, a := range cs.Actions() {
			if a.GetVerb() == "delete" && a.GetResource().Resource == "pods" {
				n++
			}
		}
		return n
	}

	t.Run("a failed delete is retried until the pod is gone", func(t *testing.T) {
		d, cs, pod := setup(t)
		fails := 2
		cs.PrependReactor("delete", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
			if fails > 0 {
				fails--
				return true, nil, errors.New("etcdserver: request timed out")
			}
			return false, nil, nil
		})
		cs.ClearActions()
		if err := d.enforceTeardown(context.Background(), testNamespace, pod); err != nil {
			t.Fatal(err)
		}
		if _, err := cs.CoreV1().Pods(testNamespace).Get(context.Background(), pod.Name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Errorf("the pod is not gone: %v", err)
		}
		if n := deletes(cs); n != 3 {
			t.Errorf("%d deletes, want 3 (two failed, one sent)", n)
		}
		for _, a := range cs.Actions() {
			if del, ok := a.(k8stesting.DeleteActionImpl); ok {
				if o := del.DeleteOptions; o.Preconditions == nil || o.Preconditions.UID == nil || *o.Preconditions.UID != "observed" ||
					o.GracePeriodSeconds == nil || *o.GracePeriodSeconds == 0 {
					t.Errorf("delete options = %+v, want the observed UID and a grace period (never a forced delete)", o)
				}
			}
		}
	})
	t.Run("a conflict while the observed pod is still there is retried", func(t *testing.T) {
		d, cs, pod := setup(t)
		conflicts := 1
		cs.PrependReactor("delete", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
			if conflicts > 0 {
				conflicts--
				return true, nil, apierrors.NewConflict(corev1.Resource("pods"), pod.Name, errors.New("the object has been modified"))
			}
			return false, nil, nil
		})
		cs.ClearActions()
		if err := d.enforceTeardown(context.Background(), testNamespace, pod); err != nil {
			t.Fatal(err)
		}
		if _, err := cs.CoreV1().Pods(testNamespace).Get(context.Background(), pod.Name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			t.Errorf("a conflict ended the teardown with the observed pod still there: %v", err)
		}
		if n := deletes(cs); n != 2 {
			t.Errorf("%d deletes, want 2 (one conflict, one sent)", n)
		}
	})
	t.Run("a pod replaced under its name is left alone", func(t *testing.T) {
		d, cs, pod := setup(t)
		replaced := pod.DeepCopy()
		replaced.UID = "newer"
		if _, err := cs.CoreV1().Pods(testNamespace).Update(context.Background(), replaced, metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		if err := d.enforceTeardown(context.Background(), testNamespace, pod); err != nil {
			t.Fatal(err)
		}
		if got, err := cs.CoreV1().Pods(testNamespace).Get(context.Background(), pod.Name, metav1.GetOptions{}); err != nil || got.UID != "newer" {
			t.Errorf("the replacing pod was touched: %v, %v", got, err)
		}
	})
	t.Run("a pod already gone is done", func(t *testing.T) {
		d, cs, pod := setup(t)
		if err := cs.CoreV1().Pods(testNamespace).Delete(context.Background(), pod.Name, metav1.DeleteOptions{}); err != nil {
			t.Fatal(err)
		}
		if err := d.enforceTeardown(context.Background(), testNamespace, pod); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("a pod that stays is waited on until ctx ends, and no loss is reported", func(t *testing.T) {
		d, cs, pod := setup(t)
		cs.PrependReactor("delete", "pods", func(k8stesting.Action) (bool, runtime.Object, error) { return true, nil, nil })
		pod.Status.EphemeralContainerStatuses = []corev1.ContainerStatus{{Name: execContainerName,
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: enforcegate.ExitLost}}}}
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		if _, lost, err := d.enforceLost(ctx, testNamespace, pod); lost || err == nil {
			t.Errorf("lost, err = %v, %v; want the teardown still pending", lost, err)
		}
	})
}
