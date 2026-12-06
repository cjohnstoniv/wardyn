// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// safeToEvictKey is the one Kubernetes-owned annotation a placement may set: an operator who
// accepts that the autoscaler may evict a run pod says so with it. It reaches no confinement.
const safeToEvictKey = "cluster-autoscaler.kubernetes.io/safe-to-evict"

// Placement is where, and with what operator metadata, every pod this substrate creates is put: the
// agent pod, the proxy pod and the boot canary. WARDYN_K8S_SANDBOX_PLACEMENT carries it as JSON,
// rendered by the chart from k8s.sandbox.*. The canary takes the same placement so it proves
// NetworkPolicy enforcement on the nodes runs use.
//
// It is deliberately not a PodSpec patch: a values file must not reach the security context, service
// links or token automount that sandbox.go sets.
type Placement struct {
	NodeSelector      map[string]string   `json:"nodeSelector,omitempty"`
	Tolerations       []corev1.Toleration `json:"tolerations,omitempty"`
	Affinity          *corev1.Affinity    `json:"affinity,omitempty"`
	PriorityClassName string              `json:"priorityClassName,omitempty"`
	PodAnnotations    map[string]string   `json:"podAnnotations,omitempty"`
	PodLabels         map[string]string   `json:"podLabels,omitempty"`
}

// parsePlacement decodes and validates WARDYN_K8S_SANDBOX_PLACEMENT. Empty means no placement. An
// unknown field is refused, so a misspelt key does not silently place nothing.
func parsePlacement(raw string) (Placement, error) {
	var p Placement
	if strings.TrimSpace(raw) == "" {
		return p, nil
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		return Placement{}, fmt.Errorf("k8s: WARDYN_K8S_SANDBOX_PLACEMENT: %w", err)
	}
	if err := p.validate(); err != nil {
		return Placement{}, fmt.Errorf("k8s: WARDYN_K8S_SANDBOX_PLACEMENT: %w", err)
	}
	return p, nil
}

// runtimeAnnotationPrefixes are the annotation namespaces a node's container runtime reads to change how
// a sandbox is confined, so no operator key may sit in one.
var runtimeAnnotationPrefixes = []string{"io.katacontainers.", "io.kubernetes.cri-o.", "io.kubernetes.cri.", "io.containerd.", "dev.gvisor.", "run.oci."}

// validate refuses, never merges or drops, anything that could reach confinement: a reserved wardyn
// label (the NetworkPolicies select on them), the kernel.enforce mark (labelKernelEnforce, which only a pod
// built under kernel.enforce may carry), any kubernetes.io/ or k8s.io/ key other than safeToEvictKey (an
// AppArmor "unconfined" annotation is one such key), and an annotation in a container runtime's namespace
// (runtimeAnnotationPrefixes).
func (p Placement) validate() error {
	for k, v := range p.PodLabels {
		if err := checkPlacementKey("podLabels", k); err != nil {
			return err
		}
		switch k {
		case labelManaged, labelRun, labelComponent:
			return fmt.Errorf("podLabels key %q is reserved: the run NetworkPolicies select on it", k)
		case labelKernelEnforce:
			return fmt.Errorf("podLabels key %q is reserved: it marks a pod that kernel.enforce gates, which an operator label must not set", k)
		}
		if errs := validation.IsValidLabelValue(v); len(errs) > 0 {
			return fmt.Errorf("podLabels %q has an invalid value %q: %s", k, v, strings.Join(errs, "; "))
		}
	}
	for k := range p.PodAnnotations {
		if err := checkPlacementKey("podAnnotations", k); err != nil {
			return err
		}
		lower := strings.ToLower(k)
		for _, prefix := range runtimeAnnotationPrefixes {
			if strings.HasPrefix(lower, prefix) {
				return fmt.Errorf("podAnnotations key %q is refused: %s keys are read by the node's container runtime and can loosen confinement", k, prefix)
			}
		}
	}
	if p.PriorityClassName != "" {
		if errs := validation.IsDNS1123Subdomain(p.PriorityClassName); len(errs) > 0 {
			return fmt.Errorf("priorityClassName %q is invalid: %s", p.PriorityClassName, strings.Join(errs, "; "))
		}
	}
	return nil
}

func checkPlacementKey(field, key string) error {
	if errs := validation.IsQualifiedName(key); len(errs) > 0 {
		return fmt.Errorf("%s key %q is invalid: %s", field, key, strings.Join(errs, "; "))
	}
	if key == safeToEvictKey {
		return nil
	}
	if prefix, _, ok := strings.Cut(strings.ToLower(key), "/"); ok &&
		(strings.HasSuffix(prefix, "kubernetes.io") || strings.HasSuffix(prefix, "k8s.io")) {
		return fmt.Errorf("%s key %q is refused: kubernetes.io/ and k8s.io/ keys can loosen confinement (only %s is allowed)", field, key, safeToEvictKey)
	}
	return nil
}

// withArch is the placement of a runner pinned to arch (design K1 §6.1): the operator's node selector
// with corev1.LabelArchStable added, so every pod (and the canary) lands on a node of that arch. An
// operator key of a different arch refuses boot rather than being overwritten.
func (p Placement) withArch(arch string) (Placement, error) {
	if v, ok := p.NodeSelector[corev1.LabelArchStable]; ok && v != arch {
		return Placement{}, fmt.Errorf("k8s: WARDYN_K8S_SANDBOX_PLACEMENT nodeSelector %s=%s conflicts with --arch %s", corev1.LabelArchStable, v, arch)
	}
	p.NodeSelector = maps.Clone(p.NodeSelector)
	if p.NodeSelector == nil {
		p.NodeSelector = map[string]string{}
	}
	p.NodeSelector[corev1.LabelArchStable] = arch
	return p, nil
}

// withArches is the placement of a pod whose image runs only on arches (a prewrapped image's accepted
// set, design final §3). One architecture is withArch. Several leave the operator's selectors as they are
// and intersect the required node affinity with kubernetes.io/arch In arches: each nonempty required term
// gains the expression, an empty term is kept (it matches no node, and the expression would widen it), and
// with no required affinity at all the expression becomes its one term. No arches is p as it is.
func (p Placement) withArches(arches []string) (Placement, error) {
	switch len(arches) {
	case 0:
		return p, nil
	case 1:
		return p.withArch(arches[0])
	}
	if v, ok := p.NodeSelector[corev1.LabelArchStable]; ok && !slices.Contains(arches, v) {
		return Placement{}, fmt.Errorf("k8s: WARDYN_K8S_SANDBOX_PLACEMENT nodeSelector %s=%s is not an architecture the image runs on (%s)", corev1.LabelArchStable, v, strings.Join(arches, ", "))
	}
	expr := corev1.NodeSelectorRequirement{Key: corev1.LabelArchStable, Operator: corev1.NodeSelectorOpIn, Values: slices.Clone(arches)}
	p.Affinity = p.Affinity.DeepCopy()
	if p.Affinity == nil {
		p.Affinity = &corev1.Affinity{}
	}
	if p.Affinity.NodeAffinity == nil {
		p.Affinity.NodeAffinity = &corev1.NodeAffinity{}
	}
	na := p.Affinity.NodeAffinity
	if na.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		na.RequiredDuringSchedulingIgnoredDuringExecution = &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{{MatchExpressions: []corev1.NodeSelectorRequirement{expr}}},
		}
		return p, nil
	}
	terms := na.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms
	for i := range terms {
		if len(terms[i].MatchExpressions) > 0 || len(terms[i].MatchFields) > 0 {
			terms[i].MatchExpressions = append(terms[i].MatchExpressions, expr)
		}
	}
	return p, nil
}

// apply puts the placement on pod and (re)writes its labels: the operator's podLabels join extra, and
// wardynLabels writes the reserved managed, run and component labels last. The confinement class label is the
// caller's alone: an operator's podLabels value for it never lands, and a caller with no class leaves it off. The one place every pod
// the substrate creates takes its placement from.
func (p Placement) apply(pod *corev1.Pod, runID uuid.UUID, component string, extra map[string]string) {
	labels := maps.Clone(extra)
	if labels == nil {
		labels = map[string]string{}
	}
	class, hasClass := labels[labelConfinementClass] // the caller's, never the operator's podLabels
	maps.Copy(labels, p.PodLabels)
	if hasClass {
		labels[labelConfinementClass] = class
	} else {
		delete(labels, labelConfinementClass)
	}
	pod.Labels = wardynLabels(runID, component, labels)
	if types.ConfinementClass(pod.Labels[labelConfinementClass]).Rank() == 0 {
		delete(pod.Labels, labelConfinementClass) // only CC1 to CC3
	}
	if len(p.PodAnnotations) > 0 {
		if pod.Annotations == nil {
			pod.Annotations = map[string]string{}
		}
		for k, v := range p.PodAnnotations {
			if _, set := pod.Annotations[k]; !set { // an annotation Wardyn already set stands
				pod.Annotations[k] = v
			}
		}
	}
	pod.Spec.NodeSelector = maps.Clone(p.NodeSelector)
	for i := range p.Tolerations {
		pod.Spec.Tolerations = append(pod.Spec.Tolerations, *p.Tolerations[i].DeepCopy())
	}
	pod.Spec.Affinity = p.Affinity.DeepCopy()
	pod.Spec.PriorityClassName = p.PriorityClassName
}
