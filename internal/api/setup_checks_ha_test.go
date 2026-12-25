// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/recording"
	"github.com/cjohnstoniv/wardyn/internal/runner/remote"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

type fakeMaskSync struct{ err error }

func (f fakeMaskSync) Synced(context.Context) error { return f.err }

func haRows(t *testing.T, srv *Server) map[string]SetupCheck {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	code, st := decodeSetup(t, srv, adminToken)
	if code != 200 {
		t.Fatalf("GET /setup/status: code = %d", code)
	}
	rows := map[string]SetupCheck{}
	for _, c := range st.Checks {
		rows[c.ID] = c
	}
	return rows
}

// The three rows, their order and their sentences are mock packet M10's canon,
// pinned byte for byte.
func TestSetupStatus_HARowsCarryTheApprovedCopy(t *testing.T) {
	srv := New(Config{AdminToken: adminToken, HA: true, MaskSync: fakeMaskSync{}, RecordingStore: &recording.FSStore{}})
	rows := haRows(t, srv)
	want := []SetupCheck{
		{ID: "ha_mode", Label: "High availability", Status: "ok",
			Detail: "High availability is on (`WARDYN_HA`). Several replicas serve this deployment. Per-replica limits apply to each replica, so they add up across replicas."},
		{ID: "recording_store_shared", Label: "Shared recording store", Status: "ok",
			Detail: "Recordings are stored in Postgres, so every replica reads the same ones."},
		{ID: "mask_registry_shared", Label: "Shared secret masking", Status: "ok",
			Detail: "This replica has the latest secret-masking list that every replica shares."},
	}
	for _, w := range want {
		if got := rows[w.ID]; got != w {
			t.Errorf("row %s = %+v, want %+v", w.ID, got, w)
		}
	}
}

func TestSetupStatus_RecordingOffIsInfo(t *testing.T) {
	srv := New(Config{AdminToken: adminToken, HA: true, MaskSync: fakeMaskSync{}})
	got := haRows(t, srv)["recording_store_shared"]
	want := SetupCheck{ID: "recording_store_shared", Label: "Shared recording store", Status: "info",
		Detail: "Recording is off, so no replica stores recordings."}
	if got != want {
		t.Errorf("row = %+v, want %+v", got, want)
	}
}

// A replica that cannot confirm its masking list fails the row, with the
// approved sentence and fix, and never blocks the console.
func TestSetupStatus_MaskRegistrySharedFailsWhenTheReplicaCannotSync(t *testing.T) {
	for name, probe := range map[string]MaskSyncProbe{
		"postgres unreachable": fakeMaskSync{err: errors.New("connection refused")},
		"no registry":          nil,
	} {
		t.Run(name, func(t *testing.T) {
			got := haRows(t, New(Config{AdminToken: adminToken, HA: true, MaskSync: probe}))["mask_registry_shared"]
			want := SetupCheck{ID: "mask_registry_shared", Label: "Shared secret masking", Status: "fail",
				Detail: "This replica can't confirm it has the latest secret-masking list. Until it can, it refuses recording uploads and new attaches, and shows a placeholder in place of live output.",
				Fix:    "Check this replica's connection to Postgres. It catches up on its own when the connection returns."}
			if got != want {
				t.Errorf("row = %+v, want %+v", got, want)
			}
			if got.Blocking {
				t.Error("the row blocks the console")
			}
		})
	}
}

// Without WARDYN_HA the rows do not exist.
func TestSetupStatus_NoHARowsWithoutHA(t *testing.T) {
	rows := haRows(t, New(Config{AdminToken: adminToken, MaskSync: fakeMaskSync{}}))
	for _, id := range []string{"ha_mode", "recording_store_shared", "mask_registry_shared"} {
		if _, ok := rows[id]; ok {
			t.Errorf("row %s present without HA", id)
		}
	}
}

// registered_runners_ha is a row while WARDYN_HA and runners are both on, carries no Fix, and is absent otherwise
// (including when the switch cannot be read): an info row when this replica has a peer address and the internal CA
// the peer door needs, a warn row when it lacks either. The WARDYN_HA gate is haChecks' caller; TestSetupStatus_NoHARowsWithoutHA covers it.
func TestSetupStatus_RegisteredRunnersHARow(t *testing.T) {
	warn := SetupCheck{ID: "registered_runners_ha", Label: "Runners with several replicas", Status: "warn",
		Detail: "A runner holds its connection to one server replica, and the others cannot reach this replica for it: that needs an address (`WARDYN_PEER_URL`) and the internal TLS listener (an https `WARDYN_CONTROL_PLANE_URL`). A launch, terminal or revive that another replica serves finds the runner offline. Set both, or keep one replica while you use runners."}
	info := SetupCheck{ID: "registered_runners_ha", Label: "Runners with several replicas", Status: "info",
		Detail: "A runner holds its connection to one server replica, and the others pass a launch, terminal or revive for it to that replica. The replicas' clocks must agree to within 10 seconds."}
	for _, tc := range []struct {
		name    string
		runners *types.RunnerSettings
		getErr  error
		peer    *remote.PeerConfig
		caPEM   string
		want    *SetupCheck
	}{
		{"runners on, no peer address", &types.RunnerSettings{Enabled: true}, nil, nil, "ca", &warn},
		{"runners on, peer address", &types.RunnerSettings{Enabled: true}, nil, &remote.PeerConfig{URL: "https://10.0.0.5:8443"}, "ca", &info},
		{"runners on, a malformed peer address boot dropped", &types.RunnerSettings{Enabled: true}, nil, &remote.PeerConfig{}, "ca", &warn},
		{"runners on, peer address, no internal CA", &types.RunnerSettings{Enabled: true}, nil, &remote.PeerConfig{URL: "https://10.0.0.5:8443"}, "", &warn},
		{"runners on, no peer address, no internal CA", &types.RunnerSettings{Enabled: true}, nil, nil, "", &warn},
		{"runners off", &types.RunnerSettings{}, nil, &remote.PeerConfig{}, "ca", nil},
		{"runners unset", nil, nil, nil, "", nil},
		{"switch unreadable", &types.RunnerSettings{Enabled: true}, errors.New("config failed"), &remote.PeerConfig{}, "ca", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := &fakeSiteConfigStore{cfg: types.SiteConfig{Runners: tc.runners}, getErr: tc.getErr}
			srv, _ := newSiteConfigHarness(t, fake)
			srv.cfg.MaskSync = fakeMaskSync{}
			srv.cfg.RunnerPeer, srv.cfg.ControlPlaneCAPEM = tc.peer, tc.caPEM
			var got *SetupCheck
			for _, c := range srv.haChecks(context.Background()) {
				if c.ID == "registered_runners_ha" {
					got = &c
				}
			}
			if (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
				t.Errorf("row = %+v, want %+v", got, tc.want)
			}
			if got != nil && (got.Fix != "" || got.Blocking) {
				t.Errorf("row has a fix or blocks: %+v", got)
			}
		})
	}
}
