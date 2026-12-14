// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bufio"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/contentscan"
	"github.com/cjohnstoniv/wardyn/internal/egress"
)

// maxLeafCerts bounds the per-host leaf-cert cache (one entry per LLM host;
// realistically <5). Past the cap, leaves are minted but not cached.
const maxLeafCerts = 256

// leafCertTTL is the validity window of a minted per-host leaf, measured from
// NotBefore = now-1h (so 25h of wall clock). Short-lived by design.
const leafCertTTL = 24 * time.Hour

// leafRenewBefore is how long before NotAfter a cached leaf stops being reused
// and is re-minted. Runs can outlive leafCertTTL's 24h (the per-run CA lasts a
// year), so the margin keeps a leaf picked up near NotAfter from failing the
// sandbox's TLS handshake mid-flight.
const leafRenewBefore = time.Hour

// leafUsableAt reports whether a cached leaf parsed and won't expire within
// leafRenewBefore; unparsed (cert.Leaf == nil) counts as unusable so the cache
// never serves a cert it can't validate.
func leafUsableAt(c *tls.Certificate, now time.Time) bool {
	return c != nil && c.Leaf != nil && now.Before(c.Leaf.NotAfter.Add(-leafRenewBefore))
}

// certAuthority mints per-host leaf certs signed by a Wardyn CA so the proxy can
// terminate TLS for a known LLM host and inspect plaintext inside an otherwise
// opaque CONNECT tunnel. The CA private key lives ONLY in proxy memory; only its
// public cert is trusted in the sandbox. A nil *certAuthority disables MITM.
type certAuthority struct {
	caCert *x509.Certificate
	caKey  crypto.Signer

	mu     sync.Mutex
	leaves map[string]*tls.Certificate

	// now is the clock leafFor mints and expires against. Injectable so a test
	// can fast-forward past leafCertTTL without sleeping; nil means time.Now.
	now func() time.Time
}

// clock returns the authority's time source (time.Now unless a test injected one).
func (a *certAuthority) clock() time.Time {
	if a.now != nil {
		return a.now()
	}
	return time.Now()
}

// newCertAuthority parses a CA cert+key (PEM) into a leaf minter.
func newCertAuthority(certPEM, keyPEM []byte) (*certAuthority, error) {
	kp, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, fmt.Errorf("mitm: parse CA keypair: %w", err)
	}
	caCert, err := x509.ParseCertificate(kp.Certificate[0])
	if err != nil {
		return nil, fmt.Errorf("mitm: parse CA cert: %w", err)
	}
	if !caCert.IsCA {
		return nil, fmt.Errorf("mitm: configured certificate is not a CA")
	}
	signer, ok := kp.PrivateKey.(crypto.Signer)
	if !ok {
		return nil, fmt.Errorf("mitm: CA private key is not a crypto.Signer")
	}
	return &certAuthority{
		caCert: caCert,
		caKey:  signer,
		leaves: make(map[string]*tls.Certificate),
	}, nil
}

// leafFor returns (minting + caching on first use) a leaf certificate for host
// signed by the CA, so a sandbox trusting the CA accepts the proxy's TLS
// termination.
//
// host may be a LITERAL IP, which needs an IP SAN: crypto/x509's VerifyHostname
// matches an IP target only against IPAddresses, so a leaf carrying an IP as a
// DNSName is rejected. Not a corner case — an EgressRedirect mirror is a
// literal IP by construction and isMITMHost admits it for token injection, so a
// DNS-only leaf silently killed that lane while test-redirect (which never
// MITMs) still reported the redirect reached.
func (a *certAuthority) leafFor(host string) (*tls.Certificate, error) {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	now := a.clock()
	a.mu.Lock()
	if c, ok := a.leaves[host]; ok && leafUsableAt(c, now) {
		a.mu.Unlock()
		return c, nil
	}
	a.mu.Unlock()

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, err
	}
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject:      pkix.Name{CommonName: host},
		NotBefore:    now.Add(-1 * time.Hour),
		NotAfter:     now.Add(leafCertTTL),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	// Exactly one SAN kind, by what the CONNECT host actually is: IP SAN for a
	// literal (the only kind an IP-verifying client consults), DNS SAN
	// otherwise — an IP spelled as a DNSName is the bug this prevents.
	if ip := net.ParseIP(host); ip != nil {
		tmpl.IPAddresses = []net.IP{ip}
	} else {
		tmpl.DNSNames = []string{host}
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, a.caCert, &key.PublicKey, a.caKey)
	if err != nil {
		return nil, err
	}
	cert := &tls.Certificate{
		Certificate: [][]byte{der, a.caCert.Raw}, // leaf then CA
		PrivateKey:  key,
	}
	if leaf, perr := x509.ParseCertificate(der); perr == nil {
		cert.Leaf = leaf
	}
	a.mu.Lock()
	if len(a.leaves) < maxLeafCerts {
		a.leaves[host] = cert
	}
	a.mu.Unlock()
	return cert, nil
}

// isMITMHost reports whether host is an upstream the proxy will TLS-MITM.
//
// TRUST BOUNDARY (read before widening): TLS-MITM lets the proxy read plaintext and swap the
// credential header. Permitted for exactly seven reasons:
//  1. built-in LLM hosts (Anthropic/OpenAI) — subscription-OAuth / content-inspection. Bedrock is
//     excluded: its client-side SigV4 auth would be invalidated by terminate-and-reforward.
//  2. operator-configured corp artifact hosts (p.mitmHosts, compiled at dispatch from site-config
//     overrides) — so the operator's own registry token can be injected without the sandbox holding it.
//  3. the run's own AWS IAM Identity Center portal host, authored at DISPATCH from the run's own
//     captured SSO credential (never sandbox/request/policy), when WARDYN_AWS_SSO_PROXY_INJECT is on.
//     Rides p.mitmHosts with #2, bounded the same way, so the SSO token is set as
//     x-amz-sso_bearer_token instead of written into the sandbox. Bedrock's data plane stays excluded
//     per #1.
//  4. a header host of a component attached to the run, authored at DISPATCH from the component gate's
//     decision (never sandbox/agent, and never a request body taken verbatim): the run's OWNER attached
//     the component under a permission an admin can withdraw, and chose the host. Rides p.mitmHosts
//     as "host:443" — the host's standard TLS port and no other — paired with the injection rule for
//     the secret the component delivers there: the owner's own, or one the organisation provides.
//  5. a host of the run's AWS SigV4 re-signing grant (aws_sigv4.go), authored at DISPATCH from the
//     run's own captured AWS sign-in when WARDYN_AWS_SIGV4_AT_PROXY is on: an exact AWS service host
//     on port 443, whose requests the proxy signs again with role credentials the sandbox never
//     holds. Bedrock's data plane is terminated only here, where the proxy is the signer, so #1's
//     reason does not apply.
//  6. a governed model list is set: each model gateway host the run's providers reach is authored at
//     DISPATCH as "host:port", so the allowed_models gate reads its requests (allowed_models.go).
//  7. a custom_endpoint model provider lists path_prefixes: its gateway is authored at DISPATCH as
//     base_url's "host:port", admin-set, paired with the person's credential rule narrowed to
//     base_url's path and the prefixes on that port (originAllows), so a direct call can carry it.
//
// #2/#3's surface is bounded on every axis: admin-authored only (never sandbox/agent/request); exact
// hostname, never wildcard/suffix; exact port when the entry names one (mitmPorts), so a non-443
// mirror can't be dialed at the wrong port via hostname match alone; paired with an injection rule for
// the operator's own token; CA key stays in proxy memory. Cost: for those hosts the proxy sees
// plaintext, same as for LLM hosts — the operator trusts their own proxy with their own registry.
// #4 is bounded the same way except for who chose the host: an admin for an organisation's component,
// the run's owner for one they defined. A model's host is never one (the gate refuses it), so #4
// cannot reach #1's traffic.
func (p *Proxy) isMITMHost(host string) bool {
	h := hostKey(host)
	if h == anthropicHost || h == openaiHost {
		return true
	}
	return p.mitmHosts[h]
}

// mitmLLMHost reports whether a CONNECT to a built-in LLM host should be TLS-terminated: needs both
// a CA and this run's MITM-LLM intent (p.mitmLLM) — a CA minted only for artifact-token injection
// must not terminate a direct Anthropic/OpenAI CONNECT. Applies the same mitmPortAllowed clamp as
// isCorpMITMHost so a port-mismatched entry can't be re-admitted here.
func (p *Proxy) mitmLLMHost(host string, port int) bool {
	return p.ca != nil && p.mitmLLM && p.isMITMHost(host) && p.mitmPortAllowed(host, port)
}

// mitmPortAllowed reports whether an authored mitmHosts entry for host covers port.
//
// TRUST BOUNDARY: eligibility must never be decidable without the port — both isCorpMITMHost and
// mitmLLMHost route through here, so a mismatch can't fall through to a branch that TLS-terminates
// and credential-injects on a port the operator never configured. Keys on the normalized host (as
// compileMITMHosts does) so case/trailing-dot can't miss the entry and read as any-port. 0 means the
// entry named no port and stays any-port (legacy).
func (p *Proxy) mitmPortAllowed(host string, port int) bool {
	cport := p.mitmPorts[hostKey(host)]
	return cport == 0 || cport == port
}

// isCorpMITMHost reports whether host is an operator-configured corp artifact host, MITM-eligible
// but not a built-in LLM host.
//
// Reserved LLM hostnames are excluded explicitly (defense in depth): handleConnect dispatches this
// branch before the isLLMHost/mitmLLMHost gate, so if mitmHosts were ever misconfigured with
// api.anthropic.com/api.openai.com, this check alone stops a corp artifact token from silently
// landing on real Anthropic/OpenAI traffic, bypassing the mitmLLM intent gate.
func (p *Proxy) isCorpMITMHost(host string) bool {
	h := hostKey(host)
	if h == anthropicHost || h == openaiHost {
		return false
	}
	return p.mitmHosts[h]
}

// channelForHost maps a model host to its request schema for inspection. A non-LLM host (e.g. a
// corp artifact host MITM'd only for token injection) maps to ChannelGeneric, so the content scanner
// never runs against package-registry traffic. A method, not a free function, so a configured
// gateway host classifies as its vendor's channel, not generic. A gateway both vendors share is
// channelSharedGateway: only a brokered route names the schema, so a direct request's body is
// marked uninspected (refused under fail-closed blocking), never read as one vendor's by chance.
// The run's own endpoint on that host does name one, so its vendor wins over the shared gateway.
func (p *Proxy) channelForHost(host string) contentscan.Channel {
	h := hostKey(p.originHost(host)) // an alias host classifies as its provider's base_url host
	if vendor, ok := p.gatewayVendorOf(h); ok {
		if vendor == "" {
			if vendor, ok = p.channelHosts[h]; !ok {
				return channelSharedGateway
			}
		}
		h = vendor
	} else if vendor, ok := p.channelHosts[h]; ok {
		h = vendor
	}
	switch h {
	case openaiHost:
		return contentscan.ChannelOpenAIChat
	case anthropicHost:
		return contentscan.ChannelAnthropicMessages
	default:
		return contentscan.ChannelGeneric
	}
}

// mitmConnect intercepts a CONNECT tunnel to a known LLM host: terminates TLS with a CA-signed
// leaf, then serves decrypted HTTP/1.1 through the inspect-only handler (serveMITMRequest). The
// caller has already evaluated and allowed the CONNECT; per-request scan decisions are emitted
// inside. port is the REAL CONNECT port, carried through to serveMITMRequest's dial — never assume
// 443, a corp artifact mirror may listen elsewhere.
// tlsRecordHandshake is the TLS ClientHello's first byte (content type 22) — the
// one byte that tells a terminated tunnel's two possible clients apart.
const tlsRecordHandshake = 0x16

// clientSpeaksTLS peeks the first byte the client sends inside the tunnel without consuming it. A
// peek, not a flag: the entry's scheme says what the ORIGIN speaks, but this asks what the CLIENT
// speaks, and they differ (AWS SDK sends plaintext into an http:// tunnel; curl -k etc. still send a
// ClientHello). A read error answers TLS, so the unchanged path handles it as before.
func clientSpeaksTLS(br *bufio.Reader) bool {
	b, err := br.Peek(1)
	return err != nil || b[0] == tlsRecordHandshake
}

// readerConn is a net.Conn whose reads come from r — the hijacked connection's
// own buffered reader, so bytes already buffered (or peeked) are served rather
// than lost.
type readerConn struct {
	net.Conn
	r io.Reader
}

func (c *readerConn) Read(p []byte) (int, error) { return c.r.Read(p) }

// CloseWrite keeps tunnel's half-close reaching the wrapped connection. The
// embedded net.Conn does not carry it, and a hijacked socket does have it.
func (c *readerConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

// spokeConn notes whether the client has sent a byte. Handshake reads on one goroutine, and
// mitmConnect reads it on that goroutine afterwards, so the flag needs no lock.
type spokeConn struct {
	net.Conn
	spoke bool
}

func (c *spokeConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.spoke = true
	}
	return n, err
}

// emitVetFailed writes the deny for an inner request whose upstream could not be vetted, with the
// masked, topology-redacted reason and the hop class.
func (p *Proxy) emitVetFailed(r *http.Request, host string, port int, ruleSource string, err error) {
	if p.sink == nil {
		return
	}
	dl := decisionLog(p.reqOf(r, host, port), egress.Deny, vetDenySource(ruleSource, err))
	dl.Cause = p.dialFailureCause(err)
	dl.Via = p.viaHop(host)
	p.sink.emit(dl)
}

// clientHandshakeCause is the Cause of the row a client whose TLS handshake with the terminating
// proxy failed leaves behind: the stage, then the error masked and topology-redacted.
func (p *Proxy) clientHandshakeCause(err error) string {
	return "client tls handshake (sandbox to wardyn-proxy): " + p.dialFailureCause(err)
}

func (p *Proxy) mitmConnect(w http.ResponseWriter, r *http.Request, host string, port int, seen *egress.DecisionLog, relayed bool) {
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijacking unsupported", http.StatusInternalServerError)
		return
	}
	// A terminated tunnel takes a slot as an opaque one does, before the CONNECT's allow is
	// recorded, so a tunnel refused at the cap leaves only its deny row. A relayed flow takes
	// none: the relay counted it before its ask.
	if !relayed {
		release, ok := p.takeTunnelSlot(w, seen, host)
		if !ok {
			return
		}
		defer release()
	}
	if seen != nil {
		p.sink.emit(*seen)
	}
	clientConn, brw, err := hj.Hijack()
	if err != nil {
		return
	}
	defer p.trackTunnel(clientConn)()
	// Bounded until the handshake is in (a TLS client) or the first byte has arrived (a plaintext
	// one); cleared below, before the inner server, whose own timeouts bound each request and leave
	// a long model stream without a write deadline.
	_ = clientConn.SetDeadline(time.Now().Add(mitmHandshakeTimeout))
	if _, err := clientConn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n")); err != nil {
		_ = clientConn.Close()
		return
	}
	// The client leg usually speaks TLS like the upstream leg, but aws-sdk-js sends PLAINTEXT into
	// an `http://` tunnel (first byte 0x47, not 0x16) — handshaking there dropped the connection and
	// the SDK retried dozens of times with nothing forwarded (measured:
	// TestMITMConnect_PlaintextClientInsideTheTunnelIsServed). Still terminated (so the proxy can
	// substitute the real token); no confidentiality lost since http:// only appears under
	// WARDYN_AWS_SSO_ENDPOINT_OVERRIDE + WARDYN_ALLOW_TEST_ENDPOINTS.
	//
	// Every read goes through the hijack's own buffered reader, so nothing already sent is lost —
	// the peek below can put its byte back.
	spoke := &spokeConn{Conn: &readerConn{Conn: clientConn, r: brw.Reader}}
	buffered := p.countActivity(spoke)
	// Order matters: a TLS entry must never reach the peek — peeking waits for a byte the client
	// hasn't sent, while a TLS client waits for the server to go first.
	served := net.Conn(buffered)
	if !p.mitmPlaintextUpstream(host, port) || clientSpeaksTLS(brw.Reader) {
		tlsConn := tls.Server(buffered, &tls.Config{
			MinVersion: tls.VersionTLS12,
			// No session tickets: this config is new per tunnel, so a ticket could never be redeemed, and
			// minting one costs every handshake.
			SessionTicketsDisabled: true,
			GetCertificate: func(_ *tls.ClientHelloInfo) (*tls.Certificate, error) {
				// Mint for the VALIDATED CONNECT host, not the agent-chosen SNI: bounds the leaf
				// cache and stops an agent forcing a fresh keygen+sign per request via unique SNIs.
				return p.ca.leafFor(host)
			},
		})
		if err := tlsConn.Handshake(); err != nil {
			// The CONNECT's allow stands: the tunnel opened. A client that never sent a byte (a
			// browser-style preconnect, closed unused) is no failure and leaves no row.
			if spoke.spoke && p.sink != nil {
				dl := decisionLog(p.reqOf(r, host, port), egress.Deny, ruleSourceTunnelFailed)
				dl.Cause = p.clientHandshakeCause(err)
				dl.Via = p.viaHop(host)
				nameGivenBackUse(&dl, seen)
				p.sink.emit(dl)
			}
			_ = clientConn.Close()
			return
		}
		served = tlsConn
	}
	_ = clientConn.SetDeadline(time.Time{})
	agentGroup := agentTLSGroup(served)
	// Otherwise the client speaks plaintext and `served` stays raw; the same strip-inject-forward
	// path runs below either way, via a real http.Server for correct framing/keep-alive/timeouts.
	// Serve returns as soon as the one-conn listener's second Accept fails, while the conn is still
	// being served; wait for the conn itself to end so the tunnel stays tracked for a drain to close.
	connDone := make(chan struct{})
	var connOnce sync.Once
	base := vmnetLaneOnly(r.Context())
	if seen != nil && seen.ApprovalID != nil {
		// An approval opened this tunnel: its inner requests are released by it.
		base = withApprovalReleased(base, seen.ApprovalID)
	}
	srv := &http.Server{
		// Every inner request's context derives from this, so a relayed CONNECT's inner requests are Relayed too.
		BaseContext: func(net.Listener) context.Context { return base },
		Handler: http.HandlerFunc(func(rw http.ResponseWriter, rr *http.Request) {
			p.serveMITMRequest(rw, withTLSEvidence(rr, agentGroup), host, port)
		}),
		ConnState: func(_ net.Conn, st http.ConnState) {
			if st == http.StateClosed || st == http.StateHijacked {
				connOnce.Do(func() { close(connDone) })
			}
		},
		ReadHeaderTimeout: 30 * time.Second,
		// ReadTimeout bounds the request until its body is read; each body read that brings bytes
		// re-arms it (serveMITMRequest), so it is an idle bound, not a cap on a long upload. WriteTimeout
		// stays 0 since model responses legitimately stream for a long time.
		ReadTimeout: mitmReadTimeout,
		IdleTimeout: 90 * time.Second,
	}
	_ = srv.Serve(&oneConnListener{conn: served})
	<-connDone
}

// mitmReadTimeout is how long the inner server waits for the next request body bytes. A var only so
// a test can shorten it.
var mitmReadTimeout = 5 * time.Minute

// mitmHandshakeTimeout bounds a terminated tunnel from its hijack until the client's TLS
// handshake is in (or, on a plaintext origin, its first byte has arrived): a client that opens a
// tunnel and stalls holds its slot and goroutine only this long. A var only so a test can
// shorten it.
var mitmHandshakeTimeout = 30 * time.Second

// rearmBodyDeadline gives the request body a fresh mitmReadTimeout from now, or keeps a later deadline already set.
//
// ReadTimeout counts from when headers arrived and isn't reset once read (measured: an unread body
// past the deadline fails with i/o timeout even mid-handler), so a request held on an ADO or
// sign-in hold would have its body cut short by time already spent waiting. Called after each point
// that can hold, before the body is read. A writer without deadline support (a test recorder) has
// none to re-arm.
func rearmBodyDeadline(w http.ResponseWriter, r *http.Request) { rearmBodyDeadlineAfter(w, r, 0) }

// rearmBodyDeadlineAfter is rearmBodyDeadline for a body read only after a wait of up to wait somewhere
// this proxy does not see: a via_org request the organisation's engine holds (host_call_hold.go).
//
// Only while network body bytes remain unread: once a request has no body left, net/http reads the
// connection in the background with no deadline, and a deadline set then ends that read mid-handler,
// cancelling the request and failing every later request on the connection.
//
// Once r's context has ended the deadline is now instead, checked after the set: a re-arm that races the
// cancel (interruptBodyReadOnCancel) cannot push the deadline back out past it.
func rearmBodyDeadlineAfter(w http.ResponseWriter, r *http.Request, wait time.Duration) {
	if !networkBodyUnread(r) {
		return
	}
	deadline := time.Now().Add(wait + mitmReadTimeout)
	if state, ok := r.Context().Value(networkBodyKey{}).(*networkBody); ok {
		deadline = state.later(deadline)
	}
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(deadline)
	if r.Context().Err() != nil {
		_ = rc.SetReadDeadline(time.Now())
	}
}

// networkBody is the state of the body a request arrived with, kept in its context so it outlives a
// gate replacing r.Body with a buffered copy (trackNetworkBody). rearm, when set, runs after each read
// that brings bytes and is not the last, and once before the first read; until is the read deadline last set, in unix nanoseconds.
type networkBody struct {
	done    atomic.Bool
	started atomic.Bool // the first read has armed rearm
	rearm   func()
	until   atomic.Int64
}

// later records d as the body's read deadline unless the one set before is later still, and returns the
// deadline that stands: a re-arm after bytes arrive never takes back time a hold granted.
func (b *networkBody) later(d time.Time) time.Time {
	for {
		cur := b.until.Load()
		if cur >= d.UnixNano() {
			return time.Unix(0, cur)
		}
		if b.until.CompareAndSwap(cur, d.UnixNano()) {
			return d
		}
	}
}

type networkBodyKey struct{}

// networkBodyReader marks its networkBody done at EOF or Close, the points after which net/http has
// nothing left to read for this request.
type networkBodyReader struct {
	io.ReadCloser
	state *networkBody
}

func (b *networkBodyReader) Read(p []byte) (int, error) {
	// A body whose first byte never comes is cut too: the read time starts when the read does, after any
	// hold the request waited in, and never shortens a later deadline a hold granted.
	if b.state.rearm != nil && b.state.started.CompareAndSwap(false, true) {
		b.state.rearm()
	}
	n, err := b.ReadCloser.Read(p)
	if err == io.EOF {
		b.state.done.Store(true)
	} else if n > 0 && err == nil && b.state.rearm != nil {
		// Before EOF, so net/http's background read, which starts at EOF, never inherits this deadline.
		b.state.rearm()
	}
	return n, err
}

func (b *networkBodyReader) Close() error {
	b.state.done.Store(true)
	return b.ReadCloser.Close()
}

// trackNetworkBody records, at a handler's entry, whether r's network body is still unread, for
// rearmBodyDeadlineAfter. Each entry records its own: a request that passes a second entry
// (ServeInjected's serveMITMRequest) is wrapped again, and the outer wrapper still sees every read.
func trackNetworkBody(r *http.Request) *http.Request {
	state := &networkBody{}
	r = r.WithContext(context.WithValue(r.Context(), networkBodyKey{}, state))
	if r.Body == nil || r.Body == http.NoBody {
		state.done.Store(true)
		return r
	}
	r.Body = &networkBodyReader{ReadCloser: r.Body, state: state}
	return r
}

// armBodyRearm gives the rest of r's tracked body a fresh mitmReadTimeout when its read starts and after
// each read that brings bytes, so the read deadline counts from the last bytes that arrived: an upload that
// keeps sending is never cut, and one that stalls, or never starts, is. Both the inner MITM server and the
// agent-facing listener (whose own server sets no read time) enter through it.
func armBodyRearm(w http.ResponseWriter, r *http.Request) {
	state, ok := r.Context().Value(networkBodyKey{}).(*networkBody)
	if !ok {
		return
	}
	state.rearm = func() {
		// The transport's write loop may read on after this handler returned, while net/http serves the
		// next request on the connection: an ended request re-arms nothing, or it would cut that one.
		if r.Context().Err() == nil {
			rearmBodyDeadline(w, r)
		}
	}
}

// networkBodyUnread reports whether r's network body may still have bytes to read. A request no entry
// tracked counts as unread unless it has no body.
func networkBodyUnread(r *http.Request) bool {
	if state, ok := r.Context().Value(networkBodyKey{}).(*networkBody); ok {
		return !state.done.Load()
	}
	return r.Body != nil && r.Body != http.NoBody
}

// serveMITMRequest serves a MITM-terminated request: inspects the plaintext and forwards it, and —
// when an injection rule exists — STRIPS the sandbox's credential headers and injects the
// brokered/live one (same discipline as proxyLLMRequest; sandbox holds only an inert sentinel).
// With no rule, the agent's own credential is preserved (inspect-only). A confident block refuses
// the request; a credential that can't be refreshed fails closed rather than forwarding stale.
// port is the REAL CONNECT port — the dial below must use it, not assume 443, or the operator's
// credential reaches whatever answers at the wrong port.
func (p *Proxy) serveMITMRequest(w http.ResponseWriter, r *http.Request, host string, port int) {
	r = trackNetworkBody(r)
	armBodyRearm(w, r)
	p.stripGatewayHeaders(r.Header)
	removeConnectionNominated(r.Header) // every gate below judges the headers the forward sends
	// A via_org destination: the inner request's own Host goes to the
	// organisation, which refuses one that is not the grant's destination.
	if route, ok := p.viaOrgRouteForHost(host); ok {
		// The organisation never sees a declared trailer (forwardViaOrg sends none), so its engine cannot
		// judge one: a declared override is refused here, as on every other lane.
		if p.policy.namesRuleHost(host) {
			if cause := declaredOverrideTrailerCause(r); cause != "" {
				p.writeHostRuleRefusal(w, r, host, port, cause)
				return
			}
		}
		// The run's allowed_models, and its provider's model list, judge a via_org request to a model host
		// too: the organisation forwards it on, and nothing after this branch would see it. The organisation
		// dials the host on 443 alone (viaOrgAuthorityIs), so it is judged as one to that port, as via_org.go's is.
		releaseModels, modelRefused := p.modelGatesRefused(w, r, host, 443, strings.TrimPrefix(r.URL.Path, "/"))
		defer releaseModels()
		if modelRefused {
			return
		}
		// The organisation's answer is never metered, so a token budget refuses the call (model_budget.go).
		releaseBudget, budgetRefused := p.modelBudgetRefused(w, r, host, 443, laneUnmetered)
		defer releaseBudget()
		if budgetRefused {
			return
		}
		// The organisation's engine judges the host rules. A request they hold waits there, up to the hold
		// window, before its body is read, so the body's own read time starts after that wait.
		if _, held, _ := p.hostRuleVerdict(r, host, requestEscapedPath(r)); held {
			rearmBodyDeadlineAfter(w, r, hostCallWindow*hostCallSecond)
		}
		authority := r.Host
		if authority == "" {
			authority = net.JoinHostPort(host, strconv.Itoa(port))
		}
		p.forwardViaOrg(w, r, route, authority)
		return
	}
	var release func()
	r, release = p.admitSpoolHTTP(w, r, host, port)
	if r == nil {
		return
	}
	defer release()
	r, endCall := p.beginCall(r)
	defer endCall()
	// A route's host and port is sent only what a route covers: refused here, before a gate below can hold it.
	if p.gatewayOffRouteRefusedInTunnel(w, r, host, port) {
		return
	}
	// The run's allowed_models, and its provider's model list, judge a model host's request before any
	// door, gate or scan sees it. A method the policy refuses is left to serveAdmittedMITMRequest, which
	// keeps its policy:method row.
	releaseModels, modelRefused := noopRelease, false
	if p.evaluator.MethodAllowed(r.Method) {
		releaseModels, modelRefused = p.modelGatesRefused(w, r, host, port, strings.TrimPrefix(r.URL.Path, "/"))
	}
	defer releaseModels()
	if modelRefused {
		return
	}
	releaseBudget, budgetRefused := noopRelease, false
	if p.evaluator.MethodAllowed(r.Method) {
		releaseBudget, budgetRefused = p.modelBudgetRefused(w, r, host, port, laneTerminated)
	}
	defer releaseBudget()
	if budgetRefused {
		return
	}
	p.serveAdmittedMITMRequest(w, r, host, port)
}

func (p *Proxy) serveAdmittedMITMRequest(w http.ResponseWriter, r *http.Request, host string, port int) {
	// allowed_methods applies to inner requests too, not just the opening CONNECT: the sandbox
	// chooses each one, so the method restriction must be re-applied per request. The APPROVAL half
	// stays per-CONNECT (docs/POLICIES.md "'One connection' is the honest word") since re-approving
	// per inner request would multiply approvals; the method check costs nothing to re-apply.
	// Host rules judge each request inside the same way (host_rules.go).
	if p.innerMethodRefused(w, r, host, port) {
		return
	}
	r, refused := p.hostRuleRefused(w, r, host, port) // r carries an approved hold to the forward
	if refused {
		return
	}

	// An API door's host is served by its door alone: judged, minted, forwarded.
	if p.serveAPIDoor(w, r, host, port) {
		return
	}

	rest := strings.TrimPrefix(r.URL.Path, "/")
	channel := p.channelForHost(host)
	// Decision-log source: distinguishes LLM inspection/injection from corp
	// artifact-token injection (no scan coverage).
	mitmSource := ruleSourceLLMMITM
	if !p.isLLMHost(host) {
		mitmSource = ruleSourceArtifactMITM
	}
	mitmSource, nsOff := p.gateADO(w, r, host, port, mitmSource)
	if mitmSource == "" {
		return
	}
	// The Azure gate runs before the injector resolves, so a refused request never redeems the token.
	mitmSource, releaseAzure, ok := p.gateAzure(w, r, host, port, mitmSource)
	if !ok {
		return
	}
	defer releaseAzure()
	rearmBodyDeadline(w, r) // the gate may have held the request (awaitADOCapability)

	// Dial target: through the corp proxy (by hostname) when configured — egressDial chains
	// CONNECT+TLS end-to-end — else the vetted IP directly (upstream mode relaxes the vetted-IP pin
	// for this hop; see dialThroughUpstream).
	target, _, terr := p.egressTarget(host, port)
	if terr != nil {
		p.emitVetFailed(r, host, port, mitmSource, terr)
		// An LLM or AWS host gets its SDK's error body: MITM-terminated sibling of
		// llm_routes.go's vet-failed site.
		p.httpErrorShaped(w, p.shapeOfHost(host), host, "llm upstream vet failed", terr, http.StatusBadGateway, vetFault(port, mitmSource, terr))
		return
	}

	// Pick the inspection core by whether the body is PARSEABLE (the channel), never by whether the
	// host is an LLM: a ChannelGeneric host (corp mirror, or Bedrock) is one classifyLLM treats as
	// scanNone, so inspectLLM would silently skip it even when inspect_forward_egress opted generic
	// bodies in. Route it through the same scanBufferedBody core the non-MITM forward path uses.
	//
	// Gated on CHANNEL, not mitm source, so a host-matcher change moving a host between branches
	// can't silently drop scan coverage — an auditor must never read a bare `scan:mitm` allow as
	// "inspected" for a turn that wasn't.
	var bodyReader io.Reader
	var scanSummary *egress.ScanSummary
	var blocked bool
	// The inspected body stays charged to maxRetainedScanBytes until this
	// request's own round trip has consumed it.
	releaseBody := func() {}
	defer func() { releaseBody() }()
	if channel == contentscan.ChannelGeneric && p.scanner != nil &&
		p.scanner.InspectForwardEgress() && p.scanner.Mode() != contentscan.ModeOff && hasScannableBody(r) {
		bodyReader, scanSummary, releaseBody, blocked = p.inspectForwardBody(w, r, host, port)
	} else {
		bodyReader, scanSummary, releaseBody, blocked = p.inspectForwardedLLM(w, r, host, port, rest, channel)
		// Honest coverage: say what happened instead of a bare scan:mitm allow for a channel we
		// can't parse — same uninspected_channel skip the brokered route already emits.
		if scanSummary == nil && channel == contentscan.ChannelGeneric && p.scanner != nil &&
			p.scanner.Mode() != contentscan.ModeOff && hasScannableBody(r) {
			scanSummary = p.skipSummary("skip", "uninspected_channel", channel)
		}
	}
	if blocked {
		return
	}

	// Uses the caller's ctx, not a background one: a mid-run credential re-auth PARKS this request
	// (credhold.go), and a disconnecting SDK must release the per-host single flight rather than
	// pin it for the whole hold budget.
	hdr, ok, ierr := p.inject.resolveCtx(r.Context(), host)
	if ierr != nil {
		if r.Context().Err() != nil {
			// SECURITY: client gone via its own cancellation was never refused — writing a 401/deny
			// here would log an expiry that didn't happen. The hold itself continues (it belongs to
			// the workflow), so the owner's sign-in still lands for whoever is left.
			return
		}
		if p.isAzureLane(host) {
			p.refuseAzureCredential(w, r, host, port, ierr)
			return
		}
		if p.isADOLane(host) {
			// Azure DevOps answers in its own error shape, never the AWS one.
			p.refuseADOCredential(w, r, host, port, ierr)
			return
		}
		if errors.Is(ierr, errReauthNoCredential) {
			// Hold ended with no credential: 401 + UnauthorizedException, not the 502 below — both
			// AWS SDKs treat 502 as retryable transport error (three more full holds for one lapse).
			//
			// SECURITY: the decision row is written only when the hold's own BUDGET expired ("the
			// owner had the whole window and didn't sign in"); a shutdown, killed run, answered
			// request, or per-run cap gets the honest sentence instead.
			//
			// ONE row per hold, not per retry: at ~30s SDK cadence a ten-minute expiry would
			// otherwise deny-log twenty times. errReauthTimedOut goes to the first observer,
			// errReauthTimedOutAgain to the rest; only the first is recorded.
			switch {
			case !errors.Is(ierr, errReauthTimedOut):
				slog.Warn("proxy: a held AWS SSO credential request ended", "host", host, "err", reauthHoldError(ierr))
				writeSSOUnauthorized(w, reauthEndedSentence)
			case errors.Is(ierr, errReauthTimedOutAgain):
				writeSSOUnauthorized(w, reauthTimedOutSentence)
			default:
				p.emitLLMDecision(r, host, port, egress.Deny, ruleSourceCredentialReauthTimeout, nil)
				slog.Warn("proxy: a held AWS SSO credential request expired", "host", host, "err", reauthHoldError(ierr))
				writeSSOUnauthorized(w, reauthTimedOutSentence)
			}
			return
		}
		p.emitLLMDecision(r, host, port, egress.Deny, mitmSource, nil)
		// AWS lane: 401 UnauthorizedException (reasonStatus), generalizing writeSSOUnauthorized's
		// precedent above — a credential resolve failure is non-retryable the same way a spent hold is.
		p.httpErrorShaped(w, p.shapeOfHost(host), host, "llm credential refresh failed", ierr, http.StatusBadGateway,
			brokeredFault{port: port, ruleSource: mitmSource, reason: reasonCredentialUnavailable})
		return
	}
	rearmBodyDeadline(w, r) // the resolve may have held the request (credhold.go)
	var injectHdr *injectedHeader
	if ok {
		injectHdr = &hdr
	}
	// SECURITY (the pin): a rule may narrow its credential to ONE request shape; other requests to
	// the host forward without it, unauthenticated. For captured-AWS-SSO this stops the injected
	// session riding `POST /logout` (AWS: invalidates the owner's sign-in for every run) or a
	// GetRoleCredentials for another account/role. Unpinned rules are unaffected.
	//
	// The STRIP still runs (forwardInspectedLLM) — a withheld injection must not fall through to the
	// "no rule at all" branch, which would forward the sandbox's own header on exactly the requests
	// the pin exists to narrow.
	// The header this host's rule owns, known even when the pin withholds it.
	ownedHeader := ""
	if ok {
		ownedHeader = hdr.name
	}
	// TLS is the proxy's own leg to the upstream, the one forwardInspectedLLM dials: not the sandbox's.
	upScheme, _ := p.upstreamSchemeFor(host, port)
	if injectHdr != nil && !p.inject.allowsInjection(host, port, upScheme == "https", r.Method, r.URL.Path, r.URL.EscapedPath(), r.URL.RawQuery) {
		injectHdr = nil
	}
	// Forwards over the pinned transport; DialContext dials the vetted target from
	// the request context, so the host is never re-resolved.
	p.forwardInspectedLLM(w, r, host, port, rest, target, injectHdr, ownedHeader, mitmSource, nsOff, bodyReader, scanSummary)
}

// oneConnListener hands a single already-accepted conn to http.Server.Serve and
// then reports EOF so Serve returns; the conn's own goroutine keeps serving.
type oneConnListener struct {
	conn net.Conn
	mu   sync.Mutex
	used bool
}

func (l *oneConnListener) Accept() (net.Conn, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.used {
		return nil, io.EOF
	}
	l.used = true
	return l.conn, nil
}

func (l *oneConnListener) Close() error   { return nil }
func (l *oneConnListener) Addr() net.Addr { return l.conn.LocalAddr() }
