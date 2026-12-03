// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/db"
)

// DBClientSession is one other client session on this database, as the assistant token mint reads it to learn
// which releases the live wardynd replicas run. Every wardynd since 0.10.2 names its release in its connection's
// application_name (serverLabelRE), so pg_stat_activity is the live replica set of every release that can share a
// database with this one, with no table a replica must write.
type DBClientSession struct {
	Label     string // application_name; "" when LabelNull
	LabelNull bool   // the calling role cannot read the session's application_name
	SameRole  bool   // the session's user is this connection's session user, the role a wardynd replica connects as
}

// DBClientSessionReader reads the other client sessions on this database.
type DBClientSessionReader interface {
	DBClientSessions(ctx context.Context) ([]DBClientSession, error)
}

// DBClientSessions is every other client session on this database (db.OtherClientSQL), ordered by label. It sees
// only the connections that exist when it runs, and a label is only what the client chose.
func (s PG) DBClientSessions(ctx context.Context) ([]DBClientSession, error) {
	return collect(ctx, s.Pool, "list", "database client sessions", `
		SELECT application_name, COALESCE(usename = session_user, false)
		  FROM pg_stat_activity
		 WHERE datname = current_database() AND pid <> pg_backend_pid() AND `+db.OtherClientSQL+`
		 ORDER BY 1`, nil, func(r pgx.Row) (DBClientSession, error) {
		var (
			c     DBClientSession
			label *string
		)
		if err := r.Scan(&label, &c.SameRole); err != nil {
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

// DBLabelKind is what a database session's label says it is.
type DBLabelKind int

const (
	DBLabelOther     DBLabelKind = iota // not a wardynd label
	DBLabelServer                       // wardynd/<release>/<replica>, a wardynd server since 0.10.2
	DBLabelTool                         // wardynd-<tool>/<release>, a wardynd subcommand, which serves no request
	DBLabelMalformed                    // starts as a server label but is not one, so its release cannot be read
)

// ParseDBLabel reads a session label by the two shapes wardynd sets (cmd/wardynd/db_label.go). For a server label
// it returns the release and the replica; a label that begins "wardynd/" and does not match is DBLabelMalformed.
func ParseDBLabel(label string) (kind DBLabelKind, release, replica string) {
	if m := serverLabelRE.FindStringSubmatch(label); m != nil {
		return DBLabelServer, m[1], strings.TrimPrefix(label, "wardynd/"+m[1]+"/")
	}
	if toolLabelRE.MatchString(label) {
		return DBLabelTool, "", ""
	}
	if strings.HasPrefix(label, "wardynd/") {
		return DBLabelMalformed, "", ""
	}
	return DBLabelOther, "", ""
}
