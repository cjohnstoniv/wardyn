// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package client

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"

	"github.com/google/uuid"
)

// The RunOutputEvent.Type values and the RunOutputEvent.Reason values of a gap.
const (
	RunOutputLine = "output"
	RunOutputGap  = "gap"

	RunOutputGapTrimmed   = "trimmed"   // [From,To) is no longer kept: the reader fell behind the kept tail
	RunOutputGapDropped   = "dropped"   // the capture's queue dropped [From,To) while its writes were failing
	RunOutputGapRestarted = "restarted" // the cursor named another capture; From and To are where the new capture's kept bytes begin
)

// RunOutputEvent is one event of GET /api/v1/runs/{id}/output/stream: a line of output, or a gap.
type RunOutputEvent struct {
	Type   string `json:"-"`                // "output" or "gap"
	Cursor string `json:"-"`                // output: the event id, the cursor to resume from
	Offset int64  `json:"offset,omitempty"` // output: first byte of Text within its capture
	Text   string `json:"text,omitempty"`
	From   int64  `json:"from,omitempty"`   // gap
	To     int64  `json:"to,omitempty"`     // gap
	Reason string `json:"reason,omitempty"` // gap: "trimmed", "dropped" or "restarted"
}

// RunOutputEnd is the stream's last event. When Complete is false, read RunOutput for the final answer.
type RunOutputEnd struct {
	State    RunState `json:"state"`
	Cursor   string   `json:"cursor"`
	Complete bool     `json:"complete"`
}

// RunOutputStream follows a run's stdout from cursor ("" = the current capture's kept front), calling fn with
// each line and gap in order, and returns the end event once the run's capture is final. It reconnects with
// the last cursor fn accepted when the server closes a held stream or the link goes quiet, on any replica. It
// returns fn's error, an *APIError for a refusal, a *StreamStalledError, or ctx's error. Nothing is buffered:
// each event reaches fn as it is read.
//
// It applies RunEvents' idle cut and stall rule: a connection with no event and no keepalive for 45 seconds is
// cut, and three connections in a row that end without either return a *StreamStalledError with the last
// cursor fn accepted. A server close without an end event reconnects.
func (c *Client) RunOutputStream(ctx context.Context, runID uuid.UUID, cursor string, fn func(RunOutputEvent) error) (RunOutputEnd, error) {
	var end RunOutputEnd
	err := followSSE(ctx, func() (bool, bool, error) {
		return c.runOutputStreamOnce(ctx, runID, &cursor, &end, fn)
	}, func() string { return cursor })
	return end, err
}

func (c *Client) runOutputStreamOnce(ctx context.Context, runID uuid.UUID, cursor *string, end *RunOutputEnd, fn func(RunOutputEvent) error) (ended, progressed bool, err error) {
	req, err := c.newRequest(ctx, http.MethodGet, "/api/v1/runs/"+runID.String()+"/output/stream", nil, false)
	if err != nil {
		return false, false, err
	}
	req.Header.Set("Accept", "text/event-stream")
	if *cursor != "" {
		req.Header.Set("Last-Event-ID", *cursor)
	}
	resp, err := c.openEventStream(req, "run output stream")
	if err != nil {
		return false, false, err
	}
	defer resp.Body.Close()
	pd := newProgressDeadline(resp.Body, streamIdleFor)
	defer pd.stop()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 0, 64<<10), 256<<10)
	return readFrames(sc, pd, func(f sseFrame) (bool, bool, error) {
		switch f.event {
		case RunOutputLine, RunOutputGap:
			ev := RunOutputEvent{Type: f.event}
			if err := json.Unmarshal([]byte(f.data), &ev); err != nil {
				return false, false, fmt.Errorf("decode run output event: %w", err)
			}
			if f.event == RunOutputLine {
				ev.Cursor = f.id
			}
			if err := fn(ev); err != nil {
				return false, false, err
			}
			if f.event == RunOutputLine {
				*cursor = f.id
			}
			return false, true, nil
		case "end":
			if err := json.Unmarshal([]byte(f.data), end); err != nil {
				return false, false, fmt.Errorf("decode run output end: %w", err)
			}
			return true, true, nil
		}
		return false, false, nil
	})
}
