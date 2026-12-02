// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// moveSuccessEvent is the move's run.move success row, built before the commit so it can commit with the move. The
// commit's insert skips the recorder chain, so the row takes the chain's steps by hand, as a policy-stale escalation's
// cancel does: the request stamps, the run's policy stamp, then cfg.RunnerAuditPrepare (masking and the seal policy).
// All run before the transaction, since the seal reads through the pool. Its deliveries are the run's before the
// commit rewrites them for the destination. prepared is false only for a server with no preparation (one built
// without the recorder chain's steps), whose row is recorded through its recorder first thing after the commit. A
// preparation that fails, or deliveries that cannot be read, is an error: the move must not commit without its row.
func (x *moveExec) moveSuccessEvent(ctx context.Context) (ev types.AuditEvent, prepared bool, err error) {
	s := x.s
	prior, err := x.priorDeliveries(ctx)
	if err != nil {
		return types.AuditEvent{}, false, err
	}
	ev = s.auditEvent(&x.run.ID, x.actorType, x.principal, "run.move", x.run.ID.String(), "success", mustJSON(map[string]any{
		"move_id": x.mv.ID.String(), "from": string(x.mv.FromPlacement), "to": string(x.mv.ToPlacement),
		"evidence_source": string(x.mv.ToEvidenceSource), "prior_evidence_source": string(x.mv.FromEvidenceSource),
		"runner_trust_class": string(x.plan.Trust), "prior_runner_trust_class": string(x.mv.FromTrustClass),
		"prior_deliveries": prior, "manifest_sha256": x.manifest.Digest, "skipped": x.manifest.Skipped,
	}))
	if s.cfg.RunnerAuditPrepare == nil {
		return ev, false, nil
	}
	stamped := s.stampAuditEvent(ctx, ev)
	var stamp types.PolicyStamp // the chain's rule: a run whose policy cannot be read is recorded unstamped
	if gs, ok := s.cfg.Store.(runPolicyStateReader); ok {
		if st, _, err := gs.RunPolicyState(ctx, x.run.ID); err == nil {
			stamp = audit.PolicyStampFor(ctx, x.run.ID, st)
		}
	}
	stamped.Data = audit.StampPolicy(stamped.Data, stamp)
	out, err := s.cfg.RunnerAuditPrepare(ctx, stamped)
	if err != nil {
		return types.AuditEvent{}, false, errors.Join(errMoveAuditUnprepared, err)
	}
	return out, true, nil
}

// errMoveAuditUnprepared marks a success row the audit chain's preparation refused.
var errMoveAuditUnprepared = errors.New("the move's audit row could not be prepared")
