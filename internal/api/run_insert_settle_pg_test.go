// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"net/http"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// queueInsertLandedStore is the PG store whose queue insert stores its rows and then answers errInsertReplyLost,
// as one whose commit landed with its reply lost does. landed is the run it stored.
type queueInsertLandedStore struct {
	PG     store.PG
	landed uuid.UUID
}

func (s *queueInsertLandedStore) CreateQueuedRun(ctx context.Context, r types.AgentRun, en store.RunQueueEntry, maxPerOwner int) (types.AgentRun, error) {
	created, err := s.PG.CreateQueuedRun(ctx, r, en, maxPerOwner)
	if err != nil {
		return created, err
	}
	s.landed = created.ID
	return types.AgentRun{}, errInsertReplyLost
}

// A launch into a full pool whose queue insert answered an error after its rows were stored ends that run, so it
// neither waits for nor takes a slot the caller was told it did not get.
func TestPG_QueuedLaunchWhoseInsertLandedUnacknowledgedIsEnded(t *testing.T) {
	e := newQueueEnv(t)
	pool := e.cappedPool("Shared", 1)
	occupant := e.occupy(pool)
	defer e.free(occupant)
	st := &queueInsertLandedStore{PG: e.pg}
	e.srv.cfg.Store = overPG(st)
	if _, w := e.launch(e.person, e.reread(pool), ""); w.Code != http.StatusInternalServerError || st.landed == uuid.Nil {
		t.Fatalf("launch = %d %s, stored %s; want 500 after the queue insert stored a run", w.Code, w.Body, st.landed)
	}
	if got := e.run(st.landed); got.State != types.RunFailed {
		t.Fatalf("the run whose queue insert answered an error is %s; want %s", got.State, types.RunFailed)
	}
}
