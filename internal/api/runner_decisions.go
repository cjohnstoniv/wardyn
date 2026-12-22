// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/runnerspool"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/google/uuid"
)

// errSpoolRecordAhead is a spool record of a version newer than this build stores. It is transient, never a refusal
// (runnerEventRefusalCodes does not list it): the runner keeps the record and, once it has read this organisation's
// AUTH_OK spool version, holds it until the organisation is upgraded.
var errSpoolRecordAhead = errors.New("runner spool record is newer than this organisation stores")

// DecisionIngestFromRunner is the checked Hub.Event spool adapter. runnerID
// comes exclusively from H2's authenticated stored identity, never event data.
// The store rechecks claimed ownership and revocation in the committing tx.
func (s *Server) DecisionIngestFromRunner(ctx context.Context, runnerID uuid.UUID, event runnerwire.Event) error {
	target, ok := s.cfg.Store.(interface {
		IngestRunnerDecision(context.Context, uuid.UUID, runnerspool.Record, func(context.Context, types.AuditEvent) (types.AuditEvent, error)) (bool, error)
	})
	if !ok || s.cfg.RunnerAuditPrepare == nil {
		return errRunnerIngestUnavailable
	}
	if event.Kind != runnerwire.EventSpool || event.RunID == nil || len(event.Data) > runnerspool.MaxRecordBytes {
		return errSpoolShape
	}
	// The version comes first, read from the bytes with every other field ignored: a record newer than this build
	// stores may hold fields the strict decode below would refuse for good. A version that cannot be read (not an
	// object, an explicit null, not a non-negative integer) is malformed, and refused for good. A valid newer version
	// is the runner's mistake, not the record's, so it is a transient error, and the link replays it after the runner
	// has read this AUTH_OK's spool version and holds it instead.
	v, err := runnerspool.RecordVersionOfBytes(event.Data)
	if err != nil {
		return errSpoolShape
	}
	if v > runnerspool.RecordVersion {
		return errSpoolRecordAhead
	}
	var row runnerspool.Record
	dec := json.NewDecoder(bytes.NewReader(event.Data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&row); err != nil {
		return errSpoolShape
	}
	if err := dec.Decode(new(any)); !errors.Is(err, io.EOF) {
		return errSpoolShape
	}
	// A declared version below what the record holds (a call or a span id under version 1) is malformed: an
	// organisation that stores only version 1 could have refused it for good.
	if row.Decision.Request.RunID != *event.RunID || v < runnerspool.RecordVersionOf(row.Decision) {
		return errSpoolShape
	}
	var first, usageStored bool
	if counted, ok := s.cfg.Store.(interface {
		IngestRunnerDecisionUsage(context.Context, uuid.UUID, runnerspool.Record, func(context.Context, types.AuditEvent) (types.AuditEvent, error)) (bool, bool, error)
	}); ok {
		first, usageStored, err = counted.IngestRunnerDecisionUsage(ctx, runnerID, row, s.cfg.RunnerAuditPrepare)
	} else {
		first, err = target.IngestRunnerDecision(ctx, runnerID, row, s.cfg.RunnerAuditPrepare)
	}
	if err != nil {
		return err
	}
	// A usage row is a count, not a decision: the token metric moves for a call stored by this commit, never for
	// a call id already stored (another spool row for it) or one dropped by the opt-out. The tree's hold is asked
	// for every usage row, a replayed one too: the commit that stored it may have ended before the hold was pushed.
	if row.Decision.Usage != nil {
		if first && usageStored {
			s.metrics.modelTokens(*row.Decision.Usage)
		}
		s.holdTreeIfSpent(*event.RunID)
		return nil
	}
	if !first {
		return nil
	}
	if row.Decision.Decision == egress.CallEnded || row.Decision.GitTransfer != nil { // a call record or a git transfer's counts are no decision: no metric, no deny count
		return nil
	}
	// The post-audit hooks handlePostDecision runs, once per first-time row, so a spooled
	// decision moves the same counters and run hint a direct one does. The idle clock is
	// not touched: the spool is audit only.
	d := row.Decision
	if d.DNS != nil || (d.Scan != nil && d.Scan.Action == "bypass") {
		return nil
	}
	if d.Decision == egress.Deny && row.Count == 0 && isPolicyDeny(d.RuleSource) {
		s.metrics.egressDenied()
	}
	s.countReauthTimeout(ctx, d)
	if d.UpstreamFault != "" {
		s.noteBedrockDataPlaneFault(context.WithoutCancel(ctx), *event.RunID, d.UpstreamFault)
	}
	return nil
}
