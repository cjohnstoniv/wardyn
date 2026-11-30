// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

// The release of a held agent pod (runner.GateReleaser). ReleaseGate removes the readback gate with one
// patch that tests the pod's identity, state and gate, and records the releasing policy generation in the
// pod itself. AwaitGatedStart then waits for the released pod's containers and hands the run's cleanup to
// the ordinary teardown by removing the entry. Both go through the entry Driver.gates holds for the run,
// so a teardown and a release meet at the entry's mutex: no patch is sent once a teardown began, and a
// teardown that begins while a patch is out waits for its answer.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

var _ runner.GateReleaser = (*Driver)(nil)

// gateReleasable reports the first field that shows the held pod is not the pod this process created and
// still holds, or "" when the release may go on. The pod must be the entry's (and rel's) UID, not being
// deleted, held by exactly the readback gate and its annotation, bound to no node, Pending, with nothing
// run or started, carry the run's agent labels and the containers the create recorded, and be read
// within the hold's bound past its creation. A pod without a creation time is past its bound.
func (d *Driver) gateReleasable(pod *corev1.Pod, e *heldPod, runID uuid.UUID, podUID string, now time.Time) string {
	bound := pod.CreationTimestamp.Add(d.cfg.StartTimeout + d.cfg.CapacityWait + gateHoldSlack)
	switch {
	case string(pod.UID) != e.uid || e.uid != podUID:
		return "metadata.uid"
	case pod.DeletionTimestamp != nil:
		return "metadata.deletionTimestamp"
	case len(pod.Spec.SchedulingGates) != 1 || pod.Spec.SchedulingGates[0].Name != readbackGate:
		return "spec.schedulingGates"
	case pod.Annotations[gateAnnotation] != gateHeld:
		return "metadata.annotations"
	case pod.Spec.NodeName != "":
		return "spec.nodeName"
	case pod.Status.Phase != corev1.PodPending:
		return "status.phase"
	case slices.ContainsFunc(pod.Status.Conditions, func(c corev1.PodCondition) bool {
		return c.Type == corev1.PodScheduled && c.Status == corev1.ConditionTrue
	}):
		return "status.conditions"
	case slices.ContainsFunc(slices.Concat(pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses), func(s corev1.ContainerStatus) bool {
		return s.State.Running != nil || s.State.Terminated != nil
	}):
		return "status.containerStatuses"
	case !hasAgentLabels(pod.Labels, runID):
		return "metadata.labels"
	case !slices.Equal(containerImages(pod.Spec.InitContainers), e.initImages):
		return "spec.initContainers"
	case !slices.Equal(containerImages(pod.Spec.Containers), e.images):
		return "spec.containers"
	case now.After(bound):
		return "the hold's time bound"
	}
	return ""
}

// heldEntry is the entry of run ref's held pod when it is the pod with rel's UID, else nil.
func (d *Driver) heldEntry(rel runner.GateRelease) (uuid.UUID, *heldPod) {
	runID, err := runIDFromAgentPodName(rel.Ref)
	if err != nil {
		return uuid.Nil, nil
	}
	v, _ := d.gates.Load(runID)
	e, _ := v.(*heldPod)
	if e == nil || e.uid != rel.PodUID || e.name != rel.Ref {
		return runID, nil
	}
	return runID, e
}

// failHeld tears the held run down through its entry after a failure of its release or start, on the
// bound failGated gives it, and returns err.
func (d *Driver) failHeld(ctx context.Context, runID uuid.UUID, e *heldPod, err error) error {
	if terr := d.failGated(ctx, runID, e); terr != nil {
		slog.Error("wardynd: k8s substrate: a held sandbox that failed to start was not fully torn down",
			slog.String("run_id", runID.String()), slog.String("error", err.Error()), slog.String("teardown_err", terr.Error()))
	}
	return err
}

// notReleased is the error of a release that provably did not apply.
func notReleased(format string, args ...any) error {
	return fmt.Errorf("k8s: release gate: %w: "+format, append([]any{runner.ErrGateNotReleased}, args...)...)
}

// ReleaseGate removes the held pod's gate, once, if it is still the pod this process created and held.
// The answer follows runner.GateReleaser: ErrGateNotReleased only when no patch of this process can have
// applied; every error after the entry is found has torn the sandbox down first.
func (d *Driver) ReleaseGate(ctx context.Context, rel runner.GateRelease) error {
	runID, e := d.heldEntry(rel)
	if e == nil {
		return fmt.Errorf("k8s: release gate: no sandbox held under %q with this pod UID is recorded here", rel.Ref)
	}
	e.mu.Lock()
	released, patchUnknown, ending := e.released, e.patchUnknown, e.ending
	e.mu.Unlock()
	switch {
	case released || patchUnknown:
		return fmt.Errorf("k8s: release gate: %q was already released, or a release of it is unanswered", rel.Ref)
	case ending:
		return d.failHeld(ctx, runID, e, notReleased("a teardown of %q has begun", rel.Ref))
	}
	for attempt := 1; ; attempt++ {
		retry, err := d.releaseAttempt(ctx, runID, e, rel, attempt)
		switch {
		case err != nil:
			return d.failHeld(ctx, runID, e, err)
		case !retry:
			return nil
		}
	}
}

// releaseAttempt reads the pod, checks it (gateReleasable) and sends one patch, under the entry's mutex
// from the flag check until the patch answers. retry is a definite refusal of this patch with attempts
// left: the caller reads and checks the pod again.
func (d *Driver) releaseAttempt(ctx context.Context, runID uuid.UUID, e *heldPod, rel runner.GateRelease, attempt int) (retry bool, err error) {
	pod, err := d.readPod(ctx, e.ns, e.name)
	if err != nil {
		return false, notReleased("read the held pod: %w", err)
	}
	if field := d.gateReleasable(pod, e, runID, rel.PodUID, e.clock.now()); field != "" {
		return false, notReleased("the held pod is not as it was created (%s)", field)
	}
	patch, err := json.Marshal([]jsonPatchOp{
		{Op: "test", Path: "/metadata/uid", Value: rel.PodUID},
		{Op: "test", Path: "/metadata/resourceVersion", Value: pod.ResourceVersion},
		{Op: "test", Path: "/spec/schedulingGates", Value: []corev1.PodSchedulingGate{{Name: readbackGate}}},
		{Op: "test", Path: "/metadata/annotations/wardyn.dev~1readback-gate", Value: gateHeld},
		{Op: "replace", Path: "/metadata/annotations/wardyn.dev~1readback-gate", Value: gateReleasedPrefix + strconv.Itoa(rel.PolicyGeneration)},
		{Op: "remove", Path: "/spec/schedulingGates"},
	})
	if err != nil {
		return false, notReleased("build the patch: %w", err)
	}

	e.mu.Lock()
	switch {
	case e.ending:
		e.mu.Unlock()
		return false, notReleased("a teardown of %q has begun", rel.Ref)
	case e.released || e.patchUnknown:
		e.mu.Unlock()
		return false, fmt.Errorf("k8s: release gate: %q was already released, or a release of it is unanswered", rel.Ref)
	}
	_, perr := d.clientset.CoreV1().Pods(e.ns).Patch(ctx, e.name, k8stypes.JSONPatchType, patch, metav1.PatchOptions{})
	switch {
	case perr == nil:
		e.released = true
		e.mu.Unlock()
		return false, nil
	case apierrors.IsInvalid(perr) || apierrors.IsConflict(perr):
		e.mu.Unlock()
		if attempt < ungateAttempts {
			return true, nil
		}
		return false, notReleased("the pod changed under every patch: %w", perr)
	case ungateRefused(perr):
		e.mu.Unlock()
		return false, notReleased("the API server refused the patch: %w", perr)
	}
	e.patchUnknown = true
	e.mu.Unlock()
	return false, d.releaseOutcome(ctx, e, rel, perr)
}

// releaseOutcome settles an ambiguous patch (a timeout, a 5xx, a dropped link, the context's end) with
// one fresh read on a bound of its own: nil when the pod is ours with the release's annotation, which can
// come after ctx's deadline, else the patch's error, whose outcome stays unknown.
func (d *Driver) releaseOutcome(ctx context.Context, e *heldPod, rel runner.GateRelease, perr error) error {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), gateReadBound)
	defer cancel()
	got, err := d.readPod(rctx, e.ns, e.name)
	if err == nil && string(got.UID) == e.uid && got.Annotations[gateAnnotation] == gateReleasedPrefix+strconv.Itoa(rel.PolicyGeneration) {
		e.mu.Lock()
		e.released = true
		e.mu.Unlock()
		return nil
	}
	return fmt.Errorf("k8s: release gate: the patch's answer did not arrive, so the release may have applied: %w", errors.Join(perr, err))
}

// AwaitGatedStart waits for the released pod's containers to run, then reports where it runs and hands the
// run to the ordinary teardown. It answers ErrGateGone, tearing nothing down, when no entry shows this
// process released that pod; every other error tears the sandbox down first.
func (d *Driver) AwaitGatedStart(ctx context.Context, rel runner.GateRelease, onWaiting func(detail string)) (*runner.SandboxWhere, error) {
	runID, e := d.heldEntry(rel)
	if e == nil {
		return nil, fmt.Errorf("%w: no sandbox held under %q with this pod UID is recorded here", runner.ErrGateGone, rel.Ref)
	}
	e.mu.Lock()
	released := e.released
	e.mu.Unlock()
	if !released {
		return nil, fmt.Errorf("%w: %q was not released here", runner.ErrGateGone, rel.Ref)
	}

	// The hold does not consume the start budget: one clock is used for both ends of the wait.
	e.clock.begin = e.clock.begin.Add(e.clock.now().Sub(e.pausedAt))
	if err := d.waitAgentContainers(ctx, e.clock, e.ns, runID, e.extras, onWaiting); err != nil {
		return nil, d.failHeld(ctx, runID, e, err)
	}
	if err := d.recheckHeldDrives(ctx, e); err != nil {
		return nil, d.failHeld(ctx, runID, e, err)
	}

	// The handoff, linearized with a teardown at the entry's mutex: the read shows the created pod under
	// its name, so the waits read it; and no teardown began, so removing the entry loses no cleanup.
	pod, err := d.readPod(ctx, e.ns, e.name)
	if err != nil {
		return nil, d.failHeld(ctx, runID, e, err)
	}
	if pod.UID != k8stypes.UID(e.uid) {
		return nil, d.failHeld(ctx, runID, e, fmt.Errorf("%w: another pod holds the held pod's name", runner.ErrGateGone))
	}
	e.mu.Lock()
	if e.ending {
		e.mu.Unlock()
		return nil, d.failHeld(ctx, runID, e, fmt.Errorf("%w: a teardown of the held pod has begun", runner.ErrGateGone))
	}
	d.gates.CompareAndDelete(runID, e)
	e.mu.Unlock()
	return d.agentPodWhere(ctx, e.ns, runID, e.runtimeClassName, e.runtimeHandler), nil
}

// recheckHeldDrives holds the run to the drive claims the create judged, once its containers run. The
// entry records the judged UIDs; the claims' names come from the created pod's volumes, which a pod's
// spec never changes.
func (d *Driver) recheckHeldDrives(ctx context.Context, e *heldPod) error {
	if len(e.claims) == 0 {
		return nil
	}
	pod, err := d.readPod(ctx, e.ns, e.name)
	if err != nil {
		return err
	}
	drives := make([]types.DriveMount, len(e.claims))
	for i := range drives {
		name := driveVolumeNameAt(i)
		at := slices.IndexFunc(pod.Spec.Volumes, func(v corev1.Volume) bool { return v.Name == name && v.PersistentVolumeClaim != nil })
		if at < 0 {
			return fmt.Errorf("k8s: drive: the held pod has no claim volume %q to re-check", name)
		}
		drives[i].ObjectName = pod.Spec.Volumes[at].PersistentVolumeClaim.ClaimName
	}
	return recheckDriveClaims(ctx, d.clientset, e.ns, drives, e.claims)
}
