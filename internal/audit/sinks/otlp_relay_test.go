// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package sinks

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"
)

const relayText = "COLLECTORTEXT"

// relaySent is how many spans the test exports claim to hold.
const relaySent = 10

func relayReq() CheckedSpans { return CheckedSpans{Body: []byte("checked-bytes"), Spans: relaySent} }

func relaySink(t *testing.T, endpoint string, edit func(*OTLPConfig)) *OTLPSink {
	t.Helper()
	cfg := OTLPConfig{Endpoint: endpoint, Traces: true, SandboxTraces: true, Timeout: "2s"}
	if edit != nil {
		edit(&cfg)
	}
	s, err := NewOTLPSink(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func relayPartial(rejected int64, msg string) []byte {
	b, _ := proto.Marshal(&coltracepb.ExportTraceServiceResponse{
		PartialSuccess: &coltracepb.ExportTracePartialSuccess{RejectedSpans: rejected, ErrorMessage: msg},
	})
	return b
}

func relayAnswer(t *testing.T, b []byte) *coltracepb.ExportTracePartialSuccess {
	t.Helper()
	var msg coltracepb.ExportTraceServiceResponse
	if err := proto.Unmarshal(b, &msg); err != nil {
		t.Fatalf("answer is not an ExportTraceServiceResponse: %v", err)
	}
	return msg.GetPartialSuccess()
}

func TestOTLPRelay_PostsOnlyGivenBody(t *testing.T) {
	var got struct {
		path, ct, auth, tenant string
		body                   []byte
		names                  []string
	}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got.path, got.ct = r.URL.Path, r.Header.Get("Content-Type")
		got.auth, got.tenant = r.Header.Get("Authorization"), r.Header.Get("X-Tenant")
		got.body, _ = io.ReadAll(r.Body)
		for name := range r.Header {
			got.names = append(got.names, name)
		}
	}))
	defer srv.Close()
	s := relaySink(t, srv.URL, func(c *OTLPConfig) {
		c.BearerToken = "tok-123"
		c.Headers = map[string]string{"X-Tenant": "acme"}
	})
	s.client.Transport = srv.Client().Transport
	res, err := s.RelayTraces(context.Background(), relayReq())
	if err != nil || res.Outcome != RelayAccepted || res.Unread || res.Rejected != 0 {
		t.Fatalf("res = %+v, err = %v, want a clean accept", res, err)
	}
	if got.path != "/v1/traces" || got.ct != "application/x-protobuf" || got.auth != "Bearer tok-123" || got.tenant != "acme" {
		t.Errorf("request = %+v, want /v1/traces, protobuf, the bearer and the configured header", got)
	}
	if !bytes.Equal(got.body, relayReq().Body) {
		t.Errorf("body = %q, want the given bytes unchanged", got.body)
	}
	allowed := map[string]bool{"Content-Type": true, "Authorization": true, "X-Tenant": true, "User-Agent": true, "Content-Length": true, "Accept-Encoding": true}
	for _, n := range got.names {
		if !allowed[n] {
			t.Errorf("header %q reached the collector; Wardyn sets only the configured ones", n)
		}
	}
}

func TestOTLPRelay_Outcomes(t *testing.T) {
	var elsewhere atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/other" {
			elsewhere.Add(1)
			return
		}
		if r.URL.Path != "/v1/traces" {
			http.NotFound(w, r)
			return
		}
		code, _ := strconv.Atoi(r.Header.Get("X-Want"))
		if code == 307 || code == 308 {
			http.Redirect(w, r, "/other", code)
			return
		}
		w.WriteHeader(code)
	}))
	defer srv.Close()
	tests := []struct {
		status string
		want   RelayOutcome
	}{
		{"200", RelayAccepted}, {"202", RelayAccepted},
		{"429", RelayRetry}, {"502", RelayRetry}, {"503", RelayRetry}, {"504", RelayRetry},
		{"400", RelayRefused}, {"401", RelayRefused}, {"404", RelayRefused}, {"413", RelayRefused}, {"500", RelayRefused},
		{"307", RelayRefused}, {"308", RelayRefused},
	}
	for _, tc := range tests {
		t.Run(tc.status, func(t *testing.T) {
			s := relaySink(t, srv.URL, func(c *OTLPConfig) { c.Headers = map[string]string{"X-Want": tc.status} })
			res, err := s.RelayTraces(context.Background(), relayReq())
			if err != nil {
				t.Fatalf("err = %v, want none for an answered request", err)
			}
			if res.Outcome != tc.want {
				t.Errorf("outcome = %d, want %d", res.Outcome, tc.want)
			}
		})
	}
	if n := elsewhere.Load(); n != 0 {
		t.Errorf("a redirect target got %d requests, want 0", n)
	}

	t.Run("refused dial", func(t *testing.T) {
		dead := httptest.NewServer(http.NotFoundHandler())
		url := dead.URL
		dead.Close()
		res, err := relaySink(t, url, nil).RelayTraces(context.Background(), relayReq())
		if err == nil || res.Outcome != RelayRetry {
			t.Errorf("res = %+v, err = %v, want RelayRetry with an error", res, err)
		}
	})
	t.Run("timeout", func(t *testing.T) {
		release := make(chan struct{})
		slow := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
		defer slow.Close()
		defer close(release)
		s := relaySink(t, slow.URL, func(c *OTLPConfig) { c.Timeout = "150ms" })
		res, err := s.RelayTraces(context.Background(), relayReq())
		if err == nil || res.Outcome != RelayRetry {
			t.Errorf("res = %+v, err = %v, want RelayRetry with an error", res, err)
		}
	})
	t.Run("nil sink", func(t *testing.T) {
		var s *OTLPSink
		res, err := s.RelayTraces(context.Background(), relayReq())
		if err == nil || res.Outcome != RelayRefused {
			t.Errorf("res = %+v, err = %v, want RelayRefused with an error", res, err)
		}
	})
}

func TestOTLPRelay_AnswerBounded(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-protobuf")
		chunk := bytes.Repeat([]byte("x"), 1024)
		for r.Context().Err() == nil {
			if _, err := w.Write(chunk); err != nil {
				return
			}
			w.(http.Flusher).Flush()
		}
	}))
	defer srv.Close()
	s := relaySink(t, srv.URL, func(c *OTLPConfig) { c.Timeout = "10s" })
	start := time.Now()
	res, err := s.RelayTraces(context.Background(), relayReq())
	if err != nil || res.Outcome != RelayAccepted || !res.Unread {
		t.Fatalf("res = %+v, err = %v, want accepted and Unread", res, err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("took %s on an endless answer, want well under the 10s client timeout", d)
	}
}

// relayServe answers every request with status 200, the given content type and body.
func relayServe(t *testing.T, contentType string, body []byte) *OTLPSink {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if contentType != "" {
			w.Header().Set("Content-Type", contentType)
		}
		_, _ = w.Write(body)
	}))
	t.Cleanup(srv.Close)
	return relaySink(t, srv.URL, nil)
}

const warnUnread = "wardyn: the collector took the export, but its answer could not be read, so some spans may have been rejected"
const warnCollector = "wardyn: the collector took every span and returned a warning, which Wardyn does not pass on"

func TestOTLPRelay_PartialSuccess(t *testing.T) {
	const pb = "application/x-protobuf"
	tests := []struct {
		name, ctype string
		body        []byte
		want        RelayResult
		wantRej     int64
		wantMsg     string // "" is an empty answer
	}{
		{"empty 200", "", nil, RelayResult{Outcome: RelayAccepted}, 0, ""},
		{"rejected 3", pb, relayPartial(3, relayText), RelayResult{Outcome: RelayAccepted, Rejected: 3}, 3, "wardyn: the collector rejected 3 of 10 spans"},
		{"rejected 11", pb, relayPartial(11, ""), RelayResult{Outcome: RelayAccepted, Unread: true}, 0, warnUnread},
		{"rejected -1", pb, relayPartial(-1, ""), RelayResult{Outcome: RelayAccepted, Unread: true}, 0, warnUnread},
		{"not protobuf", pb, []byte(`{"partialSuccess":{}}`), RelayResult{Outcome: RelayAccepted, Unread: true}, 0, warnUnread},
		{"json content type", "application/json", relayPartial(3, ""), RelayResult{Outcome: RelayAccepted, Unread: true}, 0, warnUnread},
		{"over 64 KiB", pb, relayPartial(0, strings.Repeat("a", 64<<10+1)), RelayResult{Outcome: RelayAccepted, Unread: true}, 0, warnUnread},
		{"warning with none rejected", pb, relayPartial(0, relayText), RelayResult{Outcome: RelayAccepted, Warned: true}, 0, warnCollector},
		{"none rejected, no message", pb, relayPartial(0, ""), RelayResult{Outcome: RelayAccepted}, 0, ""},
		{"charset parameter", pb + "; charset=binary", relayPartial(2, ""), RelayResult{Outcome: RelayAccepted, Rejected: 2}, 2, "wardyn: the collector rejected 2 of 10 spans"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res, err := relayServe(t, tc.ctype, tc.body).RelayTraces(context.Background(), relayReq())
			if err != nil {
				t.Fatal(err)
			}
			if res != tc.want {
				t.Fatalf("res = %+v, want %+v", res, tc.want)
			}
			ans := TraceExportAnswer(res, relaySent)
			if bytes.Contains(ans, []byte(relayText)) {
				t.Errorf("the answer carries the collector's text")
			}
			if tc.wantMsg == "" {
				if len(ans) != 0 {
					t.Errorf("answer = %x, want empty", ans)
				}
				return
			}
			ps := relayAnswer(t, ans)
			if ps.GetRejectedSpans() != tc.wantRej || ps.GetErrorMessage() != tc.wantMsg {
				t.Errorf("answer = %d %q, want %d %q", ps.GetRejectedSpans(), ps.GetErrorMessage(), tc.wantRej, tc.wantMsg)
			}
		})
	}
}

// relayCut serves a 200 that declares 100 bytes and closes after sending sent of them.
func relayCut(t *testing.T, sent []byte) *OTLPSink {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			return
		}
		_, _ = rw.WriteString("HTTP/1.1 200 OK\r\nContent-Type: application/x-protobuf\r\nContent-Length: 100\r\n\r\n")
		_, _ = rw.Write(sent)
		_ = rw.Flush()
		_ = conn.Close()
	}))
	t.Cleanup(srv.Close)
	return relaySink(t, srv.URL, nil)
}

func TestOTLPRelay_ReadErrorIsUnread(t *testing.T) {
	cases := map[string]*OTLPSink{
		"closed after 0 bytes":  relayCut(t, nil),
		"closed after 10 bytes": relayCut(t, relayPartial(3, "abcdefgh")[:10]),
	}
	release := make(chan struct{})
	stall := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.Header().Set("Content-Length", "100")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		<-release
	}))
	defer stall.Close()
	defer close(release)
	cases["stalled past the timeout"] = relaySink(t, stall.URL, func(c *OTLPConfig) { c.Timeout = "300ms" })
	for name, s := range cases {
		t.Run(name, func(t *testing.T) {
			res, err := s.RelayTraces(context.Background(), relayReq())
			if err != nil {
				t.Fatal(err)
			}
			if want := (RelayResult{Outcome: RelayAccepted, Unread: true}); res != want {
				t.Fatalf("res = %+v, want %+v", res, want)
			}
			if ps := relayAnswer(t, TraceExportAnswer(res, relaySent)); ps.GetErrorMessage() != warnUnread || ps.GetRejectedSpans() != 0 {
				t.Errorf("answer = %d %q, want the unread warning", ps.GetRejectedSpans(), ps.GetErrorMessage())
			}
		})
	}
}

func TestTraceExportAnswer_Fresh(t *testing.T) {
	for _, r := range []RelayResult{
		{Outcome: RelayAccepted},
		{Outcome: RelayAccepted, Rejected: 3},
		{Outcome: RelayAccepted, Unread: true},
		{Outcome: RelayAccepted, Warned: true},
	} {
		ps := relayAnswer(t, TraceExportAnswer(r, relaySent))
		if msg := ps.GetErrorMessage(); msg != "" && !strings.HasPrefix(msg, "wardyn: ") {
			t.Errorf("%+v: message %q does not start with \"wardyn: \"", r, msg)
		}
		if r == (RelayResult{Outcome: RelayAccepted}) && ps != nil {
			t.Errorf("a clean accept answered with a partial success %+v", ps)
		}
	}
}

func TestOTLPRelay_ErrorHasNoURL(t *testing.T) {
	dead := httptest.NewServer(http.NotFoundHandler())
	addr := strings.TrimPrefix(dead.URL, "http://")
	dead.Close()
	s := relaySink(t, "http://user:pass@"+addr, nil)
	res, err := s.RelayTraces(context.Background(), relayReq())
	if err == nil || res.Outcome != RelayRetry {
		t.Fatalf("res = %+v, err = %v, want RelayRetry with an error", res, err)
	}
	for _, leak := range []string{"user", "pass", "user:pass"} {
		if strings.Contains(err.Error(), leak) {
			t.Errorf("error %q holds the endpoint's credential %q", err, leak)
		}
	}
}

func TestFanout_TraceRelay(t *testing.T) {
	plain := relaySink(t, "http://c.example", func(c *OTLPConfig) { c.SandboxTraces = false })
	if got := NewFanout(plain).TraceRelay(); got != nil {
		t.Errorf("TraceRelay without sandbox_traces = %v, want nil", got)
	}
	relay := relaySink(t, "http://c.example", nil)
	if got := NewFanout(plain, relay).TraceRelay(); got != relay {
		t.Errorf("TraceRelay with sandbox_traces = %v, want the relaying sink", got)
	}
	var none *Fanout
	if none.TraceRelay() != nil {
		t.Error("TraceRelay on a nil Fanout is not nil")
	}
}

// TestOTLPRelay_MalformedAnswerTextNeverInError: Go's HTTP client puts a malformed status token or header line the
// collector sent into its error; the relay's error, which is logged, keeps none of it.
func TestOTLPRelay_MalformedAnswerTextNeverInError(t *testing.T) {
	const marker = "BADMARKER"
	for name, reply := range map[string]string{
		"status token": "HTTP/1.1 2" + marker + " OK\r\nContent-Length: 0\r\n\r\n",
		"header line":  "HTTP/1.1 200 OK\r\nBad Header " + marker + "\r\n\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = ln.Close() }()
			go func() {
				for {
					c, err := ln.Accept()
					if err != nil {
						return
					}
					_, _ = io.Copy(io.Discard, io.LimitReader(c, 1))
					_, _ = c.Write([]byte(reply))
					_ = c.Close()
				}
			}()
			s := relaySink(t, "http://"+ln.Addr().String(), nil)
			res, err := s.RelayTraces(context.Background(), relayReq())
			if err == nil || res.Outcome != RelayRetry {
				t.Fatalf("outcome %v, err %v, want a retry with an error", res.Outcome, err)
			}
			if strings.Contains(err.Error(), marker) || strings.Contains(fmt.Sprintf("%v %+v %#v", err, err, err), marker) {
				t.Fatalf("the collector's text is in the error: %q", err)
			}
		})
	}
}
