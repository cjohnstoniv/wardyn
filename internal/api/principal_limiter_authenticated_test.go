// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"testing"
	"time"
)

// TestPrincipalLimiter_AuthenticatedKeysKeepTheirOwnBalance: a limiter whose keys are authenticated ids grows
// past its table size instead of sharing one overflow bucket, so a runner past the table keeps its own burst and
// another's spending does not draw from it. The unauthenticated table still shares
// (TestPrincipalLimiter_RotatingKeysDoNotRestartBurst).
func TestPrincipalLimiter_AuthenticatedKeysKeepTheirOwnBalance(t *testing.T) {
	l := &principalLimiter{rate: 1, burst: 3, max: 2, authenticated: true}
	now := time.Unix(1_700_000_000, 0)
	spend := func(key string) int {
		n := 0
		for l.allow(key, now) {
			n++
		}
		return n
	}
	for _, key := range []string{"a", "b"} {
		if got := spend(key); got != 3 {
			t.Fatalf("%s spent %d of its burst, want 3", key, got)
		}
	}
	if got := spend("c"); got != 3 {
		t.Errorf("c, past the table, spent %d, want its own burst of 3", got)
	}
	if got := spend("d"); got != 3 {
		t.Errorf("d, after c spent its burst, got %d, want its own burst of 3 (c's spending must not be shared)", got)
	}
}
