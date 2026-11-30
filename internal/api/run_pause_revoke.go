// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/broker"
	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// revokeReceipt is what a stopped pause's credential revoke did for its generation Gen: the credentials it recorded
// as revoked, the GitHub tokens queued for hand-back, the run-scoped approvals it ended, whether the run token
// lineage is cut, how the lineage's own tokens were revoked (JTIRevoke: revoked, none, unsupported or failed), and
// the Azure DevOps token outcome (ADO: revoked, refused or unfinished).
type revokeReceipt struct {
	Gen                                    int64
	Credentials, GitHubQueued, LeasesEnded int
	LineageCut                             bool
	JTIRevoke, ADO                         string
}

// epochRevoker is the broker's revoke of what a run minted since its last stopped pause (broker.RevokeEpoch).
type epochRevoker interface {
	RevokeEpoch(ctx context.Context, runID uuid.UUID, gen int64) (broker.EpochRevoke, error)
}

// pauseRevokeActor is the audit actor of a stopped pause's own revoke rows.
const pauseRevokeActor = "wardyn/pause"

var (
	// errEpochRevokeUnsupported answers a broker that cannot revoke a stopped pause's mints.
	errEpochRevokeUnsupported = errors.New("the credential broker cannot revoke a stopped pause's credentials")
	// errEpochStoreUnwired answers a store that cannot cut a run's token lineage.
	errEpochStoreUnwired = errors.New("the run store cannot record a stopped pause's credential revoke")
)

// revokeAtPause makes the stopped pause of generation gen a credential boundary for run runID. The caller holds the
// run's lock on ctx, and ctx ends when that hold is lost. Unless the row still reads stopped at gen, the call is a
// no-op (a Resume moved it on, so nothing may reach the fresh lineage). Otherwise, in order: the run token lineage is
// cut, once per generation, and the tokens it held are revoked; the run-scoped credential approvals end; the run's
// Azure DevOps tokens are revoked; every credential the run minted since its last stopped pause is revoked; and the
// receipt is completed. It never revokes the run as a whole: a resumed or moved run mints on its fresh token.
func (s *Server) revokeAtPause(ctx context.Context, runID uuid.UUID, gen int64) (revokeReceipt, error) {
	rc := revokeReceipt{Gen: gen}
	es, ok := s.cfg.Store.(store.RunTokenEpoch)
	if !ok {
		return rc, errEpochStoreUnwired
	}
	cur, err := s.getRunHeld(ctx, runID)
	if err != nil {
		return rc, err
	}
	if cur.PausedReason != types.PauseStopped || pauseGen(cur) != gen {
		s.auditLineageAlreadyCut(ctx, runID, gen)
		type got struct {
			r        store.PauseRevoke
			complete bool
		}
		g, err := heldRead(ctx, func(ctx context.Context) (got, error) {
			r, complete, err := es.PauseRevokeFor(ctx, runID, gen)
			return got{r, complete}, err
		})
		if err != nil {
			return rc, err
		}
		return receiptOf(gen, g.r), nil
	}
	// The lineage, the leases and the owed events are each tried, and the Azure DevOps PAT revoke runs whatever they
	// answered, as every stop's did before the cut: a failure among them is returned after it, the receipt left
	// incomplete so the next call retries.
	var errs []error
	if err := s.cutAndRevokeLineage(ctx, es, runID, gen, &rc); err != nil {
		errs = append(errs, err)
	}
	if err := pauseLockHeld(ctx); err != nil { // the hold is lost: nothing more is written for this generation
		return rc, errors.Join(append(errs, err)...)
	}
	// Under the hold, so a pass that lost it never revokes the fresh tokens a later Resume gave the servers.
	if err := s.revokeMCPTokensAtPause(ctx, runID); err != nil {
		errs = append(errs, err)
	}
	if _, err := heldWrite(ctx, func(ctx context.Context) ([]uuid.UUID, error) { return es.EndRunCredentialLeases(ctx, runID, gen) }); err != nil {
		errs = append(errs, err)
	}
	if err := s.settleOwedPauseEvents(ctx, es, runID); err != nil {
		errs = append(errs, err)
	}
	var ado adoRevoke
	heldCall(ctx, heldRevokeBound, func(ctx context.Context) { ado = s.revokeRunPATs(ctx, runID, adoPATRevokePause) })
	rc.ADO = adoRevokeOutcome(ado)
	if len(errs) > 0 {
		return rc, errors.Join(errs...)
	}
	if err := pauseLockHeld(ctx); err != nil {
		return rc, err
	}
	if s.cfg.Broker != nil { // with no broker nothing was minted: every mint door refuses without one
		er, ok := s.cfg.Broker.(epochRevoker)
		if !ok {
			return rc, errEpochRevokeUnsupported
		}
		// A replay: each credential's revoke row has a fixed id and time, so a retry appends it once.
		if _, err := er.RevokeEpoch(store.WithAuditReplay(ctx), runID, gen); err != nil {
			return rc, err
		}
	}
	if _, err := heldWrite(ctx, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, es.RecordPauseRevoke(ctx, runID, gen, rc.ADO)
	}); err != nil {
		return rc, err
	}
	// The counts are the generation's durable rows, across every pass that touched it.
	type got struct {
		r        store.PauseRevoke
		complete bool
	}
	g, err := heldRead(ctx, func(ctx context.Context) (got, error) {
		r, complete, err := es.PauseRevokeFor(ctx, runID, gen)
		return got{r, complete}, err
	})
	if err != nil {
		return rc, err
	}
	out := receiptOf(gen, g.r)
	out.LineageCut, out.JTIRevoke, out.ADO = true, rc.JTIRevoke, rc.ADO
	return out, nil
}

// cutAndRevokeLineage cuts generation gen's token lineage, once per generation, and revokes the ids that cut
// stored while their revoke is owed: this generation's first call, or a call after a provider failure. Only the ids
// the generation's own cut stored are revoked, never the lineage that replaced them.
func (s *Server) cutAndRevokeLineage(ctx context.Context, es store.RunTokenEpoch, runID uuid.UUID, gen int64, rc *revokeReceipt) error {
	c, err := heldWrite(ctx, func(ctx context.Context) (store.CutLineage, error) { return es.CutRunTokenLineage(ctx, runID, gen) })
	if err != nil {
		return err
	}
	rc.LineageCut = true // cut now, or by this generation's first call
	if !c.Cut {
		s.auditLineageAlreadyCut(ctx, runID, gen)
	}
	rc.JTIRevoke = c.Revoked
	if c.Revoked != "" {
		return nil
	}
	if rc.JTIRevoke, err = s.revokeLineageJTIs(ctx, runID, c.JTI, c.Prev); err != nil {
		return err
	}
	_, err = heldWrite(ctx, func(ctx context.Context) (struct{}, error) {
		return struct{}{}, es.RecordLineageRevoked(ctx, runID, gen, rc.JTIRevoke)
	})
	return err
}

// revokeMCPTokensAtPause revokes the control-plane tokens of the run's MCP servers that start from a command: the
// current and the previous token of every row, whatever its state. The pause has ended each server, and Resume
// starts each one under a fresh token, so none of these is served again: not at a renewal, and not as the previous
// token of a row a later Restart replaces. A provider without single-token revoke revokes none, as for the lineage.
func (s *Server) revokeMCPTokensAtPause(ctx context.Context, runID uuid.UUID) error {
	jr, ok := s.cfg.Identity.(jtiRevoker)
	if !ok {
		return nil
	}
	rows, err := heldRead(ctx, func(ctx context.Context) ([]store.RunMCPSandbox, error) { return s.mcpSandboxRowsOf(ctx, runID) })
	if err != nil {
		return err
	}
	var errs []error
	for _, row := range rows {
		for _, j := range []string{row.CPTokenJTI, row.PrevCPTokenJTI} {
			if j == "" {
				continue
			}
			if err := jr.RevokeJTI(ctx, j, runID); err != nil {
				errs = append(errs, fmt.Errorf("revoke MCP server %s token %s: %w", row.ServerKey, j, err))
			}
		}
	}
	return errors.Join(errs...)
}

// pauseLockHeld is db.LockHeld, the check revokeAtPause makes before the leases end and before the broker's revoke;
// a test replaces it to lose the hold at either one.
var pauseLockHeld = db.LockHeld

// errPauseEventRefused is a pause's owed approval.expire event the audit store refused; it stays owed.
var errPauseEventRefused = errors.New("the audit store refused a stopped pause's approval.expire event")

// settleOwedPauseEvents writes every approval.expire event run runID's stopped pauses owe, each with the fixed id and
// time stored with it when its approval was ended, as an audit replay, so a retry appends it once. An event the
// audit store accepted or spooled is marked written; a refusal returns errPauseEventRefused with the event still
// owed, so the receipt does not complete.
func (s *Server) settleOwedPauseEvents(ctx context.Context, es store.RunTokenEpoch, runID uuid.UUID) error {
	owed, err := heldRead(ctx, func(ctx context.Context) ([]store.OwedPauseEvent, error) { return es.OwedPauseEvents(ctx, runID) })
	if err != nil {
		return err
	}
	for _, o := range owed {
		ev := s.auditEvent(&runID, types.ActorSystem, pauseRevokeActor, "approval.expire", o.ApprovalID.String(), "success",
			mustJSON(map[string]any{"cause": "run_pause", "pause_gen": o.Gen}))
		ev.ID, ev.Time = o.EventID, o.EventTime
		accepted := false
		heldCall(ctx, heldStoreCallBound, func(ctx context.Context) { accepted = s.recordAuditDurably(store.WithAuditReplay(ctx), ev) })
		if !accepted {
			return errPauseEventRefused
		}
		if _, err := heldWrite(ctx, func(ctx context.Context) (struct{}, error) {
			return struct{}{}, es.MarkPauseEventWritten(ctx, runID, o.ApprovalID)
		}); err != nil {
			return err
		}
	}
	return nil
}

// receiptOf is generation gen's receipt as the store keeps it.
func receiptOf(gen int64, r store.PauseRevoke) revokeReceipt {
	return revokeReceipt{Gen: gen, Credentials: r.Credentials, GitHubQueued: r.GitHubQueued, LeasesEnded: r.LeasesEnded,
		LineageCut: r.Cut, JTIRevoke: r.JTIRevoke, ADO: r.ADO}
}

// revokeLineageJTIs revokes the cut lineage's own tokens, jti and prev, one by one through the identity provider's
// optional single-token revoke, and returns every failure ("failed"). A provider without it gives "unsupported" and no error:
// the door gate and the renewal stamp still refuse those tokens.
func (s *Server) revokeLineageJTIs(ctx context.Context, runID uuid.UUID, jti, prev string) (string, error) {
	jr, ok := s.cfg.Identity.(jtiRevoker)
	if !ok {
		return "unsupported", nil
	}
	ids := []string{jti}
	if prev != jti {
		ids = append(ids, prev)
	}
	var errs []error
	n := 0
	for _, j := range ids {
		if j == "" {
			continue
		}
		n++
		if err := jr.RevokeJTI(ctx, j, runID); err != nil {
			errs = append(errs, fmt.Errorf("revoke run token %s: %w", j, err))
		}
	}
	switch {
	case len(errs) > 0:
		return "failed", errors.Join(errs...)
	case n == 0:
		return "none", nil
	}
	return "revoked", nil
}

// auditLineageAlreadyCut is the one row a call writes when it cuts no lineage: its generation was cut already, or
// the row has left it.
func (s *Server) auditLineageAlreadyCut(ctx context.Context, runID uuid.UUID, gen int64) {
	s.recordAuditHeld(ctx, s.auditEvent(&runID, types.ActorSystem, pauseRevokeActor, "credential.revoke", s.runSPIFFE(runID), "success",
		mustJSON(map[string]any{"scope": "run_pause", "pause_gen": gen, "lineage": "already_cut"})))
}

// runSPIFFE is run runID's SPIFFE ID, the target of its credential.revoke rows.
func (s *Server) runSPIFFE(runID uuid.UUID) string {
	return "spiffe://" + s.cfg.TrustDomain + "/agent-run/" + runID.String()
}

// adoRevokeOutcome names an Azure DevOps token revoke's outcome on a receipt.
func adoRevokeOutcome(a adoRevoke) string {
	switch a {
	case adoRevokeRefused:
		return "refused"
	case adoRevokeUnfinished:
		return "unfinished"
	}
	return "revoked"
}

// revokeAudit is a receipt's value on the run.pause row: "failed" when the revoke returned an error.
func revokeAudit(rc revokeReceipt, err error) any {
	if err != nil {
		return "failed"
	}
	return map[string]any{"gen": rc.Gen, "credentials": rc.Credentials, "github_queued": rc.GitHubQueued,
		"leases_ended": rc.LeasesEnded, "lineage_cut": rc.LineageCut, "jti_revoke": rc.JTIRevoke, "ado": rc.ADO}
}

// settleRevoke is a settle's revoke of a stopped pause whose start is owed, after its sandbox was ended, with the
// run's lock held on lctx: a complete receipt needs no call; otherwise revokeAtPause runs on a context of its own
// bound that ends only when the hold is lost. False fails the settle, so the next pass retries.
func (s *Server) settleRevoke(ctx, lctx context.Context, cur types.AgentRun) bool {
	if cur.PausedReason != types.PauseStopped {
		return true
	}
	es, ok := s.cfg.Store.(store.RunTokenEpoch)
	if !ok {
		slog.WarnContext(ctx, "wardynd: settling a stopped pause cannot revoke its credentials", slog.String("run_id", cur.ID.String()))
		return false
	}
	gen := pauseGen(cur)
	complete, err := heldRead(lctx, func(ctx context.Context) (bool, error) {
		_, complete, err := es.PauseRevokeFor(ctx, cur.ID, gen)
		return complete, err
	})
	if err != nil {
		slog.WarnContext(ctx, "wardynd: settling a stopped pause could not read its revoke", slog.String("run_id", cur.ID.String()), slog.Any("err", err))
		return false
	}
	if complete {
		return true
	}
	lost, release := db.WithoutCancelUnlessLost(lctx)
	defer release()
	rctx, cancel := context.WithTimeout(lost, heldRevokeBound+30*time.Second)
	defer cancel()
	if _, err := s.revokeAtPause(rctx, cur.ID, gen); err != nil {
		slog.WarnContext(ctx, "wardynd: settling a stopped pause could not revoke its credentials", slog.String("run_id", cur.ID.String()), slog.Any("err", err))
		return false
	}
	return true
}
