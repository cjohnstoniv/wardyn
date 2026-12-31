// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
	sdk "github.com/cjohnstoniv/wardyn/pkg/client"
)

// followSince is the first server release that answers a run's audit trail newest first (?order=desc), which
// `run logs --follow` reads by. An older server answers oldest first, so the follow would print the trail once and
// then nothing more.
const followSince = "0.9.4"

// logsFollowPage is how many events each read after a follow's first asks for. What a later read needs is at the
// front of the trail, newest first, and a page that is all new pages on by itself (logTail.poll), so a quiet read
// costs this many rows, not the server's default page of 1000. Zero sends no limit.
var logsFollowPage = 20

// logsMaxInterval is the longest a follow waits between reads while nothing new arrives: the wait doubles from
// --interval after each quiet read, and drops back to --interval once anything new arrives or the run has ended.
// A --interval above it is kept as it is.
var logsMaxInterval = 10 * time.Second

// logsSleep waits d, or until ctx ends; a var so a test can count the waits without taking them.
var logsSleep = func(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

// checkFollowServer refuses a follow against a server too old to answer newest first. A version it cannot read
// (a failed /healthz, a development build) does not refuse: the check explains a known gap, it does not gate.
func checkFollowServer(ctx context.Context, c *sdk.Client) error {
	raw, err := c.Healthz(ctx)
	if err != nil {
		return nil
	}
	var h struct {
		Version string `json:"version"`
	}
	if json.Unmarshal(raw, &h) != nil {
		return nil
	}
	release, _, _ := strings.Cut(h.Version, "+")
	if older(release, followSince) {
		return fmt.Errorf("the organisation runs %s, and following a run's log needs %s or later: run 'wardyn run logs --follow=false' to print what is there now", h.Version, followSince)
	}
	return nil
}

// logsPage is the paging of one read: a follow's first read takes the server's default page, every later one
// logsFollowPage.
func logsPage(later bool, offset int) sdk.ListOpts {
	if later {
		return sdk.ListOpts{Limit: logsFollowPage, Offset: offset}
	}
	return sdk.ListOpts{Offset: offset}
}

// nextLogsWait is the wait after a read: --interval when the read printed anything or the run has ended (its last
// lines are being drained), and otherwise twice the last wait, up to logsMaxInterval.
func nextLogsWait(last, interval time.Duration, fresh int, ended bool) time.Duration {
	if fresh > 0 || ended {
		return interval
	}
	return min(2*last, max(interval, logsMaxInterval))
}

// logTail follows a run's audit-event stream across repeated polls for
// runLogsCmd. What it keeps is the set of events already printed, never a
// position: a time filter misses an event the daemon stored late (a spooled
// event keeps the time it was stamped with), and an offset into the trail runs
// ahead when retention drops its oldest rows between polls and skips the next
// event for good. Each poll instead reads the trail newest first, which only
// ever gains rows at the front and loses them at the far end, and stops at the
// first event it printed before: everything past that point is older and was
// printed with it.
// It keeps the newest logTailSeenMax printed ids: the trail is read newest first and only gains rows at the front, so the newest event printed is always among them, and a long follow stays bounded.
type logTail struct {
	seen  map[uuid.UUID]bool
	order []uuid.UUID // seen's ids, oldest printed first
}

// logTailSeenMax is how many printed ids a follow keeps: the server's per-run page cap.
const logTailSeenMax = 1000

// logFetch reads one page of a run's audit trail newest first, from offset events in.
type logFetch func(offset int) (page []types.AuditEvent, truncated bool, err error)

// poll returns the events no earlier poll returned, oldest first, and marks them. A truncated page is the
// server's per-run cap (1000 events), not the end of the trail: it pages on until it reaches an event it has
// seen or the end of the trail. An event that appears on two pages because rows were appended between them is
// returned once.
func (t *logTail) poll(fetch logFetch) ([]types.AuditEvent, error) {
	if t.seen == nil {
		t.seen = map[uuid.UUID]bool{}
	}
	var fresh []types.AuditEvent // newest first
	got := map[uuid.UUID]bool{}
	for offset := 0; ; {
		page, truncated, err := fetch(offset)
		if err != nil {
			return nil, err
		}
		reached := false
		for _, e := range page {
			if t.seen[e.ID] {
				reached = true
				break
			}
			if !got[e.ID] {
				got[e.ID] = true
				fresh = append(fresh, e)
			}
		}
		if reached || !truncated || len(page) == 0 {
			break
		}
		offset += len(page)
	}
	slices.Reverse(fresh)
	for _, e := range fresh {
		t.seen[e.ID] = true
		t.order = append(t.order, e.ID)
	}
	if over := len(t.order) - logTailSeenMax; over > 0 {
		for _, id := range t.order[:over] {
			delete(t.seen, id)
		}
		t.order = slices.Clone(t.order[over:])
	}
	return fresh, nil
}

// followEnd says when a follow of a finished run stops. The run turns terminal BEFORE its completion row is
// written, and the revoke/teardown rows land after that again: two more reads (one, if it brings nothing new),
// and for a run that completed or failed after its agent started, further reads until the completion row is seen
// or completionWait ends.
type followEnd struct {
	drains int
	since  time.Time      // the first read that found the run terminal
	row    completionFold // the run.complete rows printed
	other  bool           // the run was ended by the reconciler, whose run.reconcile row stands for run.complete
}

func (f *followEnd) see(e types.AuditEvent) {
	switch {
	case e.Action == "run.complete":
		f.row.add(e)
	case e.Action == "run.reconcile" && e.Outcome == "success":
		f.other = true
	}
}

// queueExitDetail opens the status detail of a run that ended while it waited in a queue: it gets no run.complete row.
// One that had left the queue (AdmittedAt) can fail with the same words, and gets the row.
const queueExitDetail = "queue: "

// owed is whether the completion row is still to come. A killed or stopped run need not have one, and a completed run
// has one only when its agent was tracked (agent_exec_id). A failed run whose agent never started is owed the row
// that says so, which the server writes after the state; one that ended in a queue, or lost its tracking, gets none.
func (f *followEnd) owed(run types.AgentRun) bool {
	if f.other || f.row.kind != completionAbsent {
		return false
	}
	switch run.State {
	case types.RunCompleted:
		return run.AgentExecID != ""
	case types.RunFailed:
		return run.AgentExecID != "" ||
			(run.AdmittedAt != nil || !strings.HasPrefix(run.StatusDetail, queueExitDetail)) && !strings.HasPrefix(run.FailureHint, trackingLostHint)
	}
	return false
}

// done is asked after each read, with how many events it printed.
func (f *followEnd) done(run types.AgentRun, fresh int) bool {
	if !run.State.IsTerminal() {
		return false
	}
	if f.since.IsZero() {
		f.since = time.Now()
	}
	drained := f.drains >= 2 || (f.drains > 0 && fresh == 0)
	f.drains++
	return drained && (!f.owed(run) || time.Since(f.since) >= completionWait)
}
