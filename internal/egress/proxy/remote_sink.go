// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/hoptls"
	"github.com/cjohnstoniv/wardyn/internal/runnerspool"
)

// The decision sink wire (k8s runners): TLS 1.3 with ALPN SinkALPN, the proxy
// pinning runnerd's SPKI; frames are a 4-byte big-endian length and one JSON
// SinkFrame. The proxy's first frame is hello.
const (
	SinkALPN     = "wardyn-sink/1"
	SinkVersion  = 1
	MaxSinkFrame = 1<<20 + 8<<10
)

// Frame names. Proxy to runnerd: hello, record, refused, drained, lapsed.
// runnerd to proxy: accept, grant, ack, drain.
const (
	FrameHello   = "hello"
	FrameRecord  = "record"
	FrameRefused = "refused"
	FrameDrained = "drained"
	FrameLapsed  = "lapsed"
	FrameAccept  = "accept"
	FrameGrant   = "grant"
	FrameAck     = "ack"
	FrameDrain   = "drain"
)

// SinkFrame is every sink frame; T names it and only its own fields are set.
type SinkFrame struct {
	T string `json:"t"`
	// hello
	V        int    `json:"v,omitempty"`
	RunID    string `json:"run_id,omitempty"`
	Instance string `json:"instance,omitempty"`
	Key      string `json:"key,omitempty"`
	// every frame after hello
	Gen uint64 `json:"gen,omitempty"`
	// record, accept, ack
	Seq  int64           `json:"seq,omitempty"`
	Body json.RawMessage `json:"body,omitempty"`
	// ack
	Disposition string `json:"disposition,omitempty"`
	// refused
	Total uint64 `json:"total,omitempty"`
	// drained
	FinalSeq int64  `json:"final_seq,omitempty"`
	Consumed uint64 `json:"consumed,omitempty"`
	// lapsed
	Reason string `json:"reason,omitempty"`
	// accept: the runner replays rows carrying model-token counts. An older runner never sets it,
	// and an older proxy ignores it.
	Usage bool `json:"usage,omitempty"`
	// accept: the runner replays DNS query rows (run.dns.query). As Usage.
	DNS bool `json:"dns,omitempty"`
	// accept: the newest record body version this runner persists without loss (runnerspool.RecordVersion). Absent
	// (an older runner) reads as 1: such a runner decodes a body into its own types and would drop newer fields, so
	// the proxy sends it no record above version 1. An older proxy ignores it.
	RecordVersion int `json:"record_version,omitempty"`
	// accept: the newest record version the runner's organisation stores, up to RecordVersion, as its last connect said
	// (1 before one). Absent (an older runner) reads as unknown: the proxy writes no field that needs version 3, for
	// an older organisation's replay would hold the row and every one behind it. An older proxy ignores it.
	OrgRecordVersion int `json:"org_record_version,omitempty"`
	// accept: the proxy may start call spans: the runner keeps them and its organisation stores them. An older runner
	// never sets it, and an older proxy ignores it.
	Trace bool `json:"trace,omitempty"`
	// grant
	Epoch   uuid.UUID `json:"epoch,omitempty"`
	Base    int64     `json:"base,omitempty"`
	Through int64     `json:"through,omitempty"`
	Bytes   int64     `json:"bytes,omitempty"`
}

// RecordBody is a record frame's body. Its hash is the SHA-256 of the body
// bytes as sent, and a resend carries the identical bytes.
type RecordBody struct {
	Admitted bool      `json:"admitted,omitempty"`
	Epoch    uuid.UUID `json:"epoch"`
	Activity bool      `json:"activity,omitempty"`
	// V is the record's version (runnerspool.RecordVersionOf), omitted at 1 so a version-1 body keeps its bytes.
	V        int                `json:"v,omitempty"`
	Decision egress.DecisionLog `json:"decision"`
}

// WriteSinkFrame writes one length-prefixed frame.
func WriteSinkFrame(w io.Writer, f SinkFrame) error {
	b, err := json.Marshal(f)
	if err != nil {
		return err
	}
	if len(b) > MaxSinkFrame {
		return errors.New("sink frame too large")
	}
	buf := make([]byte, 4+len(b))
	binary.BigEndian.PutUint32(buf, uint32(len(b)))
	copy(buf[4:], b)
	_, err = w.Write(buf)
	return err
}

// ReadSinkFrame reads one length-prefixed frame, refusing an oversized one. It answers io.EOF only for a stream
// that ended where a new frame would begin; one that ended inside a frame, its length or its body, is
// io.ErrUnexpectedEOF.
func ReadSinkFrame(r io.Reader) (SinkFrame, error) {
	var f SinkFrame
	var n [4]byte
	if _, err := io.ReadFull(r, n[:]); err != nil {
		return f, err
	}
	size := binary.BigEndian.Uint32(n[:])
	if size == 0 || size > MaxSinkFrame {
		return f, errors.New("sink frame size out of bounds")
	}
	b := make([]byte, size)
	if _, err := io.ReadFull(r, b); err != nil {
		if err == io.EOF {
			err = io.ErrUnexpectedEOF
		}
		return f, err
	}
	err := json.Unmarshal(b, &f)
	return f, err
}

// ParseSinkURL returns the host:port of a tls://host:port sink URL.
func ParseSinkURL(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "tls" || u.Host == "" || u.Port() == "" || u.Path != "" || u.RawQuery != "" || u.User != nil {
		return "", errors.New("decision_sink.url must be tls://host:port")
	}
	return u.Host, nil
}

func validHex32(s string) bool {
	b, err := hex.DecodeString(s)
	return err == nil && len(b) == 32 && hex.EncodeToString(b) == s
}

// validate is decision_sink's boot check.
func (c DecisionSinkConfig) validate() error {
	if _, err := ParseSinkURL(c.URL); err != nil {
		return err
	}
	if !validHex32(c.SPKISHA256) || !validHex32(c.Key) {
		return errors.New("decision_sink.spki_sha256 and decision_sink.key must be 64 lowercase hex")
	}
	return nil
}

// sinkPinConfig trusts only the server key whose SPKI SHA-256 is pin, over a hybrid key exchange.
func sinkPinConfig(pin string) *tls.Config {
	want, _ := hex.DecodeString(pin)
	return hoptls.RequireHybrid(&tls.Config{
		MinVersion:         tls.VersionTLS13,
		NextProtos:         []string{SinkALPN},
		InsecureSkipVerify: true, //nolint:gosec // VerifyConnection pins the SPKI; no CA or name is trusted
		VerifyConnection: func(cs tls.ConnectionState) error {
			if len(cs.PeerCertificates) == 0 || cs.NegotiatedProtocol != SinkALPN {
				return errors.New("decision sink: no certificate or wrong protocol")
			}
			got := sha256.Sum256(cs.PeerCertificates[0].RawSubjectPublicKeyInfo)
			if subtle.ConstantTimeCompare(got[:], want) != 1 {
				return errors.New("decision sink: certificate key does not match the pin")
			}
			return nil
		},
	})
}

type sinkRec struct {
	seq  int64
	v    int // the body's version: write holds it from a reader that keeps a lower one
	body json.RawMessage
}

// remoteSink is the proxy's side of the decision sink (§3.2). It holds
// records in memory until runnerd acks them durable, within runnerd's
// write-ahead grant (at most GrantRecords / GrantBytes beyond the durable
// position): with no credit left a new request is refused, as a full local
// spool refuses, and counted in the cumulative refused total. A session that
// ends is reconnected and the unacked tail resent at the new generation.
type remoteSink struct {
	runID    uuid.UUID
	addr     string
	key      string
	tls      *tls.Config
	instance string
	dial     func(ctx context.Context) (net.Conn, error)
	retry    time.Duration
	drainFor time.Duration

	usage        atomic.Bool  // the connected runner replays usage rows (its accept said so)
	dns          atomic.Bool  // the connected runner replays DNS query rows (its accept said so)
	trace        atomic.Bool  // the connected runner keeps call spans and its organisation stores them (its accept said so)
	readerV      atomic.Int32 // the newest record version the connected runner keeps (its accept; 1 when it named none)
	orgV         atomic.Int32 // the newest record version its organisation stores (its accept; 0 when it named none)
	mu           sync.Mutex
	cond         *sync.Cond
	gen          uint64
	live         bool // a session is accepted and not yet ended
	haveGrant    bool
	epoch        uuid.UUID
	base         int64
	through      int64
	bytes        int64
	sinceBase    int64 // record-body bytes of seqs above base
	lastSeq      int64
	acked        int64
	buf          []sinkRec
	res          map[uuid.UUID]spoolReservation
	heldBytes    int64
	refused      uint64
	lost         uint64 // records the sink dropped that neither a full grant refused nor a held reservation counts (lostLocked)
	draining     bool
	drainStarted bool
	lapsePending bool
	tunnels      map[net.Conn]struct{}
	stopped      bool // drained replied: no further records
	drained      *SinkFrame
	drainedOwed  bool // the drained reply, or its consumed raised since, is not yet written to the session
	lapsed       *SinkFrame
	closed       bool
	conn         net.Conn
	// inFlight counts the requests being served (enter): close waits for them, so none writes a record
	// after the session that would carry it has ended.
	inFlight int
	// granted closes at the first grant (grantSeen): a proxy with a runner sink listens only after it
	// (Server.awaitOpen), so one that never had a session served nothing.
	granted   chan struct{}
	grantSeen bool
	// activityIgnore is Config.ActivityIgnoreHosts: allowed requests to these hosts carry no Activity flag.
	activityIgnore []string
}

func newRemoteSink(runID uuid.UUID, c DecisionSinkConfig) (*remoteSink, error) {
	if err := c.validate(); err != nil {
		return nil, err
	}
	addr, _ := ParseSinkURL(c.URL)
	var inst [16]byte
	if _, err := rand.Read(inst[:]); err != nil {
		return nil, err
	}
	s := &remoteSink{runID: runID, addr: addr, key: c.Key, tls: sinkPinConfig(c.SPKISHA256), instance: hex.EncodeToString(inst[:]),
		retry: time.Second, drainFor: 3 * time.Second, res: map[uuid.UUID]spoolReservation{}, granted: make(chan struct{})}
	s.cond = sync.NewCond(&s.mu)
	s.dial = func(ctx context.Context) (net.Conn, error) {
		d := tls.Dialer{NetDialer: &net.Dialer{Timeout: 5 * time.Second, Resolver: &net.Resolver{}}, Config: s.tls}
		return d.DialContext(ctx, "tcp", s.addr)
	}
	go s.run()
	return s, nil
}

// fitsLocked reports whether one more credit unit carrying need bytes fits
// the held grant: sequences assigned plus reservations held stay within
// Through, and bytes since Base plus held bytes within Bytes. The grant
// outlives a session end (design Q5, §6.2): runnerd never re-issues it lower.
func (s *remoteSink) fitsLocked(need int64) bool {
	return s.haveGrant && s.lastSeq+int64(len(s.res)) < s.through && s.sinceBase+s.heldBytes+need <= s.bytes
}

// countRefusalLocked counts a want-of-credit refusal for Drops only when the
// spool is genuinely full: a grant is held and exhausted, during an outage too
// (§6.2: the write loop forwards the total on the reconnect). No grant yet, a
// drain, a stop or a close refuses uncounted; a record emit drops then is lost
// instead (lostLocked). It reports whether it counted.
func (s *remoteSink) countRefusalLocked() bool {
	if s.haveGrant && !s.draining && !s.stopped && !s.closed {
		s.refused++
		s.cond.Broadcast()
		return true
	}
	return false
}

// lostLocked counts a record with no live reservation which the sink drops and
// no held, exhausted grant refused: no grant yet, a drain, a stop, a close, or a
// record that would not encode. It also counts an admitted record that would
// not encode before the drained reply, whose reservation that reply no longer
// holds. The drained reply's consumed carries it into the exact loss runnerd
// settles, sent again for one lost after it (write, which close waits for);
// one lost once the sink has closed reaches no reply.
func (s *remoteSink) lostLocked() {
	s.lost++
	if s.drained != nil {
		s.drained.Consumed++
		s.drainedOwed = true
	}
}

// reserve holds credit for one admitted request, waiting until ctx ends for
// credit to return (a request finishing, or a regrant) rather than refusing
// on the first miss.
func (s *remoteSink) reserve(ctx context.Context, need int64) (uuid.UUID, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	stop := context.AfterFunc(ctx, func() { s.mu.Lock(); s.cond.Broadcast(); s.mu.Unlock() })
	defer stop()
	for !s.draining && !s.stopped && !s.closed && !s.fitsLocked(need) && ctx.Err() == nil {
		s.cond.Wait()
	}
	if s.draining || s.stopped || s.closed || !s.fitsLocked(need) {
		// A client that left refused nothing; a deadline that expired on an
		// exhausted grant is the full spool.
		if err := ctx.Err(); errors.Is(err, context.Canceled) {
			return uuid.Nil, err
		}
		if !s.draining && !s.stopped && !s.closed {
			s.countRefusalLocked()
		}
		return uuid.Nil, runnerspool.ErrFull
	}
	id := uuid.New()
	s.res[id] = spoolReservation{epoch: s.epoch, bytes: need}
	s.heldBytes += need
	return id, nil
}

func (s *remoteSink) dropLocked(id uuid.UUID) {
	s.heldBytes -= s.res[id].bytes
	delete(s.res, id)
	s.cond.Broadcast()
}

func (s *remoteSink) release(id uuid.UUID) {
	s.mu.Lock()
	s.dropLocked(id)
	s.mu.Unlock()
}

func (s *remoteSink) emit(log egress.DecisionLog) {
	b, err := json.Marshal(log)
	if err == nil {
		err = json.Unmarshal(maskDecisionBytes(b), &log)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	id := log.Request.AuditReservation
	held, admitted := s.res[id]
	admitted = admitted && log.Decision != egress.Pending
	epoch := s.epoch
	if admitted {
		s.dropLocked(id)
		epoch = held.epoch
	}
	v := runnerspool.RecordVersionOf(log)
	rb := RecordBody{Admitted: admitted, Epoch: epoch, Decision: log, Activity: admitted && egress.CountsAsActivityFor(log, s.activityIgnore)}
	if v > 1 {
		rb.V = v
	}
	body, merr := json.Marshal(rb)
	switch {
	case err != nil || merr != nil || s.closed || s.stopped:
		// An admitted record here is already in the drained reply's consumed (the
		// exact loss) once the sink stopped; before that its reservation is gone, so
		// it is counted. Any other is counted, as no full spool refused it.
		if !admitted || !s.stopped {
			s.lostLocked()
		}
		slog.Warn("wardyn-proxy: decision not sent to the runner sink", slog.Bool("admitted", admitted))
	case !admitted && !s.fitsLocked(int64(len(body))):
		if !s.countRefusalLocked() {
			s.lostLocked()
		}
	default:
		s.lastSeq++
		s.sinceBase += int64(len(body))
		s.buf = append(s.buf, sinkRec{seq: s.lastSeq, v: v, body: body})
	}
	s.cond.Broadcast()
}

// beginDrainLocked starts the one drain: stop reserving, close open tunnels so
// their final decisions are emitted, then answer drained (§3.2 item 5).
func (s *remoteSink) beginDrainLocked() {
	s.draining = true
	if !s.drainStarted {
		s.drainStarted = true
		go s.drain()
	}
	s.cond.Broadcast()
}

// lapse drains exactly as a drain frame does, then queues lapsed after the
// drained reply, so runnerd settles the exact loss rather than an estimate.
func (s *remoteSink) lapse(reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lapsePending = true
	s.beginDrainLocked()
	for s.drained == nil && !s.closed {
		s.cond.Wait()
	}
	s.lapsed = &SinkFrame{T: FrameLapsed, Reason: reason}
	s.lapsePending = false
	s.cond.Broadcast()
}

// track registers an open tunnel's client connection so a drain can close it;
// one opened after the drain began is closed at once. The returned func
// unregisters it once the tunnel's final decision has been emitted.
func (s *remoteSink) track(c net.Conn) func() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.draining || s.stopped || s.closed {
		_ = c.Close()
	}
	if s.tunnels == nil {
		s.tunnels = map[net.Conn]struct{}{}
	}
	s.tunnels[c] = struct{}{}
	return func() {
		s.mu.Lock()
		delete(s.tunnels, c)
		s.cond.Broadcast()
		s.mu.Unlock()
	}
}

// trackTunnel is the Proxy's hook at each hijack: it registers the tunnel with
// the gate, which closes it on a pause or a lapse, and, when decisions go to a
// runner sink (k8s runners), with that sink.
func (p *Proxy) trackTunnel(c net.Conn) func() {
	p.tunnelMu.Lock()
	if p.tunnelsClosing {
		p.tunnelMu.Unlock()
		_ = c.Close()
		return func() {}
	}
	if p.tunnelConns == nil {
		p.tunnelConns = map[net.Conn]struct{}{}
	}
	p.tunnelConns[c] = struct{}{}
	p.tunnelMu.Unlock()
	untrackGate := p.lapse.track(c)
	untrackSink := func() {}
	if p.sink != nil && p.sink.remote != nil {
		untrackSink = p.sink.remote.track(c)
	}
	return func() {
		untrackSink()
		untrackGate()
		p.tunnelMu.Lock()
		delete(p.tunnelConns, c)
		if p.tunnelsClosing && len(p.tunnelConns) == 0 {
			select {
			case <-p.tunnelsIdle:
			default:
				close(p.tunnelsIdle)
			}
		}
		p.tunnelMu.Unlock()
	}
}

// waitTunnels stops admitting tunnels (trackTunnel closes a connection that arrives after), closes the ones
// tracked, and waits for their handlers to return, for at most d. Called once, at Shutdown.
func (p *Proxy) waitTunnels(d time.Duration) {
	p.tunnelMu.Lock()
	p.tunnelsClosing = true
	p.tunnelsIdle = make(chan struct{})
	open := make([]net.Conn, 0, len(p.tunnelConns))
	for c := range p.tunnelConns {
		open = append(open, c)
	}
	if len(open) == 0 {
		close(p.tunnelsIdle)
	}
	p.tunnelMu.Unlock()
	for _, c := range open {
		_ = c.Close()
	}
	select {
	case <-p.tunnelsIdle:
	case <-time.After(d):
	}
}

// enter counts a request being served until the returned func runs.
func (s *remoteSink) enter() func() {
	s.mu.Lock()
	s.inFlight++
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		s.inFlight--
		s.cond.Broadcast()
		s.mu.Unlock()
	}
}

// countedHandler is the Proxy as its Server's handler. On a runner sink each request is counted (enter)
// while it is served, a terminated tunnel's inner requests within their CONNECT, so the sink closes only
// once they have written their records.
func (p *Proxy) countedHandler() http.Handler {
	if p.sink == nil || p.sink.remote == nil {
		return p
	}
	rs := p.sink.remote
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer rs.enter()()
		p.ServeHTTP(w, r)
	})
}

// sinkGranted closes at the runner sink's first grant; nil without a runner sink.
func (p *Proxy) sinkGranted() <-chan struct{} {
	if p.sink == nil || p.sink.remote == nil {
		return nil
	}
	return p.sink.remote.granted
}

// close flushes the unacked tail (and a queued lapsed frame, and on a live
// session a drained reply not yet written) and waits for the requests still
// being served (enter) until ctx ends, then ends the session for good.
func (s *remoteSink) close(ctx context.Context) error {
	s.mu.Lock()
	s.draining = true
	s.cond.Broadcast() // an admission waiting for credit refuses now, ending its request
	stop := context.AfterFunc(ctx, func() { s.mu.Lock(); s.cond.Broadcast(); s.mu.Unlock() })
	for ctx.Err() == nil && (len(s.buf) > 0 || s.lapsePending || s.lapsed != nil || s.live && s.drainedOwed || s.inFlight > 0) {
		s.cond.Wait()
	}
	stop()
	unacked := len(s.buf)
	s.closed = true
	if s.conn != nil {
		s.endSessionLocked(s.conn)
	}
	s.haveGrant = false
	s.cond.Broadcast()
	s.mu.Unlock()
	if unacked > 0 {
		return fmt.Errorf("decision sink: %d decisions not acknowledged at shutdown", unacked)
	}
	return nil
}

func (s *remoteSink) run() {
	for {
		s.mu.Lock()
		closed := s.closed
		s.mu.Unlock()
		if closed {
			return
		}
		if err := s.session(); err != nil {
			slog.Warn("wardyn-proxy: decision sink session ended", slog.Any("err", err))
		}
		s.mu.Lock()
		s.live, s.conn = false, nil // the grant outlives the session (H1)
		s.cond.Broadcast()
		s.mu.Unlock()
		time.Sleep(s.retry)
	}
}

// session dials, says hello, and pumps frames until the connection ends.
func (s *remoteSink) session() error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	conn, err := s.dial(ctx)
	cancel()
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(10 * time.Second))
	if err := WriteSinkFrame(conn, SinkFrame{T: FrameHello, V: SinkVersion, RunID: s.runID.String(), Instance: s.instance, Key: s.key}); err != nil {
		return err
	}
	acc, err := ReadSinkFrame(conn)
	if err != nil {
		return err
	}
	if acc.T != FrameAccept || acc.Gen == 0 {
		return errors.New("decision sink: no accept")
	}
	_ = conn.SetDeadline(time.Time{})
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.gen, s.live, s.conn = acc.Gen, true, conn
	s.drainedOwed = s.drained != nil // a new session is told again
	s.usage.Store(acc.Usage)
	s.dns.Store(acc.DNS)
	s.trace.Store(acc.Trace)
	s.readerV.Store(int32(min(max(acc.RecordVersion, 1), runnerspool.RecordVersion)))
	s.orgV.Store(int32(min(max(acc.OrgRecordVersion, 0), runnerspool.RecordVersion)))
	s.ackLocked(acc.Seq)
	s.mu.Unlock()
	readErr := make(chan error, 1)
	go func() { readErr <- s.read(conn) }()
	werr := s.write(conn, acc.Gen)
	s.mu.Lock()
	s.endSessionLocked(conn)
	s.mu.Unlock()
	return errors.Join(werr, <-readErr)
}

// endSessionLocked ends a session's connection. While the drained reply, or a correction of it, is still unsent
// (drainedOwed) it ends it without a TLS close, which runnerd takes as proof that it holds the proxy's last word
// on the loss; a session then settles as an estimate, never as an exact loss too small.
func (s *remoteSink) endSessionLocked(conn net.Conn) {
	if s.drainedOwed {
		_ = hoptls.CloseRaw(conn)
		return
	}
	_ = conn.Close()
}

func (s *remoteSink) ackLocked(seq int64) {
	if seq > s.acked {
		s.acked = seq
	}
	i := 0
	for i < len(s.buf) && s.buf[i].seq <= s.acked {
		i++
	}
	s.buf = s.buf[i:]
	s.cond.Broadcast()
}

func (s *remoteSink) read(conn net.Conn) error {
	defer func() { s.mu.Lock(); s.live = false; s.cond.Broadcast(); s.mu.Unlock() }()
	for {
		f, err := ReadSinkFrame(conn)
		if err != nil {
			return err
		}
		s.mu.Lock()
		if f.Gen != s.gen {
			s.mu.Unlock()
			return errors.New("decision sink: frame from another generation")
		}
		switch f.T {
		case FrameAck:
			s.ackLocked(f.Seq)
		case FrameGrant:
			// Every record at or below Base is acked before the grant
			// arrives, so the buffered tail is exactly the bytes above it.
			s.haveGrant, s.epoch, s.base, s.through, s.bytes = true, f.Epoch, f.Base, f.Through, f.Bytes
			s.sinceBase = 0
			for _, r := range s.buf {
				if r.seq > f.Base {
					s.sinceBase += int64(len(r.body))
				}
			}
			if !s.grantSeen {
				s.grantSeen = true
				close(s.granted)
			}
			s.cond.Broadcast()
		case FrameDrain:
			s.beginDrainLocked()
		default:
			s.mu.Unlock()
			return fmt.Errorf("decision sink: unexpected frame %q", f.T)
		}
		s.mu.Unlock()
	}
}

// drain closes the open tunnels, gives in-flight requests and closing tunnels
// up to drainFor to emit their final decisions, then answers drained with the
// last sequence and the credit consumed with the records lost (lostLocked);
// reservations still held and those records are the exact loss.
func (s *remoteSink) drain() {
	s.mu.Lock()
	for c := range s.tunnels {
		_ = c.Close()
	}
	deadline := time.Now().Add(s.drainFor)
	timer := time.AfterFunc(s.drainFor, func() { s.mu.Lock(); s.cond.Broadcast(); s.mu.Unlock() })
	for (len(s.res) > 0 || len(s.tunnels) > 0) && time.Now().Before(deadline) && !s.closed {
		s.cond.Wait()
	}
	timer.Stop()
	s.stopped = true
	s.drained = &SinkFrame{T: FrameDrained, FinalSeq: s.lastSeq, Consumed: uint64(s.lastSeq) + uint64(len(s.res)) + s.lost}
	s.drainedOwed = true
	s.cond.Broadcast()
	s.mu.Unlock()
}

// write sends, in order, every unsent record, then the refused total, the
// drained reply and the lapsed frame. A new session resends from the ack. The
// drained reply goes again when a record lost after it raised its consumed.
func (s *remoteSink) write(conn net.Conn, gen uint64) error {
	sent := int64(-1)
	var refusedSent uint64
	lapsedSent := false
	for {
		s.mu.Lock()
		if sent < 0 {
			sent = s.acked
		}
		var out []SinkFrame
		for {
			if !s.live || s.closed || s.gen != gen {
				s.mu.Unlock()
				return nil
			}
			held := false
			for _, r := range s.buf {
				if r.seq <= sent {
					continue
				}
				if r.v > int(s.readerV.Load()) {
					held = true // this reader would drop its fields: it and every later seq wait for one that keeps them
					break
				}
				out = append(out, SinkFrame{T: FrameRecord, Gen: gen, Seq: r.seq, Body: r.body})
			}
			if s.refused != refusedSent {
				out = append(out, SinkFrame{T: FrameRefused, Gen: gen, Total: s.refused})
			}
			// The drained and lapsed frames name a final seq this reader would never get while records are held.
			if !held && s.drained != nil && s.drainedOwed {
				d := *s.drained
				d.Gen = gen
				out = append(out, d)
			}
			if !held && s.lapsed != nil && !lapsedSent {
				l := *s.lapsed
				l.Gen = gen
				out = append(out, l)
			}
			if len(out) > 0 {
				break
			}
			s.cond.Wait()
		}
		refusedTotal := s.refused
		s.mu.Unlock()
		for _, f := range out {
			if err := WriteSinkFrame(conn, f); err != nil {
				return err
			}
			switch f.T {
			case FrameRecord:
				sent = f.Seq
			case FrameRefused:
				refusedSent = refusedTotal
			case FrameDrained:
				s.mu.Lock()
				if s.drained.Consumed == f.Consumed { // none lost while it was written
					s.drainedOwed = false
					s.cond.Broadcast()
				}
				s.mu.Unlock()
			case FrameLapsed:
				lapsedSent = true
				s.mu.Lock()
				s.lapsed = nil
				s.cond.Broadcast()
				s.mu.Unlock()
			}
		}
	}
}
