// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"golang.org/x/net/http2"

	"github.com/cjohnstoniv/wardyn/internal/adoscope"
	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The call span on each lane that sends upstream: the local routes, the terminated tunnel, the signing and kube doors,
// the MCP broker and the organisation's engine.

// ordered fails unless the call's times run started <= sent <= answered <= ended.
func ordered(t *testing.T, c *egress.CallEnd) {
	t.Helper()
	if c.AnsweredAt == nil {
		t.Fatalf("call has no answered_at: %+v", c)
	}
	if c.StartedAt.After(c.SentAt) || c.SentAt.After(*c.AnsweredAt) || c.AnsweredAt.After(c.EndedAt) {
		t.Fatalf("times out of order: started %s sent %s answered %s ended %s", c.StartedAt, c.SentAt, c.AnsweredAt, c.EndedAt)
	}
}

func TestCallTrace_SpanIDOnRowsAfterSendOnly(t *testing.T) {
	p, buf, _ := plainTraced(t, nil)
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, mustProxyReq(t, http.MethodGet, "http://denied.test/path"))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("status %d, want the policy refusal", rec.Code)
	}
	rows := traceRecords(t, buf)
	if len(rows) == 0 || rows[0].Decision != egress.Deny {
		t.Fatalf("no deny row: %s", buf.String())
	}
	for _, d := range rows {
		if d.SpanID != "" {
			t.Fatalf("a row written before any send has span_id %q: %s", d.SpanID, buf.String())
		}
	}
	if len(callEnds(t, buf)) != 0 {
		t.Fatalf("a refused request left a call record: %s", buf.String())
	}
	plainGet(t, p, nil)
	call := callEnds(t, buf)[0]
	var after int
	for _, d := range traceRecords(t, buf)[len(rows):] {
		after++
		if d.SpanID != call.SpanID {
			t.Fatalf("row %s after the send has span_id %q, want %q", d.Decision, d.SpanID, call.SpanID)
		}
	}
	if after < 2 { // the allow row and the call record
		t.Fatalf("%d rows after the send, want an allow and the call record", after)
	}
}

func TestCallTrace_CallEndShape(t *testing.T) {
	p, buf, _ := plainTraced(t, nil)
	plainGet(t, p, nil)
	var allow, end *egress.DecisionLog
	for _, d := range traceRecords(t, buf) {
		switch d.Decision {
		case egress.Allow:
			allow = &d
		case egress.CallEnded:
			end = &d
		}
	}
	if allow == nil || end == nil {
		t.Fatalf("want an allow row and a call.end record: %s", buf.String())
	}
	if end.Request.AuditReservation != uuid.Nil {
		t.Errorf("AuditReservation %s, want zero", end.Request.AuditReservation)
	}
	if end.Request.Host != allow.Request.Host || end.Request.Port != allow.Request.Port || end.Request.Method != allow.Request.Method ||
		end.RuleSource != allow.RuleSource {
		t.Errorf("record names %s:%d %s %q, want the first row's %s:%d %s %q", end.Request.Host, end.Request.Port, end.Request.Method, end.RuleSource,
			allow.Request.Host, allow.Request.Port, allow.Request.Method, allow.RuleSource)
	}
	if end.Request.Path != "" || end.Refusal != nil || end.Candidate != nil || end.SpanID != end.Call.SpanID {
		t.Errorf("record carries a path, a refusal or a candidate verdict, or a span mismatch: %+v", end)
	}
	if end.Call.Status != http.StatusOK || end.Call.Ending != egress.CallEndingComplete {
		t.Errorf("call = %+v, want 200 complete", end.Call)
	}
	ordered(t, end.Call)
}

// hangUpWriter is a sandbox that has hung up: every write fails.
type hangUpWriter struct{ *httptest.ResponseRecorder }

func (w *hangUpWriter) Write([]byte) (int, error) { return 0, errors.New("client went away") }

func TestCallTrace_EndingAndTimes(t *testing.T) {
	t.Run("a streamed answer read to its end is complete", func(t *testing.T) {
		p, buf, _ := plainTraced(t, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			for _, c := range []string{"data: 1\n\n", "data: 2\n\n"} {
				_, _ = io.WriteString(w, c)
				w.(http.Flusher).Flush()
			}
		})
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, mustProxyReq(t, http.MethodGet, "http://allowed.test/stream"))
		c := oneCall(t, buf)
		if c.Ending != egress.CallEndingComplete || !c.Stream || c.Status != http.StatusOK {
			t.Fatalf("call = %+v, want a complete 200 stream", c)
		}
		ordered(t, c)
	})
	t.Run("a sandbox that hangs up mid-stream is cut", func(t *testing.T) {
		release := make(chan struct{})
		t.Cleanup(func() { close(release) })
		p, buf, _ := plainTraced(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: 1\n\n")
			w.(http.Flusher).Flush()
			select {
			case <-release:
			case <-r.Context().Done():
			}
			_, _ = io.WriteString(w, "data: 2\n\n")
		})
		p.ServeHTTP(&hangUpWriter{ResponseRecorder: httptest.NewRecorder()}, mustProxyReq(t, http.MethodGet, "http://allowed.test/stream"))
		c := oneCall(t, buf)
		if c.Ending != egress.CallEndingCut || !c.Stream {
			t.Fatalf("call = %+v, want a cut stream", c)
		}
		ordered(t, c)
	})
	t.Run("a dial failure after the first send is an error", func(t *testing.T) {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		dead := ln.Addr().String()
		_ = ln.Close()
		p, buf := newTestProxy(t, types.RunPolicySpec{AllowedDomains: []string{"allowed.test"}}, dead, nil, nil)
		traceRun(p)
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, mustProxyReq(t, http.MethodGet, "http://allowed.test/path"))
		if rec.Code != http.StatusBadGateway {
			t.Fatalf("status %d, want 502", rec.Code)
		}
		c := oneCall(t, buf)
		if c.Ending != egress.CallEndingError || c.Status != 0 || c.AnsweredAt != nil || c.SentAt.IsZero() || c.SentAt.After(c.EndedAt) {
			t.Fatalf("call = %+v, want an error with no answer", c)
		}
	})
	t.Run("a redirect the broker withholds is refused", func(t *testing.T) {
		f := newMCPFixture(t, types.RunPolicySpec{}, nil, nil)
		traceRun(f.p)
		f.up.mu.Lock()
		f.up.status, f.up.location = http.StatusFound, "https://elsewhere.test/mcp"
		f.up.mu.Unlock()
		if rec := f.post(t, mcpToken("claude-code"), "github", mcpInit); rec.Code != http.StatusBadGateway {
			t.Fatalf("status %d, want 502 for the withheld redirect", rec.Code)
		}
		c := oneCall(t, f.buf)
		if c.Ending != egress.CallEndingRefused || c.Status != http.StatusFound {
			t.Fatalf("call = %+v, want a refused 302", c)
		}
		ordered(t, c)
	})
}

// h2Recorder serves real HTTP/2 on a conn that negotiated no ALPN, recording each request's headers.
func h2Recorder(rec *recordedHeaders) func(*tls.Conn) {
	//lint:ignore SA1019 net/http's server, like its client, speaks HTTP/2 over TLS only after ALPN selected h2
	srv := &http2.Server{}
	return func(tc *tls.Conn) {
		//lint:ignore SA1019 see above
		srv.ServeConn(tc, &http2.ServeConnOpts{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			rec.add(r.Header)
			_, _ = io.WriteString(w, "ok")
		})})
	}
}

func TestCallTrace_RetriesShareTheSpan(t *testing.T) {
	t.Run("HTTP/2 fallback", func(t *testing.T) {
		rec := &recordedHeaders{}
		peer := startTunnel(t, startTLSPeer(t, noALPNConfig(t), h2Recorder(rec)))
		p, buf := newH2TestProxy(t, peer, awsHost)
		traceRun(p)
		rr := httptest.NewRecorder()
		p.serveMITMRequest(rr, httptest.NewRequest(http.MethodGet, "https://"+awsHost+"/federation/credentials", nil), awsHost, 443)
		if rr.Code != http.StatusOK || rr.Body.String() != "ok" {
			t.Fatalf("status %d body %q", rr.Code, rr.Body.String())
		}
		tp := rec.only(t, 1)[0].Get("Traceparent")
		c := oneCall(t, buf)
		if c.SpanID == "" || parentOf(tp) != c.SpanID || c.Status != http.StatusOK || c.Ending != egress.CallEndingComplete {
			t.Fatalf("upstream parent-id %q, call = %+v; want one span carrying the answer that was relayed", parentOf(tp), c)
		}
	})
	t.Run("Azure DevOps credential heal", func(t *testing.T) {
		h := newReresolveHarness(t, adoscope.CapProjectRead, adoscope.CapCodeRead, adoscope.CapWorkRead)
		traceRun(h.p)
		h.front.setRefuse(refuseToken(h.old.value, http.StatusUnauthorized))
		if rec := h.do(t, http.MethodGet, projectsGET, "", sandboxADOHeaders()); rec.Code != http.StatusOK {
			t.Fatalf("status %d, want 200 after the retry", rec.Code)
		}
		sends := h.front.requests("/_apis/projects")
		if len(sends) != 2 || sends[0].traceparent == "" || sends[0].traceparent != sends[1].traceparent {
			t.Fatalf("the two sends carried %+v, want one traceparent twice", sends)
		}
		c := oneCall(t, bytes.NewBufferString(h.log()))
		if c.SpanID != parentOf(sends[0].traceparent) || c.Status != http.StatusOK || c.Ending != egress.CallEndingComplete {
			t.Fatalf("call = %+v, want the one span and the second answer's 200", c)
		}
		ordered(t, c)
	})
}

func TestCallTrace_UpgradeSpansTheConnection(t *testing.T) {
	// No lane forwards an upgrade (hop_headers.go drops Upgrade, and the kube door refuses it), so the 101 is driven
	// through the send every brokered lane shares.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		c, brw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		defer c.Close()
		_, _ = io.WriteString(brw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n")
		_ = brw.Flush()
		_, _ = io.Copy(c, brw)
	}))
	t.Cleanup(srv.Close)
	p, buf := newTestProxy(t, types.RunPolicySpec{AllowedDomains: []string{"allowed.test"}}, upstreamAddr(srv), nil, nil)
	traceRun(p)
	req, err := http.NewRequestWithContext(context.WithValue(t.Context(), vettedIPKey{}, "93.184.216.34:80"), http.MethodGet, "http://allowed.test/ws", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Connection", "Upgrade")
	req.Header.Set("Upgrade", "websocket")
	req, end := p.beginCall(req)
	resp, err := p.roundTripUpstream(req)
	if err != nil {
		t.Fatal(err)
	}
	rwc, ok := resp.Body.(io.ReadWriteCloser)
	if !ok || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("status %d body %T, want a 101 whose body is still a ReadWriteCloser", resp.StatusCode, resp.Body)
	}
	if _, err := io.WriteString(rwc, "ping"); err != nil {
		t.Fatal(err)
	}
	echo := make([]byte, 4)
	if _, err := io.ReadFull(rwc, echo); err != nil || string(echo) != "ping" {
		t.Fatalf("echo %q err %v", echo, err)
	}
	time.Sleep(20 * time.Millisecond)
	_ = rwc.Close()
	closedAt := time.Now()
	end()
	c := oneCall(t, buf)
	if c.Ending != egress.CallEndingComplete || c.Status != http.StatusSwitchingProtocols || c.EndedAt.Before(closedAt) ||
		c.AnsweredAt == nil || !c.AnsweredAt.Before(closedAt) {
		t.Fatalf("call = %+v, want a complete 101 that ends after the connection closed (%s)", c, closedAt)
	}
}

func TestCallTrace_MeteredCallCarriesModelAndUsage(t *testing.T) {
	up := newUsageUpstream(t, true)
	buf := &bytes.Buffer{}
	opts := Options{MITMLLM: true, RunID: uuid.New(), CA: fakeCA(t), Resolver: publicResolver{},
		Dial: redirectDial(upstreamAddr(up.srv)), TLSClientConfig: testInsecureTLSConfig,
		Sink:     &decisionSink{out: buf, ch: make(chan queuedDecision, 64)},
		Injector: staticInj(map[string]injectedHeader{anthropicHost: {name: "X-Api-Key", value: "CREDMARKER"}}),
		Policy:   CompilePolicy(types.RunPolicySpec{AllowedDomains: []string{anthropicHost}})}
	p := traceRun(newProxy(opts))
	p.allowedModels = compileAllowedModels(&[]string{"claude-x"}, nil) // the gate holds the body, so the meter reads the model from it
	req := mustLocalReq(t, http.MethodPost, llmAnthropicPrefix+"v1/messages", strings.NewReader(`{"model":"claude-x","messages":[]}`))
	req.Header.Set("Authorization", "Bearer SANDBOXAUTH")
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d body %s", rec.Code, rec.Body)
	}
	c := oneCall(t, buf)
	if c.RequestModel != "claude-x" || c.Usage == nil || c.Usage.State != "counted" || c.Usage.Input != 11 || c.Usage.Output != 7 || c.Usage.CacheRead != 3 {
		t.Fatalf("call = %+v usage %+v, want the request model and the counted usage", c, c.Usage)
	}
	for _, d := range usageRows(t, buf) {
		if d.SpanID != "" {
			t.Fatalf("the usage row carries span_id %q", d.SpanID)
		}
	}
	if len(usageRows(t, buf)) != 1 {
		t.Fatalf("want one usage row: %s", buf.String())
	}
	for _, marker := range []string{"CREDMARKER", "SANDBOXAUTH"} {
		if strings.Contains(buf.String(), marker) {
			t.Fatalf("%s reached a record: %s", marker, buf.String())
		}
	}
}

func TestCallTrace_MCPToolNamed(t *testing.T) {
	for _, c := range []struct {
		name, body, want string
	}{
		{"single tools/call", mcpCall(1, "search"), "search"},
		{"batch of two", "[" + mcpCall(1, "search") + "," + mcpCall(2, "fetch") + "]", ""},
		{"tools/list", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, ""},
	} {
		for _, key := range []string{"docs", "github"} {
			t.Run(key+" "+c.name, func(t *testing.T) {
				f := newMCPFixture(t, types.RunPolicySpec{}, nil, nil)
				traceRun(f.p)
				if rec := f.post(t, mcpToken("claude-code"), key, c.body); rec.Code != http.StatusOK {
					t.Fatalf("status %d", rec.Code)
				}
				if got := oneCall(t, f.buf).Tool; got != c.want {
					t.Fatalf("tool %q, want %q", got, c.want)
				}
			})
		}
	}
}

// The call record's tool is cut at the producer to the sink's 256-byte field limit (the record is refused whole above
// it), on a rune boundary; the call goes upstream under its real name.
func TestCallTrace_OversizedToolNameKeepsTheRecordValid(t *testing.T) {
	const limit = 256
	long := strings.Repeat("é", 300)
	for _, key := range []string{"docs", "github"} {
		t.Run(key, func(t *testing.T) {
			f := newMCPFixture(t, types.RunPolicySpec{}, nil, nil)
			traceRun(f.p)
			if rec := f.post(t, mcpToken("claude-code"), key, mcpCall(1, long)); rec.Code != http.StatusOK {
				t.Fatalf("status %d", rec.Code)
			}
			got := oneCall(t, f.buf).Tool
			if len(got) == 0 || len(got) > limit || !utf8.ValidString(got) || !strings.HasPrefix(long, got) {
				t.Fatalf("tool %q (%d bytes), want a valid prefix of at most %d bytes", got, len(got), limit)
			}
			up := map[string]*mcpUpstream{"docs": f.relay, "github": f.up}[key]
			up.mu.Lock()
			defer up.mu.Unlock()
			if !strings.Contains(string(up.body), long) {
				t.Fatalf("the upstream did not get the real tool name: %.80s", up.body)
			}
		})
	}
}

func TestCallTrace_MCPRelayStamped(t *testing.T) {
	f := newMCPFixture(t, types.RunPolicySpec{}, nil, nil)
	traceRun(f.p)
	if rec := f.post(t, mcpToken("claude-code"), "docs", mcpCall(1, "search")); rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	f.relay.mu.Lock()
	tp := f.relay.hdr.Get("Traceparent")
	f.relay.mu.Unlock()
	c := oneCall(t, f.buf)
	if c.Context != egress.CallContextRun || tp != "00-"+traceTestID+"-"+c.SpanID+"-01" {
		t.Fatalf("relay got traceparent %q, call = %+v; want the proxy's naming the call's span", tp, c)
	}
}

func TestCallTrace_ViaOrgBrokerStamped(t *testing.T) {
	f := newViaOrgFixture(t, nil, func(c *Config) { c.Trace = &TraceConfig{TraceID: traceTestID} })
	w := httptest.NewRecorder()
	f.engine.ServeBroker(w, mustLocalReq(t, http.MethodGet, "/wardyn/gh/octocat/hello-world.git/info/refs?service=git-upload-pack", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status %d body %s", w.Code, w.Body)
	}
	hits, hdr, _ := f.up.seen()
	tp := hdr.Get("Traceparent")
	if hits != 1 || parentOf(tp) == "" || tp != "00-"+traceTestID+"-"+parentOf(tp)+"-01" {
		t.Fatalf("the forge saw %d requests with traceparent %q, want the proxy's", hits, tp)
	}
	if posted := f.decisions(t); !strings.Contains(posted, `"decision":"call.end"`) || !strings.Contains(posted, parentOf(tp)) {
		t.Fatalf("the engine's records lack the call: %s", posted)
	}
}

func TestCallTrace_TunnelRequestsGetTheirOwnSpans(t *testing.T) {
	rec := &recordedHeaders{}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.add(r.Header)
		_, _ = io.Copy(io.Discard, r.Body)
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(srv.Close)
	p, buf, caPEM := mitmProxy(t, "alert", srv)
	traceRun(p)
	proxySrv := httptest.NewServer(p)
	defer proxySrv.Close()
	conn := agentMITMConn(t, proxySrv.URL, caPEM)
	defer conn.Close()
	br := bufio.NewReader(conn)
	for range 2 {
		req, _ := http.NewRequest(http.MethodPost, "https://"+anthropicHost+"/v1/messages", strings.NewReader(anthropicMessagesBody("hi")))
		req.Header.Set("Content-Type", "application/json")
		if err := req.Write(conn); err != nil {
			t.Fatal(err)
		}
		resp, err := http.ReadResponse(br, req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
	}
	_ = conn.Close()
	var calls []*egress.CallEnd
	deadline := time.Now().Add(5 * time.Second)
	for len(calls) < 2 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
		p.sink.outMu.Lock()
		calls = callEnds(t, bytes.NewBufferString(buf.String()))
		p.sink.outMu.Unlock()
	}
	seen := rec.only(t, 2)
	if len(calls) != 2 || calls[0].SpanID == calls[1].SpanID {
		t.Fatalf("calls %+v, want two with different span ids", calls)
	}
	got := map[string]bool{parentOf(seen[0].Get("Traceparent")): true, parentOf(seen[1].Get("Traceparent")): true}
	if len(got) != 2 || !got[calls[0].SpanID] || !got[calls[1].SpanID] {
		t.Fatalf("upstream parent ids %v, want the two spans %s %s", got, calls[0].SpanID, calls[1].SpanID)
	}
}

func TestCallTrace_ProxyOwnSendNotStamped(t *testing.T) {
	var mu sync.Mutex
	var seen []http.Header
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Clone())
		mu.Unlock()
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(up.Close)
	p, buf := newTestProxy(t, types.RunPolicySpec{AllowedDomains: []string{"allowed.test"}}, upstreamAddr(up), nil, nil)
	traceRun(p)
	// The request is made under a sandbox request's holder, as a hand-back send is made under its request's context.
	req, end := p.beginCall(mustProxyReq(t, http.MethodGet, "http://allowed.test/path"))
	// The caller's span is prepared and not yet sent when the proxy sends for itself.
	callOf(req.Context()).Prepare("aaaaaaaaaaaaaaaa", egress.CallContextRun)
	ctx := context.WithValue(withProxyOwnSend(req.Context()), vettedIPKey{}, "93.184.216.34:80")
	out, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://allowed.test/token", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := p.roundTripUpstream(out)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	end()
	mu.Lock()
	defer mu.Unlock()
	if _, ok := callOf(req.Context()).End(p.runID, false, time.Now()); ok {
		t.Fatal("a proxy-owned send marked the caller's prepared holder as sent")
	}
	if len(seen) != 1 || seen[0].Get("Traceparent") != "" || strings.Contains(buf.String(), `"call.end"`) {
		t.Fatalf("own send carried traceparent %v, records %s; want none", seen, buf.String())
	}
}

func TestCallTrace_SpoolSinksGetNoTraceFields(t *testing.T) {
	const tp = "garbage"
	t.Run("local spool", func(t *testing.T) {
		p, buf, rec := plainTraced(t, nil)
		sink, err := newLocalDecisionSink(filepath.Join(t.TempDir(), "spool"), p.runID, buf)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = sink.close(context.Background()) })
		p.sink = sink
		plainGet(t, p, http.Header{"Traceparent": {tp}, "Tracestate": {"vendor=STATEMARKER"}})
		got := rec.only(t, 1)[0]
		if got.Get("Traceparent") != tp || got.Get("Tracestate") != "vendor=STATEMARKER" {
			t.Fatalf("headers changed on a spool sink: %v", got)
		}
		if strings.Contains(buf.String(), `"span_id"`) || strings.Contains(buf.String(), "call.end") || buf.Len() == 0 {
			t.Fatalf("the spool sink's records carry trace fields, or none were written: %s", buf.String())
		}
	})
	t.Run("remote sink", func(t *testing.T) {
		p, _, rec := plainTraced(t, nil)
		p.sink = &decisionSink{remote: &remoteSink{}}
		req, end := p.beginCall(mustProxyReq(t, http.MethodGet, "http://allowed.test/path"))
		end()
		if callOf(req.Context()) != nil {
			t.Fatal("a remote sink got a call holder")
		}
		out, _ := http.NewRequestWithContext(context.WithValue(t.Context(), vettedIPKey{}, "93.184.216.34:80"), http.MethodGet, "http://allowed.test/path", nil)
		out.Header.Set("Traceparent", tp)
		resp, err := p.roundTripUpstream(out)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if got := rec.only(t, 1)[0].Get("Traceparent"); got != tp {
			t.Fatalf("traceparent %q, want %q as sent", got, tp)
		}
	})
}

func TestCallTrace_FailedLocalSignNoCallEnd(t *testing.T) {
	h := newSigV4Harness(t)
	traceRun(h.p)
	req := sandboxRequest(t, "POST", sigv4Bedrock, "/model/m/converse", `{}`, nil, "", "bedrock", "us-east-1", "")
	r, end := h.p.beginCall(req)
	rec := httptest.NewRecorder()
	h.p.forwardAPIDoor(rec, r, sigv4Bedrock, 443, apiDoor{allow: ruleSourceAWSSigV4, denied: ruleSourceAWSSigV4Refused, mintFailed: "aws re-signing",
		upstream: "aws", sign: func(*http.Request) error { return errors.New("role credentials expired") }})
	end()
	if rec.Code != http.StatusBadGateway || len(h.arrivals()) != 0 {
		t.Fatalf("status %d, AWS saw %d requests; want a refusal that sent nothing", rec.Code, len(h.arrivals()))
	}
	log := h.log()
	if strings.Contains(log, "call.end") || strings.Contains(log, `"span_id"`) {
		t.Fatalf("a request never sent left span data: %s", log)
	}
	if !strings.Contains(log, ruleSourceAWSSigV4Refused) {
		t.Fatalf("no deny row: %s", log)
	}
}

// signedHeadersOf is the SignedHeaders list of a SigV4 Authorization.
func signedHeadersOf(auth string) string {
	_, rest, _ := strings.Cut(auth, "SignedHeaders=")
	list, _, _ := strings.Cut(rest, ",")
	return strings.ReplaceAll(list, ";x-amz-security-token", "") // the re-sign adds the role's session token

}

func TestCallTrace_ProxySigV4CoversFinalHeader(t *testing.T) {
	send := func(t *testing.T, traced bool, tp string) (sigv4Arrival, string, *sigv4Harness) {
		t.Helper()
		h := newSigV4Harness(t)
		if traced {
			traceRun(h.p)
		}
		hdr := map[string]string{"Content-Type": "application/json"}
		if tp != "" {
			hdr["Traceparent"] = tp
		}
		req := sandboxRequest(t, "POST", sigv4Bedrock, "/model/m/converse", `{}`, hdr, "", "bedrock", "us-east-1", "")
		sandboxSigned := signedHeadersOf(req.Header.Get("Authorization"))
		rec := h.send(t, req, sigv4Bedrock)
		return h.mustReSign(t, rec, "bedrock"), sandboxSigned, h
	}
	t.Run("malformed traceparent the sandbox signed", func(t *testing.T) {
		a, sandboxSigned, h := send(t, true, "garbage")
		tp := a.header.Get("Traceparent")
		if tp == "garbage" || tp != "00-"+traceTestID+"-"+parentOf(tp)+"-01" || !strings.Contains(signedHeadersOf(a.header.Get("Authorization")), "traceparent") {
			t.Fatalf("AWS saw traceparent %q signed %q, want the proxy's, signed", tp, signedHeadersOf(a.header.Get("Authorization")))
		}
		if signedHeadersOf(a.header.Get("Authorization")) != sandboxSigned {
			t.Fatalf("SignedHeaders %q, want what the sandbox listed (%q)", signedHeadersOf(a.header.Get("Authorization")), sandboxSigned)
		}
		if c := oneCall(t, bytes.NewBufferString(h.log())); c.Context != egress.CallContextMalformed || c.SpanID != parentOf(tp) {
			t.Fatalf("call = %+v", c)
		}
	})
	t.Run("no sandbox traceparent", func(t *testing.T) {
		a, sandboxSigned, h := send(t, true, "")
		tp := a.header.Get("Traceparent")
		if tp != "00-"+traceTestID+"-"+parentOf(tp)+"-01" || parentOf(tp) == "" {
			t.Fatalf("AWS saw traceparent %q, want the proxy's", tp)
		}
		if got := signedHeadersOf(a.header.Get("Authorization")); got != sandboxSigned {
			t.Fatalf("SignedHeaders %q, want what the sandbox listed (%q)", got, sandboxSigned)
		}
		if c := oneCall(t, bytes.NewBufferString(h.log())); c.Context != egress.CallContextRun || c.SpanID != parentOf(tp) {
			t.Fatalf("call = %+v", c)
		}
	})
	t.Run("untraced", func(t *testing.T) {
		// mustReSign has recomputed the signature over what arrived with the signer's own inputs, so the untraced
		// request signs exactly as the base code signs it.
		a, sandboxSigned, h := send(t, false, "garbage")
		if a.header.Get("Traceparent") != "garbage" || signedHeadersOf(a.header.Get("Authorization")) != sandboxSigned {
			t.Fatalf("AWS saw traceparent %q signed %q, want the sandbox's own as sent", a.header.Get("Traceparent"), signedHeadersOf(a.header.Get("Authorization")))
		}
		if log := h.log(); strings.Contains(log, "call.end") || strings.Contains(log, `"span_id"`) {
			t.Fatalf("an untraced run wrote span data: %s", log)
		}
	})
}

// capturingRT records each request's traceparent and sends on next.
type capturingRT struct {
	next http.RoundTripper
	rec  *recordedHeaders
}

func (c *capturingRT) RoundTrip(r *http.Request) (*http.Response, error) {
	c.rec.add(r.Header)
	return c.next.RoundTrip(r)
}

func TestCallTrace_KubeDoorSpan(t *testing.T) {
	t.Run("own transport", func(t *testing.T) {
		h := newKubeHarness(t, kubeOpts{caPEM: true})
		traceRun(h.p)
		rec := &recordedHeaders{}
		h.p.kube.rt = &capturingRT{next: h.p.kube.rt, rec: rec}
		if r := h.tunnel(t, http.MethodGet, "/api/v1/namespaces/team-a/pods"); r.Code != http.StatusOK {
			t.Fatalf("status %d body %s", r.Code, r.Body)
		}
		tp := rec.only(t, 1)[0].Get("Traceparent")
		c := oneCall(t, bytes.NewBufferString(h.log()))
		if c.SpanID == "" || parentOf(tp) != c.SpanID || c.Status != http.StatusOK || c.Ending != egress.CallEndingComplete {
			t.Fatalf("upstream traceparent %q, call = %+v; want a stamped, answered span", tp, c)
		}
		ordered(t, c)
	})
	t.Run("exact transport missing", func(t *testing.T) {
		up := newHXSUpstream(t)
		d := &hxsDialer{addr: up.srv.Listener.Addr().String()}
		p, _ := hxsProxy(t, d.dial)
		traceRun(p)
		req := hxsReq(t, http.MethodPost, "http://"+hrHost+hxPath, strings.NewReader("abc"))
		req, end := p.beginCall(req)
		rt := &hxsCountRT{}
		_, err := p.sendAPIDoor(apiDoor{rt: rt}, req)
		if !errors.Is(err, errExactNoTransport) {
			t.Fatalf("err %v, want errExactNoTransport", err)
		}
		hxsSlotsBack(t, p)
		if _, ok := callOf(req.Context()).End(p.runID, false, time.Now()); ok || rt.n.Load() != 0 {
			t.Fatalf("a send that never happened left a call record (sent %d)", rt.n.Load())
		}
		end()
	})
}

func TestCallTrace_ControlPlaneHopIsNotACall(t *testing.T) {
	var mu sync.Mutex
	var seen []http.Header
	cp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen = append(seen, r.Header.Clone())
		mu.Unlock()
		_, _ = io.Copy(io.Discard, r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(cp.Close)
	p, buf := newLocalRouteProxy(t, "http://wardynd.test:8080/CPMARKER", "RUNTOK", upstreamAddr(cp), nil, nil)
	traceRun(p)
	runID := uuid.New()
	req := mustLocalReq(t, http.MethodPut, routeRecordings+runID.String(), strings.NewReader("recording"))
	req.Header.Set("Traceparent", "garbage")
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	mu.Lock()
	n := len(seen)
	mu.Unlock()
	if n == 0 {
		t.Fatalf("the upload never reached the control plane (status %d)", rec.Code)
	}
	if strings.Contains(buf.String(), `"span_id"`) || strings.Contains(buf.String(), "call.end") {
		t.Fatalf("a control-plane hop was recorded as a call: %s", buf.String())
	}
}

func TestCallTrace_NoPrivateRouteOrCredentialInRecords(t *testing.T) {
	markers := []string{"CREDMARKER", "SANDBOXAUTH", "CPMARKER"}
	check := func(t *testing.T, buf *bytes.Buffer) {
		t.Helper()
		for _, m := range markers {
			if strings.Contains(buf.String(), m) {
				t.Fatalf("%s appears in a queued record: %s", m, buf.String())
			}
		}
		for _, c := range traceRecords(t, buf) {
			if c.Decision == egress.CallEnded && c.Request.Path != "" {
				t.Fatalf("a call record carries a path: %+v", c.Request)
			}
		}
	}
	t.Run("MCP relay", func(t *testing.T) {
		for name, route := range map[string]func(string) string{
			"answered":     nil,
			"dial refused": func(string) string { return "127.0.0.1:1" },
		} {
			t.Run(name, func(t *testing.T) {
				f := newMCPFixture(t, types.RunPolicySpec{}, nil, nil)
				traceRun(f.p)
				if route != nil {
					f.mu.Lock()
					f.route = route
					f.mu.Unlock()
				}
				_ = f.post(t, mcpToken("claude-code"), "docs", mcpCall(1, "search"), "Authorization", "Bearer SANDBOXAUTH")
				check(t, f.buf)
				if strings.Contains(f.buf.String(), mcpRelayToken) {
					t.Fatalf("the relay token is in a record: %s", f.buf.String())
				}
			})
		}
	})
	t.Run("injected key, answered and reset", func(t *testing.T) {
		for name, answer := range map[string]http.HandlerFunc{
			"answered": nil,
			"reset": func(w http.ResponseWriter, _ *http.Request) {
				c, _, _ := w.(http.Hijacker).Hijack()
				_ = c.Close()
			},
		} {
			t.Run(name, func(t *testing.T) {
				up, _ := recordingUpstream(t, answer)
				buf := &bytes.Buffer{}
				p := traceRun(newProxy(Options{RunID: uuid.New(), CA: fakeCA(t), Resolver: publicResolver{}, MITMLLM: true,
					Dial: redirectDial(upstreamAddr(up)), Sink: &decisionSink{out: buf, ch: make(chan queuedDecision, 64)},
					Injector: staticInj(map[string]injectedHeader{"allowed.test": {name: "X-Api-Key", value: "CREDMARKER"}}),
					Policy:   CompilePolicy(types.RunPolicySpec{AllowedDomains: []string{"allowed.test"}})}))
				req := mustProxyReq(t, http.MethodGet, "http://allowed.test/CPMARKER")
				req.Header.Set("Authorization", "Bearer SANDBOXAUTH")
				p.ServeHTTP(httptest.NewRecorder(), req)
				// The sandbox's own path is the row's, never the call record's.
				for _, d := range traceRecords(t, buf) {
					if d.Decision == egress.CallEnded && strings.Contains(d.Request.Path+d.Request.Host, "CPMARKER") {
						t.Fatalf("the call record names the path: %+v", d.Request)
					}
				}
				for _, m := range []string{"CREDMARKER", "SANDBOXAUTH"} {
					if strings.Contains(buf.String(), m) {
						t.Fatalf("%s appears in a record: %s", m, buf.String())
					}
				}
			})
		}
	})
}
