// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package secretmask

import "github.com/google/uuid"

// rebuild derives runID's Maskers at the CURRENT generation and caches them,
// re-checking under the write lock: two masked events racing on a cold cache
// would otherwise both build, the second overwriting a newer entry.
func (r *Registry) rebuild(runID uuid.UUID, withVariant bool) *runMaskers {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.rebuildLocked(runID, withVariant)
}

// rebuildLocked is rebuild for a caller that holds r.mu for writing.
func (r *Registry) rebuildLocked(runID uuid.UUID, withVariant bool) *runMaskers {
	c := r.cached[runID]
	if c == nil || c.gen != r.runGen(runID) {
		g := r.sharedLocked()
		c = &runMaskers{gen: r.runGen(runID), plain: newMaskerOver(r.perRun[runID], g.plain, g.plainSet)}
		if r.cached == nil {
			r.cached = map[uuid.UUID]*runMaskers{}
		}
		r.cached[runID] = c
	}
	if withVariant && !c.haveVariant {
		g := r.sharedLocked()
		if !g.haveVariant {
			g.variant = NewMasker(JSONEscapedVariants(g.plain)).secrets
			g.variantSet = setOf(g.variant)
			g.haveVariant = true
		}
		own := ownValues(r.perRun[runID], g.plainSet)
		c.variant = newMaskerOver(JSONEscapedVariants(own), g.variant, g.variantSet)
		c.haveVariant = true
	}
	return c
}
