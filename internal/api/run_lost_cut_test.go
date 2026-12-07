// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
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

// The lease sweep confirms a lost run's network cut only when its own stop of that loss succeeded. A stop that
// fails, or one queued for an offline runner (runner.ErrPendingOnRunner), leaves the cut pending, however many
// passes repeat it; the first pass whose stop succeeds confirms the generation the loss opened.
func TestRunLease_ALostRunsCutIsConfirmedOnlyByASuccessfulStop(t *testing.T) {
	for name, stopErr := range map[string]error{
		"a stop queued for an offline runner": fmt.Errorf("remote: %w", runner.ErrPendingOnRunner),
		"a stop that failed":                  errors.New("docker: stop proxy: context deadline exceeded"),
	} {
		t.Run(name, func(t *testing.T) {
			f := newLostFixture(t)
			cs := &lostCutStore{genLostStore: &genLostStore{lostStore: f.ls}, cutGen: 7}
			f.srv.cfg.Store = cs
			f.lr.proxyErr = stopErr
			f.ls.lapsed = true
			f.sweepTokens(t) // the loss itself: its stop does not happen
			if lostAt, _ := f.st.lost(); lostAt == nil {
				t.Fatal("the run was not marked lost")
			}
			for range 3 {
				f.sweep(t) // the lease sweep re-asserts the stop, and it still does not happen
			}
			if got := cs.confirms(); len(got) != 0 {
				t.Fatalf("lease passes whose stop did not succeed confirmed the cut %v, want none", got)
			}
			if pending, _ := cs.RunLostCutPending(context.Background(), f.run.ID); !pending {
				t.Fatal("the cut is no longer pending after stops that did not succeed")
			}

			f.lr.proxyErr = nil
			f.sweep(t)
			if got := cs.confirms(); !slices.Equal(got, []int64{7}) {
				t.Fatalf("the first lease pass whose stop succeeded confirmed %v, want [7]", got)
			}
			if pending, _ := cs.RunLostCutPending(context.Background(), f.run.ID); pending {
				t.Error("the cut is still pending after a successful stop")
			}
		})
	}
}
