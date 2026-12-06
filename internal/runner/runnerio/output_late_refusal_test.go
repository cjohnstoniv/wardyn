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

// An org that took the output OPEN and then refused the stream (its sink yielded to the process that took the run
// over) wakes a producer parked on the full buffer, as a refused OPEN does: nothing will ACK, so the agent must
// not wait for it.
func TestOutputLateRefusalWakesAParkedProducer(t *testing.T) {
	server := outputServer(t)
	id := uuid.New()
	_, st, written := parkedProducer(t, server, id, outputLimit+outputLimit/8)
	st.Abort(runnerwire.ResetRefused)
	select {
	case err := <-written:
		if err != nil {
			t.Fatalf("the parked write ended with %v", err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the parked producer was never woken by the late refusal")
	}
	if !bufferLossy(server, id) {
		t.Fatal("the late refusal left the output marked as acknowledged")
	}
}

// An ACK that arrives before the late refusal is an acker: it wakes the producer itself, and the refusal that
// follows is stale, so it does not mark the output unacknowledged.
func TestOutputLateRefusalAfterAnACKKeepsTheOutputAcknowledged(t *testing.T) {
	server := outputServer(t)
	id := uuid.New()
	marked := make(chan struct{})
	server.markRefused = func(b *outputBuffer, acks uint64) {
		defer close(marked)
		b.unacknowledgedSince(acks)
	}
	// Twice the limit: the producer parks again after the ACK, so the stream is still open for the refusal.
	org, st, written := parkedProducer(t, server, id, 2*outputLimit+outputLimit/8)
	if err := org.Call(t.Context(), runnerwire.MethodOutputAck, runnerwire.OutputAckArgs{RunID: id, Offset: outputLimit}, nil); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(20 * time.Second); bufferState(server, id).End <= outputLimit; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the ACK did not wake the parked producer")
		}
	}
	st.Abort(runnerwire.ResetRefused)
	select {
	case <-marked:
	case <-time.After(20 * time.Second):
		t.Fatal("the runner never handled the late refusal")
	}
	if bufferLossy(server, id) {
		t.Fatal("a refusal after an ACK marked the output unacknowledged")
	}
	// Let the producer finish, so nothing is left parked.
	if err := org.Call(t.Context(), runnerwire.MethodOutputAck, runnerwire.OutputAckArgs{RunID: id, Offset: bufferState(server, id).End}, nil); err != nil {
		t.Fatal(err)
	}
	if err := waitFor(t, "the producer", written); err != nil {
		t.Fatal(err)
	}
}
