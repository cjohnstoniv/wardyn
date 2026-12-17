// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// SiteConfig

// GetSiteConfig returns the operator-wide site config, or a ZERO-VALUE
// SiteConfig (not an error) when no row has been written yet — first boot has
// no config, and "unconfigured" is a valid, common state rather than a
// failure the caller must special-case.
func (s PG) GetSiteConfig(ctx context.Context) (types.SiteConfig, error) {
	return GetSiteConfigQ(ctx, s.Pool)
}

// GetSiteConfigQ is GetSiteConfig on q.
func GetSiteConfigQ(ctx context.Context, q Querier) (types.SiteConfig, error) {
	var raw []byte
	err := q.QueryRow(ctx, `SELECT config FROM site_config WHERE singleton`).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return types.SiteConfig{}, nil
	}
	if err != nil {
		return types.SiteConfig{}, fmt.Errorf("store: get site config: %w", err)
	}
	var cfg types.SiteConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return types.SiteConfig{}, fmt.Errorf("store: unmarshal site config: %w", err)
	}
	grants, err := storedServiceGrants(raw)
	if err != nil {
		return types.SiteConfig{}, err
	}
	attachServiceGrants(&cfg, grants)
	return cfg, nil
}

// PutSiteConfig upserts the single operator-wide site config row. The
// `singleton` primary key (CHECKed true) makes a second row impossible at the
// schema level. A write replaces every key types.SiteConfig declares (no
// partial merge; the API validates the full document first) but keeps any key
// it doesn't, which only a newer wardynd could have written (declaredJSONKeys).
func (s PG) PutSiteConfig(ctx context.Context, cfg types.SiteConfig) (types.SiteConfig, error) {
	return PutSiteConfigQ(ctx, s.Pool, cfg)
}

// PutSiteConfigAudited is PutSiteConfig that appends rows, already prepared, on the same transaction: the config is
// stored only with its audit rows, and a row that cannot be appended leaves it as it was.
func (s PG) PutSiteConfigAudited(ctx context.Context, cfg types.SiteConfig, rows []types.AuditEvent) (types.SiteConfig, error) {
	var out types.SiteConfig
	err := s.inTx(ctx, func(q Querier) (err error) {
		if out, err = PutSiteConfigQ(ctx, q, cfg); err != nil {
			return err
		}
		for i := range rows {
			if err = AppendPreparedAuditQ(ctx, q, &rows[i]); err != nil {
				return err
			}
		}
		return nil
	})
	return out, err
}

// PutSiteConfigQ is PutSiteConfig on q. A held governance change applies
// through it inside the decision transaction. Each provider row's service grant is lifted out into its own
// stored key and attached again on every read (store_service_grant.go).
func PutSiteConfigQ(ctx context.Context, q Querier, cfg types.SiteConfig) (types.SiteConfig, error) {
	return PutSiteConfigGrantsQ(ctx, q, cfg, ServiceGrantChange{})
}
