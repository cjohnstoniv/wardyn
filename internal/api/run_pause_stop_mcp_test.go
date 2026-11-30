// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// stopMCPStore and stopMCPRunner are the stop fixture's store and runtime with one MCP server's row and sandbox.
type (
	stopMCPStore struct {
		*stopStore
		*mcpRowsMem
	}
	stopMCPRunner struct {
		*stopRunner
		*mcpSandboxerFake
	}
)

var (
	_ store.RunMCPSandboxStore = stopMCPStore{}
	_ runner.MCPSandboxer      = stopMCPRunner{}
)

// withMCPServer gives f's run one ready MCP server, files, whose sandbox kill is logged as mcp-kill.
func (f *stopFixture) withMCPServer() (*mcpRowsMem, *mcpSandboxerFake) {
	rows, sbx := newMCPRowsMem(f.run.ID, "files"), newMCPSandboxerFake()
	sbx.startAll(rows.all())
	sbx.killFn = func(runner.MCPSandboxID) { f.log.add("mcp-kill") }
	f.srv.cfg.Store, f.srv.cfg.Runner = stopMCPStore{f.ss, rows}, stopMCPRunner{f.sr, sbx}
	return rows, sbx
}

// wantMCPEndedPaused: the server's row is stopped with cause paused, its sandbox is gone, and its end row is written.
func wantMCPEndedPaused(t *testing.T, f *stopFixture, rows *mcpRowsMem, sbx *mcpSandboxerFake) {
	t.Helper()
	if row := rows.get(0); row.State != store.MCPSandboxStopped || row.LastCause != mcpEndPaused || sbx.left() != 0 {
		t.Fatalf("row %s (%q), %d sandboxes left; want stopped with cause %q and none left", row.State, row.LastCause, sbx.left(), mcpEndPaused)
	}
	if ev := f.audit.eventsFor(f.run.ID, "run.mcp_sandbox.end"); len(ev) != 1 || leaseAuditData(t, ev[0])["cause"] != mcpEndPaused {
		t.Fatalf("run.mcp_sandbox.end rows %+v, want one with cause %q", ev, mcpEndPaused)
	}
}

// TestPauseStopEndsMCPServers: a stopped pause ends the run's MCP servers after the agent's sandbox and before the
// record's clear, and a settle of a stop a crash left after its mark ends them too.
func TestPauseStopEndsMCPServers(t *testing.T) {
	f := newStopFixture(t)
	rows, sbx := f.withMCPServer()
	f.stop(t)
	calls := f.log.snapshot()
	if e, k, c := indexOf(calls, "end"), indexOf(calls, "mcp-kill"), indexOf(calls, "clear-intent"); e < 0 || k < e || c < k {
		t.Fatalf("calls %v: want end, mcp-kill, clear-intent in order", calls)
	}
	wantMCPEndedPaused(t, f, rows, sbx)

	g := newStopFixture(t)
	rows, sbx = g.withMCPServer()
	at := microNow()
	g.ss.setRow(&at, types.PauseStopped, true)
	g.ss.settles[g.run.ID] = time.Now().Add(-time.Hour)
	if !g.srv.settlePause(context.Background(), g.sr, g.run.ID) {
		t.Fatal("settle of a stopped row after a crash did not settle")
	}
	wantMCPEndedPaused(t, g, rows, sbx)
}

// TestRevokeAtPause_RevokesMCPTokens: a stopped pause revokes the current and the previous token of each of the
// run's MCP servers beside the agent's lineage, so a Restart after Resume cannot serve a token from before the pause
// as its row's previous one, and a server whose kill did not land cannot renew. A failed MCP token revoke alone is
// returned, and the receipt stays unrecorded, so the next call retries it.
func TestRevokeAtPause_RevokesMCPTokens(t *testing.T) {
	f := newRevokeFixture(t)
	rows, _ := f.withMCPServer()
	rows.mu.Lock()
	rows.rows[0].PrevCPTokenJTI = "prev-files"
	rows.mu.Unlock()
	jti, prev := f.ep.jti, f.ep.prev // the lineage before the stop: its cut moves the run to the cut marker
	f.stop(t)
	for _, j := range []string{"jti-files", "prev-files", jti, prev} {
		if !slices.Contains(f.idp.jtis, j) {
			t.Errorf("single-token revokes %v lack %s", f.idp.jtis, j)
		}
	}
	if f.idp.runWide != 0 {
		t.Errorf("run-wide revokes %d, want none", f.idp.runWide)
	}

	g := newRevokeFixture(t)
	g.withMCPServer()
	g.idp.failJTI, g.idp.failErr = "jti-files", errors.New("provider down") // the lineage's own revokes succeed
	lctx, unlock, err := g.srv.lockRunOp(context.Background(), g.run.ID)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	at := microNow()
	g.ss.setRow(&at, types.PauseStopped, true)
	gen := pauseGen(types.AgentRun{PausedAt: &at})
	if _, err := g.srv.revokeAtPause(lctx, g.run.ID, gen); err == nil || !strings.Contains(err.Error(), "revoke MCP server files token jti-files") {
		t.Fatalf("revokeAtPause with the provider down = %v, want the MCP token's revoke failure returned", err)
	}
	if _, complete, err := g.ep.PauseRevokeFor(context.Background(), g.run.ID, gen); err != nil || complete {
		t.Fatalf("receipt after the failed revoke: complete %v, err %v; want it left unrecorded so the next call retries", complete, err)
	}
}
