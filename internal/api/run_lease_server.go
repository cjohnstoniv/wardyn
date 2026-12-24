// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"sync"
	"sync/atomic"
	"time"
)

// RunLeaseConfig is the run lease's part of Config (run_lease.go), embedded so
// its fields read as Config's own.
type RunLeaseConfig struct {
	// EndedRunGrace mirrors WARDYN_ENDED_RUN_GRACE: how long a run its lease
	// ended keeps its files (stopped, no network) before it is torn down. 0
	// tears a run down at its end.
	EndedRunGrace time.Duration
	// RunMaxAge mirrors WARDYN_RUN_MAX_AGE: the deployment's maximum run lifetime,
	// a lifetime source for every new run's end and lifetime_cap_at (#1319). 0 is
	// off.
	RunMaxAge time.Duration
	// LapseMassSharePct is the share, in percent of the server's own runs, whose lapse inside 30 minutes marks an
	// outage (rule M's mass-lapse condition, WARDYN_LAPSE_MASS_SHARE). 0 is read as 25.
	LapseMassSharePct int
	// LapseMassMin is the fewest lapsed runs that can mark an outage (WARDYN_LAPSE_MASS_MIN). 0 is read as 5.
	LapseMassMin int
	// OrphanSweepHold mirrors WARDYN_ORPHAN_SWEEP_HOLD: how long the orphan sweep keeps a server Docker sandbox that
	// has no run row, stopped with no network, before it removes it. 0 is off.
	OrphanSweepHold time.Duration
}

// runLeaseState is the run lease's part of Server, embedded so its fields read
// as Server's own.
type runLeaseState struct {
	// leaseEnded holds, per kept run whose broker credentials this process has
	// revoked or tried to (revokeKeptRunBroker), how many tries in a row failed:
	// 0 once revoked. The lease sweep's re-assert so revokes once per process,
	// and retries a failure leaseRevokeTries times in all. Pruned by the sweep.
	leaseEnded sync.Map
	// containmentFailed holds the id of every kept run whose unresolved
	// containment this process has audited (run_lease.go, #1060), so a stop
	// that keeps failing is audited once per process, not every pass. Cleared
	// on resolution and pruned by the sweep.
	containmentFailed sync.Map
	// containmentPending holds the id of every kept run whose re-asserted stop
	// last answered runner.ErrPendingOnRunner (run_lease.go, #3703), so the
	// warning is logged once while the runner is offline, not every pass.
	// Cleared on any other answer and pruned by the sweep.
	containmentPending sync.Map
	// renewalRefused holds, per service run, the reason its lease renewal was last refused
	// and when this process audited it (run_service_lease.go), so a renewal refused the same
	// way every pass writes one row an hour, not one a minute. Cleared on a renewal and
	// pruned by the sweep.
	renewalRefused sync.Map
	// reviving holds the id of every run a revive is replacing the proxy of
	// in this process (run_revive.go), so two revives of one run cannot race
	// each other's remove-and-create of the same sidecar.
	reviving sync.Map
	// liveRevived holds when this process last started replacing each live
	// run's proxy (run_revive.go, #1005), so a revive of a live run is bounded
	// to one per reviveLiveEvery. An entry drops itself once it has lapsed.
	liveRevived sync.Map
	// lostCuts holds, per run this process cut on a lost path (stopLostSandboxAt), the policy generation the
	// cut acted for, so the MCP restart watcher and the Restart route create nothing for a run cut under a
	// lost mark that could not be written. Cleared by a revive that succeeded and by the run's end.
	lostCuts sync.Map
	// mcpWatching holds the id of every run whose MCP watcher runs in this process (run_mcp_sandbox_restart.go),
	// so a re-arm starts no second one. Cleared when the watcher ends.
	mcpWatching sync.Map
	// mcpRowsUnreadAudited holds the id of every run whose MCP rows an end could not read and whose failure row this
	// process wrote (endRunMCPSandboxes), so a stopped pause that retries every pass writes one, not one a pass.
	// Cleared by the next end that reads them.
	mcpRowsUnreadAudited sync.Map
	// lapseHoldOpen is whether this replica has an open outage episode: the lapse sweep has written its
	// run.lapse_sweep.hold row and no later pass has closed the episode (run_lapse_class.go).
	lapseHoldOpen atomic.Bool
	// orphanFirstSeen holds, per run id with no run row, when this process's orphan sweep first saw its sandbox
	// (reconcile.go): the hold counts from it. Pruned by each sweep that read every row.
	orphanFirstSeen sync.Map
}
