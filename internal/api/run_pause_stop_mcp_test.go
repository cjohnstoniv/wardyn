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
// failure row that says why and names the unconfirmed servers, one of them containing want.
func wantMCPStopUnconfirmed(t *testing.T, f *revokeFixture, want string) {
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
	left, _ := leaseAuditData(t, ev[0])["mcp_unconfirmed"].([]any)
	if !slices.ContainsFunc(left, func(v any) bool { s, _ := v.(string); return strings.Contains(s, want) }) {
		t.Fatalf("run.pause mcp_unconfirmed = %v, want an entry naming %q", leaseAuditData(t, ev[0])["mcp_unconfirmed"], want)
	}
	if _, ok := f.pauseRevokeData(t).(map[string]any); !ok {
		t.Fatalf("run.pause revoke = %v, want the revoke's receipt", f.pauseRevokeData(t))
	}
}

// wantResumeRefusedStartsNothing: Resume of a stop whose MCP servers are not confirmed gone is refused before its
// claim, so neither the agent nor any MCP server is started, and the record stays. Its answer names the servers
// (want), and says the run can be ended to give up.
func wantResumeRefusedStartsNothing(t *testing.T, f *stopFixture, sbx *mcpSandboxerFake, want string) {
	t.Helper()
	if w := f.post(t, "resume", ""); w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), reasonRunResumeStopUnconfirmed) ||
		!strings.Contains(w.Body.String(), want) || !strings.Contains(w.Body.String(), "end the run") {
		t.Fatalf("resume = %d %s, want 409 %s naming %q and the run's end", w.Code, w.Body.String(), reasonRunResumeStopUnconfirmed, want)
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
	wantMCPStopUnconfirmed(t, f, "files (class ")
	if row := rows.get(0); row.State != store.MCPSandboxFailed || sbx.left() != 1 {
		t.Fatalf("row %s, %d sandboxes left; want failed with its sandbox held", row.State, sbx.left())
	}
	wantResumeRefusedStartsNothing(t, f.stopFixture, sbx, "files (class ")
	if n := mcpEndRows(f.stopFixture, "failure"); n != 1 {
		t.Fatalf("run.mcp_sandbox.end failure rows %d after two failed kills, want 1: only the kill that moved the row", n)
	}
	sbx.mu.Lock()
	sbx.killErr = nil
	sbx.mu.Unlock()
	wantSettledAfterRetry(t, f.stopFixture, rows, sbx)
	if got := mcpSandboxWhere("files", runner.MCPSandboxID{Executor: "exec-a"}); got != `files (executor "exec-a")` {
		t.Fatalf("a pooled server's entry = %q, want it to name its executor", got)
	}
}

// mcpEndRows is how many run.mcp_sandbox.end rows of outcome f's run has.
func mcpEndRows(f *stopFixture, outcome string) int {
	n := 0
	for _, ev := range f.audit.eventsFor(f.run.ID, "run.mcp_sandbox.end") {
		if ev.Outcome == outcome {
			n++
		}
	}
	return n
}

// listFailsAtEnd is stopMCPRunner whose agent's end, while armed, makes the MCP rows unreadable, so the end of the
// servers falls back to the kill by listing; that kill gives the rows back and answers killAllErr. It kills the run's
// sandboxes only with kills; nil without it is an orchestrator none of whose executors holds them.
type listFailsAtEnd struct {
	stopMCPRunner
	rows       *mcpRowsMem
	armed      bool
	kills      bool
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
	if r.kills && r.killAllErr == nil {
		return r.stopMCPRunner.KillRunMCPSandboxes(ctx, id)
	}
	return r.killAllErr
}

// stopWithRowsUnread is a stopped pause whose MCP rows cannot be read at its end, whose kill by listing answers
// killAllErr (killing with kills): it is not confirmed whatever that kill answered, Resume starts nothing, the two
// unread ends write one failure row, and the pass after the rows read again, whose kill by name reaches the server's
// owner, settles it.
func stopWithRowsUnread(t *testing.T, killAllErr error, kills bool) {
	t.Helper()
	f := newRevokeFixture(t)
	rows, sbx := f.withMCPServer()
	lr := &listFailsAtEnd{stopMCPRunner: f.srv.cfg.Runner.(stopMCPRunner), rows: rows, armed: true, kills: kills, killAllErr: killAllErr}
	f.srv.cfg.Runner = lr
	wantMCPStopUnconfirmed(t, f, mcpRowsUnread)
	if held := map[bool]int{false: 1, true: 0}[kills && killAllErr == nil]; lr.killAlls != 1 || sbx.left() != held {
		t.Fatalf("kills by listing %d, %d sandboxes left; want one kill by listing and %d left", lr.killAlls, sbx.left(), held)
	}
	wantResumeRefusedStartsNothing(t, f.stopFixture, sbx, "could not be read")
	if n := mcpEndRows(f.stopFixture, "failure"); lr.killAlls != 2 || n != 1 {
		t.Fatalf("kills by listing %d, failure rows %d; want two unread ends and one row", lr.killAlls, n)
	}
	lr.armed = false
	wantSettledAfterRetry(t, f.stopFixture, rows, sbx)
}

// TestPauseStop_MCPKillByListingFailedStaysUnconfirmed: unread rows and a kill by listing that fails.
func TestPauseStop_MCPKillByListingFailedStaysUnconfirmed(t *testing.T) {
	stopWithRowsUnread(t, errors.New("runtime down"), true)
}

// TestPauseStop_MCPRowsUnreadNilKillStaysUnconfirmed: unread rows and a kill by listing that answers nil because no
// executor of this server holds the run's sandboxes (one removed from the configuration, or an owner that is not
// local) are still not confirmed.
func TestPauseStop_MCPRowsUnreadNilKillStaysUnconfirmed(t *testing.T) {
	stopWithRowsUnread(t, nil, false)
}

// TestPauseStop_MCPRowsUnreadKillWorkedStaysUnconfirmed: unread rows and a kill by listing that did kill the run's
// sandboxes are still not confirmed: that kill reaches only this server's own executors.
func TestPauseStop_MCPRowsUnreadKillWorkedStaysUnconfirmed(t *testing.T) {
	stopWithRowsUnread(t, nil, true)
}

// TestPauseStop_EndUnsupportedExitedMCPUnconfirmed: a runtime that cannot end the sandbox, after a flush that saw the
// agent exit, with an MCP server whose kill fails, keeps the record and answers the MCP reason, not the runtime's.
func TestPauseStop_EndUnsupportedExitedMCPUnconfirmed(t *testing.T) {
	f := newRevokeFixture(t)
	rows, sbx := f.withMCPServer()
	f.sr.endErr = runner.ErrEndUnsupported
	sbx.mu.Lock()
	sbx.killErr = errors.New("runtime down")
	sbx.mu.Unlock()
	wantMCPStopUnconfirmed(t, f, "files (class ")
	wantResumeRefusedStartsNothing(t, f.stopFixture, sbx, "files (class ")
	sbx.mu.Lock()
	sbx.killErr = nil
	sbx.mu.Unlock()
	wantSettledAfterRetry(t, f.stopFixture, rows, sbx)
}

// TestSettleStopped_RevokesWhileMCPUnconfirmed: a settle of a stopped row a crash left, whose MCP server's kill fails,
// does not settle, still runs the pause's credential revoke, and its failing passes write one failure row.
func TestSettleStopped_RevokesWhileMCPUnconfirmed(t *testing.T) {
	f := newRevokeFixture(t)
	rows, sbx := f.withMCPServer()
	sbx.mu.Lock()
	sbx.killErr = errors.New("runtime down")
	sbx.mu.Unlock()
	at := microNow()
	f.ss.setRow(&at, types.PauseStopped, true)
	f.ss.settles[f.run.ID] = time.Now().Add(-time.Hour)
	gen := pauseGen(types.AgentRun{PausedAt: &at})
	for pass := 1; pass <= 2; pass++ {
		if f.srv.settlePause(context.Background(), f.sr, f.run.ID) {
			t.Fatalf("pass %d: a settle with its MCP server not confirmed gone settled", pass)
		}
	}
	if _, complete, err := f.ep.PauseRevokeFor(context.Background(), f.run.ID, gen); err != nil || !complete ||
		!f.log.has("revoke:cut") || !slices.Contains(f.idp.jtis, "jti-files") {
		t.Fatalf("revoke complete %v (err %v), calls %v, token revokes %v: want the settle's revoke done", complete, err, f.log.snapshot(), f.idp.jtis)
	}
	if n := mcpEndRows(f.stopFixture, "failure"); n != 1 || rows.get(0).State != store.MCPSandboxFailed {
		t.Fatalf("failure rows %d, row %s after two failing passes; want one row and the row failed", n, rows.get(0).State)
	}
	if !f.ss.owing() {
		t.Fatal("the record was cleared")
	}
}
