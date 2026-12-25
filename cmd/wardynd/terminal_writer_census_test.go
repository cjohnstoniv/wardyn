// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// terminalRunStates is the set whose arrival can strand a PENDING approval. A
// run that reaches any of them has an agent that is gone, so every question it
// asked a human is one nobody can answer any more.
var terminalRunStates = map[string]bool{
	"RunKilled": true, "RunCompleted": true, "RunFailed": true, "RunStopped": true,
}

// terminalWriterCensus is the FROZEN list of functions that move a run into a
// terminal state, and what each one does about the approvals it strands.
//
// It is frozen because the first version of B4's cascade was written against a
// census taken by hand and got it wrong: it claimed "the terminal transitions
// that CAN strand an approval are finalizeRunTail's and handleKillRun's", and
// missed lifecycleStopper.StopRun — the idle reaper, in a different package,
// the ONLY writer of STOPPED, and the writer MOST likely to have an approval to
// strand (an idle-stopped run is typically idle because its agent is parked on
// a wait_for_review hold). The consequence was a live hole, not a stale comment:
// terminalCancelReason's RunStopped arm was unreachable, AUDIT-ACTIONS.md
// documented a reason nothing emitted, and the stranded approval stayed
// decidable for 24h — long enough for an `always` approve to be replayed into
// the workspace allowlist for a sandbox that no longer existed.
//
// A new writer added anywhere in internal/api or cmd/wardynd reds this test,
// which is the point: the author must say which treatment it gets before the
// transition can ship.
var terminalWriterCensus = map[string]string{
	// (1) Everything that routes through the shared terminal tail
	// (finalizeRunTail, which calls cancelRunApprovals). Each wins its own CAS
	// and hands off, so they are one treatment.
	"startCompletionWatcher":   "CASes, then finalizeRunTail",
	"reclaimProbeRun":          "CASes, then finalizeRunTail",
	"finalizeUndispatchedRuns": "reconcileFinalizeStranded -> finalizeRunTail",
	"sweepRunWatchers":         "reconcileFinalize -> finalizeRunTail",
	"endGatedStart":            "casRunStateStranded (STARTING to FAILED, held to the sweep's snapshot under the run's lock), then finalizeRunTail",
	"reconcileWatch":           "reconcileFinalize -> finalizeRunTail",
	// casRunStatePrepRunning (RUNNING to FAILED only while the row says its macOS VM prep is running and still
	// carries the heartbeat the sweep's claim wrote) has one caller, failInterruptedMacPrep, which runs
	// finalizeRunTail once the write applies.
	"casRunStatePrepRunning": "failInterruptedMacPrep CASes through it, then finalizeRunTail",
	// (2) The kill switch, which deliberately does NOT route through the tail.
	// handleKillRun is the HTTP half only; the cascade is killRunCascade
	// (claimKillTransition then killTeardownTail — #122 split the CAS out of the
	// slow teardown so the login supersede could claim it synchronously and hand
	// the teardown to a detached goroutine). claimKillTransition is the writer:
	// it owns the CAS and calls cancelRunApprovals directly, right after. Both
	// killRunCascade's caller (handleKillRun) and supersedeOneLoginRun call it.
	"claimKillTransition": "CASes, then calls cancelRunApprovals directly",
	// (3) The idle reaper, in this package. Reaches the same helper through
	// api.Server.CancelTerminalRunApprovals, threaded in at boot.
	"StopRun": "calls cancelApprovals (api.Server.CancelTerminalRunApprovals)",
	// (4) The create/dispatch compensator, which is BOTH: it cascades when it is
	// handed from=RunRunning (runs_dispatch.go fails a run three times after the
	// STARTING->RUNNING CAS — the exec-less BYOI refusal, a failed `agent-run
	// --selftest`, a failed task Exec — with the sandbox and proxy sidecar up and
	// an egress approval already raisable), and skips it below RUNNING, where no
	// approval can exist yet. Both arms are pinned in internal/api. The frozen
	// claim must not read "exempt: fails a run that never reached RUNNING" —
	// that is false at three call sites, and would let a PENDING approval sit in
	// the queue for 24h and expire as "nobody answered".
	"failRun": "failedRunEffects calls cancelRunApprovals when from==RunRunning; exempt below it (failAndRevoke and failAndRevokeNeverStarted call it)",
	// The queue's stale-lease pass (run_queue_promote.go): FailStalePromotedRun moves a promoted run from
	// PENDING to FAILED in SQL, only while its start's lease is still stale, then failedRunEffects with
	// from=RunPending. Below RUNNING no approval can exist, so it cancels none, as failAndRevoke below it.
	"failStaleStart": "FailStalePromotedRun (PENDING to FAILED, lease re-checked), then failedRunEffects; exempt below RUNNING",
	// (5) The lease (#568) and lost runs (#574): a run whose end passed, or
	// whose sandbox was lost, and could not be kept, or whose grace ran out.
	// CASes RUNNING->STOPPED or FAILED, then finalizeRunTail.
	"stopKeptRun": "CASes, then finalizeRunTail",
	// The same end taken without the run's lock once it is past due: StopKeptRunForcedIf wins the terminal
	// state (and marks the forced stop), then finalizeRunTailOrdered -> finalizeRunEffects ->
	// cancelRunApprovals. The retry of an unconfirmed stop (sweepForcedStops) writes no state.
	"forceKeptStop": "CASes (StopKeptRunForcedIf), then finalizeRunTailOrdered -> finalizeRunEffects -> cancelRunApprovals",
	// A run whose token lapsed and that cannot be kept (#574).
	"sweepLapsedRunTokens": "reconcileFinalize -> finalizeRunTail",
	// A revived run whose proxy could not be replaced and that cannot be kept
	// lost (#575).
	"reloseRun": "reconcileFinalize -> finalizeRunTail",
	// A RUNNING run whose proxy did not confirm its policy, and that cannot be
	// kept lost: its proxy or sandbox is stopped, then the run ends.
	"stopUnconfirmedProxyAt": "reconcileFinalize -> finalizeRunTail",
	// (6) The runner substrate's store methods end runs in SQL. A revoke kills
	// the runner's RUNNING runs, and revokeRunner then hands each one to
	// revokedRunKillTail, which calls cancelRunApprovals.
	"revokeRunner": "RevokeRunner kills the runs; revokedRunKillTail calls cancelRunApprovals",
	// A runner's reported exit completes or fails the run; the exit tail runs
	// finalizeRunEffects, which calls cancelRunApprovals.
	"applyRunnerExit": "AcceptRunnerExit, then RetryRunnerExitTail -> finalizeRunEffects -> cancelRunApprovals",
	// (7) A computer folder brought back while its run is live (#2982). The
	// person ends a RUNNING run, whose agent may be parked on a PENDING
	// approval, so it is not exempt. It CASes RUNNING->STOPPED, writes its own
	// audit row naming the person, then runs finalizeRunEffects, the half of
	// finalizeRunTail after the tail's system audit row, which calls
	// cancelRunApprovals. Pinned on Postgres in internal/api.
	"handleBringComputerFolderBack": "CASes, then finalizeRunEffects -> cancelRunApprovals",
}

// TestTerminalRunStateWriterCensus scans every non-test .go file in internal/api
// and cmd/wardynd for a write of a terminal run state and reports the enclosing
// function, so the census above cannot silently go stale the way its prose
// ancestor did.
func TestTerminalRunStateWriterCensus(t *testing.T) {
	root := repoRoot(t)
	found := map[string]string{} // func -> file
	for _, pkg := range []string{filepath.Join("internal", "api"), filepath.Join("cmd", "wardynd")} {
		dir := filepath.Join(root, pkg)
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("read %s: %v", dir, err)
		}
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
				continue
			}
			path := filepath.Join(dir, name)
			fset := token.NewFileSet()
			file, perr := parser.ParseFile(fset, path, nil, 0)
			if perr != nil {
				t.Fatalf("parse %s: %v", path, perr)
			}
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok {
					continue
				}
				ast.Inspect(fn, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok || !writesTerminalState(call) {
						return true
					}
					found[fn.Name.Name] = filepath.Join(pkg, name)
					return true
				})
			}
		}
	}
	if len(found) == 0 {
		t.Fatal("no terminal run-state writer found at all — this guard has lost its anchor, re-derive it")
	}
	for fn, file := range found {
		if _, ok := terminalWriterCensus[fn]; !ok {
			t.Errorf("%s (%s) writes a terminal run state and is NOT in terminalWriterCensus.\n"+
				"Every terminal transition strands the run's PENDING approvals: either call the shared "+
				"cascade (finalizeRunTail / cancelRunApprovals / api.Server.CancelTerminalRunApprovals), "+
				"or add an entry here saying why it is exempt.", fn, file)
		}
	}
	for fn := range terminalWriterCensus {
		if _, ok := found[fn]; !ok {
			t.Errorf("terminalWriterCensus lists %q, which no longer writes a terminal run state — "+
				"drop the entry so the census stays a census", fn)
		}
	}
}

// writesTerminalState reports whether call is a run-state write whose TARGET is
// one of the terminal states — the three primitives every transition goes
// through (internal/api's casRunState and casRunStateHeld, its bounded twin for a holder of the run's lock
// (run_held_store.go), casRunStateEnding (run_unstarted_end.go, the CAS failAndRevoke calls), its StopKeptRunIf and StopKeptRunForcedIf
// siblings for a kept run's atomic-mark CAS (F04) and its forced end, and the reaper's guarded UpdateRunStateIfIdle)
// — or a finalize helper handed a terminal state — or one of the store methods
// that end runs themselves (RevokeRunner, AcceptRunnerExit, FailStalePromotedRun).
func writesTerminalState(call *ast.CallExpr) bool {
	name := ""
	switch fn := call.Fun.(type) {
	case *ast.Ident:
		name = fn.Name
	case *ast.SelectorExpr:
		name = fn.Sel.Name
	}
	switch name {
	case "RevokeRunner", "AcceptRunnerExit", "FailStalePromotedRun":
		// Store methods that end runs in SQL, with the terminal state inside the
		// statement rather than in an argument.
		return true
	case "casRunState", "casRunStateHeld", "casRunStateEnding", "StopKeptRunIf", "StopKeptRunForcedIf", "UpdateRunStateIfIdle", "reconcileFinalize", "reconcileFinalizeHint", "reconcileFinalizeStranded", "casRunStateStranded":
	default:
		return false
	}
	for _, arg := range call.Args {
		if namesTerminalState(arg) {
			return true
		}
	}
	return false
}

// namesTerminalState reports whether expr is a types.RunX terminal constant, or
// a plain identifier bound to one (reconcile.go's `final`, the watcher's
// `terminal` — both start at types.RunFailed/RunCompleted).
func namesTerminalState(expr ast.Expr) bool {
	switch e := expr.(type) {
	case *ast.SelectorExpr:
		return terminalRunStates[e.Sel.Name]
	case *ast.Ident:
		return e.Name == "terminal" || e.Name == "final"
	}
	return false
}

// TestIdleReaperIsWiredToTheApprovalCascade pins the WIRING the census above can
// only see the shape of: the reaper's stopper really is handed
// api.Server.CancelTerminalRunApprovals at boot. Without it the third writer
// compiles, runs, and cancels nothing — which is exactly the state this lane
// found it in.
func TestIdleReaperIsWiredToTheApprovalCascade(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(repoRoot(t), "cmd", "wardynd", "boot_serve.go"))
	if err != nil {
		t.Fatalf("read boot_serve.go: %v", err)
	}
	if !strings.Contains(string(b), "cancelApprovals: srv.CancelTerminalRunApprovals") {
		t.Error("startBackgroundWorkers no longer hands lifecycleStopper the approval cascade — " +
			"an idle-stopped run's PENDING approvals go back to sitting in the queue until the 24h sweeper")
	}
}
