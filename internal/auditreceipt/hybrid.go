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
	// EndorsedByHybrid is the kid of the endorser's own hybrid pair, which also signs these bytes with its
	// ML-DSA-87 half; absent when the endorser has no pair (its first pair, or an Ed25519-only install).
	EndorsedByHybrid string `json:"endorsed_by_hybrid,omitempty"`
	EndorsedAt       string `json:"endorsed_at"`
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
	case !isLowerHex(e.Kid, 32) || !isLowerHex(e.EndorsedBy, 32) || !isLowerHex(e.Fingerprint, 64) ||
		(e.EndorsedByHybrid != "" && !isLowerHex(e.EndorsedByHybrid, 32)):
		return Endorsement{}, errors.New("endorsement: kid, endorsed_by, endorsed_by_hybrid or fingerprint is not lower-case hex of its length")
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
// a retired key is refused: the endorser is treated as stolen. When signers also hold a hybrid pair of that
// endorser, the endorsement must carry that pair's ML-DSA-87 signature too (checkEndorsementMLDSA).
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
	return checkEndorsementMLDSA(k, e, by, signers)
}

// checkEndorsementMLDSA: an endorser that already has a hybrid pair in signers endorses with both halves, so a
// forger of its Ed25519 key alone cannot introduce a pair of their own. The endorsement must name one of the
// endorser's pairs (never k itself) as endorsed_by_hybrid, and that pair's ML-DSA-87 signature over the same
// bytes must verify. With no such pair in signers there is no ML-DSA key to hold it to, and only the Ed25519
// signature counts. Where ML-DSA is unavailable the check fails closed.
func checkEndorsementMLDSA(k PublicKey, e Endorsement, by PublicKey, signers map[string]PublicKey) error {
	isPair := func(h PublicKey) bool {
		return h.Kid != k.Kid && h.Alg() == AlgHybrid && bytes.Equal(h.PublicKey, by.PublicKey)
	}
	paired := false
	for _, h := range signers {
		paired = paired || isPair(h)
	}
	if !paired {
		return nil
	}
	h, ok := signers[e.EndorsedByHybrid]
	switch {
	case !ok || !isPair(h):
		return fmt.Errorf("hybrid key %q: endorser %s has a pinned hybrid pair, and the endorsement is not signed by it", k.Kid, e.EndorsedBy)
	case !VerifyMLDSA87(h.PublicKeyMLDSA, []byte(k.Endorsement), k.EndorsementSignatureMLDSA):
		return fmt.Errorf("hybrid key %q: the endorsement's ML-DSA-87 signature does not verify with %s", k.Kid, e.EndorsedByHybrid)
	}
	return nil
}

// checkAnchored is CheckKeysExtend's rule for a new hybrid key k once the pinned file holds any hybrid pair,
// retired or not: whatever its Ed25519 endorser, k's endorsement must name an unretired pinned pair as
// endorsed_by_hybrid and carry its ML-DSA-87 signature. Otherwise any pinned Ed25519 key that never had a pair
// (one replaced before hybrid keys, which a key file keeps) could introduce a pair with an Ed25519 signature
// alone, at once or after a fetch that only retires the pinned pairs, which needs no signature. With every
// pinned pair retired no pair can sign, so the new key is refused: re-pin it out of band, as after
// -retire-previous. Only a pinned file holding no pair at all accepts an Ed25519 endorsement alone.
func checkAnchored(k PublicKey, pinned map[string]PublicKey) error {
	anchored := false
	for _, p := range pinned {
		anchored = anchored || p.Alg() == AlgHybrid
	}
	if !anchored {
		return nil
	}
	e, err := ParseEndorsement(k.Endorsement)
	if err != nil {
		return fmt.Errorf("hybrid key %q: %w", k.Kid, err)
	}
	h, ok := pinned[e.EndorsedByHybrid]
	switch {
	case !ok || h.Alg() != AlgHybrid || h.Retired:
		return fmt.Errorf("hybrid key %q: the pinned file holds a hybrid key, and the endorsement is not signed by an unretired one (re-pin out of band)", k.Kid)
	case !VerifyMLDSA87(h.PublicKeyMLDSA, []byte(k.Endorsement), k.EndorsementSignatureMLDSA):
		return fmt.Errorf("hybrid key %q: the endorsement's ML-DSA-87 signature does not verify with %s", k.Kid, e.EndorsedByHybrid)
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

// shareRetirement applies the stricter retirement state across entries that share an Ed25519 key: a hybrid
// pair and the Ed25519 key it pairs with are one signing authority, so either one retired retires both, and a
// retired pair's Ed25519 half never signs a /2 on its own. It also reports the conflicts: two hybrid entries on
// one Ed25519 key (a server lists at most one), and related entries whose retired flags differ (a server writes
// them equal). The order of keys is kept.
func shareRetirement(keys []PublicKey) (out []PublicKey, twoPairs, mismatched []string) {
	type group struct {
		retired, live bool
		pairs         int
		kid           string
	}
	groups := map[string]*group{}
	for _, k := range keys {
		g := groups[string(k.PublicKey)]
		if g == nil {
			g = &group{kid: KeyID(k.PublicKey)}
			groups[string(k.PublicKey)] = g
		}
		g.retired, g.live = g.retired || k.Retired, g.live || !k.Retired
		if k.Alg() == AlgHybrid {
			g.pairs++
		}
	}
	out = make([]PublicKey, len(keys))
	for i, k := range keys {
		k.Retired = groups[string(k.PublicKey)].retired
		out[i] = k
	}
	for _, g := range groups {
		if g.pairs > 1 {
			twoPairs = append(twoPairs, fmt.Sprintf("Ed25519 key %s is the half of %d hybrid keys; a key file lists at most one", g.kid, g.pairs))
		}
		if g.retired && g.live {
			mismatched = append(mismatched, fmt.Sprintf("Ed25519 key %s is retired in one entry and not in another; a retired hybrid key retires its Ed25519 half, and the reverse", g.kid))
		}
	}
	slices.Sort(twoPairs)
	slices.Sort(mismatched)
	return out, twoPairs, mismatched
}

// CheckKeysExtend checks a newly fetched key file against the one pinned before, offline: every pinned kid is
// still listed with the same key and is not un-retired, and every new kid is either a hybrid key endorsed by a
// pinned Ed25519 key, or the Ed25519 half of such a key. Once the pinned file holds any hybrid key, a new key's
// endorsement must also be signed by an unretired one (checkAnchored); a pinned file of Ed25519 keys only
// accepts any number of pairs endorsed by Ed25519 alone in one extension. A new kid with neither is a key the pinned
// file cannot vouch for (a rotation that retired its predecessor, or a forged file): re-pin it out of band.
// Entries sharing an Ed25519 key share retirement (shareRetirement): the pinned file's stricter state is
// applied, and a fetched file whose related entries differ, lists two pairs on one key, or lists a kid twice
// is refused. It returns every problem found.
func CheckKeysExtend(pinned, fetched Keys) []string {
	var problems []string
	pinnedKeys, _, _ := shareRetirement(pinned.Keys)
	old := map[string]PublicKey{}
	for _, k := range pinnedKeys {
		old[k.Kid] = k
	}
	fetchedKeys, twoPairs, mismatched := shareRetirement(fetched.Keys)
	problems = append(append(problems, twoPairs...), mismatched...)
	got := map[string]PublicKey{}
	for _, k := range fetchedKeys {
		if err := checkKeyShape(k, fetched.Format); err != nil {
			problems = append(problems, err.Error())
			continue
		}
		if _, twice := got[k.Kid]; twice {
			problems = append(problems, fmt.Sprintf("key %s is listed twice in the fetched file", k.Kid))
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
		if err := checkAnchored(n, old); err != nil {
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
