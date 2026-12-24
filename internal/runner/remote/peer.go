// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package remote

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/hoptls"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
)

// PeerConfig is what boot builds for replica-to-replica runner calls under high availability, before any store
// exists: this replica's internal address, the install's peer key, the internal CA and the control-plane URL's
// host, the one name the serving certificate carries.
type PeerConfig struct {
	URL        string
	Key        []byte
	Roots      *x509.CertPool
	ServerName string
}

// PeerLoop is the hub's way to the holder record: it claims a session's row after its inventory begins, touches
// the rows of the sessions whose link is up, drops a session's row when the session ends, and refreshes the
// holder view every runner's online answer reads.
type PeerLoop interface {
	Claim(ctx context.Context, runnerID, sessionID uuid.UUID) (bool, error)
	Touch(ctx context.Context, sessions []uuid.UUID) ([]uuid.UUID, error)
	Drop(ctx context.Context, runnerID, sessionID uuid.UUID) error
	Refresh(ctx context.Context)
}

// PeerRoute is the replica that holds a runner's session, its internal address and the session it holds.
type PeerRoute struct {
	ReplicaID string
	PeerURL   string
	SessionID uuid.UUID
}

// usableFrom reports whether replica self can call the runner through r: another replica holds it, at an address. A
// replica whose own address was refused at boot still records the sessions it holds, with none.
func (r PeerRoute) usableFrom(self string) bool { return r.ReplicaID != self && r.PeerURL != "" }

// PeerPath is the peer door on the internal listener.
const PeerPath = "/api/v1/internal/runner-peer"

// Peer door methods that are not runnerwire methods: a pin opened to take a stream, and a runner's output open
// forwarded to the run's launcher.
const (
	PeerMethodStream = "stream"
	PeerMethodOutput = "output"
	// PeerMethodCaps reads the runner's capabilities from the holder's memory; no frame reaches the runner.
	PeerMethodCaps = "caps"
	// PeerMethodLease asks the holder to send a run's lease on its session, judged on the holder's clock.
	PeerMethodLease = "lease"
)

// PeerTokenTTL is the longest a peer token is valid for; the door refuses an exp further ahead.
const PeerTokenTTL = 30 * time.Second

// peerLookupTimeout bounds the read of a runner's holder row on the caller's context: one primary-key read, so a
// wait past it is a pool or database stall, and the call answers offline rather than holding the request.
const peerLookupTimeout = 5 * time.Second

// peerTokenLife is how far ahead the dialer sets exp, under PeerTokenTTL so a small clock difference is admitted.
const peerTokenLife = 20 * time.Second

// The peer token's headers.
const (
	HeaderPeerFrom    = "Wardyn-Peer-From"
	HeaderPeerTo      = "Wardyn-Peer-To"
	HeaderPeerRunner  = "Wardyn-Peer-Runner"
	HeaderPeerSession = "Wardyn-Peer-Session"
	HeaderPeerMethod  = "Wardyn-Peer-Method"
	HeaderPeerExp     = "Wardyn-Peer-Exp"
	HeaderPeerTarget  = "Wardyn-Peer-Target"
	HeaderPeerMac     = "Wardyn-Peer-Mac"
	// HeaderPeerRefused carries a refusal's class once the mac has verified.
	HeaderPeerRefused = "Wardyn-Peer-Refused"
)

// PeerToken is one peer WebSocket's credential: both replicas, the runner, the session, the method of the pin's
// first call, its expiry (unix seconds) and the target run (the nil UUID for every method but output).
type PeerToken struct {
	From, To        string
	Runner, Session uuid.UUID
	Method          string
	Exp             int64
	Target          uuid.UUID
}

// peerTokenVersion is the encoding's version byte, bound into the mac.
const peerTokenVersion = 0x01

// encode is the bytes the mac covers: the version, then each field as a 4-byte big-endian length and its bytes,
// in the order from, to, runner, session, method, exp, target.
func (t PeerToken) encode() []byte {
	var b bytes.Buffer
	b.WriteByte(peerTokenVersion)
	field := func(v []byte) {
		var n [4]byte
		binary.BigEndian.PutUint32(n[:], uint32(len(v)))
		b.Write(n[:])
		b.Write(v)
	}
	var exp [8]byte
	binary.BigEndian.PutUint64(exp[:], uint64(t.Exp))
	field([]byte(t.From))
	field([]byte(t.To))
	field(t.Runner[:])
	field(t.Session[:])
	field([]byte(t.Method))
	field(exp[:])
	field(t.Target[:])
	return b.Bytes()
}

// MAC is HMAC-SHA256 under key of the token's encoding.
func (t PeerToken) MAC(key []byte) []byte {
	m := hmac.New(sha256.New, key)
	m.Write(t.encode())
	return m.Sum(nil)
}

// SetHeaders writes the token and its mac under key.
func (t PeerToken) SetHeaders(h http.Header, key []byte) {
	h.Set(HeaderPeerFrom, t.From)
	h.Set(HeaderPeerTo, t.To)
	h.Set(HeaderPeerRunner, t.Runner.String())
	h.Set(HeaderPeerSession, t.Session.String())
	h.Set(HeaderPeerMethod, t.Method)
	h.Set(HeaderPeerExp, strconv.FormatInt(t.Exp, 10))
	h.Set(HeaderPeerTarget, t.Target.String())
	h.Set(HeaderPeerMac, base64.RawURLEncoding.EncodeToString(t.MAC(key)))
}

// ErrPeerTokenMissing is a request with a peer field absent or unreadable.
var ErrPeerTokenMissing = errors.New("runner peer token: missing field")

// ReadPeerToken reads the token and its mac from h. Any absent or unreadable field is ErrPeerTokenMissing.
func ReadPeerToken(h http.Header) (PeerToken, []byte, error) {
	var t PeerToken
	vals := map[string]string{}
	for _, k := range []string{HeaderPeerFrom, HeaderPeerTo, HeaderPeerRunner, HeaderPeerSession, HeaderPeerMethod, HeaderPeerExp, HeaderPeerTarget, HeaderPeerMac} {
		v := h.Get(k)
		if v == "" {
			return PeerToken{}, nil, ErrPeerTokenMissing
		}
		vals[k] = v
	}
	var err error
	t.From, t.To, t.Method = vals[HeaderPeerFrom], vals[HeaderPeerTo], vals[HeaderPeerMethod]
	if t.Runner, err = uuid.Parse(vals[HeaderPeerRunner]); err != nil {
		return PeerToken{}, nil, ErrPeerTokenMissing
	}
	if t.Session, err = uuid.Parse(vals[HeaderPeerSession]); err != nil {
		return PeerToken{}, nil, ErrPeerTokenMissing
	}
	if t.Target, err = uuid.Parse(vals[HeaderPeerTarget]); err != nil {
		return PeerToken{}, nil, ErrPeerTokenMissing
	}
	if t.Exp, err = strconv.ParseInt(vals[HeaderPeerExp], 10, 64); err != nil {
		return PeerToken{}, nil, ErrPeerTokenMissing
	}
	mac, err := base64.RawURLEncoding.DecodeString(vals[HeaderPeerMac])
	if err != nil {
		return PeerToken{}, nil, ErrPeerTokenMissing
	}
	return t, mac, nil
}

// Verify reports whether mac is the token's mac under key.
func (t PeerToken) Verify(key, mac []byte) bool { return hmac.Equal(t.MAC(key), mac) }

// PeerTransport sends a call or a pinned stream to the replica that holds a runner's session. Lookup reads the
// runner's fresh holder row; it is the store's, which this package does not import.
type PeerTransport struct {
	cfg    PeerConfig
	self   string
	lookup func(ctx context.Context, runnerID uuid.UUID) (PeerRoute, bool, error)
	// dial opens the peer WebSocket; a test replaces it.
	dial func(ctx context.Context, route PeerRoute, h http.Header) (runnerwire.Conn, error)
	// rt carries dialWebSocket's requests; nil is the TLS transport of ClientTLS. A test replaces it.
	rt  http.RoundTripper
	now func() time.Time
}

// NewPeerTransport is the peer client of replica self.
func NewPeerTransport(cfg PeerConfig, self string, lookup func(ctx context.Context, runnerID uuid.UUID) (PeerRoute, bool, error)) *PeerTransport {
	pt := &PeerTransport{cfg: cfg, self: self, lookup: lookup, now: time.Now}
	pt.dial = pt.dialWebSocket
	return pt
}

// Self is this replica's id.
func (pt *PeerTransport) Self() string { return pt.self }

// ClientTLS is the peer client's TLS config: the internal CA, verified by the control-plane URL's host while it
// dials the pod address, HTTP/1.1 for the WebSocket upgrade, TLS 1.3 over a hybrid key exchange.
func ClientTLS(cfg PeerConfig) *tls.Config {
	return hoptls.RequireHybrid(&tls.Config{RootCAs: cfg.Roots, ServerName: cfg.ServerName, NextProtos: []string{"http/1.1"}, MinVersion: tls.VersionTLS13})
}

// errPeerRedirect fails a peer dial whose door answered a redirect, before a second request is sent.
var errPeerRedirect = errors.New("runner peer dial refused: the door answered a redirect")

// peerHTTPClient is the one HTTP client a peer dial uses, over rt (nil: the TLS transport of ClientTLS). It never
// follows a redirect: the handshake's signed headers would be sent on to the new address, over plain HTTP too.
func peerHTTPClient(cfg PeerConfig, rt http.RoundTripper) *http.Client {
	if rt == nil {
		rt = &http.Transport{TLSClientConfig: ClientTLS(cfg), ForceAttemptHTTP2: false}
	}
	return &http.Client{Transport: rt, CheckRedirect: func(*http.Request, []*http.Request) error { return errPeerRedirect }}
}

func (pt *PeerTransport) dialWebSocket(ctx context.Context, route PeerRoute, h http.Header) (runnerwire.Conn, error) {
	u := strings.TrimSuffix(route.PeerURL, "/") + PeerPath
	u = "wss" + strings.TrimPrefix(strings.TrimPrefix(u, "https"), "wss")
	hc := peerHTTPClient(pt.cfg, pt.rt)
	c, resp, err := websocket.Dial(ctx, u, &websocket.DialOptions{HTTPClient: hc, HTTPHeader: h, CompressionMode: websocket.CompressionDisabled})
	if resp != nil && resp.Body != nil {
		_ = resp.Body.Close()
	}
	if err != nil {
		if resp != nil && resp.Header.Get(HeaderPeerRefused) != "" {
			return nil, &peerRefusedError{class: resp.Header.Get(HeaderPeerRefused)}
		}
		return nil, err
	}
	return runnerwire.NewWebSocket(c), nil
}

// route reads the runner's holder. A row naming this replica or no address, or none, is no route: a request never
// comes back here, and this replica has no session for the runner.
func (pt *PeerTransport) route(ctx context.Context, runnerID uuid.UUID) (PeerRoute, bool) {
	lctx, cancel := context.WithTimeout(ctx, peerLookupTimeout)
	defer cancel()
	r, ok, err := pt.lookup(lctx, runnerID)
	if err != nil || !ok || !r.usableFrom(pt.self) {
		return PeerRoute{}, false
	}
	return r, true
}

// open dials route's door for one pin whose first operation is method, and runs the org end of a runnerwire peer
// over it. The peer ends when ctx ends or the door closes.
func (pt *PeerTransport) open(ctx context.Context, runnerID uuid.UUID, route PeerRoute, method string, target uuid.UUID) (*runnerwire.Peer, error) {
	tok := PeerToken{From: pt.self, To: route.ReplicaID, Runner: runnerID, Session: route.SessionID, Method: method,
		Exp: pt.now().Add(peerTokenLife).Unix(), Target: target}
	h := http.Header{}
	tok.SetHeaders(h, pt.cfg.Key)
	dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	conn, err := pt.dial(dctx, route, h)
	cancel()
	if err != nil {
		return nil, errOffline
	}
	p := runnerwire.NewPeer(conn, runnerwire.PeerConfig{Org: true})
	go func() { _ = p.Run(context.WithoutCancel(ctx)) }()
	return p, nil
}

// peerRefusedError is a door's refusal whose answer named its class (Wardyn-Peer-Refused).
type peerRefusedError struct{ class string }

func (e *peerRefusedError) Error() string { return "runner peer door refused the request: " + e.class }

// openOutput dials the launcher's door (route) for one output open of run, forwarded from this replica's session
// route.SessionID of runnerID, and runs the holder's end of a runnerwire peer over it. That end is not the org
// end, so its OPEN carries the runner's parity, which the launcher's door expects. A refusal whose class the door
// named is a *peerRefusedError; any other failure is errOffline. The peer ends when the caller closes it or the
// door does.
func (pt *PeerTransport) openOutput(ctx context.Context, runnerID uuid.UUID, route PeerRoute, run uuid.UUID) (*runnerwire.Peer, error) {
	tok := PeerToken{From: pt.self, To: route.ReplicaID, Runner: runnerID, Session: route.SessionID, Method: PeerMethodOutput,
		Exp: pt.now().Add(peerTokenLife).Unix(), Target: run}
	h := http.Header{}
	tok.SetHeaders(h, pt.cfg.Key)
	conn, err := pt.dial(ctx, route, h)
	if err != nil {
		if re := (*peerRefusedError)(nil); errors.As(err, &re) {
			return nil, re
		}
		return nil, errOffline
	}
	p := runnerwire.NewPeer(conn, runnerwire.PeerConfig{Org: false})
	go func() { _ = p.Run(context.WithoutCancel(ctx)) }()
	return p, nil
}

// peerCall is every call's argument across the peer hop: the caller's arguments, and the start's absolute
// cutoff (unix nanoseconds, 0 for none), which the holder enforces at its own writer to the runner.
type peerCall struct {
	Args    json.RawMessage `json:"args,omitempty"`
	AdmitBy int64           `json:"admit_by,omitempty"`
}

// peerReply is every call's answer across the peer hop: the runner's result, or Cutoff when the holder's writer
// refused the call because its cutoff had passed (the call never reached the runner).
type peerReply struct {
	Result json.RawMessage `json:"result,omitempty"`
	Cutoff bool            `json:"cutoff,omitempty"`
}

// errPeerCutoff is the caller's answer for a call the holder refused at its cutoff: the same refusal a local start
// gets at the link's writer, so errors.Is(err, runner.ErrStartCutoff) holds.
var errPeerCutoff = fmt.Errorf("runnerwire: the call reached the link's writer after its cutoff: %w", runner.ErrStartCutoff)

// peerSend sends one call over p in the peer envelope, with the start cutoff ctx carries, and unwraps the answer.
func peerSend(ctx context.Context, p *runnerwire.Peer, method string, args, result any, opts ...runnerwire.CallOption) error {
	var in peerCall
	if args != nil {
		raw, err := json.Marshal(args)
		if err != nil {
			return fmt.Errorf("runnerwire: marshal %s args: %w", method, err)
		}
		in.Args = raw
	}
	if by, ok := runner.StartCutoff(ctx); ok {
		in.AdmitBy = by.UnixNano()
	}
	var out peerReply
	if err := p.Call(ctx, method, in, &out, opts...); err != nil {
		return peerErr(p, err)
	}
	if out.Cutoff {
		return errPeerCutoff
	}
	if result == nil || len(out.Result) == 0 {
		return nil
	}
	return json.Unmarshal(out.Result, result)
}

// call is one unpinned call through the holder: the holder row is read at this call, and the WebSocket lives for
// this call only.
func (pt *PeerTransport) call(ctx context.Context, runnerID uuid.UUID, method string, args, result any, opts ...runnerwire.CallOption) error {
	return pt.callSession(ctx, runnerID, uuid.Nil, method, args, result, opts...)
}

// callSession is call refused errOffline unless the holder row read at this call names session (uuid.Nil names any).
// The door then serves only that session, so the answer is never its replacement's.
func (pt *PeerTransport) callSession(ctx context.Context, runnerID, session uuid.UUID, method string, args, result any, opts ...runnerwire.CallOption) error {
	route, ok := pt.route(ctx, runnerID)
	if !ok || (session != uuid.Nil && route.SessionID != session) {
		return errOffline
	}
	p, err := pt.open(ctx, runnerID, route, method, uuid.Nil)
	if err != nil {
		return err
	}
	defer p.Close()
	return peerSend(ctx, p, method, args, result, opts...)
}

// CallHolder is one call of a door method the holder answers from its own memory (PeerMethodCaps,
// PeerMethodLease), through the holder row read at this call.
func (pt *PeerTransport) CallHolder(ctx context.Context, runnerID uuid.UUID, method string, args, result any) error {
	return pt.call(ctx, runnerID, method, args, result)
}

// ServeHolderMethod is the holder's end of one door method it answers itself, on runnerID's session sessionID:
// errOffline unless this replica holds that session now. Each call must be the token's method, else refused is
// told "wrong_method" and the WebSocket is closed; answer gets the caller's arguments. It never sends a frame to
// the runner, and it closes the WebSocket once the session is replaced.
func (h *Hub) ServeHolderMethod(ctx context.Context, conn runnerwire.Conn, runnerID, sessionID uuid.UUID, method string, answer func(ctx context.Context, args json.RawMessage) (any, error), refused func(class string)) error {
	pin, ok := h.pinHeld(runnerID, sessionID)
	if !ok {
		return errOffline
	}
	var ws *runnerwire.Peer
	serve := func(ctx context.Context, _ uint32, m string, raw json.RawMessage) (any, error) {
		if m != method {
			if refused != nil {
				refused("wrong_method")
			}
			ws.Close()
			return nil, errOffline
		}
		// HeldHere, not Online: the holder answers only from its own live session, never through the view.
		if pin.l.current() != pin.p || !pin.l.HeldHere() {
			ws.Close()
			return nil, errOffline
		}
		var env peerCall
		if len(raw) > 0 {
			if err := json.Unmarshal(raw, &env); err != nil {
				return nil, err
			}
		}
		res, err := answer(context.WithValue(ctx, pinnedSendKey{}, pin), env.Args) // a Send under it goes to pin only
		if err != nil {
			return nil, err
		}
		out, err := json.Marshal(res)
		if err != nil {
			return nil, err
		}
		return peerReply{Result: out}, nil
	}
	ws = runnerwire.NewPeer(conn, runnerwire.PeerConfig{Org: false, OnCall: serve})
	go func() {
		select {
		case <-pin.p.Done():
		case <-ws.Done():
		}
		ws.Close()
	}()
	return ws.Run(ctx)
}

// peerErr answers a call whose peer link went down (the door closed it: the session moved, or the request was
// refused) as the runner being offline here, never as another session's answer. The holder's own offline answer,
// received over a link still up, is the same errOffline, its message kept, so a caller tells the two apart by
// neither.
func peerErr(p *runnerwire.Peer, err error) error {
	if err != nil && (!p.Online() || errors.Is(err, runnerwire.ErrLinkDown)) {
		return errOffline
	}
	if we := (*runnerwire.Error)(nil); errors.As(err, &we) && we.Code == runnerwire.CodeRunnerOffline {
		return fmt.Errorf("%w: the holder answered %s", errOffline, we.Message)
	}
	return err
}

// Session is one runner session's calls and stream claims, as a pin holds them.
type Session = session

// Pin pins the session a stream would be opened on now (pinSession): this replica's, or the holder's through the
// peer door.
func (l *Link) Pin(ctx context.Context) (Session, error) { return l.pinSession(ctx) }

// TouchHolders runs one touch of the holder rows now, as the touch loop does every second peerRefreshEvery.
func (h *Hub) TouchHolders(ctx context.Context) {
	if h.cfg.Peer != nil {
		h.touchHolders(ctx)
	}
}

// peerPinned is a pin on another replica's session for the runner: every call and stream claim goes to the
// replica and session captured when the pin was made. It never re-reads the holder row, never falls back to a
// local session that appears later, and never follows a new holder. Its WebSocket is opened at the first operation
// and released once nothing uses it: no call in flight, no stream a reply named still to be taken, no taken
// stream still open, and no exec whose Close has not returned. An exec's Wait, Resize and Close name its stream by
// this WebSocket's id, which only this WebSocket's holder end can translate, so the WebSocket outlives the exec's
// byte streams until its Close. A later operation opens another WebSocket to the same replica and session, which
// the holder refuses once that session is replaced.
type peerPinned struct {
	pt     *PeerTransport
	runner uuid.UUID
	route  PeerRoute

	mu    sync.Mutex
	p     *runnerwire.Peer
	calls int             // calls in flight on p
	owed  map[uint32]bool // stream ids a reply named, not yet taken
	live  int             // taken streams not yet ended
	execs map[uint32]bool // exec streams an exec_stream reply named whose exec_close has not returned
}

// acquire is p for one call, opened for method when the pin has none.
func (s *peerPinned) acquire(ctx context.Context, method string) (*runnerwire.Peer, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.p != nil && !s.p.Online() {
		s.p, s.owed, s.live, s.execs = nil, nil, 0, nil
	}
	if s.p == nil {
		p, err := s.pt.open(ctx, s.runner, s.route, method, uuid.Nil)
		if err != nil {
			return nil, err
		}
		s.p = p
	}
	s.calls++
	return s.p, nil
}

// releaseLocked closes the WebSocket once nothing uses it. Callers hold s.mu.
func (s *peerPinned) releaseLocked() {
	if s.p != nil && s.calls == 0 && s.live == 0 && len(s.owed) == 0 && len(s.execs) == 0 {
		s.p.Close()
		s.p = nil
	}
}

func (s *peerPinned) Call(ctx context.Context, method string, args, result any, opts ...runnerwire.CallOption) error {
	p, err := s.acquire(ctx, method)
	if err != nil {
		return err
	}
	var raw json.RawMessage
	err = peerSend(ctx, p, method, args, &raw, opts...)
	s.mu.Lock()
	s.calls--
	if err == nil && s.p == p {
		for _, id := range peerStreamIDs(raw) {
			if s.owed == nil {
				s.owed = map[uint32]bool{}
			}
			s.owed[id] = true
		}
		if method == runnerwire.MethodExecStream {
			var res runnerwire.ExecStreamResult
			if json.Unmarshal(raw, &res) == nil && res.Exec != 0 {
				if s.execs == nil {
					s.execs = map[uint32]bool{}
				}
				s.execs[res.Exec] = true
			}
		}
	}
	if a, ok := args.(runnerwire.ExecWaitArgs); ok && method == runnerwire.MethodExecClose && s.p == p {
		delete(s.execs, a.Stream) // the exec's control ends with its Close, whatever the answer
	}
	s.releaseLocked()
	s.mu.Unlock()
	if err != nil || result == nil || len(raw) == 0 {
		return err
	}
	return json.Unmarshal(raw, result)
}

// TakeStream claims a stream a call on this pin opened. Before any call there is no WebSocket and no stream.
func (s *peerPinned) TakeStream(id uint32) (*runnerwire.Stream, error) {
	s.mu.Lock()
	p := s.p
	delete(s.owed, id)
	if p == nil {
		s.mu.Unlock()
		return nil, runnerwire.ErrNoStream
	}
	st, err := p.TakeStream(id)
	if err != nil {
		s.releaseLocked()
		s.mu.Unlock()
		if !p.Online() {
			return nil, errOffline
		}
		return nil, err
	}
	s.live++
	s.mu.Unlock()
	go func() {
		<-st.Done()
		s.mu.Lock()
		if s.p == p {
			s.live--
			s.releaseLocked()
		}
		s.mu.Unlock()
	}()
	return st, nil
}

// peerStreamIDs are the stream ids a reply names.
func peerStreamIDs(raw json.RawMessage) []uint32 {
	var m map[string]json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &m) != nil {
		return nil
	}
	var ids []uint32
	for _, k := range peerStreamKeys {
		var n uint32
		if v, ok := m[k]; ok && json.Unmarshal(v, &n) == nil && n != 0 {
			ids = append(ids, n)
		}
	}
	return ids
}

// ServePeer serves one peer WebSocket on this hub: the holder's end of a pin the token names. It is refused
// errOffline unless this replica holds runnerID's session sessionID now. Every call is replayed on that pinned
// session and nowhere else; a request is never sent on to another replica. The first call must be the token's
// method, else refused is told "wrong_method" and the WebSocket is closed. It returns when the WebSocket ends,
// and closes it once the pinned session is replaced.
func (h *Hub) ServePeer(ctx context.Context, conn runnerwire.Conn, runnerID, sessionID uuid.UUID, method string, refused func(class string)) error {
	pin, ok := h.pinHeld(runnerID, sessionID)
	if !ok {
		return errOffline
	}
	return servePin(ctx, conn, pin, method, refused)
}

// servePin runs the holder's end of one peer WebSocket on pin.
func servePin(ctx context.Context, conn runnerwire.Conn, pin pinnedPeer, method string, refused func(class string)) error {
	r := &peerRelay{pin: pin, method: method, refused: refused, toRunner: map[uint32]uint32{}}
	ws := runnerwire.NewPeer(conn, runnerwire.PeerConfig{Org: false, OnCall: r.serveCall})
	r.ws = ws
	go func() {
		select {
		case <-pin.p.Done():
		case <-ws.Done():
		}
		ws.Close()
	}()
	err := ws.Run(ctx)
	r.closeExecs(ctx)
	return err
}

// HoldsSession reports whether this replica holds runnerID's session sessionID ready now.
func (h *Hub) HoldsSession(runnerID, sessionID uuid.UUID) bool {
	_, ok := h.pinHeld(runnerID, sessionID)
	return ok
}

// pinHeld is the local pin on runnerID's session sessionID, when this replica holds it ready now. The session's
// id, its READY and its exact peer are read together under the session's slot lock, which every admission and
// replacement holds while it changes them; a session in transition is refused. The pin is checked again against the
// Link's current peer before every forward (pinnedPeer.Call). It never takes the Link's peer path: one hop only.
func (h *Hub) pinHeld(runnerID, sessionID uuid.UUID) (pinnedPeer, bool) {
	h.mu.Lock()
	s := h.sessions[runnerID]
	h.mu.Unlock()
	if s == nil {
		return pinnedPeer{}, false
	}
	snap, ok := s.snapshot()
	if !ok || snap.id != sessionID {
		return pinnedPeer{}, false
	}
	return pinnedPeer{l: snap.link, p: snap.peer}, true
}

// sessionSnap is one coherent read of a hub session: its id, Link and the peer that session is on.
type sessionSnap struct {
	id   uuid.UUID
	link *Link
	peer *runnerwire.Peer
}

// snapshot reads the session's id, Link and peer under its slot lock, only while that session reached READY
// itself and the Link's current peer is that same peer and up. A slot held by an admission is not waited for.
func (s *hubSession) snapshot() (sessionSnap, bool) {
	if !s.mu.TryLock() {
		return sessionSnap{}, false
	}
	defer s.mu.Unlock()
	// HeldHere, not Online: a snapshot is of a session this replica holds, so another replica's row never makes one.
	if s.link == nil || s.peer == nil || !s.readyFor(s.id) || s.link.current() != s.peer || !s.link.HeldHere() {
		return sessionSnap{}, false
	}
	id, err := uuid.Parse(s.id)
	if err != nil {
		return sessionSnap{}, false
	}
	return sessionSnap{id: id, link: s.link, peer: s.peer}, true
}

// peerRelay replays a peer WebSocket's calls on one pinned runner session. A byte stream the runner opens for a
// call is opened again on the WebSocket for the same call and copied both ways; stream ids in a call's arguments
// and reply are translated between the two sides.
type peerRelay struct {
	pin     pinnedPeer
	ws      *runnerwire.Peer
	method  string
	refused func(class string)

	mu       sync.Mutex
	first    bool
	toRunner map[uint32]uint32 // WebSocket stream id -> runner stream id
	execs    map[uint32]bool   // runner exec stream ids an exec_stream on this socket opened, not yet closed
}

// peerExecCloseTimeout bounds each exec_close the holder sends for a socket that ended with execs still open.
const peerExecCloseTimeout = 5 * time.Second

// closeExecs sends exec_close on the pinned session for every exec this socket opened and did not close, so a
// caller whose WebSocket dropped never leaves the runner holding its exec slots until it reconnects. A session
// already replaced answers errOffline, and the runner frees them on its own then.
func (r *peerRelay) closeExecs(ctx context.Context) {
	r.mu.Lock()
	open := make([]uint32, 0, len(r.execs))
	for x := range r.execs {
		open = append(open, x)
	}
	r.execs = nil
	r.mu.Unlock()
	for _, x := range open {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), peerExecCloseTimeout)
		_ = r.pin.Call(cctx, runnerwire.MethodExecClose, runnerwire.ExecWaitArgs{Stream: x}, nil)
		cancel()
	}
}

// noteExec records an exec the runner opened for this socket, and forgets one whose exec_close returned.
func (r *peerRelay) noteExec(method string, args, raw json.RawMessage) {
	var x uint32
	switch method {
	case runnerwire.MethodExecStream:
		var res runnerwire.ExecStreamResult
		if json.Unmarshal(raw, &res) != nil || res.Exec == 0 {
			return
		}
		x = res.Exec
	case runnerwire.MethodExecClose:
		var a runnerwire.ExecWaitArgs
		if json.Unmarshal(args, &a) != nil {
			return
		}
		r.mu.Lock()
		delete(r.execs, a.Stream)
		r.mu.Unlock()
		return
	default:
		return
	}
	r.mu.Lock()
	if r.execs == nil {
		r.execs = map[uint32]bool{}
	}
	r.execs[x] = true
	r.mu.Unlock()
}

// errPeerUnmappedStream refuses a peer call whose arguments name a stream the WebSocket did not open.
var errPeerUnmappedStream = errors.New("remote: the peer call names a stream this connection did not open")

// peerReplayHook, when set by a test, runs at the holder after a call is admitted and before it is sent on.
var peerReplayHook func()

// peerStreamKeys are the top-level argument and reply fields that name a byte stream.
var peerStreamKeys = []string{"stream", "exec", "stderr"}

func (r *peerRelay) serveCall(ctx context.Context, id uint32, method string, args json.RawMessage) (any, error) {
	r.mu.Lock()
	if !r.first {
		r.first = true
		if method != r.method {
			r.mu.Unlock()
			if r.refused != nil {
				r.refused("wrong_method")
			}
			r.ws.Close()
			return nil, errOffline
		}
	}
	r.mu.Unlock()
	if r.pin.l.current() != r.pin.p {
		r.ws.Close()
		return nil, errOffline
	}
	var env peerCall
	if len(args) > 0 {
		if err := json.Unmarshal(args, &env); err != nil {
			return nil, err
		}
	}
	unmapped := false
	args = r.rewrite(env.Args, func(ws uint32) (uint32, bool) {
		r.mu.Lock()
		defer r.mu.Unlock()
		x, ok := r.toRunner[ws]
		unmapped = unmapped || !ok
		return x, ok
	})
	if unmapped {
		// A stream id this WebSocket never opened would be read in the runner's own numbering, where it can
		// name another caller's stream or exec.
		return nil, errPeerUnmappedStream
	}
	var in any // no arguments stay none
	if len(args) > 0 {
		in = args
	}
	opts := []runnerwire.CallOption{runnerwire.WithEvents(func(ev runnerwire.Event) {
		ev.Call = id
		_ = r.ws.Event(ctx, ev)
	})}
	if env.AdmitBy != 0 {
		// The start's cutoff, enforced here at this replica's writer to the runner as at the caller's.
		opts = append(opts, runnerwire.AdmitBy(time.Unix(0, env.AdmitBy)))
	}
	if peerReplayHook != nil {
		peerReplayHook()
	}
	var raw json.RawMessage
	err := r.pin.Call(ctx, method, in, &raw, opts...)
	if errors.Is(err, runner.ErrStartCutoff) {
		return peerReply{Cutoff: true}, nil
	}
	if err != nil {
		return nil, err
	}
	r.noteExec(method, args, raw)
	if len(raw) == 0 {
		return peerReply{}, nil
	}
	var relayed [][2]*runnerwire.Stream // each relayed stream: its twin on the WebSocket, then the runner's
	failed := false
	out := r.rewrite(raw, func(x uint32) (uint32, bool) {
		tw, st, ok := r.relayStream(ctx, id, x)
		if !ok {
			failed = true
			return 0, false
		}
		relayed = append(relayed, [2]*runnerwire.Stream{tw, st})
		return tw.ID(), true
	})
	if failed {
		r.unwindOpen(method, raw, relayed)
		return nil, errPeerPartialOpen
	}
	return peerReply{Result: out}, nil
}

// errPeerPartialOpen fails a call one of whose reply's streams could not be relayed: the caller gets all of a
// call's streams or none.
var errPeerPartialOpen = errors.New("remote: a stream the runner opened for the call could not be relayed")

// unwindOpen undoes a call whose streams were relayed in part: each relayed stream is reset on both sides and
// forgotten, and an exec the call started is closed at the runner, which would otherwise keep its command and
// result for a Close no caller can send.
func (r *peerRelay) unwindOpen(method string, raw json.RawMessage, relayed [][2]*runnerwire.Stream) {
	r.mu.Lock()
	for _, pair := range relayed {
		delete(r.toRunner, pair[0].ID())
	}
	r.mu.Unlock()
	for _, pair := range relayed {
		pair[0].Abort(runnerwire.ResetCancelled)
		pair[1].Abort(runnerwire.ResetCancelled)
	}
	var res runnerwire.ExecStreamResult
	if method != runnerwire.MethodExecStream || json.Unmarshal(raw, &res) != nil || res.Exec == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	_ = r.pin.Call(ctx, runnerwire.MethodExecClose, runnerwire.ExecWaitArgs{Stream: res.Exec}, nil)
}

// rewrite replaces each stream id field of a JSON object with what swap gives; any other value is kept.
func (r *peerRelay) rewrite(raw json.RawMessage, swap func(uint32) (uint32, bool)) json.RawMessage {
	var m map[string]json.RawMessage
	if len(raw) == 0 || json.Unmarshal(raw, &m) != nil {
		return raw
	}
	changed := false
	for _, k := range peerStreamKeys {
		v, ok := m[k]
		if !ok {
			continue
		}
		var n uint32
		if json.Unmarshal(v, &n) != nil || n == 0 {
			continue
		}
		if to, ok := swap(n); ok {
			m[k], _ = json.Marshal(to)
			changed = true
		}
	}
	if !changed {
		return raw
	}
	out, err := json.Marshal(m)
	if err != nil {
		return raw
	}
	return out
}

// relayStream takes the runner's stream x for call id on the pinned session, opens its twin on the WebSocket for
// the same call, and copies bytes both ways until either side ends.
func (r *peerRelay) relayStream(ctx context.Context, id, x uint32) (*runnerwire.Stream, *runnerwire.Stream, bool) {
	st, err := r.pin.TakeStream(x)
	if err != nil {
		return nil, nil, false
	}
	tw, err := r.ws.Open(ctx, runnerwire.Open{Kind: st.Kind(), Call: id})
	if err != nil {
		st.Abort(runnerwire.ResetCancelled)
		return nil, nil, false
	}
	r.mu.Lock()
	r.toRunner[tw.ID()] = x
	r.mu.Unlock()
	go peerCopy(tw, st)
	go peerCopy(st, tw)
	return tw, st, true
}

// peerCopy copies src to dst: an end of src closes dst for writes, and an error resets dst with src's own reset, or
// cancelled when src has none (passedReset).
func peerCopy(dst, src *runnerwire.Stream) {
	if _, err := io.Copy(dst, src); err != nil {
		dst.Abort(passedReset(src))
		return
	}
	_ = dst.CloseWrite()
}

// passedReset is the code a failed copy resets the other stream with: s's own reset code when s was reset, so a
// refusal or a replaced connection reaches the other side as it was, and ResetCancelled otherwise.
func passedReset(s *runnerwire.Stream) uint32 {
	if re := (*runnerwire.ResetError)(nil); errors.As(s.Err(), &re) {
		return re.Code
	}
	return runnerwire.ResetCancelled
}

// heldSessions is every session this hub holds with its link up, by session id, each read as one snapshot under
// its slot lock; a session in transition is left to the next touch.
func (h *Hub) heldSessions() map[uuid.UUID]uuid.UUID {
	h.mu.Lock()
	type held struct {
		id uuid.UUID
		s  *hubSession
	}
	all := make([]held, 0, len(h.sessions))
	for id, s := range h.sessions {
		all = append(all, held{id, s})
	}
	h.mu.Unlock()
	out := map[uuid.UUID]uuid.UUID{}
	for _, e := range all {
		if snap, ok := e.s.snapshot(); ok {
			out[snap.id] = e.id
		}
	}
	return out
}
