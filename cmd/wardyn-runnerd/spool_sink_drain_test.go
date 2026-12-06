// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runnerspool"
)

// proxyAccept reads a session's opening as the proxy does (remoteSink.session): a first frame that is not an accept
// with a generation ends the session there. The first grant comes next, before any other frame.
func proxyAccept(t *testing.T, c net.Conn) proxy.SinkFrame {
	t.Helper()
	acc, err := read(t, c)
	if err != nil || acc.T != proxy.FrameAccept || acc.Gen == 0 {
		t.Fatalf("first frame %+v (%v): a proxy ends a session that does not open with an accept", acc, err)
	}
	mustRead(t, c, proxy.FrameGrant)
	return acc
}

// stallListener hands the sink connections whose writes a test can hold (stallConn).
type stallListener struct {
	net.Listener
	mu    sync.Mutex
	conns []*stallConn
}

func (l *stallListener) wrap(ln net.Listener) net.Listener {
	l.Listener = ln
	return l
}

func (l *stallListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	sc := &stallConn{Conn: c, held: make(chan struct{}), release: make(chan struct{}), readFailed: make(chan struct{})}
	l.mu.Lock()
	l.conns = append(l.conns, sc)
	l.mu.Unlock()
	return sc, nil
}

// conn is the sink's side of the n-th connection dialled, from 0.
func (l *stallListener) conn(t *testing.T, n int) *stallConn {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	if n >= len(l.conns) {
		t.Fatalf("the sink accepted %d connections, not %d", len(l.conns), n+1)
	}
	return l.conns[n]
}

// stallConn holds its writes once stalled, until unstalled. A held write then completes as written even if the
// connection was closed meanwhile, as one already in the socket's buffer does, so the sink's reader goes on to the
// frames it had read before the close.
type stallConn struct {
	net.Conn
	stalled    atomic.Bool
	closed     atomic.Bool
	held       chan struct{} // closed when the first held write starts waiting
	heldOnce   sync.Once
	release    chan struct{}
	relOnce    sync.Once
	readFailed chan struct{} // closed at the first read that fails
	failOnce   sync.Once
}

func (c *stallConn) Write(p []byte) (int, error) {
	if c.stalled.Load() {
		c.heldOnce.Do(func() { close(c.held) })
		<-c.release
		if c.closed.Load() {
			return len(p), nil
		}
	}
	return c.Conn.Write(p)
}

func (c *stallConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if err != nil {
		c.failOnce.Do(func() { close(c.readFailed) })
	}
	return n, err
}

func (c *stallConn) Close() error {
	c.closed.Store(true)
	return c.Conn.Close()
}

// stall holds every later write until unstall or the end of the test.
func (c *stallConn) stall(t *testing.T) {
	c.stalled.Store(true)
	t.Cleanup(c.unstall)
}

func (c *stallConn) unstall() { c.relOnce.Do(func() { close(c.release) }) }

func waitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("%s did not happen", what)
	}
}

type drainResult struct {
	d   runnerspool.Drained
	err error
}

func (h *sinkHarness) drainAsync(ctx context.Context) <-chan drainResult {
	ch := make(chan drainResult, 1)
	go func() {
		d, err := h.sink.Drain(ctx, h.id)
		ch <- drainResult{d, err}
	}()
	return ch
}

func waitDrain(t *testing.T, ch <-chan drainResult, within time.Duration) drainResult {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(within):
		t.Fatalf("Drain did not return within %v", within)
		return drainResult{}
	}
}

// No frame reaches a proxy before its session's accept and first grant: a proxy ends a session that opens with
// anything else (remoteSink.session). Here the sink is held between publishing a new session and writing its accept,
// by the close of the session it supersedes, while a stop's Drain waits for the run's session.
func TestSpoolSinkNoFrameBeforeTheAccept(t *testing.T) {
	ln := &stallListener{}
	h := newSinkHarnessOn(t, ln.wrap)
	proxyAccept(t, h.dial(h.key, inst))
	first := ln.conn(t, 0)
	first.stall(t)
	c := h.dial(h.key, inst)
	waitClosed(t, first.held, "the close of the superseded session")
	res := h.drainAsync(t.Context())
	time.Sleep(200 * time.Millisecond) // the drain has found the new session
	first.unstall()
	gen := proxyAccept(t, c).Gen
	mustRead(t, c, proxy.FrameDrain)
	if err := proxy.WriteSinkFrame(c, proxy.SinkFrame{T: proxy.FrameDrained, Gen: gen}); err != nil {
		t.Fatal(err)
	}
	if r := waitDrain(t, res, 5*time.Second); r.err != nil || r.d.Gen != gen {
		t.Fatalf("drain = %+v, %v; want the new session's reply at gen %d", r.d, r.err, gen)
	}
}

// A drain whose session ends before the reply follows the same producer to its next session, asks it again (a proxy
// that never read the first request drains now), and returns the reply that comes there.
func TestSpoolSinkDrainFollowsAReconnect(t *testing.T) {
	h := newSinkHarness(t)
	c := h.dial(h.key, inst)
	proxyAccept(t, c)
	res := h.drainAsync(t.Context())
	mustRead(t, c, proxy.FrameDrain)
	c.Close()
	h.waitEnded(1)
	c = h.dial(h.key, inst)
	gen := proxyAccept(t, c).Gen
	mustRead(t, c, proxy.FrameDrain)
	if err := proxy.WriteSinkFrame(c, proxy.SinkFrame{T: proxy.FrameDrained, Gen: gen}); err != nil {
		t.Fatal(err)
	}
	if r := waitDrain(t, res, 5*time.Second); r.err != nil || r.d.Gen != gen {
		t.Fatalf("drain = %+v, %v; want the reconnected session's reply at gen %d", r.d, r.err, gen)
	}
}

// Every Drain for the producer returns the one drained reply the proxy owes: two that wait together, and one that
// comes once the reply is stored, which returns it at once and asks nothing.
func TestSpoolSinkDrainCallersShareTheReceipt(t *testing.T) {
	h := newSinkHarness(t)
	c := h.dial(h.key, inst)
	gen := proxyAccept(t, c).Gen
	waiting := []<-chan drainResult{h.drainAsync(t.Context()), h.drainAsync(t.Context())}
	mustRead(t, c, proxy.FrameDrain)
	if err := proxy.WriteSinkFrame(c, proxy.SinkFrame{T: proxy.FrameDrained, Gen: gen, FinalSeq: 0, Consumed: 0}); err != nil {
		t.Fatal(err)
	}
	want := runnerspool.Drained{Gen: gen}
	for _, res := range waiting {
		if r := waitDrain(t, res, 5*time.Second); r.err != nil || r.d != want {
			t.Fatalf("a waiting drain = %+v, %v; want %+v", r.d, r.err, want)
		}
	}
	for { // the other waiting caller may have asked too
		_ = c.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
		f, err := proxy.ReadSinkFrame(c)
		if errors.Is(err, os.ErrDeadlineExceeded) {
			break
		}
		if err != nil || f.T != proxy.FrameDrain {
			t.Fatalf("read %+v (%v), want only drain requests", f, err)
		}
	}
	start := time.Now()
	if d, err := h.sink.Drain(t.Context(), h.id); err != nil || d != want || time.Since(start) > time.Second {
		t.Fatalf("a drain after the reply = %+v, %v after %v; want the stored reply at once", d, err, time.Since(start))
	}
	_ = c.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	if f, err := proxy.ReadSinkFrame(c); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("a drain after the reply asked the proxy again: %+v (%v)", f, err)
	}
}

// Drain answers within its one bound whatever holds it up: the sink's lock (an Accept on a hung disk holds it) or
// another frame's write on the session. A drain whose context has already ended asks nothing.
func TestSpoolSinkDrainBound(t *testing.T) {
	old := sinkDrainTimeout
	sinkDrainTimeout = 300 * time.Millisecond
	t.Cleanup(func() { sinkDrainTimeout = old })
	t.Run("the sink's lock", func(t *testing.T) {
		h := newSinkHarness(t)
		h.sink.mu.Lock()
		defer h.sink.mu.Unlock()
		if r := waitDrain(t, h.drainAsync(t.Context()), 3*time.Second); !errors.Is(r.err, context.DeadlineExceeded) {
			t.Fatalf("drain = %v; want its bound", r.err)
		}
	})
	t.Run("a write", func(t *testing.T) {
		ln := &stallListener{}
		h := newSinkHarnessOn(t, ln.wrap)
		c := h.dial(h.key, inst)
		gen := proxyAccept(t, c).Gen
		sc := ln.conn(t, 0)
		sc.stall(t)
		if err := proxy.WriteSinkFrame(c, proxy.SinkFrame{T: proxy.FrameRecord, Gen: gen, Seq: 1, Body: h.recordBody(1, true)}); err != nil {
			t.Fatal(err)
		}
		waitClosed(t, sc.held, "the record's ack write")
		if r := waitDrain(t, h.drainAsync(t.Context()), 3*time.Second); !errors.Is(r.err, context.DeadlineExceeded) {
			t.Fatalf("drain = %v; want its bound", r.err)
		}
	})
	t.Run("a context that has ended", func(t *testing.T) {
		h := newSinkHarness(t)
		c := h.dial(h.key, inst)
		proxyAccept(t, c)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := h.sink.Drain(ctx, h.id); !errors.Is(err, context.Canceled) {
			t.Fatalf("drain = %v; want the context's end", err)
		}
		_ = c.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		if f, err := proxy.ReadSinkFrame(c); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("a drain whose context had ended asked the proxy: %+v (%v)", f, err)
		}
	})
}

// A drain is for the producer it first found. When that producer is settled and the run handed to a new proxy
// (Succeed) while the drain waits for a reconnect, the drain ends, and the new proxy is never asked.
func TestSpoolSinkDrainKeepsToItsProducer(t *testing.T) {
	ctx := t.Context()
	h := newSinkHarness(t)
	res := h.drainAsync(ctx)
	time.Sleep(100 * time.Millisecond) // the drain waits for the first proxy to reconnect
	if _, err := h.sink.ProducerGone(ctx, h.id); err != nil {
		t.Fatal(err)
	}
	key, hash, err := newSinkKey()
	if err != nil {
		t.Fatal(err)
	}
	if err := h.sink.Succeed(h.id, hash); err != nil {
		t.Fatal(err)
	}
	c := h.dial(key, "ffffffffffffffffffffffffffffffff")
	proxyAccept(t, c)
	_ = c.SetReadDeadline(time.Now().Add(300 * time.Millisecond))
	if f, err := proxy.ReadSinkFrame(c); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("the new proxy read %+v (%v): a drain for the settled one reached it", f, err)
	}
	if r := waitDrain(t, res, 5*time.Second); !errors.Is(r.err, errNoSinkSession) {
		t.Fatalf("drain = %v; want errNoSinkSession once its producer is settled", r.err)
	}
}

// A superseded session's late drained reply does not replace the current session's: the current one is the proof the
// settlement takes, and the older generation's would turn an exact loss into the upper bound.
func TestSpoolSinkRetiredSessionKeepsNoReceipt(t *testing.T) {
	ctx := t.Context()
	ln := &stallListener{}
	h := newSinkHarnessOn(t, ln.wrap)
	a := h.dial(h.key, inst)
	genA := proxyAccept(t, a).Gen
	first := ln.conn(t, 0)
	first.stall(t)
	// One write, so one TLS record: the sink has the drained reply in hand when it reads the record, and keeps it
	// while the record's ack is held.
	var buf bytes.Buffer
	if err := errors.Join(
		proxy.WriteSinkFrame(&buf, proxy.SinkFrame{T: proxy.FrameRecord, Gen: genA, Seq: 1, Body: h.recordBody(1, true)}),
		proxy.WriteSinkFrame(&buf, proxy.SinkFrame{T: proxy.FrameDrained, Gen: genA, FinalSeq: 1, Consumed: 1}),
	); err != nil || buf.Len() > 1000 { // well inside the first TLS record
		t.Fatalf("frames of %d bytes: %v", buf.Len(), err)
	}
	if _, err := a.Write(buf.Bytes()); err != nil {
		t.Fatal(err)
	}
	waitClosed(t, first.held, "the record's ack write")
	b := h.dial(h.key, inst)
	genB := proxyAccept(t, b).Gen
	if err := proxy.WriteSinkFrame(b, proxy.SinkFrame{T: proxy.FrameDrained, Gen: genB, FinalSeq: 1, Consumed: 1}); err != nil {
		t.Fatal(err)
	}
	stored := func() uint64 {
		h.sink.mu.Lock()
		defer h.sink.mu.Unlock()
		if d := h.sink.runs[h.id].drained; d != nil {
			return d.Gen
		}
		return 0
	}
	for deadline := time.Now().Add(5 * time.Second); stored() != genB; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the current session's drained reply was not stored")
		}
	}
	first.unstall() // the superseded session goes on to the drained reply it read
	waitClosed(t, first.readFailed, "the superseded session's next read")
	loss, err := h.sink.ProducerGone(ctx, h.id)
	if err != nil || loss.Basis != runnerspool.LossExact || loss.Count != 0 {
		t.Fatalf("loss = %+v, %v; want exact and nothing lost, by the current session's reply", loss, err)
	}
}
