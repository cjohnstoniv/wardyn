// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package client

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

// streamIdle is how long a followed stream may send no byte before the SDK takes the link for dead: three of
// the server's 15-second keepalives.
const streamIdle = 45 * time.Second

// streamStallLimit is how many connections in a row may end with no event and no keepalive delivered before the
// SDK gives up.
const streamStallLimit = 3

// streamIdleFor, streamReconnectDelay and streamErrBodyFor are variables so tests can shrink them.
var (
	streamIdleFor        = streamIdle
	streamReconnectDelay = time.Second
	streamErrBodyFor     = 10 * time.Second // how long a refusal's diagnostic body may take to arrive
)

// ErrStreamStalled: streamStallLimit connections in a row went quiet for streamIdle with no event and no keepalive.
var ErrStreamStalled = errors.New("client: the stream went quiet on three connections in a row; an intermediary may be buffering it")

// StreamStalledError is ErrStreamStalled with the last cursor fn accepted, to resume from later.
type StreamStalledError struct{ Cursor string }

func (e *StreamStalledError) Error() string {
	return ErrStreamStalled.Error() + " (last cursor " + e.Cursor + ")"
}
func (e *StreamStalledError) Unwrap() error { return ErrStreamStalled }

// errReconnect marks a connection that ended without the stream ending: the idle cut, or a transport error
// after the headers. followSSE counts it and reconnects.
var errReconnect = errors.New("client: the stream connection ended")

// progressDeadline closes body once d passes with no call to its progress func, and reports whether it fired.
// It is reset only by progress, never by a read: a stream of comments or of an event never completed does not
// hold it off. It does not run while the caller's own handler does (pause and resume), so a slow sink is not
// counted as a silent peer.
type progressDeadline struct {
	t      *time.Timer
	d      time.Duration
	hit    atomic.Bool
	bodyC  io.Closer
	due    time.Time     // when the timer is due; read and written by the reading goroutine only
	left   time.Duration // what pause left of the wait
	paused bool          // pause stopped the timer before it fired
}

func newProgressDeadline(body io.Closer, d time.Duration) *progressDeadline {
	p := &progressDeadline{d: d, bodyC: body, due: time.Now().Add(d)}
	p.t = time.AfterFunc(d, func() {
		p.hit.Store(true)
		_ = body.Close()
	})
	return p
}

func (p *progressDeadline) progress() {
	if !p.hit.Load() {
		p.due = time.Now().Add(p.d)
		p.t.Reset(p.d)
	}
}

// pause holds the deadline while the caller's handler runs. resume restarts it with what pause left of the wait, for a
// frame that was no progress; progress restarts it for a full interval. A deadline that had already fired stays fired.
func (p *progressDeadline) pause() {
	if p.paused = p.t.Stop(); p.paused {
		p.left = max(time.Until(p.due), 0)
	}
}

func (p *progressDeadline) resume() {
	if p.paused && !p.hit.Load() {
		p.due = time.Now().Add(p.left)
		p.t.Reset(p.left)
	}
	p.paused = false
}
func (p *progressDeadline) fired() bool { return p.hit.Load() }
func (p *progressDeadline) stop()       { p.t.Stop() }

// sseFrame is one event of a text/event-stream, as dispatched on its blank line.
type sseFrame struct{ event, id, data string }

// readFrames reads one connection's frames. The idle cut is paused while dispatch runs, so a slow handler never ends a healthy stream. dispatch returns done to end the stream, known to say it delivered a frame of a type it handles, or an error to
// abandon it; only a delivered known frame counts as progress, with the exact line ": keepalive". A frame of any
// other type is dropped and never resets the idle cut. A deadline cut or a read error
// comes back wrapping errReconnect.
func readFrames(sc *bufio.Scanner, pd *progressDeadline, dispatch func(sseFrame) (done, known bool, err error)) (done, progressed bool, err error) {
	var f sseFrame
	var data []string
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "":
			if len(data) == 0 {
				f = sseFrame{}
				continue
			}
			f.data = strings.Join(data, "\n")
			pd.pause()
			d, known, err := dispatch(f)
			f, data = sseFrame{}, nil
			if err != nil {
				return false, progressed, err
			}
			if !known {
				pd.resume() // a dropped frame is no progress: the cut resumes with what was left of its wait
				continue
			}
			pd.progress() // a known frame restarts the stopped timer for a full interval, never for the old remainder
			progressed = true
			if d {
				return true, true, nil
			}
		case line == ": keepalive":
			pd.progress()
			progressed = true
		case strings.HasPrefix(line, ":"):
		default:
			name, val, _ := strings.Cut(line, ":")
			val = strings.TrimPrefix(val, " ")
			switch name {
			case "data":
				data = append(data, val)
			case "event":
				f.event = val
			case "id":
				f.id = val
			}
		}
	}
	if pd.fired() {
		return false, progressed, fmt.Errorf("%w: no event or keepalive for %s", errReconnect, streamIdleFor)
	}
	if err := sc.Err(); err != nil {
		return false, progressed, fmt.Errorf("%w: %v", errReconnect, err)
	}
	return false, progressed, nil
}

// openEventStream sends req and checks the answer is a 2xx event stream.
func (c *Client) openEventStream(req *http.Request, what string) (*http.Response, error) {
	resp, err := c.streamClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("http: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		raw := readErrBody(resp.Body)
		if err := req.Context().Err(); err != nil {
			return nil, err
		}
		return nil, cappedAPIError(resp.StatusCode, raw)
	}
	// A 2xx that is not a stream (a captive portal, an SPA fallback) carries no events and never ends;
	// reconnecting to it would spin until ctx.
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		resp.Body.Close()
		return nil, fmt.Errorf("%s: the server answered %q, not text/event-stream", what, ct)
	}
	return resp, nil
}

// readErrBody reads at most maxPendingErrBody bytes of a refusal's body within streamErrBodyFor, then closes it.
// A peer that sends part of the body and stalls yields what arrived, so the caller still returns the known status.
func readErrBody(body io.ReadCloser) []byte {
	t := time.AfterFunc(streamErrBodyFor, func() { _ = body.Close() })
	defer t.Stop()
	defer body.Close()
	raw, _ := io.ReadAll(io.LimitReader(body, maxPendingErrBody))
	return raw
}

// followSSE runs one connection after another until the stream ends. Every connection that ends without
// progress counts toward streamStallLimit, whether the server closed it, the idle cut fired or the transport
// failed after the headers; a connection that progressed resets the count. Any other error, and ctx's, return
// at once.
func followSSE(ctx context.Context, once func() (ended, progressed bool, err error), cursor func() string) error {
	stalls := 0
	for {
		ended, progressed, err := once()
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		if err != nil && !errors.Is(err, errReconnect) {
			return err
		}
		if ended {
			return nil
		}
		if progressed {
			stalls = 0
		} else if stalls++; stalls >= streamStallLimit {
			return &StreamStalledError{Cursor: cursor()}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(streamReconnectDelay):
		}
	}
}
