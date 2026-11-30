// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package conformance_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/test/conformance"
)

// gatedStartGate and gatedStartAnnotation are the scheduling gate and the annotation a held agent pod carries.
const (
	gatedStartGate       = "wardyn.dev/readback"
	gatedStartAnnotation = "wardyn.dev/readback-gate"
	// gatedStartHoldFor is the least time the held pod is watched before the release is asked for.
	gatedStartHoldFor = 5 * time.Second
	gatedStartGen     = 7
)

// gatedStartStartedEvents are the events a kubelet writes once it starts work on a pod. A gated pod has no node,
// so none may exist for it before the release.
var gatedStartStartedEvents = []string{"Pulling", "Pulled", "Created", "Started"}

// testGatedStartHoldsEveryContainer proves that a run created with GateAgent holds every container of the agent pod
// until ReleaseGate, and that a kill during the hold removes the pod before the NetworkPolicies.
//
// Nothing starts before the release. The agent pod is created with two extra containers. From the create, a poller
// reads the pod and its events every 200 ms, and keeps each answer with the time it arrived on this test's own clock. Every answer that arrived
// before ReleaseGate was called must show all of these: the one gate wardyn.dev/readback; the SchedulingGated
// condition; no node, no start time and no pod IP; no container, init container or ephemeral container status; no
// Pulling, Pulled, Created or Started event for the pod; and the annotation reading held. The pod is watched for
// at least 5 s. Then ReleaseGate is called with a generation, then AwaitGatedStart. Every container is then
// running, an extra's file is in the work folder, and the annotation reads released-<generation>.
//
// A kill during the hold. A second run is created held. Its agent pod and proxy pod are each protected by their own
// NetworkPolicy, and the case captures both policies' names and UIDs, and both pods, before the kill: a baseline
// missing either is a failure, never a pass. A sampler then lists the run's NetworkPolicies and then its pods, over
// and over, from before the kill until after it returned. In every sample, each pod listed must have its own
// policy listed under the captured UID, and the last sample must list nothing. The policies are listed first, so
// a sample that lists a pod without its policy proves the pod outlived that policy. A ReleaseGate for the killed
// pod then fails with an error that is not ErrGateNotReleased: the substrate no longer knows the pod, so the
// outcome is unknown.
//
// The sampling resolution is what bounds this proof: samples are about 20 ms apart plus the two list calls, so it
// proves only the orders it observed. A policy deleted and a pod deleted within one interval with no sample between
// them is not shown in order. The case logs the sample count, the longest gap and how many samples fell between the
// kill's start and its return.
//
// The order is proved by the sequence of observations on one clock, never by timestamps compared across
// machines. The full-stack order (the control plane releases only after the proxy's readback, inside the run's
// lock) is this case plus the control plane's own release tests, since conformance-k8s has no Postgres.
func testGatedStartHoldsEveryContainer(t *testing.T, r runner.Runner, cs kubernetes.Interface, ns, agentImage string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	caps, err := r.Capabilities(ctx)
	if err != nil {
		t.Fatalf("Capabilities: %v", err)
	}
	// A runner that declares a held start must implement it, whatever else it declares: this needs no pod, so it
	// comes before every skip.
	if !caps.GatedStart {
		t.Skip("the runner does not hold an agent pod until a release")
	}
	gr, ok := r.(runner.GateReleaser)
	if !ok {
		t.Fatal("the runner declares GatedStart but does not implement runner.GateReleaser")
	}
	if !caps.ExtraContainers {
		t.Skip("the runner runs no extra containers, which this case holds with the agent pod")
	}
	if len(caps.ConfinementClasses) == 0 {
		t.Skip("no ConfinementClasses declared; cannot create a sandbox")
	}
	create := func(extras []runner.ExtraContainer) (runner.Sandbox, uuid.UUID) {
		t.Helper()
		spec := runner.SandboxSpec{
			RunID:            uuid.New(),
			Image:            agentImage,
			ConfinementClass: caps.ConfinementClasses[len(caps.ConfinementClasses)-1],
			Labels:           map[string]string{"wardyn.conformance": "true"},
			ProxyConfig:      conformance.LoadableProxyConfig(),
			Resources:        runner.Resources{CPUMillis: 750, MemoryMiB: 512},
			Containers:       extras,
			GateAgent:        true,
		}
		sb, err := r.CreateSandbox(ctx, spec)
		if err != nil {
			t.Fatalf("CreateSandbox (GateAgent): %v", err)
		}
		t.Cleanup(func() {
			killCtx, kill := context.WithTimeout(context.Background(), time.Minute)
			defer kill()
			_ = r.KillSandbox(killCtx, sb.Ref)
		})
		if sb.GateUID == "" {
			t.Fatalf("CreateSandbox with GateAgent returned no GateUID, so the pod is not reported held (sandbox %+v)", sb)
		}
		return sb, spec.RunID
	}
	marker := func(name string) runner.ExtraContainer {
		return runner.ExtraContainer{
			Name: name, Image: agentImage, CPUMillis: 100, MemoryMiB: 64,
			Command: []string{"sh", "-c", "echo " + name + " > /home/agent/work/gated-" + name + "; exec sleep 3600"},
		}
	}

	t.Run("NothingStartsBeforeTheRelease", func(t *testing.T) {
		sb, runID := create([]runner.ExtraContainer{marker("one"), marker("two")})
		podName := gatedStartAgentPod(t, ctx, cs, ns, runID)
		poller := gatedStartPoll(ctx, cs, ns, podName, sb.GateUID)
		defer poller.stop()

		time.Sleep(gatedStartHoldFor)
		rel := runner.GateRelease{Ref: sb.Ref, PodUID: sb.GateUID, PolicyGeneration: gatedStartGen}
		calledAt := time.Now()
		if err := gr.ReleaseGate(ctx, rel); err != nil {
			t.Fatalf("ReleaseGate: %v", err)
		}
		where, err := gr.AwaitGatedStart(ctx, rel, nil)
		if err != nil || where == nil {
			t.Fatalf("AwaitGatedStart: where %+v, err %v", where, err)
		}
		polls := poller.stop()

		before := 0
		var first, last time.Time
		for _, p := range polls {
			if !p.at.Before(calledAt) {
				continue
			}
			if before++; before == 1 {
				first = p.at
			}
			last = p.at
			if p.err != nil {
				t.Errorf("a poll at +%s could not read the pod: %v", p.at.Sub(first).Round(time.Millisecond), p.err)
			} else if len(p.broken) > 0 {
				t.Errorf("a poll at +%s, before ReleaseGate was called, read a pod that was not held: %s",
					p.at.Sub(first).Round(time.Millisecond), strings.Join(p.broken, "; "))
			}
		}
		if before < 10 || last.Sub(first) < gatedStartHoldFor-time.Second {
			t.Fatalf("only %d polls over %s were read before ReleaseGate was called: the hold was not watched long enough to prove anything",
				before, last.Sub(first))
		}
		t.Logf("%d polls over %s before ReleaseGate; every one read the pod held", before, last.Sub(first).Round(time.Millisecond))

		pod, err := cs.CoreV1().Pods(ns).Get(ctx, podName, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("read the released pod: %v", err)
		}
		if got, want := pod.Annotations[gatedStartAnnotation], fmt.Sprintf("released-%d", gatedStartGen); got != want {
			t.Errorf("annotation %s = %q, want %q", gatedStartAnnotation, got, want)
		}
		if len(pod.Spec.SchedulingGates) != 0 {
			t.Errorf("the released pod still has scheduling gates %v", pod.Spec.SchedulingGates)
		}
		if len(pod.Status.ContainerStatuses) != len(pod.Spec.Containers) {
			t.Errorf("%d container statuses for %d containers", len(pod.Status.ContainerStatuses), len(pod.Spec.Containers))
		}
		for _, name := range []string{"one", "two"} {
			if !slices.ContainsFunc(pod.Spec.Containers, func(c corev1.Container) bool { return c.Name == name }) {
				t.Errorf("the pod has no container %q: %v", name, gatedStartContainerNames(pod))
			}
		}
		for _, st := range pod.Status.ContainerStatuses {
			if st.State.Running == nil {
				t.Errorf("container %s is not running after AwaitGatedStart: %+v", st.Name, st.State)
			}
		}
		for _, st := range pod.Status.InitContainerStatuses {
			if st.State.Running == nil && (st.State.Terminated == nil || st.State.Terminated.ExitCode != 0) {
				t.Errorf("init container %s neither runs nor ended cleanly after AwaitGatedStart: %+v", st.Name, st.State)
			}
		}
		var got map[string]string
		for try := 0; try < 10; try++ {
			got = conformance.ExecKeyValues(t, ctx, r, sb.Ref, `for n in one two; do echo "$n=$(cat /home/agent/work/gated-$n 2>/dev/null)"; done
echo done=1
`)
			if got["one"] == "one" && got["two"] == "two" {
				break
			}
			time.Sleep(time.Second)
		}
		for _, n := range []string{"one", "two"} {
			if got[n] != n {
				t.Errorf("the work folder holds %q from extra container %s, want %q: it did not start after the release", got[n], n, n)
			}
		}
	})

	t.Run("AKillDuringTheHoldRemovesThePodsBeforeTheirPolicies", func(t *testing.T) {
		sb, runID := create(nil)
		podName := gatedStartAgentPod(t, ctx, cs, ns, runID)
		runSel := metav1.ListOptions{LabelSelector: "wardyn.run-id=" + runID.String()}
		want := gatedStartPolicies(t, ctx, cs, ns, runID)
		sampler := gatedStartSample(ctx, cs, ns, runSel, want)
		defer sampler.stop()

		deadline := time.Now().Add(time.Minute)
		for !sampler.last().baseline() {
			if time.Now().After(deadline) || ctx.Err() != nil {
				t.Fatalf("the held run never showed its agent pod, its proxy pod and both policies together (last sample %+v): the positive control for the order is missing", sampler.last())
			}
			time.Sleep(50 * time.Millisecond)
		}
		time.Sleep(time.Second)
		killStart := time.Now()
		if err := r.KillSandbox(ctx, sb.Ref); err != nil {
			t.Fatalf("KillSandbox during the hold: %v", err)
		}
		killEnd := time.Now()
		time.Sleep(500 * time.Millisecond)
		samples := sampler.stop()

		var sawBaseline bool
		var maxGap time.Duration
		var during int
		for i, s := range samples {
			if s.err != nil {
				t.Fatalf("sample %d could not list: %v", i, s.err)
			}
			sawBaseline = sawBaseline || s.baseline()
			if i > 0 {
				maxGap = max(maxGap, s.at.Sub(samples[i-1].at))
			}
			if !s.at.Before(killStart) && !s.at.After(killEnd) {
				during++
			}
			if s.agentPods > 0 && !s.agentPolicy {
				t.Errorf("sample %d: %d agent pod(s) listed without the agent's NetworkPolicy: the policy went before its pod", i, s.agentPods)
			}
			if s.proxyPods > 0 && !s.proxyPolicy {
				t.Errorf("sample %d: %d proxy pod(s) listed without the proxy's NetworkPolicy: the policy went before its pod", i, s.proxyPods)
			}
		}
		if !sawBaseline {
			t.Fatalf("no sample listed the agent pod, the proxy pod and both policies together (%d samples)", len(samples))
		}
		if end := samples[len(samples)-1]; end.pods != 0 || end.policies != 0 {
			t.Errorf("after KillSandbox returned: %d pod(s) and %d NetworkPolicy(ies) still listed for the run", end.pods, end.policies)
		}
		t.Logf("%d samples, longest gap %s, %d during the kill; the pod %s was never listed after its own policy",
			len(samples), maxGap.Round(time.Millisecond), during, podName)

		err := gr.ReleaseGate(ctx, runner.GateRelease{Ref: sb.Ref, PodUID: sb.GateUID, PolicyGeneration: gatedStartGen})
		switch {
		case err == nil:
			t.Error("ReleaseGate for a killed pod returned nil")
		case errors.Is(err, runner.ErrGateNotReleased):
			t.Errorf("ReleaseGate for a killed pod answered ErrGateNotReleased, but the substrate no longer knows the pod, so the outcome is unknown: %v", err)
		}
	})
}

// gatedStartPolicyUIDs are the UIDs of a run's agent and proxy NetworkPolicies.
type gatedStartPolicyUIDs struct{ agent, proxy types.UID }

// gatedStartPolicies waits for both of the run's NetworkPolicies, by their names, and returns their UIDs.
func gatedStartPolicies(t *testing.T, ctx context.Context, cs kubernetes.Interface, ns string, runID uuid.UUID) gatedStartPolicyUIDs {
	t.Helper()
	get := func(name string) types.UID {
		deadline := time.Now().Add(time.Minute)
		for {
			np, err := cs.NetworkingV1().NetworkPolicies(ns).Get(ctx, name, metav1.GetOptions{})
			if err == nil {
				return np.UID
			}
			if time.Now().After(deadline) || ctx.Err() != nil {
				t.Fatalf("the run's NetworkPolicy %s: %v", name, err)
			}
			time.Sleep(200 * time.Millisecond)
		}
	}
	return gatedStartPolicyUIDs{agent: get("wardyn-agent-netpol-" + runID.String()), proxy: get("wardyn-proxy-netpol-" + runID.String())}
}

// gatedStartAgentPod waits for the run's one agent pod to be listed and returns its name.
func gatedStartAgentPod(t *testing.T, ctx context.Context, cs kubernetes.Interface, ns string, runID uuid.UUID) string {
	t.Helper()
	sel := metav1.ListOptions{LabelSelector: "wardyn.run-id=" + runID.String() + ",wardyn.component=agent"}
	deadline := time.Now().Add(time.Minute)
	for {
		l, err := cs.CoreV1().Pods(ns).List(ctx, sel)
		if err == nil && len(l.Items) == 1 {
			return l.Items[0].Name
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			t.Fatalf("the run's agent pod (err %v, %d pods)", err, gatedStartPodCount(l))
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func gatedStartPodCount(l *corev1.PodList) int {
	if l == nil {
		return 0
	}
	return len(l.Items)
}

func gatedStartContainerNames(p *corev1.Pod) []string {
	var out []string
	for _, c := range p.Spec.Containers {
		out = append(out, c.Name)
	}
	return out
}

// gatedStartPollResult is one read of the held pod: when its answer arrived, why it is not a held pod's (empty
// when it is), or why it could not be read.
type gatedStartPollResult struct {
	at     time.Time
	broken []string
	err    error
}

// gatedStartPoller reads the pod every 200 ms until stop.
type gatedStartPoller struct {
	mu     sync.Mutex
	polls  []gatedStartPollResult
	cancel context.CancelFunc
	done   chan struct{}
	once   sync.Once
}

func gatedStartPoll(ctx context.Context, cs kubernetes.Interface, ns, podName, uid string) *gatedStartPoller {
	pctx, cancel := context.WithCancel(ctx)
	p := &gatedStartPoller{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(p.done)
		for {
			broken, err := gatedStartRead(pctx, cs, ns, podName, uid)
			if pctx.Err() != nil {
				return
			}
			p.mu.Lock()
			p.polls = append(p.polls, gatedStartPollResult{at: time.Now(), broken: broken, err: err})
			p.mu.Unlock()
			select {
			case <-pctx.Done():
				return
			case <-time.After(200 * time.Millisecond):
			}
		}
	}()
	return p
}

// stop ends the polling and returns every read.
func (p *gatedStartPoller) stop() []gatedStartPollResult {
	p.once.Do(func() { p.cancel(); <-p.done })
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.polls)
}

// gatedStartRead reads the pod and its events once and lists every way it is not a held pod.
func gatedStartRead(ctx context.Context, cs kubernetes.Interface, ns, podName, uid string) ([]string, error) {
	pod, err := cs.CoreV1().Pods(ns).Get(ctx, podName, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	var broken []string
	if string(pod.UID) != uid {
		broken = append(broken, fmt.Sprintf("uid %s, want %s", pod.UID, uid))
	}
	var gates []string
	for _, g := range pod.Spec.SchedulingGates {
		gates = append(gates, g.Name)
	}
	if !slices.Equal(gates, []string{gatedStartGate}) {
		broken = append(broken, fmt.Sprintf("scheduling gates %v", gates))
	}
	if !slices.ContainsFunc(pod.Status.Conditions, func(c corev1.PodCondition) bool {
		return c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse && c.Reason == corev1.PodReasonSchedulingGated
	}) {
		broken = append(broken, "no SchedulingGated condition")
	}
	if pod.Spec.NodeName != "" {
		broken = append(broken, "node "+pod.Spec.NodeName)
	}
	if pod.Status.StartTime != nil {
		broken = append(broken, "start time set")
	}
	if pod.Status.PodIP != "" {
		broken = append(broken, "pod IP "+pod.Status.PodIP)
	}
	if n := len(pod.Status.ContainerStatuses) + len(pod.Status.InitContainerStatuses) + len(pod.Status.EphemeralContainerStatuses); n > 0 {
		broken = append(broken, fmt.Sprintf("%d container statuses", n))
	}
	if got := pod.Annotations[gatedStartAnnotation]; got != "held" {
		broken = append(broken, fmt.Sprintf("annotation %s = %q", gatedStartAnnotation, got))
	}
	events, err := cs.CoreV1().Events(ns).List(ctx, metav1.ListOptions{FieldSelector: "involvedObject.kind=Pod,involvedObject.name=" + podName})
	if err != nil {
		return nil, fmt.Errorf("list the pod's events: %w", err)
	}
	for _, e := range events.Items {
		if e.InvolvedObject.UID == pod.UID && slices.Contains(gatedStartStartedEvents, e.Reason) {
			broken = append(broken, "event "+e.Reason)
		}
	}
	return broken, nil
}

// gatedStartSampleResult is one listing of a run's NetworkPolicies and then its pods.
type gatedStartSampleResult struct {
	at time.Time
	// agentPolicy and proxyPolicy: the policy of that name is listed under the UID captured before the kill.
	agentPolicy, proxyPolicy bool
	// policies and pods count everything listed for the run; agentPods and proxyPods count its pods by component.
	policies, pods, agentPods, proxyPods int
	err                                  error
}

// baseline is a sample with both pods and both policies listed.
func (s gatedStartSampleResult) baseline() bool {
	return s.err == nil && s.agentPods > 0 && s.proxyPods > 0 && s.agentPolicy && s.proxyPolicy
}

// gatedStartSampler lists a run's NetworkPolicies and then its pods in a tight loop until stop.
type gatedStartSampler struct {
	mu      sync.Mutex
	samples []gatedStartSampleResult
	cancel  context.CancelFunc
	done    chan struct{}
	once    sync.Once
}

func gatedStartSample(ctx context.Context, cs kubernetes.Interface, ns string, sel metav1.ListOptions, want gatedStartPolicyUIDs) *gatedStartSampler {
	sctx, cancel := context.WithCancel(ctx)
	s := &gatedStartSampler{cancel: cancel, done: make(chan struct{})}
	go func() {
		defer close(s.done)
		for sctx.Err() == nil {
			var res gatedStartSampleResult
			nps, err := cs.NetworkingV1().NetworkPolicies(ns).List(sctx, sel)
			if err == nil {
				// Listed second, so a policy that was gone at the first list and a pod seen here is a pod that
				// outlived its policy.
				var pods *corev1.PodList
				if pods, err = cs.CoreV1().Pods(ns).List(sctx, sel); err == nil {
					res = gatedStartSampleResult{policies: len(nps.Items), pods: len(pods.Items)}
					for _, np := range nps.Items {
						res.agentPolicy = res.agentPolicy || (np.UID == want.agent && strings.HasPrefix(np.Name, "wardyn-agent-netpol-"))
						res.proxyPolicy = res.proxyPolicy || (np.UID == want.proxy && strings.HasPrefix(np.Name, "wardyn-proxy-netpol-"))
					}
					for _, p := range pods.Items {
						switch p.Labels["wardyn.component"] {
						case "agent":
							res.agentPods++
						case "proxy":
							res.proxyPods++
						}
					}
				}
			}
			if err != nil {
				if sctx.Err() != nil {
					return
				}
				res.err = err
			}
			res.at = time.Now()
			s.mu.Lock()
			s.samples = append(s.samples, res)
			s.mu.Unlock()
			time.Sleep(20 * time.Millisecond)
		}
	}()
	return s
}

// last is the most recent sample, or the zero sample when there is none.
func (s *gatedStartSampler) last() gatedStartSampleResult {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.samples) == 0 {
		return gatedStartSampleResult{}
	}
	return s.samples[len(s.samples)-1]
}

// stop ends the sampling and returns every sample.
func (s *gatedStartSampler) stop() []gatedStartSampleResult {
	s.once.Do(func() { s.cancel(); <-s.done })
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.samples)
}
