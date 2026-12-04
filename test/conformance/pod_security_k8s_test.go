// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package conformance_test

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/k8s"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/test/conformance"
)

// TestConformanceK8sProxySysctlUnderPodSecurity tests K-3's PSS item on a real API server: a run's proxy pod, which
// sets net.ipv4.ip_unprivileged_port_start, is admitted under `restricted` at the latest version and at v1.30, and
// refused, naming the sysctl, under a v1.26 pin (the sysctl is on the allowed list from v1.27). Each case is its own
// namespace, so the suite's own PSS-restricted v1.30 namespace is untouched.
func TestConformanceK8sProxySysctlUnderPodSecurity(t *testing.T) {
	if os.Getenv("WARDYN_TEST_K8S") != "1" {
		t.Skip("WARDYN_TEST_K8S=1 not set")
	}
	if agentSandboxOn() {
		t.Skip("the standard pod backend's admission is what this case reads: under agent-sandbox the controller creates the pod, and its refusal is on the Sandbox")
	}
	cs, base := conformanceClientset(t)
	for _, tc := range []struct {
		name, level, version string
		refused              bool
	}{
		{"restricted latest", "restricted", "latest", false},
		{"restricted v1.30", "restricted", "v1.30", false},
		{"baseline latest", "baseline", "latest", false},
		{"restricted pinned before the sysctl", "restricted", "v1.26", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ns := base + "-pss-" + uuid.NewString()[:6]
			labels := map[string]string{"pod-security.kubernetes.io/enforce": tc.level, "pod-security.kubernetes.io/enforce-version": tc.version}
			if _, err := cs.CoreV1().Namespaces().Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns, Labels: labels}}, metav1.CreateOptions{}); err != nil {
				t.Fatalf("create namespace: %v", err)
			}
			t.Cleanup(func() { _ = cs.CoreV1().Namespaces().Delete(context.Background(), ns, metav1.DeleteOptions{}) })
			sub, err := k8s.New(k8sSuiteConfig(k8s.Config{Namespaces: []string{ns}, ProxyImage: os.Getenv("WARDYN_PROXY_IMAGE")}))
			if err != nil {
				t.Fatalf("k8s.New in a %s/%s namespace: %v", tc.level, tc.version, err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			spec := runner.SandboxSpec{RunID: uuid.New(), Image: os.Getenv("WARDYN_TEST_K8S_AGENT_IMAGE"), ConfinementClass: types.CC1,
				Labels: map[string]string{"wardyn.conformance": "true"}, ProxyConfig: conformance.LoadableProxyConfig()}
			sb, err := sub.CreateSandbox(ctx, spec)
			if tc.refused {
				if err == nil {
					_ = sub.StopSandbox(context.Background(), sb.Ref)
					t.Fatal("CreateSandbox succeeded under a pin before v1.27, which refuses the sysctl")
				}
				if !strings.Contains(err.Error(), "ip_unprivileged_port_start") && !strings.Contains(err.Error(), "sysctl") {
					t.Fatalf("refused, but not for the sysctl: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("CreateSandbox under %s/%s: %v", tc.level, tc.version, err)
			}
			defer func() { _ = sub.StopSandbox(context.Background(), sb.Ref) }()
			proxy, err := cs.CoreV1().Pods(ns).Get(ctx, "wardyn-proxy-"+spec.RunID.String(), metav1.GetOptions{})
			if err != nil {
				t.Fatalf("get proxy pod: %v", err)
			}
			if sc := proxy.Spec.SecurityContext; sc == nil || len(sc.Sysctls) != 1 || sc.Sysctls[0].Name != "net.ipv4.ip_unprivileged_port_start" {
				t.Fatalf("the admitted proxy pod's sysctls = %+v", proxy.Spec.SecurityContext)
			}
		})
	}
}
