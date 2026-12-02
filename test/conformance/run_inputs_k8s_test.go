// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package conformance_test

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// testRunInputsVolume is the Kubernetes leg of run inputs: a run with inputs gets a memory-backed volume at
// /run/wardyn-inputs that a staging exec session can reach before the agent exists, and the task's first exec on the
// one-shot Exec path then still succeeds. The staging script itself needs curl, which the conformance agent image
// lacks, so this proves the volume and the exec order and leaves the byte round trip to the run inputs e2e.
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
