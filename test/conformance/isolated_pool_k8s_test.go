// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package conformance_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/k8s"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/test/conformance"
)

// TestConformanceK8sIsolatedPool proves the route a RuntimeClass's scheduling gives: a CC3 run's agent pod
// lands on the isolated node, and neither its proxy pod nor a CC1 run's agent pod does. It asserts
// scheduling only. It needs a cluster with one node labelled pool=isolated and tainted isolated=true:NoSchedule
// (WARDYN_TEST_K8S_ISOLATED_NODE names it), and the suite's CC3 pin (WARDYN_TEST_REQUIRE_CLASS=CC3 and
// WARDYN_TEST_K8S_RUNTIMECLASS): a RuntimeClass whose scheduling selects and tolerates that pool and whose
// runtime starts a pod there. A CC3 create first waits for its class's egress canary, a pod run under that
// RuntimeClass on the class's own nodes, so a class whose runtime the node lacks is refused before any pod
// exists. The CC3 pass of scripts/kind-agent-sandbox-qual.sh, with Kata on the isolated worker, runs this case.
func TestConformanceK8sIsolatedPool(t *testing.T) {
	isolated := os.Getenv("WARDYN_TEST_K8S_ISOLATED_NODE")
	if os.Getenv("WARDYN_TEST_K8S") != "1" || isolated == "" {
		t.Skip("WARDYN_TEST_K8S=1 and WARDYN_TEST_K8S_ISOLATED_NODE not both set; the CC3 pass of scripts/kind-agent-sandbox-qual.sh runs this case on a kind cluster with an isolated worker")
	}
	if suiteRuntimes()[types.CC3] == "" {
		t.Skip("WARDYN_TEST_REQUIRE_CLASS=CC3 and WARDYN_TEST_K8S_RUNTIMECLASS not both set: a CC3 create waits for its class's egress canary, which needs a RuntimeClass whose runtime starts a pod on the isolated node")
	}
	cs, ns := conformanceClientset(t)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	sub, err := k8s.New(k8sSuiteConfig(k8s.Config{Namespaces: []string{ns}, ProxyImage: os.Getenv("WARDYN_PROXY_IMAGE")}))
	if err != nil {
		t.Fatalf("k8s.New: %v", err)
	}
	for _, tc := range []struct {
		name         string
		class        types.ConfinementClass
		agentIsolate bool
	}{{"CC3 lands on the isolated node", types.CC3, true}, {"CC1 stays off it", types.CC1, false}} {
		t.Run(tc.name, func(t *testing.T) {
			id := uuid.New()
			cctx, stop := context.WithTimeout(ctx, 3*time.Minute)
			defer stop()
			done := make(chan struct{})
			go func() {
				defer close(done)
				// Both pods have a node before the agent container runs, so the create may return after stop.
				_, _ = sub.CreateSandbox(cctx, runner.SandboxSpec{RunID: id, Image: os.Getenv("WARDYN_TEST_K8S_AGENT_IMAGE"),
					ConfinementClass: tc.class, Labels: map[string]string{"wardyn.conformance": "true"}, ProxyConfig: conformance.LoadableProxyConfig()})
			}()
			agent, proxy := scheduledNodes(cctx, t, cs, ns, id)
			stop()
			<-done
			if (agent == isolated) != tc.agentIsolate {
				t.Errorf("agent pod on node %q, want it on the isolated node %q: %v", agent, isolated, tc.agentIsolate)
			}
			if proxy == isolated {
				t.Errorf("proxy pod on the isolated node %q", proxy)
			}
			t.Logf("%s: agent pod on %s, proxy pod on %s", tc.class, agent, proxy)
			pods, _ := cs.CoreV1().Pods(ns).List(context.Background(), metav1.ListOptions{LabelSelector: "wardyn.run-id=" + id.String()})
			for _, p := range pods.Items {
				if p.Labels["wardyn.component"] == "agent" {
					_ = sub.StopSandbox(context.Background(), p.Name)
				}
			}
		})
	}
}

// scheduledNodes polls the run's pods until both the agent and the proxy have a node, and returns them.
func scheduledNodes(ctx context.Context, t *testing.T, cs kubernetes.Interface, ns string, id uuid.UUID) (agent, proxy string) {
	t.Helper()
	for {
		pods, err := cs.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: "wardyn.run-id=" + id.String()})
		if err == nil {
			for _, p := range pods.Items {
				switch p.Labels["wardyn.component"] {
				case "agent":
					agent = p.Spec.NodeName
				case "proxy":
					proxy = p.Spec.NodeName
				}
			}
			if agent != "" && proxy != "" {
				return agent, proxy
			}
		}
		select {
		case <-ctx.Done():
			t.Fatalf("pods of run %s not both scheduled (agent %q, proxy %q): %v", id, agent, proxy, ctx.Err())
		case <-time.After(time.Second):
		}
	}
}
