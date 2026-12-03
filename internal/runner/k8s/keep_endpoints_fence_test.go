// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"
	corev1 "k8s.io/api/core/v1"
	discoveryv1 "k8s.io/api/discovery/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	clienttesting "k8s.io/client-go/testing"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

const newerProxyIP = "10.244.0.99"

// raceAfterProxyRead answers the first read of runID's proxy pod as stored, then runs then before that answer
// returns: what a newer revive does after the generation check and before the slice write.
func raceAfterProxyRead(cs *fake.Clientset, runID uuid.UUID, then func()) {
	done := false
	cs.PrependReactor("get", "pods", func(a clienttesting.Action) (bool, runtime.Object, error) {
		if done || a.(clienttesting.GetActionImpl).GetName() != proxyPodName(runID) {
			return false, nil, nil
		}
		done = true
		obj, err := cs.Tracker().Get(podsGVR, a.GetNamespace(), proxyPodName(runID))
		if err != nil {
			return false, nil, nil
		}
		then()
		return true, obj, nil
	})
}

// enforceSliceVersion refuses an EndpointSlice update whose resourceVersion is not the stored one with a conflict, as
// the API server does; the fake tracker checks none.
func enforceSliceVersion(cs *fake.Clientset) {
	cs.PrependReactor("update", "endpointslices", func(a clienttesting.Action) (bool, runtime.Object, error) {
		upd := a.(clienttesting.UpdateAction).GetObject().(*discoveryv1.EndpointSlice)
		stored, err := cs.Tracker().Get(endpointSlicesGVR, a.GetNamespace(), upd.Name)
		if err == nil && stored.(*discoveryv1.EndpointSlice).ResourceVersion != upd.ResourceVersion {
			return true, nil, apierrors.NewConflict(endpointSlicesGVR.GroupResource(), upd.Name, errors.New("test: stale resourceVersion"))
		}
		return false, nil, nil
	})
}

// newerRevive is a revive for generation 5: its proxy pod takes the run's proxy name, and the run's EndpointSlice is
// pointed at it, made when create is set and updated otherwise.
func newerRevive(t *testing.T, cs *fake.Clientset, svc *corev1.Service, runID uuid.UUID, create bool) {
	t.Helper()
	obj, err := cs.Tracker().Get(podsGVR, testNamespace, proxyPodName(runID))
	if err != nil {
		t.Error(err)
		return
	}
	newer := obj.(*corev1.Pod).DeepCopy()
	newer.UID, newer.Labels[labelProxyGeneration] = "uid-newer-proxy", "5"
	if err := cs.Tracker().Delete(podsGVR, testNamespace, newer.Name); err != nil {
		t.Error(err)
	}
	if err := cs.Tracker().Create(podsGVR, newer, testNamespace); err != nil {
		t.Error(err)
	}
	slice := newKeepSlice(testNamespace, runID, svc, newerProxyIP)
	if create {
		slice.ResourceVersion = "301"
		err = cs.Tracker().Create(endpointSlicesGVR, slice, testNamespace)
	} else {
		slice.ResourceVersion = "201"
		err = cs.Tracker().Update(endpointSlicesGVR, slice, testNamespace)
	}
	if err != nil {
		t.Error(err)
	}
}

// fencedRig is a lost server run whose proxy pod has no generation label (generation 0) and whose EndpointSlice is
// stored at resourceVersion 200, or absent with absent set, with the calls that empty and point it for generation 3.
func fencedRig(t *testing.T, absent bool) (*fake.Clientset, *corev1.Service, uuid.UUID, map[string]func() error) {
	t.Helper()
	ctx := context.Background()
	d, cs, ref, runID := lostServerRun(t)
	_, ns, svc, err := d.readRunService(ctx, ref)
	if err != nil {
		t.Fatal(err)
	}
	if absent {
		if err := cs.Tracker().Delete(endpointSlicesGVR, ns, keepServiceName(runID)); err != nil {
			t.Fatal(err)
		}
	} else {
		slice := keepSlice(t, cs, runID).DeepCopy()
		slice.ResourceVersion = "200"
		if err := cs.Tracker().Update(endpointSlicesGVR, slice, ns); err != nil {
			t.Fatal(err)
		}
	}
	enforceSliceVersion(cs)
	cs.ClearActions()
	// the point is a replace's last write: the proxy pod is the one it made, and the slice carries no claim but its own
	made, err := cs.Tracker().Get(podsGVR, ns, proxyPodName(runID))
	if err != nil {
		t.Fatal(err)
	}
	return cs, svc, runID, map[string]func() error{
		"empty": func() error { return d.emptyKeepEndpointsAt(ctx, ns, runID, svc, 3, false, nil) },
		"point": func() error {
			return d.pointKeepEndpointsAt(ctx, ns, runID, svc, 3, "10.244.0.77", agentClaim{}, made.(*corev1.Pod))
		},
	}
}

// A newer revive that points the slice after the generation check and before the write keeps its address: the update
// carries the resourceVersion first read and is refused.
func TestFencedSliceWrite_GenerationChangesAfterCheck(t *testing.T) {
	for _, name := range []string{"empty", "point"} {
		t.Run(name, func(t *testing.T) {
			cs, svc, runID, calls := fencedRig(t, false)
			raceAfterProxyRead(cs, runID, func() { newerRevive(t, cs, svc, runID, false) })
			if err := calls[name](); !apierrors.IsConflict(err) {
				t.Errorf("%s = %v, want a conflict: the slice changed after it was read", name, err)
			}
			if got := sliceIPs(keepSlice(t, cs, runID)); !slices.Equal(got, []string{newerProxyIP}) {
				t.Errorf("slice addresses = %v, want the newer revive's %s", got, newerProxyIP)
			}
		})
	}
}

// A newer revive that makes the slice after it was read as absent keeps its address: the write only creates, the
// create fails with AlreadyExists, and the read and generation check run again and refuse. A point never makes the
// slice (TestReviveLastWriteRefusesAClaimedAgent).
func TestFencedSliceWrite_SliceMadeAfterAbsentRead(t *testing.T) {
	for _, name := range []string{"empty"} {
		t.Run(name, func(t *testing.T) {
			cs, svc, runID, calls := fencedRig(t, true)
			raceAfterProxyRead(cs, runID, func() { newerRevive(t, cs, svc, runID, true) })
			if err := calls[name](); !errors.Is(err, runner.ErrProxyGenerationNewer) {
				t.Errorf("%s = %v, want runner.ErrProxyGenerationNewer from the second check", name, err)
			}
			if got := sliceIPs(keepSlice(t, cs, runID)); !slices.Equal(got, []string{newerProxyIP}) {
				t.Errorf("slice addresses = %v, want the newer revive's %s", got, newerProxyIP)
			}
			if n := sliceWrites(cs, "update"); n != 0 {
				t.Errorf("slice updates = %d, want none: a slice read as absent is only created", n)
			}
		})
	}
}
