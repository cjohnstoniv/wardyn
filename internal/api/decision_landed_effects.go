// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A decision post whose rows the audit spool kept is answered 202 and moves only its run's clocks then
// (spooledClocks). Its other effects apply once, on the row's first append to the store: the door's own retry
// (recordDecisionRows), or the drain of one replica's spool, or the start-up retry of its quarantined line
// (landedDecisionEffects). The store's lookup of a decision row by its run and id
// tells the first append from every later delivery, across replicas, so no delivery has to know of another.

// landedRunClocks moves a run's clocks to a row's time rather than to now (store.PG.TouchRunAt, StampRunActiveAt).
type landedRunClocks interface {
	TouchRunAt(ctx context.Context, id uuid.UUID, at time.Time) error
	StampRunActiveAt(ctx context.Context, id uuid.UUID, at time.Time) error
}

var _ landedRunClocks = store.PG{}

// landedRow is a decision rebuilt from its stored row (decisionEvents writes what it needs): the fields of the
// decision its effects read, whether an MCP proxy posted it, and the row's time.
type landedRow struct {
	dl  egress.DecisionLog
	mcp bool
	at  time.Time
}

// landedDecision rebuilds the decision behind an egress.<decision> row of a run. Every other row a decision post
// writes (a DNS query, a git transfer, a call end, an llm.scan row) has no effect on its run to apply, and is
// not one.
func landedDecision(ev types.AuditEvent) (landedRow, bool) {
	suffix, ok := strings.CutPrefix(ev.Action, "egress.")
	d := egress.Decision(suffix)
	if !ok || ev.RunID == nil || (d != egress.Allow && d != egress.Deny && d != egress.Pending) {
		return landedRow{}, false
	}
	var f struct {
		Host          string `json:"host"`
		RuleSource    string `json:"rule_source"`
		UpstreamFault string `json:"upstream_fault"`
		Relayed       bool   `json:"relayed"`
		MCPSandbox    string `json:"mcp_sandbox"`
	}
	_ = json.Unmarshal(ev.Data, &f) // a row that does not parse carries none of them: counted by its decision alone
	// No request time: the proxy's stamp is not on the row, so the latency histogram does not time it.
	dl := egress.DecisionLog{
		Request:       egress.Request{Host: f.Host, Relayed: f.Relayed},
		Decision:      d,
		RuleSource:    f.RuleSource,
		UpstreamFault: f.UpstreamFault,
	}
	return landedRow{dl: dl, mcp: f.MCPSandbox != "", at: ev.Time}, true
}

// landedDecisionEffects applies what recordDecisionRows applies for a row it appends to each decision row the
// spool's drain appended first (AuditSpool.OnDecisionsLanded): the decision is counted, the fault hint follows it
// by row time, and the run's idle and presence clocks move to the time of its latest activity (landedClocks).
func (s *Server) landedDecisionEffects(ctx context.Context, evs []types.AuditEvent) {
	active := map[uuid.UUID][]landedRow{}
	for _, ev := range evs {
		row, ok := landedDecision(ev)
		if !ok {
			continue
		}
		s.decisionAfter(ctx, row.dl, true)
		s.decisionFault(ctx, *ev.RunID, row.dl, row.at)
		if !row.mcp && egress.CountsAsActivity(row.dl) {
			active[*ev.RunID] = append(active[*ev.RunID], row)
		}
	}
	for runID, rows := range active {
		s.landedClocks(ctx, runID, rows)
	}
}

// landedClocks moves a run's idle and presence clocks once for the drained rows that are its activity, to the
// latest of their times; never back, and not for a run that is over (decisionTouch's rules, with no debounce: one
// write per run per pass).
func (s *Server) landedClocks(ctx context.Context, runID uuid.UUID, rows []landedRow) {
	clocks, ok := s.cfg.Store.(landedRunClocks)
	if !ok {
		return
	}
	run, err := s.cfg.Store.GetRun(ctx, runID)
	if err != nil {
		return
	}
	var at time.Time
	for _, row := range rows {
		if decisionIsActivity(run.MachineKind, row.dl) && row.at.After(at) {
			at = row.at
		}
	}
	if at.IsZero() {
		return
	}
	if over, err := s.runIsOverNow(ctx, run); err != nil || over {
		return
	}
	_ = clocks.TouchRunAt(ctx, runID, at)
	_ = clocks.StampRunActiveAt(ctx, runID, at)
}
