// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const extraPodTestIP = "10.244.5.9"

// installExtraPodReactor reports every extra pod's containers Running at extraPodTestIP and the pod Ready, as the kubelet
// would.
func installExtraPodReactor(cs *fake.Clientset) { installExtraPodStatusReactor(cs, true) }

// installExtraPodStatusReactor reports every extra pod's containers Running at extraPodTestIP, and the pod Ready if ready.
// ips, when given, are the pod's addresses instead, the first its primary one.
func installExtraPodStatusReactor(cs *fake.Clientset, ready bool, ips ...string) {
	cs.PrependReactor("get", "pods", func(action clienttesting.Action) (bool, runtime.Object, error) {
		ga, ok := action.(clienttesting.GetAction)
		if !ok || !strings.HasPrefix(ga.GetName(), "wardyn-extra-") {
			return false, nil, nil
		}
		obj, err := cs.Tracker().Get(podsGVR, ga.GetNamespace(), ga.GetName())
		if err != nil {
			return true, nil, err
		}
		pod := obj.(*corev1.Pod).DeepCopy()
		pod.Status.PodIP = extraPodTestIP
		if len(ips) > 0 {
			pod.Status.PodIP = ips[0]
			for _, ip := range ips {
				pod.Status.PodIPs = append(pod.Status.PodIPs, corev1.PodIP{IP: ip})
			}
		}
		pod.Status.ContainerStatuses = statusesAllRunning(pod, nil)
		if ready {
			pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}}
		}
		return true, pod, nil
	})
}

// proxiedExtraSpec is a run with one proxied extra, "db", and the env, secret env and drive an agent pod gets.
func proxiedExtraSpec() runner.SandboxSpec {
	spec := testSandboxSpec()
	spec.Resources = runner.Resources{CPUMillis: 1000, MemoryMiB: 1024, DiskMiB: 10}
	spec.Env = map[string]string{"GIT_AUTHOR_NAME": "dev"}
	for k, v := range extraEnvAllowed {
		spec.Env[k] = v
	}
	spec.SecretEnv = map[string]string{"TOKEN": "x"}
	spec.Drives = []types.DriveMount{*testDriveMount()}
	spec.Containers = []runner.ExtraContainer{{
		Name: "db", Image: "registry.example/db@sha256:" + strings.Repeat("c", 64), Command: []string{"serve"},
		Ports: []int{5432, 8080}, CPUMillis: 100, MemoryMiB: 128, Network: types.ExtraNetworkProxied,
	}}
	return spec
}

// reserveProxiedExtras reserves spec's proxied extras' routes and puts them into spec's proxy config, as the API does.
func reserveProxiedExtras(t *testing.T, d *Driver, f *mcpFake, spec *runner.SandboxSpec) {
	t.Helper()
	for i, c := range spec.Containers {
		if c.Proxied() {
			f.svcIP[extraSvcName(spec.RunID, i)] = fmt.Sprintf("10.96.40.%d", i+1)
		}
	}
	routes, err := d.ReserveExtraRoutes(context.Background(), "", *spec)
	if err != nil {
		t.Fatalf("ReserveExtraRoutes: %v", err)
	}
	spec.ProxyConfig.ExtraRoutes = routes
}

// createProxiedRun reserves spec's routes and creates its sandbox on a cluster whose pods all start.
func createProxiedRun(t *testing.T, d *Driver, cs *fake.Clientset, f *mcpFake, spec *runner.SandboxSpec) runner.Sandbox {
	t.Helper()
	installProxyIPReactor(t, cs, "10.244.0.21")
	installPodContainersReactor(t, cs, nil)
	installExtraPodReactor(cs)
	reserveProxiedExtras(t, d, f, spec)
	cs.ClearActions()
	sb, err := d.CreateSandbox(context.Background(), *spec)
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	return sb
}

func getTestPod(t *testing.T, cs *fake.Clientset, name string) *corev1.Pod {
	t.Helper()
	pod, err := cs.CoreV1().Pods(testNamespace).Get(context.Background(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("get pod %s: %v", name, err)
	}
	return pod
}

// agentOnlyPodFields are the agent pod's own pod-level fields, which an extra's pod does not take.
var agentOnlyPodFields = []string{"Containers", "InitContainers", "Volumes", "SchedulingGates", "Hostname", "Subdomain"}

// An extra's pod takes the agent pod's pod-level fences, each field equal to the agent's, and any pod-level field the
// agent pod sets is either one of them or an agent-only field named here: a fence added to the agent pod later reds this.
func TestBuildExtraPodCopiesEveryFence(t *testing.T) {
	d, cs, f := newMCPTestDriver(t, Config{SandboxPlacement: testPlacementJSON, ImagePullSecret: "regcred"})
	spec := proxiedExtraSpec()
	sb := createProxiedRun(t, d, cs, f, &spec)
	built := getTestPod(t, cs, sb.Ref)
	proxyPod := getTestPod(t, cs, proxyPodName(spec.RunID))

	typ := reflect.TypeOf(corev1.PodSpec{})
	for _, name := range extraPodFences {
		if _, ok := typ.FieldByName(name); !ok {
			t.Fatalf("extraPodFences names %q, which is not a PodSpec field", name)
		}
	}
	checkCovered := func(agent *corev1.Pod) {
		t.Helper()
		v := reflect.ValueOf(agent.Spec)
		for i := range typ.NumField() {
			name := typ.Field(i).Name
			if !v.Field(i).IsZero() && !slices.Contains(extraPodFences, name) && !slices.Contains(agentOnlyPodFields, name) {
				t.Errorf("the agent pod sets PodSpec.%s, which is neither in extraPodFences nor an agent-only field", name)
			}
		}
	}
	checkCovered(built)

	// Every fence set: the fields a plain run leaves unset are set here, and each must come across equal.
	agent := built.DeepCopy()
	if agent.Spec.RuntimeClassName == nil {
		rc := "gvisor"
		agent.Spec.RuntimeClassName = &rc
	}
	if agent.Spec.HostUsers == nil {
		agent.Spec.HostUsers = boolPtr(false)
	}
	if agent.Spec.ActiveDeadlineSeconds == nil {
		deadline := int64(3600)
		agent.Spec.ActiveDeadlineSeconds = &deadline
	}
	if agent.Spec.SecurityContext == nil {
		group := int64(2000)
		agent.Spec.SecurityContext = &corev1.PodSecurityContext{FSGroup: &group}
	}
	checkCovered(agent)
	extra := d.buildExtraPod(agent, proxyPod, spec, 0, d.withRunnerTrustedCA(spec.Env))
	for _, name := range extraPodFences {
		want := reflect.ValueOf(agent.Spec).FieldByName(name)
		if want.IsZero() {
			t.Errorf("fence %s is unset on the test's agent pod, so the test does not prove it is copied", name)
		}
		if got := reflect.ValueOf(extra.Spec).FieldByName(name); !reflect.DeepEqual(got.Interface(), want.Interface()) {
			t.Errorf("fence %s = %v on the extra pod, want the agent's %v", name, got.Interface(), want.Interface())
		}
	}
}

// An extra's pod mounts nothing and gets no secret: no volume, no init container, no drive, no work folder, and only
// the proxy's variables, none from a Secret.
func TestBuildExtraPodGetsNoVolumesOrSecrets(t *testing.T) {
	d, cs, f := newMCPTestDriver(t, Config{})
	spec := proxiedExtraSpec()
	sb := createProxiedRun(t, d, cs, f, &spec)
	if built := getTestPod(t, cs, sb.Ref); len(built.Spec.Volumes) == 0 {
		t.Fatal("the agent pod has no volume, so the test proves nothing about the drive and work folder")
	}
	pod := getTestPod(t, cs, extraPodName(spec.RunID, 0))
	if len(pod.Spec.Volumes) != 0 || len(pod.Spec.InitContainers) != 0 || len(pod.Spec.Containers) != 1 {
		t.Fatalf("extra pod volumes %v, init containers %v, containers %d; want none, none and one", pod.Spec.Volumes, pod.Spec.InitContainers, len(pod.Spec.Containers))
	}
	c := pod.Spec.Containers[0]
	if len(c.VolumeMounts) != 0 || len(c.EnvFrom) != 0 {
		t.Errorf("extra container mounts %v, envFrom %v; want neither", c.VolumeMounts, c.EnvFrom)
	}
	got := map[string]string{}
	for _, e := range c.Env {
		if e.ValueFrom != nil {
			t.Errorf("env %s has a ValueFrom", e.Name)
		}
		got[e.Name] = e.Value
	}
	if !reflect.DeepEqual(got, extraEnvAllowed) {
		t.Errorf("env = %v, want exactly the nine proxy variables", got)
	}
	if !reflect.DeepEqual(c.SecurityContext, agentSecurityContext()) {
		t.Errorf("SecurityContext = %+v, want agentSecurityContext()", c.SecurityContext)
	}
	if !slices.Equal(c.Command, []string{"serve"}) || len(c.Ports) != 2 || c.Ports[0].ContainerPort != 5432 || c.Ports[1].ContainerPort != 8080 {
		t.Errorf("command %v, ports %v; want [serve] and 5432, 8080", c.Command, c.Ports)
	}
	assertLimits(t, &c, 100, 128)
}

// The placement's labels, annotations and priority class are on the extra pod as on the agent's; the agent's own marks
// (its recording stamp) are not.
func TestBuildExtraPodTakesThePlacement(t *testing.T) {
	d, cs, f := newMCPTestDriver(t, Config{SandboxPlacement: testPlacementJSON})
	spec := proxiedExtraSpec()
	sb := createProxiedRun(t, d, cs, f, &spec)
	if built := getTestPod(t, cs, sb.Ref); built.Labels[labelRecord] == "" {
		t.Fatal("the agent pod carries no recording stamp, so the test proves nothing")
	}
	pod := getTestPod(t, cs, extraPodName(spec.RunID, 0))
	assertPlaced(t, "extra pod", pod)
	if pod.Labels[labelComponent] != componentExtra || pod.Labels[labelRun] != spec.RunID.String() {
		t.Errorf("labels %v, want the run's and component %q", pod.Labels, componentExtra)
	}
	for _, k := range []string{labelRecord, labelRecordOutput, labelKernelEnforce, labelKeep} {
		if v, ok := pod.Labels[k]; ok {
			t.Errorf("label %s=%s is on the extra pod: it is the agent's own mark", k, v)
		}
	}
	if !reflect.DeepEqual(pod.Annotations, d.placement.PodAnnotations) {
		t.Errorf("annotations %v, want only the placement's %v", pod.Annotations, d.placement.PodAnnotations)
	}
}

// The extra runs in a pod of its own, owned by the proxy pod, created before the agent pod and pointed at only once the
// agent runs; the agent pod has no container for it.
func TestCreateSandbox_ProxiedExtraInItsOwnPod(t *testing.T) {
	d, cs, f := newMCPTestDriver(t, Config{})
	cs.PrependReactor("create", "services", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if svc, ok := a.(clienttesting.CreateAction).GetObject().(*corev1.Service); ok && svc.UID == "" {
			svc.UID = k8stypes.UID("uid-" + svc.Name)
		}
		return false, nil, nil
	})
	spec := proxiedExtraSpec()
	sb := createProxiedRun(t, d, cs, f, &spec)

	agent := getTestPod(t, cs, sb.Ref)
	if got := containerNames(agent.Spec.Containers); !slices.Equal(got, []string{mainContainerName}) {
		t.Errorf("agent containers %v, want only the agent", got)
	}
	assertLimits(t, &agent.Spec.Containers[0], 900, 896) // the run's size less the proxied extra's
	pod := getTestPod(t, cs, extraPodName(spec.RunID, 0))
	proxyPod := getTestPod(t, cs, proxyPodName(spec.RunID))
	if len(pod.OwnerReferences) != 1 || pod.OwnerReferences[0].Kind != "Pod" || pod.OwnerReferences[0].UID != proxyPod.UID || proxyPod.UID == "" {
		t.Errorf("owner references %+v, want the run's proxy pod %s", pod.OwnerReferences, proxyPod.UID)
	}
	if pod.Labels[labelComponent] != componentExtra {
		t.Errorf("component label %q, want %q", pod.Labels[labelComponent], componentExtra)
	}
	if got := containerNames(pod.Spec.Containers); !slices.Equal(got, []string{"db"}) {
		t.Errorf("extra pod containers %v, want db", got)
	}

	slice, err := cs.DiscoveryV1().EndpointSlices(testNamespace).Get(context.Background(), extraSvcName(spec.RunID, 0), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("the extra's EndpointSlice: %v", err)
	}
	if len(slice.Endpoints) != 1 || !slices.Equal(slice.Endpoints[0].Addresses, []string{extraPodTestIP}) {
		t.Errorf("endpoints %+v, want the extra pod's address %s", slice.Endpoints, extraPodTestIP)
	}
	svc, err := cs.CoreV1().Services(testNamespace).Get(context.Background(), extraSvcName(spec.RunID, 0), metav1.GetOptions{})
	if err != nil || svc.UID == "" {
		t.Fatalf("the extra's Service %+v: %v; want one with a UID", svc, err)
	}
	if len(slice.OwnerReferences) != 1 || slice.OwnerReferences[0].Kind != "Service" || slice.OwnerReferences[0].UID != svc.UID {
		t.Errorf("slice owner references %+v, want the Service %s", slice.OwnerReferences, svc.UID)
	}

	acts := mcpActions(cs)
	extraAt, agentAt := mcpIndex(acts, "create", "pods", pod.Name), mcpIndex(acts, "create", "pods", agent.Name)
	sliceAt := mcpIndex(acts, "create", "endpointslices", extraSvcName(spec.RunID, 0))
	if extraAt < 0 || agentAt < 0 || sliceAt < 0 || extraAt > agentAt || sliceAt < agentAt {
		t.Errorf("extra pod at %d, agent pod at %d, extra slice at %d; want the extra pod, then the agent pod, then the slice\n%v", extraAt, agentAt, sliceAt, acts)
	}
}

// An extra's pod that runs but never reads Ready gets no endpoint: the create ends at the start bound, naming the extra.
func TestCreateSandbox_ProxiedExtraNotReadyGetsNoEndpoint(t *testing.T) {
	d, cs, f := newMCPTestDriver(t, Config{StartTimeout: 300 * time.Millisecond})
	installProxyIPReactor(t, cs, "10.244.0.21")
	installPodContainersReactor(t, cs, nil)
	installExtraPodStatusReactor(cs, false)
	spec := proxiedExtraSpec()
	reserveProxiedExtras(t, d, f, &spec)
	if _, err := d.CreateSandbox(context.Background(), spec); err == nil || !strings.Contains(err.Error(), `"db" is not Ready`) {
		t.Fatalf("CreateSandbox = %v, want the extra named as not Ready", err)
	}
	if _, err := cs.DiscoveryV1().EndpointSlices(testNamespace).Get(context.Background(), extraSvcName(spec.RunID, 0), metav1.GetOptions{}); err == nil {
		t.Error("the extra's EndpointSlice was written for a pod that never read Ready")
	}
}

// On a dual-stack cluster an extra's pod whose primary address is IPv6 gets its IPv4 address in the slice of its IPv4
// Service, not a refusal for the primary address's family.
func TestCreateSandbox_ProxiedExtraDualStackTakesTheServiceFamily(t *testing.T) {
	d, cs, f := newMCPTestDriver(t, Config{})
	installProxyIPReactor(t, cs, "10.244.0.21")
	installPodContainersReactor(t, cs, nil)
	installExtraPodStatusReactor(cs, true, "fd00:10:244::9", extraPodTestIP)
	spec := proxiedExtraSpec()
	reserveProxiedExtras(t, d, f, &spec)
	if _, err := d.CreateSandbox(context.Background(), spec); err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	slice, err := cs.DiscoveryV1().EndpointSlices(testNamespace).Get(context.Background(), extraSvcName(spec.RunID, 0), metav1.GetOptions{})
	if err != nil {
		t.Fatalf("the extra's EndpointSlice: %v", err)
	}
	if len(slice.Endpoints) != 1 || !slices.Equal(slice.Endpoints[0].Addresses, []string{extraPodTestIP}) {
		t.Errorf("endpoints %+v, want the extra pod's IPv4 address %s", slice.Endpoints, extraPodTestIP)
	}
}

// A route the run's proxy does not hold for the extra's Service, or holds at another address, ends the create before any
// pod of the extra or the agent exists.
func TestCreateSandbox_ProxiedExtraRouteMismatchRefused(t *testing.T) {
	for name, mutate := range map[string]func(routes []proxy.ExtraRoute) []proxy.ExtraRoute{
		"no route":     func([]proxy.ExtraRoute) []proxy.ExtraRoute { return nil },
		"another addr": func(r []proxy.ExtraRoute) []proxy.ExtraRoute { r[0].Addr = "10.96.99.9"; return r },
		"other ports":  func(r []proxy.ExtraRoute) []proxy.ExtraRoute { r[0].Ports = []int{5432}; return r },
		"another name": func(r []proxy.ExtraRoute) []proxy.ExtraRoute { r[0].Name = "other"; return r },
	} {
		t.Run(name, func(t *testing.T) {
			d, cs, f := newMCPTestDriver(t, Config{})
			spec := proxiedExtraSpec()
			installProxyIPReactor(t, cs, "10.244.0.21")
			reserveProxiedExtras(t, d, f, &spec)
			spec.ProxyConfig.ExtraRoutes = mutate(slices.Clone(spec.ProxyConfig.ExtraRoutes))
			cs.ClearActions()
			_, err := d.CreateSandbox(context.Background(), spec)
			if !errors.Is(err, errExtraRouteMismatch) {
				t.Fatalf("CreateSandbox: %v, want errExtraRouteMismatch", err)
			}
			for _, a := range mcpActions(cs) {
				if a.verb == "create" && a.res == "pods" && (strings.HasPrefix(a.name, "wardyn-extra-") || strings.HasPrefix(a.name, agentPodNamePrefix)) {
					t.Errorf("a refused run created %s", a.name)
				}
			}
		})
	}
}

// Each thing a proxied extra cannot be hosted under is refused before anything exists.
func TestCreatePreflight_RefusesProxiedExtras(t *testing.T) {
	four := func(spec *runner.SandboxSpec, n int) {
		spec.Containers = nil
		for i := range n {
			spec.Containers = append(spec.Containers, runner.ExtraContainer{
				Name: "x" + string(rune('a'+i)), Image: "img:1", Ports: []int{8000 + i}, CPUMillis: 10, MemoryMiB: 16, Network: types.ExtraNetworkProxied,
			})
		}
	}
	for name, c := range map[string]struct {
		want   error
		cfg    Config
		mutate func(spec *runner.SandboxSpec)
	}{
		"a proxied extra on a plain server": {nil, Config{}, func(*runner.SandboxSpec) {}},
		"runner mode":                       {errProxiedExtrasServerOnly, Config{RunnerID: "runner-1"}, func(*runner.SandboxSpec) {}},
		"agent-sandbox backend":             {errProxiedExtrasUnsupported, Config{AgentSandbox: true}, func(*runner.SandboxSpec) {}},
		"kernel enforce":                    {errProxiedExtrasUnsupported, Config{}, func(s *runner.SandboxSpec) { s.KernelEnforce = true }},
		"run Service off":                   {errProxiedExtrasUnsupported, Config{RunServiceOff: true}, func(*runner.SandboxSpec) {}},
		"no port":                           {errProxiedExtrasUnsupported, Config{}, func(s *runner.SandboxSpec) { s.Containers[0].Ports = nil }},
		"four extras":                       {nil, Config{}, func(s *runner.SandboxSpec) { four(s, 4) }},
		"five extras":                       {errProxiedExtrasTooMany, Config{}, func(s *runner.SandboxSpec) { four(s, 5) }},
	} {
		t.Run(name, func(t *testing.T) {
			// Runner mode and the agent-sandbox backend are set after the boot, which would need an evidence store and the
			// agent-sandbox API: the refusal reads only the config.
			boot := c.cfg
			boot.RunnerID, boot.AgentSandbox = "", false
			d, cs, _ := newMCPTestDriver(t, boot)
			d.cfg.RunnerID, d.cfg.AgentSandbox = c.cfg.RunnerID, c.cfg.AgentSandbox
			spec := proxiedExtraSpec()
			spec.Drives = nil
			c.mutate(&spec)
			cs.ClearActions()
			_, _, _, err := d.createPreflight(context.Background(), spec)
			if c.want == nil {
				if err != nil {
					t.Fatalf("createPreflight: %v, want none", err)
				}
				return
			}
			if !errors.Is(err, c.want) {
				t.Fatalf("createPreflight: %v, want %v", err, c.want)
			}
			if n := len(mcpActions(cs)); n != 0 {
				t.Errorf("a refusal made %d API calls", n)
			}
		})
	}
}

// A shared extra stays in the agent's pod with the work folder, beside a proxied one in a pod of its own.
func TestCreateSandbox_SharedAndProxiedTogether(t *testing.T) {
	d, cs, f := newMCPTestDriver(t, Config{})
	spec := proxiedExtraSpec()
	spec.Containers = append([]runner.ExtraContainer{{Name: "kernel", Image: "registry.example/kernel@sha256:" + strings.Repeat("a", 64), Ports: []int{8888}, CPUMillis: 200, MemoryMiB: 256}}, spec.Containers...)
	sb := createProxiedRun(t, d, cs, f, &spec)

	agent := getTestPod(t, cs, sb.Ref)
	if got := containerNames(agent.Spec.Containers); !slices.Equal(got, []string{mainContainerName, "kernel"}) {
		t.Errorf("agent pod containers %v, want the agent and the shared extra only", got)
	}
	assertLimits(t, &agent.Spec.Containers[0], 700, 640) // less both extras', the proxied one's too
	if m := mountFor(agent.Spec.Containers[1].VolumeMounts, "wardyn-work"); m == nil {
		t.Errorf("the shared extra does not mount the work folder: %v", agent.Spec.Containers[1].VolumeMounts)
	}
	pod := getTestPod(t, cs, extraPodName(spec.RunID, 1)) // the proxied extra's index is its place in the whole list
	if got := containerNames(pod.Spec.Containers); !slices.Equal(got, []string{"db"}) || len(pod.Spec.Volumes) != 0 {
		t.Errorf("proxied extra pod containers %v, volumes %v; want db and no volume", got, pod.Spec.Volumes)
	}
	if _, err := cs.CoreV1().Pods(testNamespace).Get(context.Background(), extraPodName(spec.RunID, 0), metav1.GetOptions{}); err == nil {
		t.Error("the shared extra got a pod of its own")
	}
}

// Classes declares the path only where it can run: a server with the run Service, a proven NetworkPolicy and the plain
// pod backend. The capability and CreateSandbox's refusals read the same driver state.
func TestClassesProxiedExtraContainers(t *testing.T) {
	for name, c := range map[string]struct {
		set   func(d *Driver)
		prove netPolState
		want  bool
	}{
		"a server with proven policy": {func(*Driver) {}, netPolProven, true},
		"policy only acknowledged":    {func(*Driver) {}, netPolAcknowledged, false},
		"runner mode":                 {func(d *Driver) { d.cfg.RunnerID = "runner-1" }, netPolProven, false},
		"agent-sandbox backend":       {func(d *Driver) { d.cfg.AgentSandbox = true }, netPolProven, false},
		"run Service off":             {func(d *Driver) { d.cfg.RunServiceOff = true }, netPolProven, false},
	} {
		t.Run(name, func(t *testing.T) {
			d, _, _ := newMCPTestDriver(t, Config{})
			c.set(d)
			setMCPNetPol(d, c.prove)
			support, err := d.Classes(context.Background())
			if err != nil {
				t.Fatalf("Classes: %v", err)
			}
			if support.ProxiedExtraContainers != c.want {
				t.Errorf("ProxiedExtraContainers = %v, want %v", support.ProxiedExtraContainers, c.want)
			}
			if c.want {
				// Declared only while ReserveExtraRoutes accepts the spec on the same driver.
				spec := proxiedExtraSpec()
				if _, err := d.ReserveExtraRoutes(context.Background(), "", spec); err != nil {
					t.Errorf("Classes declares proxied extras, ReserveExtraRoutes refuses: %v", err)
				}
			}
		})
	}
}

// heldExtraRig is a held run with one proxied extra, "db": the agent pod and the extra's pod are both stored Pending with
// a creation time and a resourceVersion, as an API server stores them, which the fake keeps none of.
type heldExtraRig struct {
	*gateRelRig
	extra string
}

// extraCreates answers each create of an extra's pod as an API server does, which the fake does not for a dry run: it
// stores nothing. dry and real, when set, adjust the answer to the dry run and to the real create (what admission would
// store, with the pod stored as sent). It counts both.
type extraCreates struct {
	dry, real func(*corev1.Pod)
	dryRuns   int
	made      int
}

func installExtraCreateReactor(cs *fake.Clientset) *extraCreates {
	x := &extraCreates{}
	cs.PrependReactor("create", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		ca, ok := a.(clienttesting.CreateActionImpl)
		in, isPod := ca.GetObject().(*corev1.Pod)
		if !ok || !isPod || !strings.HasPrefix(in.Name, "wardyn-extra-") {
			return false, nil, nil
		}
		out := in.DeepCopy()
		if len(ca.CreateOptions.DryRun) > 0 {
			x.dryRuns++
			if x.dry != nil {
				x.dry(out)
			}
			return true, out, nil
		}
		x.made++
		if x.real == nil {
			return false, nil, nil
		}
		if in.UID == "" {
			in.UID = k8stypes.UID("uid-" + in.Name)
		}
		if err := cs.Tracker().Create(podsGVR, in, a.GetNamespace()); err != nil {
			return true, nil, err
		}
		out = in.DeepCopy()
		x.real(out)
		return true, out, nil
	})
	return x
}

// heldExtraEnv is a driver, its cluster and a held run's spec with one proxied extra, its routes reserved, before the create.
type heldExtraEnv struct {
	d    *Driver
	cs   *fake.Clientset
	g    *gateFake
	spec runner.SandboxSpec
	x    *extraCreates
}

func newHeldExtraEnv(t *testing.T) *heldExtraEnv {
	t.Helper()
	gateShortTeardownWait(t)
	d, cs, g := newGateDriver(t, Config{})
	installPodUIDReactor(cs)
	installObjectUIDReactor(cs)
	setMCPNetPol(d, netPolProven)
	installProxyIPReactor(t, cs, "10.244.0.31")
	spec := proxiedExtraSpec()
	spec.Drives = nil
	spec.GateAgent = true
	routes, err := d.ReserveExtraRoutes(context.Background(), "", spec)
	if err != nil {
		t.Fatalf("ReserveExtraRoutes: %v", err)
	}
	spec.ProxyConfig.ExtraRoutes = routes
	return &heldExtraEnv{d: d, cs: cs, g: g, spec: spec, x: installExtraCreateReactor(cs)}
}

func newHeldExtraRig(t *testing.T) *heldExtraRig {
	t.Helper()
	env := newHeldExtraEnv(t)
	d, cs, g, spec := env.d, env.cs, env.g, env.spec
	sb, err := d.CreateSandbox(context.Background(), spec)
	if err != nil {
		t.Fatalf("CreateSandbox held: %v", err)
	}
	extra := extraPodName(spec.RunID, 0)
	for _, name := range []string{sb.Ref, extra} {
		changeAgentPod(t, cs, name, func(p *corev1.Pod) {
			p.Status.Phase, p.ResourceVersion, p.CreationTimestamp = corev1.PodPending, "100", metav1.Now()
		})
	}
	e := gateEntry(d, spec.RunID)
	if e == nil {
		t.Fatal("no entry for the held pod")
	}
	return &heldExtraRig{extra: extra, gateRelRig: &gateRelRig{t: t, d: d, cs: cs, g: g, spec: spec, sb: sb, e: e,
		rel: runner.GateRelease{Ref: sb.Ref, PodUID: sb.GateUID, PolicyGeneration: gateRelGeneration}}}
}

// podPatchNames lists, in order, the pods each patch of a pod named.
func podPatchNames(cs *fake.Clientset) []string {
	var out []string
	for _, a := range podPatches(cs) {
		out = append(out, a.GetName())
	}
	return out
}

// A held start creates the extra's pod held, as the agent's: the readback gate and the hold annotation, before the agent
// pod, and records its UID and image. No slice points the Service at it until the agent runs.
func TestCreateSandbox_ProxiedExtraHeld(t *testing.T) {
	r := newHeldExtraRig(t)
	pod := getTestPod(t, r.cs, r.extra)
	if len(pod.Spec.SchedulingGates) != 1 || pod.Spec.SchedulingGates[0].Name != readbackGate || pod.Annotations[gateAnnotation] != gateHeld {
		t.Errorf("extra pod gates %+v, annotation %q; want the readback gate held", pod.Spec.SchedulingGates, pod.Annotations[gateAnnotation])
	}
	if len(r.e.extraPods) != 1 || r.e.extraPods[0].name != r.extra || r.e.extraPods[0].uid != string(pod.UID) || pod.UID == "" ||
		!slices.Equal(r.e.extraPods[0].images, containerImages(pod.Spec.Containers)) ||
		!slices.Equal(r.e.extraPods[0].initImages, containerImages(pod.Spec.InitContainers)) {
		t.Errorf("the entry's extra pods %+v, want %s with uid %q and its images", r.e.extraPods, r.extra, pod.UID)
	}
	if _, err := r.cs.DiscoveryV1().EndpointSlices(testNamespace).Get(context.Background(), extraSvcName(r.spec.RunID, 0), metav1.GetOptions{}); err == nil {
		t.Error("the extra's EndpointSlice was written before the agent runs")
	}
	acts := mcpActions(r.cs)
	if extraAt, agentAt := mcpIndex(acts, "create", "pods", r.extra), mcpIndex(acts, "create", "pods", r.sb.Ref); extraAt < 0 || agentAt < 0 || extraAt > agentAt {
		t.Errorf("extra pod created at %d, agent pod at %d; want the extra first", extraAt, agentAt)
	}
}

// A held extra pod's admission is read by a dry run before any extra pod is made: an admission that strips the gate from
// an extra refuses the run with no extra pod and no agent pod made, the error naming the extra.
func TestCreateSandbox_ProxiedExtraDryRunRefusesUngatedAdmission(t *testing.T) {
	env := newHeldExtraEnv(t)
	env.x.dry = func(p *corev1.Pod) { p.Spec.SchedulingGates = nil }
	_, err := env.d.CreateSandbox(context.Background(), env.spec)
	if err == nil || !strings.Contains(err.Error(), `"db"`) || strings.Contains(err.Error(), "agent pod") {
		t.Fatalf("CreateSandbox = %v, want a refusal naming the extra container", err)
	}
	if _, creates, _ := env.g.counts(); env.x.dryRuns != 1 || env.x.made != 0 || creates != 0 {
		t.Errorf("extra dry runs %d, extra creates %d, agent creates %d; want 1, 0, 0", env.x.dryRuns, env.x.made, creates)
	}
}

// An extra pod the real create answers without its gate, or bound to a node, ends the run: the agent pod is never
// made, the extra pod is deleted, and the error names the extra, not the agent pod.
func TestCreateSandbox_ProxiedExtraAnsweredUngatedIsRemoved(t *testing.T) {
	for name, strip := range map[string]func(*corev1.Pod){
		"no gate": func(p *corev1.Pod) { p.Spec.SchedulingGates = nil },
		"a node":  func(p *corev1.Pod) { p.Spec.NodeName = "node-1" },
	} {
		t.Run(name, func(t *testing.T) {
			env := newHeldExtraEnv(t)
			env.x.real = strip
			_, err := env.d.CreateSandbox(context.Background(), env.spec)
			if err == nil || !strings.Contains(err.Error(), `"db"`) || strings.Contains(err.Error(), "agent pod") {
				t.Fatalf("CreateSandbox = %v, want a failure naming the extra container", err)
			}
			if _, creates, _ := env.g.counts(); env.x.made != 1 || creates != 0 {
				t.Errorf("extra creates %d, agent creates %d; want 1, 0", env.x.made, creates)
			}
			if _, gerr := env.cs.Tracker().Get(podsGVR, testNamespace, extraPodName(env.spec.RunID, 0)); !apierrors.IsNotFound(gerr) {
				t.Errorf("the extra pod after the failed create: %v; want it deleted", gerr)
			}
		})
	}
}

// The release patches each extra pod before the agent's, with the agent's patch body. An extra whose patch fails ends the
// release with the agent unpatched and the run torn down.
func TestReleaseGateReleasesExtrasFirst(t *testing.T) {
	t.Run("the extras go first", func(t *testing.T) {
		r := newHeldExtraRig(t)
		r.cs.ClearActions()
		r.release()
		if got := podPatchNames(r.cs); !slices.Equal(got, []string{r.extra, r.sb.Ref}) {
			t.Fatalf("pod patches %v, want the extra's, then the agent's", got)
		}
		pod := getTestPod(t, r.cs, r.extra)
		if len(pod.Spec.SchedulingGates) != 0 || pod.Annotations[gateAnnotation] != gateReleasedPrefix+"7" {
			t.Errorf("extra pod gates %+v, annotation %q; want none and released-7", pod.Spec.SchedulingGates, pod.Annotations[gateAnnotation])
		}
	})
	t.Run("an unanswered extra patch leaves the agent held and the outcome unknown", func(t *testing.T) {
		r := newHeldExtraRig(t)
		boom := errors.New("the API server did not answer")
		r.cs.PrependReactor("patch", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
			if a.(clienttesting.PatchAction).GetName() == r.extra {
				return true, nil, boom
			}
			return false, nil, nil
		})
		r.cs.ClearActions()
		err := r.d.ReleaseGate(context.Background(), r.rel)
		if err == nil || gateRelNotReleased(err) || !errors.Is(err, boom) {
			t.Fatalf("ReleaseGate = %v, want an unknown outcome wrapping the patch's error", err)
		}
		if got := podPatchNames(r.cs); slices.Contains(got, r.sb.Ref) {
			t.Errorf("pod patches %v: the agent was patched", got)
		}
		if released, _, ending := r.flags(); released || !ending {
			t.Errorf("released = %v, ending = %v; want the run torn down and not released", released, ending)
		}
	})
	t.Run("a refused extra patch leaves the agent held and is not released", func(t *testing.T) {
		r := newHeldExtraRig(t)
		r.cs.PrependReactor("patch", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
			if a.(clienttesting.PatchAction).GetName() == r.extra {
				return true, nil, apierrors.NewBadRequest("refused")
			}
			return false, nil, nil
		})
		r.cs.ClearActions()
		err := r.d.ReleaseGate(context.Background(), r.rel)
		if !gateRelNotReleased(err) {
			t.Fatalf("ReleaseGate = %v, want ErrGateNotReleased", err)
		}
		if got := podPatchNames(r.cs); slices.Contains(got, r.sb.Ref) {
			t.Errorf("pod patches %v: the agent was patched", got)
		}
	})
	t.Run("a forbidden extra patch is not released and ends the driver's gated start", func(t *testing.T) {
		r := newHeldExtraRig(t)
		if held, _, _ := gateAnswer(t, r.d); !held {
			t.Fatal("the driver does not hold a start before the release")
		}
		r.cs.PrependReactor("patch", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
			if a.(clienttesting.PatchAction).GetName() == r.extra {
				return true, nil, apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, r.extra, errors.New("no patch verb"))
			}
			return false, nil, nil
		})
		r.cs.ClearActions()
		err := r.d.ReleaseGate(context.Background(), r.rel)
		if !gateRelNotReleased(err) {
			t.Fatalf("ReleaseGate = %v, want ErrGateNotReleased", err)
		}
		if got := podPatchNames(r.cs); slices.Contains(got, r.sb.Ref) {
			t.Errorf("pod patches %v: the agent was patched", got)
		}
		if held, reason, refuses := gateAnswer(t, r.d); held || reason == "" || !refuses {
			t.Errorf("after the refusal: held = %v, reason %q, preflight refuses = %v; want an unsupported gated start", held, reason, refuses)
		}
	})
	t.Run("the extra released and the agent's patch refused is not released", func(t *testing.T) {
		r := newHeldExtraRig(t)
		r.cs.PrependReactor("patch", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
			if a.(clienttesting.PatchAction).GetName() == r.sb.Ref {
				return true, nil, apierrors.NewBadRequest("refused")
			}
			return false, nil, nil
		})
		r.cs.ClearActions()
		err := r.d.ReleaseGate(context.Background(), r.rel)
		if err == nil || gateRelNotReleased(err) {
			t.Fatalf("ReleaseGate = %v, want a failure that does not say not released: the extra's gate was removed", err)
		}
		if got := podPatchNames(r.cs); !slices.Equal(got, []string{r.extra, r.sb.Ref}) {
			t.Errorf("pod patches %v, want the extra's, then the agent's", got)
		}
	})
}

// A teardown that begins after an extra pod was read stops its patch: nothing was sent, so it is not released.
func TestReleaseGateExtraPatchRefusedWhenTeardownBegins(t *testing.T) {
	r := newHeldExtraRig(t)
	r.cs.PrependReactor("get", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if a.(clienttesting.GetAction).GetName() == r.extra {
			r.e.beginTeardown()
		}
		return false, nil, nil
	})
	r.cs.ClearActions()
	err := r.d.ReleaseGate(context.Background(), r.rel)
	if !gateRelNotReleased(err) {
		t.Fatalf("ReleaseGate = %v, want ErrGateNotReleased", err)
	}
	if got := podPatchNames(r.cs); len(got) != 0 {
		t.Errorf("pod patches %v, want none", got)
	}
}

// An extra pod that is not as it was created is not released, whatever the agent pod shows: no pod is patched and the run
// is torn down. One case per field extraGateReleasable checks; a field that shows the hold lost also says so.
func TestReleaseGateRefusesChangedExtraPod(t *testing.T) {
	for name, c := range map[string]struct {
		change   func(*corev1.Pod)
		holdLost bool
	}{
		"uid":      {func(p *corev1.Pod) { p.UID = "another-uid" }, false},
		"deletion": {func(p *corev1.Pod) { now := metav1.Now(); p.DeletionTimestamp = &now }, false},
		"another gate": {func(p *corev1.Pod) {
			p.Spec.SchedulingGates = append(p.Spec.SchedulingGates, corev1.PodSchedulingGate{Name: "other"})
		}, false},
		"gate removed":    {func(p *corev1.Pod) { p.Spec.SchedulingGates = nil }, true},
		"annotation":      {func(p *corev1.Pod) { p.Annotations[gateAnnotation] = gateReleasedPrefix + "1" }, true},
		"node bound":      {func(p *corev1.Pod) { p.Spec.NodeName = "node-1" }, true},
		"running":         {func(p *corev1.Pod) { p.Status.Phase = corev1.PodRunning }, true},
		"unknown phase":   {func(p *corev1.Pod) { p.Status.Phase = corev1.PodUnknown }, false},
		"run label":       {func(p *corev1.Pod) { p.Labels[labelRun] = uuid.NewString() }, false},
		"component label": {func(p *corev1.Pod) { p.Labels[labelComponent] = componentAgent }, false},
		"image":           {func(p *corev1.Pod) { p.Spec.Containers[0].Image = "registry.example/other:1" }, false},
		"init container": {func(p *corev1.Pod) {
			p.Spec.InitContainers = []corev1.Container{{Name: "init", Image: "registry.example/init:1"}}
		}, false},
		"past the bound": {func(p *corev1.Pod) { p.CreationTimestamp = metav1.NewTime(time.Now().Add(-24 * time.Hour)) }, false},
	} {
		t.Run(name, func(t *testing.T) {
			r := newHeldExtraRig(t)
			changeAgentPod(t, r.cs, r.extra, c.change)
			r.cs.ClearActions()
			err := r.d.ReleaseGate(context.Background(), r.rel)
			if !gateRelNotReleased(err) || errors.Is(err, runner.ErrGateHoldLost) != c.holdLost {
				t.Fatalf("ReleaseGate = %v, want ErrGateNotReleased (hold lost: %v)", err, c.holdLost)
			}
			if got := podPatchNames(r.cs); len(got) != 0 {
				t.Errorf("pod patches %v, want none", got)
			}
			if _, _, ending := r.flags(); !ending {
				t.Error("the failed release did not tear the run down")
			}
		})
	}
}

// Once the agent runs, the await waits for each extra's container and writes the slice that points its Service at the
// pod; an extra that does not start ends the run as an agent that does not start does.
func TestAwaitGatedStartWritesExtraSlices(t *testing.T) {
	t.Run("the slice names the pod", func(t *testing.T) {
		r := newHeldExtraRig(t)
		r.release()
		installExtraPodReactor(r.cs) // after the release: a kubelet runs no held pod, and the release refuses one running
		r.running()
		if _, err := r.await(); err != nil {
			t.Fatalf("AwaitGatedStart = %v, want a start", err)
		}
		slice, err := r.cs.DiscoveryV1().EndpointSlices(testNamespace).Get(context.Background(), extraSvcName(r.spec.RunID, 0), metav1.GetOptions{})
		if err != nil {
			t.Fatalf("the extra's EndpointSlice: %v", err)
		}
		if len(slice.Endpoints) != 1 || !slices.Equal(slice.Endpoints[0].Addresses, []string{extraPodTestIP}) {
			t.Errorf("endpoints %+v, want the extra pod's address %s", slice.Endpoints, extraPodTestIP)
		}
	})
	t.Run("a pod that is not the one created ends the run", func(t *testing.T) {
		r := newHeldExtraRig(t)
		r.release()
		installExtraPodReactor(r.cs)
		r.running()
		changeAgentPod(t, r.cs, r.extra, func(p *corev1.Pod) { p.UID = "another-uid" })
		where, err := r.await()
		if err == nil || errors.Is(err, runner.ErrGateGone) || where != nil || !strings.Contains(err.Error(), `"db"`) {
			t.Fatalf("AwaitGatedStart = %v, %v; want an error naming the extra and no start", where, err)
		}
		if _, gerr := r.cs.DiscoveryV1().EndpointSlices(testNamespace).Get(context.Background(), extraSvcName(r.spec.RunID, 0), metav1.GetOptions{}); gerr == nil {
			t.Error("the extra's EndpointSlice was written for a pod that is not the one created")
		}
		if _, _, ending := r.flags(); !ending {
			t.Error("the failed await did not tear the run down")
		}
	})
	t.Run("an extra that does not start ends the run", func(t *testing.T) {
		r := newHeldExtraRig(t)
		r.release()
		r.running()
		changeAgentPod(t, r.cs, r.extra, func(p *corev1.Pod) {
			p.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: "db", State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: 1}}}}
		})
		where, err := r.await()
		if err == nil || errors.Is(err, runner.ErrGateGone) || where != nil || !strings.Contains(err.Error(), `"db"`) {
			t.Fatalf("AwaitGatedStart = %v, %v; want an error naming the extra and no start", where, err)
		}
		if _, _, ending := r.flags(); !ending {
			t.Error("the failed await did not tear the run down")
		}
	})
}

// A held run's teardown deletes the extra pod with the run's other pods, waits for it to be gone and drops the
// NetworkPolicies only after that.
func TestTeardownCoversExtraPods(t *testing.T) {
	r := newHeldExtraRig(t)
	r.cs.ClearActions()
	if err := r.d.KillSandbox(context.Background(), r.sb.Ref); err != nil {
		t.Fatalf("KillSandbox: %v", err)
	}
	if !slices.Contains(r.g.bulk(), r.extra) {
		t.Errorf("the bulk pod delete removed %v, want it to include %s", r.g.bulk(), r.extra)
	}
	if pods, policies := gateRunObjects(t, r.cs, r.spec.RunID); pods != 0 || policies != 0 {
		t.Errorf("left %d pods and %d NetworkPolicies, want none", pods, policies)
	}
	bulkAt, listAt, policyAt := -1, -1, -1
	for i, a := range r.cs.Actions() {
		switch {
		case a.GetVerb() == "delete-collection" && a.GetResource().Resource == "pods" && bulkAt < 0:
			bulkAt = i
		case a.GetVerb() == "list" && a.GetResource().Resource == "pods" && bulkAt >= 0 && listAt < 0:
			listAt = i
		case a.GetVerb() == "delete-collection" && a.GetResource().Resource == "networkpolicies" && policyAt < 0:
			policyAt = i
		}
	}
	if bulkAt < 0 || listAt < bulkAt || policyAt < listAt {
		t.Errorf("pod delete at %d, pod list at %d, policy delete at %d; want the policies after the pods are gone", bulkAt, listAt, policyAt)
	}
}

// The kill confirmation reads the run's pods by the run label, so an extra pod still terminating keeps the
// NetworkPolicies and answers ErrTeardownConfirming, not a plain failure.
func TestStopConfirmingCoversExtraPods(t *testing.T) {
	r := newHeldExtraRig(t)
	r.cs.PrependReactor("delete-collection", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		list, err := r.cs.Tracker().List(podsGVR, corev1.SchemeGroupVersion.WithKind("Pod"), testNamespace)
		if err != nil {
			return true, nil, err
		}
		for _, p := range list.(*corev1.PodList).Items {
			if p.Name != r.extra {
				_ = r.cs.Tracker().Delete(podsGVR, p.Namespace, p.Name)
				continue
			}
			now := metav1.Now()
			p.DeletionTimestamp = &now // terminating: the kubelet has not finished it
			_ = r.cs.Tracker().Update(podsGVR, &p, p.Namespace)
		}
		return true, nil, nil
	})
	err := r.d.KillSandbox(context.Background(), r.sb.Ref)
	if !errors.Is(err, runner.ErrTeardownConfirming) {
		t.Fatalf("KillSandbox = %v, want ErrTeardownConfirming", err)
	}
	if _, policies := gateRunObjects(t, r.cs, r.spec.RunID); policies == 0 {
		t.Error("the NetworkPolicies went while an extra pod was still terminating")
	}
}

// The reserve proved NetworkPolicy, but a recheck between it and the create may have found the namespace unenforced, which
// CreateSandbox lets pass under AllowUnenforcedNetPol: an untrusted extra image gets no pod without its wall.
func TestCreateSandbox_ProxiedExtraRefusedWhenNetPolUnenforced(t *testing.T) {
	d, cs, f := newMCPTestDriver(t, Config{AllowUnenforcedNetPol: true})
	spec := proxiedExtraSpec()
	installProxyIPReactor(t, cs, "10.244.0.21")
	reserveProxiedExtras(t, d, f, &spec)
	setMCPNetPol(d, netPolUnenforced)
	cs.ClearActions()
	_, err := d.CreateSandbox(context.Background(), spec)
	if !errors.Is(err, errNetPolNotProven) {
		t.Fatalf("CreateSandbox: %v, want errNetPolNotProven", err)
	}
	for _, a := range mcpActions(cs) {
		if a.verb == "create" && a.res == "pods" && strings.HasPrefix(a.name, "wardyn-extra-") {
			t.Errorf("an unenforced namespace still got the extra pod %s", a.name)
		}
	}
}

// A policy of the run's extras deleted after the reserve is made again before the extra's pod, each of the two.
func TestCreateSandbox_ProxiedExtraRecreatesDeletedPolicy(t *testing.T) {
	for name, polName := range map[string]func(uuid.UUID) string{"the extra pods' policy": extraNetPolName, "the proxy pod's policy": extraLinkNetPolName} {
		t.Run(name, func(t *testing.T) {
			d, cs, f := newMCPTestDriver(t, Config{})
			spec := proxiedExtraSpec()
			installProxyIPReactor(t, cs, "10.244.0.21")
			installPodContainersReactor(t, cs, nil)
			installExtraPodReactor(cs)
			reserveProxiedExtras(t, d, f, &spec)
			nps := cs.NetworkingV1().NetworkPolicies(testNamespace)
			if err := nps.Delete(context.Background(), polName(spec.RunID), metav1.DeleteOptions{}); err != nil {
				t.Fatal(err)
			}
			if _, err := d.CreateSandbox(context.Background(), spec); err != nil {
				t.Fatalf("CreateSandbox: %v", err)
			}
			if _, err := nps.Get(context.Background(), polName(spec.RunID), metav1.GetOptions{}); err != nil {
				t.Errorf("the policy %s was not made again: %v", polName(spec.RunID), err)
			}
		})
	}
}

// The routes in the run's proxy config and its proxied extras must match both ways: a route no proxied extra is behind is
// refused as an extra with no route is, even for a run with no proxied extra at all, and no pod is made.
func TestCreateSandbox_ExtraRoutesWithoutProxiedExtraRefused(t *testing.T) {
	stray := proxy.ExtraRoute{Name: "ghost", Addr: "10.96.40.77", Ports: []int{9999}}
	for name, mutate := range map[string]func(spec *runner.SandboxSpec){
		"a run with no extra": func(s *runner.SandboxSpec) { s.Containers = nil; s.ProxyConfig.ExtraRoutes = []proxy.ExtraRoute{stray} },
		"a run with only a shared one": func(s *runner.SandboxSpec) {
			s.Containers[0].Network = ""
			s.ProxyConfig.ExtraRoutes = []proxy.ExtraRoute{stray}
		},
		"a proxied extra and one more": func(s *runner.SandboxSpec) { s.ProxyConfig.ExtraRoutes = append(s.ProxyConfig.ExtraRoutes, stray) },
	} {
		t.Run(name, func(t *testing.T) {
			d, cs, f := newMCPTestDriver(t, Config{})
			spec := proxiedExtraSpec()
			installProxyIPReactor(t, cs, "10.244.0.21")
			reserveProxiedExtras(t, d, f, &spec)
			mutate(&spec)
			cs.ClearActions()
			_, err := d.CreateSandbox(context.Background(), spec)
			if !errors.Is(err, errExtraRouteMismatch) {
				t.Fatalf("CreateSandbox: %v, want errExtraRouteMismatch", err)
			}
			for _, a := range mcpActions(cs) {
				if a.verb == "create" && a.res == "pods" && (strings.HasPrefix(a.name, "wardyn-extra-") || strings.HasPrefix(a.name, agentPodNamePrefix)) {
					t.Errorf("a refused run created %s", a.name)
				}
			}
		})
	}
}

// The agent pod gets the work folder's emptyDir for a shared extra even with no disk size, and not for a proxied one,
// which has a pod of its own and mounts nothing.
func TestCreateSandbox_WorkFolderOnlyForSharedExtra(t *testing.T) {
	for name, c := range map[string]struct {
		network string
		want    bool
	}{"a proxied extra alone": {types.ExtraNetworkProxied, false}, "a shared extra alone": {"", true}} {
		t.Run(name, func(t *testing.T) {
			d, cs, f := newMCPTestDriver(t, Config{})
			spec := proxiedExtraSpec()
			spec.Resources.DiskMiB = 0
			spec.Drives = nil
			spec.Containers[0].Network = c.network
			installProxyIPReactor(t, cs, "10.244.0.21")
			installPodContainersReactor(t, cs, nil)
			installExtraPodReactor(cs)
			if c.network != "" {
				reserveProxiedExtras(t, d, f, &spec)
			}
			sb, err := d.CreateSandbox(context.Background(), spec)
			if err != nil {
				t.Fatalf("CreateSandbox: %v", err)
			}
			got := slices.ContainsFunc(getTestPod(t, cs, sb.Ref).Spec.Volumes, func(v corev1.Volume) bool { return v.Name == scratchWorkVolumeName })
			if got != c.want {
				t.Errorf("agent pod has the %s volume: %v, want %v", scratchWorkVolumeName, got, c.want)
			}
		})
	}
}
