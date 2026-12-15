// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runnerwire

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// ackEvery is how many sequenced frames a peer receives between ACKs.
const (
	ackEvery = 8
	ackBytes = 64 << 10
	// ackFlush bounds how long a received frame goes unacknowledged on a link that sends nothing more: the
	// sender may be waiting for that frame's replay room.
	ackFlush = 50 * time.Millisecond
)

// MaxStreams bounds the byte streams a connection holds open, parked ones and
// aborted ones whose RESET is still due included: an OPEN past it, ours or the
// peer's, is refused. A constant, not a knob.
const MaxStreams = 256

// maxStreamReplies bounds the RESET and OPEN_OK answers to OPENs that wait
// for the writer. A peer that opens faster than this side can answer fills it,
// and the session ends.
const maxStreamReplies = 2 * MaxStreams

// CallHandler serves one incoming CALL. A ctx cancelled by the caller's RESET
// means the caller stopped waiting. The result is marshalled into the REPLY; an
// error becomes the typed REPLY error through ErrorFor.
type CallHandler func(ctx context.Context, id uint32, method string, args json.RawMessage) (any, error)

// PeerConfig wires one side of an established session.
type PeerConfig struct {
	Org bool
	// OnCall serves incoming calls; nil refuses every call.
	OnCall CallHandler
	// OnEvent receives EVENT frames (org side), in order, on the read loop.
	OnEvent func(Event)
	// OnOpen accepts an incoming byte stream that belongs to no call; an error
	// refuses it. It must not block.
	OnOpen func(s *Stream, o Open) error
	// OnControl receives the session-level frames the peer does not act on
	// itself: PENDING, STATE, READY, LEASE, GOAWAY, REVOKED and CURRENT_ACTIVITY.
	OnControl func(Frame)
	// Checked handlers replace their unchecked counterpart when set. A failed
	// durable ingest must not advance the received/ACK cursor.
	OnEventChecked   func(Event) error
	OnControlChecked func(Frame) error
	// Replay and LastReceived carry a session's sequencing across a reconnect:
	// the buffer the previous connection used (frames still un-ACKed) and the
	// last sequenced frame received from the peer. Zero values start a fresh
	// session at sequence 1.
	Replay       *ReplayBuffer
	LastReceived uint64
	// NextID and AbandonedCalls retain the call-id space after a link drop.
	// Callers fail offline; their late, replayed replies are still legitimate.
	NextID         uint32
	AbandonedCalls []uint32
	// StreamWindow is the per-stream window agreed in AUTH_OK for this connection; 0 means StreamWindow. The
	// connection window follows it (connWindowFor). Both peers of a link must use the same value.
	StreamWindow int64
}

// writeLock is a link's writer: one frame on the connection at a time. It is a one-slot channel, not a
// sync.Mutex, so a sender queued behind a stalled write (the ACK worker, a reply, a PING) is durably blocked:
// in a synctest bubble the fake clock still advances to the stalled write's end.
type writeLock chan struct{}

func (l writeLock) Lock()   { l <- struct{}{} }
func (l writeLock) Unlock() { <-l }

// Peer multiplexes calls, events and byte streams over one established Conn
// (the handshake has already run). It assigns sequence numbers, keeps the
// replay buffer and answers PING; resume across connections is the session's.
type Peer struct {
	conn Conn
	cfg  PeerConfig

	ctx    context.Context
	cancel context.CancelFunc

	wmu    writeLock
	replay *ReplayBuffer

	connSend           *Credit
	streamWin, connWin int64 // this connection's windows (PeerConfig.StreamWindow)

	// prior is how many sessions this process had completed before this one (Client.prior); 0 for a peer made
	// any other way.
	prior int

	mu        sync.Mutex
	ids       *IDAllocator
	calls     map[uint32]*pendingCall
	inCalls   map[uint32]context.CancelFunc
	streams   map[uint32]*Stream
	parked    map[uint32]*Stream
	byCall    map[uint32][]uint32
	recvSeq   uint64
	recvAcks  int
	recvBytes int
	ackTimer  *time.Timer // under mu: set while received frames await their ACK
	connPend  int64
	held      atomic.Int64 // received bytes not yet read by a stream's reader
	err       error
	done      chan struct{}
	stopped   chan struct{}
	lastPong  atomic.Pointer[time.Time]
	ackWake   chan struct{}
	// writing is when the write in progress began, nil between writes.
	writing atomic.Pointer[time.Time]
	// pongDue (the latest PING payload) and owed (dropped connection credit)
	// wait under mu for the one worker that answers them.
	pongDue   []byte
	owed      int64
	answers   []Frame // under mu: RESET and OPEN_OK for OPENs, in order
	replyWake chan struct{}
	// resetDue is the RESETs Stream.Abort left for the reply worker, oldest first, under mu. Each still
	// counts against MaxStreams until it is written, the peer's RESET for its stream crosses it, or the
	// link fails. Its zero value is ready, so NewPeer sets nothing for it.
	resetDue []dueReset
	// retire is the carried calls to drop at the first PONG (retireUnanswerable):
	// Start sets it before the read loop starts, which alone uses it after.
	retire []uint32
}

// NewPeer builds a peer; Run drives it.
func NewPeer(conn Conn, cfg PeerConfig) *Peer {
	ctx, cancel := context.WithCancel(context.Background())
	replay := cfg.Replay
	if replay == nil {
		replay = NewReplayBuffer()
	}
	streamWin := int64(StreamWindow)
	if cfg.StreamWindow > 0 {
		streamWin = cfg.StreamWindow
	}
	p := &Peer{
		conn: conn, cfg: cfg, ctx: ctx, cancel: cancel, recvSeq: cfg.LastReceived,
		replay: replay, connSend: newCredit(connWindowFor(streamWin), nil), streamWin: streamWin, connWin: connWindowFor(streamWin), ids: NewIDAllocator(cfg.Org),
		calls: map[uint32]*pendingCall{}, inCalls: map[uint32]context.CancelFunc{},
		streams: map[uint32]*Stream{}, parked: map[uint32]*Stream{}, byCall: map[uint32][]uint32{},
		done: make(chan struct{}), stopped: make(chan struct{}), wmu: make(writeLock, 1),
		ackWake: make(chan struct{}, 1), replyWake: make(chan struct{}, 1),
	}
	if cfg.NextID != 0 {
		p.ids.next = cfg.NextID
	}
	for _, id := range cfg.AbandonedCalls {
		p.calls[id] = &pendingCall{abandoned: true, reply: make(chan Reply, 1)}
	}
	return p
}

// StreamCount is the byte streams the connection holds, parked ones included.
func (p *Peer) StreamCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.streams) + len(p.parked)
}

// Done closes when the link is down; Err says why.
func (p *Peer) Done() <-chan struct{} { return p.done }

func (p *Peer) Err() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.err
}

// PriorSessions is how many sessions this runner process had completed with an organisation before this one.
func (p *Peer) PriorSessions() int { return p.prior }

// Online is true until the link is down.
func (p *Peer) Online() bool {
	select {
	case <-p.done:
		return false
	default:
		return true
	}
}

// LastReceivedSeq is the highest sequenced frame received, for a resume request.
func (p *Peer) LastReceivedSeq() uint64 {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.recvSeq
}

// Close ends the session.
func (p *Peer) Close() { p.fail(ErrLinkDown) }

func (p *Peer) offline() error {
	return fmt.Errorf("%w: %w", runner.ErrRunnerOffline, p.Err())
}

func (p *Peer) fail(err error) {
	p.mu.Lock()
	if p.err != nil {
		p.mu.Unlock()
		return
	}
	p.err = err
	streams := make([]*Stream, 0, len(p.streams))
	for _, s := range p.streams {
		streams = append(streams, s)
	}
	for _, s := range p.parked {
		streams = append(streams, s)
	}
	cancels := make([]context.CancelFunc, 0, len(p.inCalls))
	for _, c := range p.inCalls {
		cancels = append(cancels, c)
	}
	p.streams, p.parked, p.byCall, p.resetDue = map[uint32]*Stream{}, map[uint32]*Stream{}, map[uint32][]uint32{}, nil
	p.mu.Unlock()
	close(p.done)
	p.connSend.Close()
	// Every stream's context is a child of p.ctx: reset them first so whoever wakes on a stream's
	// context finds the reconnect reset already recorded, and a Close in reaction cannot replace it.
	for _, s := range streams {
		s.abort(ResetReconnect)
	}
	p.cancel()
	for _, c := range cancels {
		c()
	}
	_ = p.conn.Close()
}

// send writes one frame; a sequenced one is numbered and buffered under the
// write lock, so sequence order is wire order.
func (p *Peer) send(ctx context.Context, f Frame) error {
	_, err := p.sendFrame(ctx, f)
	return err
}

func (p *Peer) sendFrame(ctx context.Context, f Frame) (uint64, error) {
	return p.sendFrameBy(ctx, f, time.Time{})
}

// sendFrameBy is sendFrame for a frame that must not be written at or after by; a zero by sets no
// cutoff. The time is read once the writer is held and before the frame gets a sequence, so a frame
// refused there gives back the replay room it reserved, is neither written nor buffered, and answers
// errAdmitExpired.
func (p *Peer) sendFrameBy(ctx context.Context, f Frame, by time.Time) (uint64, error) {
	var admit func() error
	if !by.IsZero() {
		admit = func() error {
			if !time.Now().Before(by) {
				return errAdmitExpired
			}
			return nil
		}
	}
	return p.sendChecked(ctx, f, admit)
}

// sendData writes one DATA frame of s. The stream's reset is read with the link's writer held, so a
// frame checked after an abort is dropped and never written, and the RESET the reply worker writes
// follows every DATA frame of the stream that went out. A dropped frame's connection credit is returned
// at once: the peer never sees the frame, so it never gives that credit back.
func (p *Peer) sendData(s *Stream, payload []byte) error {
	_, err := p.sendChecked(p.ctx, Frame{Type: TypeData, Stream: s.id, Payload: payload}, func() error {
		if err := s.Err(); err != nil {
			p.connSend.Add(int64(len(payload)))
			return err
		}
		return nil
	})
	return err
}

// sendChecked is sendFrame with admit, when set, run with the writer held and before any sequence is
// assigned: an error from it writes nothing and is the answer.
func (p *Peer) sendChecked(ctx context.Context, f Frame, admit func() error) (uint64, error) {
	if ctx != p.ctx {
		// The caller's own bound ends with the link too; DATA frames pass the link's own context and need no pair.
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		stop := context.AfterFunc(p.ctx, cancel)
		defer func() { stop(); cancel() }()
	}
	if f.Type.Sequenced() {
		if err := p.replay.Reserve(ctx, len(f.Payload)); err != nil {
			return 0, err
		}
	}
	p.wmu.Lock()
	defer p.wmu.Unlock()
	if !p.Online() {
		if f.Type.Sequenced() {
			p.replay.unreserve(len(f.Payload))
		}
		return 0, p.offline()
	}
	if admit != nil {
		if err := admit(); err != nil {
			if f.Type.Sequenced() {
				p.replay.unreserve(len(f.Payload))
			}
			return 0, err
		}
	}
	if f.Type.Sequenced() {
		f = p.replay.Assign(f)
	}
	// The caller's ctx bounds only the wait for replay room. The frame is
	// written under the link's ctx: a write whose ctx ends closes the shared
	// connection, so a caller giving up would take every stream and call down.
	if err := p.write(p.ctx, f); err != nil {
		// A cancelled write can have sent any prefix of the frame. Resume is
		// required before another sequence is safe to send on this link.
		p.fail(err)
		return f.Seq, fmt.Errorf("%w: %w", runner.ErrRunnerOffline, err)
	}
	return f.Seq, nil
}

// write puts one frame on the socket; the caller holds the write lock. The
// start time lets keepalive fail a link whose write has stopped moving.
func (p *Peer) write(ctx context.Context, f Frame) error {
	start := time.Now()
	p.writing.Store(&start)
	defer p.writing.Store(nil)
	return p.conn.WriteFrame(ctx, f)
}

// Run reads frames until the link ends and returns the reason.
func (p *Peer) Run(ctx context.Context) error {
	defer close(p.stopped)
	go p.sendAcks()
	go p.sendReplies()
	go func() {
		select {
		case <-ctx.Done():
			p.fail(ctx.Err())
		case <-p.done:
		}
	}()
	for {
		f, err := p.conn.ReadFrame(p.ctx)
		if err != nil {
			p.fail(err)
			return p.Err()
		}
		if err := guarded(func() error { return p.handle(f) }); err != nil {
			p.fail(err)
			return p.Err()
		}
	}
}

// guarded runs fn and turns a panic in it into an error that ends this link only: a handler's bug on one
// runner's link must not take the process, and every other link in it, down.
func guarded(fn func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			slog.Error("runnerwire: a handler panicked; ending its link", "panic", fmt.Sprint(r))
			err = fmt.Errorf("%w: a handler panicked", ErrBadFrame)
		}
	}()
	return fn()
}

func (p *Peer) handle(f Frame) error {
	if !f.Type.AllowedFrom(!p.cfg.Org) {
		return fmt.Errorf("%w: %s not allowed from the peer", ErrBadFrame, f.Type)
	}
	if f.Type.Sequenced() {
		p.mu.Lock()
		if f.Seq <= p.recvSeq {
			// A replay after a lost ACK: the frame already ran. Drop it and say
			// where we are, so the sender trims its buffer.
			p.mu.Unlock()
			p.wakeAck()
			return nil
		}
		if f.Seq != p.recvSeq+1 {
			last := p.recvSeq
			p.mu.Unlock()
			return fmt.Errorf("%w: %s seq %d after %d", ErrBadFrame, f.Type, f.Seq, last)
		}
		p.mu.Unlock()
	}
	if err := p.handleFrame(f); err != nil {
		var refusal *EventRefusal
		if f.Type != TypeEvent || !p.cfg.Org || !errors.As(err, &refusal) {
			return err
		}
		// The organisation refused the event for good and has recorded it: acknowledge, so the runner's replay
		// buffer drops it, and keep the link. See EventRefusal.
		slog.WarnContext(p.ctx, "runnerwire: event refused by the organisation and acknowledged", "seq", f.Seq, "code", refusal.Code)
	}
	if f.Type.Sequenced() {
		p.acceptSequence(f)
	}
	return nil
}

func (p *Peer) acceptSequence(f Frame) {
	p.mu.Lock()
	p.recvSeq = f.Seq
	p.recvAcks++
	p.recvBytes += len(f.Payload)
	ack := p.recvAcks%ackEvery == 0 || p.recvBytes >= ackBytes || (f.Type == TypeEvent && p.cfg.OnEventChecked != nil)
	if ack {
		p.recvBytes = 0
		if p.ackTimer != nil {
			p.ackTimer.Stop()
			p.ackTimer = nil
		}
	} else if p.ackTimer == nil {
		p.ackTimer = time.AfterFunc(ackFlush, func() {
			p.mu.Lock()
			p.ackTimer = nil
			p.mu.Unlock()
			p.wakeAck()
		})
	}
	p.mu.Unlock()
	if ack {
		p.wakeAck()
	}
}

func (p *Peer) handleFrame(f Frame) error {
	switch f.Type {
	case TypeCall:
		return p.onCall(f)
	case TypeReply:
		return p.onReply(f)
	case TypeEvent:
		return p.onEvent(f)
	case TypeOpen:
		return p.onOpen(f)
	case TypeOpenOK, TypeData, TypeWindow, TypeClose, TypeReset:
		return p.handleStream(f)
	case TypeAck:
		seq, err := DecodeAck(f.Payload)
		if err != nil {
			return err
		}
		if err := p.replay.Ack(seq); err != nil {
			return fmt.Errorf("%w: %v", ErrBadFrame, err)
		}
	case TypePing:
		if _, err := DecodePing(f.Payload); err != nil {
			return err
		}
		p.mu.Lock()
		p.pongDue = f.Payload
		p.mu.Unlock()
		p.wakeReplies()
	case TypePong:
		if _, err := DecodePing(f.Payload); err != nil {
			return err
		}
		now := time.Now()
		p.lastPong.Store(&now)
		p.retireUnanswerable()
	default:
		if p.cfg.OnControlChecked != nil {
			return p.cfg.OnControlChecked(f)
		}
		if p.cfg.OnControl != nil {
			p.cfg.OnControl(f)
		}
	}
	return nil
}

func (p *Peer) onEvent(f Frame) error {
	var ev Event
	if err := Unmarshal(f.Payload, &ev); err != nil {
		return err
	}
	if err := ev.Validate(); err != nil {
		return err
	}
	return p.dispatchEvent(ev)
}

// handleStream serves the frames that act on one byte stream.
func (p *Peer) handleStream(f Frame) error {
	switch f.Type {
	case TypeOpenOK:
		if s := p.stream(f.Stream); s != nil {
			select {
			case <-s.opened:
			default:
				close(s.opened)
			}
		}
	case TypeData:
		s := p.stream(f.Stream)
		if s == nil {
			// Sent before the peer saw this stream end: dropped, so the
			// bytes are the sender's again.
			p.returnCredit(int64(len(f.Payload)))
			return nil
		}
		if runnerToOrgOnly(s.kind) && !p.cfg.Org { // the org never writes the tee, a window or an export
			p.returnCredit(int64(len(f.Payload)))
			return s.resetQueued(ResetRefused)
		}
		if err := s.deliver(f.Payload); errors.Is(err, ErrBadFrame) {
			return err
		} else if err != nil {
			p.returnCredit(int64(len(f.Payload))) // refused, not held
			return s.resetQueued(ResetInternal)
		}
	case TypeWindow:
		n, err := DecodeWindow(f.Payload)
		if err != nil {
			return err
		}
		if f.Stream == 0 {
			p.connSend.Add(int64(n))
		} else if s := p.stream(f.Stream); s != nil {
			s.send.Add(int64(n))
		}
	case TypeClose:
		if s := p.stream(f.Stream); s != nil && s.remoteClose() {
			p.forget(f.Stream)
		}
	case TypeReset:
		code, err := DecodeReset(f.Payload)
		if err != nil {
			return err
		}
		p.onReset(f.Stream, code)
	}
	return nil
}

func (p *Peer) stream(id uint32) *Stream {
	p.mu.Lock()
	defer p.mu.Unlock()
	if s, ok := p.streams[id]; ok {
		return s
	}
	return p.parked[id]
}

func (p *Peer) forget(id uint32) {
	p.mu.Lock()
	delete(p.streams, id)
	delete(p.parked, id)
	p.mu.Unlock()
}

func (p *Peer) dispatchEvent(ev Event) error {
	if p.cfg.OnEventChecked != nil {
		if err := p.cfg.OnEventChecked(ev); err != nil {
			return err
		}
	}
	if ev.Call != 0 {
		p.mu.Lock()
		pc := p.calls[ev.Call]
		p.mu.Unlock()
		if pc != nil {
			queued, err := pc.queue(ev)
			if err != nil || queued {
				return err
			}
		}
	}
	if p.cfg.OnEventChecked == nil && p.cfg.OnEvent != nil {
		p.cfg.OnEvent(ev)
	}
	return nil
}

func (p *Peer) onReset(id, code uint32) {
	p.mu.Lock()
	cancel := p.inCalls[id]
	s := p.streams[id]
	if s == nil {
		s = p.parked[id]
	}
	delete(p.streams, id)
	delete(p.parked, id)
	// Both sides have now reset the stream: a RESET of ours still due is never written.
	p.dropDueLocked(id)
	p.mu.Unlock()
	if h := resetUnlocked.Load(); h != nil {
		(*h)(id)
	}
	if cancel != nil {
		cancel()
	}
	if s != nil {
		s.abort(code)
	}
}

func (p *Peer) wakeReplies() {
	select {
	case p.replyWake <- struct{}{}:
	default:
	}
}

// One worker answers OPENs (queued, bounded), PINGs and dropped credit (each
// coalesced: the latest PING, the sum of credit), so a peer that sends faster
// than this side can write cannot create a goroutine per frame. It also writes
// the RESETs Stream.Abort leaves due.
func (p *Peer) sendReplies() {
	for {
		select {
		case <-p.replyWake:
		case <-p.done:
			return
		}
		p.mu.Lock()
		answers, pong, owed := p.answers, p.pongDue, p.owed
		p.answers, p.pongDue, p.owed = nil, nil, 0
		p.mu.Unlock()
		for _, f := range answers {
			if p.send(p.ctx, f) != nil {
				return
			}
		}
		if pong != nil && p.send(p.ctx, Frame{Type: TypePong, Payload: pong}) != nil {
			return
		}
		if owed > 0 && p.send(p.ctx, Frame{Type: TypeWindow, Payload: EncodeWindow(uint32(min(owed, math.MaxUint32)))}) != nil {
			return
		}
		if !p.sendDueResets() {
			return
		}
	}
}

// dueReset is one RESET Stream.Abort left for the reply worker.
type dueReset struct{ id, code uint32 }

// errNotDue: a due RESET was retired while the reply worker waited for the writer.
var errNotDue = errors.New("runnerwire: the RESET is no longer due")

// Test seams, nil outside tests: dueSelected runs in the reply worker after it picks a due RESET and
// before it takes the writer; resetUnlocked runs in onReset between its unlock and the stream's abort.
var dueSelected, resetUnlocked atomic.Pointer[func(id uint32)]

// resetLater moves s from the stream table into resetDue, with code, and wakes the reply worker. It adds
// an entry only when it removes s in the same hold: a stream onReset or fail already took out has been
// reset by the peer or the link, and gets no RESET. So the count never grows.
func (p *Peer) resetLater(s *Stream, code uint32) {
	p.mu.Lock()
	moved := true
	switch {
	case p.streams[s.id] == s:
		delete(p.streams, s.id)
	case p.parked[s.id] == s:
		delete(p.parked, s.id)
	default:
		moved = false
	}
	if moved {
		p.resetDue = append(p.resetDue, dueReset{id: s.id, code: code})
	}
	p.mu.Unlock()
	if moved {
		p.wakeReplies()
	}
}

// dropDueLocked takes id's RESET off resetDue, if it is there.
func (p *Peer) dropDueLocked(id uint32) {
	if i := p.dueIndexLocked(id); i >= 0 {
		p.resetDue = slices.Delete(p.resetDue, i, i+1)
	}
}

func (p *Peer) dueIndexLocked(id uint32) int {
	return slices.IndexFunc(p.resetDue, func(d dueReset) bool { return d.id == id })
}

// sendDueResets writes every due RESET, oldest first, choosing the next under mu after each: wakes
// coalesce, so writing one per wake would strand the rest. An entry stays due, and counted, while the
// worker waits for the writer; with the writer held it is checked again, since a crossing RESET from the
// peer or a link failure may have retired it, and a retired one is not written. It reports false once
// the link is down.
func (p *Peer) sendDueResets() bool {
	for {
		p.mu.Lock()
		if len(p.resetDue) == 0 {
			p.mu.Unlock()
			return true
		}
		d := p.resetDue[0]
		p.mu.Unlock()
		if h := dueSelected.Load(); h != nil {
			(*h)(d.id)
		}
		_, err := p.sendChecked(p.ctx, Frame{Type: TypeReset, Stream: d.id, Payload: EncodeReset(d.code)}, func() error {
			p.mu.Lock()
			defer p.mu.Unlock()
			if p.dueIndexLocked(d.id) < 0 {
				return errNotDue
			}
			return nil
		})
		if errors.Is(err, errNotDue) {
			continue
		}
		if err != nil {
			return false
		}
		p.mu.Lock()
		p.dropDueLocked(d.id)
		p.mu.Unlock()
	}
}

// heldLocked is what counts against MaxStreams: the live and parked streams, and the aborted ones whose
// RESET is still due.
func (p *Peer) heldLocked() int { return len(p.streams) + len(p.parked) + len(p.resetDue) }

// grant returns consumed bytes to the sender's stream window.
func (p *Peer) grant(s *Stream, n int64) {
	_ = p.send(p.ctx, Frame{Type: TypeWindow, Stream: s.id, Payload: EncodeWindow(uint32(n))})
}

// consumed returns bytes a stream's reader took to the sender's connection
// window in connWin/4 batches (this link's connection window). It counts every read on every stream, so
// however many streams are live, at most connWin/4-1 read bytes are withheld.
func (p *Peer) consumed(n int64) {
	p.mu.Lock()
	p.connPend += n
	c := int64(0)
	if p.connPend >= p.connWin/4 {
		c, p.connPend = p.connPend, 0
	}
	p.mu.Unlock()
	if c > 0 {
		_ = p.send(p.ctx, Frame{Type: TypeWindow, Payload: EncodeWindow(uint32(c))})
	}
}

// Event sends one EVENT (runner side).
func (p *Peer) Event(ctx context.Context, ev Event) error {
	b, err := Marshal(ev)
	if err != nil {
		return err
	}
	return p.send(ctx, Frame{Type: TypeEvent, Payload: b})
}

// Send writes a session-level frame (PENDING, STATE, READY, LEASE, GOAWAY).
func (p *Peer) Send(ctx context.Context, f Frame) error { return p.send(ctx, f) }

// ErrNoStream is TakeStream's answer for an id no call opened.
var ErrNoStream = errors.New("runnerwire: no such stream")

// TakeStream claims a stream the runner opened for an in-flight call, named by
// that call's reply. A stream whose call fails is reset, not parked.
func (p *Peer) TakeStream(id uint32) (*Stream, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	s, ok := p.parked[id]
	if !ok {
		return nil, ErrNoStream
	}
	delete(p.parked, id)
	p.streams[id] = s
	return s, nil
}

// Open starts a byte stream to the peer and waits for it to be accepted.
func (p *Peer) Open(ctx context.Context, o Open) (*Stream, error) {
	if err := o.Validate(); err != nil {
		return nil, err
	}
	p.mu.Lock()
	if p.err != nil {
		p.mu.Unlock()
		return nil, p.offline()
	}
	if p.heldLocked() >= MaxStreams {
		p.mu.Unlock()
		// No OPEN is sent. This is the answer a full peer's RESET gives the opener, so a caller's
		// capacity retry covers both.
		return nil, &ResetError{Code: ResetCapacity}
	}
	id := p.ids.Next()
	s := p.newStream(id, o.Kind)
	p.streams[id] = s
	p.mu.Unlock()
	b, err := Marshal(o)
	if err != nil {
		return nil, err
	}
	if err := p.send(ctx, Frame{Type: TypeOpen, Stream: id, Payload: b}); err != nil {
		p.forget(id)
		return nil, err
	}
	select {
	case <-s.opened:
		return s, nil
	case <-s.ctx.Done():
		return nil, s.writeErr(ErrLinkDown)
	case <-ctx.Done():
		_ = s.Reset(ResetCancelled)
		return nil, ctx.Err()
	}
}

// ErrOpenCapacity is what an OnOpen handler returns to answer the OPEN with ResetCapacity, as a full
// stream table does, so the opener may retry; any other OnOpen error is answered ResetRefused.
var ErrOpenCapacity = errors.New("runnerwire: no room for this stream yet")

func (p *Peer) onOpen(f Frame) error {
	var o Open
	if err := Unmarshal(f.Payload, &o); err != nil {
		return err
	}
	if err := o.Validate(); err != nil {
		return err
	}
	if org, _ := InitiatedByOrg(f.Stream); org == p.cfg.Org {
		return fmt.Errorf("%w: OPEN on stream %d from the wrong side", ErrBadFrame, f.Stream)
	}
	p.mu.Lock()
	if p.streams[f.Stream] != nil || p.parked[f.Stream] != nil {
		p.mu.Unlock()
		return fmt.Errorf("%w: stream %d already open", ErrBadFrame, f.Stream)
	}
	// A pty_tee stream exists only as a runner's reply to the org's local_attach call, a mac_window
	// stream only as its reply to a mac_window call, and a move_export stream only as its reply to a
	// move_export call.
	if method, ok := callStreamKinds[o.Kind]; ok && (!p.cfg.Org || o.Call == 0 || p.calls[o.Call] == nil || p.calls[o.Call].method != method) {
		p.mu.Unlock()
		return p.answer(Frame{Type: TypeReset, Stream: f.Stream, Payload: EncodeReset(ResetRefused)})
	}
	// A missing call is a permanent refusal; capacity can clear while this
	// authenticated connection remains live, so output may retry it.
	if o.Call != 0 && p.calls[o.Call] == nil {
		p.mu.Unlock()
		return p.answer(Frame{Type: TypeReset, Stream: f.Stream, Payload: EncodeReset(ResetRefused)})
	}
	if p.heldLocked() >= MaxStreams {
		p.mu.Unlock()
		return p.answer(Frame{Type: TypeReset, Stream: f.Stream, Payload: EncodeReset(ResetCapacity)})
	}
	s := p.newStream(f.Stream, o.Kind)
	if o.Call != 0 {
		p.parked[f.Stream] = s
		p.byCall[o.Call] = append(p.byCall[o.Call], f.Stream)
	} else {
		p.streams[f.Stream] = s
	}
	p.mu.Unlock()
	if o.Call == 0 {
		if p.cfg.OnOpen == nil {
			return s.resetQueued(ResetRefused)
		}
		if err := p.cfg.OnOpen(s, o); errors.Is(err, ErrOpenCapacity) {
			return s.resetQueued(ResetCapacity)
		} else if err != nil {
			return s.resetQueued(ResetRefused)
		}
	}
	return p.answer(Frame{Type: TypeOpenOK, Stream: f.Stream})
}

// answer queues a reply to an OPEN for the reply worker. The read loop must
// not wait on a write: two peers that both did could stop each other reading.
func (p *Peer) answer(f Frame) error {
	p.mu.Lock()
	if len(p.answers) >= maxStreamReplies {
		p.mu.Unlock()
		return fmt.Errorf("%w: %d OPENs await an answer", ErrBadFrame, maxStreamReplies)
	}
	p.answers = append(p.answers, f)
	p.mu.Unlock()
	p.wakeReplies()
	return nil
}

// callStreamKinds are the stream kinds that exist only as a runner's reply to one org call, each with
// that call's method.
var callStreamKinds = map[string]string{KindPTYTee: MethodLocalAttach, KindMacWindow: MethodMacWindow,
	KindLocalWindow: MethodLocalWindow, KindMoveExport: MethodMoveExport}

// runnerToOrgOnly reports a stream kind that flows from the runner to the org only.
func runnerToOrgOnly(kind string) bool { _, ok := callStreamKinds[kind]; return ok }
