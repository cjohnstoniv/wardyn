// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// moveSuccessEvent is the move's run.move success row, built before the commit so it can commit with the move. The
// commit's insert skips the recorder chain, so the row takes the chain's steps by hand, as a policy-stale escalation's
// cancel does: the request stamps, the run's policy stamp, then cfg.RunnerAuditPrepare (masking and the seal policy).
// All run before the transaction, since the seal reads through the pool. prepared is false when the server has no
// preparation or it fails; the row is then recorded through the chain first thing after the commit. Its deliveries
// are the run's before the commit rewrites them for the destination.
func (x *moveExec) moveSuccessEvent(ctx context.Context) (ev types.AuditEvent, prepared bool) {
	s := x.s
	ev = s.auditEvent(&x.run.ID, x.actorType, x.principal, "run.move", x.run.ID.String(), "success", mustJSON(map[string]any{
		"move_id": x.mv.ID.String(), "from": string(x.mv.FromPlacement), "to": string(x.mv.ToPlacement),
		"evidence_source": string(x.mv.ToEvidenceSource), "prior_evidence_source": string(x.mv.FromEvidenceSource),
		"runner_trust_class": string(x.plan.Trust), "prior_runner_trust_class": string(x.mv.FromTrustClass),
		"prior_deliveries": x.priorDeliveries(ctx), "manifest_sha256": x.manifest.Digest, "skipped": x.manifest.Skipped,
	}))
	if s.cfg.RunnerAuditPrepare == nil {
		return ev, false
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
		return ev, false
	}
	return out, true
}
