// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestDecodeDecisionRow_ReadsTheOutageMarker: a row the decision door labelled (cp_contact, contact_age_s) reads
// back through the typed fields; a row without the keys, and one with another label, reads as in reach.
func TestDecodeDecisionRow_ReadsTheOutageMarker(t *testing.T) {
	cases := []struct {
		name string
		data string
		lost bool
		age  time.Duration
	}{
		{"labelled", `{"host":"a.example.com","cp_contact":"lost","contact_age_s":42}`, true, 42 * time.Second},
		{"labelled with no age", `{"host":"a.example.com","cp_contact":"lost"}`, true, 0},
		{"a negative age reads as zero", `{"cp_contact":"lost","contact_age_s":-3}`, true, 0},
		{"the largest age a duration holds", `{"cp_contact":"lost","contact_age_s":9223372036}`, true, 9223372036 * time.Second},
		{"one past it reads as the largest", `{"cp_contact":"lost","contact_age_s":9223372037}`, true, 9223372036 * time.Second},
		{"the largest integer reads as the largest, not negative", `{"cp_contact":"lost","contact_age_s":9223372036854775807}`, true, 9223372036 * time.Second},
		{"unlabelled", `{"host":"a.example.com"}`, false, 0},
		{"another label", `{"cp_contact":"ok","contact_age_s":9}`, false, 9 * time.Second},
	}
	for _, c := range cases {
		r, err := DecodeDecisionRow(types.AuditEvent{ID: uuid.New(), Action: "egress.allow", Data: []byte(c.data)}, time.Now(), 1)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if r.ContactLost != c.lost || r.ContactAge != c.age {
			t.Errorf("%s: ContactLost %v ContactAge %v, want %v and %v", c.name, r.ContactLost, r.ContactAge, c.lost, c.age)
		}
	}
}
