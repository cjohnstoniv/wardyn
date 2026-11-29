// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/store"
)

// Smoke test of the boot wiring: a boot that cannot record its retention window, with autodrop on, starts a
// sweep that writes the policy again and logs the autodrop as withheld. It checks those two markers only;
// that no drop follows is pinned by the exact call order of TestAuditRetentionPass_AutodropNeedsThePassOwnWrite.
func TestStartAuditRetention_SmokeWithheldAutodropAndRetriedWrite(t *testing.T) {
	pool, _ := miscCovClosedPool(t)
	logs := miscCovCaptureLogs(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	days, autodrop := 0, true

	startAuditRetention(ctx, &bootFlags{auditRetentionDays: &days, auditRetentionAutodrop: &autodrop}, store.NewPG(pool), nil)

	logs.await(t, "audit autodrop withheld")
	if n := len(logs.matching("audit retention policy NOT recorded")); n < 2 {
		t.Fatalf("the policy write was tried %d times, want the boot's and the sweep's", n)
	}
}
