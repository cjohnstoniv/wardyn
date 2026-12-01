// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package approval_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/approval"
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
	n, err := approval.ClosePolicyStaleForRun(ctx, st, runID, 2)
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
	if n, err := approval.ClosePolicyStaleForRun(ctx, failing, runID, 2); err == nil || n != 0 || len(failing.audit) != 0 {
		t.Errorf("a store error: %d, %v, %d audit rows; want the error and nothing written", n, err, len(failing.audit))
	}

	plain := &fakeStore{}
	if n, err := approval.ClosePolicyStaleForRun(ctx, plain, runID, 2); err != nil || n != 0 || len(plain.audit) != 0 {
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
	if got, err := approval.CloseStale(ctx, st, row.ID); err != nil || got.ID != row.ID {
		t.Fatalf("close = %+v, %v; want the closed row", got, err)
	}
	if len(st.audit) != 1 || st.audit[0].Action != "approval.cancel" || st.audit[0].Target != row.ID.String() {
		t.Fatalf("audit = %+v; want one approval.cancel on the row", st.audit)
	}
	current := &staleCloserStore{fakeStore: &fakeStore{}, err: types.ErrApprovalPolicyCurrent}
	if _, err := approval.CloseStale(ctx, current, row.ID); !errors.Is(err, types.ErrApprovalPolicyCurrent) || len(current.audit) != 0 {
		t.Errorf("current again: %v, %d audit rows; want ErrApprovalPolicyCurrent and none", err, len(current.audit))
	}
	plain := &fakeStore{}
	if _, err := approval.CloseStale(ctx, plain, row.ID); !errors.Is(err, types.ErrApprovalPolicyCurrent) || len(plain.audit) != 0 {
		t.Errorf("a store without the method: %v, %d audit rows; want ErrApprovalPolicyCurrent and none", err, len(plain.audit))
	}
}
