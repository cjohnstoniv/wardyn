// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestLogTail_SeenStaysBoundedOnALongFollow: a long follow remembers the newest 1,000 printed ids at most
// (the server's per-run page cap), and still prints each new event once, oldest first.
func TestLogTail_SeenStaysBoundedOnALongFollow(t *testing.T) {
	const polls, perPoll = 30, 200
	at := time.Now().UTC().Truncate(time.Second)
	var trail []types.AuditEvent
	var tail logTail
	for p := 0; p < polls; p++ {
		var want []uuid.UUID
		for i := 0; i < perPoll; i++ {
			e := types.AuditEvent{ID: uuid.New(), Time: at, Action: "egress.decision"}
			trail = append(trail, e)
			want = append(want, e.ID)
		}
		got, err := tail.poll(trailFetch(&trail, 1000, nil))
		if err != nil {
			t.Fatal(err)
		}
		if len(got) != perPoll {
			t.Fatalf("poll %d printed %d events, want exactly the %d new ones", p, len(got), perPoll)
		}
		for i := range got {
			if got[i].ID != want[i] {
				t.Fatalf("poll %d: event %d is not the one appended, oldest first", p, i)
			}
		}
	}
	if len(tail.seen) > 1000 {
		t.Errorf("seen holds %d ids after %d events, want at most 1000", len(tail.seen), polls*perPoll)
	}
}
