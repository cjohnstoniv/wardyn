// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package conformance_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const (
	mcpConfDigest = "1f2e3d4c5b6a79881f2e3d4c5b6a79881f2e3d4c5b6a79881f2e3d4c5b6a7988"
	mcpConfRelay  = "3130"
	// mcpConfCAPEM stands in for the run's CA, which wardynd always sets as WARDYN_MITM_CA_PEM: wardyn-mcp-host
	// exits 1 before it listens when that is empty. The host only writes it to a file, so any block will do.
	mcpConfCAPEM = "-----BEGIN CERTIFICATE-----\nY29uZm9ybWFuY2U=\n-----END CERTIFICATE-----\n"
)

// mcpConf is one run with MCP sandboxes on the cluster, and the clients the probes use.
type mcpConf struct {
	t       *testing.T
	r       runner.Runner
	mr      runner.MCPSandboxer
	restCfg *rest.Config
	cs      *kubernetes.Clientset
	ns      string
	image   string
	class   types.ConfinementClass
	runID   uuid.UUID
}

func (c *mcpConf) spec(n int) runner.MCPSandboxSpec {
	cfg, err := json.Marshal(map[string]any{
		"run_id": c.runID.String(), "control_plane_url": "http://127.0.0.1:9", "run_token": "conformance",
		"control_plane_audience": proxy.MCPSandboxAudience, "listen": ":3128",
		"mcp_relay_inbound": map[string]any{"listen": ":" + mcpConfRelay, "token_sha256": mcpConfDigest, "upstream": "127.0.0.1:8765"},
	})
	if err != nil {
		panic(err) // a map of strings always marshals
	}
	return runner.MCPSandboxSpec{
		ID:               runner.MCPSandboxID{RunID: c.runID, Ordinal: n, Rank: n, Class: c.class},
		ServerKey:        "conformance-" + strconv.Itoa(n),
		Image:            c.image,
		Launch:           types.ComponentMCPLaunch{Command: "/bin/cat"}, // wardyn-mcp-host serves :8765 whatever its child does
		PlatformEnv:      map[string]string{"WARDYN_MCP_LAUNCH_JSON": `{"command":"/bin/cat"}`, "WARDYN_MITM_CA_PEM": mcpConfCAPEM},
		ProxyConfig:      cfg,
		RelayTokenSHA256: mcpConfDigest,
		Resources:        runner.Resources{CPUMillis: 250, MemoryMiB: 128},
		Labels:           map[string]string{"wardyn.conformance": "true"},
	}
}

func (c *mcpConf) suffix(n int) string { return c.runID.String() + "-" + strconv.Itoa(n) }
func (c *mcpConf) mcpPod(n int) string { return runner.MCPSandboxNamePrefix + c.suffix(n) }
func (c *mcpConf) proxySvc(n int) string {
	return "wardyn-proxy-svc-" + c.runID.String() + "-mp" + strconv.Itoa(n)
}
func (c *mcpConf) hostSvc(n int) string {
	return "wardyn-proxy-svc-" + c.runID.String() + "-mh" + strconv.Itoa(n)
}

// createStart creates and starts ordinal n, and returns its relay address and how long the start took.
func (c *mcpConf) createStart(t *testing.T, ctx context.Context, n int) (string, time.Duration) {
	t.Helper()
	sb, err := c.mr.CreateMCPSandbox(ctx, c.spec(n))
	if err != nil {
		t.Fatalf("CreateMCPSandbox %d: %v", n, err)
	}
	began := time.Now()
	if err := c.mr.StartMCPSandbox(ctx, sb.ID); err != nil {
		t.Fatalf("StartMCPSandbox %d: %v", n, err)
	}
	return sb.RelayAddr, time.Since(began)
}

func (c *mcpConf) clusterIP(t *testing.T, ctx context.Context, ns, name string) string {
	t.Helper()
	svc, err := c.cs.CoreV1().Services(ns).Get(ctx, name, metav1.GetOptions{})
	if err != nil || svc.Spec.ClusterIP == "" {
		t.Fatalf("Service %s/%s and its ClusterIP: %v", ns, name, err)
	}
	return svc.Spec.ClusterIP
}

func (c *mcpConf) podIP(ctx context.Context, selector string) string {
	c.t.Helper()
	pods, err := c.cs.CoreV1().Pods(c.ns).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil || len(pods.Items) != 1 || pods.Items[0].Status.PodIP == "" {
		c.t.Fatalf("one pod with an address for %s (err %v)", selector, err)
	}
	return pods.Items[0].Status.PodIP
}

// probeResults are the results a dial can prove it ran to: it connected, or it was refused or timed out. Anything
// else (a failed exec, no nc in the image, output without the closing line) is inconclusive and fails the test, so a
// broken probe never reads as "unreachable".
var probeResults = map[string]bool{"connected": true, "refused-or-timeout": false}

// reached dials host:port from the container with nc, up to five times, logging each attempt; it reports whether
// any attempt connected. An inconclusive attempt fails t.
func (c *mcpConf) reached(t *testing.T, ctx context.Context, km, probe, pod, container, host, port string) bool {
	t.Helper()
	script := fmt.Sprintf("if ! command -v nc >/dev/null 2>&1; then echo probe=no-nc; elif nc -z -w 3 %s %s; then echo probe=connected; "+
		"else echo probe=refused-or-timeout; fi; echo probe_ran=1", host, port)
	for i := 1; i <= 5; i++ {
		out, err := execInPod(ctx, c.restCfg, c.cs, c.ns, pod, container, []string{"sh", "-c", script}, &bytes.Buffer{})
		got := parseLines(out)
		ok, conclusive := probeResults[got["probe"]]
		if err != nil || got["probe_ran"] != "1" || !conclusive {
			t.Logf("%s %s attempt=%d result=inconclusive", km, probe, i)
			t.Fatalf("%s %s from %s/%s did not prove it ran (exec err %v, output %q): the verdict would mean nothing", km, probe, pod, container, err, out)
		}
		t.Logf("%s %s attempt=%d reached=%v", km, probe, i, ok)
		if ok {
			return true
		}
	}
	return false
}

// localReady is the readiness control for the pod a phase's blocked dials run from: a listener started in it, on
// its own loopback, must be reached in the same phase, so the exec and nc are proven to work there.
func (c *mcpConf) localReady(t *testing.T, ctx context.Context, km, pod, container string) {
	t.Helper()
	const port = "18080"
	if _, err := execInPod(ctx, c.restCfg, c.cs, c.ns, pod, container,
		[]string{"sh", "-c", "(nohup nc -lk -p " + port + " >/dev/null 2>&1 &); sleep 1"}, &bytes.Buffer{}); err != nil {
		t.Fatalf("%s: start a listener in %s/%s: %v", km, pod, container, err)
	}
	if !c.reached(t, ctx, km, "local_control_"+pod, pod, container, "127.0.0.1", port) {
		t.Fatalf("%s: %s/%s could not reach its own listener; the blocked dials from it would mean nothing", km, pod, container)
	}
}

// standIn is a pod of the probe image carrying labels, so the run's policies select it as they would the pod
// whose labels it copies.
func (c *mcpConf) standIn(ctx context.Context, what string, labels map[string]string) string {
	c.t.Helper()
	name := "wardyn-conformance-mcp-" + what + "-" + c.runID.String()[:8]
	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: c.ns, Labels: labels},
		Spec: corev1.PodSpec{
			RestartPolicy:                corev1.RestartPolicyNever,
			AutomountServiceAccountToken: ptr(false),
			Containers: []corev1.Container{{
				Name: standInContainer, Image: c.image, Command: []string{"sh", "-c", "exec sleep 3600"},
				SecurityContext: restrictedContainer(1000),
			}},
		},
	}
	if _, err := c.cs.CoreV1().Pods(c.ns).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		c.t.Fatalf("create the %s stand-in: %v", what, err)
	}
	c.t.Cleanup(func() {
		_ = c.cs.CoreV1().Pods(c.ns).Delete(context.Background(), name, metav1.DeleteOptions{GracePeriodSeconds: ptr(int64(0))})
	})
	waitFor(c.t, 2*time.Minute, "the "+what+" stand-in to run", func() bool {
		p, err := c.cs.CoreV1().Pods(c.ns).Get(context.Background(), name, metav1.GetOptions{})
		return err == nil && p.Status.Phase == corev1.PodRunning
	})
	return name
}

func (c *mcpConf) labels(component string, ordinal int) map[string]string {
	l := map[string]string{"wardyn.managed": "true", "wardyn.run-id": c.runID.String(), "wardyn.component": component}
	if ordinal >= 0 {
		l["wardyn.mcp-ordinal"] = strconv.Itoa(ordinal)
	}
	return l
}

func (c *mcpConf) count(t *testing.T, ctx context.Context, list func(context.Context, metav1.ListOptions) (int, error), selector string) int {
	t.Helper()
	n, err := list(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		t.Fatalf("list %s: %v", selector, err)
	}
	return n
}

// testMCPSandbox proves, on a cluster whose CNI enforces NetworkPolicy, what holds an MCP server's sandbox apart
// from its run: KM1 to KM3 are its reachability, KM6 is the run's deny-all policy alone, KM4 a restart and the
// run's MCP kill, KM5 the run's teardown.
func testMCPSandbox(t *testing.T, r runner.Runner, agentImage string) {
	t.Helper()
	mr, ok := r.(runner.MCPSandboxer)
	if !ok {
		t.Fatal("the runner does not create MCP sandboxes")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 12*time.Minute)
	defer cancel()
	_, ns := conformanceClientset(t)
	restCfg, cs := standInClients(t)
	caps, err := r.Capabilities(ctx)
	if err != nil {
		t.Fatalf("Capabilities: %v", err)
	}
	if len(caps.ConfinementClasses) == 0 {
		t.Skip("no ConfinementClasses declared; cannot create a sandbox")
	}
	c := &mcpConf{t: t, r: r, mr: mr, restCfg: restCfg, cs: cs, ns: ns, image: agentImage,
		class: caps.ConfinementClasses[len(caps.ConfinementClasses)-1], runID: uuid.New()}
	agentSpec := runner.SandboxSpec{
		RunID: c.runID, Image: agentImage, ConfinementClass: c.class,
		Labels:      map[string]string{"wardyn.conformance": "true"},
		ProxyConfig: runner.ProxyConfig{ControlPlaneURL: "http://127.0.0.1:9", RunToken: "conformance"},
		Resources:   runner.Resources{CPUMillis: 250, MemoryMiB: 128},
	}
	sb, err := r.CreateSandbox(ctx, agentSpec)
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	checkClass(t, cs, ns, suiteRuntimes(), agentSpec, sb)
	tornDown := false
	t.Cleanup(func() {
		if !tornDown {
			stopCtx, stop := context.WithTimeout(context.Background(), time.Minute)
			defer stop()
			_ = r.StopSandbox(stopCtx, sb.Ref)
		}
	})

	// Ordinals 0 and 1 both run before any probe: "ordinal 1's proxy" must exist for KM1 and KM3 to mean anything.
	relay0, _ := c.createStart(t, ctx, 0)
	c.createStart(t, ctx, 1)
	for n := range 2 {
		waitFor(t, 2*time.Minute, "MCP pod "+strconv.Itoa(n)+" to run", func() bool {
			p, err := cs.CoreV1().Pods(ns).Get(context.Background(), c.mcpPod(n), metav1.GetOptions{})
			return err == nil && p.Status.Phase == corev1.PodRunning
		})
	}
	port := strconv.Itoa(runner.ProxyListenPort)
	agentPod := "wardyn-agent-" + c.runID.String()
	agentProxyIP := c.podIP(ctx, "wardyn.run-id="+c.runID.String()+",wardyn.component=proxy")
	agentIP := c.podIP(ctx, "wardyn.run-id="+c.runID.String()+",wardyn.component=agent")
	proxy0, proxy1 := c.clusterIP(t, ctx, ns, c.proxySvc(0)), c.clusterIP(t, ctx, ns, c.proxySvc(1))
	host0 := c.clusterIP(t, ctx, ns, c.hostSvc(0))
	dnsIP := c.clusterIP(t, ctx, "kube-system", "kube-dns")
	mcpProxy0 := c.standIn(ctx, "mp0", c.labels("mcp-proxy", 0))
	mcpProxy1 := c.standIn(ctx, "mp1", c.labels("mcp-proxy", 1))
	agentProxy := c.standIn(ctx, "ap", c.labels("proxy", -1))

	t.Run("KM1", func(t *testing.T) {
		c.localReady(t, ctx, "KM1", c.mcpPod(0), "mcp")
		c.localReady(t, ctx, "KM1", mcpProxy0, standInContainer)
		if !c.reached(t, ctx, "KM1", "own_proxy", c.mcpPod(0), "mcp", proxy0, port) {
			t.Fatal("the MCP pod could not reach its own proxy: the positive control; the blocks below prove nothing")
		}
		for _, p := range []struct{ name, host, port string }{
			{"agent_proxy", agentProxyIP, port}, {"other_proxy", proxy1, port}, {"cluster_dns", dnsIP, "53"}, {"public", "1.1.1.1", "443"},
		} {
			if c.reached(t, ctx, "KM1", p.name, c.mcpPod(0), "mcp", p.host, p.port) {
				t.Errorf("the MCP pod reached %s (%s:%s)", p.name, p.host, p.port)
			}
		}
		// The controls: each target below is a live listener.
		if !c.reached(t, ctx, "KM1", "agent_to_its_proxy", agentPod, standInContainer, "wardyn-proxy", port) {
			t.Fatal("the agent could not reach its own proxy, so the agent proxy is no live listener to be blocked from")
		}
		if _, err := execInPod(ctx, restCfg, cs, ns, agentPod, standInContainer, []string{"sh", "-c", "nohup nc -lk -p " + port + " >/dev/null 2>&1 &"}, &bytes.Buffer{}); err != nil {
			t.Fatalf("start a listener in the agent pod: %v", err)
		}
		if !c.reached(t, ctx, "KM1", "agent_listener_local", agentPod, standInContainer, "127.0.0.1", port) {
			t.Fatal("the agent pod's own listener is not up")
		}
		for _, p := range []struct{ name, host string }{{"standin_to_agent_proxy", agentProxyIP}, {"standin_to_agent", agentIP}} {
			if c.reached(t, ctx, "KM1", p.name, mcpProxy0, standInContainer, p.host, port) {
				t.Errorf("an MCP proxy reached %s (%s:%s)", p.name, p.host, port)
			}
		}
	})

	t.Run("KM2", func(t *testing.T) {
		c.localReady(t, ctx, "KM2", agentPod, standInContainer)
		c.localReady(t, ctx, "KM2", c.mcpPod(0), "mcp")
		if !c.reached(t, ctx, "KM2", "agent_proxy_to_relay", agentProxy, standInContainer, proxy0, mcpConfRelay) {
			t.Fatal("the agent proxy could not reach the relay")
		}
		if c.reached(t, ctx, "KM2", "agent_to_relay", agentPod, standInContainer, proxy0, mcpConfRelay) {
			t.Error("the agent reached the relay")
		}
		if c.reached(t, ctx, "KM2", "mcp_to_relay", c.mcpPod(0), "mcp", proxy0, mcpConfRelay) {
			t.Error("the MCP pod reached the relay")
		}
	})

	t.Run("KM3", func(t *testing.T) {
		c.localReady(t, ctx, "KM3", mcpProxy1, standInContainer)
		c.localReady(t, ctx, "KM3", agentPod, standInContainer)
		if !c.reached(t, ctx, "KM3", "own_proxy_to_host", mcpProxy0, standInContainer, host0, "8765") {
			t.Fatal("ordinal 0's proxy could not reach its host")
		}
		if c.reached(t, ctx, "KM3", "other_proxy_to_host", mcpProxy1, standInContainer, host0, "8765") {
			t.Error("ordinal 1's proxy reached ordinal 0's host")
		}
		if c.reached(t, ctx, "KM3", "agent_to_host", agentPod, standInContainer, host0, "8765") {
			t.Error("the agent reached the host")
		}
	})

	t.Run("KM6", func(t *testing.T) {
		// Ordinal 1 has served KM1 and KM3. It goes first so the one-node cluster has the CPU for ordinal 2.
		if err := mr.KillMCPSandbox(ctx, c.spec(1).ID); err != nil {
			t.Fatalf("KillMCPSandbox for ordinal 1: %v", err)
		}
		c.createStart(t, ctx, 2)
		proxy2 := c.clusterIP(t, ctx, ns, c.proxySvc(2))
		// The control: with its allow policies in place, the MCP pod reaches its own proxy through that Service, so
		// the blocked dial below fails for the policies' sake, not a broken Service path or a proxy that is down.
		c.localReady(t, ctx, "KM6", c.mcpPod(2), "mcp")
		if !c.reached(t, ctx, "KM6", "own_proxy_allowed", c.mcpPod(2), "mcp", proxy2, port) {
			t.Fatal("with its policies in place, ordinal 2's MCP pod could not reach its own proxy")
		}
		for _, name := range []string{runner.MCPSandboxNamePrefix + "netpol-" + c.suffix(2), runner.MCPSandboxNamePrefix + "proxy-netpol-" + c.suffix(2)} {
			if err := cs.NetworkingV1().NetworkPolicies(ns).Delete(ctx, name, metav1.DeleteOptions{}); err != nil {
				t.Fatalf("delete %s: %v", name, err)
			}
		}
		time.Sleep(10 * time.Second) // the CNI applies the deletes
		c.localReady(t, ctx, "KM6", c.mcpPod(2), "mcp")
		for _, p := range []struct{ name, host, port string }{{"own_proxy", proxy2, port}, {"public", "1.1.1.1", "443"}} {
			if c.reached(t, ctx, "KM6", p.name, c.mcpPod(2), "mcp", p.host, p.port) {
				t.Errorf("with only mcp-deny, the MCP pod reached %s", p.name)
			}
		}
		if err := mr.KillMCPSandbox(ctx, c.spec(2).ID); err != nil {
			t.Errorf("KillMCPSandbox with its policies already gone: %v", err)
		}
	})

	t.Run("KM4", func(t *testing.T) {
		began := time.Now()
		if err := mr.KillMCPSandbox(ctx, c.spec(0).ID); err != nil {
			t.Fatalf("KillMCPSandbox: %v", err)
		}
		killed := time.Since(began)
		again, started := c.createStart(t, ctx, 0)
		t.Logf("KM4 start_ms=%d kill_ms=%d", started.Milliseconds(), killed.Milliseconds())
		if again != relay0 {
			t.Errorf("relay address %s after a restart, want %s", again, relay0)
		}
		if err := mr.KillRunMCPSandboxes(ctx, c.runID); err != nil {
			t.Fatalf("KillRunMCPSandboxes: %v", err)
		}
		run := "wardyn.run-id=" + c.runID.String()
		mcpSel := run + ",wardyn.component in (mcp,mcp-proxy)"
		pods := func(ctx context.Context, o metav1.ListOptions) (int, error) {
			l, err := cs.CoreV1().Pods(ns).List(ctx, o)
			if err != nil {
				return 0, err
			}
			n := 0
			for _, p := range l.Items {
				if p.Name != mcpProxy0 && p.Name != mcpProxy1 && p.Name != agentProxy { // the stand-ins carry MCP labels
					n++
				}
			}
			return n, nil
		}
		secrets := func(ctx context.Context, o metav1.ListOptions) (int, error) {
			l, err := cs.CoreV1().Secrets(ns).List(ctx, o)
			if err != nil {
				return 0, err
			}
			return len(l.Items), nil
		}
		netpols := func(ctx context.Context, o metav1.ListOptions) (int, error) {
			l, err := cs.NetworkingV1().NetworkPolicies(ns).List(ctx, o)
			if err != nil {
				return 0, err
			}
			return len(l.Items), nil
		}
		services := func(ctx context.Context, o metav1.ListOptions) (int, error) {
			l, err := cs.CoreV1().Services(ns).List(ctx, o)
			if err != nil {
				return 0, err
			}
			return len(l.Items), nil
		}
		for what, n := range map[string]int{
			"MCP pods": c.count(t, ctx, pods, mcpSel), "MCP Secrets": c.count(t, ctx, secrets, mcpSel), "MCP policies": c.count(t, ctx, netpols, mcpSel),
		} {
			if n != 0 {
				t.Errorf("%d %s remain after KillRunMCPSandboxes", n, what)
			}
		}
		if c.count(t, ctx, pods, run+",wardyn.component in (agent,proxy)") != 2 {
			t.Error("the run's agent and proxy pods did not both survive KillRunMCPSandboxes")
		}
		if c.count(t, ctx, netpols, run+",wardyn.component in (mcp-relay,mcp-deny)") != 2 {
			t.Error("the relay policy and mcp-deny did not both survive KillRunMCPSandboxes")
		}
		if c.count(t, ctx, services, mcpSel) == 0 {
			t.Error("the MCP Services did not survive KillRunMCPSandboxes")
		}
	})

	t.Run("KM5", func(t *testing.T) {
		if err := r.StopSandbox(ctx, sb.Ref); err != nil {
			t.Fatalf("StopSandbox: %v", err)
		}
		tornDown = true
		for _, name := range []string{mcpProxy0, mcpProxy1, agentProxy} {
			_ = cs.CoreV1().Pods(ns).Delete(ctx, name, metav1.DeleteOptions{GracePeriodSeconds: ptr(int64(0))})
		}
		run := metav1.ListOptions{LabelSelector: "wardyn.run-id=" + c.runID.String()}
		waitFor(t, 2*time.Minute, "every object of the run to go", func() bool {
			svcs, e1 := cs.CoreV1().Services(ns).List(ctx, run)
			slices, e2 := cs.DiscoveryV1().EndpointSlices(ns).List(ctx, run)
			nps, e3 := cs.NetworkingV1().NetworkPolicies(ns).List(ctx, run)
			pods, e4 := cs.CoreV1().Pods(ns).List(ctx, run)
			return e1 == nil && e2 == nil && e3 == nil && e4 == nil &&
				len(svcs.Items)+len(slices.Items)+len(nps.Items)+len(pods.Items) == 0
		})
	})
}
