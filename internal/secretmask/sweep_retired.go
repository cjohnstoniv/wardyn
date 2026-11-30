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

// unmaskedLocked counts the distinct values in gone that nothing masks any more: no current credential, no retired
// entry still inside its grace and no committed row holds them. A dropped retired entry whose value another entry
// still holds lets nothing go. The caller holds r.mu, after the sweep dropped what it drops.
func (r *Registry) unmaskedLocked(gone [][]byte) int {
	n := 0
	counted := map[string]bool{}
	for _, v := range gone {
		if counted[string(v)] || r.currentLocked(v) || r.retiredLocked(v) || r.rowLocked(v) {
			continue
		}
		counted[string(v)] = true
		n++
	}
	return n
}

func (r *Registry) retiredLocked(v []byte) bool {
	return slices.ContainsFunc(r.retired, func(rv retiredValue) bool { return string(rv.value) == string(v) })
}

func (r *Registry) rowLocked(v []byte) bool {
	for _, row := range r.rows {
		if string(row.value) == string(v) {
			return true
		}
	}
	return false
}

func (r *Registry) currentLocked(v []byte) bool {
	for _, vs := range r.current {
		if containsValue(vs, v) {
			return true
		}
	}
	return false
}
