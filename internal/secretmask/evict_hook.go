// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package secretmask

import "github.com/google/uuid"

// OnDrop sets f, called after every Evict, DropRunValue and DropGlobalValue (with uuid.Nil: every run's corpus
// holds the globals) has removed values and released the registry's lock, so a holder of a copy of those values
// can let it go at once instead of at its next read. f runs on the removing goroutine and must not block. A nil f
// removes the hook.
func (r *Registry) OnDrop(f func(runID uuid.UUID)) {
	if r == nil {
		return
	}
	if f == nil {
		r.onDrop.Store(nil)
		return
	}
	r.onDrop.Store(&f)
}

// KeyedMasker is one run id's JSON variant Masker and the generation it was built at.
type KeyedMasker struct {
	ID  uuid.UUID
	Gen uint64
	Masker
}

// JSONVariantMaskers is the JSON variant Masker of every run id the registry holds, each with its generation, all
// read under one lock: the set is the registry as it stood at one moment, so an id that was evicted before is
// never read, and no read here creates the state of an id that has left. A reader that keeps the result compares
// it with a later one by id and generation.
func (r *Registry) JSONVariantMaskers() []KeyedMasker {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	out := make([]KeyedMasker, 0, len(r.perRun)+len(r.cached))
	fresh := true
	each := func(id uuid.UUID) {
		if c := r.cached[id]; c != nil && c.gen == r.runGen(id) && c.haveVariant {
			out = append(out, KeyedMasker{ID: id, Gen: c.gen, Masker: c.variant})
		} else {
			fresh = false
		}
	}
	for id := range r.perRun {
		each(id)
	}
	for id := range r.cached {
		if _, dup := r.perRun[id]; !dup {
			each(id)
		}
	}
	r.mu.RUnlock()
	if fresh {
		return out
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	out = out[:0]
	build := func(id uuid.UUID) {
		c := r.rebuildLocked(id, true)
		out = append(out, KeyedMasker{ID: id, Gen: c.gen, Masker: c.variant})
	}
	ids := make([]uuid.UUID, 0, len(r.perRun)+len(r.cached))
	for id := range r.perRun {
		ids = append(ids, id)
	}
	for id := range r.cached {
		if _, dup := r.perRun[id]; !dup {
			ids = append(ids, id)
		}
	}
	for _, id := range ids {
		build(id)
	}
	return out
}

// dropped tells the OnDrop hook that values of runID were removed.
func (r *Registry) dropped(runID uuid.UUID) {
	if f := r.onDrop.Load(); f != nil {
		(*f)(runID)
	}
}
