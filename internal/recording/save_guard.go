// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package recording

import (
	"context"
	"errors"

	"github.com/jackc/pgx/v5"
)

// SaveGuard is what a save made with WithSaveGuard asks as it commits, while the store holds the run's writes still:
// PGStore inside the save's transaction, under the run's advisory lock (tx is that transaction); FSStore under the run's
// file lock, around its rename (tx is nil; FSStore serves one replica). The control plane keeps a run's recording seal
// this way (internal/api's uploadSeal), so a seal and the parts it covers change in one order on every replica.
type SaveGuard interface {
	// Admit answers whether the save writes its bytes. same reports whether they equal the bytes stored under the
	// save's key now (false when none are); with earlier it also reports true when the stored bytes begin with them,
	// a last line that marks a log cut or so far left out. write false with no error stores nothing and the save
	// succeeds; an error fails the save, which stores nothing.
	Admit(ctx context.Context, tx pgx.Tx, same func(earlier bool) (bool, error)) (write bool, err error)
	// Placed is FSStore's alone: the save's bytes now stand under its key (its rename returned, or its in-place copy
	// wrote them all), outside any transaction. An in-place copy that fails part way leaves the key truncated or partial
	// and is not Placed. An error after it, making them durable or in Written, still fails the save but leaves the
	// bytes. PGStore never calls it: its write goes with its transaction until the commit.
	Placed()
	// Written follows a write Admit allowed, before the save returns: in the same transaction, or after the rename and
	// its directory sync. Its error fails the save; a store that renamed already keeps the bytes.
	Written(ctx context.Context, tx pgx.Tx) error
}

// RunFence is a store that can hold a run's saves off while fn runs: no save of runID is between its guard's Admit and
// the end of its write while fn runs, and none starts one. PGStore runs fn in a transaction that holds the run's
// advisory lock, and hands fn that transaction; FSStore runs it under the run's file lock, with tx nil. The control
// plane opens a run's cast this way before it starts the run's agent (internal/api's unsealRunRecording), so a save
// either commits before the start, or reads the state the start left.
type RunFence interface {
	FenceRun(ctx context.Context, runID string, fn func(tx pgx.Tx) error) error
}

// ErrRunLock is wrapped in the error of a FenceRun, or of a PGStore save, that could not take the run's lock: one
// whose context ended while it waited names this step, not the write after it.
var ErrRunLock = errors.New("recording: lock run")

var (
	_ RunFence = (*PGStore)(nil)
	_ RunFence = (*FSStore)(nil)
)

type saveGuardKey struct{}

// WithSaveGuard returns ctx carrying g for the saves made with it. Only this package's stores ask it.
func WithSaveGuard(ctx context.Context, g SaveGuard) context.Context {
	return context.WithValue(ctx, saveGuardKey{}, g)
}

func saveGuardOf(ctx context.Context) SaveGuard {
	g, _ := ctx.Value(saveGuardKey{}).(SaveGuard)
	return g
}

// SaveReport is what a save made with WithSaveReport wrote over. Replaced: its key held other bytes, which the save
// replaced; PrevBytes is their length and Bytes the new one. PrevBytes is -1 when FSStore found an entry other than a
// regular file under the key (a link, say); the report does not read its length. A save that created its key, found
// the bytes it carries stored already, or stored nothing leaves it unset. Bytes that could not be compared count as
// other bytes, and a stored length that could not be read leaves it unset: the report fails no save. PGStore fills it
// once its transaction has committed; FSStore once its bytes stand under the key (SaveGuard.Placed), so a save that
// fails after that still reports them.
type SaveReport struct {
	Replaced         bool
	PrevBytes, Bytes int64
}

type saveReportKey struct{}

// WithSaveReport returns ctx carrying rep, which PGStore and FSStore fill for the saves made with it.
func WithSaveReport(ctx context.Context, rep *SaveReport) context.Context {
	return context.WithValue(ctx, saveReportKey{}, rep)
}

func saveReportOf(ctx context.Context) *SaveReport {
	rep, _ := ctx.Value(saveReportKey{}).(*SaveReport)
	return rep
}
