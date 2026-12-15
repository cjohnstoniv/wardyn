// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// usageDownStore reads runners but fails the usage read, as a dropped connection would.
type usageDownStore struct{ *runnerRegistrationFake }

func (usageDownStore) RunnerUsage(context.Context, []uuid.UUID, []string, uuid.UUID) (map[string]types.RunnerTally, error) {
	return nil, errors.New("pg: connection reset")
}

// TestRunnerFits_AFailedReadIsAnErrorNotAnEmptyAnswer: an empty answer reads as "declares no limits"
// and sent the person advice to set limits on a runner that has them. The read's failure reaches the
// placement step as a server error, which answers a retryable failure.
func TestRunnerFits_AFailedReadIsAnErrorNotAnEmptyAnswer(t *testing.T) {
	srv, f, _ := newRunnerRegistrationServer(t)
	srv.cfg.Store = usageDownStore{f}

	fits, err := srv.runnerFits(context.Background())
	if err == nil || fits != nil {
		t.Fatalf("runnerFits = %v, %v; want the usage read's error", fits, err)
	}
	_, refusal := srv.placementDemand(context.Background(), placementInput{req: &createRunRequest{}}, nil)
	if refusal == nil || refusal.err == nil {
		t.Fatalf("placementDemand refusal = %+v; want a server error (internal_error), not a limits refusal", refusal)
	}
}

// fitCountingStore counts what a limits read takes from the runner inventory: the rows the fleet-wide
// lists return and the ids each usage read names.
type fitCountingStore struct {
	*runnerRegistrationFake
	listed int
	usage  [][]uuid.UUID
}

func (s *fitCountingStore) ListRunners(ctx context.Context) ([]types.Runner, error) {
	rows, err := s.runnerRegistrationFake.ListRunners(ctx)
	s.listed += len(rows)
	return rows, err
}

func (s *fitCountingStore) ListRunnersByOwner(ctx context.Context, owner string) ([]types.Runner, error) {
	rows, err := s.runnerRegistrationFake.ListRunnersByOwner(ctx, owner)
	s.listed += len(rows)
	return rows, err
}

func (s *fitCountingStore) RunnerUsage(ctx context.Context, ids []uuid.UUID, remotes []string, except uuid.UUID) (map[string]types.RunnerTally, error) {
	s.usage = append(s.usage, slices.Clone(ids))
	return s.runnerRegistrationFake.RunnerUsage(ctx, ids, remotes, except)
}

// A placement reads the limits and usage of its candidates and nothing else: runners that are not
// candidates add no row to what it reads, however many the deployment has.
func TestRunnerFitsFor_ReadsOnlyTheCandidates(t *testing.T) {
	srv, f, _ := newRunnerRegistrationServer(t)
	st := &fitCountingStore{runnerRegistrationFake: f}
	srv.cfg.Store = st
	limits := &types.RunnerLimits{RunsAtOnce: 2}
	seed := func() types.Runner {
		row := types.Runner{ID: uuid.New(), Owner: "alice", State: types.RunnerClaimed, Limits: limits}
		f.rows[row.ID] = row
		return row
	}
	mine := seed()
	candidates := []poolTarget{{id: mine.ID.String(), runnerID: &mine.ID, row: mine}}

	read := func() {
		t.Helper()
		st.listed, st.usage = 0, nil
		fits, err := srv.runnerFitsFor(context.Background(), candidates)
		if err != nil {
			t.Fatal(err)
		}
		if len(fits) != 1 || fits[mine.ID.String()].limits != limits {
			t.Fatalf("fits = %+v, want the candidate's declared limits alone", fits)
		}
		if st.listed != 0 || len(st.usage) != 1 || !slices.Equal(st.usage[0], []uuid.UUID{mine.ID}) {
			t.Errorf("read %d runner rows and usage of %v, want no list and the candidate's usage alone", st.listed, st.usage)
		}
	}
	read()
	for range 10 {
		seed()
	}
	read()

	// The placement's own read of its limits takes the same candidates and lists no runner.
	st.listed, st.usage = 0, nil
	if d, refusal := srv.placementDemand(context.Background(), placementInput{req: &createRunRequest{}}, candidates); refusal != nil ||
		len(d.fits) != 1 || st.listed != 0 || len(st.usage) != 1 || !slices.Equal(st.usage[0], []uuid.UUID{mine.ID}) {
		t.Errorf("placementDemand: refusal %+v, fits %d, listed %d rows, usage %v; want no refusal, the candidate's fit and no list", refusal, len(d.fits), st.listed, st.usage)
	}

	// The fleet-wide read is the control: it does take every runner row, so the count above can tell.
	if _, err := srv.runnerFits(context.Background()); err != nil || st.listed != 11 {
		t.Errorf("runnerFits listed %d rows (err %v), want all 11", st.listed, err)
	}
}
