// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// list_revisions is read off the stamps of the boundary and each chain link, the boundary first, then the chain
// from its leaf, and each layer's knobs by name; with no stamp there is no key. A reader below the security tier gets the row without it, named in
// redacted_fields. No policy field already uses the JSON name.
func TestDispatchListRevisions(t *testing.T) {
	top, leaf := uuid.New(), uuid.New()
	c := governanceCeiling{
		boundary: &types.Boundary{ListStamps: types.ListStamps{"denied_domains": {SourceID: uuid.New(), Source: "corp-deny", Revision: "sha256:d"}}},
		Unit: &ResolvedUnit{Chain: []unitLink{
			{ID: leaf, ListStamps: types.ListStamps{"allowed_domains": {Source: "leaf-allow", Revision: "sha256:l1"}}},
			{ID: top, ListStamps: types.ListStamps{
				"denied_domains":  {Source: "top-deny", Revision: "sha256:t2"},
				"allowed_domains": {Source: "top-allow", Revision: "sha256:t1"},
			}},
		}},
	}
	got := listRevisionsOf(c)
	want := []dispatchListRevision{
		{Layer: "boundary", Knob: "denied_domains", Source: "corp-deny", Revision: "sha256:d"},
		{Layer: "unit", UnitID: &leaf, Knob: "allowed_domains", Source: "leaf-allow", Revision: "sha256:l1"},
		{Layer: "unit", UnitID: &top, Knob: "allowed_domains", Source: "top-allow", Revision: "sha256:t1"},
		{Layer: "unit", UnitID: &top, Knob: "denied_domains", Source: "top-deny", Revision: "sha256:t2"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("list revisions = %+v, want %+v", got, want)
	}
	raw, _ := json.Marshal(effectivePolicyDatum{})
	if strings.Contains(string(raw), "list_revisions") {
		t.Fatalf("no stamp still serves the key: %s", raw)
	}
	if listRevisionsOf(governanceCeiling{}) != nil {
		t.Fatal("a ceiling with no layers has revisions")
	}
	for _, f := range reflect.VisibleFields(reflect.TypeOf(types.RunPolicySpec{})) {
		if strings.Split(f.Tag.Get("json"), ",")[0] == "list_revisions" {
			t.Fatalf("RunPolicySpec.%s already uses the JSON name list_revisions", f.Name)
		}
	}
	data, _ := json.Marshal(effectivePolicyDatum{dispatchListRevisionsField: dispatchListRevisionsField{ListRevisions: got}})
	out := withoutGovernanceDetail([]types.AuditEvent{{Action: "run.policy.resolve", Data: data}})
	if strings.Contains(string(out[0].Data), "corp-deny") || !strings.Contains(string(out[0].Data), "list_revisions") {
		t.Fatalf("owner view = %s, want list_revisions withheld and named in redacted_fields", out[0].Data)
	}
}
