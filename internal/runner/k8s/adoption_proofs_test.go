// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	admissionv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"
)

func failurePolicy(p admissionv1.FailurePolicyType) *admissionv1.FailurePolicyType { return &p }

func matchPolicy(p admissionv1.MatchPolicyType) *admissionv1.MatchPolicyType { return &p }

// adoptionPolicyObjects is the four policies and four bindings the chart renders for namespace ns, in
// adoptionPolicyNames order, as the proofs read them.
func adoptionPolicyObjects(prefix, ns string) ([]*admissionv1.ValidatingAdmissionPolicy, []*admissionv1.ValidatingAdmissionPolicyBinding) {
	var pols []*admissionv1.ValidatingAdmissionPolicy
	var binds []*admissionv1.ValidatingAdmissionPolicyBinding
	for i, name := range adoptionPolicyNames(prefix) {
		pols = append(pols, &admissionv1.ValidatingAdmissionPolicy{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: admissionv1.ValidatingAdmissionPolicySpec{
				FailurePolicy: failurePolicy(admissionv1.Fail),
				MatchConstraints: &admissionv1.MatchResources{
					NamespaceSelector: &metav1.LabelSelector{},
					ObjectSelector:    &metav1.LabelSelector{},
					ResourceRules:     namedRulesOf(adoptionPolicyRules[i]),
				},
			},
		})
		binds = append(binds, &admissionv1.ValidatingAdmissionPolicyBinding{
			ObjectMeta: metav1.ObjectMeta{Name: name},
			Spec: admissionv1.ValidatingAdmissionPolicyBindingSpec{
				PolicyName:        name,
				ValidationActions: []admissionv1.ValidationAction{admissionv1.Deny},
				MatchResources: &admissionv1.MatchResources{
					NamespaceSelector: &metav1.LabelSelector{MatchLabels: map[string]string{labelNamespaceName: ns}},
				},
			},
		})
	}
	return pols, binds
}

// namedRulesOf is the live form of rules: one rule each, on the group, version, resources and operations it names.
func namedRulesOf(rules []adoptionRule) []admissionv1.NamedRuleWithOperations {
	var out []admissionv1.NamedRuleWithOperations
	for _, r := range rules {
		out = append(out, admissionv1.NamedRuleWithOperations{RuleWithOperations: admissionv1.RuleWithOperations{
			Operations: r.ops,
			Rule:       admissionv1.Rule{APIGroups: []string{r.group}, APIVersions: []string{r.version}, Resources: r.resources},
		}})
	}
	return out
}

// createAdoptionPolicies stores the objects; a nil entry is left out.
func createAdoptionPolicies(t *testing.T, cs *fake.Clientset, pols []*admissionv1.ValidatingAdmissionPolicy, binds []*admissionv1.ValidatingAdmissionPolicyBinding) {
	t.Helper()
	ctx := context.Background()
	for _, p := range pols {
		if p == nil {
			continue
		}
		if _, err := cs.AdmissionregistrationV1().ValidatingAdmissionPolicies().Create(ctx, p, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	for _, b := range binds {
		if b == nil {
			continue
		}
		if _, err := cs.AdmissionregistrationV1().ValidatingAdmissionPolicyBindings().Create(ctx, b, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
}

func installAdoptionPolicies(t *testing.T, cs *fake.Clientset, prefix, ns string) {
	t.Helper()
	pols, binds := adoptionPolicyObjects(prefix, ns)
	createAdoptionPolicies(t, cs, pols, binds)
}

// dryRunPods records every dry-run pod create that reaches the fake API server and answers it with answer.
type dryRunPods struct {
	opts []metav1.CreateOptions
	pods []*corev1.Pod
}

func (c *recheckCluster) answerDryRun(answer func(*corev1.Pod) (runtime.Object, error)) *dryRunPods {
	rec := &dryRunPods{}
	c.cs.PrependReactor("create", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		ca, ok := a.(clienttesting.CreateActionImpl)
		pod, isPod := a.(clienttesting.CreateAction).GetObject().(*corev1.Pod)
		if !ok || !isPod || len(ca.CreateOptions.DryRun) == 0 {
			return false, nil, nil
		}
		rec.opts = append(rec.opts, ca.CreateOptions)
		rec.pods = append(rec.pods, pod)
		obj, err := answer(pod)
		return true, obj, err
	})
	return rec
}

// refuseUngatedDryRun makes every dry-run pod create answer as a refusing admission policy does, with msg.
func (c *recheckCluster) refuseUngatedDryRun(msg string) *dryRunPods {
	return c.answerDryRun(func(p *corev1.Pod) (runtime.Object, error) {
		return nil, apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, p.Name, errors.New(msg))
	})
}

// storeCanary records verdict for ns as of the driver's clock, as a finished canary does.
func (r *adoptionRig) storeCanary(ns string, verdict canaryVerdict) {
	r.d.adoption.mu.Lock()
	defer r.d.adoption.mu.Unlock()
	if r.d.adoption.canary == nil {
		r.d.adoption.canary = make(map[string]adoptionCanaryResult)
	}
	r.d.adoption.canary[ns] = adoptionCanaryResult{verdict: verdict, at: r.d.now()}
}

func TestAdoptionPolicies(t *testing.T) {
	for _, tc := range []struct {
		name   string
		mutate func([]*admissionv1.ValidatingAdmissionPolicy, []*admissionv1.ValidatingAdmissionPolicyBinding)
		want   string // "" passes
	}{
		{"all present", func([]*admissionv1.ValidatingAdmissionPolicy, []*admissionv1.ValidatingAdmissionPolicyBinding) {}, ""},
		{"a selector by expression that names the namespace passes", func(_ []*admissionv1.ValidatingAdmissionPolicy, b []*admissionv1.ValidatingAdmissionPolicyBinding) {
			b[1].Spec.MatchResources.NamespaceSelector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
				{Key: labelNamespaceName, Operator: metav1.LabelSelectorOpIn, Values: []string{adoptionTestNS, "team-b"}}}}
		}, ""},
		{"a policy missing", func(p []*admissionv1.ValidatingAdmissionPolicy, _ []*admissionv1.ValidatingAdmissionPolicyBinding) {
			p[1] = nil
		}, "admission policy wardyn-adoption-pod-ungate is missing"},
		{"a binding missing", func(_ []*admissionv1.ValidatingAdmissionPolicy, b []*admissionv1.ValidatingAdmissionPolicyBinding) {
			b[2] = nil
		}, "admission policy binding wardyn-adoption-pod-released is missing"},
		{"failurePolicy Ignore", func(p []*admissionv1.ValidatingAdmissionPolicy, _ []*admissionv1.ValidatingAdmissionPolicyBinding) {
			p[0].Spec.FailurePolicy = failurePolicy(admissionv1.Ignore)
		}, "admission policy wardyn-adoption-pod-create does not have failurePolicy Fail"},
		{"failurePolicy unset", func(p []*admissionv1.ValidatingAdmissionPolicy, _ []*admissionv1.ValidatingAdmissionPolicyBinding) {
			p[0].Spec.FailurePolicy = nil
		}, "does not have failurePolicy Fail"},
		{"validationActions Warn", func(_ []*admissionv1.ValidatingAdmissionPolicy, b []*admissionv1.ValidatingAdmissionPolicyBinding) {
			b[3].Spec.ValidationActions = []admissionv1.ValidationAction{admissionv1.Warn}
		}, "admission policy binding wardyn-adoption-netpol does not have validationActions [Deny]"},
		{"validationActions Deny and Warn", func(_ []*admissionv1.ValidatingAdmissionPolicy, b []*admissionv1.ValidatingAdmissionPolicyBinding) {
			b[3].Spec.ValidationActions = []admissionv1.ValidationAction{admissionv1.Deny, admissionv1.Warn}
		}, "does not have validationActions [Deny]"},
		{"a binding that selects another namespace", func(_ []*admissionv1.ValidatingAdmissionPolicy, b []*admissionv1.ValidatingAdmissionPolicyBinding) {
			b[0].Spec.MatchResources.NamespaceSelector = &metav1.LabelSelector{MatchLabels: map[string]string{labelNamespaceName: "team-b"}}
		}, "admission policy binding wardyn-adoption-pod-create does not select namespace " + adoptionTestNS},
		{"a binding with no namespace selector", func(_ []*admissionv1.ValidatingAdmissionPolicy, b []*admissionv1.ValidatingAdmissionPolicyBinding) {
			b[0].Spec.MatchResources.NamespaceSelector = nil
		}, "does not select namespace"},
		{"a binding with no match resources", func(_ []*admissionv1.ValidatingAdmissionPolicy, b []*admissionv1.ValidatingAdmissionPolicyBinding) {
			b[0].Spec.MatchResources = nil
		}, "does not select namespace"},
		{"a binding for another policy", func(_ []*admissionv1.ValidatingAdmissionPolicy, b []*admissionv1.ValidatingAdmissionPolicyBinding) {
			b[1].Spec.PolicyName = "other"
		}, `names policy "other"`},
		{"a binding with an object selector", func(_ []*admissionv1.ValidatingAdmissionPolicy, b []*admissionv1.ValidatingAdmissionPolicyBinding) {
			b[0].Spec.MatchResources.ObjectSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"skip": "no"}}
		}, "admission policy binding wardyn-adoption-pod-create narrows the objects it matches"},
		{"a binding with excludeResourceRules", func(_ []*admissionv1.ValidatingAdmissionPolicy, b []*admissionv1.ValidatingAdmissionPolicyBinding) {
			b[2].Spec.MatchResources.ExcludeResourceRules = []admissionv1.NamedRuleWithOperations{{}}
		}, "admission policy binding wardyn-adoption-pod-released excludes resources"},
		{"a binding with a paramRef", func(_ []*admissionv1.ValidatingAdmissionPolicy, b []*admissionv1.ValidatingAdmissionPolicyBinding) {
			b[0].Spec.ParamRef = &admissionv1.ParamRef{Name: "p"}
		}, "takes parameters (paramRef is set)"},
		{"a policy with a matchConstraints object selector", func(p []*admissionv1.ValidatingAdmissionPolicy, _ []*admissionv1.ValidatingAdmissionPolicyBinding) {
			p[0].Spec.MatchConstraints.ObjectSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"skip": "no"}}
		}, "admission policy wardyn-adoption-pod-create narrows the objects it matches"},
		{"a policy with a matchConstraints namespace selector", func(p []*admissionv1.ValidatingAdmissionPolicy, _ []*admissionv1.ValidatingAdmissionPolicyBinding) {
			p[0].Spec.MatchConstraints.NamespaceSelector = &metav1.LabelSelector{MatchLabels: map[string]string{"skip": "no"}}
		}, "narrows the namespaces it matches"},
		{"a policy with paramKind", func(p []*admissionv1.ValidatingAdmissionPolicy, _ []*admissionv1.ValidatingAdmissionPolicyBinding) {
			p[0].Spec.ParamKind = &admissionv1.ParamKind{APIVersion: "v1", Kind: "ConfigMap"}
		}, "admission policy wardyn-adoption-pod-create takes parameters (paramKind is set)"},
		{"a policy that matches more than the chart's rules passes", func(p []*admissionv1.ValidatingAdmissionPolicy, _ []*admissionv1.ValidatingAdmissionPolicyBinding) {
			p[0].Spec.MatchConstraints.ResourceRules = []admissionv1.NamedRuleWithOperations{{RuleWithOperations: admissionv1.RuleWithOperations{
				Operations: []admissionv1.OperationType{admissionv1.OperationAll},
				Rule:       admissionv1.Rule{APIGroups: []string{"*"}, APIVersions: []string{"*"}, Resources: []string{"*"}},
			}}}
			p[2].Spec.MatchConstraints.ResourceRules = []admissionv1.NamedRuleWithOperations{{RuleWithOperations: admissionv1.RuleWithOperations{
				Operations: []admissionv1.OperationType{admissionv1.Update, admissionv1.Create},
				Rule:       admissionv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"pods", "pods/*"}},
			}}}
		}, ""},
		{"a policy with no matchConstraints", func(p []*admissionv1.ValidatingAdmissionPolicy, _ []*admissionv1.ValidatingAdmissionPolicyBinding) {
			p[0].Spec.MatchConstraints = nil
		}, "admission policy wardyn-adoption-pod-create has no matchConstraints"},
		{"a policy with no rule for CREATE of pods", func(p []*admissionv1.ValidatingAdmissionPolicy, _ []*admissionv1.ValidatingAdmissionPolicyBinding) {
			p[0].Spec.MatchConstraints.ResourceRules[0].Operations = []admissionv1.OperationType{admissionv1.Update}
		}, "admission policy wardyn-adoption-pod-create does not match CREATE of pods"},
		{"a policy that drops pods/ephemeralcontainers", func(p []*admissionv1.ValidatingAdmissionPolicy, _ []*admissionv1.ValidatingAdmissionPolicyBinding) {
			p[2].Spec.MatchConstraints.ResourceRules[0].Resources = []string{"pods", "pods/status", "pods/resize"}
		}, "does not match UPDATE of pods/ephemeralcontainers"},
		{"a policy whose rule names objects", func(p []*admissionv1.ValidatingAdmissionPolicy, _ []*admissionv1.ValidatingAdmissionPolicyBinding) {
			p[1].Spec.MatchConstraints.ResourceRules[0].ResourceNames = []string{"one"}
		}, "does not match UPDATE of pods"},
		{"a policy that drops DELETE of the Cilium policy", func(p []*admissionv1.ValidatingAdmissionPolicy, _ []*admissionv1.ValidatingAdmissionPolicyBinding) {
			p[3].Spec.MatchConstraints.ResourceRules[1].Operations = []admissionv1.OperationType{admissionv1.Create, admissionv1.Update}
		}, "does not match DELETE of ciliumnetworkpolicies.cilium.io"},
		{"a policy that drops the Calico rule", func(p []*admissionv1.ValidatingAdmissionPolicy, _ []*admissionv1.ValidatingAdmissionPolicyBinding) {
			p[3].Spec.MatchConstraints.ResourceRules = p[3].Spec.MatchConstraints.ResourceRules[:2]
		}, "does not match CREATE of networkpolicies.crd.projectcalico.org"},
		{"a policy that matches a cluster-scoped rule only", func(p []*admissionv1.ValidatingAdmissionPolicy, _ []*admissionv1.ValidatingAdmissionPolicyBinding) {
			scope := admissionv1.ClusterScope
			p[0].Spec.MatchConstraints.ResourceRules[0].Scope = &scope
		}, "does not match CREATE of pods"},
		{"a policy with excludeResourceRules", func(p []*admissionv1.ValidatingAdmissionPolicy, _ []*admissionv1.ValidatingAdmissionPolicyBinding) {
			p[0].Spec.MatchConstraints.ExcludeResourceRules = []admissionv1.NamedRuleWithOperations{{}}
		}, "admission policy wardyn-adoption-pod-create excludes resources"},
		{"a policy with matchPolicy Exact", func(p []*admissionv1.ValidatingAdmissionPolicy, _ []*admissionv1.ValidatingAdmissionPolicyBinding) {
			p[0].Spec.MatchConstraints.MatchPolicy = matchPolicy(admissionv1.Exact)
		}, "admission policy wardyn-adoption-pod-create does not have matchPolicy Equivalent"},
		{"a policy with matchPolicy Equivalent passes", func(p []*admissionv1.ValidatingAdmissionPolicy, _ []*admissionv1.ValidatingAdmissionPolicyBinding) {
			p[0].Spec.MatchConstraints.MatchPolicy = matchPolicy(admissionv1.Equivalent)
		}, ""},
		{"a binding with resourceRules", func(_ []*admissionv1.ValidatingAdmissionPolicy, b []*admissionv1.ValidatingAdmissionPolicyBinding) {
			b[2].Spec.MatchResources.ResourceRules = []admissionv1.NamedRuleWithOperations{{RuleWithOperations: admissionv1.RuleWithOperations{
				Operations: []admissionv1.OperationType{admissionv1.Delete},
				Rule:       admissionv1.Rule{APIGroups: []string{""}, APIVersions: []string{"v1"}, Resources: []string{"pods"}},
			}}}
		}, "admission policy binding wardyn-adoption-pod-released narrows the resources it matches"},
		{"a binding with matchPolicy Exact", func(_ []*admissionv1.ValidatingAdmissionPolicy, b []*admissionv1.ValidatingAdmissionPolicyBinding) {
			b[3].Spec.MatchResources.MatchPolicy = matchPolicy(admissionv1.Exact)
		}, "admission policy binding wardyn-adoption-netpol does not have matchPolicy Equivalent"},
		{"a binding selector with a term the namespace's labels fail", func(_ []*admissionv1.ValidatingAdmissionPolicy, b []*admissionv1.ValidatingAdmissionPolicyBinding) {
			b[0].Spec.MatchResources.NamespaceSelector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
				{Key: labelNamespaceName, Operator: metav1.LabelSelectorOpIn, Values: []string{adoptionTestNS}},
				{Key: "team", Operator: metav1.LabelSelectorOpDoesNotExist}}}
		}, "admission policy binding wardyn-adoption-pod-create does not select namespace " + adoptionTestNS},
		{"a binding selector with a NotIn term that excludes the namespace", func(_ []*admissionv1.ValidatingAdmissionPolicy, b []*admissionv1.ValidatingAdmissionPolicyBinding) {
			b[1].Spec.MatchResources.NamespaceSelector = &metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
				{Key: "team", Operator: metav1.LabelSelectorOpNotIn, Values: []string{"payments"}}}}
		}, "admission policy binding wardyn-adoption-pod-ungate does not select namespace " + adoptionTestNS},
		{"a binding selector on a label the namespace carries passes", func(_ []*admissionv1.ValidatingAdmissionPolicy, b []*admissionv1.ValidatingAdmissionPolicyBinding) {
			b[1].Spec.MatchResources.NamespaceSelector = &metav1.LabelSelector{
				MatchLabels:      map[string]string{"team": "payments"},
				MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "env", Operator: metav1.LabelSelectorOpDoesNotExist}},
			}
		}, ""},
		{"the first wrong object is named", func(p []*admissionv1.ValidatingAdmissionPolicy, b []*admissionv1.ValidatingAdmissionPolicyBinding) {
			p[3].Spec.FailurePolicy = failurePolicy(admissionv1.Ignore)
			b[1].Spec.ValidationActions = []admissionv1.ValidationAction{admissionv1.Audit}
		}, "wardyn-adoption-pod-ungate does not have validationActions"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newRecheckCluster(t)
			installAccessReactor(c.cs, "", nil)
			d, _ := c.boot(t, Config{AdoptionNamespaces: []string{adoptionTestNS}, AdoptionPolicyPrefix: "wardyn"})
			if _, err := c.cs.CoreV1().Namespaces().Create(context.Background(), &corev1.Namespace{
				ObjectMeta: metav1.ObjectMeta{Name: adoptionTestNS, Labels: map[string]string{"team": "payments"}}}, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			pols, binds := adoptionPolicyObjects("wardyn", adoptionTestNS)
			tc.mutate(pols, binds)
			createAdoptionPolicies(t, c.cs, pols, binds)
			got := d.adoptionPolicies(context.Background(), adoptionTestNS)
			if tc.want == "" && got != "" || tc.want != "" && !strings.Contains(got, tc.want) {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestAdoptionAdmissionProbe(t *testing.T) {
	boot := func(t *testing.T) (*recheckCluster, *Driver) {
		c := newRecheckCluster(t)
		installAccessReactor(c.cs, "", nil)
		d, _ := c.boot(t, Config{AdoptionNamespaces: []string{adoptionTestNS}, AdoptionPolicyPrefix: "wardyn"})
		return c, d
	}
	ctx := context.Background()

	t.Run("a refusal with the policy's message passes, and the probe is a dry run of an ungated pod", func(t *testing.T) {
		c, d := boot(t)
		rec := c.refuseUngatedDryRun(msgAdoptionCreateRefused)
		if got := d.adoptionAdmissionProbe(ctx, adoptionTestNS); got != "" {
			t.Fatalf("got %q", got)
		}
		if len(rec.pods) != 1 {
			t.Fatalf("%d dry-run creates, want 1", len(rec.pods))
		}
		if dr := rec.opts[0].DryRun; len(dr) != 1 || dr[0] != metav1.DryRunAll {
			t.Fatalf("DryRun = %v, want [%s]", dr, metav1.DryRunAll)
		}
		p := rec.pods[0]
		if p.Namespace != adoptionTestNS || !strings.HasPrefix(p.Name, adoptionProbePrefix) {
			t.Fatalf("pod %s/%s", p.Namespace, p.Name)
		}
		if _, err := uuid.Parse(p.Labels[labelRun]); err != nil || p.Labels[labelManaged] != "true" || p.Labels[labelComponent] != componentAdopted {
			t.Fatalf("labels %v", p.Labels)
		}
		if len(p.Spec.SchedulingGates) != 0 {
			t.Fatalf("the probe pod carries a gate: %v", p.Spec.SchedulingGates)
		}
		if len(p.Spec.Containers) != 1 || p.Spec.Containers[0].Image != d.cfg.ProxyImage {
			t.Fatalf("containers %+v", p.Spec.Containers)
		}
		sc := p.Spec.Containers[0].SecurityContext
		if sc == nil || sc.RunAsNonRoot == nil || !*sc.RunAsNonRoot || sc.SeccompProfile == nil || sc.AllowPrivilegeEscalation == nil || *sc.AllowPrivilegeEscalation {
			t.Fatalf("the probe pod does not meet Pod Security restricted: %+v", sc)
		}
		if pods, err := c.cs.CoreV1().Pods(adoptionTestNS).List(ctx, metav1.ListOptions{}); err != nil || len(pods.Items) != 0 {
			t.Fatalf("the probe left pods behind: %v %v", err, pods)
		}
	})

	t.Run("a refusal with another message fails", func(t *testing.T) {
		c, d := boot(t)
		c.refuseUngatedDryRun(`pods "x" is forbidden: violates PodSecurity "restricted:latest"`)
		got := d.adoptionAdmissionProbe(ctx, adoptionTestNS)
		if !strings.Contains(got, "the probe pod was refused for another reason:") || !strings.Contains(got, "PodSecurity") {
			t.Fatalf("got %q", got)
		}
	})

	t.Run("an accepted dry run fails", func(t *testing.T) {
		c, d := boot(t)
		c.answerDryRun(func(p *corev1.Pod) (runtime.Object, error) { return p, nil })
		if got := d.adoptionAdmissionProbe(ctx, adoptionTestNS); got != "the namespace's admission policy did not refuse an ungated pod" {
			t.Fatalf("got %q", got)
		}
	})
}

func TestAdoptionCanaryVerdicts(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name         string
		a, b         int32 // exit codes of phase A (runs namespace) and phase B (governed namespace)
		bNotRunning  bool
		want         canaryVerdict
		wantPods     int32
		wantPodsInNS int // canary pods created in the governed namespace
	}{
		{"A exit 0, B exit 1 is enforced", 0, 1, false, canaryEnforced, 2, 1},
		{"A exit 0, B exit 0 is unenforced", 0, 0, false, canaryUnenforced, 2, 1},
		{"A exit 1 is indeterminate", 1, 1, false, canaryIndeterminate, 1, 0},
		{"B exit 2 is indeterminate", 0, 2, false, canaryIndeterminate, 2, 1},
		{"B not running is indeterminate", 0, 1, true, canaryIndeterminate, 2, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newRecheckCluster(t)
			installAccessReactor(c.cs, "", nil)
			d, _ := c.boot(t, Config{AdoptionNamespaces: []string{adoptionTestNS}, AdoptionPolicyPrefix: "wardyn"})
			c.only.Store(testNamespace, [2]int32{tc.a, tc.a})
			c.only.Store(adoptionTestNS, [2]int32{tc.b, tc.b})
			if tc.bNotRunning {
				c.cs.PrependReactor("get", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
					name := a.(clienttesting.GetAction).GetName()
					if a.GetNamespace() != adoptionTestNS || !strings.HasPrefix(name, "wardyn-egress-canary-") {
						return false, nil, nil
					}
					return true, &corev1.Pod{
						ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: adoptionTestNS},
						Status: corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{
							Name:  canaryContainerName,
							State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}},
						}}},
					}, nil
				})
			}
			before := c.pods.Load()
			got, err := d.adoptionCanary(ctx, adoptionTestNS)
			if got != tc.want {
				t.Fatalf("verdict %v (err %v), want %v", got, err, tc.want)
			}
			if tc.want == canaryIndeterminate && !errors.Is(err, errCanaryIndeterminate) {
				t.Fatalf("an indeterminate verdict must carry errCanaryIndeterminate, got %v", err)
			}
			if tc.want != canaryIndeterminate && err != nil {
				t.Fatalf("a definite verdict carries no error, got %v", err)
			}
			if n := c.pods.Load() - before; n != tc.wantPods {
				t.Fatalf("%d canary pods made, want %d", n, tc.wantPods)
			}
			inNS := 0
			for _, a := range c.cs.Actions() {
				if a.GetNamespace() != adoptionTestNS {
					continue
				}
				switch a.GetResource().Resource {
				case "pods":
					if a.GetVerb() == "create" && strings.HasPrefix(a.(clienttesting.CreateAction).GetObject().(*corev1.Pod).Name, "wardyn-egress-canary-") {
						inNS++
					}
				case "networkpolicies":
					if a.GetVerb() == "create" {
						t.Fatalf("the canary made its own NetworkPolicy in the governed namespace")
					}
				}
			}
			if inNS != tc.wantPodsInNS {
				t.Fatalf("%d canary pods in the governed namespace, want %d", inNS, tc.wantPodsInNS)
			}
		})
	}
}

func TestAdoptionProofsStaleCanary(t *testing.T) {
	ctx := context.Background()
	r := newAdoptionRig(t, restricted())
	if got := r.d.adoptionProofs(ctx, adoptionTestNS); got != "" {
		t.Fatalf("a fresh enforced verdict: %q", got)
	}
	*r.clock = r.clock.Add(2 * canaryRecheckInterval)
	if got := r.d.adoptionProofs(ctx, adoptionTestNS); got != "" {
		t.Fatalf("a verdict of exactly twice the interval must stand: %q", got)
	}
	*r.clock = r.clock.Add(time.Second)
	if got := r.d.adoptionProofs(ctx, adoptionTestNS); !strings.Contains(got, "NetworkPolicy enforcement in the namespace is not proven") {
		t.Fatalf("an enforced verdict older than 20 minutes must fail, got %q", got)
	}

	for _, tc := range []struct {
		verdict canaryVerdict
		want    string
	}{
		{canaryUnenforced, "(not enforced)"},
		{canaryIndeterminate, "(indeterminate)"},
	} {
		r.storeCanary(adoptionTestNS, tc.verdict)
		if got := r.d.adoptionProofs(ctx, adoptionTestNS); !strings.Contains(got, tc.want) {
			t.Fatalf("verdict %v: got %q, want it to contain %q", tc.verdict, got, tc.want)
		}
	}
	r.storeCanary(adoptionTestNS, canaryEnforced)
	if got := r.d.adoptionProofs(ctx, adoptionTestNS); got != "" {
		t.Fatalf("a fresh enforced verdict again: %q", got)
	}
}

// TestAdoptionReadinessPassDoesNotRunCanary: a readiness pass with no stored verdict answers "not yet checked"
// inside its bound and makes no canary pod; the canary run stores its verdict on its own, and the next pass reads it.
func TestAdoptionReadinessPassDoesNotRunCanary(t *testing.T) {
	ctx := context.Background()
	r := newUnprovenAdoptionRig(t, restricted())
	r.c.only.Store(adoptionTestNS, [2]int32{1, 1})
	before := r.c.pods.Load()

	start := time.Now()
	got := r.d.checkAdoptionNamespace(ctx, adoptionTestNS)
	if elapsed := time.Since(start); elapsed >= adoptionCheckBound {
		t.Fatalf("the pass took %v, over its %v bound", elapsed, adoptionCheckBound)
	}
	if !strings.Contains(got, "not proven (not yet checked)") {
		t.Fatalf("got %q", got)
	}
	if n := r.c.pods.Load() - before; n != 0 {
		t.Fatalf("the readiness pass made %d canary pods", n)
	}

	r.d.checkAdoptionCanary(ctx, adoptionTestNS)
	if n := r.c.pods.Load() - before; n != 2 {
		t.Fatalf("the canary run made %d pods, want 2", n)
	}
	if got := r.d.checkAdoptionNamespace(ctx, adoptionTestNS); got != "" {
		t.Fatalf("after the canary stored its verdict: %q", got)
	}
}

// TestAdoptionRecheckRunsCanaryApart: the loop started with the readiness loop runs the canary on its own, so a
// namespace becomes ready without any readiness pass waiting on a pod; Close ends both.
func TestAdoptionRecheckRunsCanaryApart(t *testing.T) {
	r := newUnprovenAdoptionRig(t, restricted())
	r.c.only.Store(adoptionTestNS, [2]int32{1, 1})
	old := adoptionRecheckTTL
	adoptionRecheckTTL = 20 * time.Millisecond
	t.Cleanup(func() { adoptionRecheckTTL = old })

	r.d.startAdoptionRecheck()
	deadline := time.Now().Add(30 * time.Second)
	for {
		if ready, _ := r.d.adoptionReady(adoptionTestNS); ready {
			break
		}
		if time.Now().After(deadline) {
			_ = r.d.Close()
			ready, why := r.d.adoptionReady(adoptionTestNS)
			t.Fatalf("the namespace never became ready: ready=%v why=%q", ready, why)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := r.d.Close(); err != nil {
		t.Fatal(err)
	}
}
