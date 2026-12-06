// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"bytes"
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// installUserNSProbeReactor answers every user-namespace probe pod's Get: the pod as stored, with hostUsers as the
// cluster kept it (dropped, when keep is false) and the probe container ended with exit and message.
func installUserNSProbeReactor(t *testing.T, cs *fake.Clientset, exit int32, keep bool, msg string) {
	t.Helper()
	installUserNSProbeReactorOn(t, cs, exit, keep, msg, "node-a")
}

// installUserNSProbeReactorOn answers every probe pod's read as a finished probe that ran on node ("" is a pod that
// reports no node).
func installUserNSProbeReactorOn(t *testing.T, cs *fake.Clientset, exit int32, keep bool, msg, node string) {
	t.Helper()
	cs.PrependReactor("get", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
		ga, ok := action.(clienttesting.GetAction)
		if !ok || !strings.HasPrefix(ga.GetName(), "wardyn-userns-probe-") {
			return false, nil, nil
		}
		obj, err := cs.Tracker().Get(podsGVR, action.GetNamespace(), ga.GetName())
		if err != nil {
			return true, nil, err
		}
		pod := obj.(*corev1.Pod).DeepCopy()
		pod.Spec.NodeName = node
		if !keep {
			pod.Spec.HostUsers = nil
		}
		pod.Status.ContainerStatuses = []corev1.ContainerStatus{{
			Name:  canaryContainerName,
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: exit, Message: msg}},
		}}
		return true, pod, nil
	})
}

func probePodCreates(cs *fake.Clientset) (n int) {
	for _, a := range cs.Actions() {
		if a.Matches("create", "pods") && strings.HasPrefix(a.(clienttesting.CreateAction).GetObject().(*corev1.Pod).Name, "wardyn-userns-probe-") {
			n++
		}
	}
	return n
}

// K-3 "offered only after a boot probe": the probe pod asks for hostUsers: false, mounts a disk, a memory and a
// downward-API volume (plus a generic ephemeral claim of the class under test), and is as restricted as the canary.
func TestUserNSProbePod(t *testing.T) {
	base := userNSProbePod("p", testNamespace, "proxy:img", nil, false)
	if base.Spec.HostUsers == nil || *base.Spec.HostUsers {
		t.Fatal("the probe pod does not ask for hostUsers: false")
	}
	if got := base.Spec.Containers[0].Args; len(got) != 2 || got[0] != "-userns-probe" || strings.Contains(got[1], "claim") {
		t.Fatalf("base args = %v", got)
	}
	if *base.Spec.Containers[0].SecurityContext.RunAsNonRoot != true || base.Spec.Containers[0].SecurityContext.AllowPrivilegeEscalation == nil {
		t.Fatalf("the probe container is not restricted: %+v", base.Spec.Containers[0].SecurityContext)
	}
	fast := "fast"
	for _, tc := range []struct {
		claim string
		want  *string
	}{{"fast", &fast}, {"", nil}} {
		pod := userNSProbePod("p", testNamespace, "proxy:img", &tc.claim, true)
		var found bool
		for _, v := range pod.Spec.Volumes {
			if v.Ephemeral == nil {
				continue
			}
			found = true
			got := v.Ephemeral.VolumeClaimTemplate.Spec.StorageClassName
			if (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
				t.Errorf("claim %q: storage class = %v, want %v", tc.claim, got, tc.want)
			}
		}
		if !found || !strings.Contains(pod.Spec.Containers[0].Args[1], "/probe/claim") {
			t.Errorf("claim %q: no ephemeral claim volume or no claim dir in the probe args", tc.claim)
		}
	}
}

func TestUserNSRead(t *testing.T) {
	off, on := boolPtr(false), boolPtr(true)
	term := func(code int32, msg string) []corev1.ContainerStatus {
		return []corev1.ContainerStatus{{Name: canaryContainerName, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: code, Message: msg}}}}
	}
	for _, tc := range []struct {
		name    string
		pod     corev1.Pod
		done    bool
		ok      bool
		whyPart string
	}{
		{"still running", corev1.Pod{}, false, false, ""},
		{"exit 0 with hostUsers kept", corev1.Pod{Spec: corev1.PodSpec{HostUsers: off}, Status: corev1.PodStatus{ContainerStatuses: term(0, "")}}, true, true, ""},
		{"exit 0 but the API server dropped hostUsers", corev1.Pod{Status: corev1.PodStatus{ContainerStatuses: term(0, "")}}, true, false, "dropped hostUsers"},
		{"exit 0 but hostUsers true", corev1.Pod{Spec: corev1.PodSpec{HostUsers: on}, Status: corev1.PodStatus{ContainerStatuses: term(0, "")}}, true, false, "dropped hostUsers"},
		{"probe failed", corev1.Pod{Spec: corev1.PodSpec{HostUsers: off}, Status: corev1.PodStatus{ContainerStatuses: term(1, "userns-probe: write in /probe/claim: read-only file system")}}, true, false, "read-only file system"},
		{"runtime cannot start it", corev1.Pod{Spec: corev1.PodSpec{HostUsers: off}, Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: canaryContainerName, State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CreateContainerError", Message: "user namespaces are not supported"}}}}}}, true, false, "CreateContainerError"},
		{"node refused the pod", corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodFailed, Reason: "UserNamespacesSupportDisabled", Message: "off"}}, true, false, "UserNamespacesSupportDisabled"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v, done := userNSRead(&tc.pod)
			if done != tc.done || v.ok != tc.ok || !strings.Contains(v.why, tc.whyPart) {
				t.Fatalf("got ok=%v done=%v why=%q", v.ok, done, v.why)
			}
		})
	}
}

func userNSDriver(t *testing.T, cfg Config, exit int32, keep bool, msg string) (*Driver, *fake.Clientset, error) {
	t.Helper()
	cs := fake.NewClientset()
	installCanaryReactor(t, cs, false)
	installUserNSProbeReactor(t, cs, exit, keep, msg)
	cfg.Namespaces, cfg.ProxyImage = []string{testNamespace}, "wardyn/wardyn-proxy:test"
	d, err := newWithClient(context.Background(), cs, testRestConfig(), cfg)
	return d, cs, err
}

// K-3: off by default, no probe pod is ever made; on and qualified, boot passes and records the namespace; on and
// failing (the probe exits 1, or the cluster drops the field), boot is refused with no driver and the reason.
func TestBootUserNS(t *testing.T) {
	d, cs, err := userNSDriver(t, Config{}, 1, true, "must not be read")
	if err != nil || probePodCreates(cs) != 0 {
		t.Fatalf("off: err=%v probes=%d", err, probePodCreates(cs))
	}
	if _, ok := d.userNS.get(userNSKey{ns: testNamespace}); ok {
		t.Fatal("off: a verdict was recorded")
	}
	d, cs, err = userNSDriver(t, Config{UserNamespaces: true}, 0, true, "")
	if err != nil {
		t.Fatalf("qualified: %v", err)
	}
	if v, ok := d.userNS.get(userNSKey{ns: testNamespace}); !ok || !v.ok || probePodCreates(cs) != 1 {
		t.Fatalf("qualified: verdict %+v ok=%v, probes=%d", v, ok, probePodCreates(cs))
	}
	if !d.userNS.authorised(testNamespace) {
		t.Fatal("qualified: the namespace is not authorised for user namespaces after a passing boot probe")
	}
	if left, _ := cs.CoreV1().Pods(testNamespace).List(context.Background(), metav1.ListOptions{}); len(left.Items) != 0 {
		t.Fatalf("%d pods outlived the probe", len(left.Items))
	}
	for name, tc := range map[string]struct {
		exit int32
		keep bool
		want string
	}{
		"probe fails":       {1, true, "id maps"},
		"hostUsers dropped": {0, false, "dropped hostUsers"},
	} {
		d, _, err := userNSDriver(t, Config{UserNamespaces: true}, tc.exit, tc.keep, "id maps")
		if err == nil || d != nil || !errors.Is(err, ErrUserNamespacesUnqualified) || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), testNamespace) {
			t.Errorf("%s: err=%v driver=%v", name, err, d)
		}
	}
	if _, _, err := userNSDriver(t, Config{UserNamespaces: true, SPIFFE: SPIFFEMount{CSIDriver: "csi.spiffe.io", ProxyServiceAccount: "p"}}, 0, true, ""); !errors.Is(err, errUserNSSPIFFE) {
		t.Errorf("with the SPIRE mount: err=%v, want errUserNSSPIFFE", err)
	}
}

func userNSRunDriver(t *testing.T, on bool) (*Driver, *fake.Clientset) {
	t.Helper()
	d, cs := newTestDriver(t, Config{})
	d.cfg.UserNamespaces = on // set after boot: the boot probe has its own test
	if on {
		d.userNS.set(userNSKey{ns: testNamespace}, userNSVerdict{ok: true, nodes: []string{"node-a"}})
		d.userNS.authorise(testNamespace)
	}
	installProxyIPReactor(t, cs, "10.244.0.12")
	installPodContainersReactor(t, cs, nil)
	return d, cs
}

func hostUsers(p *corev1.Pod) string {
	switch {
	case p.Spec.HostUsers == nil:
		return "unset"
	case *p.Spec.HostUsers:
		return "true"
	}
	return "false"
}

// K-3 acceptance, unit side: the agent pod (with its extra containers and a custom image) and the proxy pod carry
// hostUsers: false on a qualified CC1 run; the default leaves both unset; an unqualified namespace refuses the run
// before any object exists. The ephemeral exec container shares the pod's field, so it needs no copy.
func TestCreateSandbox_UserNamespaces(t *testing.T) {
	for _, tc := range []struct {
		name  string
		on    bool
		image string
		want  string
	}{
		{"default off", false, "", "unset"},
		{"agent image", true, "", "false"},
		{"custom image", true, "registry.example/custom/dev@sha256:" + strings.Repeat("c", 64), "false"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, cs := userNSRunDriver(t, tc.on)
			spec := testSandboxSpec()
			spec.Resources = runner.Resources{CPUMillis: 1000, MemoryMiB: 1024} // room for the two extras beside the agent
			spec.Containers = twoExtras()
			if tc.image != "" {
				spec.Image = tc.image
			}
			agent := createExtrasPod(t, d, cs, spec)
			proxy, err := cs.CoreV1().Pods(testNamespace).Get(context.Background(), proxyPodName(spec.RunID), metav1.GetOptions{})
			if err != nil {
				t.Fatalf("get proxy pod: %v", err)
			}
			if len(agent.Spec.Containers) != 3 || hostUsers(agent) != tc.want || hostUsers(proxy) != tc.want {
				t.Fatalf("containers=%d agent hostUsers=%s proxy hostUsers=%s, want %s", len(agent.Spec.Containers), hostUsers(agent), hostUsers(proxy), tc.want)
			}
			// A hostUsers: false pod is held to the node its probe qualified; a default pod is not held.
			for _, p := range []*corev1.Pod{agent, proxy} {
				if held := slices.Contains(requiredNodeNames(p), "node-a"); held != tc.on {
					t.Errorf("pod %s held to node-a = %v, want %v (affinity %+v)", p.Name, held, tc.on, p.Spec.Affinity)
				}
			}
		})
	}
	t.Run("not qualified at boot", func(t *testing.T) {
		d, cs := newTestDriver(t, Config{})
		d.cfg.UserNamespaces = true
		cs.ClearActions()
		_, err := d.CreateSandbox(context.Background(), testSandboxSpec())
		if !errors.Is(err, ErrUserNamespacesUnqualified) {
			t.Fatalf("err = %v", err)
		}
		for _, a := range cs.Actions() {
			if a.GetVerb() == "create" {
				t.Fatalf("created %s before refusing", a.GetResource().Resource)
			}
		}
	})
}

// K-3: a drive's storage class is probed once, lazily; a class that fails refuses the run and names the class.
func TestCreateSandbox_UserNamespacesDriveClass(t *testing.T) {
	d, cs := userNSRunDriver(t, true)
	installUserNSProbeReactor(t, cs, 0, true, "")
	spec := testSandboxSpec()
	spec.Drives = []types.DriveMount{*testDriveMount()}
	agent := createExtrasPod(t, d, cs, spec)
	if hostUsers(agent) != "false" || probePodCreates(cs) != 1 {
		t.Fatalf("qualified class: agent hostUsers=%s probes=%d", hostUsers(agent), probePodCreates(cs))
	}
	if _, err := d.CreateSandbox(context.Background(), runWithDrive(t)); err != nil || probePodCreates(cs) != 1 {
		t.Fatalf("second run: err=%v probes=%d (the verdict stands)", err, probePodCreates(cs))
	}

	d, cs = userNSRunDriver(t, true)
	installUserNSProbeReactor(t, cs, 1, true, "userns-probe: write in /probe/claim: invalid argument")
	cs.ClearActions()
	_, err := d.CreateSandbox(context.Background(), runWithDrive(t))
	if !errors.Is(err, ErrUserNamespacesUnqualified) || !strings.Contains(err.Error(), "fast-block") || !strings.Contains(err.Error(), "invalid argument") {
		t.Fatalf("failing class: err = %v", err)
	}
	if got := createdPVCs(t, cs); len(got) != 0 {
		t.Fatalf("a refused run made %d claims", len(got))
	}
}

func runWithDrive(t *testing.T) runner.SandboxSpec {
	t.Helper()
	spec := testSandboxSpec()
	spec.Drives = []types.DriveMount{*testDriveMount()}
	return spec
}

// A pre-provisioned claim with no storage class is a volume type no probe covers: refused, never guessed.
func TestDriveClaimClassStaticWithoutClass(t *testing.T) {
	d, cs := userNSRunDriver(t, true)
	claim := &corev1.PersistentVolumeClaim{ObjectMeta: metav1.ObjectMeta{Name: "static-nfs", Namespace: testNamespace}}
	if _, err := cs.CoreV1().PersistentVolumeClaims(testNamespace).Create(context.Background(), claim, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	_, err := d.driveClaimClass(context.Background(), testNamespace, &types.DriveMount{Backend: types.DriveBackendK8sPVCStatic, ObjectName: "static-nfs"})
	if !errors.Is(err, ErrUserNamespacesUnqualified) {
		t.Fatalf("err = %v", err)
	}
	class := "nfs-csi"
	claim.Name, claim.Spec.StorageClassName = "static-classed", &class
	if _, err := cs.CoreV1().PersistentVolumeClaims(testNamespace).Create(context.Background(), claim, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	if got, err := d.driveClaimClass(context.Background(), testNamespace, &types.DriveMount{Backend: types.DriveBackendK8sPVCStatic, ObjectName: "static-classed"}); err != nil || got != "nfs-csi" {
		t.Fatalf("got %q, %v", got, err)
	}
}

// CC2 and CC3 and a VM never take hostUsers: false, whatever the setting.
func TestUserNSForIsCC1Only(t *testing.T) {
	d, _ := userNSRunDriver(t, true)
	for _, class := range []types.ConfinementClass{types.CC2, types.CC3} {
		if plan, err := d.userNSFor(context.Background(), testNamespace, class, "", runner.SandboxSpec{}); plan.on || err != nil {
			t.Errorf("%s: plan=%+v err=%v", class, plan, err)
		}
	}
	if plan, err := d.userNSFor(context.Background(), testNamespace, types.CC1, "", runner.SandboxSpec{MachineKind: "linux_vm"}); plan.on || err != nil {
		t.Errorf("VM: plan=%+v err=%v", plan, err)
	}
}

// K-3: the agent-sandbox read-back holds the controller's pod to Wardyn's hostUsers: false. A pod that kept it
// matches; one whose field was dropped is refused, naming it. The template guard that refuses a template's own
// hostUsers is unchanged (agentsandbox_template_test.go).
func TestReadBackHoldsHostUsersFalse(t *testing.T) {
	want := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "wardyn-agent-x", Namespace: testNamespace},
		Spec: corev1.PodSpec{HostUsers: boolPtr(false), Containers: []corev1.Container{{Name: mainContainerName, Image: "img"}}}}
	owner := []metav1.OwnerReference{{APIVersion: agentSandboxAPIVersion, Kind: "Sandbox", Name: want.Name, UID: "u", Controller: boolPtr(true)}}
	got := want.DeepCopy()
	got.OwnerReferences = owner
	got.Spec.SchedulingGates = []corev1.PodSchedulingGate{{Name: agentSandboxGate}}
	if diff := readBackDiff(want, got, "u"); diff != "" {
		t.Fatalf("a pod that kept hostUsers differs at %q", diff)
	}
	got.Spec.HostUsers = nil
	if diff := readBackDiff(want, got, "u"); diff != "spec.hostUsers" {
		t.Fatalf("a pod that lost hostUsers differs at %q, want spec.hostUsers", diff)
	}
}

// K-3: the storage-class probe runs under the context a real drive pod has. For a managed claim that is the agent
// container's own security context and the pod's fsGroup (a fresh volume's root is not the agent's, so a probe without
// it would fail where the run succeeds); for a pre-provisioned share the pod gets no fsGroup, and the probe only lists.
func TestUserNSProbeMirrorsTheDrivePod(t *testing.T) {
	class := "fast-block"
	for _, tc := range []struct {
		name    string
		backend types.DriveBackend
		managed bool
	}{{"managed claim", types.DriveBackendK8sPVC, true}, {"pre-provisioned share", types.DriveBackendK8sPVCStatic, false}} {
		t.Run(tc.name, func(t *testing.T) {
			agent := &corev1.Pod{Spec: corev1.PodSpec{Containers: []corev1.Container{{Name: mainContainerName, SecurityContext: agentSecurityContext()}}}}
			drive := testDriveMount()
			drive.Backend = tc.backend
			applyDriveToPod(agent, drive, 0, "")
			probe := userNSProbePod("p", testNamespace, "proxy:img", &class, tc.managed)
			if !reflect.DeepEqual(probe.Spec.SecurityContext, agent.Spec.SecurityContext) {
				t.Errorf("pod security context: probe %+v, drive pod %+v", probe.Spec.SecurityContext, agent.Spec.SecurityContext)
			}
			if !reflect.DeepEqual(probe.Spec.Containers[0].SecurityContext, agent.Spec.Containers[0].SecurityContext) {
				t.Errorf("container security context: probe %+v, agent %+v", probe.Spec.Containers[0].SecurityContext, agent.Spec.Containers[0].SecurityContext)
			}
			if strings.Contains(probe.Spec.Containers[0].Args[1], "ro:/probe/claim") == tc.managed {
				t.Errorf("claim dir mode in %q: read-only must be %v", probe.Spec.Containers[0].Args[1], !tc.managed)
			}
		})
	}
}

// K-3: a failed storage-class verdict is retried after userNSRetryAfter; a passed one and a boot verdict stand.
func TestUserNSVerdictExpiry(t *testing.T) {
	var u userNSVerdicts
	old := time.Now().Add(-2 * userNSRetryAfter)
	failed := userNSVerdict{why: "no", at: old}
	keys := map[string]userNSKey{
		"drive class":   {ns: testNamespace, class: "c", claim: true, managed: true},
		"RuntimeClass":  {ns: testNamespace, rc: "gvisor"},
		"arch limit":    {ns: testNamespace, arches: "arm64"},
		"boot":          {ns: testNamespace},
		"fresh failure": {ns: testNamespace, rc: "fresh"},
	}
	u.v = map[userNSKey]userNSVerdict{}
	for name, k := range keys {
		v := failed
		if name == "fresh failure" {
			v.at = time.Now()
		}
		u.v[k] = v
	}
	for name, k := range keys {
		_, held := u.get(k)
		if want := name == "fresh failure"; held != want {
			t.Errorf("%s: an old failed verdict held=%v, want %v", name, held, want)
		}
	}
	u.set(keys["boot"], userNSVerdict{why: "cancelled", transient: true})
	if _, ok := u.get(keys["boot"]); ok {
		t.Error("a transient verdict was kept")
	}
	u.v[keys["drive class"]] = userNSVerdict{ok: true, at: old}
	if v, ok := u.get(keys["drive class"]); !ok || !v.ok {
		t.Error("a passed verdict expired")
	}
}

// K-3: concurrent cold dispatches of one storage class share one probe, and a dispatch cancelled mid-probe leaves no
// kept verdict, so the next run probes again instead of the class being refused for the retry window.
func TestClassVerdictSingleFlightAndCancel(t *testing.T) {
	d, cs := userNSRunDriver(t, true)
	installUserNSProbeReactor(t, cs, 0, true, "")
	key := userNSKey{ns: testNamespace, class: "fast-block", claim: true, managed: true}
	var wg sync.WaitGroup
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if v := d.verdictFor(context.Background(), key, nil); !v.ok {
				t.Errorf("verdict %+v", v)
			}
		}()
	}
	wg.Wait()
	if n := probePodCreates(cs); n != 1 {
		t.Errorf("probes = %d, want 1 shared", n)
	}

	cancelled, cancel := context.WithCancel(context.Background())
	armed := true
	cs.PrependReactor("get", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
		ga, ok := action.(clienttesting.GetAction)
		if !armed || !ok || !strings.HasPrefix(ga.GetName(), "wardyn-userns-probe-") {
			return false, nil, nil
		}
		armed = false
		cancel() // the dispatch is cancelled while the probe pod has no verdict yet
		obj, err := cs.Tracker().Get(podsGVR, action.GetNamespace(), ga.GetName())
		return true, obj, err
	})
	other := userNSKey{ns: testNamespace, class: "other", claim: true, managed: true}
	if v := d.verdictFor(cancelled, other, nil); v.ok {
		t.Errorf("a cancelled dispatch got %+v", v)
	}
	if _, ok := d.userNS.get(other); ok {
		t.Error("a cancelled dispatch's verdict was kept")
	}
	if v := d.verdictFor(context.Background(), other, nil); !v.ok {
		t.Errorf("the next run did not probe afresh: %+v", v)
	}
}

// requiredNodeNames is the node names the required node-affinity terms of p allow between them, read from matchFields
// metadata.name. A term that does not name them lets the pod escape, so any such term gives nil.
func requiredNodeNames(p *corev1.Pod) []string {
	if p.Spec.Affinity == nil || p.Spec.Affinity.NodeAffinity == nil || p.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		return nil
	}
	var out []string
	for _, term := range p.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms {
		var in []string
		for _, e := range term.MatchFields {
			if e.Key == "metadata.name" && e.Operator == corev1.NodeSelectorOpIn {
				in = e.Values
			}
		}
		if len(in) == 0 {
			return nil
		}
		for _, n := range in {
			if !slices.Contains(out, n) {
				out = append(out, n)
			}
		}
	}
	return out
}

// K-3 (qualification identity): a RuntimeClass or an architecture limit is its own probe, run under that
// RuntimeClass, and a drive's class probe runs on a node the base probe qualified; the operator's own affinity terms
// each gain the node requirement, so no OR branch escapes it.
func TestUserNSQualificationIdentityAndPlacement(t *testing.T) {
	d, cs := userNSRunDriver(t, true)
	installUserNSProbeReactor(t, cs, 0, true, "")
	spec := testSandboxSpec()
	plan, err := d.userNSFor(context.Background(), testNamespace, types.CC1, "", spec)
	if err != nil || !plan.on || !slices.Equal(plan.nodes, []string{"node-a"}) || probePodCreates(cs) != 0 {
		t.Fatalf("default identity: plan=%+v err=%v probes=%d (the boot verdict answers it)", plan, err, probePodCreates(cs))
	}
	plan, err = d.userNSFor(context.Background(), testNamespace, types.CC1, "gvisor-like", spec)
	if err != nil || !plan.on || probePodCreates(cs) != 1 {
		t.Fatalf("RuntimeClass identity: plan=%+v err=%v probes=%d, want one probe of its own", plan, err, probePodCreates(cs))
	}
	var probed *corev1.Pod
	for _, a := range cs.Actions() {
		if c, ok := a.(clienttesting.CreateAction); ok && a.GetResource().Resource == "pods" {
			if p, ok := c.GetObject().(*corev1.Pod); ok && strings.HasPrefix(p.Name, "wardyn-userns-probe-") {
				probed = p
			}
		}
	}
	if probed == nil || probed.Spec.RuntimeClassName == nil || *probed.Spec.RuntimeClassName != "gvisor-like" {
		t.Fatalf("the probe did not run under the run's RuntimeClass: %+v", probed)
	}
	if _, err := d.userNSFor(context.Background(), testNamespace, types.CC1, "gvisor-like", spec); err != nil || probePodCreates(cs) != 1 {
		t.Fatalf("the RuntimeClass verdict stands: err=%v probes=%d", err, probePodCreates(cs))
	}
	spec.ImageArches = []string{"arm64"}
	if _, err := d.userNSFor(context.Background(), testNamespace, types.CC1, "", spec); err != nil || probePodCreates(cs) != 2 {
		t.Fatalf("an arch-limited image is its own identity: err=%v probes=%d", err, probePodCreates(cs))
	}

	pod := &corev1.Pod{Spec: corev1.PodSpec{Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{
		{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "pool", Operator: corev1.NodeSelectorOpIn, Values: []string{"a"}}}},
		{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "pool", Operator: corev1.NodeSelectorOpIn, Values: []string{"b"}}}},
	}}}}}}
	requireNodes(pod, []string{"node-a"})
	if got := requiredNodeNames(pod); !slices.Equal(got, []string{"node-a"}) {
		t.Errorf("every term must carry the node requirement, got %v", got)
	}

	// The kubernetes.io/hostname label may differ from the node's name, so the pin is on the name (matchFields
	// metadata.name) and never on the label: a node named node-a labelled host-a is held, a node labelled node-a is not.
	labelled := &corev1.Pod{Spec: corev1.PodSpec{Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{
		{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: corev1.LabelHostname, Operator: corev1.NodeSelectorOpIn, Values: []string{"host-a"}}}},
		{}, // an empty term matches no node, and must stay empty
	}}}}}}
	requireNodes(labelled, []string{"node-a"})
	terms := labelled.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	if len(terms[0].MatchFields) != 1 || terms[0].MatchFields[0].Key != "metadata.name" || !slices.Equal(terms[0].MatchFields[0].Values, []string{"node-a"}) {
		t.Errorf("the term is not pinned on metadata.name: %+v", terms[0])
	}
	if len(terms[0].MatchExpressions) != 1 || !slices.Equal(terms[0].MatchExpressions[0].Values, []string{"host-a"}) {
		t.Errorf("the placement's own hostname requirement was changed: %+v", terms[0].MatchExpressions)
	}
	if len(terms[1].MatchFields) != 0 || len(terms[1].MatchExpressions) != 0 {
		t.Errorf("an empty term was widened: %+v", terms[1])
	}
}

// K-3 (a moved run): the agent pod an import builds takes the same hardening a create does, from the plan the import's
// checks settled, so a moved CC1 run is no weaker than a new one. Off, it is unchanged.
func TestImportedAgentPodHardening(t *testing.T) {
	for _, tc := range []struct {
		name string
		plan userNSPlan
		on   bool
	}{{"hardened", userNSPlan{on: true, nodes: []string{"node-a"}}, true}, {"default", userNSPlan{}, false}} {
		t.Run(tc.name, func(t *testing.T) {
			d, _ := newTestDriver(t, Config{ReadOnlyRoot: tc.on, ReadOnlyRootTestImages: map[string][]string{verifiedTag: {"/tmp", "/var/tmp", "/home/agent"}}})
			spec := testSandboxSpec()
			spec.Image = verifiedTag
			svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: "wardyn-run", UID: "svc-uid"}, Spec: corev1.ServiceSpec{ClusterIP: "10.96.0.9"}}
			pod, err := (&keepDriver{Driver: d}).importedAgentPod(spec, importPlan{ns: testNamespace, userNS: tc.plan}, svc)
			if err != nil {
				t.Fatalf("importedAgentPod: %v", err)
			}
			if got, want := hostUsers(pod) == "false", tc.on; got != want {
				t.Errorf("hostUsers false = %v, want %v", got, want)
			}
			if got := slices.Contains(requiredNodeNames(pod), "node-a"); got != tc.on {
				t.Errorf("held to the qualified node = %v, want %v", got, tc.on)
			}
			sc := pod.Spec.Containers[0].SecurityContext
			if ro := sc.ReadOnlyRootFilesystem != nil && *sc.ReadOnlyRootFilesystem; ro != tc.on {
				t.Errorf("read-only root = %v, want %v", ro, tc.on)
			}
			var paths []string
			for _, m := range pod.Spec.Containers[0].VolumeMounts {
				paths = append(paths, m.MountPath)
			}
			if slices.Contains(paths, "/home/agent") != tc.on {
				t.Errorf("writable /home/agent mount present = %v, want %v (mounts %v)", !tc.on, tc.on, paths)
			}
		})
	}
}

func probeCreatedPods(cs *fake.Clientset) (out []*corev1.Pod) {
	for _, a := range cs.Actions() {
		if c, ok := a.(clienttesting.CreateAction); ok && a.GetResource().Resource == "pods" {
			if p, ok := c.GetObject().(*corev1.Pod); ok && strings.HasPrefix(p.Name, "wardyn-userns-probe-") {
				out = append(out, p)
			}
		}
	}
	return out
}

// K-3 predicate values for the node pin. A pass whose probe reports no node qualifies nothing; a drive's class probe
// is created held to the base probe's node; two drives, or a class, that qualified different nodes leave the run no
// common node and refuse it; a proxy with no qualified boot node is refused; an ok verdict with no node is refused.
func TestUserNSNodePinPredicates(t *testing.T) {
	drive := func() runner.SandboxSpec {
		spec := testSandboxSpec()
		spec.Drives = []types.DriveMount{*testDriveMount()}
		return spec
	}
	t.Run("a pass with no node is a failed verdict", func(t *testing.T) {
		d, cs := userNSRunDriver(t, true)
		installUserNSProbeReactorOn(t, cs, 0, true, "", "")
		v := d.verdictFor(context.Background(), userNSKey{ns: testNamespace, arches: "arm64"}, nil)
		if v.ok || len(v.nodes) != 0 || !strings.Contains(v.why, "no node") {
			t.Errorf("verdict %+v", v)
		}
	})
	t.Run("the drive probe is held to the base probe's node", func(t *testing.T) {
		d, cs := userNSRunDriver(t, true)
		installUserNSProbeReactor(t, cs, 0, true, "")
		plan, err := d.userNSFor(context.Background(), testNamespace, types.CC1, "", drive())
		if err != nil || !plan.on || !slices.Equal(plan.nodes, []string{"node-a"}) {
			t.Fatalf("plan=%+v err=%v", plan, err)
		}
		probes := probeCreatedPods(cs)
		if len(probes) != 1 || !slices.Equal(requiredNodeNames(probes[0]), []string{"node-a"}) {
			t.Fatalf("the class probe was not held to node-a: %d probes, %+v", len(probes), probes)
		}
	})
	t.Run("no node common to the run's probes refuses it", func(t *testing.T) {
		d, cs := userNSRunDriver(t, true)
		installUserNSProbeReactorOn(t, cs, 0, true, "", "node-b") // the class probe lands elsewhere than the base node-a
		_, err := d.userNSFor(context.Background(), testNamespace, types.CC1, "", drive())
		if !errors.Is(err, ErrUserNamespacesUnqualified) || !strings.Contains(err.Error(), "no node qualified") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("a verdict with no node is refused", func(t *testing.T) {
		d, _ := userNSRunDriver(t, true)
		d.userNS.set(userNSKey{ns: testNamespace}, userNSVerdict{ok: true})
		if _, err := d.userNSFor(context.Background(), testNamespace, types.CC1, "", testSandboxSpec()); !errors.Is(err, ErrUserNamespacesUnqualified) {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("a proxy with no qualified boot node is refused", func(t *testing.T) {
		d, _ := userNSRunDriver(t, true)
		for name, v := range map[string]*userNSVerdict{"absent": nil, "failed": {why: "no"}, "ok without a node": {ok: true}} {
			d.userNS = userNSVerdicts{}
			if v != nil {
				d.userNS.set(userNSKey{ns: testNamespace}, *v)
			}
			if _, err := d.proxyNodes(testNamespace); !errors.Is(err, ErrUserNamespacesUnqualified) {
				t.Errorf("%s: err = %v", name, err)
			}
		}
		d.userNS.set(userNSKey{ns: testNamespace}, userNSVerdict{ok: true, nodes: []string{"node-a"}})
		if got, err := d.proxyNodes(testNamespace); err != nil || !slices.Equal(got, []string{"node-a"}) {
			t.Errorf("qualified: %v, %v", got, err)
		}
	})
}

// K-3: with node read access a pass whose node is gone or cordoned is dropped and probed again, and a drive-class
// verdict taken against the old base node is probed again against the new one; without it a pass stands.
func TestUserNSVerdictFollowsLiveNodes(t *testing.T) {
	node := func(name string, ready bool) *corev1.Node {
		st := corev1.ConditionFalse
		if ready {
			st = corev1.ConditionTrue
		}
		return &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}, Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: st}}}}
	}
	for _, tc := range []struct {
		name       string
		readNodes  bool
		wantNodes  []string
		wantProbes int
	}{{"node read: drained node is re-probed", true, []string{"node-b"}, 1}, {"no node read: the pass stands", false, []string{"node-a"}, 0}} {
		t.Run(tc.name, func(t *testing.T) {
			d, cs := userNSRunDriver(t, true)
			d.cfg.ReadNodes = tc.readNodes
			installUserNSProbeReactorOn(t, cs, 0, true, "", "node-b")
			for _, n := range []*corev1.Node{node("node-a", false), node("node-b", true)} {
				if _, err := cs.CoreV1().Nodes().Create(context.Background(), n, metav1.CreateOptions{}); err != nil {
					t.Fatal(err)
				}
			}
			v := d.liveVerdict(context.Background(), userNSKey{ns: testNamespace}, nil)
			if !v.ok || !slices.Equal(v.nodes, tc.wantNodes) || probePodCreates(cs) != tc.wantProbes {
				t.Errorf("verdict %+v probes=%d, want nodes %v probes %d", v, probePodCreates(cs), tc.wantNodes, tc.wantProbes)
			}
		})
	}
	d, cs := userNSRunDriver(t, true)
	installUserNSProbeReactorOn(t, cs, 0, true, "", "node-b")
	class := userNSKey{ns: testNamespace, class: "c", claim: true, managed: true}
	d.userNS.set(class, userNSVerdict{ok: true, nodes: []string{"node-a"}, pin: []string{"node-a"}})
	if v := d.verdictFor(context.Background(), class, []string{"node-a"}); !v.ok || probePodCreates(cs) != 0 {
		t.Fatalf("the same base node must keep the class verdict: %+v probes=%d", v, probePodCreates(cs))
	}
	if v := d.verdictFor(context.Background(), class, []string{"node-b"}); !v.ok || !slices.Equal(v.nodes, []string{"node-b"}) || probePodCreates(cs) != 1 {
		t.Fatalf("a new base node must re-probe the class: %+v probes=%d", v, probePodCreates(cs))
	}
}

// K-3: only an admission refusal of the probe pod is a verdict on the cluster. A timeout, a throttle or a dropped
// connection is not kept, so the class is not refused for the retry window.
func TestUserNSProbeCreateErrors(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		kept bool
	}{
		{"forbidden by admission", apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, "p", errors.New("PodSecurity: baseline")), true},
		{"invalid", apierrors.NewInvalid(schema.GroupKind{Kind: "Pod"}, "p", nil), true},
		{"throttled", apierrors.NewTooManyRequests("slow down", 1), false},
		{"dropped connection", errors.New("connection reset by peer"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, cs := userNSRunDriver(t, true)
			cs.PrependReactor("create", "pods", func(clienttesting.Action) (bool, runtime.Object, error) { return true, nil, tc.err })
			key := userNSKey{ns: testNamespace, class: "c", claim: true, managed: true}
			v := d.verdictFor(context.Background(), key, nil)
			_, held := d.userNS.get(key)
			if v.ok || held != tc.kept {
				t.Errorf("verdict %+v held=%v, want kept=%v", v, held, tc.kept)
			}
		})
	}
}

// K-3: the move helper inherits the run's placement, node pin included, so the claims it binds first are where the
// pinned agent pod runs.
func TestHelperRunPodIsPinned(t *testing.T) {
	d, _ := newTestDriver(t, Config{})
	k := &keepDriver{Driver: d}
	for _, tc := range []struct {
		name  string
		nodes []string
		want  []string
	}{{"pinned", []string{"node-a"}, []string{"node-a"}}, {"default", nil, nil}} {
		run, err := k.helperRunPod(testSandboxSpec(), importPlan{ns: testNamespace, userNS: userNSPlan{on: tc.nodes != nil, nodes: tc.nodes}})
		if err != nil {
			t.Fatal(err)
		}
		helper := &corev1.Pod{}
		inheritRunPlacement(helper, run)
		if got := requiredNodeNames(helper); !slices.Equal(got, tc.want) {
			t.Errorf("%s: the helper's nodes = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// K-3: more than one node is one single-valued term per node, which the API accepts, each ANDed into every term of the
// placement.
func TestRequireNodesOneTermPerNode(t *testing.T) {
	pod := &corev1.Pod{Spec: corev1.PodSpec{Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{
		{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "pool", Operator: corev1.NodeSelectorOpIn, Values: []string{"a"}}}},
	}}}}}}
	requireNodes(pod, []string{"node-a", "node-b"})
	terms := pod.Spec.Affinity.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	if len(terms) != 2 {
		t.Fatalf("terms = %d, want one per node", len(terms))
	}
	for i, want := range []string{"node-a", "node-b"} {
		if len(terms[i].MatchFields) != 1 || len(terms[i].MatchFields[0].Values) != 1 || terms[i].MatchFields[0].Values[0] != want || len(terms[i].MatchExpressions) != 1 {
			t.Errorf("term %d = %+v", i, terms[i])
		}
	}
}

// bootNodeLostRig is the rig the recovery cases share: a qualified boot verdict on node-a, node reads on, node-a gone
// (not ready) and node-b ready. probeFails makes every probe pod's create fail with a transient error while true.
func bootNodeLostRig(t *testing.T, d *Driver, cs *fake.Clientset) (probeFails *bool) {
	t.Helper()
	d.cfg.ReadNodes = true
	for name, ready := range map[string]bool{"node-a": false, "node-b": true} {
		st := corev1.ConditionFalse
		if ready {
			st = corev1.ConditionTrue
		}
		n := &corev1.Node{ObjectMeta: metav1.ObjectMeta{Name: name}, Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{{Type: corev1.NodeReady, Status: st}}}}
		if _, err := cs.CoreV1().Nodes().Create(context.Background(), n, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	d.userNS.set(userNSKey{ns: testNamespace}, userNSVerdict{ok: true, nodes: []string{"node-a"}})
	d.userNS.authorise(testNamespace)
	fails := true
	cs.PrependReactor("create", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if p, ok := a.(clienttesting.CreateAction).GetObject().(*corev1.Pod); ok && fails && strings.HasPrefix(p.Name, "wardyn-userns-probe-") {
			return true, nil, errors.New("connection reset by peer")
		}
		return false, nil, nil
	})
	return &fails
}

func agentPodExists(cs *fake.Clientset, spec runner.SandboxSpec) bool {
	_, err := cs.CoreV1().Pods(testNamespace).Get(context.Background(), agentPodName(spec.RunID), metav1.GetOptions{})
	return err == nil
}

// K-3: a namespace that passed its boot probe is never stranded by its latest probe. Through CreateSandbox, each
// (boot authorised, latest verdict) pair is one action:
//
//	authorised  absent/expired        probe again; a pass runs, a refusal or a transient failure refuses this run
//	authorised  pass, node live       use it, no probe
//	authorised  pass, node lost       drop it, probe again (with node reads)
//	authorised  transient             nothing kept: the next run probes again
//	authorised  refused, fresh        refuse without a probe, until it is 10 minutes old
//	authorised  refused, expired      probe again
//	not authorised, any               refuse, nothing created
func TestCreateSandbox_UserNamespacesRecoverFromALostBootNode(t *testing.T) {
	boot := userNSKey{ns: testNamespace}
	t.Run("node lost, transient replacement failure, then a later create re-probes and runs", func(t *testing.T) {
		d, cs := userNSRunDriver(t, true)
		fails := bootNodeLostRig(t, d, cs)
		installAgentRunningReactor(t, cs)
		installUserNSProbeReactorOn(t, cs, 0, true, "", "node-b")
		spec := testSandboxSpec()
		if _, err := d.CreateSandbox(context.Background(), spec); !errors.Is(err, ErrUserNamespacesUnqualified) || agentPodExists(cs, spec) {
			t.Fatalf("first create: err=%v agent exists=%v, want the refusal and nothing created", err, agentPodExists(cs, spec))
		}
		if _, held := d.userNS.get(boot); held {
			t.Fatal("a transient failure was kept")
		}
		*fails = false
		spec.RunID = uuid.New()
		if _, err := d.CreateSandbox(context.Background(), spec); err != nil {
			t.Fatalf("the create after the failure: %v", err)
		}
		agent, err := cs.CoreV1().Pods(testNamespace).Get(context.Background(), agentPodName(spec.RunID), metav1.GetOptions{})
		if err != nil || hostUsers(agent) != "false" || !slices.Equal(requiredNodeNames(agent), []string{"node-b"}) {
			t.Fatalf("agent pod (err %v) hostUsers=%s nodes=%v, want false on node-b", err, hostUsers(agent), requiredNodeNames(agent))
		}
	})
	t.Run("a fresh success needs no probe", func(t *testing.T) {
		d, cs := userNSRunDriver(t, true)
		installAgentRunningReactor(t, cs)
		installUserNSProbeReactor(t, cs, 0, true, "")
		if _, err := d.CreateSandbox(context.Background(), testSandboxSpec()); err != nil || probePodCreates(cs) != 0 {
			t.Fatalf("err=%v probes=%d", err, probePodCreates(cs))
		}
	})
	t.Run("a refusal stands while fresh and is retried once it is dated", func(t *testing.T) {
		d, cs := userNSRunDriver(t, true)
		*bootNodeLostRig(t, d, cs) = false
		installAgentRunningReactor(t, cs)
		installUserNSProbeReactorOn(t, cs, 1, true, "the node cannot", "node-b") // the replacement probe is refused
		spec := testSandboxSpec()
		if _, err := d.CreateSandbox(context.Background(), spec); !errors.Is(err, ErrUserNamespacesUnqualified) {
			t.Fatalf("refused probe: err=%v", err)
		}
		probes := probePodCreates(cs)
		spec.RunID = uuid.New()
		if _, err := d.CreateSandbox(context.Background(), spec); !errors.Is(err, ErrUserNamespacesUnqualified) || probePodCreates(cs) != probes {
			t.Fatalf("fresh refusal: err=%v probes %d -> %d, want refused with no new probe", err, probes, probePodCreates(cs))
		}
		// The window passes, and the cluster now qualifies: the next create probes again and runs.
		d.userNS.mu.Lock()
		v := d.userNS.v[boot]
		v.at = time.Now().Add(-2 * userNSRetryAfter)
		d.userNS.v[boot] = v
		d.userNS.mu.Unlock()
		installUserNSProbeReactorOn(t, cs, 0, true, "", "node-b")
		spec.RunID = uuid.New()
		if _, err := d.CreateSandbox(context.Background(), spec); err != nil || probePodCreates(cs) != probes+1 {
			t.Fatalf("expired refusal: err=%v probes %d -> %d, want one new probe and a run", err, probes, probePodCreates(cs))
		}
	})
	t.Run("not authorised at boot refuses with nothing created", func(t *testing.T) {
		d, cs := userNSRunDriver(t, true)
		d.userNS = userNSVerdicts{}
		installUserNSProbeReactor(t, cs, 0, true, "")
		spec := testSandboxSpec()
		if _, err := d.CreateSandbox(context.Background(), spec); !errors.Is(err, ErrUserNamespacesUnqualified) || probePodCreates(cs) != 0 || agentPodExists(cs, spec) {
			t.Fatalf("err=%v probes=%d", err, probePodCreates(cs))
		}
	})
}

// K-3: the same recovery through a move import.
func TestMoveImport_UserNamespacesRecoverFromALostBootNode(t *testing.T) {
	k, cs, _, _ := importRig(t)
	k.cfg.UserNamespaces = true
	fails := bootNodeLostRig(t, k.Driver, cs)
	installUserNSProbeReactorOn(t, cs, 0, true, "", "node-b")
	spec := importSpec()
	_, set := workStream(t)
	if _, _, err := k.ImportSandbox(context.Background(), spec, set, 1<<20, &bytes.Buffer{}); !errors.Is(err, ErrUserNamespacesUnqualified) {
		t.Fatalf("first import: err = %v, want the refusal", err)
	}
	*fails = false
	stream, set := workStream(t)
	if _, _, err := k.ImportSandbox(context.Background(), spec, set, 1<<20, stream); err != nil {
		t.Fatalf("the import after the failure: %v", err)
	}
}

// K-3: and through a proxy revive: the replacement proxy follows its agent's hostUsers: false, is refused while the
// boot node cannot be re-qualified, and is pinned to the new node once it can.
func TestReplaceProxy_UserNamespacesRecoverFromALostBootNode(t *testing.T) {
	k, cs, dyn, ref := keptRun(t)
	obj, err := dyn.Tracker().Get(sandboxesGVR, testNamespace, ref)
	if err != nil {
		t.Fatal(err)
	}
	sb := obj.(*unstructured.Unstructured).DeepCopy()
	if err := unstructured.SetNestedField(sb.Object, false, "spec", "podTemplate", "spec", "hostUsers"); err != nil {
		t.Fatal(err)
	}
	if err := dyn.Tracker().Update(sandboxesGVR, sb, testNamespace); err != nil {
		t.Fatal(err)
	}
	k.cfg.UserNamespaces = true
	fails := bootNodeLostRig(t, k.Driver, cs)
	installUserNSProbeReactorOn(t, cs, 0, true, "", "node-b")
	if _, err := k.ReplaceProxyHashedAt(context.Background(), ref, replaceCfg, 0); !errors.Is(err, ErrUserNamespacesUnqualified) {
		t.Fatalf("first replace: err = %v, want the refusal", err)
	}
	*fails = false
	if _, err := k.ReplaceProxyHashedAt(context.Background(), ref, replaceCfg, 0); err != nil {
		t.Fatalf("the replace after the failure: %v", err)
	}
	proxy := storedProxyPod(t, cs)
	if hostUsers(proxy) != "false" || !slices.Equal(requiredNodeNames(proxy), []string{"node-b"}) {
		t.Fatalf("replacement proxy hostUsers=%s nodes=%v, want false on node-b", hostUsers(proxy), requiredNodeNames(proxy))
	}
}

// lastProbePod is the newest user-namespace probe pod the driver created.
func lastProbePod(cs *fake.Clientset) (probed *corev1.Pod) {
	for _, a := range cs.Actions() {
		if c, ok := a.(clienttesting.CreateAction); ok && a.GetResource().Resource == "pods" {
			if p, ok := c.GetObject().(*corev1.Pod); ok && strings.HasPrefix(p.Name, "wardyn-userns-probe-") {
				probed = p
			}
		}
	}
	return probed
}

// With both opt-ins on, the agent pod is required onto the qualified architecture whatever the image runs on, so the
// probe is keyed and placed there too: an image of several architectures, or an unknown one, shares the one amd64
// probe, and a probe never qualifies a node the pod cannot be placed on.
func TestUserNSForKernelEnforceProbesTheQualifiedArch(t *testing.T) {
	d, cs := userNSRunDriver(t, true)
	installUserNSProbeReactor(t, cs, 0, true, "")
	spec := testSandboxSpec()
	spec.KernelEnforce = true
	spec.ImageArches = []string{"arm64", "amd64"}
	if _, err := d.userNSFor(context.Background(), testNamespace, types.CC1, "", spec); err != nil || probePodCreates(cs) != 1 {
		t.Fatalf("multi-arch image under kernel.enforce: err=%v probes=%d, want one probe", err, probePodCreates(cs))
	}
	if p := lastProbePod(cs); p == nil || p.Spec.NodeSelector[corev1.LabelArchStable] != "amd64" {
		t.Fatalf("the probe was not pinned to the qualified architecture: %+v", p)
	}
	for _, arches := range [][]string{nil, {"amd64"}, {"arm64", "amd64"}} {
		spec.ImageArches = arches
		if _, err := d.userNSFor(context.Background(), testNamespace, types.CC1, "", spec); err != nil || probePodCreates(cs) != 1 {
			t.Fatalf("image arches %v under kernel.enforce: err=%v probes=%d, want the one amd64 verdict to stand", arches, err, probePodCreates(cs))
		}
	}
	// Without kernel.enforce the image's own architectures still decide.
	spec.KernelEnforce, spec.ImageArches = false, []string{"arm64", "amd64"}
	if _, err := d.userNSFor(context.Background(), testNamespace, types.CC1, "", spec); err != nil || probePodCreates(cs) != 2 {
		t.Fatalf("no kernel.enforce: err=%v probes=%d, want the image's architectures to be their own probe", err, probePodCreates(cs))
	}
}

// A probe pod stuck in ContainerCreating while the kubelet retries FailedCreatePodSandBox reports the cluster's latest
// message for that pod, matched by name and UID, when the probe times out. The message is shown as reported: quoted,
// with control characters replaced and cut at probeSandboxFailureMax.
func TestProbeUserNSNamesAFailedSandbox(t *testing.T) {
	old := userNSProbeTimeout
	userNSProbeTimeout = 400 * time.Millisecond
	defer func() { userNSProbeTimeout = old }()
	const podUID = "probe-uid-1"
	at := metav1.Now()
	earlier := metav1.NewTime(at.Add(-time.Minute))
	long := strings.Repeat("x", 3*probeSandboxFailureMax)
	cases := []struct {
		name   string
		events func(pod string) []corev1.Event
		want   string // substring of the verdict reason
		not    string // substring it must not carry
	}{
		{"the latest event", func(pod string) []corev1.Event {
			return []corev1.Event{
				sandboxEvent(pod, podUID, "old failure", earlier),
				sandboxEvent(pod, podUID, `error mounting "sysfs" to rootfs at "/sys": operation not permitted`, at),
			}
		}, `the cluster reported FailedCreatePodSandBox: "error mounting \"sysfs\" to rootfs at \"/sys\": operation not permitted"`, "old failure"},
		{"an event for another UID", func(pod string) []corev1.Event {
			return []corev1.Event{sandboxEvent(pod, "some-other-uid", "same name, other pod", at)}
		}, "gave no verdict within", "same name, other pod"},
		{"an event for another pod", func(string) []corev1.Event {
			return []corev1.Event{sandboxEvent("other-pod", podUID, "not ours", at)}
		}, "gave no verdict within", "not ours"},
		{"no events", func(string) []corev1.Event { return nil }, "gave no verdict within", "FailedCreatePodSandBox"},
		{"control characters are replaced", func(pod string) []corev1.Event {
			return []corev1.Event{sandboxEvent(pod, podUID, "bad\x1b[31m\nred\r\x00end", at)}
		}, `"bad [31m red end"`, "\x1b"},
		{"a long message is cut", func(pod string) []corev1.Event {
			return []corev1.Event{sandboxEvent(pod, podUID, long, at)}
		}, strings.Repeat("x", probeSandboxFailureMax) + `..."`, strings.Repeat("x", probeSandboxFailureMax+1)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d, cs := userNSRunDriver(t, true)
			cs.PrependReactor("create", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
				if p, ok := action.(clienttesting.CreateAction).GetObject().(*corev1.Pod); ok && strings.HasPrefix(p.Name, "wardyn-userns-probe-") {
					p.UID = podUID // the API server assigns one; the fake does not
				}
				return false, nil, nil
			})
			cs.PrependReactor("list", "events", func(action clienttesting.Action) (bool, runtime.Object, error) {
				name, _ := action.(clienttesting.ListAction).GetListRestrictions().Fields.RequiresExactMatch("involvedObject.name")
				return true, &corev1.EventList{Items: tc.events(name)}, nil
			})
			v := d.probeUserNS(context.Background(), userNSKey{ns: testNamespace}, nil, nil)
			if v.ok || v.transient || !strings.Contains(v.why, tc.want) || strings.Contains(v.why, tc.not) {
				t.Fatalf("verdict %+v: want a failed, kept verdict naming %q and not %q", v, tc.want, tc.not)
			}
		})
	}
}

func sandboxEvent(pod, uid, msg string, at metav1.Time) corev1.Event {
	return corev1.Event{
		InvolvedObject: corev1.ObjectReference{Kind: "Pod", Name: pod, UID: k8stypes.UID(uid)},
		Reason:         "FailedCreatePodSandBox", Message: msg, LastTimestamp: at,
	}
}
