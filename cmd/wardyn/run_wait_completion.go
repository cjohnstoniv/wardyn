// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
	sdk "github.com/cjohnstoniv/wardyn/pkg/client"
)

// completionWait bounds how long --wait reads a FAILED run's audit trail for its run.complete row, requests
// included (var for tests). The run's event stream can announce the terminal state before that row is written, a run
// ended by an older writer carries no exit_code of its own, and the row can land later than one poll.
var completionWait = 30 * time.Second

// completionKind is what a read of a run's run.complete audit rows says about the agent's exit.
type completionKind int

const (
	completionAbsent     completionKind = iota // the read worked and there is no run.complete row yet
	completionUnreadable                       // the read failed or was cut: nothing is known
	completionNoAgent                          // a row that says exec_started:false: the agent never started
	completionNoExit                           // a row with no exit of the agent's own: none recorded, a driver's negative stand-in, or a lost kernel policy
	completionCode                             // the agent's own exit code
)

// kernelEnforceLostReason tags a run.complete row whose exit_code is Wardyn's own code for a lost kernel policy.
const kernelEnforceLostReason = "kernel_enforce_lost"

// missing is the clause of the FAILED error for a run with no agent exit code.
func (k completionKind) missing() string {
	switch k {
	case completionAbsent:
		return "no agent exit code recorded: its run.complete audit row did not appear while waiting for it"
	case completionUnreadable:
		return "no agent exit code recorded: its run.complete audit row could not be read"
	case completionNoAgent:
		return "no agent exit code recorded: the agent never started"
	}
	return "no agent exit code recorded"
}

// completionOf reads the run.complete rows of a run. Action-prefix filtered, not the whole trail: see the server's
// per-run page cap (internal/api/audit.go's auditPerRunDefaultLimit, seq ASC), which drops the newest event, and
// run.complete is the newest there is. A row with the agent's own code wins over one without; a row that says the
// agent never started wins over one that is merely without an exit. The Action re-check stays, to keep this correct
// against a wardynd too old to know the filter.
func completionOf(ctx context.Context, c *sdk.Client, runID uuid.UUID) (code int, kind completionKind) {
	events, _, err := c.AuditEventsPage(ctx, runID, sdk.AuditFilter{ActionPrefix: "run.complete"})
	if err != nil {
		return 0, completionUnreadable
	}
	kind = completionAbsent
	for _, e := range events {
		if e.Action != "run.complete" {
			continue
		}
		var d struct {
			ExitCode    *int   `json:"exit_code"`
			ExecStarted *bool  `json:"exec_started"`
			Reason      string `json:"reason"`
		}
		_ = json.Unmarshal(e.Data, &d)
		switch {
		case d.ExecStarted != nil && !*d.ExecStarted:
			if kind != completionCode {
				kind = completionNoAgent
			}
		case d.ExitCode == nil || *d.ExitCode < 0 || d.Reason == kernelEnforceLostReason:
			if kind == completionAbsent {
				kind = completionNoExit
			}
		default:
			code, kind = *d.ExitCode, completionCode
		}
	}
	return code, kind
}

// agentNeverExecd reports whether the run's own record proves its agent was never started, so no run.complete row with
// an exit will come: a task run on this server's own container runtime whose dispatch never recorded an exec id. That
// is the server's rule for a stranded run (agentNotStarted, internal/api/run_exec.go), and a create or dispatch failure
// (an image that cannot be pulled) leaves exactly this and writes no run.complete row. A run on a runner or a VM is not
// judged by it, as the server does not judge them by it.
func agentNeverExecd(run types.AgentRun) bool {
	return !run.Interactive && run.Task != "" && run.AgentExecID == "" && run.RunnerID == nil && !run.MachineKind.IsVM()
}

// exitOf is the agent's exit code for a run that has reached a terminal state and what is known about it. The run's
// own exit_code is read first: the write that ends the run stores it. Without it a non-FAILED run is read once. A FAILED
// run is read through one completion window, the earlier of the wait's deadline and completionWait, that bounds the
// first read and every retry: a row that says the agent never started, or has no exit of its own, ends it at once,
// and an absent row or an unreadable trail is read again every poll until the window ends. A run whose own record
// proves its agent never started (agentNeverExecd) ends it at once, with no read. No server version decides this: a run
// ended by an older writer has no exit_code whatever the responding server is.
func exitOf(waitCtx context.Context, c *sdk.Client, runID uuid.UUID, run types.AgentRun) (int, completionKind) {
	if run.ExitCode != nil {
		return *run.ExitCode, completionCode
	}
	if run.State != types.RunFailed {
		return completionOf(waitCtx, c, runID)
	}
	if agentNeverExecd(run) {
		return 0, completionNoAgent
	}
	ctx, cancel := context.WithTimeout(waitCtx, completionWait)
	defer cancel()
	for {
		code, kind := completionOf(ctx, c, runID)
		if kind != completionAbsent && kind != completionUnreadable {
			return code, kind
		}
		select {
		case <-ctx.Done():
			return code, kind
		case <-time.After(waitPollInterval):
		}
	}
}
