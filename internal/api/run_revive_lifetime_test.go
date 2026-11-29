// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

func TestReviveLifetimeEnded(t *testing.T) {
	now := time.Now().UTC()
	past, future := now.Add(-time.Second), now.Add(time.Hour)
	for _, c := range []struct {
		name string
		cap  *time.Time
		end  *time.Time
		want bool
	}{
		{"cap past", &past, nil, true},
		{"cap now", &now, nil, true},
		{"cap future", &future, nil, false},
		{"no cap", nil, nil, false},
		{"end past", nil, &past, true},
		{"end future", nil, &future, false},
		{"cap future, end past", &future, &past, true},
		{"cap past, end future", &past, &future, true},
		{"both future", &future, &future, false},
		{"both nil", nil, nil, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			run := types.AgentRun{LifetimeCapAt: c.cap, EndsAt: c.end}
			if got := reviveLifetimeEnded(run, now); got != c.want {
				t.Errorf("reviveLifetimeEnded = %v, want %v", got, c.want)
			}
		})
	}
}
