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
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// labelProxyGeneration, on a replacement proxy pod, is the policy generation it was started for (ReplaceProxyHashedAt).
// A proxy pod without it, or with one that is not a positive number, is generation 0: none.
const labelProxyGeneration = "wardyn.proxy.generation"

var (
	_ runner.ProxyGenerationStopper = (*keepDriver)(nil)
	_ runner.ProxyReviverAt         = (*keepDriver)(nil)
	_ runner.LostProxyStopper       = (*keepDriver)(nil)
)

// proxyNotNewer reads the run's proxy pod for a call that acts for policy generation gen and answers it, nil when there is
// none. With gen > 0, a pod labelled newer than gen refuses the call with runner.ErrProxyGenerationNewer, and for a
// replace one labelled gen refuses it too. It writes nothing, so a refusal leaves the run as it was.
func (d *Driver) proxyNotNewer(ctx context.Context, ns string, runID uuid.UUID, gen int, replace bool) (*corev1.Pod, error) {
	pod, err := d.clientset.CoreV1().Pods(ns).Get(ctx, proxyPodName(runID), metav1.GetOptions{})
	if isNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("k8s: keep: read the proxy pod: %w", err)
	}
	have, perr := strconv.Atoi(pod.Labels[labelProxyGeneration])
	if perr != nil || have < 0 {
		have = 0
	}
	if gen > 0 && (have > gen || (replace && have == gen)) {
		return nil, fmt.Errorf("%w: it is for generation %d, this call is for %d", runner.ErrProxyGenerationNewer, have, gen)
	}
	return pod, nil
}

// emptyKeepEndpointsAt empties the run's EndpointSlice for a replace or an end acting for policy generation gen, so the
// agent reaches no proxy while its proxy pod changes. With gen > 0 the slice is read first, then the proxy pod
// (proxyNotNewer), and the slice is written as read (fencedSliceWrite). A newer revive points the slice at its proxy
// only after making that pod, so either the pod read refuses with runner.ErrProxyGenerationNewer, or the write, an
// update carrying the resourceVersion read or a create of a slice read as absent, fails; either way the newer
// revive's endpoint stays. With gen 0 it is writeKeepEndpoints with no address. A revive passes its agent claim
// (annotationAgentClaim), written in the same write at any gen; every other caller passes nil.
func (d *Driver) emptyKeepEndpointsAt(ctx context.Context, ns string, runID uuid.UUID, svc *corev1.Service, gen int, replace bool, claim *agentClaim) error {
	if gen <= 0 {
		if claim == nil {
			return d.writeKeepEndpoints(ctx, ns, runID, svc, "")
		}
		return d.fencedSliceWrite(ctx, ns, runID, svc, "", func() error { return nil }, claim)
	}
	return d.fencedSliceWrite(ctx, ns, runID, svc, "", func() error {
		_, err := d.proxyNotNewer(ctx, ns, runID, gen, replace)
		return err
	}, claim)
}

// fencedSliceWrite points the run's EndpointSlice at ip, or at nothing when ip is "", once judge, the generation
// check, passes after the slice is read. A slice read as there is updated as read, so the update carries the
// resourceVersion of that read and a write made since fails with a conflict. A slice read as absent is created, never
// updated, so a slice another call made since fails the create with AlreadyExists; the read and judge then run once
// more, and a second AlreadyExists is an error. With claim, a revive's, the write also sets the slice's agent claim
// to it, even when the endpoints are already as wanted, and is refused when the claim the slice carries refuses that
// revive (refusesRevive).
func (d *Driver) fencedSliceWrite(ctx context.Context, ns string, runID uuid.UUID, svc *corev1.Service, ip string, judge func() error, claim *agentClaim) error {
	eps := d.clientset.DiscoveryV1().EndpointSlices(ns)
	for try := 0; ; try++ {
		slice, err := eps.Get(ctx, keepServiceName(runID), metav1.GetOptions{})
		if err != nil && !isNotFound(err) {
			return fmt.Errorf("k8s: keep: read the run's EndpointSlice: %w", err)
		}
		if jerr := judge(); jerr != nil {
			return jerr
		}
		if err != nil { // no slice when read: make it, and only make it
			made := newKeepSlice(ns, runID, svc, ip)
			if claim != nil {
				made.Annotations = map[string]string{annotationAgentClaim: claim.raw}
			}
			wrote, cerr := eps.Create(ctx, made, metav1.CreateOptions{})
			if apierrors.IsAlreadyExists(cerr) && try == 0 {
				continue
			}
			if cerr != nil {
				return fmt.Errorf("k8s: keep: create the run's EndpointSlice: %w", cerr)
			}
			if claim != nil {
				claim.slice = wrote.UID
			}
			return nil
		}
		if claim != nil {
			if rerr := sliceClaim(slice).refusesRevive(claim.gen); rerr != nil {
				return rerr
			}
		}
		want := newKeepSlice(ns, runID, svc, ip).Endpoints
		if ip != "" && addressFamily(ip) != slice.AddressType {
			return fmt.Errorf("k8s: keep: the proxy's address %s is not of the %s family of the run's EndpointSlice", ip, slice.AddressType)
		}
		if claim == nil && len(want) == 0 && len(slice.Endpoints) == 0 {
			return nil
		}
		slice.Endpoints = want
		if claim != nil {
			if slice.Annotations == nil {
				slice.Annotations = map[string]string{}
			}
			slice.Annotations[annotationAgentClaim] = claim.raw
		}
		wrote, err := eps.Update(ctx, slice, metav1.UpdateOptions{})
		if err != nil {
			return fmt.Errorf("k8s: keep: update the run's EndpointSlice: %w", err)
		}
		if claim != nil {
			claim.slice = wrote.UID
		}
		return nil
	}
}

// pointKeepEndpointsAt points the run's EndpointSlice at ip, the address of made, the pod a replace acting for policy
// generation gen made, so the agent reaches it; claim is the agent claim the replace wrote when it emptied the slice
// (emptyKeepEndpointsAt). At every gen the slice is read first, then the proxy pod, and the slice is updated as read,
// under that read's resourceVersion. It is written only while it is the slice the claim went to (same UID: not gone,
// not made again), it still carries that claim (no stop, and no other revive, claimed the agent since), and the proxy
// pod is made (same UID) and not newer than gen (proxyNotNewer). Anything else fails the replace with nothing
// written: the agent is left to the stop that claimed it, or to the call that wrote since. A write made after the read
// fails the update with a conflict.
func (d *Driver) pointKeepEndpointsAt(ctx context.Context, ns string, runID uuid.UUID, svc *corev1.Service, gen int, ip string, claim agentClaim, made *corev1.Pod) error {
	eps := d.clientset.DiscoveryV1().EndpointSlices(ns)
	slice, err := eps.Get(ctx, keepServiceName(runID), metav1.GetOptions{})
	if isNotFound(err) {
		return errors.New("k8s: keep: the run's EndpointSlice is gone since this replace emptied it")
	}
	if err != nil {
		return fmt.Errorf("k8s: keep: read the run's EndpointSlice: %w", err)
	}
	if slice.UID != claim.slice {
		return errors.New("k8s: keep: the run's EndpointSlice was made again since this replace emptied it")
	}
	if now := sliceClaim(slice); now.raw != claim.raw {
		why := fmt.Errorf("k8s: keep: the run's agent was claimed since this replace emptied its endpoint (%q, then %q)", claim.raw, now.raw)
		return errors.Join(why, now.refusesRevive(gen))
	}
	pod, err := d.proxyNotNewer(ctx, ns, runID, gen, false)
	if err != nil {
		return err
	}
	if pod == nil || made == nil || pod.UID != made.UID {
		return errors.New("k8s: keep: the proxy pod this replace made is gone")
	}
	if addressFamily(ip) != slice.AddressType {
		return fmt.Errorf("k8s: keep: the proxy's address %s is not of the %s family of the run's EndpointSlice", ip, slice.AddressType)
	}
	want := newKeepSlice(ns, runID, svc, ip)
	slice = slice.DeepCopy()
	slice.Labels, slice.Ports, slice.Endpoints = want.Labels, want.Ports, want.Endpoints
	if _, err := eps.Update(ctx, slice, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("k8s: keep: update the run's EndpointSlice: %w", err)
	}
	return nil
}

// deleteUnmountedCfgSecret deletes name, the replacement config Secret a replace wrote, when the replace fails before
// its proxy pod is made: no pod mounts it and no later call would name it. It runs on a context of its own, so a
// replace its caller cut short still deletes it. A failed delete is logged; the Secret carries the run's label, and
// the run's teardown deletes it.
func (d *Driver) deleteUnmountedCfgSecret(ctx context.Context, ns, name string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if err := d.clientset.CoreV1().Secrets(ns).Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !isNotFound(err) {
		slog.Warn("wardynd: k8s substrate: could not delete a failed replace's config Secret; the run's teardown deletes it",
			slog.String("namespace", ns), slog.String("secret", name), slog.String("error", err.Error()))
	}
}

// removeProxyPod deletes pod, a proxy pod of runID as read, under its UID, waits until it is gone, and then deletes the
// replacement config Secret it mounted (replacementCfgSecret). A pod made under its name since is not it: the UID
// precondition refuses that delete with a conflict, and the wait ends on the other UID. nil is no pod, and nothing is
// removed.
//
// The Secret is deleted by its name, never found by a read: the chart's Role grants no get, list or watch on Secrets.
// Each replace writes a Secret of its own, under a name no other takes, and only the proxy pod that replace makes mounts
// it, so once pod is gone no proxy needs it, and a newer revive's Secret, written before its pod exists, is never named.
// A failed delete is logged, not returned: a second try would not find pod to name it. A replace that fails before its
// new pod is made deletes the Secret it wrote (deleteUnmountedCfgSecret); one that delete missed carries the run's
// label, and the run's teardown deletes it.
//
// orphanAgent deletes pod with a 1 s grace and orphan propagation, as the runner-mode stop does: the garbage collector
// then removes pod from the owners of the run's agent instead of deleting the agent. Only StopLostProxyAt passes true.
func (d *Driver) removeProxyPod(ctx context.Context, ns string, runID uuid.UUID, pod *corev1.Pod, orphanAgent bool) error {
	if pod == nil {
		return nil
	}
	uid := pod.UID
	opts := metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}}
	if orphanAgent {
		one, orphan := int64(1), metav1.DeletePropagationOrphan
		opts.GracePeriodSeconds, opts.PropagationPolicy = &one, &orphan
	}
	err := d.clientset.CoreV1().Pods(ns).Delete(ctx, pod.Name, opts)
	if err != nil && !isNotFound(err) && !apierrors.IsConflict(err) { // a conflict: that pod is already gone
		return fmt.Errorf("delete: %w", err)
	}
	if err := d.waitPodGone(ctx, ns, pod, 2*time.Minute); err != nil {
		return fmt.Errorf("wait for it to go: %w", err)
	}
	if name := replacementCfgSecret(runID, pod); name != "" {
		if err := d.clientset.CoreV1().Secrets(ns).Delete(ctx, name, metav1.DeleteOptions{}); err != nil && !isNotFound(err) {
			slog.Warn("wardynd: k8s substrate: could not delete a removed proxy pod's config Secret; the run's teardown deletes it",
				slog.String("namespace", ns), slog.String("secret", name), slog.String("error", err.Error()))
		}
	}
	return nil
}

// replacementCfgSecret is the replacement proxy config Secret pod mounts, "" for none: a nil pod, or one whose config
// volume names any Secret but one of runID's replacements, as the run's own Secret that a created proxy mounts.
func replacementCfgSecret(runID uuid.UUID, pod *corev1.Pod) string {
	if pod == nil {
		return ""
	}
	for _, v := range pod.Spec.Volumes {
		if v.Name == proxyConfigSecretVolumeName && v.Secret != nil && strings.HasPrefix(v.Secret.SecretName, secretName(runID)+"-r") {
			return v.Secret.SecretName
		}
	}
	return ""
}

// markReplacement sets a replacement proxy pod apart from the one a create makes: the generation label (none for gen 0),
// and the first-renew gate, last in the proxy container's env with any earlier setting of it dropped, so no operator knob
// copied in ahead of it can turn it off. A gated proxy serves only after a token renewal under its own token has landed,
// so one started late by a superseded revive, whose token the newer revive retired, never serves.
func markReplacement(pod *corev1.Pod, gen int) {
	if gen > 0 {
		pod.Labels[labelProxyGeneration] = strconv.Itoa(gen)
	}
	c := &pod.Spec.Containers[0]
	c.Env = slices.DeleteFunc(c.Env, func(e corev1.EnvVar) bool { return e.Name == proxy.FirstRenewGateEnv })
	c.Env = append(c.Env, corev1.EnvVar{Name: proxy.FirstRenewGateEnv, Value: "1"})
}

// createReplacementPod creates pod, the run's new proxy pod, and answers it as created. A proxy pod that took the name
// after the replace read it is, for a replace acting for gen > 0, read again, once, under the same generation rule, and
// removed with its config Secret before the create is tried again: only a pod provably older than gen is removed. A
// replace with no generation (gen 0) cannot tell an older pod from another replace's, which may already have published
// it, so it fails and leaves that pod as it is.
func (d *Driver) createReplacementPod(ctx context.Context, ns string, runID uuid.UUID, pod *corev1.Pod, gen int) (*corev1.Pod, error) {
	made, err := d.createPod(ctx, runID, componentProxy, pod)
	if !apierrors.IsAlreadyExists(err) {
		return made, err
	}
	if gen <= 0 {
		return nil, fmt.Errorf("k8s: keep: another proxy pod took the name after this replace removed the old one, so it is left: %w", err)
	}
	taken, err := d.proxyNotNewer(ctx, ns, runID, gen, true)
	if err != nil {
		return nil, err
	}
	if err := d.removeProxyPod(ctx, ns, runID, taken, false); err != nil {
		return nil, err
	}
	return d.createPod(ctx, runID, componentProxy, pod)
}

// StopProxyAt is StopProxy acting for policy generation gen (runner.ProxyGenerationStopper): a proxy pod started for a
// newer generation refuses it with runner.ErrProxyGenerationNewer. gen 0 is StopProxy.
func (k *keepDriver) StopProxyAt(ctx context.Context, ref string, gen int) error {
	if gen > 0 {
		runID, ns, err := k.refRun(ctx, ref)
		if err != nil {
			return err
		}
		if _, err := k.proxyNotNewer(ctx, ns, runID, gen, false); err != nil {
			return err
		}
	}
	return k.StopProxy(ctx, ref)
}
