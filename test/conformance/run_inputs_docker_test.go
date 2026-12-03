// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package conformance_test

// Run inputs through a registered Docker runner (the existing remote-runner fixture, a live daemon). The development
// negative and the custom-registry negative judge the image with the production predicate (runner.RunInputsProxyImage,
// which wardyn-runnerd calls) and run on every conformance pass. The candidate positive runs the candidate's real proxy
// image, uploads a 1 MiB input through a control-plane fixture and stages it, then checks the files from the task. It
// runs where WARDYN_TEST_RUN_INPUTS_PROXY_IMAGE names the candidate's image, which ci.yml's conformance job sets, and
// scripts/test-report.sh's conformance-docker floor fails the suite when it does not run and pass.

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/docker"
	"github.com/cjohnstoniv/wardyn/internal/runner/remote"
	"github.com/cjohnstoniv/wardyn/internal/version"
	"github.com/cjohnstoniv/wardyn/test/conformance"
)

// developmentVersion is a development build's version as version.String shapes it: the release plus +<commit>.
var developmentVersion = version.Version + "+0123456789abc"

// inputsRunner is a registered Docker runner whose sidecar image is image, offering inputs only where ok, wardyn-runnerd's
// own predicate, accepts it. proxyCmd overrides the sidecar's command; none runs the image's own.
func inputsRunner(t *testing.T, image string, ok func(string) bool, proxyCmd []string, fx *runInputsFixture) *boundRemoteRunner {
	t.Helper()
	fx.advertise = ok(image)
	// No RunnerID: a driver in runner mode refuses to start a proxy until it is given wardyn-runnerd's decision sink
	// (runner_sink.go), and this test has no runnerd. The other remote conformance cases build theirs the same way,
	// and the proxy-image predicate below is what makes this driver check the run's inputs image.
	sub, err := docker.New(docker.Config{ProxyImage: image, ProxyCmd: proxyCmd,
		InternalNetwork: remoteConformanceNetwork(t), RunInputsProxyOK: ok})
	if err != nil {
		t.Fatal(err)
	}
	return remoteDockerRunnerInputs(t, sub, false, fx)
}

func inputsSpec(image string) runner.SandboxSpec {
	return runner.SandboxSpec{RunID: uuid.New(), Image: image, ConfinementClass: "CC1",
		Labels: map[string]string{"wardyn.conformance": "true"}, ProxyConfig: conformance.LoadableProxyConfig(), InputBytes: conformance.RunInputSize}
}

func TestRunInputsDockerThroughRemote(t *testing.T) {
	if os.Getenv("WARDYN_TEST_DOCKER") != "1" {
		t.Skip("WARDYN_TEST_DOCKER=1 not set; skipping live run inputs conformance")
	}
	sleep := []string{"sleep", "infinity"}
	release := runner.ReleaseProxyImage(version.Version)
	if release == "" {
		t.Fatalf("version.Version %q is not a release version, so this tree has no candidate proxy image", version.Version)
	}
	type refusal struct {
		version string
		image   string
	}
	for name, c := range map[string]refusal{
		// A development build has no published image, so even the release's own name is refused.
		"a development build":                      {developmentVersion, release},
		"a custom registry with the candidate tag": {version.Version, "registry.example/wardyn-proxy:" + version.Version},
	} {
		t.Run("refused: "+name, func(t *testing.T) {
			fx := &runInputsFixture{runID: uuid.New()}
			r := inputsRunner(t, c.image, func(img string) bool { return runner.RunInputsProxyImage(c.version, img) }, sleep, fx)
			facts, ok := r.RunnerFacts(r.id)
			if !ok || facts.StagesInputs {
				t.Fatalf("the runner's facts = %+v, %v; want it to advertise no staging", facts, ok)
			}
			_, err := r.CreateSandbox(context.Background(), inputsSpec("busybox:latest"))
			if err == nil || !strings.Contains(err.Error(), remote.StageInputsUnsupportedMsg) {
				t.Fatalf("create with inputs = %v, want the upgrade sentence", err)
			}
		})
	}

	t.Run("refused by the runner's own driver whatever the caps say", func(t *testing.T) {
		d, err := docker.New(docker.Config{ProxyImage: "registry.example/wardyn-proxy:" + version.Version, ProxyCmd: sleep,
			RunnerID: "conformance-runner", InternalNetwork: remoteConformanceNetwork(t),
			RunInputsProxyOK: func(img string) bool { return runner.RunInputsProxyImage(version.Version, img) }})
		if err != nil {
			t.Fatal(err)
		}
		spec := inputsSpec("busybox:latest")
		spec.ProxyConfig.RunInputs = true
		if _, err := d.CreateSandbox(context.Background(), spec); err == nil || !strings.Contains(err.Error(), "proxy image cannot serve run inputs") {
			t.Fatalf("create = %v, want the proxy image refusal", err)
		}
	})

	t.Run("the candidate proxy stages the inputs", func(t *testing.T) {
		image := os.Getenv("WARDYN_TEST_RUN_INPUTS_PROXY_IMAGE")
		if image == "" {
			t.Skip("WARDYN_TEST_RUN_INPUTS_PROXY_IMAGE unset: the positive case needs the candidate's proxy image")
		}
		if image != release {
			t.Fatalf("WARDYN_TEST_RUN_INPUTS_PROXY_IMAGE = %q, want the candidate's own %q", image, release)
		}
		agent := os.Getenv("WARDYN_TEST_INPUTS_AGENT_IMAGE")
		if agent == "" {
			agent = "wardyn/conformance-inputs-agent:local"
		}
		fx := &runInputsFixture{runID: uuid.New()}
		// No command override: the sidecar runs the image's own proxy, which fetches from the control-plane fixture.
		r := inputsRunner(t, image, func(img string) bool { return runner.RunInputsProxyImage(version.Version, img) }, nil, fx)
		if facts, ok := r.RunnerFacts(r.id); !ok || !facts.StagesInputs {
			t.Fatalf("the runner's facts = %+v, %v; want it to advertise staging", facts, ok)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		spec := inputsSpec(agent)
		// The sidecar maps host.docker.internal to the Docker host's gateway (driver_proxy_revive.go), and a proxy takes
		// plain http:// only to loopback, so the fixture serves TLS for that name and the proxy pins its CA.
		cp := conformance.NewRunInputsControlPlane(t, spec.RunID, "host.docker.internal")
		spec.ProxyConfig.ControlPlaneURL, spec.ProxyConfig.ControlPlaneCAPEM = cp.URL(), cp.CAPEM
		spec.ProxyConfig.RunToken, spec.ProxyConfig.RunInputs = cp.Token, true
		sb, err := r.CreateSandbox(ctx, spec)
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		t.Cleanup(func() { _ = r.KillSandbox(context.Background(), sb.Ref) })
		fx.runID = spec.RunID
		code, err := r.StageInputs(ctx, sb.Ref, spec.RunID, 1)
		if err != nil || code != 0 {
			t.Fatalf("stage_inputs = %d, %v; want 0", code, err)
		}
		if manifests, bodies := cp.Served(); manifests != 1 || bodies != 1 {
			t.Errorf("the control plane served %d manifests and %d bodies, want one of each", manifests, bodies)
		}
		// The task's own exec sees the staged files: the memory volume, the modes, the size and the digest.
		if _, err := r.Exec(ctx, sb.Ref, []string{"sh", "-c", conformance.RunInputsVerifyScript(cp)}); err != nil {
			t.Fatalf("exec: %v", err)
		}
		if code, err := r.Wait(ctx, sb.Ref); err != nil || code != 0 {
			t.Fatalf("the staged files seen from the task: exit %d, %v; want 0 (21 dir mode, 22 file mode, 23 size, 24 digest, 25 tmpfs, 26 manifest mode, 27 listing)", code, err)
		}
	})
}
