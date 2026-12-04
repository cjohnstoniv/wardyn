// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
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
	kills := f.sbx.count("kill")
	w := f.mcpRouteCall(t, f.srv.handleRestartRunMCPServer, http.MethodPost, "files", "restart")
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), reasonMCPSandboxConfigUnreadable) ||
		f.sbx.count("create") != 1 || f.sbx.count("kill") != kills {
		t.Fatalf("restart route = %d %s, creates %d, kills %d; want 409 %s and nothing killed or made", w.Code, w.Body.String(),
			f.sbx.count("create"), f.sbx.count("kill")-kills, reasonMCPSandboxConfigUnreadable)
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
	// pgLists makes the fake's row reads fail on a done context, as Postgres does, so a phase that starts stopped
	// takes the path a real store takes it down (mcpPhaseRowsUnread).
	pgLists := func(f *mcpDispatchFixture) {
		f.st.mcpRowsMem.mu.Lock()
		f.st.mcpRowsMem.listHonoursCtx = true
		f.st.mcpRowsMem.mu.Unlock()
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
		pgLists(f)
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
				pgLists(f)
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

// resealPQ re-seals the row of ordinal under the post-quantum setting pq, as if its sandbox were made with it.
func (f *mcpDispatchFixture) resealPQ(t *testing.T, ordinal int, pq string) {
	t.Helper()
	row := f.st.mcpRowsMem.get(ordinal)
	cfg, err := f.srv.openMCPProxyConfig(row)
	if err != nil {
		t.Fatalf("open row %d's config: %v", ordinal, err)
	}
	cfg.TLSPostQuantum = pq
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	sealed, err := f.srv.sealMCPProxyConfig(f.run.ID, row.ServerKey, raw)
	if err != nil || len(sealed) == 0 {
		t.Fatalf("seal row %d's config: %v", ordinal, err)
	}
	f.st.mcpRowsMem.mu.Lock()
	defer f.st.mcpRowsMem.mu.Unlock()
	f.st.mcpRowsMem.rows[slices.IndexFunc(f.st.mcpRowsMem.rows, func(r store.RunMCPSandbox) bool { return r.Ordinal == ordinal })].ProxyConfigSealed = sealed
}

// A revive that sealed require and whose MCP phase cannot read the run's rows, at its start or once more, fences
// from the rows it read before its success, with no third read: the server made under report is killed and failed,
// and the one made under require is left as it runs. An edit's revive reads the rows before its success too, and
// is refused when it cannot.
func TestMCPReviveFencesFromTheRowsReadBeforeSuccess(t *testing.T) {
	f := newMCPReviveFixture(t, true)
	f.resealPQ(t, 1, proxy.PostQuantumRequire)
	fence, rerr := f.srv.reviveMCPSandboxRefusal(context.Background(), f.current(), false, false, types.ActorHuman, "admin")
	if rerr != nil || len(fence.rows) != 2 || fence.pq[0] != (mcpPQOf{madeKnown: true}) ||
		fence.pq[1] != (mcpPQOf{made: proxy.PostQuantumRequire, madeKnown: true}) {
		t.Fatalf("pre-success read: refusal %+v, fence %+v", rerr, fence.pq)
	}
	f.st.mcpRowsMem.mu.Lock()
	n := f.st.mcpRowsMem.listCalls
	f.st.mcpRowsMem.listFails = func(call int) bool { return call == n+1 || call == n+2 }
	f.st.mcpRowsMem.mu.Unlock()
	f.pqFloor, f.fence = proxy.PostQuantumRequire, fence
	kills := f.sbx.count("kill")
	f.revive(t, false, false)
	f.st.mcpRowsMem.mu.Lock()
	calls := f.st.mcpRowsMem.listCalls - n
	f.st.mcpRowsMem.mu.Unlock()
	if calls != 2 {
		t.Errorf("%d reads of the rows after success, want the two that failed and no third", calls)
	}
	if r := f.st.mcpRowsMem.get(0); r.State != store.MCPSandboxFailed {
		t.Errorf("report row %s, want it fenced (failed)", r.State)
	}
	if r := f.st.mcpRowsMem.get(1); !mcpRowUp(r) || r.State == store.MCPSandboxFailed {
		t.Errorf("require row %s, want it left as it runs", r.State)
	}
	if f.sbx.count("kill")-kills != 1 || f.sbx.left() != 1 || f.sbx.count("create") != 2 {
		t.Errorf("kills %d, left %d, creates %d; want the report sandbox alone killed", f.sbx.count("kill")-kills, f.sbx.left(), f.sbx.count("create"))
	}

	// A phase that starts stopped, whose read once more off its bound fails too, fences the same way.
	h := newMCPReviveFixture(t, true)
	h.resealPQ(t, 1, proxy.PostQuantumRequire)
	if h.fence, rerr = h.srv.reviveMCPSandboxRefusal(context.Background(), h.current(), false, false, types.ActorHuman, "admin"); rerr != nil {
		t.Fatalf("pre-success read: %+v", rerr)
	}
	h.st.mcpRowsMem.mu.Lock()
	m := h.st.mcpRowsMem.listCalls
	h.st.mcpRowsMem.listHonoursCtx = true // the phase's first read fails on its done context, uncounted
	h.st.mcpRowsMem.listFails = func(call int) bool { return call == m+1 }
	h.st.mcpRowsMem.mu.Unlock()
	h.pqFloor = proxy.PostQuantumRequire
	lock, lose := context.WithCancelCause(context.Background())
	lose(db.ErrLockLost)
	h.revivePhase(t, context.Background(), lock, false, false)
	if r0, r1 := h.st.mcpRowsMem.get(0), h.st.mcpRowsMem.get(1); r0.State != store.MCPSandboxFailed || !mcpRowUp(r1) ||
		r1.State == store.MCPSandboxFailed || h.sbx.left() != 1 {
		t.Errorf("stopped phase, both reads failed: report row %s, require row %s, left %d; want the report one fenced",
			r0.State, r1.State, h.sbx.left())
	}

	g := newMCPReviveFixture(t, false)
	if fence, rerr := g.srv.reviveMCPSandboxRefusal(context.Background(), g.current(), false, true, types.ActorHuman, "admin"); rerr != nil || len(fence.rows) != 1 {
		t.Fatalf("edit's pre-success read: refusal %+v, %d rows", rerr, len(fence.rows))
	}
	g.st.mcpRowsMem.mu.Lock()
	g.st.mcpRowsMem.listErr = errors.New("database unavailable")
	g.st.mcpRowsMem.mu.Unlock()
	if _, rerr := g.srv.reviveMCPSandboxRefusal(context.Background(), g.current(), false, true, types.ActorHuman, "admin"); rerr == nil ||
		rerr.status != http.StatusServiceUnavailable || rerr.reason != reasonReviveOwnerAuthorityUnreadable {
		t.Fatalf("edit with its rows unread: refusal %+v, want 503 %s", rerr, reasonReviveOwnerAuthorityUnreadable)
	}
}

// At dispatch an MCP server's sandbox takes the run's own post-quantum setting as its proxy was rendered, and
// reads the site no second time: under a site of require for the run's own render, a read of the site from within
// the MCP creation (createRunMCPSandboxes) would answer report, or fail, yet none is made, and the server's row
// is sealed under require and its proxy rendered with require.
func TestMCPDispatchTakesTheRunsOwnPostQuantumSetting(t *testing.T) {
	for name, again := range map[string]func() (types.SiteConfig, error){
		"site read again would answer report": func() (types.SiteConfig, error) { return types.SiteConfig{}, nil },
		"site read again would fail":          func() (types.SiteConfig, error) { return types.SiteConfig{}, errors.New("database unavailable") },
	} {
		t.Run(name, func(t *testing.T) {
			f := newMCPDispatchFixture(t)
			f.srv.cfg.ProxyImage = runner.ReleaseProxyRepo + ":" + postQuantumProxyRelease
			f.st.site = mcpPQRequireSite
			f.st.siteMu.Lock()
			f.st.inMCPCreate = again
			f.st.siteMu.Unlock()
			f.dispatch()
			f.st.siteMu.Lock()
			reads := f.st.mcpCreateSiteReads
			f.st.siteMu.Unlock()
			if reads != 0 {
				t.Errorf("%d site reads during the MCP creation, want none", reads)
			}
			if f.sbx.count("create") != 1 || f.sealedPQ(t) != proxy.PostQuantumRequire {
				t.Fatalf("creates %d, sealed %q; want the server made and sealed under require", f.sbx.count("create"), f.sealedPQ(t))
			}
			var cfg proxy.Config
			if err := json.Unmarshal(f.lastMCPSpec().ProxyConfig, &cfg); err != nil || cfg.TLSPostQuantum != proxy.PostQuantumRequire {
				t.Errorf("the server's proxy rendered %q (%v), want require", cfg.TLSPostQuantum, err)
			}
			if got := f.agentSpec().ProxyConfig.TLSPostQuantum; got != proxy.PostQuantumRequire {
				t.Errorf("the run's own proxy rendered %q, want require", got)
			}
		})
	}
}
