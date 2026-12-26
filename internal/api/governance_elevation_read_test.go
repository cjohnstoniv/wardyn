// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// unreadableChange fails the first fail reads of a governance change.
type unreadableChange struct {
	store.Store
	fail, reads int
}

func (u *unreadableChange) GetGovernanceChange(_ context.Context, id uuid.UUID) (types.GovernanceChange, error) {
	if u.reads++; u.reads <= u.fail {
		return types.GovernanceChange{}, errors.New("database unavailable")
	}
	return types.GovernanceChange{ID: id, Note: &types.ChangeNote{Ticket: "OPS-7"}}, nil
}

// An expiry event names the approval its membership carries even when the change cannot be read, and the read is
// tried again first: once a read works the event has the approval's ticket too.
func TestElevationApproval_UnreadableChangeKeepsItsID(t *testing.T) {
	id := uuid.New()
	m := store.ExpiredMembership{ChangeID: &id}
	for _, fail := range []int{1, elevationApprovalReads} {
		st := &unreadableChange{fail: fail}
		s := &Server{cfg: Config{Store: st, Now: time.Now}}
		by := s.elevationApproval(context.Background(), m)
		if by == nil || by.ID != id || st.reads != min(fail+1, elevationApprovalReads) {
			t.Fatalf("%d failed reads: approval %+v after %d reads, want change %s", fail, by, st.reads, id)
		}
		if ev := s.elevationEndEvent(m.GovernanceMembership, by); !strings.Contains(string(ev.Data), id.String()) {
			t.Fatalf("%d failed reads: event %s does not name the change", fail, ev.Data)
		} else if got := strings.Contains(string(ev.Data), `"ticket":"OPS-7"`); got != (fail < elevationApprovalReads) {
			t.Fatalf("%d failed reads: event %s, ticket named %v", fail, ev.Data, got)
		}
	}
}
