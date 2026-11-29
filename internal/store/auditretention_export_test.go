// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// SetAuditCallCommit replaces withDBAuditRow's commit for the length of one test.
func SetAuditCallCommit(f func(context.Context, pgx.Tx) error) (restore func()) {
	prev := auditCallCommit
	auditCallCommit = f
	return func() { auditCallCommit = prev }
}
