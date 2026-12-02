// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"context"
	"io"
	"mime"
	"net/http"
	"regexp"
	"strings"
	"sync/atomic"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/tracectx"
)

// callSpanKey is the context key of a sandbox request's call holder.
type callSpanKey struct{}

// callOf is the call holder on ctx, nil when the request has none. Every egress.CallSpan method is nil-safe.
func callOf(ctx context.Context) *egress.CallSpan {
	c, _ := ctx.Value(callSpanKey{}).(*egress.CallSpan)
	return c
}

// beginCall gives r a call holder when the run is traced and its sink takes call records (takesTrace), and returns
// the func that records the call once the handler is done. Otherwise r comes back unchanged with a no-op, and the
// request's headers pass through as they always have.
func (p *Proxy) beginCall(r *http.Request) (*http.Request, func()) {
	if p.trace == "" || !p.sink.takesTrace() || callOf(r.Context()) != nil {
		return r, func() {}
	}
	c := egress.NewCallSpan(p.now(), uuid.Nil)
	r = r.WithContext(context.WithValue(r.Context(), callSpanKey{}, c))
	return r, func() { p.endCall(r) }
}

// endCall records the call of r once its handler is done; nothing for a span that was never sent.
func (p *Proxy) endCall(r *http.Request) {
	if d, ok := callOf(r.Context()).End(p.runID, p.relayLane(r.Context()), p.now()); ok {
		p.sink.emit(d)
	}
}

// stampTrace prepares out's call span at its first stamp and sets the trace header the span calls for: a valid
// sandbox traceparent goes on unchanged, and otherwise the request gets one naming this call span, unless the
// sandbox's own signature covers the header. It never marks the span sent: the transport boundary does, right
// before each send. proxySigns is true only where the proxy computes the request's signature itself after this
// call. Nothing changes for a request with no holder or one the proxy sends for itself (withProxyOwnSend).
func (p *Proxy) stampTrace(out *http.Request, proxySigns bool) {
	c := callOf(out.Context())
	if c == nil || out.Context().Value(proxyOwnSend{}) != nil {
		return
	}
	if c.ID() == "" {
		in := tracectx.FromHeader(out.Header)
		parentSigned := !proxySigns && signatureCovers(out, "traceparent")
		var kind string
		switch {
		case in.Valid && in.TraceID == p.trace:
			kind = egress.CallContextSandbox
		case in.Valid:
			kind = egress.CallContextForeign
		case parentSigned:
			kind = egress.CallContextSigned
		case !in.Present:
			kind = egress.CallContextRun
		default:
			kind = egress.CallContextMalformed
		}
		c.Prepare(tracectx.NewSpanID(), kind)
	}
	if kind := c.Context(); kind != egress.CallContextRun && kind != egress.CallContextMalformed {
		return
	}
	want := tracectx.Traceparent(p.trace, c.ID())
	if v := out.Header.Values("Traceparent"); len(v) == 1 && v[0] == want {
		return
	}
	out.Header.Del("Traceparent")
	out.Header.Set("Traceparent", want)
	if proxySigns || !signatureCovers(out, "tracestate") {
		out.Header.Del("Tracestate")
	}
}

var (
	sigV4SignedHeaders = regexp.MustCompile(`(?i)\bSignedHeaders=([^,\s]*)`)
	cavageHeaders      = regexp.MustCompile(`(?i)\bheaders="([^"]*)"`)
)

// signatureCovers reports whether a signature on out names the header name: an AWS SigV4 Authorization's
// SignedHeaders, the X-Amz-SignedHeaders query parameter, an RFC 9421 Signature-Input component, or the headers
// parameter of a Signature header or a Signature Authorization. It keeps nothing.
func signatureCovers(out *http.Request, name string) bool {
	for _, auth := range out.Header.Values("Authorization") {
		switch {
		case strings.HasPrefix(auth, "AWS4-HMAC-SHA256"):
			if m := sigV4SignedHeaders.FindStringSubmatch(auth); m != nil && listNames(m[1], ";", name) {
				return true
			}
		case strings.HasPrefix(auth, "Signature "):
			if m := cavageHeaders.FindStringSubmatch(auth); m != nil && listNames(m[1], " ", name) {
				return true
			}
		}
	}
	if out.URL != nil {
		for k, vs := range out.URL.Query() {
			if strings.EqualFold(k, "X-Amz-SignedHeaders") && listAny(vs, ";", name) {
				return true
			}
		}
	}
	for _, v := range out.Header.Values("Signature-Input") {
		if inputCovers(v, name) {
			return true
		}
	}
	for _, v := range out.Header.Values("Signature") {
		if m := cavageHeaders.FindStringSubmatch(v); m != nil && listNames(m[1], " ", name) {
			return true
		}
	}
	return false
}

func listAny(vs []string, sep, name string) bool {
	for _, v := range vs {
		if listNames(v, sep, name) {
			return true
		}
	}
	return false
}

// listNames reports whether the sep-separated list holds name, case-insensitively.
func listNames(list, sep, name string) bool {
	for _, n := range strings.Split(list, sep) {
		if strings.EqualFold(strings.TrimSpace(n), name) {
			return true
		}
	}
	return false
}

// inputCovers reads a Signature-Input value's parenthesised component lists for the quoted identifier name.
func inputCovers(v, name string) bool {
	for {
		open := strings.IndexByte(v, '(')
		if open < 0 {
			return false
		}
		end := strings.IndexByte(v[open:], ')')
		if end < 0 {
			end = len(v) - open
		}
		inner := v[open+1 : open+end]
		for {
			a := strings.IndexByte(inner, '"')
			if a < 0 {
				break
			}
			b := strings.IndexByte(inner[a+1:], '"')
			if b < 0 {
				break
			}
			if strings.EqualFold(inner[a+1:a+1+b], name) {
				return true
			}
			inner = inner[a+1+b+1:]
		}
		if open+end >= len(v) {
			return false
		}
		v = v[open+end+1:]
	}
}

// traceAnswer records the answer to a begun span's send and returns resp with its body wrapped so the holder learns
// how it ended. A 101 answer's body is never wrapped: an upgrade reads it as a ReadWriteCloser.
func (p *Proxy) traceAnswer(out *http.Request, resp *http.Response, err error) *http.Response {
	c := callOf(out.Context())
	if c == nil || c.ID() == "" || out.Context().Value(proxyOwnSend{}) != nil {
		return resp
	}
	if err != nil {
		c.SendFailed()
		return resp
	}
	if resp == nil {
		return resp
	}
	hasBody := resp.StatusCode != http.StatusSwitchingProtocols && resp.Body != nil && resp.Body != http.NoBody
	stream := eventStream(resp.Header)
	if mt, _, perr := mime.ParseMediaType(resp.Header.Get("Content-Type")); perr == nil && mt == "application/vnd.amazon.eventstream" {
		stream = true
	}
	c.Answered(p.now(), resp.StatusCode, stream, hasBody)
	if hasBody {
		resp.Body = &callBody{rc: resp.Body, c: c}
	}
	return resp
}

// callBody tells the holder how an answer's body ended: complete at EOF, else closed early.
type callBody struct {
	rc    io.ReadCloser
	c     *egress.CallSpan
	ended atomic.Bool
}

func (b *callBody) Read(p []byte) (int, error) {
	n, err := b.rc.Read(p)
	if err == io.EOF && b.ended.CompareAndSwap(false, true) {
		b.c.BodyEnded(true)
	}
	return n, err
}

func (b *callBody) Close() error {
	if b.ended.CompareAndSwap(false, true) {
		b.c.BodyEnded(false)
	}
	return b.rc.Close()
}
