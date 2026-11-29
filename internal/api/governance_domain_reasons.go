// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"errors"
	"net/http"
	"slices"

	"github.com/cjohnstoniv/wardyn/internal/egressreason"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// checkDomainReasons applies the reason rule (egressreason.Check) to one governance allowlist and returns the
// reasons to store, nil when there are none. sent is the request's map, nil when the request omitted it, which
// keeps the stored reasons. A refusal is a *unitWriteError: 400 domain_reason_required or domain_reason_invalid.
func (s *Server) checkDomainReasons(stored []string, storedReasons map[string]string, next []string, sent *map[string]string) (map[string]string, error) {
	out, err := egressreason.Check(stored, storedReasons, next, sent, s.cfg.EgressReasonPatterns)
	var required *egressreason.RequiredError
	var invalid *egressreason.InvalidError
	switch {
	case errors.As(err, &required):
		return nil, writeRefusal(http.StatusBadRequest, reasonDomainReasonRequired, "%s", required.Error())
	case errors.As(err, &invalid):
		return nil, writeRefusal(http.StatusBadRequest, reasonDomainReasonInvalid, "domain_reasons: %s", invalid.Error())
	case err != nil:
		return nil, err
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

// unitAllowlist is a unit's own allowlist: the overlay's when it is composed, the ceiling's otherwise.
func unitAllowlist(u types.GovernanceUnit) []string {
	if u.Overlay != nil {
		if u.Overlay.AllowedDomains == nil {
			return nil
		}
		return *u.Overlay.AllowedDomains
	}
	return u.Ceiling.AllowedDomains
}

// boundaryAllowlist is the boundary's allowlist.
func boundaryAllowlist(spec types.BoundarySpec) []string {
	if spec.AllowedDomains == nil {
		return nil
	}
	return *spec.AllowedDomains
}

// addDomainReasonsAudit adds a governance write's reason changes to its audit row: domain_reasons, the entries
// whose reason the write added or changed, and domain_reasons_removed, the entries whose reason it removed
// (with the entry, or alone on an entry that needs none). Each is absent when empty.
func addDomainReasonsAudit(data map[string]any, before, after map[string]string) {
	changed := map[string]string{}
	for k, v := range after {
		if old, ok := before[k]; !ok || old != v {
			changed[k] = v
		}
	}
	var removed []string
	for k := range before {
		if _, ok := after[k]; !ok {
			removed = append(removed, k)
		}
	}
	if len(changed) > 0 {
		data["domain_reasons"] = changed
	}
	if len(removed) > 0 {
		slices.Sort(removed)
		data["domain_reasons_removed"] = removed
	}
}
