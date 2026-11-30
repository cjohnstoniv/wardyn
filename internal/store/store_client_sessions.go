// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/db"
)

// FenceSession is a DBClientSession with its backend's identity, which an override of an unknown session binds to:
// a session that ends and another that starts with the same label are two sessions.
type FenceSession struct {
	DBClientSession
	PID          int32
	BackendStart *time.Time // nil when the calling role cannot read it
}

// FenceSessionReader reads the database's other client sessions with their backend identity.
type FenceSessionReader interface {
	FenceSessions(ctx context.Context) ([]FenceSession, error)
}

var _ FenceSessionReader = PG{}

// FenceSessions is DBClientSessions with each backend's pid and start time, ordered by label and pid, without this
// process's own sessions: those whose label is exactly this connection's wardynd server label, which ends in a
// per-process suffix (replicaID, cmd/wardynd/db_label.go), so no other process carries it. A build whose version was
// not bumped past the floor therefore never refuses itself; its peers still do. It sees only the connections that
// exist when it runs, and a label is only what the client chose.
func (s PG) FenceSessions(ctx context.Context) ([]FenceSession, error) {
	return collect(ctx, s.Pool, "list", "database client sessions", `
		SELECT application_name, COALESCE(usename = session_user, false), pid, backend_start
		  FROM pg_stat_activity
		 WHERE datname = current_database() AND pid <> pg_backend_pid() AND `+db.OtherClientSQL+`
		   AND (application_name IS DISTINCT FROM current_setting('application_name')
		        OR current_setting('application_name') NOT LIKE 'wardynd/%')
		 ORDER BY 1, 3`, nil, func(r pgx.Row) (FenceSession, error) {
		var (
			c     FenceSession
			label *string
		)
		if err := r.Scan(&label, &c.SameRole, &c.PID, &c.BackendStart); err != nil {
			return c, err
		}
		if label == nil {
			c.LabelNull = true
		} else {
			c.Label = *label
		}
		return c, nil
	})
}
