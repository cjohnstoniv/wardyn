// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runnerio

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
)

// recoveryOpenTimeout bounds a recovery's OPEN, and with it the reservation that keeps its start, however long the
// link's writer takes: the org's stall recovery gives up its recover_output call after 30 s, and an OPEN is one round
// trip on a live link.
const recoveryOpenTimeout = 30 * time.Second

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
				s.copyOutput(ctx, st, b, offset, nil)
				return
			}
			b.endCopy(nil)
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
// ends the count. A recovery's copy also holds pin (reserveRecoveryLocked), which its reads move on and its end lets
// go; the run's own copy holds none. A stream the org took and then refused (its sink yielded to another process) is
// the same refusal as one that answers the OPEN, and it wakes a parked agent the same way, unless another copy of the
// output is still running: that copy's org still ACKs, so the output is not without an acker. Past ACKs on the
// refused stream itself do not count, which is why this does not compare ACK counts as an OPEN's refusal does. A copy
// that fails aborts st, which leaves its RESET to the reply worker: the count ends at once, not when the link's writer
// frees, so a copy that has stopped never stands in for an acker.
func (s *Server) copyOutput(ctx context.Context, st *runnerwire.Stream, b *outputBuffer, offset int64, pin *outputPin) {
	defer func() {
		b.endCopy(pin)
		if reset := (*runnerwire.ResetError)(nil); errors.As(st.Err(), &reset) && reset.Code == runnerwire.ResetRefused {
			s.refusedStream(b)
		}
	}()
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
		n, err := b.pinnedRead(life, pin, offset, data)
		if n > 0 {
			wrote, writeErr := st.Write(data[:n])
			offset += int64(wrote)
			if writeErr != nil {
				st.Abort(runnerwire.ResetInternal)
				return
			}
		}
		if errors.Is(err, io.EOF) {
			_ = st.CloseWrite()
			return
		}
		if err != nil {
			st.Abort(runnerwire.ResetInternal)
			return
		}
	}
}

// refusedStream is the refusal of a stream that was accepted, once its copy has ended.
func (s *Server) refusedStream(b *outputBuffer) {
	if s.streamRefused != nil {
		s.streamRefused(b)
		return
	}
	b.unacknowledgedIfAlone()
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
	var pin *outputPin
	if !lost {
		// Counted, and the start pinned, with the start sample and before the OPEN: a refusal of another stream from
		// here on sees this copy, and no writer evicts the bytes it promised from start, whether or not the buffer
		// is lossy.
		pin = found.reserveRecoveryLocked(start)
	}
	found.mu.Unlock()
	if lost {
		return runnerwire.RecoverResult{Unrecoverable: true}, nil
	}
	// The OPEN runs on the runner's own budget, so the reservation ends on it, not when the org gives up the call.
	// It runs aside: its frames wait for the link's writer, which no budget bounds, and the reservation ends at the
	// budget all the same. A stream opened after the budget copies nothing and is aborted, which never waits on the
	// writer.
	open, cancel := context.WithTimeout(ctx, cmp.Or(s.recoveryOpenWait, recoveryOpenTimeout))
	defer cancel()
	type opened struct {
		st  *runnerwire.Stream
		err error
	}
	done := make(chan opened, 1)
	go func() {
		var o opened
		if s.recoveryOpening != nil {
			o.err = s.recoveryOpening(open)
		}
		if o.err == nil {
			o.st, o.err = peer.Open(open, runnerwire.Open{Kind: runnerwire.KindOutput, Target: args.Ref, Call: id})
		}
		if o.err == nil && s.recoveryOpened != nil {
			s.recoveryOpened(open, o.st)
		}
		done <- o
	}()
	var o opened
	select {
	case o = <-done:
		if o.err == nil && open.Err() != nil {
			o.st.Abort(runnerwire.ResetCancelled)
			o.err = open.Err()
		}
	case <-open.Done():
		o.err = open.Err()
		go func() {
			if late := <-done; late.err == nil {
				late.st.Abort(runnerwire.ResetCancelled)
			}
		}()
	}
	if o.err != nil {
		found.endCopy(pin)
		return nil, o.err
	}
	go s.copyOutput(s.life(peer), o.st, found, start, pin)
	return runnerwire.RecoverResult{Stream: o.st.ID(), Gap: start}, nil
}
