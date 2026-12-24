// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package yamlstrict

import (
	"encoding/json"
	"testing"

	yaml "gopkg.in/yaml.v3"
)

func TestCheckInts(t *testing.T) {
	for doc, refused := range map[string]bool{
		"a: 0600": true, "a: 010": true, "a: -010": true, "a: -0x1F": true, "a: 0x_1F": true, "a: [1, {b: 0b1}]": true,
		"010: a": true,
		"a: 0":   false, "a: 600": false, "a: -5": false, `a: "0600"`: false, "a: 0.5": false, "a: v010": false, "a: 0x1F": false, "a: 0o17": false,
	} {
		var n yaml.Node
		if err := yaml.Unmarshal([]byte(doc), &n); err != nil {
			t.Fatalf("%s: %v", doc, err)
		}
		if err := CheckInts(&n); (err != nil) != refused {
			t.Errorf("CheckInts(%q) = %v, want refused %v", doc, err, refused)
		}
	}
}

func TestDatesAsText(t *testing.T) {
	var n yaml.Node
	if err := yaml.Unmarshal([]byte("a: 2026-12-01\nb: [2026-12-01 10:00:00]"), &n); err != nil {
		t.Fatal(err)
	}
	DatesAsText(&n)
	var v any
	if err := n.Decode(&v); err != nil {
		t.Fatal(err)
	}
	got, err := json.Marshal(v)
	if want := `{"a":"2026-12-01","b":["2026-12-01 10:00:00"]}`; err != nil || string(got) != want {
		t.Errorf("decoded %s, %v, want %s", got, err, want)
	}
}
