// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// extraTestSpec is a spec with a shared extra between two proxied ones, so an extra's index is not its place among
// the proxied.
func extraTestSpec(runID uuid.UUID) runner.SandboxSpec {
	return runner.SandboxSpec{
		RunID: runID,
		Containers: []runner.ExtraContainer{
			{Name: "db", Image: "postgres:16", Ports: []int{5432, 8080}, Network: types.ExtraNetworkProxied},
			{Name: "cache", Image: "redis:7", Ports: []int{6379}},
			{Name: "api", Image: "api:1", Ports: []int{8080, 9090}, Network: types.ExtraNetworkProxied},
		},
	}
}

func portNumbers(ps []networkingv1.NetworkPolicyPort) []int32 {
	var out []int32
	for _, p := range ps {
		out = append(out, p.Port.IntVal)
	}
	return out
}

func TestExtraNetPolShape(t *testing.T) {
	runID := uuid.New()
	spec := extraTestSpec(runID)
	extraSel := wardynLabels(runID, componentExtra, nil)
	proxySel := wardynLabels(runID, componentProxy, nil)
	declared := []int32{5432, 8080, 9090} // each declared port of a proxied extra once; the shared extra's is left out
	wantTypes := []networkingv1.PolicyType{networkingv1.PolicyTypeIngress, networkingv1.PolicyTypeEgress}

	pod := extraNetPol(testNamespace, spec)
	if pod.Name != extraNetPolName(runID) || !slices.Equal(pod.Spec.PolicyTypes, wantTypes) {
		t.Errorf("extra pod policy %s types %v", pod.Name, pod.Spec.PolicyTypes)
	}
	if pod.Labels[labelComponent] != componentExtra || pod.Labels[labelRun] != runID.String() {
		t.Errorf("extra pod policy labels %v", pod.Labels)
	}
	if !labelsEqual(pod.Spec.PodSelector.MatchLabels, extraSel) {
		t.Errorf("extra pod policy selects %v, want the run's extra pods %v", pod.Spec.PodSelector.MatchLabels, extraSel)
	}
	if len(pod.Spec.Ingress) != 1 || len(pod.Spec.Ingress[0].From) != 1 || !labelsEqual(pod.Spec.Ingress[0].From[0].PodSelector.MatchLabels, proxySel) ||
		!slices.Equal(portNumbers(pod.Spec.Ingress[0].Ports), declared) {
		t.Errorf("extra pod policy ingress %+v, want the run's proxy pod on %v", pod.Spec.Ingress, declared)
	}
	if len(pod.Spec.Egress) != 1 || len(pod.Spec.Egress[0].To) != 1 || !labelsEqual(pod.Spec.Egress[0].To[0].PodSelector.MatchLabels, proxySel) ||
		!slices.Equal(portNumbers(pod.Spec.Egress[0].Ports), portNumbers(agentToProxyPorts())) {
		t.Errorf("extra pod policy egress %+v, want the run's proxy pod on the agent-to-proxy ports", pod.Spec.Egress)
	}

	link := extraLinkNetPol(testNamespace, spec)
	if link.Name != extraLinkNetPolName(runID) || link.Name == pod.Name || !slices.Equal(link.Spec.PolicyTypes, wantTypes) {
		t.Errorf("link policy %s types %v", link.Name, link.Spec.PolicyTypes)
	}
	if link.Labels[labelComponent] != componentExtra || !labelsEqual(link.Spec.PodSelector.MatchLabels, proxySel) {
		t.Errorf("link policy labels %v selects %v, want the run's proxy pod", link.Labels, link.Spec.PodSelector.MatchLabels)
	}
	if len(link.Spec.Ingress) != 1 || len(link.Spec.Ingress[0].From) != 1 || !labelsEqual(link.Spec.Ingress[0].From[0].PodSelector.MatchLabels, extraSel) ||
		!slices.Equal(portNumbers(link.Spec.Ingress[0].Ports), portNumbers(agentToProxyPorts())) {
		t.Errorf("link policy ingress %+v, want the run's extra pods on the agent-to-proxy ports", link.Spec.Ingress)
	}
	if len(link.Spec.Egress) != 1 || len(link.Spec.Egress[0].To) != 1 || !labelsEqual(link.Spec.Egress[0].To[0].PodSelector.MatchLabels, extraSel) ||
		!slices.Equal(portNumbers(link.Spec.Egress[0].Ports), declared) {
		t.Errorf("link policy egress %+v, want the run's extra pods on %v", link.Spec.Egress, declared)
	}
}

func labelsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func TestExtraObjectNames(t *testing.T) {
	runID := uuid.New()
	if got, want := extraSvcName(runID, 3), "wardyn-proxy-svc-"+runID.String()+"-x3"; got != want {
		t.Errorf("Service name %q, want %q", got, want)
	}
	if got := extraPodName(runID, 2); got != "wardyn-extra-"+runID.String()+"-2" {
		t.Errorf("pod name %q", got)
	}
	// The longest of them fits a Service's 63 characters.
	if n := len(extraSvcName(runID, extraServiceMax-1)); n > 63 {
		t.Errorf("Service name is %d characters, over 63", n)
	}
}

func TestReserveExtraRoutesCreatesPoliciesBeforeServices(t *testing.T) {
	d, cs, f := newMCPTestDriver(t, Config{})
	runID := uuid.New()
	spec := extraTestSpec(runID)
	f.svcIP[extraSvcName(runID, 0)] = "10.96.40.1"
	f.svcIP[extraSvcName(runID, 2)] = "10.96.40.2"
	routes, err := d.ReserveExtraRoutes(context.Background(), "", spec)
	if err != nil {
		t.Fatal(err)
	}
	if len(routes) != 2 || routes[0].Name != "db" || routes[0].Addr != "10.96.40.1" || !slices.Equal(routes[0].Ports, []int{5432, 8080}) ||
		routes[1].Name != "api" || routes[1].Addr != "10.96.40.2" || !slices.Equal(routes[1].Ports, []int{8080, 9090}) {
		t.Fatalf("routes %+v, want db then api, each at its Service's address with its declared ports", routes)
	}
	acts := mcpActions(cs)
	last := -1
	for _, o := range []struct{ res, name string }{
		{"networkpolicies", extraNetPolName(runID)}, {"networkpolicies", extraLinkNetPolName(runID)},
		{"services", extraSvcName(runID, 0)}, {"services", extraSvcName(runID, 2)},
	} {
		i := mcpIndex(acts, "create", o.res, o.name)
		if i <= last {
			t.Fatalf("create %s %s at %d, want it after %d; actions %v", o.res, o.name, i, last, acts)
		}
		last = i
	}
	if n := mcpCount(acts, "create", "services", ""); n != 2 {
		t.Errorf("%d Services created, want one per proxied extra", n)
	}
	for _, a := range acts {
		if a.res == "pods" && a.verb != "list" && a.verb != "watch" {
			t.Errorf("a reserve made a pod: %v", a)
		}
	}
	svc, err := cs.CoreV1().Services(testNamespace).Get(context.Background(), extraSvcName(runID, 0), metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if svc.Spec.Type != corev1.ServiceTypeClusterIP || len(svc.Spec.Selector) != 0 || len(svc.Spec.Ports) != 2 ||
		svc.Spec.Ports[0].Name != "p5432" || svc.Spec.Ports[0].Port != 5432 || svc.Spec.Ports[0].TargetPort.IntVal != 5432 || svc.Spec.Ports[0].Protocol != corev1.ProtocolTCP {
		t.Errorf("Service spec %+v, want ClusterIP, no selector, a TCP port p<port> to the same number", svc.Spec)
	}
	if svc.Labels[labelRun] != runID.String() || svc.Labels[labelComponent] != componentExtra || svc.Labels[labelManaged] != "true" {
		t.Errorf("Service labels %v", svc.Labels)
	}
}

func TestReserveExtraRoutesIsRepeatable(t *testing.T) {
	d, cs, f := newMCPTestDriver(t, Config{})
	runID := uuid.New()
	spec := extraTestSpec(runID)
	f.svcIP[extraSvcName(runID, 0)] = "10.96.40.1"
	f.svcIP[extraSvcName(runID, 2)] = "10.96.40.2"
	first, err := d.ReserveExtraRoutes(context.Background(), "", spec)
	if err != nil {
		t.Fatal(err)
	}
	cs.ClearActions() // only the second reserve's calls are judged below
	second, err := d.ReserveExtraRoutes(context.Background(), "", spec)
	if err != nil {
		t.Fatalf("a second reserve of the same run: %v", err)
	}
	if len(first) != len(second) {
		t.Fatalf("second reserve %+v differs from the first %+v", second, first)
	}
	for i := range first {
		if first[i].Name != second[i].Name || first[i].Addr != second[i].Addr {
			t.Errorf("route %d: first %+v, second %+v", i, first[i], second[i])
		}
	}
	// The runs-namespace Role grants networkpolicies list and no get: the second reserve reads each policy it
	// finds already made by a list selecting that one name.
	if n := mcpCount(mcpActions(cs), "get", "networkpolicies", ""); n != 0 {
		t.Errorf("%d networkpolicies get calls, want none: the Role does not grant get", n)
	}
	var named []string
	for _, a := range cs.Actions() {
		if l, ok := a.(clienttesting.ListAction); ok && a.GetResource().Resource == "networkpolicies" {
			if f := l.GetListRestrictions().Fields; f != nil && !f.Empty() {
				named = append(named, f.String())
			}
		}
	}
	want := []string{"metadata.name=" + extraNetPolName(runID), "metadata.name=" + extraLinkNetPolName(runID)}
	if !slices.Equal(named, want) {
		t.Errorf("networkpolicies lists by name %v, want %v", named, want)
	}
}

func TestReserveExtraRoutesNoProxiedMakesNothing(t *testing.T) {
	d, cs, _ := newMCPTestDriver(t, Config{})
	spec := runner.SandboxSpec{RunID: uuid.New(), Containers: []runner.ExtraContainer{{Name: "cache", Image: "redis:7", Ports: []int{6379}}}}
	routes, err := d.ReserveExtraRoutes(context.Background(), "", spec)
	if err != nil || len(routes) != 0 {
		t.Fatalf("routes %v, err %v, want none", routes, err)
	}
	if acts := mcpActions(cs); len(acts) != 0 {
		t.Errorf("a spec with no proxied extra made calls: %v", acts)
	}
}

func TestReserveExtraRoutesRefuses(t *testing.T) {
	bg := context.Background()
	type env struct {
		d    *Driver
		cs   *fake.Clientset
		f    *mcpFake
		spec runner.SandboxSpec
	}
	for name, c := range map[string]struct {
		want  error
		setup func(t *testing.T, e *env)
		// madeServices says the refusal comes after the first Service was asked for.
		madeServices bool
	}{
		"runner mode":           {errProxiedExtrasServerOnly, func(t *testing.T, e *env) { e.d.cfg.RunnerID = "runner-1" }, false},
		"agent-sandbox backend": {errProxiedExtrasUnsupported, func(t *testing.T, e *env) { e.d.cfg.AgentSandbox = true }, false},
		"kernel enforce":        {errProxiedExtrasUnsupported, func(t *testing.T, e *env) { e.spec.KernelEnforce = true }, false},
		"run Service off":       {errProxiedExtrasUnsupported, func(t *testing.T, e *env) { e.d.cfg.RunServiceOff = true }, false},
		"policy not proven":     {errNetPolNotProven, func(t *testing.T, e *env) { setMCPNetPol(e.d, netPolAcknowledged) }, false},
		"namespace not served":  {errRunsNamespaceNotServed, func(t *testing.T, e *env) { e.spec.Namespace = "elsewhere" }, false},
		"five extras": {errProxiedExtrasTooMany, func(t *testing.T, e *env) {
			e.spec.Containers = nil
			for i := range 5 {
				e.spec.Containers = append(e.spec.Containers, runner.ExtraContainer{Name: "x" + string(rune('a'+i)), Ports: []int{8000 + i}, Network: types.ExtraNetworkProxied})
			}
		}, false},
		"a proxied extra with no port": {errProxiedExtrasUnsupported, func(t *testing.T, e *env) { e.spec.Containers[0].Ports = nil }, false},
		"a port of zero":               {errProxiedExtrasUnsupported, func(t *testing.T, e *env) { e.spec.Containers[0].Ports = []int{0} }, false},
		"a port above 65535":           {errProxiedExtrasUnsupported, func(t *testing.T, e *env) { e.spec.Containers[2].Ports = []int{8080, 65536} }, false},
		"an extra at index four": {errProxiedExtrasTooMany, func(t *testing.T, e *env) {
			e.spec.Containers = nil
			for i := range 4 {
				e.spec.Containers = append(e.spec.Containers, runner.ExtraContainer{Name: "s" + string(rune('a'+i)), Image: "x:1", Ports: []int{7000 + i}})
			}
			e.spec.Containers = append(e.spec.Containers, runner.ExtraContainer{Name: "late", Image: "x:1", Ports: []int{9000}, Network: types.ExtraNetworkProxied})
		}, false},
		"a foreign Service of the name": {errExtraServiceNotOurs, func(t *testing.T, e *env) {
			svc := extraService(testNamespace, e.spec, indexedExtra{0, e.spec.Containers[0]})
			svc.Spec.ClusterIP = "10.96.40.9"
			svc.Labels[labelRun] = uuid.NewString()
			if err := e.cs.Tracker().Add(svc); err != nil {
				t.Fatal(err)
			}
		}, true},
		"a Service with a selector": {errExtraServiceNotOurs, func(t *testing.T, e *env) {
			svc := extraService(testNamespace, e.spec, indexedExtra{0, e.spec.Containers[0]})
			svc.Spec.ClusterIP = "10.96.40.9"
			svc.Spec.Selector = map[string]string{"app": "x"}
			if err := e.cs.Tracker().Add(svc); err != nil {
				t.Fatal(err)
			}
		}, true},
		"a loopback address":   {errExtraServiceAddress, func(t *testing.T, e *env) { e.f.svcIP[extraSvcName(e.spec.RunID, 0)] = "127.0.0.1" }, true},
		"a link-local address": {errExtraServiceAddress, func(t *testing.T, e *env) { e.f.svcIP[extraSvcName(e.spec.RunID, 0)] = "169.254.1.1" }, true},
		"a policy of the name with another spec": {errExtraNetworkPolicyNotOurs, func(t *testing.T, e *env) {
			np := extraNetPol(testNamespace, e.spec)
			np.Spec.Ingress = nil
			if err := e.cs.Tracker().Add(np); err != nil {
				t.Fatal(err)
			}
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			d, cs, f := newMCPTestDriver(t, Config{})
			e := &env{d, cs, f, extraTestSpec(uuid.New())}
			c.setup(t, e)
			cs.ClearActions()
			routes, err := e.d.ReserveExtraRoutes(bg, "", e.spec)
			if !errors.Is(err, c.want) || routes != nil {
				t.Fatalf("ReserveExtraRoutes: %v, %v; want %v and no routes", routes, err, c.want)
			}
			acts := mcpActions(cs)
			if !c.madeServices && mcpCount(acts, "create", "services", "") != 0 {
				t.Errorf("a refusal before the Services still created one: %v", acts)
			}
			if mcpCount(acts, "create", "pods", "") != 0 {
				t.Errorf("a refusal created a pod: %v", acts)
			}
		})
	}
}

func TestReserveExtraRoutesNotesNamespace(t *testing.T) {
	d, cs, _ := newMCPTestDriver(t, Config{Namespaces: []string{testNamespace, "runs-two"}})
	d.netPol.Store(&netPolVerdict{byNS: map[string]nsVerdict{"runs-two": {state: netPolProven}}})
	runID := uuid.New()
	spec := extraTestSpec(runID)
	spec.Namespace = "runs-two"
	if _, err := d.ReserveExtraRoutes(context.Background(), "", spec); err != nil {
		t.Fatal(err)
	}
	if got := d.notedNamespace(runID); got != "runs-two" {
		t.Errorf("noted namespace %q, want runs-two: a run that fails after the reserve is found there", got)
	}
	if _, err := cs.CoreV1().Services("runs-two").Get(context.Background(), extraSvcName(runID, 0), metav1.GetOptions{}); err != nil {
		t.Errorf("the extra's Service is not in the run's namespace: %v", err)
	}
}

func TestTeardownDeletesExtraServices(t *testing.T) {
	for _, row := range []string{"with extras", "without extras"} {
		t.Run(row, func(t *testing.T) {
			d, cs, _ := newMCPTestDriver(t, Config{})
			runID := uuid.New()
			agent := createAgentPodFixture(t, cs, runID, "agent:1", nil)
			if row == "with extras" {
				if _, err := d.ReserveExtraRoutes(context.Background(), "", extraTestSpec(runID)); err != nil {
					t.Fatal(err)
				}
			}
			// A Service that is not labelled as the run's, under an extra's name, is left.
			foreign := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: extraSvcName(runID, 1), Namespace: testNamespace}}
			if _, err := cs.CoreV1().Services(testNamespace).Create(context.Background(), foreign, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			cs.ClearActions()
			if err := d.KillSandbox(context.Background(), agent); err != nil {
				t.Fatal(err)
			}
			if row == "with extras" && !mcpExists(t, cs, servicesGVR, foreign.Name) {
				t.Errorf("Service %s is not the run's, and teardown deleted it", foreign.Name)
			}
			acts := mcpActions(cs)
			npDel := mcpIndex(acts, "deletecollection", "networkpolicies", "")
			n := 0
			for i := range extraServiceMax {
				name := extraSvcName(runID, i)
				at := mcpIndex(acts, "delete", "services", name)
				if at < 0 {
					continue
				}
				n++
				if npDel >= 0 && at > npDel {
					t.Errorf("delete of %s at %d, want it before the policies' delete at %d", name, at, npDel)
				}
			}
			want := 2 // extraTestSpec's proxied extras, at indices 0 and 2
			if row == "without extras" {
				want = 0
			}
			if n != want {
				t.Errorf("%d extra Service deletes, want %d; actions %v", n, want, acts)
			}
			if row == "with extras" {
				for _, name := range []string{extraNetPolName(runID), extraLinkNetPolName(runID)} {
					if mcpExists(t, cs, netpolGVR, name) {
						t.Errorf("policy %s survived the teardown", name)
					}
				}
				for _, i := range []int{0, 2} {
					if mcpExists(t, cs, servicesGVR, extraSvcName(runID, i)) {
						t.Errorf("Service %s survived the teardown", extraSvcName(runID, i))
					}
				}
			}
		})
	}
}

func TestSweepFindsExtraPolicy(t *testing.T) {
	for name, build := range map[string]func(uuid.UUID) *networkingv1.NetworkPolicy{
		"pod policy":  func(r uuid.UUID) *networkingv1.NetworkPolicy { return extraNetPol(testNamespace, extraTestSpec(r)) },
		"link policy": func(r uuid.UUID) *networkingv1.NetworkPolicy { return extraLinkNetPol(testNamespace, extraTestSpec(r)) },
	} {
		t.Run(name, func(t *testing.T) {
			d, cs, _ := newMCPTestDriver(t, Config{})
			runID := uuid.New()
			np := build(runID)
			np.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Hour))
			if err := cs.Tracker().Add(np); err != nil {
				t.Fatal(err)
			}
			got, _, _, err := d.sweepCandidates(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if !slices.ContainsFunc(got, func(c sweepCandidate) bool { return c.runID == runID }) {
				t.Errorf("candidates %+v: the run with only its extra %s is not among them", got, name)
			}
		})
	}
}
