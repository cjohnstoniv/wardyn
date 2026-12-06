// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package remote

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
)

// attachedStream is the one stream copying into sink, once one is.
func attachedStream(t *testing.T, sink *outputSink) *runnerwire.Stream {
	t.Helper()
	var st *runnerwire.Stream
	waitUntil(t, "a stream is copying into the sink", func() bool {
		sink.mu.Lock()
		defer sink.mu.Unlock()
		for s := range sink.attached {
			st = s
		}
		return st != nil
	})
	return st
}

// blockingBuf is a sink writer whose Write waits until released, as the masker's does once its queue is full.
type blockingBuf struct {
	*endBuf
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *blockingBuf) Write(p []byte) (int, error) {
	b.once.Do(func() { close(b.entered) })
	<-b.release
	return b.endBuf.Write(p)
}

// A stream that ends cleanly finishes its sink at once, though the link is closed behind the runner's CLOSE (the
// holder closes a forwarded stream's WebSocket as soon as it has passed the end on) before the receiver has recorded
// the last bytes. The accounting of those bytes runs on a context the link's end does not cancel; on the stream's own
// it would fail, the sink would stay unfinished, and the sink check would recover the output 30 s later.
func TestOutputCleanEndFinishesTheSinkAfterTheLinkEnds(t *testing.T) {
	ctx := t.Context()
	lctx, endLink := context.WithCancel(ctx)
	defer endLink()
	s, ls := newLauncher(lctx, Options{OutputAccepted: func(ctx context.Context, _ uuid.UUID, _ int64) error {
		return ctx.Err() // a store call that fails on a cancelled context, as the production one does
	}}, nil)
	run := uuid.New()
	// The writer holds the receiver before its accounting, which is where the link's end overtakes it.
	w := &blockingBuf{endBuf: newEndBuf(), entered: make(chan struct{}), release: make(chan struct{})}
	var released sync.Once
	t.Cleanup(func() { released.Do(func() { close(w.release) }) })
	sink := &outputSink{writer: w}
	s.mu.Lock()
	s.outputs[run] = sink
	s.mu.Unlock()

	st, err := ls.run.Open(ctx, runnerwire.Open{Kind: runnerwire.KindOutput, Target: run.String()})
	if err != nil {
		t.Fatal(err)
	}
	writeAll(t, st, "hello")
	if err := st.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	<-w.entered // the receiver is writing "hello", and has recorded and ACKed nothing
	lst := attachedStream(t, sink)
	waitUntil(t, "the runner's CLOSE arrives", func() bool {
		select {
		case <-lst.Done():
			return true
		default:
			return false
		}
	})
	// A reply to a call sent after the CLOSE: the read loop has taken the CLOSE and dropped the stream from its table,
	// so the link's end now cancels the stream's context and resets nothing.
	_ = ls.run.Call(ctx, runnerwire.MethodStatus, nil, nil)
	endLink()
	waitUntil(t, "the stream's context ends with the link", func() bool { return lst.Context().Err() != nil })
	released.Do(func() { close(w.release) })

	select {
	case err := <-w.end:
		if err != nil {
			t.Fatalf("the sink finished with %v, want a clean end", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the sink was not finished after the stream ended cleanly")
	}
	if got := w.String(); got != "hello" {
		t.Fatalf("the sink holds %q, want hello", got)
	}
	if got := ls.ack.Load(); got != 5 {
		t.Fatalf("the runner was ACKed %d, want 5", got)
	}
}

// A write that waits holds up the streams copying into the sink and nothing else: the sink's other readers, its
// naming by a create's reply, the sink check's read and a yield do not wait for it, and a yield's end of the writer's
// drain follows the bytes still being written rather than overtaking them.
func TestOutputSinkWriteDoesNotHoldTheSinkLock(t *testing.T) {
	ctx := t.Context()
	s, _ := newLauncher(ctx, Options{}, nil)
	run := uuid.New()
	w := &blockingBuf{endBuf: newEndBuf(), entered: make(chan struct{}), release: make(chan struct{})}
	var released sync.Once
	t.Cleanup(func() { released.Do(func() { close(w.release) }) })
	sink := &outputSink{writer: w}
	s.mu.Lock()
	s.outputs[run] = sink
	s.mu.Unlock()

	type result struct {
		n   int64
		err error
	}
	written := make(chan result, 1)
	go func() {
		n, err := sink.accept(0, []byte("abc"))
		written <- result{n, err}
	}()
	<-w.entered

	others := make(chan struct{})
	go func() {
		defer close(others)
		s.setSinkRef(sink, "ref")
		sink.stalled(false, true, false, time.Now())
		sink.state()
		s.yieldSink(run, sink)
	}()
	select {
	case <-others:
	case <-time.After(5 * time.Second):
		t.Fatal("a write that waits held the sink's lock")
	}
	select {
	case err := <-w.end:
		t.Fatalf("the drain ended with %v while a write was still in flight", err)
	default:
	}

	released.Do(func() { close(w.release) })
	if r := <-written; r.n != 3 || r.err != nil {
		t.Fatalf("accept = %d, %v, want 3 and no error", r.n, r.err)
	}
	select {
	case err := <-w.end:
		if err != errOutputYielded {
			t.Fatalf("the drain ended with %v, want the yield", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the drain did not end after the write returned")
	}
	if got := w.String(); got != "abc" {
		t.Fatalf("the sink holds %q, want abc", got)
	}
}

// A stream that attaches after a sink yielded is ended as refused, as the streams the yield reset are, so the
// runner marks its buffer unacknowledged.
func TestOutputStreamAttachingAfterAYieldIsRefused(t *testing.T) {
	ctx := t.Context()
	s, _ := newLauncher(ctx, Options{}, nil)
	run := uuid.New()
	sink := addSink(t, s, run, "", newEndBuf(), "")
	s.yieldSink(run, sink)

	// HandleOpen found the sink before the yield took it out of outputs; its copy starts after.
	o, r := runnerwire.Loopback()
	org := runnerwire.NewPeer(o, runnerwire.PeerConfig{Org: true, OnOpen: func(st *runnerwire.Stream, op runnerwire.Open) error {
		go func() { _ = s.receiveOutput(run, sink, st, op.Offset) }()
		return nil
	}})
	runner := runnerwire.NewPeer(r, runnerwire.PeerConfig{})
	go func() { _ = org.Run(ctx) }()
	go func() { _ = runner.Run(ctx) }()

	st, err := runner.Open(ctx, runnerwire.Open{Kind: runnerwire.KindOutput, Target: run.String()})
	if err != nil {
		t.Fatal(err)
	}
	writeAll(t, st, "late")
	_, err = st.Read(make([]byte, 1))
	if got := resetCode(err); got != runnerwire.ResetRefused {
		t.Fatalf("the runner read %v (reset code %d), want a refused reset", err, got)
	}
}
