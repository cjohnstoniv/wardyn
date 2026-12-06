// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// sharedStoreReplica is a store that another replica changes between this pass's reads and its removal: the
// first RunImageUse read answers the rows as they were, and every later one answers after.
type sharedStoreReplica struct {
	reuseUseStore
	after   []store.RunImageUse
	lateWs  []types.Workspace
	lateErr error
	lists   int
}

func (s *sharedStoreReplica) RunImageUse(ctx context.Context, refs []string) ([]store.RunImageUse, error) {
	if s.useCalls == 0 {
		return s.reuseUseStore.RunImageUse(ctx, refs)
	}
	s.useCalls++
	if s.lateErr != nil {
		return nil, s.lateErr
	}
	return s.after, nil
}

func (s *sharedStoreReplica) ListWorkspaces(ctx context.Context) ([]types.Workspace, error) {
	if s.lists++; s.lists > 1 {
		return s.lateWs, nil
	}
	return s.reuseUseStore.ListWorkspaces(ctx)
}

// A launch on another replica that shares the database records the tag, or a workspace takes it, after this pass
// read the runs and before it removes the tag: the use is read again at the removal and the tag stays. With
// nothing changed the tag goes, and a re-read that fails removes nothing and is counted.
func TestReclaimReuseImages_ReadsTheUseAgainAtTheRemoval(t *testing.T) {
	free := []store.RunImageUse{{Ref: reclaimRef, LastCreated: reclaimOld}}
	for _, c := range []struct {
		name       string
		after      []store.RunImageUse
		ws         []types.Workspace
		readErr    error
		wantRemove bool
		wantFailed int
	}{
		{"nothing changed", free, nil, nil, true, 0},
		{"a run on another replica took it", []store.RunImageUse{{Ref: reclaimRef, LastCreated: reclaimOld, InUse: true}}, nil, nil, false, 0},
		{"a run was created from it", []store.RunImageUse{{Ref: reclaimRef, LastCreated: reclaimRecent}}, nil, nil, false, 0},
		{"a workspace took it", free, []types.Workspace{{ImageRef: reclaimRef}}, nil, false, 0},
		{"the run read fails", nil, nil, errors.New("store down"), false, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			rb := &reuseReclaimBuilder{images: []ReuseImage{{Ref: reclaimRef, Created: reclaimOld}}}
			st := &sharedStoreReplica{reuseUseStore: reuseUseStore{rows: free}, after: c.after, lateWs: c.ws, lateErr: c.readErr}
			srv, h := reuseReclaimServer(t, st)
			if err := srv.reclaimReuseImages(t.Context(), rb, reclaimNow); err != nil {
				t.Fatalf("reclaimReuseImages: %v", err)
			}
			if got := rb.removedRefs(); (len(got) == 1) != c.wantRemove {
				t.Errorf("removed %v, want removal: %v", got, c.wantRemove)
			}
			evs := reclaimAudits(h)
			switch {
			case c.wantRemove && len(evs) != 1:
				t.Errorf("got %d image.reuse.reclaim rows, want 1", len(evs))
			case !c.wantRemove && c.wantFailed == 0 && len(evs) != 0:
				t.Errorf("wrote %d rows for a tag that stayed, want none", len(evs))
			}
			if st.useCalls < 2 {
				t.Errorf("RunImageUse called %d times, want the pass's read and one at the removal", st.useCalls)
			}
		})
	}
}
