// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package remote

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
)

// awaitSignal waits for ch to close, 5 s at most, so a handler that never gets there fails the test by name.
func awaitSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting: %s", what)
	}
}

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
	awaitSignal(t, w.entered, "the receiver writing hello") // it has recorded and ACKed nothing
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
	awaitSignal(t, w.entered, "the writer being entered")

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
	select {
	case r := <-written:
		if r.n != 3 || r.err != nil {
			t.Fatalf("accept = %d, %v, want 3 and no error", r.n, r.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("accept did not return after its write was released")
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
	// The receiver half-closes first, so a Read could return EOF before the RESET: wait for the stream's end.
	select {
	case <-st.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the stream was never ended")
	}
	if got := resetCode(st.Err()); got != runnerwire.ResetRefused {
		t.Fatalf("the stream ended with %v (reset code %d), want a refused reset", st.Err(), got)
	}
}

// An output open that finds its sink already yielded is refused at the OPEN, not accepted and reset after: the
// check that the sink is still owned and the attaching of the stream are one step.
func TestOutputOpenAfterAYieldIsRefusedAtTheOpen(t *testing.T) {
	ctx := t.Context()
	s, ls := newLauncher(ctx, Options{}, nil)
	run := uuid.New()
	sink := addSink(t, s, run, "", newEndBuf(), "")
	sink.mu.Lock()
	sink.dropped = true // the yield has taken the sink; it has not yet left outputs
	sink.mu.Unlock()

	_, err := ls.run.Open(ctx, runnerwire.Open{Kind: runnerwire.KindOutput, Target: run.String()})
	if got := resetCode(err); got != runnerwire.ResetRefused {
		t.Fatalf("the open ended with %v (reset code %d), want a refused reset", err, got)
	}
	if _, n := sink.state(); n != 0 {
		t.Fatalf("%d streams attached to a yielded sink", n)
	}
}

// A clean CLOSE that arrives while the store call recording the last bytes is waiting does not leave the sink
// unfinished when the link closes behind it: the failed recording is repeated on a context the link does not end.
func TestOutputCleanEndDuringTheStoreCallFinishesTheSink(t *testing.T) {
	ctx := t.Context()
	lctx, endLink := context.WithCancel(ctx)
	defer endLink()
	calling, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	var released sync.Once
	t.Cleanup(func() { released.Do(func() { close(release) }) })
	s, ls := newLauncher(lctx, Options{OutputAccepted: func(ctx context.Context, _ uuid.UUID, _ int64) error {
		if calls.Add(1) == 1 {
			close(calling)
			<-release
		}
		return ctx.Err()
	}}, nil)
	run := uuid.New()
	w := newEndBuf()
	sink := addSink(t, s, run, "", w, "")

	st, err := ls.run.Open(ctx, runnerwire.Open{Kind: runnerwire.KindOutput, Target: run.String()})
	if err != nil {
		t.Fatal(err)
	}
	writeAll(t, st, "hello")
	awaitSignal(t, calling, "the store call for hello") // waiting, on the stream's context, which is live
	if err := st.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	lst := attachedStream(t, sink)
	waitUntil(t, "the runner's CLOSE arrives", func() bool { return endedCleanly(lst) })
	_ = ls.run.Call(ctx, runnerwire.MethodStatus, nil, nil) // answered after the read loop took the CLOSE
	endLink()
	waitUntil(t, "the stream's context ends with the link", func() bool { return lst.Context().Err() != nil })
	released.Do(func() { close(release) })

	select {
	case err := <-w.end:
		if err != nil {
			t.Fatalf("the sink finished with %v, want a clean end", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the sink was not finished after the stream ended cleanly during the store call")
	}
	if got := calls.Load(); got < 2 {
		t.Fatalf("the store was called %d times, want the failed call repeated", got)
	}
}

// A yield that takes the sink after a stream's clean end, while the receiver finishes its accounting on a context
// the yield's reset does not cancel, ends the sink with the yield: the receiver's own end of the stream must not
// finish the sink as clean ahead of it.
func TestOutputYieldAfterACleanEndIsNotACleanFinish(t *testing.T) {
	ctx := t.Context()
	accounting, releaseAccounting := make(chan struct{}), make(chan struct{})
	yielding, releaseYield := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	var accOnce, yieldOnce sync.Once
	relAccounting := func() { accOnce.Do(func() { close(releaseAccounting) }) }
	relYield := func() { yieldOnce.Do(func() { close(releaseYield) }) }
	t.Cleanup(func() { relAccounting(); relYield() })
	s, ls := newLauncher(ctx, Options{
		OutputAccepted: func(context.Context, uuid.UUID, int64) error {
			if calls.Add(1) == 2 { // the accounting at the stream's EOF, after the bytes' own
				close(accounting)
				<-releaseAccounting
			}
			return nil
		},
		OutputYielded: func(uuid.UUID) { close(yielding); <-releaseYield },
	}, nil)
	run := uuid.New()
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
	writeAll(t, st, "x")
	if err := st.CloseWrite(); err != nil {
		t.Fatal(err)
	}
	awaitSignal(t, w.entered, "the receiver writing")
	lst := attachedStream(t, sink)
	waitUntil(t, "the runner's CLOSE arrives", func() bool { return endedCleanly(lst) })
	released.Do(func() { close(w.release) })
	awaitSignal(t, accounting, "the receiver's accounting at EOF") // it has read the stream's EOF and is accounting for it, the end already clean
	go s.yieldSink(run, sink)
	awaitSignal(t, yielding, "the yield callback") // the sink is taken and its streams reset; its own finish waits behind this callback
	relAccounting()
	waitUntil(t, "the receiver returns", func() bool { _, n := sink.state(); return n == 0 })
	relYield()

	select {
	case err := <-w.end:
		if err != errOutputYielded {
			t.Fatalf("the sink finished with %v, want the yield", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the sink was never finished")
	}
}

// failingBuf is a sink writer whose Write waits until released and then fails.
type failingBuf struct {
	*endBuf
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (b *failingBuf) Write([]byte) (int, error) {
	b.once.Do(func() { close(b.entered) })
	<-b.release
	return 0, errors.New("disk full")
}

// A sink that yielded while a write was in flight ends with the yield, though the write then fails: the failed
// write's finish must not come ahead of the yield's own, which waits on its callback.
func TestOutputYieldedSinkDoesNotEndWithAWriteError(t *testing.T) {
	ctx := t.Context()
	yielding, releaseYield := make(chan struct{}), make(chan struct{})
	var yieldOnce sync.Once
	relYield := func() { yieldOnce.Do(func() { close(releaseYield) }) }
	t.Cleanup(relYield)
	s, ls := newLauncher(ctx, Options{OutputYielded: func(uuid.UUID) { close(yielding); <-releaseYield }}, nil)
	run := uuid.New()
	w := &failingBuf{endBuf: newEndBuf(), entered: make(chan struct{}), release: make(chan struct{})}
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
	writeAll(t, st, "x")
	awaitSignal(t, w.entered, "the receiver writing")
	go s.yieldSink(run, sink)
	awaitSignal(t, yielding, "the yield callback") // the sink is taken; its own finish waits behind the callback
	released.Do(func() { close(w.release) })
	waitUntil(t, "the receiver returns", func() bool { _, n := sink.state(); return n == 0 })
	relYield()

	select {
	case err := <-w.end:
		if err != errOutputYielded {
			t.Fatalf("the sink finished with %v, want the yield", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the sink was never finished")
	}
}

// A recovery's answer that the output cannot be recovered, arriving after a yield has taken the sink, does not end
// the sink: the yield's own finish is its end.
func TestOutputStaleUnrecoverableAnswerDoesNotEndAYieldedSink(t *testing.T) {
	ctx := t.Context()
	asked, answer := make(chan struct{}), make(chan struct{})
	yielding, releaseYield := make(chan struct{}), make(chan struct{})
	var askOnce, answerOnce, yieldOnce sync.Once
	relAnswer := func() { answerOnce.Do(func() { close(answer) }) }
	relYield := func() { yieldOnce.Do(func() { close(releaseYield) }) }
	t.Cleanup(func() { relAnswer(); relYield() })
	s, _ := newLauncher(ctx, Options{OutputYielded: func(uuid.UUID) { close(yielding); <-releaseYield }},
		func(ctx context.Context, _ *runnerwire.Peer, _ uint32, _ runnerwire.RecoverOutputArgs) (any, error) {
			askOnce.Do(func() { close(asked) })
			select {
			case <-answer:
			case <-ctx.Done():
			}
			return runnerwire.RecoverResult{Unrecoverable: true}, nil
		})
	run := uuid.New()
	w := newEndBuf()
	sink := addSink(t, s, run, "", w, "")
	recovered := make(chan struct{})
	go func() { s.recoverStalled(run, sink, "runner:x/a"); close(recovered) }()
	awaitSignal(t, asked, "the recovery call")
	go s.yieldSink(run, sink)
	awaitSignal(t, yielding, "the yield callback") // the sink is taken; its own finish waits behind the callback
	relAnswer()
	awaitSignal(t, recovered, "the recovery returning")
	relYield()

	select {
	case err := <-w.end:
		if err != errOutputYielded {
			t.Fatalf("the sink finished with %v, want the yield", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the sink was never finished")
	}
}

// ackRefusing is a launcher's transport whose runner refuses every output ACK with err.
type ackRefusing struct {
	*launcherSession
	err error
}

func (a ackRefusing) Call(ctx context.Context, method string, args, result any, opts ...runnerwire.CallOption) error {
	if method == runnerwire.MethodOutputAck {
		return a.err
	}
	return a.launcherSession.Call(ctx, method, args, result, opts...)
}

// An ACK the runner refuses, on a live stream, ends the sink with that refusal and closes the stream: the runner's
// buffer acknowledges nothing more, so the receiver must not go on writing bytes it can never ACK.
func TestOutputRefusedACKFinishesTheSink(t *testing.T) {
	ctx := t.Context()
	s, ls := newLauncher(ctx, Options{}, nil)
	refused := errors.New("output acknowledgment failed: disk full")
	s.t = ackRefusing{ls, refused}
	run := uuid.New()
	w := newEndBuf()
	addSink(t, s, run, "", w, "")

	st, err := ls.run.Open(ctx, runnerwire.Open{Kind: runnerwire.KindOutput, Target: run.String()})
	if err != nil {
		t.Fatal(err)
	}
	writeAll(t, st, "hello")
	select {
	case err := <-w.end:
		if !errors.Is(err, refused) {
			t.Fatalf("the sink finished with %v, want the refused ACK", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the sink was not finished after its ACK was refused")
	}
	if got := w.String(); got != "hello" {
		t.Fatalf("the sink holds %q, want hello", got)
	}
	select {
	case <-st.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("the stream was not closed after its ACK was refused")
	}
}
