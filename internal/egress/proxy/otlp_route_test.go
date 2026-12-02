// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	coltracepb "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	statuspb "google.golang.org/genproto/googleapis/rpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
)

// plantedRunHeader is a run-identity header a sandbox might send; the route must not pass it on.
const plantedRunHeader = "X-Wardyn-" + "Run-Id"

// otlpStub is a control plane that records the export it is sent and answers as it is told. It counts and records
// only requests to the OTLP export path: anything else, such as the proxy's own run-token renewal, gets a 404.
type otlpStub struct {
	mu     sync.Mutex
	calls  int
	path   string
	body   []byte
	header http.Header
	status int
	hdr    map[string]string
	answer []byte
}

func (s *otlpStub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != otlpControlPlanePath {
		http.NotFound(w, r)
		return
	}
	b, _ := io.ReadAll(r.Body)
	s.mu.Lock()
	s.calls++
	s.path, s.body, s.header = r.URL.Path, b, r.Header.Clone()
	status, hdr, answer := s.status, s.hdr, s.answer
	s.mu.Unlock()
	for k, v := range hdr {
		w.Header().Set(k, v)
	}
	if status == 0 {
		status = http.StatusOK
	}
	w.WriteHeader(status)
	_, _ = w.Write(answer)
}

func (s *otlpStub) seen() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

// otlpRoute is a proxy for the OTLP route in front of stub; export says whether the run may export spans.
func otlpRoute(t *testing.T, stub *otlpStub, export bool) (*Proxy, *bytes.Buffer) {
	t.Helper()
	cp := httptest.NewServer(stub)
	t.Cleanup(cp.Close)
	p, buf := newLocalRouteProxy(t, "http://wardynd.test:8080", "RUNTOK", upstreamAddr(cp), nil, nil)
	p.exportSpans = export
	return p, buf
}

func postOTLP(t *testing.T, p *Proxy, contentType string, body io.Reader, hdr map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := mustLocalReq(t, http.MethodPost, routeOTLPTraces, body)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, req)
	return rec
}

func allDecisions(t *testing.T, buf *bytes.Buffer) []egress.DecisionLog {
	t.Helper()
	var out []egress.DecisionLog
	for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
		if line == "" {
			continue
		}
		var d egress.DecisionLog
		if err := json.Unmarshal([]byte(line), &d); err != nil {
			t.Fatalf("decode decision %q: %v", line, err)
		}
		out = append(out, d)
	}
	return out
}

// otlpStatus decodes a failure the route wrote, and checks it is the protobuf the OTLP/HTTP rules call for.
func otlpStatus(t *testing.T, rec *httptest.ResponseRecorder) *statuspb.Status {
	t.Helper()
	if ct := rec.Header().Get("Content-Type"); ct != "application/x-protobuf" {
		t.Fatalf("Content-Type = %q, want application/x-protobuf", ct)
	}
	st := &statuspb.Status{}
	if err := proto.Unmarshal(rec.Body.Bytes(), st); err != nil {
		t.Fatalf("body is not a google.rpc.Status: %v", err)
	}
	return st
}

// TestOTLPRoute_OffWithoutExportSpans builds the whole server from a config: a run with no trace and a traced run
// with export_spans off get the unknown-route 404; a traced run with it on reaches the OTLP handler, which a wrong
// content type refuses locally (415 and a protobuf Status) without contacting the control plane.
func TestOTLPRoute_OffWithoutExportSpans(t *testing.T) {
	const trace = "0af7651916cd43dd8448eb211c80319c"
	for _, tc := range []struct {
		name, traceJSON string
		served          bool
	}{
		{"no trace", "", false},
		{"traced, export off", `,"trace":{"trace_id":"` + trace + `"}`, false},
		{"traced, export on", `,"trace":{"trace_id":"` + trace + `","export_spans":true}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &otlpStub{}
			cp := httptest.NewServer(stub)
			t.Cleanup(cp.Close)
			cfg, err := LoadConfigBytes(fmt.Appendf(nil, `{"run_id":%q,"control_plane_url":%q,"run_token":"t"%s}`, uuid.New(), cp.URL, tc.traceJSON))
			if err != nil {
				t.Fatal(err)
			}
			noDial := func(context.Context, string, string) (net.Conn, error) {
				return nil, errors.New("no network in this test")
			}
			srv, err := newServer(context.Background(), cfg, cp.Client(), &bytes.Buffer{}, serverHooks{dial: noDial, res: publicResolver{}})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = srv.Shutdown(context.Background()) })
			req := mustLocalReq(t, http.MethodPost, routeOTLPTraces, strings.NewReader("{}"))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			srv.http.Handler.ServeHTTP(rec, req)
			if tc.served {
				if rec.Code != http.StatusUnsupportedMediaType || otlpStatus(t, rec).GetCode() != 3 {
					t.Fatalf("status = %d %q, want the OTLP handler's 415", rec.Code, rec.Body.String())
				}
			} else if rec.Code != http.StatusNotFound || rec.Body.String() != "unknown brokered route\n" {
				t.Fatalf("status = %d %q, want the unknown-route 404", rec.Code, rec.Body.String())
			}
			if stub.seen() != 0 {
				t.Errorf("the control plane saw %d calls, want none", stub.seen())
			}
		})
	}
}

func TestOTLPRoute_ForwardsWithRunToken(t *testing.T) {
	stub := &otlpStub{}
	p, buf := otlpRoute(t, stub, true)
	body := []byte{0x0a, 0x00, 0xff, 0x01, 'o', 'k'}
	rec := postOTLP(t, p, "application/x-protobuf", bytes.NewReader(body), map[string]string{
		"Authorization":  "Bearer SANDBOXTOKEN",
		"Traceparent":    "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01",
		plantedRunHeader: "00000000-0000-0000-0000-000000000000",
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (body %q)", rec.Code, rec.Body.String())
	}
	if stub.path != "/api/v1/internal/otlp/v1/traces" || !bytes.Equal(stub.body, body) {
		t.Fatalf("control plane got %q %x, want the export byte for byte at the internal path", stub.path, stub.body)
	}
	if got := stub.header.Get("Authorization"); got != "Bearer RUNTOK" {
		t.Errorf("Authorization = %q, want the run token", got)
	}
	if got := stub.header.Get("Content-Type"); got != "application/x-protobuf" {
		t.Errorf("Content-Type = %q", got)
	}
	for _, h := range []string{"Traceparent", plantedRunHeader} {
		if v := stub.header.Get(h); v != "" {
			t.Errorf("the sandbox's %s reached the control plane: %q", h, v)
		}
	}
	rows := allDecisions(t, buf)
	if len(rows) != 1 || rows[0].Decision != egress.Allow || rows[0].RuleSource != "brokered:otlp" || rows[0].Cause != "" {
		t.Fatalf("rows = %+v, want one allow brokered:otlp row", rows)
	}
	if egress.CountsAsActivity(rows[0]) {
		t.Error("a span export counts as activity")
	}
}

func TestOTLPRoute_Refusals(t *testing.T) {
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	_, _ = zw.Write([]byte("spans"))
	_ = zw.Close()
	for _, tc := range []struct {
		name, ctype, cause string
		body               []byte
		hdr                map[string]string
		status             int
	}{
		{"gzip", "application/x-protobuf", "otlp_export_encoded", gz.Bytes(), map[string]string{"Content-Encoding": "gzip"}, 415},
		{"json", "application/json", "otlp_export_type", []byte("{}"), nil, 415},
		{"text", "text/plain", "otlp_export_type", []byte("x"), nil, 415},
		{"no type", "", "otlp_export_type", []byte("x"), nil, 415},
		{"too large", "application/x-protobuf", "otlp_export_too_large", make([]byte, maxOTLPExportBytes+1), nil, 413},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &otlpStub{}
			p, buf := otlpRoute(t, stub, true)
			rec := postOTLP(t, p, tc.ctype, bytes.NewReader(tc.body), tc.hdr)
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d", rec.Code, tc.status)
			}
			if st := otlpStatus(t, rec); st.GetCode() != 3 || !strings.HasPrefix(st.GetMessage(), "wardyn: ") {
				t.Errorf("status = %v, want code 3 and a wardyn message", st)
			}
			if stub.seen() != 0 {
				t.Errorf("the control plane saw the refused export")
			}
			rows := allDecisions(t, buf)
			if len(rows) != 1 || rows[0].Decision != egress.Deny || rows[0].RuleSource != "brokered:otlp" || rows[0].Cause != tc.cause {
				t.Fatalf("rows = %+v, want one deny brokered:otlp row with cause %q", rows, tc.cause)
			}
		})
	}
}

func TestOTLPRoute_AtTheCapIsForwarded(t *testing.T) {
	stub := &otlpStub{}
	p, _ := otlpRoute(t, stub, true)
	rec := postOTLP(t, p, "application/x-protobuf; charset=binary", bytes.NewReader(make([]byte, maxOTLPExportBytes)), nil)
	if rec.Code != http.StatusOK || len(stub.body) != maxOTLPExportBytes {
		t.Fatalf("status = %d, forwarded %d bytes, want 200 and the whole export", rec.Code, len(stub.body))
	}
}

func TestOTLPRoute_FailureIsProtobufStatus(t *testing.T) {
	stub := &otlpStub{
		status: http.StatusServiceUnavailable,
		hdr:    map[string]string{"Retry-After": "5", "X-Planted": "x", "Content-Type": "application/json"},
		answer: []byte(`{"reason":"otlp_collector_unavailable","error":"The collector did not take the export."}`),
	}
	p, buf := otlpRoute(t, stub, true)
	rec := postOTLP(t, p, "application/x-protobuf", strings.NewReader("x"), nil)
	if rec.Code != 503 || rec.Header().Get("Retry-After") != "5" || rec.Header().Get("X-Planted") != "" {
		t.Fatalf("status %d, Retry-After %q, X-Planted %q", rec.Code, rec.Header().Get("Retry-After"), rec.Header().Get("X-Planted"))
	}
	st := otlpStatus(t, rec)
	if st.GetCode() != 14 || !strings.HasPrefix(st.GetMessage(), "wardyn: otlp_collector_unavailable") {
		t.Fatalf("status = %v, want code 14 and the reason", st)
	}
	rows := allDecisions(t, buf)
	if len(rows) != 1 || rows[0].Decision != egress.Deny || rows[0].Cause != "otlp_collector_unavailable" {
		t.Fatalf("rows = %+v", rows)
	}

	// A refusal with no reason token gets the generic sentence and no cause; a long text is cut.
	stub.mu.Lock()
	stub.status, stub.hdr = http.StatusInternalServerError, map[string]string{"Retry-After": "900"}
	stub.answer = []byte(`{"reason":"Not A Token","error":"prose"}`)
	stub.mu.Unlock()
	rec = postOTLP(t, p, "application/x-protobuf", strings.NewReader("x"), nil)
	st = otlpStatus(t, rec)
	if rec.Code != 500 || st.GetCode() != 13 || st.GetMessage() != "wardyn: the control plane refused the export (HTTP 500)" {
		t.Fatalf("status %d %v", rec.Code, st)
	}
	if rec.Header().Get("Retry-After") != "" {
		t.Errorf("an out-of-range Retry-After %q was passed on", rec.Header().Get("Retry-After"))
	}
	stub.mu.Lock()
	stub.status, stub.hdr = http.StatusUnprocessableEntity, nil
	stub.answer = []byte(`{"reason":"otlp_export_invalid","error":"` + strings.Repeat("é", 400) + `"}`)
	stub.mu.Unlock()
	rec = postOTLP(t, p, "application/x-protobuf", strings.NewReader("x"), nil)
	st = otlpStatus(t, rec)
	if st.GetCode() != 3 || len(st.GetMessage()) > len("wardyn: otlp_export_invalid: ")+256 {
		t.Fatalf("status = %d, message %d bytes, want code 3 and the text cut to 256", st.GetCode(), len(st.GetMessage()))
	}

	// An unreachable control plane is a 502 with code 14.
	p2, buf2 := newLocalRouteProxy(t, "http://wardynd.test:8080", "RUNTOK", refusedAddr(t), nil, nil)
	p2.exportSpans = true
	rec = postOTLP(t, p2, "application/x-protobuf", strings.NewReader("x"), nil)
	if rec.Code != 502 || otlpStatus(t, rec).GetCode() != 14 {
		t.Fatalf("unreachable: status %d", rec.Code)
	}
	if rows := allDecisions(t, buf2); len(rows) != 1 || rows[0].Cause != "otlp_control_plane_unreachable" {
		t.Fatalf("rows = %+v", rows)
	}
}

func TestOTLPRoute_SuccessBodyIsWardyns(t *testing.T) {
	partial, err := proto.Marshal(&coltracepb.ExportTraceServiceResponse{PartialSuccess: &coltracepb.ExportTracePartialSuccess{
		RejectedSpans: 3, ErrorMessage: "wardyn: the collector rejected 3 of 10 spans"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, note, cause string
		answer            []byte
	}{
		{"partial", "partial", "partial", partial},
		{"warning", "warning", "warning", partial},
		{"unread", "unread", "unread", partial},
		{"unknown note", "COLLECTORTEXT", "", partial},
		{"empty", "", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &otlpStub{hdr: map[string]string{"X-Planted": "x", "Content-Type": "application/json"}, answer: tc.answer}
			if tc.note != "" {
				stub.hdr["X-Wardyn-OTLP-Answer"] = tc.note
			}
			p, buf := otlpRoute(t, stub, true)
			rec := postOTLP(t, p, "application/x-protobuf", strings.NewReader("x"), nil)
			if rec.Code != 200 || !bytes.Equal(rec.Body.Bytes(), tc.answer) {
				t.Fatalf("status %d body %x, want 200 and wardynd's body", rec.Code, rec.Body.Bytes())
			}
			if rec.Header().Get("X-Planted") != "" || rec.Header().Get("X-Wardyn-OTLP-Answer") != "" {
				t.Errorf("a wardynd header reached the sandbox: %v", rec.Header())
			}
			if ct := rec.Header().Get("Content-Type"); ct != "application/x-protobuf" {
				t.Errorf("Content-Type = %q", ct)
			}
			rows := allDecisions(t, buf)
			if len(rows) != 1 || rows[0].Decision != egress.Allow || rows[0].Cause != tc.cause {
				t.Fatalf("rows = %+v, want one allow row with cause %q", rows, tc.cause)
			}
		})
	}
}
