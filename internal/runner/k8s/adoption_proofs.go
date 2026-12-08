// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
)

// The readiness proofs of a governed namespace: the chart's admission policies are present and bound to it, the API
// server really refuses a pod made without the gate there, and NetworkPolicy is enforced there. The first two are
// read on every readiness pass. The third takes a pod's lifetime twice over, far past a pass's bound, so a loop of
// its own runs it and the pass only reads the last answer.

// adoptionProbePrefix starts the name of the pod adoptionAdmissionProbe asks the API server to create.
const adoptionProbePrefix = "wardyn-adoption-probe-"

// adoptionCanaryResult is the last egress canary verdict for one governed namespace and when it finished.
type adoptionCanaryResult struct {
	verdict canaryVerdict
	at      time.Time
}

// adoptionProofs is the last readiness check: the admission policies are present and bound, a dry-run create
// without the gate is refused with msgAdoptionCreateRefused, and the namespace's egress canary last proved
// NetworkPolicy enforced. It makes no canary pod itself: it reads what adoptionCanaryLoop stored.
func (d *Driver) adoptionProofs(ctx context.Context, ns string) string {
	if why := d.adoptionPolicies(ctx, ns); why != "" {
		return why
	}
	if why := d.adoptionAdmissionProbe(ctx, ns); why != "" {
		return why
	}
	return d.adoptionCanaryProof(ns)
}

// emptyLabelSelector reports whether s selects without naming a label: nil, or with no labels and no expressions.
func emptyLabelSelector(s *metav1.LabelSelector) bool {
	return s == nil || (len(s.MatchLabels) == 0 && len(s.MatchExpressions) == 0)
}

// adoptionPolicies is why the chart's four admission policies and their bindings do not cover governed namespace
// ns, naming the first object that is missing or wrong, or "". It reads what the objects declare about where they
// apply and how they fail: it does not compare their expressions, which a chart change rewrites and a cluster
// admin can edit whatever this reads.
func (d *Driver) adoptionPolicies(ctx context.Context, ns string) string {
	reg := d.clientset.AdmissionregistrationV1()
	for _, name := range adoptionPolicyNames(d.cfg.AdoptionPolicyPrefix) {
		pol, err := reg.ValidatingAdmissionPolicies().Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return fmt.Sprintf("admission policy %s is missing", name)
		}
		if err != nil {
			return fmt.Sprintf("could not read admission policy %s: %v", name, err)
		}
		if why := wrongAdoptionPolicy(pol); why != "" {
			return fmt.Sprintf("admission policy %s %s", name, why)
		}
		bind, err := reg.ValidatingAdmissionPolicyBindings().Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return fmt.Sprintf("admission policy binding %s is missing", name)
		}
		if err != nil {
			return fmt.Sprintf("could not read admission policy binding %s: %v", name, err)
		}
		if why := wrongAdoptionBinding(bind, name, ns); why != "" {
			return fmt.Sprintf("admission policy binding %s %s", name, why)
		}
	}
	return ""
}

// wrongAdoptionPolicy says why pol could let a pod through unchecked, or "": it must fail closed, take no
// parameters, and match through no namespace or object selector.
func wrongAdoptionPolicy(pol *admissionv1.ValidatingAdmissionPolicy) string {
	switch {
	case pol.Spec.FailurePolicy == nil || *pol.Spec.FailurePolicy != admissionv1.Fail:
		return "does not have failurePolicy Fail"
	case pol.Spec.ParamKind != nil:
		return "takes parameters (paramKind is set)"
	case pol.Spec.MatchConstraints != nil && !emptyLabelSelector(pol.Spec.MatchConstraints.NamespaceSelector):
		return "narrows the namespaces it matches (matchConstraints.namespaceSelector is set)"
	case pol.Spec.MatchConstraints != nil && !emptyLabelSelector(pol.Spec.MatchConstraints.ObjectSelector):
		return "narrows the objects it matches (matchConstraints.objectSelector is set)"
	}
	return ""
}

// wrongAdoptionBinding says why bind does not hold governed namespace ns to policy, or "": it must name the policy,
// deny rather than warn or audit, select the namespace, and exclude nothing.
func wrongAdoptionBinding(bind *admissionv1.ValidatingAdmissionPolicyBinding, policy, ns string) string {
	spec := bind.Spec
	switch {
	case spec.PolicyName != policy:
		return fmt.Sprintf("names policy %q, not %q", spec.PolicyName, policy)
	case len(spec.ValidationActions) != 1 || spec.ValidationActions[0] != admissionv1.Deny:
		return "does not have validationActions [Deny]"
	case spec.ParamRef != nil:
		return "takes parameters (paramRef is set)"
	case spec.MatchResources == nil || spec.MatchResources.NamespaceSelector == nil:
		return fmt.Sprintf("does not select namespace %s", ns)
	case !emptyLabelSelector(spec.MatchResources.ObjectSelector):
		return "narrows the objects it matches (objectSelector is set)"
	case len(spec.MatchResources.ExcludeResourceRules) != 0:
		return "excludes resources (excludeResourceRules is set)"
	}
	sel, err := metav1.LabelSelectorAsSelector(spec.MatchResources.NamespaceSelector)
	if err != nil || !sel.Matches(labels.Set{labelNamespaceName: ns}) {
		return fmt.Sprintf("does not select namespace %s", ns)
	}
	return ""
}

// adoptionAdmissionProbe asks the API server, as a dry run, to create a pod in ns that carries no scheduling gate.
// The chart's pod-create policy must refuse it with msgAdoptionCreateRefused, which shows the policy is bound, is
// evaluated, and refuses. It is "" when it does. A dry run stores nothing, so there is nothing to clean up. The pod
// meets Pod Security restricted, so that check cannot be what refuses it.
func (d *Driver) adoptionAdmissionProbe(ctx context.Context, ns string) string {
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      adoptionProbePrefix + uuid.NewString(),
			Namespace: ns,
			Labels:    wardynLabels(uuid.New(), componentAdopted, nil),
		},
		Spec: corev1.PodSpec{
			RestartPolicy:                corev1.RestartPolicyNever,
			AutomountServiceAccountToken: boolPtr(false),
			EnableServiceLinks:           boolPtr(false),
			Containers: []corev1.Container{{
				Name:            "probe",
				Image:           d.cfg.ProxyImage,
				SecurityContext: restrictedSecurityContext(),
			}},
		},
	}
	_, err := d.clientset.CoreV1().Pods(ns).Create(ctx, pod, metav1.CreateOptions{DryRun: []string{metav1.DryRunAll}})
	return adoptionProbeVerdict(err)
}

// adoptionProbeVerdict reads the answer to the probe's dry-run create: "" only for a refusal that carries the
// pod-create policy's own message.
func adoptionProbeVerdict(err error) string {
	switch {
	case err == nil:
		return "the namespace's admission policy did not refuse an ungated pod"
	case strings.Contains(err.Error(), msgAdoptionCreateRefused):
		return ""
	}
	return "the probe pod was refused for another reason: " + err.Error()
}

// adoptionCanary runs the egress canary for governed namespace ns. Phase A runs in the first runs namespace with no
// policy of its own and must reach the API server. Phase B runs in ns with no policy of its own either: the
// namespace's default-deny policy is the one under test, and it must stop the connect. Only a pod that ran is
// evidence, as in the runs-namespace canary; anything else is indeterminate. The canary pod passes the chart's
// pod-create policy through its exemption for wardynd's own canary pods.
func (d *Driver) adoptionCanary(ctx context.Context, ns string) (canaryVerdict, error) {
	if len(d.cfg.Namespaces) == 0 {
		return canaryIndeterminate, fmt.Errorf("namespace egress canary: no runs namespace to run phase A in: %w", errCanaryIndeterminate)
	}
	a := d.runCanaryPhase(ctx, d.cfg.Namespaces[0], "phase A (no NetworkPolicy)", false, canaryTarget{})
	if a.err != nil {
		return canaryIndeterminate, fmt.Errorf("namespace egress canary: %w: %w", a.err, errCanaryIndeterminate)
	}
	if !a.reachedRunning || a.exitCode != 0 {
		return canaryIndeterminate, fmt.Errorf("namespace egress canary phase A (no NetworkPolicy) did not confirm baseline apiserver reachability (reached_running=%v exit_code=%d): %w",
			a.reachedRunning, a.exitCode, errCanaryIndeterminate)
	}
	b := d.runCanaryPhase(ctx, ns, "phase B (namespace default-deny NetworkPolicy)", false, canaryTarget{})
	if b.err != nil {
		return canaryIndeterminate, fmt.Errorf("namespace egress canary: %w: %w", b.err, errCanaryIndeterminate)
	}
	if !b.reachedRunning {
		return canaryIndeterminate, fmt.Errorf("namespace egress canary phase B pod never reached Running: %w", errCanaryIndeterminate)
	}
	switch b.exitCode {
	case 0:
		return canaryUnenforced, nil
	case 1:
		return canaryEnforced, nil
	}
	return canaryIndeterminate, fmt.Errorf("namespace egress canary phase B exited %d, neither the expected 0 (connected) nor 1 (blocked): %w", b.exitCode, errCanaryIndeterminate)
}

// adoptionVerdictName is how a canary verdict reads in a refusal.
func adoptionVerdictName(v canaryVerdict) string {
	switch v {
	case canaryEnforced:
		return "enforced"
	case canaryUnenforced:
		return "not enforced"
	}
	return "indeterminate"
}

// checkAdoptionCanary runs governed namespace ns's egress canary once and stores the answer with its time,
// logging a change of verdict. It is not part of a readiness pass: it runs under the canary's own timeouts. A run
// cut short by ctx is no evidence and stores nothing.
func (d *Driver) checkAdoptionCanary(ctx context.Context, ns string) {
	verdict, err := d.adoptionCanary(ctx, ns)
	if ctx.Err() != nil {
		return
	}
	next := adoptionCanaryResult{verdict: verdict, at: d.now()}
	d.adoption.mu.Lock()
	if d.adoption.canary == nil {
		d.adoption.canary = make(map[string]adoptionCanaryResult)
	}
	prev, seen := d.adoption.canary[ns]
	d.adoption.canary[ns] = next
	d.adoption.mu.Unlock()
	if seen && prev.verdict == verdict {
		return
	}
	attrs := []any{slog.String("namespace", ns), slog.String("verdict", adoptionVerdictName(verdict)), slog.Time("checked_at", next.at)}
	if err != nil {
		attrs = append(attrs, slog.String("error", err.Error()))
	}
	if verdict == canaryEnforced {
		slog.Info("wardynd: k8s substrate: the egress canary proved NetworkPolicy enforced in a governed namespace", attrs...)
		return
	}
	slog.Warn("wardynd: k8s substrate: the egress canary did not prove NetworkPolicy enforced in a governed namespace, so no new run can use it", attrs...)
}

// adoptionCanaryLoop runs checkAdoptionCanary for each governed namespace at once and then each
// canaryRecheckInterval, until ctx ends. It runs apart from the readiness loop, which a pod's lifetime would stall.
func (d *Driver) adoptionCanaryLoop(ctx context.Context, interval time.Duration) {
	run := func() {
		for _, ns := range d.cfg.AdoptionNamespaces {
			if ctx.Err() != nil {
				return
			}
			d.checkAdoptionCanary(ctx, ns)
		}
	}
	run()
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			run()
		}
	}
}

// adoptionCanaryProof is why the stored egress canary verdict for ns does not prove NetworkPolicy enforced, or "".
// It never waits on the network. A proof older than twice the re-check interval is no proof: the loop that renews
// it has stopped, or fails.
func (d *Driver) adoptionCanaryProof(ns string) string {
	d.adoption.mu.Lock()
	res, ok := d.adoption.canary[ns]
	d.adoption.mu.Unlock()
	const unproven = "NetworkPolicy enforcement in the namespace is not proven (%s)"
	switch {
	case !ok:
		return fmt.Sprintf(unproven, "not yet checked")
	case res.verdict != canaryEnforced:
		return fmt.Sprintf(unproven, adoptionVerdictName(res.verdict))
	case d.now().Sub(res.at) > 2*canaryRecheckInterval:
		return fmt.Sprintf(unproven, "the last check is too old")
	}
	return ""
}
