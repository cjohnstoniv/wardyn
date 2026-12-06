// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"fmt"
	"net/http"
	"slices"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// runnerLeftPoolMsg answers a resume or revive of a run whose runner was removed from the pool it was placed in.
func runnerLeftPoolMsg(pool string) string {
	return fmt.Sprintf("The runner this run is on is no longer a member of %s, so the run stays paused. Add the runner back to the pool, then resume it.", pool)
}

// runnerPoolMemberRefusal re-asserts, for a resume or a revive, what placement asked of a run's pool: the runner the
// run was placed on, a person's or the organisation's (RunnerID) or a remote-hosted one (RunnerPoolExecutor), is
// still a member of the pool it was placed in. A pool is a label for a choice (types.AgentRun.RunnerPoolID), but a
// membership removed since is the owner's word that the runner no longer serves it. Membership is read the way the
// queue reads it for a kept runner (queuePoolMembers, poolHasRunner). A run on no pool, or on neither kind of runner
// (a run this control plane's own executor holds), is not asked; a membership that cannot be read is an error, which
// the caller answers as an unreadable check, so nothing is started or thawed.
func (s *Server) runnerPoolMemberRefusal(ctx context.Context, run types.AgentRun) (*ownerRefusal, error) {
	ps, ok := s.cfg.Store.(store.RunnerPoolStore)
	if run.RunnerPoolID == nil || !ok || run.RunnerID == nil && run.RunnerPoolExecutor == "" {
		return nil, nil
	}
	members, err := queuePoolMembers(ctx, ps, *run.RunnerPoolID)
	if err != nil {
		return nil, fmt.Errorf("list the run's pool members: %w", err)
	}
	if run.RunnerID != nil && poolHasRunner(members, *run.RunnerID) ||
		run.RunnerID == nil && slices.ContainsFunc(members, func(m types.RunnerPoolMember) bool { return m.RemoteRunnerID == run.RunnerPoolExecutor }) {
		return nil, nil
	}
	name := run.RunnerPoolID.String() // a pool that cannot be named is still named by its id
	if pool, err := ps.GetRunnerPool(ctx, *run.RunnerPoolID); err == nil && pool.Name != "" {
		name = pool.Name
	}
	return &ownerRefusal{status: http.StatusConflict, reason: reasonRunnerLeftPool, msg: runnerLeftPoolMsg(name)}, nil
}
