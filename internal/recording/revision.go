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

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// RevisionedStore is a Store that names the revision of one run's whole cast, across every part stored for it: a
// fixed-width token that differs whenever any part was written again, by any replica, whatever its length. Only a store
// whose backing storage versions every committed write can promise that; PGStore does (the row's xmin), and FSStore does
// not (a file's inode, size and modification time can recur, and a network filesystem may serve them from a cache), so
// it has none and a caller reads its casts again. JoinedRevision answers ErrNotFound when the run's bare cast is absent
// (parts alone are never played, so they have no revision) and ErrErased as OpenCast does.
//
// A revision is not a version number: xmin is a 32-bit transaction id that can recur after a wraparound, so an equal
// revision means "unchanged" with that qualification, and a caller that keeps one must let it expire.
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
// run under exactly the keys OpenJoined plays (its bare cast and parts 2 to types.RecordingMaxParts, looked up by key
// equality so the primary key's index answers, whatever the database's collation): the id of the transaction that
// wrote the row's current version, which every committed write changes, whichever replica made it and whatever the
// data's length. A part past a gap is counted too, which can only cost a read. The answer is the SHA-256 of the
// length-prefixed (key, xmin) pairs, in key order, and ErrNotFound when the bare cast is absent.
func (s *PGStore) JoinedRevision(ctx context.Context, runID string) (string, error) {
	if err := validKey(runID); err != nil {
		return "", err
	}
	h := sha256.New()
	found := false
	err := s.runTx(ctx, runID, false, func(tx pgx.Tx) error {
		keys := make([]string, 0, types.RecordingMaxParts)
		keys = append(keys, runID)
		for n := 2; n <= types.RecordingMaxParts; n++ {
			keys = append(keys, CastKey(runID, PartSuffix(n)))
		}
		rows, err := tx.Query(ctx, `SELECT cast_key, xmin::text FROM recordings WHERE cast_key = ANY($1::text[]) ORDER BY cast_key`, keys)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var key, xmin string
			if err := rows.Scan(&key, &xmin); err != nil {
				return err
			}
			found = found || key == runID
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
