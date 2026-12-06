// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const runnerTestSpanID = "00f067aa0ba902b7"

// runnerTraced is a traced proxy for the plain lane behind a runner's sink, which takes call records only when
// spoolCalls says the organisation asked, with the recording upstream behind it and a fake runnerd.
func runnerTraced(t *testing.T, spoolCalls bool, answer http.HandlerFunc) (*Proxy, *remoteSink, *fakeRunnerd, *recordedHeaders) {
	t.Helper()
	up, rec := recordingUpstream(t, answer)
	p, _ := newTestProxy(t, types.RunPolicySpec{AllowedDomains: []string{"allowed.test"}}, upstreamAddr(up), nil, nil)
	traceRun(p)
	rs, f := startedSink(t)
	p.sink = &decisionSink{remote: rs, spoolCalls: spoolCalls}
	return p, rs, f, rec
}

// acceptAs answers a session's hello with acc (gen and seq set by the caller) and a grant of through records from
// acc.Seq, and waits until the proxy holds it.
func acceptAs(t *testing.T, rs *remoteSink, c net.Conn, acc SinkFrame, through int64) net.Conn {
	t.Helper()
	if h := readFrame(t, c); h.T != FrameHello {
		t.Fatalf("hello = %+v", h)
	}
	acc.T = FrameAccept
	writeFrame(t, c, acc)
	writeFrame(t, c, SinkFrame{T: FrameGrant, Gen: acc.Gen, Base: acc.Seq, Through: through, Bytes: 32 << 20})
	rs.mu.Lock()
	defer rs.mu.Unlock()
	for rs.gen != acc.Gen || rs.through != through || !rs.haveGrant {
		rs.cond.Wait()
	}
	return c
}

// noFrame fails if c carries a frame within d.
func noFrame(t *testing.T, c net.Conn, d time.Duration) {
	t.Helper()
	_ = c.SetReadDeadline(time.Now().Add(d))
	if f, err := ReadSinkFrame(c); err == nil {
		t.Fatalf("got frame %+v, want none", f)
	} else if !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("read: %v, want a timeout", err)
	}
}

// queued is the bodies the sink holds unacknowledged, in seq order.
func queued(t *testing.T, rs *remoteSink) []RecordBody {
	t.Helper()
	rs.mu.Lock()
	defer rs.mu.Unlock()
	var out []RecordBody
	for _, r := range rs.buf {
		var b RecordBody
		if err := json.Unmarshal(r.body, &b); err != nil {
			t.Fatal(err)
		}
		out = append(out, b)
	}
	return out
}

// untracedRun checks a request served while the sink takes no call records: its headers passed unchanged, and no
// record queued carries a span id, a call or a version.
func untracedRun(t *testing.T, p *Proxy, rs *remoteSink, rec *recordedHeaders) {
	t.Helper()
	plainGet(t, p, http.Header{"Traceparent": {"garbage"}})
	if got := rec.only(t, 1)[0].Get("Traceparent"); got != "garbage" {
		t.Fatalf("traceparent %q, want the sandbox's unchanged", got)
	}
	rs.mu.Lock()
	raw := make([]string, 0, len(rs.buf))
	for _, r := range rs.buf {
		raw = append(raw, string(r.body))
	}
	rs.mu.Unlock()
	if len(raw) == 0 {
		t.Fatal("no record queued")
	}
	for _, b := range raw {
		if strings.Contains(b, `"span_id"`) || strings.Contains(b, `"call"`) || strings.Contains(b, `"v":`) || strings.Contains(b, string(egress.CallEnded)) {
			t.Fatalf("record %s carries trace fields or a version", b)
		}
	}
}

// Accept without trace: the request goes with its headers unchanged, no record has a span id or a call, and no call
// room is reserved (the grant holds one record, and the request is served).
func TestRunnerTrace_NoEmissionBeforeAccept(t *testing.T) {
	p, rs, f, rec := runnerTraced(t, true, nil)
	acceptAs(t, rs, f.next(), SinkFrame{Gen: 1, RecordVersion: 2}, 1)
	untracedRun(t, p, rs, rec)
}

// Accept with trace and record_version 2: the allow carries the call's span id, and the call record goes under the
// call reservation (admitted), both at version 2.
func TestRunnerTrace_EmitsAfterAccept(t *testing.T) {
	p, rs, f, rec := runnerTraced(t, true, nil)
	acceptAs(t, rs, f.next(), SinkFrame{Gen: 1, RecordVersion: 2, Trace: true}, 2)
	plainGet(t, p, nil)
	bodies := queued(t, rs)
	if len(bodies) != 2 {
		t.Fatalf("%d records queued, want the allow and the call record", len(bodies))
	}
	allow, call := bodies[0], bodies[1]
	if allow.Decision.Decision != egress.Allow || call.Decision.Decision != egress.CallEnded || call.Decision.Call == nil {
		t.Fatalf("records = %+v", bodies)
	}
	span := call.Decision.Call.SpanID
	if span == "" || allow.Decision.SpanID != span || call.Decision.SpanID != span || allow.V != 2 || call.V != 2 {
		t.Fatalf("allow span %q v%d, call span %q v%d; want the call's span id on both at version 2",
			allow.Decision.SpanID, allow.V, span, call.V)
	}
	if !allow.Admitted || !call.Admitted {
		t.Fatal("a record went without its reservation")
	}
	if got := parentOf(rec.only(t, 1)[0].Get("Traceparent")); got != span {
		t.Fatalf("upstream parent %q, want the call span %q", got, span)
	}
}

func TestRunnerTrace_ConfigWithoutSpoolCalls(t *testing.T) {
	p, rs, f, rec := runnerTraced(t, false, nil)
	acceptAs(t, rs, f.next(), SinkFrame{Gen: 1, RecordVersion: 2, Trace: true}, 1)
	untracedRun(t, p, rs, rec)
}

// An accept with trace but no record_version (a runner that would drop version-2 fields) starts no span.
func TestRunnerTrace_TraceNeedsReaderVersion(t *testing.T) {
	p, rs, f, rec := runnerTraced(t, true, nil)
	acceptAs(t, rs, f.next(), SinkFrame{Gen: 1, Trace: true}, 1)
	if p.sink.takesTrace() {
		t.Fatal("takesTrace with no record_version")
	}
	untracedRun(t, p, rs, rec)
}

// A session granted trace drops while a call is answering; the reconnect's accept has no trace and record_version 2
// (a current runner whose organisation is older). The call record is not emitted, a later record has no span id, and
// the queued version-2 allow resends with identical bytes.
func TestRunnerTrace_ReconnectWithoutTrace(t *testing.T) {
	release := make(chan struct{})
	p, rs, f, _ := runnerTraced(t, true, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, "o")
		w.(http.Flusher).Flush()
		<-release
		_, _ = io.WriteString(w, "k")
	})
	c1 := acceptAs(t, rs, f.next(), SinkFrame{Gen: 1, RecordVersion: 2, Trace: true}, 10)
	served := make(chan int, 1)
	go func() {
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, mustProxyReq(t, http.MethodGet, "http://allowed.test/path"))
		served <- rec.Code
	}()
	first := readFrame(t, c1)
	var b RecordBody
	if err := json.Unmarshal(first.Body, &b); err != nil || first.T != FrameRecord || b.V != 2 || b.Decision.SpanID == "" {
		t.Fatalf("first record %+v (%v), want the allow at version 2 with its span id", first, err)
	}
	c1.Close()
	c2 := acceptAs(t, rs, f.next(), SinkFrame{Gen: 2, RecordVersion: 2}, 11)
	if again := readFrame(t, c2); again.T != FrameRecord || again.Seq != first.Seq || !bytes.Equal(again.Body, first.Body) {
		t.Fatalf("resend %+v, want seq %d with identical bytes", again, first.Seq)
	}
	close(release)
	if code := <-served; code != http.StatusOK {
		t.Fatalf("status %d", code)
	}
	plainGet(t, p, nil)
	later := readFrame(t, c2)
	if later.T != FrameRecord || later.Seq != first.Seq+1 || strings.Contains(string(later.Body), `"span_id"`) || strings.Contains(string(later.Body), `"v":`) {
		t.Fatalf("later record %+v, want the next seq at version 1 with no span id", later)
	}
	for _, q := range queued(t, rs) {
		if q.Decision.Decision == egress.CallEnded {
			t.Fatal("the call record was emitted to a reader that does not take it")
		}
	}
}

// heldSession1 runs session 1 (a current reader with trace) over three emitted records, acks only seq 1 and drops,
// then opens session 2 as a base reader (no record_version, no trace) at seq 1. It returns session 2 and the bytes
// session 1 was sent by seq.
func heldSession1(t *testing.T, p *Proxy, rs *remoteSink, f *fakeRunnerd, logs ...egress.DecisionLog) (net.Conn, map[int64][]byte) {
	t.Helper()
	c1 := acceptAs(t, rs, f.next(), SinkFrame{Gen: 1, RecordVersion: 2, Trace: true}, 10)
	for _, d := range logs {
		id, err := rs.reserve(t.Context(), 1000)
		if err != nil {
			t.Fatal(err)
		}
		d.Request.AuditReservation = id
		p.sink.emit(d)
	}
	sent := map[int64][]byte{}
	for range logs {
		r := readFrame(t, c1)
		sent[r.Seq] = r.Body
	}
	writeFrame(t, c1, SinkFrame{T: FrameAck, Gen: 1, Seq: 1})
	rs.mu.Lock()
	for rs.acked < 1 {
		rs.cond.Wait()
	}
	rs.mu.Unlock()
	c1.Close() // the acks for 2 and 3 are lost
	return acceptAs(t, rs, f.next(), SinkFrame{Gen: 2, Seq: 1}, 11), sent
}

func spanAllow(span string) egress.DecisionLog {
	return egress.DecisionLog{Request: egress.Request{Host: "allowed.test", Time: time.Unix(1, 0).UTC()}, Decision: egress.Allow,
		RuleSource: "policy:allowed", SpanID: span}
}

func callRecord() egress.DecisionLog {
	d := spanAllow(runnerTestSpanID)
	d.Decision = egress.CallEnded
	d.Call = &egress.CallEnd{SpanID: runnerTestSpanID, Context: egress.CallContextRun, StartedAt: time.Unix(1, 0).UTC(),
		SentAt: time.Unix(1, 0).UTC(), EndedAt: time.Unix(2, 0).UTC(), Ending: egress.CallEndingError}
	return d
}

// baseRecordBody is RecordBody as a runner before record versions decodes it.
type baseRecordBody struct {
	Admitted bool               `json:"admitted,omitempty"`
	Epoch    uuid.UUID          `json:"epoch"`
	Activity bool               `json:"activity,omitempty"`
	Decision egress.DecisionLog `json:"decision"`
}

// heldForOlderReader is session 2 of the held case: seq 2 (the call record) and seq 3 are held from the base
// reader, a request made meanwhile goes as version 1 behind them, and no drained frame is sent.
func heldForOlderReader(t *testing.T) (*remoteSink, *fakeRunnerd, net.Conn, map[int64][]byte) {
	t.Helper()
	p, rs, f, _ := runnerTraced(t, true, nil)
	c2, sent := heldSession1(t, p, rs, f, spanAllow(runnerTestSpanID), callRecord(), spanAllow(""))
	noFrame(t, c2, 200*time.Millisecond)
	id, err := rs.reserve(t.Context(), 1000)
	if err != nil {
		t.Fatal(err)
	}
	meanwhile := spanAllow(runnerTestSpanID) // as stamped before the reconnect: emit drops the span id now
	meanwhile.Request.AuditReservation = id
	p.sink.emit(meanwhile)
	noFrame(t, c2, 200*time.Millisecond)
	bodies := queued(t, rs)
	if last := bodies[len(bodies)-1]; len(bodies) != 3 || last.V != 0 || last.Decision.SpanID != "" {
		t.Fatalf("queued %+v, want seqs 2-4 with the last at version 1 and no span id", bodies)
	}
	writeFrame(t, c2, SinkFrame{T: FrameDrain, Gen: 2})
	noFrame(t, c2, 400*time.Millisecond)
	return rs, f, c2, sent
}

func TestRunnerTrace_PendingRecordsHeldForOlderReader(t *testing.T) {
	heldForOlderReader(t)
	t.Run("version-1 record before the call record", func(t *testing.T) {
		p, rs, f, _ := runnerTraced(t, true, nil)
		c2, sent := heldSession1(t, p, rs, f, spanAllow(runnerTestSpanID), spanAllow(""), callRecord())
		r := readFrame(t, c2)
		var base baseRecordBody
		if err := json.Unmarshal(r.Body, &base); r.T != FrameRecord || r.Seq != 2 || err != nil || !bytes.Equal(r.Body, sent[2]) {
			t.Fatalf("session 2 got %+v (%v), want seq 2 as sent", r, err)
		}
		noFrame(t, c2, 200*time.Millisecond)
	})
}

// A reader that keeps version 2 then takes seq 2, 3 and the later record in order with the bytes session 1 was
// sent, and the drained frame after them; its acks clear the queue.
func TestRunnerTrace_PendingRecordsResumeOnCompatibleReader(t *testing.T) {
	rs, f, c2, sent := heldForOlderReader(t)
	c2.Close() // the older reader goes; one that keeps version 2 connects
	c3 := acceptAs(t, rs, f.next(), SinkFrame{Gen: 3, Seq: 1, RecordVersion: 2}, 12)
	for seq := int64(2); seq <= 4; seq++ {
		r := readFrame(t, c3)
		if r.T != FrameRecord || r.Seq != seq || (seq < 4 && !bytes.Equal(r.Body, sent[seq])) {
			t.Fatalf("session 3 frame %+v, want seq %d as session 1 was sent it", r, seq)
		}
	}
	if d := readFrame(t, c3); d.T != FrameDrained || d.FinalSeq != 4 {
		t.Fatalf("after the records: %+v, want drained at 4", d)
	}
	writeFrame(t, c3, SinkFrame{T: FrameAck, Gen: 3, Seq: 4})
	deadline := time.Now().Add(5 * time.Second)
	for len(queued(t, rs)) > 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if n := len(queued(t, rs)); n != 0 {
		t.Fatalf("%d records still queued after the ack", n)
	}
}

// A run that ends while records are held sends no drained reply, so runnerd settles an estimate, the credit its grant
// still held, which counts every held seq as lost.
func TestRunnerTrace_HeldRecordsEndCounted(t *testing.T) {
	p, rs, f, _ := runnerTraced(t, true, nil)
	c2, _ := heldSession1(t, p, rs, f, spanAllow(runnerTestSpanID), callRecord(), spanAllow(""))
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	if err := rs.close(ctx); err == nil || !strings.Contains(err.Error(), "2 decisions not acknowledged") {
		t.Fatalf("close = %v, want the two held records unacknowledged", err)
	}
	for {
		_ = c2.SetReadDeadline(time.Now().Add(2 * time.Second))
		fr, err := ReadSinkFrame(c2)
		if err != nil {
			break
		}
		if fr.T == FrameDrained || fr.T == FrameRecord {
			t.Fatalf("a %s frame reached the older reader", fr.T)
		}
	}
	// runnerd's settlement without a drained reply: the grant's credit over its committed producer seq.
	const through, committed = 11, 1
	if lost := through - committed; lost < 2 {
		t.Fatalf("the estimate %d does not count the 2 held seqs", lost)
	}
}

// runnerMITM is a traced MITM proxy behind a runner's sink that takes call records, granted through records.
func runnerMITM(t *testing.T, through int64) (*Proxy, *remoteSink, []byte, *recordedHeaders) {
	t.Helper()
	rec := &recordedHeaders{}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.add(r.Header)
		_, _ = io.WriteString(w, "ok")
	}))
	t.Cleanup(srv.Close)
	p, _, caPEM := mitmProxy(t, "alert", srv)
	traceRun(p)
	rs, f := startedSink(t)
	p.sink = &decisionSink{remote: rs, spoolCalls: true}
	acceptAs(t, rs, f.next(), SinkFrame{Gen: 1, RecordVersion: 2, Trace: true}, through)
	return p, rs, caPEM, rec
}

// The outer CONNECT of a terminated tunnel reserves only its audit record; the inner GET reserves its own and a call
// record, whose record goes under that reservation. With room for three records the tunnel is served: had the
// CONNECT also reserved call room, the inner GET would have found none. A plain request whose grant has room for its
// audit record but not a call record is refused with the spool's 503.
func TestRunnerTrace_OuterConnectReservesNoCallRoom(t *testing.T) {
	p, rs, caPEM, rec := runnerMITM(t, 3)
	connect := httptest.NewRequest(http.MethodConnect, "http://"+anthropicHost+":443", nil)
	if p.reservesCallRecord(connect, "") || !p.reservesCallRecord(httptest.NewRequest(http.MethodGet, "https://"+anthropicHost+"/v1/models", nil), anthropicHost) {
		t.Fatal("the CONNECT reserves call room, or the inner request does not")
	}
	proxySrv := httptest.NewServer(p)
	defer proxySrv.Close()
	conn := agentMITMConn(t, proxySrv.URL, caPEM)
	req, _ := http.NewRequest(http.MethodGet, "https://"+anthropicHost+"/v1/models", nil)
	if err := req.Write(conn); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	_ = conn.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("the inner GET = %d, want 200", resp.StatusCode)
	}
	rec.only(t, 1)
	var call *RecordBody
	deadline := time.Now().Add(5 * time.Second)
	for call == nil && time.Now().Before(deadline) {
		for _, b := range queued(t, rs) {
			if b.Decision.Decision == egress.CallEnded {
				call = &b
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	if call == nil || !call.Admitted || call.V != 2 {
		t.Fatalf("call record %+v, want one at version 2 under its reservation", call)
	}

	t.Run("plain request without call room", func(t *testing.T) {
		refusedWithoutCallRoom(t)
	})
}

// refusedWithoutCallRoom serves a traced plain GET whose grant has room for its audit record only: it is refused with
// the spool's 503 before the upstream is reached, and no reservation is left held.
func refusedWithoutCallRoom(t *testing.T) {
	t.Helper()
	p, rs, f, rec := runnerTraced(t, true, nil)
	acceptAs(t, rs, f.next(), SinkFrame{Gen: 1, RecordVersion: 2, Trace: true}, 1)
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	w := httptest.NewRecorder()
	p.ServeHTTP(w, mustProxyReq(t, http.MethodGet, "http://allowed.test/path").WithContext(ctx))
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" || len(rec.all()) != 0 {
		t.Fatalf("status %d, Retry-After %q, upstream reached %d; want the spool's 503 before forwarding",
			w.Code, w.Header().Get("Retry-After"), len(rec.all()))
	}
	rs.mu.Lock()
	held := len(rs.res)
	rs.mu.Unlock()
	if held != 0 {
		t.Fatalf("%d reservations still held after the refusal", held)
	}
}

func TestRunnerTrace_ReservationRefusal(t *testing.T) {
	refusedWithoutCallRoom(t)
}

// The proxy's own API never sends upstream, so an origin-form request to it reserves no call room; a brokered route
// that sends, and an absolute-form request whose path only looks like the API, do.
func TestRunnerTrace_LocalAPIReservesNoCallRoom(t *testing.T) {
	rs := &remoteSink{}
	rs.trace.Store(true)
	rs.readerV.Store(2)
	p := traceRun(newProxy(Options{RunID: uuid.New(), Sink: &decisionSink{remote: rs, spoolCalls: true}}))
	for _, c := range []struct {
		method, target string
		want           bool
	}{
		{http.MethodPost, "/wardyn/v1/credentials/mint", false},
		{http.MethodPut, "/wardyn/v1/recordings/x", false},
		{http.MethodGet, "/wardyn/v1/approvals/x", false},
		{http.MethodPost, "/wardyn/llm/anthropic/v1/messages", true},
		{http.MethodPost, "/wardyn/mcp/x", true},
		{http.MethodGet, "/wardyn/gh/x", true},
		{http.MethodGet, "http://example.com/wardyn/v1/x", true},
	} {
		if got := p.reservesCallRecord(httptest.NewRequest(c.method, c.target, nil), ""); got != c.want {
			t.Errorf("%s %s reserves call room = %v, want %v", c.method, c.target, got, c.want)
		}
	}
}

// The largest call record a holder can make, fed every string far over its bound with every byte escaped to six,
// marshals under spoolCallRecordBytes: the holder cuts each copy, so no row a request writes can outgrow the room
// admission reserved.
func TestRunnerTrace_LargestCallRecordFits(t *testing.T) {
	long := strings.Repeat("\x01", 4096)
	at := time.Unix(1<<33, 999999999).UTC()
	most := int64(1<<63 - 1)
	c := egress.NewCallSpan(at, uuid.New())
	c.Prepare(runnerTestSpanID, egress.CallContextMalformed)
	c.Sent(at)
	c.Answered(at, 599, true, true)
	c.NoteModel(long, true)
	c.NoteTool(long)
	c.NoteRow(&egress.DecisionLog{Request: egress.Request{Host: long, Port: 65535, Method: long}, Decision: egress.Allow, RuleSource: long})
	c.NoteRow(&egress.DecisionLog{Decision: egress.Allow, Usage: &egress.ModelUsage{CallID: uuid.New(), Vendor: long, Host: long, Model: long,
		Input: most, Output: most, CacheRead: most, CacheWrite: most, Reasoning: most, State: long, Reason: long}})
	d, ok := c.End(uuid.New(), true, at)
	if !ok {
		t.Fatal("no call record")
	}
	if len(d.Request.Method) != egress.CallMethodBytes || len(d.Request.Host) != egress.CallHostBytes {
		t.Fatalf("method %d bytes, host %d; want each cut to its bound", len(d.Request.Method), len(d.Request.Host))
	}
	body, err := json.Marshal(RecordBody{Admitted: true, Epoch: uuid.New(), Activity: true, V: 2, Decision: d})
	if err != nil {
		t.Fatal(err)
	}
	if n := len(body); n > spoolCallRecordBytes {
		t.Fatalf("the largest call record takes %d bytes, over its reservation %d", n, spoolCallRecordBytes)
	}
	t.Logf("largest call record: %d of %d bytes", len(body), spoolCallRecordBytes)
}

// A local spool never takes call records, whatever the run's config says.
func TestRunnerTrace_LocalSpoolNever(t *testing.T) {
	sink, err := newLocalDecisionSink(filepath.Join(t.TempDir(), "spool"), uuid.New(), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sink.close(context.Background()) })
	sink.spoolCalls = true
	if sink.takesTrace() {
		t.Fatal("a local spool takes call records")
	}
}
