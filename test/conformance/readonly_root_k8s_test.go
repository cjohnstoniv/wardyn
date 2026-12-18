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
	corev1 "k8s.io/api/core/v1"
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
`

// readOnlyRootImageScript is added when the run is of a release image (WARDYN_TEST_K8S_READONLY_NAME): the home arrived
// as a copy of the image's own (its .bashrc is there, exit 95), each cache directory the image names is writable (exit
// 96), and cargo, when the image has a CARGO_HOME, runs (exit 97). It prints the seeded home's size, which the job log
// keeps.
const readOnlyRootImageScript = `test -f /home/agent/.bashrc || exit 95
for d in "${HOME:-/home/agent}/.cache" "$GOCACHE" "$npm_config_cache" "$CARGO_HOME"; do
  [ -n "$d" ] || continue
  mkdir -p "$d" && echo x > "$d/.ro-probe" || exit 96
done
[ -z "$CARGO_HOME" ] || cargo --version || exit 97
du -sk /home/agent
`

// TestConformanceK8sReadOnlyRoot verifies the read-only root mechanism: the writable mounts, the exec container and the
// flag, on a real node. The conformance agent image runs read-only with exactly the writable mounts of the release's
// agent recipe, in the exec container the agent uses, on a PSS-restricted namespace. With WARDYN_TEST_K8S_READONLY_NAME
// set to a release image's name, the image under test is that release image, run with the recipe of that name, its home
// seeded from the image, and the extra checks of readOnlyRootImageScript; the release workflow runs each published
// agent image this way before it stamps the image's digest. Unset, the conformance image runs with the agent-base
// recipe and no seed: it is not an agent image.
func TestConformanceK8sReadOnlyRoot(t *testing.T) {
	image := os.Getenv("WARDYN_TEST_K8S_AGENT_IMAGE")
	if os.Getenv("WARDYN_TEST_K8S") != "1" || image == "" {
		t.Skip("WARDYN_TEST_K8S=1 and WARDYN_TEST_K8S_AGENT_IMAGE not both set")
	}
	cs, ns := conformanceClientset(t)
	name := os.Getenv("WARDYN_TEST_K8S_READONLY_NAME")
	recipe := name
	if recipe == "" {
		recipe = "agent-base"
	}
	writable, seed, ok := k8s.ReadOnlyRootRecipe(recipe)
	if !ok {
		t.Fatalf("no read-only recipe for %s", recipe)
	}
	cfg := k8s.Config{Namespaces: []string{ns}, ProxyImage: os.Getenv("WARDYN_PROXY_IMAGE"), ReadOnlyRoot: true,
		// The image under test has no stamped digest in this binary, so it qualifies only through the driver's test seam,
		// keyed by the reference as run, with the writable paths of its recipe.
		ReadOnlyRootTestImages: map[string][]string{image: writable}}
	script := readOnlyRootScript
	if name != "" {
		cfg.ReadOnlyRootTestSeed = map[string]string{image: seed}
		script += readOnlyRootImageScript
	}
	sub, err := k8s.New(k8sSuiteConfig(cfg))
	if err != nil {
		t.Fatalf("k8s.New: %v", err)
	}
	// Ten minutes, not six: a release image is pulled from a registry, and the proxy image beside it.
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	defer cancel()
	spec := runner.SandboxSpec{RunID: uuid.New(), Image: image, ConfinementClass: types.CC1, Resources: runner.Resources{DiskMiB: 256},
		Labels: map[string]string{"wardyn.conformance": "true"}, ProxyConfig: conformance.LoadableProxyConfig()}
	sb, err := sub.CreateSandbox(ctx, spec)
	if err != nil {
		t.Fatalf("CreateSandbox: %v", err)
	}
	defer func() { _ = sub.StopSandbox(context.Background(), sb.Ref) }()
	if _, err := sub.Exec(ctx, sb.Ref, []string{"sh", "-c", script + "exit 0"}); err != nil {
		t.Fatalf("Exec: %v", err)
	}
	code, err := sub.Wait(ctx, sb.Ref)
	if err != nil {
		t.Fatalf("Wait: %v", err)
	}
	if code != 0 {
		t.Fatalf("read-only probe exited %d (91=/home/agent, 92=/tmp, 93=/var/tmp not writable; 94=the root filesystem was writable; 95=the home was not seeded from the image; 96=a cache directory was not writable; 97=cargo did not run)", code)
	}
	pod, err := cs.CoreV1().Pods(ns).Get(ctx, sb.Ref, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if name != "" && len(pod.Spec.EphemeralContainers) > 0 {
		// The probe's own output, for the job log (the seeded home's size). Best effort: a recorded pod may carry no
		// container log of its own.
		if b, err := cs.CoreV1().Pods(ns).GetLogs(sb.Ref, &corev1.PodLogOptions{Container: pod.Spec.EphemeralContainers[0].Name}).DoRaw(ctx); err == nil {
			t.Logf("seeded home size (du -sk /home/agent) of %s, from the probe's output: %q", name, string(b))
		}
	}
	for _, sc := range []*bool{pod.Spec.Containers[0].SecurityContext.ReadOnlyRootFilesystem, pod.Spec.EphemeralContainers[0].SecurityContext.ReadOnlyRootFilesystem} {
		if sc == nil || !*sc {
			t.Fatalf("a container of %s is not read-only: main %v, exec %v", sb.Ref, pod.Spec.Containers[0].SecurityContext.ReadOnlyRootFilesystem, pod.Spec.EphemeralContainers[0].SecurityContext.ReadOnlyRootFilesystem)
		}
	}
}
