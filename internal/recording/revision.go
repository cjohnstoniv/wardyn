// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package recording

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"syscall"

	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// RevisionedStore is a Store that names the revision of one stored cast: a token that differs whenever the cast was
// saved again, whatever its length (a replaced file, a re-saved row, by any replica). CastRevision answers ErrNotFound
// and ErrErased as OpenCast does. FSStore and PGStore are; a store that is not has no revision, and nothing can be
// remembered about its casts.
type RevisionedStore interface {
	Store
	CastRevision(ctx context.Context, key string) (string, error)
}

// JoinedRevision is the revision of the parts of runID's cast that OpenJoined plays, in order: it changes when any of
// them is saved again, and when a part is added. The bool is false for a store with no revisions.
func JoinedRevision(ctx context.Context, s Store, runID string) (string, bool, error) {
	rs, ok := s.(RevisionedStore)
	if !ok {
		return "", false, nil
	}
	var all []string
	for n := 1; n <= types.RecordingMaxParts; n++ {
		key := runID
		if n > 1 {
			key = CastKey(runID, PartSuffix(n))
		}
		rev, err := rs.CastRevision(ctx, key)
		if errors.Is(err, ErrNotFound) && n > 1 {
			break
		}
		if err != nil {
			return "", false, err
		}
		all = append(all, rev)
	}
	return strings.Join(all, ","), true, nil
}

var _ RevisionedStore = (*FSStore)(nil)

// CastRevision is the cast file's inode, size and modification time: a save replaces the file by rename, so a new
// revision is a new inode, and the other two tell a reused one apart.
func (s *FSStore) CastRevision(ctx context.Context, key string) (string, error) {
	f, lock, err := s.openCast(ctx, key)
	if lock != nil {
		defer lock.Close()
	}
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	var ino uint64
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		ino = uint64(st.Ino) //nolint:unconvert // its type differs between platforms
	}
	return fmt.Sprintf("%d:%d:%d", ino, info.Size(), info.ModTime().UnixNano()), nil
}

var _ RevisionedStore = (*PGStore)(nil)

// CastRevision is the row's updated_at, which every save sets from the database's clock, whichever replica saves.
func (s *PGStore) CastRevision(ctx context.Context, key string) (string, error) {
	if err := validKey(key); err != nil {
		return "", err
	}
	var rev string
	err := s.runTx(ctx, key, false, func(tx pgx.Tx) error {
		return tx.QueryRow(ctx, `SELECT updated_at::text FROM recordings WHERE cast_key = $1`, key).Scan(&rev)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("recording: revision of cast %q: %w", key, err)
	}
	return rev, nil
}
