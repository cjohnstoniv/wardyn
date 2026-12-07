// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runnerio

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
)

// runnerEnd is the runner's end of a test link. Once holdResets is called, a RESET the runner writes waits in
// WriteFrame, keeping the runner's writer, until the link ends; what the org writes still arrives.
type runnerEnd struct {
	*runnerwire.LoopConn
	holding atomic.Bool
	held    chan struct{} // closed when the first RESET is held
	once    sync.Once
	mu      sync.Mutex
	data    map[uint32]int64 // DATA payload bytes the runner has written, by stream
}

func (c *runnerEnd) holdResets() { c.holding.Store(true) }

// sentOn is the DATA payload bytes the runner has written on stream id so far.
func (c *runnerEnd) sentOn(id uint32) int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.data[id]
}

func (c *runnerEnd) WriteFrame(ctx context.Context, f runnerwire.Frame) error {
	if f.Type == runnerwire.TypeReset && c.holding.Load() {
		c.once.Do(func() { close(c.held) })
		<-ctx.Done()
		return ctx.Err()
	}
	err := c.LoopConn.WriteFrame(ctx, f)
	if err == nil && f.Type == runnerwire.TypeData {
		c.mu.Lock()
		if c.data == nil {
			c.data = map[uint32]int64{}
		}
		c.data[f.Stream] += int64(len(f.Payload))
		c.mu.Unlock()
	}
	return err
}

// linkedOrg connects server to an org peer that accepts every output OPEN and hands the stream over, without
// reading it: the org's sink took the OPEN and may reset the stream afterwards. It also returns the runner's end of
// the link, whose writes a test may stall.
func linkedOrg(t *testing.T, server *Server) (*runnerwire.Peer, <-chan *runnerwire.Stream, *runnerEnd) {
	t.Helper()
	return linkedOrgWindow(t, server, 0)
}

// linkedOrgWindow is linkedOrg with both peers' stream window set to window bytes (0 for the default).
func linkedOrgWindow(t *testing.T, server *Server, window int64) (*runnerwire.Peer, <-chan *runnerwire.Stream, *runnerEnd) {
	t.Helper()
	opened := make(chan *runnerwire.Stream, 4)
	o, loop := runnerwire.Loopback()
	r := &runnerEnd{LoopConn: loop, held: make(chan struct{})}
	org := runnerwire.NewPeer(o, runnerwire.PeerConfig{Org: true, StreamWindow: window, OnOpen: func(st *runnerwire.Stream, _ runnerwire.Open) error {
		opened <- st
		return nil
	}})
	var rp *runnerwire.Peer
	rp = runnerwire.NewPeer(r, runnerwire.PeerConfig{StreamWindow: window, OnCall: func(ctx context.Context, id uint32, method string, raw json.RawMessage) (any, error) {
		return server.Call(ctx, rp, id, method, raw)
	}})
	go org.Run(t.Context())
	go rp.Run(t.Context())
	server.Online(rp)
	t.Cleanup(func() { rp.Close(); org.Close(); server.Offline(rp) })
	return org, opened, r
}

// parkedProducer binds run id's output, connects an accepting org and starts a write of size bytes, more than the
// buffer's limit. It returns once the write is parked on the full buffer, with the stream the org took and the
// write's end.
func parkedProducer(t *testing.T, server *Server, id uuid.UUID, size int) (*runnerwire.Peer, *runnerwire.Stream, <-chan error) {
	t.Helper()
	org, st, written, _ := linkedProducer(t, server, id, size)
	return org, st, written
}

// linkedProducer is parkedProducer that also returns the runner's end of the link.
func linkedProducer(t *testing.T, server *Server, id uuid.UUID, size int) (*runnerwire.Peer, *runnerwire.Stream, <-chan error, *runnerEnd) {
	t.Helper()
	return linkedProducerWindow(t, server, id, size, 0)
}

// linkedProducerWindow is linkedProducer over a link whose stream window is window bytes (0 for the default).
func linkedProducerWindow(t *testing.T, server *Server, id uuid.UUID, size int, window int64) (*runnerwire.Peer, *runnerwire.Stream, <-chan error, *runnerEnd) {
	t.Helper()
	w, err := server.Output(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := server.BindOutput(id, "local-"+id.String()); err != nil {
		t.Fatal(err)
	}
	end := runner.BeginOutputDrain(w)
	org, opened, link := linkedOrgWindow(t, server, window)
	var st *runnerwire.Stream
	select {
	case st = <-opened:
	case <-time.After(10 * time.Second):
		t.Fatal("the runner never opened its output")
	}
	written := writeAsync(w, end, pattern(size))
	for deadline := time.Now().Add(10 * time.Second); bufferState(server, id).End < outputLimit; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the write never filled the buffer")
		}
	}
	return org, st, written, link
}

// pattern is n bytes that tell their own offset apart: byte i is i mod 251.
func pattern(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i % 251)
	}
	return b
}

func bufferCopying(server *Server, id uuid.UUID) int {
	server.mu.Lock()
	b := server.outputs[id]
	server.mu.Unlock()
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.copying
}

// waitCopying waits until n streams are copying run id's output.
func waitCopying(t *testing.T, server *Server, id uuid.UUID, n int) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); bufferCopying(server, id) != n; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%d streams copying, want %d", bufferCopying(server, id), n)
		}
	}
}

// waitEnd waits until run id's buffer holds at least end bytes.
func waitEnd(t *testing.T, server *Server, id uuid.UUID, end int64) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); bufferState(server, id).End < end; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the buffer holds %d bytes, want %d", bufferState(server, id).End, end)
		}
	}
}

func awaitWrite(t *testing.T, written <-chan error, what string) {
	t.Helper()
	select {
	case err := <-written:
		if err != nil {
			t.Fatalf("the producer ended with %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal(what)
	}
}

// discard reads st to its end in the background, as an org's sink takes what a recovery sends: the recovery's pin
// then moves on with its reads and holds no producer back.
func discard(st *runnerwire.Stream) { go func() { _, _ = io.Copy(io.Discard, st) }() }

// recoverFrom has the org ask the runner for a recovery copy of run id's output and takes the stream it opens.
func recoverFrom(t *testing.T, org *runnerwire.Peer, id uuid.UUID) *runnerwire.Stream {
	t.Helper()
	var res runnerwire.RecoverResult
	args := runnerwire.RecoverOutputArgs{Ref: placement.RunnerRefPrefix("laptop") + "local-" + id.String()}
	if err := org.Call(t.Context(), runnerwire.MethodRecoverOutput, args, &res); err != nil {
		t.Fatal(err)
	}
	if res.Unrecoverable {
		t.Fatal("the runner holds no copy to recover")
	}
	st, err := org.TakeStream(res.Stream)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// An org that took the output OPEN and then refused the stream (its sink yielded to the process that took the run
// over) wakes a producer parked on the full buffer, as a refused OPEN does: nothing will ACK, so the agent must
// not wait for it.
func TestOutputLateRefusalWakesAParkedProducer(t *testing.T) {
	server := outputServer(t)
	id := uuid.New()
	_, st, written := parkedProducer(t, server, id, outputLimit+outputLimit/8)
	st.Abort(runnerwire.ResetRefused)
	awaitWrite(t, written, "the parked producer was never woken by the late refusal")
	if !bufferLossy(server, id) {
		t.Fatal("the late refusal left the output marked as acknowledged")
	}
}

// takeFrom has the org take n bytes from st, as its sink does before it ACKs them.
func takeFrom(t *testing.T, st *runnerwire.Stream, n int64) {
	t.Helper()
	read := make(chan error, 1)
	go func() { _, err := io.CopyN(io.Discard, st, n); read <- err }()
	if err := waitFor(t, "the org's read of its stream", read); err != nil {
		t.Fatal(err)
	}
}

// The refused stream's own earlier ACKs are not another acker: a producer that refilled the buffer behind them wakes
// at the refusal, with no ACK after it. The org ACKs only what it took from the stream, so the copy is past every byte
// the ACK lets the producer drop.
func TestOutputLateRefusalAfterTheStreamsOwnACKWakesTheProducer(t *testing.T) {
	server := outputServer(t)
	id := uuid.New()
	org, st, written := parkedProducer(t, server, id, 2*outputLimit+outputLimit/8)
	takeFrom(t, st, outputLimit)
	ackOutput(t, org, id, outputLimit)
	waitEnd(t, server, id, 2*outputLimit) // the producer refilled the buffer behind the ACK and is parked again
	select {
	case err := <-written:
		t.Fatalf("the producer ended with %v before the refusal", err)
	default:
	}
	st.Abort(runnerwire.ResetRefused)
	awaitWrite(t, written, "the producer stayed parked after its only stream was refused")
}

// A recovery copy that is still running is another acker: the refusal of the run's own stream marks nothing, and the
// recovery's ACK after it wakes the producer with the output still acknowledged.
func TestOutputLateRefusalWithARecoveryRunningKeepsTheOutputAcknowledged(t *testing.T) {
	server := outputServer(t)
	id := uuid.New()
	handled := make(chan struct{})
	server.streamRefused = func(b *outputBuffer) {
		defer close(handled)
		b.unacknowledgedIfAlone()
	}
	org, st, written := parkedProducer(t, server, id, outputLimit+outputLimit/8)
	discard(recoverFrom(t, org, id))
	waitCopying(t, server, id, 2)
	st.Abort(runnerwire.ResetRefused)
	select {
	case <-handled:
	case <-time.After(20 * time.Second):
		t.Fatal("the runner never handled the refusal")
	}
	if bufferLossy(server, id) {
		t.Fatal("a refusal beside a running recovery marked the output unacknowledged")
	}
	select {
	case err := <-written:
		t.Fatalf("the producer ended with %v with nothing ACKed", err)
	default:
	}
	if err := org.Call(t.Context(), runnerwire.MethodOutputAck, runnerwire.OutputAckArgs{RunID: id, Offset: outputLimit}, nil); err != nil {
		t.Fatal(err)
	}
	awaitWrite(t, written, "the recovery's ACK did not wake the producer")
	if bufferLossy(server, id) {
		t.Fatal("the output was marked unacknowledged though the recovery ACKed")
	}
}

// A recovery stream the org took and then refused is the loss of the last acker too, as the run's own stream is.
func TestOutputRecoveredStreamRefusalWakesTheProducer(t *testing.T) {
	server := outputServer(t)
	id := uuid.New()
	org, st, written := parkedProducer(t, server, id, outputLimit+outputLimit/8)
	st.Abort(runnerwire.ResetCancelled) // the run's own stream ends, refusing nothing
	waitCopying(t, server, id, 0)
	recovery := recoverFrom(t, org, id)
	waitCopying(t, server, id, 1)
	recovery.Abort(runnerwire.ResetRefused)
	awaitWrite(t, written, "the producer stayed parked after the recovery stream was refused")
}

// recoveryRig has the org ask for a recovery of run id's output while the producer is parked on a full buffer. The
// recovery counts its copy and pins its start, then waits in the runnerio's recoveryOpening seam until the test
// releases it, answering open as its OPEN's outcome. result is what the org's call returned.
type recoveryRig struct {
	holding chan struct{}
	release func()
	result  chan recoveryResult
}

type recoveryResult struct {
	res runnerwire.RecoverResult
	st  *runnerwire.Stream
	err error
}

func startHeldRecovery(t *testing.T, server *Server, org *runnerwire.Peer, id uuid.UUID, open error, whileHeld func()) *recoveryRig {
	t.Helper()
	r := &recoveryRig{holding: make(chan struct{}), result: make(chan recoveryResult, 1)}
	release := make(chan struct{})
	var once sync.Once
	r.release = func() { once.Do(func() { close(release) }) }
	t.Cleanup(r.release)
	server.recoveryOpening = func(context.Context) error {
		close(r.holding)
		if whileHeld != nil {
			whileHeld()
		}
		<-release
		return open
	}
	go func() {
		var out recoveryResult
		args := runnerwire.RecoverOutputArgs{Ref: placement.RunnerRefPrefix("laptop") + "local-" + id.String()}
		out.err = org.Call(t.Context(), runnerwire.MethodRecoverOutput, args, &out.res)
		if out.err == nil && !out.res.Unrecoverable {
			out.st, out.err = org.TakeStream(out.res.Stream)
		}
		r.result <- out
	}()
	return r
}

func (r *recoveryRig) await(t *testing.T) recoveryResult {
	t.Helper()
	select {
	case out := <-r.result:
		return out
	case <-time.After(20 * time.Second):
		t.Fatal("the recovery never returned")
		return recoveryResult{}
	}
}

// replay reads the recovery stream's first chunk, checks it is the output's bytes from the offset the recovery
// reported, and ACKs the bytes read, which is what an org does.
func replay(t *testing.T, org *runnerwire.Peer, id uuid.UUID, out recoveryResult, data []byte) {
	t.Helper()
	if out.err != nil || out.res.Unrecoverable {
		t.Fatalf("the recovery = %+v, %v, want a copy", out.res, out.err)
	}
	buf := make([]byte, outputChunk)
	done := make(chan error, 1)
	go func() { _, err := io.ReadFull(out.st, buf); done <- err }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("reading the recovery stream: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the recovery stream delivered no bytes")
	}
	if !bytes.Equal(buf, data[out.res.Gap:out.res.Gap+outputChunk]) {
		t.Fatalf("the recovery's first bytes are not the output from offset %d", out.res.Gap)
	}
	ack := runnerwire.OutputAckArgs{RunID: id, Offset: out.res.Gap + outputChunk}
	if err := org.Call(t.Context(), runnerwire.MethodOutputAck, ack, nil); err != nil {
		t.Fatal(err)
	}
}

// A refusal of the run's own stream while a recovery's OPEN is in flight, after the recovery counted its copy, does
// not force out the bytes the recovery reported: the refusal sees the recovery, marks nothing, and the recovery
// copies the real first bytes, whose ACK then lets the producer finish.
func TestOutputRefusalDuringARecoveryOpenForcesOutNothing(t *testing.T) {
	server := outputServer(t)
	id := uuid.New()
	handled := make(chan struct{})
	server.streamRefused = func(b *outputBuffer) {
		defer close(handled)
		b.unacknowledgedIfAlone()
	}
	size := outputLimit + outputChunk
	org, st, written := parkedProducer(t, server, id, size)
	rig := startHeldRecovery(t, server, org, id, nil, nil)
	awaitHeld(t, rig)
	st.Abort(runnerwire.ResetRefused)
	select {
	case <-handled:
	case <-time.After(20 * time.Second):
		t.Fatal("the runner never handled the refusal")
	}
	if bufferLossy(server, id) {
		t.Fatal("a refusal during a recovery's OPEN marked the output unacknowledged")
	}
	select {
	case err := <-written:
		t.Fatalf("the producer ended with %v: bytes were forced out of a full buffer", err)
	default:
	}
	rig.release()
	replay(t, org, id, rig.await(t), pattern(size))
	awaitWrite(t, written, "the recovery's ACK did not wake the producer")
	if bufferLossy(server, id) {
		t.Fatal("the output was marked unacknowledged though the recovery ACKed")
	}
}

func awaitHeld(t *testing.T, r *recoveryRig) {
	t.Helper()
	select {
	case <-r.holding:
	case <-time.After(20 * time.Second):
		t.Fatal("the recovery never reached its OPEN")
	}
}

// A refusal set aside because a recovery's OPEN was in flight stands when that OPEN fails: the producer is woken at
// once, not left to the ACK wait.
func TestOutputRefusalSetAsideForAFailedRecoveryOpenStillWakesTheProducer(t *testing.T) {
	server := outputServer(t)
	id := uuid.New()
	handled := make(chan struct{})
	server.streamRefused = func(b *outputBuffer) {
		defer close(handled)
		b.unacknowledgedIfAlone()
	}
	org, st, written := parkedProducer(t, server, id, outputLimit+outputChunk)
	rig := startHeldRecovery(t, server, org, id, errors.New("the OPEN failed"), nil)
	awaitHeld(t, rig)
	st.Abort(runnerwire.ResetRefused)
	select {
	case <-handled:
	case <-time.After(20 * time.Second):
		t.Fatal("the runner never handled the refusal")
	}
	if bufferLossy(server, id) {
		t.Fatal("the refusal marked the output while a recovery was still opening")
	}
	rig.release()
	if out := rig.await(t); out.err == nil {
		t.Fatalf("the recovery with a failed OPEN returned %+v", out.res)
	}
	awaitWrite(t, written, "the producer stayed parked after the recovery's OPEN failed")
}

// A buffer that is already marked unacknowledged does not evict the start a recovery reported while its OPEN is in
// flight: the recovery's first bytes are the output's real first bytes.
func TestOutputLossyBufferKeepsTheStartARecoveryReported(t *testing.T) {
	server := outputServer(t)
	id := uuid.New()
	size := outputLimit + outputChunk
	org, _, written := parkedProducer(t, server, id, size)
	rig := startHeldRecovery(t, server, org, id, nil, func() { markLossy(server, id) })
	awaitHeld(t, rig)
	for i := 0; i < 50; i++ { // the woken producer would evict the first part at once
		if bufferStart(server, id) != 0 {
			t.Fatal("a lossy buffer evicted the start a recovery had reported")
		}
		time.Sleep(time.Millisecond)
	}
	rig.release()
	replay(t, org, id, rig.await(t), pattern(size))
	awaitWrite(t, written, "the producer never finished after the recovery's ACK")
}

func bufferStart(server *Server, id uuid.UUID) int64 {
	server.mu.Lock()
	b := server.outputs[id]
	server.mu.Unlock()
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.start()
}

// A refused OPEN while a recovery copy is running marks nothing either: the recovery is an acker.
func TestOutputRefusedOpenWithARecoveryRunningMarksNothing(t *testing.T) {
	server := outputServer(t)
	id := uuid.New()
	org, st, written := parkedProducer(t, server, id, outputLimit+outputLimit/8)
	discard(recoverFrom(t, org, id))
	st.Abort(runnerwire.ResetCancelled) // the run's own stream ends; the recovery copy keeps running
	waitCopying(t, server, id, 1)
	server.mu.Lock()
	b := server.outputs[id]
	server.mu.Unlock()
	b.mu.Lock()
	acks := b.acks
	b.mu.Unlock()
	server.refusedOutput(b, acks) // what a refused OPEN does
	if bufferLossy(server, id) {
		t.Fatal("a refused OPEN beside a running recovery marked the output unacknowledged")
	}
	select {
	case err := <-written:
		t.Fatalf("the producer ended with %v: bytes were forced out of a full buffer", err)
	default:
	}
	if err := org.Call(t.Context(), runnerwire.MethodOutputAck, runnerwire.OutputAckArgs{RunID: id, Offset: outputLimit}, nil); err != nil {
		t.Fatal(err)
	}
	awaitWrite(t, written, "the recovery's ACK did not wake the producer")
}

// The run's own copy is counted from before its OPEN: a refusal of another stream while the org still holds that OPEN
// in its handler sees the copy about to start, and marks nothing.
func TestOutputOwnOpenTheOrgHoldsIsCounted(t *testing.T) {
	server := outputServer(t)
	id := uuid.New()
	if _, err := server.Output(id); err != nil { // no peer yet, so no OPEN
		t.Fatal(err)
	}
	if err := server.BindOutput(id, "local-"+id.String()); err != nil {
		t.Fatal(err)
	}
	entered, release, opened := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var released sync.Once
	o, r := runnerwire.Loopback()
	org := runnerwire.NewPeer(o, runnerwire.PeerConfig{Org: true, OnOpen: func(*runnerwire.Stream, runnerwire.Open) error {
		close(entered) // the run's own OPEN, the only one sent with no call
		<-release
		close(opened)
		return nil
	}})
	var rp *runnerwire.Peer
	rp = runnerwire.NewPeer(r, runnerwire.PeerConfig{OnCall: func(ctx context.Context, call uint32, method string, raw json.RawMessage) (any, error) {
		return server.Call(ctx, rp, call, method, raw)
	}})
	go org.Run(t.Context())
	go rp.Run(t.Context())
	t.Cleanup(func() { rp.Close(); org.Close(); server.Offline(rp) })
	t.Cleanup(func() { released.Do(func() { close(release) }) }) // runs first: a held handler returns
	handled := make(chan struct{})
	server.streamRefused = func(b *outputBuffer) {
		defer close(handled)
		b.unacknowledgedIfAlone()
	}
	recovery := recoverFrom(t, org, id) // a recovery copy, before the runner is online
	waitCopying(t, server, id, 1)
	server.Online(rp) // the run's own OPEN, which the org's handler holds
	awaitClosed(t, entered, "the run's own OPEN never reached the org's handler")
	if n := bufferCopying(server, id); n != 2 {
		t.Fatalf("%d copies counted while the org holds the run's own OPEN, want 2", n)
	}
	recovery.Abort(runnerwire.ResetRefused)
	awaitClosed(t, handled, "the runner never handled the refusal")
	if bufferLossy(server, id) {
		t.Fatal("a refusal while the org held the run's own OPEN marked the output unacknowledged")
	}
	if n := bufferCopying(server, id); n != 1 {
		t.Fatalf("%d copies counted after the recovery ended, want the run's own", n)
	}
	released.Do(func() { close(release) })
	awaitClosed(t, opened, "the org never took the run's own OPEN")
}
