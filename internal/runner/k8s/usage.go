// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runusage"
)

var _ runner.UsageSampler = (*Driver)(nil)

// podKey names a pod by namespace and name.
type podKey struct{ ns, name string }

// SampleUsage is runner.UsageSampler. Membership is this driver's own pod list: the pods labelled with each asked run
// in the configured namespaces, the boot canary and an image check excluded. Readings are one PodMetrics list per
// namespace (the Role already allows it), matched on namespace and name, one part per container. The metrics API
// serves a CPU rate averaged over its window, so a part carries cores, window and timestamp and the organisation
// integrates. A member pod with no fresh sample, no running container in its status, or a running container its
// sample lacks, makes its run's reading incomplete (runUsage). With no metrics-server, or a Role that may not list
// it, the signal is unavailable.
func (d *Driver) SampleUsage(ctx context.Context, refs []string) (map[string]runner.SandboxUsage, error) {
	runOf := map[string]uuid.UUID{}
	asked := map[uuid.UUID]bool{}
	for _, ref := range refs {
		if id, err := runIDFromAgentPodName(ref); err == nil {
			runOf[ref] = id
			asked[id] = true
		}
	}
	if len(asked) == 0 {
		return nil, nil
	}
	members := map[uuid.UUID][]podKey{}
	running := map[podKey][]string{} // the instance keys of each member's running containers, ephemeral and init ones included
	for _, ns := range d.cfg.Namespaces {
		pods, err := d.clientset.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{LabelSelector: labelManaged + "=true," + labelRun})
		if err != nil {
			return nil, fmt.Errorf("k8s: list pods for usage: %w", d.inNamespace(ns, err))
		}
		for _, p := range pods.Items {
			id, perr := uuid.Parse(p.Labels[labelRun])
			if c := p.Labels[labelComponent]; perr != nil || !asked[id] || c == componentCanary || c == componentImageCheck {
				continue
			}
			members[id] = append(members[id], podKey{ns, p.Name})
			running[podKey{ns, p.Name}] = runningInstances(ns, p)
		}
	}
	fresh := map[podKey][]runner.UsagePart{}
	now := time.Now()
	for _, ns := range d.cfg.Namespaces {
		raw, err := d.readPodMetrics(ctx, ns, labelManaged+"=true")
		if err != nil {
			if apierrors.IsForbidden(err) || apierrors.IsNotFound(err) || apierrors.IsServiceUnavailable(err) {
				return nil, fmt.Errorf("%w: %v", runner.ErrActivityUnavailable, err)
			}
			return nil, fmt.Errorf("k8s: read pod metrics: %w", d.inNamespace(ns, err))
		}
		var list podMetricsList
		if err := json.Unmarshal(raw, &list); err != nil {
			return nil, fmt.Errorf("k8s: decode pod metrics: %w", err)
		}
		for _, item := range list.Items {
			if item.Metadata.Namespace != ns || now.Sub(item.Timestamp) > metricsMaxAge {
				continue
			}
			if parts, ok := metricParts(ns, item.Metadata.Name, item.Window, item.Timestamp, item.Containers); ok {
				fresh[podKey{ns, item.Metadata.Name}] = parts
			}
		}
	}
	out := make(map[string]runner.SandboxUsage, len(runOf))
	for ref, id := range runOf {
		if u := runUsage(members[id], fresh, running); len(u.Parts) > 0 {
			slices.SortFunc(u.Parts, func(a, b runner.UsagePart) int { return strings.Compare(a.Instance, b.Instance) })
			out[ref] = u
		}
	}
	return out, nil
}

// runUsage is one run's reading from its member pods' fresh samples. Only containers the pod's status shows running
// count: PodMetrics can still list one that just ended. A pod with no sample, or no running container to vouch for
// one, and a running container the sample lacks, make the reading incomplete.
func runUsage(members []podKey, fresh map[podKey][]runner.UsagePart, running map[podKey][]string) runner.SandboxUsage {
	u := runner.SandboxUsage{Complete: true}
	for _, m := range members {
		parts, ok := fresh[m]
		if !ok || len(running[m]) == 0 {
			u.Complete = false
			continue
		}
		up := make(map[string]bool, len(running[m]))
		for _, inst := range running[m] {
			up[inst] = true
		}
		have := make(map[string]bool, len(parts))
		for _, part := range parts {
			if up[part.Instance] {
				u.Parts = append(u.Parts, part)
				have[part.Instance] = true
			}
		}
		for inst := range up {
			if !have[inst] {
				u.Complete = false
			}
		}
	}
	return u
}

// usageInstance is a container's usage instance key: its namespace, pod and name, and where those pass
// runusage.MaxInstanceKey, as much of them as fits and a hash of the whole.
func usageInstance(ns, pod, container string) string {
	key := ns + "/" + pod + "/" + container
	if len(key) <= runusage.MaxInstanceKey {
		return key
	}
	sum := sha256.Sum256([]byte(key))
	tail := ":" + hex.EncodeToString(sum[:8])
	return key[:runusage.MaxInstanceKey-len(tail)] + tail
}

// runningInstances is the usage instance key of each container the pod's status shows running: its containers, the
// init containers that keep running as sidecars, and ephemeral containers.
func runningInstances(ns string, p corev1.Pod) []string {
	var out []string
	for _, group := range [][]corev1.ContainerStatus{p.Status.ContainerStatuses, p.Status.InitContainerStatuses, p.Status.EphemeralContainerStatuses} {
		for _, cs := range group {
			if cs.State.Running != nil {
				out = append(out, usageInstance(ns, p.Name, cs.Name))
			}
		}
	}
	return out
}

// metricParts is one pod's containers as rate parts. ok is false when a container's quantity does not parse.
func metricParts(ns, pod, window string, at time.Time, containers []struct {
	Name  string            `json:"name"`
	Usage map[string]string `json:"usage"`
}) ([]runner.UsagePart, bool) {
	w, _ := time.ParseDuration(window) // an absent or bad window is read as the one-second floor
	parts := make([]runner.UsagePart, 0, len(containers))
	for _, c := range containers {
		cpu, err := resource.ParseQuantity(c.Usage["cpu"])
		if err != nil {
			return nil, false
		}
		mem, err := resource.ParseQuantity(c.Usage["memory"])
		if err != nil {
			return nil, false
		}
		cores := cpu.AsApproximateFloat64()
		parts = append(parts, runner.UsagePart{Instance: usageInstance(ns, pod, c.Name), CPUCores: &cores, Window: w, At: at, WorkingSetBytes: mem.Value()})
	}
	return parts, len(parts) > 0
}
