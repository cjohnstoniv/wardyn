// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/egress"
)

// acceptTight answers the session's hello with a trace accept and a grant of through records and exactly bytes, and
// waits until the proxy holds it.
func acceptTight(t *testing.T, rs *remoteSink, f *fakeRunnerd, through, bytes int64) {
	t.Helper()
	c := f.next()
	if h := readFrame(t, c); h.T != FrameHello {
		t.Fatalf("hello = %+v", h)
	}
	writeFrame(t, c, SinkFrame{T: FrameAccept, Gen: 1, RecordVersion: 2, Trace: true})
	writeFrame(t, c, SinkFrame{T: FrameGrant, Gen: 1, Through: through, Bytes: bytes})
	rs.mu.Lock()
	defer rs.mu.Unlock()
	for !rs.haveGrant || rs.through != through {
		rs.cond.Wait()
	}
}

// A request whose call record would be reserved, with a method or host longer than a call record keeps, is refused
// before it is sent: the too-large deny is written, no call record is, and no reservation is left held.
func TestRunnerTrace_LongMethodOrHostRefusedBeforeSend(t *testing.T) {
	longHost := strings.Repeat(strings.Repeat("a", 63)+".", 4) + "test" // 260 bytes
	for name, req := range map[string]*http.Request{
		"method": mustProxyReq(t, strings.Repeat("M", egress.CallMethodBytes+1), "http://allowed.test/path"),
		"host":   mustProxyReq(t, http.MethodGet, "http://"+longHost+"/path"),
	} {
		t.Run(name, func(t *testing.T) {
			p, rs, f, rec := runnerTraced(t, true, nil)
			acceptTight(t, rs, f, 10, 32<<20)
			w := httptest.NewRecorder()
			p.ServeHTTP(w, req)
			if w.Code != http.StatusRequestURITooLong || w.Header().Get(egressHeaderWardynReason) != reasonAuditRecordTooLarge {
				t.Fatalf("status %d reason %q, want 414 %s", w.Code, w.Header().Get(egressHeaderWardynReason), reasonAuditRecordTooLarge)
			}
			rec.only(t, 0)
			bodies := queued(t, rs)
			if len(bodies) != 1 || bodies[0].Decision.RuleSource != ruleSourceAuditRecordTooLarge || bodies[0].Decision.Decision != egress.Deny {
				t.Fatalf("records = %+v, want only the too-large deny", bodies)
			}
			rs.mu.Lock()
			held, heldBytes := len(rs.res), rs.heldBytes
			rs.mu.Unlock()
			if held != 0 || heldBytes != 0 {
				t.Fatalf("%d reservations (%d bytes) still held", held, heldBytes)
			}
		})
	}
}

// The longest method a call record keeps is accepted under a grant with exactly the room its two reservations take:
// the request is served, the allow and the call record both go admitted, the call record within its reservation, and
// the records sent stay within the grant's bytes.
func TestRunnerTrace_LongestMethodFitsTightGrant(t *testing.T) {
	method := strings.Repeat("M", egress.CallMethodBytes)
	p, rs, f, rec := runnerTraced(t, true, nil)
	req := mustProxyReq(t, method, "http://allowed.test/path")
	grant := p.spoolReservationBytes(req) + spoolCallRecordBytes
	acceptTight(t, rs, f, 2, grant)
	w := httptest.NewRecorder()
	p.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status %d (%s), want 200", w.Code, w.Body.String())
	}
	rec.only(t, 1)
	rs.mu.Lock()
	sent, bufs := rs.sinceBase, append([]sinkRec(nil), rs.buf...)
	rs.mu.Unlock()
	bodies := queued(t, rs)
	if len(bodies) != 2 || bodies[1].Decision.Decision != egress.CallEnded || bodies[1].Decision.Request.Method != method {
		t.Fatalf("records = %+v, want the allow and the call record naming the whole method", bodies)
	}
	for i, b := range bodies {
		if !b.Admitted {
			t.Fatalf("record %d went without its reservation", i)
		}
	}
	if n := int64(len(bufs[1].body)); n > spoolCallRecordBytes {
		t.Fatalf("the call record takes %d bytes, over its reservation %d", n, spoolCallRecordBytes)
	}
	if sent > grant {
		t.Fatalf("records took %d bytes, over the grant's %d", sent, grant)
	}
}

// One proxy follows its runner's grant from trace, to no trace (an organisation that went back to version 1), and
// back: calls made while the grant is off get no call record and no span id, and calls made once it returns get both
// again.
func TestRunnerTrace_ResumesWhenTraceReturns(t *testing.T) {
	p, rs, f, _ := runnerTraced(t, true, nil)
	seen := 0
	phase := func(c net.Conn, wantTrace bool) {
		t.Helper()
		plainGet(t, p, nil)
		bodies := queued(t, rs)
		fresh := bodies[seen:]
		seen = len(bodies)
		calls := 0
		for _, b := range fresh {
			if b.Decision.Decision == egress.CallEnded {
				calls++
			}
			if (b.Decision.SpanID != "") != wantTrace {
				t.Fatalf("trace %v: record %+v has span id %q", wantTrace, b.Decision, b.Decision.SpanID)
			}
		}
		if want := map[bool]int{true: 1, false: 0}[wantTrace]; calls != want {
			t.Fatalf("trace %v: %d call records, want %d", wantTrace, calls, want)
		}
		c.Close()
	}
	phase(acceptAs(t, rs, f.next(), SinkFrame{Gen: 1, RecordVersion: 2, Trace: true}, 20), true)
	phase(acceptAs(t, rs, f.next(), SinkFrame{Gen: 2, RecordVersion: 2}, 21), false)
	phase(acceptAs(t, rs, f.next(), SinkFrame{Gen: 3, RecordVersion: 2, Trace: true}, 22), true)
}
