// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sort"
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

func (p *decidablePageApprovals) ListPendingDecidableCandidates(ctx context.Context, q store.DecidableCandidateQuery) ([]store.DecidableCandidate, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.queries = append(p.queries, q)
	var all []store.DecidableCandidate
	for _, ap := range p.byID {
		if ap.State != types.ApprovalPending || q.RunID != uuid.Nil && ap.RunID != q.RunID {
			continue
		}
		if a := q.After; a != nil && !(ap.RequestedAt.Before(a.RequestedAt) || ap.RequestedAt.Equal(a.RequestedAt) && ap.ID.String() > a.ID.String()) {
			continue
		}
		c := store.DecidableCandidate{ApprovalRequest: ap}
		if q.Scoped {
			run, err := p.store.GetRun(ctx, ap.RunID)
			c.Mine = err == nil && run.CreatedBy == q.Creator
			if err != nil || !c.Mine && (run.UnitID == nil || !slices.Contains(q.Units, *run.UnitID)) {
				continue
			}
		}
		all = append(all, c)
	}
	slices.SortFunc(all, func(a, b store.DecidableCandidate) int {
		if c := b.RequestedAt.Compare(a.RequestedAt); c != 0 {
			return c
		}
		return strings.Compare(a.ID.String(), b.ID.String())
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
	err   error
	reads int // the GetRun calls made
}

func (s *decidableRunReadFails) GetRun(context.Context, uuid.UUID) (types.AgentRun, error) {
	s.reads++
	return types.AgentRun{}, s.err
}

// decidableClockFails is decidersStore whose database clock cannot be read.
type decidableClockFails struct{ *decidersStore }

func (decidableClockFails) DatabaseNow(context.Context) (time.Time, error) {
	return time.Time{}, errors.New("clock down")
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

// TestDecidableByMeUnreadableRunNeedsAVisibleRow: an unreadable run answers 503 only for a row the caller could
// see, so the same store failure answers a caller with a hidden hold what it answers one with nothing waiting.
func TestDecidableByMeUnreadableRunNeedsAVisibleRow(t *testing.T) {
	f := newDCFix(t)
	dcInboxRules(f)
	f.srv.cfg.Approvals = &decidablePageApprovals{ruleApprovals: f.aps}
	failing := &decidableRunReadFails{decidersStore: f.st, err: errors.New("run store down")}
	empty := newDCFix(t) // the same caller and the same failure, with nothing waiting
	empty.srv.cfg.Approvals = &decidablePageApprovals{ruleApprovals: empty.aps}
	empty.srv.cfg.Store = &decidableRunReadFails{decidersStore: empty.st, err: errors.New("run store down")}
	f.hold(types.DeciderKindEgressDomain) // on the unit's run, which dcOther neither owns nor decides for
	f.srv.cfg.Store = failing

	hidden, _ := f.inbox(dcMember(t, dcOther), "?decidable_by=me")
	none, _ := empty.inbox(dcMember(t, dcOther), "?decidable_by=me")
	if hidden.Code != http.StatusOK || none.Code != http.StatusOK || hidden.Body.String() != none.Body.String() {
		t.Errorf("a hidden hold: %d %s, nothing waiting: %d %s, want the same 200 answer", hidden.Code, hidden.Body, none.Code, none.Body)
	}
	// Someone the unit's rule names (a unit admin) sees the hold while the run reads, and while it does not gets the
	// same short list as anyone else: the list says nothing of what it could not show.
	admin := dcMember(t, dcAdmin)
	if w, rows := empty.inbox(admin, "?decidable_by=me"); w.Code != http.StatusOK || len(rows) != 0 {
		t.Fatalf("a named decider, nothing waiting: %d, %d rows", w.Code, len(rows))
	}
	if w, rows := f.inbox(admin, "?decidable_by=me"); w.Code != http.StatusOK || len(rows) != 0 {
		t.Errorf("a named decider with the run unreadable: %d, %d rows %s, want 200 and a short (empty) list", w.Code, len(rows), w.Body)
	}
	f.srv.cfg.Store = f.st
	if w, rows := f.inbox(admin, "?decidable_by=me"); w.Code != http.StatusOK || len(rows) != 1 {
		t.Errorf("a named decider with the run readable: %d, %d rows, want the one hold", w.Code, len(rows))
	}
	f.srv.cfg.Store = failing
	for who, c := range map[string]*http.Cookie{"the run's owner": dcMember(t, dcOwner), "a security admin": dcSecurity(t, dcSec)} {
		if w, _ := f.inbox(c, "?decidable_by=me"); w.Code != http.StatusServiceUnavailable || wireReason(t, w) != reasonRunUnreadable {
			t.Errorf("%s with the run unreadable: %d %s, want 503 %s", who, w.Code, w.Body, reasonRunUnreadable)
		}
	}
}

// TestDecidableByMeStaleRowsTakeNoPlace: a pending approval whose run has ended, or whose wait has passed, is one
// the decide path refuses, so it neither fills the cap nor shows.
func TestDecidableByMeStaleRowsTakeNoPlace(t *testing.T) {
	f := newDCFix(t)
	f.srv.cfg.Approvals = &decidablePageApprovals{ruleApprovals: f.aps}
	ended := types.AgentRun{ID: uuid.New(), CreatedBy: dcOwner, State: types.RunCompleted, UnitID: &f.team.ID}
	f.st.mu.Lock()
	f.st.runs[ended.ID] = ended
	f.st.mu.Unlock()
	now := time.Now().UTC()
	f.seedAged(types.ApprovalEgressDomain, ended.ID, maxDecidableByMe+1, now)
	f.seedAged(types.ApprovalEgressDomain, f.run.ID, maxDecidableByMe+1, now.Add(-time.Minute))
	past := now.Add(-time.Second)
	f.aps.mu.Lock()
	for id, ap := range f.aps.byID {
		if ap.RunID == f.run.ID {
			ap.ExpiresAt = &past
			f.aps.byID[id] = ap
		}
	}
	f.aps.mu.Unlock()
	live := f.hold(types.DeciderKindEgressDomain)
	w, rows := f.inbox(dcSecurity(t, dcSec), "?decidable_by=me")
	if w.Code != http.StatusOK || len(rows) != 1 || rows[0]["id"] != live.ID.String() || w.Header().Get("X-Wardyn-Truncated") != "" {
		t.Errorf("stale rows: %d, %d rows, truncated %q, want 200 and only %s", w.Code, len(rows), w.Header().Get("X-Wardyn-Truncated"), live.ID)
	}
}

// TestDecidableByMeNilRunID: an explicit all-zero run_id is refused, not read as no filter.
func TestDecidableByMeNilRunID(t *testing.T) {
	f := newDCFix(t)
	f.hold(types.DeciderKindEgressDomain)
	w, _ := f.inbox(dcSecurity(t, dcSec), "?decidable_by=me&run_id="+uuid.Nil.String())
	if w.Code != http.StatusBadRequest || wireReason(t, w) != reasonInvalidRunIDParam {
		t.Errorf("run_id of the nil uuid: %d %s, want 400 %s", w.Code, w.Body, reasonInvalidRunIDParam)
	}
}

// TestDecidableByMeCutsTiesByIDAscending: rows of one instant are cut at the cap in id order, with and without
// the database's paging, so the two reads keep the same rows. One set of rows serves both reads.
func TestDecidableByMeCutsTiesByIDAscending(t *testing.T) {
	f := newDCFix(t)
	f.seedAged(types.ApprovalEgressDomain, f.run.ID, maxDecidableByMe+5, time.Now().UTC())
	at := time.Now().UTC().Truncate(time.Second)
	f.aps.mu.Lock()
	want := make([]string, 0, len(f.aps.byID))
	for id, ap := range f.aps.byID {
		ap.RequestedAt = at
		f.aps.byID[id] = ap
		want = append(want, id.String())
	}
	f.aps.mu.Unlock()
	sort.Strings(want)
	want = want[:maxDecidableByMe]

	read := func() []string {
		_, rows := f.inbox(dcSecurity(t, dcSec), "?decidable_by=me")
		got := make([]string, len(rows))
		for i, r := range rows {
			got[i] = r["id"].(string)
		}
		return got
	}
	if got := read(); !slices.Equal(got, want) {
		t.Errorf("unpaged: the cut kept %d ids, not the lowest %d in order", len(got), len(want))
	}
	f.srv.cfg.Approvals = &decidablePageApprovals{ruleApprovals: f.aps}
	if got := read(); !slices.Equal(got, want) {
		t.Errorf("paged: the cut kept %d ids, not the lowest %d in order", len(got), len(want))
	}
}

// TestDecidableByMeClockFailureNeedsAVisibleRow: a database clock that cannot be read fails a request that has a
// row the caller may decide and has a deadline to check, and only that one: a hold the caller may not decide
// leaves the answer what an empty list's is.
func TestDecidableByMeClockFailureNeedsAVisibleRow(t *testing.T) {
	later := time.Now().UTC().Add(time.Hour)
	setup := func(withHold bool) *dcFix {
		f := newDCFix(t)
		dcInboxRules(f)
		if withHold {
			ap := f.hold(types.DeciderKindEgressDomain)
			f.aps.mu.Lock()
			ap.ExpiresAt = &later
			f.aps.byID[ap.ID] = ap
			f.aps.mu.Unlock()
		}
		f.srv.cfg.Store = decidableClockFails{f.st}
		return f
	}
	hidden, _ := setup(true).inbox(dcMember(t, dcOther), "?decidable_by=me")
	none, _ := setup(false).inbox(dcMember(t, dcOther), "?decidable_by=me")
	if hidden.Code != http.StatusOK || none.Code != http.StatusOK || hidden.Body.String() != none.Body.String() {
		t.Errorf("a hidden hold with a deadline: %d %s, nothing waiting: %d %s, want the same 200 answer", hidden.Code, hidden.Body, none.Code, none.Body)
	}
	if w, _ := setup(true).inbox(dcSecurity(t, dcSec), "?decidable_by=me"); w.Code != http.StatusInternalServerError {
		t.Errorf("a security admin's row with a deadline and no clock: %d %s, want 500", w.Code, w.Body)
	}
}

// TestDecidableByMeReadsAFailedRunOnce: a run that cannot be read is read, and logged, once per listing however many
// holds it has, and every hold on it is classified from that one failure.
func TestDecidableByMeReadsAFailedRunOnce(t *testing.T) {
	for who, c := range map[string]*http.Cookie{"a member who cannot see them": dcMember(t, dcOther), "a security admin": dcSecurity(t, dcSec), "the run's owner": dcMember(t, dcOwner)} {
		f := newDCFix(t)
		dcInboxRules(f)
		f.srv.cfg.Approvals = &decidablePageApprovals{ruleApprovals: f.aps}
		f.seedAged(types.ApprovalEgressDomain, f.run.ID, 5, time.Now().UTC())
		failing := &decidableRunReadFails{decidersStore: f.st, err: errors.New("run store down")}
		f.srv.cfg.Store = failing
		f.inbox(c, "?decidable_by=me")
		if failing.reads != 1 {
			t.Errorf("%s: %d reads of one failed run for 5 holds, want 1", who, failing.reads)
		}
	}
}
