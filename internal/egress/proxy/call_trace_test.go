// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/tracectx"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The run proxy's call spans: what goes upstream in the trace headers, and the call record each sent request leaves.
// Every record is read back from the sink's marshalled lines, the bytes a direct sink queues.

const (
	traceTestID   = "0af7651916cd43dd8448eb211c80319c"
	otherTraceID  = "4bf92f3577b34da6a3ce929d0e0e4736"
	sandboxSpanID = "b7ad6b7169203331"
)

// traceRun turns tracing on for p's run, as a config's trace block does.
func traceRun(p *Proxy) *Proxy {
	p.setTrace(&TraceConfig{TraceID: traceTestID})
	return p
}

// recordedHeaders is what an upstream received, one entry per request.
type recordedHeaders struct {
	mu   sync.Mutex
	seen []http.Header
}

func (r *recordedHeaders) add(h http.Header) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seen = append(r.seen, h.Clone())
}

func (r *recordedHeaders) all() []http.Header {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]http.Header(nil), r.seen...)
}

// only is the one request's headers, failing when there were not exactly n.
func (r *recordedHeaders) only(t *testing.T, n int) []http.Header {
	t.Helper()
	got := r.all()
	if len(got) != n {
		t.Fatalf("the upstream saw %d requests, want %d", len(got), n)
	}
	return got
}

// recordingUpstream is an httptest upstream that records each request's headers and answers 200 "ok".
func recordingUpstream(t *testing.T, answer http.HandlerFunc) (*httptest.Server, *recordedHeaders) {
	t.Helper()
	rec := &recordedHeaders{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.add(r.Header)
		if answer != nil {
			answer(w, r)
			return
		}
		_, _ = w.Write([]byte("ok"))
	}))
	t.Cleanup(srv.Close)
	return srv, rec
}

// traceLines is every line the sink mirrored, as it was marshalled.
func traceLines(buf *bytes.Buffer) []string {
	var out []string
	for _, l := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if l != "" {
			out = append(out, l)
		}
	}
	return out
}

// traceRecords decodes every line the sink mirrored.
func traceRecords(t *testing.T, buf *bytes.Buffer) []egress.DecisionLog {
	t.Helper()
	var out []egress.DecisionLog
	for _, l := range traceLines(buf) {
		var d egress.DecisionLog
		if err := json.Unmarshal([]byte(l), &d); err != nil {
			t.Fatalf("decode %q: %v", l, err)
		}
		out = append(out, d)
	}
	return out
}

// callEnds is the call records among the sink's lines.
func callEnds(t *testing.T, buf *bytes.Buffer) []*egress.CallEnd {
	t.Helper()
	var out []*egress.CallEnd
	for _, d := range traceRecords(t, buf) {
		if d.Decision == egress.CallEnded {
			if d.Call == nil {
				t.Fatalf("a call.end record with no call: %+v", d)
			}
			out = append(out, d.Call)
		}
	}
	return out
}

// oneCall is the one call record, or a failure.
func oneCall(t *testing.T, buf *bytes.Buffer) *egress.CallEnd {
	t.Helper()
	calls := callEnds(t, buf)
	if len(calls) != 1 {
		t.Fatalf("%d call records, want 1: %s", len(calls), buf.String())
	}
	return calls[0]
}

// parentOf is the parent id of a traceparent header, "" when it is not one.
func parentOf(tp string) string {
	if _, parent, ok := tracectx.Strict(tp); ok {
		return parent
	}
	return ""
}

// plainTraced is a traced proxy for the plain lane with one allowed host and the recording upstream behind it.
func plainTraced(t *testing.T, answer http.HandlerFunc) (*Proxy, *bytes.Buffer, *recordedHeaders) {
	t.Helper()
	up, rec := recordingUpstream(t, answer)
	p, buf := newTestProxy(t, types.RunPolicySpec{AllowedDomains: []string{"allowed.test"}}, upstreamAddr(up), nil, nil)
	return traceRun(p), buf, rec
}

// plainGet sends a GET for allowed.test with the headers set, through the plain lane.
func plainGet(t *testing.T, p *Proxy, hdr http.Header) *httptest.ResponseRecorder {
	t.Helper()
	req := mustProxyReq(t, http.MethodGet, "http://allowed.test/path")
	for k, v := range hdr {
		req.Header[k] = v
	}
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "ok" {
		t.Fatalf("status %d body %q, want 200 ok", rec.Code, rec.Body.String())
	}
	return rec
}

func TestCallTrace_UntracedRunPassesHeaders(t *testing.T) {
	up, rec := recordingUpstream(t, nil)
	p, buf := newTestProxy(t, types.RunPolicySpec{AllowedDomains: []string{"allowed.test"}}, upstreamAddr(up), nil, nil)
	tp := "00-" + traceTestID + "-" + sandboxSpanID + "-01"
	plainGet(t, p, http.Header{"Traceparent": {tp}, "Tracestate": {"vendor=STATEMARKER"}, "Baggage": {"k=v"}})
	got := rec.only(t, 1)[0]
	if got.Get("Traceparent") != tp || got.Get("Tracestate") != "vendor=STATEMARKER" || got.Get("Baggage") != "k=v" {
		t.Fatalf("headers changed on an untraced run: %v", got)
	}
	if strings.Contains(buf.String(), `"span_id"`) || len(callEnds(t, buf)) != 0 {
		t.Fatalf("an untraced run wrote span data: %s", buf.String())
	}
}

func TestCallTrace_AbsentGetsChildOfRunSpan(t *testing.T) {
	p, buf, rec := plainTraced(t, nil)
	plainGet(t, p, nil)
	got := rec.only(t, 1)[0]
	tp := got.Get("Traceparent")
	if _, parent, ok := tracectx.Strict(tp); !ok || tp != tracectx.Traceparent(traceTestID, parent) || got.Get("Tracestate") != "" {
		t.Fatalf("upstream got traceparent %q tracestate %q, want 00-<trace>-<16 hex>-01 and none", tp, got.Get("Tracestate"))
	}
	call := oneCall(t, buf)
	if call.Context != egress.CallContextRun || call.SpanID != parentOf(tp) {
		t.Fatalf("record context %q span %q, want run and %q", call.Context, call.SpanID, parentOf(tp))
	}
	allow := 0
	for _, d := range traceRecords(t, buf) {
		if d.Decision == egress.Allow {
			allow++
			if d.SpanID != parentOf(tp) {
				t.Fatalf("allow row span_id %q, want the parent-id the upstream received (%q)", d.SpanID, parentOf(tp))
			}
		}
	}
	if allow != 1 {
		t.Fatalf("%d allow rows, want 1", allow)
	}
}

func TestCallTrace_MalformedReplaced(t *testing.T) {
	upper := "00-" + strings.ToUpper(traceTestID) + "-" + sandboxSpanID + "-01"
	valid := "00-" + traceTestID + "-" + sandboxSpanID + "-01"
	for name, tps := range map[string][]string{
		"upper-case hex": {upper},
		"two headers":    {valid, valid},
		"comma-joined":   {valid + "," + valid},
		"garbage":        {"garbage"},
	} {
		t.Run(name, func(t *testing.T) {
			p, buf, rec := plainTraced(t, nil)
			plainGet(t, p, http.Header{"Traceparent": tps, "Tracestate": {"vendor=STATEMARKER"}})
			got := rec.only(t, 1)[0]
			vals := got.Values("Traceparent")
			if len(vals) != 1 || parentOf(vals[0]) == "" || vals[0] != tracectx.Traceparent(traceTestID, parentOf(vals[0])) || vals[0] == valid {
				t.Fatalf("upstream got traceparent %q, want the proxy's alone", vals)
			}
			if got.Get("Tracestate") != "" {
				t.Fatalf("upstream got tracestate %q, want none", got.Get("Tracestate"))
			}
			call := oneCall(t, buf)
			if call.Context != egress.CallContextMalformed || call.SpanID != parentOf(vals[0]) {
				t.Fatalf("record context %q span %q", call.Context, call.SpanID)
			}
			if strings.Contains(buf.String(), "STATEMARKER") {
				t.Fatalf("a tracestate was recorded: %s", buf.String())
			}
		})
	}
}

func TestCallTrace_ValidSandboxHeaderForwarded(t *testing.T) {
	p, buf, rec := plainTraced(t, nil)
	tp := "00-" + traceTestID + "-" + sandboxSpanID + "-01"
	plainGet(t, p, http.Header{"Traceparent": {tp}, "Tracestate": {"vendor=STATEMARKER"}})
	got := rec.only(t, 1)[0]
	if got.Get("Traceparent") != tp || got.Get("Tracestate") != "vendor=STATEMARKER" {
		t.Fatalf("upstream got %q / %q, want both unchanged", got.Get("Traceparent"), got.Get("Tracestate"))
	}
	call := oneCall(t, buf)
	if call.Context != egress.CallContextSandbox || call.SpanID == sandboxSpanID || call.SpanID == "" {
		t.Fatalf("record context %q span %q, want sandbox and a span of the proxy's own", call.Context, call.SpanID)
	}
	if strings.Contains(buf.String(), sandboxSpanID) || strings.Contains(buf.String(), "STATEMARKER") {
		t.Fatalf("the sandbox's span id or tracestate was recorded: %s", buf.String())
	}
}

func TestCallTrace_ForeignForwarded(t *testing.T) {
	p, buf, rec := plainTraced(t, nil)
	tp := "00-" + otherTraceID + "-" + sandboxSpanID + "-01"
	plainGet(t, p, http.Header{"Traceparent": {tp}})
	if got := rec.only(t, 1)[0].Get("Traceparent"); got != tp {
		t.Fatalf("upstream got %q, want %q unchanged", got, tp)
	}
	if call := oneCall(t, buf); call.Context != egress.CallContextForeign {
		t.Fatalf("context %q, want foreign", call.Context)
	}
}

func TestCallTrace_HexShapedValueNeverRecorded(t *testing.T) {
	const (
		sandboxTrace = "deadbeefdeadbeefdeadbeefcafef00d"
		sandboxSpan  = "feedfacefeedface"
	)
	for name, tp := range map[string]string{
		"valid in the run's trace": "00-" + traceTestID + "-" + sandboxSpan + "-01",
		"foreign":                  "00-" + sandboxTrace + "-" + sandboxSpan + "-01",
		"malformed, upper-case":    "00-" + strings.ToUpper(sandboxTrace) + "-" + sandboxSpan + "-01",
		"malformed, short":         "00-" + sandboxTrace + "-" + sandboxSpan,
	} {
		t.Run(name, func(t *testing.T) {
			p, buf, _ := plainTraced(t, nil)
			plainGet(t, p, http.Header{"Traceparent": {tp}, "Tracestate": {"vendor=STATEMARKER"}})
			for _, marker := range []string{sandboxSpan, sandboxTrace, strings.ToUpper(sandboxTrace), "STATEMARKER"} {
				if strings.Contains(buf.String(), marker) {
					t.Fatalf("%q appears in a queued record: %s", marker, buf.String())
				}
			}
		})
	}
}

// signedForms are the signatures that name traceparent (and, for the tracestate test, tracestate) on the plain lane.
func signedForms(name string) map[string]func(*http.Request) {
	return map[string]func(*http.Request){
		"sigv4 authorization": func(r *http.Request) {
			r.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential=AKID/20260101/us-east-1/s3/aws4_request, SignedHeaders=host;"+name+";x-amz-date, Signature=abcd")
		},
		"sigv4 authorization, mixed-case scheme and keys": func(r *http.Request) {
			r.Header.Set("Authorization", "aws4-HMAC-sha256 credential=AKID/20260101/us-east-1/s3/aws4_request, signedheaders=host;"+strings.ToUpper(name)+";x-amz-date, signature=abcd")
		},
		"cavage authorization, mixed-case scheme": func(r *http.Request) {
			r.Header.Set("Authorization", `sIgNaTuRe keyId="k",headers="(request-target) host `+name+`",signature="x"`)
		},
		"cavage authorization, the real list after an x-headers extension": func(r *http.Request) {
			r.Header.Set("Authorization", `Signature keyId="k", x-headers="host", headers="host `+name+`", signature="x"`)
		},
		"cavage authorization, whitespace around the equals sign": func(r *http.Request) {
			r.Header.Set("Authorization", `Signature keyId = "k",headers	=  "host `+name+`",signature="x"`)
		},
		"cavage signature header, escapes before the list": func(r *http.Request) {
			r.Header.Set("Signature", `keyId="a\"headers=\"b",headers="host `+name+`",signature="x"`)
		},
		"signature-input, spaces after semicolons": func(r *http.Request) {
			r.Header.Set("Signature-Input", `sig1=("@method"; sf;  note="x" "`+name+`"; sf);  created=1`)
		},
		"cavage signature header": func(r *http.Request) {
			r.Header.Set("Signature", `keyId="k",headers="host `+strings.ToUpper(name)+`",signature="x"`)
		},
		"signature-input, parenthesis and escapes inside quoted parameters": func(r *http.Request) {
			r.Header.Set("Signature-Input", `sig0=("@path";note=")\" ("), sig1=("@method";note="a\"b)" "`+name+`";sf);created=1`)
		},
		"x-amz-signed-headers query": func(r *http.Request) {
			r.URL.RawQuery = "X-Amz-SignedHeaders=host%3B" + name + "&X-Amz-Signature=abcd"
		},
		"signature-input": func(r *http.Request) {
			r.Header.Set("Signature-Input", `sig1=("@method" "`+name+`");created=1`)
			r.Header.Set("Signature", "sig1=:YWJj:")
		},
	}
}

func TestCallTrace_SignedMalformedUntouched(t *testing.T) {
	for form, sign := range signedForms("traceparent") {
		t.Run(form, func(t *testing.T) {
			p, buf, rec := plainTraced(t, nil)
			req := mustProxyReq(t, http.MethodGet, "http://allowed.test/path")
			req.Header.Set("Traceparent", "garbage")
			sign(req)
			rr := httptest.NewRecorder()
			p.ServeHTTP(rr, req)
			if rr.Code != http.StatusOK {
				t.Fatalf("status %d", rr.Code)
			}
			if got := rec.only(t, 1)[0].Values("Traceparent"); len(got) != 1 || got[0] != "garbage" {
				t.Fatalf("a signed traceparent was changed: %q", got)
			}
			if call := oneCall(t, buf); call.Context != egress.CallContextSigned {
				t.Fatalf("context %q, want signed", call.Context)
			}
		})
	}
}

func TestCallTrace_SignedAbsentTraceparentNotAdded(t *testing.T) {
	for form, sign := range signedForms("traceparent") {
		t.Run(form, func(t *testing.T) {
			p, buf, rec := plainTraced(t, nil)
			req := mustProxyReq(t, http.MethodGet, "http://allowed.test/path")
			sign(req)
			rr := httptest.NewRecorder()
			p.ServeHTTP(rr, req)
			if rr.Code != http.StatusOK {
				t.Fatalf("status %d", rr.Code)
			}
			if got := rec.only(t, 1)[0].Values("Traceparent"); len(got) != 0 {
				t.Fatalf("a traceparent was added under a signature that names it: %q", got)
			}
			if call := oneCall(t, buf); call.Context != egress.CallContextSigned {
				t.Fatalf("context %q, want signed", call.Context)
			}
		})
	}
}

func TestCallTrace_SignatureCoversTracestateOnly(t *testing.T) {
	for form, sign := range signedForms("tracestate") {
		for _, start := range []string{"", "garbage"} {
			name := form + " with traceparent " + start
			t.Run(name, func(t *testing.T) {
				p, buf, rec := plainTraced(t, nil)
				req := mustProxyReq(t, http.MethodGet, "http://allowed.test/path")
				if start != "" {
					req.Header.Set("Traceparent", start)
				}
				req.Header.Set("Tracestate", "vendor=STATEMARKER")
				sign(req)
				rr := httptest.NewRecorder()
				p.ServeHTTP(rr, req)
				got := rec.only(t, 1)[0]
				tp := got.Get("Traceparent")
				if tp == "" || tp == start || tp != tracectx.Traceparent(traceTestID, parentOf(tp)) {
					t.Fatalf("upstream got traceparent %q, want the proxy's", tp)
				}
				if got.Get("Tracestate") != "vendor=STATEMARKER" {
					t.Fatalf("a signed tracestate was changed: %q", got.Get("Tracestate"))
				}
				want := egress.CallContextRun
				if start != "" {
					want = egress.CallContextMalformed
				}
				if call := oneCall(t, buf); call.Context != want {
					t.Fatalf("context %q, want %q", call.Context, want)
				}
				if strings.Contains(buf.String(), "STATEMARKER") {
					t.Fatalf("a tracestate was recorded: %s", buf.String())
				}
			})
		}
	}
	// The control: the same request with no signature loses its tracestate.
	p, _, rec := plainTraced(t, nil)
	plainGet(t, p, http.Header{"Tracestate": {"vendor=STATEMARKER"}})
	if got := rec.only(t, 1)[0]; got.Get("Tracestate") != "" || got.Get("Traceparent") == "" {
		t.Fatalf("control: traceparent %q tracestate %q, want the proxy's and none", got.Get("Traceparent"), got.Get("Tracestate"))
	}
}

// An unrelated, valid signature (spaces after semicolons included) leaves the header free for the proxy to set.
func TestCallTrace_UnrelatedSignatureStillInjects(t *testing.T) {
	for name, set := range map[string]func(*http.Request){
		"signature-input": func(r *http.Request) {
			r.Header.Set("Signature-Input", `sig1=("@method"; sf; note="x" "@path"; sf); created=1`)
			r.Header.Set("Signature", "sig1=:YWJj:")
		},
		"cavage": func(r *http.Request) {
			r.Header.Set("Signature", `keyId = "k", x-headers="host traceparent", headers = "host date", signature="x"`)
		},
	} {
		t.Run(name, func(t *testing.T) {
			p, buf, rec := plainTraced(t, nil)
			req := mustProxyReq(t, http.MethodGet, "http://allowed.test/path")
			set(req)
			p.ServeHTTP(httptest.NewRecorder(), req)
			tp := rec.only(t, 1)[0].Get("Traceparent")
			if tp == "" || tp != tracectx.Traceparent(traceTestID, parentOf(tp)) {
				t.Fatalf("upstream got traceparent %q, want the proxy's", tp)
			}
			if call := oneCall(t, buf); call.Context != egress.CallContextRun {
				t.Fatalf("context %q, want run", call.Context)
			}
		})
	}
}

func TestCallTrace_SignatureCoversForms(t *testing.T) {
	r := func(h map[string]string, rawQuery string) *http.Request {
		req := httptest.NewRequest(http.MethodGet, "http://x.test/?"+rawQuery, nil)
		for k, v := range h {
			req.Header.Set(k, v)
		}
		return req
	}
	for _, c := range []struct {
		name string
		req  *http.Request
		want bool
	}{
		{"sigv4 listed", r(map[string]string{"Authorization": "AWS4-HMAC-SHA256 Credential=a/b, SignedHeaders=host;TraceParent;x-amz-date, Signature=c"}, ""), true},
		{"sigv4 not listed", r(map[string]string{"Authorization": "AWS4-HMAC-SHA256 Credential=a/b, SignedHeaders=host;x-amz-date, Signature=c"}, ""), false},
		{"bearer", r(map[string]string{"Authorization": "Bearer traceparent"}, ""), false},
		{"query listed", r(nil, "X-Amz-SignedHeaders=host%3Btraceparent"), true},
		{"query other", r(nil, "X-Amz-SignedHeaders=host&other=traceparent"), false},
		{"9421 component", r(map[string]string{"Signature-Input": `sig1=("@method" "Traceparent";sf);created=1, sig2=("@path")`}, ""), true},
		{"9421 second member", r(map[string]string{"Signature-Input": `sig1=("@method");created=1, sig2=("@path" "traceparent")`}, ""), true},
		{"9421 quoted parameter value is not a component", r(map[string]string{"Signature-Input": `sig1=("@method";note="traceparent")`}, ""), false},
		{"9421 parenthesis inside a quoted parameter", r(map[string]string{"Signature-Input": `sig1=("@method";note=")" "traceparent")`}, ""), true},
		{"9421 escaped quote in a parameter", r(map[string]string{"Signature-Input": `sig1=("@method";note="a\"" "traceparent")`}, ""), true},
		{"9421 unreadable is kept", r(map[string]string{"Signature-Input": `sig1=("@method" "x`}, ""), true},
		{"9421 not an inner list is kept", r(map[string]string{"Signature-Input": `sig1=1`}, ""), true},
		{"9421 empty list", r(map[string]string{"Signature-Input": `sig1=()`}, ""), false},
		{"sigv4 mixed-case scheme", r(map[string]string{"Authorization": "Aws4-Hmac-Sha256 Credential=a/b, signedheaders=host;traceparent, Signature=c"}, ""), true},
		{"cavage mixed-case scheme", r(map[string]string{"Authorization": `SIGNATURE keyId="k",headers="host traceparent",signature="x"`}, ""), true},
		{"cavage x-headers is not headers", r(map[string]string{"Signature": `keyId="k",x-headers="host traceparent",headers="host",signature="x"`}, ""), false},
		{"cavage x-headers first, real list second", r(map[string]string{"Signature": `x-headers="host",headers="host traceparent"`}, ""), true},
		{"cavage whitespace around equals", r(map[string]string{"Authorization": `Signature headers = "host traceparent"`}, ""), true},
		{"cavage unterminated quote is kept", r(map[string]string{"Signature": `headers="host`}, ""), true},
		{"9421 spaces after semicolons", r(map[string]string{"Signature-Input": `sig1=("@method"; sf; note="x" "@path"; sf); created=1`}, ""), false},
		{"9421 spaces after semicolons, covered", r(map[string]string{"Signature-Input": `sig1=("@method"; sf "traceparent"; sf); created=1`}, ""), true},
		{"9421 keyid only", r(map[string]string{"Signature-Input": `sig1=("@method");keyid="traceparent"`}, ""), false},
		{"cavage signature header", r(map[string]string{"Signature": `keyId="k",headers="(request-target) host traceparent",signature="x"`}, ""), true},
		{"cavage authorization", r(map[string]string{"Authorization": `Signature keyId="k",headers="host date",signature="x"`}, ""), false},
	} {
		if got := signatureCovers(c.req, "traceparent"); got != c.want {
			t.Errorf("%s: signatureCovers = %v, want %v", c.name, got, c.want)
		}
	}
}
