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
	"sync"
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
	}
	if field := gateHoldLost(pod); field != "" {
		return field
	}
	switch {
	case pod.Status.Phase != corev1.PodPending: // an empty or unknown phase: no proof of a start, but no release
		return "status.phase"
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

// gateHoldLost reports the first field that positively shows the pod is no longer held, so its containers
// may have started: the readback gate or the hold annotation gone, a node bound, a phase of Running,
// Succeeded or Failed, PodScheduled true, or a container running or ended. "" when nothing shows that.
// Another gate beside the readback gate, a deletion, an empty or unknown phase, a label, an image and the
// time bound only refuse the release.
func gateHoldLost(pod *corev1.Pod) string {
	switch {
	case !slices.ContainsFunc(pod.Spec.SchedulingGates, func(g corev1.PodSchedulingGate) bool { return g.Name == readbackGate }):
		return "spec.schedulingGates"
	case pod.Annotations[gateAnnotation] != gateHeld:
		return "metadata.annotations"
	case pod.Spec.NodeName != "":
		return "spec.nodeName"
	case pod.Status.Phase == corev1.PodRunning || pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed:
		return "status.phase"
	case slices.ContainsFunc(pod.Status.Conditions, func(c corev1.PodCondition) bool {
		return c.Type == corev1.PodScheduled && c.Status == corev1.ConditionTrue
	}):
		return "status.conditions"
	case slices.ContainsFunc(slices.Concat(pod.Status.InitContainerStatuses, pod.Status.ContainerStatuses), func(s corev1.ContainerStatus) bool {
		return s.State.Running != nil || s.State.Terminated != nil
	}):
		return "status.containerStatuses"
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

// gateFailWithin is how long a failed release or start has to tear its sandbox down, once the failure is
// seen. A test shortens it.
var gateFailWithin = gateFailTimeout

// gateClaim names one operation (a release or an await) on one held pod's entry.
type gateClaim struct {
	e  *heldPod
	op string
}

// gateClaims holds the operations in flight, one per entry and kind. An operation owns its entry from
// before it reads the pod until its failure teardown returns, so two calls for one pod never overlap:
// the second answers at once and leaves the outcome, and any teardown, to the owner.
var gateClaims sync.Map // gateClaim -> struct{}

// errGateBusy is the answer of a call that finds another call of its kind owning the held pod's entry: the
// pod is intact, and the owner learns the outcome. It is not ErrGateGone, which says the pod is gone.
var errGateBusy = errors.New("another call for this held sandbox is in progress")

// gateClaimState is what claimGate found.
type gateClaimState int

const (
	gateClaimed gateClaimState = iota // the caller owns the entry
	gateBusy                          // another call of the kind owns an entry that is still stored
	gateRemoved                       // e is no longer the run's stored entry: a start was reported or a teardown completed
)

// claimGate takes the run's entry e for op.
func (d *Driver) claimGate(runID uuid.UUID, e *heldPod, op string) (done func(), state gateClaimState) {
	if cur, _ := d.gates.Load(runID); cur != e {
		return nil, gateRemoved
	}
	k := gateClaim{e, op}
	if _, loaded := gateClaims.LoadOrStore(k, struct{}{}); loaded {
		return nil, gateBusy
	}
	if cur, _ := d.gates.Load(runID); cur != e { // removed after the first look, by an owner that has since gone
		gateClaims.Delete(k)
		return nil, gateRemoved
	}
	return func() { gateClaims.Delete(k) }, gateClaimed
}

// gateLimit is the time a failure teardown, and the read that settles a lost answer, must end by: the
// allowance after the failure is seen, or after the caller's deadline when that has already passed. The
// cleanup context built on it is not the caller's, so the caller's cancellation does not cut it.
func gateLimit(ctx context.Context) time.Time {
	from := time.Now()
	if dl, ok := ctx.Deadline(); ok && dl.Before(from) {
		from = dl
	}
	return from.Add(gateFailWithin)
}

// failHeld tears the held run down through its entry after a failure of its release or start, and
// returns err. The teardown ends by limit, which the caller's cancellation does not cut; a zero limit is
// gateLimit(ctx). It leaves the entry stored: only a teardown that completed removes it.
func (d *Driver) failHeld(ctx context.Context, runID uuid.UUID, e *heldPod, err error, limit time.Time) error {
	if limit.IsZero() {
		limit = gateLimit(ctx)
	}
	fctx, cancel := context.WithDeadline(context.WithoutCancel(ctx), limit)
	defer cancel()
	zero := int64(0)
	if terr := d.teardownRunHeld(fctx, runID, nil, e, &zero); terr != nil {
		slog.Error("wardynd: k8s substrate: a held sandbox that failed to start was not fully torn down",
			slog.String("run_id", runID.String()), slog.String("error", err.Error()), slog.String("teardown_err", terr.Error()))
	}
	return err
}

// notReleased is the error of a release that provably did not apply.
func notReleased(format string, args ...any) error {
	return fmt.Errorf("k8s: release gate: %w: "+format, append([]any{runner.ErrGateNotReleased}, args...)...)
}

// holdLost is the error of a release that sent no patch because the pod this process created no longer
// shows its hold (field, gateHoldLost): not released, and the containers may have started before it was read.
func holdLost(field string) error {
	return fmt.Errorf("k8s: release gate: %w: %w (%s)", runner.ErrGateNotReleased, runner.ErrGateHoldLost, field)
}

// ReleaseGate removes the held pod's gate, once, if it is still the pod this process created and held.
// The answer follows runner.GateReleaser: ErrGateNotReleased only when no patch of this process can have
// applied. One call owns the entry for the whole release; an overlapping call answers an unknown outcome
// and leaves everything to it, tearing nothing down. The owner attempts a teardown of the sandbox before
// it returns an error that follows the entry's discovery, on a bound of its own; that teardown can fail
// (the error is logged, and the entry stays for the next stop), and it is not attempted at all when the
// call found no entry or another call owns it.
func (d *Driver) ReleaseGate(ctx context.Context, rel runner.GateRelease) error {
	if runID, ae := d.adoptedEntryFor(rel); ae != nil { // a governed pod: adoption_release.go
		return d.releaseAdopted(ctx, runID, ae, rel)
	}
	runID, e := d.heldEntry(rel)
	if e == nil {
		return fmt.Errorf("k8s: release gate: no sandbox held under %q with this pod UID is recorded here", rel.Ref)
	}
	done, state := d.claimGate(runID, e, "release")
	switch state {
	case gateBusy:
		return fmt.Errorf("k8s: release gate: %q: %w; its owner learns the outcome", rel.Ref, errGateBusy)
	case gateRemoved:
		return fmt.Errorf("k8s: release gate: the sandbox held under %q is no longer held here", rel.Ref)
	}
	defer done()
	e.mu.Lock()
	released, patchUnknown, ending := e.released, e.patchUnknown, e.ending
	e.mu.Unlock()
	switch {
	case released || patchUnknown:
		return fmt.Errorf("k8s: release gate: %q was already released, or a release of it is unanswered", rel.Ref)
	case ending:
		return d.failHeld(ctx, runID, e, notReleased("a teardown of %q has begun", rel.Ref), time.Time{})
	}
	var limit time.Time
	for attempt := 1; ; attempt++ {
		retry, err := d.releaseAttempt(ctx, runID, e, rel, attempt, &limit)
		switch {
		case err != nil:
			return d.failHeld(ctx, runID, e, err, limit)
		case !retry:
			return nil
		}
	}
}

// releaseAttempt reads the pod, checks it (gateReleasable) and sends one patch, under the entry's mutex
// from the flag check until the patch answers. retry is a definite refusal of this patch with attempts
// left: the caller reads and checks the pod again. limit is set when the patch's answer is lost: the time
// the read that settles it and the failure teardown must both end by.
func (d *Driver) releaseAttempt(ctx context.Context, runID uuid.UUID, e *heldPod, rel runner.GateRelease, attempt int, limit *time.Time) (retry bool, err error) {
	pod, err := d.readPod(ctx, e.ns, e.name)
	if err != nil {
		return false, notReleased("read the held pod: %w", err)
	}
	if field := d.gateReleasable(pod, e, runID, rel.PodUID, e.clock.now()); field != "" {
		if lost := gateHoldLost(pod); lost != "" && string(pod.UID) == e.uid {
			return false, holdLost(lost)
		}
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
	case e.released || e.patchUnknown: // an applied or unanswered patch outranks a teardown that began since
		e.mu.Unlock()
		return false, fmt.Errorf("k8s: release gate: %q was already released, or a release of it is unanswered", rel.Ref)
	case e.ending:
		e.mu.Unlock()
		return false, notReleased("a teardown of %q has begun", rel.Ref)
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
		if apierrors.IsForbidden(perr) {
			d.invalidateGatedStart(fmt.Sprintf("the API server refused to patch pods in %q (a missing pods: patch grant or an admission policy)", e.ns))
		}
		return false, notReleased("the API server refused the patch: %w", perr)
	}
	e.patchUnknown = true
	e.mu.Unlock()
	*limit = gateLimit(ctx)
	return false, d.releaseOutcome(ctx, e, rel, perr, *limit)
}

// releaseOutcome settles an ambiguous patch (a timeout, a 5xx, a dropped link, the context's end) with
// one fresh read, on a context that the caller's cancellation does not cut and that ends by limit, the
// time the failure teardown ends by too. It answers nil when the pod is ours with the release's
// annotation, which can come after ctx's deadline, else the patch's error, whose outcome stays unknown.
func (d *Driver) releaseOutcome(ctx context.Context, e *heldPod, rel runner.GateRelease, perr error, limit time.Time) error {
	rctx, cancel := context.WithDeadline(context.WithoutCancel(ctx), gateEarlier(limit, time.Now().Add(gateReadBound)))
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

// gateEarlier is the earlier of two times.
func gateEarlier(a, b time.Time) time.Time {
	if b.Before(a) {
		return b
	}
	return a
}

// AwaitGatedStart waits for the released pod's containers to run, then reports where it runs and hands the
// run to the ordinary teardown. It answers ErrGateGone, tearing nothing down, when no entry shows this
// process released that pod or the entry has been removed; a call that finds another await owning the
// intact entry answers errGateBusy, also tearing nothing down, and leaves the start to the owner. Every
// other error tears the sandbox down first, and that teardown can fail. One call owns the entry from before it touches the start clock until it returns,
// so the clock resumes once and only the owner hands off or cleans up. A teardown may still run at any
// time: it meets the owner at the entry's mutex.
func (d *Driver) AwaitGatedStart(ctx context.Context, rel runner.GateRelease, onWaiting func(detail string)) (*runner.SandboxWhere, error) {
	if runID, ae := d.adoptedEntryFor(rel); ae != nil { // a governed pod: adoption_release.go
		return d.awaitAdopted(ctx, runID, ae, onWaiting)
	}
	runID, e := d.heldEntry(rel)
	if e == nil {
		return nil, fmt.Errorf("%w: no sandbox held under %q with this pod UID is recorded here", runner.ErrGateGone, rel.Ref)
	}
	done, state := d.claimGate(runID, e, "await")
	switch state {
	case gateBusy: // the pod is intact and the owner learns the start: not "gone"
		return nil, fmt.Errorf("k8s: await gated start: %q: %w", rel.Ref, errGateBusy)
	case gateRemoved:
		return nil, fmt.Errorf("%w: the sandbox held under %q is no longer held here", runner.ErrGateGone, rel.Ref)
	}
	defer done()
	e.mu.Lock()
	released, ending := e.released, e.ending
	e.mu.Unlock()
	switch {
	case !released:
		return nil, fmt.Errorf("%w: %q was not released here", runner.ErrGateGone, rel.Ref)
	case ending: // a failed stop, or an earlier failed wait: the clock has been resumed once or never
		return nil, d.failHeld(ctx, runID, e, fmt.Errorf("%w: a teardown of the held pod has begun", runner.ErrGateGone), time.Time{})
	}

	// The hold does not consume the start budget: one clock is used for both ends of the wait.
	e.clock.begin = e.clock.begin.Add(e.clock.now().Sub(e.pausedAt))
	if err := d.waitAgentContainers(ctx, e.clock, e.ns, runID, e.extras, onWaiting); err != nil {
		return nil, d.failHeld(ctx, runID, e, err, time.Time{})
	}
	if err := d.recheckHeldDrives(ctx, e); err != nil {
		return nil, d.failHeld(ctx, runID, e, err, time.Time{})
	}

	// The handoff, linearized with a teardown at the entry's mutex: the read shows the created pod under
	// its name, so the waits read it; and no teardown began, so removing the entry loses no cleanup.
	pod, err := d.readPod(ctx, e.ns, e.name)
	if err != nil {
		return nil, d.failHeld(ctx, runID, e, err, time.Time{})
	}
	if pod.UID != k8stypes.UID(e.uid) {
		return nil, d.failHeld(ctx, runID, e, fmt.Errorf("%w: another pod holds the held pod's name", runner.ErrGateGone), time.Time{})
	}
	e.mu.Lock()
	if e.ending {
		e.mu.Unlock()
		return nil, d.failHeld(ctx, runID, e, fmt.Errorf("%w: a teardown of the held pod has begun", runner.ErrGateGone), time.Time{})
	}
	handedOff := d.gates.CompareAndDelete(runID, e)
	e.mu.Unlock()
	if !handedOff { // the entry is no longer this run's: a teardown that completed took it, and cleaned up
		return nil, fmt.Errorf("%w: the held pod's entry was removed", runner.ErrGateGone)
	}
	// The held pod's bracket (runner mode) ends here, at the handoff, or with a teardown (heldPod.completed);
	// an Await refused before the release keeps it for the release and the wait that follow.
	d.brackets.Delete(e.name)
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
