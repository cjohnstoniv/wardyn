// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
)

// A push check's own forge read, refused under require, rides the push request's context: its policy row takes
// neither the push's admission reservation nor its call span, so the push's own later row is still admitted on
// the runner's sink, and the refusal row, read where it lands on that sink, names no call.
func TestPQOwnSendRowKeepsThePushReservation(t *testing.T) {
	ticket := uuid.New()
	// A sink with room for a row no reservation holds, and a runner that keeps call spans, so a span the own-send
	// row carried would land with it.
	rs := &remoteSink{res: map[uuid.UUID]spoolReservation{ticket: {bytes: 4096}}, heldBytes: 4096,
		haveGrant: true, through: 1 << 20, bytes: 1 << 30}
	rs.cond = sync.NewCond(&rs.mu)
	rs.trace.Store(true)
	rs.readerV.Store(2)
	p := newProxy(Options{RunID: uuid.New(), Sink: &decisionSink{out: io.Discard, ch: make(chan queuedDecision, 8), remote: rs, spoolCalls: true}})

	call := egress.NewCallSpan(time.Now(), ticket)
	call.Prepare("aaaaaaaaaaaaaaaa", egress.CallContextRun)
	call.Sent(time.Now())
	push := context.WithValue(context.WithValue(context.Background(), spoolTicketKey{}, ticket), callSpanKey{}, call)
	read, err := http.NewRequestWithContext(withProxyOwnSend(push), http.MethodGet, "https://forge.test/info/refs", nil)
	if err != nil {
		t.Fatal(err)
	}
	p.noteOwnSendPQRefusal(read, &connectStageError{&pqOriginRefusal{group: "X25519"}})
	rs.mu.Lock()
	_, held := rs.res[ticket]
	rs.mu.Unlock()
	if !held {
		t.Fatal("the own-send row took the push's reservation")
	}

	pushReq, err := http.NewRequestWithContext(push, http.MethodPost, "https://forge.test/git-receive-pack", nil)
	if err != nil {
		t.Fatal(err)
	}
	p.sink.emit(decisionLog(p.reqOf(pushReq, "forge.test", 443), egress.Deny, ruleSourcePostQuantum))

	rs.mu.Lock()
	defer rs.mu.Unlock()
	var own, later *RecordBody
	for _, rec := range rs.buf {
		var rb RecordBody
		if err := json.Unmarshal(rec.body, &rb); err != nil {
			t.Fatal(err)
		}
		if rb.Decision.Request.Path == "/info/refs" {
			own = &rb
		} else {
			later = &rb
		}
	}
	if later == nil || !later.Admitted || later.Decision.SpanID == "" {
		t.Fatalf("the push's own row = %+v, want it admitted on its reservation, in its call", later)
	}
	if own == nil || own.Admitted || own.Decision.SpanID != "" || own.Decision.Cause == "" {
		t.Fatalf("the own-send row = %+v, want it sent unadmitted, naming its refusal and no call", own)
	}
}
