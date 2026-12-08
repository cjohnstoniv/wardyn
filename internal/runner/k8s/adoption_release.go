// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// The release of a governed pod (runner.GateReleaser for a pod a platform's controller created). It follows the held
// agent pod's release (gated_release.go) with these differences: the pod is read again in its governed namespace and
// checked against the run's terms, the namespace is read fresh and found ready, and the run's own NetworkPolicy found
// in place, for every attempt, and the one patch removes only Wardyn's own gate and writes no annotation: the pod is
// never marked, and the policy generation goes to the audit instead.

// adoptionNotReady is the not-released answer of an attempt whose governed namespace is not ready. It carries an
// *runner.AdoptionRefusal with no field, as the same refusal at the bind does, so the audit records it.
func adoptionNotReady(ns, pod, why string) error {
	return notReleased("governed namespace %q is not ready, so its pod stays held: %s: %w", ns, why, &runner.AdoptionRefusal{Pod: pod})
}

// releaseAdopted removes the governed pod's gate, once, if it is still the pod this process bound and checked. The
// answer follows runner.GateReleaser: ErrGateNotReleased only when no patch of this process can have applied. A
// refusal of the pod carries an *runner.AdoptionRefusal beside it. One call owns the entry from here until it
// returns: an overlapping release or await answers errGateBusy and tears nothing down. Any error after the pod was
// found tears the run down, on a bound of its own that the caller's cancellation does not cut.
func (d *Driver) releaseAdopted(ctx context.Context, runID uuid.UUID, e *adoptedEntry, rel runner.GateRelease) error {
	if !e.claim() {
		return fmt.Errorf("k8s: release gate: %q: %w; its owner learns the outcome", rel.Ref, errGateBusy)
	}
	defer e.unclaim()
	e.mu.Lock()
	released, patchUnknown, ending := e.released, e.patchUnknown, e.ending
	e.mu.Unlock()
	switch {
	case released || patchUnknown:
		return fmt.Errorf("k8s: release gate: %q was already released, or a release of it is unanswered", rel.Ref)
	case ending:
		return d.failAdopted(ctx, runID, notReleased("a teardown of %q has begun", rel.Ref), time.Time{})
	}
	var limit time.Time
	for attempt := 1; ; attempt++ {
		retry, err := d.releaseAdoptedAttempt(ctx, e, rel, attempt, &limit)
		switch {
		case err != nil:
			return d.failAdopted(ctx, runID, err, limit)
		case !retry:
			return nil
		}
	}
}

// releaseAdoptedAttempt checks the namespace and the pod and sends one patch, under the entry's mutex from the check
// of its flags until the patch answers, so a teardown cannot interleave. retry is a definite refusal of this patch
// with attempts left: the caller reads and checks the pod again. limit is set when the patch's answer is lost: the
// time the read that settles it and the failure teardown must both end by.
func (d *Driver) releaseAdoptedAttempt(ctx context.Context, e *adoptedEntry, rel runner.GateRelease, attempt int, limit *time.Time) (retry bool, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	switch {
	case e.released || e.patchUnknown: // an applied or unanswered patch outranks a teardown that began since
		return false, fmt.Errorf("k8s: release gate: %q was already released, or a release of it is unanswered", rel.Ref)
	case e.ending:
		return false, notReleased("a teardown of %q has begun", rel.Ref)
	}
	// Before the pod is read, and read fresh, not taken from the cached answer, so that a pod is never released into a
	// namespace that has lost a policy it needs, or without the run's own NetworkPolicy.
	if why := d.checkAdoptionNamespace(ctx, e.ns); why != "" {
		return false, adoptionNotReady(e.ns, e.name, why)
	}
	if why := d.adoptedNetPolRefusal(ctx, e.ns, e.terms.RunID); why != "" {
		return false, notReleased("%s: %w", why, &runner.AdoptionRefusal{Pod: e.name})
	}
	pod, err := d.clientset.CoreV1().Pods(e.ns).Get(ctx, e.name, metav1.GetOptions{})
	if err != nil {
		return false, notReleased("read the governed pod: %w", err)
	}
	field := verifyAdoptedPod(pod, e.terms)
	switch {
	case string(pod.UID) != e.uid:
		field = "metadata.uid"
	case pod.Namespace != e.ns:
		field = "metadata.namespace"
	}
	if field != "" {
		refusal := &runner.AdoptionRefusal{Field: field, Pod: e.name}
		// The same pod with its hold gone may have started: that is the hold lost, not "nothing ran".
		if lost := gateNotHeldBy(pod, adoptionGate); lost != "" && string(pod.UID) == e.uid {
			return false, fmt.Errorf("%w: %w", holdLost(lost), refusal)
		}
		return false, notReleased("the governed pod is not as it was checked: %w", refusal)
	}
	kept := slices.DeleteFunc(slices.Clone(pod.Spec.SchedulingGates), func(g corev1.PodSchedulingGate) bool { return g.Name == adoptionGate })
	last := jsonPatchOp{Op: "remove", Path: "/spec/schedulingGates"}
	if len(kept) > 0 { // another controller's gate stays
		last = jsonPatchOp{Op: "replace", Path: "/spec/schedulingGates", Value: kept}
	}
	patch, err := json.Marshal([]jsonPatchOp{
		{Op: "test", Path: "/metadata/uid", Value: rel.PodUID},
		{Op: "test", Path: "/metadata/resourceVersion", Value: pod.ResourceVersion},
		{Op: "test", Path: "/spec/schedulingGates", Value: pod.Spec.SchedulingGates},
		last,
	})
	if err != nil {
		return false, notReleased("build the patch: %w", err)
	}
	_, perr := d.clientset.CoreV1().Pods(e.ns).Patch(ctx, e.name, k8stypes.JSONPatchType, patch, metav1.PatchOptions{})
	switch {
	case perr == nil:
		e.released = true
		return false, nil
	case apierrors.IsInvalid(perr) || apierrors.IsConflict(perr):
		if attempt < ungateAttempts {
			return true, nil
		}
		return false, notReleased("the pod changed under every patch: %w", perr)
	case ungateRefused(perr):
		if apierrors.IsForbidden(perr) {
			// This namespace is not ready, as a failed readiness check leaves it; the runs that hold extras elsewhere are not.
			d.storeAdoptionNamespace(e.ns, fmt.Sprintf("the API server refused to patch pods in %q (a missing pods: patch grant or an admission policy)", e.ns))
		}
		return false, notReleased("the API server refused the patch: %w", perr)
	}
	e.patchUnknown = true
	*limit = gateLimit(ctx)
	return false, d.adoptedReleaseOutcome(ctx, e, perr, *limit)
}

// adoptedReleaseOutcome settles an ambiguous patch (a timeout, a 5xx, a dropped link, the context's end) with one
// fresh read, on a context that the caller's cancellation does not cut and that ends by limit, the time the failure
// teardown ends by too. The gate gone from the same pod means released; the gate still there means not released (the
// teardown that follows deletes the pod); a read that does not answer, or answers with another pod, leaves the
// outcome unknown. The caller holds e.mu.
func (d *Driver) adoptedReleaseOutcome(ctx context.Context, e *adoptedEntry, perr error, limit time.Time) error {
	rctx, cancel := context.WithDeadline(context.WithoutCancel(ctx), gateEarlier(limit, time.Now().Add(gateReadBound)))
	defer cancel()
	got, err := d.clientset.CoreV1().Pods(e.ns).Get(rctx, e.name, metav1.GetOptions{})
	switch {
	case err == nil && string(got.UID) == e.uid && !hasAdoptionGate(got):
		e.released = true
		return nil
	case err == nil && string(got.UID) == e.uid:
		return notReleased("the patch's answer did not arrive and the pod is still held: %w", perr)
	}
	return fmt.Errorf("k8s: release gate: the patch's answer did not arrive, so the release may have applied: %w", errors.Join(perr, err))
}

// failAdopted tears the governed run down after a failure of its release or start, and returns err. The teardown ends
// by limit, which the caller's cancellation does not cut; a zero limit is gateLimit(ctx). The entry stays stored:
// only a teardown that completed removes it.
func (d *Driver) failAdopted(ctx context.Context, runID uuid.UUID, err error, limit time.Time) error {
	if limit.IsZero() {
		limit = gateLimit(ctx)
	}
	fctx, cancel := context.WithDeadline(context.WithoutCancel(ctx), limit)
	defer cancel()
	zero := int64(0)
	if terr := d.teardownByRunID(fctx, runID, &zero); terr != nil {
		slog.Error("wardynd: k8s substrate: a governed run that failed to start was not fully torn down",
			slog.String("run_id", runID.String()), slog.String("error", err.Error()), slog.String("teardown_err", terr.Error()))
	}
	return err
}

// awaitAdopted waits for the released governed pod's containers to run, then reports where it runs and hands the run
// to the ordinary teardown by removing the entry. It answers ErrGateGone, tearing nothing down, when this process did
// not release the pod, and errGateBusy, also tearing nothing down, when another release or await owns the entry;
// every other error tears the run down first. The start budget begins at the call: the hold before the release, which
// waited on the platform's controller and Wardyn's check, does not spend it.
func (d *Driver) awaitAdopted(ctx context.Context, runID uuid.UUID, e *adoptedEntry, onWaiting func(detail string)) (*runner.SandboxWhere, error) {
	if !e.claim() {
		return nil, fmt.Errorf("k8s: await gated start: the governed pod %q: %w", e.name, errGateBusy)
	}
	defer e.unclaim()
	e.mu.Lock()
	released, ending := e.released, e.ending
	e.mu.Unlock()
	switch {
	case !released:
		return nil, fmt.Errorf("%w: the governed pod %q was not released here", runner.ErrGateGone, e.name)
	case ending:
		return nil, d.failAdopted(ctx, runID, fmt.Errorf("%w: a teardown of the governed pod has begun", runner.ErrGateGone), time.Time{})
	}
	pod, err := d.waitAdoptedStarted(ctx, e, onWaiting)
	if err != nil {
		return nil, d.failAdopted(ctx, runID, err, time.Time{})
	}
	// The handoff, linearized with a teardown at the entry's mutex: no teardown began, so removing the entry loses no
	// cleanup.
	e.mu.Lock()
	if e.ending {
		e.mu.Unlock()
		return nil, d.failAdopted(ctx, runID, fmt.Errorf("%w: a teardown of the governed pod has begun", runner.ErrGateGone), time.Time{})
	}
	handedOff := d.adoptions.CompareAndDelete(runID, e)
	e.mu.Unlock()
	if !handedOff { // a teardown that completed took the entry, and cleaned up
		return nil, fmt.Errorf("%w: the governed pod's entry was removed", runner.ErrGateGone)
	}
	return adoptedPodWhere(pod, e), nil
}

// waitAdoptedStarted waits on a fresh start clock for the entry's pod to have started: every container of its spec is
// Running, or the pod has Succeeded. A pod that Failed first answers an error carrying the first container's
// terminated reason; one deleted, or replaced under its name, answers ErrGateGone.
func (d *Driver) waitAdoptedStarted(ctx context.Context, e *adoptedEntry, onWaiting func(string)) (*corev1.Pod, error) {
	clock := d.newStartClock()
	b := d.podBell(e.ns, e.name)
	defer b.stop()
	var started *corev1.Pod
	var lastGetErr error
	var lastReason string
	err := clock.poll(ctx, b, func(pollCtx context.Context) (bool, bool, error) {
		pod, err := d.clientset.CoreV1().Pods(e.ns).Get(pollCtx, e.name, metav1.GetOptions{})
		if tolerateGetError(err, &lastGetErr) {
			return false, false, nil
		}
		switch {
		case isNotFound(err):
			return false, false, fmt.Errorf("%w: the governed pod %q is gone", runner.ErrGateGone, e.name)
		case err != nil:
			return false, false, err
		case string(pod.UID) != e.uid:
			return false, false, fmt.Errorf("%w: another pod holds the governed pod's name", runner.ErrGateGone)
		case pod.DeletionTimestamp != nil:
			return false, false, fmt.Errorf("%w: the governed pod %q is being deleted", runner.ErrGateGone, e.name)
		}
		waiting := clock.observe(pod)
		if reason := waitingReason(pod); reason != lastReason {
			lastReason = reason
			if onWaiting != nil {
				onWaiting(reason)
			}
		}
		switch {
		case pod.Status.Phase == corev1.PodFailed:
			return false, false, fmt.Errorf("k8s: the governed pod %q failed before its containers started: %s", e.name, firstTerminatedReason(pod))
		case pod.Status.Phase == corev1.PodSucceeded || containersRunning(pod):
			started = pod
			return true, false, nil
		}
		return false, waiting, nil
	})
	if err != nil {
		return nil, withLastGetError(fmt.Errorf("k8s: the governed pod %q never started: %w", e.name, err), lastGetErr)
	}
	return started, nil
}

// containersRunning reports whether every container of the pod's spec has a Running status.
func containersRunning(pod *corev1.Pod) bool {
	for _, c := range pod.Spec.Containers {
		i := slices.IndexFunc(pod.Status.ContainerStatuses, func(s corev1.ContainerStatus) bool { return s.Name == c.Name })
		if i < 0 || pod.Status.ContainerStatuses[i].State.Running == nil {
			return false
		}
	}
	return len(pod.Spec.Containers) > 0
}

// firstTerminatedReason is why the pod's first terminated container ended, else the pod's own reason.
func firstTerminatedReason(pod *corev1.Pod) string {
	for _, list := range [][]corev1.ContainerStatus{pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses} {
		for _, s := range list {
			if t := s.State.Terminated; t != nil {
				if t.Reason != "" {
					return fmt.Sprintf("container %q terminated: %s (exit code %d)", s.Name, t.Reason, t.ExitCode)
				}
				return fmt.Sprintf("container %q terminated with exit code %d", s.Name, t.ExitCode)
			}
		}
	}
	if pod.Status.Reason != "" {
		return pod.Status.Reason
	}
	return "no container reported why"
}

// adoptedPodWhere is where the governed pod runs: the node the scheduler bound it to, and the RuntimeClass and
// handler the create resolved. nil when nothing is known.
func adoptedPodWhere(pod *corev1.Pod, e *adoptedEntry) *runner.SandboxWhere {
	w := runner.SandboxWhere{Node: pod.Spec.NodeName, RuntimeClass: e.terms.RuntimeClassName, RuntimeHandler: e.runtimeHandler}
	if w == (runner.SandboxWhere{}) {
		return nil
	}
	return &w
}
