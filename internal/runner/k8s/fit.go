// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"slices"
	"sort"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// fitReadTimeout bounds the two list calls CheckFit makes, so a slow apiserver cannot hold a
// create or a preflight past it.
const fitReadTimeout = 5 * time.Second

var _ runner.FitChecker = (*Driver)(nil)

// podDemand is what one pod of a run asks the cluster for: the numbers a quota counts and the
// scheduler places by, and the two attributes a quota scope selects on.
type podDemand struct {
	requests, limits corev1.ResourceList
	priorityClass    string
	// terminating is "the pod carries activeDeadlineSeconds", which selects the Terminating and
	// NotTerminating quota scopes: both run pods carry one exactly when the run has its own
	// lifetime cap (activeDeadline, sandbox.go), so a run with none is NotTerminating-scoped.
	terminating bool
	// secrets, networkPolicies and services are the per-run objects the pod carries in the count: CreateSandbox
	// makes them once per run, so only the first pod holds them. A run makes a Service only where runService
	// makes one (makesRunService); other objects a controller adds for the run are not counted.
	secrets, networkPolicies, services int64
	// placement is where the scheduler may put the pod: the agent pod's RuntimeClass scheduling joined to
	// the runner's placement (classPlacement), the proxy pod's the runner's own.
	placement Placement
}

// runPods is the run's pods as the quota and the scheduler see them: the agent pod (its requests and
// limits, the ratio applied, with its RuntimeClass's fixed overhead) on the placement RuntimeClass
// admission gives it, and the proxy pod, sized as CreateSandbox sizes it, on the runner's placement.
// Counting the agent alone would under-count every run by the proxy's envelope. The extras (res.Extras) are
// carved from the agent's size as CreateSandbox carves them (agentResources, extraSizes). A shared one is a
// container of the agent pod, which has its overhead once. A proxied one is a pod of its own, on the agent's
// placement and overhead, with its own Service; the first also carries the run's two extra NetworkPolicies.
func (d *Driver) runPods(ctx context.Context, res runner.Resources) ([]podDemand, error) {
	run := runner.SandboxSpec{Resources: res, Containers: res.Extras}
	agentRes, err := agentResources(run)
	if err != nil {
		return nil, err
	}
	agent, proxy := resourceRequirements(agentRes), proxyResources(res.ProxyAzure)
	pc, term := d.placement.PriorityClassName, activeDeadline(res.LifetimeCap) != nil
	ap, err := d.classPlacement(ctx, res.ConfinementClass)
	if err != nil {
		return nil, err
	}
	sizes := extraSizes(run)
	for i, c := range run.Containers {
		if !c.Proxied() {
			x := resourceRequirements(sizes[i])
			addResourceList(agent.Requests, x.Requests)
			addResourceList(agent.Limits, x.Limits)
		}
	}
	req, lim := withOverhead(agent.Requests, agent.Limits, ap.overhead)
	var services int64
	if d.makesRunService() {
		services = 1
	}
	pods := []podDemand{
		{requests: req, limits: lim, priorityClass: pc, terminating: term, secrets: 1, networkPolicies: 2, services: services, placement: ap.Placement},
		{requests: proxy.Requests, limits: proxy.Limits, priorityClass: pc, terminating: term, placement: d.placement},
	}
	policies := int64(2) // the run's two extra policies (ReserveExtraRoutes), on the first proxied extra
	for i, c := range run.Containers {
		if !c.Proxied() {
			continue
		}
		x := resourceRequirements(sizes[i])
		xreq, xlim := withOverhead(x.Requests, x.Limits, ap.overhead)
		pods = append(pods, podDemand{requests: xreq, limits: xlim, priorityClass: pc, terminating: term, networkPolicies: policies, services: 1, placement: ap.Placement})
		policies = 0
	}
	return pods, nil
}

// addResourceList adds each of add's quantities into sum.
func addResourceList(sum, add corev1.ResourceList) {
	for name, q := range add {
		have := sum[name]
		have.Add(q)
		sum[name] = have
	}
}

// CheckFit implements runner.FitChecker. The quota half is a refusal's evidence (the caller
// decides); the node half is advisory and runs only when the operator granted the node read.
func (d *Driver) CheckFit(ctx context.Context, res runner.Resources) (runner.Fit, error) {
	ctx, cancel := context.WithTimeout(ctx, fitReadTimeout)
	defer cancel()
	pods, err := d.runPods(ctx, res)
	if err != nil {
		// The class could not be read, or the extras do not fit the run's size: the quota half is unknown and
		// the node half skipped, never a refusal.
		return runner.Fit{Quotas: readState(err), Nodes: runner.ReadSkipped}, nil
	}
	fit := runner.Fit{Nodes: runner.ReadSkipped}

	// A list, never a get: every quota that applies to a pod counts against it, and a get needs a name.
	quotas, err := d.clientset.CoreV1().ResourceQuotas(d.defaultNamespace()).List(ctx, metav1.ListOptions{})
	fit.Quotas = readState(err)
	if err == nil {
		fit.Quota = quotaFits(quotas.Items, pods)
	}

	if d.cfg.ReadNodes {
		nodes, state := d.cachedNodes(ctx)
		fit.Nodes = state
		if state == runner.ReadOK {
			fit.NodeShortfall = nodeShortfall(nodes, pods)
		}
	}
	return fit, nil
}

// readState classes a list error: forbidden is RBAC, anything else is the cluster being
// unreachable or unwell.
func readState(err error) runner.ReadState {
	switch {
	case err == nil:
		return runner.ReadOK
	case apierrors.IsForbidden(err):
		return runner.ReadForbidden
	}
	return runner.ReadUnavailable
}

// quotaFits keeps the quotas that apply to at least one of the pods and, for each, the hard
// limits the run touches. Sorted by name, so the answer does not depend on list order.
func quotaFits(quotas []corev1.ResourceQuota, pods []podDemand) []runner.QuotaFit {
	var out []runner.QuotaFit
	for i := range quotas {
		if axes := quotaAxes(&quotas[i], pods); len(axes) > 0 {
			out = append(out, runner.QuotaFit{Name: quotas[i].Name, Axes: axes})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// quotaAxes is one quota's hard limits that some applicable pod adds to. A limit the run adds
// nothing to is left out (a quota on requests.ephemeral-storage says nothing about a run that
// asks for none; the apiserver's LimitRange default, which this role cannot see, may decide).
func quotaAxes(q *corev1.ResourceQuota, pods []podDemand) []runner.QuotaAxis {
	hard, used := q.Status.Hard, q.Status.Used
	if len(hard) == 0 {
		hard = q.Spec.Hard
	}
	var axes []runner.QuotaAxis
	for name, h := range hard {
		var need int64
		for _, p := range pods {
			if quotaAppliesTo(q, p) {
				need += podUse(p, name)
			}
		}
		if need == 0 {
			continue
		}
		hv, uv := quantityOf(name, h), quantityOf(name, used[name])
		axes = append(axes, runner.QuotaAxis{Key: string(name), Need: need, Left: max(hv-uv, 0), Hard: hv})
	}
	sort.Slice(axes, func(i, j int) bool { return axes[i].Key < axes[j].Key })
	return axes
}

// podUse is what one pod adds to the quota key: 0 for a key the run does not touch. A bare
// "cpu", "memory" or "ephemeral-storage" key is the requests figure, as the quota system defines it.
func podUse(p podDemand, key corev1.ResourceName) int64 {
	switch key {
	case corev1.ResourcePods, "count/pods":
		return 1
	case corev1.ResourceSecrets, "count/secrets":
		return p.secrets
	case "count/networkpolicies.networking.k8s.io":
		return p.networkPolicies
	case corev1.ResourceServices, "count/services":
		return p.services
	case corev1.ResourceCPU, corev1.ResourceRequestsCPU:
		return quantityOf(key, *p.requests.Cpu())
	case corev1.ResourceMemory, corev1.ResourceRequestsMemory:
		return quantityOf(key, *p.requests.Memory())
	case corev1.ResourceEphemeralStorage, corev1.ResourceRequestsEphemeralStorage:
		return quantityOf(key, *p.requests.StorageEphemeral())
	case corev1.ResourceLimitsCPU:
		return quantityOf(key, *p.limits.Cpu())
	case corev1.ResourceLimitsMemory:
		return quantityOf(key, *p.limits.Memory())
	case corev1.ResourceLimitsEphemeralStorage:
		return quantityOf(key, *p.limits.StorageEphemeral())
	}
	return 0
}

// quantityOf is a quantity in the unit QuotaAxis uses for that key: millicores for a CPU key,
// else the plain value (bytes, or a count).
func quantityOf(key corev1.ResourceName, q resource.Quantity) int64 {
	if key == corev1.ResourceCPU || key == corev1.ResourceRequestsCPU || key == corev1.ResourceLimitsCPU {
		return q.MilliValue()
	}
	return q.Value()
}

// quotaAppliesTo is the quota's own scope rule: every listed scope and every scopeSelector
// expression must match the pod. A scope this substrate cannot match (CrossNamespacePodAffinity,
// VolumeAttributesClass) does not apply: the apiserver, not this advisory, is the authority on it.
func quotaAppliesTo(q *corev1.ResourceQuota, p podDemand) bool {
	for _, s := range q.Spec.Scopes {
		if !scopeMatches(s, corev1.ScopeSelectorOpExists, nil, p) {
			return false
		}
	}
	if sel := q.Spec.ScopeSelector; sel != nil {
		for _, e := range sel.MatchExpressions {
			if !scopeMatches(e.ScopeName, e.Operator, e.Values, p) {
				return false
			}
		}
	}
	return true
}

func scopeMatches(scope corev1.ResourceQuotaScope, op corev1.ScopeSelectorOperator, values []string, p podDemand) bool {
	if scope == corev1.ResourceQuotaScopePriorityClass {
		switch op {
		case corev1.ScopeSelectorOpIn:
			return slices.Contains(values, p.priorityClass)
		case corev1.ScopeSelectorOpNotIn:
			return !slices.Contains(values, p.priorityClass)
		case corev1.ScopeSelectorOpExists:
			return p.priorityClass != ""
		case corev1.ScopeSelectorOpDoesNotExist:
			return p.priorityClass == ""
		}
		return false
	}
	var has bool
	switch scope {
	case corev1.ResourceQuotaScopeTerminating:
		has = p.terminating
	case corev1.ResourceQuotaScopeNotTerminating:
		has = !p.terminating
	case corev1.ResourceQuotaScopeBestEffort:
		has = false // every run pod sets requests and limits
	case corev1.ResourceQuotaScopeNotBestEffort:
		has = true
	default:
		return false
	}
	switch op {
	case corev1.ScopeSelectorOpExists:
		return has
	case corev1.ScopeSelectorOpDoesNotExist:
		return !has
	}
	return false
}
