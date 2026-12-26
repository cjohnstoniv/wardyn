// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package db

import (
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestWithoutPoolMinimumsClearsTheDSNsMinimums(t *testing.T) {
	cfg, err := pgxpool.ParseConfig("postgres://u@h/d?pool_min_conns=2&pool_min_idle_conns=3&pool_max_conns=5")
	if err != nil {
		t.Fatal(err)
	}
	WithoutPoolMinimums()(cfg)
	if cfg.MinConns != 0 || cfg.MinIdleConns != 0 || cfg.MaxConns != 5 {
		t.Fatalf("min %d, min idle %d, max %d; want 0, 0, 5", cfg.MinConns, cfg.MinIdleConns, cfg.MaxConns)
	}
}
