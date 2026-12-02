// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build docker

package conformance_test

// Run inputs through a registered Docker runner (the existing remote-runner fixture, a live daemon). The development
// negative and the custom-registry negative run on every conformance pass. The candidate positive needs the published
// proxy image of the candidate, so it runs only where WARDYN_TEST_RUN_INPUTS_PROXY_IMAGE names it (the candidate
// nightly): a development build has no canonical image to be exact about (cmd/wardyn-runnerd proxy_image.go).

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
	"github.com/cjohnstoniv/wardyn/test/conformance"
)

// inputsRunner is a registered Docker runner whose sidecar image is image, offering inputs only on exactly canonical.
func inputsRunner(t *testing.T, image, canonical string, fx *runInputsFixture) *boundRemoteRunner {
	t.Helper()
	ok := func(img string) bool { return canonical != "" && img == canonical }
	fx.advertise = ok(image)
	sub, err := docker.New(docker.Config{ProxyImage: image, ProxyCmd: []string{"sleep", "infinity"}, RunnerID: "conformance-runner",
		InternalNetwork: remoteConformanceNetwork(t), RunInputsProxyOK: ok})
	if err != nil {
		t.Fatal(err)
	}
	return remoteDockerRunnerInputs(t, sub, false, fx)
}

func inputsSpec() runner.SandboxSpec {
	return runner.SandboxSpec{RunID: uuid.New(), Image: "busybox:latest", ConfinementClass: "CC1",
		Labels: map[string]string{"wardyn.conformance": "true"}, ProxyConfig: conformance.LoadableProxyConfig(), InputBytes: 1 << 20}
}

func TestRunInputsDockerThroughRemote(t *testing.T) {
	if os.Getenv("WARDYN_TEST_DOCKER") != "1" {
		t.Skip("WARDYN_TEST_DOCKER=1 not set; skipping live run inputs conformance")
	}
	const canonical = "ghcr.io/cjohnstoniv/wardyn-proxy:0.11.0"
	for name, image := range map[string]string{
		"a development build":                      "busybox:latest",
		"a custom registry with the candidate tag": "registry.example/wardyn-proxy:0.11.0",
	} {
		t.Run("refused: "+name, func(t *testing.T) {
			fx := &runInputsFixture{runID: uuid.New()}
			r := inputsRunner(t, image, canonical, fx)
			facts, ok := r.RunnerFacts(r.id)
			if !ok || facts.StagesInputs {
				t.Fatalf("the runner's facts = %+v, %v; want it to advertise no staging", facts, ok)
			}
			_, err := r.CreateSandbox(context.Background(), inputsSpec())
			if err == nil || !strings.Contains(err.Error(), remote.StageInputsUnsupportedMsg) {
				t.Fatalf("create with inputs = %v, want the upgrade sentence", err)
			}
		})
	}

	t.Run("refused by the runner's own driver whatever the caps say", func(t *testing.T) {
		d, err := docker.New(docker.Config{ProxyImage: "registry.example/wardyn-proxy:0.11.0", ProxyCmd: []string{"sleep", "infinity"},
			RunnerID: "conformance-runner", InternalNetwork: remoteConformanceNetwork(t),
			RunInputsProxyOK: func(img string) bool { return img == canonical }})
		if err != nil {
			t.Fatal(err)
		}
		spec := inputsSpec()
		spec.ProxyConfig.RunInputs = true
		if _, err := d.CreateSandbox(context.Background(), spec); err == nil || !strings.Contains(err.Error(), "proxy image cannot serve run inputs") {
			t.Fatalf("create = %v, want the proxy image refusal", err)
		}
	})

	t.Run("the candidate's published image stages", func(t *testing.T) {
		image := os.Getenv("WARDYN_TEST_RUN_INPUTS_PROXY_IMAGE")
		if image == "" {
			t.Skip("WARDYN_TEST_RUN_INPUTS_PROXY_IMAGE unset: the positive case needs the candidate's published proxy image")
		}
		fx := &runInputsFixture{runID: uuid.New()}
		r := inputsRunner(t, image, image, fx)
		if facts, ok := r.RunnerFacts(r.id); !ok || !facts.StagesInputs {
			t.Fatalf("the runner's facts = %+v, %v; want it to advertise staging", facts, ok)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
		defer cancel()
		spec := inputsSpec()
		spec.ProxyConfig.RunInputs = true
		sb, err := r.CreateSandbox(ctx, spec)
		if err != nil {
			t.Fatalf("create: %v", err)
		}
		t.Cleanup(func() { _ = r.KillSandbox(context.Background(), sb.Ref) })
		fx.runID = spec.RunID
		// The memory volume is there before anything is staged.
		id, err := r.Exec(ctx, sb.Ref, []string{"sh", "-c", "grep -q ' /run/wardyn-inputs tmpfs ' /proc/mounts"})
		if err != nil {
			t.Fatalf("exec: %v", err)
		}
		_ = id
		if code, err := r.Wait(ctx, sb.Ref); err != nil || code != 0 {
			t.Fatalf("the inputs volume check = %d, %v; want a tmpfs at /run/wardyn-inputs", code, err)
		}
		// The generation-bound call reaches the runner and runs the staging script in the sandbox: busybox has no curl,
		// so it ends at the script's own tools step, an exit code and not an error.
		code, err := r.StageInputs(ctx, sb.Ref, spec.RunID, 1)
		if err != nil || code < 10 || code > 15 {
			t.Fatalf("stage_inputs = %d, %v; want one of the staging script's exit codes", code, err)
		}
	})
}
