// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// effectsStore is a run store that keeps what a decision does to its run: the idle clock's touches, the
// agent-activity stamps (batchDoorStore) and the failure hint. With auditPool set, the hint follows the stored rows'
// order (store.PG.LaterUpstreamFault) as the real store's does; without it, arrival order.
type effectsStore struct {
	*batchDoorStore
	hmu       sync.Mutex
	hint      string
	auditPool *pgxpool.Pool
}

func (s *effectsStore) LaterUpstreamFault(ctx context.Context, runID uuid.UUID, at, since time.Time) (bool, error) {
	if s.auditPool == nil {
		return false, nil
	}
	return store.NewPG(s.auditPool).LaterUpstreamFault(ctx, runID, at, since)
}

func (s *effectsStore) GetRun(ctx context.Context, id uuid.UUID) (types.AgentRun, error) {
	r, err := s.batchDoorStore.GetRun(ctx, id)
	s.hmu.Lock()
	r.FailureHint = s.hint
	s.hmu.Unlock()
	return r, err
}

func (s *effectsStore) SetRunFailureHint(_ context.Context, _ uuid.UUID, hint string) error {
	s.hmu.Lock()
	s.hint = hint
	s.hmu.Unlock()
	return nil
}

func (s *effectsStore) currentHint() string {
	s.hmu.Lock()
	defer s.hmu.Unlock()
	return s.hint
}

func (s *effectsStore) writes() (touches, stamps int) {
	s.batchDoorStore.mu.Lock()
	defer s.batchDoorStore.mu.Unlock()
	return len(s.touched), len(s.stamped)
}

// effectsDoor is a decision door over a real audit table and an effectsStore.
func effectsDoor(t *testing.T) (*dedupeDoor, *effectsStore) {
	t.Helper()
	d := newDedupeDoor(t, 1)
	st := &effectsStore{batchDoorStore: &batchDoorStore{}}
	srv, _ := newBatchServer(d.h, st)
	srv.cfg.Audit = dualChain{&pgBatchChain{pool: d.pool}}
	d.srvs = []*Server{srv}
	return d, st
}

// pastDebounce forgets the run's last touch and last activity stamp, as the passing of their debounce does.
func pastDebounce(srv *Server, run uuid.UUID) {
	srv.lastTouchMu.Lock()
	delete(srv.lastTouch, run)
	srv.lastTouchMu.Unlock()
	srv.pause.mu.Lock()
	delete(srv.pause.clock(false), run)
	srv.pause.mu.Unlock()
}

// A delayed duplicate of a decision, delivered after the touch and stamp debounces have passed, changes
// nothing about the run: its idle clock and agent-activity stamp are written for the first delivery only, by
// the batch and by the single fallback alike. A decision that is new still writes them.
func TestDecisionDedupe_DelayedDuplicateLeavesRunClocks_PG(t *testing.T) {
	d, st := effectsDoor(t)
	srv := d.srvs[0]
	allow := retryCases()[0]
	at := time.Now().UTC().Truncate(time.Microsecond)
	body, ids := batchBody(t, at, allow)
	if code := postBatchTo(t, srv, d.tok, body); code != http.StatusAccepted {
		t.Fatalf("first delivery = %d", code)
	}
	if touches, stamps := st.writes(); touches != 1 || stamps != 1 {
		t.Fatalf("after the first delivery: %d touches and %d activity stamps, want 1 and 1", touches, stamps)
	}

	pastDebounce(srv, d.run)
	if code := postBatchTo(t, srv, d.tok, body); code != http.StatusAccepted {
		t.Fatalf("duplicate batch = %d", code)
	}
	if code := postSingleFallback(t, srv, d.tok, allow, ids[0], at); code != http.StatusAccepted {
		t.Fatalf("duplicate single fallback = %d", code)
	}
	if touches, stamps := st.writes(); touches != 1 || stamps != 1 {
		t.Fatalf("after the duplicates: %d touches and %d activity stamps, want the first delivery's 1 and 1", touches, stamps)
	}
	d.wantOnce(t, "delayed duplicate", ids...)

	// Control: past the debounce, a decision that is new does write them.
	fresh, freshIDs := batchBody(t, at, allow)
	if code := postBatchTo(t, srv, d.tok, fresh); code != http.StatusAccepted {
		t.Fatalf("a new decision = %d", code)
	}
	if touches, stamps := st.writes(); touches != 2 || stamps != 2 {
		t.Fatalf("after a new decision: %d touches and %d activity stamps, want 2 and 2", touches, stamps)
	}
	d.wantOnce(t, "new decision", freshIDs...)
}

// A fault, then a recovery, then the fault delivered again (a duplicate of the first, by batch and by single
// fallback): the run's failure hint stays cleared, and each decision has one row.
func TestDecisionDedupe_DuplicateFaultAfterRecoveryKeepsHintCleared_PG(t *testing.T) {
	d, st := effectsDoor(t)
	srv := d.srvs[0]
	bedrock := func(fault string) egress.DecisionLog {
		return egress.DecisionLog{
			Request:       egress.Request{Host: "bedrock-runtime.us-east-1.amazonaws.com", Port: 443, Method: http.MethodPost, Path: "/model/m/converse"},
			Decision:      egress.Allow,
			RuleSource:    "scan:mitm",
			UpstreamFault: fault,
		}
	}
	at := time.Now().UTC().Truncate(time.Microsecond)
	faultBody, faultIDs := batchBody(t, at, bedrock("AccessDeniedException"))
	okBody, okIDs := batchBody(t, at, bedrock("recovered"))

	if code := postBatchTo(t, srv, d.tok, faultBody); code != http.StatusAccepted {
		t.Fatalf("fault = %d", code)
	}
	if st.currentHint() == "" {
		t.Fatal("the first delivery of a fault set no hint")
	}
	if code := postBatchTo(t, srv, d.tok, okBody); code != http.StatusAccepted {
		t.Fatalf("recovery = %d", code)
	}
	if h := st.currentHint(); h != "" {
		t.Fatalf("hint after the recovery = %q, want cleared", h)
	}

	if code := postBatchTo(t, srv, d.tok, faultBody); code != http.StatusAccepted {
		t.Fatalf("duplicate fault batch = %d", code)
	}
	if code := postSingleFallback(t, srv, d.tok, bedrock("AccessDeniedException"), faultIDs[0], at); code != http.StatusAccepted {
		t.Fatalf("duplicate fault single fallback = %d", code)
	}
	if h := st.currentHint(); h != "" {
		t.Fatalf("hint after a duplicate of the fault = %q, want it to stay cleared", h)
	}
	d.wantOnce(t, "fault, recovery, duplicate", append(faultIDs, okIDs...)...)
}
