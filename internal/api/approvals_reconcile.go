// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/hostrules"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// ReconcileWorkspaceEgressDecisions re-applies decided `always` egress verdicts
// to the run's primary workspace (persistWorkspaceEgressDecision is not atomic
// with Decide). AddWorkspaceEgressDecision is an idempotent upsert that also
// clears the mirror list. Returns the count re-applied. It runs once
// at boot (cmd/wardynd). ponytail: boot-only heals on the next restart; a periodic
// tick would heal sooner on a laptop that rarely reboots — add one if that window
// proves too wide.
// The operator's newest action must win: per (workspace, host) only the latest DecidedAt is kept, and a decision older
// than Workspace.EgressEditedAt (stamped by the egress-list PUTs) is skipped, since an undone `always` still reads
// APPROVED and a per-approval "applied" marker could not tell. Decided rows are never deleted, so the decision set is
// read in bounded pages of a narrow projection (egressDecisionsToReconcile). The edit rule is checked twice more where a
// stale read could miss it: against the workspace row the apply loop reads, and in the write (store.WithEgressDecidedAt).
func (s *Server) ReconcileWorkspaceEgressDecisions(ctx context.Context) (int, error) {
	if s.cfg.Store == nil || s.cfg.Approvals == nil {
		return 0, nil
	}
	decisions, err := s.egressDecisionsToReconcile(ctx)
	if err != nil {
		return 0, err
	}
	reconciled := 0
	for _, d := range decisions {
		// Re-run the live path's direction-specific rejects against the CURRENT
		// workspace row: alwaysEgressDecision checks only the predicates that need the
		// approval. The heal replays a verdict recorded at t0 against the workspace as it
		// is at boot, and the two can diverge (`egress:<host>` marked REQUIRED after an
		// older deny-always, which the live API answers 400 for). EgressEditedAt does not
		// cover this: the requirements PUT does not stamp it. Skipped and audited, not
		// silently: "why did this host not get onto this list" needs an answer.
		ws, werr := s.cfg.Store.GetWorkspace(ctx, d.workspace)
		if werr != nil {
			continue // workspace gone; nothing to persist onto (as before)
		}
		if ws.EgressEditedAt != nil && d.decidedAt.Before(*ws.EgressEditedAt) {
			continue // the operator's own list edit overruled this verdict since the scan
		}
		reason, rerr := s.healRejects(ctx, ws, d)
		if rerr != nil {
			// The model hosts are unknown, so a deny cannot be judged safe; the next boot retries.
			slog.ErrorContext(ctx, "wardynd: judge a decided host against model provider hosts at boot",
				slog.String("workspace_id", d.workspace.String()), slog.Any("err", rerr))
			s.auditHealDecision(ctx, d, ws.OwnedBy, "failure", writebackAuditStoreError)
			continue
		}
		if reason != "" {
			s.auditHealDecision(ctx, d, ws.OwnedBy, "failure", reason)
			continue
		}
		// A list that already holds the verdict has nothing to heal: no write, no
		// audit row, and not counted, so a restart re-audits only what it changed.
		if healHolds(ws, d) {
			continue
		}
		// Best-effort, exactly like the live write-back: a deleted workspace, a
		// cap-reached list or a list edited since d was decided is skipped, not
		// fatal to the rest of the reconcile.
		written, err := s.cfg.Store.AddWorkspaceEgressDecision(store.WithEgressDecidedAt(ctx, d.decidedAt), d.workspace, d.host, d.allow, maxApprovedEgress)
		if err != nil {
			detail := writebackEgressAuditDetail(err)
			if detail == writebackAuditStoreError {
				slog.ErrorContext(ctx, "wardynd: re-apply a decided host to a workspace's egress lists at boot",
					slog.String("workspace_id", d.workspace.String()), slog.Any("err", err))
			}
			s.auditHealDecision(ctx, d, ws.OwnedBy, "failure", detail)
			continue
		}
		s.auditHealDecision(ctx, d, written.OwnedBy, "success", "")
		reconciled++
	}
	return reconciled, nil
}

// healHolds reports whether ws already carries d: the host on d's own list and
// off the opposite one, which is the state AddWorkspaceEgressDecision leaves.
func healHolds(ws types.Workspace, d egressDecision) bool {
	own, other := ws.ApprovedEgress, ws.DeniedEgress
	if !d.allow {
		own, other = other, own
	}
	return slices.Contains(own, d.host) && !slices.Contains(other, d.host)
}

// egressDecision is one `always`-scoped verdict the boot heal may re-apply: the
// workspace it lands on, the host, the direction, and WHEN the human decided it.
// decidedAt is what makes two decisions on the same host comparable; it is the
// zero time for a row with no decided_at, which sorts oldest — a decided row
// always carries one in Postgres, so the zero value only ever means "as old as
// possible", never "recent".
type egressDecision struct {
	workspace uuid.UUID
	host      string
	allow     bool
	decidedAt time.Time
}

// egressReplayPage bounds one read of the heal's decision set. The set is
// operator-made `always` verdicts only, so pages are few; the bound keeps any
// single read, and the rows held while it is folded, independent of how many
// verdicts the table has accumulated.
const egressReplayPage = 200

// egressDecisionsToReconcile is the boot heal's decision set: for each (workspace, host) the single NEWEST decided `always` egress
// verdict, minus any verdict the operator has since overruled by editing that workspace's egress lists directly. Ordered
// oldest-first so a boot log reads chronologically; the entries are independent, so the order is for humans, not correctness.
//
// It reads the store's narrow projection (store.DecidedAlwaysEgressPager), in keyset pages: the kind and scope filter runs in SQL,
// and no reason or other decided column is read, so a decided approval the heal cannot replay costs nothing however large its
// reason. alwaysEgressDecision still applies the same kind and scope test, so which verdict wins is decided as before. A backend
// without the projection is an error, never a fall back to reading every decided row.
func (s *Server) egressDecisionsToReconcile(ctx context.Context) ([]egressDecision, error) {
	pager, ok := s.cfg.Approvals.(store.DecidedAlwaysEgressPager)
	if !ok {
		return nil, errors.New("approval backend has no decided always-egress projection")
	}
	type listKey struct {
		workspace uuid.UUID
		host      string
	}
	newest := map[listKey]egressDecision{}
	tied := map[listKey]time.Time{} // when opposing verdicts last shared one stamp
	edits := map[uuid.UUID]egressEdit{}
	// APPROVED and DENIED only, and that is the whole list on purpose: a durable
	// `always` verdict is something a human decided. EXPIRED and CANCELLED carry
	// no decision at all (both write the zero scope — the sweeper because nobody
	// answered, the terminal-run cascade because the run ended), so there is
	// nothing to replay into a workspace's egress lists and a cancelled approval
	// must never widen one. Pinned by a test, since the omission is the behaviour.
	for _, state := range []types.ApprovalState{types.ApprovalApproved, types.ApprovalDenied} {
		// Walked until an EMPTY page, not a short one: a backend that returns
		// fewer rows than asked is still read to the end.
		var afterAt time.Time
		afterID := uuid.Nil
		for {
			aps, err := pager.ListDecidedAlwaysEgressPage(ctx, state, afterAt, afterID, egressReplayPage)
			if err != nil {
				return nil, err
			}
			if len(aps) == 0 {
				break
			}
			afterAt, afterID = aps[len(aps)-1].RequestedAt, aps[len(aps)-1].ID
			for _, ap := range aps {
				d, ok := s.alwaysEgressDecision(ctx, ap, state == types.ApprovalApproved)
				if !ok {
					continue
				}
				edited, known := s.lastEgressEdit(ctx, edits, d.workspace)
				if !known {
					continue // can't tell whether the operator overruled it; the next boot retries
				}
				if !edited.IsZero() && d.decidedAt.Before(edited) {
					continue // the operator's own list edit is newer than this verdict
				}
				key := listKey{d.workspace, d.host}
				if prev, seen := newest[key]; seen && !prev.decidedAt.Before(d.decidedAt) {
					if prev.decidedAt.Equal(d.decidedAt) && prev.allow != d.allow {
						tied[key] = d.decidedAt // the rows cannot say which verdict came last
					}
					continue
				}
				newest[key] = d
			}
		}
	}
	out := make([]egressDecision, 0, len(newest))
	for key, d := range newest {
		if at, ok := tied[key]; ok && !at.Before(d.decidedAt) {
			// Opposing verdicts share the newest stamp: the workspace's lists stay as they are.
			slog.WarnContext(ctx, "api: opposing always egress decisions share one time; the workspace's lists are left as they are",
				slog.String("workspace_id", key.workspace.String()), slog.String("host", key.host))
			continue
		}
		out = append(out, d)
	}
	slices.SortFunc(out, func(a, b egressDecision) int {
		if c := a.decidedAt.Compare(b.decidedAt); c != 0 {
			return c
		}
		return strings.Compare(a.host, b.host)
	})
	return out, nil
}

// alwaysEgressDecision resolves one decided approval row into the workspace write it stands for, or reports false when it stands for
// none: a non-egress kind, a scope short of `always`, a host that would not survive the write-time shape or spelling check (logged),
// a run that no longer exists, or a run with no recorded workspace link.
//
// These are the predicates that need only the APPROVAL. The live decide path applies two more that need the current workspace row,
// approveAlwaysRejects and denyAlwaysReject, and this function deliberately does not: it is called per approval, while the workspace
// is read once per decision in the caller's loop, which is where healRejects asks them. Getting this wrong lets the heal re-write,
// on every boot, a deny the live API answers 400 for.
func (s *Server) alwaysEgressDecision(ctx context.Context, ap types.ApprovalRequest, allow bool) (egressDecision, bool) {
	if ap.Kind != types.ApprovalEgressDomain || ap.DecisionScope.Normalize() != types.ScopeAlways {
		return egressDecision{}, false
	}
	host := approvalHost(ap)
	if host == "" || !hostrules.ValidApprovedHost(host) {
		return egressDecision{}, false
	}
	// resolveAlwaysTarget refuses it now; one decided before that is not re-applied, since it would stop
	// each run of the workspace at load.
	if err := proxy.ValidConfigHost(host); err != nil {
		slog.WarnContext(ctx, "api: always egress decision not re-applied", slog.String("approval_id", ap.ID.String()),
			slog.String("host", host), slog.String("why", err.Error()))
		return egressDecision{}, false
	}
	run, err := s.cfg.Store.GetRun(ctx, ap.RunID)
	if err != nil {
		return egressDecision{}, false // run gone; nothing to persist onto
	}
	target := primaryWorkspace(run)
	if target == uuid.Nil {
		return egressDecision{}, false
	}
	d := egressDecision{workspace: target, host: host, allow: allow}
	if ap.DecidedAt != nil {
		d.decidedAt = *ap.DecidedAt
	}
	return d, true
}

// egressEdit is lastEgressEdit's memoized answer: at is the stamp (zero when the
// workspace was never edited that way) and known is false when the read failed.
type egressEdit struct {
	at    time.Time
	known bool
}

// lastEgressEdit is when the operator last REPLACED one of this workspace's
// egress lists through the approved-egress/denied-egress PUTs, memoized in edits
// so the scan costs one GetWorkspace per workspace rather than per approval.
//
// at is zero when the workspace was never edited that way — nothing is skipped.
// known is false when the workspace could not be read: that is NOT "never
// edited", since an edit may be exactly what the failed read would have shown, so
// the caller skips the decision (fail closed) and the next boot retries.
func (s *Server) lastEgressEdit(ctx context.Context, edits map[uuid.UUID]egressEdit, id uuid.UUID) (at time.Time, known bool) {
	if e, ok := edits[id]; ok {
		return e.at, e.known
	}
	var e egressEdit
	if ws, err := s.cfg.Store.GetWorkspace(ctx, id); err == nil {
		e.known = true
		if ws.EgressEditedAt != nil {
			e.at = *ws.EgressEditedAt
		}
	}
	edits[id] = e
	return e.at, e.known
}

// healRejects re-asks the LIVE decide path's direction-specific question about a
// verdict the heal is about to replay, returning the operator-facing reason it
// would be refused today, or "" to proceed.
//
// It is the live path's own two predicates, called on the CURRENT row —
// approveAlwaysRejects for an approve, denyAlwaysReject for a deny — rather than
// a reimplementation, so the heal cannot drift into writing something the API
// refuses. The asymmetry is theirs, not this function's: an approve is rejected
// for a host already routed by construction, a deny for a host the workspace's
// requirements contract marks required.
func (s *Server) healRejects(ctx context.Context, ws types.Workspace, d egressDecision) (string, error) {
	if d.allow {
		if _, dead := s.approveAlwaysRejects(ctx, ws)[d.host]; dead {
			return "host is already routed or wired in by construction; a permanent approved-egress entry for it is never consulted", nil
		}
		return "", nil
	}
	return s.denyAlwaysReject(ctx, ws, d.host)
}

// auditHealDecision records what the boot heal did to a workspace's egress list.
//
// The heal made DURABLE writes and recorded nothing at all, while its live twin
// persistWorkspaceEgressDecision audits even its give-up paths precisely so "one
// audit query answers 'how did this host get onto this workspace's list'". A
// host that appears only because a boot replayed a months-old verdict was
// exactly the case that query could not answer.
//
// Same action namespace and the same O5 cross-user marker as the live path, so
// the two are one queryable stream; the SOURCE distinguishes them ("boot-heal"
// rather than "approval:<id>"), because "an operator clicked this" and "a
// restart replayed this" are different facts about the same row.
func (s *Server) auditHealDecision(ctx context.Context, d egressDecision, owner, outcome, detail string) {
	action := "workspace.egress.deny"
	if d.allow {
		action = "workspace.egress.approve"
	}
	data := map[string]any{"domains": []string{d.host}, "source": "boot-heal"}
	if detail != "" {
		data["detail"] = detail
	}
	s.recordAudit(ctx, s.auditEvent(nil, types.ActorSystem, "wardynd", action, d.workspace.String(), outcome,
		auditWorkspaceDataFor("", owner, data)))
}
