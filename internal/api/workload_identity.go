// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"

	"github.com/google/uuid"
	"github.com/spiffe/go-spiffe/v2/spiffeid"

	"github.com/cjohnstoniv/wardyn/internal/identity"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

type launchWorkloadKey struct{}

// withLaunchWorkload marks ctx as wl's launch, so the run it creates is minted under wl's SPIFFE ID
// (identity.RunPath), and so is a queued one when it starts (queueAuthority.WorkloadOwner).
func withLaunchWorkload(ctx context.Context, wl store.Workload) context.Context {
	return context.WithValue(ctx, launchWorkloadKey{}, identity.Workload{Owner: wl.Owner, Name: wl.Name})
}

// launchWorkloadFrom is the workload ctx launches for, zero for any other launch.
func launchWorkloadFrom(ctx context.Context) identity.Workload {
	w, _ := ctx.Value(launchWorkloadKey{}).(identity.Workload)
	return w
}

// workload is the workload the queued launch was for (captureQueueAuthority), zero for any other.
func (a queueAuthority) workload() identity.Workload {
	return identity.Workload{Owner: a.WorkloadOwner, Name: a.WorkloadName}
}

// errNoWorkloadMint is a workload's run on a provider that cannot name it: the run is refused, never
// minted under the ad-hoc ID a relying party would not admit as the workload's.
var errNoWorkloadMint = errors.New("the identity provider cannot name a workload's run")

// mintRunIdentity mints runID's run token for the internal audience: under w's SPIFFE ID for a run a
// workload launched, and the ad-hoc one when w is zero. Every mint of a workload's or an ad-hoc run's own
// identity goes through it, so a run keeps the ID its first mint gave it; a workspace step's helper run
// (workspace_run_launch.go) mints the ad-hoc form directly, and is never a workload's.
func (s *Server) mintRunIdentity(ctx context.Context, runID uuid.UUID, w identity.Workload, humanSub, sponsor string, operatorOwned bool) (identity.RunIdentity, error) {
	return s.mintRunIdentityAs(ctx, runID, w, humanSub, sponsor, operatorOwned, internalAudience)
}

// mintRunIdentityAs is mintRunIdentity for the audience aud, under the same SPIFFE ID: an MCP sandbox's proxy
// token is the run's identity for mcpSandboxAudience.
func (s *Server) mintRunIdentityAs(ctx context.Context, runID uuid.UUID, w identity.Workload, humanSub, sponsor string, operatorOwned bool, aud string) (identity.RunIdentity, error) {
	ancestors, err := s.runLineage(ctx, runID)
	if err != nil {
		return identity.RunIdentity{}, err
	}
	if lm, ok := s.cfg.Identity.(identity.LineageRunMinter); ok && len(ancestors) > 0 {
		return lm.MintLineageRunIdentity(ctx, runID, w, humanSub, sponsor, aud, operatorOwned, ancestors)
	}
	if w == (identity.Workload{}) {
		return s.cfg.Identity.MintRunIdentity(ctx, runID, humanSub, sponsor, aud, operatorOwned)
	}
	m, ok := s.cfg.Identity.(identity.WorkloadRunMinter)
	if !ok {
		return identity.RunIdentity{}, errNoWorkloadMint
	}
	return m.MintWorkloadRunIdentity(ctx, runID, w, humanSub, sponsor, aud, operatorOwned)
}

// errParentNoIdentity is a child run whose lineage names a run with no SPIFFE ID.
var errParentNoIdentity = errors.New("a parent run has no identity")

// errChildRunNoAncestors is a stored child run whose ancestors read as none: nothing it is minted, judged or started
// with may then stand in for its tree.
var errChildRunNoAncestors = errors.New("a child run has no ancestors")

// runLineage is the SPIFFE IDs of runID's ancestors, nearest first, for its token's act chain; nil for a run with no
// parent. While a child run is being created (its row is not stored yet) the chain is its parent's ID, then each of the
// parent's ancestors'; any other mint (a revive, a renewal, an MCP sandbox's) reads it from the stored run. A run with
// no row yet is an ordinary create's, and has no lineage. A stored child run whose ancestors read as none is an error,
// as on the gateway path: its token is never minted without its lineage.
func (s *Server) runLineage(ctx context.Context, runID uuid.UUID) ([]string, error) {
	var runs []types.AgentRun
	if c := childRunFrom(ctx); c != nil {
		runs = append([]types.AgentRun{c.parent}, c.ancestors...)
	} else if rt, ok := s.cfg.Store.(store.RunTrees); ok {
		run, err := s.cfg.Store.GetRun(ctx, runID)
		if errors.Is(err, store.ErrNotFound) || (err == nil && run.ParentRunID == nil) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		if runs, err = rt.RunAncestors(ctx, runID); err != nil {
			return nil, err
		}
		if len(runs) == 0 {
			return nil, errChildRunNoAncestors
		}
	}
	ids := make([]string, 0, len(runs))
	for _, r := range runs {
		if r.SPIFFEID == "" {
			return nil, errParentNoIdentity
		}
		ids = append(ids, r.SPIFFEID)
	}
	if len(ids) == 0 {
		return nil, nil
	}
	return ids, nil
}

// runWorkloadOf is the workload a run's SPIFFE ID names, read back so a revive or a renewal mints the
// run under the ID it started with; zero when the ID is the ad-hoc form, names another run, or is not a
// run's.
func runWorkloadOf(spiffeID string, runID uuid.UUID) identity.Workload {
	id, err := spiffeid.FromString(spiffeID)
	if err != nil {
		return identity.Workload{}
	}
	w, run, err := identity.ParseRunPath(id.Path())
	if err != nil || run != runID {
		return identity.Workload{}
	}
	return w
}
