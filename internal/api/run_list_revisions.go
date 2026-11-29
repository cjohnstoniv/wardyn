// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"slices"
	"strings"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// dispatchListRevision is one knob a list source kept on a layer the run's ceiling was built from: the boundary or a
// unit of the chain, the knob, the source and the revision its stamp named when the run resolved.
type dispatchListRevision struct {
	Layer    string     `json:"layer"`
	UnitID   *uuid.UUID `json:"unit_id,omitempty"`
	Knob     string     `json:"knob"`
	Source   string     `json:"source"`
	Revision string     `json:"revision"`
}

// dispatchListRevisionsField is run.policy.resolve's list_revisions: absent when no layer held a stamp. Owners do not
// read it (auditGovernanceWithheld): it names chain units.
type dispatchListRevisionsField struct {
	ListRevisions []dispatchListRevision `json:"list_revisions,omitempty"`
}

// listRevisionsOf reads the stamps of the rows the ceiling was built from, the boundary first and then the chain in
// its order, from the leaf (the run's own unit) up, each layer's knobs by name. No read beyond the ceiling's own.
func listRevisionsOf(c governanceCeiling) []dispatchListRevision {
	var out []dispatchListRevision
	add := func(layer string, unit *uuid.UUID, stamps types.ListStamps) {
		knobs := make([]string, 0, len(stamps))
		for k := range stamps {
			knobs = append(knobs, k)
		}
		slices.SortFunc(knobs, strings.Compare)
		for _, k := range knobs {
			st := stamps[k]
			out = append(out, dispatchListRevision{Layer: layer, UnitID: unit, Knob: k, Source: st.Source, Revision: st.Revision})
		}
	}
	if c.boundary != nil {
		add("boundary", nil, c.boundary.ListStamps)
	}
	if c.Unit != nil {
		for _, l := range c.Unit.Chain {
			id := l.ID
			add("unit", &id, l.ListStamps)
		}
	}
	return out
}
