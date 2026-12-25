// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package approval_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/approval"
	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// runCloserStore answers ClosePolicyStaleForRun with closed, or err, and keeps the arguments it was asked with.
type runCloserStore struct {
	*fakeStore
	closed []types.ApprovalRequest
	err    error
	runID  uuid.UUID
	gen    int
}

func (r *runCloserStore) ClosePolicyStaleForRun(_ context.Context, runID uuid.UUID, gen int) ([]types.ApprovalRequest, error) {
	r.runID, r.gen = runID, gen
	return r.closed, r.err
}

// ClosePolicyStaleForRun: each row the store closed gets exactly one approval.cancel row in the refused decision's
// shape; a store error writes none; a store without the method closes nothing.
func TestClosePolicyStaleForRun(t *testing.T) {
	ctx := context.Background()
	runID := uuid.New()
	closedRow := func(kind types.ApprovalKind) types.ApprovalRequest {
		return types.ApprovalRequest{ID: uuid.New(), RunID: runID, Kind: kind, State: types.ApprovalCancelled,
			DecidedBy: "system", Reason: "policy_changed", PolicyGeneration: 1, PolicyDigest: "d1"}
	}
	rows := []types.ApprovalRequest{closedRow(types.ApprovalEgressDomain), closedRow(types.ApprovalToolCall)}
	st := &runCloserStore{fakeStore: &fakeStore{}, closed: rows}
	n, recorded, err := approval.ClosePolicyStaleForRun(ctx, st, runID, 2)
	<-recorded
	if err != nil || n != 2 || st.runID != runID || st.gen != 2 {
		t.Fatalf("close = %d, %v (asked run %s gen %d); want 2 for run %s gen 2", n, err, st.runID, st.gen, runID)
	}
	if len(st.audit) != len(rows) {
		t.Fatalf("audit rows = %d, want %d", len(st.audit), len(rows))
	}
	for i, ev := range st.audit {
		want := approval.PolicyCancelEvent(rows[i])
		if ev.Action != "approval.cancel" || ev.Target != rows[i].ID.String() || ev.ActorType != want.ActorType || ev.Actor != want.Actor {
			t.Errorf("row %d: %s %s by %s/%s; want approval.cancel on %s by %s/%s", i, ev.Action, ev.Target, ev.ActorType, ev.Actor,
				rows[i].ID, want.ActorType, want.Actor)
		}
		var data map[string]any
		if err := json.Unmarshal(ev.Data, &data); err != nil || data["reason"] != "policy_changed" || data["approval_id"] != rows[i].ID.String() {
			t.Errorf("row %d data = %v, %v; want reason policy_changed and its approval id", i, data, err)
		}
	}

	failing := &runCloserStore{fakeStore: &fakeStore{}, closed: rows, err: errors.New("boom")}
	if n, recorded, err := approval.ClosePolicyStaleForRun(ctx, failing, runID, 2); err == nil || n != 0 || len(failing.audit) != 0 || !isClosed(recorded) {
		t.Errorf("a store error: %d, %v, %d audit rows; want the error and nothing written", n, err, len(failing.audit))
	}

	plain := &fakeStore{}
	if n, recorded, err := approval.ClosePolicyStaleForRun(ctx, plain, runID, 2); err != nil || n != 0 || len(plain.audit) != 0 || !isClosed(recorded) {
		t.Errorf("a store without the method: %d, %v, %d audit rows; want nothing", n, err, len(plain.audit))
	}
}

// staleCloserStore answers CloseApprovalPolicyStale with closed, or err.
type staleCloserStore struct {
	*fakeStore
	closed types.ApprovalRequest
	err    error
}

func (s *staleCloserStore) CloseApprovalPolicyStale(context.Context, uuid.UUID) (types.ApprovalRequest, error) {
	return s.closed, s.err
}

// CloseStale: a row the store closed gets one approval.cancel row; a row current again answers
// ErrApprovalPolicyCurrent and writes none; a store without the method closes nothing and answers the same.
func TestCloseStale(t *testing.T) {
	ctx := context.Background()
	row := types.ApprovalRequest{ID: uuid.New(), RunID: uuid.New(), Kind: types.ApprovalEgressDomain, State: types.ApprovalCancelled,
		DecidedBy: "system", Reason: "policy_changed", PolicyGeneration: 1, PolicyDigest: "d1"}
	st := &staleCloserStore{fakeStore: &fakeStore{}, closed: row}
	if got, err := approval.CloseStale(ctx, st, row.ID, types.ActorHuman, "owner@example.com", "no longer needed"); err != nil || got.ID != row.ID {
		t.Fatalf("close = %+v, %v; want the closed row", got, err)
	}
	if len(st.audit) != 1 || st.audit[0].Action != "approval.cancel" || st.audit[0].Target != row.ID.String() ||
		st.audit[0].ActorType != types.ActorHuman || st.audit[0].Actor != "owner@example.com" {
		t.Fatalf("audit = %+v; want one approval.cancel on the row, by the person who closed it", st.audit)
	}
	var data map[string]any
	if err := json.Unmarshal(st.audit[0].Data, &data); err != nil || data["reason"] != "policy_changed" || data["comment"] != "no longer needed" || data["closed_by"] != nil {
		t.Errorf("data = %v, %v; want reason policy_changed, the typed comment, and the person only in the actor column", data, err)
	}
	bare := &staleCloserStore{fakeStore: &fakeStore{}, closed: row}
	if _, err := approval.CloseStale(ctx, bare, row.ID, types.ActorHuman, "owner@example.com", ""); err != nil || len(bare.audit) != 1 || strings.Contains(string(bare.audit[0].Data), "comment") {
		t.Errorf("a close with no reason typed: %v, %+v; want one row with no comment", err, bare.audit)
	}
	current := &staleCloserStore{fakeStore: &fakeStore{}, err: types.ErrApprovalPolicyCurrent}
	if _, err := approval.CloseStale(ctx, current, row.ID, types.ActorHuman, "owner@example.com", "no longer needed"); !errors.Is(err, types.ErrApprovalPolicyCurrent) || len(current.audit) != 0 {
		t.Errorf("current again: %v, %d audit rows; want ErrApprovalPolicyCurrent and none", err, len(current.audit))
	}
	plain := &fakeStore{}
	if _, err := approval.CloseStale(ctx, plain, row.ID, types.ActorHuman, "owner@example.com", "no longer needed"); !errors.Is(err, types.ErrApprovalPolicyCurrent) || len(plain.audit) != 0 {
		t.Errorf("a store without the method: %v, %d audit rows; want ErrApprovalPolicyCurrent and none", err, len(plain.audit))
	}
}

// isClosed reports whether ch is already closed.
func isClosed(ch <-chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// blockingRecorder is a runCloserStore whose Record waits for release, as a slow audit sink does.
type blockingRecorder struct {
	*runCloserStore
	release chan struct{}
}

func (b *blockingRecorder) Record(ctx context.Context, ev types.AuditEvent) error {
	<-b.release
	return b.runCloserStore.Record(ctx, ev)
}

// ClosePolicyStaleForRun returns once the store close is done, whatever the audit write costs: a caller whose context
// is already cancelled is not held by a recorder that blocks, and every approval.cancel row is still written once the
// recorder answers.
func TestClosePolicyStaleForRunDoesNotWaitOnTheAuditWrite(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	runID := uuid.New()
	rows := []types.ApprovalRequest{
		{ID: uuid.New(), RunID: runID, Kind: types.ApprovalEgressDomain, State: types.ApprovalCancelled, DecidedBy: "system", Reason: "policy_changed"},
		{ID: uuid.New(), RunID: runID, Kind: types.ApprovalToolCall, State: types.ApprovalCancelled, DecidedBy: "system", Reason: "policy_changed"},
	}
	st := &blockingRecorder{runCloserStore: &runCloserStore{fakeStore: &fakeStore{}, closed: rows}, release: make(chan struct{})}
	returned := make(chan struct{})
	var recorded <-chan struct{}
	go func() {
		defer close(returned)
		var n int
		var err error
		n, recorded, err = approval.ClosePolicyStaleForRun(ctx, st, runID, 2)
		if err != nil || n != 2 {
			t.Errorf("close = %d, %v; want 2", n, err)
		}
	}()
	select {
	case <-returned:
	case <-time.After(5 * time.Second):
		t.Fatal("the close waited on the blocked audit write")
	}
	if isClosed(recorded) || len(st.audit) != 0 {
		t.Fatalf("the rows were written before the recorder answered")
	}
	close(st.release)
	select {
	case <-recorded:
	case <-time.After(5 * time.Second):
		t.Fatal("the audit write never finished")
	}
	if len(st.audit) != len(rows) {
		t.Fatalf("audit rows = %d, want %d despite the cancelled context", len(st.audit), len(rows))
	}
}

// deferringStore is a runCloserStore that batches as the daemon's audit chain does when its primary insert fails: each
// row's sink emit is handed to audit.DeferEmit, then the spool keeps the row. The sink waits for sinkGate.
type deferringStore struct {
	*runCloserStore
	sinkGate chan struct{}
	mu       sync.Mutex
	order    []string
}

func (d *deferringStore) note(step string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.order = append(d.order, step)
}

func (d *deferringStore) steps() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return append([]string(nil), d.order...)
}

func (d *deferringStore) RecordBatch(ctx context.Context, evs []types.AuditEvent) error {
	for range evs {
		audit.DeferEmit(ctx, func(context.Context) { <-d.sinkGate; d.note("sink") })
	}
	for _, ev := range evs {
		d.note("spool")
		audit.NoteBatch(ctx, ev.ID, audit.BatchSpooled)
	}
	return nil
}

// With the primary insert failed and a sink delayed, the spool keeps every row first; the sinks run only after it.
func TestClosePolicyStaleForRunSpoolsBeforeTheSinks(t *testing.T) {
	runID := uuid.New()
	rows := []types.ApprovalRequest{
		{ID: uuid.New(), RunID: runID, Kind: types.ApprovalEgressDomain, State: types.ApprovalCancelled, DecidedBy: "system", Reason: "policy_changed"},
		{ID: uuid.New(), RunID: runID, Kind: types.ApprovalToolCall, State: types.ApprovalCancelled, DecidedBy: "system", Reason: "policy_changed"},
	}
	st := &deferringStore{runCloserStore: &runCloserStore{fakeStore: &fakeStore{}, closed: rows}, sinkGate: make(chan struct{})}
	_, recorded, err := approval.ClosePolicyStaleForRun(context.Background(), st, runID, 2)
	if err != nil {
		t.Fatalf("close: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(st.steps()) < len(rows) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := st.steps(); len(got) != len(rows) || got[0] != "spool" || got[1] != "spool" {
		t.Fatalf("steps while the sink is held = %v; want both rows spooled and no sink yet", got)
	}
	close(st.sinkGate)
	<-recorded
	if got := st.steps(); len(got) != 2*len(rows) || got[2] != "sink" || got[3] != "sink" {
		t.Fatalf("steps = %v; want the two spools, then the two sinks", got)
	}
}
