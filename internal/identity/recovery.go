// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package identity

import (
	"context"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/secretstore/kek"
)

// RecoveryVerifier is the optional half of a Provider that lets a run token which expired while the control plane was
// unreachable be presented once more, to the recovery door only. A Provider without it recovers nothing.
type RecoveryVerifier interface {
	// VerifyExpired authenticates token as Verify does, except that it requires the token to have EXPIRED: signature and
	// audience valid, and now at or after its expiry. An unexpired token is refused with ErrNotExpired, so the caller
	// sends it to renew. A revoked token is refused with *RevokedTokenError. A revocation store that cannot be read is
	// an ordinary error, not a revocation: the door answers it as retryable, and no token is issued either way.
	// A token that expired more than oldest ago is refused with ErrTokenTooOld before the revocation store is read,
	// so a holder of an old token costs nothing past the signature check.
	VerifyExpired(ctx context.Context, token, expectedAudience string, oldest time.Duration) (*Claims, error)
}

// ErrNotExpired is VerifyExpired's refusal of a token that is still valid.
var ErrNotExpired = errors.New("identity: the token has not expired")

// ErrTokenTooOld is VerifyExpired's refusal of a token that expired longer ago than the caller recovers.
var ErrTokenTooOld = errors.New("identity: the token expired too long ago to recover")

// RecoveryKeyHeader carries a proxy's recovery key on its recover asks: RecoveryKeySize random bytes, base64url without
// padding, that the proxy draws once at start and keeps in memory only. The recover door seals the token it hands out
// under that key (SealRecovery), so a proxy whose answer was lost can take the same token back by asking again with
// the same expired token and key; a party holding only the expired token gets nothing from the seal.
const RecoveryKeyHeader = "X-Wardyn-Recovery-Key"

// RecoveryKeySize is a recovery key's length in bytes.
const RecoveryKeySize = 32

// recoverySealInfo is the HKDF info that turns a recovery key into its seal key, and the seal's AAD domain label.
const recoverySealInfo = "wardyn/token-recovery-seal/v1"

// NewRecoveryKey draws a recovery key and encodes it for RecoveryKeyHeader.
func NewRecoveryKey() string {
	key := make([]byte, RecoveryKeySize)
	_, _ = rand.Read(key) // crypto/rand.Read never fails: it crashes the program rather than return short
	return base64.RawURLEncoding.EncodeToString(key)
}

// ParseRecoveryKey decodes a RecoveryKeyHeader value; ok is false for anything but RecoveryKeySize bytes.
func ParseRecoveryKey(v string) (key []byte, ok bool) {
	key, err := base64.RawURLEncoding.DecodeString(v)
	if err != nil || len(key) != RecoveryKeySize {
		return nil, false
	}
	return key, true
}

// recoverySeal is the seal key and the AAD for one recovery: run, the presented (expired) jti and the successor jti.
func recoverySeal(key []byte, runID uuid.UUID, presented, successor string) (sealKey, aad []byte, err error) {
	sealKey, err = hkdf.Key(sha256.New, key, nil, recoverySealInfo, kek.DEKSize)
	if err != nil {
		return nil, nil, err
	}
	return sealKey, kek.Encode(recoverySealInfo, runID.String(), presented, successor), nil
}

// SealRecovery seals answer, the recover door's 200 body, for the proxy holding key: it opens only with the same key,
// run, presented jti and successor jti, so it stops opening once the run's token moves past the successor.
func SealRecovery(key []byte, runID uuid.UUID, presented, successor string, answer []byte) ([]byte, error) {
	sealKey, aad, err := recoverySeal(key, runID, presented, successor)
	if err != nil {
		return nil, err
	}
	return kek.Seal(sealKey, answer, aad)
}

// OpenRecovery reverses SealRecovery; any mismatch is one error that carries nothing of the input.
func OpenRecovery(key, sealed []byte, runID uuid.UUID, presented, successor string) ([]byte, error) {
	sealKey, aad, err := recoverySeal(key, runID, presented, successor)
	if err != nil {
		return nil, err
	}
	return kek.Open(sealKey, sealed, aad)
}
