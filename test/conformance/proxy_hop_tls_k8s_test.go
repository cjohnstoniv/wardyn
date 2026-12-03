// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package conformance_test

// proxy_hop_tls_k8s_test.go is TestProxyHopTLSDocker's k8s counterpart (#692):
// the REAL wardyn-proxy image, built into the k8s substrate, dials a stand-in
// control plane (test/conformance/hopfake) running as an in-cluster pod behind
// a same-named Service. A proxy pinned to the right CA resolves its credential
// grant over TLS; the same sealed config pinned to a different CA never reaches
// the control plane. The wrong-CA half is only meaningful beside the right-CA
// half in the same test, which proves the fake is reachable and the proxy does
// resolve at startup.

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/hoptls"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/k8s"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

func TestProxyHopTLSK8s(t *testing.T) {
	if os.Getenv("WARDYN_TEST_K8S") != "1" {
		t.Skip("WARDYN_TEST_K8S=1 not set; skipping the k8s control-plane TLS hop case")
	}
	proxyImage := os.Getenv("WARDYN_PROXY_IMAGE")
	if proxyImage == "" {
		t.Fatal("WARDYN_PROXY_IMAGE must name the REAL wardyn-proxy build (see conformance_k8s_test.go's doc comment)")
	}
	agentImage := os.Getenv("WARDYN_TEST_K8S_AGENT_IMAGE")
	if agentImage == "" {
		t.Fatal("WARDYN_TEST_K8S_AGENT_IMAGE must name an image built from deploy/kind/Dockerfile.conformance-agent")
	}
	ns := os.Getenv("WARDYN_K8S_NAMESPACE")
	if ns == "" {
		ns = "default"
	}
	restCfg, cs := k8sTestClient(t)
	sub, err := k8s.New(k8sSuiteConfig(k8s.Config{Namespaces: []string{ns}, ProxyImage: proxyImage}))
	if err != nil {
		t.Fatalf("k8s.New: %v (this cluster's CNI must enforce NetworkPolicy — see ci.yml's Calico step)", err)
	}

	newCA := func() *hoptls.CA {
		blob, err := hoptls.NewCA(time.Now())
		if err != nil {
			t.Fatal(err)
		}
		ca, err := hoptls.ParseCA(blob)
		if err != nil {
			t.Fatal(err)
		}
		return ca
	}
	ca, other := newCA(), newCA()
	host := "wardyn-hopfake-" + uuid.NewString()[:8]
	grant, token := uuid.New(), "hop-tls-run-token-k8s"
	startHopFakeK8s(t, restCfg, cs, ns, agentImage, ca, host, grant, token)

	spec := func(caPEM string) runner.SandboxSpec {
		return runner.SandboxSpec{
			RunID:            uuid.New(),
			Image:            agentImage,
			ConfinementClass: types.CC1, // CC1 on purpose: the class check's control (an explicit CC1 request where a stronger class is advertised).
			Labels:           map[string]string{"wardyn.conformance": "true"},
			Resources:        runner.Resources{CPUMillis: 250, MemoryMiB: 128},
			ProxyConfig: runner.ProxyConfig{
				RunToken:          token,
				ControlPlaneURL:   "https://" + host + ":8443",
				ControlPlaneCAPEM: caPEM,
				Policy:            types.RunPolicySpec{AllowedDomains: []string{"api.example.com"}, MinConfinementClass: types.CC1},
				Injection:         []runner.InjectionGrant{{GrantID: grant, Rule: egress.InjectionRule{Host: "api.example.com", Header: "X-Api-Key"}}},
			},
		}
	}
	resolves := func() int { return strings.Count(hopfakePodLogs(cs, ns, host), "hopfake: resolve grant=") }

	t.Run("pinned CA resolves over TLS", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
		defer cancel()
		pinned := spec(string(ca.CertPEM))
		sb, err := sub.CreateSandbox(ctx, pinned)
		if err != nil {
			t.Fatalf("CreateSandbox: %v", err)
		}
		checkClass(t, cs, ns, suiteRuntimes(), pinned, sb)
		t.Cleanup(func() { _ = sub.KillSandbox(context.Background(), sb.Ref) })
		want := "hopfake: resolve grant=" + grant.String() + " tls=true"
		logs := waitForHopfakeLog(t, cs, ns, host, want, 90*time.Second)
		t.Logf("control plane saw:\n%s", logs)
	})

	t.Run("wrong CA never reaches the control plane", func(t *testing.T) {
		before := resolves()
		if before == 0 {
			t.Fatal("no resolve recorded by the pinned-CA subtest: the fake or the proxy's startup resolve is not working, so this subtest would pass vacuously")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
		defer cancel()
		wrong := spec(string(other.CertPEM))
		sb, err := sub.CreateSandbox(ctx, wrong)
		if err == nil {
			t.Cleanup(func() { _ = sub.KillSandbox(context.Background(), sb.Ref) })
			checkClass(t, cs, ns, suiteRuntimes(), wrong, sb)
		}
		// The proxy's startup resolve is the one TLS call, and the MAIN container must die there, not
		// the stage-proxy-config init container, an image pull or a scheduling stall. The pod has no
		// readiness probe, so a create can return before the resolve has failed: both outcomes are
		// accepted, and either way the cause is read from the container's termination message (the
		// log tail, FallbackToLogsOnError).
		var cause string
		if err != nil {
			cause = err.Error()
			if !strings.Contains(cause, "proxy container wardyn-proxy exited before the proxy was ready") {
				t.Fatalf("CreateSandbox failed, but not because the wardyn-proxy container exited at startup; a different failure would pass this subtest vacuously: %v", err)
			}
		} else {
			cause = waitProxyExitMessage(t, cs, ns, "wardyn-proxy-"+wrong.RunID.String(), 90*time.Second)
		}
		if !strings.Contains(cause, "x509") && !strings.Contains(cause, "certificate") {
			t.Fatalf("the proxy exited at startup, but its output does not name the certificate refusal: %s", cause)
		}
		time.Sleep(10 * time.Second) // past the proxy's startup resolve and its first restart
		if after := resolves(); after != before {
			t.Fatalf("a resolve reached the control plane through a proxy pinned to the wrong CA (%d -> %d)", before, after)
		}
	})
}

// waitProxyExitMessage waits for the proxy pod's wardyn-proxy container to terminate and returns its
// termination message. A clean exit, or one that never comes, fails the subtest.
func waitProxyExitMessage(t *testing.T, cs *kubernetes.Clientset, ns, pod string, within time.Duration) string {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		p, err := cs.CoreV1().Pods(ns).Get(context.Background(), pod, metav1.GetOptions{})
		if err == nil {
			for _, st := range p.Status.ContainerStatuses {
				if tm := st.State.Terminated; st.Name == "wardyn-proxy" && tm != nil {
					if tm.ExitCode == 0 {
						t.Fatalf("the wardyn-proxy container exited 0 with a wrong control-plane CA: %s", tm.Message)
					}
					return tm.Message
				}
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("the wardyn-proxy container of %s never exited (Get err %v): a proxy pinned to the wrong CA must die at its startup resolve", pod, err)
		}
		time.Sleep(time.Second)
	}
}
