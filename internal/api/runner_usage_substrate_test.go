// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// remoteServer is a server running one remote-hosted runner, "k8s", whose substrate probe answers state while
// its Capabilities read succeeds, as the Kubernetes driver's does from local state.
func remoteServer(state runner.SubstrateState) *Server {
	rn := newSubstrateRunner(state)
	rn.name = "k8s"
	return &Server{cfg: Config{Runner: rn, Now: time.Now}}
}

// TestRemoteUsage_OfflineWhileTheSubstrateDoesNotAnswer: a remote-hosted runner reads online only while this
// replica's probe of its substrate finds it usable, in the runner's usage and in a pool's capacity. A server
// with no runner configured is unchanged.
func TestRemoteUsage_OfflineWhileTheSubstrateDoesNotAnswer(t *testing.T) {
	ctx := context.Background()
	limits := &types.RunnerLimits{RunsAtOnce: 2, Total: types.RunnerAmounts{CPUMillis: 4000, MemoryMiB: 8192}}
	rr := types.RemoteRunner{ID: "k8s", Limits: limits}
	for _, tc := range []struct {
		state  runner.SubstrateState
		online bool
	}{
		{runner.SubstrateOK, true},
		{runner.SubstrateUnreachable, false},
		{runner.SubstrateUnauthorized, false},
		{runner.SubstrateForbidden, false},
	} {
		t.Run(string(tc.state), func(t *testing.T) {
			s := remoteServer(tc.state)
			u := s.remoteUsage(ctx, rr, types.RunnerTally{})
			if u.Online != tc.online || (!tc.online && u.Available != (types.RunnerTally{})) {
				t.Errorf("usage = %+v, want online %v and no available slots when offline", u, tc.online)
			}
			// A pool holding the remote runner counts it online by the same answer.
			row := store.RunnerPoolCatalogueRow{Pool: types.RunnerPool{ID: uuid.New(), Scope: types.RunnerPoolOrganization, State: types.RunnerPoolActive,
				Limits: &types.RunnerPoolLimits{Interactive: &types.RunnerPoolInteractiveLimits{}}}, ExecutorIDs: []string{"k8s"}}
			in := &poolListInput{executors: map[string]executorRead{}, runType: types.RunnerPoolRunBackground,
				fits: map[string]runnerFit{"k8s": {limits: limits}}}
			e, refusal := s.catalogueEntry(httptest.NewRequest("GET", "/api/v1/runner-pools", nil), in, row)
			if refusal != nil || e.Capacity == nil {
				t.Fatalf("catalogue entry = %+v, refusal %v, want a capacity", e, refusal)
			}
			if got := e.Capacity.RunnersOnline == 1; got != tc.online {
				t.Errorf("pool capacity %+v: runners online %v, want %v", e.Capacity, got, tc.online)
			}
		})
	}
	// With no runner configured nothing is down: the runner this server does not run is offline already.
	s := &Server{cfg: Config{Now: time.Now}}
	if u := s.remoteUsage(ctx, rr, types.RunnerTally{}); u.Online {
		t.Errorf("no runner configured: usage = %+v, want offline", u)
	}
}
