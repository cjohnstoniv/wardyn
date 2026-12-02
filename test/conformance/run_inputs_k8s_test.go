// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package conformance_test

import (
	"context"
	"io"
	"net"
	"net/url"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/test/conformance"
)

// testRunInputsVolume is the Kubernetes leg of run inputs: a run with inputs gets a memory-backed volume at
// /run/wardyn-inputs that a staging exec session can reach before the agent exists, and the task's first exec on the
// one-shot Exec path then still succeeds. The staging script needs curl, which the conformance agent image lacks, so
// this case proves the volume and the exec order; testRunInputsStaged proves the transfer.
func testRunInputsVolume(t *testing.T, r runner.Runner, agentImage string) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	caps, err := r.Capabilities(ctx)
	if err != nil || len(caps.ConfinementClasses) == 0 {
		t.Skipf("no usable classes: %v", err)
	}
	spec := runner.SandboxSpec{
		RunID: uuid.New(), Image: agentImage, ConfinementClass: caps.ConfinementClasses[0],
		Labels:      map[string]string{"wardyn.conformance": "true"},
		ProxyConfig: runner.ProxyConfig{ControlPlaneURL: "http://127.0.0.1:9", RunToken: "conformance", RunInputs: true},
		Resources:   runner.Resources{CPUMillis: 250, MemoryMiB: 256},
		InputBytes:  1 << 20,
	}
	sb, err := r.CreateSandbox(ctx, spec)
	if err != nil {
		t.Fatalf("CreateSandbox with inputs: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, stop := context.WithTimeout(context.Background(), time.Minute)
		defer stop()
		_ = r.StopSandbox(stopCtx, sb.Ref)
	})
	sess, err := r.ExecStream(ctx, sb.Ref, runner.ExecSpec{
		Argv:     []string{"sh", "-c", "grep -q ' /run/wardyn-inputs tmpfs ' /proc/mounts"},
		AgentDir: runner.InputsMount + "/" + spec.RunID.String(),
	})
	if err != nil {
		t.Fatalf("staging session: %v", err)
	}
	defer func() { _ = sess.Close() }()
	if sess.Stdin != nil {
		_ = sess.Stdin.Close()
	}
	go func() { _, _ = io.Copy(io.Discard, sess.Stdout) }()
	go func() { _, _ = io.Copy(io.Discard, sess.Stderr) }()
	if code, err := sess.Wait(); err != nil || code != 0 {
		t.Fatalf("the inputs volume check = %d, %v; want a memory volume at %s", code, err, runner.InputsMount)
	}
	// The task's exec is still the sandbox's first and only Exec.
	if code, out := keepExec(ctx, t, r, sb.Ref, "true"); code != 0 {
		t.Fatalf("the exec after staging = %d %q, want 0", code, out)
	}
}

// testRunInputsStaged is the Kubernetes leg of the candidate's run inputs: the real proxy sidecar fetches a 1 MiB input
// from a control-plane fixture, the staging script writes it, and the task's own exec then sees the digest, the 0700
// folder, the 0400 file and the memory volume. It needs an image with curl and the recorder
// (deploy/kind/Dockerfile.conformance-inputs-agent), named by WARDYN_TEST_K8S_INPUTS_IMAGE; ci.yml's conformance-k8s
// job sets it, and scripts/test-report.sh's conformance-k8s floor fails the suite when the case does not run and pass.
func testRunInputsStaged(t *testing.T, r runner.Runner, inputsImage string) {
	if inputsImage == "" {
		t.Skip("WARDYN_TEST_K8S_INPUTS_IMAGE unset: the staged case needs an image with curl")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	caps, err := r.Capabilities(ctx)
	if err != nil || len(caps.ConfinementClasses) == 0 {
		t.Skipf("no usable classes: %v", err)
	}
	spec := runner.SandboxSpec{
		RunID: uuid.New(), Image: inputsImage, ConfinementClass: caps.ConfinementClasses[0],
		Labels:      map[string]string{"wardyn.conformance": "true"},
		ProxyConfig: conformance.LoadableProxyConfig(),
		Resources:   runner.Resources{CPUMillis: 250, MemoryMiB: 256},
		InputBytes:  conformance.RunInputSize,
	}
	// A proxy takes plain http:// only to loopback, so the fixture serves TLS, with a certificate for the host address the
	// pods reach and the CA pinned in the proxy's config.
	cp := conformance.NewRunInputsControlPlane(t, spec.RunID, inputsHostForPods(t))
	spec.ProxyConfig.ControlPlaneURL, spec.ProxyConfig.ControlPlaneCAPEM = cp.URL(), cp.CAPEM
	spec.ProxyConfig.RunToken, spec.ProxyConfig.RunInputs = cp.Token, true
	sb, err := r.CreateSandbox(ctx, spec)
	if err != nil {
		t.Fatalf("CreateSandbox with inputs: %v", err)
	}
	t.Cleanup(func() {
		stopCtx, stop := context.WithTimeout(context.Background(), time.Minute)
		defer stop()
		_ = r.StopSandbox(stopCtx, sb.Ref)
	})
	// The production staging: the script, in its own exec session before the task's first exec.
	code, err := runner.StageViaExecStream(ctx, r, sb.Ref, spec.RunID, 1)
	if err != nil || code != 0 {
		t.Fatalf("staging = %d, %v; want 0", code, err)
	}
	if manifests, bodies := cp.Served(); manifests != 1 || bodies != 1 {
		t.Errorf("the control plane served %d manifests and %d bodies, want one of each", manifests, bodies)
	}
	// The task's own exec: its container mounts what the main container does, so it reads what staging wrote.
	if _, err := r.Exec(ctx, sb.Ref, []string{"sh", "-c", conformance.RunInputsVerifyScript(cp)}); err != nil {
		t.Fatalf("exec: %v", err)
	}
	if code, err := r.Wait(ctx, sb.Ref); err != nil || code != 0 {
		t.Fatalf("the staged files seen from the task: exit %d, %v; want 0 (21 dir mode, 22 file mode, 23 size, 24 digest, 25 tmpfs, 26 manifest mode, 27 listing)", code, err)
	}
}

// inputsHostForPods is this host's address as the cluster's pods reach it: WARDYN_TEST_RUN_INPUTS_HOST when set, else
// the local address this host uses to reach the API server (ci.yml points KUBECONFIG at the kind node's address on the
// docker network, which is the host's own network with the node).
func inputsHostForPods(t *testing.T) string {
	t.Helper()
	if h := os.Getenv("WARDYN_TEST_RUN_INPUTS_HOST"); h != "" {
		return h
	}
	cfg, err := rest.InClusterConfig()
	if err != nil {
		if cfg, err = clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
			clientcmd.NewDefaultClientConfigLoadingRules(), &clientcmd.ConfigOverrides{}).ClientConfig(); err != nil {
			t.Fatalf("kubeconfig: %v", err)
		}
	}
	u, err := url.Parse(cfg.Host)
	if err != nil || u.Host == "" {
		t.Fatalf("the API server address %q is not a URL", cfg.Host)
	}
	conn, err := net.Dial("udp", u.Host)
	if err != nil {
		t.Fatalf("route to the API server %s: %v", u.Host, err)
	}
	defer func() { _ = conn.Close() }()
	return conn.LocalAddr().(*net.UDPAddr).IP.String()
}
