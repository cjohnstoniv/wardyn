// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"errors"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"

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
	d, _, dyn := enforceRig(t, Config{})
	spec := enforceSpec()
	if _, err := d.CreateSandbox(context.Background(), spec); err != nil {
		t.Fatalf("CreateSandbox: %v", err)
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
	if check.Image != spec.Image || !slices.Equal(check.Command, []string{"sh", "-c", enforceCheckScript}) {
		t.Errorf("check = %s %v", check.Image, check.Command)
	}
	if !hasMount(check.VolumeMounts, enforceSentinelDir) || !hasMount(pod.Spec.Containers[0].VolumeMounts, enforceSentinelDir) {
		t.Error("the sentinel is not mounted in the check and the main container")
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

// The agent's own container checks the policy before the agent's command and watches it after: Exec wraps the
// command, outermost.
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
	if len(cmd) < 6 || !slices.Equal(cmd[:4], []string{"sh", "-c", enforceAgentScript, "wardyn-enforce"}) || !slices.Equal(cmd[len(cmd)-2:], []string{"agent-run", "task"}) {
		t.Errorf("command = %q", cmd)
	}
}

// Off, nothing changes: no policy, no check, no mark, no wrapper.
func TestKernelEnforce_OffLeavesTheRunAsItWas(t *testing.T) {
	d, cs, dyn := enforceRig(t, Config{})
	sb, err := d.CreateSandbox(context.Background(), testSandboxSpec())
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
	if enforcedPod(pod) || slices.Contains(initNames(pod), enforceCheckName) || slices.Contains(pod.Spec.EphemeralContainers[0].Command, enforceAgentScript) {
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
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, cs, dyn := enforceRig(t, tc.cfg)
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

// The two scripts on a real /bin/sh, with the sentinel path pointed at a file the test controls: a denial is status
// 126 with "not permitted"; anything else is not one. Sensor loss stops the run: a denial that stops while the agent
// runs kills it and the container exits 99.
func TestKernelEnforce_ScriptsOnARealShell(t *testing.T) {
	dir := t.TempDir()
	sentinel := filepath.Join(dir, "sentinel")
	setSentinel := func(denied bool) {
		body := "#!/bin/sh\nexit 0\n"
		if denied {
			body = "#!/bin/sh\necho \"sh: x: Operation not permitted\" >&2\nexit 126\n"
		}
		tmp := sentinel + ".new"
		if err := os.WriteFile(tmp, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, sentinel); err != nil {
			t.Fatal(err)
		}
	}
	script := func(s string) string {
		s = strings.Replace(s, "s="+enforceSentinelDir+"/"+groundtruth.EnforceSentinelName, "s="+sentinel, 1)
		return strings.ReplaceAll(s, `-ge `+enforceAttachSecs+` ]`, `-ge 2 ]`)
	}
	run := func(s string, args ...string) (int, string) {
		cmd := exec.Command("/bin/sh", append([]string{"-c", script(s), "wardyn-enforce"}, args...)...)
		out, err := cmd.CombinedOutput()
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return ee.ExitCode(), string(out)
		}
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		return 0, string(out)
	}

	setSentinel(true)
	if code, out := run(enforceCheckScript); code != 0 {
		t.Errorf("check with a denial: exit %d (%s), want 0", code, out)
	}
	if code, out := run(enforceAgentScript, "sh", "-c", "exit 7"); code != 7 {
		t.Errorf("agent exit passes through: exit %d (%s), want 7", code, out)
	}
	setSentinel(false)
	if code, out := run(enforceCheckScript); code != 1 || !strings.Contains(out, "the run is refused") {
		t.Errorf("check without a denial: exit %d (%s), want 1 and a refusal", code, out)
	}
	if code, out := run(enforceAgentScript, "sh", "-c", "echo agent-ran"); code != 1 || strings.Contains(out, "agent-ran") {
		t.Errorf("agent without a denial: exit %d (%s), want 1 and the agent never run", code, out)
	}

	setSentinel(true)
	go func() {
		time.Sleep(1500 * time.Millisecond)
		setSentinel(false)
	}()
	start := time.Now()
	code, out := run(enforceAgentScript, "sleep", "60")
	if code != 99 || !strings.Contains(out, "stopped taking effect") {
		t.Errorf("loss mid-run: exit %d (%s), want 99", code, out)
	}
	if el := time.Since(start); el > 20*time.Second {
		t.Errorf("loss mid-run took %s to stop the agent", el)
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
