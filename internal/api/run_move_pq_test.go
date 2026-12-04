// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Under a site require, a move holds a run stored under report to require at both destinations (moveCapsRefusal):
// this server, whose proxy image is not proven, answers 409 post_quantum_proxy_unproven, and a destination runner
// that does not carry tls_post_quantum is refused as too old, naming it. Neither stops anything. With the site at
// report, neither destination is refused for the setting.
func TestMovePolicy_PostQuantumFloorHoldsBothDestinations(t *testing.T) {
	noPQ := slices.DeleteFunc(slices.Clone(runnerwire.ProxySettings), func(s string) bool { return s == runnerwire.ProxySettingTLSPostQuantum })
	for _, require := range []bool{true, false} {
		f := newMoveFixture(t)
		f.srv.cfg.ProxyImage = "registry.example/wardyn-proxy:0.10.0" // neither this release's tag nor a stamped digest
		if require {
			f.ms.site = withEgressBaseline(f.ms.site, egressBaselineBody{TLSPostQuantum: proxy.PostQuantumRequire})
		}
		ctx := context.Background()
		rec, _ := f.srv.loadRunSandboxSpec(ctx, f.run.ID)
		if spec, err := f.srv.moveStoredSpec(ctx, f.run); err != nil || spec.ProxyConfig.TLSPostQuantum != "" {
			t.Fatalf("the run's stored setting = %q (%v), want report", spec.ProxyConfig.TLSPostQuantum, err)
		}

		_, ref, err := f.srv.moveCapsRefusal(ctx, f.run, rec, moveDest{Placement: types.PlacementRemote})
		unproven := err == nil && ref != nil && ref.status == http.StatusConflict && ref.reason == reasonPostQuantumProxyUnproven
		if unproven != require {
			t.Errorf("require %v, this server: %+v %v; want 409 %s only under require", require, ref, err, reasonPostQuantumProxyUnproven)
		}

		rid := f.addRunner(t, f.run.CreatedBy, types.RunnerOwnerOrg, runnerwire.Caps{MoveState: true, MoveImportPresent: true, ProxySettings: noPQ})
		rn, _ := f.ms.GetRunner(ctx, rid)
		_, ref, err = f.srv.moveCapsRefusal(ctx, f.run, rec, moveDest{Placement: types.PlacementLocal, RunnerID: &rid, Runner: rn})
		lacks := err == nil && ref != nil && ref.status == http.StatusConflict && ref.reason == reasonMoveRunnerTooOld &&
			strings.Contains(ref.msg, runnerwire.ProxySettingTLSPostQuantum)
		if lacks != require {
			t.Errorf("require %v, runner without %s: %+v %v; want refused only under require", require, runnerwire.ProxySettingTLSPostQuantum, ref, err)
		}

		if require {
			code, body := f.move(t, "org")
			if reason, _ := moveAnswer(t, body); code != http.StatusConflict || reason != reasonPostQuantumProxyUnproven {
				t.Errorf("move to this server: %d %s, want 409 %s", code, body, reasonPostQuantumProxyUnproven)
			}
		}
		f.wantNotStopped(t)
	}
}
