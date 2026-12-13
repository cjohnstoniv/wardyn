// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/identity"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// runCloseRecorder is an ApprovalService that records each ClosePolicyStaleForRun call.
type runCloseRecorder struct {
	ApprovalService
	mu    sync.Mutex
	runs  []uuid.UUID
	gens  []int
	count int
}

func (r *runCloseRecorder) ClosePolicyStaleForRun(_ context.Context, runID uuid.UUID, gen int) (int, <-chan struct{}, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.runs, r.gens = append(r.runs, runID), append(r.gens, gen)
	done := make(chan struct{})
	close(done)
	return r.count, done, nil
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

// reportOrder is the order a report's steps ran in: the pause flag, the answer, the close and the resume check.
type reportOrder struct {
	mu    sync.Mutex
	steps []string
}

func (o *reportOrder) add(step string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.steps = append(o.steps, step)
}

func (o *reportOrder) after(step string) []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	for i, s := range o.steps {
		if s == step {
			return append([]string(nil), o.steps[i+1:]...)
		}
	}
	return nil
}

// pauserShim makes a store a store.RunPauser one level down, so the readback store's own methods win; none of its
// methods is reached while the run is not paused.
type pauserShim struct{ store.RunPauser }

// pausesFailOnceStore is the readback store with the recovery methods and a run pauser, whose first pause-flag write
// fails. It notes each pause-flag write and each run read in order.
type pausesFailOnceStore struct {
	*readbackStore
	pauserShim
	order  *reportOrder
	failed bool
}

func (s *pausesFailOnceStore) RunRecoveryLineage(context.Context, uuid.UUID) (store.TokenLineage, error) {
	return store.TokenLineage{}, nil
}

func (s *pausesFailOnceStore) StampRunTokenRecovered(context.Context, uuid.UUID, string, string, []byte) (bool, error) {
	return false, nil
}

func (s *pausesFailOnceStore) RunRecoveryCheck(context.Context, uuid.UUID, bool) (store.RecoveryCheck, error) {
	return store.RecoveryCheck{}, nil
}

func (s *pausesFailOnceStore) RecordProxyPauses(ctx context.Context, start store.ProxyStart, pauses bool) (bool, error) {
	if !s.failed {
		s.failed = true
		return false, errors.New("write failed")
	}
	s.order.add("pauses")
	return s.readbackStore.RecordProxyPauses(ctx, start, pauses)
}

func (s *pausesFailOnceStore) GetRun(ctx context.Context, id uuid.UUID) (types.AgentRun, error) {
	s.order.add("get run")
	return s.readbackStore.GetRun(ctx, id)
}

// orderedRecorder notes when the answer's status is written.
type orderedRecorder struct {
	*httptest.ResponseRecorder
	order *reportOrder
}

func (r orderedRecorder) WriteHeader(code int) {
	r.order.add("answer")
	r.ResponseRecorder.WriteHeader(code)
}

// orderedCloseRecorder is a runCloseRecorder that notes its close in the order, and whether the answer it watches
// was complete (a Content-Length) and flushed when the close began.
type orderedCloseRecorder struct {
	*runCloseRecorder
	order  *reportOrder
	answer *httptest.ResponseRecorder
}

func (r orderedCloseRecorder) ClosePolicyStaleForRun(ctx context.Context, runID uuid.UUID, gen int) (int, <-chan struct{}, error) {
	step := "close"
	if r.answer != nil && (r.answer.Header().Get("Content-Length") == "" || !r.answer.Flushed) {
		step = "close before a complete, flushed answer"
	}
	r.order.add(step)
	return r.runCloseRecorder.ClosePolicyStaleForRun(ctx, runID, gen)
}

// A report that enforces the start but fails to write the pause flag answers 503 before any close; the proxy's repeat
// finds the start already enforced, writes the flag, answers, and only then asks for the close, after which the
// paused-run check reads the run (approvalClosed).
func TestReadback_RepeatedReportClosesAfterAPauseFlagFailure(t *testing.T) {
	f := newReadbackFixture(t)
	order := &reportOrder{}
	f.srv.cfg.Store = &pausesFailOnceStore{readbackStore: f.rb, order: order}
	rec := &runCloseRecorder{ApprovalService: f.srv.cfg.Approvals, count: 1}
	closer := &orderedCloseRecorder{runCloseRecorder: rec, order: order}
	f.srv.cfg.Approvals = closer
	ctx := context.Background()
	const gen = 2
	if _, err := f.rb.BeginProxyStart(ctx, f.run.ID, gen, "jti-gen2", store.ProxyStartExpected, true); err != nil {
		t.Fatalf("begin: %v", err)
	}
	sha := hashHex([]byte("the edited policy"))
	if _, err := f.rb.AnswerProxyStart(ctx, f.run.ID, gen, sha, proxyReportGrace); err != nil {
		t.Fatalf("answer: %v", err)
	}
	if code, _ := postLoaded(t, f.srv, f.run.ID, "jti-gen2", sha); code != http.StatusServiceUnavailable {
		t.Fatalf("report whose flag write failed: %d, want 503", code)
	}
	if runs, _ := rec.calls(); len(runs) != 0 {
		t.Fatalf("a report answered 503 asked to close %d times, want none", len(runs))
	}
	order.mu.Lock()
	order.steps = nil
	order.mu.Unlock()

	body, _ := json.Marshal(map[string]any{"config_sha256": sha, "proxy_version": "0.10.0-rc.18"})
	req := httptest.NewRequest(http.MethodPost, "/api/v1/internal/proxy/loaded", strings.NewReader(string(body)))
	req = req.WithContext(contextWithClaims(req.Context(), &identity.Claims{RunID: f.run.ID, JTI: "jti-gen2"}))
	w := orderedRecorder{ResponseRecorder: httptest.NewRecorder(), order: order}
	closer.answer = w.ResponseRecorder
	f.srv.handleInternalProxyLoaded(w, req)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"enforced"`) {
		t.Fatalf("repeated report: %d %s, want 200 enforced", w.Code, w.Body.String())
	}
	runs, gens := rec.calls()
	if len(runs) != 1 || runs[0] != f.run.ID || gens[0] != gen {
		t.Fatalf("close calls = %v %v, want one for run %s generation %d", runs, gens, f.run.ID, gen)
	}
	if after := order.after("pauses"); len(after) < 3 || after[0] != "answer" || after[1] != "close" || !slices.Contains(after[2:], "get run") {
		t.Fatalf("steps after the pause flag = %v; want the answer, then the close, then the paused-run check's read", after)
	}
}
