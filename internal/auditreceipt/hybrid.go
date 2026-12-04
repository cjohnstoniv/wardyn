// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package auditreceipt

import (
	"bytes"
	"crypto/ed25519"
	"crypto/mldsa"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Hybrid keys pair an Ed25519 key with an ML-DSA-87 key (crypto/mldsa, FIPS 204). A layout 3 checkpoint is
// signed by both halves over the same bytes, and verifies only when both signatures do.

// HybridFingerprint is the full sha256 hex of a hybrid key's canonical pair: the algorithm set, a zero byte, the
// raw 32-byte Ed25519 key and the raw ML-DSA-87 key. Both keys have fixed sizes, so the encoding is unambiguous.
func HybridFingerprint(ed, ml []byte) string {
	h := sha256.New()
	h.Write([]byte(AlgHybrid))
	h.Write([]byte{0})
	h.Write(ed)
	h.Write(ml)
	return hex.EncodeToString(h.Sum(nil))
}

// HybridKeyID is a hybrid key's kid: the first 32 hex characters of HybridFingerprint. It never equals the
// Ed25519 half's own KeyID, so a statement names which of the two it was signed under.
func HybridKeyID(ed, ml []byte) string { return HybridFingerprint(ed, ml)[:32] }

// VerifyMLDSA87 reports whether sig is a valid ML-DSA-87 signature over msg by the raw public key pub, with
// the empty context. It is false wherever ML-DSA is unavailable (a FIPS 140-3 module v1.0.0 build).
func VerifyMLDSA87(pub, msg, sig []byte) bool {
	pk, err := mldsa.NewPublicKey(mldsa.MLDSA87(), pub)
	if err != nil {
		return false
	}
	return mldsa.Verify(pk, msg, sig, nil) == nil
}

// EndorsementFormat names the endorsement layout.
const EndorsementFormat = "wardyn-audit-key-endorsement/1"

// Endorsement is what an Ed25519 checkpoint key signs to introduce a hybrid key: the outgoing pinned key
// vouches for the new pair, so a verifier holding an older key file can accept it offline (CheckKeysExtend).
// Its bytes are Bytes(), checked like a statement's.
type Endorsement struct {
	Format string `json:"format"`
	// Kid and Fingerprint are the endorsed hybrid key's (HybridKeyID, HybridFingerprint).
	Kid         string `json:"kid"`
	AlgSet      string `json:"alg_set"`
	Fingerprint string `json:"fingerprint"`
	// EndorsedBy is the kid of the Ed25519 key that signs this endorsement.
	EndorsedBy string `json:"endorsed_by"`
	EndorsedAt string `json:"endorsed_at"`
}

// Bytes is the endorsement's one encoding.
func (e Endorsement) Bytes() []byte {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(e) // strings only: it cannot fail
	return bytes.TrimSuffix(buf.Bytes(), []byte("\n"))
}

// ParseEndorsement reads an endorsement's exact text and refuses anything but its one encoding.
func ParseEndorsement(text string) (Endorsement, error) {
	dec := json.NewDecoder(strings.NewReader(text))
	dec.DisallowUnknownFields()
	var e Endorsement
	if err := dec.Decode(&e); err != nil {
		return Endorsement{}, fmt.Errorf("endorsement: %w", err)
	}
	switch {
	case e.Format != EndorsementFormat:
		return Endorsement{}, fmt.Errorf("endorsement: format %q, want %q", e.Format, EndorsementFormat)
	case string(e.Bytes()) != text:
		return Endorsement{}, errors.New("endorsement: not in its canonical encoding")
	case e.AlgSet != AlgHybrid:
		return Endorsement{}, fmt.Errorf("endorsement: alg_set %q, want %q", e.AlgSet, AlgHybrid)
	case !isLowerHex(e.Kid, 32) || !isLowerHex(e.EndorsedBy, 32) || !isLowerHex(e.Fingerprint, 64):
		return Endorsement{}, errors.New("endorsement: kid, endorsed_by or fingerprint is not lower-case hex of its length")
	}
	if _, err := time.Parse(time.RFC3339Nano, e.EndorsedAt); err != nil {
		return Endorsement{}, fmt.Errorf("endorsement: endorsed_at: %w", err)
	}
	return e, nil
}

// checkKeyShape reports why k is not the key its kid names, or nil.
func checkKeyShape(k PublicKey, format string) error {
	switch k.Alg() {
	case AlgEd25519:
		if len(k.PublicKey) != ed25519.PublicKeySize || KeyID(k.PublicKey) != k.Kid || len(k.PublicKeyMLDSA) != 0 {
			return fmt.Errorf("pinned key %q is not the Ed25519 key its kid names", k.Kid)
		}
	case AlgHybrid:
		if format == KeysFormat {
			return fmt.Errorf("pinned key %q is a hybrid key in a %q file, which holds Ed25519 keys only", k.Kid, KeysFormat)
		}
		if len(k.PublicKey) != ed25519.PublicKeySize || len(k.PublicKeyMLDSA) != mldsa.MLDSA87PublicKeySize ||
			HybridKeyID(k.PublicKey, k.PublicKeyMLDSA) != k.Kid {
			return fmt.Errorf("pinned key %q is not the hybrid key its kid names", k.Kid)
		}
	default:
		return fmt.Errorf("pinned key %q names algorithm set %q, which is not read", k.Kid, k.AlgSet)
	}
	return nil
}

// checkEndorsement reports why hybrid key k's endorsement does not hold, or nil: its text must name k, and its
// signature verify with the Ed25519 key it names as endorser, from signers. An unretired hybrid key endorsed by
// a retired key is refused: the endorser is treated as stolen.
func checkEndorsement(k PublicKey, signers map[string]PublicKey) error {
	e, err := ParseEndorsement(k.Endorsement)
	if err != nil {
		return fmt.Errorf("hybrid key %q: %w", k.Kid, err)
	}
	if e.Kid != k.Kid || e.Fingerprint != HybridFingerprint(k.PublicKey, k.PublicKeyMLDSA) {
		return fmt.Errorf("hybrid key %q: its endorsement names another key", k.Kid)
	}
	by, ok := signers[e.EndorsedBy]
	switch {
	case !ok || by.Alg() != AlgEd25519:
		return fmt.Errorf("hybrid key %q: endorser %s is not a pinned Ed25519 key", k.Kid, e.EndorsedBy)
	case by.Retired && !k.Retired:
		return fmt.Errorf("hybrid key %q: endorser %s is retired (treated as possibly stolen)", k.Kid, e.EndorsedBy)
	case !ed25519.Verify(by.PublicKey, []byte(k.Endorsement), k.EndorsementSignature):
		return fmt.Errorf("hybrid key %q: the endorsement signature does not verify with %s", k.Kid, e.EndorsedBy)
	}
	return nil
}

// KeysFile is the key file for keys: keys/1 while every key is Ed25519, so a verifier from before keys/2 still
// reads it, and keys/2, every entry naming its algorithm set, once any key is hybrid.
func KeysFile(keys []PublicKey) Keys {
	hybrid := false
	for _, k := range keys {
		hybrid = hybrid || k.Alg() == AlgHybrid
	}
	out := Keys{Format: KeysFormat, Keys: make([]PublicKey, len(keys))}
	if hybrid {
		out.Format = KeysFormatHybrid
	}
	for i, k := range keys {
		if hybrid {
			k.AlgSet = k.Alg()
		} else {
			k.AlgSet = ""
		}
		out.Keys[i] = k
	}
	return out
}

// CheckKeysExtend checks a newly fetched key file against the one pinned before, offline: every pinned kid is
// still listed with the same key and is not un-retired, and every new kid is either a hybrid key endorsed by a
// pinned Ed25519 key, or the Ed25519 half of such a key. A new kid with neither is a key the pinned file cannot
// vouch for (a rotation that retired its predecessor, or a forged file): re-pin it out of band. It returns
// every problem found.
func CheckKeysExtend(pinned, fetched Keys) []string {
	var problems []string
	old := map[string]PublicKey{}
	for _, k := range pinned.Keys {
		old[k.Kid] = k
	}
	got := map[string]PublicKey{}
	for _, k := range fetched.Keys {
		if err := checkKeyShape(k, fetched.Format); err != nil {
			problems = append(problems, err.Error())
			continue
		}
		got[k.Kid] = k
	}
	for kid, o := range old {
		n, ok := got[kid]
		switch {
		case !ok:
			problems = append(problems, fmt.Sprintf("pinned key %s is missing from the fetched file", kid))
		case !bytes.Equal(n.PublicKey, o.PublicKey) || !bytes.Equal(n.PublicKeyMLDSA, o.PublicKeyMLDSA) || n.Alg() != o.Alg():
			problems = append(problems, fmt.Sprintf("pinned key %s has another public key in the fetched file", kid))
		case o.Retired && !n.Retired:
			problems = append(problems, fmt.Sprintf("pinned key %s is retired, and the fetched file un-retires it", kid))
		}
	}
	vouched := map[string]bool{}
	for kid, n := range got {
		if _, pinnedBefore := old[kid]; pinnedBefore || n.Alg() != AlgHybrid {
			continue
		}
		if err := checkEndorsement(n, old); err != nil {
			problems = append(problems, err.Error())
			continue
		}
		vouched[kid], vouched[KeyID(n.PublicKey)] = true, true
	}
	for kid, n := range got {
		if _, pinnedBefore := old[kid]; !pinnedBefore && !vouched[kid] && n.Alg() == AlgEd25519 {
			problems = append(problems, fmt.Sprintf("new Ed25519 key %s is not the half of a hybrid key a pinned key endorsed", kid))
		}
	}
	slices.Sort(problems)
	return problems
}
