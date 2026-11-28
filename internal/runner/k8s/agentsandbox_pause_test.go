// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"slices"
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// TestKindPauseStop_KeepsDriveAndRevives: a person's stop on Kubernetes is the kept end. It deletes the agent pod and
// touches no drive, and the start that resumes it ungates the pod the controller made again, whose main command is the
// image's revive branch (keepIdleScript).
func TestKindPauseStop_KeepsDriveAndRevives(t *testing.T) {
	r := newKeptRig(t, nil)
	ctx := context.Background()
	order := writesInOrder(r.cs, r.dyn)
	r.end(t)
	if n := len(agentPodDeletes(r.cs)); n != 1 {
		t.Fatalf("agent pod deletes = %d, want 1", n)
	}
	if i := slices.IndexFunc(*order, func(w string) bool { return strings.Contains(w, "persistentvolumeclaims") }); i >= 0 {
		t.Fatalf("writes %v: the stop touched the work drive", *order)
	}
	script := keepIdleScript(asRunID.String())
	if cmd := mainCommand(t, r); !strings.HasSuffix(strings.Join(cmd, "\x00"), strings.Join(script, "\x00")) {
		t.Fatalf("main command = %q, want the revive branch", cmd)
	}
	r.holdPod(t, nil)
	reviver, ok := served(r.k.Driver).(runner.ProxyReviver)
	if !ok {
		t.Fatal("the keep-on substrate is not a ProxyReviver")
	}
	if err := reviver.ReplaceProxy(ctx, r.ref, replaceCfg); err != nil {
		t.Fatalf("ReplaceProxy: %v", err)
	}
	if err := r.k.StartSandbox(ctx, r.ref); err != nil {
		t.Fatalf("StartSandbox: %v", err)
	}
	pod, err := r.cs.CoreV1().Pods(testNamespace).Get(ctx, r.ref, metav1.GetOptions{})
	if err != nil || agentPodGated(pod) || pod.UID != heldPodUID {
		t.Fatalf("agent pod after the resume = %+v (err %v), want the held pod ungated", pod, err)
	}
}
