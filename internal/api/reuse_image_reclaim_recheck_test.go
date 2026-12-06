// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// sharedStoreReplica is a store that another replica changes between this pass's reads and its removal: the
// first RunImageUse read answers the rows as they were, and every later one answers after. A workspace read is
// the pass's own once; the re-read at the removal asks WorkspaceImageRefUsed, never for the whole list.
type sharedStoreReplica struct {
	reuseUseStore
	after   []store.RunImageUse
	lateWs  []types.Workspace
	failOne error // the first re-read of the runs fails with it
	lists   int
	checks  int
}

func (s *sharedStoreReplica) RunImageUse(ctx context.Context, refs []string) ([]store.RunImageUse, error) {
	if s.useCalls == 0 {
		return s.reuseUseStore.RunImageUse(ctx, refs)
	}
	s.useCalls++
	if err := s.failOne; err != nil {
		s.failOne = nil
		return nil, err
	}
	return s.after, nil
}

func (s *sharedStoreReplica) ListWorkspaces(ctx context.Context) ([]types.Workspace, error) {
	s.lists++
	return s.reuseUseStore.ListWorkspaces(ctx)
}

func (s *sharedStoreReplica) WorkspaceImageRefUsed(_ context.Context, ref string) (bool, error) {
	s.checks++
	return slices.ContainsFunc(s.lateWs, func(ws types.Workspace) bool { return ws.ImageRef == ref }), nil
}

// A launch on another replica that shares the database records the tag, or a workspace takes it, after this pass
// read the runs and before it removes the tag: the use is read again at the removal and the tag stays. With
// nothing changed the tag goes. The re-read asks for this tag's workspaces alone, not for every workspace.
func TestReclaimReuseImages_ReadsTheUseAgainAtTheRemoval(t *testing.T) {
	free := []store.RunImageUse{{Ref: reclaimRef, LastCreated: reclaimOld}}
	for _, c := range []struct {
		name       string
		after      []store.RunImageUse
		ws         []types.Workspace
		wantRemove bool
	}{
		{"nothing changed", free, nil, true},
		{"a run on another replica took it", []store.RunImageUse{{Ref: reclaimRef, LastCreated: reclaimOld, InUse: true}}, nil, false},
		{"a run was created from it", []store.RunImageUse{{Ref: reclaimRef, LastCreated: reclaimRecent}}, nil, false},
		{"a workspace took it", free, []types.Workspace{{ImageRef: reclaimRef}}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			rb := &reuseReclaimBuilder{images: []ReuseImage{{Ref: reclaimRef, Created: reclaimOld}}}
			st := &sharedStoreReplica{reuseUseStore: reuseUseStore{rows: free}, after: c.after, lateWs: c.ws}
			srv, h := reuseReclaimServer(t, st)
			if err := srv.reclaimReuseImages(t.Context(), rb, reclaimNow); err != nil {
				t.Fatalf("reclaimReuseImages: %v", err)
			}
			if got := rb.removedRefs(); (len(got) == 1) != c.wantRemove {
				t.Errorf("removed %v, want removal: %v", got, c.wantRemove)
			}
			if evs := reclaimAudits(h); c.wantRemove != (len(evs) == 1) {
				t.Errorf("got %d image.reuse.reclaim rows, want one only when the tag went", len(evs))
			}
			if st.useCalls != 2 || st.lists != 1 || st.checks != 1 {
				t.Errorf("run reads %d, workspace lists %d, targeted checks %d; want 2, 1 and 1", st.useCalls, st.lists, st.checks)
			}
		})
	}
}

// A re-read that fails removes nothing of that tag and is counted as failed, and the next tag still goes.
func TestReclaimReuseImages_AFailedReReadIsCountedAndTheRestGo(t *testing.T) {
	r1 := "wardyn-byoi/reuse:" + strings.Repeat("1", 64)
	r2 := "wardyn-byoi/reuse:" + strings.Repeat("2", 64)
	rows := []store.RunImageUse{{Ref: r1, LastCreated: reclaimOld}, {Ref: r2, LastCreated: reclaimOld}}
	rb := &reuseReclaimBuilder{images: []ReuseImage{{Ref: r1, Created: reclaimOld}, {Ref: r2, Created: reclaimOld}}}
	st := &sharedStoreReplica{reuseUseStore: reuseUseStore{rows: rows}, after: rows, failOne: errors.New("store down")}
	srv, h := reuseReclaimServer(t, st)
	if err := srv.reclaimReuseImages(t.Context(), rb, reclaimNow); err != nil {
		t.Fatalf("reclaimReuseImages: %v", err)
	}
	if got := rb.removedRefs(); len(got) != 1 || got[0] != r2 {
		t.Fatalf("removed %v, want [%s]", got, r2)
	}
	evs := reclaimAudits(h)
	if len(evs) != 1 {
		t.Fatalf("got %d rows, want 1", len(evs))
	}
	if want := `{"failed":1,"max_age_days":7,"removed":["` + r2 + `"]}`; string(evs[0].Data) != want {
		t.Errorf("data = %s, want %s", evs[0].Data, want)
	}
}
