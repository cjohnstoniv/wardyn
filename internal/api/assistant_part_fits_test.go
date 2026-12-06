// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"testing"
)

// A unit part is judged with a stand-in name only when it names none, in any letter case: a part keyed "Name"
// keeps its own value, so an invalid one is refused as an invalid part.
func TestAssistantPartFitsUnitNameKeyIsCaseInsensitive(t *testing.T) {
	sub := assistantSubject{targetKind: "unit", govKind: govKindUnit}
	for _, c := range []struct {
		part    string
		invalid bool
	}{
		{`{"mode":"own_walls"}`, false},
		{`{"name":"x"}`, false},
		{`{"name":5}`, true},
		{`{"Name":"x"}`, false},
		{`{"Name":5}`, true},
		{`{"NAME":5}`, true},
		// A mixed-case name that decodes to nothing keeps its own value and is refused; a stand-in appended after
		// it would have replaced the value and passed.
		{`{"Name":"   "}`, true},
		{`{"Name":null}`, true},
		{`{"nAmE":""}`, true},
	} {
		err := assistantPartFits(sub, json.RawMessage(c.part))
		if (err != nil) != c.invalid {
			t.Errorf("assistantPartFits(%s) = %v, want invalid=%v", c.part, err, c.invalid)
		}
	}
}
