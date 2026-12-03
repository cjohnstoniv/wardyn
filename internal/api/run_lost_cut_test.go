// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// lostCutStore is genLostStore that keeps the lost mark's network cut (store.RunLostCutter): every applied mark's
// cut reads back as generation cutGen, and each confirmation is recorded.
type lostCutStore struct {
	*genLostStore
	cutGen    int64
	mu        sync.Mutex
	confirmed []int64
}

func (s *lostCutStore) RunLostCutPending(context.Context, uuid.UUID) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.confirmed) == 0, nil
}

func (s *lostCutStore) RunLostCut(context.Context, uuid.UUID, time.Time) (int64, error) {
	return s.cutGen, nil
}

func (s *lostCutStore) ConfirmRunLostCut(_ context.Context, _ uuid.UUID, gen int64) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.confirmed = append(s.confirmed, gen)
	return gen == s.cutGen, nil
}

func (s *lostCutStore) confirms() []int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]int64(nil), s.confirmed...)
}

// The lost mark's cut is confirmed only by a stop that happened. A fenced stop that finds a newer revive's proxy
// leaves that proxy running and answers nil, and that nil confirms nothing: the cut stays pending for the lease
// sweep's next confirmed stop. A stop of the same generation's proxy confirms the mark's own generation.
func TestLoseRun_ASupersededStopConfirmsNoCut(t *testing.T) {
	eachProxyGeneration(t, func(t *testing.T, proxyGen int, survives bool) {
		f, gr, gs := newGenStopFixture(t, proxyGen)
		cs := &lostCutStore{genLostStore: gs, cutGen: 7}
		f.srv.cfg.Store = cs
		o, stopErr := f.srv.loseRunStopped(context.Background(), cs, cs, f.run, types.LostOutage, types.RunFailed, 0, f.srv.cfg.Now(), 3)
		if o != loseApplied || stopErr != nil {
			t.Fatalf("loseRunStopped = %v, %v; want loseApplied, nil", o, stopErr)
		}
		assertFencedStop(t, f, gr, survives)
		got := cs.confirms()
		if survives && len(got) != 0 {
			t.Fatalf("a stop superseded by a newer revive wrote cut confirmations %v, want none", got)
		}
		if !survives && (len(got) != 1 || got[0] != 7) {
			t.Fatalf("a stop that happened wrote cut confirmations %v, want [7]", got)
		}
	})
}
