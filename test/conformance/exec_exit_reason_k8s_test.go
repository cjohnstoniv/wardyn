// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package conformance_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// testKilledExecSaysWhy proves a task exec that is killed or fails reads with a reason on a real cluster, where
// the fake-pod tests in internal/runner/k8s can only show what the driver does with a status it was handed. The
// exec runs in an ephemeral container with no limit of its own, so a memory kill comes from its pod's limit, and
// whether the node's runtime then names the container OOMKilled or reports a bare exit 137 is exactly what a
// fake cannot say. The case reads the container's own recorded reason from the pod and holds the run's wording
// to it: "OOM killed" only beside OOMKilled, else "exit code 137 (killed by signal 9)". It logs which one the
// cluster gave. A task that exits 3 reads "exit code 3".
func testKilledExecSaysWhy(t *testing.T, r runner.Runner, agentImage string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Minute)
	defer cancel()
	cs, ns := conformanceClientset(t)

	caps, err := r.Capabilities(ctx)
	if err != nil {
		t.Fatalf("Capabilities: %v", err)
	}
	if len(caps.ConfinementClasses) == 0 {
		t.Skip("no ConfinementClasses declared; cannot create a sandbox")
	}
	// run creates a sandbox with a small memory limit, runs argv as its task and returns what the driver says
	// of the end, and the reason the container's own status recorded.
	run := func(what string, argv []string) (code int, st runner.Status, podReason string) {
		t.Helper()
		spec := runner.SandboxSpec{
			RunID:            uuid.New(),
			Image:            agentImage,
			ConfinementClass: caps.ConfinementClasses[len(caps.ConfinementClasses)-1],
			Labels:           map[string]string{"wardyn.conformance": "true"},
			ProxyConfig:      runner.ProxyConfig{ControlPlaneURL: "http://127.0.0.1:9", RunToken: "conformance"},
			Resources:        runner.Resources{CPUMillis: 500, MemoryMiB: 128},
		}
		sb, err := r.CreateSandbox(ctx, spec)
		if err != nil {
			t.Fatalf("CreateSandbox (%s): %v", what, err)
		}
		t.Cleanup(func() {
			stopCtx, stop := context.WithTimeout(context.Background(), time.Minute)
			defer stop()
			_ = r.StopSandbox(stopCtx, sb.Ref)
		})
		execID, err := r.Exec(ctx, sb.Ref, argv)
		if err != nil {
			t.Fatalf("Exec (%s): %v", what, err)
		}
		if code, err = r.Wait(ctx, sb.Ref); err != nil {
			t.Fatalf("Wait (%s): %v", what, err)
		}
		if st, err = r.AgentStatus(ctx, sb.Ref, execID); err != nil {
			t.Fatalf("AgentStatus (%s): %v", what, err)
		}
		pods, err := cs.CoreV1().Pods(ns).List(ctx, metav1.ListOptions{
			LabelSelector: "wardyn.run-id=" + spec.RunID.String() + ",wardyn.component=agent",
		})
		if err != nil || len(pods.Items) != 1 {
			t.Fatalf("%s: the agent pod (err %v, %d pods)", what, err, len(pods.Items))
		}
		for _, ecs := range pods.Items[0].Status.EphemeralContainerStatuses {
			if ecs.State.Terminated != nil {
				podReason = ecs.State.Terminated.Reason
			}
		}
		return code, st, podReason
	}

	// A task that reads without end into memory, past the pod's 128 MiB limit.
	code, st, podReason := run("memory", []string{"sh", "-c", "tail /dev/zero"})
	t.Logf("memory kill: Wait exit %d, the container's recorded reason %q, run reads %s %q", code, podReason, st.State, st.Message)
	if st.State != types.RunFailed || st.ExitCode == nil || *st.ExitCode != code || code == 0 {
		t.Fatalf("a task killed for memory read %+v with Wait exit %d, want FAILED with that exit code", st, code)
	}
	switch {
	case podReason == "OOMKilled" && st.Message != "OOM killed":
		t.Errorf("the container's status says OOMKilled but the run reads %q, want \"OOM killed\"", st.Message)
	case podReason != "OOMKilled" && st.Message == "OOM killed":
		t.Errorf("the run claims an out-of-memory kill but the container's reason is %q, not OOMKilled", podReason)
	case podReason != "OOMKilled" && code == 137 && st.Message != "exit code 137 (killed by signal 9)":
		t.Errorf("a 137 without OOMKilled reads %q, want \"exit code 137 (killed by signal 9)\"", st.Message)
	}

	code, st, podReason = run("exit 3", []string{"sh", "-c", "exit 3"})
	if code != 3 || st.State != types.RunFailed || st.Message != "exit code 3" || st.ExitCode == nil || *st.ExitCode != 3 {
		t.Errorf("a task that exits 3 read Wait exit %d, status %+v (container reason %q), want FAILED \"exit code 3\"", code, st, podReason)
	}
}
