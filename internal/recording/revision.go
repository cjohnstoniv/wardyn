// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package recording

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"

	"github.com/jackc/pgx/v5"
)

// RevisionedStore is a Store that names the revision of one run's whole cast, across every part stored for it: a
// fixed-width token that differs whenever any part was written again, by any replica, whatever its length. Only a store
// whose backing storage versions every committed write can promise that; PGStore does (the row's xmin), and FSStore does
// not (a file's inode, size and modification time can recur, and a network filesystem may serve them from a cache), so
// it has none and a caller reads its casts again. JoinedRevision answers ErrNotFound and ErrErased as OpenCast does.
type RevisionedStore interface {
	Store
	JoinedRevision(ctx context.Context, runID string) (string, error)
}

// JoinedRevision is the revision of runID's cast across its parts, in one call to the store. The bool is false for a
// store with no revisions.
func JoinedRevision(ctx context.Context, s Store, runID string) (string, bool, error) {
	rs, ok := s.(RevisionedStore)
	if !ok {
		return "", false, nil
	}
	rev, err := rs.JoinedRevision(ctx, runID)
	return rev, err == nil, err
}

var _ RevisionedStore = (*PGStore)(nil)

// JoinedRevision reads, in one transaction under the run's lock and erasure fence, the xmin of every row stored for the
// run (its bare cast and each part): the id of the transaction that wrote the row's current version, which every
// committed write changes, whichever replica made it and whatever the data's length. Parts the replay would not play are
// counted too, which can only cost a read. The answer is the SHA-256 of the length-prefixed (key, xmin) pairs, in key
// order.
func (s *PGStore) JoinedRevision(ctx context.Context, runID string) (string, error) {
	if err := validKey(runID); err != nil {
		return "", err
	}
	h := sha256.New()
	found := false
	err := s.runTx(ctx, runID, false, func(tx pgx.Tx) error {
		rows, err := tx.Query(ctx, `SELECT cast_key, xmin::text FROM recordings
			WHERE cast_key = $1 OR starts_with(cast_key, $1 || $2) ORDER BY cast_key`, runID, castSep)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var key, xmin string
			if err := rows.Scan(&key, &xmin); err != nil {
				return err
			}
			found = true
			for _, field := range []string{key, xmin} {
				_ = binary.Write(h, binary.BigEndian, uint32(len(field)))
				h.Write([]byte(field))
			}
		}
		return rows.Err()
	})
	if err != nil {
		return "", fmt.Errorf("recording: revision of the cast of %q: %w", runID, err)
	}
	if !found {
		return "", ErrNotFound
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
