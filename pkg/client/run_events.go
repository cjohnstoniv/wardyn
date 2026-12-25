// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package client

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"
)

// RunEvent is one entry of a run's lifecycle feed, GET /api/v1/runs/{id}/events.
// ID is monotonic per run. Reason is set on RunEventFailed only, State on
// RunEventEnded only. It never carries log or secret content.
type RunEvent struct {
	ID     uint64    `json:"id"`
	Type   string    `json:"type"`
	Reason string    `json:"reason,omitempty"`
	State  RunState  `json:"state,omitempty"`
	At     time.Time `json:"at"`
}

// The closed RunEvent.Type vocabulary, in the order a run can reach them.
// Every stream finishes with RunEventEnded.
const (
	RunEventProvisioning = "provisioning" // PENDING -> STARTING: sandbox being created
	RunEventPulling      = "pulling"      // the substrate reported an image pull
	RunEventReady        = "ready"        // STARTING -> RUNNING
	RunEventIdleStopped  = "idle_stopped" // the idle reaper stopped the run
	RunEventFailed       = "failed"       // -> FAILED; Reason names the phase, "" when not known
	RunEventEnded        = "ended"        // terminal; State is the terminal state
)

// RunEventFailed reasons: which phase the run failed in.
const (
	RunFailedNotStarted  = "not_started"  // failed before provisioning began
	RunFailedStartFailed = "start_failed" // failed while provisioning
	RunFailedRunFailed   = "run_failed"   // failed after it was ready
)

// RunEvents follows a run's lifecycle feed, calling fn with each event in order,
// starting after afterID (0 = from the first). The server closes a held stream
// every few minutes; RunEvents reconnects with Last-Event-ID set to the id of the
// last event fn accepted, so against one wardynd replica fn sees every event
// exactly once. Event ids count within one replica's ring, so a reconnect that
// lands on another replica may miss or repeat events.
//
// The stream is bounded on the client. The server sends a ": keepalive" comment
// every 15 seconds, so a connection that delivers no event and no keepalive for
// 45 seconds is cut and reconnected; only an accepted event or a keepalive counts
// as progress, never the opening lines, other comments or a half-sent event.
// Three connections in a row that end without progress (a quiet link, a server
// close or a transport error) return a *StreamStalledError, which wraps
// ErrStreamStalled and carries the last cursor fn accepted. A connection that
// progressed resets the count, and a healthy held stream always does.
//
// It returns nil after fn has seen RunEventEnded, fn's own error if fn returns
// one, an *APIError for a non-2xx answer (404 for a run the caller cannot
// read), a *StreamStalledError, ctx's error, or the transport error from
// before the headers arrived. Pass the last ID fn saw back as afterID to resume.
//
// Resume is within the daemon's lifetime: the feed is kept in memory, so after
// a wardynd restart a run that is still live replays only what happens next,
// and a run that had already ended answers RunEventEnded alone.
func (c *Client) RunEvents(ctx context.Context, runID uuid.UUID, afterID uint64, fn func(RunEvent) error) error {
	return followSSE(ctx, func() (bool, bool, error) {
		return c.runEventsOnce(ctx, runID, &afterID, fn)
	}, func() string { return strconv.FormatUint(afterID, 10) })
}

// runEventsOnce reads one connection's worth of the feed. Each event's data:
// line carries the whole event, id included.
func (c *Client) runEventsOnce(ctx context.Context, runID uuid.UUID, afterID *uint64, fn func(RunEvent) error) (ended, progressed bool, err error) {
	req, err := c.newRequest(ctx, http.MethodGet, "/api/v1/runs/"+runID.String()+"/events", nil, false)
	if err != nil {
		return false, false, err
	}
	req.Header.Set("Accept", "text/event-stream")
	if *afterID > 0 {
		req.Header.Set("Last-Event-ID", strconv.FormatUint(*afterID, 10))
	}
	resp, err := c.openEventStream(req, "run events")
	if err != nil {
		return false, false, err
	}
	defer resp.Body.Close()
	pd := newProgressDeadline(resp.Body, streamIdleFor)
	defer pd.stop()
	return readFrames(bufio.NewScanner(resp.Body), pd, func(f sseFrame) (bool, bool, error) {
		var ev RunEvent
		if err := json.Unmarshal([]byte(f.data), &ev); err != nil {
			return false, false, fmt.Errorf("decode run event: %w", err)
		}
		if err := fn(ev); err != nil {
			return false, false, err
		}
		*afterID = ev.ID
		return ev.Type == RunEventEnded, true, nil
	})
}
