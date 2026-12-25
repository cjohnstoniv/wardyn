// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"cmp"
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/selection"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// nodeCacheTTL is how long one node list answers every preflight and create. Node sizes change
// on autoscaling timescales; a list per keystroke of a New Run form would be a cluster-wide read each time.
const nodeCacheTTL = 30 * time.Second

// nodeInfo is the part of a Node the fit advisory reads, so the cache holds no full objects.
type nodeInfo struct {
	name        string
	labels      map[string]string
	taints      []corev1.Taint
	allocatable corev1.ResourceList
	// healthy is Ready and not cordoned: a node the scheduler would use today.
	healthy bool
}

// nodeCache is the last node read, whatever its outcome: a forbidden answer is cached too, so a
// tenant without the grant does not re-ask on every check.
type nodeCache struct {
	mu    sync.Mutex
	at    time.Time
	nodes []nodeInfo
	state runner.ReadState
}

// cachedNodes returns the node list, read at most once per nodeCacheTTL. The lock is never
// held across the apiserver read, so a slow List cannot serialise every other check behind it;
// two callers racing an expired cache may each read once, and the later store wins.
func (d *Driver) cachedNodes(ctx context.Context) ([]nodeInfo, runner.ReadState) {
	c := &d.nodeCache
	c.mu.Lock()
	if c.state != "" && time.Since(c.at) < nodeCacheTTL {
		nodes, state := c.nodes, c.state
		c.mu.Unlock()
		return nodes, state
	}
	c.mu.Unlock()

	list, err := d.clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	state := readState(err)
	var nodes []nodeInfo
	if err == nil {
		for i := range list.Items {
			n := &list.Items[i]
			nodes = append(nodes, nodeInfo{name: n.Name, labels: n.Labels, taints: n.Spec.Taints, allocatable: n.Status.Allocatable, healthy: nodeHealthy(n)})
		}
	}
	c.mu.Lock()
	c.at, c.state, c.nodes = time.Now(), state, nodes
	c.mu.Unlock()
	return nodes, state
}

// nodeShortfall answers "is there any node at all this run's pods may go to and are small
// enough for": nil when every pod has one, else the largest pod request that has none. It
// compares requests to allocatable, which is size, not free capacity: pods of other namespaces
// are invisible to this role, so nothing here claims room, and the scheduler stays authoritative.
func nodeShortfall(nodes []nodeInfo, pods []podDemand) *runner.NodeShortfall {
	var short *runner.NodeShortfall
	for _, p := range pods {
		if slices.ContainsFunc(nodes, func(n nodeInfo) bool { return n.holds(p, p.placement) }) {
			continue
		}
		cand := runner.NodeShortfall{CPUMillis: p.requests.Cpu().MilliValue(), MemoryBytes: p.requests.Memory().Value(),
			StorageBytes: p.requests.StorageEphemeral().Value()}
		if short == nil || cmp.Or(cmp.Compare(cand.CPUMillis, short.CPUMillis), cmp.Compare(cand.MemoryBytes, short.MemoryBytes),
			cmp.Compare(cand.StorageBytes, short.StorageBytes)) > 0 {
			short = &cand
		}
	}
	return short
}

// holds reports whether the pod could be scheduled on n by placement and size alone: the node
// selector, the required node affinity, the taints the placement tolerates, and the requests
// against allocatable. Preferred affinity and every co-tenant effect are out of scope.
func (n nodeInfo) holds(p podDemand, pl Placement) bool {
	if !n.placementOK(pl, nil) {
		return false
	}
	for name, want := range p.requests {
		if have, ok := n.allocatable[name]; ok && want.Cmp(have) > 0 {
			return false
		}
	}
	return true
}

// placementOK is the placement half of holds: the node selector, the required node affinity and the
// taints the placement tolerates. A taint skip reports true for is not counted.
func (n nodeInfo) placementOK(pl Placement, skip func(corev1.Taint) bool) bool {
	for k, v := range pl.NodeSelector {
		if got, ok := n.labels[k]; !ok || got != v {
			return false
		}
	}
	if !n.matchesRequiredAffinity(pl.Affinity) {
		return false
	}
	for _, t := range n.taints {
		if t.Effect != corev1.TaintEffectPreferNoSchedule && !(skip != nil && skip(t)) && !tolerated(pl.Tolerations, t) {
			return false
		}
	}
	return true
}

// nodeHealthy reports a node that is Ready and not cordoned.
func nodeHealthy(n *corev1.Node) bool {
	if n.Spec.Unschedulable {
		return false
	}
	for _, c := range n.Status.Conditions {
		if c.Type == corev1.NodeReady {
			return c.Status == corev1.ConditionTrue
		}
	}
	return false
}

// transientTaint is a taint a node carries while it joins, drains or leaves: the node-lifecycle taints
// (cordon, not ready, unreachable, pressure) and the autoscalers' deletion taints. They come and go
// with the node, so they say nothing about where an operator's placement allows a pod.
func transientTaint(t corev1.Taint) bool {
	switch t.Key {
	case "ToBeDeletedByClusterAutoscaler", "DeletionCandidateOfClusterAutoscaler", "karpenter.sh/disrupted":
		return true
	}
	return strings.HasPrefix(t.Key, "node.kubernetes.io/") || strings.HasPrefix(t.Key, "node.cloudprovider.kubernetes.io/")
}

func (n nodeInfo) matchesRequiredAffinity(aff *corev1.Affinity) bool {
	if aff == nil || aff.NodeAffinity == nil || aff.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		return true
	}
	terms := aff.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	return slices.ContainsFunc(terms, n.matchesTerm)
}

// matchesTerm: a term's expressions and fields are ANDed; an empty term matches no node, as in the scheduler.
func (n nodeInfo) matchesTerm(t corev1.NodeSelectorTerm) bool {
	if len(t.MatchExpressions) == 0 && len(t.MatchFields) == 0 {
		return false
	}
	return matchesAll(t.MatchExpressions, labels.Set(n.labels)) &&
		matchesAll(t.MatchFields, labels.Set{"metadata.name": n.name})
}

var nodeSelectorOps = map[corev1.NodeSelectorOperator]selection.Operator{
	corev1.NodeSelectorOpIn: selection.In, corev1.NodeSelectorOpNotIn: selection.NotIn,
	corev1.NodeSelectorOpExists: selection.Exists, corev1.NodeSelectorOpDoesNotExist: selection.DoesNotExist,
	corev1.NodeSelectorOpGt: selection.GreaterThan, corev1.NodeSelectorOpLt: selection.LessThan,
}

func matchesAll(reqs []corev1.NodeSelectorRequirement, set labels.Set) bool {
	for _, r := range reqs {
		req, err := labels.NewRequirement(r.Key, nodeSelectorOps[r.Operator], r.Values)
		if err != nil || !req.Matches(set) {
			return false
		}
	}
	return true
}

// tolerated is the scheduler's toleration rule for one taint (the Gt and Lt toleration
// operators are an alpha gate and are not honoured: such a toleration reads as not matching).
func tolerated(tols []corev1.Toleration, t corev1.Taint) bool {
	return slices.ContainsFunc(tols, func(tol corev1.Toleration) bool {
		if tol.Effect != "" && tol.Effect != t.Effect {
			return false
		}
		if tol.Key != "" && tol.Key != t.Key {
			return false
		}
		switch tol.Operator {
		case corev1.TolerationOpExists:
			return true
		case corev1.TolerationOpEqual, "":
			return tol.Key != "" && tol.Value == t.Value
		}
		return false
	})
}
