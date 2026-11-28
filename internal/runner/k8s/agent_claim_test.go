// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// setSliceClaim writes raw as the run's EndpointSlice agent claim, through the tracker; ips, when not nil, replaces its
// endpoints (empty for none).
func setSliceClaim(t *testing.T, cs *fake.Clientset, runID uuid.UUID, raw string, ips []string) {
	t.Helper()
	obj, err := cs.Tracker().Get(endpointSlicesGVR, testNamespace, keepServiceName(runID))
	if err != nil {
		t.Error(err)
		return
	}
	slice := obj.(*discoveryv1.EndpointSlice).DeepCopy()
	if slice.Annotations == nil {
		slice.Annotations = map[string]string{}
	}
	slice.Annotations[annotationAgentClaim] = raw
	switch {
	case ips == nil:
	case len(ips) == 0:
		slice.Endpoints = nil
	default:
		slice.Endpoints = []discoveryv1.Endpoint{{Addresses: ips, Conditions: discoveryv1.EndpointConditions{Ready: boolPtr(true)}}}
	}
	if err := cs.Tracker().Update(endpointSlicesGVR, slice, testNamespace); err != nil {
		t.Error(err)
	}
}

// releaseAgent clears the agent pod's owners, as an earlier stop that kept the run left them.
func releaseAgent(t *testing.T, cs *fake.Clientset, runID uuid.UUID) {
	t.Helper()
	changeOwners(t, cs, runID, func([]metav1.OwnerReference) []metav1.OwnerReference { return nil })
}

// The interleaving the agent's own UID and resourceVersion cannot fence: a stale stop reads an agent that has no owner,
// a revive for the same generation then claims it and points the slice at its new proxy without writing the agent, and
// the stale stop's step fails. The stop must leave the agent: the claim it read when it began is gone.
func TestStopLostProxyAt_RevivedSinceReadLeavesAgent(t *testing.T) {
	for _, sandbox := range []bool{false, true} {
		t.Run(map[bool]string{false: "plain", true: "agent-sandbox"}[sandbox], func(t *testing.T) {
			d, cs, dyn, ref, runID := lostRig(t, sandbox)
			if sandbox {
				setSandboxOwners(t, dyn, runID, nil)
			} else {
				releaseAgent(t, cs, runID)
			}
			setAgentVersion(t, cs, dyn, runID, "100", false)
			enforceDeletePreconditions(cs, dyn, runID)
			f := &stopFaults{}
			f.failDelete.Store(true)
			f.then = func() { // the revive for generation 3: its proxy pod, its claim and its endpoint; the agent as it was
				obj, err := cs.Tracker().Get(podsGVR, testNamespace, proxyPodName(runID))
				if err != nil {
					t.Error(err)
					return
				}
				newer := obj.(*corev1.Pod).DeepCopy()
				newer.UID, newer.Labels[labelProxyGeneration] = "uid-revived-proxy", "3"
				if err := cs.Tracker().Delete(podsGVR, testNamespace, newer.Name); err != nil {
					t.Error(err)
				}
				if err := cs.Tracker().Create(podsGVR, newer, testNamespace); err != nil {
					t.Error(err)
				}
				setSliceClaim(t, cs, runID, "revive 3 test", []string{newerProxyIP})
			}
			installStopFaults(cs, runID, f)
			cs.ClearActions()
			if dyn != nil {
				dyn.ClearActions()
			}
			err := d.StopLostProxyAt(context.Background(), ref, 3)
			if err == nil || errors.Is(err, runner.ErrEndUnsupported) {
				t.Fatalf("StopLostProxyAt = %v, want a plain error that leaves the agent", err)
			}
			if agentStopped(cs, dyn, runID) {
				t.Fatal("the stale stop deleted the agent a revive had claimed since")
			}
			if got := getAgentPod(t, cs, runID); got.ResourceVersion != "100" {
				t.Errorf("the agent pod's resourceVersion = %q, want it untouched (100)", got.ResourceVersion)
			}
			if c := sliceClaim(keepSlice(t, cs, runID)); c.raw != "revive 3 test" {
				t.Errorf("slice claim = %q, want the revive's", c.raw)
			}
		})
	}
}

// An older stop whose first read already finds the agent claimed by a revive for a newer generation writes nothing.
func TestStopLostProxyAt_FirstReadNewerClaimRefused(t *testing.T) {
	for _, sandbox := range []bool{false, true} {
		t.Run(map[bool]string{false: "plain", true: "agent-sandbox"}[sandbox], func(t *testing.T) {
			d, cs, dyn, ref, runID := lostRig(t, sandbox)
			setSliceClaim(t, cs, runID, "revive 5 test", nil)
			cs.ClearActions()
			if dyn != nil {
				dyn.ClearActions()
			}
			if err := d.StopLostProxyAt(context.Background(), ref, 3); !errors.Is(err, runner.ErrProxyGenerationNewer) {
				t.Errorf("StopLostProxyAt(3) under a generation 5 claim = %v, want runner.ErrProxyGenerationNewer", err)
			}
			if w := writes(cs); len(w) != 0 {
				t.Errorf("writes = %v, want none", w)
			}
			if dyn != nil {
				if w := dynWrites(dyn); len(w) != 0 {
					t.Errorf("Sandbox writes = %v, want none", w)
				}
			}
		})
	}
}

// A revive never takes an agent a lost run's stop has claimed to delete: the gate refuses it, and so does the revive's
// own claim write.
func TestReviveRefusesAgentAStopClaimed(t *testing.T) {
	ctx := context.Background()
	d, cs, ref, runID := lostServerRun(t)
	_, ns, svc, err := d.readRunService(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	// a kept run: its agent has no owner, its proxy pod is gone and its slice names no endpoint
	releaseAgent(t, cs, runID)
	if err := cs.Tracker().Delete(podsGVR, testNamespace, proxyPodName(runID)); err != nil {
		t.Fatal(err)
	}
	setSliceClaim(t, cs, runID, "", []string{})
	if _, _, _, err := d.lostReplaceGate(ctx, ref); err != nil {
		t.Fatalf("lostReplaceGate of a kept run = %v, want nil", err)
	}
	setSliceClaim(t, cs, runID, "stop 3 test", nil)
	if _, _, _, err := d.lostReplaceGate(ctx, ref); !errors.Is(err, runner.ErrReviveUnsupported) {
		t.Errorf("lostReplaceGate once a stop claimed the agent = %v, want runner.ErrReviveUnsupported", err)
	}
	claim := newAgentClaim(agentClaimRevive, 3)
	cs.ClearActions()
	if err := d.emptyKeepEndpointsAt(ctx, ns, runID, svc, 3, true, &claim); !errors.Is(err, runner.ErrReviveUnsupported) {
		t.Errorf("the revive's claim write = %v, want runner.ErrReviveUnsupported", err)
	}
	if n := sliceWrites(cs, "update") + sliceWrites(cs, "create"); n != 0 {
		t.Errorf("slice writes = %d, want none", n)
	}
}
