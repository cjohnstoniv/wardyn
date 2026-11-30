// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"maps"
	"net/http"
	"slices"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egresslist"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// listMaterialize marks a target build made by materializeListSource: the one build that may change a bound knob,
// and then only Knob, and only while the stored row's stamp for it names SourceID (or names none yet). It is a Go
// value only: no request body or held payload can carry it.
type listMaterialize struct {
	SourceID uuid.UUID
	Knob     string
	Stamp    types.ListStamp
}

// knobValue is one knob of a target as a write sees it: whether it is present (a composed unit's overlay and the
// boundary may leave it out) and its entries.
type knobValue struct {
	present bool
	entries []string
}

func (v knobValue) equal(o knobValue) bool {
	return v.present == o.present && slices.Equal(slices.Sorted(slices.Values(v.entries)), slices.Sorted(slices.Values(o.entries)))
}

func optionalKnob(p *[]string) knobValue {
	if p == nil {
		return knobValue{}
	}
	return knobValue{present: true, entries: *p}
}

// unitKnob is a unit's own value of knob: the overlay's when it is composed, the ceiling's otherwise.
func unitKnob(u types.GovernanceUnit, knob string) knobValue {
	switch {
	case u.Overlay != nil && knob == string(egresslist.KnobAllowed):
		return optionalKnob(u.Overlay.AllowedDomains)
	case u.Overlay != nil:
		return optionalKnob(u.Overlay.DeniedDomains)
	case knob == string(egresslist.KnobAllowed):
		return knobValue{present: true, entries: u.Ceiling.AllowedDomains}
	}
	return knobValue{present: true, entries: u.Ceiling.DeniedDomains}
}

// boundaryKnob is the boundary's value of knob.
func boundaryKnob(sp types.BoundarySpec, knob string) knobValue {
	if knob == string(egresslist.KnobAllowed) {
		return optionalKnob(sp.AllowedDomains)
	}
	return optionalKnob(sp.DeniedDomains)
}

// boundKnobRefusal refuses a write that changes a knob a list source keeps: 409 knob_source_bound, naming the
// source. A knob is bound when the stored row's stamps name it. Its value is its entries, plus the reasons on a bound
// allowed knob, so a write that sends the stored value back unchanged passes. m, set only by materializeListSource,
// lets its own source's knob through.
func boundKnobRefusal(stamps types.ListStamps, cur, next func(knob string) knobValue, curReasons, nextReasons map[string]string, m *listMaterialize) error {
	for _, knob := range slices.Sorted(maps.Keys(stamps)) {
		st := stamps[knob]
		if m != nil && m.Knob == knob && m.SourceID == st.SourceID {
			continue
		}
		changed := !cur(knob).equal(next(knob))
		if knob == string(egresslist.KnobAllowed) && !maps.Equal(curReasons, nextReasons) {
			changed = true
		}
		if changed {
			return writeRefusal(http.StatusConflict, reasonKnobSourceBound,
				"%s is kept from the list source %q: change the source, or remove this binding from it, to change it", knob, st.Source)
		}
	}
	return nil
}

// unitBoundKnobRefusal is boundKnobRefusal for a unit write: cur is the stored row (zero for a create), p the row
// the write builds.
func unitBoundKnobRefusal(cur, p types.GovernanceUnit, m *listMaterialize) error {
	return boundKnobRefusal(cur.ListStamps,
		func(k string) knobValue { return unitKnob(cur, k) }, func(k string) knobValue { return unitKnob(p, k) },
		cur.DomainReasons, p.DomainReasons, m)
}

// boundaryBoundKnobRefusal is boundKnobRefusal for a boundary write. reasons is what the write stores.
func boundaryBoundKnobRefusal(cur types.Boundary, body types.BoundaryWrite, reasons map[string]string, m *listMaterialize) error {
	return boundKnobRefusal(cur.ListStamps,
		func(k string) knobValue { return boundaryKnob(cur.Spec, k) }, func(k string) knobValue { return boundaryKnob(body.Spec, k) },
		cur.DomainReasons, reasons, m)
}
