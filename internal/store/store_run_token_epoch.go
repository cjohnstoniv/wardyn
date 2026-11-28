// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// CutLineage is what CutRunTokenLineage found for a generation: the token ids its cut replaced ("" for none or for
// an earlier cut's sentinel), whether this call made the cut, and how the provider revoked those ids ("" while that
// is still owed).
type CutLineage struct {
	JTI, Prev string
	Cut       bool
	Revoked   string
}

// OwedPauseEvent is an approval.expire audit event a stopped pause owes: the approval it ended, the generation, and
// the event's fixed id and time, so every attempt writes the same event.
type OwedPauseEvent struct {
	ApprovalID, EventID uuid.UUID
	Gen                 int64
	EventTime           time.Time
}

// PauseRevoke is a stopped pause's revoke receipt as run_pause_revokes keeps it: whether the generation's lineage
// was cut, and the counts and Azure DevOps outcome its completed steps recorded.
type PauseRevoke struct {
	Cut                                    bool
	Credentials, GitHubQueued, LeasesEnded int
	JTIRevoke, ADO                         string
}

// RunTokenEpoch is the store half of a stopped pause's credential boundary: the run token lineage cut once per
// pause generation, the door gate's lineage read, the run-scoped approvals it ends, and its receipt. Optional like
// RunStopPauser; production is always PG.
type RunTokenEpoch interface {
	// CutRunTokenLineage cuts run id's lineage for pause generation gen, once: token_jti becomes TokenCutPrefix
	// plus gen, token_prev_jti is cleared, and the generation's run_pause_revokes row is written with the ids it
	// replaced. A generation already cut changes no row and returns its stored ids with Cut false, so a revoke of
	// them that failed is retried. The caller holds the run's lock, which serializes every cut.
	CutRunTokenLineage(ctx context.Context, id uuid.UUID, gen int64) (CutLineage, error)
	// RecordLineageRevoked records how the provider revoked generation gen's cut ids (revoked, none or unsupported).
	RecordLineageRevoked(ctx context.Context, id uuid.UUID, gen int64, revoked string) error
	// RunTokenLineage is run id's lineage as the internal doors check it: bound once any stopped pause cut it.
	RunTokenLineage(ctx context.Context, id uuid.UUID) (bound bool, jti, prev string, err error)
	// PauseGenCut reports whether run id's pause generation gen was cut.
	PauseGenCut(ctx context.Context, id uuid.UUID, gen int64) (bool, error)
	// EndRunCredentialLeases ends run id's run-scoped credential approvals (APPROVED to EXPIRED) for the stopped
	// pause of generation gen, returning their ids; the same statement adds their count to the generation's row and
	// owes one approval.expire event per approval (OwedPauseEvents). The decision, its time and its reason are kept.
	EndRunCredentialLeases(ctx context.Context, id uuid.UUID, gen int64) ([]uuid.UUID, error)
	// OwedPauseEvents lists run id's approval.expire events not yet accepted by the audit store.
	OwedPauseEvents(ctx context.Context, id uuid.UUID) ([]OwedPauseEvent, error)
	// MarkPauseEventWritten records that the owed event for approvalID was accepted or spooled.
	MarkPauseEventWritten(ctx context.Context, id, approvalID uuid.UUID) error
	// RecordPauseRevoke completes generation gen's receipt: revoked_at and the ADO outcome.
	RecordPauseRevoke(ctx context.Context, id uuid.UUID, gen int64, ado string) error
	// PauseRevokeFor is generation gen's receipt, its counts read from the durable rows; complete is true only once
	// revoked_at is set.
	PauseRevokeFor(ctx context.Context, id uuid.UUID, gen int64) (r PauseRevoke, complete bool, err error)
}

var _ RunTokenEpoch = PG{}

// cutRunTokenLineageSQL is CutRunTokenLineage's one statement. Its three parts see one snapshot, so the NOT EXISTS
// reads run_pause_revokes as it was before the statement's own insert: the term makes the cut once per generation,
// and the run's lock, not the term, serializes the callers. The cut leaves the old generation's late proxy rows
// stamped policy unknown: the retired ids the revive keeps are this sentinel, which matches no presenter.
const cutRunTokenLineageSQL = `
WITH old AS (SELECT id, token_jti, token_prev_jti FROM agent_runs WHERE id = $1 FOR UPDATE),
     cut AS (UPDATE agent_runs r SET token_jti = $2::text, token_prev_jti = NULL FROM old WHERE r.id = old.id
             AND NOT EXISTS (SELECT 1 FROM run_pause_revokes WHERE run_id = $1 AND pause_gen = $3::bigint)
             RETURNING COALESCE(old.token_jti, '') AS jti, COALESCE(old.token_prev_jti, '') AS prev),
     mark AS (INSERT INTO run_pause_revokes (run_id, pause_gen, lineage_jti, lineage_prev)
             SELECT id, $3::bigint, COALESCE(token_jti, ''), COALESCE(token_prev_jti, '') FROM old
             ON CONFLICT (run_id, pause_gen) DO NOTHING)
SELECT jti, prev, true, '' FROM cut
UNION ALL
SELECT lineage_jti, lineage_prev, false, lineage_revoke FROM run_pause_revokes
 WHERE run_id = $1 AND pause_gen = $3::bigint AND NOT EXISTS (SELECT 1 FROM cut)`

func (s PG) CutRunTokenLineage(ctx context.Context, id uuid.UUID, gen int64) (CutLineage, error) {
	var c CutLineage
	// Every caller holds the run's lock (the api's lockRunOp), so no two passes for one run interleave here.
	err := s.Pool.QueryRow(ctx, cutRunTokenLineageSQL, id, TokenCutPrefix+strconv.FormatInt(gen, 10), gen).Scan(&c.JTI, &c.Prev, &c.Cut, &c.Revoked)
	if errors.Is(err, pgx.ErrNoRows) {
		return CutLineage{}, fmt.Errorf("store: cut run token lineage: run %s not found", id)
	}
	if err != nil {
		return CutLineage{}, fmt.Errorf("store: cut run token lineage: %w", err)
	}
	c.JTI, c.Prev = uncut(c.JTI), uncut(c.Prev)
	return c, nil
}

func (s PG) RecordLineageRevoked(ctx context.Context, id uuid.UUID, gen int64, revoked string) error {
	// Every caller holds the run's lock (the api's lockRunOp), so no two passes for one run interleave here.
	tag, err := s.Pool.Exec(ctx, `UPDATE run_pause_revokes SET lineage_revoke = $3 WHERE run_id = $1 AND pause_gen = $2`, id, gen, revoked)
	if err != nil {
		return fmt.Errorf("store: record lineage revoke: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("store: record lineage revoke: generation %d of run %s was never cut", gen, id)
	}
	return nil
}

// uncut is jti, or "" for a cut sentinel: an earlier generation's cut left nothing to revoke.
func uncut(jti string) string {
	if strings.HasPrefix(jti, TokenCutPrefix) {
		return ""
	}
	return jti
}

func (s PG) RunTokenLineage(ctx context.Context, id uuid.UUID) (bound bool, jti, prev string, err error) {
	err = s.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM run_pause_revokes WHERE run_id = $1),
		COALESCE(token_jti, ''), COALESCE(token_prev_jti, '') FROM agent_runs WHERE id = $1`, id).Scan(&bound, &jti, &prev)
	if err != nil {
		return false, "", "", fmt.Errorf("store: read run token lineage: %w", err)
	}
	return bound, jti, prev, nil
}

func (s PG) PauseGenCut(ctx context.Context, id uuid.UUID, gen int64) (bool, error) {
	var cut bool
	if err := s.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM run_pause_revokes WHERE run_id = $1 AND pause_gen = $2)`,
		id, gen).Scan(&cut); err != nil {
		return false, fmt.Errorf("store: read pause generation cut: %w", err)
	}
	return cut, nil
}

// endRunCredentialLeasesSQL ends the run-scoped leases only: the scope is compared raw, as the broker's lease check
// does, and a single-use approval is left as it is. The count lands on the generation's row in the same statement,
// so a retry that finds nothing left to end keeps the first pass's count.
const endRunCredentialLeasesSQL = `
WITH ended AS (UPDATE approvals SET state = 'EXPIRED'
                WHERE run_id = $1 AND kind = 'credential' AND state = 'APPROVED' AND decision_scope = $2
                RETURNING id),
     n AS (UPDATE run_pause_revokes SET leases_ended = leases_ended + (SELECT count(*) FROM ended)
            WHERE run_id = $1 AND pause_gen = $3),
     owe AS (INSERT INTO run_pause_owed_events (run_id, approval_id, pause_gen, event_id, event_time)
             SELECT $1, id, $3, gen_random_uuid(), now() FROM ended ON CONFLICT (run_id, approval_id) DO NOTHING)
SELECT id FROM ended`

func (s PG) EndRunCredentialLeases(ctx context.Context, id uuid.UUID, gen int64) ([]uuid.UUID, error) {
	// Every caller holds the run's lock (the api's lockRunOp), so no two passes for one run interleave here.
	rows, err := s.Pool.Query(ctx, endRunCredentialLeasesSQL, id, string(types.ScopeRun), gen)
	if err != nil {
		return nil, fmt.Errorf("store: end run credential leases: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return nil, fmt.Errorf("store: end run credential leases: %w", err)
	}
	return ids, nil
}

func (s PG) RecordPauseRevoke(ctx context.Context, id uuid.UUID, gen int64, ado string) error {
	// Every caller holds the run's lock (the api's lockRunOp), so no two passes for one run interleave here.
	tag, err := s.Pool.Exec(ctx, `UPDATE run_pause_revokes SET revoked_at = now(), ado = $3
		WHERE run_id = $1 AND pause_gen = $2`, id, gen, ado)
	if err != nil {
		return fmt.Errorf("store: record pause revoke: %w", err)
	}
	if tag.RowsAffected() != 1 {
		return fmt.Errorf("store: record pause revoke: generation %d of run %s was never cut", gen, id)
	}
	return nil
}

func (s PG) PauseRevokeFor(ctx context.Context, id uuid.UUID, gen int64) (PauseRevoke, bool, error) {
	r := PauseRevoke{Cut: true}
	var complete bool
	err := s.Pool.QueryRow(ctx, `SELECT r.revoked_at IS NOT NULL,
		(SELECT count(*) FROM run_pause_revoked_jtis v WHERE v.run_id = r.run_id AND v.pause_gen = r.pause_gen AND v.audited),
		(SELECT count(*) FROM run_pause_revoked_jtis v WHERE v.run_id = r.run_id AND v.pause_gen = r.pause_gen AND v.audited
		    AND v.target_revoke = 'queued'),
		r.leases_ended, r.lineage_revoke, r.ado
		FROM run_pause_revokes r WHERE r.run_id = $1 AND r.pause_gen = $2`, id, gen).
		Scan(&complete, &r.Credentials, &r.GitHubQueued, &r.LeasesEnded, &r.JTIRevoke, &r.ADO)
	if errors.Is(err, pgx.ErrNoRows) {
		return PauseRevoke{}, false, nil
	}
	if err != nil {
		return PauseRevoke{}, false, fmt.Errorf("store: read pause revoke: %w", err)
	}
	return r, complete, nil
}

func (s PG) OwedPauseEvents(ctx context.Context, id uuid.UUID) ([]OwedPauseEvent, error) {
	rows, err := s.Pool.Query(ctx, `SELECT approval_id, event_id, pause_gen, event_time FROM run_pause_owed_events
		WHERE run_id = $1 AND NOT written ORDER BY event_time, approval_id`, id)
	if err != nil {
		return nil, fmt.Errorf("store: list owed pause events: %w", err)
	}
	defer rows.Close()
	var out []OwedPauseEvent
	for rows.Next() {
		var o OwedPauseEvent
		if err := rows.Scan(&o.ApprovalID, &o.EventID, &o.Gen, &o.EventTime); err != nil {
			return nil, fmt.Errorf("store: list owed pause events: %w", err)
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

func (s PG) MarkPauseEventWritten(ctx context.Context, id, approvalID uuid.UUID) error {
	// Every caller holds the run's lock (the api's lockRunOp), so no two passes for one run interleave here.
	if _, err := s.Pool.Exec(ctx, `UPDATE run_pause_owed_events SET written = true WHERE run_id = $1 AND approval_id = $2`,
		id, approvalID); err != nil {
		return fmt.Errorf("store: mark pause event written: %w", err)
	}
	return nil
}

// RunMintedGrantIDs lists the grants run id minted a credential for in any epoch: each grant a successful
// credential.mint row of the run names.
func (s PG) RunMintedGrantIDs(ctx context.Context, id uuid.UUID) ([]uuid.UUID, error) {
	rows, err := s.Pool.Query(ctx, `SELECT DISTINCT g.id FROM credential_grants g
		JOIN audit_events e ON e.run_id = g.run_id AND e.data->>'grant_id' = g.id::text
		WHERE g.run_id = $1 AND e.action = 'credential.mint' AND e.outcome = 'success'`, id)
	if err != nil {
		return nil, fmt.Errorf("store: read a run's minted grants: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return nil, fmt.Errorf("store: read a run's minted grants: %w", err)
	}
	return ids, nil
}
