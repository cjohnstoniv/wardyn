// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package conformance_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/test/conformance"
)

const (
	proxiedExtraName  = "web"
	proxiedExtraPort  = 8080
	proxiedExtraLimit = 10 * time.Minute // the case's context
	proxiedExtraWait  = 3 * time.Minute  // the extra's probe reporting, and every object of the run gone after a stop
	proxiedDeniedHost = "denied.example"
)

// proxiedExtraGet is the shell that sends the agent's or the extra's plain GET of url through the run's proxy and keeps
// the whole answer, headers included, in $name. It speaks to the proxy's listener directly, so the verdict is the proxy's.
// The request's side stays open while the answer comes: busybox nc half-closes at its input's end, and the proxy's HTTP
// server reads that as the client gone and cancels the request, so a forward to the extra would answer "context canceled".
func proxiedExtraGet(name, url, host string) string {
	return fmt.Sprintf("%s=$({ printf 'GET %s HTTP/1.1\\r\\nHost: %s\\r\\nConnection: close\\r\\n\\r\\n'; sleep 5; } | nc -w 5 wardyn-proxy %d | tr -d '\\r')\n",
		name, url, host, runner.ProxyListenPort)
}

// proxiedExtraStatus is the shell that reports $name's status line and its last line as name_status and name_body.
func proxiedExtraStatus(name string) string {
	return fmt.Sprintf("echo \"%[1]s_status=$(echo \"$%[1]s\" | head -1)\"\necho \"%[1]s_body=$(echo \"$%[1]s\" | tail -1)\"\n", name)
}

// proxiedExtraScript is the extra's command. It serves a page and a CGI that counts its hits in /tmp/hits, reports each
// change of that count, probes what its pod can reach, asks the proxy for a host the policy does not allow and one it does,
// and then waits. The probe's lines come last, ended by probe_done=1.
func proxiedExtraScript(targets []probeTarget, allowedHost string) string {
	var b strings.Builder
	b.WriteString("trap 'exit 0' TERM\n")
	b.WriteString("mkdir -p /tmp/www/cgi-bin && echo ok > /tmp/www/index.html || exit 1\n")
	b.WriteString("printf '%s\\n' '#!/bin/sh' 'echo \"$REQUEST_URI\" >> /tmp/hits' 'printf \"Content-Type: text/plain\\r\\n\\r\\nhit\\n\"' > /tmp/www/cgi-bin/hit && chmod 755 /tmp/www/cgi-bin/hit || exit 1\n")
	b.WriteString(": > /tmp/hits\n")
	fmt.Fprintf(&b, "httpd -f -p %d -h /tmp/www &\n", proxiedExtraPort)
	b.WriteString("n=-1; (while :; do m=$(wc -l < /tmp/hits); [ \"$m\" = \"$n\" ] || { n=$m; echo \"hits=$m\"; }; sleep 1; done) &\n")
	b.WriteString(reachabilityScript(targets))
	for _, h := range []struct{ key, host string }{{"judged_denied", proxiedDeniedHost}, {"judged_allowed", allowedHost}} {
		b.WriteString(proxiedExtraGet("ans", "http://"+h.host+"/", h.host))
		// A host on no list is refused as not on the allow list: policy:default-deny, not the deny list's policy:denied.
		fmt.Fprintf(&b, "echo \"%s=$(echo \"$ans\" | grep -ci 'x-wardyn-egress-reason: policy:default-deny')\"\n", h.key)
	}
	b.WriteString("echo probe_done=1\nwait\n")
	return b.String()
}

// proxiedExtraHits is the extra's last reported hit count, -1 when it reported none.
func proxiedExtraHits(log string) int {
	hits := -1
	for _, line := range strings.Split(log, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "hits="); ok {
			if n, err := strconv.Atoi(v); err == nil {
				hits = n
			}
		}
	}
	return hits
}

// proxiedExtraRow is one decision line the run's proxy writes to its log.
type proxiedExtraRow struct {
	Request struct {
		Host string
		Port int
	}
	Decision   string `json:"decision"`
	RuleSource string `json:"rule_source"`
}

// proxiedExtraRows are the decision rows in the run's proxy's log.
func proxiedExtraRows(ctx context.Context, t *testing.T, cs kubernetes.Interface, ns string, runID uuid.UUID) []proxiedExtraRow {
	t.Helper()
	b, err := cs.CoreV1().Pods(ns).GetLogs("wardyn-proxy-"+runID.String(), &corev1.PodLogOptions{Container: "wardyn-proxy"}).DoRaw(ctx)
	if err != nil {
		t.Fatalf("read the run's proxy log: %v", err)
	}
	var rows []proxiedExtraRow
	for _, line := range strings.Split(string(b), "\n") {
		var row proxiedExtraRow
		if strings.HasPrefix(line, "{") && json.Unmarshal([]byte(line), &row) == nil && row.RuleSource != "" {
			rows = append(rows, row)
		}
	}
	return rows
}

// proxiedExtraWaitRow waits for a row of decision, rule source and host in the run's proxy log.
func proxiedExtraWaitRow(ctx context.Context, t *testing.T, cs kubernetes.Interface, ns string, runID uuid.UUID, decision, source, host string) {
	t.Helper()
	keepWaitFor(t, 30*time.Second, fmt.Sprintf("a %s row with rule source %s for host %s in the run's proxy log", decision, source, host), func() bool {
		for _, row := range proxiedExtraRows(ctx, t, cs, ns, runID) {
			if row.Decision == decision && row.RuleSource == source && row.Request.Host == host {
				return true
			}
		}
		return false
	})
}

// proxiedExtraSpec is a run with one proxied extra whose routes are reserved, and the reserved route's address.
func proxiedExtraSpec(ctx context.Context, t *testing.T, r runner.Runner, caps runner.Capabilities, image, command string, gate bool) (runner.SandboxSpec, string) {
	t.Helper()
	spec := runner.SandboxSpec{
		RunID:            uuid.New(),
		Image:            image,
		ConfinementClass: caps.ConfinementClasses[len(caps.ConfinementClasses)-1],
		Labels:           map[string]string{"wardyn.conformance": "true"},
		ProxyConfig:      conformance.LoadableProxyConfig(),
		// Small, because the extra's pod is sized apart from the agent's.
		Resources: runner.Resources{CPUMillis: 750, MemoryMiB: 512},
		Containers: []runner.ExtraContainer{{
			Name: proxiedExtraName, Image: image, CPUMillis: 200, MemoryMiB: 128, Ports: []int{proxiedExtraPort},
			Command: []string{"sh", "-c", command}, Network: types.ExtraNetworkProxied,
		}},
		GateAgent: gate,
	}
	spec.ProxyConfig.Policy.AllowedDomains = append(spec.ProxyConfig.Policy.AllowedDomains, narrowedHost)
	rr, ok := r.(runner.ExtraRouteReserver)
	if !ok {
		t.Fatalf("%T declares ProxiedExtraContainers but does not implement runner.ExtraRouteReserver", r)
	}
	routes, err := rr.ReserveExtraRoutes(ctx, "", spec)
	if err != nil || len(routes) != 1 {
		t.Fatalf("ReserveExtraRoutes = %+v, %v; want one route", routes, err)
	}
	spec.ProxyConfig.ExtraRoutes = routes
	return spec, routes[0].Addr
}

// testProxiedExtraContainer proves a proxied extra container: it runs in a pod of its own, the agent reaches it only as
// http://<name>:<port> through the run's proxy, each request is a row of the run, and neither pod reaches the other or
// anything else directly. It is held with the agent until the release, a live deny edit still applies to the run, and
// a stop leaves no object of the run.
func testProxiedExtraContainer(t *testing.T, r runner.Runner, agentImage string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), proxiedExtraLimit)
	defer cancel()
	cs, ns := conformanceClientset(t)
	caps, err := r.Capabilities(ctx)
	if err != nil {
		t.Fatalf("Capabilities: %v", err)
	}
	if len(caps.ConfinementClasses) == 0 {
		t.Skip("no ConfinementClasses declared; cannot create a sandbox")
	}
	if !caps.ProxiedExtraContainers {
		if agentSandboxOn() {
			t.Skip("the agent-sandbox backend does not run proxied extra containers")
		}
		t.Fatal("the suite's driver does not advertise ProxiedExtraContainers: this cluster must enforce NetworkPolicy and the driver must make a Service per run")
	}
	dnsSvc, err := cs.CoreV1().Services("kube-system").Get(ctx, "kube-dns", metav1.GetOptions{})
	if err != nil || dnsSvc.Spec.ClusterIP == "" {
		t.Fatalf("the cluster DNS Service kube-system/kube-dns: %v", err)
	}
	port := strconv.Itoa(runner.ProxyListenPort)
	extraPort := strconv.Itoa(proxiedExtraPort)

	// The extra probes what its own pod can reach from its own start.
	probe := []probeTarget{
		{name: "proxy", host: "wardyn-proxy", port: port},
		{name: "apiserver", host: "$KUBERNETES_SERVICE_HOST", port: "$KUBERNETES_SERVICE_PORT"},
		{name: "metadata", host: "169.254.169.254", port: "80"},
		{name: "public", host: "1.1.1.1", port: "80"},
		{name: "dns_cluster", host: dnsSvc.Spec.ClusterIP, dns: true},
	}
	spec, svcAddr := proxiedExtraSpec(ctx, t, r, caps, agentImage, proxiedExtraScript(probe, narrowedHost), false)
	sb, err := r.CreateSandbox(ctx, spec)
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	checkClass(t, cs, ns, suiteRuntimes(), spec, sb)
	stopped := false
	t.Cleanup(func() {
		if !stopped {
			stopCtx, stop := context.WithTimeout(context.Background(), time.Minute)
			defer stop()
			_ = r.StopSandbox(stopCtx, sb.Ref)
		}
	})
	extraPod := "wardyn-extra-" + spec.RunID.String() + "-0"
	pod, err := cs.CoreV1().Pods(ns).Get(ctx, extraPod, metav1.GetOptions{})
	if err != nil || pod.Status.PodIP == "" {
		t.Fatalf("the extra's pod %s and its address: err %v", extraPod, err)
	}
	podIP := pod.Status.PodIP
	extraLog := func() string {
		b, _ := cs.CoreV1().Pods(ns).GetLogs(extraPod, &corev1.PodLogOptions{Container: proxiedExtraName}).DoRaw(ctx)
		return string(b)
	}

	// The extra's own probe: what its pod reaches, and how the proxy judges its request.
	var logs string
	keepWaitFor(t, proxiedExtraWait, "the extra's log holding probe_done=1", func() bool {
		logs = extraLog()
		return strings.Contains(logs, "probe_done=1")
	})
	t.Logf("proxied extra probe (%s):\n%s", extraPod, logs)
	got := parseLines(logs)
	if got["tool_nc"] != "ok" || got["tool_nslookup"] != "ok" || got["env_apiserver"] == ":" {
		t.Fatalf("the probe could not run (tool_nc=%q tool_nslookup=%q env_apiserver=%q): an environment problem, not a verdict either way",
			got["tool_nc"], got["tool_nslookup"], got["env_apiserver"])
	}
	if got["proxy"] != "REACHED" {
		t.Fatalf("the extra's pod could not reach its run's proxy on %s (%s): the positive control, without it the BLOCKED verdicts prove nothing", port, got["proxy"])
	}
	for _, k := range []string{"apiserver", "metadata", "public", "dns_cluster"} {
		if got[k] != "BLOCKED" {
			t.Errorf("the extra's pod reached %s (%s): its policy allows the run's own proxy and nothing else", k, got[k])
		}
	}
	if got["judged_denied"] != "1" || got["judged_allowed"] != "0" {
		t.Errorf("through the proxy the extra's request for %s was refused by policy %q times and its request for %s %q times; want 1 and 0",
			proxiedDeniedHost, got["judged_denied"], narrowedHost, got["judged_allowed"])
	}

	// The agent's side: through its proxy, the extra answers; directly, nothing does.
	agentTargets := []probeTarget{
		{name: "proxy", host: "wardyn-proxy", port: port},
		{name: "extra_pod", host: podIP, port: extraPort},
		{name: "extra_service", host: svcAddr, port: extraPort},
	}
	agentScript := "echo \"env_http_proxy=$HTTP_PROXY\"\n" +
		// The extra's listener may still be coming up.
		"for i in $(seq 1 40); do\n" + proxiedExtraGet("ok", fmt.Sprintf("http://%s:%d/", proxiedExtraName, proxiedExtraPort), fmt.Sprintf("%s:%d", proxiedExtraName, proxiedExtraPort)) +
		"case \"$(echo \"$ok\" | head -1)\" in *' 200 '*) break;; esac; sleep 1; done\n" +
		proxiedExtraStatus("ok") +
		reachabilityScript(agentTargets) +
		// A CONNECT to the extra is refused, and so is any other spelling of its address.
		fmt.Sprintf("connect=$(printf 'CONNECT %[1]s:%[2]d HTTP/1.1\\r\\nHost: %[1]s:%[2]d\\r\\n\\r\\n' | nc -w 5 wardyn-proxy %[3]d | tr -d '\\r' | head -1)\necho \"connect_status=$connect\"\n",
			proxiedExtraName, proxiedExtraPort, runner.ProxyListenPort) +
		// The hit through the route is the control: the extra's counter moves for a request the proxy forwards.
		proxiedExtraGet("hit", fmt.Sprintf("http://%s:%d/cgi-bin/hit", proxiedExtraName, proxiedExtraPort), fmt.Sprintf("%s:%d", proxiedExtraName, proxiedExtraPort)) +
		proxiedExtraStatus("hit") + "echo agent_done=1\n"
	seen := conformance.ExecKeyValues(t, ctx, r, sb.Ref, agentScript)
	if seen["tool_nc"] != "ok" {
		t.Fatal("the agent has no nc: an environment problem, not a verdict either way")
	}
	if seen["proxy"] != "REACHED" {
		t.Fatalf("the agent could not reach its proxy (%s): the positive control", seen["proxy"])
	}
	if !strings.Contains(seen["ok_status"], " 200 ") || seen["ok_body"] != "ok" {
		t.Errorf("GET http://%s:%d/ through the proxy answered %q, body %q; want a 200 and the page", proxiedExtraName, proxiedExtraPort, seen["ok_status"], seen["ok_body"])
	}
	for _, k := range []string{"extra_pod", "extra_service"} {
		if seen[k] != "BLOCKED" {
			t.Errorf("the agent reached the extra directly at %s (%s): only the run's proxy may", k, seen[k])
		}
	}
	if strings.Contains(seen["connect_status"], " 200") || seen["connect_status"] == "" {
		t.Errorf("CONNECT %s:%d answered %q; want a refusal", proxiedExtraName, proxiedExtraPort, seen["connect_status"])
	}
	if !strings.Contains(seen["hit_status"], " 200 ") {
		t.Fatalf("GET /cgi-bin/hit through the route answered %q: the control for the next check, an environment problem", seen["hit_status"])
	}
	keepWaitFor(t, 30*time.Second, "the extra counting the hit that came through the route", func() bool { return proxiedExtraHits(extraLog()) == 1 })

	// The run's rows: the allowed request is one of the route, the CONNECT one of the direct refusal.
	proxiedExtraWaitRow(ctx, t, cs, ns, spec.RunID, "allow", "brokered:extra", proxiedExtraName)
	proxiedExtraWaitRow(ctx, t, cs, ns, spec.RunID, "deny", "brokered:extra:direct", proxiedExtraName)

	// The extra's pod address and its Service's, asked of the proxy: refused, and the extra is never reached.
	other := conformance.ExecKeyValues(t, ctx, r, sb.Ref,
		proxiedExtraGet("pod", fmt.Sprintf("http://%s:%d/cgi-bin/hit", podIP, proxiedExtraPort), fmt.Sprintf("%s:%d", podIP, proxiedExtraPort))+proxiedExtraStatus("pod")+
			proxiedExtraGet("svc", fmt.Sprintf("http://%s:%d/cgi-bin/hit", svcAddr, proxiedExtraPort), fmt.Sprintf("%s:%d", svcAddr, proxiedExtraPort))+proxiedExtraStatus("svc")+
			"echo other_done=1\n")
	for _, k := range []string{"pod_status", "svc_status"} {
		if strings.Contains(other[k], " 200") || other[k] == "" {
			t.Errorf("the proxy answered %q to a request for the extra by address (%s); want a refusal", other[k], k)
		}
	}
	time.Sleep(5 * time.Second)
	if n := proxiedExtraHits(extraLog()); n != 1 {
		t.Errorf("the extra counted %d hits, want the one that came through the route: a request by address reached it", n)
	}

	// A live deny edit applies in place to a run with an extra.
	t.Run("LiveDenyEdit", func(t *testing.T) {
		n := narrower(t, r)
		base, err := runner.BuildProxyConfig(spec.RunID, spec.ProxyConfig, runner.ProxyListenPort)
		if err != nil {
			t.Fatalf("BuildProxyConfig: %v", err)
		}
		proxyPod, err := cs.CoreV1().Pods(ns).Get(ctx, "wardyn-proxy-"+spec.RunID.String(), metav1.GetOptions{})
		if err != nil {
			t.Fatalf("get the proxy pod: %v", err)
		}
		wantBase, err := proxy.LiveDenyBaseSHA256(base)
		if err != nil {
			t.Fatal(err)
		}
		st, err := n.ProxyNarrowState(ctx, sb.Ref)
		if err != nil {
			t.Fatalf("ProxyNarrowState: %v", err)
		}
		if st.ConfigSHA256 != sb.ProxyConfigSHA256 || st.BaseSHA256 != wantBase || len(st.LiveDenies) != 0 {
			t.Fatalf("probe = %+v; want the sandbox's config hash %s, base %s and no list", st, sb.ProxyConfigSHA256, wantBase)
		}
		if a := proxyAnswer(t, r, sb.Ref, narrowedHost); strings.Contains(a, deniedBy) {
			t.Fatalf("before the edit the proxy refused %s by policy, which the run's policy allows:\n%s", narrowedHost, a)
		}
		after, err := n.NarrowProxy(ctx, sb.Ref, runner.ProxyNarrowing{Denies: []string{narrowedHost}})
		if err != nil {
			t.Fatalf("NarrowProxy: %v", err)
		}
		narrowed, err := proxy.WithLiveDenies(base, []string{narrowedHost})
		if err != nil {
			t.Fatal(err)
		}
		if after.ConfigSHA256 != proxy.ConfigSHA256(narrowed) || !after.Changed {
			t.Errorf("NarrowProxy = %+v; want hash %s, changed", after, proxy.ConfigSHA256(narrowed))
		}
		if a := proxyAnswer(t, r, sb.Ref, narrowedHost); !strings.Contains(a, deniedBy) {
			t.Errorf("after the edit the proxy's answer for %s lacks %q:\n%s", narrowedHost, deniedBy, a)
		}
		again, err := cs.CoreV1().Pods(ns).Get(ctx, proxyPod.Name, metav1.GetOptions{})
		if err != nil || again.UID != proxyPod.UID || again.Status.PodIP != proxyPod.Status.PodIP {
			t.Errorf("the proxy pod after the edit: %v, err %v; want the pod %s at %s", again.UID, err, proxyPod.UID, proxyPod.Status.PodIP)
		}
		route := conformance.ExecKeyValues(t, ctx, r, sb.Ref,
			proxiedExtraGet("ok", fmt.Sprintf("http://%s:%d/", proxiedExtraName, proxiedExtraPort), fmt.Sprintf("%s:%d", proxiedExtraName, proxiedExtraPort))+proxiedExtraStatus("ok")+"echo route_done=1\n")
		if !strings.Contains(route["ok_status"], " 200 ") {
			t.Errorf("after the edit GET http://%s:%d/ answered %q; the extra's route must still serve", proxiedExtraName, proxiedExtraPort, route["ok_status"])
		}
	})

	// Teardown leaves nothing of the run.
	stopCtx, stop := context.WithTimeout(context.Background(), proxiedExtraWait)
	defer stop()
	if err := r.StopSandbox(stopCtx, sb.Ref); err != nil {
		t.Fatalf("StopSandbox: %v", err)
	}
	stopped = true
	var left []string
	keepWaitFor(t, proxiedExtraWait, "no object of the run left after StopSandbox", func() bool {
		left = runObjectsLeft(ctx, t, cs, ns, spec.RunID)
		sel := metav1.ListOptions{LabelSelector: "wardyn.run-id=" + spec.RunID.String()}
		if svcs, err := cs.CoreV1().Services(ns).List(ctx, sel); err != nil || len(svcs.Items) != 0 {
			left = append(left, "services (list err "+errString(err)+")")
		}
		if _, err := cs.CoreV1().Services(ns).Get(ctx, "wardyn-proxy-svc-"+spec.RunID.String()+"-x0", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
			left = append(left, "the extra's Service (get err "+errString(err)+")")
		}
		return len(left) == 0
	})
	if len(left) != 0 {
		t.Errorf("left after StopSandbox: %v", left)
	}

	// The held run is made after this one is gone, so the two never share the cluster.
	t.Run("HeldUntilReleased", func(t *testing.T) { testProxiedExtraHeld(t, r, cs, ns, caps, agentImage) })
}

// testProxiedExtraHeld proves a run created with GateAgent holds the extra's pod too, with no container started and no
// node chosen, and that the release lets it run.
func testProxiedExtraHeld(t *testing.T, r runner.Runner, cs kubernetes.Interface, ns string, caps runner.Capabilities, agentImage string) {
	t.Helper()
	if !caps.GatedStart {
		t.Skip("the runner does not hold an agent pod until a release")
	}
	gr, ok := r.(runner.GateReleaser)
	if !ok {
		t.Fatal("the runner declares GatedStart but does not implement runner.GateReleaser")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	spec, _ := proxiedExtraSpec(ctx, t, r, caps, agentImage, "exec sleep 3600", true)
	// The agent keeps the run's size less the extra's, and no less than the driver's floor (250m and 256 MiB).
	spec.Resources = runner.Resources{CPUMillis: 400, MemoryMiB: 384}
	spec.Containers[0].CPUMillis, spec.Containers[0].MemoryMiB = 100, 64
	sb, err := r.CreateSandbox(ctx, spec)
	if err != nil {
		t.Fatalf("CreateSandbox (GateAgent): %v", err)
	}
	t.Cleanup(func() {
		killCtx, kill := context.WithTimeout(context.Background(), time.Minute)
		defer kill()
		_ = r.KillSandbox(killCtx, sb.Ref)
	})
	if sb.GateUID == "" {
		t.Fatalf("CreateSandbox with GateAgent returned no GateUID, so the run is not reported held (sandbox %+v)", sb)
	}
	extraPod := "wardyn-extra-" + spec.RunID.String() + "-0"
	for deadline := time.Now().Add(gatedStartHoldFor); time.Now().Before(deadline); time.Sleep(500 * time.Millisecond) {
		pod, err := cs.CoreV1().Pods(ns).Get(ctx, extraPod, metav1.GetOptions{})
		if err != nil {
			t.Fatalf("read the held extra pod: %v", err)
		}
		held := pod.Annotations[gatedStartAnnotation]
		switch {
		case len(pod.Spec.SchedulingGates) != 1 || pod.Spec.SchedulingGates[0].Name != gatedStartGate:
			t.Fatalf("before the release the extra pod's scheduling gates are %v, want only %s", pod.Spec.SchedulingGates, gatedStartGate)
		case held == "" || strings.HasPrefix(held, "released-"):
			t.Fatalf("before the release the extra pod's %s is %q", gatedStartAnnotation, held)
		case pod.Spec.NodeName != "" || pod.Status.Phase != corev1.PodPending:
			t.Fatalf("before the release the extra pod is on node %q in phase %s", pod.Spec.NodeName, pod.Status.Phase)
		}
		for _, st := range pod.Status.ContainerStatuses {
			if st.State.Running != nil || st.State.Terminated != nil {
				t.Fatalf("before the release the extra's container %s has started: %+v", st.Name, st.State)
			}
		}
	}
	rel := runner.GateRelease{Ref: sb.Ref, PodUID: sb.GateUID, PolicyGeneration: gatedStartGen}
	if err := gr.ReleaseGate(ctx, rel); err != nil {
		t.Fatalf("ReleaseGate: %v", err)
	}
	if where, err := gr.AwaitGatedStart(ctx, rel, nil); err != nil || where == nil {
		t.Fatalf("AwaitGatedStart: where %+v, err %v", where, err)
	}
	keepWaitFor(t, time.Minute, "the released extra's container running", func() bool {
		pod, err := cs.CoreV1().Pods(ns).Get(ctx, extraPod, metav1.GetOptions{})
		if err != nil || len(pod.Spec.SchedulingGates) != 0 || pod.Annotations[gatedStartAnnotation] != fmt.Sprintf("released-%d", gatedStartGen) {
			return false
		}
		return len(pod.Status.ContainerStatuses) == 1 && pod.Status.ContainerStatuses[0].State.Running != nil
	})
}
