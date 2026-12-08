// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	authzv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clienttesting "k8s.io/client-go/testing"
)

const adoptionTestNS = "team-a"

func TestCheckAdoptionConfigRefusals(t *testing.T) {
	good := func() Config {
		return Config{Namespaces: []string{"runs"}, AdoptionNamespaces: []string{"team-a", "team-b"}, AdoptionPolicyPrefix: "wardyn"}
	}
	for _, tc := range []struct {
		name string
		mod  func(*Config)
		want string // "" passes
	}{
		{"empty list passes", func(c *Config) { c.AdoptionNamespaces, c.AdoptionPolicyPrefix = nil, "" }, ""},
		{"empty list ignores the other switches", func(c *Config) {
			c.AdoptionNamespaces, c.AdoptionPolicyPrefix, c.AllowUnenforcedNetPol, c.RunnerID = nil, "", true, "r1"
		}, ""},
		{"good list passes", func(c *Config) {}, ""},
		{"not a label: upper case", func(c *Config) { c.AdoptionNamespaces = []string{"Team-A"} }, "is not a namespace name"},
		{"not a label: dot", func(c *Config) { c.AdoptionNamespaces = []string{"team.a"} }, "is not a namespace name"},
		{"not a label: too long", func(c *Config) { c.AdoptionNamespaces = []string{strings.Repeat("a", 64)} }, "is not a namespace name"},
		{"duplicate", func(c *Config) { c.AdoptionNamespaces = []string{"team-a", "team-b", "team-a"} }, "twice"},
		{"also a runs namespace", func(c *Config) { c.AdoptionNamespaces = []string{"team-a", "runs"} }, "also a runs namespace"},
		{"also wardynd's own namespace", func(c *Config) {
			c.ControlPlanePeer = &ControlPlanePeer{Namespace: "team-b", PodLabels: map[string]string{"app": "wardynd"}}
		}, "wardynd's own namespace"},
		{"wardynd's own namespace is not a governed one", func(c *Config) {
			c.ControlPlanePeer = &ControlPlanePeer{Namespace: "wardyn", PodLabels: map[string]string{"app": "wardynd"}}
		}, ""},
		{"no policy prefix", func(c *Config) { c.AdoptionPolicyPrefix = "" }, "WARDYN_K8S_ADOPTION_POLICY_PREFIX"},
		{"unenforced netpol allowed", func(c *Config) { c.AllowUnenforcedNetPol = true }, "WARDYN_K8S_ALLOW_UNENFORCED_NETPOL"},
		{"ambient default deny acknowledged", func(c *Config) { c.AckAmbientDefaultDeny = true }, "WARDYN_K8S_ACK_AMBIENT_DEFAULT_DENY"},
		{"runner mode", func(c *Config) { c.RunnerID = "runner-1" }, "wardyn-runnerd"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := good()
			tc.mod(&cfg)
			err := checkAdoptionConfig(cfg)
			if tc.want == "" {
				if err != nil {
					t.Fatalf("want no refusal, got %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "refusing to boot") {
				t.Fatalf("want a boot refusal containing %q, got %v", tc.want, err)
			}
		})
	}
}

func TestSplitAdoptionNamespaces(t *testing.T) {
	got := splitAdoptionNamespaces(" team-b, ,team-a,, team-b ")
	if want := []string{"team-b", "team-a", "team-b"}; strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("got %v want %v", got, want)
	}
	if got := splitAdoptionNamespaces(" , "); len(got) != 0 {
		t.Fatalf("empties must drop, got %v", got)
	}
}

// TestAdoptionBootRefusesUnenforcedNetPol: either NetworkPolicy override beside a governed list is refused by the
// static check, before any canary pod is made. The refusal for a not-enforced verdict in newWithClient is defence in
// depth: no test seam reaches it, since an unenforced canary verdict already refuses boot without the override, and the
// overrides are refused first here.
func TestAdoptionBootRefusesUnenforcedNetPol(t *testing.T) {
	for name, mod := range map[string]func(*Config){
		"allow unenforced": func(c *Config) { c.AllowUnenforcedNetPol = true },
		"ack ambient":      func(c *Config) { c.AckAmbientDefaultDeny = true },
	} {
		t.Run(name, func(t *testing.T) {
			c := newRecheckCluster(t)
			installAccessReactor(c.cs, "", nil)
			cfg := Config{Namespaces: []string{testNamespace}, ProxyImage: "wardyn/wardyn-proxy:test",
				AdoptionNamespaces: []string{adoptionTestNS}, AdoptionPolicyPrefix: "wardyn"}
			mod(&cfg)
			if _, err := newWithClient(context.Background(), c.cs, testRestConfig(), cfg); err == nil || !strings.Contains(err.Error(), "WARDYN_K8S_ADOPTION_NAMESPACES") {
				t.Fatalf("want an adoption refusal, got %v", err)
			}
			if n := c.pods.Load(); n != 0 {
				t.Fatalf("%d canary pods were made before the refusal", n)
			}
		})
	}
}

func TestAdoptionBootRefusesMissingVerb(t *testing.T) {
	cfg := Config{Namespaces: []string{testNamespace}, ProxyImage: "wardyn/wardyn-proxy:test",
		AdoptionNamespaces: []string{"team-a", "team-b"}, AdoptionPolicyPrefix: "wardyn"}

	denyIn := func(c *recheckCluster, ns, verb, resource string) {
		c.cs.PrependReactor("create", "selfsubjectaccessreviews", func(a clienttesting.Action) (bool, runtime.Object, error) {
			in := a.(clienttesting.CreateAction).GetObject().(*authzv1.SelfSubjectAccessReview).DeepCopy()
			ra := in.Spec.ResourceAttributes
			in.Status.Allowed = !(ra.Namespace == ns && ra.Verb == verb && ra.Resource == resource)
			return true, in, nil
		})
	}

	t.Run("denied verb names the verb and namespace", func(t *testing.T) {
		c := newRecheckCluster(t)
		denyIn(c, "team-b", "deletecollection", "configmaps")
		_, err := newWithClient(context.Background(), c.cs, testRestConfig(), cfg)
		if err == nil {
			t.Fatal("boot succeeded without deletecollection on configmaps in team-b")
		}
		for _, want := range []string{"deletecollection", "configmaps", `"team-b"`} {
			if !strings.Contains(err.Error(), want) {
				t.Fatalf("refusal %q does not name %q", err, want)
			}
		}
	})

	t.Run("a cluster-scoped read is held to the chart's names", func(t *testing.T) {
		c := newRecheckCluster(t)
		c.cs.PrependReactor("create", "selfsubjectaccessreviews", func(a clienttesting.Action) (bool, runtime.Object, error) {
			in := a.(clienttesting.CreateAction).GetObject().(*authzv1.SelfSubjectAccessReview).DeepCopy()
			ra := in.Spec.ResourceAttributes
			in.Status.Allowed = !(ra.Resource == "validatingadmissionpolicies" && ra.Name == "wardyn-adoption-netpol")
			return true, in, nil
		})
		_, err := newWithClient(context.Background(), c.cs, testRestConfig(), cfg)
		if err == nil || !strings.Contains(err.Error(), "validatingadmissionpolicies.admissionregistration.k8s.io") || !strings.Contains(err.Error(), "wardyn-adoption-netpol") {
			t.Fatalf("want a refusal naming the policy, got %v", err)
		}
	})

	t.Run("a review that fails refuses", func(t *testing.T) {
		c := newRecheckCluster(t)
		installAccessReactor(c.cs, "", context.DeadlineExceeded)
		if _, err := newWithClient(context.Background(), c.cs, testRestConfig(), cfg); err == nil || !strings.Contains(err.Error(), "could not review") {
			t.Fatalf("want a review failure, got %v", err)
		}
	})

	t.Run("every verb held boots, and the namespaces are not ready until read", func(t *testing.T) {
		c := newRecheckCluster(t)
		installAccessReactor(c.cs, "", nil)
		d, err := newWithClient(context.Background(), c.cs, testRestConfig(), cfg)
		if err != nil {
			t.Fatalf("boot: %v", err)
		}
		for _, ns := range cfg.AdoptionNamespaces {
			if ready, why := d.adoptionReady(ns); ready || why != adoptionNotChecked {
				t.Fatalf("%s before any read: ready=%v why=%q", ns, ready, why)
			}
		}
	})
}

// adoptionRig is a driver on a recheckCluster with one governed namespace, adoptionTestNS.
type adoptionRig struct {
	c     *recheckCluster
	d     *Driver
	clock *time.Time
}

// newUnprovenAdoptionRig is a rig whose admission policies and bindings are in place and whose dry-run create is
// refused as the chart's policy refuses it, but whose egress canary has not run.
func newUnprovenAdoptionRig(t *testing.T, nsLabels map[string]string) *adoptionRig {
	t.Helper()
	c := newRecheckCluster(t)
	installAccessReactor(c.cs, "", nil)
	d, clock := c.boot(t, Config{AdoptionNamespaces: []string{adoptionTestNS}, AdoptionPolicyPrefix: "wardyn"})
	if _, err := c.cs.CoreV1().Namespaces().Create(context.Background(),
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: adoptionTestNS, Labels: nsLabels}}, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	installAdoptionPolicies(t, c.cs, "wardyn", adoptionTestNS)
	c.refuseUngatedDryRun(msgAdoptionCreateRefused)
	return &adoptionRig{c: c, d: d, clock: clock}
}

// newAdoptionRig is newUnprovenAdoptionRig with an enforced egress canary verdict stored as of now.
func newAdoptionRig(t *testing.T, nsLabels map[string]string) *adoptionRig {
	t.Helper()
	r := newUnprovenAdoptionRig(t, nsLabels)
	r.storeCanary(adoptionTestNS, canaryEnforced)
	return r
}

func restricted() map[string]string { return map[string]string{labelPSSEnforce: "restricted"} }

func (r *adoptionRig) addNetPol(t *testing.T, np *networkingv1.NetworkPolicy) {
	t.Helper()
	np.Namespace = adoptionTestNS
	if _, err := r.c.cs.NetworkingV1().NetworkPolicies(adoptionTestNS).Create(context.Background(), np, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func (r *adoptionRig) addPod(t *testing.T, name string, labels map[string]string) {
	t.Helper()
	p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: adoptionTestNS, Labels: labels}}
	if _, err := r.c.cs.CoreV1().Pods(adoptionTestNS).Create(context.Background(), p, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
}

// wardynAdoptedNetPol is the policy Wardyn writes for a run, as a test fixture.
func (r *adoptionRig) wardynAdoptedNetPol(id uuid.UUID) *networkingv1.NetworkPolicy {
	return &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{Name: adoptedNetPolName(id), Labels: wardynLabels(id, componentAdopted, nil)},
		Spec:       adoptedNetPolSpec(id, r.d.cfg.Namespaces[0]),
	}
}

func TestCheckAdoptionNamespace(t *testing.T) {
	id := uuid.MustParse("11111111-2222-4333-8444-555555555555")
	ctx := context.Background()

	for _, tc := range []struct {
		name   string
		labels map[string]string
		setup  func(*testing.T, *adoptionRig)
		want   string // "" passes
	}{
		{"all good", restricted(), nil, ""},
		{"all good with enforce-version latest", map[string]string{labelPSSEnforce: "restricted", labelPSSEnforceVersion: "latest"}, nil, ""},
		{"not labelled", nil, nil, labelPSSEnforce + "=restricted"},
		{"baseline", map[string]string{labelPSSEnforce: "baseline"}, nil, labelPSSEnforce + "=restricted"},
		{"enforce-version pinned", map[string]string{labelPSSEnforce: "restricted", labelPSSEnforceVersion: "v1.28"}, nil, labelPSSEnforceVersion},
		{"default-deny changed", restricted(), func(t *testing.T, r *adoptionRig) {
			np := adoptionDefaultDeny(adoptionTestNS)
			np.Spec.Egress = []networkingv1.NetworkPolicyEgressRule{{}}
			r.addNetPol(t, np)
		}, "the default-deny NetworkPolicy was changed"},
		{"default-deny narrowed to a label", restricted(), func(t *testing.T, r *adoptionRig) {
			np := adoptionDefaultDeny(adoptionTestNS)
			np.Spec.PodSelector = metav1.LabelSelector{MatchLabels: map[string]string{"app": "x"}}
			r.addNetPol(t, np)
		}, "the default-deny NetworkPolicy was changed"},
		{"foreign NetworkPolicy", restricted(), func(t *testing.T, r *adoptionRig) {
			r.addNetPol(t, &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: "allow-all"}})
		}, "NetworkPolicy allow-all is not one Wardyn wrote"},
		{"run policy Wardyn wrote", restricted(), func(t *testing.T, r *adoptionRig) {
			r.addNetPol(t, r.wardynAdoptedNetPol(id))
		}, ""},
		{"run policy with egress to anywhere", restricted(), func(t *testing.T, r *adoptionRig) {
			np := r.wardynAdoptedNetPol(id)
			np.Spec.Egress = append(np.Spec.Egress, networkingv1.NetworkPolicyEgressRule{
				To: []networkingv1.NetworkPolicyPeer{{IPBlock: &networkingv1.IPBlock{CIDR: "0.0.0.0/0"}}}})
			r.addNetPol(t, np)
		}, "NetworkPolicy " + adoptedNetPolName(id) + " is not one Wardyn wrote"},
		{"run policy with an ingress rule", restricted(), func(t *testing.T, r *adoptionRig) {
			np := r.wardynAdoptedNetPol(id)
			np.Spec.Ingress = []networkingv1.NetworkPolicyIngressRule{{}}
			r.addNetPol(t, np)
		}, "NetworkPolicy " + adoptedNetPolName(id) + " is not one Wardyn wrote"},
		{"run policy with a suffix that is not a UUID", restricted(), func(t *testing.T, r *adoptionRig) {
			np := r.wardynAdoptedNetPol(id)
			np.Name = adoptedNetPolPrefix + "not-a-uuid"
			r.addNetPol(t, np)
		}, "NetworkPolicy " + adoptedNetPolPrefix + "not-a-uuid is not one Wardyn wrote"},
		{"run policy with the wrong pod selector", restricted(), func(t *testing.T, r *adoptionRig) {
			np := r.wardynAdoptedNetPol(id)
			np.Spec.PodSelector = metav1.LabelSelector{}
			r.addNetPol(t, np)
		}, "NetworkPolicy " + adoptedNetPolName(id) + " is not one Wardyn wrote"},
		{"run policy that names another run's pod", restricted(), func(t *testing.T, r *adoptionRig) {
			np := r.wardynAdoptedNetPol(id)
			np.Spec.PodSelector = metav1.LabelSelector{MatchLabels: wardynLabels(uuid.New(), componentAdopted, nil)}
			r.addNetPol(t, np)
		}, "NetworkPolicy " + adoptedNetPolName(id) + " is not one Wardyn wrote"},
		{"run policy without its labels", restricted(), func(t *testing.T, r *adoptionRig) {
			np := r.wardynAdoptedNetPol(id)
			np.Labels = nil
			r.addNetPol(t, np)
		}, "NetworkPolicy " + adoptedNetPolName(id) + " is not one Wardyn wrote"},
		{"foreign pod", restricted(), func(t *testing.T, r *adoptionRig) {
			r.addPod(t, "web", map[string]string{labelComponent: componentAgent})
		}, "pod web is not a governed pod"},
		{"pod with no component label", restricted(), func(t *testing.T, r *adoptionRig) {
			r.addPod(t, "bare", map[string]string{"app": "x"})
		}, "pod bare carries no " + labelComponent + " label"},
		{"canary pod passes", restricted(), func(t *testing.T, r *adoptionRig) {
			r.addPod(t, "wardyn-egress-canary-x", map[string]string{labelComponent: componentCanary})
		}, ""},
		{"governed pod passes", restricted(), func(t *testing.T, r *adoptionRig) {
			r.addPod(t, "mine", wardynLabels(id, componentAdopted, nil))
		}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newAdoptionRig(t, tc.labels)
			if tc.setup != nil {
				tc.setup(t, r)
			}
			got := r.d.checkAdoptionNamespace(ctx, adoptionTestNS)
			if tc.want == "" && got != "" || tc.want != "" && !strings.Contains(got, tc.want) {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}

	t.Run("a missing default-deny is created, then passes, and is never updated", func(t *testing.T) {
		r := newAdoptionRig(t, restricted())
		if got := r.d.checkAdoptionNamespace(ctx, adoptionTestNS); got != "" {
			t.Fatalf("first check: %q", got)
		}
		np, err := r.c.cs.NetworkingV1().NetworkPolicies(adoptionTestNS).Get(ctx, adoptionDefaultDenyName, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("default-deny was not created: %v", err)
		}
		if np.Labels[labelManaged] != "true" || np.Labels[labelComponent] != componentAdoption || !isAdoptionDefaultDeny(np.Spec) {
			t.Fatalf("default-deny is wrong: labels %v spec %+v", np.Labels, np.Spec)
		}
		if got := r.d.checkAdoptionNamespace(ctx, adoptionTestNS); got != "" {
			t.Fatalf("second check: %q", got)
		}
		for _, a := range r.c.cs.Actions() {
			if a.GetResource().Resource == "networkpolicies" && a.GetVerb() == "update" {
				t.Fatal("the default-deny was updated")
			}
		}
	})

	t.Run("a changed default-deny is left as found", func(t *testing.T) {
		r := newAdoptionRig(t, restricted())
		np := adoptionDefaultDeny(adoptionTestNS)
		np.Spec.Egress = []networkingv1.NetworkPolicyEgressRule{{}}
		r.addNetPol(t, np)
		_ = r.d.checkAdoptionNamespace(ctx, adoptionTestNS)
		got, err := r.c.cs.NetworkingV1().NetworkPolicies(adoptionTestNS).Get(ctx, adoptionDefaultDenyName, metav1.GetOptions{})
		if err != nil || len(got.Spec.Egress) != 1 {
			t.Fatalf("the changed policy was rewritten: %v %+v", err, got)
		}
	})
}

func TestAdoptionReadinessStale(t *testing.T) {
	r := newAdoptionRig(t, restricted())
	ctx := context.Background()

	if ready, why := r.d.adoptionReady(adoptionTestNS); ready || why != adoptionNotChecked {
		t.Fatalf("before any read: ready=%v why=%q", ready, why)
	}
	r.d.refreshAdoptionNamespace(ctx, adoptionTestNS)
	if ready, why := r.d.adoptionReady(adoptionTestNS); !ready || why != "" {
		t.Fatalf("after a good read: ready=%v why=%q", ready, why)
	}
	*r.clock = r.clock.Add(adoptionStale - time.Second)
	if ready, _ := r.d.adoptionReady(adoptionTestNS); !ready {
		t.Fatal("an answer inside the stale window must stand")
	}
	*r.clock = r.clock.Add(2 * time.Second)
	if ready, why := r.d.adoptionReady(adoptionTestNS); ready || why != adoptionNotChecked {
		t.Fatalf("an answer older than %v: ready=%v why=%q", adoptionStale, ready, why)
	}
	if ready, why := r.d.adoptionReady("other"); ready || why != adoptionNotChecked {
		t.Fatalf("a namespace not governed: ready=%v why=%q", ready, why)
	}

	// A refusal is stored with its reason, and a fresh read replaces a stale answer.
	if _, err := r.c.cs.CoreV1().Namespaces().Update(ctx,
		&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: adoptionTestNS, Labels: map[string]string{labelPSSEnforce: "baseline"}}}, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	r.d.refreshAdoptionNamespace(ctx, adoptionTestNS)
	if ready, why := r.d.adoptionReady(adoptionTestNS); ready || !strings.Contains(why, "restricted") {
		t.Fatalf("after a refused read: ready=%v why=%q", ready, why)
	}
}
