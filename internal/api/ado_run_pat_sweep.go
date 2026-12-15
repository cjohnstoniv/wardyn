// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// Revoking the `minted_pat` lane's tokens. Every token a run holds is revoked together, and only where the run can no
// longer use them:
//   - the end paths: revokeRunCascade (completion, failure, lease loss, reconcile, the probe reclaim, the sandbox
//     sweeps), the kill (killTeardownTail), the idle and max-age stops (RevokeStoppedRun) and a kept run's end
//     (revokeRunBroker);
//   - pause (pauseRun), drift (resolveADOInjection), and the erase of a person's credentials
//     (handleErasePersonCredentials);
//   - the sweep below, the backstop for all of them.
//
// Renewal and widening revoke nothing: a host may still hold the older token (ado_run_pat_cache.go).

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// adoRunPATSweepEvery is the sweep's cadence; it rides the run watcher's tick.
const adoRunPATSweepEvery = 5 * time.Minute

// adoRevoke is what revoking one or more tokens came to. The values rise with
// what is left to do, so a revoke of several keeps the max.
type adoRevoke int

const (
	adoRevoked          adoRevoke = iota // every token revoked, unknown to Azure DevOps, or expired
	adoRevokeRefused                     // one refused for good: it works until its valid_to
	adoRevokeUnfinished                  // one did not finish: trying again could still revoke it
)

// revokeRunPATs revokes every token still recorded live for runID and drops
// the run's cache entry, or, for a pause, empties it so the resume creates a
// new one. Best-effort: a revoke that did not complete stays recorded for the
// sweep. It reports the worst outcome among the run's tokens.
func (s *Server) revokeRunPATs(ctx context.Context, runID uuid.UUID, reason string) adoRevoke {
	return s.revokeRunPATsIf(ctx, runID, reason, nil)
}

// revokeRunPATsIf is revokeRunPATs for a caller that decided from an earlier read: still is asked once the
// run's token lock is held, before any row is chosen or the cache touched, and false leaves the run alone.
// The sweep's pause revoke uses it, so a resume that finished before the lock does not lose its new token.
func (s *Server) revokeRunPATsIf(ctx context.Context, runID uuid.UUID, reason string, still func(context.Context) bool) adoRevoke {
	st, ok := s.cfg.Store.(store.RunPATStore)
	if !ok {
		return adoRevoked
	}
	ctx, e, unlock, lerr := s.lockRunPAT(ctx, runID)
	if lerr != nil {
		slog.WarnContext(ctx, "wardynd: a run's Azure DevOps token lock could not be taken; its tokens are not revoked now; the sweep retries an ended or paused run, and a live run's next relayed resolve judges it again",
			slog.String("run_id", runID.String()), slog.Any("err", lerr))
		return adoRevokeUnfinished
	}
	defer unlock()
	if still != nil && !still(ctx) {
		return adoRevoked
	}
	rows, err := st.ListUnrevokedRunPATs(ctx, store.RunPATFilter{RunID: runID})
	out := adoRevoked
	if err != nil {
		slog.WarnContext(ctx, "wardynd: listing a run's Azure DevOps tokens to revoke failed; the sweep retries",
			slog.String("run_id", runID.String()), slog.Any("err", err))
		out = adoRevokeUnfinished
	}
	for _, p := range rows {
		out = max(out, s.revokeRunPAT(ctx, st, p, reason))
	}
	if reason == adoPATRevokePause {
		e.cur, e.caps, e.paused = adoPAT{}, nil, true
		if e.owner == "" && len(rows) > 0 {
			e.owner = rows[0].Owner
		}
		if err := s.saveRunPAT(ctx, runID, e); err != nil {
			slog.WarnContext(ctx, "wardynd: a paused run's Azure DevOps token state was not recorded; the next resolve may create a token the sweep then revokes",
				slog.String("run_id", runID.String()), slog.Any("err", err))
		}
		return out
	}
	if err := s.dropRunPAT(ctx, runID); err != nil {
		slog.WarnContext(ctx, "wardynd: a run's Azure DevOps token state was not dropped",
			slog.String("run_id", runID.String()), slog.Any("err", err))
	}
	return out
}

// revokeOwnerRunPATs revokes every live token created in owner's name, run by
// run: a person disconnected, or an admin erased their credentials. It reports
// the worst outcome among them.
func (s *Server) revokeOwnerRunPATs(ctx context.Context, owner, reason string) adoRevoke {
	st, ok := s.cfg.Store.(store.RunPATStore)
	if !ok || owner == "" {
		return adoRevoked
	}
	rows, err := st.ListUnrevokedRunPATs(ctx, store.RunPATFilter{Owner: owner})
	if err != nil {
		slog.WarnContext(ctx, "wardynd: listing a person's Azure DevOps tokens to revoke failed; the sweep retries",
			slog.Any("err", err))
		return adoRevokeUnfinished
	}
	out, done := adoRevoked, map[uuid.UUID]bool{}
	for _, p := range rows {
		if !done[p.RunID] {
			done[p.RunID] = true
			out = max(out, s.revokeRunPATs(ctx, p.RunID, reason))
		}
	}
	return out
}

// revokeRunPAT revokes one token and closes its row. A token past its validTo
// has expired on its own and is only closed. A revoke Azure DevOps refused for
// good is closed with the error (the token then lives to its validTo); one
// that did not complete stays open for the sweep.
func (s *Server) revokeRunPAT(ctx context.Context, st store.RunPATStore, p store.RunPAT, reason string) adoRevoke {
	if !p.ValidTo.After(s.cfg.Now()) {
		s.closeRunPAT(ctx, st, p, adoPATRevokeExpired, p.LastError)
		return adoRevoked
	}
	data := map[string]any{"reason": reason, "authorization_id": p.AuthorizationID, "owner": p.Owner,
		"provider_row": p.ProviderRowID, "organisation": p.Org}
	transient, err := s.deleteRunPAT(ctx, p)
	if err == nil {
		if s.closeRunPAT(ctx, st, p, reason, "") {
			s.recordAudit(ctx, s.auditEvent(&p.RunID, types.ActorSystem, "wardynd", adoPATAuditRevoke,
				p.AuthorizationID.String(), "success", mustJSON(data)))
		}
		return adoRevoked
	}
	data["error"], data["abandoned"] = auditStep(ctx, auditStepRevokeToken, err, slog.String("run_id", p.RunID.String()),
		slog.String("authorization_id", p.AuthorizationID.String())), !transient
	s.recordAudit(ctx, s.auditEvent(&p.RunID, types.ActorSystem, "wardynd", adoPATAuditRevokeFailed,
		p.AuthorizationID.String(), "failure", mustJSON(data)))
	if !transient {
		s.closeRunPAT(ctx, st, p, reason, err.Error())
		return adoRevokeRefused
	}
	if nerr := st.NoteRunPATRevokeFailed(ctx, p.RunID, p.AuthorizationID, err.Error()); nerr != nil {
		slog.WarnContext(ctx, "wardynd: recording an Azure DevOps token's failed revoke failed",
			slog.String("run_id", p.RunID.String()), slog.Any("err", nerr))
	}
	return adoRevokeUnfinished
}

// closeRunPAT marks p's row closed and reports whether this call closed it.
func (s *Server) closeRunPAT(ctx context.Context, st store.RunPATStore, p store.RunPAT, reason, lastError string) bool {
	closed, err := st.MarkRunPATRevoked(ctx, p.RunID, p.AuthorizationID, reason, lastError)
	if err != nil {
		slog.WarnContext(ctx, "wardynd: recording an Azure DevOps token's revoke failed; the sweep retries",
			slog.String("run_id", p.RunID.String()), slog.Any("err", err))
	}
	return closed
}

// deleteRunPAT asks Azure DevOps to revoke p in its owner's name. A token
// Azure DevOps no longer knows is revoked. transient reports whether trying
// again later could succeed.
func (s *Server) deleteRunPAT(ctx context.Context, p store.RunPAT) (transient bool, err error) {
	if s.cfg.ADOEntra == nil {
		return false, errADOPATUnavailable
	}
	// The row is looked up by id: the sign-in source serves only an enabled
	// row, and a disabled one is the most common reason a token is revoked.
	source := s.cfg.ADOEntra
	if byRow := s.cfg.ADOEntraByRow; byRow != nil {
		source = func(ctx context.Context) (ADOEntraConfig, bool, error) { return byRow(ctx, p.ProviderRowID) }
	}
	cfg, found, err := source(ctx)
	switch {
	case err != nil:
		return true, fmt.Errorf("read the sign-in configuration: %w", err)
	case !found || cfg.RowID != p.ProviderRowID:
		return false, errors.New("the sign-in this token was created through is no longer configured")
	}
	client, err := s.runPATClient(cfg)
	if err != nil {
		return false, err
	}
	access, err := s.mintAccess(ctx, cfg, p.Owner)
	if err != nil {
		return ADOEntraClassify(err) == ADOEntraFailureUnavailable && !errors.Is(err, ErrADOMintNeedsSecret), err
	}
	err = client.Revoke(ctx, p.Org, access.AccessToken, p.AuthorizationID.String())
	var pe *adoPATError
	switch {
	case err == nil, errors.As(err, &pe) && pe.Status == http.StatusNotFound:
		return false, nil
	case pe != nil:
		return adoPATTransientStatus(pe.Status), err
	}
	return true, err
}

// sweepRunPATs is the backstop: at most once per adoRunPATSweepEvery it
// revokes the tokens of every run that has ended, is kept after its end, is
// paused or is gone, closes the rows of tokens past their validTo, and deletes
// what an erase kept of a refused token past its validTo. On a
// live run it also retries a token whose revoke failed transiently (a drift
// refusal, or a pause revoke followed by a resume); its other older tokens, kept
// by a renewal or a widening, are left to their validTo.
func (s *Server) sweepRunPATs(ctx context.Context) error {
	st, ok := s.cfg.Store.(store.RunPATStore)
	if !ok || !s.adoRunPATs.sweepDue(s.cfg.Now()) {
		return nil
	}
	rows, err := st.ListUnrevokedRunPATs(ctx, store.RunPATFilter{})
	if err != nil {
		return fmt.Errorf("list unrevoked run tokens: %w", err)
	}
	byRun := map[uuid.UUID][]store.RunPAT{}
	var order []uuid.UUID
	for _, p := range rows {
		if byRun[p.RunID] == nil {
			order = append(order, p.RunID)
		}
		byRun[p.RunID] = append(byRun[p.RunID], p)
	}
	for _, runID := range order {
		run, gerr := s.cfg.Store.GetRun(ctx, runID)
		switch {
		case errors.Is(gerr, store.ErrNotFound):
			s.revokeRunPATs(ctx, runID, adoPATRevokeSweep)
		case gerr != nil:
			continue
		case run.State.IsTerminal() || run.LostAt != nil:
			s.revokeRunPATs(ctx, runID, adoPATRevokeSweep)
		case run.PausedAt != nil:
			s.revokeRunPATsIf(ctx, runID, adoPATRevokePause, s.runStillPaused(runID))
		default:
			s.sweepLiveRunPATs(ctx, st, runID, byRun[runID])
		}
	}
	if d, ok := s.cfg.Store.(erasedRunPATDeleter); ok {
		if _, err := d.DeleteErasedRefusedRunPATs(ctx); err != nil {
			return fmt.Errorf("delete erased refused run tokens: %w", err)
		}
	}
	return nil
}

// runStillPaused reads the run again and is true only while it is still paused. A read that fails is false:
// the next pass judges the run again.
func (s *Server) runStillPaused(runID uuid.UUID) func(context.Context) bool {
	return func(ctx context.Context) bool {
		run, err := s.cfg.Store.GetRun(ctx, runID)
		return err == nil && run.PausedAt != nil
	}
}

// erasedRunPATDeleter deletes the record an erase kept of a token Azure DevOps refused to revoke, once
// the token has expired (store.PG): a person a SCIM purge removed is never erased again.
type erasedRunPATDeleter interface {
	DeleteErasedRefusedRunPATs(ctx context.Context) (int64, error)
}

// sweepLiveRunPATs closes the expired rows of a live run and retries, under
// the run's lock, each unexpired row whose earlier revoke failed transiently
// (LastError is only ever set by that failure on an open row). A row without
// one is a renewal's or a widening's older token and is left alone.
func (s *Server) sweepLiveRunPATs(ctx context.Context, st store.RunPATStore, runID uuid.UUID, rows []store.RunPAT) {
	ctx, unlock, ok := s.tryLock(ctx, db.ADORunTokenLockClass, runID.String())
	if !ok {
		return // held elsewhere: the next pass
	}
	defer unlock()
	for _, p := range rows {
		if !p.ValidTo.After(s.cfg.Now()) {
			s.closeRunPAT(ctx, st, p, adoPATRevokeExpired, p.LastError)
		} else if p.LastError != "" {
			s.revokeRunPAT(ctx, st, p, adoPATRevokeSweep)
		}
	}
}

// sweepDue reports whether a sweep is due at now, and if so claims it.
func (c *adoRunPATCache) sweepDue(now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.sweptAt.IsZero() && now.Sub(c.sweptAt) < adoRunPATSweepEvery {
		return false
	}
	c.sweptAt = now
	return true
}
