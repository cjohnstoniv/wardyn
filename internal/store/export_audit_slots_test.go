// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import "github.com/jackc/pgx/v5/pgxpool"

// AuditAppendSlotCount is how many request-path writers may wait on the chain lock at once for pool.
func AuditAppendSlotCount(pool *pgxpool.Pool) int { return cap(auditAppendSlots(pool)) }

// HoldAuditAppendSlots takes every append slot of pool and returns their release.
func HoldAuditAppendSlots(pool *pgxpool.Pool) (release func()) {
	slots := auditAppendSlots(pool)
	for range cap(slots) {
		slots <- struct{}{}
	}
	return func() {
		for range cap(slots) {
			<-slots
		}
	}
}
