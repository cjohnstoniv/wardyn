// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"cmp"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptrace"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/net/http2"

	"github.com/cjohnstoniv/wardyn/internal/egress"
)

// This file handles a peer that speaks HTTP/2 WITHOUT negotiating it: caught
// either by a post-TLS byte sniff at dial time (sniffH2) or by net/http's own
// parse error for a peer that answers only after reading a request
// (isH2Preface). roundTripUpstream then resends over HTTP/2 when replayable
// and remembers the host; otherwise it refuses with
// builtin:upstream-protocol-mismatch and a 400.

// isH2Preface reports whether err is net/http's "malformed HTTP response"
// failure (a bare badStringError with no exported type or sentinel) WRAPPING
// an HTTP/2 frame header — the shape a peer answers with when it speaks
// HTTP/2 only after reading a request on a connection that negotiated no
// ALPN (a peer that speaks first is caught earlier, by sniffH2). With no
// errors.As handle into it, matching relies on the exact message shape
// "malformed HTTP response %q", so an ordinary corrupted response won't match.
//
// sniffH2's own byte read exists for cases the error text can't carry:
// SETTINGS bytes on a different parse arm, or none logged at all — both from
// a peer that writes before it reads, which is what the dial-time sniff sees.
func isH2Preface(err error) bool {
	if err == nil {
		return false
	}
	const marker = `malformed HTTP response "`
	msg := err.Error()
	i := strings.Index(msg, marker)
	if i < 0 {
		return false
	}
	raw, uerr := strconv.Unquote(msg[i+len(marker)-1:])
	return uerr == nil && isH2FrameHeader([]byte(raw))
}

// isH2FrameHeader reports whether b starts with a valid HTTP/2 SETTINGS
// frame header (RFC 9113 §4.1) on stream 0 — what a compliant HTTP/2 server
// always sends first, unprompted, as its half of the connection preface.
func isH2FrameHeader(b []byte) bool {
	const frameTypeSettings = 0x04
	return len(b) >= 9 && b[3] == frameTypeSettings && b[5] == 0 && b[6] == 0 && b[7] == 0 && b[8] == 0
}

// h2ProbeTimeout bounds sniffH2's wait for an unprompted SETTINGS frame.
// Paid once per host (memoized in h2Fallback.hosts) and only when ALPN
// negotiated nothing at all.
const h2ProbeTimeout = 250 * time.Millisecond

// tlsHandshakeTimeout mirrors the egress http.Transport's TLSHandshakeTimeout,
// which a DialTLSContext hook bypasses and so has to apply itself.
const tlsHandshakeTimeout = 15 * time.Second

// errPeerSpeaksH2 is sniffH2's verdict when the peer sends an HTTP/2 SETTINGS
// frame on a no-ALPN connection; the dial fails before any request byte is
// written and roundTripUpstream turns it into the HTTP/2 fallback.
var errPeerSpeaksH2 = errors.New("peer sent an HTTP/2 SETTINGS frame without negotiating h2")

// errNoUnpromptedBytes is sniffH2's verdict for an HTTP/1.1 peer: nothing
// arrived in the probe window. The connection is still usable.
var errNoUnpromptedBytes = errors.New("peer sent nothing before the request")

type dialFunc = func(ctx context.Context, network, addr string) (net.Conn, error)

// h2Fallback is the HTTP/2 path for a peer that speaks HTTP/2 without
// negotiating it. hosts maps a memoKey to what this run learned: true, go
// straight to the fallback transport; false, skip the sniff on later
// connections. No TTL — a peer's protocol doesn't change mid-run — but the
// memo is bounded (h2Memo). Uses x/net's deprecated http2.Transport because
// net/http itself only speaks HTTP/2 over TLS when ALPN selected h2, which
// these peers never do.
type h2Fallback struct {
	//lint:ignore SA1019 net/http cannot speak HTTP/2 over TLS unless ALPN selected h2 (see h2Fallback)
	transport *http2.Transport
	hosts     h2Memo
}

// h2MemoMax bounds the peers h2Memo holds; past it the memo starts empty again, as dnsCacheMax does for the DNS
// cache, and a forgotten peer is learned again on its next connection.
const h2MemoMax = 4096

// h2Memo maps a memoKey to a bool. Load and Store keep sync.Map's shape (the value is an any) so every
// caller's type assertion stays as it was.
type h2Memo struct {
	mu sync.Mutex
	m  map[string]bool
}

func (h *h2Memo) Load(key string) (any, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	v, ok := h.m[key]
	return v, ok
}

func (h *h2Memo) Store(key string, v any) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, known := h.m[key]; !known && len(h.m) >= h2MemoMax {
		h.m = nil
	}
	if h.m == nil {
		h.m = make(map[string]bool)
	}
	h.m[key] = v.(bool)
}

// offerHTTP2 makes p.transport offer h2,http/1.1, sniffs a no-ALPN peer for
// HTTP/2, and builds the fallback transport. Both TLS paths dial through the
// SAME egressDial so the fallback reaches nothing the HTTP/1.1 lane could
// not. p.transport gets a PRIVATE copy of base since enabling HTTP/2 appends
// to TLSClientConfig.NextProtos on first use.
func (p *Proxy) offerHTTP2(egressDial dialFunc, base *tls.Config) {
	p.transport.ForceAttemptHTTP2 = true
	p.transport.TLSClientConfig = base.Clone()
	// A dead HTTP/2 connection answers no ping, so it is closed instead of holding the requests sent on it.
	p.transport.HTTP2 = &http.HTTP2Config{SendPingTimeout: h2PingAfter, PingTimeout: h2PingTimeout}
	sessions := tls.NewLRUClientSessionCache(tlsSessionCacheSize)
	p.transport.DialTLSContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		cfg := base.Clone()
		if cfg == nil {
			cfg = &tls.Config{}
		}
		if cfg.ServerName == "" {
			cfg.ServerName, _, _ = net.SplitHostPort(addr)
		}
		cfg.NextProtos = []string{"h2", "http/1.1"}
		// Resumes an earlier session with the upstream, saving the full handshake; offerGatewayClientCert
		// turns this off again on a dial that offers a client certificate.
		cfg.ClientSessionCache = sessions
		p.offerGatewayClientCert(cfg, addr)
		tc, err := handshakeOver(ctx, egressDial, network, addr, cfg)
		if err != nil {
			return nil, err
		}
		key := memoKeyFromAddr(addr)
		if v, seen := p.h2.hosts.Load(key); tc.ConnectionState().NegotiatedProtocol != "" || (seen && !v.(bool)) {
			return tapTLSHeads(ctx, tc), nil
		}
		conn, err := sniffH2(tc)
		if errors.Is(err, errNoUnpromptedBytes) {
			// HTTP/1.1 peer: skip the probe on later connections.
			p.h2.hosts.Store(key, false)
			return tapTLSHeads(ctx, tc), nil
		}
		return conn, err
	}
	// Skips x/net's "ALPN must say h2" check on purpose: this transport
	// serves peers that never negotiate it.
	//lint:ignore SA1019 see h2Fallback
	p.h2.transport = &http2.Transport{
		//lint:ignore SA1019 see h2Fallback
		TLSClientConfig: base.Clone(),
		//lint:ignore SA1019 see h2Fallback
		IdleConnTimeout: 60 * time.Second,
		//lint:ignore SA1019 see h2Fallback
		ReadIdleTimeout: h2PingAfter,
		//lint:ignore SA1019 see h2Fallback
		PingTimeout: h2PingTimeout,
		//lint:ignore SA1019 see h2Fallback
		DialTLSContext: func(ctx context.Context, network, addr string, cfg *tls.Config) (net.Conn, error) {
			cfg = cfg.Clone()
			cfg.ClientSessionCache = sessions
			p.offerGatewayClientCert(cfg, addr)
			tc, err := handshakeOver(ctx, egressDial, network, addr, cfg)
			if err != nil {
				return nil, err // never a typed-nil *tls.Conn inside net.Conn
			}
			return tc, nil
		},
	}
}

const (
	// egressIdlePerHost is how many idle connections the egress transport keeps per upstream host.
	egressIdlePerHost = 32
	// tlsSessionCacheSize is how many upstream TLS sessions are kept to resume.
	tlsSessionCacheSize = 256
	// h2PingAfter is how long an HTTP/2 upstream connection may be silent before it is pinged, and
	// h2PingTimeout how long the ping may go unanswered before the connection is closed.
	h2PingAfter   = 15 * time.Second
	h2PingTimeout = 15 * time.Second
)

// connectStageError marks a failure while the upstream connection was being
// set up (the dial or the TLS handshake), so classifyUpstreamErr keeps a reset
// there apart from one on an open connection. Its text is err's own.
type connectStageError struct{ err error }

func (e *connectStageError) Error() string { return e.err.Error() }
func (e *connectStageError) Unwrap() error { return e.err }

func handshakeOver(ctx context.Context, dial dialFunc, network, addr string, cfg *tls.Config) (*tls.Conn, error) {
	raw, err := dial(ctx, network, addr)
	if err != nil {
		return nil, &connectStageError{err}
	}
	hctx, cancel := context.WithTimeout(ctx, tlsHandshakeTimeout)
	defer cancel()
	tc := tls.Client(raw, cfg)
	if err := tc.HandshakeContext(hctx); err != nil {
		_ = raw.Close()
		return nil, &connectStageError{err}
	}
	return tc, nil
}

// sniffH2 reads, for at most h2ProbeTimeout, the first 9 bytes a no-ALPN peer
// sends unprompted. No bytes (an HTTP/1.1 server) yields errNoUnpromptedBytes
// with tc still usable (crypto/tls treats a deadline as temporary). A
// SETTINGS frame header means HTTP/2; anything else is handed back unchanged.
func sniffH2(tc *tls.Conn) (net.Conn, error) {
	var hdr [9]byte
	_ = tc.SetReadDeadline(time.Now().Add(h2ProbeTimeout))
	n, _ := io.ReadFull(tc, hdr[:])
	_ = tc.SetReadDeadline(time.Time{})
	switch {
	case isH2FrameHeader(hdr[:n]):
		// RAW conn, not tc.Close: this peer is dropped mid-protocol-confusion.
		_ = tc.NetConn().Close()
		return nil, errPeerSpeaksH2
	case n == 0:
		return tc, errNoUnpromptedBytes
	}
	return &prefixedConn{Conn: tc, r: io.MultiReader(bytes.NewReader(hdr[:n]), tc)}, nil
}

// memoKey names a peer the way every other host lookup in this package does:
// lower-cased, with a trailing root-label dot dropped.
func memoKey(host, port string) string {
	return strings.TrimSuffix(strings.ToLower(host), ".") + ":" + port
}

func memoKeyFromAddr(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return strings.ToLower(addr)
	}
	return memoKey(host, port)
}

type prefixedConn struct {
	net.Conn
	r io.Reader
}

func (c *prefixedConn) Read(b []byte) (int, error) { return c.r.Read(b) }

// h2MismatchError is roundTripUpstream's protocol-mismatch failure: err is
// the HTTP/1.1 attempt's failure; h2Err is the HTTP/2 resend's, nil when
// none ran.
type h2MismatchError struct {
	alpn      string
	hadTLS    bool
	notResent bool
	err       error
	h2Err     error
}

func (e *h2MismatchError) Error() string {
	msg := "upstream protocol mismatch: " + e.err.Error()
	if e.h2Err != nil {
		msg += "; HTTP/2 resend: " + h2ResendClass(e.h2Err)
	}
	return msg
}

func (e *h2MismatchError) Unwrap() error { return e.err }

// h2ResendClass is a fixed word for why the HTTP/2 resend failed. The error's own text can carry the peer's
// GOAWAY debug data, which the peer chose and the sandbox's run reads (CWE-117), so it is never printed.
func h2ResendClass(err error) string {
	//lint:ignore SA1019 the deprecated http2.Transport h2Fallback uses still returns it on a GOAWAY; x/net names no replacement
	var goAway http2.GoAwayError
	var stream http2.StreamError
	var conn http2.ConnectionError
	var nerr net.Error
	switch {
	case errors.As(err, &goAway):
		return "GOAWAY " + goAway.ErrCode.String()
	case errors.As(err, &stream):
		return stream.Code.String()
	case errors.As(err, &conn):
		return http2.ErrCode(conn).String()
	case errors.As(err, &nerr) && nerr.Timeout():
		return "timeout"
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return "connection closed"
	}
	return "failed"
}

// peerTextClass is a fixed phrase for an upstream error whose text the upstream
// wrote: an HTTP/2 error (a GOAWAY's debug data, a stream reset's cause) or a
// response net/http could not parse, whose error quotes the line it read. The
// phrase names the class; the peer's words never become Wardyn's explanation.
func peerTextClass(err error) (string, bool) {
	//lint:ignore SA1019 see h2ResendClass
	var goAway http2.GoAwayError
	var stream http2.StreamError
	var conn http2.ConnectionError
	if errors.As(err, &goAway) || errors.As(err, &stream) || errors.As(err, &conn) {
		return "HTTP/2 error from the upstream: " + h2ResendClass(err), true
	}
	// net/http's own HTTP/2 and parse errors are unexported types; their text
	// is fixed up to the quoted part, so the prefix names them.
	switch s := err.Error(); {
	case strings.Contains(s, "malformed HTTP"), strings.Contains(s, "malformed MIME header"):
		return "malformed HTTP response from the upstream", true
	case strings.Contains(s, "GOAWAY"), strings.Contains(s, "stream error:"):
		return "HTTP/2 error from the upstream", true
	}
	return "", false
}

// roundTripUpstream is the MITM/LLM and plain lanes' round trip. A host
// already known to speak HTTP/2 unasked goes straight to the fallback
// transport; otherwise the request goes out on p.transport, and if the peer
// speaks HTTP/2 without negotiating it, the host is remembered and the
// request resent ONCE over HTTP/2 when its body can be replayed. Only an
// incomplete request returns as an error, so an allow decision always
// follows a successful round trip.
func (p *Proxy) roundTripUpstream(req *http.Request) (resp *http.Response, err error) {
	return p.roundTripUpstreamGated(req, nil)
}

// errSendGated is roundTripUpstreamGated's answer when its gate refused the send and has answered the agent.
var errSendGated = errors.New("the send was refused before it went out, and the agent was answered")

// roundTripUpstreamGated is roundTripUpstream with gate, when set, run after every check that can refuse without
// sending (the host rule, the post-quantum refusal and the must-record reserve) and before the call counts as
// sent. A gate that reports false has answered the agent; nothing is sent and errSendGated is returned.
func (p *Proxy) roundTripUpstreamGated(req *http.Request, gate func() bool) (resp *http.Response, err error) {
	req, err = p.outboundHostRuleRefused(req) // every brokered route sends here (host_rules.go)
	if err != nil {
		return nil, err
	}
	if p.pqRequire && req.URL.Scheme != "https" {
		err = &connectStageError{&pqOriginRefusal{group: egress.TLSGroupPlaintext}} // before any byte: the dial never starts
		p.noteOwnSendPQRefusal(req, err)
		return nil, err
	}
	// After every check that can refuse without sending, before the trace is stamped and the call counts as sent.
	if err = p.reserveOutbound(req); err != nil {
		return nil, err
	}
	if gate != nil && !gate() {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, errSendGated
	}
	p.stampTrace(req, false)
	callOf(req.Context()).Sent(p.now())
	req = withSentTrace(req)
	defer func() {
		noteOriginTLS(req, resp)
		p.noteOwnSendPQRefusal(req, err)
		resp = p.traceAnswer(req, resp, err)
	}()
	if isExactSend(req) {
		return p.sendExactOnce(req)
	}
	key := memoKey(req.URL.Hostname(), cmp.Or(req.URL.Port(), "443"))
	tlsLane := req.URL.Scheme == "https"
	if v, seen := p.h2.hosts.Load(key); seen && v.(bool) && tlsLane {
		//lint:ignore SA1019 see h2Fallback
		return p.h2.transport.RoundTrip(req)
	}
	// Shielded: net/http closes a request body when a dial fails, and a
	// sniffed peer fails the dial before any byte is written, so the
	// untouched body can still go out over HTTP/2.
	var shield *shieldedBody
	if req.Body != nil && req.Body != http.NoBody {
		shield = &shieldedBody{rc: req.Body, deferClose: true}
		req.Body = shield
	}
	ctx, alpnState := alpnCapture(req.Context())
	ctx, head := tapResponseHead(ctx, p.transport.MaxResponseHeaderBytes)
	resp, err = p.transport.RoundTrip(req.WithContext(ctx))
	if err == nil {
		if err = head.stripFolded(resp); err != nil {
			shield.settle(false) // the transport answered: closing the body stays its own, now or later
			_ = resp.Body.Close()
			return nil, err
		}
	}
	sniffed := errors.Is(err, errPeerSpeaksH2)
	if err == nil || (!sniffed && !isH2Preface(err)) {
		shield.settle(false) // the transport closes the body itself, now or later
		return resp, err
	}
	// hadTLS comes from the request, not the trace: net/http records the
	// handshake only for a conn that reports its TLS state, and sniffH2 may have wrapped one in a conn that does not.
	mm := &h2MismatchError{err: err, hadTLS: tlsLane}
	forgetSent(req) // the HTTP/1 attempt reached a peer that speaks only HTTP/2
	if !sniffed {
		mm.alpn, _ = alpnState()
	}
	if !tlsLane {
		shield.closeNow()
		return nil, mm
	}
	p.h2.hosts.Store(key, true)
	retry, ok := resendable(req, shield, sniffed)
	if !ok {
		mm.notResent = true
		shield.closeNow()
		return nil, mm
	}
	reused := retry.Body == io.ReadCloser(shield)
	shield.settle(reused) // a reused body is the HTTP/2 transport's to close; the original of a rebuilt one is closed below
	//lint:ignore SA1019 see h2Fallback
	resp, mm.h2Err = p.h2.transport.RoundTrip(retry)
	if !reused {
		shield.closeNow()
	}
	if mm.h2Err != nil {
		var pq *pqOriginRefusal
		if errors.As(mm.h2Err, &pq) {
			return nil, &h2ResendPolicyRefusal{refusal: mm.h2Err, mismatch: mm}
		}
		return nil, mm
	}
	return resp, nil
}

// h2ResendPolicyRefusal is the HTTP/2 resend's refusal by egress.tls.post_quantum. It unwraps to the refusal alone,
// so failUpstream answers the policy's 403 and decision rather than the protocol mismatch; mismatch stays as the
// diagnostic text.
type h2ResendPolicyRefusal struct {
	refusal  error
	mismatch *h2MismatchError
}

func (e *h2ResendPolicyRefusal) Error() string {
	return e.refusal.Error() + " (after " + e.mismatch.Error() + ")"
}

func (e *h2ResendPolicyRefusal) Unwrap() error { return e.refusal }

// shieldedBody holds back a request body's Close from an attempt that may have to be made again (while deferClose
// is set), and records whether the transport read any of it. The reader is closed once: by the transport's own Close
// after settle, by settle for a Close that came earlier, or by closeNow when nothing will send the body again.
type shieldedBody struct {
	rc         io.ReadCloser
	read       atomic.Bool
	deferClose bool

	mu         sync.Mutex
	closeAsked bool
	once       sync.Once
}

func (b *shieldedBody) Read(p []byte) (int, error) {
	b.read.Store(true)
	return b.rc.Read(p)
}

func (b *shieldedBody) Close() error {
	b.mu.Lock()
	if b.deferClose {
		b.closeAsked = true
		b.mu.Unlock()
		return nil
	}
	b.mu.Unlock()
	return b.closeRC()
}

func (b *shieldedBody) closeRC() (err error) {
	b.once.Do(func() { err = b.rc.Close() })
	return err
}

// settle ends the deferral. A Close the transport already asked for reaches the reader now, unless the body goes
// out again (reuse), when the next transport's Close is the one that counts. Nil-safe: no body, nothing to close.
func (b *shieldedBody) settle(reuse bool) {
	if b == nil {
		return
	}
	b.mu.Lock()
	b.deferClose = false
	asked := b.closeAsked
	b.closeAsked = false
	b.mu.Unlock()
	if asked && !reuse {
		_ = b.closeRC()
	}
}

// closeNow releases the reader when nothing will send the body again.
func (b *shieldedBody) closeNow() {
	if b == nil {
		return
	}
	b.settle(false)
	_ = b.closeRC()
}

// resendable returns the request to send over HTTP/2, or false when this one
// can't be sent again. A peer detected from its answer (isH2Preface) was
// written to as HTTP/1 and speaks only HTTP/2, so it did not run the request
// (forgetSent counts the write as not sent); even so the answer proves no
// outcome, so only a request net/http may repeat after a write
// (resentAfterWrite) goes again. A body net/http can rebuild is rebuilt;
// failing that, a sniffed peer's unread body goes out as-is.
func resendable(req *http.Request, shield *shieldedBody, sniffed bool) (*http.Request, bool) {
	if !sniffed && !resentAfterWrite(req) {
		return nil, false
	}
	out := req.Clone(req.Context())
	switch {
	case shield == nil: // no body, or http.NoBody
	case req.GetBody != nil:
		// Tried first: the failed attempt's write goroutine may still be
		// alive, and rebuilding hands the resend a reader it can't touch.
		body, err := req.GetBody()
		if err != nil {
			return nil, false
		}
		out.Body = body
	case sniffed && !shield.read.Load():
		// Only reachable with GetBody nil, so nothing else is reading this body.
		out.Body = shield
	default:
		return nil, false
	}
	return out, true
}

// alpnCapture attaches an httptrace.ClientTrace to ctx that records ONE
// round trip's TLS-handshake outcome, so a protocol-mismatch Cause can name
// the ALPN actually negotiated instead of guessing. The returned getter
// distinguishes "no ALPN" (handshaked, empty protocol) from "no TLS ran here"
// (never handshaked).
func alpnCapture(ctx context.Context) (context.Context, func() (proto string, handshaked bool)) {
	var negotiated string
	var done bool
	trace := &httptrace.ClientTrace{
		TLSHandshakeDone: func(state tls.ConnectionState, _ error) {
			negotiated, done = state.NegotiatedProtocol, true
		},
	}
	return httptrace.WithClientTrace(ctx, trace), func() (string, bool) { return negotiated, done }
}

// alpnOrNone renders the negotiated protocol for the h2-mismatch cause
// sentence: an empty string mid-sentence reads as a bug, "none" doesn't.
func alpnOrNone(proto string) string {
	if proto == "" {
		return "none"
	}
	return proto
}

// h2MismatchSentence is upstreamProtocolMismatchCause's sentence before the
// mask/redact pass. hadTLS is false only for the plain-HTTP test-only branch,
// where no handshake ran, so naming an ALPN outcome would be false. h2Cause is
// the HTTP/2 resend's failure as the sandbox may see it (Proxy.redactErr).
func h2MismatchSentence(e *h2MismatchError, h2Cause string) string {
	if !e.hadTLS {
		return "peer answered HTTP/2 to an HTTP/1.1 request"
	}
	s := "peer answered HTTP/2 to an HTTP/1.1 request (ALPN: " + alpnOrNone(e.alpn) + ")"
	switch {
	case e.h2Err != nil:
		s += "; the HTTP/2 resend also failed: " + h2Cause
	case e.notResent:
		s += "; not resent over HTTP/2 because the request had already been written and cannot be replayed safely; later requests to this host use HTTP/2"
	}
	return s
}

// upstreamProtocolMismatchCause runs h2MismatchSentence through the SAME
// mask + topology-redaction pass every other Cause takes: the row is visible
// to the run's own creator. The resend's failure is h2ResendClass's fixed word,
// except a certificate failure, whose text goes through redactErr first since it
// can name the gateway's chain.
func (p *Proxy) upstreamProtocolMismatchCause(e *h2MismatchError) string {
	var h2Cause string
	if e.h2Err != nil {
		h2Cause = h2ResendClass(e.h2Err)
		var hostname x509.HostnameError
		var unknown x509.UnknownAuthorityError
		var invalid x509.CertificateInvalidError
		if errors.As(e.h2Err, &hostname) || errors.As(e.h2Err, &unknown) || errors.As(e.h2Err, &invalid) {
			h2Cause = p.redactErr(e.h2Err)
		}
	}
	masked := string(maskDecisionBytes([]byte(h2MismatchSentence(e, h2Cause))))
	return p.redactTopology(masked)
}

// refuseH2Mismatch answers roundTripUpstream's *h2MismatchError, reporting
// whether err was one; any other error is left to the caller's dial-failed
// arm. seen carries the request/scan the deny row reports; nil emits no
// decision. denyDialFailed's sibling: same Via computation, but Cause is the
// h2-mismatch sentence, since the peer ANSWERED.
func (p *Proxy) refuseH2Mismatch(w http.ResponseWriter, shape errShape, err error, ruleSource string, seen *egress.DecisionLog, host, msg string) bool {
	var mm *h2MismatchError
	if !errors.As(err, &mm) {
		return false
	}
	cause := p.upstreamProtocolMismatchCause(mm)
	if seen != nil && p.sink != nil {
		dl := decisionLog(seen.Request, egress.Deny, ruleSource)
		dl.Cause = cause
		dl.Via = p.viaHop(host)
		dl.Scan = seen.Scan
		dl.GatewayCallID = seen.GatewayCallID
		p.sink.emit(dl)
	}
	port := 443
	if seen != nil && seen.Request.Port != 0 {
		port = seen.Request.Port
	}
	p.writeUpstreamProtocolMismatch(w, shape, host, port, ruleSource, msg, cause, err)
	return true
}

// failUpstream answers a failed roundTripUpstream with exactly one deny row:
// the HTTP/2 mismatch refusal (a 400), egress.tls.post_quantum's refusal (a
// 403, answerPQRefusal), or builtin:dial-failed and a 502. A
// lane's allow row is only ever emitted after a successful round trip, so a
// failed dial never over-reports an allow. seen may be nil.
func (p *Proxy) failUpstream(w http.ResponseWriter, err error, seen *egress.DecisionLog, host, msg string) {
	if p.answerHostRuleRefusal(w, p.shapeOfHost(host), err) {
		return
	}
	if p.refuseH2Mismatch(w, p.shapeOfHost(host), err, ruleSourceUpstreamProtocolMismatch, seen, host, msg) {
		return
	}
	port := 443
	if seen != nil && seen.Request.Port != 0 {
		port = seen.Request.Port
	}
	if p.answerPQRefusal(w, p.shapeOfHost(host), err, seen, host, port) {
		return
	}
	if seen != nil && p.sink != nil {
		dl := p.denyDialFailed("builtin:dial-failed", seen.Request, host, err, seen.Scan)
		dl.GatewayCallID = seen.GatewayCallID
		p.sink.emit(dl)
	}
	if classifyUpstreamErr(err) == reasonTLSUntrusted {
		w.Header().Set(egressHeaderWardynReason, reasonTLSUntrusted) // the 502 stays; a client can tell a certificate the proxy does not trust from any other 502
	}
	p.httpError(w, msg, err, http.StatusBadGateway)
}

// writeUpstreamProtocolMismatch answers the refusal to the sandbox with
// cause, never the raw wrapped net/http error — the one refusal that does
// NOT go through httpError. A 400, not the usual 502, since 502 is exactly the
// class an SDK retries blindly and a retry only helps once
// roundTripUpstream's memo routes the host to HTTP/2. The AWS lane gets
// writeAWSSDKError's modelled UpstreamProtocolMismatchException, an LLM lane
// (shape) its provider's body, any other host plain text.
//
// SECURITY: err carries the RAW, un-redacted error onto the operator-only
// slog line, masked — never into the decision row or the sandbox body.
func (p *Proxy) writeUpstreamProtocolMismatch(w http.ResponseWriter, shape errShape, host string, port int, ruleSource, msg, cause string, err error) {
	slog.Warn("proxy error returned to the sandbox", "msg", msg, "status", http.StatusBadRequest,
		"err", cause, "raw_err", string(maskDecisionBytes([]byte(err.Error()))))
	if shape == shapePlain {
		p.setProviderHeader(w, host, port)
		http.Error(w, msg+": "+cause, http.StatusBadRequest)
		return
	}
	message := brokeredMessage(reasonProtocolMismatch, p.destLabel(w, shape, host, port), ruleSource,
		"it answered HTTP/2 on a connection that did not negotiate it", cause)
	if shape == shapeAWS {
		w.Header().Set(egressHeaderWardynReason, reasonProtocolMismatch)
		writeAWSSDKError(w, http.StatusBadRequest, "UpstreamProtocolMismatchException", message)
		return
	}
	writeProviderError(w, shape, http.StatusBadRequest, reasonProtocolMismatch, message, nil)
}
