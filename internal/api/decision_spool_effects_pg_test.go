// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"net/http"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
)

// A decision post whose rows are spooled is answered 202 and moves only its run's idle and agent-activity clocks
// then, to the row's time. Its counts (the deny counter), the upstream fault hint and its sink copy apply once, on
// the row's first append to the store: the proxy's direct retry, or the drain of one replica's spool. The first
// append moves the clocks again, which never moves them back. Guarded by WARDYN_TEST_PG.

// spoolDoorServer is a decision door over st whose store is the chain's, with its own spool, the spool's drain
// handing first appends to the server as New wires it.
func spoolDoorServer(t *testing.T, d *dedupeDoor, st *effectsStore) (*Server, *spoolDoorChain) {
	t.Helper()
	srv, _ := newBatchServer(d.h, st)
	spool, err := NewAuditSpool(filepath.Join(t.TempDir(), "audit-spool.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	spool.OnDecisionsLanded(srv.landedDecisionEffects)
	chain := &spoolDoorChain{pool: d.pool, spool: spool}
	srv.cfg.Audit = chain
	return srv, chain
}

func bedrockDecision(fault string) egress.DecisionLog {
	return egress.DecisionLog{
		Request:       egress.Request{Host: "bedrock-runtime.us-east-1.amazonaws.com", Port: 443, Method: http.MethodPost, Path: "/model/m/converse"},
		Decision:      egress.Allow,
		RuleSource:    "scan:mitm",
		UpstreamFault: fault,
	}
}

func drainSpool(t *testing.T, c *spoolDoorChain) {
	t.Helper()
	if n, err := c.spool.Drain(t.Context(), landedDrain{c}, 100); err != nil || n == 0 {
		t.Errorf("drain = %d, %v; want the spooled lines drained", n, err)
	}
}

func wantSentOnce(t *testing.T, what string, sent func(uuid.UUID) int, ids []uuid.UUID) {
	t.Helper()
	for _, id := range ids {
		if n := sent(id); n != 1 {
			t.Fatalf("%s: row %s sent to the sinks %d times, want once", what, id, n)
		}
	}
}

// (a) A spooled batch whose 202 was lost, retried directly once the store is back and then drained: the direct
// retry is the first append and applies the effects and the sink copy, once; the drain finds the rows held. The
// fault is older than a recovery that arrived in between, so it does not put the hint back.
func TestPG_DecisionSpoolThenDirectRetryAppliesEffectsOnce(t *testing.T) {
	d := newDedupeDoor(t, 1)
	st := &effectsStore{batchDoorStore: &batchDoorStore{}, auditPool: d.pool}
	srv, chain := spoolDoorServer(t, d, st)

	deny := retryCases()[1] // a policy deny: the deny counter counts it
	at := time.Now().UTC().Truncate(time.Microsecond).Add(-time.Minute)
	body, ids := batchBody(t, at, deny, bedrockDecision("AccessDeniedException"))
	okBody, okIDs := batchBody(t, at.Add(time.Second), bedrockDecision("recovered"))

	// 1. The store is down: the batch is spooled and answered 202. Its activity moves the clocks; nothing else
	// about the run changes.
	chain.fail.Store(true)
	if code := postBatchTo(t, srv, d.tok, body); code != http.StatusAccepted {
		t.Fatalf("spooled batch = %d, want 202", code)
	}
	if denies, _ := decisionCounters(srv); denies != 0 {
		t.Fatalf("denies after the spooled batch = %d, want 0", denies)
	}
	if touches, stamps := st.writes(); touches != 1 || stamps != 1 || st.currentHint() != "" {
		t.Fatalf("after the spooled batch: %d touches, %d stamps, hint %q; want 1, 1 and none", touches, stamps, st.currentHint())
	}
	for _, id := range ids {
		if n := chain.sinkCopies(id); n != 0 {
			t.Fatalf("a spooled row was sent to the sinks %d times before any append", n)
		}
	}

	// 2. The store is back and a later call reports the upstream recovered: one touch and stamp, no hint.
	chain.fail.Store(false)
	pastDebounce(srv, d.run)
	if code := postBatchTo(t, srv, d.tok, okBody); code != http.StatusAccepted {
		t.Fatalf("recovery = %d, want 202", code)
	}

	// 3. The proxy, which never saw the first 202, retries the batch directly: its first append.
	pastDebounce(srv, d.run)
	if code := postBatchTo(t, srv, d.tok, body); code != http.StatusAccepted {
		t.Fatalf("direct retry = %d, want 202", code)
	}
	// 4. The drain finds both rows held.
	pastDebounce(srv, d.run)
	drainSpool(t, chain)

	if denies, _ := decisionCounters(srv); denies != 1 {
		t.Fatalf("denies = %d, want 1", denies)
	}
	// One touch and stamp at the spooled 202, one for the recovery's call, one at the decision's first append (the
	// direct retry); the drain finds the rows held and writes none.
	if touches, stamps := st.writes(); touches != 3 || stamps != 3 {
		t.Fatalf("%d touches and %d stamps, want 3 and 3", touches, stamps)
	}
	if h := st.currentHint(); h != "" {
		t.Fatalf("hint = %q; a fault older than the recovery put it back", h)
	}
	wantSentOnce(t, "spool, direct retry, drain", chain.sinkCopies, ids)
	d.wantOnce(t, "spool, lost 202, direct retry", append(append([]uuid.UUID{}, ids...), okIDs...)...)
}

// (b) One decision spooled twice on one replica (its answer lost) and once on a second, while the store is down:
// only the clocks move until it lands, then the two replicas drain at once and its count and sink copy apply once.
func TestPG_DecisionSpooledOnTwoReplicasAppliesEffectsOnce(t *testing.T) {
	d := newDedupeDoor(t, 1)
	st := &effectsStore{batchDoorStore: &batchDoorStore{}}
	srvA, chainA := spoolDoorServer(t, d, st)
	srvB, chainB := spoolDoorServer(t, d, st)
	chainA.fail.Store(true)
	chainB.fail.Store(true)

	body, ids := batchBody(t, time.Now().UTC().Truncate(time.Microsecond), retryCases()[1], retryCases()[0])
	for _, srv := range []*Server{srvA, srvA, srvB} {
		if code := postBatchTo(t, srv, d.tok, body); code != http.StatusAccepted {
			t.Fatalf("spooled batch = %d, want 202", code)
		}
	}
	denies := func() int64 {
		a, _ := decisionCounters(srvA)
		b, _ := decisionCounters(srvB)
		return a + b
	}
	if n := denies(); n != 0 {
		t.Fatalf("denies before any drain = %d, want 0", n)
	}
	// One touch and stamp per replica: the second post on the first replica is inside its debounce.
	if touches, stamps := st.writes(); touches != 2 || stamps != 2 {
		t.Fatalf("before any drain: %d touches and %d stamps, want 2 and 2", touches, stamps)
	}

	chainA.fail.Store(false)
	chainB.fail.Store(false)
	var wg sync.WaitGroup
	for _, c := range []*spoolDoorChain{chainA, chainB} {
		wg.Go(func() { drainSpool(t, c) })
	}
	wg.Wait()

	if n := denies(); n != 1 {
		t.Fatalf("denies after both drains = %d, want 1", n)
	}
	// The first append adds one touch and stamp, from whichever replica's drain made it.
	if touches, stamps := st.writes(); touches != 3 || stamps != 3 {
		t.Fatalf("after both drains: %d touches and %d stamps, want 3 and 3", touches, stamps)
	}
	wantSentOnce(t, "two replicas", func(id uuid.UUID) int { return chainA.sinkCopies(id) + chainB.sinkCopies(id) }, ids)
	d.wantOnce(t, "spooled on two replicas", ids...)
}

// (c) A drained fault sets the run's hint, and a recovery clears it. A fault older than that recovery, drained
// after it, leaves the hint cleared.
func TestPG_DecisionLateDrainKeepsAClearedFaultHint(t *testing.T) {
	d := newDedupeDoor(t, 1)
	st := &effectsStore{batchDoorStore: &batchDoorStore{}, auditPool: d.pool}
	srv, chain := spoolDoorServer(t, d, st)

	t0 := time.Now().UTC().Truncate(time.Microsecond).Add(-time.Minute)
	early, earlyIDs := batchBody(t, t0, bedrockDecision("AccessDeniedException"))
	late, lateIDs := batchBody(t, t0.Add(time.Second), bedrockDecision("AccessDeniedException"))
	ok, okIDs := batchBody(t, t0.Add(2*time.Second), bedrockDecision("recovered"))

	chain.fail.Store(true)
	if code := postBatchTo(t, srv, d.tok, early); code != http.StatusAccepted {
		t.Fatalf("spooled fault = %d, want 202", code)
	}
	if h := st.currentHint(); h != "" {
		t.Fatalf("hint while the fault is only spooled = %q, want none", h)
	}
	chain.fail.Store(false)
	drainSpool(t, chain)
	if st.currentHint() == "" {
		t.Fatal("the drained fault set no hint")
	}
	if code := postBatchTo(t, srv, d.tok, ok); code != http.StatusAccepted {
		t.Fatalf("recovery = %d, want 202", code)
	}
	if h := st.currentHint(); h != "" {
		t.Fatalf("hint after the recovery = %q, want cleared", h)
	}

	// A fault decided before the recovery, spooled and drained after it.
	chain.fail.Store(true)
	if code := postBatchTo(t, srv, d.tok, late); code != http.StatusAccepted {
		t.Fatalf("late spooled fault = %d, want 202", code)
	}
	chain.fail.Store(false)
	drainSpool(t, chain)
	if h := st.currentHint(); h != "" {
		t.Fatalf("hint after the late drain = %q; the older fault put back a hint the recovery cleared", h)
	}
	d.wantOnce(t, "fault, recovery, late fault", append(append(earlyIDs, okIDs...), lateIDs...)...)
}
