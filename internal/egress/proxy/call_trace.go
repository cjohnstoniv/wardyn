// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"context"
	"io"
	"mime"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/tracectx"
)

// callSpanKey is the context key of a sandbox request's call holder.
type callSpanKey struct{}

// callOf is the call holder on ctx, nil when the request has none or is one the proxy sends for itself
// (withProxyOwnSend): such a send is never stamped, marked sent or answered, and its rows name no span. Every
// egress.CallSpan method is nil-safe.
func callOf(ctx context.Context) *egress.CallSpan {
	if ctx.Value(proxyOwnSend{}) != nil {
		return nil
	}
	c, _ := ctx.Value(callSpanKey{}).(*egress.CallSpan)
	return c
}

// beginCall gives r a call holder when the run is traced and its sink takes call records (takesTrace), and returns
// the func that records the call once the handler is done. On a runner's sink the holder also needs the room its
// admission reserved for the call record (callTicketKey): without it the record could meet a spent grant. Otherwise
// r comes back unchanged with a no-op, and the request's headers pass through as they always have.
func (p *Proxy) beginCall(r *http.Request) (*http.Request, func()) {
	if p.trace == "" || !p.sink.takesTrace() || callOf(r.Context()) != nil {
		return r, func() {}
	}
	ticket, _ := r.Context().Value(callTicketKey{}).(uuid.UUID)
	if (p.sink.local != nil || p.sink.remote != nil) && ticket == uuid.Nil {
		return r, func() {}
	}
	c := egress.NewCallSpan(p.now(), ticket)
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
// call. Nothing changes for a request with no holder (callOf is nil for one the proxy sends for itself).
func (p *Proxy) stampTrace(out *http.Request, proxySigns bool) {
	c := callOf(out.Context())
	if c == nil {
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

// signatureCovers reports whether a signature on out names the header name: an AWS SigV4 Authorization's
// SignedHeaders, the X-Amz-SignedHeaders query parameter, an RFC 9421 Signature-Input component, or the headers
// parameter of a Signature header or a Signature Authorization. A Signature-Input value it cannot read to the end
// counts as covering, so a signed field is left as the sandbox sent it. It keeps nothing.
func signatureCovers(out *http.Request, name string) bool {
	for _, auth := range out.Header.Values("Authorization") {
		auth = strings.TrimSpace(auth)
		scheme, params := auth, ""
		if i := strings.IndexAny(auth, " \t"); i >= 0 {
			scheme, params = auth[:i], auth[i+1:]
		}
		switch {
		case strings.EqualFold(scheme, "AWS4-HMAC-SHA256"):
			for _, param := range strings.Split(params, ",") {
				if k, v, ok := strings.Cut(strings.TrimSpace(param), "="); ok && strings.EqualFold(k, "SignedHeaders") && listNames(v, ";", name) {
					return true
				}
			}
		case strings.EqualFold(scheme, "Signature"):
			if cavageCovers(params, name) {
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
		if covers, readable := inputCovers(v, name); covers || !readable {
			return true
		}
	}
	for _, v := range out.Header.Values("Signature") {
		if cavageCovers(v, name) {
			return true
		}
	}
	return false
}

// cavageCovers reads a list of HTTP auth-params (name, optional whitespace, "=", optional whitespace, then a token
// or a quoted string with escapes, separated by commas) for the parameter named exactly "headers", and reports
// whether its space-separated list holds name. A list it cannot read counts as covering.
func cavageCovers(params, name string) bool {
	for i := 0; i < len(params); {
		for i < len(params) && (params[i] == ',' || params[i] == ' ' || params[i] == '\t') {
			i++
		}
		start := i
		for i < len(params) && !strings.ContainsRune(" \t,=", rune(params[i])) {
			i++
		}
		key := params[start:i]
		for i < len(params) && (params[i] == ' ' || params[i] == '\t') {
			i++
		}
		if i >= len(params) || params[i] != '=' {
			continue // a token68 or a bare word: no value to read
		}
		i++
		for i < len(params) && (params[i] == ' ' || params[i] == '\t') {
			i++
		}
		var val strings.Builder
		if i < len(params) && params[i] == '"' {
			i++
			closed := false
			for i < len(params) && !closed {
				switch c := params[i]; {
				case c == '"':
					closed = true
				case c == '\\' && i+1 < len(params):
					i++
					val.WriteByte(params[i])
				default:
					val.WriteByte(c)
				}
				i++
			}
			if !closed {
				return true
			}
		} else {
			for i < len(params) && params[i] != ',' {
				val.WriteByte(params[i])
				i++
			}
		}
		if strings.EqualFold(key, "headers") && listNames(val.String(), " ", name) {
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

// inputCovers reads a Signature-Input value as an RFC 8941 dictionary of inner lists and reports whether any list
// has name as a component identifier (an item's own string, never a parameter's value). readable is false when the
// value is not a dictionary of inner lists read to its end.
func inputCovers(v, name string) (covers, readable bool) {
	sf := sfReader{s: v}
	for {
		sf.space()
		if sf.done() {
			return covers, true
		}
		if !sf.key() || !sf.eat('=') || !sf.eat('(') {
			return covers, false
		}
		for {
			sf.space()
			if sf.eat(')') {
				break
			}
			id, ok := sf.item()
			if !ok {
				return covers, false
			}
			if strings.EqualFold(id, name) {
				covers = true
			}
		}
		if !sf.params() {
			return covers, false
		}
		sf.space()
		if sf.done() {
			return covers, true
		}
		if !sf.eat(',') {
			return covers, false
		}
	}
}

// sfReader walks an RFC 8941 field value.
type sfReader struct {
	s string
	i int
}

func (r *sfReader) done() bool { return r.i >= len(r.s) }

func (r *sfReader) space() {
	for !r.done() && (r.s[r.i] == ' ' || r.s[r.i] == '\t') {
		r.i++
	}
}

func (r *sfReader) eat(c byte) bool {
	if r.done() || r.s[r.i] != c {
		return false
	}
	r.i++
	return true
}

// key reads a dictionary or parameter key.
func (r *sfReader) key() bool {
	start := r.i
	for !r.done() {
		c := r.s[r.i]
		if c == '=' || c == ';' || c == ',' || c == ' ' || c == ')' || c == '(' || c == '"' {
			break
		}
		r.i++
	}
	return r.i > start
}

// item reads one inner-list item and its parameters; id is the item's string value, "" for any other kind.
func (r *sfReader) item() (id string, ok bool) {
	if !r.done() && r.s[r.i] == '"' {
		if id, ok = r.str(); !ok {
			return "", false
		}
	} else if !r.bare() {
		return "", false
	}
	return id, r.params()
}

// str reads a quoted string, honouring backslash escapes.
func (r *sfReader) str() (string, bool) {
	r.i++ // the opening quote
	var b strings.Builder
	for !r.done() {
		switch c := r.s[r.i]; c {
		case '"':
			r.i++
			return b.String(), true
		case '\\':
			r.i++
			if r.done() || (r.s[r.i] != '"' && r.s[r.i] != '\\') {
				return "", false
			}
			b.WriteByte(r.s[r.i])
		default:
			b.WriteByte(c)
		}
		r.i++
	}
	return "", false
}

// bare reads a token, number, boolean or byte sequence.
func (r *sfReader) bare() bool {
	start := r.i
	if !r.done() && r.s[r.i] == ':' {
		r.i++
		for !r.done() && r.s[r.i] != ':' {
			r.i++
		}
		return r.eat(':')
	}
	for !r.done() {
		if c := r.s[r.i]; c == ' ' || c == ';' || c == ',' || c == ')' || c == '(' || c == '"' || c == '=' {
			break
		}
		r.i++
	}
	return r.i > start
}

// params reads zero or more ";key" or ";key=value" parameters.
func (r *sfReader) params() bool {
	for r.eat(';') {
		r.space() // RFC 8941 allows spaces before a parameter's name
		if !r.key() {
			return false
		}
		if r.eat('=') {
			if !r.done() && r.s[r.i] == '"' {
				if _, ok := r.str(); !ok {
					return false
				}
			} else if !r.bare() {
				return false
			}
		}
	}
	return true
}

// traceAnswer records the answer to a begun span's send and returns resp with its body wrapped so the holder learns
// how it ended. A 101 answer's body is never wrapped: an upgrade reads it as a ReadWriteCloser.
func (p *Proxy) traceAnswer(out *http.Request, resp *http.Response, err error) *http.Response {
	c := callOf(out.Context())
	if c == nil || c.ID() == "" {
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
