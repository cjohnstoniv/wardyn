// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// StopProxy and runner-mode teardown (design K1 §3.1 StopProxy, R6-M1, R7-M1, r7 L3, Q2, P2).
// Every path keeps one order: read the pod and check an arm; persist the witness; remove only
// runnerd's finalizer with a JSON patch guarded by UID and resourceVersion; then the manager stamps
// ProxyStoppedAt, and teardown drops pods, Secrets, NetworkPolicies in that order.

var (
	errRunnerNetPolOverride = errors.New("k8s: a runner boots only on an enforced NetworkPolicy canary verdict: WARDYN_K8S_ALLOW_UNENFORCED_NETPOL and WARDYN_K8S_ACK_AMBIENT_DEFAULT_DENY are refused " +
		"(for an ambient platform default-deny, use a runs namespace that deny does not cover)")
	// errRelayIPFenced: a new proxy pod reported an IP a fenced run still holds. It wraps the
	// runner.ErrRelayIPFenced sentinel, so it crosses the wire as its own code.
	errRelayIPFenced = fmt.Errorf("the proxy pod's IP is still fenced for another run whose termination is unknown: %w", runner.ErrRelayIPFenced)
	// errDecisionSinkUnwired: runner mode has no decision sink to hand the proxy.
	errDecisionSinkUnwired = errors.New("k8s: this runner has no decision sink for the proxy's decisions; refusing to create a sandbox")
	// errTerminationUnknown: no arm of completion evidence holds yet.
	errTerminationUnknown = errors.New("k8s: termination unknown: no completion evidence for the pod yet")
	errStaleWitnessPatch  = errors.New("k8s: the stop-proof finalizer patch met a changed object; re-reading")
)

const (
	proxyStopBound = 20 * time.Second
	agentStopBound = defaultPodGracePeriod + teardownPollSlack // 45 s
	sinkDrainBound = 5 * time.Second
	evidencePoll   = 500 * time.Millisecond
	// staleWitnessRetries bounds the immediate re-checks after a 409 or 422 on the finalizer patch.
	staleWitnessRetries = 3
)

// runnerGrace never lets a pod delete be a force delete, in either mode: a zero grace removes the object
// without the kubelet confirming (R4-M2). nil keeps the pod's own grace.
func runnerGrace(g *int64) *int64 {
	if g == nil || *g >= 1 {
		return g
	}
	one := int64(1)
	return &one
}

// StopProxy stops a runner-mode sandbox's proxy and returns only once completion evidence for the
// proxy is persisted and runnerd's finalizer removed, or a validated lapse proves its egress
// stopped. Without evidence the agent pod is deleted too; the answer is then a typed
// ContainmentPendingError (agent_only, or pending_delete once both delete bounds passed) or a plain
// error, and the manager retries each tick. Server mode is unchanged: ErrEndUnsupported. A lost server run's
// proxy is stopped by StopLostProxyAt instead.
func (d *Driver) StopProxy(ctx context.Context, ref string) error {
	if !d.runnerMode() {
		return runner.ErrEndUnsupported
	}
	runID, err := runIDFromAgentPodName(ref)
	if err != nil {
		return fmt.Errorf("k8s: stop proxy: %w", err)
	}
	oneSecond := int64(1)
	proxyDone, perr := d.containPod(ctx, runID, componentProxy, proxyPodName(runID), &oneSecond, proxyStopBound, true)
	if proxyDone {
		return nil
	}
	if ev, err := d.loadEvidence(runID); err == nil && ev.Lapsed {
		return nil
	}
	agentDone, aerr := d.containPod(ctx, runID, componentAgent, agentPodName(runID), nil, agentStopBound, false)
	cause := errors.Join(perr, aerr)
	if cause == nil {
		cause = errTerminationUnknown
	}
	return d.pendingOr(runID, agentDone, cause, "k8s: stop proxy of run %s: %w")
}

// pendingOr classifies a run whose proxy has no completion evidence: the typed
// ContainmentPendingError (agent_only, or pending_delete once both delete bounds passed), or else a
// plain error from plainFormat (run ID, cause) while the bounds still run. Shared by StopProxy and
// runner-mode teardown so a held kill is held for its run, never a refused session.
func (d *Driver) pendingOr(runID uuid.UUID, agentDone bool, cause error, plainFormat string) error {
	var kind string
	ev, err := d.mutate(runID, func(ev *runEvidence) (bool, error) {
		now := d.now()
		past := func(comp string, bound time.Duration) bool {
			pe := ev.Pods[comp]
			return pe != nil && pe.DeleteAt != nil && now.Sub(*pe.DeleteAt) >= bound
		}
		switch {
		case agentDone:
			kind = runner.ContainmentAgentOnly
		case past(componentProxy, proxyStopBound) && past(componentAgent, agentStopBound):
			kind = runner.ContainmentPendingDelete
		default:
			return false, nil
		}
		changed := false
		if kind == runner.ContainmentPendingDelete && !ev.Hold {
			ev.Hold, changed = true, true
		}
		if ev.PendingSince == nil {
			t := now.UTC()
			ev.PendingSince, changed = &t, true
		}
		return changed, nil
	})
	if err != nil {
		return errors.Join(cause, err)
	}
	if kind == "" {
		return fmt.Errorf(plainFormat, runID, cause)
	}
	return &runner.ContainmentPendingError{Kind: kind, NameReused: len(ev.Reuse) > 0, NoCausalAssociation: ev.noCausalAssociation(), Tuple: ev.tuple(runID), Err: cause}
}

// NoteValidatedLapse records the proxy's validated lapsed frame (§6.2): an authenticated session
// at the current gen. It proves egress stopped; it removes no finalizer and releases no hold.
func (d *Driver) NoteValidatedLapse(runID uuid.UUID) error {
	_, err := d.mutate(runID, func(ev *runEvidence) (bool, error) {
		changed := !ev.Lapsed
		ev.Lapsed = true
		return changed, nil
	})
	return err
}

// ensureFence persists the run's relay fence, once, then applies it in the relay. It runs before
// runnerd's first delete of either pod, on every containment path (R4-M1). The run's lock is held
// from the save through the relay call, so a witness save and its release cannot fall between them
// and leave a recycled IP refused.
func (d *Driver) ensureFence(runID uuid.UUID) error {
	unlock := d.runLock(runID)
	defer unlock()
	ev, err := d.mutateLocked(runID, func(ev *runEvidence) (bool, error) {
		if ev.Fence != nil {
			return false, nil
		}
		f := &relayFence{At: d.now().UTC()}
		if p := ev.Pods[componentProxy]; p != nil {
			f.ProxyUID, f.ProxyIP = p.UID, p.PodIP
		}
		ev.Fence = f
		return true, nil
	})
	if err != nil {
		return err
	}
	// A proxy with a persisted witness has had its IP refusal released (as ReplayFences skips it): a
	// later containment path, StopSandbox after StopProxy, must not refuse a recycled IP again.
	if p := ev.Pods[componentProxy]; p != nil && p.Witness != nil {
		return nil
	}
	if d.cfg.Fence != nil {
		d.cfg.Fence(runID, ev.Fence.ProxyIP)
	}
	return nil
}

// ReplayFences applies every persisted fence of runIDs in the relay. runnerd calls it at startup
// before Online sets the relay's peer, so the replay lands before READY.
func (d *Driver) ReplayFences(runIDs []uuid.UUID) error {
	var errs []error
	for _, id := range runIDs {
		ev, err := d.loadEvidence(id)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		// A run whose proxy has a persisted witness is not replayed: its IP refusal ended there.
		if p := ev.Pods[componentProxy]; p != nil && p.Witness != nil {
			continue
		}
		if ev.Fence != nil && d.cfg.Fence != nil {
			d.cfg.Fence(id, ev.Fence.ProxyIP)
		}
	}
	return errors.Join(errs...)
}

// containPod brings one pod to completion evidence: the pre-delete read (which also records a pod
// first met without a record), the fence, runnerd's own delete, the closing list, then the evidence
// wait bounded at bound from the recorded delete. done is true only once the pod's witness is
// persisted and runnerd's finalizer removed, or when no pod object was ever created.
func (d *Driver) containPod(ctx context.Context, runID uuid.UUID, component, name string, grace *int64, bound time.Duration, drain bool) (bool, error) {
	ev, err := d.loadEvidence(runID)
	if err != nil {
		return false, err
	}
	pe := ev.Pods[component]
	if pe != nil && pe.Witness != nil && pe.FinalizerOff {
		return d.settled(ctx, runID, component) // a crash may have come before the settlement
	}
	if pe == nil || pe.DeleteAt == nil {
		if drain && d.cfg.Sink != nil {
			// Drain before the delete: the proxy stops reserving and flushes, at most 5 s.
			// Containment proceeds whatever it answers.
			var key [32]byte // the run's saved key; the zero hash, any producer, for a record without one
			if b, err := hex.DecodeString(ev.SinkKeyHash); err == nil && len(b) == len(key) {
				key = [32]byte(b)
			}
			dctx, cancel := context.WithTimeout(ctx, sinkDrainBound)
			_ = d.cfg.Sink.Drain(dctx, runID, key)
			cancel()
		}
		ns, err := d.runNamespace(ctx, runID)
		if err != nil {
			return false, err
		}
		pod, gerr := d.clientset.CoreV1().Pods(ns).Get(ctx, name, metav1.GetOptions{})
		switch {
		case isNotFound(gerr):
			if pe == nil || pe.UID == "" {
				// No object was ever held under the finalizer, so no process can be running.
				return d.settled(ctx, runID, component)
			}
			// The held object vanished before runnerd's delete (a stripped finalizer). NotFound is
			// not evidence: fence the run and start the delete bound from now, so the run becomes
			// typed pending instead of erroring forever.
			if err := d.ensureFence(runID); err != nil {
				return false, err
			}
			if err := d.markDeleted(runID, component, name); err != nil {
				return false, err
			}
		case gerr != nil:
			return false, fmt.Errorf("k8s: read %s before delete: %w", name, gerr)
		default:
			if err := d.ownPod(pod, runID); err != nil {
				return false, err
			}
			if _, err := d.observePod(ctx, runID, component, pod); err != nil {
				return false, err
			}
			if err := d.ensureFence(runID); err != nil {
				return false, err
			}
			opts := metav1.DeleteOptions{GracePeriodSeconds: runnerGrace(grace), Preconditions: &metav1.Preconditions{UID: &pod.UID}}
			if component == componentProxy {
				orphan := metav1.DeletePropagationOrphan
				opts.PropagationPolicy = &orphan
			}
			if err := d.clientset.CoreV1().Pods(ns).Delete(ctx, name, opts); err != nil && !isNotFound(err) {
				return false, fmt.Errorf("k8s: delete %s: %w", name, err)
			}
			if err := d.markDeleted(runID, component, name); err != nil {
				return false, err
			}
			if _, err := d.closingList(ctx, runID, component); err != nil {
				return false, err
			}
		}
	} else if pe.Closing == nil && pe.NodeName != "" {
		// A crash between the delete and the persisted closing list lost it: take it now.
		if _, err := d.closingList(ctx, runID, component); err != nil {
			return false, err
		}
	}
	done, err := d.awaitEvidence(ctx, runID, component, name, bound)
	if !done {
		return false, err
	}
	return d.settled(ctx, runID, component)
}

// markDeleted persists the pod's DeleteAt, once: the start of its evidence bound.
func (d *Driver) markDeleted(runID uuid.UUID, component, name string) error {
	_, err := d.mutate(runID, func(ev *runEvidence) (bool, error) {
		p := ev.pod(component, name)
		if p.DeleteAt != nil {
			return false, nil
		}
		t := d.now().UTC()
		p.DeleteAt = &t
		return true, nil
	})
	return err
}

// settled finishes a pod that has completion evidence: for the proxy, its producer is settled.
func (d *Driver) settled(ctx context.Context, runID uuid.UUID, component string) (bool, error) {
	if component != componentProxy {
		return true, nil
	}
	return d.settleProducer(ctx, runID)
}

// settleProducer writes off the proxy's sink liability, once, and only here: after completion
// evidence for the proxy pod is persisted and its finalizer removed (lane K9: never on a NotFound
// alone, termination unknown or a lapsed frame).
func (d *Driver) settleProducer(ctx context.Context, runID uuid.UUID) (bool, error) {
	ev, err := d.loadEvidence(runID)
	if err != nil {
		return false, err
	}
	if ev.ProducerGone || ev.SinkKeyHash == "" || d.cfg.Sink == nil {
		return true, nil
	}
	b, err := hex.DecodeString(ev.SinkKeyHash)
	if err != nil || len(b) != 32 {
		return false, fmt.Errorf("k8s: run %s: malformed sink key hash", runID)
	}
	if err := d.cfg.Sink.ProducerGone(ctx, runID, [32]byte(b)); err != nil {
		return false, fmt.Errorf("k8s: settle the proxy's decision producer: %w", err)
	}
	_, err = d.mutate(runID, func(ev *runEvidence) (bool, error) {
		ev.ProducerGone = true
		return true, nil
	})
	return err == nil, err
}

// ReregisterSinks registers each run's persisted sink key hash again. runnerd calls it at startup
// before Online, so a proxy reconnecting after a restart authenticates.
func (d *Driver) ReregisterSinks(runIDs []uuid.UUID) error {
	if d.cfg.Sink == nil {
		return nil
	}
	var errs []error
	for _, id := range runIDs {
		ev, err := d.loadEvidence(id)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if ev.SinkKeyHash == "" {
			continue
		}
		b, err := hex.DecodeString(ev.SinkKeyHash)
		if err != nil || len(b) != 32 {
			errs = append(errs, fmt.Errorf("k8s: run %s: malformed sink key hash", id))
			continue
		}
		var h [32]byte
		copy(h[:], b)
		if err := d.cfg.Sink.Register(id, h); err != nil {
			errs = append(errs, fmt.Errorf("k8s: re-register run %s with the decision sink: %w", id, err))
		}
	}
	return errors.Join(errs...)
}

// ownPod refuses a pod that does not carry this runner's and this run's labels.
func (d *Driver) ownPod(pod *corev1.Pod, runID uuid.UUID) error {
	l := pod.Labels
	if l[labelManaged] != "true" || l[labelRun] != runID.String() || l[runner.LabelRunnerID] != d.cfg.RunnerID {
		return fmt.Errorf("k8s: pod %s: %w", pod.Name, runner.ErrNotRunnerSandbox)
	}
	return nil
}

// awaitEvidence polls the held object until an arm holds or the bound, counted from runnerd's
// recorded delete, passes.
func (d *Driver) awaitEvidence(ctx context.Context, runID uuid.UUID, component, name string, bound time.Duration) (bool, error) {
	var last error
	for stale := 0; ; {
		done, err := d.checkOnce(ctx, runID, component, name)
		if done {
			return true, nil
		}
		last = err
		if errors.Is(err, errStaleWitnessPatch) && stale < staleWitnessRetries {
			stale++ // the object changed under the witness: re-read and re-check now (r7 L3)
			continue
		}
		ev, lerr := d.loadEvidence(runID)
		if lerr != nil {
			return false, errors.Join(last, lerr)
		}
		pe := ev.Pods[component]
		if pe == nil || pe.DeleteAt == nil || d.now().Sub(*pe.DeleteAt) >= bound {
			return false, last
		}
		// A poll, not the pod watch: the arms rest on the node as well as the pod (gone, or tainted out of
		// service), which rings no pod bell, and this runs only for a stopping pod, within its stop bound.
		select {
		case <-ctx.Done():
			return false, errors.Join(last, ctx.Err())
		case <-time.After(evidencePoll):
		}
	}
}

// stopRecord is the run's record of component as this load shows it, when it is still the pod the stop read (uid). A
// record a redraw closed (nil) or replaced with a newer pod's is not this stop's to write or judge: errRedrawnPod, as
// the read contract answers it (observePod, nameList).
func stopRecord(ev *runEvidence, component, uid string) (*podEvidence, error) {
	p := ev.Pods[component]
	if p == nil || p.UID != uid {
		return nil, errRedrawnPod
	}
	return p, nil
}

// checkOnce is one pass of the one order: read the held object, check every arm against it and a
// name-scoped list sent after that read returned, persist the witness, and only then remove
// runnerd's own finalizer. NotFound completes only a pod whose witness is already persisted.
func (d *Driver) checkOnce(ctx context.Context, runID uuid.UUID, component, name string) (bool, error) {
	ns, err := d.runNamespace(ctx, runID)
	if err != nil {
		return false, err
	}
	pod, gerr := d.clientset.CoreV1().Pods(ns).Get(ctx, name, metav1.GetOptions{})
	if isNotFound(gerr) {
		ev, err := d.loadEvidence(runID)
		if err != nil {
			return false, err
		}
		if pe := ev.Pods[component]; pe != nil && pe.Witness != nil {
			_, err := d.mutate(runID, func(ev *runEvidence) (bool, error) {
				p, err := stopRecord(ev, component, pe.UID)
				if err != nil {
					return false, err
				}
				changed := !p.FinalizerOff
				p.FinalizerOff = true
				return changed, nil
			})
			return err == nil, err
		}
		return false, vanishedError{fmt.Errorf("%w: %s is not found, which is never evidence", errTerminationUnknown, name)}
	}
	if gerr != nil {
		return false, fmt.Errorf("k8s: read %s: %w", name, gerr)
	}
	ev, err := d.observePod(ctx, runID, component, pod)
	if err != nil {
		return false, err
	}
	pe, err := stopRecord(ev, component, string(pod.UID))
	if err != nil {
		return false, err
	}
	var post *nodeHolder
	if pe.NodeName != "" {
		ev, err = d.nameList(ctx, runID, component, func(_ *podEvidence, h *nodeHolder) bool { post = h; return false })
		if err != nil {
			return false, err
		}
		if pe, err = stopRecord(ev, component, string(pod.UID)); err != nil {
			return false, err
		}
	}
	v := ev.evaluate(pe, pod, post)
	if !v.ok() {
		err := fmt.Errorf("%w: %s: %s", errTerminationUnknown, name, v.why)
		if v.final {
			return false, unprovableError{err}
		}
		return false, err
	}
	w := newWitness(runID, pe, pod, v, post, ev.Record, d.now().UTC())
	unlock := d.runLock(runID)
	saved, err := d.mutateLocked(runID, func(ev *runEvidence) (bool, error) {
		p, err := stopRecord(ev, component, string(pod.UID))
		if err != nil {
			return false, err
		}
		p.Witness = w
		return true, nil
	})
	if err != nil {
		unlock()
		// A failed witness save stops the sequence: the patch never follows it.
		return false, err
	}
	if component == componentProxy && saved.Fence != nil && d.cfg.Unfence != nil {
		// The proxy's termination is now known, so its IP may go to another run's proxy. The lock is
		// held through the release (see ensureFence).
		d.cfg.Unfence(runID, saved.Fence.ProxyIP)
	}
	unlock()
	return d.removeFinalizer(ctx, runID, component, pod)
}

type jsonPatchOp struct {
	Op    string `json:"op"`
	Path  string `json:"path"`
	Value any    `json:"value,omitempty"`
}

// stopProofPatch removes only runnerd's own finalizer entry, after test ops check the recorded pod
// UID, the resourceVersion the witness read, and the entry at that index (r6 L2). It never sends a
// merge patch that empties finalizers, which would strip a third party's.
func stopProofPatch(pod *corev1.Pod) ([]byte, bool, error) {
	idx := slices.Index(pod.Finalizers, stopProofFinalizer)
	if idx < 0 {
		return nil, false, nil
	}
	at := fmt.Sprintf("/metadata/finalizers/%d", idx)
	b, err := json.Marshal([]jsonPatchOp{
		{Op: "test", Path: "/metadata/uid", Value: string(pod.UID)},
		{Op: "test", Path: "/metadata/resourceVersion", Value: pod.ResourceVersion},
		{Op: "test", Path: at, Value: stopProofFinalizer},
		{Op: "remove", Path: at},
	})
	return b, true, err
}

// removeFinalizer sends the guarded patch. A failed test op (422 Invalid) and a version conflict
// (409) are not refusals: the caller re-reads, re-checks the arm, refreshes the witness and retries
// (r7 L3). Any other refusal, such as an admission webhook's, is reported and retried each tick.
func (d *Driver) removeFinalizer(ctx context.Context, runID uuid.UUID, component string, pod *corev1.Pod) (bool, error) {
	patch, present, err := stopProofPatch(pod)
	if err != nil {
		return false, err
	}
	if present {
		_, err = d.clientset.CoreV1().Pods(pod.Namespace).Patch(ctx, pod.Name, k8stypes.JSONPatchType, patch, metav1.PatchOptions{})
		switch {
		case err == nil, isNotFound(err):
		case apierrors.IsConflict(err), apierrors.IsInvalid(err):
			return false, fmt.Errorf("%w: %v", errStaleWitnessPatch, err)
		default:
			return false, fmt.Errorf("k8s: the stop-proof finalizer patch on %s was refused (retried each tick): %w", pod.Name, err)
		}
	}
	_, err = d.mutate(runID, func(ev *runEvidence) (bool, error) {
		p, err := stopRecord(ev, component, string(pod.UID))
		if err != nil {
			return false, err
		}
		p.FinalizerOff = true
		return true, nil
	})
	return err == nil, err
}

// teardownRunner is label teardown in runner mode: each pod is brought to completion evidence in
// the one order before anything else goes, and the NetworkPolicies are dropped last, only once
// both pods are proven stopped and gone. Without evidence it returns an error and drops nothing:
// the run's hold stays, across restarts, until an arm holds.
func (d *Driver) teardownRunner(ctx context.Context, runID uuid.UUID, grace *int64) error {
	bound := teardownWaitFor(grace)
	proxyDone, perr := d.containPod(ctx, runID, componentProxy, proxyPodName(runID), grace, bound, true)
	agentDone, aerr := d.containPod(ctx, runID, componentAgent, agentPodName(runID), grace, bound, false)
	if !proxyDone || !agentDone {
		if _, err := d.mutate(runID, func(ev *runEvidence) (bool, error) {
			changed := !ev.Hold
			ev.Hold = true
			return changed, nil
		}); err != nil {
			return err
		}
		cause := errors.Join(perr, aerr)
		known := cause != nil
		if !known {
			cause = errTerminationUnknown
		}
		const held = "k8s: teardown of run %s held, NetworkPolicies kept: %w"
		err := d.pendingOr(runID, agentDone, cause, held)
		if errors.As(err, new(*runner.ContainmentPendingError)) {
			err = fmt.Errorf(held, runID, err) // still typed: the manager holds the run, not the session
		}
		if !known {
			return err // no cause to read, so not shown to be only still stopping
		}
		return stillStopping(ctx, err)
	}
	ns, err := d.runNamespace(ctx, runID)
	if err != nil {
		return err
	}
	listOpts := metav1.ListOptions{LabelSelector: labelRun + "=" + runID.String() + "," + runner.LabelRunnerID + "=" + d.cfg.RunnerID}
	if err := d.waitPodsGone(ctx, ns, listOpts, bound); err != nil {
		if cerr := d.stopConfirming(ctx, err, func() ([]corev1.Pod, error) {
			pods, lerr := d.clientset.CoreV1().Pods(ns).List(ctx, listOpts)
			if lerr != nil {
				return nil, lerr
			}
			return pods.Items, nil
		}); cerr != nil {
			return cerr
		}
		return fmt.Errorf("k8s: teardown: waiting for pods to go before dropping NetworkPolicies: %w", err)
	}
	if err := d.clientset.CoreV1().Secrets(ns).DeleteCollection(ctx, metav1.DeleteOptions{}, listOpts); err != nil && !isNotFound(err) {
		return fmt.Errorf("k8s: teardown: delete secrets: %w", err)
	}
	if err := d.clientset.NetworkingV1().NetworkPolicies(ns).DeleteCollection(ctx, metav1.DeleteOptions{}, listOpts); err != nil && !isNotFound(err) {
		return fmt.Errorf("k8s: teardown: delete network policies: %w", err)
	}
	d.runNamespaces.Delete(runID)
	return nil
}

// nodeRecordRun reads the run's evidence and then the namespace its pods run in. done is true when the record
// is the one already accepted, before the namespace is read.
func (d *Driver) nodeRecordRun(ctx context.Context, runID, recordID uuid.UUID) (ev *runEvidence, ns string, done bool, err error) {
	if ev, err = d.loadEvidence(runID); err != nil {
		return nil, "", false, err
	}
	if ev.Record != nil && ev.Record.ID == recordID {
		return ev, "", true, nil
	}
	ns, err = d.runNamespace(ctx, runID)
	return ev, ns, false, err
}

// AcceptNodeRecord checks a security operator's node record against the run's own record and an
// acceptance list sent now, and accepts it as an infrastructure fence for the run's pods (design K1,
// section 3.1 (b)).
func (d *Driver) AcceptNodeRecord(ctx context.Context, ref string, rec runner.NodeRecord) error {
	if !d.runnerMode() {
		return runner.ErrEndUnsupported
	}
	runID, err := runIDFromAgentPodName(ref)
	if err != nil {
		return fmt.Errorf("k8s: node record: %w", err)
	}
	ev, ns, done, err := d.nodeRecordRun(ctx, runID, rec.ID)
	if err != nil || done {
		return err
	}
	// Status reads, then each acceptance list after its read returned. Any holder these lists show
	// latches its reuse generation first, so the tuple comparison below sees it.
	pods := map[string]*corev1.Pod{}
	holders := map[string]*nodeHolder{}
	for _, comp := range []string{componentProxy, componentAgent} {
		pe := ev.Pods[comp]
		if pe == nil || pe.NodeName == "" || pe.UID == "" {
			continue
		}
		pod, gerr := d.clientset.CoreV1().Pods(ns).Get(ctx, pe.Name, metav1.GetOptions{})
		switch {
		case gerr == nil && string(pod.UID) == pe.UID:
			pods[comp] = pod
		case gerr != nil && !isNotFound(gerr):
			return fmt.Errorf("k8s: node record status read: %w", gerr)
		}
		comp := comp
		if ev, err = d.nameList(ctx, runID, comp, func(_ *podEvidence, h *nodeHolder) bool { holders[comp] = h; return false }); err != nil {
			return err
		}
	}
	if !sameTuple(*ev.tuple(runID), rec.Tuple) {
		return refuseRecord("the run's own record no longer matches the approved tuple; the approvals lapse")
	}
	need := 1
	if rec.FourEyes || ev.noCausalAssociation() || len(ev.Reuse) > 0 {
		need = 2
	}
	humans, err := distinctHumanApprovers(rec.Approvers)
	if err != nil {
		return err
	}
	if humans < need {
		return refuseRecord(fmt.Sprintf("this record needs %d distinct human approvers", need))
	}
	switch rec.Attestation {
	case runner.AttestNodePoweredOff:
		for comp, h := range holders {
			if !h.None {
				return refuseRecord(fmt.Sprintf("a Node still holds %s's node name %s on the acceptance list", comp, h.Node.Name))
			}
		}
	case runner.AttestNoPriorHolder:
		if !ev.noCausalAssociation() {
			return refuseRecord("no prior holder is for the no-association path only")
		}
		if len(ev.Reuse) > 0 {
			return refuseRecord("node name reused: only node powered off releases this run")
		}
		for comp, h := range holders {
			if why := ev.Pods[comp].holderBound(pods[comp], h); why != "" {
				return refuseRecord(why)
			}
		}
	default:
		return refuseRecord("unknown attestation")
	}
	// Compared again under the run's lock: an observer that latched a reuse since the comparison
	// above changed the tuple the approvers saw.
	_, err = d.mutate(runID, func(ev *runEvidence) (bool, error) {
		if !sameTuple(*ev.tuple(runID), rec.Tuple) {
			return false, refuseRecord("the run's own record no longer matches the approved tuple; the approvals lapse")
		}
		r := rec
		ev.Record = &r
		return true, nil
	})
	return err
}

// distinctHumanApprovers counts a node record's approvers as humans, or refuses an admin token or an
// approver with no principal. Approvers linked by a shared principal or a shared email are one human,
// and the link carries across approvers: A and B sharing an email, B and C sharing a principal, make
// A, B and C one human whatever their order.
func distinctHumanApprovers(approvers []runner.NodeRecordApprover) (int, error) {
	parent := map[string]string{}
	find := func(x string) string {
		for parent[x] != x {
			parent[x] = parent[parent[x]]
			x = parent[x]
		}
		return x
	}
	emailOwner := map[string]string{}
	for _, a := range approvers {
		if !a.Human {
			return 0, refuseRecord("an admin token cannot make a node record")
		}
		p, e := strings.ToLower(strings.TrimSpace(a.Principal)), strings.ToLower(strings.TrimSpace(a.Email))
		if p == "" {
			return 0, refuseRecord("an approver with no principal cannot make a node record")
		}
		if _, ok := parent[p]; !ok {
			parent[p] = p
		}
		if e == "" {
			continue
		}
		if owner, ok := emailOwner[e]; ok {
			parent[find(p)] = find(owner)
		} else {
			emailOwner[e] = p
		}
	}
	humans := 0
	for p := range parent {
		if find(p) == p {
			humans++
		}
	}
	return humans, nil
}

// holderBound is precondition (ii): on a run that is not (u2) and has no latched ID, the post-bind
// holder still holds the name with its recorded machineID and systemUUID, and the pod's status is
// bound to it: the terminal arm's three conditions or a status unstartedArm accepts, and a
// non-empty hostIP equal to the holder's current InternalIP.
func (pe *podEvidence) holderBound(pod *corev1.Pod, h *nodeHolder) string {
	a := pe.anchor()
	switch {
	case pe.Assoc == assocU2:
		return "another Node held the name before the binding: the record must be node powered off"
	case pe.hasLatch():
		return "a container ran twice under this pod: the record must be node powered off"
	case pod == nil:
		return "no status read of the recorded pod: no prior holder needs the holder's own status"
	case a == nil || h == nil || h.None:
		return "no Node holds the name: no prior holder never releases on an empty acceptance list"
	case h.Node.UID != a.UID || !sameMachine(h.Node, *a):
		return "the name's holder is not the post-bind holder with its recorded identity"
	case pod.Status.HostIP == "" || pod.Status.HostIP != h.Node.InternalIP:
		return "the pod's host IP is not the holder's current InternalIP"
	}
	if terminalThree(pod) {
		return ""
	}
	if arm, _ := unstartedArm(pod, pe.clean); arm != "" {
		if h.OutOfService {
			return "the holder carries the out-of-service taint"
		}
		return ""
	}
	return "the pod's status is not terminal"
}

// terminalThree is the terminal arm's three conditions without a tier: a terminal phase, every
// spec container terminated, and no DeletionByPodGC.
func terminalThree(pod *corev1.Pod) bool {
	if (pod.Status.Phase != corev1.PodFailed && pod.Status.Phase != corev1.PodSucceeded) || podGCMarked(pod) {
		return false
	}
	inits, mains := specContainerNames(pod)
	statuses := statusByName(pod)
	for _, name := range slices.Concat(inits, mains) {
		if cs, ok := statuses[name]; !ok || cs.State.Terminated == nil {
			return false
		}
	}
	return true
}

// sameTuple compares tuples by their wire form, so an absent list and an empty one are equal.
func sameTuple(a, b runner.NodeTuple) bool {
	x, err1 := json.Marshal(a)
	y, err2 := json.Marshal(b)
	return err1 == nil && err2 == nil && string(x) == string(y)
}

func refuseRecord(why string) error {
	return fmt.Errorf("%w: %s", runner.ErrNodeRecordRefused, why)
}
