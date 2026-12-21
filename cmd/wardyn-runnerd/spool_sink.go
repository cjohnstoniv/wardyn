// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

// The decision sink (design §3.2, D9): on Docker and k8s runners a run's proxy
// streams its decisions here, and runnerd is the only spool writer. Each record gets
// one durable disposition in the spool manifest before it is acked; credit is
// granted write-ahead, so after any crash the liability is known before any
// regrant; loss is settled only once the producer is proven gone.

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"math/big"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/hoptls"
	"github.com/cjohnstoniv/wardyn/internal/runneractivity"
	"github.com/cjohnstoniv/wardyn/internal/runnerspool"
)

const sinkHelloTimeout = 10 * time.Second

// sinkMaxPending is how many connections may be between accept and a finished hello (TLS handshake and first frame)
// at once, across the whole runner: a connection beyond it is closed unread. Each holds a goroutine and TLS state, and
// its socket I/O waits at most sinkHelloTimeout, so the bound is what unauthenticated peers can cost, whatever the run
// count. A variable so a test can shorten it.
var sinkMaxPending = 64

// sinkDrainTimeout bounds Drain in all: the sink's lock, a reconnecting proxy, an accept still being written and every
// write. A variable so a test can shorten it.
var sinkDrainTimeout = 5 * time.Second

// sinkAcceptBound bounds Accept, which runs under the sink's lock: a spool whose file lock never frees
// (a hung disk) refuses that one session instead of stalling every run's hello, Tick and Drain.
var sinkAcceptBound = sinkHelloTimeout

// drainLooked, nil but in a test, is given the session Drain found each time it looked at the run (nil when there was
// none), so a test acts only once Drain has pinned the producer.
var drainLooked func(*sinkSession)

// anyProducer, the zero hash, is Drain's and ProducerGone's for a stop or removal that saw no proxy's own key: by name,
// of no proxy, or of one started before its key was on it. No producer's key hashes to it.
var anyProducer [32]byte

var (
	// errNoSinkSession: Drain's bound ended while it waited for the producer's proxy to connect.
	errNoSinkSession = errors.New("decision sink: no live session for the run")
	// errNothingToDrain: when Drain first looks, the sink does not hold the run or its producer is settled, so no
	// proxy owes it a drained reply.
	errNothingToDrain = errors.New("decision sink: nothing to drain")
	// errDrainUnanswered: the producer Drain was asked for was settled, or the run forgotten or handed to a new one,
	// before its proxy answered.
	errDrainUnanswered = errors.New("decision sink: the producer was settled before it answered the drain")
	// errSinkRunUnknown: the sink holds no such run, never registered or forgotten (sealed, or its spool
	// erased).
	errSinkRunUnknown = errors.New("decision sink: run not registered")
	// errSessionNotReady: the session ended before its accept and first grant were written.
	errSessionNotReady = errors.New("decision sink: the session ended before its accept")
	// errStreamEnd: the proxy's stream ended where a new frame would begin, with its TLS close (close_notify), its
	// normal end. pump returns it for that read alone, so it is the only end that proves a drained reply
	// (sinkRun.proven).
	errStreamEnd = errors.New("decision sink: the proxy ended its stream")
	// errStreamCut: the connection ended where a new frame would begin but without a TLS close: a proxy killed, or one
	// that closed with a correction of its drained reply still unsent (remoteSink.close).
	errStreamCut = errors.New("decision sink: the proxy's connection ended without a TLS close")
)

type spoolSinkOptions struct {
	Cert         tls.Certificate
	SpoolDir     func(runID uuid.UUID) string
	ActivityDir  func(runID uuid.UUID) string
	OnLapsed     func(runID uuid.UUID, reason string)
	OnSessionEnd func(runID uuid.UUID)
}

type spoolSink struct {
	opts spoolSinkOptions
	pin  string
	tls  *tls.Config

	mu     sync.Mutex
	runs   map[uuid.UUID]*sinkRun
	lns    []net.Listener
	closed bool
	// endVM is set only when Linux VM sandboxes are on (EndVMsOnFullSpool).
	endVM func(ctx context.Context, runID uuid.UUID) (isVM bool, err error)
	// org is the record version the organisation stores, as its last AUTH_OK said (RunnerHooks.SpoolVersion): an
	// accept grants a proxy call spans (Trace) only while it covers version 2, and names it (OrgRecordVersion) so a
	// proxy writes a version-3 field only to an organisation that stores one.
	org orgSpoolVersion

	handlers sync.WaitGroup // the session goroutines Serve started; Close does not wait for them, a test does
	// pending holds one slot per connection still in its hello; Serve takes it, handle gives it back as the hello
	// ends, however it ends.
	pending chan struct{}
}

type sinkRun struct {
	id      uuid.UUID
	keyHash [32]byte
	spool   *runnerspool.Spool
	// writer is the held writer.lock; nil once the producer is settled. Succeed holds a new one for the next producer,
	// so it also tells a pending Drain whether the producer it was asked for is still the run's.
	writer *os.File
	sess   *sinkSession
	// drained is the producer's drained reply: stored only by the run's current session, so it is always the current
	// producer's at the current generation, and cleared by the next accept (the proxy tells each new session again) and
	// by Succeed. Every Drain for the producer returns it.
	drained *runnerspool.Drained
	// proven is drained once the session it came on read its stream to the proxy's normal end (ended), so every
	// correction the proxy sent before closing was applied: the only reply the settlement takes as exact. A proxy sends
	// its reply again, with more consumed, for a record it loses after the first (remoteSink.lostLocked), so a reply
	// on a stream still open, closed by runnerd or cut short may yet be revised. Cleared with drained.
	proven *runnerspool.Drained
	// seen is the producer's reply with the most consumed that any of its sessions stored, kept across them and across
	// a settlement's retries, and cleared only by Succeed: the loss the proxy has reported, which no settlement
	// records less than.
	seen *runnerspool.Drained
	// fullHandled: the run's full spool was seen and acted on (EndVMsWithFullSpools); guarded by spoolSink.mu.
	fullHandled bool
	// endWarned is when a failed end of the run's VM was last logged; guarded by spoolSink.mu.
	endWarned time.Time
}

type sinkSession struct {
	run      *sinkRun
	conn     *tls.Conn
	gen      uint64
	instance string
	gmu      sync.Mutex // grant, epoch, bytesSince: the pump and Tick both regrant
	grant    runnerspool.Grant
	// bytesSince is the record-body bytes committed above grant.Base, the
	// same bytes the proxy counts against grant.Bytes.
	bytesSince int64
	epoch      uuid.UUID
	// wsem is the write lock, a channel so a writer waits only as long as its context allows. handle holds it from
	// before the session is published until the accept and the first grant are written (ready): a proxy takes only an
	// accept as a session's first frame (remoteSink.session), so no Drain, regrant or ack may go before them.
	wsem  chan struct{}
	ready atomic.Bool // set once, under wsem; Tick reads it without waiting for wsem
	trace bool        // its accept granted call spans: ended when the organisation's version no longer gives that grant
	orgV  int         // the organisation's version its accept named (sinkGrantOf): ended when it moves
}

// send writes f once the session is ready. The wait for the write lock (another frame's write, or the accept still
// being written) and the write itself end with ctx, and a ctx that has ended sends nothing.
func (ss *sinkSession) send(ctx context.Context, f proxy.SinkFrame) error {
	select {
	case ss.wsem <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-ss.wsem }()
	if !ss.ready.Load() {
		return errSessionNotReady
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	err := ss.write(ctx, f)
	if err != nil {
		// The frame may be cut short and no frame can follow it, so the session ends and the proxy reconnects. The raw
		// connection is closed: a TLS close would first try, for up to 5 seconds, to write its alert where this
		// frame's write just failed.
		_ = ss.conn.NetConn().Close()
	}
	return err
}

// write writes f under the held write lock, for at most sinkHelloTimeout or until ctx's deadline, whichever is first.
// A ctx that ends mid-write interrupts it. The interrupt has run or is disarmed when write returns, before the lock is
// released, so it never cuts the next writer's frame.
func (ss *sinkSession) write(ctx context.Context, f proxy.SinkFrame) error {
	f.Gen = ss.gen
	deadline := time.Now().Add(sinkHelloTimeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = ss.conn.SetWriteDeadline(deadline)
	interrupted := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		_ = ss.conn.SetWriteDeadline(time.Now())
		close(interrupted)
	})
	err := proxy.WriteSinkFrame(ss.conn, f)
	if !stop() {
		<-interrupted
	}
	return err
}

// loadOrCreateSinkCert keeps the sink's key at path (0600) so its pin survives
// a runnerd restart; the self-signed certificate around it is rebuilt each
// start. It returns the pin: hex SHA-256 of the SubjectPublicKeyInfo.
func loadOrCreateSinkCert(path string) (tls.Certificate, string, error) {
	var key *ecdsa.PrivateKey
	b, err := os.ReadFile(path)
	switch {
	case err == nil:
		st, serr := os.Lstat(path)
		if serr != nil || !st.Mode().IsRegular() || st.Mode().Perm()&0o077 != 0 {
			return tls.Certificate{}, "", errors.New("decision sink key file must be a private regular file")
		}
		blk, _ := pem.Decode(b)
		if blk == nil {
			return tls.Certificate{}, "", errors.New("decision sink key file is not PEM")
		}
		if key, err = x509.ParseECPrivateKey(blk.Bytes); err != nil {
			return tls.Certificate{}, "", err
		}
	case errors.Is(err, os.ErrNotExist):
		if key, err = ecdsa.GenerateKey(elliptic.P256(), rand.Reader); err != nil {
			return tls.Certificate{}, "", err
		}
		der, merr := x509.MarshalECPrivateKey(key)
		if merr != nil {
			return tls.Certificate{}, "", merr
		}
		f, oerr := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if oerr != nil {
			return tls.Certificate{}, "", oerr
		}
		werr := pem.Encode(f, &pem.Block{Type: "EC PRIVATE KEY", Bytes: der})
		if err := errors.Join(werr, f.Sync(), f.Close()); err != nil {
			return tls.Certificate{}, "", err
		}
	default:
		return tls.Certificate{}, "", err
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(time.Now().UnixNano()), NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().AddDate(10, 0, 0)}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	leaf, err := x509.ParseCertificate(der)
	if err != nil {
		return tls.Certificate{}, "", err
	}
	sum := sha256.Sum256(leaf.RawSubjectPublicKeyInfo)
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key, Leaf: leaf}, hex.EncodeToString(sum[:]), nil
}

// newSinkKey makes a run's 32-byte key: the hex goes into the proxy config,
// only its hash is kept.
func newSinkKey() (string, [32]byte, error) {
	var k [32]byte
	if _, err := rand.Read(k[:]); err != nil {
		return "", [32]byte{}, err
	}
	return hex.EncodeToString(k[:]), sha256.Sum256(k[:]), nil
}

func newSpoolSink(opts spoolSinkOptions) *spoolSink {
	pin := ""
	if len(opts.Cert.Certificate) > 0 {
		if leaf, err := x509.ParseCertificate(opts.Cert.Certificate[0]); err == nil {
			sum := sha256.Sum256(leaf.RawSubjectPublicKeyInfo)
			pin = hex.EncodeToString(sum[:])
		}
	}
	s := &spoolSink{opts: opts, pin: pin, runs: map[uuid.UUID]*sinkRun{}, pending: make(chan struct{}, sinkMaxPending), tls: hoptls.RequireHybrid(&tls.Config{
		MinVersion: tls.VersionTLS13, NextProtos: []string{proxy.SinkALPN}, Certificates: []tls.Certificate{opts.Cert},
	})}
	s.org.onChange = func(int, int) { s.renegotiate() }
	return s
}

// sinkGrantOf is what an accept grants while the organisation stores version v: call spans (Trace) from version 2, and
// v up to what this build keeps (OrgRecordVersion). An accept and renegotiate each read the version once and derive
// both from that read, so a session's two never come from different versions.
func sinkGrantOf(v int) (trace bool, orgV int) {
	return v >= runnerspool.TraceRecordVersion, min(runnerspool.RecordVersion, v)
}

// renegotiate closes every live session whose accept no longer matches the organisation's version: its grant of call
// spans (a granted session once the version no longer covers call spans, and an ungranted one once it does) or the
// version it named. Each proxy reconnects, its unacknowledged records resend unchanged, and its new accept carries
// the new grant, so new calls resume after an organisation returns to version 2, and the TLS groups stop or resume
// as it falls below or returns to version 3. A session accepted concurrently reads the version under the same lock,
// after Set has stored it, so none keeps a grant it should not have.
func (s *spoolSink) renegotiate() {
	s.mu.Lock()
	trace, orgV := sinkGrantOf(s.org.Get())
	var stale []net.Conn
	for _, r := range s.runs {
		if r.sess != nil && (r.sess.trace != trace || r.sess.orgV != orgV) {
			stale = append(stale, r.sess.conn)
		}
	}
	s.mu.Unlock()
	for _, c := range stale {
		c.Close()
	}
}

// SPKIPin is decision_sink.spki_sha256 for every proxy config.
func (s *spoolSink) SPKIPin() string { return s.pin }

// Register opens the run's spool and holds its writer lock, so Seal defers,
// unless the producer is already settled. K2 calls it before creating the
// proxy pod and again for every non-retired run at startup, before Online.
func (s *spoolSink) Register(runID uuid.UUID, keyHash [32]byte) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errors.New("decision sink closed")
	}
	if _, ok := s.runs[runID]; ok {
		return fmt.Errorf("decision sink: run %s already registered", runID)
	}
	sp, err := runnerspool.Open(s.opts.SpoolDir(runID), runID)
	if err != nil {
		return err
	}
	l, err := sp.Liability(context.Background())
	if err != nil {
		sp.Close()
		return err
	}
	r := &sinkRun{id: runID, keyHash: keyHash, spool: sp}
	if !l.Settled() {
		if r.writer, err = sp.HoldWriter(); err != nil {
			sp.Close()
			return err
		}
	}
	s.runs[runID] = r
	return nil
}

// Succeed hands a run to a new proxy under a new key (Docker runners): a
// revive starts a new proxy process, a new producer. A run not registered yet
// is registered. A registered run's producer must be settled (ProducerGone)
// first, so the new producer never overlaps the old one; the old key stops
// authenticating in the same step.
func (s *spoolSink) Succeed(runID uuid.UUID, keyHash [32]byte) error {
	s.mu.Lock()
	r := s.runs[runID]
	if r == nil {
		s.mu.Unlock()
		return s.Register(runID, keyHash)
	}
	defer s.mu.Unlock()
	if r.writer != nil || r.sess != nil {
		return fmt.Errorf("decision sink: run %s still has a live producer", runID)
	}
	w, err := r.spool.HoldWriter()
	if err != nil {
		return err
	}
	if err := r.spool.Succeed(context.Background()); err != nil {
		return errors.Join(err, w.Close())
	}
	r.keyHash, r.writer, r.drained, r.proven, r.seen = keyHash, w, nil, nil, nil
	return nil
}

// Serve accepts proxy sessions on ln until Close.
func (s *spoolSink) Serve(ln net.Listener) error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return net.ErrClosed
	}
	s.lns = append(s.lns, ln)
	s.mu.Unlock()
	for {
		c, err := ln.Accept()
		if err != nil {
			s.mu.Lock()
			closed := s.closed
			s.mu.Unlock()
			if closed {
				return nil
			}
			return err
		}
		select {
		case s.pending <- struct{}{}:
		default:
			c.Close()
			continue
		}
		s.handlers.Add(1)
		go func() {
			defer s.handlers.Done()
			s.handle(tls.Server(&hoptls.EndConn{Conn: c}, s.tls), func() { <-s.pending })
		}()
	}
}

// hello authenticates the first frame: the run is registered and sha256(key)
// matches its stored hash, compared in constant time. It returns the hash it
// matched, which handle checks again at Accept (Succeed may replace it).
func (s *spoolSink) hello(c *tls.Conn) (*sinkRun, [32]byte, string, error) {
	_ = c.SetDeadline(time.Now().Add(sinkHelloTimeout))
	if err := c.Handshake(); err != nil {
		return nil, [32]byte{}, "", err
	}
	if c.ConnectionState().NegotiatedProtocol != proxy.SinkALPN {
		return nil, [32]byte{}, "", errors.New("decision sink: wrong protocol")
	}
	f, err := proxy.ReadSinkFrame(c)
	if err != nil {
		return nil, [32]byte{}, "", err
	}
	key, kerr := hex.DecodeString(f.Key)
	id, ierr := uuid.Parse(f.RunID)
	s.mu.Lock()
	r := s.runs[id]
	want := [32]byte{}
	if r != nil {
		want = r.keyHash
	}
	s.mu.Unlock()
	got := sha256.Sum256(key)
	match := subtle.ConstantTimeCompare(got[:], want[:]) == 1
	if f.T != proxy.FrameHello || f.V != proxy.SinkVersion || kerr != nil || len(key) != 32 || ierr != nil || r == nil || !match {
		return nil, [32]byte{}, "", errors.New("decision sink: hello refused")
	}
	return r, want, f.Instance, nil
}

// handle runs one session. releaseSlot gives back the connection's pending slot once its hello has ended.
func (s *spoolSink) handle(c *tls.Conn, releaseSlot func()) {
	defer c.Close()
	r, keyHash, instance, err := s.hello(c)
	releaseSlot()
	if err != nil {
		// A refused hello is silent, but a classical-only peer is named, as at the other hybrid listeners.
		if errors.Is(err, hoptls.ErrClassicalPeer) {
			slog.Warn("wardyn-runnerd: decision sink refused a peer", slog.String("remote", c.RemoteAddr().String()), slog.Any("err", err))
		}
		return
	}
	ctx := context.Background()
	epoch := runneractivity.Capture(s.opts.ActivityDir(r.id))
	// Invariant: a session is accepted and published in one section under the sink's lock, the one
	// ProducerGone settles under. Accept persists the new generation and the grant before the reply, with
	// the key checked again, so a hello that passed with a key Succeed has since replaced never claims the
	// new producer's spool; and a settlement either takes this session or comes first, when Accept refuses
	// the settled producer.
	s.mu.Lock()
	if s.runs[r.id] != r || r.keyHash != keyHash {
		s.mu.Unlock()
		return
	}
	actx, cancel := context.WithTimeout(ctx, sinkAcceptBound)
	acc, err := r.spool.Accept(actx, instance)
	cancel()
	if err != nil {
		s.mu.Unlock()
		slog.Warn("runnerd: decision sink session refused", slog.String("run_id", r.id.String()), slog.Any("err", err))
		return
	}
	trace, orgV := sinkGrantOf(s.org.Get())
	ss := &sinkSession{run: r, conn: c, gen: acc.Gen, instance: instance, grant: acc.Grant, epoch: epoch, wsem: make(chan struct{}, 1),
		trace: trace, orgV: orgV}
	ss.wsem <- struct{}{} // held until the accept and the first grant are written
	old := r.sess
	// A drained reply names the generation it came on, which this accept moves past: the proxy tells the new session.
	r.sess, r.drained, r.proven = ss, nil, nil
	s.mu.Unlock()
	if old != nil {
		old.conn.Close() // superseded: its gen is fenced in the manifest already
	}
	_ = c.SetDeadline(time.Time{})
	// RecordVersion is a build fact, whatever the organisation stores: this runner keeps a body of every version this build knows, and its
	// replay holds one an older organisation cannot store. Trace and OrgRecordVersion carry what the organisation stores.
	accept := proxy.SinkFrame{T: proxy.FrameAccept, Seq: acc.Seq, Usage: true, DNS: true, RecordVersion: runnerspool.RecordVersion, OrgRecordVersion: orgV, Trace: trace}
	err = ss.write(ctx, accept)
	if err == nil {
		err = ss.write(ctx, grantFrame(acc.Grant, epoch))
	}
	ss.ready.Store(err == nil)
	<-ss.wsem
	if err != nil {
		s.ended(ss, err)
		return
	}
	// pump returns only with the error that ended the session.
	err = s.pump(ctx, ss)
	s.ended(ss, err)
	slog.Info("runnerd: decision sink session disconnected", slog.String("run_id", r.id.String()), slog.Any("err", err))
}

func grantFrame(g runnerspool.Grant, epoch uuid.UUID) proxy.SinkFrame {
	return proxy.SinkFrame{T: proxy.FrameGrant, Epoch: epoch, Base: g.Base, Through: g.Through, Bytes: g.Bytes}
}

// ended marks a session disconnected (never an exit, R3-M1) and asks K2 for
// an immediate pod read. err is why its reader stopped: only the proxy's normal
// end of the stream (errStreamEnd), read by the run's current session, proves
// its drained reply (sinkRun.proven).
func (s *spoolSink) ended(ss *sinkSession, err error) {
	ss.conn.Close()
	s.mu.Lock()
	current := ss.run.sess == ss
	if current {
		ss.run.sess = nil
		if errors.Is(err, errStreamEnd) {
			ss.run.proven = ss.run.drained
		}
	}
	s.mu.Unlock()
	if current && s.opts.OnSessionEnd != nil {
		s.opts.OnSessionEnd(ss.run.id)
	}
}

func (s *spoolSink) pump(ctx context.Context, ss *sinkSession) error {
	r := ss.run
	for {
		f, err := proxy.ReadSinkFrame(ss.conn)
		if errors.Is(err, io.EOF) { // only at a frame's boundary: a stream cut inside one is io.ErrUnexpectedEOF
			// crypto/tls answers io.EOF for a raw end between records too (hoptls.EndConn).
			if ec, ok := ss.conn.NetConn().(*hoptls.EndConn); ok && !ec.RawEnd() {
				return errStreamEnd
			}
			return errStreamCut
		}
		if err != nil {
			return err
		}
		if f.Gen != ss.gen {
			return errors.New("frame from another generation")
		}
		switch f.T {
		case proxy.FrameRecord:
			// The version first, from the raw bytes: a body newer than this build keeps would lose its new fields
			// in the decode below. The session ends with nothing persisted and nothing acknowledged.
			v, err := runnerspool.RecordVersionOfBytes(f.Body)
			if err != nil || v > runnerspool.RecordVersion {
				return errors.New("a record body newer than this runner keeps")
			}
			var body proxy.RecordBody
			if err := json.Unmarshal(f.Body, &body); err != nil {
				return err
			}
			// A body that declares less than its decision needs (a span id or a call under v 1) is malformed: the
			// spool would store it at the version its fields need, under bytes that say otherwise. It ends the
			// session the same way, before any receipt or activity.
			if v < runnerspool.RecordVersionOf(body.Decision) {
				return errors.New("a record body that declares a lower version than its fields need")
			}
			sum := sha256.Sum256(f.Body)
			disp, fresh, err := r.spool.Produce(ctx, runnerspool.Produced{Gen: ss.gen, Instance: ss.instance, Seq: f.Seq,
				Hash: hex.EncodeToString(sum[:]), Admitted: body.Admitted, Decision: body.Decision})
			if err != nil {
				return err
			}
			if fresh && disp == runnerspool.Appended && body.Activity {
				_ = runneractivity.Record(s.opts.ActivityDir(r.id), body.Epoch)
			}
			if err := ss.send(ctx, proxy.SinkFrame{T: proxy.FrameAck, Seq: f.Seq, Disposition: string(disp)}); err != nil {
				return err
			}
			var added int64
			if fresh {
				added = int64(len(f.Body))
			}
			if err := s.regrant(ctx, ss, f.Seq, added); err != nil {
				return err
			}
		case proxy.FrameRefused:
			if err := r.spool.ProducerRefused(ctx, ss.gen, ss.instance, f.Total); err != nil {
				return err
			}
		case proxy.FrameDrained:
			// Only the run's current session stores the reply: a superseded one's names a generation the spool has
			// moved past, which the settlement refuses, and must not replace the newer session's.
			s.mu.Lock()
			if r.sess == ss {
				r.drained = &runnerspool.Drained{Gen: ss.gen, FinalSeq: f.FinalSeq, Consumed: f.Consumed}
				if r.seen == nil || f.Consumed > r.seen.Consumed {
					r.seen = r.drained
				}
			}
			s.mu.Unlock()
		case proxy.FrameLapsed:
			// Evidence only on an authenticated session at the current gen.
			s.mu.Lock()
			current := r.sess == ss
			s.mu.Unlock()
			if l, err := r.spool.Liability(ctx); err == nil && current && l.Gen == ss.gen && s.opts.OnLapsed != nil {
				s.opts.OnLapsed(r.id, f.Reason)
			}
		default:
			return fmt.Errorf("unexpected frame %q", f.T)
		}
	}
}

// regrant persists fresh credit (and the current activity epoch) before
// sending it: after a record (seq > 0, carrying body bytes) once half the
// grant's records or half its bytes are used, from Tick (seq 0) whenever the
// credit or the epoch changed.
func (s *spoolSink) regrant(ctx context.Context, ss *sinkSession, seq, body int64) error {
	ss.gmu.Lock()
	defer ss.gmu.Unlock()
	ss.bytesSince += body
	if seq > 0 && ss.grant.Through-seq >= runnerspool.GrantRecords/2 && 2*ss.bytesSince < ss.grant.Bytes {
		return nil
	}
	epoch := runneractivity.Capture(s.opts.ActivityDir(ss.run.id))
	g, changed, err := ss.run.spool.Regrant(ctx, ss.gen, ss.instance)
	if err != nil {
		return err
	}
	if !changed && epoch == ss.epoch {
		return nil
	}
	if changed {
		ss.bytesSince = 0 // the new grant's Base is the committed producer seq
	}
	ss.grant, ss.epoch = g, epoch
	return ss.send(ctx, grantFrame(g, epoch))
}

// sinkDrainPoll is how often Drain looks at the run while it waits: for a session, a reconnect or the reply.
const sinkDrainPoll = 25 * time.Millisecond

// Drain asks the run's proxy to stop reserving and flush, and returns its drained reply, waiting at most
// sinkDrainTimeout in all. It is for the producer keyHash, the key of the proxy the caller is stopping
// (anyProducer: the run's producer when Drain first looks). A session that ends before the reply is followed to
// the same producer's next one, which is asked again (a proxy drains once, however often it is asked), and once that
// producer is settled or the run handed to a new one (Succeed) the drain ends, and the new producer is never asked.
// Every caller for the producer returns the reply the sink stored, one stored before it came included, without
// asking again. A run the sink does not hold, a producer already settled, or a run already another key's is
// errNothingToDrain at once, before any frame is sent; a producer settled or replaced while Drain waits, before it
// answered, is errDrainUnanswered; a bound that ends before any session came is errNoSinkSession. Containment
// proceeds whatever it returns.
func (s *spoolSink) Drain(ctx context.Context, runID uuid.UUID, keyHash [32]byte) (runnerspool.Drained, error) {
	ctx, cancel := context.WithTimeout(ctx, sinkDrainTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return runnerspool.Drained{}, err
	}
	tick := time.NewTicker(sinkDrainPoll)
	defer tick.Stop()
	var run *sinkRun
	var key [32]byte      // the producer's key (sinkRun.keyHash), which no later producer of the run has
	var producer *os.File // the producer's held writer lock (sinkRun.writer)
	var asked *sinkSession
	sawSession := false
	timedOut := func(err error) error {
		if !sawSession {
			return fmt.Errorf("%w: waited for a reconnect: %w", errNoSinkSession, err)
		}
		return fmt.Errorf("decision sink: no drained reply: %w", err)
	}
	for first := true; ; first = false {
		if err := s.lockCtx(ctx); err != nil {
			return runnerspool.Drained{}, timedOut(err)
		}
		r := s.runs[runID]
		if first && r != nil && (keyHash == anyProducer || r.keyHash == keyHash) {
			run, key, producer = r, r.keyHash, r.writer
		}
		if r == nil || r != run || producer == nil || r.keyHash != key {
			s.mu.Unlock()
			if first {
				return runnerspool.Drained{}, errNothingToDrain
			}
			return runnerspool.Drained{}, errDrainUnanswered
		}
		// The producer's reply, even when another path settled it since (Succeed clears the reply with the key).
		if d := r.drained; d != nil {
			s.mu.Unlock()
			return *d, nil
		}
		if r.writer != producer {
			s.mu.Unlock()
			return runnerspool.Drained{}, errDrainUnanswered
		}
		ss := r.sess
		s.mu.Unlock()
		if drainLooked != nil {
			drainLooked(ss)
		}
		sawSession = sawSession || ss != nil
		// A send that fails leaves the session unasked: the session is ending (send ends one whose write failed), and
		// a later look finds the next one.
		if ss != nil && ss != asked && ss.send(ctx, proxy.SinkFrame{T: proxy.FrameDrain}) == nil {
			asked = ss
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			return runnerspool.Drained{}, timedOut(ctx.Err())
		}
	}
}

// lockCtx takes s.mu unless ctx ends first: an Accept or a registration on a hung disk can hold it, and Drain must
// still answer within its own bound.
func (s *spoolSink) lockCtx(ctx context.Context) error {
	for !s.mu.TryLock() {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(5 * time.Millisecond):
		}
	}
	return nil
}

// ProducerGone writes off the liability of the run's producer keyHash on
// completion evidence only (never a NotFound alone or termination unknown):
// exact on a proven drained reply (sinkRun.proven) at the current gen with
// every sequence committed, else an estimate never below the loss the proxy
// reported to this process (sinkRun.seen, which a restart loses). It emits the
// loss row when the reserve is free (Tick retries otherwise) and releases the
// writer lock, so Seal waits only for the org's ack. The settlement runs in one
// section under the sink's lock, as handle's Accept does (the invariant there):
// a session still live is detached and abandoned, with no proof, and a record
// it still sends is refused by the settled grant. A retry after a failed
// settlement finds the same proof, or none, and the same reported loss.
//
// keyHash is the producer the caller has completion evidence for: the key the
// proxy it saw end was started with. Once the run is another producer's, handed
// over by Succeed or registered again under a new key, the call concerns a
// producer already settled and does nothing. anyProducer is a removal that saw
// no proxy's own key, and settles the run's producer, whatever its key: one a
// revive started since included, while it serves (#4656).
func (s *spoolSink) ProducerGone(ctx context.Context, runID uuid.UUID, keyHash [32]byte) (runnerspool.Loss, error) {
	s.mu.Lock()
	r := s.runs[runID]
	if r == nil {
		s.mu.Unlock()
		return runnerspool.Loss{}, fmt.Errorf("%w: %s", errSinkRunUnknown, runID)
	}
	if keyHash != anyProducer && r.keyHash != keyHash {
		s.mu.Unlock()
		return runnerspool.Loss{}, nil
	}
	ss := r.sess
	r.sess = nil
	d, proven := r.seen, false
	if r.proven != nil {
		d, proven = r.proven, true
	}
	loss, err := r.spool.SettleLoss(ctx, d, proven)
	if err == nil {
		_, err = r.spool.EmitLoss(ctx)
	}
	var w *os.File
	if err == nil {
		w, r.writer = r.writer, nil
	}
	s.mu.Unlock()
	if ss != nil {
		_ = ss.conn.NetConn().Close() // abandoned: a TLS close could first wait to write its alert
	}
	if w != nil {
		err = w.Close()
	}
	return loss, err
}

// Liability reads the run's durable producer state.
func (s *spoolSink) Liability(ctx context.Context, runID uuid.UUID) (runnerspool.Liability, error) {
	s.mu.Lock()
	r := s.runs[runID]
	s.mu.Unlock()
	if r == nil {
		return runnerspool.Liability{}, fmt.Errorf("decision sink: run %s not registered", runID)
	}
	return r.spool.Liability(ctx)
}

// Tick regrants live sessions (fresh capacity after org acks, a new activity
// epoch) and retries loss rows waiting on the reserve. It forgets a run whose
// spool directory is gone (its evidence erased) and a settled run whose spool
// is sealed (retired): neither has anything left for the sink, and each would
// otherwise keep its handles and be read every tick for the process's life.
func (s *spoolSink) Tick(ctx context.Context) {
	s.mu.Lock()
	runs := make([]*sinkRun, 0, len(s.runs))
	for _, r := range s.runs {
		runs = append(runs, r)
	}
	s.mu.Unlock()
	for _, r := range runs {
		if _, err := r.spool.EmitLoss(ctx); err != nil {
			if _, serr := os.Stat(s.opts.SpoolDir(r.id)); errors.Is(serr, fs.ErrNotExist) {
				s.forget(r)
				continue
			}
			slog.Warn("runnerd: decision sink loss row not written", slog.String("run_id", r.id.String()), slog.Any("err", err))
		}
		s.mu.Lock()
		ss, settled := r.sess, r.writer == nil && r.sess == nil
		s.mu.Unlock()
		if settled {
			if l, err := r.spool.Liability(ctx); err == nil && l.Sealed {
				s.forget(r)
				continue
			}
		}
		// A session not yet ready is skipped, not waited for: its accept is still being written, and its first grant
		// comes after it.
		if ss != nil && ss.ready.Load() {
			if err := s.regrant(ctx, ss, 0, 0); err != nil {
				ss.conn.Close()
			}
		}
	}
}

// endWarnEvery spaces the log lines of a VM end that keeps failing.
var endWarnEvery = time.Minute

// EndVMsOnFullSpool turns on the full-spool rule for Linux VM sandboxes: end is asked to end a run's
// VM and reports false for a run that is not one. Without it a full spool only stops the run's proxy
// admitting (the proxy holds a request, then answers a retryable 503).
func (s *spoolSink) EndVMsOnFullSpool(end func(ctx context.Context, runID uuid.UUID) (bool, error)) {
	s.mu.Lock()
	s.endVM = end
	s.mu.Unlock()
}

// EndVMsWithFullSpools ends the Linux VM of each run whose spool has no room left (Spool.Full). The
// spool is capped, and a VM that keeps running past the cap would act with its decisions unrecorded.
// Called from the containment tick; a run is acted on once, and an end that failed is tried again. A run
// whose end is under way is marked in its spool first (Spool.SetEndPending), so a restart finishes it.
func (s *spoolSink) EndVMsWithFullSpools(ctx context.Context) {
	s.mu.Lock()
	end := s.endVM
	var runs []*sinkRun
	for _, r := range s.runs {
		if !r.fullHandled {
			runs = append(runs, r)
		}
	}
	s.mu.Unlock()
	if end == nil {
		return
	}
	for _, r := range runs {
		full, err := r.spool.Full(ctx)
		if err != nil {
			continue
		}
		pending := false
		if !full {
			// A pass a restart cut short: the proxy that reconnected reset Full, the VM is still to be ended.
			if pending, err = r.spool.EndPending(ctx); err != nil || !pending {
				continue
			}
		} else if err := r.spool.SetEndPending(ctx, true); err != nil {
			// Not durable, so not started: the next pass tries again.
			s.warnEnd(r, err)
			continue
		}
		isVM, err := end(ctx, r.id)
		if err != nil {
			s.warnEnd(r, err)
			continue
		}
		if err := r.spool.SetEndPending(ctx, false); err != nil {
			// The VM is ended; a leftover marker only has the next start end it again.
			s.warnEnd(r, err)
		}
		s.mu.Lock()
		r.fullHandled = true
		s.mu.Unlock()
		if isVM {
			slog.Warn("runnerd: a Linux VM's audit spool is full, so its VM was ended", slog.String("run_id", r.id.String()))
		}
	}
}

// warnEnd logs a failure to end a run's VM: the first, then at most one per endWarnEvery (it is retried
// every tick).
func (s *spoolSink) warnEnd(r *sinkRun, err error) {
	s.mu.Lock()
	due := r.endWarned.IsZero() || time.Since(r.endWarned) >= endWarnEvery
	if due {
		r.endWarned = time.Now()
	}
	s.mu.Unlock()
	if due {
		slog.Warn("runnerd: ending a Linux VM whose audit spool is full will retry", slog.String("run_id", r.id.String()), slog.Any("err", err))
	}
}

// fullRuleOn reports whether the full-spool rule is on (the runner offers Linux VM sandboxes).
//
//lint:ignore U1000 used by the docker build (production_docker.go)
func (s *spoolSink) fullRuleOn() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.endVM != nil
}

// Unregister forgets a settled or retired run.
func (s *spoolSink) Unregister(runID uuid.UUID) {
	s.mu.Lock()
	r := s.runs[runID]
	delete(s.runs, runID)
	var ss *sinkSession
	if r != nil {
		ss, r.sess = r.sess, nil
	}
	s.mu.Unlock()
	if r != nil {
		r.close(ss)
	}
}

// forget drops r and releases its handles, unless another registration has taken its id since.
func (s *spoolSink) forget(r *sinkRun) {
	s.mu.Lock()
	if s.runs[r.id] != r {
		s.mu.Unlock()
		return
	}
	delete(s.runs, r.id)
	ss := r.sess
	r.sess = nil
	s.mu.Unlock()
	r.close(ss)
}

func (r *sinkRun) close(ss *sinkSession) {
	if ss != nil {
		ss.conn.Close()
	}
	if r.writer != nil {
		r.writer.Close()
	}
	r.spool.Close()
}

// Close stops serving and releases every run's handles. The writer locks go
// with the process, as a crash would drop them; the manifest's grant check
// keeps Seal deferred regardless (P3).
func (s *spoolSink) Close() error {
	s.mu.Lock()
	s.closed = true
	lns, runs := s.lns, s.runs
	s.runs = map[uuid.UUID]*sinkRun{}
	sess := map[*sinkRun]*sinkSession{}
	for _, r := range runs {
		sess[r], r.sess = r.sess, nil
	}
	s.mu.Unlock()
	var err error
	for _, ln := range lns {
		err = errors.Join(err, ln.Close())
	}
	for _, r := range runs {
		r.close(sess[r])
	}
	return err
}
