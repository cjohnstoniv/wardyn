// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

func TestMCPCreateStartsNothing(t *testing.T) {
	d, cs, _ := newMCPTestDriver(t, Config{})
	runID := uuid.New()
	spec := mcpTestSpec(runID, 0)
	sb, err := d.CreateMCPSandbox(context.Background(), spec)
	if err != nil {
		t.Fatal(err)
	}
	if sb.RelayAddr != "10.96.20.1:3130" {
		t.Errorf("relay address %q, want the proxy Service's ClusterIP and the relay port", sb.RelayAddr)
	}
	acts := mcpActions(cs)
	for _, verb := range []string{"create", "update"} {
		if n := mcpCount(acts, verb, "endpointslices", ""); n != 0 {
			t.Errorf("%d endpointslices %s actions, want none at Create", n, verb)
		}
	}
	if n := mcpCount(acts, "create", "pods", ""); n != 0 {
		t.Errorf("%d pods create actions, want none at Create", n)
	}
	id := spec.ID
	for _, name := range []string{mcpDenyPolicyName(runID), mcpRelayPolicyName(runID), mcpNetPolName(id), mcpProxyNetPolName(id)} {
		if !mcpExists(t, cs, netpolGVR, name) {
			t.Errorf("NetworkPolicy %s missing", name)
		}
	}
	for _, name := range []string{mcpProxySvcName(runID, 0), mcpHostSvcName(runID, 0)} {
		if !mcpExists(t, cs, servicesGVR, name) {
			t.Errorf("Service %s missing", name)
		}
	}
	obj, err := cs.Tracker().Get(secretsGVR, testNamespace, mcpSecretName(id))
	if err != nil {
		t.Fatalf("the MCP Secret: %v", err)
	}
	sec := obj.(*corev1.Secret)
	if string(sec.Data[mcpSecretPresentKey]) != "1" || len(sec.Data[proxyConfigSecretKey]) == 0 || string(sec.Data[secretEnvDataKey("FILES_TOKEN")]) != "s3cret" {
		t.Errorf("Secret data keys %v: want the presence key, the proxy config and the server's secret", mapKeys(sec.Data))
	}
}

func mapKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

func TestMCPCreateOrder(t *testing.T) {
	d, cs, _ := newMCPTestDriver(t, Config{})
	runID := uuid.New()
	spec := mcpTestSpec(runID, 0)
	if _, err := d.CreateMCPSandbox(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	acts := mcpActions(cs)
	order := []struct{ res, name string }{
		{"networkpolicies", mcpDenyPolicyName(runID)}, {"networkpolicies", mcpRelayPolicyName(runID)},
		{"services", mcpProxySvcName(runID, 0)}, {"services", mcpHostSvcName(runID, 0)},
		{"networkpolicies", mcpNetPolName(spec.ID)}, {"networkpolicies", mcpProxyNetPolName(spec.ID)},
		{"secrets", mcpSecretName(spec.ID)},
	}
	last := -1
	for _, o := range order {
		i := mcpIndex(acts, "create", o.res, o.name)
		if i <= last {
			t.Fatalf("create %s %s at %d, want it after %d; actions %v", o.res, o.name, i, last, acts)
		}
		last = i
	}
	for _, a := range acts {
		if a.res == "endpointslices" && a.verb != "get" {
			t.Errorf("Create wrote an EndpointSlice: %v", a)
		}
	}
}

func TestMCPCreateEndsEarlierPending(t *testing.T) {
	d, cs, f := newMCPTestDriver(t, Config{})
	runID := uuid.New()
	spec := mcpTestSpec(runID, 0)
	proxyName := mcpProxyPodName(spec.ID)
	f.holdPod(proxyName, corev1.PodStatus{Phase: corev1.PodPending})
	if _, err := d.CreateMCPSandbox(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	v, ok := d.mcpPending.Load(mcpKey{runID, 0})
	if !ok {
		t.Fatal("Create left no pending entry")
	}
	first := v.(*mcpPending)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- d.StartMCPSandbox(ctx, spec.ID) }()
	waitForPod(t, cs, proxyName)
	// A slice the first Start had pointed at its proxy is emptied before that pod goes.
	proxySlice := mcpProxySvcName(runID, 0)
	if err := cs.Tracker().Add(&discoveryv1.EndpointSlice{
		ObjectMeta:  metav1.ObjectMeta{Name: proxySlice, Namespace: testNamespace},
		AddressType: discoveryv1.AddressTypeIPv4, Endpoints: []discoveryv1.Endpoint{{Addresses: []string{"10.244.1.10"}}},
	}); err != nil {
		t.Fatal(err)
	}
	cs.ClearActions()
	// The pod stays in the tracker: the second Create must see it still stopping.
	cs.PrependReactor("delete", "pods", func(clienttesting.Action) (bool, runtime.Object, error) { return true, nil, nil })
	if _, err := d.CreateMCPSandbox(context.Background(), spec); !errors.Is(err, errMCPPreviousStillStopping) {
		t.Errorf("second Create: %v, want errMCPPreviousStillStopping", err)
	}
	if got := sliceEndpoints(t, cs, proxySlice); got != nil {
		t.Errorf("the proxy slice names %v after the earlier entry ended, want none", got)
	}
	acts := mcpActions(cs)
	if emptied, del := mcpIndex(acts, "update", "endpointslices", proxySlice), mcpIndex(acts, "delete", "pods", proxyName); emptied < 0 || del < 0 || emptied > del {
		t.Errorf("slice emptied at %d, proxy pod deleted at %d: want the slice first; actions %v", emptied, del, acts)
	}
	first.mu.Lock()
	ended := first.ended
	first.mu.Unlock()
	if !ended {
		t.Error("the first entry was not ended")
	}
	if got, want := mcpDeleteUID(cs, proxyName), "uid-"+proxyName; got != want {
		t.Errorf("proxy pod delete precondition UID %q, want %q", got, want)
	}
	if err := <-done; !errors.Is(err, errMCPNotCreated) {
		t.Errorf("the first Start: %v, want errMCPNotCreated", err)
	}
}

func TestMCPServiceReuseChecksLabels(t *testing.T) {
	for name, mutate := range map[string]func(*corev1.Service, uuid.UUID){
		"another run":       func(s *corev1.Service, _ uuid.UUID) { s.Labels[labelRun] = uuid.NewString() },
		"another component": func(s *corev1.Service, _ uuid.UUID) { s.Labels[labelComponent] = componentMCP },
		"a selector":        func(s *corev1.Service, _ uuid.UUID) { s.Spec.Selector = map[string]string{"app": "x"} },
	} {
		t.Run(name, func(t *testing.T) {
			d, cs, _ := newMCPTestDriver(t, Config{})
			runID := uuid.New()
			spec := mcpTestSpec(runID, 0)
			svc := mcpService(testNamespace, mcpProxySvcName(runID, 0), spec.ID, componentMCPProxy, mcpProxyServicePorts(3130), nil)
			svc.Spec.ClusterIP = "10.96.20.1"
			mutate(svc, runID)
			if err := cs.Tracker().Add(svc); err != nil {
				t.Fatal(err)
			}
			if _, err := d.CreateMCPSandbox(context.Background(), spec); !errors.Is(err, errMCPServiceNotOurs) {
				t.Fatalf("Create: %v, want errMCPServiceNotOurs", err)
			}
			assertNoOrdinalObjects(t, cs, spec.ID)
		})
	}
}

func TestMCPStartOrder(t *testing.T) {
	d, cs, f := newMCPTestDriver(t, Config{})
	runID := uuid.New()
	spec := mcpTestSpec(runID, 0)
	mcpName := mcpPodName(spec.ID)
	// The MCP pod reads as pulling its image until the wait reports the pull; the report makes it Ready.
	pulling := mcpReadyStatus("10.244.2.10")
	pulling.ContainerStatuses[0].Ready = false
	pulling.ContainerStatuses[0].State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}}
	f.holdPod(mcpName, pulling)
	ev := &corev1.Event{
		ObjectMeta: metav1.ObjectMeta{Name: "pull", Namespace: testNamespace},
		InvolvedObject: corev1.ObjectReference{
			Kind: "Pod", Name: mcpName, UID: k8stypes.UID("uid-" + mcpName), FieldPath: "spec.containers{" + mcpContainerName + "}",
		},
		Reason: "Pulling", Source: corev1.EventSource{Component: "kubelet"},
	}
	if err := cs.Tracker().Add(ev); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var details []string
	spec.OnWaiting = func(detail string) {
		mu.Lock()
		details = append(details, detail)
		mu.Unlock()
		if strings.Contains(detail, "Pulling") { // not a reactor: the driver's wait calls this outside the fake's lock
			setPodStatus(t, cs, testNamespace, mcpName, func(st *corev1.PodStatus) { *st = mcpReadyStatus("10.244.2.10") })
		}
	}
	if _, err := d.CreateMCPSandbox(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	cs.ClearActions()
	if err := d.StartMCPSandbox(context.Background(), spec.ID); err != nil {
		t.Fatal(err)
	}
	acts := mcpActions(cs)
	proxySvc, hostSvc := mcpProxySvcName(runID, 0), mcpHostSvcName(runID, 0)
	steps := []int{
		mcpIndex(acts, "create", "pods", mcpProxyPodName(spec.ID)), mcpIndex(acts, "create", "endpointslices", proxySvc),
		mcpIndex(acts, "create", "pods", mcpName), mcpIndex(acts, "create", "endpointslices", hostSvc),
	}
	for i := 1; i < len(steps); i++ {
		if steps[i-1] < 0 || steps[i] <= steps[i-1] {
			t.Fatalf("Start steps at %v: want proxy pod, its slice, MCP pod, host slice in that order; actions %v", steps, acts)
		}
	}
	if first := slicesFirstWrite(acts); first.verb != "create" {
		t.Errorf("Start's first slice write is %v, want a create", first)
	}
	// Before each pod create, the run's deny-all policy is made again.
	var creates []mcpAct
	for _, a := range acts {
		if a.verb == "create" {
			creates = append(creates, a)
		}
	}
	for i, a := range creates {
		if a.res == "pods" && (i == 0 || creates[i-1].res != "networkpolicies" || creates[i-1].name != mcpDenyPolicyName(runID)) {
			t.Errorf("pod create %s not preceded by the mcp-deny create; creates %v", a.name, creates)
		}
	}
	mu.Lock()
	sawPull := false
	for _, dt := range details {
		sawPull = sawPull || strings.Contains(dt, "Pulling")
	}
	mu.Unlock()
	if !sawPull {
		t.Errorf("NotifyWaiting got %v, want the image pull", details)
	}
	for _, s := range []struct{ name, ip, component string }{{proxySvc, "10.244.1.10", componentMCPProxy}, {hostSvc, "10.244.2.10", componentMCP}} {
		obj, err := cs.Tracker().Get(sliceGVR, testNamespace, s.name)
		if err != nil {
			t.Fatal(err)
		}
		sl := obj.(*discoveryv1.EndpointSlice)
		if got := sliceEndpoints(t, cs, s.name); len(got) != 1 || got[0] != s.ip {
			t.Errorf("slice %s endpoints %v, want [%s]", s.name, got, s.ip)
		}
		want := map[string]string{
			labelRun: runID.String(), labelComponent: s.component, labelMCPOrdinal: "0",
			discoveryv1.LabelServiceName: s.name, discoveryv1.LabelManagedBy: "wardyn.dev",
		}
		for k, v := range want {
			if sl.Labels[k] != v {
				t.Errorf("slice %s label %s = %q, want %q", s.name, k, sl.Labels[k], v)
			}
		}
	}
}

func slicesFirstWrite(acts []mcpAct) mcpAct {
	for _, a := range acts {
		if a.res == "endpointslices" && (a.verb == "create" || a.verb == "update") {
			return a
		}
	}
	return mcpAct{}
}

// TestMCPStartNoSliceBeforeReady: a proxy pod that shows an address but never reads Ready gets no slice.
func TestMCPStartNoSliceBeforeReady(t *testing.T) {
	d, cs, f := newMCPTestDriver(t, Config{})
	spec := mcpTestSpec(uuid.New(), 0)
	notReady := mcpProxyReadyStatus("10.244.1.10")
	notReady.ContainerStatuses[0].Ready = false
	f.holdPod(mcpProxyPodName(spec.ID), notReady)
	if _, err := d.CreateMCPSandbox(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
	defer cancel()
	if err := d.StartMCPSandbox(ctx, spec.ID); err == nil {
		t.Fatal("Start of a proxy that never reads Ready succeeded")
	}
	acts := mcpActions(cs)
	if w := slicesFirstWrite(acts); w.verb != "" {
		t.Errorf("slice written for a proxy that was never Ready: %v", w)
	}
	if n := mcpCount(acts, "create", "pods", mcpPodName(spec.ID)); n != 0 {
		t.Error("the MCP pod was created behind a proxy that was never Ready")
	}
}

func TestMCPStartWithoutCreateRefused(t *testing.T) {
	d, cs, _ := newMCPTestDriver(t, Config{})
	runID := uuid.New()
	id := mcpTestSpec(runID, 0).ID
	if err := d.StartMCPSandbox(context.Background(), id); !errors.Is(err, errMCPNotCreated) {
		t.Errorf("Start with no Create: %v, want errMCPNotCreated", err)
	}
	createStarted(t, d, runID, 0)
	cs.ClearActions()
	if err := d.StartMCPSandbox(context.Background(), id); !errors.Is(err, errMCPNotCreated) {
		t.Errorf("a second Start: %v, want errMCPNotCreated", err)
	}
	if n := mcpCount(mcpActions(cs), "create", "pods", ""); n != 0 {
		t.Errorf("%d pods created by a refused Start", n)
	}
}

// TestMCPStartRefusedWhenClassWithdrawn: a class withdrawn between Create and Start refuses the Start, and no
// pod of the server is made.
func TestMCPStartRefusedWhenClassWithdrawn(t *testing.T) {
	d, cs, _ := newMCPTestDriver(t, Config{ConfinementRuntimes: map[types.ConfinementClass]string{types.CC2: "gvisor"}})
	mustCreateRuntimeClass(t, cs, "gvisor", "runsc")
	spec := cc2Spec(uuid.New())
	if _, err := d.CreateMCPSandbox(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	d.classNetPol.Store(&classVerdicts{byKey: map[classKey]classVerdict{
		{class: types.CC2, ns: d.defaultNamespace()}: {nsVerdict: nsVerdict{state: netPolNotProven, verdictAt: d.now()}, reason: "test: withdrawn"},
	}})
	cs.ClearActions()
	if err := d.StartMCPSandbox(context.Background(), spec.ID); !errors.Is(err, errNetPolNotProven) {
		t.Fatalf("Start after the class was withdrawn: %v, want errNetPolNotProven", err)
	}
	if n := mcpCount(mcpActions(cs), "create", "pods", ""); n != 0 {
		t.Errorf("%d pods created by a refused Start", n)
	}
}

func TestMCPStartAfterKillRefused(t *testing.T) {
	bg := context.Background()
	for name, end := range map[string]func(*testing.T, *Driver, *fake.Clientset, runner.MCPSandboxID) error{
		"kill": func(_ *testing.T, d *Driver, _ *fake.Clientset, id runner.MCPSandboxID) error {
			return d.KillMCPSandbox(bg, id)
		},
		"kill run": func(_ *testing.T, d *Driver, _ *fake.Clientset, id runner.MCPSandboxID) error {
			return d.KillRunMCPSandboxes(bg, id.RunID)
		},
		"teardown": func(t *testing.T, d *Driver, cs *fake.Clientset, id runner.MCPSandboxID) error {
			return d.KillSandbox(bg, createAgentPodFixture(t, cs, id.RunID, "agent:1", nil))
		},
	} {
		t.Run(name, func(t *testing.T) {
			d, cs, _ := newMCPTestDriver(t, Config{})
			spec := mcpTestSpec(uuid.New(), 0)
			if _, err := d.CreateMCPSandbox(bg, spec); err != nil {
				t.Fatal(err)
			}
			if err := end(t, d, cs, spec.ID); err != nil {
				t.Fatal(err)
			}
			cs.ClearActions()
			if err := d.StartMCPSandbox(bg, spec.ID); !errors.Is(err, errMCPNotCreated) {
				t.Errorf("Start after %s: %v, want errMCPNotCreated", name, err)
			}
			if n := mcpCount(mcpActions(cs), "create", "pods", ""); n != 0 {
				t.Errorf("%d pods created after %s", n, name)
			}
		})
	}

	t.Run("kill during the proxy pod's wait", func(t *testing.T) {
		d, cs, f := newMCPTestDriver(t, Config{})
		spec := mcpTestSpec(uuid.New(), 0)
		proxyName := mcpProxyPodName(spec.ID)
		f.holdPod(proxyName, corev1.PodStatus{Phase: corev1.PodPending})
		if _, err := d.CreateMCPSandbox(bg, spec); err != nil {
			t.Fatal(err)
		}
		var once sync.Once
		killed := make(chan error, 1)
		cs.PrependReactor("get", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
			if a.(clienttesting.GetAction).GetName() == proxyName {
				once.Do(func() { go func() { killed <- d.KillMCPSandbox(bg, spec.ID) }() })
			}
			return false, nil, nil
		})
		cs.ClearActions()
		ctx, cancel := context.WithTimeout(bg, 3*time.Second)
		defer cancel()
		err := d.StartMCPSandbox(ctx, spec.ID)
		if kerr := <-killed; kerr != nil {
			t.Fatalf("Kill: %v", kerr)
		}
		if !errors.Is(err, errMCPNotCreated) {
			t.Errorf("Start: %v, want errMCPNotCreated", err)
		}
		acts := mcpActions(cs)
		if n := mcpCount(acts, "create", "pods", mcpPodName(spec.ID)); n != 0 {
			t.Error("the MCP pod was created after the kill")
		}
		if n := mcpCount(acts, "delete", "pods", ""); n != 0 {
			t.Errorf("Start made %d pod deletes of its own; the kill owns the cleanup", n)
		}
		for _, s := range []string{mcpProxySvcName(spec.ID.RunID, 0), mcpHostSvcName(spec.ID.RunID, 0)} {
			if got := sliceEndpoints(t, cs, s); len(got) != 0 {
				t.Errorf("slice %s names %v after the kill", s, got)
			}
		}
	})

	t.Run("kill during Create", func(t *testing.T) {
		d, cs, _ := newMCPTestDriver(t, Config{})
		spec := mcpTestSpec(uuid.New(), 0)
		denyName := mcpDenyPolicyName(spec.ID.RunID)
		var once sync.Once
		killed := make(chan error, 1)
		cs.PrependReactor("create", "secrets", func(clienttesting.Action) (bool, runtime.Object, error) {
			once.Do(func() { go func() { killed <- d.KillMCPSandbox(bg, spec.ID) }() })
			return false, nil, nil
		})
		var mu sync.Mutex
		var matched []bool
		cs.PrependReactor("create", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
			pod := a.(clienttesting.CreateAction).GetObject().(*corev1.Pod)
			ok := false
			if obj, err := cs.Tracker().Get(netpolGVR, testNamespace, denyName); err == nil {
				sel, serr := metav1.LabelSelectorAsSelector(&obj.(*networkingv1.NetworkPolicy).Spec.PodSelector)
				ok = serr == nil && sel.Matches(labels.Set(pod.Labels))
			}
			mu.Lock()
			matched = append(matched, ok)
			mu.Unlock()
			return false, nil, nil
		})
		_, cerr := d.CreateMCPSandbox(bg, spec)
		select {
		case kerr := <-killed:
			if kerr != nil {
				t.Fatalf("Kill: %v", kerr)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("the kill never ran: Create (%v) never reached its secret", cerr)
		}
		if cerr == nil {
			ctx, cancel := context.WithTimeout(bg, 3*time.Second)
			_ = d.StartMCPSandbox(ctx, spec.ID) // either way the race falls, every pod it makes is under mcp-deny
			cancel()
		}
		mu.Lock()
		defer mu.Unlock()
		for i, ok := range matched {
			if !ok {
				t.Errorf("pod create %d not selected by mcp-deny", i)
			}
		}
		if !mcpExists(t, cs, netpolGVR, denyName) {
			t.Error("mcp-deny is gone")
		}
	})
}

func TestMCPKillOrder(t *testing.T) {
	bg := context.Background()
	t.Run("in order", func(t *testing.T) {
		d, cs, _ := newMCPTestDriver(t, Config{})
		runID := uuid.New()
		createStarted(t, d, runID, 0)
		id := mcpTestSpec(runID, 0).ID
		cs.ClearActions()
		if err := d.KillMCPSandbox(bg, id); err != nil {
			t.Fatal(err)
		}
		acts := mcpActions(cs)
		podsDel := mcpIndex(acts, "deletecollection", "pods", "")
		upd := mcpIndex(acts, "update", "endpointslices", "")
		if upd < 0 || podsDel < 0 || upd > podsDel {
			t.Errorf("slice update at %d, pods delete at %d: want the slices emptied first; actions %v", upd, podsDel, acts)
		}
		if i := mcpIndex(acts, "delete", "secrets", mcpSecretName(id)); i < podsDel {
			t.Errorf("Secret delete at %d, before the pods' at %d", i, podsDel)
		}
		assertNoOrdinalObjects(t, cs, id)
		for _, name := range []string{mcpDenyPolicyName(runID), mcpRelayPolicyName(runID)} {
			if !mcpExists(t, cs, netpolGVR, name) {
				t.Errorf("%s gone after a kill, want it kept for teardown", name)
			}
		}
	})
	t.Run("wait timeout keeps the Secret and policies", func(t *testing.T) {
		d, cs, _ := newMCPTestDriver(t, Config{})
		runID := uuid.New()
		createStarted(t, d, runID, 0)
		id := mcpTestSpec(runID, 0).ID
		cs.PrependReactor("delete-collection", "pods", func(clienttesting.Action) (bool, runtime.Object, error) { return true, nil, nil })
		ctx, cancel := context.WithTimeout(bg, time.Second)
		defer cancel()
		if err := d.KillMCPSandbox(ctx, id); err == nil {
			t.Fatal("Kill succeeded with the pods still there")
		}
		for _, o := range []struct {
			gvr  schema.GroupVersionResource
			name string
		}{{secretsGVR, mcpSecretName(id)}, {netpolGVR, mcpNetPolName(id)}, {netpolGVR, mcpProxyNetPolName(id)}, {netpolGVR, mcpDenyPolicyName(runID)}, {netpolGVR, mcpRelayPolicyName(runID)}} {
			if !mcpExists(t, cs, o.gvr, o.name) {
				t.Errorf("%s %s gone while its pods remain", o.gvr.Resource, o.name)
			}
		}
	})
	for name, kill := range map[string]func(*Driver, runner.MCPSandboxID) error{
		"Kill":                func(d *Driver, id runner.MCPSandboxID) error { return d.KillMCPSandbox(bg, id) },
		"KillRunMCPSandboxes": func(d *Driver, id runner.MCPSandboxID) error { return d.KillRunMCPSandboxes(bg, id.RunID) },
	} {
		t.Run(name+" with a 500 on the slice get", func(t *testing.T) {
			d, cs, _ := newMCPTestDriver(t, Config{})
			runID := uuid.New()
			createStarted(t, d, runID, 0)
			id := mcpTestSpec(runID, 0).ID
			cs.PrependReactor("get", "endpointslices", func(clienttesting.Action) (bool, runtime.Object, error) {
				return true, nil, apierrors.NewInternalError(errors.New("boom"))
			})
			cs.ClearActions()
			if err := kill(d, id); err == nil {
				t.Fatal("kill succeeded with its slices unread")
			}
			if n := mcpCount(mcpActions(cs), "deletecollection", "pods", ""); n != 0 {
				t.Error("pods deleted while a slice may still name them")
			}
			for _, o := range []struct {
				gvr  schema.GroupVersionResource
				name string
			}{{secretsGVR, mcpSecretName(id)}, {netpolGVR, mcpNetPolName(id)}, {netpolGVR, mcpProxyNetPolName(id)}, {netpolGVR, mcpDenyPolicyName(runID)}, {netpolGVR, mcpRelayPolicyName(runID)}} {
				if !mcpExists(t, cs, o.gvr, o.name) {
					t.Errorf("%s %s gone", o.gvr.Resource, o.name)
				}
			}
		})
	}
}

func TestMCPRestartKeepsRelayAddress(t *testing.T) {
	for _, preload := range []bool{false, true} {
		t.Run("preloaded="+strconv.FormatBool(preload), func(t *testing.T) {
			bg := context.Background()
			d, cs, _ := newMCPTestDriver(t, Config{})
			runID := uuid.New()
			first := createStarted(t, d, runID, 0)
			id := mcpTestSpec(runID, 0).ID
			if err := d.KillMCPSandbox(bg, id); err != nil {
				t.Fatal(err)
			}
			proxySvc := mcpProxySvcName(runID, 0)
			if preload {
				obj, err := cs.Tracker().Get(sliceGVR, testNamespace, proxySvc)
				if err != nil {
					t.Fatal(err)
				}
				sl := obj.(*discoveryv1.EndpointSlice).DeepCopy()
				sl.Endpoints = []discoveryv1.Endpoint{{Addresses: []string{"10.244.9.9"}}}
				if err := cs.Tracker().Update(sliceGVR, sl, testNamespace); err != nil {
					t.Fatal(err)
				}
			}
			cs.ClearActions()
			again, err := d.CreateMCPSandbox(bg, mcpTestSpec(runID, 0))
			if err != nil {
				t.Fatal(err)
			}
			if again.RelayAddr != first.RelayAddr {
				t.Errorf("relay address %q after a restart, want %q", again.RelayAddr, first.RelayAddr)
			}
			acts := mcpActions(cs)
			for _, s := range []string{proxySvc, mcpHostSvcName(runID, 0)} {
				if n := mcpCount(acts, "create", "services", s); n != 1 {
					t.Errorf("%d services create actions for %s, want one", n, s)
				}
			}
			if n := mcpCount(acts, "create", "endpointslices", ""); n != 0 {
				t.Errorf("%d slice creates at a restart's Create", n)
			}
			if preload {
				if mcpCount(acts, "update", "endpointslices", proxySvc) != 1 || len(sliceEndpoints(t, cs, proxySvc)) != 0 {
					t.Errorf("the old address was not emptied by one update; actions %v", acts)
				}
			}
		})
	}
}

func TestMCPCreateRefusedWhilePodsRemain(t *testing.T) {
	d, cs, _ := newMCPTestDriver(t, Config{})
	runID := uuid.New()
	spec := mcpTestSpec(runID, 0)
	pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name: mcpPodName(spec.ID), Namespace: testNamespace, Labels: mcpLabels(runID, 0, componentMCP, nil),
	}}
	if err := cs.Tracker().Add(pod); err != nil {
		t.Fatal(err)
	}
	if _, err := d.CreateMCPSandbox(context.Background(), spec); !errors.Is(err, errMCPPreviousStillStopping) {
		t.Fatalf("Create: %v, want errMCPPreviousStillStopping", err)
	}
	acts := mcpActions(cs)
	for _, res := range []string{"networkpolicies", "services", "secrets"} {
		if n := mcpCount(acts, "create", res, ""); n != 0 {
			t.Errorf("%d %s creates while the old pod remains", n, res)
		}
	}
}

func TestKillRunMCPSandboxesSparesAgentAndRelay(t *testing.T) {
	d, cs, _ := newMCPTestDriver(t, Config{})
	runID := uuid.New()
	agent := createAgentPodFixture(t, cs, runID, "agent:1", nil)
	createStarted(t, d, runID, 0)
	createStarted(t, d, runID, 1)
	if err := d.KillRunMCPSandboxes(context.Background(), runID); err != nil {
		t.Fatal(err)
	}
	for n := range 2 {
		assertNoOrdinalObjects(t, cs, mcpTestSpec(runID, n).ID)
		for _, s := range []string{mcpProxySvcName(runID, n), mcpHostSvcName(runID, n)} {
			if !mcpExists(t, cs, servicesGVR, s) {
				t.Errorf("Service %s gone, want it kept for a restart", s)
			}
		}
	}
	if !mcpExists(t, cs, podsGVR, agent) {
		t.Error("the agent pod is gone")
	}
	for _, name := range []string{mcpDenyPolicyName(runID), mcpRelayPolicyName(runID)} {
		if !mcpExists(t, cs, netpolGVR, name) {
			t.Errorf("%s is gone", name)
		}
	}
}

func TestStopMCPProxiesLeavesMCPPods(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run("slice get 500="+strconv.FormatBool(fail), func(t *testing.T) {
			d, cs, _ := newMCPTestDriver(t, Config{})
			runID := uuid.New()
			createStarted(t, d, runID, 0)
			id := mcpTestSpec(runID, 0).ID
			if fail {
				cs.PrependReactor("get", "endpointslices", func(clienttesting.Action) (bool, runtime.Object, error) {
					return true, nil, apierrors.NewInternalError(errors.New("boom"))
				})
			}
			if err := d.StopMCPProxies(context.Background(), agentPodName(runID)); err != nil {
				t.Fatal(err)
			}
			if mcpExists(t, cs, podsGVR, mcpProxyPodName(id)) {
				t.Error("the MCP proxy pod remains")
			}
			if !mcpExists(t, cs, podsGVR, mcpPodName(id)) {
				t.Error("the MCP pod was stopped too")
			}
			if !fail && len(sliceEndpoints(t, cs, mcpProxySvcName(runID, 0))) != 0 {
				t.Error("the proxy slice still names the stopped proxy")
			}
		})
	}
}

func TestMCPStatusDeadWhenProxyGone(t *testing.T) {
	d, cs, _ := newMCPTestDriver(t, Config{})
	runID := uuid.New()
	createStarted(t, d, runID, 0)
	id := mcpTestSpec(runID, 0).ID
	if sb, err := d.MCPSandboxStatus(context.Background(), id); err != nil || !sb.Live {
		t.Fatalf("Status of a started sandbox: %+v, %v; want live", sb, err)
	}
	if err := cs.Tracker().Delete(podsGVR, testNamespace, mcpProxyPodName(id)); err != nil {
		t.Fatal(err)
	}
	if sb, err := d.MCPSandboxStatus(context.Background(), id); err != nil || sb.Live {
		t.Errorf("Status with the proxy gone: %+v, %v; want dead", sb, err)
	}
}

func TestMCPStatusIssuesNoWrite(t *testing.T) {
	d, cs, _ := newMCPTestDriver(t, Config{})
	runID := uuid.New()
	createStarted(t, d, runID, 0)
	id := mcpTestSpec(runID, 0).ID
	cs.ClearActions()
	steps := []func(){
		func() {},
		func() {
			setPodStatus(t, cs, testNamespace, mcpPodName(id), func(st *corev1.PodStatus) { st.Phase = corev1.PodFailed })
		},
		func() { _ = cs.Tracker().Delete(podsGVR, testNamespace, mcpProxyPodName(id)) },
	}
	for i, step := range steps {
		step()
		cs.ClearActions()
		if _, err := d.MCPSandboxStatus(context.Background(), id); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
		for _, a := range mcpActions(cs) {
			if a.verb != "get" && a.verb != "list" && a.verb != "watch" {
				t.Errorf("step %d: Status wrote: %v", i, a)
			}
		}
	}
}

func TestMCPRefusals(t *testing.T) {
	bg := context.Background()
	refusedCreate := func(t *testing.T, d *Driver, cs *fake.Clientset, spec runner.MCPSandboxSpec, want error) {
		t.Helper()
		_, err := d.CreateMCPSandbox(bg, spec)
		if err == nil || (want != nil && !errors.Is(err, want)) {
			t.Fatalf("Create: %v, want %v", err, want)
		}
		assertNoOrdinalObjects(t, cs, spec.ID)
	}
	t.Run("runner mode", func(t *testing.T) {
		d, cs, _ := newMCPTestDriver(t, Config{})
		d.cfg.RunnerID = "runner-1"
		refusedCreate(t, d, cs, mcpTestSpec(uuid.New(), 0), errMCPServerModeOnly)
	})
	for name, c := range map[string]struct {
		cfg   Config
		state *netPolState
	}{
		"acknowledged":             {Config{}, statePtr(netPolAcknowledged)},
		"unenforced, overridden":   {Config{AllowUnenforcedNetPol: true}, statePtr(netPolUnenforced)},
		"never checked":            {Config{}, nil},
		"acknowledged, overridden": {Config{AllowUnenforcedNetPol: true}, statePtr(netPolAcknowledged)},
	} {
		t.Run(name, func(t *testing.T) {
			d, cs, _ := newMCPTestDriver(t, c.cfg) // AgentSandbox off: netPolRefusal would pass these
			if c.state == nil {
				d.netPol.Store(&netPolVerdict{byNS: map[string]nsVerdict{}})
			} else {
				setMCPNetPol(d, *c.state)
			}
			refusedCreate(t, d, cs, mcpTestSpec(uuid.New(), 0), errNetPolNotProven)
		})
	}
	t.Run("downgraded after proof", func(t *testing.T) {
		d, cs, _ := newMCPTestDriver(t, Config{})
		spec := mcpTestSpec(uuid.New(), 0)
		if _, err := d.CreateMCPSandbox(bg, spec); err != nil {
			t.Fatal(err)
		}
		setMCPNetPol(d, netPolAcknowledged)
		cs.ClearActions()
		if err := d.StartMCPSandbox(bg, spec.ID); !errors.Is(err, errNetPolNotProven) {
			t.Errorf("Start: %v, want errNetPolNotProven", err)
		}
		if n := mcpCount(mcpActions(cs), "create", "pods", ""); n != 0 {
			t.Errorf("%d pods created on a downgraded namespace", n)
		}
		if err := d.KillMCPSandbox(bg, spec.ID); err != nil {
			t.Fatal(err)
		}
		assertNoOrdinalObjects(t, cs, spec.ID)
	})
	for name, arm := range map[string]func(d *Driver, cs *fake.Clientset, spec runner.MCPSandboxSpec){
		"downgraded during the proxy pod's wait": func(d *Driver, cs *fake.Clientset, spec runner.MCPSandboxSpec) {
			proxyName := mcpProxyPodName(spec.ID)
			var once sync.Once
			cs.PrependReactor("get", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
				if a.(clienttesting.GetAction).GetName() == proxyName {
					once.Do(func() { setMCPNetPol(d, netPolAcknowledged) }) // a memory write, not a driver call
				}
				return false, nil, nil
			})
		},
		"a 500 on the mcp-deny create before the MCP pod": func(d *Driver, cs *fake.Clientset, spec runner.MCPSandboxSpec) {
			deny := mcpDenyPolicyName(spec.ID.RunID)
			var mu sync.Mutex
			n := 0
			cs.PrependReactor("create", "networkpolicies", func(a clienttesting.Action) (bool, runtime.Object, error) {
				np, _ := a.(clienttesting.CreateAction).GetObject().(*networkingv1.NetworkPolicy)
				if np == nil || np.Name != deny {
					return false, nil, nil
				}
				mu.Lock()
				defer mu.Unlock()
				if n++; n == 3 { // Create's, Start's before the proxy pod, then before the MCP pod
					return true, nil, apierrors.NewInternalError(errors.New("boom"))
				}
				return false, nil, nil
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			d, cs, _ := newMCPTestDriver(t, Config{})
			spec := mcpTestSpec(uuid.New(), 0)
			arm(d, cs, spec)
			if _, err := d.CreateMCPSandbox(bg, spec); err != nil {
				t.Fatal(err)
			}
			cs.ClearActions()
			done := make(chan error, 1)
			go func() { done <- d.StartMCPSandbox(bg, spec.ID) }()
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("Start succeeded")
				}
			case <-time.After(mcpCleanupBound + 5*time.Second):
				t.Fatal("Start did not return: its cleanup waits on a lock it holds")
			}
			proxyName := mcpProxyPodName(spec.ID)
			if n := mcpCount(mcpActions(cs), "create", "pods", mcpPodName(spec.ID)); n != 0 {
				t.Error("the MCP pod was created")
			}
			if got := mcpDeleteUID(cs, proxyName); got != "uid-"+proxyName {
				t.Errorf("proxy pod delete precondition UID %q, want uid-%s", got, proxyName)
			}
		})
	}
	t.Run("an ordinal or a rank out of range", func(t *testing.T) {
		for _, id := range [][2]int{{-1, 0}, {0, -1}, {runner.MCPSandboxMax, runner.MCPSandboxMax}} {
			d, cs, _ := newMCPTestDriver(t, Config{})
			spec := mcpTestSpec(uuid.New(), id[0])
			spec.ID.Rank = id[1]
			refusedCreate(t, d, cs, spec, nil)
		}
	})
	t.Run("a link-local Service address", func(t *testing.T) {
		d, cs, f := newMCPTestDriver(t, Config{})
		runID := uuid.New()
		f.svcIP[mcpProxySvcName(runID, 0)] = "169.254.20.10"
		refusedCreate(t, d, cs, mcpTestSpec(runID, 0), errMCPServiceAddress)
		for _, s := range []string{mcpProxySvcName(runID, 0), mcpHostSvcName(runID, 0)} {
			if !mcpExists(t, cs, servicesGVR, s) {
				t.Errorf("Service %s removed, want it kept for teardown", s)
			}
		}
	})
}

// slowFailingRuntimeClassRead makes the pod build's RuntimeClass read, the API call after the Secret is stored, a slow
// one that fails: by its failure every cleanup clock started so far has run out (clocks holds their cancels), and
// mutate runs on the tracker first.
func slowFailingRuntimeClassRead(cs *fake.Clientset, mu *sync.Mutex, clocks *[]context.CancelFunc, mutate func()) {
	cs.PrependReactor("get", "runtimeclasses", func(clienttesting.Action) (bool, runtime.Object, error) {
		mu.Lock()
		for _, c := range *clocks {
			c()
		}
		mu.Unlock()
		if mutate != nil {
			mutate()
		}
		return true, nil, apierrors.NewInternalError(errors.New("slow, then failed"))
	})
}

// newMCPRollbackDriver is a driver whose CC2 pods read their RuntimeClass, with an injected cleanup clock whose
// cancels clocks records.
func newMCPRollbackDriver(t *testing.T) (*Driver, *fake.Clientset, *sync.Mutex, *[]context.CancelFunc) {
	t.Helper()
	d, cs, _ := newMCPTestDriver(t, Config{ConfinementRuntimes: map[types.ConfinementClass]string{types.CC2: "gvisor"}})
	var mu sync.Mutex
	clocks := &[]context.CancelFunc{}
	d.mcpCleanupClock = func(ctx context.Context) (context.Context, context.CancelFunc) {
		c, cancel := context.WithCancel(context.WithoutCancel(ctx))
		mu.Lock()
		*clocks = append(*clocks, cancel)
		mu.Unlock()
		return c, cancel
	}
	return d, cs, &mu, clocks
}

func cc2Spec(runID uuid.UUID) runner.MCPSandboxSpec {
	spec := mcpTestSpec(runID, 0)
	spec.ID.Class = types.CC2
	return spec
}

// TestMCPCreateRollbackClockStartsAtFailure: a Create that fails slowly after storing the Secret still removes what
// it made, because the rollback's bound starts at the failure; a rollback delete that fails is returned.
func TestMCPCreateRollbackClockStartsAtFailure(t *testing.T) {
	t.Run("removed", func(t *testing.T) {
		d, cs, mu, clocks := newMCPRollbackDriver(t)
		spec := cc2Spec(uuid.New())
		slowFailingRuntimeClassRead(cs, mu, clocks, nil)
		if _, err := d.CreateMCPSandbox(context.Background(), spec); err == nil {
			t.Fatal("Create succeeded")
		}
		acts := mcpActions(cs)
		failed := mcpIndex(acts, "get", "runtimeclasses", "")
		if stored := mcpIndex(acts, "create", "secrets", mcpSecretName(spec.ID)); stored < 0 || failed < stored {
			t.Fatalf("Secret create at %d, failing read at %d: want the failure after the Secret is stored", stored, failed)
		}
		for _, o := range []struct{ res, name string }{
			{"secrets", mcpSecretName(spec.ID)}, {"networkpolicies", mcpNetPolName(spec.ID)}, {"networkpolicies", mcpProxyNetPolName(spec.ID)},
		} {
			deleted := false
			for _, a := range acts[failed+1:] {
				deleted = deleted || (a.verb == "delete" && a.res == o.res && a.name == o.name)
			}
			if !deleted {
				t.Errorf("no rollback delete of %s %s after the failure", o.res, o.name)
			}
		}
		assertNoOrdinalObjects(t, cs, spec.ID)
		for _, name := range []string{mcpDenyPolicyName(spec.ID.RunID), mcpRelayPolicyName(spec.ID.RunID)} {
			if !mcpExists(t, cs, netpolGVR, name) {
				t.Errorf("%s removed by a rollback, want it kept for teardown", name)
			}
		}
	})
	t.Run("a failed rollback delete is returned", func(t *testing.T) {
		d, cs, mu, clocks := newMCPRollbackDriver(t)
		spec := cc2Spec(uuid.New())
		slowFailingRuntimeClassRead(cs, mu, clocks, nil)
		cs.PrependReactor("delete", "secrets", func(a clienttesting.Action) (bool, runtime.Object, error) {
			if a.(clienttesting.DeleteAction).GetDeleteOptions().Preconditions == nil {
				return false, nil, nil // Create's own delete of an old Secret, before the failure
			}
			return true, nil, apierrors.NewInternalError(errors.New("boom"))
		})
		_, err := d.CreateMCPSandbox(context.Background(), spec)
		if err == nil || !strings.Contains(err.Error(), "roll back the MCP Secret") {
			t.Errorf("Create: %v, want the failed rollback named", err)
		}
	})
}

// TestMCPCreateRollbackSparesOthers: a rollback deletes only the ordinal objects its own Create made, by UID.
func TestMCPCreateRollbackSparesOthers(t *testing.T) {
	bg := context.Background()
	seed := func(t *testing.T, cs *fake.Clientset, id runner.MCPSandboxID, uid string) {
		t.Helper()
		objs := []runtime.Object{
			&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: mcpSecretName(id), Namespace: testNamespace, UID: k8stypes.UID(uid)}},
			&networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: mcpNetPolName(id), Namespace: testNamespace, UID: k8stypes.UID(uid)}},
			&networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: mcpProxyNetPolName(id), Namespace: testNamespace, UID: k8stypes.UID(uid)}},
		}
		for _, o := range objs {
			if err := cs.Tracker().Add(o); err != nil {
				t.Fatal(err)
			}
		}
	}
	uidOf := func(t *testing.T, cs *fake.Clientset, gvr schema.GroupVersionResource, name string) string {
		t.Helper()
		obj, err := cs.Tracker().Get(gvr, testNamespace, name)
		if apierrors.IsNotFound(err) {
			return ""
		}
		if err != nil {
			t.Fatal(err)
		}
		acc, err := meta.Accessor(obj)
		if err != nil {
			t.Fatal(err)
		}
		return string(acc.GetUID())
	}
	t.Run("an early Service failure leaves an earlier attempt's objects", func(t *testing.T) {
		d, cs, _ := newMCPTestDriver(t, Config{})
		spec := mcpTestSpec(uuid.New(), 0)
		seed(t, cs, spec.ID, "earlier")
		cs.PrependReactor("create", "services", func(clienttesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewInternalError(errors.New("boom"))
		})
		if _, err := d.CreateMCPSandbox(bg, spec); err == nil {
			t.Fatal("Create succeeded")
		}
		for _, o := range []struct {
			gvr  schema.GroupVersionResource
			name string
		}{{secretsGVR, mcpSecretName(spec.ID)}, {netpolGVR, mcpNetPolName(spec.ID)}, {netpolGVR, mcpProxyNetPolName(spec.ID)}} {
			if got := uidOf(t, cs, o.gvr, o.name); got != "earlier" {
				t.Errorf("%s %s UID %q after the rollback, want the earlier attempt's kept", o.gvr.Resource, o.name, got)
			}
		}
	})
	t.Run("a replacement made during the rollback stays", func(t *testing.T) {
		d, cs, mu, clocks := newMCPRollbackDriver(t)
		spec := cc2Spec(uuid.New())
		slowFailingRuntimeClassRead(cs, mu, clocks, func() {
			// Another replica replaces the Secret and the MCP pod's policy between this call's creates and its rollback.
			for _, o := range []struct {
				gvr schema.GroupVersionResource
				obj runtime.Object
			}{
				{secretsGVR, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: mcpSecretName(spec.ID), Namespace: testNamespace, UID: "replacement"}}},
				{netpolGVR, &networkingv1.NetworkPolicy{ObjectMeta: metav1.ObjectMeta{Name: mcpNetPolName(spec.ID), Namespace: testNamespace, UID: "replacement"}}},
			} {
				acc, _ := meta.Accessor(o.obj)
				_ = cs.Tracker().Delete(o.gvr, testNamespace, acc.GetName())
				_ = cs.Tracker().Add(o.obj)
			}
		})
		if _, err := d.CreateMCPSandbox(bg, spec); err == nil {
			t.Fatal("Create succeeded")
		}
		if got := uidOf(t, cs, secretsGVR, mcpSecretName(spec.ID)); got != "replacement" {
			t.Errorf("Secret UID %q after the rollback, want the replacement kept", got)
		}
		if got := uidOf(t, cs, netpolGVR, mcpNetPolName(spec.ID)); got != "replacement" {
			t.Errorf("MCP pod policy UID %q after the rollback, want the replacement kept", got)
		}
		if got := uidOf(t, cs, netpolGVR, mcpProxyNetPolName(spec.ID)); got != "" {
			t.Errorf("MCP proxy policy UID %q after the rollback, want this call's own removed", got)
		}
	})
}
