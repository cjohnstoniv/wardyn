// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
	sdk "github.com/cjohnstoniv/wardyn/pkg/client"
)

// completionWait bounds how long --wait reads a FAILED run's audit trail for its run.complete row, requests
// included (var for tests). The run's event stream can announce the terminal state before that row is written, a run
// ended by an older writer carries no exit_code of its own, and the row can land later than one poll.
var completionWait = 30 * time.Second

// completionWindow is the one context that bounds the reads of a run's end, the exit read and its retries: the earlier
// of the wait's deadline and completionWait. The lookup of the run's reason runs after it, on its own reasonBudget.
func completionWindow(waitCtx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(waitCtx, completionWait)
}

// completionKind is what a read of a run's run.complete audit rows says about the agent's exit.
type completionKind int

const (
	completionAbsent     completionKind = iota // the read worked and there is no run.complete row yet
	completionUnreadable                       // the read failed or was cut: nothing is known
	completionNoAgent                          // a row that says exec_started:false: the agent never started
	completionNoExit                           // a row with no exit of the agent's own: none recorded, a driver's negative stand-in, or a lost kernel policy
	completionCode                             // the agent's own exit code
)

// trackingLostHint opens the failure hint of a run whose agent started and was then stopped because its exec id could
// not be persisted (internal/api/runs_dispatch_start.go): no completion watcher ran, so no run.complete row follows.
const trackingLostHint = "the agent started but its exec id could not be persisted"

// kernelEnforceLostReason tags a run.complete row whose exit_code is Wardyn's own code for a lost kernel policy, and
// kernelEnforceUnknownReason one whose exit_code may be, because the run's kernel policy record could not be read.
const (
	kernelEnforceLostReason    = "kernel_enforce_lost"
	kernelEnforceUnknownReason = "kernel_enforce_unknown"
)

// missing is the clause of the FAILED error for a run with no agent exit code.
func (k completionKind) missing() string {
	switch k {
	case completionAbsent:
		return "no agent exit code recorded: no terminal run.complete record arrived while waiting for it"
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
//
// partial is set when a later page failed (or the window ended) after only a row that says the agent never started or
// has no exit of its own: that is weaker evidence than a read of every page could give, so the caller reads again and
// keeps it as the fallback. An exit already read stands whatever a later page does.
func completionOf(ctx context.Context, c *sdk.Client, runID uuid.UUID) (code int, kind completionKind, partial bool) {
	f := completionFold{kind: completionAbsent}
	err := auditPages(ctx, c, runID, sdk.AuditFilter{ActionPrefix: "run.complete"}, func(e types.AuditEvent) {
		if e.Action == "run.complete" {
			f.add(e)
		}
	})
	switch {
	case err == nil, f.kind == completionCode:
		return f.code, f.kind, false
	case f.kind == completionAbsent || f.kind == completionUnreadable:
		return 0, completionUnreadable, false
	}
	return f.code, f.kind, true
}

// completionFold is what the run.complete rows read so far say, folded one row at a time.
type completionFold struct {
	code int
	kind completionKind
}

// add folds one run.complete row in: see completionOf for the precedence among the kinds.
func (f *completionFold) add(e types.AuditEvent) {
	var d struct {
		ExitCode    *int   `json:"exit_code"`
		ExecStarted *bool  `json:"exec_started"`
		Reason      string `json:"reason"`
		State       string `json:"state"`
		Error       any    `json:"error"`
		Panic       any    `json:"panic"`
	}
	if json.Unmarshal(e.Data, &d) != nil { // a payload that does not decode is not a row that says there was no exit
		if f.kind == completionAbsent {
			f.kind = completionUnreadable
		}
		return
	}
	switch {
	case d.State == "" && (d.Error != nil || d.Panic != nil) && (d.ExecStarted == nil || *d.ExecStarted):
		// A diagnostic row (a watcher panic, a probe failure, a failed state write) is written without ending the
		// run, and the real completion can follow: it is unresolved, as an absent row is. Only a row that carries
		// the run's end (its state) or says the agent never started resolves the wait.
	case d.ExecStarted != nil && !*d.ExecStarted:
		if f.kind != completionCode {
			f.kind = completionNoAgent
		}
	case d.ExitCode == nil || *d.ExitCode < 0 || d.Reason == kernelEnforceLostReason || d.Reason == kernelEnforceUnknownReason:
		if f.kind == completionAbsent || f.kind == completionUnreadable {
			f.kind = completionNoExit
		}
	default:
		f.code, f.kind = *d.ExitCode, completionCode
	}
}

// auditPages hands each of a run's audit rows that filter matches to each, oldest first, page by page: a page the server marks truncated is followed,
// under the same context, so a row on a later page (a server that pages, or one that ignores the filter) is seen. It
// stops at a page that adds no row it has not seen (an empty page, or the same page again); pages that keep advancing
// are read until ctx ends, and a read that ctx cuts short while the server still has more is an error, not an end. A
// page that fails returns its error; the rows of the pages before it were already handed over.
func auditPages(ctx context.Context, c *sdk.Client, runID uuid.UUID, filter sdk.AuditFilter, each func(types.AuditEvent)) error {
	seen := map[uuid.UUID]struct{}{}
	offset := 0
	for {
		page, truncated, err := c.AuditEventsPage(ctx, runID, filter, sdk.ListOpts{Offset: offset})
		if err != nil {
			return err
		}
		fresh := 0
		for _, e := range page {
			if e.ID != uuid.Nil { // a row with no id cannot be told from another: it counts as new
				if _, dup := seen[e.ID]; dup {
					continue
				}
				seen[e.ID] = struct{}{}
			}
			fresh++
			each(e)
		}
		if !truncated || fresh == 0 {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		offset += len(page)
	}
}

// reasonBudget bounds the lookup of a failed run's reason after the completion window, from the wait's context: the
// 30 s rule is for waiting on exit evidence, not for fetching the reason (var for tests).
var reasonBudget = 5 * time.Second

// exitOf is the agent's exit code for a run that has reached a terminal state, what is known about it, and the run as
// last read. The run's own exit_code is read first: the write that ends the run stores it. Without it a non-FAILED run
// is read once. A FAILED run is read through ctx, the completion window (completionWindow: the earlier of the wait's
// deadline and completionWait), which bounds the first read and every retry: a row that says the agent never started,
// or has no exit of its own, ends it at once, and an absent row or an unreadable trail is read again every poll until
// the window ends. The run itself is read again with each poll, because the server commits FAILED before it stamps the
// hint, and a late exit_code or hint ends the wait as soon as it is seen; a hint on the snapshot given in ends it before
// any such read. A create or dispatch failure of a current server writes the row that says exec_started:false, which
// ends the wait at once; one an older server wrote has no row, and nothing on the run proves its agent never started, so
// it waits the window and then exits 1. The
// one other end is a run whose own hint says the agent started and its tracking was lost (trackingLostHint): the server
// stopped it with no watcher, so no row will come. A read the window cut short says what the last completed read said.
// No server version decides this: a run ended by an older writer has no exit_code whatever the responding server is.
func exitOf(ctx context.Context, c *sdk.Client, runID uuid.UUID, run types.AgentRun) (int, completionKind, types.AgentRun) {
	if run.ExitCode != nil {
		return *run.ExitCode, completionCode, run
	}
	if run.State != types.RunFailed {
		code, kind, _ := completionOf(ctx, c, runID)
		return code, kind, run
	}
	last := completionUnreadable // nothing has completed yet
	// weak is the weaker evidence of a read a later page cut: read again, and the fallback if the window ends.
	var weak struct {
		code int
		kind completionKind
	}
	for {
		code, kind, partial := completionOf(ctx, c, runID)
		if partial {
			weak.code, weak.kind, kind = code, kind, completionUnreadable
		}
		if kind == completionUnreadable && ctx.Err() != nil {
			kind = last // cut by the window, not unreadable in itself
		}
		last = kind
		if kind != completionAbsent && kind != completionUnreadable {
			return code, kind, run
		}
		// The snapshot already read is honoured before any read of the run is made again: that read can stall to the end
		// of the window, and a hint already seen is never given up for a snapshot that lacks it.
		if strings.HasPrefix(run.FailureHint, trackingLostHint) {
			return 0, completionNoExit, run
		}
		if again, err := c.GetRun(ctx, runID); err == nil && (again.ExitCode != nil || again.FailureHint != "") {
			run = again
		}
		if run.ExitCode != nil {
			return *run.ExitCode, completionCode, run
		}
		if strings.HasPrefix(run.FailureHint, trackingLostHint) {
			return 0, completionNoExit, run
		}
		select {
		case <-ctx.Done():
			if weak.kind != completionAbsent && (kind == completionAbsent || kind == completionUnreadable) {
				return weak.code, weak.kind, run
			}
			return code, kind, run
		case <-time.After(waitPollInterval):
		}
	}
}
