// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// destructiveRunnerCalls are the runner methods that stop or cut what a run's sandbox runs. A reference to one, a
// call or a method value handed on, is a site of the census.
var destructiveRunnerCalls = map[string]bool{
	"StopSandbox": true, "StopProxy": true, "KillSandbox": true, "EndSandbox": true,
	"FenceProxy": true, "StopProxyAt": true, "EndSandboxAt": true, "StopLostProxyAt": true,
	"KillMCPSandbox": true, "KillRunMCPSandboxes": true,
}

// cutHelperCalls are the runner's cut helpers (internal/runner/mcp_sandbox.go), each made over one of those
// methods: a reference to one is a site of its method, so a call moved into a helper keeps its row and guard.
var cutHelperCalls = map[string]string{
	"CutEgress": "StopProxy", "CutEgressAt": "StopProxyAt", "FenceEgress": "FenceProxy",
	"EndSandboxCut": "EndSandbox", "EndSandboxCutAt": "EndSandboxAt", "CutLostEgressAt": "StopLostProxyAt",
}

// destructiveWrappers are the functions that make one of those calls for their caller. A reference to one is a site
// of the census too, so a new caller of a wrapper must be listed with its guard, as a new direct call must.
var destructiveWrappers = map[string]bool{
	"stopSandboxOrAudit": true, "stopLostSandbox": true, "endSandbox": true, "cutAgent": true, "finalizeRunEffects": true,
	"endRunMCPSandboxes": true, "endMCPSandbox": true,
}

// destructiveSite is one function's references to one destructive call. "teardown" is a call of a teardown verb
// handed in as a func value (teardownOrAudit's, through teardownUnlessLost and boundedTeardown).
type destructiveSite struct{ file, fn, call string }

type destructiveRow struct {
	n     int
	guard string
}

// The guards a site may name. A site with none names the Known issues lines that tell users, as "unguarded: "
// and the lines' short names.
const (
	guardChecked        = "lockLost/holdPassed checked"    // the lock's loss (and, under an end hold, its deadline) is asked just before the call, by lockLost and holdPassed or by the hold context's own Err
	guardHeldReread     = "under a held lock with re-read" // the run's lock is held and the run read again under it
	guardFenced         = "generation-fenced"              // the runner refuses a call for an older proxy generation
	guardNotReplaceable = "not replaceable"                // the kill path, or a ref no revive can take (a terminal run)
	// guardMCPOnly is a call that ends only a run's MCP servers, never its agent or its proxy, and is not fenced: a
	// slower attempt, or one that lands after its lock was lost, may end a newer revive's servers by name, which
	// costs their availability (the relay answers -32002) and never widens what anything can reach.
	guardMCPOnly = "MCP servers only, unfenced: availability only"
)

// mcpOnlyCalls are the calls guardMCPOnly may label: each ends a run's MCP servers and nothing else.
var mcpOnlyCalls = map[string]bool{"KillMCPSandbox": true, "KillRunMCPSandboxes": true, "endRunMCPSandboxes": true, "endMCPSandbox": true}

// destructiveKnownIssues are the Known issues lines an unguarded site may name, by a short name, with each line's
// first words.
var destructiveKnownIssues = map[string]string{
	"a slower attempt after a lost lock":                  "After a lost database lock, a slower attempt can still stop a newer revive's proxy or sandbox",
	"a failing headless revive or edit after a lost lock": "If a headless run that is not on a laptop runner loses its database lock while a revive or live egress edit of it is failing",
	"a stop after an unwritten lost mark":                 "If a run's lost mark cannot be written after its database lock was lost, the server tries to stop its proxy anyway",
	"a delayed end after a lost lock":                     "A delayed end whose lock was lost can also remove a sandbox that another server was keeping to copy changes back",
}

// destructiveCallCensus is every destructive runner call in internal/api and cmd/wardynd, frozen: a new one fails
// TestRunnerDestructiveCallCensus until it is listed with its guard, and a row moved to a stronger guard needs only
// its edit here.
var destructiveCallCensus = map[destructiveSite]destructiveRow{
	// The orphan sweep of a terminal run, under its lock, through teardownOrAudit.
	{"internal/api/reconcile.go", "Server.reconcileOrphanedRun", "KillSandbox"}: {2, guardNotReplaceable},
	{"internal/api/reconcile.go", "Server.reconcileOrphanedRun", "StopSandbox"}: {1, guardNotReplaceable},
	// The cut of an ended run's agent (refused for a run that is not terminal), and its proxy-stop fallback.
	{"internal/api/run_agent_cut.go", "Server.cutAgent", "FenceProxy"}:     {2, guardNotReplaceable},
	{"internal/api/run_agent_cut.go", "Server.stopProxyOnly", "StopProxy"}: {1, guardNotReplaceable},
	// A RUNNING run's quiesce before its pass back: under the end's held lock, the run read under it.
	{"internal/api/run_computer_folder.go", "Server.quiesceKeptSandbox", "StopProxy"}: {1, guardHeldReread},
	// The containment loop's stop of an ended run: the lock's loss is asked inside the call's own step.
	{"internal/api/run_contain_d1.go", "Server.d1Stop", "StopSandbox"}: {1, guardChecked},
	// The sign-in sweep's retry of a KILLED run's failed teardown (a stuck sign-in's kill owed, signinKillOwed).
	{"internal/api/run_desktop_signin_sweep.go", "Server.sweepOneDesktopSignin", "KillSandbox"}: {1, guardNotReplaceable},
	// The lease sweep's re-stop of a kept run on every pass (leaseRun), and an ended lost run's (stopLostSandbox):
	// the lock taken and the run re-read can be lost after.
	{"internal/api/run_lease.go", "Server.endSandbox", "EndSandbox"}: {1, "unguarded: a slower attempt after a lost lock"},
	// The unfenced lost-run stops: a failed revive or edit (endUnconfirmedRun's callers, reloseRun), the fence-0
	// sweeps (sweepLapsedRunTokens, keepRebootedRun, the gone-runner end), the lease sweep's re-stop; and the stop
	// after a lost mark that could not be written (loseWriteFailed).
	{"internal/api/run_lost.go", "Server.stopLostSandbox", "StopProxy"}: {1, "unguarded: a slower attempt after a lost lock, a stop after an unwritten lost mark"},
	// A server-cluster run's lost-run stop at generation 0 can stop a just-revived proxy; it fails closed: the agent
	// is kept with no network.
	{"internal/api/run_lost.go", "Server.stopLostSandbox", "StopLostProxyAt"}: {1, "unguarded: a slower attempt after a lost lock, a stop after an unwritten lost mark"},
	// The lost-run stops that name a policy generation: the runner refuses a call for an older proxy generation.
	{"internal/api/run_lost_at_gen.go", "Server.stopLostSandboxAtSuperseded", "StopProxyAt"}:     {1, guardFenced},
	{"internal/api/run_lost_at_gen.go", "Server.stopLostSandboxAtSuperseded", "StopLostProxyAt"}: {1, guardFenced},
	{"internal/api/run_lost_at_gen.go", "Server.stopLostSandboxAtSuperseded", "EndSandboxAt"}:    {1, guardFenced},
	// The headless proxy stop of a run whose revive or edit failed (stopUnconfirmedProxyAt).
	{"internal/api/run_proxy_readback.go", "Server.stopProxyOrAudit", "StopProxy"}: {1, "unguarded: a failing headless revive or edit after a lost lock"},
	// The end's stop: the lock's loss and the end hold's deadline are asked before the call, not during it.
	{"internal/api/run_terminal_effects.go", "Server.finalizeRunEffects", "StopSandbox"}: {1, "unguarded: a delayed end after a lost lock"},
	// Handed to teardownOrAudit by the lost-run stops of a failed revive or edit, and by dispatch's failures.
	{"internal/api/runs_lifecycle.go", "Server.stopSandboxOrAudit", "StopSandbox"}: {1, "unguarded: a slower attempt after a lost lock, a failing headless revive or edit after a lost lock"},
	// The kill.
	{"internal/api/runs_lifecycle.go", "Server.killTeardownTail", "KillSandbox"}: {1, guardNotReplaceable},
	// The kill's background confirm, under the run's lock with the run read again.
	{"internal/api/run_kill_confirm.go", "Server.tryKillConfirm", "KillSandbox"}: {1, guardHeldReread},
	// teardownOrAudit's verb, called only while the lock is not lost; boundedTeardown's wrap of it is reached only
	// through that call.
	{"internal/api/run_lock_lost.go", "teardownUnlessLost", "teardown"}: {1, guardChecked},
	{"internal/api/reconcile.go", "boundedTeardown", "teardown"}:        {1, guardChecked},
	// The idle and max-age stop: the lock's loss is asked before the call, not during it.
	{"cmd/wardynd/adapters.go", "lifecycleStopper.stop", "StopSandbox"}: {1, "unguarded: a delayed end after a lost lock"},
	// A move's removal of a sandbox it made that the run never ran on (a failed move's destination), and the move
	// sweep's of a committed move's source once the run's row names another (moveRefLive): no revive takes either ref.
	{"internal/api/run_move_exec.go", "Server.moveTeardownDestination", "KillSandbox"}: {1, guardNotReplaceable},
	{"internal/api/run_move_exec.go", "Server.sweepRunMove", "KillSandbox"}:            {1, guardNotReplaceable},
	// The end of a runner-held run whose strict outage allowance is spent, after its loss mark, and its stop where
	// the runner cannot keep an ended sandbox: as the lost-run sweeps' own stops, the mark's lock can be lost after.
	{"internal/api/run_outage_hold.go", "Server.endStrictRunnerRun", "StopSandbox"}: {1, "unguarded: a slower attempt after a lost lock"},

	// The wrappers' callers. Each carries its wrapper's guard; a caller with a stronger guard of its own may name
	// that instead.
	{"internal/api/run_kept_stop_forced.go", "Server.retryForcedStop", "stopSandboxOrAudit"}:        {1, "unguarded: a slower attempt after a lost lock, a failing headless revive or edit after a lost lock"},
	{"internal/api/run_local_folder.go", "Server.failLocalFolderRun", "stopSandboxOrAudit"}:         {1, "unguarded: a slower attempt after a lost lock, a failing headless revive or edit after a lost lock"},
	{"internal/api/run_proxy_readback.go", "Server.abortSandbox", "stopSandboxOrAudit"}:             {1, "unguarded: a slower attempt after a lost lock, a failing headless revive or edit after a lost lock"},
	{"internal/api/run_proxy_readback.go", "Server.stopTerminalSandbox", "stopSandboxOrAudit"}:      {1, "unguarded: a slower attempt after a lost lock, a failing headless revive or edit after a lost lock"},
	{"internal/api/run_proxy_readback.go", "Server.stopUnconfirmedProxyAt", "stopSandboxOrAudit"}:   {3, "unguarded: a slower attempt after a lost lock, a failing headless revive or edit after a lost lock"},
	{"internal/api/run_gated_release.go", "Server.failGatedRelease", "stopSandboxOrAudit"}:          {1, "unguarded: a slower attempt after a lost lock, a failing headless revive or edit after a lost lock"},
	{"internal/api/runs_dispatch_phases.go", "Server.advanceToRunningOrStop", "stopSandboxOrAudit"}: {1, "unguarded: a slower attempt after a lost lock, a failing headless revive or edit after a lost lock"},
	{"internal/api/run_inputs_stage.go", "Server.failRunInputStage", "stopSandboxOrAudit"}:          {1, "unguarded: a slower attempt after a lost lock, a failing headless revive or edit after a lost lock"},
	{"internal/api/runs_dispatch_byoi.go", "Server.byoiExecLessRefused", "stopSandboxOrAudit"}:      {1, "unguarded: a slower attempt after a lost lock, a failing headless revive or edit after a lost lock"},
	{"internal/api/runs_dispatch_mounts.go", "Server.abortUnrecordedSandbox", "stopSandboxOrAudit"}: {1, "unguarded: a slower attempt after a lost lock, a failing headless revive or edit after a lost lock"},
	{"internal/api/runs_dispatch_start.go", "Server.prepareMacOSInteractive", "stopSandboxOrAudit"}: {1, "unguarded: a slower attempt after a lost lock, a failing headless revive or edit after a lost lock"},
	{"internal/api/runs_dispatch_start.go", "Server.startAgentsOrIdle", "stopSandboxOrAudit"}:       {3, "unguarded: a slower attempt after a lost lock, a failing headless revive or edit after a lost lock"},
	{"internal/api/run_pod_adoption_dispatch.go", "Server.startAdopted", "stopSandboxOrAudit"}:      {1, "unguarded: a slower attempt after a lost lock, a failing headless revive or edit after a lost lock"},
	{"internal/api/run_lease.go", "Server.leaseRun", "stopLostSandbox"}:                             {1, "unguarded: a slower attempt after a lost lock, a stop after an unwritten lost mark"},
	{"internal/api/run_lost_at_gen.go", "Server.stopLostSandboxAtSuperseded", "stopLostSandbox"}:    {2, "unguarded: a slower attempt after a lost lock, a stop after an unwritten lost mark"},
	{"internal/api/run_lease.go", "Server.endRun", "endSandbox"}:                                    {1, "unguarded: a slower attempt after a lost lock"},
	{"internal/api/run_lease.go", "Server.leaseRun", "endSandbox"}:                                  {1, "unguarded: a slower attempt after a lost lock"},
	{"internal/api/run_lost.go", "Server.stopLostSandbox", "endSandbox"}:                            {1, "unguarded: a slower attempt after a lost lock"},
	{"internal/api/run_outage_hold.go", "Server.endStrictRunnerRun", "endSandbox"}:                  {1, "unguarded: a slower attempt after a lost lock"},
	// A stopped pause's end: every caller holds the run's lock and has read the run again under it. The runtime end
	// carries only the sandbox ref, so a request already delivered when the lock is lost is the risk left.
	{"internal/api/run_pause_stop.go", "Server.endStoppedSandbox", "endSandbox"}:                                     {1, guardHeldReread},
	{"internal/api/run_agent_cut.go", "Server.copyBackCut", "cutAgent"}:                                              {1, guardNotReplaceable},
	{"internal/api/run_computer_folder.go", "Server.quiesceKeptSandbox", "cutAgent"}:                                 {1, guardNotReplaceable},
	{"internal/api/run_folder_quiesce.go", "Server.quiesceRunnerRun", "cutAgent"}:                                    {1, guardNotReplaceable},
	{"internal/api/run_contain.go", "Server.containCutItem", "cutAgent"}:                                             {1, guardNotReplaceable},
	{"internal/api/run_contain_d1.go", "Server.d1LastCut", "cutAgent"}:                                               {1, guardNotReplaceable},
	{"internal/api/run_kept_stop_forced.go", "Server.forceKeptStop", "cutAgent"}:                                     {1, guardNotReplaceable},
	{"internal/api/run_kept_stop_forced.go", "Server.retryForcedStop", "cutAgent"}:                                   {1, guardNotReplaceable},
	{"internal/api/run_kept_stop_forced.go", "Server.settleUnsettledForcedFolder", "cutAgent"}:                       {1, guardNotReplaceable},
	{"internal/api/run_computer_folder_bring_back.go", "Server.handleBringComputerFolderBack", "finalizeRunEffects"}: {1, "unguarded: a delayed end after a lost lock"},
	{"internal/api/run_tail_owner.go", "Server.tailFinalize", "finalizeRunEffects"}:                                  {1, "unguarded: a delayed end after a lost lock"},
	{"internal/api/runner_exits.go", "Server.applyRunnerExit", "finalizeRunEffects"}:                                 {1, "unguarded: a delayed end after a lost lock"},
	{"internal/api/runs_lifecycle.go", "Server.finalizeRunTailOrdered", "finalizeRunEffects"}:                        {1, "unguarded: a delayed end after a lost lock"},

	// A run's MCP servers (run_mcp_sandbox*.go, run_mcp_revive.go). The two ends: endRunMCPSandboxes runs on a bound
	// of its own, so whatever its caller holds it may land after a lost lock, and endMCPSandbox is reached from it.
	{"internal/api/run_mcp_sandbox.go", "Server.endRunMCPSandboxes", "KillMCPSandbox"}:      {1, guardMCPOnly},
	{"internal/api/run_mcp_sandbox.go", "Server.endRunMCPSandboxes", "KillRunMCPSandboxes"}: {1, guardMCPOnly},
	{"internal/api/run_mcp_sandbox.go", "Server.endRunMCPSandboxes", "endMCPSandbox"}:       {1, guardMCPOnly},
	{"internal/api/run_mcp_sandbox.go", "Server.endMCPSandbox", "KillMCPSandbox"}:           {1, guardMCPOnly},
	// Dispatch's create, start and unstarted end: the run is STARTING, which no revive takes.
	{"internal/api/run_mcp_sandbox.go", "Server.createRunMCPSandboxes", "KillMCPSandbox"}:        {2, guardNotReplaceable},
	{"internal/api/run_mcp_sandbox.go", "Server.startRunMCPSandboxes", "KillMCPSandbox"}:         {3, guardNotReplaceable},
	{"internal/api/run_mcp_sandbox.go", "Server.endUnstartedMCPSandboxes", "endRunMCPSandboxes"}: {1, guardNotReplaceable},
	{"internal/api/runs_lifecycle.go", "Server.killTeardownTail", "endRunMCPSandboxes"}:          {1, guardNotReplaceable},
	{"internal/api/run_terminal_effects.go", "Server.finalizeRunEffects", "endRunMCPSandboxes"}:  {1, guardNotReplaceable},
	// The kill confirm's MCP step, under the run's lock with the run read again.
	{"internal/api/run_mcp_sandbox.go", "Server.confirmMCPSandboxesGone", "KillMCPSandbox"}: {1, guardHeldReread},
	{"internal/api/run_mcp_sandbox.go", "Server.confirmMCPSandboxesGone", "endMCPSandbox"}:  {1, guardHeldReread},
	// The watcher's pass and settle, and a restart's create, each on the run's lock's context with the run read
	// again under it.
	{"internal/api/run_mcp_sandbox_restart.go", "Server.mcpWatchPass", "KillMCPSandbox"}:      {1, guardHeldReread},
	{"internal/api/run_mcp_sandbox_restart.go", "Server.settleMCPSandbox", "KillMCPSandbox"}:  {2, guardHeldReread},
	{"internal/api/run_mcp_sandbox_restart.go", "Server.createAndStartMCP", "KillMCPSandbox"}: {3, guardHeldReread},
	{"internal/api/run_mcp_sandbox_restart.go", "Server.restartMCPSandbox", "endMCPSandbox"}:  {2, guardHeldReread},
	// A restart's and a revive's ends after their create: on a bound of their own, so they may land after a lost lock.
	{"internal/api/run_mcp_sandbox_restart.go", "Server.restartMCPSandbox", "KillMCPSandbox"}:     {6, guardMCPOnly},
	{"internal/api/run_mcp_sandbox_restart.go", "Server.restartMCPSandbox", "endRunMCPSandboxes"}: {1, guardMCPOnly},
	{"internal/api/run_mcp_revive.go", "Server.reviveMCPSandboxes", "endMCPSandbox"}:              {2, guardHeldReread},
	{"internal/api/run_mcp_revive.go", "Server.reviveMCPRow", "KillMCPSandbox"}:                   {4, guardMCPOnly},
	{"internal/api/run_mcp_revive.go", "Server.reviveMCPRow", "endMCPSandbox"}:                    {1, guardMCPOnly},
	{"internal/api/run_mcp_revive.go", "Server.reviveMCPRow", "endRunMCPSandboxes"}:               {1, guardMCPOnly},
	// A revive's fence kills the MCP sandboxes made under less than the post-quantum floor, from the rows it read before
	// the revive's success; the kill ends only an MCP server's sandbox, so it costs availability and nothing wider.
	{"internal/api/run_mcp_revive.go", "Server.fenceMCPRows", "KillMCPSandbox"}:    {1, guardMCPOnly},
	{"internal/api/run_mcp_revive.go", "Server.failMCPRecreate", "KillMCPSandbox"}: {1, guardMCPOnly},
	// A person's Stop takes no run lock: the row is stopped first, then the sandbox killed.
	{"internal/api/run_mcp_sandbox_routes.go", "Server.handleStopRunMCPServer", "KillMCPSandbox"}: {1, guardMCPOnly},
	// The lost and lease-ended paths end the run's MCP servers unfenced.
	{"internal/api/run_lease.go", "Server.endRun", "endRunMCPSandboxes"}:                            {1, guardMCPOnly},
	{"internal/api/run_lost.go", "Server.loseRunAs", "endRunMCPSandboxes"}:                          {1, guardMCPOnly},
	{"internal/api/run_policy_generation.go", "Server.reviveLostHoldRestore", "endRunMCPSandboxes"}: {1, guardMCPOnly},
	{"internal/api/run_proxy_readback.go", "Server.loseUnconfirmedRun", "endRunMCPSandboxes"}:       {1, guardMCPOnly},
	{"internal/api/run_revive_after_claim.go", "Server.containUnwrittenLoss", "endRunMCPSandboxes"}: {1, guardMCPOnly},
	// A stopped pause, and its settle, end the run's MCP servers on a bound of their own after the sandbox's end.
	{"internal/api/run_pause_stop.go", "Server.pauseStop", "endRunMCPSandboxes"}:     {1, guardMCPOnly},
	{"internal/api/run_pause_stop.go", "Server.settleStopped", "endRunMCPSandboxes"}: {1, guardMCPOnly},
}

// releaseHeldSeed's stop of a held run whose task could not be released, in dispatchRun once the readback
// confirmed: it adds no guard of its own, so it carries its wrapper's, read from stopSandboxOrAudit's row.
func init() {
	wrapper := destructiveCallCensus[destructiveSite{"internal/api/runs_lifecycle.go", "Server.stopSandboxOrAudit", "StopSandbox"}]
	destructiveCallCensus[destructiveSite{"internal/api/run_held_seed.go", "Server.releaseHeldSeed", "stopSandboxOrAudit"}] = destructiveRow{1, wrapper.guard}
}

// destructiveCallSites counts each function's destructive references in files, keyed by their path.
func destructiveCallSites(files map[string]*ast.File) map[destructiveSite]int {
	out := map[destructiveSite]int{}
	for path, f := range files {
		for _, d := range f.Decls {
			fn := "(package level)"
			if fd, ok := d.(*ast.FuncDecl); ok {
				fn = fd.Name.Name
				if fd.Recv != nil && len(fd.Recv.List) == 1 {
					t := fd.Recv.List[0].Type
					if st, ok := t.(*ast.StarExpr); ok {
						t = st.X
					}
					if id, ok := t.(*ast.Ident); ok {
						fn = id.Name + "." + fn
					}
				}
			}
			ast.Inspect(d, func(n ast.Node) bool {
				switch x := n.(type) {
				case *ast.SelectorExpr:
					name := x.Sel.Name
					if method, ok := cutHelperCalls[name]; ok {
						name = method
					}
					if destructiveRunnerCalls[name] || destructiveWrappers[name] {
						out[destructiveSite{path, fn, name}]++
					}
				case *ast.CallExpr:
					if id, ok := x.Fun.(*ast.Ident); ok && id.Name == "teardown" {
						out[destructiveSite{path, fn, "teardown"}]++
					}
				}
				return true
			})
		}
	}
	return out
}

// destructiveCensusProblems is what found and table disagree on, and every row whose guard is not one of the
// guards or names an unknown Known issues line.
func destructiveCensusProblems(found map[destructiveSite]int, table map[destructiveSite]destructiveRow) []string {
	var out []string
	for site, n := range found {
		row, ok := table[site]
		switch {
		case !ok:
			out = append(out, fmt.Sprintf("%s %s: %d unlisted %s call(s); list each with its guard", site.file, site.fn, n, site.call))
		case row.n != n:
			out = append(out, fmt.Sprintf("%s %s: %d %s call(s), the census lists %d", site.file, site.fn, n, site.call, row.n))
		}
	}
	for site, row := range table {
		if _, ok := found[site]; !ok {
			out = append(out, fmt.Sprintf("%s %s: the census lists %d %s call(s) and there are none; drop the row", site.file, site.fn, row.n, site.call))
		}
		if err := destructiveGuardProblem(row.guard); err != "" {
			out = append(out, fmt.Sprintf("%s %s %s: %s", site.file, site.fn, site.call, err))
		}
		if row.guard == guardMCPOnly && !mcpOnlyCalls[site.call] {
			out = append(out, fmt.Sprintf("%s %s %s: guard %q is for a call that ends only MCP servers", site.file, site.fn, site.call, row.guard))
		}
	}
	sort.Strings(out)
	return out
}

func destructiveGuardProblem(guard string) string {
	switch guard {
	case guardChecked, guardHeldReread, guardFenced, guardNotReplaceable, guardMCPOnly:
		return ""
	}
	ids, ok := strings.CutPrefix(guard, "unguarded: ")
	if !ok || ids == "" {
		return fmt.Sprintf("guard %q is not a guard and names no Known issues line", guard)
	}
	for _, id := range strings.Split(ids, ", ") {
		if _, known := destructiveKnownIssues[id]; !known {
			return fmt.Sprintf("guard %q names %q, which is no Known issues line", guard, id)
		}
	}
	return ""
}

// parseDestructiveTree parses the non-test files of internal/api and cmd/wardynd, and of every folder below them,
// keyed by their repo path.
func parseDestructiveTree(t *testing.T) map[string]*ast.File {
	t.Helper()
	files := map[string]*ast.File{}
	for dir, repo := range map[string]string{".": "internal/api", "../../cmd/wardynd": "cmd/wardynd"} {
		parseDestructiveDir(t, dir, repo, files)
	}
	return files
}

// parseDestructiveDir adds the non-test Go files under root, in every folder below it, to files, keyed by repo and
// their path under root. A testdata folder is skipped, as the go tool skips it.
func parseDestructiveDir(t *testing.T, root, repo string, files map[string]*ast.File) {
	t.Helper()
	fset := token.NewFileSet()
	n := 0
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case d.IsDir() && d.Name() == "testdata":
			return filepath.SkipDir
		case d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go"):
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return fmt.Errorf("parse %s: %w", path, err)
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		files[repo+"/"+filepath.ToSlash(rel)] = f
		n++
		return nil
	})
	if err != nil || n == 0 {
		t.Fatalf("no Go files under %s (%v)", root, err)
	}
}

// Every destructive runner call in internal/api and cmd/wardynd is in the frozen census with its guard, or with
// the Known issues line that says it has none; every row matches a call. A planted call no row lists is found, and
// a row naming an unknown Known issues line fails.
func TestRunnerDestructiveCallCensus(t *testing.T) {
	files := parseDestructiveTree(t)
	found := destructiveCallSites(files)
	if len(found) < 10 {
		t.Fatalf("found only %d destructive sites: the scan broke, not the tree", len(found))
	}
	for _, p := range destructiveCensusProblems(found, destructiveCallCensus) {
		t.Error(p)
	}

	t.Run("a planted unlisted call is found", func(t *testing.T) {
		const src = `package api

func (s *Server) plantedStop(ref string) {
	_ = s.cfg.Runner.StopSandbox(nil, ref)
	stop := s.cfg.Runner.KillSandbox
	_ = stop
	s.endSandbox(nil, ref)
}
`
		f, err := parser.ParseFile(token.NewFileSet(), "planted.go", src, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		withPlant := map[string]*ast.File{"internal/api/planted.go": f}
		for k, v := range files {
			withPlant[k] = v
		}
		problems := destructiveCensusProblems(destructiveCallSites(withPlant), destructiveCallCensus)
		var stop, kill, wrap bool
		for _, p := range problems {
			stop = stop || strings.Contains(p, "planted.go Server.plantedStop: 1 unlisted StopSandbox")
			kill = kill || strings.Contains(p, "planted.go Server.plantedStop: 1 unlisted KillSandbox")
			wrap = wrap || strings.Contains(p, "planted.go Server.plantedStop: 1 unlisted endSandbox")
		}
		if !stop || !kill || !wrap || len(problems) != 3 {
			t.Errorf("problems %q, want exactly the planted call, the planted method value and the planted wrapper call", problems)
		}
	})

	t.Run("a call in a folder below is found and testdata is skipped", func(t *testing.T) {
		root := t.TempDir()
		const src = `package sub

func (s *Server) nestedStop(ref string) {
	_ = s.cfg.Runner.StopSandbox(nil, ref)
}
`
		for _, name := range []string{"sub/nested.go", "testdata/planted.go"} {
			path := filepath.Join(root, filepath.FromSlash(name))
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		nested := map[string]*ast.File{}
		parseDestructiveDir(t, root, "tmp", nested)
		found := destructiveCallSites(nested)
		want := destructiveSite{"tmp/sub/nested.go", "Server.nestedStop", "StopSandbox"}
		if len(found) != 1 || found[want] != 1 {
			t.Errorf("found %v, want only %v once", found, want)
		}
	})

	t.Run("the MCP-only guard on another call fails", func(t *testing.T) {
		table := map[destructiveSite]destructiveRow{}
		for k, v := range destructiveCallCensus {
			table[k] = v
		}
		site := destructiveSite{"internal/api/run_lost.go", "Server.stopLostSandbox", "StopProxy"}
		table[site] = destructiveRow{table[site].n, guardMCPOnly}
		if problems := destructiveCensusProblems(found, table); len(problems) != 1 || !strings.Contains(problems[0], "stopLostSandbox StopProxy: guard") {
			t.Errorf("problems %q, want the one row's", problems)
		}
	})

	t.Run("an unknown Known issues line fails", func(t *testing.T) {
		for _, guard := range []string{"unguarded: no such line", "unguarded: a slower attempt after a lost lock, no such line", "unguarded: ", "trusted"} {
			table := map[destructiveSite]destructiveRow{}
			for k, v := range destructiveCallCensus {
				table[k] = v
			}
			site := destructiveSite{"internal/api/run_lost.go", "Server.stopLostSandbox", "StopProxy"}
			table[site] = destructiveRow{table[site].n, guard}
			if problems := destructiveCensusProblems(found, table); len(problems) != 1 || !strings.Contains(problems[0], "stopLostSandbox") {
				t.Errorf("guard %q: problems %q, want the one row's", guard, problems)
			}
		}
	})
}
