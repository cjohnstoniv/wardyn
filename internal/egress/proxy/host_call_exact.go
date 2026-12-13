// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

// The approve_each arm of host rules: a request a person decides by its exact bytes. It is held once, at the
// outbound gate (outboundHostRuleRefused), on the request the host is about to receive, after every route has
// rebuilt it; the lanes pass it on unheld (hostRuleRefused). The gate reads the body into a buffer of at most
// MaxHostExactBytes, binds the origin, this proxy's instance and the hashes of the query, the Content-Type,
// the Content-Encoding and the body (types.HostExactCall), and waits on that key as any hold does
// (awaitHostCall). On a yes the request goes on carrying the buffer itself, so what is sent is what was
// approved. A yes is spent by the one request that claims it; a no holds for the run on that key.
//
// Each held exact request takes a slot of this proxy (8, or 4 for a via_org engine) and one of the process's
// 16 before its body is read; a request past either is refused busy. The slot is given back by the first of the
// buffer read to its end, its Close and the end of the request's context, so every way out releases it.

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"sync"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const (
	// ruleSourceHostRuleExactRefused is an exact request refused before anyone is asked.
	ruleSourceHostRuleExactRefused = "policy:host-rule:exact-refused"

	exactSizeText    = hostCallHeldPrefix + "a request that needs a person's yes for its exact bytes must have a query and a body of at most 1 MiB each."
	exactTrailerText = hostCallHeldPrefix + "a request that needs a person's yes for its exact bytes cannot declare a trailer."
	exactHeaderText  = hostCallHeldPrefix + "the request's Content-Type or Content-Encoding cannot be shown, so no one is asked."
	exactH2Text      = hostCallHeldPrefix + "this host speaks HTTP/2 without negotiating it, so a request approved by its exact bytes cannot be sent to it."
	exactReadText    = hostCallHeldPrefix + "its body could not be read, so no one is asked."
	exactDrainedText = hostCallHeldPrefix + "the body a person approved was already read, so it cannot be sent as approved."
	// exactProcessBusyText is the busy answer when the process's cap is the one full; the proxy's own is hostCallBusyText.
	exactProcessBusyText = hostCallHeldPrefix + "too many exact requests are waiting in this proxy; try again shortly."
)

// exactProcessSlots bounds the exact requests every proxy in this process holds at once: 16.
var exactProcessSlots = make(chan struct{}, 16)

// newExactInstance is a proxy's exact instance: 16 random bytes, hex.
func newExactInstance() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // never fails
	return hex.EncodeToString(b[:])
}

// exactSendKey marks, in the context, a request the outbound gate admitted by its exact bytes, so the send
// paths deliver it at most once. Only the proxy sets it.
type exactSendKey struct{}

// isExactSend reports whether req is an exact request the gate admitted.
func isExactSend(req *http.Request) bool { return req.Context().Value(exactSendKey{}) != nil }

// exactAdmittedKey carries the admission of an exact request (exactAdmission), for a second look at the
// same forward.
type exactAdmittedKey struct{}

// exactAdmission is the key a person approved and the reader the gate handed on with it.
type exactAdmission struct {
	key  string
	body *exactBody
}

// exactBody is the gate's buffer of an exact request's body. Its release runs once, at the first of the last
// byte read, Close and the end of the request's context: it gives the slots back and drops the bytes, so a
// response still streaming holds no payload, and a released reader is never admitted again. Read, Close and
// the context's end are serialised by mu.
type exactBody struct {
	sum string // the hex SHA-256 of the bytes, kept after release for the second look's key
	n   int

	mu       sync.Mutex
	buf      []byte // nil once released
	off      int
	touched  bool // a Read was called: the reader is no longer the unread one a person approved
	released bool
	release  func()
	stop     func() bool
}

// errExactBodyReleased is a Read of an exact body released before its last byte was read.
var errExactBodyReleased = errors.New("wardyn: the approved body was released before it was sent")

// newExactBody wraps buf, releasing through release, and at the end of ctx at the latest.
func newExactBody(ctx context.Context, buf []byte, release func()) *exactBody {
	sum := sha256.Sum256(buf)
	b := &exactBody{sum: hex.EncodeToString(sum[:]), n: len(buf), buf: buf, release: release}
	stop := context.AfterFunc(ctx, b.done)
	b.mu.Lock()
	b.stop = stop
	b.mu.Unlock()
	return b
}

// Read returns the buffer's bytes, and io.EOF with the last of them, releasing then.
func (b *exactBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.touched = true
	switch {
	case b.off >= b.n:
		b.releaseLocked()
		return 0, io.EOF
	case b.released:
		return 0, errExactBodyReleased
	}
	n := copy(p, b.buf[b.off:])
	b.off += n
	if b.off >= b.n {
		b.releaseLocked()
		return n, io.EOF
	}
	return n, nil
}

func (b *exactBody) Close() error {
	b.done()
	return nil
}

func (b *exactBody) done() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.releaseLocked()
}

// releaseLocked gives the slots back and drops the bytes, once. The caller holds b.mu.
func (b *exactBody) releaseLocked() {
	if b.released {
		return
	}
	b.released, b.buf = true, nil
	if b.stop != nil {
		b.stop()
	}
	b.release()
}

// unread reports whether b is still the unread, unreleased reader a person approved.
func (b *exactBody) unread() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return !b.touched && !b.released
}

// takeExactSlot takes this proxy's slot, then the process's, without waiting: the release, or the busy answer
// of the cap that is full.
func (p *Proxy) takeExactSlot() (func(), *hostHoldAnswer) {
	mine := p.exactSlots
	select {
	case mine <- struct{}{}:
	default:
		return nil, &hostHoldAnswer{egress.Deny, ruleSourceHostRuleApprovalBusy, uuid.Nil, "too many exact requests are waiting for a person in this run", hostCallBusyText}
	}
	select {
	case exactProcessSlots <- struct{}{}:
	default:
		<-mine
		return nil, &hostHoldAnswer{egress.Deny, ruleSourceHostRuleApprovalBusy, uuid.Nil, "too many exact requests are waiting for a person in this process", exactProcessBusyText}
	}
	return func() { <-exactProcessSlots; <-mine }, nil
}

// exactRefusal is an exact request's refusal before anyone is asked, with detail as the sandbox's text.
func exactRefusal(cause, detail string) *hostHoldAnswer {
	return &hostHoldAnswer{egress.Deny, ruleSourceHostRuleExactRefused, uuid.Nil, cause, detail}
}

// outboundExactCall is the outbound gate's arm for a forward a person decides by its exact bytes. A second look
// at a forward this gate admitted passes it when its key and its unread reader are the ones approved; any other
// is refused before anyone is asked (the checks below), or held on its exact key. On a yes it returns the
// forward carrying the buffer, with no other way to send its body again.
func (p *Proxy) outboundExactCall(req *http.Request, host string, port int) (*http.Request, error) {
	refuse := func(a *hostHoldAnswer) (*http.Request, error) {
		return req, &hostRuleRefusal{log: p.emitHostHold(req, host, port, *a), hold: a}
	}
	scope, bad := hostCallScopeOf(host, req.Method, req.URL.EscapedPath())
	if bad != nil {
		return refuse(bad)
	}
	e, bad := p.exactHeadOf(req, port)
	if bad != nil {
		return refuse(bad)
	}
	if adm, ok := req.Context().Value(exactAdmittedKey{}).(exactAdmission); ok {
		if b, same := req.Body.(*exactBody); same && b == adm.body {
			if !b.unread() {
				b.done()
				return refuse(exactRefusal("the approved body of an exact request was already read or released", exactDrainedText))
			}
			if exactScope(scope, e, b).CallSHA256 == adm.key {
				if p.exactH2Unasked(req) { // remembered since it was admitted: it could not be sent as approved
					b.done()
					return refuse(exactRefusal("an exact request to a host that speaks HTTP/2 without negotiating it", exactH2Text))
				}
				return p.exactAdmittedPass(req, host, port, b)
			}
		}
	}
	if p.exactH2Unasked(req) {
		return refuse(exactRefusal("an exact request to a host that speaks HTTP/2 without negotiating it", exactH2Text))
	}
	release, busy := p.takeExactSlot()
	if busy != nil {
		return refuse(busy)
	}
	buf, a := readExactBody(req)
	if a != nil {
		release()
		return refuse(a)
	}
	body := newExactBody(req.Context(), buf, release)
	scope = exactScope(scope, e, body)
	ok, refusal := p.awaitHostCall(req, host, port, scope)
	if !ok {
		body.done()
		if refusal == nil { // the client went away: no row, and the answer reaches nobody
			gone := hostHoldAnswer{egress.Pending, ruleSourceHostRuleApprovalWait, uuid.Nil, "the client went away", hostCallHeldPrefix + "the client went away."}
			return req, &hostRuleRefusal{log: decisionLog(p.reqOf(req, host, port), egress.Pending, gone.source), hold: &gone}
		}
		return refuse(refusal)
	}
	ctx := context.WithValue(req.Context(), exactAdmittedKey{}, exactAdmission{key: scope.CallSHA256, body: body})
	out := req.WithContext(context.WithValue(ctx, exactSendKey{}, true))
	out.Body, out.ContentLength, out.GetBody = body, int64(body.n), nil
	out.TransferEncoding, out.Trailer = nil, nil
	return out, nil
}

// exactAdmittedPass is the second look's pass for an admitted forward: the destination's deny is read once
// more, the last step before a transport.
func (p *Proxy) exactAdmittedPass(req *http.Request, host string, port int, b *exactBody) (*http.Request, error) {
	if d := p.denialAfterWait(req.Context(), p.reqOf(req, host, port)); d != nil {
		b.done()
		denied := hostHoldAnswer{egress.Deny, "policy:denied", uuid.Nil, d.cause, d.detail}
		return req, &hostRuleRefusal{log: p.emitHostHold(req, host, port, denied), hold: &denied}
	}
	return req, nil
}

// exactScope is scope bound to e and the body b holds, with its key.
func exactScope(scope types.HostCallScope, e types.HostExactCall, b *exactBody) types.HostCallScope {
	e.BodySHA256, e.BodyBytes = b.sum, b.n
	scope.Exact = &e
	scope.CallSHA256 = scope.ComputeKey()
	return scope
}

// exactH2Unasked reports a TLS host this proxy remembers as speaking HTTP/2 without negotiating it: an exact send
// never takes that shortcut, so a yes for it could never be sent.
func (p *Proxy) exactH2Unasked(req *http.Request) bool {
	if !strings.EqualFold(req.URL.Scheme, "https") {
		return false
	}
	v, seen := p.h2.hosts.Load(memoKey(req.URL.Hostname(), cmp.Or(req.URL.Port(), "443")))
	return seen && v.(bool)
}

// exactHeadOf is the exact scope's origin, instance, query and header half, or the refusal of a request whose
// trailer, query, declared length, Content-Type or Content-Encoding cannot be bound. It reads no body byte.
func (p *Proxy) exactHeadOf(req *http.Request, port int) (types.HostExactCall, *hostHoldAnswer) {
	if len(req.Trailer) > 0 || len(headerLines(req.Header, "Trailer")) > 0 {
		return types.HostExactCall{}, exactRefusal("an exact request declares a trailer", exactTrailerText)
	}
	if req.ContentLength > types.MaxHostExactBytes || len(req.URL.RawQuery) > types.MaxHostExactBytes {
		return types.HostExactCall{}, exactRefusal("an exact request's query or declared body is over 1 MiB", exactSizeText)
	}
	ctRaw, mediaType, ok := exactContentType(req.Header)
	if !ok {
		return types.HostExactCall{}, exactRefusal("an exact request's Content-Type cannot be shown", exactHeaderText)
	}
	encoding, ok := exactContentEncoding(req.Header)
	if !ok {
		return types.HostExactCall{}, exactRefusal("an exact request's Content-Encoding cannot be shown", exactHeaderText)
	}
	query, ct := sha256.Sum256([]byte(req.URL.RawQuery)), sha256.Sum256([]byte(ctRaw))
	return types.HostExactCall{
		Scheme: strings.ToLower(req.URL.Scheme), Port: port, Instance: p.exactInstance,
		QuerySHA256: hex.EncodeToString(query[:]), QueryBytes: len(req.URL.RawQuery),
		MediaType: mediaType, ContentTypeSHA256: hex.EncodeToString(ct[:]), ContentTypeBytes: len(ctRaw),
		ContentEncoding: encoding,
	}, nil
}

// headerLines is every value h holds under name, whatever case its key is spelled in.
func headerLines(h http.Header, name string) []string {
	var out []string
	for k, vs := range h {
		if strings.EqualFold(k, name) {
			out = append(out, vs...)
		}
	}
	return out
}

// exactContentType is the raw Content-Type and its lowercased media type ("" and "" when absent); false for two
// or more lines, an empty one, one over MaxHostExactBytes, or one whose media type cannot be read or shown.
func exactContentType(h http.Header) (raw, mediaType string, ok bool) {
	vs := headerLines(h, "Content-Type")
	switch {
	case len(vs) == 0:
		return "", "", true
	case len(vs) > 1 || vs[0] == "" || len(vs[0]) > types.MaxHostExactBytes: // the scope binds at most that many bytes
		return "", "", false
	}
	mt, _, err := mime.ParseMediaType(vs[0])
	if err != nil || !types.HostExactMediaTypePattern.MatchString(mt) {
		return "", "", false
	}
	return vs[0], mt, true
}

// exactContentEncoding is the raw Content-Encoding ("" when absent); false for two or more lines, an empty one,
// or one that is not a short list of lowercase codings.
func exactContentEncoding(h http.Header) (string, bool) {
	vs := headerLines(h, "Content-Encoding")
	switch {
	case len(vs) == 0:
		return "", true
	case len(vs) > 1 || len(vs[0]) > 64 || !types.HostExactEncodingPattern.MatchString(vs[0]):
		return "", false
	}
	return vs[0], true
}

// readExactBody reads req's body, at most MaxHostExactBytes, and closes it. A nil body and http.NoBody are the
// empty body.
func readExactBody(req *http.Request) ([]byte, *hostHoldAnswer) {
	if req.Body == nil || req.Body == http.NoBody {
		return []byte{}, nil
	}
	defer func() { _ = req.Body.Close() }()
	buf, err := io.ReadAll(io.LimitReader(req.Body, types.MaxHostExactBytes+1))
	switch {
	case err != nil: // a fixed cause: the row records that the read failed, never the reader's own text
		return nil, exactRefusal("an exact request's body could not be read", exactReadText)
	case len(buf) > types.MaxHostExactBytes:
		return nil, exactRefusal("an exact request's body is over 1 MiB", exactSizeText)
	}
	return buf, nil
}
