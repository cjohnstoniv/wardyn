// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"reflect"
	"slices"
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

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/hoptls"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The fakes below follow one rule: a reactor never calls the driver and never blocks. Fake.Invokes holds the
// fake's one lock while reactors run, so a reactor touches only cs.Tracker() or driver memory, or starts a
// goroutine the test joins after the call under test returns. A wait is held open by a pod that never reads
// Ready, never by a blocking reactor.

const (
	mcpTestDigest = "1f2e3d4c5b6a79881f2e3d4c5b6a79881f2e3d4c5b6a79881f2e3d4c5b6a7988"
	mcpTestCPURL  = "https://wardyn.wardyn-system.svc:8443"
)

var (
	netpolGVR = schema.GroupVersionResource{Group: "networking.k8s.io", Version: "v1", Resource: "networkpolicies"}
	sliceGVR  = schema.GroupVersionResource{Group: "discovery.k8s.io", Version: "v1", Resource: "endpointslices"}
)

// mcpTestCAPEM is the fixtures' control-plane CA: the proxy loads an https control_plane_url only with
// control_plane_ca_pem beside it.
var mcpTestCAPEM = sync.OnceValue(func() string {
	blob, err := hoptls.NewCA(time.Now())
	if err != nil {
		panic(err)
	}
	ca, err := hoptls.ParseCA(blob)
	if err != nil {
		panic(err)
	}
	return string(ca.CertPEM)
})

// mcpTestConfig is an MCP proxy config as the control plane renders it.
func mcpTestConfig(runID uuid.UUID) []byte {
	b, err := json.Marshal(map[string]any{
		"run_id": runID.String(), "control_plane_url": mcpTestCPURL, "control_plane_ca_pem": mcpTestCAPEM(), "run_token": "t",
		"control_plane_audience": proxy.MCPSandboxAudience, "listen": ":3128",
		"mcp_relay_inbound": map[string]any{"listen": ":3130", "token_sha256": mcpTestDigest, "upstream": "10.88.0.3:8765"},
	})
	if err != nil {
		panic(err)
	}
	return b
}

func mcpTestSpec(runID uuid.UUID, ordinal int) runner.MCPSandboxSpec {
	return runner.MCPSandboxSpec{
		ID:               runner.MCPSandboxID{RunID: runID, Ordinal: ordinal, Rank: ordinal, Class: types.CC1},
		ServerKey:        "files",
		Image:            "ghcr.io/example/agent:1",
		SecretEnv:        map[string]string{"FILES_TOKEN": "s3cret"},
		PlatformEnv:      map[string]string{"WARDYN_MCP_LAUNCH_JSON": `{"command":"/bin/cat"}`},
		ProxyConfig:      mcpTestConfig(runID),
		RelayTokenSHA256: mcpTestDigest,
	}
}

// mcpFake is the cluster around the driver: a kubelet that makes each MCP pod Ready at create unless the test
// holds it, and an API server that gives each MCP Service its own ClusterIP.
type mcpFake struct {
	mu    sync.Mutex
	hold  map[string]corev1.PodStatus // pod name -> the status it is created with instead of Ready
	svcIP map[string]string           // Service name -> the ClusterIP it gets instead of the default
}

func mcpProxyReadyStatus(ip string) corev1.PodStatus {
	return corev1.PodStatus{Phase: corev1.PodRunning, PodIP: ip, ContainerStatuses: []corev1.ContainerStatus{{
		Name: proxyContainerName, Ready: true, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
	}}}
}

func mcpReadyStatus(ip string) corev1.PodStatus {
	return corev1.PodStatus{
		Phase: corev1.PodRunning, PodIP: ip,
		InitContainerStatuses: []corev1.ContainerStatus{{
			Name: mcpInstallInit, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 0}},
		}},
		ContainerStatuses: []corev1.ContainerStatus{{
			Name: mcpContainerName, Ready: true, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
		}},
	}
}

func (f *mcpFake) kubelet(a clienttesting.Action) (bool, runtime.Object, error) {
	pod, ok := a.(clienttesting.CreateAction).GetObject().(*corev1.Pod)
	if !ok || !strings.HasPrefix(pod.Name, mcpNamePrefix) {
		return false, nil, nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if st, held := f.hold[pod.Name]; held {
		pod.Status = st
		return false, nil, nil
	}
	if pod.Labels[labelComponent] == componentMCPProxy {
		pod.Status = mcpProxyReadyStatus("10.244.1.1" + pod.Labels[labelMCPOrdinal])
	} else {
		pod.Status = mcpReadyStatus("10.244.2.1" + pod.Labels[labelMCPOrdinal])
	}
	return false, nil, nil
}

// mcpDefaultServiceIP is 10.96.20.<n+1> for rank n's proxy Service and 10.96.30.<n+1> for its host Service.
func mcpDefaultServiceIP(name string) string {
	i := strings.LastIndex(name, "-m")
	if i < 0 || len(name) < i+4 {
		return ""
	}
	n, err := strconv.Atoi(name[i+3:])
	if err != nil {
		return ""
	}
	switch name[i+2] {
	case 'p':
		return fmt.Sprintf("10.96.20.%d", n+1)
	case 'h':
		return fmt.Sprintf("10.96.30.%d", n+1)
	}
	return ""
}

func (f *mcpFake) serviceIP(a clienttesting.Action) (bool, runtime.Object, error) {
	svc, ok := a.(clienttesting.CreateAction).GetObject().(*corev1.Service)
	if !ok || svc.Spec.ClusterIP != "" {
		return false, nil, nil
	}
	f.mu.Lock()
	ip, set := f.svcIP[svc.Name]
	f.mu.Unlock()
	if !set {
		ip = mcpDefaultServiceIP(svc.Name)
	}
	svc.Spec.ClusterIP = ip
	return false, nil, nil
}

func (f *mcpFake) holdPod(name string, st corev1.PodStatus) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hold[name] = st
}

// newMCPTestDriver is newTestDriver with pod UIDs, the mcpFake reactors, the runs namespace proven enforced and
// no recorded action.
func newMCPTestDriver(t *testing.T, cfg Config) (*Driver, *fake.Clientset, *mcpFake) {
	t.Helper()
	d, cs := newTestDriver(t, cfg)
	installPodUIDReactor(cs)
	f := &mcpFake{hold: map[string]corev1.PodStatus{}, svcIP: map[string]string{}}
	installObjectUIDReactor(cs)
	installUIDPreconditionReactor(cs)
	cs.PrependReactor("create", "pods", f.kubelet)
	cs.PrependReactor("create", "services", f.serviceIP)
	setMCPNetPol(d, netPolProven)
	cs.ClearActions()
	return d, cs, f
}

// installObjectUIDReactor gives each created Secret and NetworkPolicy a UID, as the API server does.
func installObjectUIDReactor(cs *fake.Clientset) {
	for _, res := range []string{"secrets", "networkpolicies"} {
		cs.PrependReactor("create", res, func(a clienttesting.Action) (bool, runtime.Object, error) {
			if acc, err := meta.Accessor(a.(clienttesting.CreateAction).GetObject()); err == nil && acc.GetUID() == "" {
				acc.SetUID(k8stypes.UID("uid-" + acc.GetName()))
			}
			return false, nil, nil
		})
	}
}

// installUIDPreconditionReactor refuses a delete whose UID precondition names another object than the one stored,
// with the API server's 409. The fake's own delete ignores preconditions.
func installUIDPreconditionReactor(cs *fake.Clientset) {
	cs.PrependReactor("delete", "*", func(a clienttesting.Action) (bool, runtime.Object, error) {
		da, ok := a.(clienttesting.DeleteAction)
		if !ok {
			return false, nil, nil
		}
		p := da.GetDeleteOptions().Preconditions
		if p == nil || p.UID == nil {
			return false, nil, nil
		}
		obj, err := cs.Tracker().Get(a.GetResource(), a.GetNamespace(), da.GetName())
		if err != nil {
			return false, nil, nil
		}
		if acc, err := meta.Accessor(obj); err == nil && acc.GetUID() != *p.UID {
			return true, nil, apierrors.NewConflict(a.GetResource().GroupResource(), da.GetName(), errors.New("the UID in the precondition is not the object's"))
		}
		return false, nil, nil
	})
}

func statePtr(s netPolState) *netPolState { return &s }

func setMCPNetPol(d *Driver, s netPolState) {
	d.netPol.Store(&netPolVerdict{byNS: map[string]nsVerdict{d.defaultNamespace(): {state: s}}})
}

// mcpAct is one recorded API call: its verb (delete-collection as the Role spells it), resource and object name.
type mcpAct struct{ verb, res, name string }

func mcpActions(cs *fake.Clientset) []mcpAct {
	var out []mcpAct
	for _, a := range cs.Actions() {
		x := mcpAct{verb: strings.ReplaceAll(a.GetVerb(), "-", ""), res: a.GetResource().Resource}
		switch v := a.(type) {
		case clienttesting.CreateAction: // and update: the same method set
			if acc, err := meta.Accessor(v.GetObject()); err == nil {
				x.name = acc.GetName()
			}
		case clienttesting.GetAction: // and delete
			x.name = v.GetName()
		}
		out = append(out, x)
	}
	return out
}

// mcpIndex is the index of the first action of verb on res named name ("" names any), or -1.
func mcpIndex(acts []mcpAct, verb, res, name string) int {
	for i, a := range acts {
		if a.verb == verb && a.res == res && (name == "" || a.name == name) {
			return i
		}
	}
	return -1
}

func mcpCount(acts []mcpAct, verb, res, name string) int {
	n := 0
	for _, a := range acts {
		if a.verb == verb && a.res == res && (name == "" || a.name == name) {
			n++
		}
	}
	return n
}

// mcpDeleteUID is the UID precondition of the first pods delete of name, or "".
func mcpDeleteUID(cs *fake.Clientset, name string) string {
	for _, a := range cs.Actions() {
		da, ok := a.(clienttesting.DeleteAction)
		if !ok || a.GetVerb() != "delete" || a.GetResource().Resource != "pods" || da.GetName() != name {
			continue
		}
		if p := da.GetDeleteOptions().Preconditions; p != nil && p.UID != nil {
			return string(*p.UID)
		}
		return ""
	}
	return ""
}

// waitForPod waits until the tracker holds name, as a Start in another goroutine creates it.
func waitForPod(t *testing.T, cs *fake.Clientset, name string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := cs.Tracker().Get(podsGVR, testNamespace, name); err == nil {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("pod %s was never created", name)
}

func mcpExists(t *testing.T, cs *fake.Clientset, gvr schema.GroupVersionResource, name string) bool {
	t.Helper()
	_, err := cs.Tracker().Get(gvr, testNamespace, name)
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatalf("tracker get %s %s: %v", gvr.Resource, name, err)
	}
	return err == nil
}

// assertNoOrdinalObjects: no pod, Secret or per-ordinal policy of id exists.
func assertNoOrdinalObjects(t *testing.T, cs *fake.Clientset, id runner.MCPSandboxID) {
	t.Helper()
	for _, o := range []struct {
		gvr  schema.GroupVersionResource
		name string
	}{
		{podsGVR, mcpPodName(id)}, {podsGVR, mcpProxyPodName(id)}, {secretsGVR, mcpSecretName(id)},
		{netpolGVR, mcpNetPolName(id)}, {netpolGVR, mcpProxyNetPolName(id)},
	} {
		if mcpExists(t, cs, o.gvr, o.name) {
			t.Errorf("%s %s exists, want none", o.gvr.Resource, o.name)
		}
	}
}

// sliceEndpoints is the addresses of the named EndpointSlice, nil when it is missing or empty.
func sliceEndpoints(t *testing.T, cs *fake.Clientset, name string) []string {
	t.Helper()
	obj, err := cs.Tracker().Get(sliceGVR, testNamespace, name)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, ep := range obj.(*discoveryv1.EndpointSlice).Endpoints {
		out = append(out, ep.Addresses...)
	}
	return out
}

// createStarted creates and starts ordinal n, at rank n, of runID with every pod Ready.
func createStarted(t *testing.T, d *Driver, runID uuid.UUID, n int) runner.MCPSandbox {
	t.Helper()
	spec := mcpTestSpec(runID, n)
	sb, err := d.CreateMCPSandbox(context.Background(), spec)
	if err != nil {
		t.Fatalf("CreateMCPSandbox %d: %v", n, err)
	}
	if err := d.StartMCPSandbox(context.Background(), spec.ID); err != nil {
		t.Fatalf("StartMCPSandbox %d: %v", n, err)
	}
	return sb
}

func getNetPol(t *testing.T, cs *fake.Clientset, ns, name string) *networkingv1.NetworkPolicy {
	t.Helper()
	obj, err := cs.Tracker().Get(netpolGVR, ns, name)
	if err != nil {
		t.Fatalf("NetworkPolicy %s: %v", name, err)
	}
	return obj.(*networkingv1.NetworkPolicy)
}

// selects reports whether sel matches the labels of the run's component, of ordinal ord when ord is not "".
func selects(t *testing.T, sel *metav1.LabelSelector, runID uuid.UUID, component, ord string) bool {
	t.Helper()
	s, err := metav1.LabelSelectorAsSelector(sel)
	if err != nil {
		t.Fatal(err)
	}
	l := wardynLabels(runID, component, nil)
	if ord != "" {
		l[labelMCPOrdinal] = ord
	}
	return s.Matches(labels.Set(l))
}

func portsOf(ports []networkingv1.NetworkPolicyPort) []int32 {
	var out []int32
	for _, p := range ports {
		if p.Port != nil {
			out = append(out, p.Port.IntVal)
		}
	}
	return out
}

func pendingOf(t *testing.T, d *Driver, id runner.MCPSandboxID) *mcpPending {
	t.Helper()
	v, ok := d.mcpPending.Load(mcpKey{id.RunID, id.Ordinal})
	if !ok {
		t.Fatalf("no pending entry for %+v", id)
	}
	return v.(*mcpPending)
}

func TestMCPNetworkPolicies(t *testing.T) {
	d, cs, _ := newMCPTestDriver(t, Config{})
	runID := uuid.New()
	spec := mcpTestSpec(runID, 0)
	if _, err := d.CreateMCPSandbox(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	other := uuid.New()

	deny := getNetPol(t, cs, testNamespace, mcpDenyPolicyName(runID))
	if !selects(t, &deny.Spec.PodSelector, runID, componentMCP, "3") || !selects(t, &deny.Spec.PodSelector, runID, componentMCPProxy, "0") ||
		selects(t, &deny.Spec.PodSelector, runID, componentProxy, "") || selects(t, &deny.Spec.PodSelector, runID, componentAgent, "") ||
		selects(t, &deny.Spec.PodSelector, other, componentMCP, "0") {
		t.Errorf("mcp-deny selector %+v: want every MCP and MCP proxy pod of the run, and nothing else", deny.Spec.PodSelector)
	}
	if len(deny.Spec.PolicyTypes) != 2 || len(deny.Spec.Ingress) != 0 || len(deny.Spec.Egress) != 0 {
		t.Errorf("mcp-deny types %v ingress %d egress %d: want both types and no rule", deny.Spec.PolicyTypes, len(deny.Spec.Ingress), len(deny.Spec.Egress))
	}

	relay := getNetPol(t, cs, testNamespace, mcpRelayPolicyName(runID))
	if !selects(t, &relay.Spec.PodSelector, runID, componentProxy, "") || selects(t, &relay.Spec.PodSelector, runID, componentMCPProxy, "0") {
		t.Errorf("relay policy selector %+v: want the run's agent proxy only", relay.Spec.PodSelector)
	}
	if len(relay.Spec.Egress) != 1 || !slices.Equal(portsOf(relay.Spec.Egress[0].Ports), []int32{3130}) ||
		len(relay.Spec.Egress[0].To) != 1 || !selects(t, relay.Spec.Egress[0].To[0].PodSelector, runID, componentMCPProxy, "2") {
		t.Errorf("relay policy egress %+v: want the relay port to the run's MCP proxies", relay.Spec.Egress)
	}

	pod := getNetPol(t, cs, testNamespace, mcpNetPolName(spec.ID))
	if !selects(t, &pod.Spec.PodSelector, runID, componentMCP, "0") || selects(t, &pod.Spec.PodSelector, runID, componentMCP, "1") {
		t.Errorf("MCP pod policy selector %+v: want ordinal 0's MCP pod", pod.Spec.PodSelector)
	}
	if len(pod.Spec.Ingress) != 1 || !slices.Equal(portsOf(pod.Spec.Ingress[0].Ports), []int32{mcpHostPort}) ||
		!selects(t, pod.Spec.Ingress[0].From[0].PodSelector, runID, componentMCPProxy, "0") || selects(t, pod.Spec.Ingress[0].From[0].PodSelector, runID, componentMCPProxy, "1") {
		t.Errorf("MCP pod ingress %+v: want the host port from its own proxy", pod.Spec.Ingress)
	}
	if len(pod.Spec.Egress) != 1 || !slices.Equal(portsOf(pod.Spec.Egress[0].Ports), portsOf(agentToProxyPorts())) ||
		!selects(t, pod.Spec.Egress[0].To[0].PodSelector, runID, componentMCPProxy, "0") {
		t.Errorf("MCP pod egress %+v: want the proxy's ports to its own proxy", pod.Spec.Egress)
	}

	px := getNetPol(t, cs, testNamespace, mcpProxyNetPolName(spec.ID))
	if len(px.Spec.Ingress) != 2 ||
		!slices.Equal(portsOf(px.Spec.Ingress[0].Ports), portsOf(agentToProxyPorts())) || !selects(t, px.Spec.Ingress[0].From[0].PodSelector, runID, componentMCP, "0") ||
		!slices.Equal(portsOf(px.Spec.Ingress[1].Ports), []int32{3130}) || !selects(t, px.Spec.Ingress[1].From[0].PodSelector, runID, componentProxy, "") {
		t.Errorf("MCP proxy ingress %+v: want its MCP pod on the proxy's ports and the agent proxy on the relay port", px.Spec.Ingress)
	}
	plan, _, err := d.proxyEgressPlanFor(context.Background(), false, mcpTestCPURL)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(px.Spec.Egress); n != len(plan)+1 || !reflect.DeepEqual(px.Spec.Egress[:n-1], plan) ||
		!slices.Equal(portsOf(px.Spec.Egress[n-1].Ports), []int32{mcpHostPort}) || !selects(t, px.Spec.Egress[n-1].To[0].PodSelector, runID, componentMCP, "0") {
		t.Errorf("MCP proxy egress %+v: want the agent proxy's plan plus the host port to its MCP pod", px.Spec.Egress)
	}

	t.Run("No network", func(t *testing.T) {
		var asked []string
		d, cs, _ := newMCPTestDriver(t, Config{ControlPlanePeer: noNetworkPeer(), LookupHost: noNetworkLookup(&asked, []string{"10.96.0.9"}, nil)})
		spec := mcpTestSpec(uuid.New(), 0)
		spec.NoNetwork = true
		if _, err := d.CreateMCPSandbox(context.Background(), spec); err != nil {
			t.Fatal(err)
		}
		px := getNetPol(t, cs, testNamespace, mcpProxyNetPolName(spec.ID))
		if len(px.Spec.Egress) != 2 || px.Spec.Egress[0].To[0].NamespaceSelector == nil ||
			px.Spec.Egress[0].To[0].NamespaceSelector.MatchLabels["kubernetes.io/metadata.name"] != "wardyn-system" ||
			!slices.Equal(portsOf(px.Spec.Egress[0].Ports), []int32{8443}) || !slices.Equal(portsOf(px.Spec.Egress[1].Ports), []int32{mcpHostPort}) {
			t.Errorf("No network MCP proxy egress %+v: want Wardyn's pods, then its MCP pod", px.Spec.Egress)
		}
		pin := corev1.HostAlias{IP: "10.96.0.9", Hostnames: []string{"wardyn.wardyn-system.svc"}}
		if !slices.ContainsFunc(pendingOf(t, d, spec.ID).proxyPod.Spec.HostAliases, func(h corev1.HostAlias) bool { return reflect.DeepEqual(h, pin) }) {
			t.Errorf("MCP proxy pod host aliases %+v: want the control plane pin %+v", pendingOf(t, d, spec.ID).proxyPod.Spec.HostAliases, pin)
		}
	})
}

func TestMCPProxyConfigRewritten(t *testing.T) {
	runID := uuid.New()
	var in map[string]any
	if err := json.Unmarshal(mcpTestConfig(runID), &in); err != nil {
		t.Fatal(err)
	}
	in["listen"] = "127.0.0.1:3128"
	raw, _ := json.Marshal(in)
	c, err := decodeMCPProxyConfig(raw, mcpTestDigest)
	if err != nil {
		t.Fatal(err)
	}
	out, err := c.encode("10.96.30.1")
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	inbound, _ := got["mcp_relay_inbound"].(map[string]any)
	if got["listen"] != ":3128" || inbound["listen"] != ":3130" || inbound["upstream"] != "10.96.30.1:8765" {
		t.Errorf("rewritten keys: listen %v, relay listen %v, upstream %v", got["listen"], inbound["listen"], inbound["upstream"])
	}
	for _, k := range []string{"run_id", "run_token", "control_plane_url", "control_plane_ca_pem", "control_plane_audience"} {
		if got[k] != in[k] {
			t.Errorf("key %s = %v, want %v kept", k, got[k], in[k])
		}
	}
	if inbound["token_sha256"] != mcpTestDigest {
		t.Errorf("token_sha256 %v, want it kept", inbound["token_sha256"])
	}
	if _, err := proxy.LoadConfigBytes(out); err != nil {
		t.Errorf("LoadConfigBytes: %v", err)
	}
	if _, err := decodeMCPProxyConfig(raw, strings.Repeat("0", 64)); err == nil {
		t.Error("a config whose token digest is not the spec's was accepted")
	}
}

func TestMCPPodSpec(t *testing.T) {
	const ns = "wardyn-runs-b"
	d, cs, _ := newMCPTestDriver(t, Config{
		Namespaces:          []string{ns},
		SandboxPlacement:    `{"podLabels":{"wardyn.mcp-ordinal":"9"}}`,
		ConfinementRuntimes: map[types.ConfinementClass]string{types.CC2: "gvisor"},
	})
	mustCreateRuntimeClass(t, cs, "gvisor", "runsc")
	runID := uuid.New()
	spec := mcpTestSpec(runID, 0)
	spec.ID.Class = types.CC2
	spec.ImageArches = []string{"arm64"}
	spec.Resources.DiskMiB = 512
	spec.Resources.LifetimeCap = time.Hour // the server's pod ends at its run's cap, as the agent's does
	spec.ManagedFiles = []runner.ManagedFile{
		{Path: runner.ManagedFileDir + "/managed-settings.json", Mode: 0o444, Content: []byte("{}")},
		{Path: runner.ComponentSecretDir + "/files-token", Mode: 0o400, AgentOwned: true, Content: []byte("tok")},
	}
	if _, err := d.CreateMCPSandbox(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	pod := pendingOf(t, d, spec.ID).mcpPod
	if pod.Namespace != ns || pod.Labels[labelMCPOrdinal] != "0" || pod.Labels[labelComponent] != componentMCP {
		t.Errorf("pod %s/%s labels %v: want namespace %s, ordinal 0 over the operator's 9", pod.Namespace, pod.Name, pod.Labels, ns)
	}
	if pod.Labels[labelConfinementClass] != "CC2" {
		t.Errorf("server pod class label = %q, want CC2 from the server's id", pod.Labels[labelConfinementClass])
	}
	s := pod.Spec
	if s.EnableServiceLinks == nil || *s.EnableServiceLinks {
		t.Errorf("EnableServiceLinks %v, want an explicit false", s.EnableServiceLinks)
	}
	if s.RestartPolicy != corev1.RestartPolicyNever || s.ActiveDeadlineSeconds == nil || s.AutomountServiceAccountToken == nil || *s.AutomountServiceAccountToken ||
		s.HostNetwork || s.HostPID || s.HostIPC || s.DNSPolicy != corev1.DNSNone || !slices.Equal(s.DNSConfig.Nameservers, []string{"10.96.20.1"}) {
		t.Errorf("pod spec restart %s deadline %v token %v host net %v DNS %s %+v", s.RestartPolicy, s.ActiveDeadlineSeconds, s.AutomountServiceAccountToken, s.HostNetwork, s.DNSPolicy, s.DNSConfig)
	}
	if s.RuntimeClassName == nil || *s.RuntimeClassName != "gvisor" {
		t.Errorf("RuntimeClassName %v, want gvisor for CC2", s.RuntimeClassName)
	}
	if s.NodeSelector[corev1.LabelArchStable] != "arm64" {
		t.Errorf("node selector %v, want arm64 only", s.NodeSelector)
	}
	if s.Affinity != nil && strings.Contains(fmt.Sprint(s.Affinity), "amd64") {
		t.Errorf("affinity %+v names another architecture", s.Affinity)
	}
	scratchVols, scratch := ephemeralScratchVolumes(512, false)
	wantVols := []string{mcpHostVolume, mcpPresentVolume, managedFileVolumeName(0), agentSecretsSourceVolume, agentSecretsVolume}
	for _, v := range scratchVols {
		wantVols = append(wantVols, v.Name)
	}
	var gotVols []string
	for _, v := range s.Volumes {
		gotVols = append(gotVols, v.Name)
		if v.HostPath != nil {
			t.Errorf("volume %s is a host path", v.Name)
		}
	}
	slices.Sort(wantVols)
	slices.Sort(gotVols)
	if !slices.Equal(gotVols, wantVols) {
		t.Errorf("volumes %v, want exactly %v", gotVols, wantVols)
	}
	hostDir := path.Dir(runner.MCPHostPath)
	ic := s.InitContainers[0]
	if ic.Name != mcpInstallInit || ic.Image != d.cfg.ProxyImage || !slices.Equal(ic.Command, []string{mcpHostImagePath, "-install-to", hostDir}) {
		t.Errorf("init container %s %s %v", ic.Name, ic.Image, ic.Command)
	}
	var mc corev1.Container
	for _, c := range s.Containers {
		if c.Name == mcpContainerName {
			mc = c
		}
	}
	if !slices.Contains(mc.Command, runner.MCPHostPath) || !reflect.DeepEqual(mc.SecurityContext, agentSecurityContext()) {
		t.Errorf("mcp container command %v security %+v", mc.Command, mc.SecurityContext)
	}
	want := append([]corev1.VolumeMount{
		{Name: mcpHostVolume, MountPath: hostDir, ReadOnly: true},
		{Name: managedFileVolumeName(0), MountPath: runner.ManagedFileDir, ReadOnly: true},
		{Name: agentSecretsVolume, MountPath: runner.ComponentSecretDir},
	}, scratch...)
	for _, m := range want {
		if !slices.ContainsFunc(mc.VolumeMounts, func(g corev1.VolumeMount) bool {
			return g.Name == m.Name && g.MountPath == m.MountPath && (!m.ReadOnly || g.ReadOnly)
		}) {
			t.Errorf("mcp container lacks mount %s at %s; mounts %+v", m.Name, m.MountPath, mc.VolumeMounts)
		}
	}
	if len(mc.VolumeMounts) != len(want) {
		t.Errorf("mcp container mounts %+v, want exactly %+v", mc.VolumeMounts, want)
	}
	if !slices.ContainsFunc(s.Volumes, func(v corev1.Volume) bool { return v.Name == agentSecretsVolume && v.EmptyDir != nil }) {
		t.Error("no staging emptyDir among the volumes")
	}
	if mc.Env == nil || !slices.ContainsFunc(mc.Env, func(e corev1.EnvVar) bool {
		return e.Name == "HTTPS_PROXY" && e.Value == "http://"+mcpProxyHostname+":"+strconv.Itoa(runner.ProxyListenPort)
	}) {
		t.Errorf("mcp container env %+v: want HTTPS_PROXY at its own proxy", mc.Env)
	}
	assertPresenceVolume(t, pod, mcpSecretName(spec.ID))

	t.Run("no secret and no file", func(t *testing.T) {
		d, _, _ := newMCPTestDriver(t, Config{})
		spec := mcpTestSpec(uuid.New(), 1)
		spec.SecretEnv = nil
		if _, err := d.CreateMCPSandbox(context.Background(), spec); err != nil {
			t.Fatal(err)
		}
		assertPresenceVolume(t, pendingOf(t, d, spec.ID).mcpPod, mcpSecretName(spec.ID))
	})
}

// assertPresenceVolume: the presence volume is the server's Secret, not optional, with the one presence key,
// mounted read-only on install-mcp-host and on no other container.
func assertPresenceVolume(t *testing.T, pod *corev1.Pod, secret string) {
	t.Helper()
	i := slices.IndexFunc(pod.Spec.Volumes, func(v corev1.Volume) bool { return v.Name == mcpPresentVolume })
	if i < 0 {
		t.Fatal("no presence volume")
	}
	src := pod.Spec.Volumes[i].Secret
	if src == nil || src.SecretName != secret || src.Optional == nil || *src.Optional || len(src.Items) != 1 || src.Items[0].Key != mcpSecretPresentKey {
		t.Errorf("presence volume %+v: want Secret %s, not optional, the one key %s", src, secret, mcpSecretPresentKey)
	}
	for _, c := range slices.Concat(pod.Spec.InitContainers, pod.Spec.Containers) {
		mounted := slices.ContainsFunc(c.VolumeMounts, func(m corev1.VolumeMount) bool { return m.Name == mcpPresentVolume && m.ReadOnly })
		if mounted != (c.Name == mcpInstallInit) {
			t.Errorf("container %s mounts the presence volume: %v", c.Name, mounted)
		}
	}
}

func TestMCPProxyPodSpec(t *testing.T) {
	d, _, _ := newMCPTestDriver(t, Config{})
	spec := mcpTestSpec(uuid.New(), 2)
	if _, err := d.CreateMCPSandbox(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	pod := pendingOf(t, d, spec.ID).proxyPod
	if pod.Labels[labelConfinementClass] != "CC1" {
		t.Errorf("proxy pod class label = %q, want CC1 from the server's id", pod.Labels[labelConfinementClass])
	}
	if pod.Name != mcpProxyPodName(spec.ID) || pod.Labels[labelComponent] != componentMCPProxy || pod.Labels[labelMCPOrdinal] != "2" {
		t.Errorf("proxy pod %s labels %v", pod.Name, pod.Labels)
	}
	if !slices.ContainsFunc(pod.Spec.Volumes, func(v corev1.Volume) bool { return v.Secret != nil && v.Secret.SecretName == mcpSecretName(spec.ID) }) {
		t.Error("the proxy pod does not read the server's Secret")
	}
	dns := false
	for _, c := range slices.Concat(pod.Spec.InitContainers, pod.Spec.Containers) {
		dns = dns || slices.ContainsFunc(c.Env, func(e corev1.EnvVar) bool { return e.Name == proxy.DNSListenEnv && e.Value == ":53" })
	}
	if !dns {
		t.Error("the proxy pod does not serve DNS on :53")
	}
}

func TestMCPSecretIsItsOwn(t *testing.T) {
	d, cs, _ := newMCPTestDriver(t, Config{})
	runID := uuid.New()
	for n := range 2 {
		spec := mcpTestSpec(runID, n)
		if _, err := d.CreateMCPSandbox(context.Background(), spec); err != nil {
			t.Fatal(err)
		}
		e := pendingOf(t, d, spec.ID)
		for _, pod := range []*corev1.Pod{e.proxyPod, e.mcpPod} {
			for _, v := range pod.Spec.Volumes {
				if v.Secret != nil && v.Secret.SecretName != mcpSecretName(spec.ID) {
					t.Errorf("pod %s mounts Secret %s, want only %s", pod.Name, v.Secret.SecretName, mcpSecretName(spec.ID))
				}
			}
			for _, c := range slices.Concat(pod.Spec.InitContainers, pod.Spec.Containers) {
				for _, ev := range c.Env {
					if ev.ValueFrom != nil && ev.ValueFrom.SecretKeyRef != nil && ev.ValueFrom.SecretKeyRef.Name != mcpSecretName(spec.ID) {
						t.Errorf("pod %s env %s reads Secret %s", pod.Name, ev.Name, ev.ValueFrom.SecretKeyRef.Name)
					}
				}
			}
		}
	}
	if mcpSecretName(mcpTestSpec(runID, 0).ID) == mcpSecretName(mcpTestSpec(runID, 1).ID) {
		t.Error("two ordinals share a Secret name")
	}
	if !mcpExists(t, cs, secretsGVR, mcpSecretName(mcpTestSpec(runID, 1).ID)) {
		t.Error("ordinal 1's Secret is missing")
	}
}

func TestMCPPodStartState(t *testing.T) {
	terminated := func(code int32) corev1.ContainerState {
		return corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: code}}
	}
	base := func(mutate func(*corev1.Pod)) *corev1.Pod {
		p := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "wardyn-mcp-x-0"}, Status: mcpReadyStatus("10.244.2.10")}
		p.Status.InitContainerStatuses = append(p.Status.InitContainerStatuses, corev1.ContainerStatus{Name: stageAgentSecretsName, State: terminated(0)})
		if mutate != nil {
			mutate(p)
		}
		return p
	}
	now := metav1.Now()
	for name, c := range map[string]struct {
		pod     *corev1.Pod
		ready   bool
		errName string // "" for no error
	}{
		"ready":              {base(nil), true, ""},
		"running, not ready": {base(func(p *corev1.Pod) { p.Status.ContainerStatuses[0].Ready = false }), false, ""},
		"ready, no address":  {base(func(p *corev1.Pod) { p.Status.PodIP = "" }), false, ""},
		"init exit 1":        {base(func(p *corev1.Pod) { p.Status.InitContainerStatuses[0].State = terminated(1) }), false, mcpInstallInit},
		"mcp exited 0":       {base(func(p *corev1.Pod) { p.Status.ContainerStatuses[0].State = terminated(0) }), false, "exit code 0"},
		"terminal waiting": {base(func(p *corev1.Pod) {
			p.Status.ContainerStatuses[0].State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ImagePullBackOff"}}
		}), false, mcpContainerName},
		"being deleted": {base(func(p *corev1.Pod) { p.DeletionTimestamp = &now }), false, "wardyn-mcp-x-0"},
		"failed":        {base(func(p *corev1.Pod) { p.Status.Phase = corev1.PodFailed }), false, "wardyn-mcp-x-0"},
	} {
		t.Run(name, func(t *testing.T) {
			ready, err := mcpPodStartState(c.pod)
			if ready != c.ready || (err != nil) != (c.errName != "") || (err != nil && !strings.Contains(err.Error(), c.errName)) {
				t.Errorf("mcpPodStartState = %v, %v; want ready %v, error naming %q", ready, err, c.ready, c.errName)
			}
		})
	}
}

func TestEmptyMCPSlicesNeverCreates(t *testing.T) {
	d, cs, _ := newMCPTestDriver(t, Config{})
	for name, eps := range map[string][]discoveryv1.Endpoint{"named": {{Addresses: []string{"10.244.1.10"}}}, "empty": nil} {
		sl := &discoveryv1.EndpointSlice{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace}, AddressType: discoveryv1.AddressTypeIPv4, Endpoints: eps}
		if err := cs.Tracker().Add(sl); err != nil {
			t.Fatal(err)
		}
	}
	if err := d.emptyMCPSlices(context.Background(), testNamespace, "missing", "named", "empty"); err != nil {
		t.Fatal(err)
	}
	acts := mcpActions(cs)
	if mcpCount(acts, "create", "endpointslices", "") != 0 || mcpCount(acts, "update", "endpointslices", "named") != 1 ||
		mcpCount(acts, "update", "endpointslices", "empty") != 0 || len(sliceEndpoints(t, cs, "named")) != 0 {
		t.Errorf("actions %v: want one update of the named slice and no other write", acts)
	}
}

func TestClassesMCPKinds(t *testing.T) {
	d, _, _ := newMCPTestDriver(t, Config{})
	got, err := d.Classes(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got.MCPSandboxKinds, []types.MachineKind{types.MachineContainer}) {
		t.Errorf("proven: kinds %v, want [container]", got.MCPSandboxKinds)
	}
	setMCPNetPol(d, netPolAcknowledged)
	if got, err := d.Classes(context.Background()); err != nil || got.MCPSandboxKinds != nil {
		t.Errorf("acknowledged: kinds %v, %v; want none", got.MCPSandboxKinds, err)
	}
	setMCPNetPol(d, netPolProven)
	d.cfg.RunnerID = "runner-1"
	if k := d.mcpSandboxKinds(d.netPol.Load()); k != nil {
		t.Errorf("runner mode: kinds %v, want none", k)
	}
}

func TestExecAttachExecStreamRefuseMCPRefs(t *testing.T) {
	d, cs, _ := newMCPTestDriver(t, Config{})
	id := mcpTestSpec(uuid.New(), 0).ID
	ctx := context.Background()
	for _, ref := range []string{mcpPodName(id), mcpProxyPodName(id)} {
		if _, err := d.Exec(ctx, ref, []string{"sh"}); !errors.Is(err, errMCPNoShell) {
			t.Errorf("Exec %s: %v", ref, err)
		}
		if _, err := d.Attach(ctx, ref, runner.AttachOptions{}); !errors.Is(err, errMCPNoShell) {
			t.Errorf("Attach %s: %v", ref, err)
		}
		if _, err := d.ExecStream(ctx, ref, runner.ExecSpec{}); !errors.Is(err, errMCPNoShell) {
			t.Errorf("ExecStream %s: %v", ref, err)
		}
	}
	for _, a := range mcpActions(cs) {
		if a.verb != "list" && a.verb != "watch" { // the shared pod watch may run in the background
			t.Errorf("a refused call reached the API: %v", a)
		}
	}
}

func isMCPServiceName(name string) bool { return mcpDefaultServiceIP(name) != "" }

func TestTeardownDeletesMCPServices(t *testing.T) {
	for _, row := range []string{"with MCP", "without MCP", "created between the reads"} {
		t.Run(row, func(t *testing.T) {
			d, cs, _ := newMCPTestDriver(t, Config{})
			runID := uuid.New()
			agent := createAgentPodFixture(t, cs, runID, "agent:1", nil)
			switch row {
			case "with MCP":
				createStarted(t, d, runID, 0)
			case "created between the reads":
				var once sync.Once
				cs.PrependReactor("list", "networkpolicies", func(a clienttesting.Action) (bool, runtime.Object, error) {
					if !strings.Contains(a.(clienttesting.ListAction).GetListRestrictions().Labels.String(), componentMCPRelay) {
						return false, nil, nil
					}
					handled := false
					once.Do(func() {
						handled = true
						_ = cs.Tracker().Add(mcpRelayPolicy(testNamespace, runID, 3130, nil))
					})
					if handled { // the first read saw none; the policy lands before the second
						return true, &networkingv1.NetworkPolicyList{}, nil
					}
					return false, nil, nil
				})
			}
			cs.ClearActions()
			if err := d.KillSandbox(context.Background(), agent); err != nil {
				t.Fatal(err)
			}
			acts := mcpActions(cs)
			npDel := mcpIndex(acts, "deletecollection", "networkpolicies", "")
			runSvc := -1
			for i, a := range acts {
				if a.verb == "delete" && a.res == "services" && !isMCPServiceName(a.name) {
					runSvc = i
				}
			}
			n := 0
			for i, a := range acts {
				if a.verb != "delete" || a.res != "services" || !isMCPServiceName(a.name) {
					continue
				}
				n++
				if i < runSvc || (npDel >= 0 && i > npDel) {
					t.Errorf("MCP Service delete %s at %d: want it after the run's Service (%d), before the policies (%d)", a.name, i, runSvc, npDel)
				}
			}
			want := 2 * runner.MCPSandboxMax
			if row == "without MCP" {
				want = 0
			}
			if n != want {
				t.Errorf("%d MCP Service deletes, want %d; actions %v", n, want, acts)
			}
		})
	}
}

// mcpSliceDeleteCollections is the indexes of endpointslices delete-collections whose selector names the MCP pods.
func mcpSliceDeleteCollections(cs *fake.Clientset) []int {
	var out []int
	for i, a := range cs.Actions() {
		dc, ok := a.(clienttesting.DeleteCollectionAction)
		if ok && a.GetResource().Resource == "endpointslices" && strings.Contains(dc.GetListRestrictions().Labels.String(), componentMCPProxy) {
			out = append(out, i)
		}
	}
	return out
}

func TestTeardownDropsMCPSlicesBeforePods(t *testing.T) {
	for _, row := range []string{"with MCP", "a 500 on the slice delete", "without MCP"} {
		t.Run(row, func(t *testing.T) {
			d, cs, _ := newMCPTestDriver(t, Config{})
			runID := uuid.New()
			agent := createAgentPodFixture(t, cs, runID, "agent:1", nil)
			if row != "without MCP" {
				createStarted(t, d, runID, 0)
			}
			if row == "a 500 on the slice delete" {
				cs.PrependReactor("delete-collection", "endpointslices", func(a clienttesting.Action) (bool, runtime.Object, error) {
					if strings.Contains(a.(clienttesting.DeleteCollectionAction).GetListRestrictions().Labels.String(), componentMCPProxy) {
						return true, nil, apierrors.NewInternalError(errors.New("boom"))
					}
					return false, nil, nil
				})
			}
			cs.ClearActions()
			if err := d.KillSandbox(context.Background(), agent); err != nil {
				t.Fatal(err)
			}
			acts := mcpActions(cs)
			mcpDC := mcpSliceDeleteCollections(cs)
			if row == "without MCP" {
				// Only the MCP reads are counted: teardown also lists the run's proxied extra policies (runHasExtras).
				n := 0
				for _, a := range cs.Actions() {
					if la, ok := a.(clienttesting.ListAction); ok && a.GetResource().Resource == "networkpolicies" &&
						strings.Contains(la.GetListRestrictions().Labels.String(), componentMCPRelay) {
						n++
					}
				}
				if n != 2 || len(mcpDC) != 0 {
					t.Errorf("%d MCP networkpolicies lists and %d MCP slice deletes, want 2 and 0", n, len(mcpDC))
				}
				return
			}
			podsDC := mcpIndex(acts, "deletecollection", "pods", "")
			if len(mcpDC) == 0 || podsDC < 0 || mcpDC[0] > podsDC {
				t.Errorf("MCP slice delete at %v, pods delete at %d: want the slices first", mcpDC, podsDC)
			}
			id := mcpTestSpec(runID, 0).ID
			assertNoOrdinalObjects(t, cs, id)
			for _, o := range []struct {
				gvr  schema.GroupVersionResource
				name string
			}{{servicesGVR, mcpProxySvcName(runID, 0)}, {servicesGVR, mcpHostSvcName(runID, 0)}, {netpolGVR, mcpDenyPolicyName(runID)}, {netpolGVR, mcpRelayPolicyName(runID)}} {
				if mcpExists(t, cs, o.gvr, o.name) {
					t.Errorf("%s %s remains after teardown", o.gvr.Resource, o.name)
				}
			}
		})
	}
}

func TestSweepReachesRunByMCPRelayNetPol(t *testing.T) {
	for name, build := range map[string]func(uuid.UUID) *networkingv1.NetworkPolicy{
		"relay policy":  func(r uuid.UUID) *networkingv1.NetworkPolicy { return mcpRelayPolicy(testNamespace, r, 3130, nil) },
		"mcp-deny only": func(r uuid.UUID) *networkingv1.NetworkPolicy { return mcpDenyPolicy(testNamespace, r, nil) },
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
				t.Errorf("candidates %+v: the run with only its %s is not among them", got, name)
			}
		})
	}
}

// TestMCPSandboxVerbsInRole is the census of every call the MCP paths make, against the runs Role's verbs.
func TestMCPSandboxVerbsInRole(t *testing.T) {
	d, cs, _ := newMCPTestDriver(t, Config{})
	ctx := context.Background()
	runID := uuid.New()
	agent := createAgentPodFixture(t, cs, runID, "agent:1", nil)
	createStarted(t, d, runID, 0)
	if err := d.StopMCPProxies(ctx, agent); err != nil {
		t.Fatal(err)
	}
	if err := d.KillMCPSandbox(ctx, mcpTestSpec(runID, 0).ID); err != nil {
		t.Fatal(err)
	}
	createStarted(t, d, runID, 1)
	if _, err := d.MCPSandboxStatus(ctx, mcpTestSpec(runID, 1).ID); err != nil {
		t.Fatal(err)
	}
	if err := d.KillRunMCPSandboxes(ctx, runID); err != nil {
		t.Fatal(err)
	}
	createStarted(t, d, runID, 2)
	if err := d.KillSandbox(ctx, agent); err != nil {
		t.Fatal(err)
	}
	granted := map[string][]string{
		"pods":            {"create", "get", "list", "watch", "delete", "deletecollection"},
		"secrets":         {"create", "delete", "deletecollection"},
		"networkpolicies": {"create", "list", "delete", "deletecollection"},
		"services":        {"create", "get", "delete"},
		"endpointslices":  {"create", "get", "update", "deletecollection"},
		"events":          {"list"},
		"runtimeclasses":  {"get"}, // the chart's ClusterRole
	}
	for _, a := range mcpActions(cs) {
		if verbs, ok := granted[a.res]; !ok || !slices.Contains(verbs, a.verb) {
			t.Errorf("%s %s (%s) is not a verb the runs Role grants", a.verb, a.res, a.name)
		}
	}
}

// TestMCPPodsClassIsNotTheOperators: a podLabels entry for the confinement class never replaces the run's own on the
// server's pod or its proxy pod.
func TestMCPPodsClassIsNotTheOperators(t *testing.T) {
	d, cs, _ := newMCPTestDriver(t, Config{
		SandboxPlacement:    `{"podLabels":{"wardyn.confinement-class":"CC1","team":"x"}}`,
		ConfinementRuntimes: map[types.ConfinementClass]string{types.CC2: "gvisor"},
	})
	mustCreateRuntimeClass(t, cs, "gvisor", "runsc")
	spec := mcpTestSpec(uuid.New(), 0)
	spec.ID.Class = types.CC2
	if _, err := d.CreateMCPSandbox(context.Background(), spec); err != nil {
		t.Fatal(err)
	}
	p := pendingOf(t, d, spec.ID)
	for name, pod := range map[string]*corev1.Pod{"server": p.mcpPod, "proxy": p.proxyPod} {
		if pod.Labels[labelConfinementClass] != "CC2" || pod.Labels["team"] != "x" {
			t.Errorf("%s pod labels = %v, want CC2 from the id and the operator's other label kept", name, pod.Labels)
		}
	}
}
