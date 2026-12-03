// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// UnitEgressCandidate is a unit's candidate egress allowlist (migration 0445_governance_unit_egress_candidates):
// the sorted entries and the revision they are named by (egress.ListRevision). The runs of the unit check each
// allowed request against it and record how it fared; it never changes what a run may reach.
type UnitEgressCandidate struct {
	UnitID         uuid.UUID `json:"unit_id"`
	AllowedDomains []string  `json:"allowed_domains"`
	Revision       string    `json:"revision"`
	SetBy          string    `json:"set_by"`
	SetAt          time.Time `json:"set_at"`
}

// UnitEgressCandidateStore keeps each unit's candidate allowlist. A side interface, as UnitDeciderStore is: a
// store that does not implement it holds none, so no run carries a candidate.
type UnitEgressCandidateStore interface {
	// GetUnitEgressCandidate is one unit's candidate; ErrNotFound when it has none.
	GetUnitEgressCandidate(ctx context.Context, unit uuid.UUID) (UnitEgressCandidate, error)
	// ListUnitEgressCandidates is every unit's candidate, in unit order.
	ListUnitEgressCandidates(ctx context.Context) ([]UnitEgressCandidate, error)
	// PutUnitEgressCandidate replaces a unit's candidate and appends ev, prepared, on the same transaction.
	PutUnitEgressCandidate(ctx context.Context, c UnitEgressCandidate, ev *types.AuditEvent, prepare AuditPrepare) error
	// DeleteUnitEgressCandidate removes a unit's candidate and, only when one existed, appends ev, prepared.
	DeleteUnitEgressCandidate(ctx context.Context, unit uuid.UUID, ev *types.AuditEvent, prepare AuditPrepare) (bool, error)
	// EgressCandidateSIEM is the sink the prepared row goes to after its commit.
	EgressCandidateSIEM() audit.Sink
}

// AuditPrepare is the serving recorder chain's preparation of one audit row: the target cap, the masking and the
// seal policy. A row appended past the chain takes it first.
type AuditPrepare = func(context.Context, types.AuditEvent) (types.AuditEvent, error)

var _ UnitEgressCandidateStore = PG{}

const unitEgressCandidateCols = `unit_id, allowed_domains, revision, set_by, set_at`

func (s PG) GetUnitEgressCandidate(ctx context.Context, unit uuid.UUID) (UnitEgressCandidate, error) {
	return GetUnitEgressCandidateQ(ctx, s.Pool, unit, false)
}

func (s PG) ListUnitEgressCandidates(ctx context.Context) ([]UnitEgressCandidate, error) {
	return ListUnitEgressCandidatesQ(ctx, s.Pool)
}

func (s PG) PutUnitEgressCandidate(ctx context.Context, c UnitEgressCandidate, ev *types.AuditEvent, prepare AuditPrepare) error {
	return s.inTx(ctx, func(q Querier) error { return PutUnitEgressCandidateQ(ctx, q, c, ev, prepare) })
}

func (s PG) DeleteUnitEgressCandidate(ctx context.Context, unit uuid.UUID, ev *types.AuditEvent, prepare AuditPrepare) (existed bool, err error) {
	err = s.inTx(ctx, func(q Querier) (e error) {
		existed, e = DeleteUnitEgressCandidateQ(ctx, q, unit, ev, prepare)
		return e
	})
	return existed, err
}

// EgressCandidateSIEM is the sink a candidate's set and clear rows go to after their commit.
func (s PG) EgressCandidateSIEM() audit.Sink { return s.SIEM }

// ListUnitEgressCandidatesQ is ListUnitEgressCandidates on q.
func ListUnitEgressCandidatesQ(ctx context.Context, q Querier) ([]UnitEgressCandidate, error) {
	return collect(ctx, q, "list", "unit egress candidates", `SELECT `+unitEgressCandidateCols+`
		FROM governance_unit_egress_candidates ORDER BY unit_id`, nil, scanUnitEgressCandidate)
}

// GetUnitEgressCandidateQ is one unit's candidate, read for update when forUpdate. ErrNotFound when it has none.
func GetUnitEgressCandidateQ(ctx context.Context, q Querier, unit uuid.UUID, forUpdate bool) (UnitEgressCandidate, error) {
	c, err := scanUnitEgressCandidate(q.QueryRow(ctx, `SELECT `+unitEgressCandidateCols+`
		FROM governance_unit_egress_candidates WHERE unit_id = $1`+lockSuffix(forUpdate), unit))
	if errors.Is(err, pgx.ErrNoRows) {
		return UnitEgressCandidate{}, ErrNotFound
	}
	if err != nil {
		return UnitEgressCandidate{}, fmt.Errorf("store: get unit egress candidate: %w", err)
	}
	return c, nil
}

// PutUnitEgressCandidateQ replaces a unit's candidate on q, then prepares ev and appends it on the same
// transaction (the order AdvanceRunnerRetirement uses). ev is replaced by the prepared row, with the hashes the
// insert filled, for the caller's sink. A prepare error is returned as is. ErrNotFound when the unit is unknown.
func PutUnitEgressCandidateQ(ctx context.Context, q Querier, c UnitEgressCandidate, ev *types.AuditEvent, prepare AuditPrepare) error {
	raw, err := json.Marshal(c.AllowedDomains)
	if err != nil {
		return fmt.Errorf("store: encode unit egress candidate: %w", err)
	}
	_, err = q.Exec(ctx, `
		INSERT INTO governance_unit_egress_candidates (unit_id, allowed_domains, revision, set_by) VALUES ($1, $2, $3, $4)
		ON CONFLICT (unit_id) DO UPDATE SET allowed_domains = EXCLUDED.allowed_domains, revision = EXCLUDED.revision,
			set_by = EXCLUDED.set_by, set_at = now()`, c.UnitID, json.RawMessage(raw), c.Revision, c.SetBy)
	switch {
	case isForeignKeyViolation(err):
		return ErrNotFound
	case err != nil:
		return fmt.Errorf("store: set unit egress candidate: %w", err)
	}
	return appendPreparedAuditTx(ctx, q, ev, prepare)
}

// DeleteUnitEgressCandidateQ removes a unit's candidate on q and reports whether one existed. Only then does it
// prepare ev and append it on the same transaction, as PutUnitEgressCandidateQ does.
func DeleteUnitEgressCandidateQ(ctx context.Context, q Querier, unit uuid.UUID, ev *types.AuditEvent, prepare AuditPrepare) (bool, error) {
	tag, err := q.Exec(ctx, `DELETE FROM governance_unit_egress_candidates WHERE unit_id = $1`, unit)
	if err != nil {
		return false, fmt.Errorf("store: clear unit egress candidate: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return false, nil
	}
	return true, appendPreparedAuditTx(ctx, q, ev, prepare)
}

// appendPreparedAuditTx prepares ev and appends it on q, which is the transaction of the write ev records. The
// prepared row replaces *ev.
func appendPreparedAuditTx(ctx context.Context, q Querier, ev *types.AuditEvent, prepare AuditPrepare) error {
	tx, ok := q.(pgx.Tx)
	if !ok || ev == nil || prepare == nil {
		return errors.New("store: an audit row is appended on the write's own transaction, prepared")
	}
	prepared, err := prepare(ctx, *ev)
	if err != nil {
		return err
	}
	if err := InsertAuditEventTx(ctx, tx, &prepared); err != nil {
		return err
	}
	*ev = prepared
	return nil
}

func scanUnitEgressCandidate(row pgx.Row) (UnitEgressCandidate, error) {
	var c UnitEgressCandidate
	var raw json.RawMessage
	if err := row.Scan(&c.UnitID, &raw, &c.Revision, &c.SetBy, &c.SetAt); err != nil {
		return UnitEgressCandidate{}, err
	}
	if err := json.Unmarshal(raw, &c.AllowedDomains); err != nil {
		return UnitEgressCandidate{}, fmt.Errorf("decode allowed domains: %w", err)
	}
	if c.AllowedDomains == nil {
		c.AllowedDomains = []string{}
	}
	return c, nil
}
