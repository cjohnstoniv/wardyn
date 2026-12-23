// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"fmt"
	"slices"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/erasure"
	"github.com/cjohnstoniv/wardyn/internal/recording"
	"github.com/cjohnstoniv/wardyn/internal/store"
)

// eraseRecordingsOf fences and deletes recordings of every run the person
// created before the run list was read. Fence derived output first: an already
// open recording reader may outlive DeleteRun, even across backend reconfiguration.
// A run the run history retention sweep deleted is found by its tombstone (its
// recording stayed); once its recordings are gone, the tombstone's creator is
// blanked. The blank covers every run the pass processed, kept ones included: a
// sweep that deletes a kept run during the pass leaves a tombstone naming the
// person, and tombstoned_runs counts the tombstones actually blanked. The runs
// are marked erased first (MarkRunRecordingsErased), so a retention batch in
// flight is waited out. Until the recording store's deletion succeeds, the
// mark keeps a later batch writing the creator, so a retry after a failed
// deletion still finds the run; the blank records the deletion done, and a
// later batch then writes no creator.
func (s *Server) eraseRecordingsOf(ctx context.Context, person string) (any, error) {
	pe, err := s.personErasureStore()
	if err != nil {
		return nil, err
	}
	var ids, deleted []uuid.UUID
	retained, _ := s.cfg.Store.(store.RetainedRunErasureStore)
	if retained != nil {
		ids, deleted, err = retained.PersonRunIDs(ctx, person)
	} else {
		ids, err = pe.RunIDsCreatedBy(ctx, person)
	}
	if err != nil {
		return nil, err
	}
	// Derived output has a row only while its run does.
	if st, ok := s.cfg.Store.(store.RunOutputStore); ok {
		if _, err := st.EraseRecordingRunOutputs(ctx, ids); err != nil {
			return nil, err
		}
	}
	if s.cfg.RecordingStore == nil {
		return map[string]any{"recordings": 0}, nil
	}
	del, ok := s.cfg.RecordingStore.(recording.RunDeleter)
	if !ok {
		return nil, fmt.Errorf("%w: the recording store cannot delete", erasure.ErrNotAvailable)
	}
	all := slices.Concat(ids, deleted)
	if retained != nil {
		// First, so a retention batch deleting one of these runs commits before the blank below reads its tombstone,
		// or keeps the creator while the deletion is owed (a failed pass returns before the blank, and a retry finds
		// the run), or, after the blank, writes the tombstone with no creator.
		if err := retained.MarkRunRecordingsErased(ctx, all); err != nil {
			return nil, err
		}
	}
	total := 0
	// One scan of the store for all the runs where it can, not one per run.
	if many, ok := s.cfg.RecordingStore.(recording.RunsDeleter); ok && len(all) > 0 {
		keys := make([]string, len(all))
		for i, id := range all {
			keys[i] = id.String()
		}
		if total, err = many.DeleteRuns(ctx, keys); err != nil {
			return nil, err
		}
	} else {
		for _, id := range all {
			n, err := del.DeleteRun(ctx, id.String())
			if err != nil {
				return nil, err
			}
			total += n
		}
	}
	out := map[string]any{"recordings": total, "runs_fenced": len(all)}
	if retained != nil {
		blanked, err := retained.BlankRunTombstoneCreators(ctx, person, all)
		if err != nil {
			return nil, err
		}
		out["tombstoned_runs"] = blanked
	}
	return out, nil
}
