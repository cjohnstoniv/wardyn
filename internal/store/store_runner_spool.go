// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	macosguest "github.com/cjohnstoniv/wardyn/deploy/macos-guest"
	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/runnerspool"
	"github.com/cjohnstoniv/wardyn/internal/tracectx"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// ErrRunnerSpoolRefused does not distinguish an unknown run from a foreign or
// revoked runner. A failed checked stream event must not receive an ACK.
var ErrRunnerSpoolRefused = errors.New("runner audit replay refused")

// IngestRunnerDecision atomically appends audit history and advances its replay
// receipt. Terminal-run acceptance is audit only: this transaction never touches
// lifecycle, idle clocks, credentials, grants, approvals or token renewal.
func (s PG) IngestRunnerDecision(ctx context.Context, runnerID uuid.UUID, row runnerspool.Record, prepare func(context.Context, types.AuditEvent) (types.AuditEvent, error)) (bool, error) {
	first, _, err := s.IngestRunnerDecisionUsage(ctx, runnerID, row, prepare)
	return first, err
}

// IngestRunnerDecisionUsage is IngestRunnerDecision that also reports whether the committed replay stored a
// new model usage row: false for a row of another kind, a call id already stored, a store with the opt-out
// on, and every failed or rolled-back replay.
func (s PG) IngestRunnerDecisionUsage(ctx context.Context, runnerID uuid.UUID, row runnerspool.Record, prepare func(context.Context, types.AuditEvent) (types.AuditEvent, error)) (first, usageStored bool, err error) {
	if runnerID == uuid.Nil || prepare == nil || !validRunnerDecision(row) {
		return false, false, ErrRunnerSpoolRefused
	}
	// The replay waits for an append slot before it takes a connection, as InsertAuditEvent does, so runners
	// replaying at once cannot hold every connection waiting on the chain lock. A busy slot is a transient
	// error: no receipt moves and the runner replays the record. The wait for the slot and the chain lock wait
	// share one bound: the insert below is given what the slot left, not a fresh bound. The slot is let go as
	// soon as the commit lands, so the sinks' emit does not hold it.
	release, left, err := takeAuditAppendSlot(ctx, s.Pool, db.AuditChainLockTimeout)
	if err != nil {
		return false, false, err
	}
	var releaseOnce sync.Once
	releaseSlot := func() { releaseOnce.Do(release) }
	defer releaseSlot()
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return false, false, err
	}
	defer tx.Rollback(ctx) //nolint:errcheck // rollback after a successful commit is harmless
	wait, waitArg := db.AuditChainLockWaitSQL(left)
	if _, err := tx.Exec(ctx, wait, waitArg); err != nil {
		return false, false, err
	}
	run, err := runnerSpoolRun(ctx, tx, runnerID, row.Decision.Request.RunID)
	if err != nil {
		return false, false, err
	}
	cursor, err := lockRunnerSpool(ctx, tx, runnerID, row)
	if err != nil {
		return false, false, err
	}
	duplicate, err := cursor.accept(row)
	if err != nil {
		return false, false, err
	}
	if duplicate {
		return false, false, tx.Commit(ctx)
	}
	events, usageStored, err := runnerRowEvents(ctx, tx, runnerID, run.ID, tracectx.RunSpanID(run.TraceID, run.ID), runnerSystemHosts(run.MachineKind), row, s.ModelUsageOff)
	if err != nil {
		return false, false, err
	}
	// The run's identity comes from the stored run, never from the runner: a spooled row carries the same
	// run_owner, run_workload and sponsor a row written under the run's own token does.
	identity, err := runnerRunIdentity(ctx, tx, run)
	if err != nil {
		return false, false, err
	}
	for i := range events {
		events[i].Data = audit.StampRunIdentity(events[i].Data, identity)
	}
	// Every event is prepared (sealed, masked) before the chain lock is asked for, so the lock is held only across
	// the inserts and the commit. A failed prepare fails before any write.
	for i := range events {
		events[i], err = prepare(ctx, events[i])
		if err != nil {
			return false, false, err
		}
	}
	hashes, err := json.Marshal(cursor.hashes)
	if err != nil {
		return false, false, err
	}
	if _, err := tx.Exec(ctx, `UPDATE runner_spool_cursors SET last_seq=$2,recent_hashes=$3,overflow_end=$4::text::numeric,overflow_hash=$5 WHERE run_id=$1`, run.ID, cursor.last, hashes, strconv.FormatUint(cursor.overflow, 10), cursor.overflowHash); err != nil {
		return false, false, err
	}
	for i := range events {
		if err := insertAuditEventTxBound(ctx, tx, &events[i], wait, waitArg); err != nil {
			return false, false, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, false, err
	}
	releaseSlot()
	if s.SIEM != nil {
		for _, ev := range events {
			_ = s.SIEM.Emit(context.WithoutCancel(ctx), ev)
		}
	}
	return true, usageStored, nil
}

// runnerRunIdentity is the identity of run as its rows name it: its owner, its workload id, and for a run owned by a
// service identity the person it speaks for: the run's human author while they are a current co-sponsor, else the
// identity's sponsor, as the rows stand in this transaction.
func runnerRunIdentity(ctx context.Context, tx pgx.Tx, run types.AgentRun) (audit.RunIdentity, error) {
	id := audit.RunIdentity{Owner: run.CreatedBy, Workload: run.SPIFFEID}
	if !strings.HasPrefix(run.CreatedBy, types.ServicePrincipalPrefix) {
		return id, nil
	}
	// A run started by a person who is a current co-sponsor names that person; anyone else, including a co-sponsor
	// since removed, falls back to the sponsor.
	err := tx.QueryRow(ctx, `SELECT CASE WHEN $2::text <> '' AND `+db.ServiceCoSponsorSQL("$2::text")+` THEN $2::text ELSE si.sponsor END
		FROM service_identities si WHERE si.name = $1`, strings.TrimPrefix(run.CreatedBy, types.ServicePrincipalPrefix), run.HumanAuthor).Scan(&id.Sponsor)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return audit.RunIdentity{}, err
	}
	return id, nil
}

func validRunnerDecision(r runnerspool.Record) bool {
	if !r.ValidHash() || r.Decision.Request.RunID == uuid.Nil || r.Seq < 0 {
		return false
	}
	// A call record is its own row (runnerDecisionEvents). A call on any other record, or a call record that also
	// carries usage or a DNS query, would be routed as something else, so it is refused for good. This runs before
	// the usage and decision split, so such a record is refused under either WARDYN_MODEL_USAGE setting.
	if (r.Decision.Call != nil && r.Decision.Decision != egress.CallEnded) ||
		(r.Decision.Decision == egress.CallEnded && (r.Decision.Usage != nil || r.Decision.DNS != nil)) {
		return false
	}
	// A git transfer's counts are their own row (runnerDecisionEvents): an allow with nothing a call, usage or DNS
	// record carries, or it would be routed as one of those.
	if t := r.Decision; t.GitTransfer != nil && (t.Call != nil || t.Usage != nil || t.DNS != nil || t.Decision != egress.Allow) {
		return false
	}
	if _, err := r.Marshal(); err != nil {
		return false
	}
	switch r.Decision.Decision {
	case egress.Allow, egress.Deny, egress.Pending, egress.CallEnded:
	default:
		return false
	}
	if r.Seq == 0 {
		return r.Count > 0 && r.DropEnd >= r.Count && r.Decision.Decision == egress.Deny && r.Decision.RuleSource == "builtin:spool-full"
	}
	return r.Count == 0 && r.DropEnd == 0
}

// runnerSpoolRun's FOR SHARE on the runner row can starve RevokeRunner only if ingest for one runner ever
// runs concurrently: its 5 s revoke bound rests on one session's events being ingested in order on its read loop.
func runnerSpoolRun(ctx context.Context, tx pgx.Tx, runnerID, runID uuid.UUID) (types.AgentRun, error) {
	var kind, owner, state string
	var revoked *time.Time
	err := tx.QueryRow(ctx, `SELECT owner_kind,owner,state,revoked_at FROM runners WHERE id=$1 FOR SHARE`, runnerID).Scan(&kind, &owner, &state, &revoked)
	if errors.Is(err, pgx.ErrNoRows) {
		return types.AgentRun{}, ErrRunnerSpoolRefused
	}
	// Any other Scan error leaves state empty: it must reach the caller as the error it is, never as the
	// permanent refusal the empty state would read as (a refusal is acknowledged, so the decision would be lost).
	if err != nil {
		return types.AgentRun{}, err
	}
	if state != string(types.RunnerClaimed) || revoked != nil {
		return types.AgentRun{}, ErrRunnerSpoolRefused
	}
	run, err := scanRun(tx.QueryRow(ctx, `SELECT `+runCols+` FROM agent_runs WHERE id=$1 FOR SHARE`, runID))
	if errors.Is(err, ErrNotFound) {
		return run, ErrRunnerSpoolRefused
	}
	if err != nil {
		return run, err
	}
	if run.RunnerID == nil || *run.RunnerID != runnerID || run.Placement != types.PlacementLocal || !runnerReportsOn(kind, owner, run.CreatedBy) {
		return run, ErrRunnerSpoolRefused
	}
	// STARTING too: the run's proxy, and so its spool, exists from the sandbox create, before the
	// STARTING→RUNNING CAS (DR-0436). Ingest is audit only, so no lifecycle state is touched.
	if run.State != types.RunStarting && run.State != types.RunRunning && !run.State.IsTerminal() {
		return run, ErrRunnerSpoolRefused
	}
	return run, nil
}

type spoolReceipt struct {
	last         int64
	hashes       map[string]string
	overflow     uint64
	overflowHash string
}

func lockRunnerSpool(ctx context.Context, tx pgx.Tx, runnerID uuid.UUID, row runnerspool.Record) (spoolReceipt, error) {
	var c spoolReceipt
	if _, err := tx.Exec(ctx, `INSERT INTO runner_spool_cursors(run_id,runner_id,spool_id) VALUES($1,$2,$3) ON CONFLICT(run_id) DO NOTHING`, row.Decision.Request.RunID, runnerID, row.SpoolID); err != nil {
		return c, err
	}
	var storedRunner, spool uuid.UUID
	var b []byte
	var overflow string
	err := tx.QueryRow(ctx, `SELECT runner_id,spool_id,last_seq,recent_hashes,overflow_end::text,overflow_hash FROM runner_spool_cursors WHERE run_id=$1 FOR UPDATE`, row.Decision.Request.RunID).Scan(&storedRunner, &spool, &c.last, &b, &overflow, &c.overflowHash)
	if err != nil {
		return c, err
	}
	if storedRunner != runnerID || spool != row.SpoolID {
		return c, ErrRunnerSpoolRefused
	}
	if err := json.Unmarshal(b, &c.hashes); err != nil {
		return c, err
	}
	c.overflow, err = strconv.ParseUint(overflow, 10, 64)
	if err != nil {
		return c, err
	}
	if c.hashes == nil {
		return c, ErrRunnerSpoolRefused
	}
	return c, nil
}
func (c *spoolReceipt) accept(r runnerspool.Record) (bool, error) {
	if r.Seq == 0 {
		if r.DropEnd == c.overflow && r.Hash == c.overflowHash {
			return true, nil
		}
		if r.DropEnd <= c.overflow || r.Count != r.DropEnd-c.overflow {
			return false, ErrRunnerSpoolRefused
		}
		c.overflow, c.overflowHash = r.DropEnd, r.Hash
		return false, nil
	}
	key := strconv.FormatInt(r.Seq, 10)
	if r.Seq <= c.last {
		if c.hashes[key] == r.Hash {
			return true, nil
		}
		return false, ErrRunnerSpoolRefused
	}
	if r.Seq != c.last+1 {
		return false, ErrRunnerSpoolRefused
	}
	c.last = r.Seq
	c.hashes[key] = r.Hash
	// A sender commits its local cursor after each shared batch. Retain exactly
	// the largest uncommitted batch even after the corresponding audit is erased.
	for k := range c.hashes {
		seq, err := strconv.ParseInt(k, 10, 64)
		if err != nil {
			return false, err
		}
		if seq <= c.last-runnerspool.ReplayBatch {
			delete(c.hashes, k)
		}
	}
	return false, nil
}

// runnerSystemHosts is the hosts a runner-hosted run's refused egress rows name as Apple's own services
// (egress.DecisionLog.DestCategoryFields), as the live decision door names them: a macOS VM run's boot and tag-only
// hosts (deploy/macos-guest/boot-hosts.json and system-service-hosts.json), and none for any other kind or while the list cannot be read.
func runnerSystemHosts(kind types.MachineKind) []string {
	if !kind.IsMacOSVM() {
		return nil
	}
	hosts, _ := macosguest.SystemServiceHosts()
	return hosts
}

// runnerDecisionEvents is the audit events a replayed record that is not a usage row becomes. drop is the server's
// model-usage opt-out (WARDYN_MODEL_USAGE=off): a call record then keeps no usage and no request model. runSpan is
// the run span's own id, "" for an untraced run: a call span is never the run span, so a row naming it gets no
// span_id, and a call record naming it is call_invalid, as the sandbox's own spans are refused for it.
// systemHosts is runnerSystemHosts of the run's kind.
func runnerDecisionEvents(ctx context.Context, tx pgx.Tx, runnerID, runID uuid.UUID, runSpan string, systemHosts []string, r runnerspool.Record, drop bool) ([]types.AuditEvent, error) {
	var at time.Time
	if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&at); err != nil {
		return nil, err
	}
	d := r.Decision
	if d.DNS != nil {
		data := map[string]any{"observed_at": d.Request.Time, "spooled": true, "evidence_source": types.RunEvidenceRunnerAsserted, "spool_id": r.SpoolID, "spool_seq": r.Seq, "spool_hash": r.Hash}
		if r.Count > 0 {
			data["count"] = r.Count
		}
		d.DNS.AuditFields(data)
		b, err := json.Marshal(data)
		if err != nil {
			return nil, err
		}
		return []types.AuditEvent{{ID: uuid.New(), Time: at, RunID: &runID, ActorType: types.ActorAgent, Actor: "runner:" + runnerID.String(),
			Target: d.DNS.Name, Action: egress.DNSQueryAction, Outcome: d.DNS.AuditOutcome(), Data: b}}, nil
	}
	if d.Decision == egress.CallEnded {
		return runnerCallEndEvents(runnerID, runID, runSpan, r, at, drop)
	}
	if d.GitTransfer != nil {
		return runnerGitTransferEvents(runnerID, runID, runSpan, r, at)
	}
	data := map[string]any{"host": d.Request.Host, "port": d.Request.Port, "method": d.Request.Method, "path": d.Request.Path, "rule_source": d.RuleSource, "approval_id": d.ApprovalID, "observed_at": d.Request.Time, "spooled": true, "evidence_source": types.RunEvidenceRunnerAsserted, "spool_id": r.SpoolID, "spool_seq": r.Seq, "spool_hash": r.Hash}
	if r.Count > 0 {
		data["count"] = r.Count
	}
	if d.Repeat > 0 {
		data["repeat"] = d.Repeat
	}
	if d.Cause != "" {
		data["cause"] = d.Cause
	}
	if d.Via != "" {
		data["via"] = d.Via
	}
	if d.UpstreamFault != "" {
		data["upstream_fault"] = d.UpstreamFault
	}
	if d.Candidate != nil {
		data["candidate_rev"], data["candidate_verdict"] = d.Candidate.Rev, d.Candidate.Verdict
	}
	if d.ModelTunnel {
		data["model_tunnel"] = true
	}
	if d.GatewayCallID != "" {
		data["gateway_call_id"] = d.GatewayCallID
	}
	if d.PolicyVersion != "" {
		data["policy_version"] = d.PolicyVersion
	}
	d.TLSAuditFields(data)
	if tracectx.ValidSpanID(d.SpanID) && d.SpanID != runSpan {
		data["span_id"], data["evidence_source"] = d.SpanID, types.RunEvidenceRunnerAsserted
	}
	if d.GatewayRequestID != "" {
		data["gateway_request_id"] = d.GatewayRequestID
	}
	d.Refusal.AuditFields(data)
	d.DestCategoryFields(data, systemHosts)
	b, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}
	outcome := "success"
	if d.Decision == egress.Deny {
		outcome = "denied"
	}

	base := types.AuditEvent{Time: at, RunID: &runID, ActorType: types.ActorAgent, Actor: "runner:" + runnerID.String(), Target: d.Request.Host}
	var events []types.AuditEvent
	if d.Scan == nil || d.Scan.Action != "bypass" {
		ev := base
		ev.ID = uuid.New()
		ev.Action = "egress." + string(d.Decision)
		ev.Outcome = outcome
		ev.Data = b
		events = append(events, ev)
	}
	if d.Scan != nil {
		action, result, fields := egress.ScanAudit(d.Scan, d.Request.Host)
		var scan map[string]any
		if err := json.Unmarshal(fields, &scan); err != nil {
			return nil, err
		}
		for _, key := range []string{"observed_at", "spooled", "evidence_source", "spool_id", "spool_seq", "spool_hash"} {
			scan[key] = data[key]
		}
		fields, err := json.Marshal(scan)
		if err != nil {
			return nil, err
		}
		ev := base
		ev.ID = uuid.New()
		ev.Action = action
		ev.Outcome = result
		ev.Data = fields
		events = append(events, ev)
	}
	return events, nil
}

// runnerCallEndEvents is the one egress.call.end row a replayed call record becomes: how a call the run's proxy sent
// went, as the runner reported it (evidence runner_asserted, actor runner:<id>), never a decision. Its fields are
// the ones the direct path writes, with the spool's own. A call record whose span id is the run span's (runSpan) is
// call_invalid: the export would carry two spans with the run span's id.
func runnerCallEndEvents(runnerID, runID uuid.UUID, runSpan string, r runnerspool.Record, at time.Time, drop bool) ([]types.AuditEvent, error) {
	d := r.Decision
	data := map[string]any{"observed_at": d.Request.Time, "spooled": true, "evidence_source": types.RunEvidenceRunnerAsserted,
		"spool_id": r.SpoolID, "spool_seq": r.Seq, "spool_hash": r.Hash}
	if d.Request.Host != "" {
		data["host"] = d.Request.Host
	}
	if d.Request.Port != 0 {
		data["port"] = d.Request.Port
	}
	if d.Request.Method != "" {
		data["method"] = d.Request.Method
	}
	if d.RuleSource != "" {
		data["rule_source"] = d.RuleSource
	}
	call := d.Call
	if call != nil && runSpan != "" && call.SpanID == runSpan {
		call = nil
	}
	if drop && call != nil {
		c := *call
		c.Usage, c.RequestModel = nil, ""
		call = &c
	}
	call.AuditFields(data, at) // a nil or invalid record writes call_invalid: true
	b, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}
	return []types.AuditEvent{{ID: uuid.New(), Time: at, RunID: &runID, ActorType: types.ActorAgent, Actor: "runner:" + runnerID.String(),
		Target: d.Request.Host, Action: egress.CallEndAction, Outcome: call.AuditOutcome(at), Data: b}}, nil
}

// runnerGitTransferEvents is the one egress.git.transfer row a replayed git transfer record becomes: the byte counts of
// a brokered git request, as the runner reported them (evidence runner_asserted, actor runner:<id>), never a decision.
// Its fields are the ones the direct path writes, with the spool's own. A span id that is the run span's (runSpan) is
// left off, as on a decision row.
func runnerGitTransferEvents(runnerID, runID uuid.UUID, runSpan string, r runnerspool.Record, at time.Time) ([]types.AuditEvent, error) {
	d := r.Decision
	data := map[string]any{"host": d.Request.Host, "port": d.Request.Port, "method": d.Request.Method, "path": d.Request.Path, "rule_source": d.RuleSource,
		"observed_at": d.Request.Time, "spooled": true, "evidence_source": types.RunEvidenceRunnerAsserted, "spool_id": r.SpoolID, "spool_seq": r.Seq, "spool_hash": r.Hash}
	d.GitTransfer.AuditFields(data)
	if tracectx.ValidSpanID(d.SpanID) && d.SpanID != runSpan {
		data["span_id"] = d.SpanID
	}
	b, err := json.Marshal(data)
	if err != nil {
		return nil, err
	}
	return []types.AuditEvent{{ID: uuid.New(), Time: at, RunID: &runID, ActorType: types.ActorAgent, Actor: "runner:" + runnerID.String(),
		Target: d.Request.Host, Action: egress.GitTransferAction, Outcome: d.GitTransfer.AuditOutcome(), Data: b}}, nil
}
