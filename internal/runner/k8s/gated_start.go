// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

// A held start (runner.SandboxSpec.GateAgent): the agent pod is created with a scheduling gate, so no
// container in it runs until the control plane releases it after the run's proxy confirmed its policy.
// The pod exists before its ref is published, so any teardown deletes it. The release is a patch that
// tests the pod's identity, which any delete defeats, and it leaves the releasing policy generation in
// the pod's gate annotation.

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	authzv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const (
	// readbackGate is the scheduling gate a held agent pod is created with; the release removes it.
	readbackGate = "wardyn.dev/readback"
	// gateAnnotation records the hold in the pod itself: gateHeld at create, gateReleasedPrefix and the
	// policy generation at release, written in the same patch that removes the gate.
	gateAnnotation     = "wardyn.dev/readback-gate"
	gateHeld           = "held"
	gateReleasedPrefix = "released-"
	// gateHoldSlack is how long past its start budget a held pod may wait for its release.
	gateHoldSlack = 90 * time.Second
	// gateFailTimeout bounds the teardown of a held pod after a failure, whatever the caller's context.
	gateFailTimeout = 30 * time.Second
	// gateReadBound bounds the one fresh read after a create or a release whose answer did not arrive.
	gateReadBound = 5 * time.Second
)

// heldPod is the cleanup identity of an agent pod this process created held. Every field but the
// three flags is set once, at the create, before the entry is stored in Driver.gates; pausedAt is set
// before the sandbox is returned. The entry stays stored until a teardown that used it completes, or
// the start is reported. An entry with no UID (gatedHoldName) is never stored.
type heldPod struct {
	ns, name, uid string
	// initImages and images are the create response's containers, in order, as containerImages lists them.
	initImages, images []string
	claims             []k8stypes.UID
	clock              *startClock
	pausedAt           time.Time
	runtimeClassName   string
	runtimeHandler     string
	extras             []string
	extraPods          []extraPod // proxied extras' pods, held with this one

	mu sync.Mutex
	// released: a patch of this process applied. patchUnknown: a patch was sent whose outcome is
	// unknown. ending: a teardown of this pod has begun.
	released, patchUnknown, ending bool
}

// beginTeardown marks that a teardown of the pod has begun; a release in flight finishes first.
func (e *heldPod) beginTeardown() {
	e.mu.Lock()
	e.ending = true
	e.mu.Unlock()
}

// createdPod is the created pod's identity, which teardown deletes by name under its UID; nil with no UID.
func (e *heldPod) createdPod() *corev1.Pod {
	if e.uid == "" {
		return nil
	}
	return &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Namespace: e.ns, Name: e.name, UID: k8stypes.UID(e.uid)}}
}

// completed removes the entry once a teardown that used it returned nil, and ends the held pod's
// node-evidence bracket (runner mode) after any teardown that used it. Nil-safe for a run with no entry.
func (e *heldPod) completed(d *Driver, runID uuid.UUID, err error) error {
	if e == nil {
		return err
	}
	d.brackets.Delete(e.name)
	if err == nil {
		d.gates.CompareAndDelete(runID, e)
	}
	return err
}

// failGated tears down a held run after a failure in its create, release or start, through its entry
// and on a bound of its own that the caller's cancellation does not cut. It leaves the entry stored:
// only a teardown that completed removes it.
func (d *Driver) failGated(ctx context.Context, runID uuid.UUID, e *heldPod) error {
	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), gateFailTimeout)
	defer cancel()
	zero := int64(0)
	return d.teardownRunHeld(fctx, runID, nil, e, &zero)
}

// gatedHoldName is the teardown identity of a held start before its agent pod exists: the agent's name
// only, so a rollback deletes only this attempt's own objects and keeps whatever already holds that name,
// and its NetworkPolicies while a pod with the run's label survives.
func gatedHoldName(ns string, runID uuid.UUID) *heldPod {
	return &heldPod{ns: ns, name: agentPodName(runID)}
}

// teardownRunnerKeepingName is a runner's rollback of a held start that made no agent pod (an entry with
// no UID, gatedHoldName). It is teardownRunner without the agent's containment: no pod at the agent's
// name is ever adopted or deleted, whenever it is seen. The proxy this start made is contained as
// teardownRunner contains it, first, so a read that fails after it still leaves the proxy contained. A
// pod at the agent's name, or any pod with the run's and this runner's labels, keeps the Secret and the
// NetworkPolicies, and the rollback answers an error.
func (d *Driver) teardownRunnerKeepingName(ctx context.Context, runID uuid.UUID, e *heldPod, grace *int64) error {
	const held = "k8s: teardown of run %s held, NetworkPolicies kept: %w"
	bound := teardownWaitFor(grace)
	done, perr := d.containPod(ctx, runID, componentProxy, proxyPodName(runID), grace, bound, true)
	if !done {
		if _, err := d.mutate(runID, func(ev *runEvidence) (bool, error) {
			changed := !ev.Hold
			ev.Hold = true
			return changed, nil
		}); err != nil {
			return err
		}
		if perr == nil {
			return fmt.Errorf(held, runID, errTerminationUnknown)
		}
		return stillStopping(ctx, fmt.Errorf(held, runID, perr))
	}
	switch _, err := d.clientset.CoreV1().Pods(e.ns).Get(ctx, e.name, metav1.GetOptions{}); {
	case err == nil:
		return fmt.Errorf(held, runID, fmt.Errorf("pod %s is not this start's, and is kept", e.name))
	case !isNotFound(err):
		return fmt.Errorf("k8s: teardown: read the pod at the agent's name: %w", err)
	}
	listOpts := metav1.ListOptions{LabelSelector: labelRun + "=" + runID.String() + "," + runner.LabelRunnerID + "=" + d.cfg.RunnerID}
	if err := d.waitPodsGone(ctx, e.ns, listOpts, bound); err != nil {
		return fmt.Errorf("k8s: teardown: waiting for pods to go before dropping NetworkPolicies: %w", err)
	}
	if err := d.clientset.CoreV1().Secrets(e.ns).DeleteCollection(ctx, metav1.DeleteOptions{}, listOpts); err != nil && !isNotFound(err) {
		return fmt.Errorf("k8s: teardown: delete secrets: %w", err)
	}
	if err := d.clientset.NetworkingV1().NetworkPolicies(e.ns).DeleteCollection(ctx, metav1.DeleteOptions{}, listOpts); err != nil && !isNotFound(err) {
		return fmt.Errorf("k8s: teardown: delete network policies: %w", err)
	}
	d.runNamespaces.Delete(runID)
	return nil
}

// heldCreate is the create's state a held agent pod's entry records: CreateSandbox's locals.
type heldCreate struct {
	clock            *startClock
	ns               string
	spec             runner.SandboxSpec
	pod              *corev1.Pod
	claims           []k8stypes.UID
	runtimeClassName string
	runtimeHandler   string
	extraPods        []extraPod
}

// newHeldPod is the entry of pod, the held agent pod as the API server answered it.
func newHeldPod(hc heldCreate, pod *corev1.Pod) *heldPod {
	return &heldPod{
		ns: cmp.Or(pod.Namespace, hc.ns), name: cmp.Or(pod.Name, hc.pod.Name), uid: string(pod.UID),
		initImages: containerImages(pod.Spec.InitContainers), images: containerImages(pod.Spec.Containers),
		claims: hc.claims, clock: hc.clock, runtimeClassName: hc.runtimeClassName, runtimeHandler: hc.runtimeHandler,
		extras: extraNames(hc.spec.Containers), extraPods: hc.extraPods,
	}
}

// extraNames lists the names of the extra containers in the agent's pod, in order: a proxied extra has a pod of its own.
func extraNames(extras []runner.ExtraContainer) []string {
	out := make([]string, 0, len(extras))
	for _, c := range extras {
		if !c.Proxied() {
			out = append(out, c.Name)
		}
	}
	return out
}

// Vars, not consts, only so tests can shorten them.
var (
	// gatedStartTTL is how often the loop reads again whether this cluster can hold an agent pod: a grant or
	// revocation of pods: patch, a cluster upgrade or a backend change shows within it, with no restart.
	gatedStartTTL = 30 * time.Second
	// gatedStartReadBound bounds one read: the version read and every access review.
	gatedStartReadBound = 5 * time.Second
)

// gatedStartAnswer is the last answer to gatedStartRefusal: reason "" means a held start is possible. gen counts
// stores and invalidations, so a read that started before an invalidation never replaces it. mu is held only to copy
// or replace the fields, never across a network call.
type gatedStartAnswer struct {
	mu     sync.Mutex
	gen    uint64
	read   bool // false until the first read or invalidation stores an answer
	reason string
}

// gatedStartReason is the last answer to gatedStartRefusal, "" when a held start is possible. It never waits on
// the network. An answer not yet read refuses.
func (d *Driver) gatedStartReason() string {
	d.gated.mu.Lock()
	defer d.gated.mu.Unlock()
	if !d.gated.read {
		return "the cluster has not been checked yet"
	}
	return d.gated.reason
}

// refreshGatedStart reads gatedStartRefusal once, bounded by gatedStartReadBound, and stores the answer. A read cut
// short by ctx is no evidence and stores nothing; neither does a read that an invalidation overtook.
func (d *Driver) refreshGatedStart(ctx context.Context) {
	d.gated.mu.Lock()
	gen0 := d.gated.gen
	d.gated.mu.Unlock()

	rctx, cancel := context.WithTimeout(ctx, gatedStartReadBound)
	next := d.gatedStartRefusal(rctx)
	cancel()
	if ctx.Err() != nil {
		return
	}

	d.gated.mu.Lock()
	if d.gated.gen != gen0 {
		d.gated.mu.Unlock()
		return
	}
	prev, first := d.gated.reason, !d.gated.read
	d.gated.reason, d.gated.read = next, true
	d.gated.gen++
	d.gated.mu.Unlock()
	d.gatedChanged(prev, next, first)
}

// invalidateGatedStart marks the answer refused at once, with reason; a read already in flight is discarded.
func (d *Driver) invalidateGatedStart(reason string) {
	d.gated.mu.Lock()
	prev := d.gated.reason
	d.gated.reason, d.gated.read = reason, true
	d.gated.gen++
	d.gated.mu.Unlock()
	d.gatedChanged(prev, reason, false)
}

// gatedChanged logs a change of answer and, past the first read, tells the hook that a held start became possible
// or impossible. It runs outside the lock; the hook must not block.
func (d *Driver) gatedChanged(prev, next string, first bool) {
	switch {
	case first && next != "":
		slog.Info("wardynd: k8s substrate: runs with extra containers cannot be held for the policy readback here: " + next)
	case !first && prev == "" && next != "":
		slog.Warn("wardynd: k8s substrate: runs with extra containers can no longer be held for the policy readback: " + next)
	case !first && prev != "" && next == "":
		slog.Info("wardynd: k8s substrate: runs with extra containers can now be held for the policy readback")
	}
	if !first && (prev == "") != (next == "") {
		if f := d.netPolChanged.Load(); f != nil {
			(*f)()
		}
	}
}

// startGatedRecheck starts the loop that reads the answer again each gatedStartTTL. Close ends it. It is its own
// goroutine, so a slow canary never delays it.
func (d *Driver) startGatedRecheck() {
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	d.stopGated = func() {
		cancel()
		<-done
	}
	interval := gatedStartTTL
	go func() {
		defer close(done)
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				d.refreshGatedStart(ctx)
			}
		}
	}()
}

// gatedStartRefusal is why this cluster cannot hold an agent pod, or "": the agent-sandbox backend is off,
// Kubernetes is 1.30 or later (scheduling gates), and this service account may patch pods in every runs
// namespace. A runner reviews it too: its boot check is not a live one.
func (d *Driver) gatedStartRefusal(ctx context.Context) string {
	if d.cfg.AgentSandbox {
		return "the agent-sandbox backend is on"
	}
	v, err := discovery.ToDiscoveryInterfaceWithContext(d.clientset.Discovery()).ServerVersionWithContext(ctx)
	if err != nil {
		return "could not read the Kubernetes version: " + err.Error()
	}
	if minor, merr := strconv.Atoi(strings.TrimSuffix(v.Minor, "+")); v.Major != "1" || merr != nil || minor < 30 {
		return fmt.Sprintf("Kubernetes %s.%s is not 1.30 or later", v.Major, v.Minor)
	}
	for _, ns := range d.cfg.Namespaces {
		ra := &authzv1.ResourceAttributes{Namespace: ns, Verb: "patch", Resource: "pods"}
		review := &authzv1.SelfSubjectAccessReview{Spec: authzv1.SelfSubjectAccessReviewSpec{ResourceAttributes: ra}}
		got, err := d.clientset.AuthorizationV1().SelfSubjectAccessReviews().Create(ctx, review, metav1.CreateOptions{})
		if err != nil {
			return fmt.Sprintf("could not review the permission to patch pods in %q: %v", ns, err)
		}
		if !got.Status.Allowed {
			return fmt.Sprintf("this service account may not patch pods in %q", ns)
		}
	}
	return ""
}

// holdPod makes pod a held pod: the readback gate and the hold annotation, as the agent's and its extras' create sets them.
func holdPod(pod *corev1.Pod) {
	pod.Spec.SchedulingGates = []corev1.PodSchedulingGate{{Name: readbackGate}}
	if pod.Annotations == nil {
		pod.Annotations = map[string]string{}
	}
	pod.Annotations[gateAnnotation] = gateHeld
}

// createHeldAgent creates hc.pod held. A dry run comes first, so admission's answer is checked before any
// agent pod exists; then the real create, whose entry is stored from the answer before the answer is
// checked, so every teardown in this process finds it. fail is the create's closure for a held start
// (gatedHoldName), for a failure before the entry exists. Every error is returned after its cleanup.
func (d *Driver) createHeldAgent(ctx context.Context, hc heldCreate, fail func(error) (runner.Sandbox, error)) (*heldPod, error) {
	pod := hc.pod
	holdPod(pod)
	dry, err := d.clientset.CoreV1().Pods(pod.Namespace).Create(ctx, pod, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
	if err == nil {
		err = gateHeldAt(dry, false)
	}
	if err != nil {
		_, err = fail(fmt.Errorf("k8s: create agent pod held (dry run): %w", err))
		return nil, err
	}
	created, err := d.createPod(ctx, hc.spec.RunID, componentAgent, pod)
	switch {
	case err != nil && ungateRefused(err): // a definite refusal: no agent pod was made
		_, err = fail(fmt.Errorf("k8s: create agent pod: %w", err))
		return nil, err
	case err != nil:
		return nil, d.ambiguousHeldCreate(ctx, hc, fmt.Errorf("k8s: create agent pod: %w", err))
	case created.UID == "":
		return nil, d.ambiguousHeldCreate(ctx, hc, errors.New("k8s: create agent pod: the API server answered no UID"))
	}
	e := newHeldPod(hc, created)
	d.gates.Store(hc.spec.RunID, e)
	if err := gateHeldAt(created, true); err != nil {
		_, err = d.gatedFail(ctx, hc.spec.RunID, e)(err)
		return nil, err
	}
	return e, nil
}

// ambiguousHeldCreate is a create whose fate is not known. A pod read back as this run's held agent pod is
// recorded and torn down by its UID. Anything else deletes nothing: a create still in flight may commit
// later, and the orphan sweep reclaims the run's objects, that pod among them, once the run is terminal.
func (d *Driver) ambiguousHeldCreate(ctx context.Context, hc heldCreate, createErr error) error {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), gateReadBound)
	defer cancel()
	got, err := d.readPod(rctx, hc.ns, hc.pod.Name)
	if err != nil || got.UID == "" || !hasAgentLabels(got.Labels, hc.spec.RunID) || got.Annotations[gateAnnotation] != gateHeld {
		return createErr
	}
	e := newHeldPod(hc, got)
	d.gates.Store(hc.spec.RunID, e)
	_, err = d.gatedFail(ctx, hc.spec.RunID, e)(createErr)
	return err
}

// gatedFail is a held start's failure closure: failGated, logged as the create's own rollback is. ctx is
// the create's; failGated keeps its values and drops its cancellation, under gateFailTimeout.
func (d *Driver) gatedFail(ctx context.Context, runID uuid.UUID, e *heldPod) func(error) (runner.Sandbox, error) {
	return func(err error) (runner.Sandbox, error) {
		if terr := d.failGated(ctx, runID, e); terr != nil {
			slog.Error("wardynd: k8s substrate: CreateSandbox rollback failed to fully tear down a partially-created sandbox",
				slog.String("run_id", runID.String()), slog.String("create_err", err.Error()), slog.String("teardown_err", terr.Error()))
		}
		return runner.Sandbox{}, err
	}
}

// heldSandbox is CreateSandbox's answer for a held agent pod: its UID, no Where, and no wait on the agent
// or its extras, which start only after the release. The start clock pauses here until the release.
func (d *Driver) heldSandbox(spec runner.SandboxSpec, e *heldPod, enforced types.ConfinementClass, runtimeHandler, proxySHA, proxyIP, proxyOnly string) (runner.Sandbox, error) {
	if spec.ExecOutput != nil {
		d.execOutputs.Store(agentPodName(spec.RunID), spec.ExecOutput)
	}
	sb := podSandbox(spec, enforced, runtimeHandler, proxySHA, proxyIP)
	if spec.ProxyConfig.NoNetwork {
		sb.NoNetworkProxyOnly = cmp.Or(proxyOnly, noNetworkPodEnforced)
	}
	sb.GateUID = e.uid
	e.pausedAt = e.clock.now()
	return sb, nil
}

// gateHeldAt checks an answer to the held agent pod's create: exactly the readback gate, the held
// annotation and no node; for the real create also a UID and a phase not past Pending. A container
// admission added is accepted: it is held with the rest, and the entry records it. A dry run that fails
// made no pod, so that run did not start; a real create that fails may have, before Wardyn read it.
func gateHeldAt(pod *corev1.Pod, created bool) error { return gateHeldOf(pod, created, "agent pod") }

// gateHeldOf is gateHeldAt for the pod that subject names in the failure's text.
func gateHeldOf(pod *corev1.Pod, created bool, subject string) error {
	var what string
	switch {
	case len(pod.Spec.SchedulingGates) != 1 || pod.Spec.SchedulingGates[0].Name != readbackGate:
		what = "spec.schedulingGates"
	case pod.Annotations[gateAnnotation] != gateHeld:
		what = "metadata.annotations"
	case pod.Spec.NodeName != "":
		what = "spec.nodeName"
	case created && pod.UID == "":
		what = "metadata.uid"
	case created && pod.Status.Phase != "" && pod.Status.Phase != corev1.PodPending:
		what = "status.phase"
	default:
		return nil
	}
	if !created {
		return fmt.Errorf("k8s: %s: this run did not start: the cluster's admission would not keep its pod held for Wardyn's policy check (%s), so Wardyn did not create it. Ask your administrator", subject, what)
	}
	return fmt.Errorf("k8s: %s: the cluster did not keep this run's pod held for Wardyn's policy check (%s), so it may have started before Wardyn checked it. Wardyn tried to remove it. Ask your administrator", subject, what)
}

// gateStateOf is Status's GateState: "held" or "released" from the pod's gate annotation, else "".
func gateStateOf(pod *corev1.Pod) string {
	v := pod.Annotations[gateAnnotation]
	switch {
	case v == gateHeld:
		return "held"
	case strings.HasPrefix(v, gateReleasedPrefix):
		return "released"
	}
	return ""
}

// waitAgentContainers waits for the agent pod's main container, then each extra container, to run.
func (d *Driver) waitAgentContainers(ctx context.Context, clock *startClock, ns string, runID uuid.UUID, extras []string, onWaiting func(string)) error {
	if err := d.waitContainerRunning(ctx, clock, ns, agentPodName(runID), mainContainerName, onWaiting); err != nil {
		return fmt.Errorf("k8s: agent pod's main container never started: %w", err)
	}
	for _, name := range extras {
		if err := d.waitContainerRunning(ctx, clock, ns, agentPodName(runID), name, onWaiting); err != nil {
			return fmt.Errorf("k8s: extra container %q never started: %w", name, err)
		}
	}
	return nil
}
