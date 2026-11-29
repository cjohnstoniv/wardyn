// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/store"
)

// listHealthReader is the read behind the egress_list_sources row and the wardyn_egress_list_sources_failing gauge.
type listHealthReader interface {
	EgressListSourceHealth(ctx context.Context) ([]store.EgressListHealth, error)
}

// Setup-row causes of egress_list_sources. A machine key, never prose.
const (
	causeListSourcesFailing  = "list_sources_failing"
	causeListSourcesExpiring = "list_sources_expiring"
	causeListSourcesUnread   = "list_sources_unread"
)

// listSourcesSetupRow grades the egress_list_sources row, or reports ok=false while every source is healthy and when
// this install keeps no list sources. Operator callers only. Never Blocking: the last good list stays in force.
func (s *Server) listSourcesSetupRow(ctx context.Context) (SetupCheck, bool) {
	r, ok := s.cfg.Store.(listHealthReader)
	if !ok {
		return SetupCheck{}, false
	}
	hs, err := r.EgressListSourceHealth(ctx)
	return listSourcesCheck(hs, err, s.cfg.Now())
}

// listSourcesCheck is listSourcesSetupRow's grading: failing sources first, then the Azure DevOps sources whose
// active version expires within adoOwnPATExpiringWindow.
func listSourcesCheck(hs []store.EgressListHealth, err error, now time.Time) (SetupCheck, bool) {
	chk := SetupCheck{ID: "egress_list_sources", Label: "Egress list sources", Status: "warn",
		Fix: "`GET /api/v1/governance/list-sources` shows each source's status; docs/operations/egress-list-sources.md says what each failure means."}
	if err != nil {
		chk.Cause, chk.Detail = causeListSourcesUnread, "The list sources could not be checked."
		return chk, true
	}
	var failing, expiring []string
	for _, h := range hs {
		if h.FailingSince != nil {
			failing = append(failing, fmt.Sprintf("`%s` (%s, since %s)", h.Name, h.LastError, h.FailingSince.UTC().Format(time.RFC3339)))
		}
		if h.ExpiresOn != nil && now.Add(adoOwnPATExpiringWindow).After(*h.ExpiresOn) {
			expiring = append(expiring, "`"+h.Name+"`")
		}
	}
	var parts []string
	if len(failing) > 0 {
		chk.Cause = causeListSourcesFailing
		parts = append(parts, fmt.Sprintf("%d list source(s) are failing. The last good list stays in force: %s.", len(failing), strings.Join(failing, ", ")))
	}
	if len(expiring) > 0 {
		if chk.Cause == "" {
			chk.Cause = causeListSourcesExpiring
		}
		parts = append(parts, "The Azure DevOps token of these list sources expires within 7 days: "+strings.Join(expiring, ", ")+". Stage and activate a new one.")
	}
	if len(parts) == 0 {
		return SetupCheck{}, false
	}
	chk.Detail = strings.Join(parts, " ")
	return chk, true
}
