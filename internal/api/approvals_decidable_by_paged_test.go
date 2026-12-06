// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// decidablePageApprovals is ruleApprovals that pages its candidates as the database does, and records each query.
type decidablePageApprovals struct {
	*ruleApprovals
	queries []store.DecidableCandidateQuery
}

func (p *decidablePageApprovals) ListPendingDecidableCandidates(_ context.Context, q store.DecidableCandidateQuery) ([]types.ApprovalRequest, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.queries = append(p.queries, q)
	var all []types.ApprovalRequest
	for _, ap := range p.byID {
		if ap.State != types.ApprovalPending || q.RunID != uuid.Nil && ap.RunID != q.RunID {
			continue
		}
		if a := q.After; a != nil && !(ap.RequestedAt.Before(a.RequestedAt) || ap.RequestedAt.Equal(a.RequestedAt) && ap.ID.String() < a.ID.String()) {
			continue
		}
		all = append(all, ap)
	}
	slices.SortFunc(all, func(a, b types.ApprovalRequest) int {
		if c := b.RequestedAt.Compare(a.RequestedAt); c != 0 {
			return c
		}
		return strings.Compare(b.ID.String(), a.ID.String())
	})
	if len(all) > q.Limit {
		all = all[:q.Limit]
	}
	return all, nil
}

// seedAged seeds n PENDING rows of kind on run, newest first from at.
func (f *dcFix) seedAged(kind types.ApprovalKind, run uuid.UUID, n int, at time.Time) {
	f.aps.mu.Lock()
	defer f.aps.mu.Unlock()
	for i := range n {
		ap := types.ApprovalRequest{ID: uuid.New(), RunID: run, Kind: kind, State: types.ApprovalPending, RequestedAt: at.Add(-time.Duration(i) * time.Millisecond)}
		if kind == types.ApprovalEgressDomain {
			ap.RequestedScope = []byte(`{"host":"` + dcHost + `"}`)
		} else {
			ap.RequestedScope = []byte(`{}`)
		}
		f.aps.byID[ap.ID] = ap
	}
}

// TestDecidableByMePagesInTheDatabase: a store that pages is asked for the run's rows alone and for one more than
// the cap; more is read only while the live checks left the list short (newer rows nobody decides come first
// here), and a list that fills the cap is cut there and says so.
func TestDecidableByMePagesInTheDatabase(t *testing.T) {
	f := newDCFix(t)
	pager := &decidablePageApprovals{ruleApprovals: f.aps}
	f.srv.cfg.Approvals = pager
	now := time.Now().UTC()
	f.seedAged(types.ApprovalCredentialReauth, f.run.ID, maxDecidableByMe+1, now) // no one decides these
	f.seedAged(types.ApprovalEgressDomain, f.run.ID, 3, now.Add(-time.Hour))
	other := uuid.New()
	f.seedAged(types.ApprovalEgressDomain, other, 2, now.Add(-2*time.Hour))

	w, rows := f.inbox(dcSecurity(t, dcSec), "?decidable_by=me&run_id="+f.run.ID.String())
	if w.Code != http.StatusOK || len(rows) != 3 {
		t.Fatalf("decidable_by=me&run_id=: %d, %d rows, want 200 and the 3 egress rows past the first page (%s)", w.Code, len(rows), w.Body)
	}
	if len(pager.queries) != 2 {
		t.Fatalf("%d queries, want 2: the first page, then the page after its last row", len(pager.queries))
	}
	if q := pager.queries[0]; q.RunID != f.run.ID || q.Limit != maxDecidableByMe+1 || q.After != nil || q.Scoped {
		t.Errorf("first query = %+v, want the run, a limit of the cap plus one, no cursor and every run's scope", q)
	}
	if q := pager.queries[1]; q.After == nil || q.RunID != f.run.ID {
		t.Errorf("second query = %+v, want a cursor and the run", q)
	}
}

// TestDecidableByMeCutsAtTheCapInTheFirstPage: a list of more decidable rows than the cap is cut at the cap, says
// so, and reads one page.
func TestDecidableByMeCutsAtTheCapInTheFirstPage(t *testing.T) {
	f := newDCFix(t)
	pager := &decidablePageApprovals{ruleApprovals: f.aps}
	f.srv.cfg.Approvals = pager
	f.seedAged(types.ApprovalEgressDomain, f.run.ID, maxDecidableByMe+3, time.Now().UTC())
	w, rows := f.inbox(dcSecurity(t, dcSec), "?decidable_by=me")
	if w.Code != http.StatusOK || len(rows) != maxDecidableByMe || w.Header().Get("X-Wardyn-Truncated") != "true" {
		t.Errorf("a full list: %d, %d rows, truncated %q, want 200, %d and true", w.Code, len(rows), w.Header().Get("X-Wardyn-Truncated"), maxDecidableByMe)
	}
	if len(pager.queries) != 1 || pager.queries[0].RunID != uuid.Nil {
		t.Errorf("a full list read %d pages (%+v), want one for every run", len(pager.queries), pager.queries)
	}
}

// decidableRunReadFails is decidersStore whose GetRun answers err.
type decidableRunReadFails struct {
	*decidersStore
	err error
}

func (s *decidableRunReadFails) GetRun(context.Context, uuid.UUID) (types.AgentRun, error) {
	return types.AgentRun{}, s.err
}

// TestDecidableByMeRunReadFailure: a run that cannot be read is a retryable error, never an approval left out of
// a list that reads as complete; a run that is gone is left out.
func TestDecidableByMeRunReadFailure(t *testing.T) {
	f := newDCFix(t)
	f.hold(types.DeciderKindEgressDomain)
	f.srv.cfg.Store = &decidableRunReadFails{decidersStore: f.st, err: errors.New("run store down")}
	w, _ := f.inbox(dcSecurity(t, dcSec), "?decidable_by=me")
	if w.Code != http.StatusServiceUnavailable || wireReason(t, w) != reasonRunUnreadable {
		t.Errorf("a run that cannot be read: %d %s, want 503 %s", w.Code, w.Body, reasonRunUnreadable)
	}
	f.srv.cfg.Store = &decidableRunReadFails{decidersStore: f.st, err: store.ErrNotFound}
	w, rows := f.inbox(dcSecurity(t, dcSec), "?decidable_by=me")
	if w.Code != http.StatusOK || len(rows) != 0 {
		t.Errorf("a run that is gone: %d, %d rows, want 200 and none (%s)", w.Code, len(rows), w.Body)
	}
}
