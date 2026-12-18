// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
)

// TestOnceRefund_AFullTunnelPoolKeepsTheGrantForTheRetry: a CONNECT released by
// a once approval that is refused only because the run holds the most tunnels it
// may gives the approval back. Its tunnel-limit row names the approval, the retry
// after a slot opens is released by the same approval with nothing raised, and
// the request after that asks again.
func TestOnceRefund_AFullTunnelPoolKeepsTheGrantForTheRetry(t *testing.T) {
	id := uuid.New()
	p, raises := onceProxy(t, id, dialFailingFirst(0, quietUpstream(t)))
	proxyURL, done := serveTunnelProxy(t, p)
	open := p.maxTunnels
	p.maxTunnels = 0

	conn, resp := connectThrough(t, proxyURL, onceHost+":443")
	_ = conn.Close()
	if !strings.HasPrefix(resp, "HTTP/1.1 503") {
		t.Fatalf("CONNECT past the cap = %q, want the 503 of a full pool", resp)
	}
	var limited []egress.DecisionLog
	for _, d := range awaitDecision(t, p, done) {
		if d.RuleSource == ruleSourceTunnelLimit {
			limited = append(limited, d)
		}
	}
	if len(limited) != 1 || limited[0].ApprovalID == nil || *limited[0].ApprovalID != id || !strings.HasSuffix(limited[0].Cause, onceRefundNote) {
		t.Fatalf("tunnel-limit rows = %+v, want one naming approval %s whose cause ends %q", limited, id, onceRefundNote)
	}

	p.maxTunnels = open
	conn, resp = connectThrough(t, proxyURL, onceHost+":443")
	_ = conn.Close()
	if !strings.HasPrefix(resp, "HTTP/1.1 200") {
		t.Fatalf("retry CONNECT answer = %q, want the 200 of the grant given back", resp)
	}
	if rows := awaitDecision(t, p, done); len(rows) == 0 || rows[0].RuleSource != "approval:"+id.String() {
		t.Fatalf("retry rows = %+v, want an allow released by approval %s", rows, id)
	}
	if n := raises.Load(); n != 0 {
		t.Fatalf("approvals raised by the retry = %d, want 0", n)
	}

	conn, resp = connectThrough(t, proxyURL, onceHost+":443")
	_ = conn.Close()
	awaitDecision(t, p, done)
	if strings.HasPrefix(resp, "HTTP/1.1 200") || raises.Load() != 1 {
		t.Fatalf("third CONNECT answer = %q with %d approvals raised, want a refusal and one new approval", resp, raises.Load())
	}
}
