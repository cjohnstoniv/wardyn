// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// reserve_must_record is set only for a run this server's own substrate starts, and only when the configured proxy
// image is proven (runner.ProxyImageLoads) to be reserveMustRecordRelease or later: at dispatch, at a revive (which
// recomputes it, so a stored true never reaches an image that refuses it) and for an MCP sandbox's proxy. A runner's
// run never carries it.
func TestDispatchSetsReserveOnlyForServerRunsWithProvenProxy(t *testing.T) {
	runnerID := uuid.New()
	for image, proven := range map[string]bool{
		"":                 false,
		"wardyn-proxy:dev": false,
		"registry.corp.example/wardyn-proxy:" + reserveMustRecordRelease: false,
		runner.ReleaseProxyRepo + ":0.11.2":                              false,
		runner.ReleaseProxyRepo + ":" + reserveMustRecordRelease:         true,
		runner.ReleaseProxyRepo + ":0.12.0":                              true,
	} {
		cfg := baseTestConfig(newHarness(t), &fakeSiteConfigStore{})
		cfg.ProxyImage = image
		srv := New(cfg)
		server := types.AgentRun{ID: uuid.New(), State: types.RunRunning}
		bound := server
		bound.RunnerID = &runnerID

		if got := srv.reserveMustRecordFor(server); got != proven {
			t.Errorf("%q: a server run reserves = %v, want %v", image, got, proven)
		}
		if srv.reserveMustRecordFor(bound) {
			t.Errorf("%q: a runner's run reserves", image)
		}

		b, err := srv.renderMCPProxyConfig(server, types.RunPolicySpec{}, "tok", nil, nil, mcpTestRelaySHA, mcpOwn{}, "")
		if err != nil {
			t.Fatal(err)
		}
		var pc proxy.Config
		if err := json.Unmarshal(b, &pc); err != nil || pc.ReserveMustRecord != proven {
			t.Errorf("%q: MCP sandbox config reserves = %v (%v), want %v", image, pc.ReserveMustRecord, err, proven)
		}

		// A revive recomputes the setting: a stored true is cleared on an image that does not prove it.
		stored := &proxy.Config{ReserveMustRecord: true}
		if re := srv.reviveEgressPosture(context.Background(), server, stored); re != nil || stored.ReserveMustRecord != proven {
			t.Errorf("%q: revive of a server run: reserves = %v, refused %+v, want %v", image, stored.ReserveMustRecord, re, proven)
		}
		stored = &proxy.Config{ReserveMustRecord: true}
		srv.reviveEgressPosture(context.Background(), bound, stored) // a runner's caps may refuse it; the setting is cleared first
		if stored.ReserveMustRecord {
			t.Errorf("%q: revive of a runner's run kept the setting", image)
		}
	}
}

// The run's proxy config is built with the same rule: the dispatch literal asks reserveMustRecordFor once.
func TestDispatchProxyConfigAsksReserveMustRecordFor(t *testing.T) {
	src, err := os.ReadFile("runs_dispatch.go")
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(src), "ReserveMustRecord: s.reserveMustRecordFor(run),"); n != 1 {
		t.Fatalf("runs_dispatch.go sets ReserveMustRecord from reserveMustRecordFor %d times, want once", n)
	}
}
