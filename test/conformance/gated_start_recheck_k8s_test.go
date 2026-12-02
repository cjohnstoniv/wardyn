// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package conformance_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/k8s"
	"github.com/cjohnstoniv/wardyn/internal/runner/orchestrator"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// gatedRecheckWithin is how long a grant or a revocation of pods: patch may take to show: the loop's 30 seconds
// and the orchestrator's cache.
const gatedRecheckWithin = 40 * time.Second

// gatedRecheckRules are the chart's server Role for the runs namespace in its default install (k8s.runService.enabled,
// so each run's own Service and EndpointSlice rules are in it), with pods: patch added only when withPatch.
func gatedRecheckRules(withPatch bool) []rbacv1.PolicyRule {
	podVerbs := []string{"create", "get", "list", "watch", "delete", "deletecollection"}
	if withPatch {
		podVerbs = append(podVerbs, "patch")
	}
	return []rbacv1.PolicyRule{
		{APIGroups: []string{""}, Resources: []string{"pods"}, Verbs: podVerbs},
		{APIGroups: []string{""}, Resources: []string{"pods/ephemeralcontainers"}, Verbs: []string{"update"}},
		{APIGroups: []string{""}, Resources: []string{"pods/exec"}, Verbs: []string{"get", "create"}},
		{APIGroups: []string{""}, Resources: []string{"pods/log"}, Verbs: []string{"get"}},
		{APIGroups: []string{""}, Resources: []string{"secrets"}, Verbs: []string{"create", "delete", "deletecollection"}},
		{APIGroups: []string{"networking.k8s.io"}, Resources: []string{"networkpolicies"}, Verbs: []string{"create", "list", "delete", "deletecollection"}},
		{APIGroups: []string{""}, Resources: []string{"events"}, Verbs: []string{"list"}},
		{APIGroups: []string{"metrics.k8s.io"}, Resources: []string{"pods"}, Verbs: []string{"list"}},
		{APIGroups: []string{""}, Resources: []string{"resourcequotas"}, Verbs: []string{"list"}},
		{APIGroups: []string{""}, Resources: []string{"services"}, Verbs: []string{"create", "get", "delete"}},
		{APIGroups: []string{"discovery.k8s.io"}, Resources: []string{"endpointslices"}, Verbs: []string{"create", "get", "update", "deletecollection"}},
	}
}

// TestGatedStartGrantWithoutRestart pins the user-visible fix against real RBAC, which the fake clientset cannot:
// a driver built under a service account without pods: patch refuses a held start, and one Role edit later, with
// no new driver, holds it; revoking the verb refuses again and keeps refusing across the loop's later reads.
// It runs only on the standard pod backend, where scripts/test-report.sh names it and its three cases by name, so a skip
// there reddens the job: under the agent-sandbox backend the answer is always "the agent-sandbox backend is on" and the
// restricted wardynd credential cannot edit RBAC. The driver is the default install's (run Service on, CC1 on the
// cluster's default runtime, so the account needs no RuntimeClass read). It impersonates through a kubeconfig, since k8s.New builds its own client; a harness that runs in a pod reads
// the in-cluster config first and cannot.
func TestGatedStartGrantWithoutRestart(t *testing.T) {
	if os.Getenv("WARDYN_TEST_K8S") != "1" {
		t.Skip("WARDYN_TEST_K8S=1 not set; skipping k8s conformance")
	}
	if agentSandboxOn() {
		t.Skip("WARDYN_TEST_K8S_AGENT_SANDBOX=1: the agent-sandbox backend never holds a start this way; the standard-pod job runs this case")
	}
	proxyImage := os.Getenv("WARDYN_PROXY_IMAGE")
	agentImage := os.Getenv("WARDYN_TEST_K8S_AGENT_IMAGE")
	if proxyImage == "" || agentImage == "" {
		t.Fatal("WARDYN_PROXY_IMAGE and WARDYN_TEST_K8S_AGENT_IMAGE must name the real proxy and the conformance agent image, as for TestConformanceK8s")
	}
	if _, err := rest.InClusterConfig(); err == nil {
		t.Fatal("this harness runs in a pod, where the in-cluster config wins over KUBECONFIG: the driver cannot be made to impersonate a service account")
	}
	admin, ns := conformanceClientset(t)
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Minute)
	defer cancel()

	name := "wardyn-gate-recheck-" + uuid.NewString()[:8]
	if _, err := admin.CoreV1().ServiceAccounts(ns).Create(ctx, &corev1.ServiceAccount{ObjectMeta: metav1.ObjectMeta{Name: name}}, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create ServiceAccount: %v", err)
	}
	t.Cleanup(func() {
		_ = admin.CoreV1().ServiceAccounts(ns).Delete(context.Background(), name, metav1.DeleteOptions{})
	})
	role := &rbacv1.Role{ObjectMeta: metav1.ObjectMeta{Name: name}, Rules: gatedRecheckRules(false)}
	if _, err := admin.RbacV1().Roles(ns).Create(ctx, role, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create Role: %v", err)
	}
	t.Cleanup(func() { _ = admin.RbacV1().Roles(ns).Delete(context.Background(), name, metav1.DeleteOptions{}) })
	binding := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{Name: name},
		RoleRef:    rbacv1.RoleRef{APIGroup: "rbac.authorization.k8s.io", Kind: "Role", Name: name},
		Subjects:   []rbacv1.Subject{{Kind: "ServiceAccount", Name: name, Namespace: ns}},
	}
	if _, err := admin.RbacV1().RoleBindings(ns).Create(ctx, binding, metav1.CreateOptions{}); err != nil {
		t.Fatalf("create RoleBinding: %v", err)
	}
	t.Cleanup(func() { _ = admin.RbacV1().RoleBindings(ns).Delete(context.Background(), name, metav1.DeleteOptions{}) })
	setPatch := func(withPatch bool) {
		t.Helper()
		cur, err := admin.RbacV1().Roles(ns).Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get Role: %v", err)
		}
		cur.Rules = gatedRecheckRules(withPatch)
		if _, err := admin.RbacV1().Roles(ns).Update(ctx, cur, metav1.UpdateOptions{}); err != nil {
			t.Fatalf("update Role (patch %v): %v", withPatch, err)
		}
	}

	// A copy of the harness's own kubeconfig that acts as the service account.
	cfg, err := clientcmd.NewDefaultClientConfigLoadingRules().Load()
	if err != nil {
		t.Fatalf("load kubeconfig: %v", err)
	}
	kctx := cfg.Contexts[cfg.CurrentContext]
	if kctx == nil || cfg.AuthInfos[kctx.AuthInfo] == nil {
		t.Fatalf("the kubeconfig has no current context with a user (context %q)", cfg.CurrentContext)
	}
	cfg.AuthInfos[kctx.AuthInfo].Impersonate = "system:serviceaccount:" + ns + ":" + name
	path := filepath.Join(t.TempDir(), "kubeconfig")
	if err := clientcmd.WriteToFile(*cfg, path); err != nil {
		t.Fatalf("write kubeconfig: %v", err)
	}
	t.Setenv("KUBECONFIG", path)

	sub, err := k8s.New(k8sSuiteConfig(k8s.Config{
		Namespaces: []string{ns}, ProxyImage: proxyImage, Record: true,
		// Non-nil and empty: no leg pins a class to a RuntimeClass here, so the account reads no RuntimeClass.
		ConfinementRuntimes: map[types.ConfinementClass]string{},
	}))
	if err != nil {
		t.Fatalf("k8s.New under the service account: %v", err)
	}
	t.Cleanup(func() { _ = sub.Close() })
	r := orchestrator.New(sub)

	held := func() bool {
		t.Helper()
		caps, err := r.Capabilities(ctx)
		if err != nil {
			t.Fatalf("Capabilities: %v", err)
		}
		return caps.GatedStart
	}
	waitHeld := func(want bool) {
		t.Helper()
		deadline := time.Now().Add(gatedRecheckWithin)
		for held() != want {
			if time.Now().After(deadline) {
				t.Fatalf("Classes did not report GatedStart = %v within %v, with no restart", want, gatedRecheckWithin)
			}
			time.Sleep(500 * time.Millisecond)
		}
	}
	refused := func() bool {
		t.Helper()
		support, err := sub.Classes(ctx)
		if err != nil {
			t.Fatalf("Classes: %v", err)
		}
		_, err = sub.CreateSandbox(ctx, runner.SandboxSpec{
			RunID: uuid.New(), Image: agentImage, GateAgent: true,
			ConfinementClass: support.Classes[len(support.Classes)-1],
			Labels:           map[string]string{"wardyn.conformance": "true"},
		})
		return errors.Is(err, runner.ErrGatedStartUnsupported)
	}

	if held() || !refused() {
		t.Fatal("under a Role without pods: patch, the driver holds a start or does not refuse one")
	}
	t.Run("GrantHoldsWithoutARestart", func(t *testing.T) {
		setPatch(true)
		waitHeld(true)
		testGatedStartHoldsEveryContainer(t, r, admin, ns, agentImage)
	})
	t.Run("RevocationRefusesAndStays", func(t *testing.T) {
		setPatch(false)
		waitHeld(false)
		if !refused() {
			t.Fatal("CreateSandbox with GateAgent was not refused within the window after the revocation")
		}
		time.Sleep(90 * time.Second) // three more reads
		if held() || !refused() {
			t.Fatal("the revocation did not hold across three further reads")
		}
	})
	t.Run("GrantAgain", func(t *testing.T) {
		setPatch(true)
		waitHeld(true)
	})
}
