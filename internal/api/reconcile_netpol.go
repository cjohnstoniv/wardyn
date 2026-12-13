// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"cmp"
	"context"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// auditK8sNetpolIfUnenforced writes one boot-time audit row, "k8s.netpol.fail",
// the moment k8sNetpolVerdict grades this runner "unenforced" or "acknowledged" —
// the two verdicts under which every sandbox runs without a proven default-deny
// NetworkPolicy. Silent on "enforced" and on every non-k8s driver (empty
// verdict). Best-effort like the rest of ReconcileOnBoot: a failed
// Capabilities() call already means no live k8s daemon to warn about, so it is
// treated the same as a non-k8s driver, not as a reason to fail boot. Nil run
// id, like apitokens.go's token.create/token.revoke rows — this is a
// deployment-wide posture fact, not tied to any one run. It returns the verdict
// it read ("" when it read none), the baseline the re-check watch compares with.
func (s *Server) auditK8sNetpolIfUnenforced(ctx context.Context) string {
	driver := s.cfg.Runner.Name()
	caps, err := s.cfg.Runner.Capabilities(ctx)
	if err != nil {
		return ""
	}
	verdict := k8sNetpolVerdict(driver, caps)
	s.auditK8sNetpolFailIfAdverse(ctx, driver, verdict)
	return verdict
}

// auditK8sNetpolFailIfAdverse writes the "k8s.netpol.fail" row when verdict is "unenforced" or "acknowledged"
// and nothing otherwise: the first observation of a posture that runs sandboxes without a proven NetworkPolicy.
func (s *Server) auditK8sNetpolFailIfAdverse(ctx context.Context, driver, verdict string) {
	if verdict != "unenforced" && verdict != "acknowledged" {
		return
	}
	s.recordAudit(ctx, s.auditEvent(nil, types.ActorSystem, "wardyn/reconcile",
		"k8s.netpol.fail", driver, "failure",
		mustJSON(map[string]any{"verdict": verdict, "driver": driver})))
}

// watchK8sNetpolVerdict reads the NetworkPolicy verdict every `every` until ctx
// ends, auditing each change the canary's re-checks make (auditK8sNetpolChange).
func (s *Server) watchK8sNetpolVerdict(ctx context.Context, every time.Duration, last string) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			last = s.auditK8sNetpolChange(ctx, last)
		}
	}
}

// auditK8sNetpolChange writes "k8s.netpol.update" when the verdict differs from
// last, in either direction: a failed re-check that refuses new sandboxes, and
// the check that proves enforcement again. The outcome is "success" only when the
// new verdict is "enforced". A verdict first read here (last == "", boot could
// not read one) is the baseline, and is audited as the boot read is: an
// "unenforced" or "acknowledged" one writes "k8s.netpol.fail". An unreadable
// verdict keeps last.
func (s *Server) auditK8sNetpolChange(ctx context.Context, last string) string {
	driver := s.cfg.Runner.Name()
	caps, err := s.cfg.Runner.Capabilities(ctx)
	if err != nil {
		return last
	}
	verdict := k8sNetpolVerdict(driver, caps)
	if verdict == "" || verdict == last {
		return cmp.Or(verdict, last)
	}
	if last == "" {
		s.auditK8sNetpolFailIfAdverse(ctx, driver, verdict)
		return verdict
	}
	s.auditNetpolUpdate(ctx, "wardyn/reconcile", driver, verdict, last, caps.NetworkPolicyCheck.At, map[string]any{"driver": driver})
	return verdict
}

// auditNetpolUpdate writes one "k8s.netpol.update" row: verdict replaced previous, from the check at at
// (zero when the substrate reports no time). The outcome is "success" only when the new verdict is
// "enforced". data holds the source's own fields (driver; runner_id for a runner's report).
func (s *Server) auditNetpolUpdate(ctx context.Context, actorID, target, verdict, previous string, at time.Time, data map[string]any) {
	outcome := "failure"
	if verdict == runner.NetPolEnforced {
		outcome = "success"
	}
	data["verdict"], data["previous"] = verdict, previous
	if !at.IsZero() {
		data["checked_at"] = at.UTC().Format(time.RFC3339)
	}
	s.recordAudit(ctx, s.auditEvent(nil, types.ActorSystem, actorID, "k8s.netpol.update", target, outcome, mustJSON(data)))
}
