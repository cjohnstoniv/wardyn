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

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const extraPodTestIP = "10.244.5.9"

// installExtraPodReactor reports every extra pod's containers Running at extraPodTestIP, as the kubelet would.
func installExtraPodReactor(cs *fake.Clientset) {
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
		pod.Status.ContainerStatuses = statusesAllRunning(pod, nil)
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

	acts := mcpActions(cs)
	extraAt, agentAt := mcpIndex(acts, "create", "pods", pod.Name), mcpIndex(acts, "create", "pods", agent.Name)
	sliceAt := mcpIndex(acts, "create", "endpointslices", extraSvcName(spec.RunID, 0))
	if extraAt < 0 || agentAt < 0 || sliceAt < 0 || extraAt > agentAt || sliceAt < agentAt {
		t.Errorf("extra pod at %d, agent pod at %d, extra slice at %d; want the extra pod, then the agent pod, then the slice\n%v", extraAt, agentAt, sliceAt, acts)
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

// A held start does not host a proxied extra yet: it is refused, and no extra pod exists.
func TestCreateSandbox_ProxiedExtraRefusedWhenHeld(t *testing.T) {
	d, cs, _ := newGateDriver(t, Config{})
	installPodUIDReactor(cs)
	installObjectUIDReactor(cs)
	setMCPNetPol(d, netPolProven)
	installProxyIPReactor(t, cs, "10.244.0.31")
	spec := proxiedExtraSpec()
	spec.GateAgent = true
	routes, err := d.ReserveExtraRoutes(context.Background(), "", spec)
	if err != nil {
		t.Fatalf("ReserveExtraRoutes: %v", err)
	}
	spec.ProxyConfig.ExtraRoutes = routes
	cs.ClearActions()
	if _, err := d.CreateSandbox(context.Background(), spec); !errors.Is(err, errProxiedExtrasUnsupported) {
		t.Fatalf("CreateSandbox held: %v, want errProxiedExtrasUnsupported", err)
	}
	for _, a := range mcpActions(cs) {
		if a.verb == "create" && a.res == "pods" && strings.HasPrefix(a.name, "wardyn-extra-") {
			t.Errorf("a held run created %s", a.name)
		}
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
			d, cs, _ := newMCPTestDriver(t, c.cfg)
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
