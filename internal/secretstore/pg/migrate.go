// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package pg

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
)

// MigrateLocal is the -migrate-secrets target that seals rows locally.
const MigrateLocal = "local"

// MigrateResult is what Migrate did.
type MigrateResult struct {
	// Moved is how many rows moved.
	Moved int
	// SoftDeleted is how many old external copies the store deleted but did
	// not purge (azurekv, purge withheld or failed): the organisation can
	// still recover them, and -reconcile lists them.
	SoftDeleted int
}

// Migrate moves every row not already at target ("local", or the configured
// external store's name), one row per transaction (design §2.3a.9). For each
// row it reads the value through its current location, writes it to the
// target, flips the row, and removes the old copy. onRead is called once per
// value read, for the audit.
//
// Safe while a daemon serves: prepared material is revalidated under the
// row's lock. A changed row is retried, a deleted or already-moved row skipped,
// and an external write refuses to overwrite a value already at the target path. Idempotent and resumable: it
// aborts on the first row it can't move, naming it, with every earlier row
// committed.
func (s *Store) Migrate(ctx context.Context, target string, onRead func(owner, name string)) (MigrateResult, error) {
	var res MigrateResult
	if target == MigrateLocal && s.kek == nil && !s.serviceWrites {
		return res, fmt.Errorf("pg secretstore: migrating to local needs WARDYN_AGE_KEY or a WARDYN_KEK key service (transit, azurekv or awskms)")
	}
	if target != MigrateLocal && !s.reachable(target) {
		return res, fmt.Errorf("pg secretstore: migration target %q is not configured", target)
	}
	rows, err := s.pool.Query(ctx, `SELECT owned_by, name, enc_version, kek_id FROM secrets ORDER BY owned_by, name`)
	if err != nil {
		return res, fmt.Errorf("pg secretstore: migrate select: %w", err)
	}
	all, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (envelope, error) {
		var e envelope
		err := r.Scan(&e.ownedBy, &e.name, &e.version, &e.kekID)
		return e, err
	})
	if err != nil {
		return res, fmt.Errorf("pg secretstore: migrate scan: %w", err)
	}
	for _, e := range all {
		if s.atTarget(target, e) {
			continue
		}
		ok, soft, err := s.migrateRow(ctx, target, e.ownedBy, e.name, onRead)
		if err != nil {
			return res, fmt.Errorf("pg secretstore: migration to %s ABORTED at %s after moving %d rows (each moved row is committed; fix this row and re-run): %w",
				target, rowRef(e.ownedBy, e.name), res.Moved, err)
		}
		if ok {
			res.Moved++
		}
		if soft {
			res.SoftDeleted++
		}
	}
	return res, nil
}

func (s *Store) atTarget(target string, e envelope) bool {
	if target == MigrateLocal {
		// Any local row: moving between local keys is -rewrap's, not this.
		return e.version == encVersion || e.version == pkVersion
	}
	store, _ := splitRef(e.kekID)
	return e.version == extVersion && store == target
}

// Key and value reads precede the connection hold. The session lock protects
// reusable external objects, while a full locked snapshot comparison protects
// the row from local writers, erasure, expiry and another migration.
func (s *Store) migrateRow(ctx context.Context, target, owner, name string, onRead func(owner, name string)) (bool, bool, error) {
	ctx, cancel := s.bounded(ctx)
	defer cancel()
	for {
		e, err := readRowSnapshot(ctx, s.pool, owner, name, false)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && s.atTarget(target, e.envelope)) {
			return false, false, nil
		}
		if err != nil {
			return false, false, err
		}
		after, err := s.prepareMigration(ctx, target, e, onRead)
		if errors.Is(err, secretstore.ErrVersionGone) {
			// A save or a rollover may have replaced the version this pass
			// read the row for: take the row again if it changed or was
			// deleted (the next read then finds no row and skips it).
			if again, rerr := readRowSnapshot(ctx, s.pool, owner, name, false); errors.Is(rerr, pgx.ErrNoRows) || (rerr == nil && again.revision != e.revision) {
				continue
			}
		}
		if err != nil {
			return false, false, err
		}
		loc, err := s.commitMigration(ctx, target, e, after)
		clear(after.ct)
		// A store that records versions removes nothing by name here. After a
		// known rollback commitMigration has already disabled the new version
		// and its duplicates, so no row reads the new name and `wardynd
		// -reconcile` lists it. After an unknown commit it disabled nothing,
		// because the row may name the new version.
		if _, versioned := s.ext.(secretstore.Versioned); err != nil && loc != "" && !versioned {
			// Commit may have reached the server despite a lost reply. The
			// locked cleanup leaves any object the current row still names.
			if _, _, derr := s.removeOldExternal(context.WithoutCancel(ctx), owner, name, target, loc); derr != nil {
				return false, false, fmt.Errorf("%w; the value written to %s could not be removed again (%v) — `wardynd -reconcile` lists it", err, target, derr)
			}
		}
		if errors.Is(err, secretstore.ErrRevisionChanged) {
			continue
		}
		if err != nil || target != MigrateLocal {
			return err == nil, false, err
		}
		store, old := splitRef(e.kekID)
		_, soft, err := s.removeOldExternal(ctx, owner, name, store, old)
		if err != nil {
			return false, false, fmt.Errorf("the row now holds the value locally, but its old copy in %s was not removed: %w — remove it there (`wardynd -reconcile` lists it)", store, err)
		}
		return true, soft, nil
	}
}

func (s *Store) prepareMigration(ctx context.Context, target string, e rowSnapshot, onRead func(owner, name string)) (sealedRow, error) {
	if e.version == 0 {
		return sealedRow{}, fmt.Errorf("is a pre-envelope (v0) row — boot this wardynd once to convert it, then re-run")
	}
	plain, err := s.open(ctx, e.envelope)
	if err != nil {
		return sealedRow{}, err
	}
	onRead(e.ownedBy, e.name)
	if target != MigrateLocal {
		return sealedRow{version: extVersion, ct: plain}, nil
	}
	defer clear(plain)
	return s.sealRow(ctx, e.ownedBy, e.name, plain)
}

func (s *Store) commitMigration(ctx context.Context, target string, before rowSnapshot, after sealedRow) (string, error) {
	conn, release, err := s.lockExternalRow(ctx, before.ownedBy, before.name)
	if err != nil {
		return "", err
	}
	defer release()
	cur, err := readRowSnapshot(ctx, conn, before.ownedBy, before.name, false)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && cur.revision != before.revision) {
		return "", secretstore.ErrRevisionChanged
	}
	if err != nil {
		return "", err
	}
	var loc string
	var written secretstore.Written
	vs, versioned := s.ext.(secretstore.Versioned)
	if target != MigrateLocal && versioned {
		written, err = vs.PutVersion(ctx, before.ownedBy, before.name, "", after.ct, true)
		if err != nil {
			return "", fmt.Errorf("write to %s: %w", target, err)
		}
		var pin string
		loc, pin = secretstore.SplitVersion(written.Ref)
		if pin == "" {
			return "", fmt.Errorf("write to %s: it returned a ref with no version (%q), so the row was not moved", target, written.Ref)
		}
		after = sealedRow{version: extVersion, kekID: target + ":" + loc, pin: pin}
	} else if target != MigrateLocal {
		loc, err = s.ext.Put(ctx, before.ownedBy, before.name, "", after.ct, true)
		if err != nil {
			return "", fmt.Errorf("write to %s: %w", target, err)
		}
		if _, pin := secretstore.SplitVersion(loc); pin != "" {
			return loc, fmt.Errorf("write to %s: it returned a ref that names a version (%q), which a store that does not pin versions cannot do, so the row was not moved", target, loc)
		}
		after = sealedRow{version: extVersion, kekID: target + ":" + loc}
	}
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		s.disableAfterMigration(ctx, before, written, after.pin, true)
		return loc, err
	}
	defer db.Rollback(ctx, tx)
	if err := replaceSnapshot(ctx, tx, before, after); err != nil {
		// A known rollback: this save's own version is read by no row. End the
		// transaction first, so its row locks are not held across the vault
		// calls; the session lock on conn stays until commitMigration returns.
		db.Rollback(ctx, tx)
		s.disableAfterMigration(ctx, before, written, after.pin, true)
		return loc, err
	}
	if err := tx.Commit(ctx); err != nil {
		// Unknown: the row may name the new version, so nothing is touched.
		return loc, fmt.Errorf("this row's own commit: %w, so the row may have moved: %w", ErrCommitOutcomeUnknown, err)
	}
	s.disableAfterMigration(ctx, before, written, after.pin, false)
	return loc, nil
}

// disableAfterMigration disables, in a store that records versions, the
// versions of a migration's own write that no row reads: the duplicates of a
// retried write once the row moved, and the write itself (with its duplicates)
// when the row did not. It takes no lock and does nothing for a store that does
// not record versions. A failure is logged: the versions are read by no row.
func (s *Store) disableAfterMigration(ctx context.Context, before rowSnapshot, w secretstore.Written, pin string, rolledBack bool) {
	vs, ok := s.ext.(secretstore.Versioned)
	if !ok || pin == "" {
		return
	}
	set := append([]string(nil), w.Extra...)
	if rolledBack {
		set = append([]string{pin}, set...)
	}
	if len(set) == 0 {
		return
	}
	dctx, cancel := s.bounded(context.WithoutCancel(ctx))
	defer cancel()
	if err := vs.Disable(dctx, before.ownedBy, before.name, w.Ref, set); err != nil {
		slog.Warn("pg secretstore: versions a migration wrote and no row reads were not disabled; a later save to the same Key Vault name retries them",
			slog.String("secret", rowRef(before.ownedBy, before.name)), slog.String("store", s.ext.Name()), slog.Any("err", err))
	}
}

// Delete only while the row's session lock excludes external writers. A
// replacement may reuse the very object we intended to remove, so recheck it:
// named reports the row names it, and nothing was removed.
func (s *Store) removeOldExternal(ctx context.Context, owner, name, store, loc string) (named, soft bool, err error) {
	ctx, cancel := s.bounded(ctx)
	defer cancel()
	conn, release, err := s.lockExternalRow(ctx, owner, name)
	if err != nil {
		return false, false, err
	}
	defer release()
	var version int16
	var kekID string
	err = conn.QueryRow(ctx, `SELECT enc_version, kek_id FROM secrets WHERE owned_by=$1 AND name=$2`, owner, name).Scan(&version, &kekID)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, false, fmt.Errorf("lock: %w", err)
	}
	if err == nil && version == extVersion {
		if curStore, curLoc := splitRef(kekID); curStore == store && s.canonicalObject(owner, name, curLoc) == s.canonicalObject(owner, name, loc) {
			return true, false, nil
		}
	}
	dctx, rep := secretstore.WithDeleteReport(ctx)
	if err := s.ext.Delete(dctx, owner, name, loc); err != nil {
		return false, false, err
	}
	return false, rep.Store != "" && !rep.Purged, nil
}

// canonicalObject is the object the store derives for (owner, name) from ref,
// so two spellings of one object (Key Vault's explicit default port) compare
// equal, as namedUnderLock does. A store that derives the object from the row
// alone (Vault) gives the same object for every ref, so the recheck then skips
// whenever the row is still that store's pointer. A ref the store refuses
// compares as written.
func (s *Store) canonicalObject(owner, name, ref string) string {
	if want, err := s.ext.Ref(owner, name, ref); err == nil {
		return secretstore.RefObject(want)
	}
	return secretstore.RefObject(ref)
}

// flipRow rewrites one locked row to its new location. The caller commits.
func flipRow(ctx context.Context, tx pgx.Tx, owner, name string, version int16, kekID string, wrapped, ct []byte, pin string) error {
	if wrapped == nil {
		wrapped, ct = []byte{}, []byte{}
	}
	if _, err := tx.Exec(ctx,
		`UPDATE secrets SET enc_version=$3, kek_id=$4, wrapped_dek=$5, ciphertext=$6, pinned_version=NULLIF($7, ''), updated_at=now() WHERE owned_by=$1 AND name=$2`,
		owner, name, version, kekID, wrapped, ct, pin,
	); err != nil {
		return fmt.Errorf("update: %w", err)
	}
	return nil
}
