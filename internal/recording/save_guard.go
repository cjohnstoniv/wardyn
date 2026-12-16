// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package recording

import (
	"context"

	"github.com/jackc/pgx/v5"
)

// SaveGuard is what a save made with WithSaveGuard asks as it commits, while the store holds the run's writes still:
// PGStore inside the save's transaction, under the run's advisory lock (tx is that transaction); FSStore under the run's
// file lock, around its rename (tx is nil; FSStore serves one replica). The control plane keeps a run's recording seal
// this way (internal/api's uploadSeal), so a seal and the parts it covers change in one order on every replica.
type SaveGuard interface {
	// Admit answers whether the save writes its bytes. same reports whether they equal the bytes stored under the
	// save's key now (false when none are). write false with no error stores nothing and the save succeeds; an error
	// fails the save, which stores nothing.
	Admit(ctx context.Context, tx pgx.Tx, same func() (bool, error)) (write bool, err error)
	// Written follows a write Admit allowed, before the save returns: in the same transaction, or after the rename. Its
	// error fails the save; a store that renamed already keeps the bytes.
	Written(ctx context.Context, tx pgx.Tx) error
}

type saveGuardKey struct{}

// WithSaveGuard returns ctx carrying g for the saves made with it. Only this package's stores ask it.
func WithSaveGuard(ctx context.Context, g SaveGuard) context.Context {
	return context.WithValue(ctx, saveGuardKey{}, g)
}

func saveGuardOf(ctx context.Context) SaveGuard {
	g, _ := ctx.Value(saveGuardKey{}).(SaveGuard)
	return g
}
