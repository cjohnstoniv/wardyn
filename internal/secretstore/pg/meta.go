// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package pg

import (
	"context"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/secretstore"
)

var _ secretstore.MetaStore = (*Store)(nil)

// MarkUsed stamps last_used_at on this view's own row of name — see
// secretstore.MetaStore. The minute is the design's resolution (§2.2): "last
// used" is read at human granularity, so a person whose runs resolve their
// key many times a minute costs one row write a minute, and every resolve
// inside that minute is a primary-key lookup that writes nothing. The window
// is in SQL, so it holds across replicas without shared state.
func (s *Store) MarkUsed(ctx context.Context, name string) error {
	_, err := s.pool.Exec(ctx, `UPDATE secrets SET last_used_at = now()
		WHERE owned_by=$1 AND name=$2 AND (last_used_at IS NULL OR last_used_at < now() - interval '1 minute')`,
		s.owner, name)
	if err != nil {
		return fmt.Errorf("pg secretstore: mark %s used: %w", rowRef(s.owner, name), err)
	}
	return nil
}

// Metadata returns this view's own rows of names; see secretstore.MetaStore.
func (s *Store) Metadata(ctx context.Context, names []string) ([]secretstore.Meta, error) {
	return s.metadata(ctx, names, false, 0, 0)
}

// MetadataEverywhere returns every person's rows of names; see
// secretstore.MetaStore.
func (s *Store) MetadataEverywhere(ctx context.Context, names []string, limit, offset int) ([]secretstore.Meta, error) {
	return s.metadata(ctx, names, true, limit, offset)
}

// MetadataTotals counts the rows MetadataEverywhere pages, in SQL; see
// secretstore.MetaStore.
func (s *Store) MetadataTotals(ctx context.Context, names []string) (secretstore.MetaTotals, error) {
	out := secretstore.MetaTotals{ByName: map[string]int{}}
	rows, err := s.pool.Query(ctx, `SELECT name, count(*) FROM secrets WHERE name = ANY($1) AND owned_by <> '' GROUP BY name`, names)
	if err != nil {
		return out, fmt.Errorf("pg secretstore: metadata totals: %w: %w", secretstore.ErrUnavailable, err)
	}
	type nameCount struct {
		name string
		n    int
	}
	counts, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (nameCount, error) {
		var c nameCount
		return c, r.Scan(&c.name, &c.n)
	})
	if err != nil {
		return out, fmt.Errorf("pg secretstore: metadata totals scan: %w", err)
	}
	for _, c := range counts {
		out.ByName[c.name] = c.n
	}
	err = s.pool.QueryRow(ctx, `SELECT count(DISTINCT owned_by) FROM secrets WHERE name = ANY($1) AND owned_by <> ''`, names).Scan(&out.People)
	if err != nil {
		return out, fmt.Errorf("pg secretstore: metadata totals people: %w: %w", secretstore.ErrUnavailable, err)
	}
	return out, nil
}

// metadata reads the rows' metadata columns only: the value, its data key and
// its ref are never selected. everyone widens the view's own rows to every
// person's. limit > 0 cuts the (owned_by, name) order, the primary key, to
// that many rows from offset; limit <= 0 reads every row.
func (s *Store) metadata(ctx context.Context, names []string, everyone bool, limit, offset int) ([]secretstore.Meta, error) {
	q := `SELECT owned_by, name, enc_version, split_part(kek_id, ':', 1), created_at, last_used_at, expires_at, advisory_valid_until
		FROM secrets WHERE name = ANY($1) AND CASE WHEN $3 THEN owned_by <> '' ELSE owned_by = $2 END ORDER BY owned_by, name`
	args := []any{names, s.owner, everyone}
	if limit > 0 {
		q += ` LIMIT $4 OFFSET $5`
		args = append(args, limit, offset)
	}
	rows, err := s.pool.Query(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("pg secretstore: metadata: %w: %w", secretstore.ErrUnavailable, err)
	}
	out, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (secretstore.Meta, error) {
		var m secretstore.Meta
		var version int16
		var store string
		err := r.Scan(&m.Owner, &m.Name, &version, &store, &m.AddedAt, &m.LastUsedAt, &m.ExpiresAt, &m.ValidUntil)
		m.Store = "pg"
		switch version {
		case extVersion:
			m.Store = store
		case pkVersion: // kek_id "pk:v<n>" names a principal key, not a store
			m.PrincipalKey = true
		}
		return m, err
	})
	if err != nil {
		return nil, fmt.Errorf("pg secretstore: metadata scan: %w", err)
	}
	return out, nil
}
