// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egressreason"
)

// dispatchDomainReason is one served allowlist entry that needed a reason when the run started, with the reason
// each governance layer gave it there. Reasons is empty when none did (a layer below governance allowed it, or it
// is legacy).
type dispatchDomainReason struct {
	Entry   string                      `json:"entry"`
	Reasons []dispatchDomainReasonLayer `json:"reasons"`
}

// dispatchDomainReasonLayer is one layer's reason for an entry.
type dispatchDomainReasonLayer struct {
	Layer  string     `json:"layer"` // "boundary" or "unit"
	UnitID *uuid.UUID `json:"unit_id,omitempty"`
	Reason string     `json:"reason"`
}

// dispatchDomainReasonsField is embedded in effectivePolicyDatum: every served entry that needed a reason, sorted
// by entry, always present from this release on (an empty list when none did). An envelope without the key
// predates reasons, and walls shows no reason fields for it.
type dispatchDomainReasonsField struct {
	DomainReasons *[]dispatchDomainReason `json:"domain_reasons,omitempty"`
}

// domainReasonLayer is one governance layer's stored reasons, as the run's ceiling resolved them.
type domainReasonLayer struct {
	layer   string
	unitID  *uuid.UUID
	reasons map[string]string
}

// domainReasonLayersOf is the boundary's reasons (when it binds) and each unit link's, leaf first.
func domainReasonLayersOf(c governanceCeiling) []domainReasonLayer {
	var out []domainReasonLayer
	if c.boundary != nil && len(c.boundary.DomainReasons) > 0 {
		out = append(out, domainReasonLayer{layer: "boundary", reasons: c.boundary.DomainReasons})
	}
	if c.Unit != nil {
		for _, l := range c.Unit.Chain {
			if len(l.DomainReasons) > 0 {
				id := l.ID
				out = append(out, domainReasonLayer{layer: "unit", unitID: &id, reasons: l.DomainReasons})
			}
		}
	}
	return out
}

// dispatchDomainReasons is the run.policy.resolve record of allowed: each entry that needs a reason under the
// patterns of this boot, with every layer's reason for that exact entry. Never nil.
func (s *Server) dispatchDomainReasons(allowed []string, layers []domainReasonLayer) *[]dispatchDomainReason {
	c := egressreason.NewClassifier(s.cfg.EgressReasonPatterns)
	out := []dispatchDomainReason{}
	for _, e := range allowed {
		if !c.NeedsReason(e) || slices.ContainsFunc(out, func(d dispatchDomainReason) bool { return d.Entry == e }) {
			continue
		}
		d := dispatchDomainReason{Entry: e, Reasons: []dispatchDomainReasonLayer{}}
		for _, l := range layers {
			if r, ok := l.reasons[e]; ok {
				d.Reasons = append(d.Reasons, dispatchDomainReasonLayer{Layer: l.layer, UnitID: l.unitID, Reason: r})
			}
		}
		out = append(out, d)
	}
	slices.SortFunc(out, func(a, b dispatchDomainReason) int { return strings.Compare(a.Entry, b.Entry) })
	return &out
}

// withRecordedReasons sets the security projection's reason fields on paths from the run's record: an entry the
// record lists is reason_required, with the reasons recorded at dispatch. A nil record (an envelope from before
// reasons) sets nothing, and an entry the record does not list (on a revived run, one the dispatch did not
// serve) carries neither field. The classifier is never run again here.
func withRecordedReasons(paths []RunWallsPath, record *[]dispatchDomainReason) {
	if record == nil {
		return
	}
	for i := range paths {
		for _, d := range *record {
			if d.Entry != paths[i].Entry {
				continue
			}
			paths[i].ReasonRequired = true
			for _, r := range d.Reasons {
				paths[i].Reasons = append(paths[i].Reasons, RunWallsPathReason(r))
			}
		}
	}
}
