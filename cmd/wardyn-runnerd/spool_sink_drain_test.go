// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runneractivity"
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
	sc := &stallConn{Conn: c, w: newGate(), r: newGate(), interrupt: make(chan struct{}), readFailed: make(chan struct{})}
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

// gate holds a connection's writes or reads once held, until released or the end of the test.
type gate struct {
	shut     atomic.Bool
	held     chan struct{} // closed when the first held call starts waiting
	heldOnce sync.Once
	open     chan struct{}
	openOnce sync.Once
}

func newGate() *gate { return &gate{held: make(chan struct{}), open: make(chan struct{})} }

// hold holds every later call until release or the end of the test.
func (g *gate) hold(t *testing.T) {
	g.shut.Store(true)
	t.Cleanup(g.release)
}

func (g *gate) release() { g.openOnce.Do(func() { close(g.open) }) }

// pass waits while the gate is held, until it is released (true) or interrupt closes (false).
func (g *gate) pass(interrupt <-chan struct{}) bool {
	if !g.shut.Load() {
		return true
	}
	g.heldOnce.Do(func() { close(g.held) })
	select {
	case <-g.open:
		return true
	case <-interrupt:
		return false
	}
}

// stallConn is the sink's side of a connection whose writes (w) or reads (r) a test holds. A held write ends early
// when a write deadline that has passed is set, as a socket's does. Released, it completes as written even if the
// connection was closed meanwhile, as one already in the socket's buffer does, so the sink's reader goes on to the
// frames it had read before the close. A held read has its bytes from the socket and waits to hand them to the sink.
type stallConn struct {
	net.Conn
	w, r       *gate
	closed     atomic.Bool
	interrupt  chan struct{} // closed when a write deadline that has passed is set
	intOnce    sync.Once
	readFailed chan struct{} // closed at the first read that fails
	failOnce   sync.Once
}

func (c *stallConn) Write(p []byte) (int, error) {
	if c.w.shut.Load() {
		if !c.w.pass(c.interrupt) {
			return 0, os.ErrDeadlineExceeded
		}
		if c.closed.Load() {
			return len(p), nil
		}
	}
	return c.Conn.Write(p)
}

func (c *stallConn) SetWriteDeadline(t time.Time) error {
	if !t.IsZero() && !t.After(time.Now()) {
		c.intOnce.Do(func() { close(c.interrupt) })
	}
	return c.Conn.SetWriteDeadline(t)
}

func (c *stallConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.r.pass(nil)
	}
	if err != nil {
		c.failOnce.Do(func() { close(c.readFailed) })
	}
	return n, err
}

func (c *stallConn) Close() error {
	c.closed.Store(true)
	return c.Conn.Close()
}

// drainSees sets drainLooked for the test: the channel closes once Drain has looked at the run and found a session
// that match accepts (nil when it found none).
func drainSees(t *testing.T, match func(*sinkSession) bool) <-chan struct{} {
	ch := make(chan struct{})
	var once sync.Once
	drainLooked = func(ss *sinkSession) {
		if match(ss) {
			once.Do(func() { close(ch) })
		}
	}
	t.Cleanup(func() { drainLooked = nil })
	return ch
}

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
		d, err := h.sink.Drain(ctx, h.id, h.hash)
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
	first.w.hold(t)
	c := h.dial(h.key, inst)
	waitClosed(t, first.w.held, "the close of the superseded session")
	found := drainSees(t, func(ss *sinkSession) bool { return ss != nil }) // the new session: the old one is retired
	res := h.drainAsync(t.Context())
	waitClosed(t, found, "the drain's look at the new session")
	first.w.release()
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
	if d, err := h.sink.Drain(t.Context(), h.id, h.hash); err != nil || d != want || time.Since(start) > time.Second {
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
		sc.w.hold(t)
		if err := proxy.WriteSinkFrame(c, proxy.SinkFrame{T: proxy.FrameRecord, Gen: gen, Seq: 1, Body: h.recordBody(1, true)}); err != nil {
			t.Fatal(err)
		}
		waitClosed(t, sc.w.held, "the record's ack write")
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
		if _, err := h.sink.Drain(ctx, h.id, h.hash); !errors.Is(err, context.Canceled) {
			t.Fatalf("drain = %v; want the context's end", err)
		}
		_ = c.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
		if f, err := proxy.ReadSinkFrame(c); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("a drain whose context had ended asked the proxy: %+v (%v)", f, err)
		}
	})
}

// A cancel that comes while the drain request is being written interrupts that write, well inside Drain's bound, and
// ends the session: a frame cut short leaves nothing that can follow it, so the proxy reconnects.
func TestSpoolSinkDrainCancelInterruptsItsWrite(t *testing.T) {
	ln := &stallListener{}
	h := newSinkHarnessOn(t, ln.wrap)
	c := h.dial(h.key, inst)
	proxyAccept(t, c)
	sc := ln.conn(t, 0)
	sc.w.hold(t)
	ctx, cancel := context.WithCancel(t.Context())
	res := h.drainAsync(ctx)
	waitClosed(t, sc.w.held, "the drain request's write") // the session's only writer now
	cancel()
	if r := waitDrain(t, res, time.Second); !errors.Is(r.err, context.Canceled) {
		t.Fatalf("drain = %v; want the cancel, at once", r.err)
	}
	h.waitEnded(1)
	if f, err := read(t, c); err == nil {
		t.Fatalf("the proxy read %+v on a session whose frame was cut short", f)
	}
}

// A drain is for the producer it first found. When that producer is settled without a reply and the run handed to a
// new proxy (Succeed) while the drain waits for a reconnect, the drain ends unanswered, which the Docker driver logs,
// and the new proxy is never asked.
func TestSpoolSinkDrainKeepsToItsProducer(t *testing.T) {
	ctx := t.Context()
	h := newSinkHarness(t)
	pinned := drainSees(t, func(*sinkSession) bool { return true })
	res := h.drainAsync(ctx)
	waitClosed(t, pinned, "the drain's first look at the run") // it waits for the first proxy to reconnect
	if _, err := h.gone(ctx); err != nil {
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
	if r := waitDrain(t, res, 5*time.Second); !errors.Is(r.err, errDrainUnanswered) {
		t.Fatalf("drain = %v; want errDrainUnanswered once its producer is settled", r.err)
	}
}

// A superseded session's late drained reply does not replace the current session's: the current one is the proof the
// settlement takes, and the older generation's would turn an exact loss into an estimate.
func TestSpoolSinkRetiredSessionKeepsNoReceipt(t *testing.T) {
	ctx := t.Context()
	ln := &stallListener{}
	h := newSinkHarnessOn(t, ln.wrap)
	a := h.dial(h.key, inst)
	genA := proxyAccept(t, a).Gen
	first := ln.conn(t, 0)
	first.w.hold(t)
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
	waitClosed(t, first.w.held, "the record's ack write")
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
	first.w.release() // the superseded session goes on to the drained reply it read
	waitClosed(t, first.readFailed, "the superseded session's next read")
	b.Close() // the producer is gone, and the sink reads its stream to the end
	h.waitEnded(1)
	loss, err := h.gone(ctx)
	if err != nil || loss.Basis != runnerspool.LossExact || loss.Count != 0 {
		t.Fatalf("loss = %+v, %v; want exact and nothing lost, by the current session's reply", loss, err)
	}
}

// drainedOnce opens a session, commits record 1 and has the sink store the proxy's drained reply, with nothing lost
// yet. It returns the proxy's side of the connection, the generation and the sink's side.
func (h *sinkHarness) drainedOnce(ln *stallListener) (net.Conn, uint64, *stallConn) {
	t := h.t
	t.Helper()
	c := h.dial(h.key, inst)
	gen := proxyAccept(t, c).Gen
	h.record(c, gen, 1, true)
	res := h.drainAsync(t.Context())
	mustRead(t, c, proxy.FrameDrain)
	if err := proxy.WriteSinkFrame(c, proxy.SinkFrame{T: proxy.FrameDrained, Gen: gen, FinalSeq: 1, Consumed: 1}); err != nil {
		t.Fatal(err)
	}
	if r := waitDrain(t, res, 5*time.Second); r.err != nil || r.d.Consumed != 1 {
		t.Fatalf("drain = %+v, %v; want the first reply", r.d, r.err)
	}
	return c, gen, ln.conn(t, 0)
}

// correct sends the drained reply again with one more record lost, as a proxy does for a record it loses after the
// first reply (remoteSink.lostLocked).
func correct(t *testing.T, c net.Conn, gen uint64) {
	t.Helper()
	if err := proxy.WriteSinkFrame(c, proxy.SinkFrame{T: proxy.FrameDrained, Gen: gen, FinalSeq: 1, Consumed: 2}); err != nil {
		t.Fatal(err)
	}
}

// estimate is the loss of settling the run's producer, which committed record 1 and reported nothing lost, with no
// proof: the credit it still held.
func (h *sinkHarness) estimate() runnerspool.Loss {
	h.t.Helper()
	l, err := h.sink.Liability(h.t.Context(), h.id)
	if err != nil || l.Grant == nil {
		h.t.Fatalf("liability %+v, %v", l, err)
	}
	return runnerspool.Loss{Count: uint64(l.Grant.Through - 1), Basis: runnerspool.LossEstimate}
}

// The settlement takes a drained reply as exact once the sink has read the proxy's stream to its normal end after it,
// applying every correction the proxy sent before it closed.
func TestSpoolSinkSettlesOnAReplyReadToTheEnd(t *testing.T) {
	ln := &stallListener{}
	h := newSinkHarnessOn(t, ln.wrap)
	c, gen, _ := h.drainedOnce(ln)
	correct(t, c, gen)
	c.Close()
	h.waitEnded(1)
	want := runnerspool.Loss{Count: 1, Basis: runnerspool.LossExact}
	if loss, err := h.gone(t.Context()); err != nil || loss != want {
		t.Fatalf("loss = %+v, %v; want %+v, by the corrected reply", loss, err, want)
	}
}

// A connection that ends where a new frame would begin but without the proxy's TLS close proves nothing, though the
// sink read every frame on it: a proxy killed after its reply, or one that closed with a correction still unsent, ends
// so. The settlement takes an estimate.
func TestSpoolSinkSettlesARawEndAsAnEstimate(t *testing.T) {
	ln := &stallListener{}
	h := newSinkHarnessOn(t, ln.wrap)
	c, gen, _ := h.drainedOnce(ln)
	correct(t, c, gen)
	// The raw end alone, as a killed process's: a half close, so a frame runnerd sent that this side never read
	// cannot turn it into a reset.
	if err := c.(*tls.Conn).NetConn().(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	h.waitEnded(1)
	want := h.estimate()
	if loss, err := h.gone(t.Context()); err != nil || loss != want {
		t.Fatalf("loss = %+v, %v; want %+v", loss, err, want)
	}
}

// A reply on a stream the sink has not read to the proxy's normal end proves nothing: a correction may be on its way,
// as here, where it has reached the connection but not the sink's reader. The settlement takes an estimate, and so
// does a retry after a settlement that failed, and a stream runnerd closed itself (to renegotiate, or after a failed
// regrant).
func TestSpoolSinkSettlesAnUnreadStreamAsAnEstimate(t *testing.T) {
	t.Run("a retry after a settlement whose context ended", func(t *testing.T) {
		ln := &stallListener{}
		h := newSinkHarnessOn(t, ln.wrap)
		c, gen, sc := h.drainedOnce(ln)
		sc.r.hold(t)
		correct(t, c, gen)
		waitClosed(t, sc.r.held, "the correction's arrival")
		want := h.estimate()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		if _, err := h.gone(ctx); !errors.Is(err, context.Canceled) {
			t.Fatalf("a settlement whose context had ended = %v; want it to fail", err)
		}
		if loss, err := h.gone(t.Context()); err != nil || loss != want {
			t.Fatalf("the retry's loss = %+v, %v; want %+v", loss, err, want)
		}
	})
	t.Run("a stream runnerd closed", func(t *testing.T) {
		ln := &stallListener{}
		h := newSinkHarnessOn(t, ln.wrap)
		c, gen, sc := h.drainedOnce(ln)
		sc.r.hold(t)
		correct(t, c, gen)
		waitClosed(t, sc.r.held, "the correction's arrival")
		h.sink.org.Set(3) // the organisation's version moves, and runnerd ends the session to renegotiate
		sc.r.release()
		h.waitEnded(1)
		want := h.estimate()
		if loss, err := h.gone(t.Context()); err != nil || loss != want {
			t.Fatalf("loss = %+v, %v; want %+v", loss, err, want)
		}
	})
}

// A settlement that comes after Succeed handed the run to a new producer, for the old producer's key, concerns the one
// Succeed found settled: it leaves the new producer alone, whether or not that producer's proxy has connected yet.
func TestSpoolSinkLateSettlementLeavesTheNextProducer(t *testing.T) {
	for _, tc := range []struct {
		name    string
		connect bool
	}{{"before the new accept", false}, {"after the new accept", true}} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			h := newSinkHarness(t)
			c := h.dial(h.key, inst)
			proxyAccept(t, c)
			c.Close()
			if _, err := h.gone(ctx); err != nil {
				t.Fatal(err)
			}
			key, hash, err := newSinkKey()
			if err != nil {
				t.Fatal(err)
			}
			if err := h.sink.Succeed(h.id, hash); err != nil {
				t.Fatal(err)
			}
			if tc.connect {
				proxyAccept(t, h.dial(key, "ffffffffffffffffffffffffffffffff"))
				h.waitReady()
			}
			if loss, err := h.gone(ctx); err != nil || loss != (runnerspool.Loss{}) {
				t.Fatalf("the old producer's late settlement = %+v, %v; want nothing done", loss, err)
			}
			h.sink.mu.Lock()
			r := h.sink.runs[h.id]
			held, live := r.writer != nil, r.sess != nil
			h.sink.mu.Unlock()
			l, err := h.sink.Liability(ctx, h.id)
			if err != nil || !held || live != tc.connect || l.Settled() {
				t.Fatalf("writer held %v, session live %v, liability %+v (%v); want the new producer untouched", held, live, l, err)
			}
		})
	}
}

// A stream that ends inside a frame, after its length or partway through it, did not end where the proxy closes it:
// the frame it began is lost, so the reply before it is no proof, and the settlement takes an estimate. Only a stream
// that ends where a new frame would begin proves it (TestSpoolSinkSettlesOnAReplyReadToTheEnd).
func TestSpoolSinkACutFrameProvesNoReply(t *testing.T) {
	for _, tc := range []struct {
		name string
		wire []byte
	}{
		{"part of a length", []byte{0, 0}},
		{"a length alone", []byte{0, 0, 0, 40}},
		{"part of a body", []byte{0, 0, 0, 40, '{', '"', 't', '"'}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ln := &stallListener{}
			h := newSinkHarnessOn(t, ln.wrap)
			c, _, _ := h.drainedOnce(ln)
			if _, err := c.Write(tc.wire); err != nil {
				t.Fatal(err)
			}
			c.Close() // a TLS close, read as the end of the stream: the cut is the frame's, not the connection's
			h.waitEnded(1)
			want := h.estimate()
			if loss, err := h.gone(t.Context()); err != nil || loss != want {
				t.Fatalf("loss = %+v, %v; want %+v", loss, err, want)
			}
		})
	}
}

// A loss the proxy reported is the least the settlement records. Here the spool is full, so the proxy holds no
// credit, and it reports a decision it dropped without any: a settlement before its stream ends, which takes no
// proof, still records that one, and so does its retry after a first attempt that failed.
func TestSpoolSinkEstimateKeepsAReportedLoss(t *testing.T) {
	ctx := t.Context()
	h := newSinkHarness(t)
	h.fillSpool(false)
	c := h.dial(h.key, inst)
	gen := proxyAccept(t, c).Gen
	if l, err := h.sink.Liability(ctx, h.id); err != nil || l.Grant == nil || l.Grant.Through != 0 {
		t.Fatalf("liability %+v, %v; want a grant of no credit", l, err)
	}
	res := h.drainAsync(ctx)
	mustRead(t, c, proxy.FrameDrain)
	if err := proxy.WriteSinkFrame(c, proxy.SinkFrame{T: proxy.FrameDrained, Gen: gen, FinalSeq: 0, Consumed: 1}); err != nil {
		t.Fatal(err)
	}
	if r := waitDrain(t, res, 5*time.Second); r.err != nil || r.d.Consumed != 1 {
		t.Fatalf("drain = %+v, %v; want the reply", r.d, r.err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := h.gone(cancelled); !errors.Is(err, context.Canceled) {
		t.Fatalf("a settlement whose context had ended = %v; want it to fail", err)
	}
	want := runnerspool.Loss{Count: 1, Basis: runnerspool.LossEstimate}
	if loss, err := h.gone(ctx); err != nil || loss != want {
		t.Fatalf("loss = %+v, %v; want %+v, the reported loss", loss, err, want)
	}
}

// A loss the proxy reported outlives the session it came on: after a reconnect that has sent no reply yet, the
// settlement still records it, though the new session's accept cleared the reply that session would prove.
func TestSpoolSinkEstimateKeepsALossReportedBeforeAReconnect(t *testing.T) {
	ctx := t.Context()
	h := newSinkHarness(t)
	h.fillSpool(false)
	c := h.dial(h.key, inst)
	gen := proxyAccept(t, c).Gen
	res := h.drainAsync(ctx)
	mustRead(t, c, proxy.FrameDrain)
	if err := proxy.WriteSinkFrame(c, proxy.SinkFrame{T: proxy.FrameDrained, Gen: gen, FinalSeq: 0, Consumed: 1}); err != nil {
		t.Fatal(err)
	}
	if r := waitDrain(t, res, 5*time.Second); r.err != nil || r.d.Consumed != 1 {
		t.Fatalf("drain = %+v, %v; want the reply", r.d, r.err)
	}
	if next := proxyAccept(t, h.dial(h.key, inst)).Gen; next == gen {
		t.Fatalf("the reconnect was accepted at generation %d, the first session's", next)
	}
	want := runnerspool.Loss{Count: 1, Basis: runnerspool.LossEstimate}
	if loss, err := h.gone(ctx); err != nil || loss != want {
		t.Fatalf("loss = %+v, %v; want %+v, the loss reported before the reconnect", loss, err, want)
	}
}

// Tick does not wait for a session whose accept is still being written: that session's first grant is still to
// come, and the wait would hold every other run's regrant behind it. The next Tick sends the session what it skipped.
func TestSpoolSinkTickSkipsASessionNotYetReady(t *testing.T) {
	ln := &stallListener{}
	h := newSinkHarnessOn(t, ln.wrap)
	proxyAccept(t, h.dial(h.key, inst))
	first := ln.conn(t, 0)
	first.w.hold(t)
	c := h.dial(h.key, inst)
	// The new session is published, not ready. A new activity epoch gives a regrant a grant to send.
	waitClosed(t, first.w.held, "the close of the superseded session")
	epoch := uuid.New()
	if err := runneractivity.Publish(filepath.Join(h.dir, "spools", h.id.String()), epoch); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	start := time.Now()
	h.sink.Tick(ctx)
	if d := time.Since(start); d > time.Second {
		t.Fatalf("Tick took %v: it waited for a session not yet ready", d)
	}
	first.w.release()
	proxyAccept(t, c)
	h.waitReady()
	h.sink.Tick(ctx)
	if g := mustRead(t, c, proxy.FrameGrant); g.Epoch != epoch {
		t.Fatalf("grant after the skip = %+v; want the new epoch %v", g, epoch)
	}
}
