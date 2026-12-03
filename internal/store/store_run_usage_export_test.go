// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

// SetAfterUsageFlip installs a hook ObserveRunUsage runs inside its transaction between the flip and the aggregate
// upsert, and returns what restores it.
func SetAfterUsageFlip(f func() error) (restore func()) {
	prev := afterUsageFlip
	afterUsageFlip = f
	return func() { afterUsageFlip = prev }
}
