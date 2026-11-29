// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Package subjectkey keeps one 32-byte key per (owner, purpose, generation) in
// Postgres (the principal_keys table), each wrapped under its key domain's KEK
// through the kek.KEK seam, so the local key, Vault Transit and Azure Key Vault
// all serve it unchanged. A person's credential rows, the run masking copies
// ('cred') and sealed audit fields ('audit-seal') sit under keys that can be
// destroyed one subject at a time.
//
// The package is always live: it does not read WARDYN_PRINCIPAL_KEYS, which
// governs only whether credential rows are written under these keys.
//
// SECURITY: a revocation is durable and checked on every use. Manager.Key reads
// the generation's destroyed_at each time, so a replica whose cache is warm
// stops decrypting at its next use after Destroy, with no notification, and a
// Postgres that does not answer fails the use. The cache saves the KEK round
// trip, never that check. Clearing a key's bytes on eviction is best effort:
// Go's runtime may already have copied them.
package subjectkey

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/secretstore/kek"
	"github.com/cjohnstoniv/wardyn/internal/secretstore/keydomain"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The purposes a subject key serves; the table's CHECK holds the same two.
const (
	PurposeCred      = "cred"
	PurposeAuditSeal = "audit-seal"
)

// DomainDefault is the deployment's credential KEK: the domain of a subject no
// key-domain assignment names.
const DomainDefault = keydomain.Default

// destroyActor is the audit actor of principal_key.destroyed; the person or
// route that asked for the erase is recorded by its own event.
const destroyActor = "wardyn/subjectkey"

// ErrDataLoss is a use of a generation whose key was destroyed (or whose row is
// gone): what it sealed is unrecoverable. Definitive, never transient.
var ErrDataLoss = errors.New("subject key destroyed: what it sealed is unrecoverable")

// ErrOperatorOwner refuses owner "": the operator namespace holds the boot
// keys, which are never subject keys (compare secretstore.EraseOwner).
var ErrOperatorOwner = errors.New("subjectkey: the operator namespace has no subject key")

// Resolver finds the KEK of a key domain. Writer is the KEK a new generation in
// domain is wrapped under; Reader is the KEK that opens a wrap naming kekID.
// Domain is the domain owner's next generation goes to (keydomain.Service.Domain);
// nil puts every owner in DomainDefault.
type Resolver struct {
	Writer func(domain string) (kek.KEK, error)
	Reader func(domain, kekID string) (kek.KEK, error)
	Domain func(ctx context.Context, owner string) (string, error)
}

// DB is what a Manager needs of its database: a pool, or one connection (the recovery rehearsal reads
// through the single backend it holds).
type DB interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	BeginTx(ctx context.Context, txOptions pgx.TxOptions) (pgx.Tx, error)
}

// Manager reads, creates and destroys subject keys over one pool. Safe for
// concurrent use; its cache is per process.
type Manager struct {
	pool  DB
	keks  Resolver
	cache *cache
	siem  audit.Sink // receives principal_key.destroyed after it commits; nil sends it nowhere
}

// WithSIEM sets the sink a destroy's audit row is sent to once it commits, as the broker does for
// credential.mint: the row is written in the destroy's own transaction, past every recorder chain.
// Call it before the Manager is used.
func (m *Manager) WithSIEM(sink audit.Sink) *Manager {
	m.siem = sink
	return m
}

// New returns a Manager over pool whose keys are wrapped as keks resolves.
func New(pool DB, keks Resolver) *Manager {
	return &Manager{pool: pool, keks: keks, cache: newCache(cacheMax, cacheTTL)}
}

func check(owner, purpose string) error {
	if owner == "" {
		return ErrOperatorOwner
	}
	if purpose != PurposeCred && purpose != PurposeAuditSeal {
		return fmt.Errorf("subjectkey: unknown purpose %q", purpose)
	}
	return nil
}

// unavailable marks a Postgres failure transient to the caller: the use fails,
// and a caller that rides outages on a last-good value may.
func unavailable(op string, err error) error {
	return fmt.Errorf("subjectkey: %s: %w: %w", op, secretstore.ErrUnavailable, err)
}

// createAttempts bounds the read-create-read loop of Current; a lap is lost
// only to another writer's create or a Destroy, so a few is plenty.
const createAttempts = 4

// Current returns the current generation's version and a copy of its key,
// creating generation max+1 first when there is none (a first write, or the
// first after a Destroy) or when the one there is sits in another domain than
// the owner's assignments now name. The caller owns the copy and clears it.
//
// A reassignment applies to the NEXT generation only: the generation it
// replaces is marked superseded and stays readable in its own domain, never
// re-wrapped into the new one, which would hand the new domain's key holder
// the person's whole history.
//
// Nothing is sealed under a generated key until its row is committed and read
// back: the create is INSERT ... ON CONFLICT DO NOTHING against the one-current
// index, and the key returned is always the one read back and unwrapped from
// the winning row, so a concurrent loser discards its own key.
func (m *Manager) Current(ctx context.Context, owner, purpose string) (int, []byte, error) {
	version, _, key, err := m.current(ctx, owner, purpose)
	return version, key, err
}

// CurrentHandle is Current for a caller that names the generation by its
// handle: a random id the generation carries while it lives, which says nothing
// about its owner (a sealed audit field stores it in place of the person).
func (m *Manager) CurrentHandle(ctx context.Context, owner, purpose string) (uuid.UUID, []byte, error) {
	_, handle, key, err := m.current(ctx, owner, purpose)
	return handle, key, err
}

func (m *Manager) current(ctx context.Context, owner, purpose string) (int, uuid.UUID, []byte, error) {
	if err := check(owner, purpose); err != nil {
		return 0, uuid.Nil, nil, err
	}
	domain := DomainDefault
	if m.keks.Domain != nil {
		var err error
		if domain, err = m.keks.Domain(ctx, owner); err != nil {
			return 0, uuid.Nil, nil, fmt.Errorf("subjectkey: the key domain of owner=%q: %w", owner, err)
		}
	}
	for range createAttempts {
		var version int
		var have string
		var handle uuid.UUID
		err := m.pool.QueryRow(ctx,
			`SELECT version, domain, handle FROM principal_keys WHERE owner=$1 AND purpose=$2 AND destroyed_at IS NULL AND superseded_at IS NULL`, owner, purpose).Scan(&version, &have, &handle)
		switch {
		case err == nil && have == domain:
			key, err := m.Key(ctx, owner, purpose, version)
			if errors.Is(err, ErrDataLoss) {
				continue // destroyed since the read: the next lap creates the next generation
			}
			return version, handle, key, err
		case err == nil, errors.Is(err, pgx.ErrNoRows):
			if err := m.create(ctx, owner, purpose, domain); err != nil {
				return 0, uuid.Nil, nil, err
			}
		default:
			return 0, uuid.Nil, nil, unavailable("read the current generation", err)
		}
	}
	return 0, uuid.Nil, nil, fmt.Errorf("subjectkey: no stable generation for (owner=%q, purpose=%q) after %d attempts", owner, purpose, createAttempts)
}

// create inserts generation max+1 of (owner, purpose) in domain, and in the same
// transaction supersedes the current generation of any other domain, unless
// another writer's current row is already there. Either outcome is success; the
// caller re-reads.
func (m *Manager) create(ctx context.Context, owner, purpose, domain string) error {
	var next int
	if err := m.pool.QueryRow(ctx,
		`SELECT COALESCE(max(version), 0) + 1 FROM principal_keys WHERE owner=$1 AND purpose=$2`, owner, purpose).Scan(&next); err != nil {
		return unavailable("read the next generation", err)
	}
	w, err := m.keks.Writer(domain)
	if err != nil {
		return fmt.Errorf("subjectkey: %w", err)
	}
	key := make([]byte, kek.DEKSize)
	defer clear(key)
	if _, err := rand.Read(key); err != nil {
		return fmt.Errorf("subjectkey: draw a key: %w", err)
	}
	wrapped, err := w.Wrap(ctx, key, kek.PrincipalBind(owner, purpose, next, domain))
	if err != nil {
		return fmt.Errorf("subjectkey: wrap generation %d of (owner=%q, purpose=%q) in domain %q: %w", next, owner, purpose, domain, err)
	}
	tx, err := m.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return unavailable("begin a generation", err)
	}
	defer db.Rollback(ctx, tx)
	if _, err := tx.Exec(ctx,
		`UPDATE principal_keys SET superseded_at=now() WHERE owner=$1 AND purpose=$2 AND domain <> $3 AND destroyed_at IS NULL AND superseded_at IS NULL`,
		owner, purpose, domain); err != nil {
		return unavailable("supersede the current generation", err)
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO principal_keys (owner, purpose, version, domain, kek_id, wrapped_key)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (owner, purpose) WHERE destroyed_at IS NULL AND superseded_at IS NULL DO NOTHING`,
		owner, purpose, next, domain, w.ID(), wrapped)
	// The same version taken by another writer is a lost race too: the
	// transaction rolls back, and the next lap reads max again.
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return nil
	}
	if err != nil {
		return unavailable("insert a generation", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return unavailable("commit a generation", err)
	}
	return nil
}

// Key returns a copy of one generation's key, which the caller owns and clears.
// Every call reads the generation's destroyed_at first, cached or not: a set
// value evicts the entry and returns ErrDataLoss, and a Postgres that does not
// answer fails the call (secretstore.ErrUnavailable) rather than serve a key
// that may have been revoked.
func (m *Manager) Key(ctx context.Context, owner, purpose string, version int) ([]byte, error) {
	if err := check(owner, purpose); err != nil {
		return nil, err
	}
	id := keyID{owner, purpose, version}
	key, hit := m.cache.get(id)
	if !hit {
		return m.fill(ctx, id)
	}
	var destroyed bool
	err := m.pool.QueryRow(ctx,
		`SELECT destroyed_at IS NOT NULL FROM principal_keys WHERE owner=$1 AND purpose=$2 AND version=$3`, owner, purpose, version).Scan(&destroyed)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		destroyed = true // a row deleted under a warm cache is a revocation too
	case err != nil:
		clear(key)
		return nil, unavailable("check the generation", err)
	}
	if destroyed {
		clear(key)
		m.cache.evict(id)
		return nil, dataLoss(id)
	}
	return key, nil
}

// KeyByHandle is Key for the generation of purpose that carries handle. A
// handle no generation carries (Destroy clears it, or it was never issued) is
// ErrDataLoss.
func (m *Manager) KeyByHandle(ctx context.Context, purpose string, handle uuid.UUID) ([]byte, error) {
	var owner string
	var version int
	err := m.pool.QueryRow(ctx, `SELECT owner, version FROM principal_keys WHERE handle=$1 AND purpose=$2`, handle, purpose).Scan(&owner, &version)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil, fmt.Errorf("subjectkey: no generation of purpose %q carries handle %s: %w", purpose, handle, ErrDataLoss)
	case err != nil:
		return nil, unavailable("read a handle", err)
	}
	return m.Key(ctx, owner, purpose, version)
}

func dataLoss(id keyID) error {
	return fmt.Errorf("subjectkey: generation %d of (owner=%q, purpose=%q): %w", id.version, id.owner, id.purpose, ErrDataLoss)
}

// fill reads one generation's row, unwraps its key and caches it.
func (m *Manager) fill(ctx context.Context, id keyID) ([]byte, error) {
	var destroyed bool
	var domain, kekID string
	var wrapped []byte
	err := m.pool.QueryRow(ctx,
		`SELECT destroyed_at IS NOT NULL, domain, kek_id, wrapped_key FROM principal_keys WHERE owner=$1 AND purpose=$2 AND version=$3`,
		id.owner, id.purpose, id.version).Scan(&destroyed, &domain, &kekID, &wrapped)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return nil, dataLoss(id)
	case err != nil:
		return nil, unavailable("read the generation", err)
	case destroyed:
		return nil, dataLoss(id)
	}
	k, err := m.keks.Reader(domain, kekID)
	if err != nil {
		// This process cannot reach the key (its own domain or KEK configuration): unavailable to
		// it, not destroyed, so a reader aborts and heals once the configuration is fixed.
		return nil, unavailable(fmt.Sprintf("the KEK of generation %d of (owner=%q, purpose=%q)", id.version, id.owner, id.purpose), err)
	}
	key, err := k.Unwrap(ctx, wrapped, kek.PrincipalBind(id.owner, id.purpose, id.version, domain))
	if err != nil {
		// An outage or a revoked access is not a verdict on the wrap: say what failed, keeping the cause
		// for errors.Is, and leave the "does not unwrap" wording to a key service that answered about it.
		// A service that answered and refused the wrap (a Transit decrypt carries ErrService too) is that
		// verdict, so it is checked first.
		answered := errors.Is(err, kek.ErrRefused) || errors.Is(err, kek.ErrCorrupt)
		if !answered && (errors.Is(err, secretstore.ErrUnavailable) || errors.Is(err, kek.ErrAccess) || errors.Is(err, kek.ErrKeyMissing) || errors.Is(err, kek.ErrService)) {
			return nil, fmt.Errorf("subjectkey: the key service could not unwrap generation %d of (owner=%q, purpose=%q): %w", id.version, id.owner, id.purpose, err)
		}
		return nil, fmt.Errorf("subjectkey: generation %d of (owner=%q, purpose=%q) does not unwrap (moved, forged, corrupted, or its key version retired): %w", id.version, id.owner, id.purpose, err)
	}
	m.cache.put(id, key)
	return key, nil
}

// Reseal moves a data key sealed under generation from of (owner, purpose) into
// the owner's current generation, and returns that generation and the data key
// sealed again (AAD from toAAD(version)). Nothing about either key changes: the
// old generation stays in its domain, unmoved. A nil result with no error means
// from is already current. A destroyed from is ErrDataLoss. The data key is
// opened here and never leaves it, and the value it seals is never opened.
func (m *Manager) Reseal(ctx context.Context, owner, purpose string, from int, sealed, fromAAD []byte, toAAD func(version int) []byte) (int, []byte, error) {
	// from first: Current creates a generation for an owner who has none, and
	// a destroyed from must not leave the erased owner a fresh live key.
	oldKey, err := m.Key(ctx, owner, purpose, from)
	if err != nil {
		return 0, nil, err
	}
	defer clear(oldKey)
	cur, curKey, err := m.Current(ctx, owner, purpose)
	if err != nil {
		return 0, nil, err
	}
	defer clear(curKey)
	if cur == from {
		return cur, nil, nil
	}
	dek, err := kek.Open(oldKey, sealed, fromAAD)
	if err != nil {
		return 0, nil, fmt.Errorf("subjectkey: the data key does not open under generation %d (moved, forged or corrupted): %w", from, err)
	}
	defer clear(dek)
	resealed, err := kek.Seal(curKey, dek, toAAD(cur))
	if err != nil {
		return 0, nil, fmt.Errorf("subjectkey: seal the data key under generation %d: %w", cur, err)
	}
	return cur, resealed, nil
}

// Destroy tombstones every generation of (owner, purpose) in one transaction:
// destroyed_at is set, wrapped_key and handle cleared, and principal_key.destroyed
// written with the owner, purpose and generation numbers, never key material or
// a handle, which would map a sealed audit field back to its owner. Rows are
// never deleted, so a version is never reused and the next write creates
// max+1. It returns the generations this call destroyed (none when the subject
// had no live key, which writes no event but a tombstone generation, so the
// destruction's time is still recorded). The local cache is evicted only after
// the commit; other replicas stop at their next use (Key).
func (m *Manager) Destroy(ctx context.Context, owner, purpose string) ([]int, error) {
	return m.DestroyUnless(ctx, owner, purpose, nil)
}

// DestroyUnless is Destroy with inUse run inside its transaction, after the
// live generations are marked (their row locks held): a non-nil error rolls
// the destruction back and is returned. A writer that share-locked a
// generation before it commits first, so inUse sees that writer's row.
func (m *Manager) DestroyUnless(ctx context.Context, owner, purpose string, inUse func(context.Context, pgx.Tx) error) ([]int, error) {
	if err := check(owner, purpose); err != nil {
		return nil, err
	}
	tx, err := m.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return nil, unavailable("begin destroy", err)
	}
	defer db.Rollback(ctx, tx)
	// A generation already destroyed is tombstoned (the table's CHECK ties
	// wrapped_key to destroyed_at), so only the live one is left to change.
	rows, err := tx.Query(ctx,
		`UPDATE principal_keys SET destroyed_at=now(), wrapped_key=NULL, handle=NULL WHERE owner=$1 AND purpose=$2 AND destroyed_at IS NULL RETURNING version`, owner, purpose)
	if err != nil {
		return nil, unavailable("destroy", err)
	}
	gens, err := pgx.CollectRows(rows, pgx.RowTo[int])
	if err != nil {
		return nil, unavailable("destroy", err)
	}
	slices.Sort(gens)
	if inUse != nil {
		if err := inUse(ctx, tx); err != nil {
			return nil, err
		}
	}
	if len(gens) == 0 {
		// No live key: a tombstone generation still records the destruction, so a write
		// queued for this subject before it (GoneSince) reads as erased, never as a
		// subject to mint a fresh key for.
		if _, err := tx.Exec(ctx, `INSERT INTO principal_keys (owner, purpose, version, domain, kek_id, wrapped_key, destroyed_at, handle)
			VALUES ($1, $2, (SELECT COALESCE(max(version), 0) + 1 FROM principal_keys WHERE owner=$1 AND purpose=$2), '', '', NULL, now(), NULL)`,
			owner, purpose); err != nil {
			return nil, unavailable("tombstone", err)
		}
	}
	var destroyed *types.AuditEvent
	if len(gens) > 0 {
		data, _ := json.Marshal(map[string]any{"owner": owner, "purpose": purpose, "generations": gens})
		ev := types.AuditEvent{
			ID: uuid.New(), Time: time.Now().UTC(), ActorType: types.ActorSystem, Actor: destroyActor,
			Action: "principal_key.destroyed", Target: owner, Outcome: "success", Data: data,
		}
		if err := store.InsertAuditEventTx(ctx, tx, &ev); err != nil {
			return nil, err
		}
		destroyed = &ev
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, unavailable("commit destroy", err)
	}
	if destroyed != nil && m.siem != nil {
		_ = m.siem.Emit(context.WithoutCancel(ctx), *destroyed)
	}
	m.cache.evictSubject(owner, purpose)
	return gens, nil
}
