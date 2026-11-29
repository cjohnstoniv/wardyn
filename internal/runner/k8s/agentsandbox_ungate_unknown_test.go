// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"errors"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clienttesting "k8s.io/client-go/testing"
)

// A gate patch the API server did not clearly answer may have removed the gate, so the pod may have started: the
// run's error says so. Only a definite refusal (an API status in 400-499 other than 408) says the run did not start.
func TestAgentSandbox_AnUnansweredGatePatchMayHaveStarted(t *testing.T) {
	for _, tc := range []struct {
		name         string
		err          error
		failDelete   bool
		wantStarted  bool
		wantNotStart bool
	}{
		{"no answer", errors.New("connection reset by peer"), false, true, false},
		{"no answer and the Sandbox delete fails too", errors.New("connection reset by peer"), true, true, false},
		{"a 500", apierrors.NewInternalError(errors.New("etcd")), false, true, false},
		{"a definite refusal", apierrors.NewForbidden(schema.GroupResource{Resource: "pods"}, agentPodName(asRunID), errors.New("webhook")), false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, cs, dyn := newSandboxRig(t, Config{SandboxPlacement: asPlacement}, controllerMaking(t, nil))
			failGatePatches(t, cs, 1, func(int) error { return tc.err }, func(int, *corev1.Pod) {})
			if tc.failDelete {
				dyn.PrependReactor("delete", "sandboxes", func(clienttesting.Action) (bool, runtime.Object, error) {
					return true, nil, errors.New("the Sandbox delete failed")
				})
			}
			_, err := d.CreateSandbox(context.Background(), asSpec())
			if err == nil {
				t.Fatal("CreateSandbox succeeded after a failed gate patch")
			}
			if got := strings.Contains(err.Error(), "may have started"); got != tc.wantStarted {
				t.Errorf("CreateSandbox err = %v; says it may have started = %v, want %v", err, got, tc.wantStarted)
			}
			if got := strings.Contains(err.Error(), "did not start"); got != tc.wantNotStart {
				t.Errorf("CreateSandbox err = %v; says it did not start = %v, want %v", err, got, tc.wantNotStart)
			}
			// The refused create deletes the Sandbox; when that delete fails, the run's teardown (deleteRunSandbox)
			// tries it once more.
			want := 1
			if tc.failDelete {
				want = 2
			}
			if n := sandboxActions(dyn, "delete"); n != want {
				t.Errorf("Sandbox deletes = %d, want %d", n, want)
			}
		})
	}
}
