// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"net/http"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
)

// runCloseRecorder is an ApprovalService that records each ClosePolicyStaleForRun call.
type runCloseRecorder struct {
	ApprovalService
	mu    sync.Mutex
	runs  []uuid.UUID
	gens  []int
	count int
}

func (r *runCloseRecorder) ClosePolicyStaleForRun(_ context.Context, runID uuid.UUID, gen int) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.runs, r.gens = append(r.runs, runID), append(r.gens, gen)
	return r.count, nil
}

func (r *runCloseRecorder) calls() ([]uuid.UUID, []int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]uuid.UUID(nil), r.runs...), append([]int(nil), r.gens...)
}

// A run's stale approvals are closed once its new generation is enforced, never before: a report that leaves the
// start pending asks nothing, and the driver's matching answer that enforces it asks once for that run and generation.
func TestReadback_EnforcedStartClosesStaleApprovals(t *testing.T) {
	f := newReadbackFixture(t)
	rec := &runCloseRecorder{ApprovalService: f.srv.cfg.Approvals, count: 1}
	f.srv.cfg.Approvals = rec
	ctx := context.Background()
	const gen = 2
	if _, err := f.rb.BeginProxyStart(ctx, f.run.ID, gen, "jti-gen2", store.ProxyStartExpected, true); err != nil {
		t.Fatalf("begin: %v", err)
	}
	sha := hashHex([]byte("the edited policy"))
	if code, state := postLoaded(t, f.srv, f.run.ID, "jti-gen2", sha); code != http.StatusAccepted || state != "pending" {
		t.Fatalf("report before the answer: %d %q, want 202 pending", code, state)
	}
	if runs, _ := rec.calls(); len(runs) != 0 {
		t.Fatalf("a pending start asked to close %d times, want none", len(runs))
	}
	ok, why, _ := f.srv.proxyStartAnswered(ctx, f.run.ID, proxyStartRec{active: true, gen: gen, mode: store.ProxyStartExpected}, sha)
	if !ok {
		t.Fatalf("answer: refused (%s), want enforced", why)
	}
	runs, gens := rec.calls()
	if len(runs) != 1 || runs[0] != f.run.ID || gens[0] != gen {
		t.Fatalf("close calls = %v %v, want one for run %s generation %d", runs, gens, f.run.ID, gen)
	}
}

// The answer first, then the report that enforces the start: the report's handler asks once, after its answer.
func TestReadback_ReportAfterTheAnswerClosesStaleApprovals(t *testing.T) {
	f := newReadbackFixture(t)
	rec := &runCloseRecorder{ApprovalService: f.srv.cfg.Approvals, count: 1}
	f.srv.cfg.Approvals = rec
	ctx := context.Background()
	const gen = 2
	if _, err := f.rb.BeginProxyStart(ctx, f.run.ID, gen, "jti-gen2", store.ProxyStartExpected, true); err != nil {
		t.Fatalf("begin: %v", err)
	}
	sha := hashHex([]byte("the edited policy"))
	if _, err := f.rb.AnswerProxyStart(ctx, f.run.ID, gen, sha, proxyReportGrace); err != nil {
		t.Fatalf("answer: %v", err)
	}
	if runs, _ := rec.calls(); len(runs) != 0 {
		t.Fatalf("an answer that left the start pending asked to close %d times, want none", len(runs))
	}
	if code, state := postLoaded(t, f.srv, f.run.ID, "jti-gen2", sha); code != http.StatusOK || state != "enforced" {
		t.Fatalf("report after the answer: %d %q, want 200 enforced", code, state)
	}
	runs, gens := rec.calls()
	if len(runs) != 1 || runs[0] != f.run.ID || gens[0] != gen {
		t.Fatalf("close calls = %v %v, want one for run %s generation %d", runs, gens, f.run.ID, gen)
	}
}
