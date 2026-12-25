// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package conformance_test

// warm_pool_k8s_test.go proves warm pools against a real cluster: the idle placeholder holds nothing, and a run that
// fits the pool takes it and starts on its node while the pool refills. Guarded by WARDYN_TEST_K8S=1, and run under
// both backends (WARDYN_TEST_K8S_AGENT_SANDBOX=1 switches it, as for every k8s.New in this package). It also times a
// start that claims a placeholder against one that finds none (TestWarmPoolStartTiming, opt-in).

import (
	"context"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/k8s"
	"github.com/cjohnstoniv/wardyn/internal/runner/orchestrator"
	"github.com/cjohnstoniv/wardyn/test/conformance"
)

const warmConfPool = "conf"

// warmPoolRunner is a driver over the suite's cluster with one pool of one placeholder for the suite's agent image. At
// cleanup it closes the driver, then deletes every warm placeholder and the deny policy.
func warmPoolRunner(t *testing.T) (*asEnv, *orchestrator.Orchestrator) {
	t.Helper()
	if os.Getenv("WARDYN_TEST_K8S") != "1" {
		t.Skip("WARDYN_TEST_K8S=1 not set; skipping the warm pool cases")
	}
	proxy := os.Getenv("WARDYN_PROXY_IMAGE")
	if proxy == "" {
		t.Fatal("WARDYN_PROXY_IMAGE must name the real wardyn-proxy build")
	}
	e := newASEnv(t)
	sub, err := k8s.New(k8sSuiteConfig(k8s.Config{
		Namespaces: []string{e.ns},
		ProxyImage: proxy,
		Record:     true,
		WarmPools:  []k8s.WarmPool{{Name: warmConfPool, Image: e.image, Class: string(suiteClass()), CPU: "200m", Memory: "256Mi", Size: 1}},
	}))
	if err != nil {
		t.Fatalf("k8s.New with a warm pool: %v", err)
	}
	r := orchestrator.New(sub)
	t.Cleanup(func() {
		_ = r.Close()
		ctx, cancel := context.WithTimeout(context.Background(), conformance.ASWarmCleanupBound)
		defer cancel()
		_ = e.cs.CoreV1().Pods(e.ns).DeleteCollection(ctx, metav1.DeleteOptions{}, metav1.ListOptions{LabelSelector: "wardyn.component=warm"})
		_ = e.cs.NetworkingV1().NetworkPolicies(e.ns).Delete(ctx, "wardyn-warm-deny", metav1.DeleteOptions{})
	})
	return e, r
}

// warmPodReady is a pod that is Ready and not being deleted.
func warmPodReady(pod *corev1.Pod) bool {
	if pod.DeletionTimestamp != nil {
		return false
	}
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

// waitReadyPlaceholder waits up to limit for a Ready placeholder of the pool whose UID is not in not, and returns it.
func waitReadyPlaceholder(ctx context.Context, t *testing.T, e *asEnv, limit time.Duration, not ...k8stypes.UID) *corev1.Pod {
	t.Helper()
	deadline := time.Now().Add(limit)
	for {
		list, err := e.cs.CoreV1().Pods(e.ns).List(ctx, metav1.ListOptions{LabelSelector: "wardyn.warm-pool=" + warmConfPool})
		if err != nil {
			t.Fatalf("list the placeholders: %v", err)
		}
		for i := range list.Items {
			if warmPodReady(&list.Items[i]) && !slices.Contains(not, list.Items[i].UID) {
				return &list.Items[i]
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("no Ready placeholder of pool %s within %s", warmConfPool, limit)
		}
		time.Sleep(2 * time.Second)
	}
}

func TestWarmPoolPlaceholderHoldsNothing(t *testing.T) {
	e, _ := warmPoolRunner(t)
	ctx := context.Background()
	listed := waitReadyPlaceholder(ctx, t, e, conformance.ASWarmReadyWait)
	pod, err := e.cs.CoreV1().Pods(e.ns).Get(ctx, listed.Name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("re-read the placeholder: %v", err)
	}
	s := pod.Spec
	if len(s.InitContainers) != 0 || len(s.EphemeralContainers) != 0 || len(s.Volumes) != 0 {
		t.Errorf("init %d, ephemeral %d, volumes %d; want none", len(s.InitContainers), len(s.EphemeralContainers), len(s.Volumes))
	}
	for _, c := range s.Containers {
		if len(c.Env) != 0 || len(c.EnvFrom) != 0 || len(c.VolumeMounts) != 0 {
			t.Errorf("container %s has env %d, envFrom %d, mounts %d; want none", c.Name, len(c.Env), len(c.EnvFrom), len(c.VolumeMounts))
		}
	}
	if s.AutomountServiceAccountToken == nil || *s.AutomountServiceAccountToken {
		t.Error("the placeholder may mount a service account token")
	}
	if _, ok := pod.Labels["wardyn.run-id"]; ok {
		t.Error("the placeholder carries a run label")
	}
	np, err := e.cs.NetworkingV1().NetworkPolicies(e.ns).Get(ctx, "wardyn-warm-deny", metav1.GetOptions{})
	if err != nil {
		t.Fatalf("read the deny policy: %v", err)
	}
	if got := np.Spec.PodSelector.MatchLabels; len(got) != 1 || got["wardyn.component"] != "warm" || len(np.Spec.PodSelector.MatchExpressions) != 0 {
		t.Errorf("the deny policy selects %+v, want wardyn.component=warm alone", np.Spec.PodSelector)
	}
	if len(np.Spec.PolicyTypes) != 2 || len(np.Spec.Ingress) != 0 || len(np.Spec.Egress) != 0 {
		t.Errorf("the deny policy has types %v, %d ingress and %d egress rules; want both types and no rule", np.Spec.PolicyTypes, len(np.Spec.Ingress), len(np.Spec.Egress))
	}
}

func TestWarmPoolPlaceholderClaimedAndRefilled(t *testing.T) {
	e, r := warmPoolRunner(t)
	ctx := context.Background()
	held := waitReadyPlaceholder(ctx, t, e, conformance.ASWarmReadyWait)
	node := held.Spec.NodeName
	runID := uuid.New()
	sb, err := e.startRun(ctx, t, r, runID, func(s *runner.SandboxSpec) {
		s.Resources = runner.Resources{CPUMillis: 200, MemoryMiB: 128}
	})
	if err != nil {
		t.Fatalf("start a run that fits the pool: %v", err)
	}
	list, err := e.cs.CoreV1().Pods(e.ns).List(ctx, metav1.ListOptions{LabelSelector: "wardyn.warm-pool=" + warmConfPool})
	if err != nil {
		t.Fatalf("list the placeholders: %v", err)
	}
	for i := range list.Items {
		if list.Items[i].UID == held.UID {
			t.Errorf("the placeholder %s of UID %s is still there after the run started", held.Name, held.UID)
		}
	}
	proxyPod, err := e.cs.CoreV1().Pods(e.ns).Get(ctx, "wardyn-proxy-"+runID.String(), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get the proxy pod: %v", err)
	}
	agentPod, err := e.cs.CoreV1().Pods(e.ns).Get(ctx, sb.Ref, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get the agent pod: %v", err)
	}
	for name, pod := range map[string]*corev1.Pod{"proxy": proxyPod, "agent": agentPod} {
		if !prefersNode(pod, node) {
			t.Errorf("the %s pod has no preferred term naming node %s", name, node)
		}
	}
	if agentPod.Spec.NodeName != node {
		t.Errorf("the agent pod runs on %q, want the placeholder's node %q", agentPod.Spec.NodeName, node)
	}
	if agentPod.Status.Phase != corev1.PodRunning {
		t.Errorf("the agent pod is %s, want Running", agentPod.Status.Phase)
	}
	refilled := waitReadyPlaceholder(ctx, t, e, conformance.ASWarmRefillWait, held.UID)
	if refilled.UID == held.UID {
		t.Error("the pool did not refill with a new placeholder")
	}
}

// prefersNode reports whether pod has a preferred node term on metadata.name naming node.
func prefersNode(pod *corev1.Pod, node string) bool {
	if pod.Spec.Affinity == nil || pod.Spec.Affinity.NodeAffinity == nil {
		return false
	}
	for _, term := range pod.Spec.Affinity.NodeAffinity.PreferredDuringSchedulingIgnoredDuringExecution {
		for _, f := range term.Preference.MatchFields {
			if f.Key == "metadata.name" && f.Operator == corev1.NodeSelectorOpIn && slices.Equal(f.Values, []string{node}) {
				return true
			}
		}
	}
	return false
}

// warmTimingPairs is how many claimed and how many cold starts TestWarmPoolStartTiming times.
const warmTimingPairs = 5

// TestWarmPoolStartTiming measures what a warm pool saves at run start: the wall time of the create call for paired
// starts from one pool on a one-node cluster, one that claims the Ready placeholder and one that finds none Ready, both
// with the agent image already on the node. It fails on a failed start, or a start meant to claim that did not, never
// on a time: hosted runners vary. Opt-in (WARDYN_TEST_K8S=1 WARDYN_TEST_K8S_WARM_TIMING=1); ci.yml runs it in a go
// test of its own.
func TestWarmPoolStartTiming(t *testing.T) {
	if os.Getenv("WARDYN_TEST_K8S_WARM_TIMING") != "1" {
		t.Skip("WARDYN_TEST_K8S_WARM_TIMING=1 not set; skipping the warm pool start timing")
	}
	e, r := warmPoolRunner(t)
	ctx, cancel := context.WithTimeout(context.Background(), conformance.ASWarmTimingLimit)
	defer cancel()
	var claimed, cold []time.Duration
	for pair := range warmTimingPairs {
		for turn := range 2 {
			warm := turn == pair%2 // each kind goes first in turn
			var held *corev1.Pod
			if warm {
				held = waitReadyPlaceholder(ctx, t, e, conformance.ASWarmReadyWait)
			} else {
				emptyWarmPool(ctx, t, e)
			}
			took, outcome := timeStart(ctx, t, e, r)
			switch {
			case warm:
				left, err := e.cs.CoreV1().Pods(e.ns).Get(ctx, held.Name, metav1.GetOptions{})
				stands := err == nil && left.UID == held.UID && left.DeletionTimestamp == nil
				if outcome != runner.WarmPoolClaimed || stands {
					t.Errorf("pair %d: the start beside a Ready placeholder came back %q, placeholder still there %t; want a claim", pair+1, outcome, stands)
					continue
				}
				claimed = append(claimed, took)
			case outcome == runner.WarmPoolNoReady:
				cold = append(cold, took)
			default: // the pool refilled first: not a cold start, so not a sample
				t.Logf("pair %d: the cold start came back %q after %s and is left out", pair+1, outcome, took)
			}
		}
	}
	t.Logf("warm pool start timing: class=%s image=on-node claimed %s; cold %s", suiteClass(), timingGroup(claimed), timingGroup(cold))
}

// emptyWarmPool deletes the pool's placeholders, so a start made at once finds none Ready: a replacement is made at the
// driver's next pass and is not Ready until the node has started it.
func emptyWarmPool(ctx context.Context, t *testing.T, e *asEnv) {
	t.Helper()
	list, err := e.cs.CoreV1().Pods(e.ns).List(ctx, metav1.ListOptions{LabelSelector: "wardyn.warm-pool=" + warmConfPool})
	if err != nil {
		t.Fatalf("list the placeholders: %v", err)
	}
	grace := int64(1)
	for i := range list.Items {
		err := e.cs.CoreV1().Pods(e.ns).Delete(ctx, list.Items[i].Name, metav1.DeleteOptions{GracePeriodSeconds: &grace})
		if err != nil && !apierrors.IsNotFound(err) {
			t.Fatalf("delete placeholder %s: %v", list.Items[i].Name, err)
		}
	}
}

// timeStart starts one run that fits the pool, times CreateSandbox alone, and kills the run before the next start. It
// returns the time and what the start made of the warm pool.
func timeStart(ctx context.Context, t *testing.T, e *asEnv, r *orchestrator.Orchestrator) (time.Duration, string) {
	t.Helper()
	spec := runner.SandboxSpec{
		RunID:            uuid.New(),
		Image:            e.image,
		ConfinementClass: suiteClass(),
		Labels:           map[string]string{"wardyn.conformance": "true"},
		ProxyConfig:      conformance.LoadableProxyConfig(),
		Resources:        runner.Resources{CPUMillis: 200, MemoryMiB: 128},
	}
	start := time.Now()
	sb, err := r.CreateSandbox(ctx, spec)
	took := time.Since(start)
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	stopCtx, stop := context.WithTimeout(context.Background(), conformance.ASKillBound)
	defer stop()
	if err := r.KillSandbox(stopCtx, sb.Ref); err != nil {
		t.Logf("kill %s: %v", sb.Ref, err)
	}
	return took, sb.WarmPool
}

// timingGroup is one group's count, median and samples in the order taken, in seconds.
func timingGroup(took []time.Duration) string {
	if len(took) == 0 {
		return "n=0"
	}
	secs := make([]float64, len(took))
	for i, d := range took {
		secs[i] = d.Seconds()
	}
	sorted := slices.Sorted(slices.Values(secs))
	median := (sorted[(len(sorted)-1)/2] + sorted[len(sorted)/2]) / 2
	return fmt.Sprintf("n=%d median_s=%.2f samples_s=%.2f", len(secs), median, secs)
}
