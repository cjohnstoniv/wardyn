// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package conformance_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/k8s"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/test/conformance"
)

// uidMapIsolatedScript exits 0 only when the shell's uid map does not map root to the host's root: inside a user
// namespace id 0 maps to a high host id ("0 <high> <count>"), in the host's own it is "0 0 4294967295".
const uidMapIsolatedScript = `read inside outside count < /proc/self/uid_map; [ "$inside" = 0 ] && [ "$outside" != 0 ]`

// TestConformanceK8sUserNamespaces is K-3's real admission and workload test for hostUsers: false. With
// UserNamespaces on, k8s.New runs its boot probe on this cluster:
//
//   - a cluster that qualifies (Kubernetes with the feature gate, containerd 2.0+, Linux 6.3+) gets the full matrix:
//     the agent, the proxy, extra containers, a custom image and a PVC-backed run each create, and the agent's own
//     uid map is a user namespace's;
//   - a cluster that does not must refuse to boot with ErrUserNamespacesUnqualified, and the same cluster must boot
//     and run without the setting, with no pod carrying hostUsers.
//
// WARDYN_TEST_K8S_USERNS=require turns the second outcome into a failure, for a cluster built to qualify.
func TestConformanceK8sUserNamespaces(t *testing.T) {
	if os.Getenv("WARDYN_TEST_K8S") != "1" {
		t.Skip("WARDYN_TEST_K8S=1 not set")
	}
	cs, ns := conformanceClientset(t)
	cfg := k8s.Config{Namespaces: []string{ns}, ProxyImage: os.Getenv("WARDYN_PROXY_IMAGE")}
	on := cfg
	on.UserNamespaces = true
	sub, err := k8s.New(k8sSuiteConfig(on))
	if err != nil {
		if !errors.Is(err, k8s.ErrUserNamespacesUnqualified) {
			t.Fatalf("k8s.New with user namespaces: %v, want a boot or the typed refusal", err)
		}
		if os.Getenv("WARDYN_TEST_K8S_USERNS") == "require" {
			logUserNSProbeEvidence(t, cs, ns)
			t.Fatalf("this cluster was expected to qualify user namespaces: %v", err)
		}
		logUserNSProbeEvidence(t, cs, ns)
		t.Logf("this cluster does not qualify user namespaces, and boot refused as it must: %v", err)
		userNSOffStaysOff(t, cs, ns, cfg)
		return
	}

	image := os.Getenv("WARDYN_TEST_K8S_AGENT_IMAGE")
	custom := cmpOr(os.Getenv("WARDYN_TEST_K8S_INPUTS_IMAGE"), image)
	suffix := uuid.NewString()[:8]
	claim := "wardyn-conformance-userns-" + suffix
	t.Cleanup(func() {
		_ = cs.CoreV1().PersistentVolumeClaims(ns).Delete(context.Background(), claim, metav1.DeleteOptions{})
	})
	extra := []runner.ExtraContainer{{Name: "side", Image: image, Command: []string{"sleep", "3600"}, CPUMillis: 100, MemoryMiB: 64}}
	drive := types.DriveMount{DriveID: uuid.New(), Backend: types.DriveBackendK8sPVC, ObjectName: claim, DriveName: "userns", HomeName: "conf-" + suffix,
		Target: runner.DriveTarget, SizeMiB: 64}
	for _, tc := range []struct {
		name   string
		image  string
		extras []runner.ExtraContainer
		drives []types.DriveMount
	}{
		{"agent and proxy", image, nil, nil},
		{"extra containers", image, extra, nil},
		{"custom image", custom, nil, nil},
		{"PVC-backed run", image, nil, []types.DriveMount{drive}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
			defer cancel()
			spec := runner.SandboxSpec{RunID: uuid.New(), Image: tc.image, ConfinementClass: types.CC1, Containers: tc.extras, Drives: tc.drives,
				Labels: map[string]string{"wardyn.conformance": "true"}, Resources: runner.Resources{DiskMiB: 256}, ProxyConfig: conformance.LoadableProxyConfig()}
			sb, err := sub.CreateSandbox(ctx, spec)
			if err != nil {
				t.Fatalf("CreateSandbox: %v", err)
			}
			defer func() { _ = sub.StopSandbox(context.Background(), sb.Ref) }()
			for _, name := range []string{sb.Ref, "wardyn-proxy-" + spec.RunID.String()} {
				if got := hostUsersOf(t, cs, ns, name); got != "false" {
					t.Errorf("pod %s: spec.hostUsers = %s, want false", name, got)
				}
			}
			if _, err := sub.Exec(ctx, sb.Ref, []string{"sh", "-c", uidMapIsolatedScript}); err != nil {
				t.Fatalf("Exec: %v", err)
			}
			if code, err := sub.Wait(ctx, sb.Ref); err != nil || code != 0 {
				t.Fatalf("the agent's uid map is the host's (exit %d, %v): the pod was admitted with hostUsers false but runs in the node's user namespace", code, err)
			}
		})
	}
}

// userNSOffStaysOff is the refusal's other half: without the setting this cluster boots, and neither pod of a run
// asks for hostUsers.
func userNSOffStaysOff(t *testing.T, cs kubernetes.Interface, ns string, cfg k8s.Config) {
	t.Helper()
	sub, err := k8s.New(k8sSuiteConfig(cfg))
	if err != nil {
		t.Fatalf("k8s.New without user namespaces: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	spec := runner.SandboxSpec{RunID: uuid.New(), Image: os.Getenv("WARDYN_TEST_K8S_AGENT_IMAGE"), ConfinementClass: types.CC1,
		Labels: map[string]string{"wardyn.conformance": "true"}, ProxyConfig: conformance.LoadableProxyConfig()}
	sb, err := sub.CreateSandbox(ctx, spec)
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	defer func() { _ = sub.StopSandbox(context.Background(), sb.Ref) }()
	for _, name := range []string{sb.Ref, "wardyn-proxy-" + spec.RunID.String()} {
		if got := hostUsersOf(t, cs, ns, name); got != "unset" {
			t.Errorf("pod %s: spec.hostUsers = %s with the setting off, want unset", name, got)
		}
	}
}

func hostUsersOf(t *testing.T, cs kubernetes.Interface, ns, pod string) string {
	t.Helper()
	p, err := cs.CoreV1().Pods(ns).Get(context.Background(), pod, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get pod %s: %v", pod, err)
	}
	return hostUsersString(p)
}

func hostUsersString(p *corev1.Pod) string {
	switch {
	case p.Spec.HostUsers == nil:
		return "unset"
	case *p.Spec.HostUsers:
		return "true"
	}
	return "false"
}

// logUserNSProbeEvidence logs what the cluster said about the probe pods that gave no verdict: each node's kernel and
// container runtime, and the events of every probe pod in ns (the pods are gone; their events outlive them).
func logUserNSProbeEvidence(t *testing.T, cs kubernetes.Interface, ns string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if nodes, err := cs.CoreV1().Nodes().List(ctx, metav1.ListOptions{}); err == nil {
		for _, n := range nodes.Items {
			t.Logf("node %s: kernel %s, runtime %s, kubelet %s", n.Name, n.Status.NodeInfo.KernelVersion,
				n.Status.NodeInfo.ContainerRuntimeVersion, n.Status.NodeInfo.KubeletVersion)
		}
	} else {
		t.Logf("list nodes: %v", err)
	}
	evs, err := cs.CoreV1().Events(ns).List(ctx, metav1.ListOptions{FieldSelector: "involvedObject.kind=Pod"})
	if err != nil {
		t.Logf("list events: %v", err)
		return
	}
	for _, e := range evs.Items {
		if strings.HasPrefix(e.InvolvedObject.Name, "wardyn-userns-probe-") {
			t.Logf("probe pod %s: %s %s: %s", e.InvolvedObject.Name, e.Type, e.Reason, e.Message)
		}
	}
}

func cmpOr(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}
