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

// A recovery whose OPEN is still pending when its budget runs out lets go of its reservation then, on the runner's
// clock, though the org's call has no deadline: a lossy producer parked behind it goes on, and the OPEN's acceptance
// after the budget starts no copy and gives the count back once.
func TestOutputRecoveryOpenPastItsBudgetLetsGo(t *testing.T) {
	server := outputServer(t)
	server.recoveryOpenWait = 200 * time.Millisecond
	id := uuid.New()
	org, _, written := parkedProducer(t, server, id, outputLimit+outputChunk)
	late := make(chan struct{})
	server.recoveryOpening = func(ctx context.Context) error {
		markLossy(server, id) // only the reservation keeps the start now
		<-ctx.Done()          // the OPEN is still pending when its budget runs out
		close(late)
		return nil // and is accepted after it
	}
	result := make(chan error, 1)
	go func() {
		var res runnerwire.RecoverResult
		args := runnerwire.RecoverOutputArgs{Ref: placement.RunnerRefPrefix("laptop") + "local-" + id.String()}
		result <- org.Call(t.Context(), runnerwire.MethodRecoverOutput, args, &res)
	}()
	awaitClosed(t, late, "the recovery's OPEN was never cut off by its budget")
	if err := waitFor(t, "the recovery", result); err == nil {
		t.Fatal("an OPEN accepted after its budget started a copy")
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
