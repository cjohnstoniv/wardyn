// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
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
