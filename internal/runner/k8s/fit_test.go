// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"errors"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// rl builds a ResourceList: cpu in millicores, memory in MiB.
func rl(cpuMillis, memMiB int64) corev1.ResourceList {
	return corev1.ResourceList{
		corev1.ResourceCPU:    *resource.NewMilliQuantity(cpuMillis, resource.DecimalSI),
		corev1.ResourceMemory: *resource.NewQuantity(memMiB*1024*1024, resource.BinarySI),
	}
}

func quota(name string, hard, used corev1.ResourceList) *corev1.ResourceQuota {
	return &corev1.ResourceQuota{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: testNamespace},
		Spec:       corev1.ResourceQuotaSpec{Hard: hard},
		Status:     corev1.ResourceQuotaStatus{Hard: hard, Used: used},
	}
}

func seed(t *testing.T, cs *fake.Clientset, objs ...runtime.Object) {
	t.Helper()
	for _, o := range objs {
		if err := cs.Tracker().Add(o); err != nil {
			t.Fatalf("seed %T: %v", o, err)
		}
	}
}

// fitRes is a run of 1 CPU and 2Gi. With the proxy pod's 500m/256Mi the run asks for 1500m and
// 2304Mi of requests.
var fitRes = runner.Resources{CPUMillis: 1000, MemoryMiB: 2048}

func axisOf(q runner.QuotaFit, key string) (runner.QuotaAxis, bool) {
	for _, a := range q.Axes {
		if a.Key == key {
			return a, true
		}
	}
	return runner.QuotaAxis{}, false
}

// TestCheckFit_TwoApplicableQuotas: every quota that applies to a pod is reported, each with what
// BOTH pods add to it; a quota whose scope selects no run pod is not.
func TestCheckFit_TwoApplicableQuotas(t *testing.T) {
	d, cs := newTestDriver(t, Config{})
	limits := rl(8000, 16384)
	seed(t, cs,
		quota("zz-compute", corev1.ResourceList{
			corev1.ResourceRequestsCPU: limits[corev1.ResourceCPU], corev1.ResourceRequestsMemory: limits[corev1.ResourceMemory],
		}, corev1.ResourceList{corev1.ResourceRequestsCPU: resource.MustParse("5"), corev1.ResourceRequestsMemory: resource.MustParse("4Gi")}),
		quota("aa-limits", corev1.ResourceList{
			corev1.ResourceLimitsCPU: limits[corev1.ResourceCPU], corev1.ResourcePods: *resource.NewQuantity(10, resource.DecimalSI),
		}, corev1.ResourceList{corev1.ResourceLimitsCPU: resource.MustParse("1"), corev1.ResourcePods: resource.MustParse("3")}),
		func() runtime.Object {
			q := quota("terminating-only", rl(1000, 1024), rl(0, 0))
			q.Spec.Scopes = []corev1.ResourceQuotaScope{corev1.ResourceQuotaScopeTerminating}
			return q
		}(),
		quota("unrelated-objects", corev1.ResourceList{"count/configmaps": resource.MustParse("5")}, nil),
	)

	fit, err := d.CheckFit(context.Background(), fitRes)
	if err != nil {
		t.Fatal(err)
	}
	if fit.Quotas != runner.ReadOK || fit.Nodes != runner.ReadSkipped {
		t.Fatalf("states = %q/%q, want ok/skipped (the node read is off)", fit.Quotas, fit.Nodes)
	}
	if len(fit.Quota) != 2 || fit.Quota[0].Name != "aa-limits" || fit.Quota[1].Name != "zz-compute" {
		t.Fatalf("applicable quotas = %+v, want aa-limits then zz-compute (Terminating-only and the object-count quota do not apply)", fit.Quota)
	}
	compute := fit.Quota[1]
	if a, _ := axisOf(compute, "requests.cpu"); a.Need != 1500 || a.Left != 3000 || a.Hard != 8000 {
		t.Errorf("requests.cpu = %+v, want need 1500 (agent+proxy), left 3000, hard 8000", a)
	}
	if a, _ := axisOf(compute, "requests.memory"); a.Need != (2048+256)*mi || a.Left != (16384-4096)*mi {
		t.Errorf("requests.memory = %+v, want need 2304Mi, left 12288Mi", a)
	}
	lim := fit.Quota[0]
	if a, _ := axisOf(lim, "limits.cpu"); a.Need != 1500 || a.Left != 7000 {
		t.Errorf("limits.cpu = %+v, want need 1500, left 7000", a)
	}
	if a, _ := axisOf(lim, "pods"); a.Need != 2 || a.Left != 7 {
		t.Errorf("pods = %+v, want need 2 (the agent and the proxy), left 7", a)
	}
}

const mi = int64(1) << 20

// TestCheckFit_RunObjectsCountAgainstObjectQuotas: CreateSandbox makes one Secret and two
// NetworkPolicies per run, so an object-count quota on them is predicted, counted once per run.
// TestCheckFit_AzureGatedProxyCountsItsOwnEnvelope: the proxy pod of an Azure-gated run is created with
// runner.AzureProxyMemoryMiB (sandbox.go), so the fit counts that, not the default proxy's memory.
func TestCheckFit_AzureGatedProxyCountsItsOwnEnvelope(t *testing.T) {
	d, cs := newTestDriver(t, Config{})
	seed(t, cs, quota("memory", corev1.ResourceList{corev1.ResourceRequestsMemory: resource.MustParse("3Gi")}, nil))
	for _, tc := range []struct {
		azure bool
		proxy int64
	}{{false, runner.DefaultProxyMemoryMiB}, {true, runner.AzureProxyMemoryMiB}} {
		res := fitRes
		res.ProxyAzure = tc.azure
		fit, err := d.CheckFit(context.Background(), res)
		if err != nil || len(fit.Quota) != 1 {
			t.Fatalf("azure=%v: fit = %+v, %v", tc.azure, fit, err)
		}
		if a, _ := axisOf(fit.Quota[0], "requests.memory"); a.Need != (2048+tc.proxy)*mi {
			t.Errorf("azure=%v: requests.memory need = %d, want %d (agent + a %d MiB proxy)", tc.azure, a.Need, (2048+tc.proxy)*mi, tc.proxy)
		}
	}
}

func TestCheckFit_RunObjectsCountAgainstObjectQuotas(t *testing.T) {
	d, cs := newTestDriver(t, Config{})
	seed(t, cs, quota("objects", corev1.ResourceList{
		"secrets":       resource.MustParse("10"),
		"count/secrets": resource.MustParse("10"),
		"count/networkpolicies.networking.k8s.io": resource.MustParse("4"),
	}, corev1.ResourceList{
		"secrets":       resource.MustParse("9"),
		"count/secrets": resource.MustParse("9"),
		"count/networkpolicies.networking.k8s.io": resource.MustParse("3"),
	}))
	fit, err := d.CheckFit(context.Background(), fitRes)
	if err != nil {
		t.Fatal(err)
	}
	if len(fit.Quota) != 1 {
		t.Fatalf("quotas = %+v, want the object-count quota to apply", fit.Quota)
	}
	for key, want := range map[string][2]int64{"secrets": {1, 1}, "count/secrets": {1, 1}, "count/networkpolicies.networking.k8s.io": {2, 1}} {
		if a, ok := axisOf(fit.Quota[0], key); !ok || a.Need != want[0] || a.Left != want[1] {
			t.Errorf("%s = %+v (found %v), want need %d, left %d", key, a, ok, want[0], want[1])
		}
	}
}

// TestRunPods_ProxiedExtrasArePodsOfTheirOwn: a run with two proxied extras is four pods. The agent's shrinks by both
// extras' sizes; each extra's has its own size and the run's disk, and its own Service; the first also carries the
// run's two extra NetworkPolicies.
func TestRunPods_ProxiedExtrasArePodsOfTheirOwn(t *testing.T) {
	d, _ := newTestDriver(t, Config{})
	plain := runner.Resources{CPUMillis: 1000, MemoryMiB: 2048, DiskMiB: 512}
	res := plain
	res.Extras = []runner.ExtraContainer{
		{CPUMillis: 200, MemoryMiB: 256, Network: types.ExtraNetworkProxied},
		{CPUMillis: 100, MemoryMiB: 128, Network: types.ExtraNetworkProxied},
	}
	base, err := d.runPods(context.Background(), plain)
	if err != nil || len(base) != 2 {
		t.Fatalf("runPods without extras = %d pods, %v; want the agent and the proxy", len(base), err)
	}
	pods, err := d.runPods(context.Background(), res)
	if err != nil {
		t.Fatal(err)
	}
	if len(pods) != 4 {
		t.Fatalf("%d pods, want the agent, the proxy and one per extra", len(pods))
	}
	if got, was := pods[0].limits.Cpu().MilliValue(), base[0].limits.Cpu().MilliValue(); got != was-300 {
		t.Errorf("agent cpu limit %dm, want %dm less the extras' 300m", got, was)
	}
	if got, was := pods[0].limits.Memory().Value(), base[0].limits.Memory().Value(); got != was-384<<20 {
		t.Errorf("agent memory limit %d, want %d less the extras' 384 MiB", got, was)
	}
	for i, want := range []struct{ cpu, mem, policies int64 }{{200, 256, 2}, {100, 128, 0}} {
		p := pods[2+i]
		if p.limits.Cpu().MilliValue() != want.cpu || p.limits.Memory().Value() != want.mem<<20 || p.limits.StorageEphemeral().Value() != 512<<20 {
			t.Errorf("extra %d limits %v, want %dm, %d MiB and the run's 512 MiB disk", i, p.limits, want.cpu, want.mem)
		}
		if p.services != 1 || p.networkPolicies != want.policies || p.secrets != 0 {
			t.Errorf("extra %d objects: %d Services, %d NetworkPolicies, %d Secrets; want 1, %d, 0", i, p.services, p.networkPolicies, p.secrets, want.policies)
		}
	}
}

// TestRunPods_SharedExtrasAreInTheAgentPod: a shared extra adds no pod. The agent pod keeps the run's cpu and memory,
// and counts the extra's disk limit and request floor beside the agent's. A proxied extra after it still carries the
// run's two extra NetworkPolicies.
func TestRunPods_SharedExtrasAreInTheAgentPod(t *testing.T) {
	d, _ := newTestDriver(t, Config{})
	plain := runner.Resources{CPUMillis: 1000, MemoryMiB: 2048, DiskMiB: 4096}
	res := plain
	res.Extras = []runner.ExtraContainer{
		{CPUMillis: 200, MemoryMiB: 256},
		{CPUMillis: 100, MemoryMiB: 128, Network: types.ExtraNetworkProxied},
	}
	base, err := d.runPods(context.Background(), plain)
	if err != nil {
		t.Fatal(err)
	}
	pods, err := d.runPods(context.Background(), res)
	if err != nil {
		t.Fatal(err)
	}
	if len(pods) != 3 || pods[2].networkPolicies != 2 {
		t.Fatalf("pods = %+v, want the agent, the proxy and the proxied extra with 2 NetworkPolicies", pods)
	}
	if got, was := pods[0].limits.Cpu().MilliValue(), base[0].limits.Cpu().MilliValue(); got != was-100 {
		t.Errorf("agent pod cpu limit %dm, want %dm less the proxied extra's 100m", got, was)
	}
	if got, was := pods[0].limits.StorageEphemeral().Value(), base[0].limits.StorageEphemeral().Value(); was != 4096*mi || got != 2*was {
		t.Errorf("agent pod ephemeral limit %d beside %d without the extra, want twice %d", got, was, 4096*mi)
	}
	if got, was := pods[0].requests.StorageEphemeral().Value(), base[0].requests.StorageEphemeral().Value(); was != ephemeralStorageRequestFloorMiB*mi || got != 2*was {
		t.Errorf("agent pod ephemeral request %d beside %d without the extra, want twice %d", got, was, ephemeralStorageRequestFloorMiB*mi)
	}
}

// TestCheckFit_RunServiceCountsAgainstServiceQuotas: a server-mode run makes one Service, so a quota on Services is
// predicted; a run that makes none (the run Service off) adds nothing to it.
func TestCheckFit_RunServiceCountsAgainstServiceQuotas(t *testing.T) {
	for _, tc := range []struct {
		name string
		cfg  Config
		need int64
	}{
		{"server mode", Config{}, 1},
		{"run Service off", Config{RunServiceOff: true}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, cs := newTestDriver(t, tc.cfg)
			seed(t, cs, quota("services", corev1.ResourceList{
				"services":       resource.MustParse("5"),
				"count/services": resource.MustParse("5"),
			}, corev1.ResourceList{
				"services":       resource.MustParse("5"),
				"count/services": resource.MustParse("4"),
			}))
			fit, err := d.CheckFit(context.Background(), fitRes)
			if err != nil {
				t.Fatal(err)
			}
			if tc.need == 0 {
				if len(fit.Quota) != 0 {
					t.Fatalf("quotas = %+v, want the Service quota left out of a run that makes no Service", fit.Quota)
				}
				return
			}
			if len(fit.Quota) != 1 {
				t.Fatalf("quotas = %+v, want the Service quota to apply", fit.Quota)
			}
			for key, left := range map[string]int64{"services": 0, "count/services": 1} {
				if a, ok := axisOf(fit.Quota[0], key); !ok || a.Need != tc.need || a.Left != left {
					t.Errorf("%s = %+v (found %v), want need %d, left %d", key, a, ok, tc.need, left)
				}
			}
		})
	}
}

// A runner makes no run Service, as a server with the run Service off makes none.
func TestMakesRunService(t *testing.T) {
	for name, tc := range map[string]struct {
		cfg  Config
		want bool
	}{
		"server mode":     {Config{}, true},
		"run Service off": {Config{RunServiceOff: true}, false},
		"runner":          {Config{RunnerID: "runner-1"}, false},
	} {
		if got := (&Driver{cfg: tc.cfg}).makesRunService(); got != tc.want {
			t.Errorf("%s: makesRunService = %v, want %v", name, got, tc.want)
		}
	}
}

// TestCheckFit_PriorityClassScope: a scopeSelector on PriorityClass applies only to a run whose
// placement sets that class.
func TestCheckFit_PriorityClassScope(t *testing.T) {
	sel := func(name string, vals ...string) *corev1.ResourceQuota {
		q := quota(name, rl(4000, 8192), rl(0, 0))
		q.Spec.ScopeSelector = &corev1.ScopeSelector{MatchExpressions: []corev1.ScopedResourceSelectorRequirement{
			{ScopeName: corev1.ResourceQuotaScopePriorityClass, Operator: corev1.ScopeSelectorOpIn, Values: vals},
		}}
		q.Spec.Hard = corev1.ResourceList{corev1.ResourceRequestsCPU: q.Spec.Hard[corev1.ResourceCPU]}
		q.Status.Hard = q.Spec.Hard
		return q
	}
	d, cs := newTestDriver(t, Config{SandboxPlacement: `{"priorityClassName":"sandbox-low"}`})
	seed(t, cs, sel("matches", "sandbox-low"), sel("other-class", "system-x"))
	fit, err := d.CheckFit(context.Background(), fitRes)
	if err != nil {
		t.Fatal(err)
	}
	if len(fit.Quota) != 1 || fit.Quota[0].Name != "matches" {
		t.Fatalf("quotas = %+v, want only the one scoped to sandbox-low", fit.Quota)
	}

	d, cs = newTestDriver(t, Config{})
	seed(t, cs, sel("matches", "sandbox-low"))
	if fit, _ = d.CheckFit(context.Background(), fitRes); len(fit.Quota) != 0 {
		t.Fatalf("quotas = %+v, want none for a run with no PriorityClass", fit.Quota)
	}
}

// TestCheckFit_EmptyForbiddenUnavailableAreDistinct is the "each reported as itself" property for
// the quota read.
func TestCheckFit_EmptyForbiddenUnavailableAreDistinct(t *testing.T) {
	list := func(err error) runner.Fit {
		d, cs := newTestDriver(t, Config{})
		if err != nil {
			cs.PrependReactor("list", "resourcequotas", func(clienttesting.Action) (bool, runtime.Object, error) { return true, nil, err })
		}
		fit, cerr := d.CheckFit(context.Background(), fitRes)
		if cerr != nil {
			t.Fatalf("CheckFit must report a read failure as a state, got error %v", cerr)
		}
		return fit
	}
	gr := schema.GroupResource{Resource: "resourcequotas"}
	if f := list(nil); f.Quotas != runner.ReadOK || len(f.Quota) != 0 {
		t.Errorf("empty: %+v, want ok with no quotas", f)
	}
	if f := list(apierrors.NewForbidden(gr, "", errors.New("no list"))); f.Quotas != runner.ReadForbidden || len(f.Quota) != 0 {
		t.Errorf("forbidden: %+v, want forbidden", f)
	}
	if f := list(apierrors.NewServiceUnavailable("etcd down")); f.Quotas != runner.ReadUnavailable {
		t.Errorf("unavailable: %+v, want unavailable", f)
	}
}

// runPodsOf is d.runPods for a size it takes.
func runPodsOf(t *testing.T, d *Driver, res runner.Resources) []podDemand {
	t.Helper()
	pods, err := d.runPods(context.Background(), res)
	if err != nil {
		t.Fatal(err)
	}
	return pods
}

func node(name string, cpuMillis, memMiB int64, labels map[string]string, taints ...corev1.Taint) *corev1.Node {
	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
		Spec:       corev1.NodeSpec{Taints: taints},
		Status:     corev1.NodeStatus{Allocatable: rl(cpuMillis, memMiB)},
	}
}

// TestCheckFit_NodesForbiddenIsItsOwnResult: the node read is off unless asked for; when on, a
// forbidden list is reported as such and does not touch the quota half.
func TestCheckFit_NodesForbiddenIsItsOwnResult(t *testing.T) {
	d, cs := newTestDriver(t, Config{})
	nodeLists := 0
	cs.PrependReactor("list", "nodes", func(clienttesting.Action) (bool, runtime.Object, error) { nodeLists++; return false, nil, nil })
	if fit, _ := d.CheckFit(context.Background(), fitRes); fit.Nodes != runner.ReadSkipped || nodeLists != 0 {
		t.Fatalf("flag off: nodes=%q lists=%d, want skipped and no node list", fit.Nodes, nodeLists)
	}

	d, cs = newTestDriver(t, Config{ReadNodes: true})
	cs.PrependReactor("list", "nodes", func(clienttesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "nodes"}, "", errors.New("no list"))
	})
	fit, err := d.CheckFit(context.Background(), fitRes)
	if err != nil {
		t.Fatal(err)
	}
	if fit.Nodes != runner.ReadForbidden || fit.NodeShortfall != nil || fit.Quotas != runner.ReadOK {
		t.Fatalf("nodes forbidden: %+v, want nodes=forbidden, quotas=ok, no shortfall", fit)
	}
}

// TestCheckFit_NodeShortfallHonoursPlacement: size is judged only on the nodes the placement
// allows, a pod no allowed node holds is reported, and the node list is read once per TTL.
func TestCheckFit_NodeShortfallHonoursPlacement(t *testing.T) {
	// A big node the placement excludes (wrong label, and tainted), and a small allowed one.
	big := node("big", 32000, 65536, map[string]string{"pool": "general"}, corev1.Taint{Key: "gpu", Effect: corev1.TaintEffectNoSchedule})
	small := node("small", 1200, 4096, map[string]string{"pool": "sandbox"})
	d, cs := newTestDriver(t, Config{ReadNodes: true, SandboxPlacement: `{"nodeSelector":{"pool":"sandbox"}}`})
	lists := 0
	cs.PrependReactor("list", "nodes", func(clienttesting.Action) (bool, runtime.Object, error) { lists++; return false, nil, nil })
	seed(t, cs, big, small)

	fit, err := d.CheckFit(context.Background(), fitRes)
	if err != nil {
		t.Fatal(err)
	}
	if fit.Nodes != runner.ReadOK {
		t.Fatalf("nodes = %q, want ok", fit.Nodes)
	}
	// The agent asks 1000m/2048Mi and the proxy 500m/256Mi: the one allowed node, small, holds each.
	if fit.NodeShortfall != nil {
		t.Fatalf("shortfall = %+v, want none: the small allowed node holds both pods", fit.NodeShortfall)
	}

	// A run bigger than every allowed node, though the excluded node is large enough.
	d.nodeCache.at = time.Time{}
	fit, _ = d.CheckFit(context.Background(), runner.Resources{CPUMillis: 4000, MemoryMiB: 8192})
	if fit.NodeShortfall == nil || fit.NodeShortfall.CPUMillis != 4000 || fit.NodeShortfall.MemoryBytes != 8192*mi {
		t.Fatalf("shortfall = %+v, want the agent's 4000m/8192Mi", fit.NodeShortfall)
	}

	// A run whose cpu and memory fit and whose disk, the agent's and a shared extra's, does not.
	low := node("low-disk", 32000, 65536, map[string]string{"pool": "sandbox"})
	low.Status.Allocatable[corev1.ResourceEphemeralStorage] = *resource.NewQuantity(ephemeralStorageRequestFloorMiB*mi*3/2, resource.BinarySI)
	if got := nodeShortfall([]nodeInfo{{name: low.Name, labels: low.Labels, allocatable: low.Status.Allocatable, healthy: true}},
		runPodsOf(t, d, runner.Resources{CPUMillis: 1000, MemoryMiB: 2048, DiskMiB: 4096, Extras: []runner.ExtraContainer{{CPUMillis: 200, MemoryMiB: 256}}})); got == nil ||
		got.StorageBytes != 2*ephemeralStorageRequestFloorMiB*mi {
		t.Fatalf("shortfall = %+v, want the agent pod with its %d bytes of disk", got, 2*ephemeralStorageRequestFloorMiB*mi)
	}

	// Within the TTL a second check reuses the list.
	before := lists
	d.CheckFit(context.Background(), fitRes) //nolint:errcheck // only the list count is read
	if lists != before {
		t.Fatalf("node lists = %d after a cached check, want %d", lists, before)
	}
}

// TestNodeHolds_TolerationsAndAffinity: a taint blocks unless tolerated, and required node
// affinity is honoured.
func TestNodeHolds_TolerationsAndAffinity(t *testing.T) {
	pod := podDemand{requests: rl(500, 256)}
	tainted := nodeInfo{name: "n", labels: map[string]string{"zone": "a"}, allocatable: rl(4000, 8192),
		taints: []corev1.Taint{{Key: "sandbox", Value: "true", Effect: corev1.TaintEffectNoSchedule}}}
	if tainted.holds(pod, Placement{}) {
		t.Error("an untolerated NoSchedule taint admitted the pod")
	}
	tol := Placement{Tolerations: []corev1.Toleration{{Key: "sandbox", Operator: corev1.TolerationOpEqual, Value: "true", Effect: corev1.TaintEffectNoSchedule}}}
	if !tainted.holds(pod, tol) {
		t.Error("a tolerated taint refused the pod")
	}
	aff := func(zone string) Placement {
		return Placement{Tolerations: tol.Tolerations, Affinity: &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
			RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{NodeSelectorTerms: []corev1.NodeSelectorTerm{
				{MatchExpressions: []corev1.NodeSelectorRequirement{{Key: "zone", Operator: corev1.NodeSelectorOpIn, Values: []string{zone}}}},
			}}}}}
	}
	if !tainted.holds(pod, aff("a")) || tainted.holds(pod, aff("b")) {
		t.Error("required node affinity was not honoured")
	}
}
