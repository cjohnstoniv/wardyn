// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// attentionDecidersApprovals is ruleApprovals that also answers the attention projection's read.
type attentionDecidersApprovals struct{ *ruleApprovals }

func (a attentionDecidersApprovals) ListPendingApprovalsForRuns(_ context.Context, ids []uuid.UUID) ([]types.ApprovalRequest, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []types.ApprovalRequest
	for _, ap := range a.byID {
		if ap.State == types.ApprovalPending && slices.Contains(ids, ap.RunID) {
			out = append(out, ap)
		}
	}
	return out, nil
}

func (a attentionDecidersApprovals) CountPendingApprovals(context.Context) (int, error) {
	return 0, nil
}

func (a attentionDecidersApprovals) CountPendingApprovalsByRunCreator(context.Context, string) (int, error) {
	return 0, nil
}

// decidersReads is decidersStore that counts each read of the deciders rules.
type decidersReads struct {
	*decidersStore
	reads atomic.Int32
}

func (s *decidersReads) ListUnitDeciders(ctx context.Context) ([]types.UnitDeciders, error) {
	s.reads.Add(1)
	return s.decidersStore.ListUnitDeciders(ctx)
}

// TestAttentionReadsTheDecidersOncePerPage: the attention view of a page of runs, each holding an approval a
// unit's deciders rule governs, reads the rules once for the page, not once per held approval.
func TestAttentionReadsTheDecidersOncePerPage(t *testing.T) {
	f := newDCFix(t)
	f.st.setRules(f.root.ID, dcRule(types.DeciderKindMCPCall, types.DeciderOwner))
	counter := &decidersReads{decidersStore: f.st}
	f.srv.cfg.Store = counter
	f.srv.cfg.Approvals = attentionDecidersApprovals{f.aps}

	var runs []types.AgentRun
	for range 3 {
		run := types.AgentRun{ID: uuid.New(), CreatedBy: dcOwner, State: types.RunRunning, UnitID: &f.team.ID}
		runs = append(runs, run)
		ap := f.hold(types.DeciderKindMCPCall)
		ap.RunID = run.ID
		f.aps.mu.Lock()
		f.aps.byID[ap.ID] = ap
		f.aps.mu.Unlock()
	}
	req := httptest.NewRequest(http.MethodGet, "/api/v1/runs", nil).WithContext(memberCtxFor(dcOwner))
	if err := f.srv.projectAttention(req, runs, false); err != nil {
		t.Fatal(err)
	}
	if got := counter.reads.Load(); got != 1 {
		t.Errorf("the deciders rules were read %d times for 3 held approvals, want once", got)
	}
}
