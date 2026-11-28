// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

//go:build k8s

package k8s

import (
	"context"
	"testing"

	"github.com/google/uuid"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

// TestMCPHighOrdinalNamedByRank: a server at run_components ordinal 5 with rank 0 creates and starts. Its Secret,
// policies, Services and slices are named by rank 0 and its pods by ordinal 5; a kill with no rank is refused
// before any call, and the kill by its id removes every per-server object and empties both slices.
func TestMCPHighOrdinalNamedByRank(t *testing.T) {
	d, cs, _ := newMCPTestDriver(t, Config{})
	ctx := context.Background()
	runID := uuid.New()
	spec := mcpTestSpec(runID, 5)
	spec.ID.Rank = 0
	id := spec.ID
	if _, err := d.CreateMCPSandbox(ctx, spec); err != nil {
		t.Fatal(err)
	}
	if err := d.StartMCPSandbox(ctx, id); err != nil {
		t.Fatal(err)
	}
	if got, want := mcpPodName(id), mcpNamePrefix+runID.String()+"-5"; got != want {
		t.Errorf("pod name %s, want %s", got, want)
	}
	if got, want := mcpSecretName(id), mcpNamePrefix+"cfg-"+runID.String()+"-0"; got != want {
		t.Errorf("Secret name %s, want %s", got, want)
	}
	sliceNames := []string{mcpProxySvcName(runID, 0), mcpHostSvcName(runID, 0)}
	for _, o := range []struct {
		gvr  schema.GroupVersionResource
		name string
	}{
		{podsGVR, mcpPodName(id)}, {podsGVR, mcpProxyPodName(id)}, {secretsGVR, mcpSecretName(id)},
		{netpolGVR, mcpNetPolName(id)}, {netpolGVR, mcpProxyNetPolName(id)}, {servicesGVR, sliceNames[0]}, {servicesGVR, sliceNames[1]},
	} {
		if !mcpExists(t, cs, o.gvr, o.name) {
			t.Errorf("%s %s missing after Start", o.gvr.Resource, o.name)
		}
	}
	for _, s := range sliceNames {
		if len(sliceEndpoints(t, cs, s)) == 0 {
			t.Errorf("slice %s names no pod after Start", s)
		}
	}

	cs.ClearActions()
	unranked := id
	unranked.Rank = -1
	if err := d.KillMCPSandbox(ctx, unranked); err == nil {
		t.Error("a kill with rank -1 succeeded, want it refused")
	}
	if n := len(cs.Actions()); n != 0 {
		t.Errorf("a refused kill made %d calls, want none", n)
	}

	if err := d.KillMCPSandbox(ctx, id); err != nil {
		t.Fatal(err)
	}
	assertNoOrdinalObjects(t, cs, id)
	for _, s := range sliceNames {
		if got := sliceEndpoints(t, cs, s); got != nil {
			t.Errorf("slice %s names %v after the kill, want none", s, got)
		}
	}
}
