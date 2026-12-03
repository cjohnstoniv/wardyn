// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"testing"
	"time"
)

// SetRunRetentionStatementTimeout sets the run retention batch's statement timeout for one test.
func SetRunRetentionStatementTimeout(t *testing.T, v string) {
	t.Helper()
	prev := runRetentionStatementTimeout
	runRetentionStatementTimeout = v
	t.Cleanup(func() { runRetentionStatementTimeout = prev })
}

// SetRunRetentionReceiptTimeout sets the bound of one run retention receipt for one test.
func SetRunRetentionReceiptTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	prev := runRetentionReceiptTimeout
	runRetentionReceiptTimeout = d
	t.Cleanup(func() { runRetentionReceiptTimeout = prev })
}

// SetAfterRunRetentionLock runs f between a run retention batch's locking statement and its delete, for one test.
func SetAfterRunRetentionLock(t *testing.T, f func()) {
	t.Helper()
	prev := afterRunRetentionLock
	afterRunRetentionLock = f
	t.Cleanup(func() { afterRunRetentionLock = prev })
}
