// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/auditsign"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// rotateAuditReceiptKeyMode is `wardynd -rotate-audit-receipt-key`: a maintenance mode that replaces the key
// audit checkpoints are signed with, keeps every old public key so old checkpoints still verify, writes a
// secret.rekey row and exits. It never opens a listener. Every replica must be stopped, for the reason
// rotateGatewayIdentityKeyMode gives.
func rotateAuditReceiptKeyMode(f *bootFlags) error {
	return withRotationStore(f, "-rotate-audit-receipt-key", *f.rotateGatewayIdentityKey, func(ctx context.Context, secrets bootKeyStore, rec audit.Recorder) error {
		return secrets.rotateAuditReceipt(ctx, rec, *f.retirePrevious, time.Now())
	})
}

// rotateAuditReceipt writes the key value that follows the stored one and its audit row. No row is a refusal:
// wardynd makes the key on its first start with signing on, and a rotation is not how a key gets made. A row
// that cannot be read or parsed is a refusal too, and nothing is written over it. With retirePrevious the
// replaced key is marked retired (treated as stolen): wardyn audit verify then fails every checkpoint it signed,
// and history is not re-signed, because that would launder whatever a thief rewrote.
//
// The hybrid key rotates with it (auditsign.RotateWithHybrid): where this build can sign hybrid, a new pair is
// made for the new Ed25519 key, endorsed by the outgoing key (by the new one with retirePrevious), and the
// replaced pair is kept so its checkpoints verify. This is also how an install gets its first pair by rotation.
// The Ed25519 value is stored first: if the hybrid value's write then fails, the stored pair is stale, which
// signs nothing and still verifies, and the next rotation makes a new one; the rekey row is written either way and says the hybrid value was not stored. A hybrid value that cannot be read
// is a refusal, and nothing is written.
func (secrets bootKeyStore) rotateAuditReceipt(ctx context.Context, rec audit.Recorder, retirePrevious bool, now time.Time) error {
	alwaysValid := func([]byte) bool { return true }
	raw, ok, err := loadBootKey(ctx, secrets, secretAuditReceiptKey, alwaysValid)
	if err != nil {
		return fmt.Errorf("refusing to rotate: %w", err)
	}
	if !ok {
		return errors.New("refusing to rotate: this install has no audit receipt key; start wardynd once with audit checkpoints on and it makes one")
	}
	hybridRaw, hok, err := loadBootKey(ctx, secrets, secretAuditReceiptHybridKey, alwaysValid)
	if err != nil {
		return fmt.Errorf("refusing to rotate: %s: %w", secretAuditReceiptHybridKey, err)
	}
	if !hok {
		hybridRaw = nil
	}
	old, err := auditsign.Load(raw)
	if err != nil {
		return fmt.Errorf("refusing to rotate: %w", err)
	}
	next, hybridNext, err := auditsign.RotateWithHybrid(raw, hybridRaw, retirePrevious, now)
	if err != nil {
		return fmt.Errorf("refusing to rotate: %w", err)
	}
	rotated, err := auditsign.Load(next)
	if err != nil {
		return fmt.Errorf("refusing to rotate: %w", err)
	}
	if hybridNext != nil {
		if err := rotated.AttachHybrid(hybridNext); err != nil {
			return fmt.Errorf("refusing to rotate: %w", err)
		}
	}
	if err := secrets.Put(ctx, secretAuditReceiptKey, next); err != nil {
		return fmt.Errorf("store the rotated key: %w", err)
	}
	// The row records the Ed25519 change that is already stored, whether or not the hybrid write below it
	// lands, so a failed hybrid write cannot hide the rotation that did commit.
	var hybridErr error
	if hybridNext != nil {
		hybridErr = secrets.Put(ctx, secretAuditReceiptHybridKey, hybridNext)
	}
	emitAuditReceiptRekey(ctx, rec, now, old, rotated, retirePrevious, hybridNext != nil, hybridErr)
	if hybridErr != nil {
		return fmt.Errorf("the audit receipt key rotated, but its hybrid key was not stored, so checkpoints are Ed25519 only until the next rotation: %w", hybridErr)
	}
	hint := "Start wardynd, then save the public keys again with wardyn audit keys --pinned <the file you saved before> and keep them where wardynd cannot change them."
	if retirePrevious || rotated.HybridKeyID() == "" {
		// No hybrid pair endorsed by the outgoing key vouches for the new key: an Ed25519-only rotation (a FIPS
		// build, or one without ML-DSA) or a retiring one.
		hint = "Start wardynd, then save the public keys again with wardyn audit keys and keep them where wardynd cannot change them. " +
			"wardyn audit keys --pinned refuses this rotation, because no hybrid pair endorsed by the outgoing key vouches for the new key: " +
			"compare the new key's fingerprint below with the file's out of band before you save it."
	}
	slog.Info("wardynd: audit receipt key rotated. "+hint,
		slog.String("kid", rotated.KeyID()),
		slog.String("fingerprint", rotated.PublicKeys()[0].Fingerprint),
		slog.String("hybrid_kid", rotated.HybridKeyID()),
		slog.String("replaced_kid", old.KeyID()),
		slog.Bool("retired_previous", retirePrevious),
	)
	return nil
}

// emitAuditReceiptRekey writes the secret.rekey row for a rotation whose Ed25519 value is stored. The
// hybrid key id is named only when the hybrid value was stored too; "hybrid" says how its write ended
// ("stored" or "not_stored") and is absent when the rotation made no hybrid pair.
func emitAuditReceiptRekey(ctx context.Context, rec audit.Recorder, now time.Time, old, rotated *auditsign.Key, retirePrevious, hybridAttempted bool, hybridErr error) {
	fields := map[string]any{"kid": rotated.KeyID(), "replaced_kid": old.KeyID(), "retired_previous": retirePrevious}
	switch {
	case hybridErr != nil:
		fields["hybrid"] = "not_stored"
	case hybridAttempted:
		fields["hybrid"] = "stored"
	}
	if h := rotated.HybridKeyID(); h != "" && hybridErr == nil {
		fields["hybrid_kid"] = h
	}
	data, _ := json.Marshal(fields)
	ev := types.AuditEvent{
		ID:        uuid.New(),
		Time:      now.UTC(),
		ActorType: types.ActorSystem,
		Actor:     "wardyn/rotate-audit-receipt-key",
		Action:    "secret.rekey",
		Target:    secretAuditReceiptKey,
		Outcome:   "success",
		Data:      json.RawMessage(data),
	}
	if err := rec.Record(ctx, ev); err != nil {
		audit.LogWriteFailure(ctx, ev, err)
	}
}
