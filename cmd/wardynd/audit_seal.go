// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

// audit_seal.go is WARDYN_AUDIT_SEAL: the recorder that seals a row's personal
// fields under the person's own key before the spool, the store or a sink sees
// them (internal/audit's Sealer does the sealing), and the same recorder in
// replay mode on the spool drain, which re-seals the rows that waited under the
// platform pending key. The chain is built before the secret store, which holds
// the subject keys, so the keys are armed late, as maskScope's manifests are.

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/api"
	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/maskmanifest"
	"github.com/cjohnstoniv/wardyn/internal/maskstore"
	"github.com/cjohnstoniv/wardyn/internal/secretmask"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/secretstore/subjectkey"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// secretAuditPendingKey seals the personal fields of a row whose subject key
// could not be had, so the row waits in the spool instead of being dropped or
// written in the clear (32 bytes).
const secretAuditPendingKey = "wardyn-audit-pending-key"

// auditSealMode is WARDYN_AUDIT_SEAL: off, fields, or full (fields, and the
// human actor stored as the person's subject id).
func auditSealMode(f *bootFlags) (audit.SealMode, error) {
	mode, err := audit.ParseSealMode(*f.auditSeal)
	if err != nil {
		return "", fmt.Errorf("refusing to start: %w", err)
	}
	return mode, nil
}

// sealModeOf is the mode validateBootPosture already accepted.
func sealModeOf(f *bootFlags) audit.SealMode {
	mode, _ := audit.ParseSealMode(*f.auditSeal)
	return mode
}

// armSubjectKeyed wires what sits under the secret store's per-subject keys,
// built after the store: the run masking manifests, and the keys of the sealed
// audit fields.
func armSubjectKeyed(ctx context.Context, pool *pgxpool.Pool, secrets secretstore.Store, reg *secretmask.Registry, scope *maskScope, src *auditSealSource, bootKeys bootKeyStore) (*maskmanifest.Manifests, *maskstore.Store, error) {
	m, store, err := buildMaskManifests(ctx, pool, secrets, reg, scope)
	if err != nil {
		return nil, nil, err
	}
	return m, store, armAuditSeal(ctx, src, pool, secrets, bootKeys)
}

// auditSealSource is the sealing state the recorder chain and the spool drain
// share. The Sealer is armed once the secret store exists; until then a row
// that needs sealing is refused rather than written in the clear.
type auditSealSource struct {
	mode   audit.SealMode
	sealer atomic.Pointer[audit.Sealer]
}

func newAuditSealSource(mode audit.SealMode) *auditSealSource { return &auditSealSource{mode: mode} }

func (a *auditSealSource) arm(s *audit.Sealer) {
	if a != nil {
		a.sealer.Store(s)
	}
}

// seals reports whether ev needs the Sealer: it has a personal field to seal,
// or, under full, a human actor, a person target or a sponsor to store as a subject.
func (a *auditSealSource) seals(ev types.AuditEvent) bool {
	if audit.ForgedSubject(ev) {
		return true // in every mode: Seal refuses it, and a reader would render it as a person
	}
	switch a.mode {
	case audit.SealFields:
		return audit.SealsAction(ev.Action)
	case audit.SealFull:
		return audit.SealsAction(ev.Action) || audit.SealsTarget(ev.Action) || audit.SealsSponsor(ev) || (ev.ActorType == types.ActorHuman && ev.Actor != "")
	}
	return false
}

// unsealer is what reads use: the armed Sealer, or nil.
func (a *auditSealSource) unsealer() audit.Unsealer {
	if a == nil {
		return nil
	}
	if s := a.sealer.Load(); s != nil {
		return s
	}
	return nil
}

// actorSubject is api.Config.AuditActorSubject: under full, a human actor the
// database writes past the recorder chain is stored as its subject, as the
// sealing recorder stores one; nil otherwise. Before the Sealer is armed it
// refuses rather than store the name in the clear.
func (a *auditSealSource) actorSubject() func(context.Context, string) (string, error) {
	if a == nil || a.mode != audit.SealFull {
		return nil
	}
	return func(ctx context.Context, principal string) (string, error) {
		s := a.sealer.Load()
		if s == nil {
			return "", errors.New("audit seal: the sealing keys are not available yet")
		}
		return s.ActorSubject(ctx, principal)
	}
}

// sealingRecorder seals a row's personal fields, between maskingRecorder and
// spoolingRecorder, so the row hash, the spool, the store and every sink all
// carry ciphertext. In replay mode (the spool drain's recorder, over the raw
// store recorder) it only re-seals the rows that waited under the pending key.
type sealingRecorder struct {
	inner  audit.Recorder
	src    *auditSealSource
	spool  *api.AuditSpool // where a pending row waits; live mode only
	replay bool
	// resealed takes a pending row once it is re-sealed, and a decision post's row, replay mode only: both
	// skipped the sinks while they waited, so this is where they get them. Nil sends them to inner.
	resealed audit.Recorder
}

var _ audit.Recorder = sealingRecorder{}

func (r sealingRecorder) Record(ctx context.Context, ev types.AuditEvent) error {
	if r.replay {
		return r.record(ctx, ev)
	}
	if r.src == nil || !r.src.seals(ev) {
		return r.inner.Record(ctx, ev)
	}
	sealer := r.src.sealer.Load()
	if sealer == nil {
		slog.WarnContext(ctx, "audit row not recorded", "action", ev.Action, "why", "keys_not_ready")
		return fmt.Errorf("audit seal: %s not recorded: the sealing keys are not available yet and the row has personal fields; it is never written in the clear", ev.Action)
	}
	sealed, pending, err := sealer.Seal(ctx, ev)
	if err != nil {
		slog.WarnContext(ctx, "audit row not recorded", "action", ev.Action, "why", "seal_refused")
		return fmt.Errorf("audit seal: %s not recorded: %w", ev.Action, err)
	}
	if !pending {
		return r.inner.Record(ctx, sealed)
	}
	// A pending row goes to the spool and nowhere else: the store holds fields
	// sealed under their subjects' keys only. The drain re-seals it.
	if r.spool == nil {
		slog.WarnContext(ctx, "audit row not recorded", "action", ev.Action, "why", "no_spool")
		return fmt.Errorf("audit seal: %s not recorded: a subject key could not be had and there is no spool to hold the row", ev.Action)
	}
	slog.WarnContext(ctx, "wardynd: a subject's audit key could not be had; the row is held in the audit spool sealed under the pending key and is re-sealed by the drain",
		slog.String("action", ev.Action))
	if err := r.spool.AppendCtx(ctx, sealed); err != nil {
		return err
	}
	// An error, as spoolingRecorder answers for a spooled row, so no caller reads it as stored.
	return errPendingSpooled{action: ev.Action}
}

// errPendingSpooled is a row held in the spool under the pending key, with no store write attempted. It is
// audit.ErrSpooled to errors.Is, since the drain re-seals and stores it once its subject key can be had.
type errPendingSpooled struct{ action string }

func (e errPendingSpooled) Error() string {
	return "audit: " + e.action + " is held in the spool under the pending key; no store write was attempted"
}

func (errPendingSpooled) Is(target error) bool { return target == audit.ErrSpooled }

func (r sealingRecorder) record(ctx context.Context, ev types.AuditEvent) error {
	if audit.IsPending(ev) {
		var sealer *audit.Sealer
		if r.src != nil {
			sealer = r.src.sealer.Load()
		}
		if sealer == nil {
			return fmt.Errorf("%w: the sealing keys are not available", audit.ErrReplayDeferred)
		}
		var err error
		if ev, err = sealer.Reseal(ctx, ev); err != nil {
			if errors.Is(err, audit.ErrPendingUnopenable) {
				return err
			}
			return fmt.Errorf("%w: %w", audit.ErrReplayDeferred, err)
		}
		if r.resealed != nil {
			return r.resealed.Record(ctx, ev)
		}
	}
	if r.resealed != nil && store.DecisionReplayFrom(ctx) {
		return r.resealed.Record(ctx, ev)
	}
	return r.inner.Record(ctx, ev)
}

// subjectSealKeys adapts the secret store's subject keys to audit.SealKeys: a
// generation is named by its handle, and a destroyed one is audit.ErrKeyErased.
type subjectSealKeys struct{ m *subjectkey.Manager }

func (k subjectSealKeys) Current(ctx context.Context, owner, purpose string) (uuid.UUID, []byte, error) {
	return k.m.CurrentHandle(ctx, owner, purpose)
}

func (k subjectSealKeys) Key(ctx context.Context, purpose string, handle uuid.UUID) ([]byte, error) {
	key, err := k.m.KeyByHandle(ctx, purpose, handle)
	if errors.Is(err, subjectkey.ErrDataLoss) {
		return nil, fmt.Errorf("%w: %w", audit.ErrKeyErased, err)
	}
	return key, err
}

// armAuditSeal gives src its keys: the secret store's subject keys, the person
// directory that resolves aliases, and the pending key. The pending key is
// created when sealing is on; with it off, one that exists is still loaded, so
// rows already waiting in the spool can be re-sealed.
func armAuditSeal(ctx context.Context, src *auditSealSource, pool *pgxpool.Pool, secrets secretstore.Store, bootKeys bootKeyStore) error {
	keys := subjectKeysOf(secrets)
	if keys == nil {
		if src.mode == audit.SealOff {
			return nil
		}
		return errors.New("refusing to start: WARDYN_AUDIT_SEAL is on and the secret store has no per-subject keys to seal under")
	}
	pending, err := loadAuditPendingKey(ctx, bootKeys, src.mode != audit.SealOff)
	if err != nil {
		return err
	}
	src.arm(newAuditSealer(subjectSealKeys{keys}, pool, pending, src.mode == audit.SealFull))
	return nil
}

// newAuditSealer is the Sealer over keys, with aliases resolved through the
// person directory and the pending key (nil: none) held in memory. sealActor
// (WARDYN_AUDIT_SEAL=full) stores a human actor as its subject; reads open a
// subject actor whatever it is, so rows written under full stay readable.
func newAuditSealer(keys audit.SealKeys, pool *pgxpool.Pool, pending []byte, sealActor bool) *audit.Sealer {
	st := store.NewPG(pool)
	return &audit.Sealer{
		Keys:      keys,
		Pending:   func() []byte { return pending },
		Subjects:  st,
		SealActor: sealActor,
		Resolve:   st.PrincipalForName,
		GoneSince: func(ctx context.Context, subject string, since time.Time) (bool, error) {
			return st.SubjectKeyDestroyedSince(ctx, subject, audit.SealPurpose, since)
		},
	}
}

// loadAuditPendingKey returns the pending key; nil when create is false and
// none exists.
func loadAuditPendingKey(ctx context.Context, secrets bootKeyStore, create bool) ([]byte, error) {
	valid := func(b []byte) bool { return len(b) == 32 }
	if !create {
		raw, ok, err := loadBootKey(ctx, secrets, secretAuditPendingKey, valid)
		if err != nil || !ok {
			return nil, err
		}
		return raw, nil
	}
	return loadOrCreateSecret(ctx, secrets, secretAuditPendingKey, valid,
		func() ([]byte, error) {
			key := make([]byte, 32)
			if _, gerr := rand.Read(key); gerr != nil {
				return nil, fmt.Errorf("generate audit pending key: %w", gerr)
			}
			slog.Info("wardynd: generated and persisted the audit pending key")
			return key, nil
		})
}
