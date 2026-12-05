// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"fmt"
	"time"
)

// AuditSignerCapabilities is the optional store capability behind hybrid audit checkpoints: each server replica's
// capability row (0465), and whether every live replica can sign layout 3.
type AuditSignerCapabilities interface {
	AnnounceAuditSigner(ctx context.Context, replica, algSet string) error
	AuditSignersAllHybrid(ctx context.Context, fresh time.Duration, capable []string) (all, starting bool, err error)
}

var _ AuditSignerCapabilities = PG{}

// AnnounceAuditSigner upserts replica's capability row, seen now on the database's clock, and deletes the rows
// unseen for a day (each process start is a new replica id, so the table holds the processes of the last day).
func (s PG) AnnounceAuditSigner(ctx context.Context, replica, algSet string) error {
	if _, err := s.Pool.Exec(ctx, `
		INSERT INTO audit_signer_capabilities (replica, alg_set, seen_at) VALUES ($1, $2, now())
		ON CONFLICT (replica) DO UPDATE SET alg_set = EXCLUDED.alg_set, seen_at = now()`, replica, algSet); err != nil {
		return fmt.Errorf("store: write the audit signer capability row: %w", err)
	}
	if _, err := s.Pool.Exec(ctx, `DELETE FROM audit_signer_capabilities WHERE seen_at < now() - interval '1 day'`); err != nil {
		return fmt.Errorf("store: prune audit signer capability rows: %w", err)
	}
	return nil
}

// AuditSignersAllHybrid reports whether every live server replica has a capability row seen within fresh whose
// set is one of capable. The live replicas are the server labels wardynd/<version>/<replica> on this database's
// sessions (db.WithApplicationName, which every wardynd from 0.10.2 sets), so a replica of an earlier release,
// which writes no row, counts and is not capable; a missing or stale row is not capable. pg_stat_activity shows
// another role's application name to a role without pg_read_all_stats. A replica holding no connection at
// that instant is not seen: an earlier-release replica in that state latches on the layout 3 row as a foreign
// one when it next reads, which stops its signing and alarms.
//
// When not all are capable, starting reports whether every replica that is not has no row at all and its
// oldest session began within fresh: a replica that has not written its first row yet. A session of another
// role may show no start time to a role without pg_read_all_stats; such a replica is not starting.
func (s PG) AuditSignersAllHybrid(ctx context.Context, fresh time.Duration, capable []string) (all, starting bool, err error) {
	err = s.Pool.QueryRow(ctx, `
		WITH live AS (
			SELECT substring(application_name FROM '^wardynd/[^/]+/(.+)$') AS replica, min(backend_start) AS since
			  FROM pg_stat_activity
			 WHERE datname = current_database()
			   AND application_name ~ '^wardynd/[^/]+/[A-Za-z0-9][A-Za-z0-9._-]*$'
			 GROUP BY 1),
		v AS (
			SELECT COALESCE(c.alg_set = ANY($1) AND c.seen_at > now() - make_interval(secs => $2), false) AS ok,
			       COALESCE(c.replica IS NULL AND live.since > now() - make_interval(secs => $2), false) AS starting
			  FROM live LEFT JOIN audit_signer_capabilities c ON c.replica = live.replica)
		SELECT count(*) > 0 AND COALESCE(bool_and(ok), false),
		       count(*) > 0 AND NOT COALESCE(bool_and(ok), false) AND COALESCE(bool_and(ok OR starting), false)
		  FROM v`,
		capable, fresh.Seconds()).Scan(&all, &starting)
	if err != nil {
		return false, false, fmt.Errorf("store: read the audit signer capability rows: %w", err)
	}
	return all, starting, nil
}
