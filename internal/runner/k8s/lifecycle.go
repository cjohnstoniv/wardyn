// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/util/wait"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Status reports the sandbox (agent pod) lifecycle state. With the agent-sandbox backend on, every
// Status read first checks that the pod is still the one Wardyn admitted (agentPodReplaced). That
// check is not a time bound: a pod replaced or changed between reads fails the run at the next read,
// which for a run being watched is its watcher's next probe (reconcileWatch's interval, or each poll
// of Wait while the completion watcher waits on the agent).
func (d *Driver) Status(ctx context.Context, ref string) (runner.Status, error) {
	ns, err := d.refNamespace(ctx, ref)
	if err != nil {
		return runner.Status{}, fmt.Errorf("k8s: status: %w", err)
	}
	pod, err := d.clientset.CoreV1().Pods(ns).Get(ctx, ref, metav1.GetOptions{})
	if err != nil {
		if isNotFound(err) {
			// A governed run has no agent pod. A failed read of the governed namespaces is an error, never "not found".
			if runID, perr := runIDFromAgentPodName(ref); perr == nil && len(d.cfg.AdoptionNamespaces) > 0 {
				gns, adopted, lerr := d.adoptedNamespace(ctx, runID)
				if lerr != nil {
					return runner.Status{}, fmt.Errorf("k8s: status: %w", lerr)
				}
				if adopted {
					return d.adoptedStatus(ctx, gns, runID)
				}
			}
			return runner.Status{State: types.RunStopped, Message: "sandbox not found"}, nil
		}
		return runner.Status{}, fmt.Errorf("k8s: status: get pod: %w", err)
	}
	st, err := d.podStatus(ctx, ns, pod)
	if err != nil {
		return runner.Status{}, err
	}
	st.GateState = gateStateOf(pod) // on the kept, replaced and plain answers alike
	return st, nil
}

// podStatus is Status's answer for the pod it read: a kept run's, a replaced pod's, or the pod's own.
func (d *Driver) podStatus(ctx context.Context, ns string, pod *corev1.Pod) (runner.Status, error) {
	kept, isKept, err := d.keptPodStatus(ctx, ns, pod)
	if err != nil {
		return runner.Status{}, fmt.Errorf("k8s: status: %w", err)
	}
	if isKept {
		return kept, nil
	}
	st, replaced, err := d.replacedPodStatus(ctx, ns, pod)
	if err != nil {
		return runner.Status{}, fmt.Errorf("k8s: status: %w", err)
	}
	if replaced {
		return st, nil
	}
	return statusFromPod(pod), nil
}

// agentPodReplacedMessage is what the run's person reads when the agent-sandbox backend finds the
// run's pod is no longer the one Wardyn admitted.
const agentPodReplacedMessage = "This run ended: its pod was replaced outside Wardyn, and Wardyn does not start a replacement. Files on your drives are kept. Start a new run."

// replacedPodStatus is the failed status of a pod agentPodReplaced finds replaced; replaced is false
// otherwise, and always with the backend off, which reads nothing more.
func (d *Driver) replacedPodStatus(ctx context.Context, ns string, pod *corev1.Pod) (st runner.Status, replaced bool, err error) {
	if !d.cfg.AgentSandbox {
		return runner.Status{}, false, nil
	}
	if replaced, _, err = d.agentPodReplaced(ctx, ns, pod); err != nil || !replaced {
		return runner.Status{}, false, err
	}
	return runner.Status{State: types.RunFailed, Message: agentPodReplacedMessage, FailureHint: agentPodReplacedMessage}, true, nil
}

// agentPodReplaced reports whether pod is no longer the one the agent-sandbox backend admitted: it
// carries a scheduling gate (gates can only be removed, and CreateSandbox removed them all, so a gated
// pod is one the controller made again from the template), a label the run's NetworkPolicies select
// is missing or changed (an unselected pod is default-allow), or a container or init container runs
// an image other than the one the run's Sandbox template asked for, or the Sandbox's spec changed after
// create (sandboxSpecChanged), or the pod's controlling owner is not the Sandbox of that name now there
// (by UID: a Sandbox deleted with the orphan policy and made again under the same name starts again at
// generation 1), or the Sandbox is being deleted or gone (deleting is then true too).
// The selected labels come from the run id, never from the Sandbox, whose template labels the
// controller copies onto the live pod.
//
// A Sandbox being deleted or gone is not trusted: a finalizer can hold a deletion, with the pod
// running, for as long as it likes, and setting its deletion time adds one to its generation, so the
// generation can no longer tell; a Sandbox deleted with the orphan policy leaves its pod running with
// nothing to compare its images with. Wardyn's own teardown ends the run before it deletes the
// Sandbox, so only a run something else deleted it under reads ended by it.
func (d *Driver) agentPodReplaced(ctx context.Context, ns string, pod *corev1.Pod) (replaced, deleting bool, err error) {
	runID, err := runIDFromAgentPodName(pod.Name)
	if err != nil {
		return false, false, err
	}
	if agentPodGated(pod) || !hasAgentLabels(pod.Labels, runID) {
		return true, false, nil
	}
	sb, err := d.dynamic.Resource(sandboxesGVR).Namespace(ns).Get(ctx, pod.Name, metav1.GetOptions{})
	if err != nil && !isNotFound(err) {
		return false, false, fmt.Errorf("read agent sandbox: %w", err)
	}
	if err != nil || sb.GetDeletionTimestamp() != nil {
		return true, true, nil
	}
	if owner := metav1.GetControllerOf(pod); owner == nil || owner.Kind != "Sandbox" || owner.UID != sb.GetUID() {
		return true, false, nil
	}
	if sandboxSpecChanged(sb) {
		return true, false, nil
	}
	return !slices.Equal(containerImages(pod.Spec.Containers), templateImages(sb, "containers")) ||
		!slices.Equal(containerImages(pod.Spec.InitContainers), templateImages(sb, "initContainers")), false, nil
}

func agentPodGated(pod *corev1.Pod) bool { return len(pod.Spec.SchedulingGates) > 0 }

// sandboxSpecChanged reports whether sb's spec changed after it was created. The API server sets a
// Sandbox's generation to 1 on create and adds one for each spec change; Wardyn never changes a Sandbox
// it created, and the controller writes only its status subresource, which leaves the generation alone.
// So a generation past 1 is a change from outside, such as an image swapped in the template, which
// changes the pod and the template alike and so passes the image comparison. A fake client sets no
// generation, so 0 reads as unchanged; the API server never returns 0.
func sandboxSpecChanged(sb *unstructured.Unstructured) bool { return sb.GetGeneration() > 1 }

// hasAgentLabels reports whether labels carry every label runID's NetworkPolicies select its agent by.
func hasAgentLabels(labels map[string]string, runID uuid.UUID) bool {
	return hasRunLabels(labels, runID, componentAgent)
}

// hasRunLabels reports whether labels carry every label runID's pod of the component is made with.
func hasRunLabels(labels map[string]string, runID uuid.UUID, component string) bool {
	for k, v := range wardynLabels(runID, component, nil) {
		if labels[k] != v {
			return false
		}
	}
	return true
}

// containerImages lists each container as "name=image", in order.
func containerImages(containers []corev1.Container) []string {
	out := make([]string, 0, len(containers))
	for _, c := range containers {
		out = append(out, c.Name+"="+c.Image)
	}
	return out
}

// templateImages is containerImages for one container list of sb's pod template. An item that is
// not a container reads with an empty name and image, so it compares unequal.
func templateImages(sb *unstructured.Unstructured, field string) []string {
	items, _, _ := unstructured.NestedSlice(sb.Object, "spec", "podTemplate", "spec", field)
	out := make([]string, 0, len(items))
	for _, item := range items {
		c, _ := item.(map[string]any)
		name, _ := c["name"].(string)
		image, _ := c["image"].(string)
		out = append(out, name+"="+image)
	}
	return out
}

// statusFromPod maps a pod's phase to a Wardyn RunState, surfacing a stuck
// container's waiting.reason (ImagePullBackOff etc.) in the status detail so
// an operator sees WHY a sandbox is stuck in STARTING, not just that it is.
func statusFromPod(pod *corev1.Pod) runner.Status {
	st := runner.Status{}
	switch pod.Status.Phase {
	case corev1.PodPending:
		st.State = types.RunStarting
		st.Message = waitingReason(pod)
	case corev1.PodRunning:
		st.State = types.RunRunning
		// A pod stays Running while any container runs, so with extra containers the agent's exit does
		// not move the phase: read the agent container itself. A one-container pod keeps the phase alone.
		if code := containerExitCode(pod, mainContainerName); code != nil && len(pod.Spec.Containers) > 1 {
			st.State, st.ExitCode = types.RunFailed, code
			if *code == 0 {
				st.State = types.RunStopped
			}
			st.Message = "the agent container exited while an extra container was still running"
		}
	case corev1.PodSucceeded:
		code := 0
		st.State = types.RunStopped
		st.ExitCode = &code
	case corev1.PodFailed:
		st.State = types.RunFailed
		st.ExitCode = containerExitCode(pod, mainContainerName)
		st.Message = failureDetail(pod)
	default: // PodUnknown, or the phase hasn't been set yet
		st.State = types.RunStarting
		st.Message = waitingReason(pod)
	}
	return st
}

// failureDetail returns "<reason>: <message>" for a failed pod, or whichever
// half exists. Reason carries the VERDICT (e.g. "Evicted"); dropping it left
// failures reading as an unattributed message with nothing saying who killed it.
func failureDetail(pod *corev1.Pod) string {
	reason, msg := pod.Status.Reason, pod.Status.Message
	switch {
	case reason == "":
		return msg
	case msg == "":
		return reason
	default:
		return reason + ": " + msg
	}
}

// waitingDetail returns "<container>: <reason>[: <message>]" for the first
// container status currently Waiting with a reason, or "" if none.
func waitingDetail(pod *corev1.Pod) string {
	for _, cs := range pod.Status.ContainerStatuses {
		w := cs.State.Waiting
		if w == nil || w.Reason == "" {
			continue
		}
		if w.Message != "" {
			return fmt.Sprintf("%s: %s: %s", cs.Name, w.Reason, w.Message)
		}
		return fmt.Sprintf("%s: %s", cs.Name, w.Reason)
	}
	return ""
}

// proxyNotReadyDetail is the extra start-failure line for a proxy container that is Running but not
// Ready when the start deadline passes, else "": the probe is a connect to the listen port, and the proxy
// did not open it in time. In runner mode the proxy opens it only once its lapse gate opens on the first
// run-token renewal and wardyn-runnerd's decision sink has granted it credit (Server.awaitOpen), so the
// line says it may be waiting for either; wardynd's own driver has neither. image is named when it is known.
func proxyNotReadyDetail(pod *corev1.Pod, image string, runnerMode bool) string {
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name != proxyContainerName || cs.State.Running == nil || cs.Ready {
			continue
		}
		proxy := "the proxy"
		if image != "" {
			proxy += " (image " + image + ")"
		}
		line := fmt.Sprintf("%s is running but its port %d readiness probe has not passed; check the proxy log and connectivity", proxy, runner.ProxyListenPort)
		if runnerMode {
			line += "; the proxy may be waiting for its first run-token renewal with the organisation, or for wardyn-runnerd's decision sink"
		}
		return line
	}
	return ""
}

// waitingReason is what a starting pod is waiting ON, in one line, and unlike
// waitingDetail it always has an answer: a pod NO NODE TOOK has no
// ContainerStatuses, so it falls back to the PodScheduled condition. Same
// `<component>: <Reason>[: <message>]` shape either way; never "" — a bare
// "pod: Pending" still says something.
func waitingReason(pod *corev1.Pod) string {
	if pod == nil {
		return ""
	}
	if detail := waitingDetail(pod); detail != "" {
		return detail
	}
	for _, c := range pod.Status.Conditions {
		if c.Type == corev1.PodScheduled && c.Status == corev1.ConditionFalse {
			return fmt.Sprintf("pod: %s: %s", c.Reason, c.Message)
		}
	}
	return "pod: Pending"
}

// A lost node may never publish a container exit; nil keeps reconciliation
// from treating that missing evidence as a successful exit.
func containerExitCode(pod *corev1.Pod, name string) *int {
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name == name {
			if t := cs.State.Terminated; t != nil {
				code := int(t.ExitCode)
				return &code
			}
		}
	}
	return nil
}

// StopSandbox is the graceful teardown path (server-default grace period —
// SIGTERM, then SIGKILL after the grace window). Idempotent on a gone sandbox.
func (d *Driver) StopSandbox(ctx context.Context, ref string) error {
	return d.teardown(ctx, ref, nil)
}

// KillSandbox is the immediate kill-switch teardown path (the shortest grace the
// kubelet confirms; see teardownByRunID). Idempotent on a gone sandbox.
func (d *Driver) KillSandbox(ctx context.Context, ref string) error {
	zero := int64(0)
	return d.teardown(ctx, ref, &zero)
}

// teardown resolves ref's run id from the REF ITSELF (a sandbox ref is the deterministic agent pod
// name, the only shape CreateSandbox has handed out), never from the agent pod's wardyn.run-id label,
// which anyone who can patch the pod can change: a label naming another run would tear that run down,
// and a missing one would leave this run's objects behind. It then sweeps every Wardyn-owned object
// carrying the run's label via three DeleteCollection calls (pods, Secrets, NetworkPolicies); the agent-sandbox
// backend's Sandbox is deleted before them, and the run's Service and a fourth DeleteCollection, of its
// EndpointSlices, come between the Secrets and the NetworkPolicies.
//
// An agent pod whose label no longer names the ref's run is deleted by its name and UID besides
// (teardownRun), since the run's label selector no longer reaches it.
//
// A 404 on the agent pod does not mean the run is gone: the kubelet routinely
// EVICTS it alone (disk_mib is its ephemeral-storage limit) while a
// credential-bearing proxy pod, Secret, and NetworkPolicies survive. A ref
// that is not a wardyn agent pod name names no run: with no pod of that name
// it is a no-op, and a pod of that name is refused, not torn down.
func (d *Driver) teardown(ctx context.Context, ref string, gracePeriodSeconds *int64) error {
	d.execOutputs.Delete(ref)
	ns, err := d.refNamespace(ctx, ref)
	if err != nil {
		return fmt.Errorf("k8s: teardown: %w", err)
	}
	runID, perr := runIDFromAgentPodName(ref)
	pod, err := d.clientset.CoreV1().Pods(ns).Get(ctx, ref, metav1.GetOptions{})
	switch {
	case err != nil && !isNotFound(err):
		return fmt.Errorf("k8s: teardown: get pod %q: %w", ref, err)
	case perr != nil && err != nil:
		return nil // ghost ref we cannot key on: idempotent success
	case perr != nil:
		return fmt.Errorf("k8s: teardown of %q: %w", ref, errTeardownUnresolved)
	case err == nil && pod.Labels[labelRun] != runID.String():
		return d.teardownRun(ctx, runID, pod, gracePeriodSeconds)
	}
	return d.teardownByRunID(ctx, runID, gracePeriodSeconds)
}

// teardownByRunID is teardown's run-id-keyed core: sweeps every Wardyn-owned
// object carrying runID's label (pods, NetworkPolicies, Secrets), waiting for
// the pods to actually be gone before touching the NetworkPolicies (H3
// below). Split out so CreateSandbox's rollback can share this exact ordering
// even when no live pod exists yet to resolve a label from.
func (d *Driver) teardownByRunID(ctx context.Context, runID uuid.UUID, gracePeriodSeconds *int64) error {
	return d.teardownRun(ctx, runID, nil, gracePeriodSeconds)
}

// teardownRun is teardownByRunID that also deletes drifted, when set: the run's own agent pod, read
// by its name, whose label no longer names the run. It is deleted by name with its UID as a
// precondition, so no other pod is touched, and the NetworkPolicies stay until it is gone as well.
// Runner mode reaches each pod by its name already, and refuses one without the run's labels.
//
// A run whose agent pod this process created held is torn down through its entry (teardownRunHeld).
// The entry is loaded, never removed here: only a teardown that completed removes it.
func (d *Driver) teardownRun(ctx context.Context, runID uuid.UUID, drifted *corev1.Pod, gracePeriodSeconds *int64) error {
	v, _ := d.gates.Load(runID)
	held, _ := v.(*heldPod)
	return d.teardownRunHeld(ctx, runID, drifted, held, gracePeriodSeconds)
}

// teardownRunHeld is teardownRun's body. With held set it first marks the teardown begun, so no release
// is sent after it, and deletes the agent pod only once, in the recorded namespace by the recorded name
// under the created UID, whatever drifted was. The pods' bulk delete leaves out the recorded name
// whatever its labels say, and every other pod labelled as the run's agent; the wait for the run's pods
// still covers them all, so a pod with the run's label and another UID keeps the NetworkPolicies. An
// entry with no UID (gatedHoldName) deletes no agent pod at all. The entry is removed only once this
// returns nil.
//
// The bulk delete selects, among the run-labelled pods: none under the recorded name (labels intact, the
// component label dropped or changed, or a replacement); none labelled as the agent; every other one.
func (d *Driver) teardownRunHeld(ctx context.Context, runID uuid.UUID, drifted *corev1.Pod, held *heldPod, gracePeriodSeconds *int64) (rerr error) {
	podOpts := metav1.ListOptions{LabelSelector: labelRun + "=" + runID.String()}
	if held != nil {
		held.beginTeardown()
		drifted = held.createdPod()
		podOpts.LabelSelector += "," + labelComponent + "!=" + componentAgent
		podOpts.FieldSelector = "metadata.name!=" + held.name
	}
	// The governed pod's entry is marked ending first, so no release is sent after it, and removed only once this
	// teardown returns nil.
	var ae *adoptedEntry
	if v, ok := d.adoptions.Load(runID); ok {
		ae = v.(*adoptedEntry)
		ae.beginTeardown()
		defer func() {
			if rerr == nil {
				d.adoptions.CompareAndDelete(runID, ae)
			}
		}()
	}
	// A governed run's pods go first, and are waited on, before any NetworkPolicy goes. Only a run that holds a
	// governed NetworkPolicy takes this step, so a governed namespace that cannot be read never fails the end of
	// any other run. An error from the run's own namespace is returned, with its NetworkPolicy kept. A run with an
	// entry knows where its pod is, so a namespace lookup that fails does not skip its pods.
	if own, adopted := d.adoptedNamespaceOrSkip(ctx, runID, "teardown"); adopted || ae != nil {
		if ae != nil {
			own = ae.ns
		}
		ownErr, otherErr := d.teardownAdoptedPods(ctx, runID, own, gracePeriodSeconds)
		if ownErr != nil {
			return joinTeardownErrors(ownErr, otherErr)
		}
		// Another governed namespace that refused a call holds none of this run's pods, so the run's proxy, Secret
		// and runs-namespace NetworkPolicies still go; its error is joined into the result, which keeps the entry.
		if otherErr != nil {
			defer func() { rerr = joinTeardownErrors(otherErr, rerr) }()
		}
	}
	if d.runnerMode() {
		if held != nil && held.uid == "" { // a held start that made no agent pod keeps whatever holds the name
			return d.teardownRunnerKeepingName(ctx, runID, held, gracePeriodSeconds)
		}
		// Runner mode: completion evidence per pod in the one order, NetworkPolicies held until
		// both pods are proven stopped (design K1 §3.1, stop_proxy.go).
		return held.completed(d, runID, d.teardownRunner(ctx, runID, gracePeriodSeconds))
	}
	ns, err := d.runNamespace(ctx, runID)
	if err != nil {
		return fmt.Errorf("k8s: teardown: %w", err)
	}
	if held != nil {
		ns = held.ns // where the held pod was created, with the rest of the run
	}
	listOpts := metav1.ListOptions{LabelSelector: labelRun + "=" + runID.String()}
	// Never a force delete here either: a zero grace removes the pods without
	// the kubelet confirming, and the wait below would then prove nothing.
	waitBound := teardownWaitFor(gracePeriodSeconds)
	gracePeriodSeconds = runnerGrace(gracePeriodSeconds)

	// The agent-sandbox backend's Sandbox goes first: its controller makes a deleted pod again. A
	// failure returns before any delete, so the NetworkPolicies still select the pod.
	if d.cfg.AgentSandbox {
		if err := d.deleteRunSandbox(ctx, ns, runID); err != nil {
			return fmt.Errorf("k8s: teardown: %w", err)
		}
	}

	hasMCP, err := d.deleteRunPods(ctx, ns, runID, podOpts, drifted, gracePeriodSeconds)
	if err != nil {
		return err
	}

	if err := d.waitRunPodsGone(ctx, ns, listOpts, drifted, waitBound); err != nil {
		return err
	}

	// Secret FIRST, NetworkPolicies last (mirrors CreateSandbox's order): the
	// orphan sweep keys the Secret on the netpols, since listing Secrets needs
	// a body-returning verb it's never granted. Reversing the order would
	// leave a crash-window survivor with nothing left to find it by.
	if err := d.clientset.CoreV1().Secrets(ns).DeleteCollection(ctx, metav1.DeleteOptions{}, listOpts); err != nil && !isNotFound(err) {
		return fmt.Errorf("k8s: teardown: delete secrets: %w", err)
	}
	// The run's Service and EndpointSlices: every server-mode run has them; a run made by an older release has none,
	// and the delete finds nothing. They go after the Secret, so a failed delete here never leaves the Secret, and
	// before the NetworkPolicies, so a run whose Service survives is still found by the orphan sweep, which deletes
	// it again. With keep off, a 403 on the delete is logged and the NetworkPolicies still go only when the run's Service
	// then reads as gone (not found). A Service the Role will not let this server read may remain, so teardown reports
	// the refusal and the NetworkPolicies stay for the orphan sweep: a server-mode install whose Role lacks the per-run
	// Service verbs (k8s.rbac.create=false, not yet updated) gets that error until the Role grants them. What this
	// leaves: an EndpointSlice whose delete is refused after its Service went is left behind, routing nothing. A server
	// with WARDYN_K8S_RUN_SERVICE off made no Service and may hold none of these verbs, so it asks for nothing here; one
	// switched off while runs still had a Service leaves those behind.
	if err := d.deleteRunServices(ctx, ns, runID); err != nil {
		return err
	}
	// The MCP Services, read again for a Create that landed after the first read: it made its policies before them.
	if hasMCP || d.runHasMCP(ctx, ns, runID) {
		if err := d.deleteMCPServices(ctx, ns, runID); err != nil {
			return fmt.Errorf("k8s: teardown: %w", err)
		}
	}
	if d.runHasExtras(ctx, ns, runID) {
		if err := d.deleteExtraServices(ctx, ns, runID); err != nil {
			return fmt.Errorf("k8s: teardown: %w", err)
		}
	}
	if err := d.clientset.NetworkingV1().NetworkPolicies(ns).DeleteCollection(ctx, metav1.DeleteOptions{}, listOpts); err != nil && !isNotFound(err) {
		return fmt.Errorf("k8s: teardown: delete network policies: %w", err)
	}
	d.runNamespaces.Delete(runID)
	return held.completed(d, runID, nil)
}

// deleteRunPods stops a run's MCP sandboxes, then deletes its pods and any relabelled agent pod, ahead of any
// NetworkPolicy. It reports whether the run had MCP sandboxes.
func (d *Driver) deleteRunPods(ctx context.Context, ns string, runID uuid.UUID, podOpts metav1.ListOptions, drifted *corev1.Pod, gracePeriodSeconds *int64) (bool, error) {
	// A run's MCP sandboxes: no Start of this process goes on, and their slices name no pod before the pods go.
	hasMCP := d.teardownMCPFirst(ctx, ns, runID)
	if err := d.clientset.CoreV1().Pods(ns).DeleteCollection(ctx, metav1.DeleteOptions{GracePeriodSeconds: gracePeriodSeconds}, podOpts); err != nil && !isNotFound(err) {
		return false, fmt.Errorf("k8s: teardown: delete pods: %w", err)
	}
	if drifted != nil {
		uid := drifted.UID
		err := d.clientset.CoreV1().Pods(ns).Delete(ctx, drifted.Name, metav1.DeleteOptions{GracePeriodSeconds: gracePeriodSeconds, Preconditions: &metav1.Preconditions{UID: &uid}})
		if err != nil && !isNotFound(err) && !apierrors.IsConflict(err) { // a conflict: that pod is already gone
			return false, fmt.Errorf("k8s: teardown: delete relabelled agent pod: %w", err)
		}
	}
	return hasMCP, nil
}

// waitRunPodsGone waits, bounded, for the run's pods and any relabelled agent pod to be gone, so the NetworkPolicies
// that select them are never dropped while one is still terminating.
func (d *Driver) waitRunPodsGone(ctx context.Context, ns string, listOpts metav1.ListOptions, drifted *corev1.Pod, waitBound time.Duration) error {
	// An unselected pod is default-allow, so dropping the NetworkPolicies
	// while the pod is still Terminating would hand it open egress for that
	// window. Wait for pods to actually be gone (not merely marked for
	// deletion) first. Bounded at grace+slack (teardownWaitBound).
	if err := d.waitPodsGone(ctx, ns, listOpts, waitBound); err != nil {
		if cerr := d.stopConfirming(ctx, err, func() ([]corev1.Pod, error) {
			pods, lerr := d.clientset.CoreV1().Pods(ns).List(ctx, listOpts)
			if lerr != nil {
				return nil, lerr
			}
			return pods.Items, nil
		}); cerr != nil {
			return cerr
		}
		return fmt.Errorf("k8s: teardown: waiting for pods to terminate before dropping NetworkPolicies: %w", err)
	}
	return d.waitDriftedPodGone(ctx, ns, drifted, waitBound)
}

// waitDriftedPodGone waits for the drifted agent pod, when set, to be gone before the NetworkPolicies are dropped.
func (d *Driver) waitDriftedPodGone(ctx context.Context, ns string, drifted *corev1.Pod, waitBound time.Duration) error {
	if drifted == nil {
		return nil
	}
	if err := d.waitPodGone(ctx, ns, drifted, waitBound); err != nil {
		if cerr := d.stopConfirming(ctx, err, func() ([]corev1.Pod, error) {
			got, gerr := d.clientset.CoreV1().Pods(ns).Get(ctx, drifted.Name, metav1.GetOptions{})
			if gerr != nil || got.UID != drifted.UID {
				return nil, gerr // gone, or another pod of its name: not this one
			}
			return []corev1.Pod{*got}, nil
		}); cerr != nil {
			return cerr
		}
		return fmt.Errorf("k8s: teardown: waiting for the relabelled agent pod to terminate before dropping NetworkPolicies: %w", err)
	}
	return nil
}

// deleteRunServices deletes the run's Service and EndpointSlices when this server makes them, and tolerates a
// refused delete only when the run's Service then reads as gone (teardown's comment above states the rule).
func (d *Driver) deleteRunServices(ctx context.Context, ns string, runID uuid.UUID) error {
	if !d.runnerMode() && d.cfg.RunServiceOff {
		return nil
	}
	if err := d.deleteKeepAddress(ctx, ns, runID); err != nil {
		if d.keepOn() || !apierrors.IsForbidden(err) || d.runServiceRemains(ctx, ns, runID) {
			return fmt.Errorf("k8s: teardown: %w", err)
		}
		slog.Warn("wardynd: k8s substrate: teardown could not delete the run's Service or EndpointSlices: the runs Role lacks the per-run Service verbs",
			slog.String("namespace", ns), slog.String("run_id", runID.String()), slog.String("error", err.Error()))
	}
	return nil
}

// deleteRunSandbox deletes runID's Sandbox, found by its derived name, and waits until it is gone.
// Only a Sandbox carrying the run's agent labels is deleted, as teardown reaches every other object by
// the run's label, and the delete carries the UID just read, so a Sandbox of that name the run did not
// make is left alone.
func (d *Driver) deleteRunSandbox(ctx context.Context, ns string, runID uuid.UUID) error {
	name := agentPodName(runID)
	sandboxes := d.dynamic.Resource(sandboxesGVR).Namespace(ns)
	sb, err := sandboxes.Get(ctx, name, metav1.GetOptions{})
	switch {
	case isNotFound(err):
		return nil
	case err != nil:
		return fmt.Errorf("read agent sandbox: %w", err)
	case !hasAgentLabels(sb.GetLabels(), runID):
		return nil
	}
	uid := sb.GetUID()
	if err := sandboxes.Delete(ctx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}}); err != nil && !isNotFound(err) {
		return fmt.Errorf("delete agent sandbox: %w", err)
	}
	// A poll, not the pod watch: this waits on the Sandbox object, which rings no pod bell, and the runs Role
	// grants no watch on sandboxes.
	err = wait.PollUntilContextTimeout(ctx, k8sPollInterval, agentSandboxDeleteTimeout, true, func(pollCtx context.Context) (bool, error) {
		got, gerr := sandboxes.Get(pollCtx, name, metav1.GetOptions{})
		if isNotFound(gerr) {
			return true, nil
		}
		return gerr == nil && got.GetUID() != uid, gerr
	})
	if err != nil {
		return fmt.Errorf("waiting for agent sandbox to be deleted: %w", err)
	}
	return nil
}

// defaultPodGracePeriod mirrors the pod-level default (30s) used when
// TerminationGracePeriodSeconds is unset. teardownPollSlack adds the beat the
// kubelet needs after the grace window to report the pod gone.
const (
	defaultPodGracePeriod = 30 * time.Second
	teardownPollSlack     = 15 * time.Second
	// killPollSlack is the beat a kill (grace 0, run at the 1 s floor) allows the kubelet to
	// SIGKILL and report the pod gone. A busy node's runtime took longer than teardownPollSlack once,
	// and the kill then reported a containment failure for a delete that completed. In server mode 1 s +
	// 24 s stays inside the 30 s kill cascade, leaving about 4 s for the revocations after it. Runner mode
	// waits for the proxy pod, then the agent pod, then the pods again, one after another, so its worst
	// case was already over 30 s and still is.
	killPollSlack = 24 * time.Second
)

// teardownWaitBound is how long teardown waits for the kubelet to confirm the pods gone, from the
// grace the caller asked for (before runnerGrace lifts a 0 to 1 s). A nil grace keeps the pod's own.
func teardownWaitBound(grace *int64) time.Duration {
	if grace == nil {
		return defaultPodGracePeriod + teardownPollSlack
	}
	slack := teardownPollSlack
	if *grace < 1 {
		slack = killPollSlack
	}
	return time.Duration(*runnerGrace(grace))*time.Second + slack
}

// teardownWaitFor is teardownWaitBound; a test shortens it to reach the wait's timeout.
var teardownWaitFor = teardownWaitBound

// waitPodsGone waits until no pod matches listOpts (the H3 ordering guard). Only the List decides: a
// pod watch event only wakes it early. A timeout here is a real error, not best-effort: proceeding
// without this proof reopens the open-egress window. teardown is idempotent, so a retry completes the
// sweep once the pod actually terminates.
func (d *Driver) waitPodsGone(ctx context.Context, ns string, listOpts metav1.ListOptions, timeout time.Duration) error {
	return d.waitPodsGoneWhere(ctx, ns, listOpts, timeout, func(*corev1.Pod) bool { return true })
}

// waitPodsGoneWhere is waitPodsGone counting only the listed pods that counts says may still matter.
func (d *Driver) waitPodsGoneWhere(ctx context.Context, ns string, listOpts metav1.ListOptions, timeout time.Duration, counts func(*corev1.Pod) bool) error {
	sel, err := labels.Parse(listOpts.LabelSelector)
	if err != nil {
		return fmt.Errorf("k8s: pod selector %q: %w", listOpts.LabelSelector, err)
	}
	b := d.podWatch.bell(ns, func(p *corev1.Pod) bool { return sel.Matches(labels.Set(p.Labels)) })
	defer b.stop()
	return pollUntil(ctx, b, k8sPollInterval, timeout, func(pollCtx context.Context) (bool, error) {
		pods, err := d.clientset.CoreV1().Pods(ns).List(pollCtx, listOpts)
		if err != nil {
			return false, err
		}
		for i := range pods.Items {
			if counts(&pods.Items[i]) {
				return false, nil
			}
		}
		return true, nil
	})
}

// stopConfirming is teardown's answer to a wait that ran out. When the wait ended on its own timeout
// (the caller's ctx is still live) and list finds pods, all of them already marked for deletion, it
// returns runner.ErrTeardownConfirming: the kubelet is still stopping them, which is not a failure, and
// a retry completes the sweep. Anything else (the caller's ctx done, a list error, no pods left, a pod
// not marked for deletion) returns nil and the caller keeps its own error. Either way nothing after the
// wait has run: H3, the NetworkPolicies stay until the pods are gone.
func (d *Driver) stopConfirming(ctx context.Context, waitErr error, list func() ([]corev1.Pod, error)) error {
	if ctx.Err() != nil || !errors.Is(waitErr, context.DeadlineExceeded) {
		return nil
	}
	pods, err := list()
	if err != nil || len(pods) == 0 {
		return nil
	}
	for i := range pods {
		if pods[i].DeletionTimestamp == nil {
			return nil
		}
	}
	return fmt.Errorf("k8s: teardown: %w: %d pods terminating", runner.ErrTeardownConfirming, len(pods))
}

// waitPodGone blocks until pod no longer exists; another pod of its name is not it.
func (d *Driver) waitPodGone(ctx context.Context, ns string, pod *corev1.Pod, timeout time.Duration) error {
	b := d.podBell(ns, pod.Name)
	defer b.stop()
	return pollUntil(ctx, b, k8sPollInterval, timeout, func(pollCtx context.Context) (bool, error) {
		got, err := d.clientset.CoreV1().Pods(ns).Get(pollCtx, pod.Name, metav1.GetOptions{})
		if isNotFound(err) {
			return true, nil
		}
		return err == nil && got.UID != pod.UID, err
	})
}

// SweepOrphanedSandboxes tears down the sandbox objects of every run whose row
// no longer owns them — this substrate's half of api.SandboxOrphanSweeper.
// Without it the control-plane's boot-and-cadence sweep was a SILENT NO-OP on
// k8s: only the docker driver satisfied the capability.
//
// Reachable routinely, not just after a crash: disk_mib is the agent
// container's ephemeral-storage LIMIT, so the kubelet EVICTS it (an ordinary
// `dd` reaches it too via the metered emptyDirs). What survives is
// credential-bearing: a proxy pod with resolved upstream creds, and the
// per-run Secret holding SecretEnv values.
//
// Keyed on BOTH agent and proxy pods (an evicted agent pod may be GC'd while
// the proxy lives on), plus the per-run Secret and both NetworkPolicies for
// the case where neither pod survives to name the run (see sweepCandidates).
// Deduped by run id, since teardownByRunID reaches every object from the id.
//
// A drive PVC is never touched: it carries labelDrive, never labelRun, and
// teardownByRunID only DeleteCollections pods, NetworkPolicies and Secrets; it
// also deletes the run's Service and EndpointSlices (deleteKeepAddress).
//
// A governed namespace that cannot be listed does not stop the sweep: what was found elsewhere is still reclaimed,
// and the returned error names that namespace.
func (d *Driver) SweepOrphanedSandboxes(ctx context.Context, minAge time.Duration, isOrphan func(runID uuid.UUID) bool) (int, error) {
	candidates, hasPod, unread, err := d.sweepCandidates(ctx)
	if err != nil {
		return 0, err
	}
	cutoff := time.Now().Add(-minAge)
	// An orphan has no owner to flush, so kill rather than wait a 30s SIGTERM
	// grace per run — shrinking waitPodsGone's bound too.
	zeroGrace := int64(0)
	swept := 0
	seen := make(map[uuid.UUID]bool, len(candidates))
	errs := unread
	for _, c := range candidates {
		if seen[c.runID] {
			continue // its sibling already swept the whole run, or failed to
		}
		if !c.fromPod && hasPod[c.runID] {
			continue // a pod of this run was listed: that entry owns the verdict
		}
		if c.createdAt.After(cutoff) {
			continue // too young: a dispatch may still be about to SetSandboxRef
		}
		if !isOrphan(c.runID) {
			continue // a live run legitimately owns it
		}
		seen[c.runID] = true
		if terr := d.teardownByRunID(ctx, c.runID, &zeroGrace); terr != nil {
			errs = append(errs, fmt.Errorf("k8s: teardown orphaned run %s: %w", c.runID, terr))
			continue
		}
		swept++
	}
	return swept, errors.Join(errs...)
}

// sweepCandidate is one object naming a run the sweep might reclaim, with the
// creation time minAge reads. fromPod marks pod-list entries, so a
// NetworkPolicy of a run whose pods ARE listed defers to those rather than
// its own older timestamp (CreateSandbox writes NetworkPolicies before pods).
type sweepCandidate struct {
	runID     uuid.UUID
	createdAt time.Time
	fromPod   bool
}

// sweepCandidates lists every object that can name an orphaned run: the agent
// and proxy pods, AND both NetworkPolicies. Pods alone would leave a run
// whose pods are BOTH gone (a deleted node, or eviction + GC) permanently
// unreachable, with the credential-bearing Secret and NetworkPolicies stranded.
//
// The Secret is reached WITHOUT being listed: `list` on secrets returns every
// body and RBAC can't scope it by label, so that verb is never granted.
// Instead the NetworkPolicies (no credential) are ordered to strictly outlive
// the Secret — created before it, deleted after it — so a surviving Secret
// always has a surviving NetworkPolicy to be reclaimed by.
//
// The NetworkPolicy list is BEST-EFFORT: it's a privilege only granted from
// chart 0.7.4, so an operator-managed Role can 403 on upgrade. A Forbidden
// degrades to the pod-only candidate set (logged once) rather than taking the
// whole sweep down; every other list error still fails honestly.
//
// Pods are listed LAST: hasPod must be built from the latest snapshot, or a
// pod created in the window between the two lists would be invisible and its
// run's older NetworkPolicy would decide the run's fate on stale age.
//
// A governed namespace whose NetworkPolicies cannot be listed adds an error to unread and names no run; the
// lists already made stand. A run found elsewhere that also holds governed objects there is still torn down:
// teardown's own per-run read of that namespace fails, so it reads the run as not governed and keeps its
// governed pods and NetworkPolicy for a later sweep (adoptedNamespaceOrSkip).
//
// An MCP server's sandbox is found the same way: the run's relay policy and its deny-all policy over its MCP pods
// are created before the MCP Services and deleted after them, so a surviving MCP Service always has a policy
// the sweep can find.
//
// All three lists share the SAME agent/proxy/imagecheck/MCP component selector, which
// is what excludes a boot canary (labelManaged, not labelComponent) and a drive
// PVC (never carries labelRun at all). An image check pod's labelRun is its check
// attempt's ID, which the control plane's isOrphan spares while that attempt is live.
//
// With the agent-sandbox backend on, the run's Sandboxes (labelManaged) are listed
// too, before the pods: a Sandbox left with no NetworkPolicy or pod still names its
// run, and its controller would otherwise keep making the pod. Not best-effort:
// boot refuses the backend without `list` on sandboxes.
func (d *Driver) sweepCandidates(ctx context.Context) (candidates []sweepCandidate, hasPod map[uuid.UUID]bool, unread []error, err error) {
	listOpts := metav1.ListOptions{
		LabelSelector: labelComponent + " in (" + componentAgent + "," + componentProxy + "," + componentImageCheck + "," +
			componentMCP + "," + componentMCPProxy + "," + componentMCPRelay + "," + componentMCPDeny + "," + componentExtra + ")",
	}
	if d.runnerMode() {
		// A runner sweeps only what it created (design K1 §3.1 RunnerID).
		listOpts.LabelSelector += "," + runner.LabelRunnerID + "=" + d.cfg.RunnerID
	}
	hasPod = map[uuid.UUID]bool{}
	// Each namespace in turn: a run's objects all live in one, so the pods-last order holds per run.
	// The namespace an object was listed in is noted, so its teardown finds a run no pod names.
	for _, ns := range d.cfg.Namespaces {
		netpols, netpolsErr := d.clientset.NetworkingV1().NetworkPolicies(ns).List(ctx, listOpts)
		if netpolsErr != nil && !apierrors.IsForbidden(netpolsErr) {
			return nil, nil, nil, fmt.Errorf("k8s: list sandbox network policies for orphan sweep: %w", d.inNamespace(ns, netpolsErr))
		}
		var sandboxes []unstructured.Unstructured
		if d.cfg.AgentSandbox {
			list, err := d.dynamic.Resource(sandboxesGVR).Namespace(ns).List(ctx, metav1.ListOptions{LabelSelector: labelManaged + "=true"})
			if err != nil {
				return nil, nil, nil, fmt.Errorf("k8s: list agent sandboxes for orphan sweep: %w", d.inNamespace(ns, err))
			}
			sandboxes = list.Items
		}
		// Pods LAST (see above), and never best-effort: this verb has been granted
		// since the substrate shipped, and without it there is no sweep at all.
		pods, err := d.clientset.CoreV1().Pods(ns).List(ctx, listOpts)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("k8s: list sandbox pods for orphan sweep: %w", d.inNamespace(ns, err))
		}
		if netpolsErr != nil {
			warnSweepListForbidden(netpolsErr)
		}

		add := func(meta metav1.ObjectMeta, fromPod bool) {
			runID, perr := uuid.Parse(meta.Labels[labelRun])
			if perr != nil {
				return // not an object whose run id we can key teardown on
			}
			if fromPod {
				hasPod[runID] = true
			}
			d.noteNamespace(runID, ns)
			candidates = append(candidates, sweepCandidate{runID: runID, createdAt: meta.CreationTimestamp.Time, fromPod: fromPod})
		}
		if netpolsErr == nil {
			for i := range netpols.Items {
				add(netpols.Items[i].ObjectMeta, false)
			}
		}
		for i := range sandboxes {
			add(metav1.ObjectMeta{Labels: sandboxes[i].GetLabels(), CreationTimestamp: sandboxes[i].GetCreationTimestamp()}, false)
		}
		for i := range pods.Items {
			add(pods.Items[i].ObjectMeta, true)
		}
	}
	// A governed run's NetworkPolicy outlives its pods, ConfigMaps and proxy, so a run whose proxy pod is gone is
	// still found by it. The namespace is not noted: it is not the run's runs namespace, where teardown looks next.
	for _, ns := range d.cfg.AdoptionNamespaces {
		netpols, err := d.clientset.NetworkingV1().NetworkPolicies(ns).List(ctx, metav1.ListOptions{LabelSelector: labelComponent + "=" + componentAdopted})
		if err != nil {
			unread = append(unread, fmt.Errorf("k8s: list governed network policies for orphan sweep in %q: %w", ns, err))
			continue
		}
		for i := range netpols.Items {
			meta := netpols.Items[i].ObjectMeta
			// Only a run's own policy names a run. The namespace's default-deny policy is never a candidate,
			// whatever labels it carries.
			if !strings.HasPrefix(meta.Name, adoptedNetPolPrefix) {
				continue
			}
			runID, perr := uuid.Parse(meta.Labels[labelRun])
			if perr != nil {
				continue // not an object whose run id we can key teardown on
			}
			candidates = append(candidates, sweepCandidate{runID: runID, createdAt: meta.CreationTimestamp.Time})
		}
	}
	return candidates, hasPod, unread, nil
}

// sweepListForbiddenOnce keeps the degraded-sweep warning to ONE line per
// process: the sweep runs on a cadence, and the condition it reports (an
// operator-managed Role) is static, so repeating it says nothing new.
var sweepListForbiddenOnce sync.Once

// warnSweepListForbidden names the reclaim that is degraded and the exact fix
// — the sweep itself returns success, so this is the only place it surfaces.
func warnSweepListForbidden(netpolsErr error) {
	sweepListForbiddenOnce.Do(func() {
		slog.Warn("wardynd: k8s orphan sweep is running DEGRADED: this ServiceAccount may not list NetworkPolicies, "+
			"so a run whose agent AND proxy pods are both gone (a deleted node takes them together) cannot be reached and its "+
			"per-run Secret — proxy config plus every secret_env value — will not be reclaimed. Every other reclaim still runs. "+
			"Fix: grant `list` on networkpolicies in the Role bound to this ServiceAccount (the chart's own Role does from 0.7.4; "+
			"an operator-managed Role under k8s.rbac.create=false has to be updated by hand). `list` on SECRETS is deliberately "+
			"NOT the fix and must not be granted: it returns every Secret's body",
			slog.Any("networkpolicies_error", netpolsErr))
	})
}
