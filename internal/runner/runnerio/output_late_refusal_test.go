// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runnerio

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
)

// acceptingOrg connects server to an org peer that accepts every output OPEN and hands the stream over, without
// reading it: the org's sink took the OPEN and may reset the stream afterwards.
func acceptingOrg(t *testing.T, server *Server) (*runnerwire.Peer, <-chan *runnerwire.Stream) {
	t.Helper()
	opened := make(chan *runnerwire.Stream, 4)
	o, r := runnerwire.Loopback()
	org := runnerwire.NewPeer(o, runnerwire.PeerConfig{Org: true, OnOpen: func(st *runnerwire.Stream, _ runnerwire.Open) error {
		opened <- st
		return nil
	}})
	var rp *runnerwire.Peer
	rp = runnerwire.NewPeer(r, runnerwire.PeerConfig{OnCall: func(ctx context.Context, id uint32, method string, raw json.RawMessage) (any, error) {
		return server.Call(ctx, rp, id, method, raw)
	}})
	go org.Run(t.Context())
	go rp.Run(t.Context())
	server.Online(rp)
	t.Cleanup(func() { rp.Close(); org.Close(); server.Offline(rp) })
	return org, opened
}

// parkedProducer binds run id's output, connects an accepting org and starts a write of size bytes, more than the
// buffer's limit. It returns once the write is parked on the full buffer, with the stream the org took and the
// write's end.
func parkedProducer(t *testing.T, server *Server, id uuid.UUID, size int) (*runnerwire.Peer, *runnerwire.Stream, <-chan error) {
	t.Helper()
	w, err := server.Output(id)
	if err != nil {
		t.Fatal(err)
	}
	if err := server.BindOutput(id, "local-"+id.String()); err != nil {
		t.Fatal(err)
	}
	end := runner.BeginOutputDrain(w)
	org, opened := acceptingOrg(t, server)
	var st *runnerwire.Stream
	select {
	case st = <-opened:
	case <-time.After(10 * time.Second):
		t.Fatal("the runner never opened its output")
	}
	written := writeAsync(w, end, bytes.Repeat([]byte("z"), size))
	for deadline := time.Now().Add(10 * time.Second); bufferState(server, id).End < outputLimit; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the write never filled the buffer")
		}
	}
	return org, st, written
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

// The refused stream's own earlier ACKs are not another acker: a producer that refilled the buffer behind them wakes
// at the refusal, with no ACK after it.
func TestOutputLateRefusalAfterTheStreamsOwnACKWakesTheProducer(t *testing.T) {
	server := outputServer(t)
	id := uuid.New()
	org, st, written := parkedProducer(t, server, id, 2*outputLimit+outputLimit/8)
	if err := org.Call(t.Context(), runnerwire.MethodOutputAck, runnerwire.OutputAckArgs{RunID: id, Offset: outputLimit}, nil); err != nil {
		t.Fatal(err)
	}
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
	recoverFrom(t, org, id)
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
