// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package auditsign

import (
	"bytes"
	"crypto/ed25519"
	"crypto/fips140"
	"crypto/mldsa"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/auditreceipt"
)

// The hybrid key pairs the current Ed25519 checkpoint key with an ML-DSA-87 key (crypto/mldsa). Its seed is a
// separate secret from the Ed25519 key's: Load reads that value with DisallowUnknownFields, as every earlier
// wardynd does, so adding a field there would break a replica of an earlier release and a rollback.
//
// A pair is introduced endorsed by an Ed25519 key a verifier already pinned: at first start, by the current
// key it pairs with; at a rotation, by the outgoing key (or, with -retire-previous, by the new key, since the
// outgoing one is treated as stolen). When the outgoing key has a pair of its own, that pair signs the same
// endorsement with its ML-DSA-87 half too. The endorsement travels in the key file
// (auditreceipt.CheckKeysExtend).

// HybridFormat names the hybrid secret's stored value.
const HybridFormat = "wardyn-audit-hybrid-key/1"

// ErrHybridStale is AttachHybrid's answer when the stored pair names an Ed25519 key that is no longer the
// current one: a rotation by a wardynd that does not know the hybrid key. The pair still verifies the
// checkpoints it signed; nothing is signed with it until the next rotation makes a new pair.
var ErrHybridStale = errors.New("audit receipt hybrid key: paired with a replaced Ed25519 key; rotate the audit receipt key to pair a new one")

// endorsed is a pair's endorsement and its signatures: Ed25519 by the endorsing key, and ML-DSA-87 by that
// key's own pair when it had one (auditreceipt.Endorsement.EndorsedByHybrid).
type endorsed struct {
	Endorsement               string `json:"endorsement"`
	EndorsementSignature      []byte `json:"endorsement_signature"`
	EndorsementSignatureMLDSA []byte `json:"endorsement_signature_mldsa,omitempty"`
}

type hybridFile struct {
	Format   string           `json:"format"`
	Current  hybridCurrent    `json:"current"`
	Previous []previousHybrid `json:"previous"`
}

// hybridCurrent is the current pair. PublicKeyMLDSA is kept beside the seed so a replica that cannot derive it
// (a FIPS 140-3 module without ML-DSA) still knows the pair's kid.
type hybridCurrent struct {
	Seed           []byte    `json:"seed"`
	PublicKeyMLDSA []byte    `json:"public_key_mldsa"`
	EdKid          string    `json:"ed_kid"`
	CreatedAt      time.Time `json:"created_at"`
	endorsed
}

// previousHybrid is a replaced pair's public halves. It is retired exactly when its Ed25519 half is.
type previousHybrid struct {
	PublicKey      []byte    `json:"public_key"`
	PublicKeyMLDSA []byte    `json:"public_key_mldsa"`
	Kid            string    `json:"kid"`
	CreatedAt      time.Time `json:"created_at"`
	ReplacedAt     time.Time `json:"replaced_at"`
	endorsed
}

type hybridKey struct {
	sk      *mldsa.PrivateKey // nil where ML-DSA is unavailable: the kid is still known
	pubML   []byte
	kid     string
	created time.Time
	endorsed
}

// mldsaAvailable reports whether this build can use ML-DSA at all (a FIPS 140-3 module v1.0.0 build cannot).
var mldsaAvailable = sync.OnceValue(func() bool {
	_, err := mldsa.NewPrivateKey(mldsa.MLDSA87(), make([]byte, mldsa.PrivateKeySize))
	return err == nil
})

// HybridCapable reports whether this process may sign with a hybrid key: ML-DSA is available and FIPS mode is
// off. A FIPS replica signs layout 2 only, whatever its module offers.
func HybridCapable() bool { return mldsaAvailable() && !fips140.Enabled() }

// NewHybrid makes the hybrid secret's first value: a new ML-DSA-87 key paired with k's current Ed25519 key and
// endorsed by it. It refuses where HybridCapable is false.
func NewHybrid(k *Key, now time.Time) ([]byte, error) {
	return newHybridFile(k, k, nil, []previousHybrid{}, now)
}

// newHybridFile makes a pair for pair's current Ed25519 key, endorsed by endorser's Ed25519 key and, when
// endorserPair is not nil (the outgoing key's own pair), by its ML-DSA-87 half too.
func newHybridFile(pair, endorser *Key, endorserPair *hybridKey, previous []previousHybrid, now time.Time) ([]byte, error) {
	if !HybridCapable() {
		return nil, errors.New("audit receipt hybrid key: ML-DSA-87 is unavailable in this build or FIPS mode is on")
	}
	seed := make([]byte, mldsa.PrivateKeySize)
	if _, err := rand.Read(seed); err != nil {
		return nil, fmt.Errorf("audit receipt hybrid key: %w", err)
	}
	sk, err := mldsa.NewPrivateKey(mldsa.MLDSA87(), seed)
	if err != nil {
		return nil, fmt.Errorf("audit receipt hybrid key: %w", err)
	}
	pubML := sk.PublicKey().Bytes()
	e := auditreceipt.Endorsement{
		Format: auditreceipt.EndorsementFormat, Kid: auditreceipt.HybridKeyID(pair.PublicKey(), pubML), AlgSet: auditreceipt.AlgHybrid,
		Fingerprint: auditreceipt.HybridFingerprint(pair.PublicKey(), pubML), EndorsedBy: endorser.KeyID(), EndorsedAt: now.UTC().Format(time.RFC3339Nano),
	}
	if endorserPair != nil {
		e.EndorsedByHybrid = endorserPair.kid
	}
	text := e.Bytes()
	en := endorsed{Endorsement: string(text), EndorsementSignature: endorser.Sign(text)}
	if endorserPair != nil {
		if endorserPair.sk == nil {
			return nil, errors.New("audit receipt hybrid key: the outgoing pair cannot sign its endorsement here")
		}
		if en.EndorsementSignatureMLDSA, err = endorserPair.sk.Sign(nil, text, &mldsa.Options{}); err != nil {
			return nil, fmt.Errorf("audit receipt hybrid key: %w", err)
		}
	}
	return json.Marshal(hybridFile{
		Format:   HybridFormat,
		Current:  hybridCurrent{Seed: seed, PublicKeyMLDSA: pubML, EdKid: pair.KeyID(), CreatedAt: now.UTC(), endorsed: en},
		Previous: previous,
	})
}

// AttachHybrid reads the hybrid secret's value strictly and attaches it to k. Every previous pair is attached,
// so the checkpoints they signed verify. It returns ErrHybridStale (with the stale pair attached as a previous
// one) when the pair names a replaced Ed25519 key. A value it refuses is never replaced by its caller.
func (k *Key) AttachHybrid(raw []byte) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	var f hybridFile
	if err := dec.Decode(&f); err != nil {
		return fmt.Errorf("audit receipt hybrid key: %w", err)
	}
	if f.Format != HybridFormat {
		return fmt.Errorf("audit receipt hybrid key: format %q, want %q", f.Format, HybridFormat)
	}
	seen := map[string]bool{k.kid: true}
	for _, p := range k.previous {
		seen[p.Kid] = true
	}
	for i, p := range f.Previous {
		if len(p.PublicKey) != ed25519.PublicKeySize || len(p.PublicKeyMLDSA) != mldsa.MLDSA87PublicKeySize ||
			p.Kid != auditreceipt.HybridKeyID(p.PublicKey, p.PublicKeyMLDSA) || seen[p.Kid] {
			return fmt.Errorf("audit receipt hybrid key: previous pair %d is not the pair its kid names, or is listed twice", i)
		}
		seen[p.Kid] = true
	}
	cur := f.Current
	edPub, replaced := k.edPublic(cur.EdKid)
	if len(cur.Seed) != mldsa.PrivateKeySize || len(cur.PublicKeyMLDSA) != mldsa.MLDSA87PublicKeySize || edPub == nil {
		return errors.New("audit receipt hybrid key: the current pair's seed, public key or Ed25519 key is not one this install holds")
	}
	h := &hybridKey{pubML: cur.PublicKeyMLDSA, kid: auditreceipt.HybridKeyID(edPub, cur.PublicKeyMLDSA), created: cur.CreatedAt,
		endorsed: cur.endorsed}
	if seen[h.kid] {
		return fmt.Errorf("audit receipt hybrid key: kid %s appears twice", h.kid)
	}
	if e, err := auditreceipt.ParseEndorsement(cur.Endorsement); err != nil || e.Kid != h.kid {
		return fmt.Errorf("audit receipt hybrid key: the current pair's endorsement does not name it (%v)", err)
	}
	if mldsaAvailable() {
		sk, err := mldsa.NewPrivateKey(mldsa.MLDSA87(), cur.Seed)
		if err != nil || !bytes.Equal(sk.PublicKey().Bytes(), cur.PublicKeyMLDSA) {
			return errors.New("audit receipt hybrid key: the seed is not the stored public key's")
		}
		h.sk = sk
	}
	k.hybridPrev = f.Previous
	if cur.EdKid != k.kid {
		k.hybridPrev = append([]previousHybrid{{PublicKey: edPub, PublicKeyMLDSA: h.pubML, Kid: h.kid, CreatedAt: h.created,
			ReplacedAt: replaced, endorsed: h.endorsed}}, k.hybridPrev...)
		k.hybridStale = h
		return ErrHybridStale
	}
	k.hybrid = h
	return nil
}

// RotateWithHybrid is Rotate for an install that may hold a hybrid key (hybridRaw nil for none): the Ed25519
// key rotates as Rotate does, and where HybridCapable a new pair is made for the new key, endorsed by the
// outgoing key (by the new key with retirePrevious), the replaced pair kept as a previous one. Where it is not
// capable, hybridNext is nil and the stored value stays: its pair goes stale and still verifies its history.
func RotateWithHybrid(edRaw, hybridRaw []byte, retirePrevious bool, now time.Time) (edNext, hybridNext []byte, err error) {
	old, err := Load(edRaw)
	if err != nil {
		return nil, nil, err
	}
	if hybridRaw != nil {
		if err := old.AttachHybrid(hybridRaw); err != nil && !errors.Is(err, ErrHybridStale) {
			return nil, nil, err
		}
	}
	if edNext, err = Rotate(edRaw, retirePrevious, now); err != nil {
		return nil, nil, err
	}
	if !HybridCapable() {
		return edNext, nil, nil
	}
	next, err := Load(edNext)
	if err != nil {
		return nil, nil, err
	}
	prev := append([]previousHybrid{}, old.hybridPrev...)
	if h := old.hybrid; h != nil {
		prev = append([]previousHybrid{{PublicKey: old.PublicKey(), PublicKeyMLDSA: h.pubML, Kid: h.kid, CreatedAt: h.created,
			ReplacedAt: now.UTC(), endorsed: h.endorsed}}, prev...)
	}
	// The outgoing key endorses with its pair too, when it has one, or else with a stale pair from before an
	// earlier release's rotation that is not retired; a retired outgoing key endorses nothing.
	endorser, endorserPair := old, old.hybrid
	if s := old.hybridStale; endorserPair == nil && s != nil && s.sk != nil && !old.Retired(s.kid) {
		endorserPair = s
	}
	if retirePrevious {
		endorser, endorserPair = next, nil
	}
	hybridNext, err = newHybridFile(next, endorser, endorserPair, prev, now)
	return edNext, hybridNext, err
}

// edPublic is the Ed25519 public key named kid, current or previous, and when it was replaced (zero for the
// current key); nil when this install holds no such key.
func (k *Key) edPublic(kid string) (ed25519.PublicKey, time.Time) {
	if kid == k.kid {
		return k.PublicKey(), time.Time{}
	}
	for _, p := range k.previous {
		if p.Kid == kid {
			return p.PublicKey, p.ReplacedAt
		}
	}
	return nil, time.Time{}
}

// hybridPublic is the hybrid key named kid, current or previous: its Ed25519 and ML-DSA-87 halves.
func (k *Key) hybridPublic(kid string) (ed, ml []byte, ok bool) {
	if h := k.hybrid; h != nil && h.kid == kid {
		return k.PublicKey(), h.pubML, true
	}
	for _, p := range k.hybridPrev {
		if p.Kid == kid {
			return p.PublicKey, p.PublicKeyMLDSA, true
		}
	}
	return nil, nil, false
}

// CanSignHybrid reports whether k signs layout 3 here: a current pair is attached, its seed is usable, and
// HybridCapable holds.
func (k *Key) CanSignHybrid() bool { return k.hybrid != nil && k.hybrid.sk != nil && HybridCapable() }

// HybridKeyID is the current pair's kid, "" while none is attached.
func (k *Key) HybridKeyID() string {
	if k.hybrid == nil {
		return ""
	}
	return k.hybrid.kid
}

// HybridPublicKey is the current pair's ML-DSA-87 public key, nil while none is attached.
func (k *Key) HybridPublicKey() []byte {
	if k.hybrid == nil {
		return nil
	}
	return k.hybrid.pubML
}

// SignHybrid signs a statement's exact bytes with both halves of the current pair.
func (k *Key) SignHybrid(msg []byte) (sigEd, sigML []byte, err error) {
	if !k.CanSignHybrid() {
		return nil, nil, errors.New("audit receipt hybrid key: no usable pair to sign with")
	}
	sigML, err = k.hybrid.sk.Sign(nil, msg, &mldsa.Options{})
	if err != nil {
		return nil, nil, fmt.Errorf("audit receipt hybrid key: %w", err)
	}
	return k.Sign(msg), sigML, nil
}

// VerifyStatement reports whether a stored checkpoint's signatures are by the key its statement names, in the
// statement's own layout: layout 2 by an Ed25519 kid with no ML-DSA signature (a hybrid kid never validates
// one), layout 3 by a hybrid kid with both signatures. Where ML-DSA is unavailable (a FIPS 140-3 module
// v1.0.0 build) only the Ed25519 half of a layout 3 checkpoint can be checked, and it is.
func (k *Key) VerifyStatement(st auditreceipt.Statement, msg, sig, sigML []byte) bool {
	switch st.Format {
	case auditreceipt.CheckpointFormat:
		return len(sigML) == 0 && k.Verify(st.Kid, msg, sig)
	case auditreceipt.CheckpointFormatHybrid:
		ed, ml, ok := k.hybridPublic(st.Kid)
		if !ok || !ed25519.Verify(ed, msg, sig) {
			return false
		}
		return !mldsaAvailable() || auditreceipt.VerifyMLDSA87(ml, msg, sigML)
	}
	return false
}

// hybridPublicKeys are the key-file entries of the current pair and every previous one.
func (k *Key) hybridPublicKeys() (current, previous []auditreceipt.PublicKey) {
	if h := k.hybrid; h != nil {
		current = append(current, hybridEntry(k.PublicKey(), h.pubML, h.created, nil, false, h.endorsed))
	}
	for _, p := range k.hybridPrev {
		replaced := p.ReplacedAt
		previous = append(previous, hybridEntry(p.PublicKey, p.PublicKeyMLDSA, p.CreatedAt, &replaced,
			k.Retired(auditreceipt.KeyID(p.PublicKey)), p.endorsed))
	}
	return current, previous
}

// hybridEntry is a pair's key-file entry; its PEM is the Ed25519 half's, for a check of that half by hand.
func hybridEntry(ed, ml []byte, created time.Time, replaced *time.Time, retired bool, en endorsed) auditreceipt.PublicKey {
	e := publicKey(ed, created, replaced, retired)
	e.Kid, e.AlgSet, e.PublicKeyMLDSA, e.Fingerprint = auditreceipt.HybridKeyID(ed, ml), auditreceipt.AlgHybrid, ml, auditreceipt.HybridFingerprint(ed, ml)
	e.Endorsement, e.EndorsementSignature, e.EndorsementSignatureMLDSA = en.Endorsement, en.EndorsementSignature, en.EndorsementSignatureMLDSA
	return e
}
