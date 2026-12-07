// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runnerio

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
)

// markLossy marks run id's output as having no acker, waking a producer parked on its full buffer.
func markLossy(server *Server, id uuid.UUID) {
	server.mu.Lock()
	b := server.outputs[id]
	server.mu.Unlock()
	b.mu.Lock()
	b.lossy = true
	b.notify()
	b.mu.Unlock()
}

func bufferPins(server *Server, id uuid.UUID) int {
	server.mu.Lock()
	b := server.outputs[id]
	server.mu.Unlock()
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.pins)
}

func awaitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(20 * time.Second):
		t.Fatal(what)
	}
}

// readChunk fills buf from st, waiting 20 s at most.
func readChunk(t *testing.T, st *runnerwire.Stream, buf []byte) {
	t.Helper()
	done := make(chan error, 1)
	go func() { _, err := io.ReadFull(st, buf); done <- err }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("the recovery stream ended: %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the recovery stream delivered nothing")
	}
}

func ackOutput(t *testing.T, org *runnerwire.Peer, id uuid.UUID, offset int64) {
	t.Helper()
	if err := org.Call(t.Context(), runnerwire.MethodOutputAck, runnerwire.OutputAckArgs{RunID: id, Offset: offset}, nil); err != nil {
		t.Fatal(err)
	}
}

// A recovery copy keeps what it has yet to read in a lossy buffer for as long as it reads, not only up to its first
// read: the producer drops only the parts the copy has passed, and the copy delivers every byte in order, both before
// the org's first ACK and after it.
func TestOutputLossyBufferKeepsWhatARecoveryHasYetToRead(t *testing.T) {
	server := outputServer(t)
	id := uuid.New()
	size := outputLimit + outputLimit/2
	org, _, written := parkedProducer(t, server, id, size)
	recovery := recoverFrom(t, org, id)
	markLossy(server, id) // nothing ACKs: the producer drops its oldest parts as far as the recovery lets it
	data, buf, offset := pattern(size), make([]byte, outputChunk), 0
	next := func() {
		t.Helper()
		readChunk(t, recovery, buf)
		if !bytes.Equal(buf, data[offset:offset+outputChunk]) {
			t.Fatalf("the recovery's bytes at %d are not the output's", offset)
		}
		offset += outputChunk
	}
	// With no ACK, the producer finishes only by dropping the parts the copy has passed.
	for offset < size-outputLimit {
		next()
	}
	awaitWrite(t, written, "the producer never finished behind the recovery")
	if !bufferLossy(server, id) {
		t.Fatal("the output was acknowledged before the org's first ACK")
	}
	for offset < size {
		next()
		ackOutput(t, org, id, int64(offset))
	}
	end := make(chan error, 1)
	go func() { _, err := recovery.Read(buf); end <- err }()
	if err := waitFor(t, "the recovery's end", end); !errors.Is(err, io.EOF) {
		t.Fatalf("after every byte the recovery ended with %v, want its end", err)
	}
}

func TestOutputBufferStalledRecoveryLosesItsPin(t *testing.T) {
	synctest.Test(t, outputStalledRecoveryLosesItsPin)
}

// A recovery copy whose receiver stops reading and never ACKs keeps the part it has yet to read for outputAckWait and
// no longer: a lossy producer waits that long behind it and then drops the part, and the copy's next read is
// unrecoverable, not a wait.
func outputStalledRecoveryLosesItsPin(t *testing.T) {
	b := outputFixture(t)
	t.Cleanup(func() { b.mu.Lock(); b.stopped = io.ErrClosedPipe; b.notify(); b.mu.Unlock() })
	if _, err := b.Write(pattern(outputLimit)); err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	pin := b.reserveRecoveryLocked(0)
	b.lossy = true
	b.mu.Unlock()
	scratch := make([]byte, outputChunk)
	if n, err := b.pinnedRead(t.Context(), pin, 0, scratch); n != outputChunk || err != nil {
		t.Fatalf("the recovery's first read = %d, %v", n, err)
	}
	time.Sleep(time.Second) // the copy reads no more
	done := make(chan error, 1)
	go func() { _, err := b.Write(pattern(2 * outputChunk)); done <- err }()
	parked := func(when string) {
		t.Helper()
		synctest.Wait()
		select {
		case err := <-done:
			t.Fatalf("%s the producer ended with %v, past the recovery's pin", when, err)
		default:
		}
		b.mu.Lock()
		start := b.start()
		b.mu.Unlock()
		if start != outputChunk {
			t.Fatalf("%s the start is %d, want %d: only the part the copy read may go", when, start, outputChunk)
		}
	}
	parked("at once")
	time.Sleep(outputAckWait - 2*time.Second)
	parked("inside the bound")
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the producer waited past the bound behind a recovery that stopped reading")
	}
	if _, err := b.pinnedRead(t.Context(), pin, outputChunk, scratch); !errors.Is(err, runner.ErrOutputUnrecoverable) {
		t.Fatalf("the stalled copy's next read = %v, want unrecoverable", err)
	}
	b.endCopy(pin)
}

// recoveryCall has the org ask the runner for a recovery copy of run id's output in the background and returns the
// call's end.
func recoveryCall(t *testing.T, org *runnerwire.Peer, id uuid.UUID) <-chan error {
	result := make(chan error, 1)
	go func() {
		var res runnerwire.RecoverResult
		args := runnerwire.RecoverOutputArgs{Ref: placement.RunnerRefPrefix("laptop") + "local-" + id.String()}
		result <- org.Call(t.Context(), runnerwire.MethodRecoverOutput, args, &res)
	}()
	return result
}

// A recovery still short of its OPEN when its budget runs out lets go of its reservation then, on the runner's clock,
// though the org's call has no deadline: a lossy producer parked behind it goes on, and the OPEN sent after the
// budget starts no copy and gives the count back once.
func TestOutputRecoveryOpenPastItsBudgetLetsGo(t *testing.T) {
	server := outputServer(t)
	server.recoveryOpenWait = 200 * time.Millisecond
	id := uuid.New()
	org, _, written := parkedProducer(t, server, id, outputLimit+outputChunk)
	late := make(chan struct{})
	server.recoveryOpening = func(ctx context.Context) error {
		markLossy(server, id) // only the reservation keeps the start now
		<-ctx.Done()          // the OPEN is not sent before its budget runs out
		close(late)
		return nil
	}
	result := recoveryCall(t, org, id)
	awaitClosed(t, late, "the recovery's OPEN was never cut off by its budget")
	if err := waitFor(t, "the recovery", result); err == nil {
		t.Fatal("an OPEN sent after its budget started a copy")
	}
	awaitWrite(t, written, "the producer stayed parked behind a recovery past its budget")
	if n := bufferCopying(server, id); n != 1 {
		t.Fatalf("%d copies counted, want the run's own only", n)
	}
	if n := bufferPins(server, id); n != 0 {
		t.Fatalf("%d pins left, want none", n)
	}
}

// fullPinnedBuffer is a full buffer and a recovery's pin that has read its first part, so that only the pin keeps the
// second part: lossy says nothing ACKs, else the org has ACKed every byte.
func fullPinnedBuffer(t *testing.T, lossy bool) (*outputBuffer, *outputPin) {
	t.Helper()
	b := outputFixture(t)
	t.Cleanup(func() { b.mu.Lock(); b.stopped = io.ErrClosedPipe; b.notify(); b.mu.Unlock() })
	if _, err := b.Write(pattern(outputLimit)); err != nil {
		t.Fatal(err)
	}
	if !lossy {
		if err := b.ack(outputLimit); err != nil {
			t.Fatal(err)
		}
	}
	b.mu.Lock()
	pin := b.reserveRecoveryLocked(0)
	b.lossy = lossy
	b.mu.Unlock()
	if n, err := b.pinnedRead(t.Context(), pin, 0, make([]byte, outputChunk)); n != outputChunk || err != nil {
		t.Fatalf("the recovery's first read = %d, %v", n, err)
	}
	return b, pin
}

// writeParked starts a write of two parts into b, a full buffer whose second part a pin keeps: the first goes in at
// once, and the write parks. It returns the write's end.
func writeParked(t *testing.T, b *outputBuffer) <-chan error {
	t.Helper()
	done := make(chan error, 1)
	go func() { _, err := b.Write(pattern(2 * outputChunk)); done <- err }()
	stillParked(t, done, "at once")
	return done
}

// stillParked checks, once every goroutine in the bubble is blocked, that the write has not ended.
func stillParked(t *testing.T, done <-chan error, when string) {
	t.Helper()
	synctest.Wait()
	select {
	case err := <-done:
		t.Fatalf("%s the write ended with %v, past the recovery's pin", when, err)
	default:
	}
}

// wentOn checks, once every goroutine in the bubble is blocked, that the write has ended.
func wentOn(t *testing.T, done <-chan error, what string) {
	t.Helper()
	synctest.Wait()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatal(what)
	}
}

func TestOutputBufferWriterGoesOnAsAPinLapses(t *testing.T) {
	synctest.Test(t, outputWriterGoesOnAsAPinLapses)
}

// A writer that parks behind a pin just before the pin lapses goes on as it lapses, not a whole outputAckWait later:
// the recovery read its first part and stopped, its stream full, and the buffer filled up a moment before
// outputAckWait had passed.
func outputWriterGoesOnAsAPinLapses(t *testing.T) {
	b, pin := fullPinnedBuffer(t, true)
	time.Sleep(outputAckWait - 100*time.Millisecond)
	done := writeParked(t, b)
	time.Sleep(100 * time.Millisecond)
	wentOn(t, done, "the writer stayed parked past the lapse of the pin it parked behind")
	b.endCopy(pin)
}

func TestOutputBufferOtherWakeKeepsAPinsLapse(t *testing.T) {
	synctest.Test(t, outputOtherWakeKeepsAPinsLapse)
}

// Another copy ending a second before a pin lapses wakes the writer parked behind the pin without putting the lapse
// off: the writer goes on as the pin lapses. The org has ACKed every byte, so the wait marks nothing lossy.
func outputOtherWakeKeepsAPinsLapse(t *testing.T) {
	b, pin := fullPinnedBuffer(t, false)
	b.mu.Lock()
	other := b.reserveRecoveryLocked(outputLimit)
	b.mu.Unlock()
	time.Sleep(time.Second)
	done := writeParked(t, b)
	time.Sleep(outputAckWait - 2*time.Second)
	b.endCopy(other)
	stillParked(t, done, "after the other copy ended")
	time.Sleep(time.Second)
	wentOn(t, done, "the writer stayed parked past the pin's lapse after another copy ended")
	b.mu.Lock()
	lossy := b.lossy
	b.mu.Unlock()
	if lossy {
		t.Fatal("a wait for a pin marked an acknowledged output lossy")
	}
	b.endCopy(pin)
}

// linkedOutput binds run id's output with a part in it and connects an org that takes its stream, returning the org
// and the link.
func linkedOutput(t *testing.T, server *Server, id uuid.UUID) (*runnerwire.Peer, *runnerEnd) {
	t.Helper()
	w, err := server.Output(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := server.BindOutput(id, "local-"+id.String()); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(pattern(outputChunk)); err != nil {
		t.Fatal(err)
	}
	org, opened, link := linkedOrg(t, server)
	select {
	case <-opened:
	case <-time.After(10 * time.Second):
		t.Fatal("the runner never opened its output")
	}
	return org, link
}

// released checks that run id's output is back to the run's own copy, with no pin left.
func released(t *testing.T, server *Server, id uuid.UUID) {
	t.Helper()
	waitCopying(t, server, id, 1)
	if n := bufferPins(server, id); n != 0 {
		t.Fatalf("%d pins left, want none", n)
	}
}

// A recovery whose OPEN cannot get onto the link, the link's writer stalled, lets go of its reservation at its budget
// all the same: the OPEN waits for the writer, which no budget bounds, and the recovery does not wait with it.
func TestOutputRecoveryOpenOnAStalledLinkLetsGoAtItsBudget(t *testing.T) {
	server := outputServer(t)
	server.recoveryOpenWait = 200 * time.Millisecond
	id := uuid.New()
	org, link := linkedOutput(t, server, id)
	opening := make(chan struct{})
	server.recoveryOpening = func(context.Context) error {
		link.SetDelay(time.Hour) // until the test ends: each frame written from here on holds the writer
		close(opening)
		return nil
	}
	recoveryCall(t, org, id)
	awaitClosed(t, opening, "the recovery never reached its OPEN")
	released(t, server, id) // within 20 s, while the OPEN still waits on the link
}

// openedLate starts a recovery of run id's output whose OPEN is accepted only as its budget runs out, stalling the
// link's writer first when stall is set. It returns the runner's stream, the org's, which the org took before the
// budget ran out, and the call's end.
func openedLate(t *testing.T, server *Server, id uuid.UUID, stall bool) (*runnerwire.Stream, *runnerwire.Stream, <-chan error) {
	t.Helper()
	server.recoveryOpenWait = 200 * time.Millisecond
	org, link := linkedOutput(t, server, id)
	type streams struct {
		runner, org *runnerwire.Stream
		err         error
	}
	opened := make(chan streams, 1)
	server.recoveryOpened = func(ctx context.Context, st *runnerwire.Stream) {
		taken, err := org.TakeStream(st.ID())
		if stall {
			link.SetDelay(time.Hour) // until the test ends: the RESET waits for the writer
		}
		opened <- streams{st, taken, err}
		<-ctx.Done()
	}
	result := recoveryCall(t, org, id)
	select {
	case got := <-opened:
		if got.err != nil {
			t.Fatal(got.err)
		}
		return got.runner, got.org, result
	case <-time.After(20 * time.Second):
		t.Fatal("the recovery's OPEN was never accepted")
		return nil, nil, nil
	}
}

func resetCancelled(t *testing.T, st *runnerwire.Stream, whose string) {
	t.Helper()
	awaitClosed(t, st.Done(), "the "+whose+" stream was never reset")
	if reset := (*runnerwire.ResetError)(nil); !errors.As(st.Err(), &reset) || reset.Code != runnerwire.ResetCancelled {
		t.Fatalf("the %s stream ended with %v, want cancelled", whose, st.Err())
	}
}

// An OPEN accepted after the recovery's budget starts no copy: the runner resets the stream as cancelled, which is
// what the org sees, and gives the copy's count and pin back.
func TestOutputRecoveryOpenedPastItsBudgetIsCancelled(t *testing.T) {
	server := outputServer(t)
	id := uuid.New()
	_, orgStream, result := openedLate(t, server, id, false)
	if err := waitFor(t, "the recovery", result); err == nil {
		t.Fatal("an OPEN accepted after its budget started a copy")
	}
	resetCancelled(t, orgStream, "org's")
	released(t, server, id)
}

// The same late OPEN on a link whose writer has stalled lets go at the budget: the runner aborts the stream, its RESET
// left to wait for the writer, and does not wait for that RESET to go out.
func TestOutputRecoveryOpenedPastItsBudgetOnAStalledLinkLetsGo(t *testing.T) {
	server := outputServer(t)
	id := uuid.New()
	runnerStream, orgStream, _ := openedLate(t, server, id, true)
	resetCancelled(t, runnerStream, "runner's")
	released(t, server, id) // within 20 s, while the RESET still waits on the link
	if err := orgStream.Err(); err != nil {
		t.Fatalf("the org's stream ended with %v on a stalled link", err)
	}
}

// An ACK of every byte lets the producer drop only what a recovery copy has read: the copy delivers every byte in
// order from its start, and the output is not lossy.
func TestOutputAckedPartsARecoveryHasYetToReadAreKept(t *testing.T) {
	server := outputServer(t)
	id := uuid.New()
	size := outputLimit + outputLimit/2
	org, _, written := parkedProducer(t, server, id, size)
	recovery := recoverFrom(t, org, id)
	ackOutput(t, org, id, outputLimit) // the org has the whole buffer: only the recovery's pin keeps it now
	data, buf := pattern(size), make([]byte, outputChunk)
	for offset := 0; offset < size; offset += outputChunk {
		readChunk(t, recovery, buf)
		if !bytes.Equal(buf, data[offset:offset+outputChunk]) {
			t.Fatalf("the recovery's bytes at %d are not the output's", offset)
		}
	}
	awaitWrite(t, written, "the producer never finished behind the recovery")
	if bufferLossy(server, id) {
		t.Fatal("an acknowledged output went lossy behind a recovery")
	}
}

func TestOutputBufferSecondWriterWaitsAfterAnotherMakesRoom(t *testing.T) {
	synctest.Test(t, outputSecondWriterWaitsAfterAnotherMakesRoom)
}

// Two writers parked behind a pin on an acknowledged part, for longer than outputAckWait: when the pin lapses, one
// takes the acknowledged room and fills it, and the other then waits a whole outputAckWait for an ACK of the
// unacknowledged part now oldest before it marks the output lossy and drops it.
func outputSecondWriterWaitsAfterAnotherMakesRoom(t *testing.T) {
	b := outputFixture(t)
	t.Cleanup(func() { b.mu.Lock(); b.stopped = io.ErrClosedPipe; b.notify(); b.mu.Unlock() })
	if _, err := b.Write(pattern(outputLimit)); err != nil {
		t.Fatal(err)
	}
	if err := b.ack(2 * outputChunk); err != nil { // the first two parts
		t.Fatal(err)
	}
	b.mu.Lock()
	pin := b.reserveRecoveryLocked(0)
	b.mu.Unlock()
	scratch := make([]byte, outputChunk)
	if n, err := b.pinnedRead(t.Context(), pin, 0, scratch); n != outputChunk || err != nil {
		t.Fatalf("the recovery's first read = %d, %v", n, err)
	}
	done := make(chan error, 2)
	write := func(size int) {
		go func() { _, err := b.Write(pattern(size)); done <- err }()
		synctest.Wait()
	}
	write(2 * outputChunk) // takes the first part's room, then parks behind the pin on the second
	write(outputChunk)     // parks behind the pin at once
	time.Sleep(outputAckWait - time.Second)
	if n, err := b.pinnedRead(t.Context(), pin, outputChunk, scratch[:1]); n != 1 || err != nil { // still reading
		t.Fatalf("the recovery's second read = %d, %v", n, err)
	}
	time.Sleep(outputAckWait) // the pin lapses
	synctest.Wait()
	state := func() (ended int, start int64, lossy bool) {
		b.mu.Lock()
		defer b.mu.Unlock()
		return len(done), b.start(), b.lossy
	}
	if ended, start, lossy := state(); ended != 1 || start != 2*outputChunk || lossy {
		t.Fatalf("as the pin lapsed: %d writes ended, start %d, lossy %v; want one, %d, not lossy",
			ended, start, lossy, 2*outputChunk)
	}
	time.Sleep(outputAckWait - time.Second)
	synctest.Wait()
	if ended, _, _ := state(); ended != 1 {
		t.Fatal("the second writer dropped an unacknowledged part before outputAckWait")
	}
	time.Sleep(time.Second)
	synctest.Wait()
	if ended, _, lossy := state(); ended != 2 || !lossy {
		t.Fatalf("after outputAckWait: %d writes ended, lossy %v; want both, lossy", ended, lossy)
	}
	for range 2 {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	b.endCopy(pin)
}

// A copy that fails while the link's writer is stalled ends its count at once, its RESET left to wait for the writer,
// so it does not stand in for an acker: another stream's refusal still wakes the producer. Here the run's own copy
// falls behind what the org took through a recovery and ACKed, and fails reading below the buffer's start.
func TestOutputCopyFailingOnAStalledLinkLeavesARefusalStanding(t *testing.T) {
	server := outputServer(t)
	id := uuid.New()
	// A window one byte over a whole number of chunks: the last byte on the wire shows the copier is inside a write
	// of its next chunk with no credit left, so it is stalled, not merely between reads.
	const window = runnerwire.StreamWindow + 1
	org, own, written, link := linkedProducerWindow(t, server, id, 2*outputLimit+outputLimit/8, window)
	link.holdResets()
	// The run's own copy starts at 0 and has no ACK to move it: it can only fill the window and stall, before the
	// recovery's ACK moves the start past it.
	for deadline := time.Now().Add(20 * time.Second); link.sentOn(own.ID()) < window; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("the run's own copy sent %d bytes, want %d before it stalls", link.sentOn(own.ID()), window)
		}
	}
	recovery := recoverFrom(t, org, id)
	takeFrom(t, recovery, outputLimit)
	ackOutput(t, org, id, outputLimit)
	waitEnd(t, server, id, 2*outputLimit) // the producer refilled behind the ACK, past the run's own copy
	takeFrom(t, recovery, outputLimit)    // the recovery has sent every byte and waits for more
	if n := bufferCopying(server, id); n != 2 {
		t.Fatalf("%d copies before the stall, want the run's own and the recovery", n)
	}
	readChunk(t, own, make([]byte, outputChunk)) // credit for the own copy, which sends its chunk and reads below the start
	awaitClosed(t, link.held, "the run's own copy never failed")
	waitCopying(t, server, id, 1) // within 20 s, while its RESET still waits on the link
	recovery.Abort(runnerwire.ResetRefused)
	awaitWrite(t, written, "a copy that had failed kept the recovery's refusal from waking the producer")
	if !bufferLossy(server, id) {
		t.Fatal("the refusal of the last acker left the output acknowledged")
	}
}
