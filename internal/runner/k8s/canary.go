// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	k8stypes "k8s.io/apimachinery/pkg/types"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const k8sPollInterval = 200 * time.Millisecond

// Vars, not consts, only so tests can shorten them.
var (
	// canaryWaitTimeout is generous: an image may need a cold pull on a node's first run. It is the
	// boot canary's own budget, apart from a sandbox's start deadlines (WARDYN_SANDBOX_START_TIMEOUT):
	// two phases of it must fit inside the chart's 510s startupProbe, so raising a run's start budget
	// must never move it.
	canaryWaitTimeout = 3 * time.Minute
	// canaryCreateTimeout bounds each create of a canary's pod and policy, and canaryCleanupTimeout
	// each delete: an API server that takes a request and never answers must not hold up the next
	// check or the driver's Close. A create that runs out is a check that cannot tell. The deletes run
	// on a fresh context, so a check cut short still cleans up. A whole canary is at most two phases of
	// canaryWaitTimeout, three creates, three deletes and the one read of the pod's events after a timeout:
	// 2x180 + 3x10 + 3x10 + 10 = 430s, inside the chart's 510s startupProbe.
	canaryCreateTimeout  = 10 * time.Second
	canaryCleanupTimeout = 10 * time.Second
)

// createCanaryObject runs one create on a context bounded by canaryCreateTimeout and by ctx.
func createCanaryObject(ctx context.Context, create func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, canaryCreateTimeout)
	defer cancel()
	return create(ctx)
}

// deleteCanaryObject runs one cleanup delete on its own bounded context.
func deleteCanaryObject(del func(context.Context) error) {
	ctx, cancel := context.WithTimeout(context.Background(), canaryCleanupTimeout)
	defer cancel()
	_ = del(ctx)
}

// canaryVerdict is the boot-time egress canary's outcome.
type canaryVerdict int

const (
	canaryIndeterminate canaryVerdict = iota // non-network failure — never a NetworkPolicy verdict
	canaryEnforced                           // phase B's deny-all blocked the connect: CNI enforces NetworkPolicy
	canaryUnenforced                         // phase B connected DESPITE deny-all: CNI does not enforce NetworkPolicy
	// canaryAcknowledged: phase A failed in the shape an ambient default-deny NetworkPolicy produces, and the
	// operator accepted that via WARDYN_K8S_ACK_AMBIENT_DEFAULT_DENY=1. Phase B is SKIPPED — behind an existing
	// default-deny it could only also exit 1, proving nothing. Never proof of enforcement, only an accepted risk.
	canaryAcknowledged
)

// terminalWaitingReasons are Waiting reasons that never resolve on their own, so an INDETERMINATE verdict can
// return promptly instead of running out canaryWaitTimeout. Not exhaustive; the timeout covers the rest.
// Lives in runner.TerminalWaitingReasons (tagless: the control plane needs it and can't import a k8s-tagged symbol).
var terminalWaitingReasons = runner.TerminalWaitingReasons

// canaryPhaseResult is one canary phase's outcome; err non-nil means indeterminate.
type canaryPhaseResult struct {
	reachedRunning bool
	exitCode       int32
	err            error
}

// canaryTarget is where a canary's pod runs within its namespace. The zero value is the general canary, on
// the nodes the proxy and CC1 runs use. A pinned class's names the class and its RuntimeClass: the pod runs
// under that runtime with the class's scheduling, so it lands on the class's own nodes as its runs do.
type canaryTarget struct {
	class        types.ConfinementClass
	runtimeClass string
}

// runEgressCanary runs the two-phase boot-time canary in ns: phase A (no NetworkPolicy) proves the cluster is
// reachable; phase B (deny-all scoped to the canary pod) proves whether that policy takes effect. Only a
// Running pod's connect outcome is evidence either way — anything else is indeterminate and boot refuses.
func (d *Driver) runEgressCanary(ctx context.Context, ns string) (canaryVerdict, error) {
	return d.runEgressCanaryOn(ctx, ns, canaryTarget{})
}

// runEgressCanaryOn is runEgressCanary with its pods placed by t.
func (d *Driver) runEgressCanaryOn(ctx context.Context, ns string, t canaryTarget) (canaryVerdict, error) {
	a := d.runCanaryPhase(ctx, ns, "phase A (no NetworkPolicy)", false, t)
	if a.err != nil {
		return canaryIndeterminate, fmt.Errorf("egress canary: %w: %w", a.err, errCanaryIndeterminate)
	}
	if !a.reachedRunning || a.exitCode != 0 {
		// Reached RUNNING then exited exactly 1 is the one shape phase A can produce that looks like an
		// ambient default-deny NetworkPolicy rather than a non-network failure; the ack is scoped to it.
		if d.cfg.AckAmbientDefaultDeny && a.reachedRunning && a.exitCode == 1 {
			return canaryAcknowledged, nil
		}
		// SECURITY: phase A applies no NetworkPolicy of its own, so a failure here is indistinguishable from
		// an existing default-deny elsewhere. The remediation must NOT be an allow policy for
		// wardyn.managed=true: allows are additive and both agent and proxy pods carry that label, so it
		// would widen every run past sandbox.go's per-run deny.
		return canaryIndeterminate, fmt.Errorf("egress canary phase A (no NetworkPolicy) did not confirm baseline apiserver "+
			"reachability (reached_running=%v exit_code=%d) — if this namespace already has a default-deny NetworkPolicy from "+
			"elsewhere (unrelated to Wardyn), that is the likely cause: use a namespace with no ambient default-deny, or exempt "+
			"Wardyn's pods from THAT policy's own podSelector (a matchExpressions entry with key wardyn.managed, operator NotIn, "+
			"values [\"true\"]). Do NOT add a separate allow policy for wardyn.managed=true — NetworkPolicy allows are additive "+
			"and both the agent and proxy pods carry that label, so it would widen every sandbox pod's egress past Wardyn's own "+
			"per-run deny+proxy-only rule. If a canary pod reaching Running and exiting exactly 1 IS the expected shape here — "+
			"an ambient default-deny NetworkPolicy the platform already applies, not a Wardyn misconfiguration — set "+
			"WARDYN_K8S_ACK_AMBIENT_DEFAULT_DENY=1 (exact case, exact value \"1\") to acknowledge it and boot anyway: %w",
			a.reachedRunning, a.exitCode, errCanaryIndeterminate)
	}

	b := d.runCanaryPhase(ctx, ns, "phase B (deny-all NetworkPolicy)", true, t)
	if b.err != nil {
		return canaryIndeterminate, fmt.Errorf("egress canary: %w: %w", b.err, errCanaryIndeterminate)
	}
	if !b.reachedRunning {
		return canaryIndeterminate, fmt.Errorf("egress canary phase B (deny-all NetworkPolicy) pod never reached Running: %w", errCanaryIndeterminate)
	}
	switch b.exitCode {
	case 0:
		return canaryUnenforced, nil
	case 1:
		return canaryEnforced, nil
	default:
		// -egress-canary only ever exits 0 or 1; anything else is not evidence of either verdict.
		return canaryIndeterminate, fmt.Errorf("egress canary phase B (deny-all NetworkPolicy) exited %d, neither the expected 0 (connected) nor 1 (blocked): %w", b.exitCode, errCanaryIndeterminate)
	}
}

// runCanaryPhase launches one canary pod (optionally behind a deny-all NetworkPolicy scoped to it), waits
// for a terminal verdict, and cleans up the pod + netpol in every path (defer). denyAll selects phase B; t
// places the pod.
func (d *Driver) runCanaryPhase(ctx context.Context, ns, phaseName string, denyAll bool, t canaryTarget) canaryPhaseResult {
	runID := uuid.New()
	suffix := runID.String()
	podName := "wardyn-egress-canary-" + suffix
	// labelRun carries this invocation's own unique suffix so two wardynd instances booting concurrently
	// don't share a selector — instance A's phase-B deny-all netpol must never match instance B's phase-A pod.
	labels := d.stampRunner(wardynLabels(runID, componentCanary, nil)) // a runner's own, not foreign (§3.4 item 3)

	if denyAll {
		netpolName := "wardyn-egress-canary-netpol-" + suffix
		netpol := &networkingv1.NetworkPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: netpolName, Namespace: ns, Labels: labels},
			Spec: networkingv1.NetworkPolicySpec{
				PodSelector: metav1.LabelSelector{MatchLabels: labels},
				PolicyTypes: []networkingv1.PolicyType{networkingv1.PolicyTypeEgress},
				// Egress left nil: an empty rule set means deny-all outgoing traffic.
			},
		}
		// Registered before the create: a create that times out may still have been stored, and a delete of an
		// object that was never made answers NotFound, which deleteCanaryObject ignores.
		defer deleteCanaryObject(func(ctx context.Context) error {
			return d.clientset.NetworkingV1().NetworkPolicies(ns).Delete(ctx, netpolName, metav1.DeleteOptions{})
		})
		if err := createCanaryObject(ctx, func(ctx context.Context) error {
			_, err := d.clientset.NetworkingV1().NetworkPolicies(ns).Create(ctx, netpol, metav1.CreateOptions{})
			return err
		}); err != nil {
			return canaryPhaseResult{err: fmt.Errorf("%s: create deny-all netpol: %w", phaseName, err)}
		}
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: podName, Namespace: ns},
		Spec: corev1.PodSpec{
			RestartPolicy:                corev1.RestartPolicyNever,
			AutomountServiceAccountToken: boolPtr(false),
			// Same as the sandbox pods: the canary dials the one host:port it was handed, reads no environment.
			EnableServiceLinks: boolPtr(false),
			Containers: []corev1.Container{{
				Name:            canaryContainerName,
				Image:           d.cfg.ProxyImage,
				Args:            []string{"-egress-canary", d.apiserverHostPort},
				SecurityContext: restrictedSecurityContext(),
				Resources:       canaryResources(),
			}},
		},
	}
	if d.cfg.ImagePullSecret != "" {
		pod.Spec.ImagePullSecrets = []corev1.LocalObjectReference{{Name: d.cfg.ImagePullSecret}}
	}
	// Same placement as the run pods: the canary must prove enforcement on the nodes runs use.
	d.placement.apply(pod, runID, componentCanary, nil)
	pod.Labels = d.stampRunner(pod.Labels)
	wait, sandboxGrace := canaryWaitTimeout, time.Duration(0)
	if t.runtimeClass != "" {
		// A class's runs take its RuntimeClass, and with it the class's node selector and tolerations. The
		// API server's RuntimeClass admission adds those to the pod; they are set here as it sets them too, so
		// the pod's spec names the class's nodes itself.
		pod.Spec.RuntimeClassName = &t.runtimeClass
		pod.Spec.Containers[0].Resources = classCanaryResources()
		admitted, err := d.runtimeClassAdmitted(ctx, pod)
		if err != nil {
			return canaryPhaseResult{err: fmt.Errorf("%s: %w", phaseName, err)}
		}
		pod.Spec.NodeSelector, pod.Spec.Tolerations = admitted.Spec.NodeSelector, admitted.Spec.Tolerations
		wait, sandboxGrace = classCanaryWaitTimeout, classCanarySandboxGrace
	}
	defer deleteCanaryObject(func(ctx context.Context) error { // before the create, as for the policy
		return d.clientset.CoreV1().Pods(ns).Delete(ctx, podName, metav1.DeleteOptions{})
	})
	var uid k8stypes.UID
	if err := createCanaryObject(ctx, func(ctx context.Context) error {
		created, err := d.clientset.CoreV1().Pods(ns).Create(ctx, pod, metav1.CreateOptions{})
		if err == nil {
			uid = created.UID
		}
		return err
	}); err != nil {
		return canaryPhaseResult{err: fmt.Errorf("%s: create canary pod: %w", phaseName, err)}
	}

	reached, code, err := d.waitCanaryTerminal(ctx, ns, podName, uid, wait, sandboxGrace)
	if err != nil {
		// A runtime that cannot create the pod's sandbox leaves it in ContainerCreating while the kubelet retries; its
		// reason names the cause. It only words a failure the wait already decided: an event never decides a verdict.
		if !reached && errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			if reason := d.probeSandboxFailure(ctx, ns, podName, uid); reason != "" {
				err = fmt.Errorf("the canary pod could not start; the cluster reported FailedCreatePodSandBox: %s; %w", reason, err)
			}
		}
		return canaryPhaseResult{reachedRunning: reached, err: fmt.Errorf("%s: %w", phaseName, err)}
	}
	return canaryPhaseResult{reachedRunning: reached, exitCode: code}
}

// classCanarySandboxGrace is how long a class canary pod may go on failing to get a sandbox before the wait ends
// early (see waitCanaryTerminal).
const classCanarySandboxGrace = time.Minute

// sandboxProbeEvery spaces the reads of the pod's events while it waits, so a stuck pod costs a read every few
// seconds and not one per poll.
const sandboxProbeEvery = 5 * time.Second

// sandboxFailureFresh is how long ago the cluster's report of the failure may last have advanced for it to count
// as recurring.
const sandboxFailureFresh = 30 * time.Second

// sandboxFailure is the newest FailedCreatePodSandBox event for a pod: how many times the cluster says it
// happened, and when it last did.
type sandboxFailure struct {
	count int32
	last  time.Time
}

// newestSandboxFailure reads the newest FailedCreatePodSandBox event the cluster reports for the pod, matched by
// kind, name, UID and reason as probeSandboxFailure does (a fake or a proxying apiserver may ignore the selector,
// and anything with events: create can write one). ok is false when there is none.
func (d *Driver) newestSandboxFailure(ctx context.Context, ns, pod string, uid k8stypes.UID) (f sandboxFailure, ok bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	sel := fields.Set{"involvedObject.kind": "Pod", "involvedObject.name": pod, "involvedObject.uid": string(uid), "reason": "FailedCreatePodSandBox"}.AsSelector().String()
	evs, err := d.clientset.CoreV1().Events(ns).List(ctx, metav1.ListOptions{FieldSelector: sel})
	if err != nil {
		return f, false, err
	}
	for i := range evs.Items {
		e := &evs.Items[i]
		if e.InvolvedObject.Kind != "Pod" || e.InvolvedObject.Name != pod || e.InvolvedObject.UID != uid || e.Reason != "FailedCreatePodSandBox" {
			continue
		}
		at, n := eventTime(*e), e.Count
		if e.Series != nil {
			n = e.Series.Count
		}
		if !ok || !at.Before(f.last) {
			f, ok = sandboxFailure{count: n, last: at}, true
		}
	}
	return f, ok, nil
}

// sandboxWatch decides when a failure to create a pod's sandbox is recurring. The cluster keeps an event for about
// an hour, so one that is there proves nothing: only one that keeps advancing (its count or its last time) does.
// It reads d.now's times, never the event's own, so a kubelet's clock does not matter.
type sandboxWatch struct {
	first, lastAdvance time.Time // first sighting; the read that last saw the failure advance
	prev               sandboxFailure
	advances           int
}

// observe takes one read at time at (f, ok, readErr as newestSandboxFailure gave them) and reports whether the
// failure has recurred for at least grace: first seen that long ago, advanced at least twice since, and advanced
// last no more than sandboxFailureFresh ago. No event, a read error, or no advance for longer than
// sandboxFailureFresh starts the count again.
func (w *sandboxWatch) observe(at time.Time, f sandboxFailure, ok bool, readErr error, grace time.Duration) bool {
	if readErr != nil || !ok {
		*w = sandboxWatch{}
		return false
	}
	if !w.first.IsZero() {
		ref := w.lastAdvance
		if ref.IsZero() {
			ref = w.first
		}
		if at.Sub(ref) > sandboxFailureFresh {
			*w = sandboxWatch{} // gone quiet: a failure the kubelet has stopped reporting, not one that recurs
		}
	}
	if w.first.IsZero() {
		*w = sandboxWatch{first: at, prev: f}
		return false
	}
	if f.count > w.prev.count || f.last.After(w.prev.last) {
		w.advances++
		w.lastAdvance = at
	}
	w.prev = f
	return at.Sub(w.first) >= grace && w.advances >= 2 && at.Sub(w.lastAdvance) <= sandboxFailureFresh
}

// waitCanaryTerminal polls until the canary container Terminates (returns its exit code) or hits a
// fast-path terminal Waiting reason (returns an error), bounded by timeout.
//
// With sandboxGrace > 0 it also ends early, as an error, when the cluster keeps reporting FailedCreatePodSandBox for
// the pod (uid): first reported at least sandboxGrace ago by d.now, advanced at least twice since, and advanced last
// within sandboxFailureFresh, with the pod still not Running and holding no pod IP (sandboxWatch). The check is then
// reported indeterminate, and the next check retries. The pod Running, a pod IP, a read error, or a report that stops
// advancing starts the count again, and events the kubelet stops updating leave the timeout to end the wait. The wait
// only ends sooner: like the timeout it decides no verdict, since an event is no evidence.
func (d *Driver) waitCanaryTerminal(ctx context.Context, ns, podName string, uid k8stypes.UID, timeout, sandboxGrace time.Duration) (reachedRunning bool, exitCode int32, err error) {
	b := d.podBell(ns, podName)
	defer b.stop()
	var watch sandboxWatch
	var lastProbe time.Time
	pollErr := pollUntil(ctx, b, k8sPollInterval, timeout, func(pollCtx context.Context) (bool, error) {
		pod, gerr := d.clientset.CoreV1().Pods(ns).Get(pollCtx, podName, metav1.GetOptions{})
		if gerr != nil {
			return false, gerr
		}
		for _, cs := range pod.Status.ContainerStatuses {
			if cs.Name != canaryContainerName {
				continue
			}
			if cs.State.Running != nil {
				reachedRunning = true
				return false, nil
			}
			if t := cs.State.Terminated; t != nil {
				reachedRunning = true
				exitCode = t.ExitCode
				return true, nil
			}
			if w := cs.State.Waiting; w != nil && terminalWaitingReasons[w.Reason] {
				return false, fmt.Errorf("canary container stuck waiting (%s): %s", w.Reason, w.Message)
			}
		}
		if sandboxGrace <= 0 || reachedRunning || uid == "" {
			return false, nil
		}
		if pod.Status.PodIP != "" { // the sandbox exists
			watch = sandboxWatch{}
			return false, nil
		}
		at := d.now()
		if !lastProbe.IsZero() && at.Sub(lastProbe) < sandboxProbeEvery {
			return false, nil
		}
		lastProbe = at
		f, ok, rerr := d.newestSandboxFailure(pollCtx, ns, podName, uid)
		if !watch.observe(at, f, ok, rerr, sandboxGrace) {
			return false, nil
		}
		reason := d.probeSandboxFailure(pollCtx, ns, podName, uid) // the message to quote
		if reason == "" {
			watch = sandboxWatch{}
			return false, nil
		}
		// The pod was read before the event reads: read it again, so a pod that started (or was replaced) in between
		// is left to the next poll instead of ending the wait.
		if cur, cerr := d.clientset.CoreV1().Pods(ns).Get(pollCtx, podName, metav1.GetOptions{}); cerr != nil || !canaryStillWithoutSandbox(cur, uid) {
			watch = sandboxWatch{}
			return false, nil
		}
		return false, fmt.Errorf("the canary pod could not start; the cluster keeps reporting FailedCreatePodSandBox for it (first seen %s ago, last %s ago) and the pod is not running, "+
			"so the wait ended early: %s — the pod's sandbox was not created: check the RuntimeClass's handler and overhead and its nodes' capacity, or the pod network (CNI) setup on them",
			at.Sub(watch.first).Round(time.Second), at.Sub(watch.lastAdvance).Round(time.Second), reason)
	})
	if pollErr != nil {
		// Name the remedy on timeout — "timed out" alone gives an operator nothing to act on.
		if errors.Is(pollErr, context.DeadlineExceeded) {
			return reachedRunning, 0, fmt.Errorf("timed out after %s waiting for the canary pod to reach a terminal state (reached_running=%v) — "+
				"pre-pull the wardyn-proxy image onto this cluster's nodes, or check scheduling capacity (node resources, taints/tolerations), or a node selector or required node affinity that no node satisfies (a runner pins kubernetes.io/arch to its --arch; an affinity naming the other arch leaves every pod Pending), "+
				"or a pod sandbox the runtime would not create (FailedCreatePodSandBox in the pod's events): %w",
				timeout, reachedRunning, pollErr)
		}
		return reachedRunning, 0, pollErr
	}
	return reachedRunning, exitCode, nil
}

// canaryStillWithoutSandbox reports whether pod is still the canary pod uid with no pod IP and its canary container
// neither running nor terminated.
func canaryStillWithoutSandbox(pod *corev1.Pod, uid k8stypes.UID) bool {
	if pod.UID != uid || pod.Status.PodIP != "" {
		return false
	}
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name == canaryContainerName && (cs.State.Running != nil || cs.State.Terminated != nil) {
			return false
		}
	}
	return true
}

// canaryResources: the canary only dials a TCP socket and exits, so a minimal fixed footprint suffices.
func canaryResources() corev1.ResourceRequirements {
	list := corev1.ResourceList{
		corev1.ResourceCPU:    *resource.NewMilliQuantity(50, resource.DecimalSI),
		corev1.ResourceMemory: *resource.NewQuantity(32*1024*1024, resource.BinarySI),
	}
	return corev1.ResourceRequirements{Requests: list, Limits: list}
}

// classCanaryResources sizes a pinned class's canary as the smallest agent the driver keeps, requests equal to
// limits. A VM runtime may size its guest from the pod's limits, and AKS's kata-vm-isolation boots no guest under
// 128 MiB, so canaryResources' 32 MiB withdrew the class for the canary's own size. The RuntimeClass's overhead is
// the API server's to add at admission: a pod that already sets spec.overhead is refused.
func classCanaryResources() corev1.ResourceRequirements {
	list := func() corev1.ResourceList {
		return corev1.ResourceList{
			corev1.ResourceCPU:    *resource.NewMilliQuantity(agentFloorCPUMillis, resource.DecimalSI),
			corev1.ResourceMemory: *resource.NewQuantity(agentFloorMemoryMiB*1024*1024, resource.BinarySI),
		}
	}
	return corev1.ResourceRequirements{Requests: list(), Limits: list()}
}
