// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// k8sLikeRunner answers CanReplaceProxy the way the orchestrator does for a
// Kubernetes sandbox, whose substrate implements no runner.ProxyReviver.
type k8sLikeRunner struct{ *reviveRunner }

func (k8sLikeRunner) CanReplaceProxy(context.Context, string) error {
	return runner.ErrReviveUnsupported
}

// TestReviveRun_UnsupportedSubstrateNamesItsReason (#1342): a live run on a
// substrate that cannot replace its proxy is refused with 409 and
// revive_unsupported, on the single-run revive and in the bulk restart's
// per-run result alike, whether the runner says so per ref (the
// orchestrator's CanReplaceProxy) or is no ProxyReviver at all. Nothing is
// replaced and the run stays live, not lost.
func TestReviveRun_UnsupportedSubstrateNamesItsReason(t *testing.T) {
	runners := map[string]func(f *reviveFixture) runner.Runner{
		"CanReplaceProxy refuses the ref": func(f *reviveFixture) runner.Runner { return k8sLikeRunner{f.rr} },
		"the runner is no ProxyReviver":   func(f *reviveFixture) runner.Runner { return f.lr },
	}
	for name, pick := range runners {
		t.Run(name, func(t *testing.T) {
			f := newReviveFixture(t)
			f.st.run.LostAt, f.st.run.LostReason = nil, ""
			f.srv.cfg.Runner = pick(f)

			w := do(t, f.srv, http.MethodPost, "/api/v1/runs/"+f.run.ID.String()+"/revive", adminToken, "")
			var body errorBody
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if w.Code != http.StatusConflict || body.Reason != "revive_unsupported" || body.Error != runner.ErrReviveUnsupported.Error() {
				t.Errorf("revive: %d %+v; want 409 revive_unsupported with runner.ErrReviveUnsupported's text", w.Code, body)
			}

			w = do(t, f.srv, http.MethodPost, "/api/v1/admin/runs/restart", adminToken, `{"run_ids":["`+f.run.ID.String()+`"]}`)
			var out struct {
				Results []adminRestartResult `json:"results"`
			}
			if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
				t.Fatal(err)
			}
			if w.Code != http.StatusOK || len(out.Results) != 1 {
				t.Fatalf("restart: %d %s; want 200 with one result", w.Code, w.Body.String())
			}
			if r := out.Results[0]; r.OK || r.LostAgain || r.Reason != "revive_unsupported" || r.Error != runner.ErrReviveUnsupported.Error() {
				t.Errorf("restart result %+v; want refused with revive_unsupported and not lost again", r)
			}

			if len(f.rr.replaced) != 0 {
				t.Error("a refused revive replaced the proxy")
			}
			if lostAt, _ := f.st.lost(); lostAt != nil {
				t.Error("a refused revive of a live run marked it lost")
			}
		})
	}
}

// canReplaceCounting counts the times the control plane asks the runner whether it can replace a proxy.
type canReplaceCounting struct {
	*reviveRunner
	asks int
}

func (c *canReplaceCounting) CanReplaceProxy(ctx context.Context, ref string) error {
	c.asks++
	return c.reviveRunner.CanReplaceProxy(ctx, ref)
}

// TestReviveRun_MacOSVMRefusedBeforeMint: a macOS VM run's revive is refused by the control plane itself, on the
// single-run revive and in the bulk restart alike, as a substrate that cannot replace a proxy (409
// revive_unsupported), even when the runner would answer that it can replace the proxy. No token is
// minted, the runner is not asked, nothing is replaced and the live run is not marked lost.
func TestReviveRun_MacOSVMRefusedBeforeMint(t *testing.T) {
	f := newReviveFixture(t)
	f.st.run.LostAt, f.st.run.LostReason = nil, ""
	f.st.run.MachineKind = types.MachineMacOSVM
	ids := &mintCountingIdentity{Provider: f.srv.cfg.Identity}
	rr := &canReplaceCounting{reviveRunner: f.rr}
	f.srv.cfg.Identity, f.srv.cfg.Runner = ids, rr

	w := do(t, f.srv, http.MethodPost, "/api/v1/runs/"+f.run.ID.String()+"/revive", adminToken, "")
	var body errorBody
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusConflict || body.Reason != "revive_unsupported" || body.Error != runner.ErrReviveUnsupported.Error() {
		t.Errorf("revive: %d %+v; want 409 revive_unsupported with runner.ErrReviveUnsupported's text", w.Code, body)
	}

	w = do(t, f.srv, http.MethodPost, "/api/v1/admin/runs/restart", adminToken, `{"run_ids":["`+f.run.ID.String()+`"]}`)
	var out struct {
		Results []adminRestartResult `json:"results"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if w.Code != http.StatusOK || len(out.Results) != 1 {
		t.Fatalf("restart: %d %s; want 200 with one result", w.Code, w.Body.String())
	}
	if r := out.Results[0]; r.OK || r.LostAgain || r.Reason != "revive_unsupported" || r.Error != runner.ErrReviveUnsupported.Error() {
		t.Errorf("restart result %+v; want refused with revive_unsupported and not lost again", r)
	}

	if ids.mints != 0 || rr.asks != 0 || len(f.rr.replaced) != 0 {
		t.Errorf("mints %d, CanReplaceProxy asks %d, replaces %d; want none", ids.mints, rr.asks, len(f.rr.replaced))
	}
	if lostAt, _ := f.st.lost(); lostAt != nil {
		t.Error("a refused revive of a live run marked it lost")
	}
}
