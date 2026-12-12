// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/policyref"
)

// TestWithContacts_RestrictionContactByID: a restriction record's help contact is the one of the restriction its stored
// id names, so two records that carry the same name (a rename, a name reused) each get their own restriction's
// contact, and a record from before ids, which cannot be identified, gets none. The id is not served.
func TestWithContacts_RestrictionContactByID(t *testing.T) {
	first, second := uuid.New().String(), uuid.New().String()
	contacts := map[string]*policyref.Contact{
		first:  {Owner: "first-owner"},
		second: {Owner: "second-owner"},
	}
	read := knobProvenance{
		"denied_domains":  {Layer: policyref.LayerRestriction, Name: "shared", RestrictionID: first},
		"allowed_domains": {Layer: policyref.LayerRestriction, Name: "shared", RestrictionID: second},
		"tool_rules":      {Layer: policyref.LayerRestriction, Name: "shared"},
	}.withContacts(nil, nil, contacts)
	for knob, want := range map[string]string{"denied_domains": "first-owner", "allowed_domains": "second-owner"} {
		if got := read[knob].Contact; got == nil || got.Owner != want {
			t.Errorf("%s contact = %+v, want %s's", knob, got, want)
		}
	}
	if got := read["tool_rules"].Contact; got != nil {
		t.Errorf("a record with no restriction id got contact %+v, want none", got)
	}
	for knob, rec := range read {
		if rec.RestrictionID != "" || rec.Name != "shared" {
			t.Errorf("%s served as %+v, want its name and no id", knob, rec)
		}
	}
}
