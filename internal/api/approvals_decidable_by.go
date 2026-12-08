// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// GET /approvals?decidable_by=me: the PENDING approvals the caller may decide now. New file: approvals.go sits
// near the file-size cap, and the list is the resolver's verdict (mayDecide) over a candidate set, so it lives
// beside the resolver (deciders_resolve.go) and not beside the plain listing.
package api

import (
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// runRead is one run's GetRun answer, kept for the rest of a listing.
type runRead struct {
	run types.AgentRun
	err error
}

// maxDecidableByMe is how many rows decidable_by=me returns; a further decidable row sets X-Wardyn-Truncated.
const maxDecidableByMe = 500

// listDecidableByMe answers GET /approvals?decidable_by=me and reports whether it did. The list is exactly the
// PENDING approvals mayDecide says the caller may decide, newest first: a security admin's candidates are every
// pending approval, anyone else's are those on runs they created plus those on runs launched in a unit a
// deciders rule governs. A hold the caller may not decide is left out, whether it exists or not, so the list
// (and ?run_id= on it) tells no one of a request they could not decide. A portal's delegated token never gets
// here: the route is not on its allow list. Limit and offset are not read; the cap is fixed.
//
// A run that cannot be read is an error (503 run_unreadable) for a security admin and for a hold on a run the
// caller created, never a silently short list. A hold reached only through a unit rule cannot be shown to be the
// caller's without the run, so while that run cannot be read it is left out and says nothing: someone a rule
// genuinely names gets a short or empty list until the read recovers, and the list carries no mark that says so.
// That is the price of not telling a caller no rule names of a hold they could not see.
func (s *Server) listDecidableByMe(w http.ResponseWriter, r *http.Request) bool {
	q := r.URL.Query()
	if !q.Has("decidable_by") {
		return false
	}
	runID, ok := decidableByRunFilter(w, q)
	if !ok {
		return true
	}
	r = withDeciderMemo(r)
	next, ok := s.decidablePages(w, r, runID)
	if !ok {
		return true
	}
	runs := map[uuid.UUID]runRead{} // each run's read, a failed one too, so a run is read and logged once per listing
	rows := []types.ApprovalRequest{}
	truncated := false
	var clock time.Time // the database's clock, read once and only when a row has a window to check
pages:
	for {
		page, err := next()
		if err != nil {
			writeServerError(w, r, "list decidable approvals", err)
			return true
		}
		if len(page) == 0 {
			break
		}
		for _, cand := range page {
			ap := cand.ApprovalRequest
			if ap.State != types.ApprovalPending || ap.Kind == types.ApprovalHumanTakeover || (runID != uuid.Nil && ap.RunID != runID) {
				continue // a takeover is answered by taking over or declining, never decided
			}
			rd := s.decidableRunRead(r, runs, ap.RunID)
			if errors.Is(rd.err, store.ErrNotFound) {
				continue // a run that is gone decides nothing
			}
			if rd.err != nil {
				if !cand.Mine && !s.isSecurityOperator(r.Context()) {
					// A row reached only through a unit is the caller's to see only if a rule names them, which
					// the run says. A 503 here would tell a caller no rule names of a hold they cannot see.
					continue
				}
				// Not "nothing to decide": a list that skipped the caller's own would read as a complete one.
				writeErrorReason(w, http.StatusServiceUnavailable, reasonRunUnreadable,
					"A run could not be read, so the approvals you can decide could not be listed. Try again.")
				return true
			}
			run := rd.run
			// The caller's own verdict first: a clock that cannot be read fails only a request that has a row
			// to show, so a hold the caller may not decide cannot turn an empty 200 into a 500.
			if !s.mayDecide(r, ap, run) {
				continue
			}
			if live, err := s.stillOpen(r, ap, run, &clock); err != nil {
				writeServerError(w, r, "read the database's clock", err)
				return true
			} else if !live {
				continue // the decide path refuses it, so it must not take a place under the cap
			}
			if len(rows) == maxDecidableByMe {
				truncated = true
				break pages
			}
			rows = append(rows, ap)
		}
	}
	rows, _ = s.withHoldProjectionAll(r, func() ([]types.ApprovalRequest, error) { return rows, nil })()
	principal := principalFromRequest(r)
	for i := range rows {
		if by := runs[rows[i].RunID].run.CreatedBy; by != "" && by != principal {
			rows[i].RequestedBy = by
		}
	}
	if truncated {
		w.Header().Set("X-Wardyn-Truncated", "true")
	}
	writeJSON(w, http.StatusOK, rows)
	return true
}

// decidableByRunFilter checks the query of GET /approvals?decidable_by=... after decidable_by is known to be set:
// it must be "me", state (if any) must be pending and run_id (if any) a run id. It returns the run to narrow to,
// uuid.Nil for every run; ok is false once it has answered 400.
func decidableByRunFilter(w http.ResponseWriter, q url.Values) (runID uuid.UUID, ok bool) {
	if q.Get("decidable_by") != "me" {
		writeErrorReason(w, http.StatusBadRequest, reasonInvalidDecidableBy, "invalid decidable_by")
		return uuid.Nil, false
	}
	if st := types.ApprovalState(q.Get("state")); st != "" && st != types.ApprovalPending {
		writeErrorReason(w, http.StatusBadRequest, reasonInvalidApprovalState, "decidable_by lists PENDING approvals only")
		return uuid.Nil, false
	}
	if raw := q.Get("run_id"); raw != "" {
		var err error
		if runID, err = uuid.Parse(raw); err != nil || runID == uuid.Nil { // the nil id is no run, and an unset one means every run
			writeErrorReason(w, http.StatusBadRequest, reasonInvalidRunIDParam, "invalid run_id")
			return uuid.Nil, false
		}
	}
	return runID, true
}

// decidableRunRead is the run's read for a listing, made once per run id and kept in runs, a failed read too.
func (s *Server) decidableRunRead(r *http.Request, runs map[uuid.UUID]runRead, id uuid.UUID) runRead {
	rd, seen := runs[id]
	if !seen {
		rd.run, rd.err = s.cfg.Store.GetRun(r.Context(), id)
		if rd.err != nil && !errors.Is(rd.err, store.ErrNotFound) {
			slog.ErrorContext(r.Context(), "api: read a run for the decidable approvals",
				slog.String("run_id", id.String()), slog.Any("err", rd.err))
		}
		runs[id] = rd
	}
	return rd
}

// decidablePages is the candidates of a decidable_by listing, newest first by request and by id ascending within one
// instant, a page at a time: next returns an empty page once they are read. A store that pages in the database
// (store.ApprovalsDecidablePager) is asked for the run's rows alone and for one more than the cap, then for the
// next page only while the live authority checks left the list short. Any other store gives every candidate in the
// one page decidableCandidates reads, sorted here.
func (s *Server) decidablePages(w http.ResponseWriter, r *http.Request, runID uuid.UUID) (func() ([]store.DecidableCandidate, error), bool) {
	ctx := r.Context()
	pager, paged := s.cfg.Approvals.(store.ApprovalsDecidablePager)
	if !paged {
		cands, ok := s.decidableCandidates(w, r)
		if !ok {
			return nil, false
		}
		slices.SortFunc(cands, func(a, b store.DecidableCandidate) int {
			if c := b.RequestedAt.Compare(a.RequestedAt); c != 0 {
				return c
			}
			return strings.Compare(a.ID.String(), b.ID.String()) // a total order, so the 500 cut is stable
		})
		return func() ([]store.DecidableCandidate, error) {
			page := cands
			cands = nil
			return page, nil
		}, true
	}
	q := store.DecidableCandidateQuery{RunID: runID, Limit: maxDecidableByMe + 1}
	if !s.isSecurityOperator(ctx) {
		q.Scoped, q.Creator = true, principalFromRequest(r)
		tree, err := s.deciderTree(ctx)
		if err != nil {
			// Not "no rules": answering the caller's own runs here would read as nothing waiting.
			writeDecidableUnavailable(w, r, err)
			return nil, false
		}
		if tree != nil {
			q.Units = tree.governedUnits()
		}
	}
	done := false
	return func() ([]store.DecidableCandidate, error) {
		if done {
			return nil, nil
		}
		page, err := pager.ListPendingDecidableCandidates(ctx, q)
		if err != nil {
			return nil, err
		}
		if len(page) < q.Limit {
			done = true
		} else {
			last := page[len(page)-1]
			q.After = &store.DecidableCursor{RequestedAt: last.RequestedAt, ID: last.ID}
		}
		return page, nil
	}, true
}

// writeDecidableUnavailable answers GET /approvals?decidable_by=me when the deciders rules cannot be read: a
// retryable 503, never the caller's own runs alone, which would read as nothing waiting on them.
func writeDecidableUnavailable(w http.ResponseWriter, r *http.Request, err error) {
	slog.WarnContext(r.Context(), "approvals: unit deciders unreadable; the decidable list is refused", "err", err)
	w.Header().Set("Retry-After", "30")
	writeErrorReason(w, http.StatusServiceUnavailable, reasonDecidersUnreadable,
		"The rules that say who decides could not be read, so the approvals you can decide could not be listed. Try again.")
}

// decidableCandidates is every PENDING approval the caller could possibly decide: all of them for a security
// admin, and for anyone else those on runs they created plus those on runs launched in a unit a deciders rule
// governs. mayDecide narrows it. A backend that cannot scope the read refuses (never an unscoped list), and a
// deciders read that fails is an error, never the caller's own runs alone.
func (s *Server) decidableCandidates(w http.ResponseWriter, r *http.Request) ([]store.DecidableCandidate, bool) {
	ctx := r.Context()
	if s.isSecurityOperator(ctx) {
		all, err := s.cfg.Approvals.List(ctx, types.ApprovalPending)
		if err != nil {
			writeServerError(w, r, "list decidable approvals", err)
			return nil, false
		}
		return candidatesOf(all, true), true
	}
	byCreator, capable := s.cfg.Approvals.(store.ApprovalsByRunCreatorPager)
	if !capable {
		writeErrorReason(w, http.StatusInternalServerError, reasonListingUnscopedBackend, "approval listing is not scoped for members on this backend")
		return nil, false
	}
	own, err := byCreator.ListApprovalsPageByRunCreator(ctx, principalFromRequest(r), types.ApprovalPending, store.Page{})
	if err != nil {
		writeServerError(w, r, "list decidable approvals", err)
		return nil, false
	}
	tree, err := s.deciderTree(ctx)
	if err != nil {
		// Not "no rules": answering the caller's own runs here would read as nothing waiting.
		writeDecidableUnavailable(w, r, err)
		return nil, false
	}
	if tree == nil {
		return candidatesOf(own, true), true
	}
	units := tree.governedUnits()
	if len(units) == 0 {
		return candidatesOf(own, true), true
	}
	onUnits, capable := s.cfg.Approvals.(store.ApprovalsOnUnitsPager)
	if !capable {
		writeErrorReason(w, http.StatusInternalServerError, reasonListingUnscopedBackend, "approval listing is not scoped for deciders on this backend")
		return nil, false
	}
	more, err := onUnits.ListPendingApprovalsOnUnits(ctx, units)
	if err != nil {
		writeServerError(w, r, "list decidable approvals", err)
		return nil, false
	}
	seen := map[uuid.UUID]bool{}
	for _, ap := range own {
		seen[ap.ID] = true
	}
	out := candidatesOf(own, true)
	for _, ap := range more {
		if !seen[ap.ID] {
			out = append(out, store.DecidableCandidate{ApprovalRequest: ap})
		}
	}
	return out, true
}

// candidatesOf is rows as candidates, every one the caller's own or not as mine says.
func candidatesOf(rows []types.ApprovalRequest, mine bool) []store.DecidableCandidate {
	out := make([]store.DecidableCandidate, len(rows))
	for i, ap := range rows {
		out[i] = store.DecidableCandidate{ApprovalRequest: ap, Mine: mine}
	}
	return out
}

// stillOpen reports whether a PENDING approval can still be decided, as far as its run and its window say: a
// run that has ended, one past its lifetime cap and a request past the wait that bounds it are refused by the
// decide path (refuseIfRunEnded, and the store's decide UPDATE on the same expiry), so a list of what the caller
// may decide leaves them out before it counts them. The clock is the database's, as decide reads it, read through
// *clock on first use. Read-only: unlike refuseIfRunEnded it cancels nothing.
func (s *Server) stillOpen(r *http.Request, ap types.ApprovalRequest, run types.AgentRun, clock *time.Time) (bool, error) {
	if isTerminalRunState(run.State) {
		return false, nil
	}
	if run.LifetimeCapAt == nil && ap.ExpiresAt == nil {
		return true, nil
	}
	if clock.IsZero() {
		now, err := s.dbNow(r.Context())
		if err != nil {
			return false, err
		}
		*clock = now
	}
	if pastLifetimeCap(run, *clock) {
		return false, nil
	}
	return ap.ExpiresAt == nil || clock.Before(*ap.ExpiresAt), nil
}

// governedUnits is every unit in the tree that a rule governs: one with a rule of its own or below a unit that
// has one. Runs launched in any other unit are decided as without deciders.
func (t *deciderTree) governedUnits() []uuid.UUID {
	var out []uuid.UUID
	for unit := range t.parents {
		cur := &unit
		for n := 0; cur != nil && n < store.MaxUnitDepthCap; n++ {
			parent, exists := t.parents[*cur]
			if !exists {
				break
			}
			if len(t.rules[*cur]) > 0 {
				out = append(out, unit)
				break
			}
			cur = parent
		}
	}
	return out
}

// decidesApproval reports whether a unit's deciders rule names the caller as a decider of ap on run, who then
// sees the request as its owner does. False with no rule, for a caller the rule does not name, and when the
// rule cannot be read.
func (s *Server) decidesApproval(r *http.Request, ap types.ApprovalRequest, run types.AgentRun) bool {
	v, err := s.resolveDecider(r, ap, run)
	return err == nil && v.decides()
}
