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
// the runner's sink, and the refusal row names no call.
func TestPQOwnSendRowKeepsThePushReservation(t *testing.T) {
	ticket := uuid.New()
	rs := &remoteSink{res: map[uuid.UUID]spoolReservation{ticket: {bytes: 4096}}, heldBytes: 4096}
	rs.cond = sync.NewCond(&rs.mu)
	p := newProxy(Options{RunID: uuid.New(), Sink: &decisionSink{out: io.Discard, ch: make(chan queuedDecision, 8), remote: rs}})

	call := egress.NewCallSpan(time.Now(), ticket)
	push := context.WithValue(context.WithValue(context.Background(), spoolTicketKey{}, ticket), callSpanKey{}, call)
	read, err := http.NewRequestWithContext(withProxyOwnSend(push), http.MethodGet, "https://forge.test/info/refs", nil)
	if err != nil {
		t.Fatal(err)
	}
	p.noteOwnSendPQRefusal(read, &connectStageError{&pqOriginRefusal{group: "X25519"}})
	rs.mu.Lock()
	_, held := rs.res[ticket]
	ownAdmitted := len(rs.buf) > 0
	rs.mu.Unlock()
	if !held || ownAdmitted {
		t.Fatalf("the own-send row took the push's reservation (held %v, admitted rows %v)", held, ownAdmitted)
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
	if later == nil || !later.Admitted {
		t.Fatalf("the push's own row = %+v, want it admitted on its reservation", later)
	}
	if own != nil && (own.Admitted || own.Decision.Request.AuditReservation != uuid.Nil || own.Decision.SpanID != "") {
		t.Fatalf("the own-send row = %+v, want no reservation and no call", own)
	}
}
