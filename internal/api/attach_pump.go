// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// attachPump runs the PTY relay and returns a short reason for the side that
// ended first. Four goroutines share one context, and when any ends it cancels
// it so the others unblock and the function returns:
//
//   - Session.Read -> client (and the recording tee);
//   - the socket READER, which only parses frames: control frames (resize, pause
//     and resume; pong and close are consumed by the library inside the same Read) are handled at
//     once, and keystroke frames go to a bounded queue. It starts BEFORE the
//     exec is opened, so a slow Runner.Attach never leaves a live peer's pong or
//     close unprocessed (the library needs a concurrent reader for pong);
//   - the DRAIN goroutine, the only one that writes keystrokes: it waits for the
//     holder to be ready, then writes through holder.writeGated, which re-tests
//     write authority per chunk;
//   - the RESIZE worker, which applies the writer's latest size off the reader.
//
// attach opens the exec (establishExec) once the reader is running. Its error
// ends the pump with the reason "attach failed".
//
// castTee, when non-nil, receives a copy of EVERY chunk of PTY output (before it
// is written to the client) for the session recording. It is the masked
// asciicast sink. A castTee write error never affects the live session — the
// recording is best-effort provenance, not part of the data path.
//
// holder is this client's registry entry; canWrite (attach_holder.go) is what
// says whether it may drive the PTY right now — false for an observer, true
// from the instant one is promoted in place, on the same object. Both
// client->server directions are dropped while it is false:
//
//   - binary frames (keystrokes), because two clients typing into one shared
//     tmux session is the exact interleaving this registry exists to prevent;
//   - resize frames (for the PTY), because an observer's size is not the
//     terminal's. tmux sizes a shared window to its LATEST client, so an
//     observer's window used to clamp the holder's terminal — that clamp is
//     precisely the symptom the UI's Redraw button was invented to mop up (see
//     refit in attach-terminal.tsx). Observers now attach with ignore-size and
//     follow the writer's size instead (attach_exec.go); the size an observer's
//     browser reports is kept as its own geometry, for its promotion.
//
// Dropping happens HERE, server-side, and never by asking the client to refrain
// from sending: the client is the one component we do not control. A read-only
// client still learns its mode from the attach-mode control frame the handler
// sent on open, so it can grey out its input rather than type into a void. A
// writer whose input is refused without a mode change (a lease fence check that
// errors or finds the row lapsed) is told by an input-dropped frame instead
// (tellDropped), since its client still shows it driving.
func (s *Server) attachPump(ctx context.Context, c *websocket.Conn, runID uuid.UUID, holder *attachHolder, castTee io.Writer, attach func() error) string {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	p := &attachPumpState{
		s: s, ctx: ctx, cancel: cancel, c: c, runID: runID, holder: holder, castTee: castTee,
		// The holder's mux follows its current exec, so a promotion's re-attach
		// replaces the exec under these goroutines.
		sess:    &holder.mux,
		reasonC: make(chan string, 6),
		queue:   newAttachInputQueue(),
		// Latest-wins, one slot: a burst of resizes never blocks the reader, and
		// only the most recent size matters (sshgateway_channels.go's
		// window-change model).
		resizeC:  make(chan resizeMsg, 1),
		droppedC: make(chan struct{}, 1),
	}
	holder.onDrop = p.inputDropped
	defer p.flow.stop()
	go p.ping()
	go p.output()
	go p.read()
	go p.drain()
	go p.resizeWorker()
	go p.tellDropped()
	// Open the exec now that the reader runs. An open cancelled by an eviction or a cut leaves the socket
	// to whoever ended it: that closer writes its own close frame (4401, a take-over's), and ending the pump
	// here cancels the reader's context, which tears the connection down before the frame is written.
	// A displaced open is noted, as for an open session displaced later.
	go func() {
		err := attach()
		switch {
		case err == nil:
		case errors.Is(err, errAttachCancelled):
			if p.holder.evicted.Load() {
				p.note("attach failed")
				go p.closeAfterEviction()
			}
		default:
			p.end("attach failed")
		}
	}()

	<-ctx.Done()
	// Drain a reason if one is available; otherwise the parent ctx was cancelled.
	select {
	case reason := <-p.reasonC:
		return reason
	default:
		return "context cancelled"
	}
}

// attachEvictionBackstop bounds how long a pump whose exec open an eviction cancelled waits for the eviction's own
// close frame. A var so a test need not wait it out.
var attachEvictionBackstop = attachWriteTimeout

// closeAfterEviction is the fallback for an eviction path that never closes the socket: when the pump is still
// running attachEvictionBackstop after its open was cancelled by an eviction, it writes the close frame the
// eviction recorded (holder.evictClose: a take-over's 1008 and reason, a lost credential's 4401), so the console
// reacts as it would to the closer's own frame; an eviction that recorded none gets 1001. It then cancels. The
// close goes before the cancel, for the reason attachPump gives; the pump ending first cancels this.
func (p *attachPumpState) closeAfterEviction() {
	t := time.NewTimer(attachEvictionBackstop)
	defer t.Stop()
	select {
	case <-p.ctx.Done():
	case <-t.C:
		code, reason := websocket.StatusGoingAway, "session ended"
		if c := p.holder.evictClose.Load(); c != nil {
			code, reason = c.code, c.reason
		}
		_ = p.c.Close(code, reason)
		p.cancel()
	}
}

// attachPumpState is one attach socket's relay: the goroutines attachPump
// starts, and what they share.
type attachPumpState struct {
	s       *Server
	ctx     context.Context
	cancel  context.CancelFunc
	c       *websocket.Conn
	runID   uuid.UUID
	holder  *attachHolder
	sess    runner.Session
	castTee io.Writer
	reasonC chan string
	queue   *attachInputQueue
	resizeC chan resizeMsg
	flow    attachFlow
	// dropped counts the refused input bytes not yet reported; droppedC (1-slot) wakes tellDropped.
	dropped  atomic.Int64
	droppedC chan struct{}
}

// end records why the pump ended and cancels it.
func (p *attachPumpState) end(reason string) {
	p.note(reason)
	p.cancel()
}

// note records why the pump ended without cancelling it. attachPump returns the first reason recorded.
func (p *attachPumpState) note(reason string) {
	select {
	case p.reasonC <- reason:
	default:
	}
}

// ping is the liveness probe (attachPingInterval): a silent PTY produces no
// server->client Write for attachWriteTimeout to bound, so without this a dead
// peer holds its slot until the daemon restarts. Runs for every attach (holder
// or read-only observer) — cheap, and an observer's dead socket is worth
// reaping too.
func (p *attachPumpState) ping() {
	every := p.s.attachPingEvery()
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-p.ctx.Done():
			return
		case <-t.C:
			if !p.pong(every) {
				p.end("ping timeout")
				return
			}
		}
	}
}

// pong reports whether the peer answers a ping within d.
func (p *attachPumpState) pong(d time.Duration) bool {
	pctx, pcancel := context.WithTimeout(p.ctx, d)
	defer pcancel()
	return p.c.Ping(pctx) == nil
}

// output is Session.Read -> client (binary PTY frames). The blocking Read is
// unblocked by closing the session (the handler's deferred holder.mux.Close),
// so this goroutine exits.
func (p *attachPumpState) output() {
	buf := make([]byte, attachReadBuf)
	for {
		// Paused by the client: the exec is not read until it resumes.
		if !p.flow.wait(p.ctx) {
			return
		}
		n, rerr := p.sess.Read(buf)
		if n > 0 {
			// A pause that landed while this Read was parked holds the chunk
			// back rather than leaking it to the paused client.
			if !p.flow.wait(p.ctx) {
				return
			}
			// Tee the output into the session recording (best-effort: a
			// recording write error must not break the live terminal) before
			// the client gets it: the pump returns on the client's close without
			// waiting for this goroutine, so a chunk the client saw is already
			// in the recording when it is persisted.
			if p.castTee != nil {
				_, _ = p.castTee.Write(buf[:n])
			}
			wctx, wcancel := context.WithTimeout(p.ctx, attachWriteTimeout)
			werr := p.c.Write(wctx, websocket.MessageBinary, buf[:n])
			wcancel()
			if werr != nil {
				p.end("client write failed")
				return
			}
			p.holder.lastOutput.Store(time.Now().UnixNano())
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				p.reasonC <- "shell exited"
				// A real close handshake BEFORE cancelling ctx (#1112): the
				// socket reader is blocked in c.Read(ctx) on the SAME ctx
				// cancelled just below, and coder/websocket arms that Read call
				// to forcibly tear down the raw connection (c.close(), no close
				// frame) the instant ctx is Done — cancelling first would race
				// that teardown and the client would see a bare EOF ("failed to
				// read frame header: EOF") instead of a clean detach. c.Close
				// writes the close frame, then blocks briefly for the peer's
				// echo before tearing the connection down itself, so a normal
				// shell exit reaches the client as an actual
				// StatusNormalClosure. Best-effort: if the peer is already
				// gone, this is a no-op and cancel() below still reaps the
				// goroutines.
				_ = p.c.Close(websocket.StatusNormalClosure, "shell exited")
			} else {
				p.reasonC <- "session read error"
			}
			p.cancel()
			return
		}
	}
}

// read is the socket reader. It never calls Session.Write, Session.Resize or
// anything else that can block on the sandbox.
func (p *attachPumpState) read() {
	for {
		typ, data, rerr := p.c.Read(p.ctx)
		if rerr != nil {
			if websocket.CloseStatus(rerr) != -1 {
				p.end("client closed")
			} else {
				p.end("client read error")
			}
			return
		}
		switch typ {
		case websocket.MessageText:
			p.control(data)
		case websocket.MessageBinary:
			// Raw PTY input (keystrokes). A read-only observer's is dropped
			// here; a writer's is held for the drain goroutine, which re-tests
			// authority when it dequeues (a take-over decided while it waited
			// discards it). A full queue ends the connection with 1009: the
			// reader never blocks, and no chunk is dropped without saying so.
			if !p.holder.canWrite() {
				p.holder.dropInput(len(data))
				continue
			}
			if !p.queue.push(data) {
				_ = p.c.Close(websocket.StatusMessageTooBig, "input queue full")
				p.end("input queue full")
				return
			}
		}
	}
}

// inputDropped is the holder's onDrop: it counts n refused bytes and wakes tellDropped.
func (p *attachPumpState) inputDropped(n int) {
	p.dropped.Add(int64(n))
	select {
	case p.droppedC <- struct{}{}:
	default:
	}
}

// tellDropped sends the client one input-dropped frame per burst of refused input. It is its own
// goroutine because the reader never blocks on a socket write; a failed write is left to the output
// goroutine, which ends the pump on the next one.
func (p *attachPumpState) tellDropped() {
	for {
		select {
		case <-p.ctx.Done():
			return
		case <-p.droppedC:
		}
		wctx, cancel := context.WithTimeout(p.ctx, attachWriteTimeout)
		_ = p.c.Write(wctx, websocket.MessageText, mustJSON(attachInputDroppedMsg{Type: "input-dropped", Bytes: p.dropped.Swap(0)}))
		cancel()
	}
}

// control handles one control frame: resize, pause and resume. An unparseable
// or unknown control message is ignored (it is never injected into the PTY, so
// it cannot smuggle keystrokes).
func (p *attachPumpState) control(data []byte) {
	var msg resizeMsg
	if json.Unmarshal(data, &msg) != nil {
		return
	}
	switch msg.Type {
	case "pause":
		limit := p.s.attachPauseLimit()
		p.flow.pause(limit, func() bool { return p.pong(limit) }, func() {
			if p.ctx.Err() == nil { // a pump already ending keeps its own reason
				p.end("client stalled")
			}
		})
		return
	case "resume":
		p.flow.resume()
		return
	}
	if msg.Type != "resize" || msg.Cols == 0 || msg.Rows == 0 {
		return
	}
	// Keep the registry's geometry LIVE: the handshake ?cols=&rows= is stale the
	// moment the operator drags their window, and GET /runs/{id}/attach-holder
	// reporting a stale size with confidence is worse than reporting none. For an
	// observer this is its OWN geometry, which its promotion opens a writer exec
	// at.
	p.holder.setSize(msg.Cols, msg.Rows)
	if !p.holder.canWrite() {
		return // an observer's size never reaches the shared window
	}
	select {
	case p.resizeC <- msg:
	default:
		select {
		case <-p.resizeC:
		default:
		}
		select {
		case p.resizeC <- msg:
		default:
		}
	}
}

// drain is keystrokes -> Session.Write, only once the exec matches the role.
// writeGated re-tests write authority before EVERY chunk, so a 1 MiB paste in
// flight when an eviction lands stops there instead of finishing into the new
// holder's session, and input held while attaching is discarded when the holder
// was evicted or the attach failed (ready never comes).
func (p *attachPumpState) drain() {
	for {
		// Ready before the pop, so held input stays in the bounded queue (and
		// counts against it) for as long as the exec is being opened; ready
		// again after it, because a promotion can send the holder back to
		// attaching while this goroutine waits for a chunk.
		if !p.holder.ready.wait(p.ctx) {
			return
		}
		data, ok := p.queue.pop(p.ctx)
		if !ok || !p.holder.ready.wait(p.ctx) {
			return
		}
		if werr := p.holder.writeGated(p.sess, data); werr != nil {
			p.end("session write failed")
			return
		}
	}
}

// resizeWorker applies the writer's latest size once the exec is ready and then
// carries it to every observer.
func (p *attachPumpState) resizeWorker() {
	for {
		select {
		case m := <-p.resizeC:
			if !p.holder.ready.wait(p.ctx) {
				return
			}
			if !p.holder.canDeliver() {
				continue
			}
			if err := p.sess.Resize(p.ctx, m.Cols, m.Rows); err != nil {
				slog.WarnContext(p.ctx, "wardynd: attach resize failed", "run_id", p.runID, "err", err)
				continue
			}
			p.s.fanoutWriterResize(p.ctx, p.runID, p.holder, m.Cols, m.Rows)
			p.holder.recordResize(m.Cols, m.Rows)
		case <-p.ctx.Done():
			return
		}
	}
}
