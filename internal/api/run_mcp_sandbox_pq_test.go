// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

var mcpPQRequireSite = withEgressBaseline(types.SiteConfig{}, egressBaselineBody{TLSPostQuantum: proxy.PostQuantumRequire})

// newMCPRequireFixture is a run dispatched under require, on a proven server image, with its one server ready and
// sealed under require.
func newMCPRequireFixture(t *testing.T) *mcpDispatchFixture {
	t.Helper()
	f := newMCPDispatchFixture(t)
	f.srv.cfg.ProxyImage = runner.ReleaseProxyRepo + ":" + postQuantumProxyRelease
	f.st.site = mcpPQRequireSite
	f.dispatch()
	if f.state() != types.RunRunning || f.sbx.count("create") != 1 || f.sealedPQ(t) != proxy.PostQuantumRequire {
		t.Fatalf("dispatch left run %s, creates %d, sealed %q", f.state(), f.sbx.count("create"), f.sealedPQ(t))
	}
	return f
}

// sealedPQ is the post-quantum setting row 0's kept config holds.
func (f *mcpDispatchFixture) sealedPQ(t *testing.T) string {
	t.Helper()
	cfg, err := f.srv.openMCPProxyConfig(f.st.mcpRowsMem.get(0))
	if err != nil {
		t.Fatalf("open row 0's config: %v", err)
	}
	return cfg.TLSPostQuantum
}

// setSeal replaces row 0's kept config: nil is a row with no seal, a flipped byte one that does not authenticate.
func (f *mcpDispatchFixture) setSeal(fn func([]byte) []byte) {
	f.st.mcpRowsMem.mu.Lock()
	defer f.st.mcpRowsMem.mu.Unlock()
	f.st.mcpRowsMem.rows[0].ProxyConfigSealed = fn(append([]byte(nil), f.st.mcpRowsMem.rows[0].ProxyConfigSealed...))
}

func flipLastByte(b []byte) []byte {
	b[len(b)-1] ^= 0xff
	return b
}

// A server sealed under require keeps require when the site later relaxes to report: the watcher's restart and a
// revive that remakes it both make it under require again, and a row with no seal takes the run's own kept setting.
func TestMCPRemakeKeepsRequireAfterTheSiteRelaxes(t *testing.T) {
	f := newMCPRequireFixture(t)
	f.st.site = types.SiteConfig{}
	f.crash()
	f.pass()
	if row := f.st.mcpRowsMem.get(0); row.State != store.MCPSandboxReady || f.sbx.count("create") != 2 || f.sealedPQ(t) != proxy.PostQuantumRequire {
		t.Fatalf("restart: row %s, creates %d, sealed %q; want it remade under require", row.State, f.sbx.count("create"), f.sealedPQ(t))
	}

	f = newMCPRequireFixture(t)
	f.st.site = types.SiteConfig{}
	f.revive(t, true, false)
	if f.sbx.count("create") != 2 || f.sealedPQ(t) != proxy.PostQuantumRequire {
		t.Fatalf("revive: creates %d, sealed %q; want it remade under require", f.sbx.count("create"), f.sealedPQ(t))
	}

	f = newMCPRequireFixture(t)
	f.st.site = types.SiteConfig{}
	f.setSeal(func([]byte) []byte { return nil })
	f.crash()
	f.pass()
	if f.sbx.count("create") != 2 || f.sealedPQ(t) != proxy.PostQuantumRequire {
		t.Fatalf("no seal: creates %d, sealed %q; want the run's require", f.sbx.count("create"), f.sealedPQ(t))
	}
}

// A seal that is there and cannot be read makes nothing: the watcher's restart fails the row, a person's Restart
// is refused, and a revive fails the server, each before any token or sandbox.
func TestMCPRemakeRefusesAnUnreadableSeal(t *testing.T) {
	f := newMCPRequireFixture(t)
	f.st.site = types.SiteConfig{}
	f.setSeal(flipLastByte)
	f.crash()
	f.pass()
	if row := f.st.mcpRowsMem.get(0); row.State != store.MCPSandboxFailed || f.sbx.count("create") != 1 {
		t.Fatalf("watcher: row %s, creates %d; want failed and nothing made", row.State, f.sbx.count("create"))
	}

	f = newMCPRequireFixture(t)
	f.st.site = types.SiteConfig{}
	f.setSeal(flipLastByte)
	w := f.mcpRouteCall(t, f.srv.handleRestartRunMCPServer, http.MethodPost, "files", "restart")
	if w.Code == http.StatusOK || f.sbx.count("create") != 1 {
		t.Fatalf("restart route = %d, creates %d; want refused and nothing made", w.Code, f.sbx.count("create"))
	}

	f = newMCPRequireFixture(t)
	f.st.site = types.SiteConfig{}
	f.setSeal(flipLastByte)
	f.revive(t, true, false)
	if row := f.st.mcpRowsMem.get(0); row.State != store.MCPSandboxFailed || f.sbx.count("create") != 1 {
		t.Fatalf("revive: row %s, creates %d; want failed and nothing made", row.State, f.sbx.count("create"))
	}
}

// A revive that would keep a server made under report remakes it under require once the site requires it.
func TestMCPReviveRemakesAReportServerUnderRequire(t *testing.T) {
	f := newMCPReviveFixture(t, false)
	if f.sealedPQ(t) != "" {
		t.Fatalf("dispatched under report, sealed %q", f.sealedPQ(t))
	}
	f.srv.cfg.ProxyImage = runner.ReleaseProxyRepo + ":" + postQuantumProxyRelease
	f.st.site = mcpPQRequireSite
	f.revive(t, false, false)
	if f.sbx.count("create") != 2 || f.sealedPQ(t) != proxy.PostQuantumRequire {
		t.Fatalf("creates %d, sealed %q; want it remade under require", f.sbx.count("create"), f.sealedPQ(t))
	}
}

// A revive that sealed require carries that floor into its MCP phase, with no second read of the site for it: a
// server made under report is remade under require when the phase reads the site as report, and is never kept when
// that read fails or when the phase stops before it (a lost lock, under a revive with no edit). A server made under
// require stays as it runs, in a phase that completes and in one that stops first.
func TestMCPReviveHoldsTheSealedPostQuantumFloor(t *testing.T) {
	carry := func(f *mcpDispatchFixture) {
		f.srv.cfg.ProxyImage = runner.ReleaseProxyRepo + ":" + postQuantumProxyRelease
		f.pqFloor = proxy.PostQuantumRequire
	}
	lostLock := func() context.Context {
		lock, lose := context.WithCancelCause(context.Background())
		lose(db.ErrLockLost)
		return lock
	}
	report := func(t *testing.T) *mcpDispatchFixture {
		f := newMCPReviveFixture(t, false)
		if f.sealedPQ(t) != "" {
			t.Fatalf("dispatched under report, sealed %q", f.sealedPQ(t))
		}
		carry(f)
		return f
	}
	t.Run("report row, site read as report, complete: remade under require", func(t *testing.T) {
		f := report(t)
		f.revive(t, false, false)
		if f.sbx.count("create") != 2 || f.sealedPQ(t) != proxy.PostQuantumRequire {
			t.Fatalf("creates %d, sealed %q; want it remade under the sealed require", f.sbx.count("create"), f.sealedPQ(t))
		}
	})
	t.Run("report row, site read fails, complete: not kept", func(t *testing.T) {
		f := report(t)
		f.st.siteErr = errors.New("database unavailable")
		f.revive(t, false, false)
		f.assertNoneUp(t)
		if f.sbx.count("create") != 1 {
			t.Fatalf("creates %d, want none on a failed site read", f.sbx.count("create")-1)
		}
	})
	t.Run("report row, interrupted: not kept", func(t *testing.T) {
		f := report(t)
		f.revivePhase(t, context.Background(), lostLock(), false, false)
		f.assertNoneUp(t)
		if f.sbx.count("create") != 1 {
			t.Fatalf("creates %d under a lost lock", f.sbx.count("create")-1)
		}
	})
	for _, interrupted := range []bool{false, true} {
		name := map[bool]string{false: "require row, complete: kept", true: "require row, interrupted: kept"}[interrupted]
		t.Run(name, func(t *testing.T) {
			f := newMCPRequireFixture(t)
			f.pqFloor = proxy.PostQuantumRequire
			kills := f.sbx.count("kill")
			lock := context.Background()
			if interrupted {
				lock = lostLock()
			}
			f.revivePhase(t, context.Background(), lock, false, false)
			if r := f.st.mcpRowsMem.get(0); !mcpRowUp(r) || r.State == store.MCPSandboxFailed || f.sbx.count("create") != 1 ||
				f.sbx.count("kill") != kills || f.sbx.left() != 1 {
				t.Fatalf("row %s, creates %d, kills %d, left %d; want the require server kept as it runs",
					r.State, f.sbx.count("create"), f.sbx.count("kill")-kills, f.sbx.left())
			}
		})
	}
}
