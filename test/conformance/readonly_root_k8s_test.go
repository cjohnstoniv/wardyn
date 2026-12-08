// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package conformance_test

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/k8s"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/test/conformance"
)

// readOnlyRootScript is what verifies a listed image's mounts on a real node: the agent's own writes to its home, to
// /tmp and to /var/tmp succeed, and a write to the image's root fails (exit 94 if it succeeds, which would mean the
// flag did not take).
const readOnlyRootScript = `echo x > /home/agent/.ro-probe || exit 91
echo x > /tmp/.ro-probe || exit 92
echo x > /var/tmp/.ro-probe || exit 93
if echo x > /usr/.ro-probe 2>/dev/null; then exit 94; fi
exit 0`

// TestConformanceK8sReadOnlyRoot verifies the read-only root mechanism: the writable mounts, the exec container and the
// flag, on a real node. The conformance agent image runs read-only with exactly the writable mounts of the release's
// agent recipe, in the exec container the agent uses, on a PSS-restricted namespace. The seed is not used here: the
// conformance image is not an agent image.
func TestConformanceK8sReadOnlyRoot(t *testing.T) {
	image := os.Getenv("WARDYN_TEST_K8S_AGENT_IMAGE")
	if os.Getenv("WARDYN_TEST_K8S") != "1" || image == "" {
		t.Skip("WARDYN_TEST_K8S=1 and WARDYN_TEST_K8S_AGENT_IMAGE not both set")
	}
	cs, ns := conformanceClientset(t)
	writable, _, ok := k8s.ReadOnlyRootRecipe("agent-base")
	if !ok {
		t.Fatal("no read-only recipe for agent-base")
	}
	sub, err := k8s.New(k8sSuiteConfig(k8s.Config{Namespaces: []string{ns}, ProxyImage: os.Getenv("WARDYN_PROXY_IMAGE"), ReadOnlyRoot: true,
		// The kind-loaded tag has no digest, so it qualifies only through the driver's test seam, with the writable paths
		// of the release's agent recipe.
		ReadOnlyRootTestImages: map[string][]string{image: writable}}))
	if err != nil {
		t.Fatalf("k8s.New: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 6*time.Minute)
	defer cancel()
	spec := runner.SandboxSpec{RunID: uuid.New(), Image: image, ConfinementClass: types.CC1, Resources: runner.Resources{DiskMiB: 256},
		Labels: map[string]string{"wardyn.conformance": "true"}, ProxyConfig: conformance.LoadableProxyConfig()}
	sb, err := sub.CreateSandbox(ctx, spec)
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	defer func() { _ = sub.StopSandbox(context.Background(), sb.Ref) }()
	if _, err := sub.Exec(ctx, sb.Ref, []string{"sh", "-c", readOnlyRootScript}); err != nil {
		t.Fatalf("Exec: %v", err)
	}
	code, err := sub.Wait(ctx, sb.Ref)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if code != 0 {
		t.Fatalf("read-only probe exited %d (91=/home/agent, 92=/tmp, 93=/var/tmp not writable; 94=the root filesystem was writable)", code)
	}
	pod, err := cs.CoreV1().Pods(ns).Get(ctx, sb.Ref, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, sc := range []*bool{pod.Spec.Containers[0].SecurityContext.ReadOnlyRootFilesystem, pod.Spec.EphemeralContainers[0].SecurityContext.ReadOnlyRootFilesystem} {
		if sc == nil || !*sc {
			t.Fatalf("a container of %s is not read-only: main %v, exec %v", sb.Ref, pod.Spec.Containers[0].SecurityContext.ReadOnlyRootFilesystem, pod.Spec.EphemeralContainers[0].SecurityContext.ReadOnlyRootFilesystem)
		}
	}
}
