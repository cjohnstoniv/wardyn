// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"net/http"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
)

// handleListRunSchedules is GET /run-schedules: the caller's own, or with ?view=admin every schedule for an
// operator, soonest first and paged by ?limit=&offset= (parseListPage). X-Wardyn-Truncated says another page exists.
// The next_at order moves as the sweep advances a schedule, so a walk of pages by offset can skip or repeat one:
// ?order=id is the stable read, in id order, continuing after the last id of the previous page with ?cursor=<id>.
// A non-operator's view=admin fails closed to their own, as the runs list does.
func (s *Server) handleListRunSchedules(w http.ResponseWriter, r *http.Request) {
	st, ok := s.runScheduleStoreOr(w)
	if !ok {
		return
	}
	ctx := r.Context()
	admin := r.URL.Query().Get("view") == "admin" && s.isSecurityOperator(ctx)
	owner := oidcHumanFromContext(ctx)
	out := []runScheduleView{}
	if !admin && owner == "" {
		writeJSON(w, http.StatusOK, out) // a caller with no SSO identity keeps no schedule
		return
	}
	if admin {
		owner = ""
	}
	page, ok := parseListPage(w, r, defaultListLimit)
	if !ok {
		return
	}
	byID, after, ok := runScheduleListOrder(w, r)
	if !ok {
		return
	}
	rows, truncated, err := pagedItems(page, func(p store.Page) ([]store.RunSchedule, error) {
		if byID {
			return st.ListRunSchedulesAfter(ctx, owner, after, p.Limit)
		}
		return st.ListRunSchedules(ctx, owner, p)
	}, nil)
	if err != nil {
		writeServerError(w, r, "list run schedules", err)
		return
	}
	for _, sc := range rows {
		out = append(out, runScheduleViewOf(sc, admin))
	}
	if truncated {
		w.Header().Set("X-Wardyn-Truncated", "true")
	}
	writeJSON(w, http.StatusOK, out)
}

// runScheduleListOrder reads ?order= and ?cursor=: order=id is the stable read, and cursor the id it continues after.
// Any other order, or a cursor outside order=id or not a schedule id, is a 400.
func runScheduleListOrder(w http.ResponseWriter, r *http.Request) (byID bool, after uuid.UUID, ok bool) {
	q := r.URL.Query()
	order, cursor := q.Get("order"), q.Get("cursor")
	if order != "" && order != "id" || cursor != "" && order != "id" {
		writeErrorReason(w, http.StatusBadRequest, reasonRunScheduleInvalid, runScheduleListOrderMsg)
		return false, uuid.Nil, false
	}
	if cursor != "" {
		id, err := uuid.Parse(cursor)
		if err != nil {
			writeErrorReason(w, http.StatusBadRequest, reasonRunScheduleInvalid, runScheduleListOrderMsg)
			return false, uuid.Nil, false
		}
		after = id
	}
	return order == "id", after, true
}
