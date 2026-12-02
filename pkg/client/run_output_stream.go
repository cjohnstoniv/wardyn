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
//
// RunOutputStream returns Complete true only when the server's end said so and no connection of the call delivered a
// gap or began past the front of its capture: a resumed server vouches only for the bytes after the cursor it was
// sent. From a non-empty starting cursor, Complete covers the bytes after that cursor.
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
	f := outputFollow{cursor: cursor, fromFront: cursor == ""}
	err := followSSE(ctx, func() (bool, bool, error) {
		return c.runOutputStreamOnce(ctx, runID, &f, fn)
	}, func() string { return f.cursor })
	f.end.Complete = f.end.Complete && !f.gapped
	return f.end, err
}

// outputFollow is what one RunOutputStream call carries from one connection to the next.
type outputFollow struct {
	cursor    string
	end       RunOutputEnd
	fromFront bool // the call began with no cursor, so its first line must start at offset 0
	lineSeen  bool // a line was accepted
	gapped    bool // a gap was accepted, or the first line began past the front: the end cannot be complete
}

func (c *Client) runOutputStreamOnce(ctx context.Context, runID uuid.UUID, f *outputFollow, fn func(RunOutputEvent) error) (ended, progressed bool, err error) {
	req, err := c.newRequest(ctx, http.MethodGet, "/api/v1/runs/"+runID.String()+"/output/stream", nil, false)
	if err != nil {
		return false, false, err
	}
	req.Header.Set("Accept", "text/event-stream")
	if f.cursor != "" {
		req.Header.Set("Last-Event-ID", f.cursor)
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
	return readFrames(sc, pd, func(fr sseFrame) (bool, bool, error) {
		switch fr.event {
		case RunOutputLine, RunOutputGap:
			ev := RunOutputEvent{Type: fr.event}
			if err := json.Unmarshal([]byte(fr.data), &ev); err != nil {
				return false, false, fmt.Errorf("decode run output event: %w", err)
			}
			if fr.event == RunOutputLine {
				ev.Cursor = fr.id
			}
			if err := fn(ev); err != nil {
				return false, false, err
			}
			if fr.event == RunOutputLine {
				// A trimmed front sends no gap: the first line of a call from the front simply starts past 0.
				f.gapped = f.gapped || f.fromFront && !f.lineSeen && ev.Offset > 0
				f.cursor, f.lineSeen = fr.id, true
			} else {
				f.gapped = true
			}
			return false, true, nil
		case "end":
			if err := json.Unmarshal([]byte(fr.data), &f.end); err != nil {
				return false, false, fmt.Errorf("decode run output end: %w", err)
			}
			return true, true, nil
		}
		return false, false, nil
	})
}
