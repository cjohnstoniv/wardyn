// Copyright 2026 The Wardyn Authors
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
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// How a governed run ends, is waited on and is read. Every part keys on the run id and the cluster's own labels, so
// it holds across a wardynd restart: the run's NetworkPolicy in its governed namespace exists from create until the
// last step of teardown, so it marks a governed run in the cluster itself.

// adoptedPodSelector selects the pods of one governed run.
func adoptedPodSelector(runID uuid.UUID) string {
	return labelRun + "=" + runID.String() + "," + labelComponent + "=" + componentAdopted
}

// hasAdoptionGate reports whether the pod still carries Wardyn's scheduling gate, which means Wardyn has not
// released it.
func hasAdoptionGate(pod *corev1.Pod) bool {
	return slices.ContainsFunc(pod.Spec.SchedulingGates, func(g corev1.PodSchedulingGate) bool { return g.Name == adoptionGate })
}

// releasedAdoptedPod picks the run's released pod: no gate and not being deleted. The lowest name answers when
// there are several, so the pick does not depend on list order.
func releasedAdoptedPod(pods []corev1.Pod) (*corev1.Pod, bool) {
	var best *corev1.Pod
	for i := range pods {
		p := &pods[i]
		if hasAdoptionGate(p) || p.DeletionTimestamp != nil {
			continue
		}
		if best == nil || strings.Compare(p.Name, best.Name) < 0 {
			best = p
		}
	}
	return best, best != nil
}

// adoptedNamespace is the governed namespace that holds runID's NetworkPolicy. A governed namespace that cannot be
// read does not hide a run found in another one; when none holds the policy, the first read error is returned, and
// with no error the run is not a governed one.
func (d *Driver) adoptedNamespace(ctx context.Context, runID uuid.UUID) (string, bool, error) {
	var first error
	for _, ns := range d.cfg.AdoptionNamespaces {
		_, err := d.clientset.NetworkingV1().NetworkPolicies(ns).Get(ctx, adoptedNetPolName(runID), metav1.GetOptions{})
		switch {
		case err == nil:
			return ns, true, nil
		case isNotFound(err):
		case first == nil:
			first = fmt.Errorf("read governed namespace %q: %w", ns, err)
		}
	}
	return "", false, first
}

// adoptedNamespaceOrSkip is adoptedNamespace for a caller that serves every run, not only governed ones: a governed
// namespace that cannot be read must not fail a run that has nothing in it. The failure is logged and the run read
// as not governed. A governed run whose namespace could not be read then answers as a lost pod does, and its
// NetworkPolicy stays for the orphan sweep.
func (d *Driver) adoptedNamespaceOrSkip(ctx context.Context, runID uuid.UUID, op string) (string, bool) {
	if len(d.cfg.AdoptionNamespaces) == 0 {
		return "", false
	}
	ns, ok, err := d.adoptedNamespace(ctx, runID)
	if err != nil {
		slog.Warn("wardynd: k8s substrate: could not tell whether the run holds a governed pod, so it is read as not holding one: "+err.Error(),
			slog.String("run_id", runID.String()), slog.String("operation", op))
		return "", false
	}
	return ns, ok
}

// adoptedPodMayHaveRun reports whether the pod has a node or no longer carries Wardyn's gate. A pod that Wardyn still
// holds, with no node, never ran (a controller makes a deleted pod again, gated) and the namespace default-deny covers
// it, so teardown does not wait on it. A pod that only another controller's gate holds was released, so it is waited on.
func adoptedPodMayHaveRun(p *corev1.Pod) bool {
	return p.Spec.NodeName != "" || !hasAdoptionGate(p)
}

// teardownAdoptedPods ends runID's governed pods in the governed namespaces: own (where the run is known to be)
// first, then the rest in order. In each: the pods go and are waited on until none is left, then the run's
// ConfigMaps, then its NetworkPolicy. The NetworkPolicy is never deleted while a pod of the run may still exist in
// that namespace: an unselected pod is default-allow, so it would hand a terminating pod open egress. A namespace
// that fails stops there (its NetworkPolicy stays) but does not stop the others, so one governed namespace that
// refuses a call never leaves the run's own objects up. The errors come back apart: ownErr is from the run's own
// namespace (every namespace's, when own is not a governed one), otherErr from the rest. A NetworkPolicy that is
// already gone is success.
func (d *Driver) teardownAdoptedPods(ctx context.Context, runID uuid.UUID, own string, gracePeriodSeconds *int64) (ownErr, otherErr error) {
	// The bound comes from the grace asked for, before runnerGrace lifts a zero: never a force delete, or the
	// wait below would prove nothing.
	waitBound := teardownWaitFor(gracePeriodSeconds)
	grace := runnerGrace(gracePeriodSeconds)
	ownKnown := slices.Contains(d.cfg.AdoptionNamespaces, own)
	order := make([]string, 0, len(d.cfg.AdoptionNamespaces))
	if ownKnown {
		order = append(order, own)
	}
	for _, ns := range d.cfg.AdoptionNamespaces {
		if ns != own {
			order = append(order, ns)
		}
	}
	var ownErrs, otherErrs []error
	for _, ns := range order {
		if err := d.teardownAdoptedPodsIn(ctx, ns, runID, waitBound, grace); err != nil {
			if ns == own || !ownKnown {
				ownErrs = append(ownErrs, err)
			} else {
				otherErrs = append(otherErrs, err)
			}
			if ctx.Err() != nil {
				break
			}
		}
	}
	return joinTeardownErrors(ownErrs...), joinTeardownErrors(otherErrs...)
}

// joinTeardownErrors joins the non-nil errors, nil when there are none. A namespace still stopping
// (runner.ErrTeardownConfirming) is not a failure, but joined beside one that failed it must not make the whole
// answer read as "stopping": the stopping error keeps its text and loses its sentinel then.
func joinTeardownErrors(errs ...error) error {
	errs = slices.DeleteFunc(slices.Clone(errs), func(e error) bool { return e == nil })
	if slices.ContainsFunc(errs, func(e error) bool { return !errors.Is(e, runner.ErrTeardownConfirming) }) {
		for i, e := range errs {
			if errors.Is(e, runner.ErrTeardownConfirming) {
				errs[i] = errors.New(e.Error())
			}
		}
	}
	return errors.Join(errs...)
}

// teardownAdoptedPodsIn is teardownAdoptedPods for one governed namespace; the first error ends it there.
func (d *Driver) teardownAdoptedPodsIn(ctx context.Context, ns string, runID uuid.UUID, waitBound time.Duration, grace *int64) error {
	podOpts := metav1.ListOptions{LabelSelector: adoptedPodSelector(runID)}
	if err := d.clientset.CoreV1().Pods(ns).DeleteCollection(ctx, metav1.DeleteOptions{GracePeriodSeconds: grace}, podOpts); err != nil && !isNotFound(err) {
		return fmt.Errorf("k8s: teardown: delete governed pods in %q: %w", ns, err)
	}
	if err := d.waitPodsGoneWhere(ctx, ns, podOpts, waitBound, adoptedPodMayHaveRun); err != nil {
		if cerr := d.stopConfirming(ctx, err, func() ([]corev1.Pod, error) {
			pods, lerr := d.clientset.CoreV1().Pods(ns).List(ctx, podOpts)
			if lerr != nil {
				return nil, lerr
			}
			return slices.DeleteFunc(pods.Items, func(p corev1.Pod) bool { return !adoptedPodMayHaveRun(&p) }), nil
		}); cerr != nil {
			return cerr
		}
		return fmt.Errorf("k8s: teardown: waiting for governed pods in %q to terminate before dropping their NetworkPolicy: %w", ns, err)
	}
	cmOpts := metav1.ListOptions{LabelSelector: labelRun + "=" + runID.String()}
	if err := d.clientset.CoreV1().ConfigMaps(ns).DeleteCollection(ctx, metav1.DeleteOptions{}, cmOpts); err != nil && !isNotFound(err) {
		return fmt.Errorf("k8s: teardown: delete the run's ConfigMaps in %q: %w", ns, err)
	}
	if err := d.clientset.NetworkingV1().NetworkPolicies(ns).Delete(ctx, adoptedNetPolName(runID), metav1.DeleteOptions{}); err != nil && !isNotFound(err) {
		return fmt.Errorf("k8s: teardown: delete the run's NetworkPolicy in %q: %w", ns, err)
	}
	return nil
}

// waitAdopted waits for the released governed pod of runID in ns to end and answers its exit code: 0 for a pod that
// succeeded, the first non-zero container exit code (else 1) for one that failed. It sleeps on the pod bell as Wait
// does. A run with no released pod (none, or only gated ones) answers notFoundExitCode, so a run ended from outside
// fails as a lost agent pod does: Wait is only called after release, and a gated pod that a controller made in
// place of the released one must not leave the run running with its proxy and credentials live.
func (d *Driver) waitAdopted(ctx context.Context, ns string, runID uuid.UUID) (int, error) {
	opts := metav1.ListOptions{LabelSelector: adoptedPodSelector(runID)}
	b := d.podWatch.bell(ns, func(p *corev1.Pod) bool {
		return p.Labels[labelRun] == runID.String() && p.Labels[labelComponent] == componentAdopted
	})
	defer b.stop()
	errs := 0
	for {
		pods, err := d.clientset.CoreV1().Pods(ns).List(ctx, opts)
		if err != nil {
			if errs++; errs >= execWaitMaxProbeErrors {
				return 0, fmt.Errorf("k8s: exec wait: list governed pods (%d consecutive errors): %w", errs, err)
			}
			t := time.NewTimer(execWaitPollInterval)
			select {
			case <-ctx.Done():
				t.Stop()
				return 0, fmt.Errorf("k8s: exec wait: %w", ctx.Err())
			case <-t.C:
			}
			continue
		}
		errs = 0
		pod, ok := releasedAdoptedPod(pods.Items)
		if !ok {
			return notFoundExitCode, nil
		}
		switch pod.Status.Phase {
		case corev1.PodSucceeded:
			return 0, nil
		case corev1.PodFailed:
			return adoptedFailureExitCode(pod), nil
		}
		if err := b.sleep(ctx, execWaitPollInterval, podWatchLongResync); err != nil {
			return 0, fmt.Errorf("k8s: exec wait: %w", err)
		}
	}
}

// adoptedFailureExitCode is the first non-zero exit code among the failed pod's containers, else 1.
func adoptedFailureExitCode(pod *corev1.Pod) int {
	for _, cs := range pod.Status.ContainerStatuses {
		if t := cs.State.Terminated; t != nil && t.ExitCode != 0 {
			return int(t.ExitCode)
		}
	}
	return 1
}

// adoptedStatus is Status's answer for a run with no agent pod that holds a governed pod in ns: the released pod's,
// else a gated one's, with the gate state the strand logic reads. With neither, the run is stopped.
func (d *Driver) adoptedStatus(ctx context.Context, ns string, runID uuid.UUID) (runner.Status, error) {
	list, err := d.clientset.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: adoptedPodSelector(runID)})
	if err != nil {
		return runner.Status{}, fmt.Errorf("k8s: status: list governed pods: %w", err)
	}
	pod, ok := releasedAdoptedPod(list.Items)
	if !ok {
		for i := range list.Items {
			p := &list.Items[i]
			if hasAdoptionGate(p) && (pod == nil || strings.Compare(p.Name, pod.Name) < 0) {
				pod, ok = p, true
			}
		}
	}
	if !ok {
		return runner.Status{State: types.RunStopped, Message: "adopted pod not found"}, nil
	}
	st := statusFromPod(pod)
	st.GateState = "released"
	if hasAdoptionGate(pod) {
		st.GateState = "held"
	}
	return st, nil
}
