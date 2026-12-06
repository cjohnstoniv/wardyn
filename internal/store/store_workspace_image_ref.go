// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"fmt"
)

// WorkspaceImageRefReader is deliberately not part of Store (like RunImageUseReader): the reuse image reclaim
// type-asserts it for its last check before a removal, and falls back to listing every workspace for a store that
// lacks it. PG always has it.
type WorkspaceImageRefReader interface {
	// WorkspaceImageRefUsed reports whether some workspace records ref as its image, reading no workspace row.
	WorkspaceImageRefUsed(ctx context.Context, ref string) (bool, error)
}

var _ WorkspaceImageRefReader = PG{}

func (s PG) WorkspaceImageRefUsed(ctx context.Context, ref string) (bool, error) {
	var used bool
	if err := s.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM workspaces WHERE image_ref = $1)`, ref).Scan(&used); err != nil {
		return false, fmt.Errorf("store: workspace image ref used: %w", err)
	}
	return used, nil
}
