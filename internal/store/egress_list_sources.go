// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// ListSourceStore reads the egress list sources (migration 0449) and the credential versions of their Azure
// DevOps kind. A side interface, as BoundaryStore is; every write is a function on a Querier, so the caller's
// transaction holds its locks. There is no memory implementation: governance has none, and the api tests use PG.
type ListSourceStore interface {
	// ListEgressListSources returns every source with its bindings, by name.
	ListEgressListSources(ctx context.Context) ([]types.EgressListSource, error)
	// GetEgressListSourceByName returns one source with its bindings, or ErrNotFound.
	GetEgressListSourceByName(ctx context.Context, name string) (types.EgressListSource, error)
	// ListEgressListSourcesDue returns the sources whose last attempt was at least their interval before now.
	ListEgressListSourcesDue(ctx context.Context, now time.Time) ([]types.EgressListSource, error)
	// ListEgressListCredentials returns a source name's credential versions, oldest first.
	ListEgressListCredentials(ctx context.Context, sourceName string) ([]types.EgressListCredential, error)
	// ReadEgressListsSnapshot runs fn on one read-only repeatable-read transaction: every read fn makes on q sees the
	// same committed state, so a source's credential_id and its versions' states describe one rotation.
	ReadEgressListsSnapshot(ctx context.Context, fn func(q Querier) error) error
	// ListSourceSIEM is the sink the prepared audit rows of a source or credential change go to after their commit.
	ListSourceSIEM() audit.Sink
}

var _ ListSourceStore = PG{}

func (s PG) ListEgressListSources(ctx context.Context) ([]types.EgressListSource, error) {
	return ListEgressListSourcesQ(ctx, s.Pool)
}

// ListEgressListSourcesQ is ListEgressListSources on q.
func ListEgressListSourcesQ(ctx context.Context, q Querier) ([]types.EgressListSource, error) {
	return listEgressListSourcesQ(ctx, q, ``)
}

func (s PG) GetEgressListSourceByName(ctx context.Context, name string) (types.EgressListSource, error) {
	return GetEgressListSourceByNameQ(ctx, s.Pool, name)
}

func (s PG) ListEgressListSourcesDue(ctx context.Context, now time.Time) ([]types.EgressListSource, error) {
	return listEgressListSourcesQ(ctx, s.Pool,
		`WHERE last_attempt_at + refresh_interval_s * interval '1 second' <= $1`, now)
}

func (s PG) ListEgressListCredentials(ctx context.Context, sourceName string) ([]types.EgressListCredential, error) {
	return ListEgressListCredentialsQ(ctx, s.Pool, sourceName)
}

func (s PG) ReadEgressListsSnapshot(ctx context.Context, fn func(q Querier) error) error {
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return fmt.Errorf("store: begin egress list snapshot: %w", err)
	}
	defer db.Rollback(ctx, tx) // read only: nothing to commit
	return fn(tx)
}

// EgressListHealth is what the console row and the gauge read of one source: its failure status and, for Azure
// DevOps, its active version's expiry.
type EgressListHealth struct {
	Name         string
	FailingSince *time.Time
	LastError    string
	ExpiresOn    *time.Time
}

// EgressListSourceHealth returns every source's health, by name. It reads no list content.
func (s PG) EgressListSourceHealth(ctx context.Context) ([]EgressListHealth, error) {
	rows, err := s.Pool.Query(ctx, `SELECT s.name, s.failing_since, COALESCE(s.last_error, ''), c.expires_on
		FROM egress_list_sources s LEFT JOIN egress_list_credentials c ON c.id = s.credential_id AND c.state = 'active'
		ORDER BY s.name`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (EgressListHealth, error) {
		var h EgressListHealth
		err := r.Scan(&h.Name, &h.FailingSince, &h.LastError, &h.ExpiresOn)
		return h, err
	})
}

// ListSourceSIEM is the sink a source's and a credential version's audit rows go to after their commit.
func (s PG) ListSourceSIEM() audit.Sink { return s.SIEM }

// The columns of a source row; the text columns that are NULL for a kind read as "".
const egressListSourceCols = `id, name, generation, kind, knob, COALESCE(url, ''), COALESCE(repo, ''),
	COALESCE(provider_row, ''), COALESCE(ref, ''), COALESCE(path, ''), refresh_interval_s, revision, entries,
	fetched_at, last_attempt_at, failing_since, COALESCE(last_error, ''), created_by, updated_by, credential_id`

const egressListCredentialCols = `id, source_name, provider_row, base, project, repository, ref, path, secret_name,
	expires_on, state, created_by, created_at, retired_at, secret_deleted_at, put_deadline`

func scanEgressListSource(row pgx.Row) (types.EgressListSource, error) {
	var s types.EgressListSource
	var entries []byte
	err := row.Scan(&s.ID, &s.Name, &s.Generation, &s.Kind, &s.Knob, &s.URL, &s.Repo, &s.ProviderRow, &s.Ref, &s.Path,
		&s.RefreshIntervalS, &s.Revision, &entries, &s.FetchedAt, &s.LastAttemptAt, &s.FailingSince, &s.LastError,
		&s.CreatedBy, &s.UpdatedBy, &s.CredentialID)
	if err != nil {
		return types.EgressListSource{}, err
	}
	if err := json.Unmarshal(entries, &s.Entries); err != nil {
		return types.EgressListSource{}, fmt.Errorf("store: unmarshal egress list entries: %w", err)
	}
	if s.Entries == nil {
		s.Entries = []types.EgressListEntry{}
	}
	s.Bindings = []types.EgressListBinding{}
	return s, nil
}

func scanEgressListCredential(row pgx.Row) (types.EgressListCredential, error) {
	var c types.EgressListCredential
	err := row.Scan(&c.ID, &c.SourceName, &c.ProviderRow, &c.Base, &c.Project, &c.Repository, &c.Ref, &c.Path,
		&c.SecretName, &c.ExpiresOn, &c.State, &c.CreatedBy, &c.CreatedAt, &c.RetiredAt, &c.SecretDeletedAt, &c.PutDeadline)
	return c, err
}

// listEgressListSourcesQ reads the sources a where clause selects, by name, with their bindings.
func listEgressListSourcesQ(ctx context.Context, q Querier, where string, args ...any) ([]types.EgressListSource, error) {
	out, err := collect(ctx, q, "list", "egress list sources",
		`SELECT `+egressListSourceCols+` FROM egress_list_sources `+where+` ORDER BY name`, args, scanEgressListSource)
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return out, nil
	}
	ids := make([]uuid.UUID, len(out))
	for i := range out {
		ids[i] = out[i].ID
	}
	bound, err := loadEgressListBindings(ctx, q, ids)
	if err != nil {
		return nil, err
	}
	for i := range out {
		if b := bound[out[i].ID]; b != nil {
			out[i].Bindings = b
		}
	}
	return out, nil
}

// loadEgressListBindings reads the bindings of the given sources: the boundary first, then units by id.
func loadEgressListBindings(ctx context.Context, q Querier, ids []uuid.UUID) (map[uuid.UUID][]types.EgressListBinding, error) {
	rows, err := q.Query(ctx, `SELECT source_id, target_kind, unit_id, knob FROM egress_list_bindings
		WHERE source_id = ANY($1) ORDER BY source_id, target_kind, unit_id`, ids)
	if err != nil {
		return nil, fmt.Errorf("store: list egress list bindings: %w", err)
	}
	type row struct {
		src uuid.UUID
		b   types.EgressListBinding
	}
	all, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) {
		var x row
		err := r.Scan(&x.src, &x.b.Kind, &x.b.UnitID, &x.b.Knob)
		return x, err
	})
	if err != nil {
		return nil, fmt.Errorf("store: iterate egress list bindings: %w", err)
	}
	out := map[uuid.UUID][]types.EgressListBinding{}
	for _, x := range all {
		out[x.src] = append(out[x.src], x.b)
	}
	return out, nil
}

func egressListSourceOne(ctx context.Context, q Querier, where string, arg any) (types.EgressListSource, error) {
	s, err := scanEgressListSource(q.QueryRow(ctx, `SELECT `+egressListSourceCols+` FROM egress_list_sources WHERE `+where, arg))
	if errors.Is(err, pgx.ErrNoRows) {
		return types.EgressListSource{}, ErrNotFound
	}
	if err != nil {
		return types.EgressListSource{}, fmt.Errorf("store: get egress list source: %w", err)
	}
	bound, err := loadEgressListBindings(ctx, q, []uuid.UUID{s.ID})
	if err != nil {
		return types.EgressListSource{}, err
	}
	if b := bound[s.ID]; b != nil {
		s.Bindings = b
	}
	return s, nil
}

// GetEgressListSourceByNameQ is GetEgressListSourceByName on q.
func GetEgressListSourceByNameQ(ctx context.Context, q Querier, name string) (types.EgressListSource, error) {
	return egressListSourceOne(ctx, q, `name = $1`, name)
}

// GetEgressListSourceForUpdateQ reads a source by id and locks its row. ErrNotFound when there is none.
func GetEgressListSourceForUpdateQ(ctx context.Context, q Querier, id uuid.UUID) (types.EgressListSource, error) {
	return egressListSourceOne(ctx, q, `id = $1 FOR UPDATE`, id)
}

// targetUnitArg is the unit_id column value of a target: the unit's id, or nil for the boundary.
func targetUnitArg(t types.ListTarget) (any, error) {
	switch {
	case t.Kind == types.ListTargetUnit && t.UnitID != nil:
		return *t.UnitID, nil
	case t.Kind == types.ListTargetBoundary && t.UnitID == nil:
		return nil, nil
	}
	return nil, fmt.Errorf("store: list target %q does not name a unit or the boundary", t.Kind)
}

func nullIfEmpty(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// PutEgressListSourceQ writes a source's definition and content and replaces its bindings, each with knob =
// src.Knob. A source with no row at src.ID (uuid.Nil generates one) is inserted with generation 1 and created_by =
// by; otherwise the row is updated and its generation is raised by one. updated_by is by. The status columns are
// written as given. The active credential is written only on insert: an update keeps it, except that a kind that
// takes no credential clears it (SetEgressListSourceCredentialQ changes it). A taken name, or a knob another source
// already holds, is ErrConflict, and an unknown unit is ErrNotFound. It returns the row as stored, with its bindings.
func PutEgressListSourceQ(ctx context.Context, q Querier, src types.EgressListSource, by string) (types.EgressListSource, error) {
	if src.ID == uuid.Nil {
		src.ID = uuid.New()
	}
	entries, err := json.Marshal(nonNilEntries(src.Entries))
	if err != nil {
		return types.EgressListSource{}, fmt.Errorf("store: marshal egress list entries: %w", err)
	}
	units := make([]any, len(src.Bindings))
	for i, b := range src.Bindings {
		if units[i], err = targetUnitArg(b.ListTarget); err != nil {
			return types.EgressListSource{}, err
		}
	}
	_, err = q.Exec(ctx, `
		INSERT INTO egress_list_sources (id, name, generation, kind, knob, url, repo, provider_row, ref, path,
			refresh_interval_s, revision, entries, fetched_at, last_attempt_at, failing_since, last_error,
			created_by, updated_by, credential_id)
		VALUES ($1, $2, 1, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $17, $18)
		ON CONFLICT (id) DO UPDATE
			SET name = EXCLUDED.name, generation = egress_list_sources.generation + 1, kind = EXCLUDED.kind,
			    knob = EXCLUDED.knob, url = EXCLUDED.url, repo = EXCLUDED.repo, provider_row = EXCLUDED.provider_row,
			    ref = EXCLUDED.ref, path = EXCLUDED.path, refresh_interval_s = EXCLUDED.refresh_interval_s,
			    revision = EXCLUDED.revision, entries = EXCLUDED.entries, fetched_at = EXCLUDED.fetched_at,
			    last_attempt_at = EXCLUDED.last_attempt_at, failing_since = EXCLUDED.failing_since,
			    last_error = EXCLUDED.last_error, updated_by = EXCLUDED.updated_by,
			    credential_id = CASE WHEN EXCLUDED.kind = 'azure_devops' THEN egress_list_sources.credential_id END`,
		src.ID, src.Name, src.Kind, src.Knob, nullIfEmpty(src.URL), nullIfEmpty(src.Repo), nullIfEmpty(src.ProviderRow),
		nullIfEmpty(src.Ref), nullIfEmpty(src.Path), src.RefreshIntervalS, src.Revision, entries, src.FetchedAt,
		src.LastAttemptAt, src.FailingSince, nullIfEmpty(src.LastError), by, src.CredentialID)
	if isForeignKeyViolation(err) {
		return types.EgressListSource{}, ErrNotFound
	}
	if isUniqueViolation(err) {
		return types.EgressListSource{}, fmt.Errorf("%w: the list source name is taken", ErrConflict)
	}
	if err != nil {
		return types.EgressListSource{}, fmt.Errorf("store: put egress list source: %w", err)
	}
	if _, err := q.Exec(ctx, `DELETE FROM egress_list_bindings WHERE source_id = $1`, src.ID); err != nil {
		return types.EgressListSource{}, fmt.Errorf("store: replace egress list bindings: %w", err)
	}
	for i, b := range src.Bindings {
		_, err := q.Exec(ctx, `INSERT INTO egress_list_bindings (source_id, target_kind, unit_id, knob) VALUES ($1, $2, $3, $4)`,
			src.ID, b.Kind, units[i], src.Knob)
		if isForeignKeyViolation(err) {
			return types.EgressListSource{}, ErrNotFound
		}
		if isUniqueViolation(err) {
			return types.EgressListSource{}, fmt.Errorf("%w: another list source holds the knob", ErrConflict)
		}
		if err != nil {
			return types.EgressListSource{}, fmt.Errorf("store: bind egress list source: %w", err)
		}
	}
	return egressListSourceOne(ctx, q, `id = $1`, src.ID)
}

func nonNilEntries(e []types.EgressListEntry) []types.EgressListEntry {
	if e == nil {
		return []types.EgressListEntry{}
	}
	return e
}

// DeleteEgressListSourceQ removes a source; its bindings go with it. ErrNotFound when there is none.
func DeleteEgressListSourceQ(ctx context.Context, q Querier, id uuid.UUID) error {
	tag, err := q.Exec(ctx, `DELETE FROM egress_list_sources WHERE id = $1`, id)
	if err != nil {
		return fmt.Errorf("store: delete egress list source: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// SetEgressListContentQ records a good refresh: the revision and entries, fetched_at and last_attempt_at set to at,
// and the failing status cleared. The generation is not bumped. ErrNotFound when the source is gone.
func SetEgressListContentQ(ctx context.Context, q Querier, id uuid.UUID, revision string, entries []types.EgressListEntry, at time.Time) error {
	raw, err := json.Marshal(nonNilEntries(entries))
	if err != nil {
		return fmt.Errorf("store: marshal egress list entries: %w", err)
	}
	tag, err := q.Exec(ctx, `UPDATE egress_list_sources SET revision = $2, entries = $3, fetched_at = $4,
		last_attempt_at = $4, failing_since = NULL, last_error = NULL WHERE id = $1`, id, revision, raw, at)
	if err != nil {
		return fmt.Errorf("store: set egress list content: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// RecordEgressListFailureQ records a failed attempt: last_attempt_at = at, last_error = class, and failing_since
// kept when set, else at. ErrNotFound when the source is gone.
func RecordEgressListFailureQ(ctx context.Context, q Querier, id uuid.UUID, class string, at time.Time) error {
	tag, err := q.Exec(ctx, `UPDATE egress_list_sources SET last_attempt_at = $3, last_error = $2,
		failing_since = COALESCE(failing_since, $3) WHERE id = $1`, id, class, at)
	if err != nil {
		return fmt.Errorf("store: record egress list failure: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// EgressListKnobHolderQ names the source holding (target, knob); ok is false when none does.
func EgressListKnobHolderQ(ctx context.Context, q Querier, t types.ListTarget, knob string) (id uuid.UUID, name string, ok bool, err error) {
	unit, err := targetUnitArg(t)
	if err != nil {
		return uuid.Nil, "", false, err
	}
	err = q.QueryRow(ctx, `SELECT s.id, s.name FROM egress_list_bindings b JOIN egress_list_sources s ON s.id = b.source_id
		WHERE b.target_kind = $1 AND coalesce(b.unit_id, '00000000-0000-0000-0000-000000000000'::uuid) =
			coalesce($2::uuid, '00000000-0000-0000-0000-000000000000'::uuid) AND b.knob = $3`, t.Kind, unit, knob).Scan(&id, &name)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, "", false, nil
	}
	if err != nil {
		return uuid.Nil, "", false, fmt.Errorf("store: find egress list knob holder: %w", err)
	}
	return id, name, true, nil
}

// SetEgressListSourceCredentialQ sets a source's active credential version (nil clears it) and bumps its generation.
// ErrNotFound for an unknown source or version.
func SetEgressListSourceCredentialQ(ctx context.Context, q Querier, sourceID uuid.UUID, credID *uuid.UUID) error {
	tag, err := q.Exec(ctx, `UPDATE egress_list_sources SET credential_id = $2, generation = generation + 1 WHERE id = $1`, sourceID, credID)
	if isForeignKeyViolation(err) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("store: set egress list source credential: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// SetListStampQ replaces list_stamps[knob] on a target's row: a unit by UnitID, or the boundary. It is, with
// ClearListStampQ, the only writer of list_stamps. ErrNotFound when the row does not exist.
func SetListStampQ(ctx context.Context, q Querier, t types.ListTarget, knob string, st types.ListStamp) error {
	raw, err := json.Marshal(st)
	if err != nil {
		return fmt.Errorf("store: marshal list stamp: %w", err)
	}
	unit, err := targetUnitArg(t)
	if err != nil {
		return err
	}
	var tag interface{ RowsAffected() int64 }
	if t.Kind == types.ListTargetBoundary {
		tag, err = q.Exec(ctx, `UPDATE governance_boundary SET list_stamps = jsonb_set(list_stamps, ARRAY[$1::text], $2::jsonb)
			WHERE singleton`, knob, raw)
	} else {
		tag, err = q.Exec(ctx, `UPDATE governance_units SET list_stamps = jsonb_set(list_stamps, ARRAY[$1::text], $2::jsonb)
			WHERE id = $3`, knob, raw, unit)
	}
	if err != nil {
		return fmt.Errorf("store: set list stamp: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// ClearListStampQ removes list_stamps[knob] from a target's row, only where that stamp names sourceID, and reports
// whether it removed one. Another source's stamp is left as it is.
func ClearListStampQ(ctx context.Context, q Querier, t types.ListTarget, knob string, sourceID uuid.UUID) (bool, error) {
	unit, err := targetUnitArg(t)
	if err != nil {
		return false, err
	}
	var tag interface{ RowsAffected() int64 }
	if t.Kind == types.ListTargetBoundary {
		tag, err = q.Exec(ctx, `UPDATE governance_boundary SET list_stamps = list_stamps - $1::text
			WHERE singleton AND list_stamps -> $1::text ->> 'source_id' = $2::text`, knob, sourceID.String())
	} else {
		tag, err = q.Exec(ctx, `UPDATE governance_units SET list_stamps = list_stamps - $1::text
			WHERE id = $3 AND list_stamps -> $1::text ->> 'source_id' = $2::text`, knob, sourceID.String(), unit)
	}
	if err != nil {
		return false, fmt.Errorf("store: clear list stamp: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// MarkListWriteQ marks q's transaction as a list source's commit, the one writer the database lets change a knob
// a source keeps (the bound-knob trigger of migration 0450_egress_list_source_writes). The mark is
// transaction-local, so it ends with q's transaction; q must be a pgx.Tx.
func MarkListWriteQ(ctx context.Context, q Querier) error {
	if _, err := q.Exec(ctx, `SELECT set_config('wardyn.list_write', 'on', true)`); err != nil {
		return fmt.Errorf("store: mark the list write: %w", err)
	}
	return nil
}

// unmarshalListStamps reads a stored list_stamps column; an empty object reads as nil.
func unmarshalListStamps(raw []byte) (types.ListStamps, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var m types.ListStamps
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("store: unmarshal list stamps: %w", err)
	}
	if len(m) == 0 {
		return nil, nil
	}
	return m, nil
}

// InsertEgressListCredentialQ stores a new credential version in state writing. A nil ID is generated, the secret
// name is types.EgressListCredentialSecretName(id), and created_at is the database's. It returns the row as stored.
func InsertEgressListCredentialQ(ctx context.Context, q Querier, c types.EgressListCredential) (types.EgressListCredential, error) {
	if c.ID == uuid.Nil {
		c.ID = uuid.New()
	}
	out, err := scanEgressListCredential(q.QueryRow(ctx, `
		INSERT INTO egress_list_credentials (id, source_name, provider_row, base, project, repository, ref, path,
			secret_name, expires_on, state, created_by, put_deadline)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, 'writing', $11, $12)
		RETURNING `+egressListCredentialCols,
		c.ID, c.SourceName, c.ProviderRow, c.Base, c.Project, c.Repository, c.Ref, c.Path,
		types.EgressListCredentialSecretName(c.ID), c.ExpiresOn, c.CreatedBy, c.PutDeadline))
	if err != nil {
		return types.EgressListCredential{}, fmt.Errorf("store: insert egress list credential: %w", err)
	}
	return out, nil
}

// GetEgressListCredentialForUpdateQ reads a credential version and locks its row. ErrNotFound when there is none.
func GetEgressListCredentialForUpdateQ(ctx context.Context, q Querier, id uuid.UUID) (types.EgressListCredential, error) {
	c, err := scanEgressListCredential(q.QueryRow(ctx,
		`SELECT `+egressListCredentialCols+` FROM egress_list_credentials WHERE id = $1 FOR UPDATE`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return types.EgressListCredential{}, ErrNotFound
	}
	if err != nil {
		return types.EgressListCredential{}, fmt.Errorf("store: get egress list credential: %w", err)
	}
	return c, nil
}

// ListEgressListCredentialsQ returns a source name's credential versions by created_at, id.
func ListEgressListCredentialsQ(ctx context.Context, q Querier, sourceName string) ([]types.EgressListCredential, error) {
	return collect(ctx, q, "list", "egress list credentials", `SELECT `+egressListCredentialCols+`
		FROM egress_list_credentials WHERE source_name = $1 ORDER BY created_at, id`, []any{sourceName}, scanEgressListCredential)
}

// ListLiveEgressListCredentialsQ returns every source's credential versions but the retired ones, by source_name,
// created_at, id: one statement however many sources there are.
func ListLiveEgressListCredentialsQ(ctx context.Context, q Querier) ([]types.EgressListCredential, error) {
	return collect(ctx, q, "list", "live egress list credentials", `SELECT `+egressListCredentialCols+`
		FROM egress_list_credentials WHERE state <> $1 ORDER BY source_name, created_at, id`,
		[]any{types.ListCredentialRetired}, scanEgressListCredential)
}

// TransitionListCredentialQ moves a credential version to state to, only from a state in from (never retired), and
// sets retired_at when to is retired. No row changed is ErrNotFound and appends nothing. Only after the change does
// it append ev, prepared before the transaction took its locks, on q's own transaction (q must be a pgx.Tx, checked
// before any statement); nothing in it reads the pool. A nil ev appends no row.
func TransitionListCredentialQ(ctx context.Context, q Querier, id uuid.UUID, from []string, to string, ev *types.AuditEvent) error {
	if slices.Contains(from, types.ListCredentialRetired) {
		return errors.New("store: a retired credential version never changes state")
	}
	tx, ok := q.(pgx.Tx)
	if !ok {
		return errors.New("store: a credential version change appends its audit row on its own transaction")
	}
	tag, err := q.Exec(ctx, `UPDATE egress_list_credentials SET state = $2::text,
		retired_at = CASE WHEN $2::text = 'retired' THEN now() ELSE retired_at END
		WHERE id = $1 AND state = ANY($3::text[])`, id, to, from)
	if err != nil {
		return fmt.Errorf("store: transition egress list credential: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	if ev == nil {
		return nil
	}
	return InsertAuditEventTx(ctx, tx, ev)
}

// RetireUnheldStagedListCredentialQ is the version sweep's retirement of a staged version: it retires the version
// only while no live pending list source change names it (a pending change past expires_at no longer counts, as a
// governance read already shows it expired), so a change proposed after the sweep read the pending changes keeps its
// version. It first locks the version, waiting out a proposal's transaction that holds it
// (lockProposedListCredential), and only then judges the pending changes, in a statement of its own that sees that
// proposal's change. ErrNotFound, with no audit row, when no row changed: the version left staged, or a pending
// change names it.
func RetireUnheldStagedListCredentialQ(ctx context.Context, q Querier, id uuid.UUID, ev *types.AuditEvent) error {
	tx, ok := q.(pgx.Tx)
	if !ok {
		return errors.New("store: a credential version change appends its audit row on its own transaction")
	}
	var state string
	err := q.QueryRow(ctx, `SELECT state FROM egress_list_credentials WHERE id = $1 FOR UPDATE`, id).Scan(&state)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && state != types.ListCredentialStaged {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("store: lock a staged egress list credential: %w", err)
	}
	tag, err := q.Exec(ctx, `UPDATE egress_list_credentials SET state = 'retired', retired_at = now()
		WHERE id = $1 AND state = 'staged' AND NOT EXISTS (
			SELECT 1 FROM governance_changes
			WHERE state = $2 AND expires_at > now() AND target_kind = $3 AND payload->'body'->>'credential_id' = $4)`,
		id, types.GovernanceChangePending, types.GovernanceTargetEgressListSource, id.String())
	if err != nil {
		return fmt.Errorf("store: retire a staged egress list credential: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	if ev == nil {
		return nil
	}
	return InsertAuditEventTx(ctx, tx, ev)
}

// ErrListCredentialNotLive refuses a list source proposal whose credential_id names no staged or active version.
var ErrListCredentialNotLive = errors.New("store: the list source change names a credential version that is neither staged nor active")

// lockProposedListCredential holds, for the rest of a proposal's transaction, the credential version a list source
// change names, and refuses the change (ErrListCredentialNotLive) unless that version is still staged or active. The
// sweep's retirement of a staged version waits for the lock and then sees the committed change
// (RetireUnheldStagedListCredentialQ); a proposal that waits on a retirement sees the retired version.
func lockProposedListCredential(ctx context.Context, tx pgx.Tx, ch types.GovernanceChange) error {
	if ch.TargetKind != types.GovernanceTargetEgressListSource || ch.Op == "delete" {
		return nil
	}
	var p struct {
		Body struct {
			CredentialID *uuid.UUID `json:"credential_id"`
		} `json:"body"`
	}
	if err := json.Unmarshal(ch.Payload, &p); err != nil {
		return fmt.Errorf("store: read a list source change's credential: %w", err)
	}
	if p.Body.CredentialID == nil {
		return nil
	}
	var state string
	err := tx.QueryRow(ctx, `SELECT state FROM egress_list_credentials WHERE id = $1 FOR SHARE`, *p.Body.CredentialID).Scan(&state)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && state != types.ListCredentialStaged && state != types.ListCredentialActive {
		return ErrListCredentialNotLive
	}
	if err != nil {
		return fmt.Errorf("store: lock a list source change's credential: %w", err)
	}
	return nil
}

// ListEgressListCredentialsSweepQ is the version sweep's read: every version not yet done with (not retired, or
// retired with its secret not yet deleted), by created_at, id, and the database's clock.
func ListEgressListCredentialsSweepQ(ctx context.Context, q Querier) ([]types.EgressListCredential, time.Time, error) {
	var now time.Time
	if err := q.QueryRow(ctx, `SELECT now()`).Scan(&now); err != nil {
		return nil, time.Time{}, fmt.Errorf("store: read the database clock: %w", err)
	}
	out, err := collect(ctx, q, "list", "egress list credentials", `SELECT `+egressListCredentialCols+`
		FROM egress_list_credentials WHERE state <> 'retired' OR secret_deleted_at IS NULL ORDER BY created_at, id`,
		nil, scanEgressListCredential)
	return out, now, err
}

// MarkEgressListCredentialSecretDeletedQ records that a retired version's secret is gone. The row is kept as
// history. ErrNotFound when no retired row with the id still names a secret.
func MarkEgressListCredentialSecretDeletedQ(ctx context.Context, q Querier, id uuid.UUID) error {
	tag, err := q.Exec(ctx, `UPDATE egress_list_credentials SET secret_deleted_at = now()
		WHERE id = $1 AND state = 'retired' AND secret_deleted_at IS NULL`, id)
	if err != nil {
		return fmt.Errorf("store: mark an egress list credential's secret deleted: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// AppendPreparedAuditQ appends ev, already prepared before the transaction took its locks, on q's own transaction:
// q must be a pgx.Tx. It runs no preparation, so nothing inside the transaction reads the pool.
func AppendPreparedAuditQ(ctx context.Context, q Querier, ev *types.AuditEvent) error {
	tx, ok := q.(pgx.Tx)
	if !ok || ev == nil {
		return errors.New("store: an audit row is appended on the write's own transaction")
	}
	return InsertAuditEventTx(ctx, tx, ev)
}
