// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"net/http"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/store"
)

// This test records what the control plane does TODAY, not what it should do. A batch whose database append
// fails is spooled and answered 202, and its decisions' effects on the run (the deny counter, the idle and
// agent-activity clocks, the upstream fault hint) are applied at that point. The proxy never saw the 202, so it
// retries the same batch directly; that is the decision's first database append, and its effects are applied a
// second time. The spool's drain then finds both rows held and applies nothing.
//
// Expected change, not yet in any release: the spooled decision's effects are applied once, by whichever delivery
// first reaches the database, and this test's counts and hint then change. The test does not prove effect
// deduplication; it pins the double application so that the change shows up here. Rows are still stored once
// (the lost-reply row-only tests cover that), and this test checks it too.
func TestPG_DecisionSpoolThenDirectRetryAppliesEffectsTwice_Current(t *testing.T) {
	d := newDedupeDoor(t, 1)
	st := &effectsStore{batchDoorStore: &batchDoorStore{}}
	srv, _ := newBatchServer(d.h, st)
	spool, err := NewAuditSpool(filepath.Join(t.TempDir(), "audit-spool.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	chain := &spoolDoorChain{pool: d.pool, spool: spool}
	srv.cfg.Audit = chain

	bedrock := func(fault string) egress.DecisionLog {
		return egress.DecisionLog{
			Request:       egress.Request{Host: "bedrock-runtime.us-east-1.amazonaws.com", Port: 443, Method: http.MethodPost, Path: "/model/m/converse"},
			Decision:      egress.Allow,
			RuleSource:    "scan:mitm",
			UpstreamFault: fault,
		}
	}
	deny := retryCases()[1] // a policy deny: the deny counter counts it
	at := time.Now().UTC().Truncate(time.Microsecond)
	body, ids := batchBody(t, at, deny, bedrock("AccessDeniedException"))
	okBody, okIDs := batchBody(t, at, bedrock("recovered"))

	// 1. The store is down: the batch is spooled and answered 202, and its effects are applied.
	chain.fail.Store(true)
	if code := postBatchTo(t, srv, d.tok, body); code != http.StatusAccepted {
		t.Fatalf("spooled batch = %d, want 202", code)
	}
	if denies, _ := decisionCounters(srv); denies != 1 {
		t.Fatalf("denies after the spooled batch = %d, want 1", denies)
	}
	if touches, stamps := st.writes(); touches != 1 || stamps != 1 {
		t.Fatalf("after the spooled batch: %d touches and %d stamps, want 1 and 1", touches, stamps)
	}
	if st.currentHint() == "" {
		t.Fatal("the spooled fault set no hint")
	}

	// 2. The store is back and the upstream recovers: the hint is cleared.
	chain.fail.Store(false)
	pastDebounce(srv, d.run)
	if code := postBatchTo(t, srv, d.tok, okBody); code != http.StatusAccepted {
		t.Fatalf("recovery = %d, want 202", code)
	}
	if h := st.currentHint(); h != "" {
		t.Fatalf("hint after the recovery = %q, want cleared", h)
	}

	// 3. The proxy, which never saw the first 202, retries the batch directly. This is the first database
	// append of its rows, and today it applies the effects again.
	pastDebounce(srv, d.run)
	if code := postBatchTo(t, srv, d.tok, body); code != http.StatusAccepted {
		t.Fatalf("direct retry = %d, want 202", code)
	}
	if denies, _ := decisionCounters(srv); denies != 2 {
		t.Fatalf("denies after the direct retry = %d; today a spooled decision and its first append each count, want 2", denies)
	}
	if touches, stamps := st.writes(); touches != 3 || stamps != 3 {
		t.Fatalf("after the direct retry: %d touches and %d stamps; today each delivery writes them, want 3 and 3", touches, stamps)
	}
	if st.currentHint() == "" {
		t.Fatal("the direct retry did not put the old fault hint back; today it does")
	}

	// 4. The drain finds both rows held and applies no effects.
	pastDebounce(srv, d.run)
	if n, err := spool.Drain(t.Context(), store.Recorder{Pool: d.pool}, 100); err != nil || n == 0 {
		t.Fatalf("drain = %d, %v; want the spooled lines drained", n, err)
	}
	if denies, _ := decisionCounters(srv); denies != 2 {
		t.Fatalf("denies after the drain = %d, want 2 (the drain applies no effects)", denies)
	}
	if touches, stamps := st.writes(); touches != 3 || stamps != 3 {
		t.Fatalf("after the drain: %d touches and %d stamps, want 3 and 3", touches, stamps)
	}

	// One stored row per decision, and the chain verifies.
	d.wantOnce(t, "spool, lost 202, direct retry", append(append([]uuid.UUID{}, ids...), okIDs...)...)
}
