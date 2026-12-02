// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

var _ runner.UsageSampler = (*Driver)(nil)

// SampleUsage is runner.UsageSampler. Membership is this driver's own pod list: the pods labelled with each asked run
// in the configured namespaces, the boot canary and an image check excluded. Readings are one PodMetrics list per
// namespace (the Role already allows it), matched on namespace and name, one part per container. The metrics API
// serves a CPU rate averaged over its window, so a part carries cores, window and timestamp and the organisation
// integrates. A member pod with no fresh sample makes its run's reading incomplete. With no metrics-server, or a Role
// that may not list it, the signal is unavailable.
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
	type podKey struct{ ns, name string }
	members := map[uuid.UUID][]podKey{}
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
		u := runner.SandboxUsage{Complete: true}
		for _, m := range members[id] {
			if parts, ok := fresh[m]; ok {
				u.Parts = append(u.Parts, parts...)
			} else {
				u.Complete = false
			}
		}
		if len(u.Parts) > 0 {
			slices.SortFunc(u.Parts, func(a, b runner.UsagePart) int { return strings.Compare(a.Instance, b.Instance) })
			out[ref] = u
		}
	}
	return out, nil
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
		parts = append(parts, runner.UsagePart{Instance: ns + "/" + pod + "/" + c.Name, CPUCores: &cores, Window: w, At: at, WorkingSetBytes: mem.Value()})
	}
	return parts, len(parts) > 0
}
