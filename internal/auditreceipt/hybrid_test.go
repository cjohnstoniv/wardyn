// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package auditreceipt

import (
	"bytes"
	"crypto/ed25519"
	"crypto/mldsa"
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// testHybrid is a hybrid key over the Ed25519 key of seed byte b, endorsed by endorser.
func testHybrid(t *testing.T, b byte, endorser ed25519.PrivateKey) (ed25519.PrivateKey, *mldsa.PrivateKey, PublicKey) {
	t.Helper()
	edPriv, _ := testKey(b)
	ml, err := mldsa.NewPrivateKey(mldsa.MLDSA87(), bytes.Repeat([]byte{b}, mldsa.PrivateKeySize))
	if err != nil {
		// A FIPS 140-3 module v1.0.0 build has no ML-DSA; auditsign's TestFIPS_StandardBuildFixture covers it.
		t.Skipf("ML-DSA-87 is unavailable in this build: %v", err)
	}
	ed := edPriv.Public().(ed25519.PublicKey)
	pubML := ml.PublicKey().Bytes()
	e := Endorsement{Format: EndorsementFormat, Kid: HybridKeyID(ed, pubML), AlgSet: AlgHybrid, Fingerprint: HybridFingerprint(ed, pubML),
		EndorsedBy: KeyID(endorser.Public().(ed25519.PublicKey)), EndorsedAt: "2026-12-01T00:00:00Z"}
	return edPriv, ml, PublicKey{Kid: e.Kid, AlgSet: AlgHybrid, PublicKey: ed, PublicKeyMLDSA: pubML, CreatedAt: time.Unix(0, 0).UTC(),
		Endorsement: string(e.Bytes()), EndorsementSignature: ed25519.Sign(endorser, e.Bytes())}
}

// hybridCheckpoint re-signs c as layout 3 under the hybrid key (kid, both halves), keeping its rows.
func hybridCheckpoint(t *testing.T, c Checkpoint, ed ed25519.PrivateKey, ml *mldsa.PrivateKey, kid string) Checkpoint {
	t.Helper()
	st, err := ParseStatement(c.Statement)
	if err != nil {
		t.Fatal(err)
	}
	st.Format, st.Kid, st.AlgSet = CheckpointFormatHybrid, kid, AlgHybrid
	text := st.Bytes()
	sig, err := ml.Sign(nil, text, &mldsa.Options{})
	if err != nil {
		t.Fatal(err)
	}
	c.Statement, c.Signature, c.SignatureMLDSA = string(text), ed25519.Sign(ed, text), sig
	return c
}

// mixedExport is a checkpoint export of three chained checkpoints, layout 2, then 3, then 2, all validly signed,
// with the keys/2 file that pins both keys.
func mixedExport(t *testing.T) (Bundle, Keys) {
	t.Helper()
	edPriv, edPub := testKey(7)
	_, ml, hyb := testHybrid(t, 7, edPriv)
	r1 := testChain(1, 3, "")
	r2 := testChain(4, 3, *r1[2].RowHash)
	r3 := testChain(7, 3, *r2[2].RowHash)
	c1 := testCheckpoint(edPriv, r1, "")
	c2 := hybridCheckpoint(t, testCheckpoint(edPriv, r2, c1.Statement), edPriv, ml, hyb.Kid)
	c3 := testCheckpoint(edPriv, r3, c2.Statement)
	edPub.AlgSet = AlgEd25519
	return Bundle{Format: CheckpointsFormat, Checkpoints: []Checkpoint{headerOnly(c1), headerOnly(c2), headerOnly(c3)}},
		Keys{Format: KeysFormatHybrid, Keys: []PublicKey{edPub, hyb}}
}

// TestStatementV3_NamesItsAlgorithms: checkpoint/3 names its algorithm set inside the signed bytes; a /2 that
// names one, a /3 that names another, and checkpoint/1 are refused.
func TestStatementV3_NamesItsAlgorithms(t *testing.T) {
	s := sampleStatement()
	s.Format, s.AlgSet = CheckpointFormatHybrid, AlgHybrid
	text := string(s.Bytes())
	if !strings.Contains(text, `"kid":"`+s.Kid+`","alg_set":"ed25519+ml-dsa-87","seq_lo"`) {
		t.Fatalf("the /3 bytes do not name the algorithm set after the kid: %s", text)
	}
	if got, err := ParseStatement(text); err != nil || got.Alg() != AlgHybrid {
		t.Fatalf("ParseStatement(/3) = %+v, %v", got, err)
	}
	two := sampleStatement()
	if got, err := ParseStatement(string(two.Bytes())); err != nil || got.Alg() != AlgEd25519 || strings.Contains(string(two.Bytes()), "alg_set") {
		t.Fatalf("a /2 statement changed: %v %s", err, two.Bytes())
	}
	for name, mut := range map[string]func(*Statement){
		"a /2 naming a set": func(s *Statement) { s.AlgSet = AlgHybrid },
		"a /3 naming none":  func(s *Statement) { s.Format = CheckpointFormatHybrid },
		"a /3 naming Ed25519": func(s *Statement) {
			s.Format, s.AlgSet = CheckpointFormatHybrid, AlgEd25519
		},
		"checkpoint/1": func(s *Statement) { s.Format = "wardyn-audit-checkpoint/1" },
	} {
		bad := sampleStatement()
		mut(&bad)
		if _, err := ParseStatement(string(bad.Bytes())); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

// rc12Statement is the statement as v0.11.0-rc.12 decodes it (statement.go there): these fields only,
// DisallowUnknownFields, and the format checked for checkpoint/2.
type rc12Statement struct {
	Format    string `json:"format"`
	Kid       string `json:"kid"`
	SeqLo     int64  `json:"seq_lo"`
	SeqHi     int64  `json:"seq_hi"`
	Rows      int64  `json:"rows"`
	HeadHash  string `json:"head_hash"`
	Digest    string `json:"digest"`
	SeqDigest string `json:"seq_digest"`
	Prev      string `json:"prev"`
	SignedAt  string `json:"signed_at"`
}

func rc12Parse(text string) error {
	dec := json.NewDecoder(strings.NewReader(text))
	dec.DisallowUnknownFields()
	var s rc12Statement
	if err := dec.Decode(&s); err != nil {
		return err
	}
	if s.Format != "wardyn-audit-checkpoint/2" {
		return errStr("format")
	}
	return nil
}

type errStr string

func (e errStr) Error() string { return string(e) }

// TestOldVerifierFailsV3AsStatement: an earlier CLI parses statements as rc12Parse does, so a /3 fails there and
// its VerifyBundle reports bad_statement for it (the documented behaviour); a /2 still parses.
func TestOldVerifierFailsV3AsStatement(t *testing.T) {
	b, _ := mixedExport(t)
	if err := rc12Parse(b.Checkpoints[0].Statement); err != nil {
		t.Fatalf("the earlier decoder refuses a /2: %v", err)
	}
	if err := rc12Parse(b.Checkpoints[1].Statement); err == nil {
		t.Fatal("the earlier decoder accepts a /3")
	}
	if ReasonStatement != "bad_statement" {
		t.Fatalf("ReasonStatement = %q; the docs name bad_statement", ReasonStatement)
	}
}

// TestVerifyHybrid_OfflineMixedExport: an export of /2, /3, /2 verifies against keys/2 with no option, each
// checkpoint reporting its algorithm set; checkpoint/2 under a keys/1 file still verifies.
func TestVerifyHybrid_OfflineMixedExport(t *testing.T) {
	b, keys := mixedExport(t)
	rep := VerifyBundle(b, keys)
	if !rep.OK() {
		t.Fatalf("mixed export: %+v", rep.Failures)
	}
	for i, want := range []string{AlgEd25519, AlgHybrid, AlgEd25519} {
		if c := rep.Checkpoints[i]; !c.Signed || c.AlgSet != want {
			t.Errorf("checkpoint %d = %+v, want signed %s", i, c, want)
		}
	}
	ed := keys.Keys[0]
	ed.AlgSet = ""
	only := Bundle{Format: CheckpointsFormat, Checkpoints: b.Checkpoints[:1]}
	if rep := VerifyBundle(only, keysOf(ed)); !rep.OK() {
		t.Fatalf("a /2 under keys/1: %+v", rep.Failures)
	}
}

// TestVerifyHybrid_TamperEitherHalf: a /3 fails when either signature is altered or the ML-DSA one is removed.
func TestVerifyHybrid_TamperEitherHalf(t *testing.T) {
	for name, mut := range map[string]func(*Checkpoint){
		"Ed25519 half": func(c *Checkpoint) { c.Signature = append([]byte{}, c.Signature...); c.Signature[0] ^= 1 },
		"ML-DSA half": func(c *Checkpoint) {
			c.SignatureMLDSA = append([]byte{}, c.SignatureMLDSA...)
			c.SignatureMLDSA[100] ^= 1
		},
		"ML-DSA gone": func(c *Checkpoint) { c.SignatureMLDSA = nil },
		"statement":   func(c *Checkpoint) { c.Statement = strings.Replace(c.Statement, `"rows":3`, `"rows":2`, 1) },
	} {
		b, keys := mixedExport(t)
		mut(&b.Checkpoints[1])
		rep := VerifyBundle(b, keys)
		if rep.Checkpoints[1].Signed || !hasReason(rep, ReasonBadSignature) {
			t.Errorf("%s altered: %+v, want bad_signature", name, rep.Failures)
		}
	}
}

// TestVerifyHybrid_DowngradeBinding: a hybrid kid never validates a /2, even with a valid Ed25519 signature by
// its half, and an Ed25519 kid never validates a /3; a /2 carrying an ML-DSA signature is refused.
func TestVerifyHybrid_DowngradeBinding(t *testing.T) {
	b, keys := mixedExport(t)
	edPriv, _ := testKey(7)
	st, _ := ParseStatement(b.Checkpoints[1].Statement)
	st.Format, st.AlgSet = CheckpointFormat, ""
	text := st.Bytes()
	stripped := Checkpoint{Statement: string(text), Signature: ed25519.Sign(edPriv, text)}
	rep := VerifyBundle(Bundle{Format: CheckpointsFormat, Checkpoints: []Checkpoint{stripped}}, keys)
	if rep.OK() || !hasReason(rep, ReasonAlg) {
		t.Fatalf("a /2 under the hybrid kid: %+v, want alg_mismatch", rep.Failures)
	}

	st.Format, st.AlgSet, st.Kid = CheckpointFormatHybrid, AlgHybrid, keys.Keys[0].Kid
	text = st.Bytes()
	wrong := Checkpoint{Statement: string(text), Signature: ed25519.Sign(edPriv, text), SignatureMLDSA: b.Checkpoints[1].SignatureMLDSA}
	if rep := VerifyBundle(Bundle{Format: CheckpointsFormat, Checkpoints: []Checkpoint{wrong}}, keys); !hasReason(rep, ReasonAlg) {
		t.Fatalf("a /3 under the Ed25519 kid: %+v, want alg_mismatch", rep.Failures)
	}

	extra := b.Checkpoints[0]
	extra.SignatureMLDSA = []byte{1}
	if rep := VerifyBundle(Bundle{Format: CheckpointsFormat, Checkpoints: []Checkpoint{extra}}, keys); !hasReason(rep, ReasonFormat) {
		t.Fatalf("a /2 with an ML-DSA signature: %+v, want bad_format", rep.Failures)
	}
}

// TestVerifyHybrid_RequireHybridFrom: with the option, a /2 written after a /3 fails hybrid_required, and so does
// a /2 covering the named seq; the /3 itself and a /2 wholly below the seq do not.
func TestVerifyHybrid_RequireHybridFrom(t *testing.T) {
	b, keys := mixedExport(t)
	rep := VerifyBundleWith(b, keys, VerifyOptions{RequireHybridFrom: 4})
	if len(rep.Failures) != 1 || rep.Failures[0].Reason != ReasonHybridRequired || rep.Failures[0].Checkpoint != 2 {
		t.Fatalf("from seq 4: %+v, want one hybrid_required on checkpoint 2", rep.Failures)
	}
	rep = VerifyBundleWith(b, keys, VerifyOptions{RequireHybridFrom: 2})
	if len(rep.Failures) != 2 || rep.Failures[0].Checkpoint != 0 || rep.Failures[1].Checkpoint != 2 {
		t.Fatalf("from seq 2: %+v, want checkpoints 0 and 2", rep.Failures)
	}
	// A /2 after a /3 fails even when the named seq is past it.
	rep = VerifyBundleWith(b, keys, VerifyOptions{RequireHybridFrom: 100})
	if len(rep.Failures) != 1 || rep.Failures[0].Checkpoint != 2 {
		t.Fatalf("from seq 100: %+v, want checkpoint 2 (after a /3)", rep.Failures)
	}
}

// TestKeysV2_ShapesAndEndorsement: a hybrid key needs its endorsement by a pinned Ed25519 key in the same file;
// without it the key is not pinned and its checkpoints fail unknown_kid. keys/1 holds no hybrid key.
func TestKeysV2_ShapesAndEndorsement(t *testing.T) {
	other, _ := testKey(9)
	for name, mut := range map[string]func(*Keys){
		"endorser not pinned": func(k *Keys) {
			_, _, h := testHybrid(t, 7, other)
			k.Keys[1] = h
		},
		"endorsement altered": func(k *Keys) {
			k.Keys[1].EndorsementSignature = append([]byte{1}, k.Keys[1].EndorsementSignature[1:]...)
		},
		"endorsement gone": func(k *Keys) { k.Keys[1].Endorsement = "" },
		"wrong ML-DSA key": func(k *Keys) {
			k.Keys[1].PublicKeyMLDSA = append([]byte{}, k.Keys[1].PublicKeyMLDSA...)
			k.Keys[1].PublicKeyMLDSA[0] ^= 1
		},
		"hybrid in keys/1": func(k *Keys) { k.Format = KeysFormat },
	} {
		b, keys := mixedExport(t)
		mut(&keys)
		rep := VerifyBundle(b, keys)
		if !hasReason(rep, ReasonBadKey) || rep.Checkpoints[1].Signed {
			t.Errorf("%s: %+v, want bad_key and the /3 unsigned", name, rep.Failures)
		}
	}
}

// TestKeys_RetirementSharedAcrossEntries: a hybrid pair and its Ed25519 half are one signing authority. On
// load, either entry retired retires both, so a retired pair's Ed25519 half signs no /2; a file with two pairs
// on one Ed25519 key pins nothing. On a pin update, a fetched file whose related entries differ in retirement
// or that lists a kid twice is refused: a retired endorser vouching a retired pair cannot hand its Ed25519 half
// active signing authority.
func TestKeys_RetirementSharedAcrossEntries(t *testing.T) {
	for name, at := range map[string]int{"the pair retired": 1, "the Ed25519 entry retired": 0} {
		b, keys := mixedExport(t)
		keys.Keys[at].Retired = true
		rep := VerifyBundle(b, keys)
		for i, c := range rep.Checkpoints {
			if c.Signed {
				t.Errorf("%s: checkpoint %d still verifies", name, i)
			}
		}
		if !hasReason(rep, ReasonKeyRetired) || hasReason(rep, ReasonBadKey) {
			t.Errorf("%s: %+v, want key_retired on every checkpoint and no bad_key", name, rep.Failures)
		}
	}

	b, keys := mixedExport(t)
	otherPriv, _ := testKey(8)
	_, otherML, _ := testHybrid(t, 8, otherPriv)
	second := keys.Keys[1]
	second.PublicKeyMLDSA = otherML.PublicKey().Bytes()
	second.Kid, second.Fingerprint = HybridKeyID(second.PublicKey, second.PublicKeyMLDSA), HybridFingerprint(second.PublicKey, second.PublicKeyMLDSA)
	keys.Keys = append(keys.Keys, second)
	if rep := VerifyBundle(b, keys); !hasReason(rep, ReasonBadKey) || rep.Checkpoints[0].Signed || rep.Checkpoints[1].Signed {
		t.Errorf("two pairs on one Ed25519 key: %+v, want bad_key and nothing pinned", rep.Failures)
	}

	// The pinned key E0 is retired (stolen). Its thief lists a retired pair it endorses and that pair's Ed25519
	// half unretired.
	e0Priv, e0 := testKey(21)
	e0.Retired = true
	pinned := keysOf(e0)
	_, eX := testKey(22)
	eX.AlgSet = AlgEd25519
	_, _, hX := testHybrid(t, 22, e0Priv)
	hX.Retired = true
	e0v2 := e0
	e0v2.AlgSet = AlgEd25519
	if p := CheckKeysExtend(pinned, Keys{Format: KeysFormatHybrid, Keys: []PublicKey{e0v2, hX, eX}}); len(p) == 0 {
		t.Error("a retired pair's Ed25519 half listed unretired was accepted")
	}
	retiredX := eX
	retiredX.Retired = true
	if p := CheckKeysExtend(pinned, Keys{Format: KeysFormatHybrid, Keys: []PublicKey{e0v2, hX, retiredX}}); len(p) != 0 {
		t.Errorf("a retired pair with its Ed25519 half retired too: %v", p)
	}
	if p := CheckKeysExtend(pinned, Keys{Format: KeysFormatHybrid, Keys: []PublicKey{e0v2, hX, retiredX, retiredX}}); len(p) == 0 {
		t.Error("a kid listed twice was accepted")
	}
}

// TestKeysFile_PicksFormat: keys/1 while every key is Ed25519 (no algorithm names), keys/2 naming every key's
// set once one is hybrid.
func TestKeysFile_PicksFormat(t *testing.T) {
	_, keys := mixedExport(t)
	ed := keys.Keys[0]
	if f := KeysFile([]PublicKey{ed}); f.Format != KeysFormat || f.Keys[0].AlgSet != "" {
		t.Fatalf("Ed25519 only: %+v", f)
	}
	ed.AlgSet = ""
	if f := KeysFile([]PublicKey{ed, keys.Keys[1]}); f.Format != KeysFormatHybrid || f.Keys[0].AlgSet != AlgEd25519 || f.Keys[1].AlgSet != AlgHybrid {
		t.Fatalf("with a hybrid key: %+v", f)
	}
}

// TestCheckKeysExtend_TrustPath: a key file fetched after the hybrid key's introduction extends the pinned
// keys/1 file when the new pair is endorsed by the pinned (outgoing) key; a pair endorsed by a key the pinned
// file does not hold, a changed or dropped pinned key, an un-retire and a bare new Ed25519 key are named.
func TestCheckKeysExtend_TrustPath(t *testing.T) {
	oldPriv, oldPub := testKey(1)
	pinned := keysOf(oldPub)
	_, newEd := testKey(2)
	newEd.AlgSet = AlgEd25519
	_, _, pair := testHybrid(t, 2, oldPriv)
	old2 := oldPub
	old2.AlgSet, old2.Retired = AlgEd25519, false
	fetched := Keys{Format: KeysFormatHybrid, Keys: []PublicKey{newEd, pair, old2}}
	if p := CheckKeysExtend(pinned, fetched); len(p) != 0 {
		t.Fatalf("a rotation endorsed by the pinned key: %v", p)
	}

	stranger, _ := testKey(5)
	_, _, unendorsed := testHybrid(t, 2, stranger)
	if p := CheckKeysExtend(pinned, Keys{Format: KeysFormatHybrid, Keys: []PublicKey{newEd, unendorsed, old2}}); len(p) != 2 {
		t.Fatalf("a pair endorsed by a stranger: %v, want the pair and its bare Ed25519 half named", p)
	}
	if p := CheckKeysExtend(pinned, Keys{Format: KeysFormatHybrid, Keys: []PublicKey{newEd, pair}}); len(p) != 1 || !strings.Contains(p[0], "missing") {
		t.Fatalf("the pinned key dropped: %v", p)
	}
	retiredPinned := keysOf(oldPub)
	retiredPinned.Keys[0].Retired = true
	if p := CheckKeysExtend(retiredPinned, fetched); len(p) == 0 {
		t.Fatal("an un-retired pinned key was not named")
	}

	// Once a pair is pinned, every new pair needs that pair's ML-DSA-87 endorsement, whatever its Ed25519
	// endorser: here E0, a pinned key replaced before hybrid keys that never had a pair, endorses alone.
	e0Priv, e0 := testKey(11)
	e1Priv, e1 := testKey(12)
	e0.AlgSet, e1.AlgSet = AlgEd25519, AlgEd25519
	_, m1, h1 := testHybrid(t, 12, e1Priv)
	anchored := Keys{Format: KeysFormatHybrid, Keys: []PublicKey{e0, e1, h1}}
	_, e9 := testKey(19)
	e9.AlgSet = AlgEd25519
	for name, endorser := range map[string]ed25519.PrivateKey{"an unpaired pinned key": e0Priv, "the paired pinned key": e1Priv} {
		_, _, evil := testHybrid(t, 19, endorser)
		if p := CheckKeysExtend(anchored, Keys{Format: KeysFormatHybrid, Keys: []PublicKey{e0, e1, h1, e9, evil}}); len(p) == 0 {
			t.Errorf("a pair endorsed by %s with Ed25519 alone was accepted", name)
		}
	}
	// Two fetches: the first only marks the pinned pair retired (no signature is needed for that), the second,
	// pinned to the first, adds a pair endorsed by E0 with Ed25519 alone. Every pinned pair retired means none
	// can endorse: refused, re-pin out of band.
	h1r := h1
	h1r.Retired = true
	e1r := e1
	e1r.Retired = true
	step1 := Keys{Format: KeysFormatHybrid, Keys: []PublicKey{e0, e1r, h1r}}
	if p := CheckKeysExtend(anchored, step1); len(p) != 0 {
		t.Fatalf("a fetch that only retires the pinned pair: %v", p)
	}
	_, _, evil0 := testHybrid(t, 19, e0Priv)
	if p := CheckKeysExtend(step1, Keys{Format: KeysFormatHybrid, Keys: []PublicKey{e0, e1r, h1r, e9, evil0}}); len(p) == 0 {
		t.Error("after a fetch retiring the pinned pair, a pair endorsed by an unpaired pinned key alone was accepted")
	}

	_, _, good := testHybrid(t, 19, e1Priv)
	good = endorseWithPair(t, good, e1Priv, m1, h1.Kid)
	if p := CheckKeysExtend(anchored, Keys{Format: KeysFormatHybrid, Keys: []PublicKey{e0, e1, h1, e9, good}}); len(p) != 0 {
		t.Fatalf("a pair endorsed by both halves of the pinned pair: %v", p)
	}
}

// endorseWithPair re-endorses hybrid key k by edPriv and by the pinned pair mlKid (its ML-DSA-87 key ml).
func endorseWithPair(t *testing.T, k PublicKey, edPriv ed25519.PrivateKey, ml *mldsa.PrivateKey, mlKid string) PublicKey {
	t.Helper()
	e, err := ParseEndorsement(k.Endorsement)
	if err != nil {
		t.Fatal(err)
	}
	e.EndorsedBy, e.EndorsedByHybrid = KeyID(edPriv.Public().(ed25519.PublicKey)), mlKid
	text := e.Bytes()
	sig, err := ml.Sign(nil, text, &mldsa.Options{})
	if err != nil {
		t.Fatal(err)
	}
	k.Endorsement, k.EndorsementSignature, k.EndorsementSignatureMLDSA = string(text), ed25519.Sign(edPriv, text), sig
	return k
}
