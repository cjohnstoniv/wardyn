// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runnerio

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
)

func (s *Server) sendOutput(peer *runnerwire.Peer, id uuid.UUID, b *outputBuffer) {
	ctx := s.life(peer)
	b.mu.Lock()
	offset, acks := b.state.Ack, b.acks
	b.mu.Unlock()
	go func() {
		delay := 50 * time.Millisecond
		for {
			// The copy is counted from before the OPEN, so no refusal of another stream sees this one missing in the
			// interval between the org taking the OPEN and the copy starting.
			b.beginCopy()
			st, err := peer.Open(ctx, runnerwire.Open{Kind: runnerwire.KindOutput, Target: id.String(), Offset: offset})
			if err == nil {
				s.copyOutput(ctx, st, b, offset)
				return
			}
			b.endCopy()
			var reset *runnerwire.ResetError
			if !errors.As(err, &reset) {
				return
			}
			if reset.Code == runnerwire.ResetRefused {
				// The org holds no sink for this run (it restarted): nothing will
				// ACK until it recovers the run, so the agent must not wait for it.
				s.refusedOutput(b, acks)
			}
			if reset.Code != runnerwire.ResetCapacity {
				return
			}
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			delay = min(2*delay, time.Second)
		}
	}()
}

// refusedOutput marks b as having no acker, unless an ACK came after acks was read or a copy is running (see
// unacknowledgedSince).
func (s *Server) refusedOutput(b *outputBuffer, acks uint64) {
	if s.markRefused != nil {
		s.markRefused(b, acks)
		return
	}
	b.unacknowledgedSince(acks)
}

// copyOutput copies b to st from offset until the output ends, st ends or ctx does. It serves a run's own output
// stream and a recovery's, and the caller has counted the copy (beginCopy) before the OPEN that made st: copyOutput
// ends the count. A stream the org took and then refused (its sink yielded to another process) is the same
// refusal as one that answers the OPEN, and it wakes a parked agent the same way, unless another copy of the
// output is still running: that copy's org still ACKs, so the output is not without an acker. Past ACKs on the
// refused stream itself do not count, which is why this does not compare ACK counts as an OPEN's refusal does.
func (s *Server) copyOutput(ctx context.Context, st *runnerwire.Stream, b *outputBuffer, offset int64) {
	s.copyOutputHeld(ctx, st, b, offset, false)
}

func (s *Server) copyOutputHeld(ctx context.Context, st *runnerwire.Stream, b *outputBuffer, offset int64, held bool) {
	defer func() {
		b.endCopy()
		if reset := (*runnerwire.ResetError)(nil); errors.As(st.Err(), &reset) && reset.Code == runnerwire.ResetRefused {
			s.refusedStream(b)
		}
	}()
	s.copyBytes(ctx, st, b, offset, held)
}

// refusedStream is the refusal of a stream that was accepted, once its copy has ended.
func (s *Server) refusedStream(b *outputBuffer) {
	if s.streamRefused != nil {
		s.streamRefused(b)
		return
	}
	b.unacknowledgedIfAlone()
}

// copyRecovered is copyOutput for a recovery, whose start was held (reserveRecoveryLocked) until its first read.
func (s *Server) copyRecovered(ctx context.Context, st *runnerwire.Stream, b *outputBuffer, start int64) {
	s.copyOutputHeld(ctx, st, b, start, true)
}

func (s *Server) copyBytes(ctx context.Context, st *runnerwire.Stream, b *outputBuffer, offset int64, held bool) {
	if held {
		defer func() {
			if held {
				b.holdEnd()
			}
		}()
	}
	life, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		select {
		case <-st.Done():
			cancel()
		case <-life.Done():
		}
	}()
	data := make([]byte, outputChunk)
	for {
		n, err := b.read(life, offset, data)
		if held {
			held = false
			b.holdEnd()
		}
		if n > 0 {
			wrote, writeErr := st.Write(data[:n])
			offset += int64(wrote)
			if writeErr != nil {
				_ = st.Reset(runnerwire.ResetInternal)
				return
			}
		}
		if errors.Is(err, io.EOF) {
			_ = st.CloseWrite()
			return
		}
		if err != nil {
			_ = st.Reset(runnerwire.ResetInternal)
			return
		}
	}
}

func (s *Server) outputAck(raw json.RawMessage) error {
	args, err := decode[runnerwire.OutputAckArgs](raw)
	if err != nil {
		return err
	}
	if args.RunID == uuid.Nil {
		return runnerwire.Refuse("output run id required")
	}
	s.mu.Lock()
	b := s.outputs[args.RunID]
	s.mu.Unlock()
	if b == nil {
		return runner.ErrOutputUnrecoverable
	}
	if err := b.ack(args.Offset); err != nil {
		return runnerwire.Refuse("output acknowledgment failed: %v", err)
	}
	return nil
}

func (s *Server) recoverOutput(ctx context.Context, peer *runnerwire.Peer, id uint32, raw json.RawMessage) (any, error) {
	args, err := decode[runnerwire.RecoverOutputArgs](raw)
	if err != nil {
		return nil, err
	}
	ref, err := s.local(args.Ref)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	var found *outputBuffer
	for _, b := range s.outputs {
		b.mu.Lock()
		match := b.state.Ref == ref
		b.mu.Unlock()
		if match {
			found = b
			break
		}
	}
	s.mu.Unlock()
	if found == nil {
		return runnerwire.RecoverResult{Unrecoverable: true}, nil
	}
	found.mu.Lock()
	// Bytes already discarded (acknowledged by an org process that has since gone) leave a gap: the
	// copy starts after them, and only for an org that says it can mark one.
	start := found.start()
	lost := (start != 0 && !args.Gap) || found.interrupted || found.stopped != nil || found.state.Failure != ""
	if !lost {
		// Counted, and the start held, with the start sample and before the OPEN: a refusal of another stream from
		// here on sees this copy, and no writer evicts the bytes it promised from start, whether or not the buffer
		// is lossy.
		found.reserveRecoveryLocked(start)
	}
	found.mu.Unlock()
	if lost {
		return runnerwire.RecoverResult{Unrecoverable: true}, nil
	}
	var st *runnerwire.Stream
	if s.recoveryOpening != nil {
		err = s.recoveryOpening(ctx)
	}
	if err == nil {
		st, err = peer.Open(ctx, runnerwire.Open{Kind: runnerwire.KindOutput, Target: args.Ref, Call: id})
	}
	if err != nil {
		found.abandonRecovery()
		return nil, err
	}
	go s.copyRecovered(s.life(peer), st, found, start)
	return runnerwire.RecoverResult{Stream: st.ID(), Gap: start}, nil
}
