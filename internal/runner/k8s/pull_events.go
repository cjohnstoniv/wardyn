// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"log/slog"
	"slices"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
)

// pullEventsEvery bounds how often one starting pod's Events are read. The pod
// poll runs every 200ms; a pull lasts minutes, and a once-a-second answer is
// all a progress step needs.
const pullEventsEvery = time.Second

// pullWatch is one wait's Events-reading state. The kubelet reports a pull as
// `ContainerCreating`, or `PodInitializing` in a pod with init containers, the
// words it uses for everything else before a container starts; only the pod's
// Events say "Pulling" (#807).
type pullWatch struct {
	next time.Time // no Events read before this
	last string    // the last read's answer, held between reads
	off  bool      // a read failed: the rest of this wait uses the pod's own reason
}

// pullingDetail returns "image: Pulling: <ref>" — the Docker driver's exact
// words — while the kubelet is pulling container's image, and "" otherwise.
//
// FAIL CLOSED, both ways a claim could go wrong. It is only ever a label: any
// error reading Events (a 403 from an operator-written Role that predates the
// `events: list` grant, a slow apiserver) turns the read off for the rest of the
// wait and the pod's own reason stands; it never fails the create. And it never
// claims a pull it has not seen: see pullingFromEvents.
func (d *Driver) pullingDetail(ctx context.Context, pod *corev1.Pod, container string, w *pullWatch) string {
	if w.off || !containerCreating(pod, container) {
		w.last = ""
		return ""
	}
	now := time.Now()
	if now.Before(w.next) {
		return w.last
	}
	w.next = now.Add(pullEventsEvery)
	// The selector narrows the read server-side; pullingFromEvents re-checks every
	// field anyway, because a fake or a proxying apiserver may ignore it.
	sel := fields.Set{
		"involvedObject.kind": "Pod",
		"involvedObject.name": pod.Name,
		"involvedObject.uid":  string(pod.UID),
	}.AsSelector().String()
	evs, err := d.clientset.CoreV1().Events(pod.Namespace).List(ctx, metav1.ListOptions{FieldSelector: sel})
	if err != nil {
		w.off, w.last = true, ""
		slog.Debug("wardynd: k8s substrate: cannot read pod events; image pulls report as ContainerCreating",
			slog.String("pod", pod.Name), slog.Any("err", err))
		return ""
	}
	w.last = pullingFromEvents(pod, container, evs.Items)
	return w.last
}

// containerCreating reports whether container is Waiting in ContainerCreating,
// or in PodInitializing, as a pod with init containers shows it until it starts:
// the two states a pull for it happens in, its own or an init container's of the
// same image (pullingFromEvents). Every other reason (ImagePullBackOff,
// ErrImagePull, …) is already more specific than "Pulling" and must win.
func containerCreating(pod *corev1.Pod, container string) bool {
	for _, cs := range pod.Status.ContainerStatuses {
		if cs.Name == container {
			w := cs.State.Waiting
			return w != nil && (w.Reason == "ContainerCreating" || w.Reason == "PodInitializing")
		}
	}
	return false
}

// pullingFromEvents decides "pulling" from a pod's Events, and says so only when
// the kubelet's latest Event for THIS pod's container, or for an init container
// of the same image, is Pulling, and no other such container has reported
// anything else since. Any later kubelet event on one (Pulled, Failed, BackOff,
// Created, Started…) means the pull is over, so the answer is "".
//
// Events are written by anything holding `events: create` in the namespace, so
// nothing an Event says reaches the reader: the image ref comes from the pod's
// own spec, and the Event only chooses between two strings Wardyn wrote. An
// Event for a same-named earlier pod (a different UID) is not this pod's.
//
// The list order is not trusted. Each container's latest Event is the one with
// the newest occurrence time (lastTimestamp, else eventTime, else
// firstTimestamp), so an init container's earlier Pulled or Started cannot mask
// the agent container's later Pulling. A Pulling counts only when it is strictly
// newer than the latest non-Pulling Event of every other tracked container.
// When two Events carry the same time (timestamps are whole seconds), the
// non-Pulling one wins: the answer drops to "" rather than claim a pull that may
// already be over. An Event with no time at all is ordered by its place in the
// list, after one with a time.
func pullingFromEvents(pod *corev1.Pod, container string, evs []corev1.Event) string {
	image := ""
	for _, c := range pod.Spec.Containers {
		if c.Name == container {
			image = c.Image
		}
	}
	if image == "" || pod.UID == "" {
		return ""
	}
	// An init container of the same image runs first, so the image is pulled for
	// it: on a browser lockdown run the image check (chromiumPolicyCheck) pulls the
	// agent's image while the agent container is still PodInitializing.
	fieldPaths := []string{"spec.containers{" + container + "}"}
	for _, c := range pod.Spec.InitContainers {
		if c.Image == image {
			fieldPaths = append(fieldPaths, "spec.initContainers{"+c.Name+"}")
		}
	}
	// latest is each tracked container's newest kubelet Event.
	latest := map[string]pullEvent{}
	for i, e := range evs {
		o := e.InvolvedObject
		if o.Kind != "Pod" || o.Name != pod.Name || o.UID != pod.UID || !slices.Contains(fieldPaths, o.FieldPath) {
			continue
		}
		if e.Source.Component != "kubelet" && e.ReportingController != "kubelet" {
			continue
		}
		pe := pullEvent{at: eventTime(e), idx: i, pulling: e.Reason == "Pulling"}
		if cur, ok := latest[o.FieldPath]; !ok || pe.supersedes(cur) {
			latest[o.FieldPath] = pe
		}
	}
	pulling := false
	for _, p := range latest {
		if !p.pulling {
			continue
		}
		pulling = true
		for _, other := range latest {
			if !other.pulling && !p.supersedes(other) {
				return ""
			}
		}
	}
	if !pulling {
		return ""
	}
	return "image: Pulling: " + image
}

// pullEvent is what pullingFromEvents keeps of one kubelet Event.
type pullEvent struct {
	at      time.Time
	idx     int // place in the list; orders only Events that carry no time
	pulling bool
}

// supersedes reports whether e is strictly newer than o. Equal times go to the
// non-Pulling Event, never to Pulling; two Events with no time at all go by list
// position.
func (e pullEvent) supersedes(o pullEvent) bool {
	switch {
	case e.at.IsZero() && o.at.IsZero():
		return e.idx > o.idx
	case e.at.Equal(o.at):
		return !e.pulling && o.pulling
	default:
		return e.at.After(o.at)
	}
}

// eventTime is when an Event occurred: lastTimestamp (the core/v1 writers, which
// bump it on every repeat), else eventTime (events.k8s.io writers), else
// firstTimestamp. Zero if the Event has none.
func eventTime(e corev1.Event) time.Time {
	switch {
	case !e.LastTimestamp.IsZero():
		return e.LastTimestamp.Time
	case !e.EventTime.IsZero():
		return e.EventTime.Time
	default:
		return e.FirstTimestamp.Time
	}
}
