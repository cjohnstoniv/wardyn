// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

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

// wantMCPStopUnconfirmed: a stopped pause whose MCP server is not confirmed gone answers that the stop is not
// confirmed, keeps the row stopped and its record pending, still revokes the run's credentials, and writes one
// failure row that says why.
func wantMCPStopUnconfirmed(t *testing.T, f *revokeFixture) {
	t.Helper()
	if w := f.post(t, "pause", `{"stop":true}`); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), reasonRunPauseStopUnconfirmed) {
		t.Fatalf("pause --stop = %d %s, want 409 %s", w.Code, w.Body.String(), reasonRunPauseStopUnconfirmed)
	}
	if _, reason, owed := f.ss.row(); reason != types.PauseStopped || !owed {
		t.Fatalf("after the stop: reason %q owed %v, want stopped with its start owed", reason, owed)
	}
	if !f.ss.owing() || f.log.has("clear-intent") {
		t.Fatalf("calls %v: the record was cleared with an MCP server not confirmed gone", f.log.snapshot())
	}
	if !f.log.has("revoke:cut") || !slices.Contains(f.idp.jtis, "jti-files") {
		t.Fatalf("calls %v, token revokes %v: the credential revoke did not run", f.log.snapshot(), f.idp.jtis)
	}
	ev := f.audit.eventsFor(f.run.ID, "run.pause")
	if len(ev) != 1 || ev[0].Outcome != "failure" || leaseAuditData(t, ev[0])["error"] != "mcp_servers_unconfirmed" {
		t.Fatalf("run.pause rows %+v, want one mcp_servers_unconfirmed failure", ev)
	}
	if _, ok := f.pauseRevokeData(t).(map[string]any); !ok {
		t.Fatalf("run.pause revoke = %v, want the revoke's receipt", f.pauseRevokeData(t))
	}
}

// wantResumeRefusedStartsNothing: Resume of a stop whose MCP servers are not confirmed gone is refused before its
// claim, so neither the agent nor any MCP server is started, and the record stays.
func wantResumeRefusedStartsNothing(t *testing.T, f *stopFixture, sbx *mcpSandboxerFake) {
	t.Helper()
	if w := f.post(t, "resume", ""); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), reasonRunResumeStopUnconfirmed) {
		t.Fatalf("resume = %d %s, want 409 %s", w.Code, w.Body.String(), reasonRunResumeStopUnconfirmed)
	}
	if f.log.has("resuming") || len(f.sr.starts()) != 0 || len(f.rr.replaced) != 0 || sbx.count("create") != 0 || sbx.count("start") != 0 {
		t.Fatalf("calls %v, MCP calls %v, starts %v: Resume started something while an MCP server is not confirmed gone",
			f.log.snapshot(), sbx.calls, f.sr.starts())
	}
	if !f.ss.owing() {
		t.Fatal("the record was cleared by a refused Resume")
	}
}

// wantSettledAfterRetry: the pause sweep's pass, once the kill works, ends the server and settles the stop.
func wantSettledAfterRetry(t *testing.T, f *stopFixture, rows *mcpRowsMem, sbx *mcpSandboxerFake) {
	t.Helper()
	f.srv.settlePauses(context.Background(), f.sr)
	if f.ss.owing() {
		t.Fatal("the record is still pending after a pass whose kill worked")
	}
	if row := rows.get(0); row.State != store.MCPSandboxStopped || row.LastCause != mcpEndPaused || sbx.left() != 0 {
		t.Fatalf("row %s (%q), %d sandboxes left; want stopped with cause %q and none left", row.State, row.LastCause, sbx.left(), mcpEndPaused)
	}
	if ev := f.audit.eventsFor(f.run.ID, "run.mcp_sandbox.end"); len(ev) == 0 || ev[len(ev)-1].Outcome != "success" {
		t.Fatalf("run.mcp_sandbox.end rows %+v, want the last a success", ev)
	}
}

// TestPauseStop_MCPKillFailedStaysUnconfirmed: a stopped pause whose MCP server's kill fails is not confirmed: the
// record stays, the revoke runs, Resume starts nothing, and the sweep's pass after the kill works settles it.
func TestPauseStop_MCPKillFailedStaysUnconfirmed(t *testing.T) {
	f := newRevokeFixture(t)
	rows, sbx := f.withMCPServer()
	sbx.mu.Lock()
	sbx.killErr = errors.New("runtime down")
	sbx.mu.Unlock()
	wantMCPStopUnconfirmed(t, f)
	if row := rows.get(0); row.State != store.MCPSandboxFailed || sbx.left() != 1 {
		t.Fatalf("row %s, %d sandboxes left; want failed with its sandbox held", row.State, sbx.left())
	}
	wantResumeRefusedStartsNothing(t, f.stopFixture, sbx)
	sbx.mu.Lock()
	sbx.killErr = nil
	sbx.mu.Unlock()
	wantSettledAfterRetry(t, f.stopFixture, rows, sbx)
}

// listFailsAtEnd is stopMCPRunner whose agent's end, while armed, makes the MCP rows unreadable, so the end of the
// servers falls back to the kill by listing; that kill gives the rows back and fails with killAllErr.
type listFailsAtEnd struct {
	stopMCPRunner
	rows       *mcpRowsMem
	armed      bool
	killAllErr error
	killAlls   int
}

func (r *listFailsAtEnd) EndSandbox(ctx context.Context, ref string) error {
	if r.armed {
		r.rows.mu.Lock()
		r.rows.listErr = errors.New("store down")
		r.rows.mu.Unlock()
	}
	return r.stopMCPRunner.EndSandbox(ctx, ref)
}

func (r *listFailsAtEnd) KillRunMCPSandboxes(ctx context.Context, id uuid.UUID) error {
	r.rows.mu.Lock()
	r.rows.listErr = nil // the revoke after it reads the rows again
	r.rows.mu.Unlock()
	r.killAlls++
	if r.killAllErr != nil {
		return r.killAllErr
	}
	return r.stopMCPRunner.KillRunMCPSandboxes(ctx, id)
}

// TestPauseStop_MCPKillByListingFailedStaysUnconfirmed: when the MCP rows cannot be read and the kill by listing
// fails too, the stop is not confirmed in the same way, and the pass after the rows read again settles it.
func TestPauseStop_MCPKillByListingFailedStaysUnconfirmed(t *testing.T) {
	f := newRevokeFixture(t)
	rows, sbx := f.withMCPServer()
	lr := &listFailsAtEnd{stopMCPRunner: f.srv.cfg.Runner.(stopMCPRunner), rows: rows, armed: true, killAllErr: errors.New("runtime down")}
	f.srv.cfg.Runner = lr
	wantMCPStopUnconfirmed(t, f)
	if lr.killAlls != 1 || sbx.left() != 1 {
		t.Fatalf("kills by listing %d, %d sandboxes left; want one failed kill and the sandbox held", lr.killAlls, sbx.left())
	}
	wantResumeRefusedStartsNothing(t, f.stopFixture, sbx)
	lr.armed = false
	wantSettledAfterRetry(t, f.stopFixture, rows, sbx)
}
