// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package secretmask

import (
	"slices"
	"time"
)

// dropRetiredLocked drops the retired entries whose grace ended before cutoff and returns their values. A value can
// hold a retired entry while it is current again: registering a value never ends an earlier retirement's grace, since
// a current value can be forgotten at once (ForgetGlobal). The caller holds r.mu.
func (r *Registry) dropRetiredLocked(cutoff time.Time) [][]byte {
	var gone [][]byte
	r.retired = slices.DeleteFunc(r.retired, func(rv retiredValue) bool {
		if rv.at.Before(cutoff) {
			gone = append(gone, rv.value)
			return true
		}
		return false
	})
	return gone
}

// notCurrentLocked counts the values in gone that no credential holds current: a dropped retired entry whose value
// is current again lets nothing go. The caller holds r.mu.
func (r *Registry) notCurrentLocked(gone [][]byte) int {
	n := 0
	for _, v := range gone {
		if !r.currentLocked(v) {
			n++
		}
	}
	return n
}

func (r *Registry) currentLocked(v []byte) bool {
	for _, vs := range r.current {
		if containsValue(vs, v) {
			return true
		}
	}
	return false
}
