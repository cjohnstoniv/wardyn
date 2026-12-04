// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package auditsign

import (
	"bytes"
	"context"
	"crypto/fips140"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/auditreceipt"
)

// fakeCapability answers AllHybrid with all and starting (or err) and records the announcements.
type fakeCapability struct {
	all       bool
	starting  bool
	err       error
	announced []string
}

func (f *fakeCapability) Announce(_ context.Context, algSet string) error {
	f.announced = append(f.announced, algSet)
	return nil
}

func (f *fakeCapability) AllHybrid(context.Context, time.Duration) (bool, bool, error) {
	return f.all, f.starting, f.err
}

// hybridKey is a loaded key with a fresh hybrid pair attached, and both stored values.
func mustHybridKey(t *testing.T) (*Key, []byte, []byte) {
	t.Helper()
	edRaw := mustNewKey(t)
	k := mustLoad(t, edRaw)
	if !HybridCapable() {
		t.Skip("ML-DSA-87 is unavailable or FIPS mode is on: no pair can be made (TestFIPS_StandardBuildFixture covers this build)")
	}
	hRaw, err := NewHybrid(k, t0)
	if err != nil {
		t.Fatalf("NewHybrid: %v", err)
	}
	if err := k.AttachHybrid(hRaw); err != nil {
		t.Fatalf("AttachHybrid: %v", err)
	}
	return k, edRaw, hRaw
}

// exportOf is the stored checkpoints as an offline checkpoint export.
func exportOf(st *fakeStore) auditreceipt.Bundle {
	b := auditreceipt.Bundle{Format: auditreceipt.CheckpointsFormat}
	for _, c := range st.cps {
		b.Checkpoints = append(b.Checkpoints, auditreceipt.Checkpoint{Statement: c.Statement, Signature: c.Signature, SignatureMLDSA: c.SignatureMLDSA})
	}
	return b
}

func formatOf(t *testing.T, c Checkpoint) string {
	t.Helper()
	st, err := auditreceipt.ParseStatement(c.Statement)
	if err != nil {
		t.Fatal(err)
	}
	return st.Format
}

// TestHybrid_NewAttachSignVerify: a new pair signs /3 with both halves over the same bytes; either half altered,
// or the hybrid kid on a /2, does not verify.
func TestHybrid_NewAttachSignVerify(t *testing.T) {
	k, _, _ := mustHybridKey(t)
	if !k.CanSignHybrid() || k.HybridKeyID() == k.KeyID() || len(k.HybridKeyID()) != 32 {
		t.Fatalf("hybrid kid %q (Ed25519 kid %q), can sign %v", k.HybridKeyID(), k.KeyID(), k.CanSignHybrid())
	}
	st := auditreceipt.Statement{Format: auditreceipt.CheckpointFormatHybrid, Kid: k.HybridKeyID(), AlgSet: auditreceipt.AlgHybrid,
		SeqLo: 1, SeqHi: 1, Rows: 1, HeadHash: fakeHash(1), Digest: fakeHash(2), SeqDigest: fakeHash(3), SignedAt: t0.Format(time.RFC3339Nano)}
	msg := st.Bytes()
	ed, ml, err := k.SignHybrid(msg)
	if err != nil || !k.VerifyStatement(st, msg, ed, ml) {
		t.Fatalf("SignHybrid: %v, verifies %v", err, err == nil && k.VerifyStatement(st, msg, ed, ml))
	}
	badML := append([]byte{}, ml...)
	badML[7] ^= 1
	badEd := append([]byte{}, ed...)
	badEd[7] ^= 1
	if k.VerifyStatement(st, msg, ed, badML) || k.VerifyStatement(st, msg, badEd, ml) || k.VerifyStatement(st, msg, ed, nil) {
		t.Fatal("a /3 with one half altered or missing verified")
	}
	st.Format, st.AlgSet = auditreceipt.CheckpointFormat, ""
	msg = st.Bytes()
	if k.VerifyStatement(st, msg, k.Sign(msg), nil) {
		t.Fatal("the hybrid kid validated a /2")
	}
}

// rc12KeyFile is the Ed25519 secret as v0.11.0-rc.12 decodes it (keyring.go there), DisallowUnknownFields.
type rc12KeyFile struct {
	Current struct {
		Seed      []byte    `json:"seed"`
		CreatedAt time.Time `json:"created_at"`
	} `json:"current"`
	Previous []struct {
		PublicKey  []byte    `json:"public_key"`
		Kid        string    `json:"kid"`
		CreatedAt  time.Time `json:"created_at"`
		ReplacedAt time.Time `json:"replaced_at"`
		Retired    bool      `json:"retired"`
	} `json:"previous"`
}

// TestHybrid_SeparateSecretKeepsRollback: after a rotation with a hybrid key, the Ed25519 secret still decodes
// strictly as an earlier release reads it, and the ML-DSA seed is only in the separate value.
func TestHybrid_SeparateSecretKeepsRollback(t *testing.T) {
	_, edRaw, hRaw := mustHybridKey(t)
	edNext, hNext, err := RotateWithHybrid(edRaw, hRaw, false, t0.Add(time.Hour))
	if err != nil || hNext == nil {
		t.Fatalf("RotateWithHybrid: %v (hybrid value %d bytes)", err, len(hNext))
	}
	dec := json.NewDecoder(bytes.NewReader(edNext))
	dec.DisallowUnknownFields()
	var old rc12KeyFile
	if err := dec.Decode(&old); err != nil {
		t.Fatalf("the Ed25519 value no longer decodes as an earlier release reads it: %v", err)
	}
	if strings.Contains(string(edNext), "mldsa") || !strings.Contains(string(hNext), "public_key_mldsa") {
		t.Fatal("the ML-DSA material is not confined to the separate value")
	}
}

// TestHybrid_RotationEndorsedByOutgoingKey: a rotation makes a new pair endorsed by the outgoing pinned key, so
// the fetched key file extends the pinned keys/1 file; old /3 checkpoints still verify. With -retire-previous
// the pair is endorsed by the new key, the old pair is retired, and the pinned file no longer vouches for it.
func TestHybrid_RotationEndorsedByOutgoingKey(t *testing.T) {
	k, edRaw, hRaw := mustHybridKey(t)
	pinnedEd := mustLoad(t, edRaw)
	pinned := auditreceipt.KeysFile(pinnedEd.PublicKeys())
	if pinned.Format != auditreceipt.KeysFormat {
		t.Fatalf("an Ed25519-only key served %q", pinned.Format)
	}
	oldKid := k.HybridKeyID()
	for _, retire := range []bool{false, true} {
		edNext, hNext, err := RotateWithHybrid(edRaw, hRaw, retire, t0.Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		next := mustLoad(t, edNext)
		if err := next.AttachHybrid(hNext); err != nil {
			t.Fatalf("retire=%v: AttachHybrid: %v", retire, err)
		}
		if next.HybridKeyID() == oldKid || !next.CanSignHybrid() || next.Retired(oldKid) != retire {
			t.Fatalf("retire=%v: new kid %s, old retired %v", retire, next.HybridKeyID(), next.Retired(oldKid))
		}
		if _, _, ok := next.hybridPublic(oldKid); !ok {
			t.Fatalf("retire=%v: the replaced pair is gone", retire)
		}
		fetched := auditreceipt.KeysFile(next.PublicKeys())
		if fetched.Format != auditreceipt.KeysFormatHybrid || len(fetched.Keys) != 4 {
			t.Fatalf("retire=%v: key file %s with %d keys", retire, fetched.Format, len(fetched.Keys))
		}
		problems := auditreceipt.CheckKeysExtend(pinned, fetched)
		if retire == (len(problems) == 0) {
			t.Fatalf("retire=%v: CheckKeysExtend = %v", retire, problems)
		}
	}
}

// TestHybrid_HybridToHybridRotationSignsBothHalves: once the outgoing key has a pair, the next pair's
// endorsement is signed by both the outgoing Ed25519 key and that pair's ML-DSA-87 half, and a verifier holding
// the pair requires both. Either signature altered or the ML-DSA one dropped is refused, and so is a pair
// introduced by someone holding only the outgoing Ed25519 key. With -retire-previous the outgoing key endorses
// nothing, so the new pair carries no ML-DSA endorsement and needs re-pinning out of band.
func TestHybrid_HybridToHybridRotationSignsBothHalves(t *testing.T) {
	k, edRaw, hRaw := mustHybridKey(t)
	pinned := auditreceipt.KeysFile(k.PublicKeys())
	edNext, hNext, err := RotateWithHybrid(edRaw, hRaw, false, t0.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	next := mustLoad(t, edNext)
	if err := next.AttachHybrid(hNext); err != nil {
		t.Fatal(err)
	}
	fetched := auditreceipt.KeysFile(next.PublicKeys())
	if p := auditreceipt.CheckKeysExtend(pinned, fetched); len(p) != 0 {
		t.Fatalf("a hybrid-to-hybrid rotation: %v", p)
	}
	at := slices.IndexFunc(fetched.Keys, func(e auditreceipt.PublicKey) bool { return e.Kid == next.HybridKeyID() })
	e, err := auditreceipt.ParseEndorsement(fetched.Keys[at].Endorsement)
	if err != nil || e.EndorsedBy != k.KeyID() || e.EndorsedByHybrid != k.HybridKeyID() || len(fetched.Keys[at].EndorsementSignatureMLDSA) == 0 {
		t.Fatalf("the new pair's endorsement %+v (%v) is not by both halves of the outgoing pair", e, err)
	}

	flip := func(b []byte) []byte { b = append([]byte{}, b...); b[3] ^= 1; return b }
	for name, mut := range map[string]func(*auditreceipt.PublicKey){
		"Ed25519 half altered": func(e *auditreceipt.PublicKey) { e.EndorsementSignature = flip(e.EndorsementSignature) },
		"ML-DSA half altered":  func(e *auditreceipt.PublicKey) { e.EndorsementSignatureMLDSA = flip(e.EndorsementSignatureMLDSA) },
		"ML-DSA half dropped":  func(e *auditreceipt.PublicKey) { e.EndorsementSignatureMLDSA = nil },
	} {
		f := auditreceipt.Keys{Format: fetched.Format, Keys: slices.Clone(fetched.Keys)}
		mut(&f.Keys[at])
		if p := auditreceipt.CheckKeysExtend(pinned, f); len(p) == 0 {
			t.Errorf("%s: accepted", name)
		}
	}

	// A forger with the outgoing Ed25519 key only: a pair of their own, endorsed by it alone, under the same
	// Ed25519 key (as a first pair is) and under a new one.
	for name, pairEd := range map[string]*Key{"same Ed25519 key": k, "new Ed25519 key": next} {
		forged := mustLoad(t, edRaw)
		raw, err := newHybridFile(pairEd, forged, nil, nil, t0.Add(2*time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		var hf hybridFile
		if err := json.Unmarshal(raw, &hf); err != nil {
			t.Fatal(err)
		}
		entry := hybridEntry(pairEd.PublicKey(), hf.Current.PublicKeyMLDSA, t0, nil, false, hf.Current.endorsed)
		f := auditreceipt.Keys{Format: pinned.Format, Keys: append(slices.Clone(pinned.Keys), entry)}
		if pairEd == next {
			f.Keys = append(f.Keys, publicKey(next.PublicKey(), t0, nil, false))
		}
		p := auditreceipt.CheckKeysExtend(pinned, f)
		if len(p) == 0 || !strings.Contains(strings.Join(p, "; "), "not signed by it") {
			t.Errorf("%s: a pair endorsed by the outgoing Ed25519 key alone: %v", name, p)
		}
	}

	_, hRetire, err := RotateWithHybrid(edRaw, hRaw, true, t0.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	var hf hybridFile
	if err := json.Unmarshal(hRetire, &hf); err != nil {
		t.Fatal(err)
	}
	if e, _ := auditreceipt.ParseEndorsement(hf.Current.Endorsement); e.EndorsedByHybrid != "" || hf.Current.EndorsementSignatureMLDSA != nil {
		t.Fatalf("a retiring rotation's pair is endorsed by the retired pair: %+v", e)
	}
}

// TestHybrid_StaleAfterEarlierReleaseRotation: an earlier release's rotation replaces the Ed25519 key without
// the hybrid value. The pair is then stale: it still verifies the /3 checkpoints it signed, nothing is signed
// with it, and the signer writes /2.
func TestHybrid_StaleAfterEarlierReleaseRotation(t *testing.T) {
	ctx := context.Background()
	st := &fakeStore{}
	s, _ := newTestSigner(t, st)
	k, edRaw, hRaw := mustHybridKey(t)
	s.Key, s.Capability = k, &fakeCapability{all: true}
	s.Tick(ctx)
	st.appendRows(2)
	s.Tick(ctx)
	if len(st.cps) != 1 || formatOf(t, st.cps[0]) != auditreceipt.CheckpointFormatHybrid {
		t.Fatalf("checkpoints %+v, want one /3", st.cps)
	}

	rotated, err := Rotate(edRaw, false, t0.Add(time.Hour)) // what an earlier release's rotation writes
	if err != nil {
		t.Fatal(err)
	}
	b, _ := newTestSigner(t, st)
	b.Key, b.Capability = mustLoad(t, rotated), &fakeCapability{all: true}
	if err := b.Key.AttachHybrid(hRaw); !errors.Is(err, ErrHybridStale) {
		t.Fatalf("AttachHybrid after an earlier release's rotation = %v, want ErrHybridStale", err)
	}
	if b.Key.CanSignHybrid() || CapabilityOf(b.Key) != auditreceipt.AlgEd25519 {
		t.Fatal("a stale pair still signs")
	}
	st.appendRows(2)
	b.Tick(ctx)
	if len(st.cps) != 2 || formatOf(t, st.cps[1]) != auditreceipt.CheckpointFormat || b.Status.Snapshot().Failures[ReasonForeignRow] != 0 {
		t.Fatalf("after the stale pair: %d checkpoints, status %+v", len(st.cps), b.Status.Snapshot())
	}
	if rep := auditreceipt.VerifyBundle(exportOf(st), auditreceipt.KeysFile(b.Key.PublicKeys())); !rep.OK() {
		t.Fatalf("offline verify across the stale pair: %+v", rep.Failures)
	}

	// The next rotation by this release: the stale pair endorses the new pair, so a key file that pinned the
	// stale pair and the earlier release's key (re-pinned out of band) still extends.
	pinned := auditreceipt.KeysFile(b.Key.PublicKeys())
	edNext, hNext, err := RotateWithHybrid(rotated, hRaw, false, t0.Add(2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	next := mustLoad(t, edNext)
	if err := next.AttachHybrid(hNext); err != nil {
		t.Fatal(err)
	}
	if p := auditreceipt.CheckKeysExtend(pinned, auditreceipt.KeysFile(next.PublicKeys())); len(p) != 0 {
		t.Fatalf("the rotation after an earlier release's rotation: %v", p)
	}
}

// TestCheckpointLoop_V3OnlyWhenEveryReplicaCapable: with mixed replicas (one not capable, as a FIPS replica or
// an earlier release is) the signer writes /2; once every replica is capable, /3; when one stops being capable,
// /2 again, chained to the /3. The mixed export verifies offline, and the /3 announcement row carries both keys
// and both signatures.
func TestCheckpointLoop_V3OnlyWhenEveryReplicaCapable(t *testing.T) {
	ctx := context.Background()
	st := &fakeStore{}
	s, rec := newTestSigner(t, st)
	k, _, _ := mustHybridKey(t)
	capab := &fakeCapability{}
	s.Key, s.Capability = k, capab
	s.Tick(ctx)
	want := []string{auditreceipt.CheckpointFormat, auditreceipt.CheckpointFormatHybrid, auditreceipt.CheckpointFormat}
	for i, all := range []bool{false, true, false} {
		capab.all = all
		st.appendRows(3)
		s.Tick(ctx)
		if got := formatOf(t, st.cps[i]); got != want[i] {
			t.Fatalf("checkpoint %d (all capable %v) is %s, want %s", i, all, got, want[i])
		}
	}
	c := st.cps[1]
	if c.Kid != k.HybridKeyID() || c.AlgSet != auditreceipt.AlgHybrid || len(c.SignatureMLDSA) != 4627 || len(c.Signature) != 64 {
		t.Fatalf("the /3 row: kid %s alg %q signatures %d/%d", c.Kid, c.AlgSet, len(c.Signature), len(c.SignatureMLDSA))
	}
	if rep := auditreceipt.VerifyBundle(exportOf(st), auditreceipt.KeysFile(k.PublicKeys())); !rep.OK() {
		t.Fatalf("offline verify of the mixed export: %+v", rep.Failures)
	}
	var ann map[string]string
	for _, ev := range rec.events {
		var d map[string]any
		_ = json.Unmarshal(ev.Data, &d)
		if d["statement"] == c.Statement {
			ann = map[string]string{}
			for _, f := range []string{"public_key", "public_key_mldsa", "signature", "signature_mldsa", "alg_set"} {
				ann[f], _ = d[f].(string)
			}
		}
	}
	if ann == nil || ann["alg_set"] != auditreceipt.AlgHybrid || ann["public_key_mldsa"] != base64.StdEncoding.EncodeToString(k.HybridPublicKey()) ||
		ann["signature_mldsa"] != base64.StdEncoding.EncodeToString(c.SignatureMLDSA) || ann["public_key"] == "" || ann["signature"] == "" {
		t.Fatalf("the /3 announcement row: %v", ann)
	}
}

// TestCheckpointLoop_StartingReplicaSkipsAfterV3: after a /3, a tick where the only replicas holding /3 back
// are starting (no row yet, a young session) signs nothing, so no /2 follows the /3; once the replica's row says
// hybrid the next checkpoint is /3. Before any /3, the same answer signs /2, and a replica that is not starting
// gets a /2 after a /3 as before.
func TestCheckpointLoop_StartingReplicaSkipsAfterV3(t *testing.T) {
	ctx := context.Background()
	st := &fakeStore{}
	s, _ := newTestSigner(t, st)
	k, _, _ := mustHybridKey(t)
	capab := &fakeCapability{starting: true}
	s.Key, s.Capability = k, capab
	s.Tick(ctx)
	st.appendRows(2)
	s.Tick(ctx)
	if len(st.cps) != 1 || formatOf(t, st.cps[0]) != auditreceipt.CheckpointFormat {
		t.Fatalf("before any /3, a starting replica: %d checkpoints, want one /2", len(st.cps))
	}
	capab.all, capab.starting = true, false
	st.appendRows(2)
	s.Tick(ctx)
	if len(st.cps) != 2 || formatOf(t, st.cps[1]) != auditreceipt.CheckpointFormatHybrid {
		t.Fatalf("every replica capable: %d checkpoints, want a /3 second", len(st.cps))
	}

	capab.all, capab.starting = false, true
	st.appendRows(2)
	s.Tick(ctx)
	s.Tick(ctx)
	if len(st.cps) != 2 || s.latched {
		t.Fatalf("after a /3 with only a starting replica not capable: %d checkpoints (latched %v), want no new one", len(st.cps), s.latched)
	}
	capab.all, capab.starting = true, false
	s.Tick(ctx)
	if len(st.cps) != 3 || formatOf(t, st.cps[2]) != auditreceipt.CheckpointFormatHybrid {
		t.Fatalf("the starting replica's row came: %d checkpoints, want a /3 third", len(st.cps))
	}

	capab.all, capab.starting = false, false
	st.appendRows(2)
	s.Tick(ctx)
	if len(st.cps) != 4 || formatOf(t, st.cps[3]) != auditreceipt.CheckpointFormat {
		t.Fatalf("after a /3 with a replica that is not starting: %d checkpoints, want a /2 fourth", len(st.cps))
	}

	// A replica that stays starting (one restarting before its first row): MaxStartWaits ticks wait, counted
	// in Status, then the next tick writes /2.
	capab.all, capab.starting = true, false
	st.appendRows(2)
	s.Tick(ctx)
	if len(st.cps) != 5 || formatOf(t, st.cps[4]) != auditreceipt.CheckpointFormatHybrid {
		t.Fatalf("every replica capable again: %d checkpoints, want a /3 fifth", len(st.cps))
	}
	waitsBefore := s.Status.Snapshot().Failures[ReasonHybridStartWait]
	capab.all, capab.starting = false, true
	st.appendRows(2)
	for range MaxStartWaits {
		s.Tick(ctx)
	}
	if len(st.cps) != 5 || s.Status.Snapshot().Failures[ReasonHybridStartWait]-waitsBefore != MaxStartWaits {
		t.Fatalf("%d waits: %d checkpoints, %d counted; want none written and %d counted", MaxStartWaits, len(st.cps),
			s.Status.Snapshot().Failures[ReasonHybridStartWait]-waitsBefore, MaxStartWaits)
	}
	s.Tick(ctx)
	if len(st.cps) != 6 || formatOf(t, st.cps[5]) != auditreceipt.CheckpointFormat {
		t.Fatalf("after %d waits: %d checkpoints, want a /2 sixth", MaxStartWaits, len(st.cps))
	}
}

// TestCheckpointLoop_CapabilityErrorOrNoneWritesV2: an unreadable capability, or none wired, means layout 2.
func TestCheckpointLoop_CapabilityErrorOrNoneWritesV2(t *testing.T) {
	ctx := context.Background()
	for name, capab := range map[string]Capability{"read error": &fakeCapability{all: true, err: errors.New("down")}, "none": nil} {
		st := &fakeStore{}
		s, _ := newTestSigner(t, st)
		k, _, _ := mustHybridKey(t)
		s.Key, s.Capability = k, capab
		s.Tick(ctx)
		st.appendRows(2)
		s.Tick(ctx)
		if len(st.cps) != 1 || formatOf(t, st.cps[0]) != auditreceipt.CheckpointFormat {
			t.Fatalf("%s: %+v, want one /2", name, st.cps)
		}
	}
}

// TestCheckpointLoop_RequireHybridSignsNoV2: with RequireHybrid, a tick that cannot write /3 writes nothing and
// counts hybrid_unavailable; once every replica is capable it writes /3.
func TestCheckpointLoop_RequireHybridSignsNoV2(t *testing.T) {
	ctx := context.Background()
	st := &fakeStore{}
	s, _ := newTestSigner(t, st)
	k, _, _ := mustHybridKey(t)
	capab := &fakeCapability{}
	s.Key, s.Capability, s.RequireHybrid = k, capab, true
	s.Tick(ctx)
	st.appendRows(2)
	s.Tick(ctx)
	if st.inserts != 0 || s.Status.Snapshot().Failures[ReasonHybridUnavailable] != 1 {
		t.Fatalf("inserts=%d status=%+v, want nothing signed and one hybrid_unavailable", st.inserts, s.Status.Snapshot())
	}
	capab.all = true
	s.Tick(ctx)
	if st.inserts != 1 || formatOf(t, st.cps[0]) != auditreceipt.CheckpointFormatHybrid {
		t.Fatalf("inserts=%d, want one /3", st.inserts)
	}
}

// TestCheckpointLoop_RequireHybridOldReplicaRestarts is the activation barrier: with WARDYN_AUDIT_REQUIRE_HYBRID
// on every replica of this release, once a /3 is written no /2 follows it. A replica of an earlier release that
// starts after the /3 (modelled by a signer holding the same Ed25519 key but not the pair, which cannot read the
// /3 as its own, as rc12Parse cannot parse it) latches on it and writes nothing; while it is live the strict
// replicas sign nothing either; when it is gone they chain /3 onto /3. A replica of this release with no
// capability row also writes nothing under require. Without require it writes a /2 after the /3, and
// --require-hybrid-from names that /2 a failure. A rollback to the earlier release is that latch: it stops
// signing and writes no /2.
func TestCheckpointLoop_RequireHybridOldReplicaRestarts(t *testing.T) {
	ctx := context.Background()
	st := &fakeStore{}
	a, _ := newTestSigner(t, st)
	k, edRaw, _ := mustHybridKey(t)
	capab := &fakeCapability{all: true}
	a.Key, a.Capability, a.RequireHybrid = k, capab, true
	a.Tick(ctx)
	st.appendRows(2)
	a.Tick(ctx)
	if len(st.cps) != 1 || formatOf(t, st.cps[0]) != auditreceipt.CheckpointFormatHybrid {
		t.Fatalf("activation: %d checkpoints, want one /3", len(st.cps))
	}
	firstHybrid := st.cps[0].SeqLo
	if rc12Parse(st.cps[0].Statement) == nil {
		t.Fatal("an earlier release's decoder accepts the /3")
	}

	// The old replica restarts: it is live with no capability row.
	capab.all = false
	st.appendRows(2)
	a.Tick(ctx)
	old, _ := newTestSigner(t, st)
	old.Key = mustLoad(t, edRaw)
	old.Tick(ctx)
	noRow, _ := newTestSigner(t, st)
	noRow.Key, noRow.Capability, noRow.RequireHybrid = k, &fakeCapability{err: errors.New("no capability row")}, true
	noRow.Tick(ctx)
	if len(st.cps) != 1 || !old.latched || old.Status.Snapshot().Failures[ReasonForeignRow] != 1 ||
		a.Status.Snapshot().Failures[ReasonHybridUnavailable] != 1 || noRow.Status.Snapshot().Failures[ReasonHybridUnavailable] != 1 {
		t.Fatalf("while the old replica is live: %d checkpoints, old latched %v, strict %+v, no-row %+v; want nothing written",
			len(st.cps), old.latched, a.Status.Snapshot(), noRow.Status.Snapshot())
	}

	// It is gone again: /3 chained onto /3, and the export passes --require-hybrid-from.
	capab.all = true
	a.Tick(ctx)
	if len(st.cps) != 2 || formatOf(t, st.cps[1]) != auditreceipt.CheckpointFormatHybrid {
		t.Fatalf("after the old replica left: %d checkpoints, want a second /3", len(st.cps))
	}
	keys := auditreceipt.KeysFile(k.PublicKeys())
	if rep := auditreceipt.VerifyBundleWith(exportOf(st), keys, auditreceipt.VerifyOptions{RequireHybridFrom: firstHybrid}); !rep.OK() {
		t.Fatalf("the strict chain under --require-hybrid-from: %+v", rep.Failures)
	}

	// Without require, a replica with no capability row writes a /2 after the /3; the floor names it.
	loose, _ := newTestSigner(t, st)
	loose.Key, loose.Capability = k, &fakeCapability{err: errors.New("no capability row")}
	st.appendRows(2)
	loose.Tick(ctx)
	if len(st.cps) != 3 || formatOf(t, st.cps[2]) != auditreceipt.CheckpointFormat {
		t.Fatalf("an opportunistic replica: %d checkpoints, want a /2 third", len(st.cps))
	}
	rep := auditreceipt.VerifyBundleWith(exportOf(st), keys, auditreceipt.VerifyOptions{RequireHybridFrom: firstHybrid})
	if rep.OK() || rep.Failures[0].Reason != auditreceipt.ReasonHybridRequired || rep.Failures[0].Checkpoint != 2 {
		t.Fatalf("the /2 after the /3 under --require-hybrid-from: %+v, want hybrid_required on checkpoint 2", rep.Failures)
	}
}

// TestCheckpointLoop_TamperedHybridLatches: a newest /3 with either half altered, a /2 under the hybrid kid, or
// columns that differ from the statement's algorithm set is not this install's: the signer latches.
func TestCheckpointLoop_TamperedHybridLatches(t *testing.T) {
	ctx := context.Background()
	for name, mut := range map[string]func(k *Key, c *Checkpoint){
		"Ed25519 half": func(_ *Key, c *Checkpoint) { c.Signature = append([]byte{}, c.Signature...); c.Signature[3] ^= 1 },
		"ML-DSA half": func(_ *Key, c *Checkpoint) {
			c.SignatureMLDSA = append([]byte{}, c.SignatureMLDSA...)
			c.SignatureMLDSA[3] ^= 1
		},
		"alg column": func(_ *Key, c *Checkpoint) { c.AlgSet = "" },
		"downgraded to /2": func(k *Key, c *Checkpoint) {
			stm, _ := auditreceipt.ParseStatement(c.Statement)
			stm.Format, stm.AlgSet = auditreceipt.CheckpointFormat, ""
			c.Statement, c.AlgSet, c.SignatureMLDSA = string(stm.Bytes()), "", nil
			c.Signature = k.Sign([]byte(c.Statement))
		},
	} {
		st := &fakeStore{}
		s, _ := newTestSigner(t, st)
		k, _, _ := mustHybridKey(t)
		s.Key, s.Capability = k, &fakeCapability{all: true}
		s.Tick(ctx)
		st.appendRows(2)
		s.Tick(ctx)
		mut(k, &st.cps[0])
		b, _ := newTestSigner(t, st)
		b.Key, b.Capability = k, &fakeCapability{all: true}
		st.appendRows(1)
		b.Tick(ctx)
		if !b.latched || b.Status.Snapshot().Failures[ReasonForeignRow] != 1 || len(st.cps) != 1 {
			t.Errorf("%s: latched=%v status=%+v checkpoints=%d", name, b.latched, b.Status.Snapshot(), len(st.cps))
		}
	}
}

// TestCheckpointLoop_EarlierReleaseLatchesOnV3: a replica of an earlier release decodes statements as rc12Parse
// does, so the /3 the capable replicas write is a statement it cannot parse; its signer (like this one, for an
// unparseable statement) treats that as a foreign row and latches (checkpointer.go classify, foreign verdict).
func TestCheckpointLoop_EarlierReleaseLatchesOnV3(t *testing.T) {
	ctx := context.Background()
	st := &fakeStore{}
	s, _ := newTestSigner(t, st)
	k, _, _ := mustHybridKey(t)
	s.Key, s.Capability = k, &fakeCapability{all: true}
	s.Tick(ctx)
	st.appendRows(2)
	s.Tick(ctx)
	if err := rc12Parse(st.cps[0].Statement); err == nil {
		t.Fatal("an earlier release's decoder accepts the /3")
	}
	// The same verdict here for a statement this release cannot parse.
	st.cps[0].Statement = strings.Replace(st.cps[0].Statement, auditreceipt.CheckpointFormatHybrid, "wardyn-audit-checkpoint/4", 1)
	b, _ := newTestSigner(t, st)
	b.Key = k
	st.appendRows(1)
	b.Tick(ctx)
	if !b.latched || b.Status.Snapshot().Failures[ReasonForeignRow] != 1 {
		t.Fatalf("an unparseable newest checkpoint did not latch: %+v", b.Status.Snapshot())
	}
}

// rc12Parse decodes a statement as v0.11.0-rc.12 does: its ten fields only, DisallowUnknownFields, format
// checkpoint/2.
func rc12Parse(text string) error {
	dec := json.NewDecoder(strings.NewReader(text))
	dec.DisallowUnknownFields()
	var s struct {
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
	if err := dec.Decode(&s); err != nil {
		return err
	}
	if s.Format != "wardyn-audit-checkpoint/2" {
		return errors.New("format")
	}
	return nil
}

// TestCapability_Announcements: CapabilityOf names what a replica can sign, and RunCapability writes it at once.
func TestCapability_Announcements(t *testing.T) {
	k, _, _ := mustHybridKey(t)
	if CapabilityOf(nil) != CapNone || CapabilityOf(k) != auditreceipt.AlgHybrid || CapabilityOf(mustLoad(t, mustNewKey(t))) != auditreceipt.AlgEd25519 {
		t.Fatal("CapabilityOf")
	}
	ctx, cancel := context.WithCancel(context.Background())
	f := &chanCapability{ch: make(chan string, 1)}
	done := make(chan struct{})
	go func() { RunCapability(ctx, f, auditreceipt.AlgHybrid); close(done) }()
	select {
	case got := <-f.ch:
		if got != auditreceipt.AlgHybrid {
			t.Fatalf("announced %q", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("RunCapability announced nothing at once")
	}
	cancel()
	<-done
}

// chanCapability hands each announcement to ch, dropping it when ch is full.
type chanCapability struct{ ch chan string }

func (c *chanCapability) Announce(_ context.Context, algSet string) error {
	select {
	case c.ch <- algSet:
	default:
	}
	return nil
}

func (c *chanCapability) AllHybrid(context.Context, time.Duration) (bool, bool, error) {
	return false, false, nil
}

// fipsFixture is testdata/fips_hybrid_fixture.json, made once on a standard build: the Ed25519 and hybrid keys'
// stored values, and the /3 checkpoint that key signed over the fake rows 1-2 (seq_lo 1, no prev, signed at t0).
type fipsFixture struct {
	EdKey          []byte `json:"ed_key"`
	HybridKey      []byte `json:"hybrid_key"`
	Statement      string `json:"statement"`
	Signature      []byte `json:"signature"`
	SignatureMLDSA []byte `json:"signature_mldsa"`
}

// TestFIPS_StandardBuildFixture runs in FIPS mode: natively in a build with GOFIPS140 set (the -fips image's
// frozen FIPS 140-3 module v1.0.0, which has no ML-DSA), else in a re-run of this test binary with
// GODEBUG=fips140=on. It holds values a standard replica stored (fipsChecks).
func TestFIPS_StandardBuildFixture(t *testing.T) {
	if fips140.Enabled() {
		fipsChecks(t)
		return
	}
	if os.Getenv("WARDYN_AUDITSIGN_FIPS_CHILD") == "1" {
		t.Fatal("GODEBUG=fips140=on did not turn FIPS mode on")
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestFIPS_StandardBuildFixture$", "-test.count=1", "-test.v")
	cmd.Env = append(os.Environ(), "WARDYN_AUDITSIGN_FIPS_CHILD=1", "GODEBUG=fips140=on")
	out, err := cmd.CombinedOutput()
	if err != nil || !bytes.Contains(out, []byte("--- PASS: TestFIPS_StandardBuildFixture")) {
		t.Fatalf("fips140=on child: %v\n%s", err, out)
	}
}

// fipsChecks: a FIPS replica is never hybrid capable and refuses to make a pair. With a standard replica's
// stored pair attached it announces Ed25519 and signs nothing hybrid. It chains onto the newest /3 a standard
// replica wrote and writes /2 under the Ed25519 kid even when every replica reports capable. It checks the /3's
// Ed25519 half always, and its ML-DSA half only where the module has ML-DSA: under the frozen v1.0.0 module a
// /3 whose ML-DSA half is altered is still chained to.
func fipsChecks(t *testing.T) {
	if HybridCapable() {
		t.Fatal("HybridCapable in FIPS mode")
	}
	if _, err := NewHybrid(mustLoad(t, mustNewKey(t)), t0); err == nil {
		t.Fatal("NewHybrid made a pair in FIPS mode")
	}
	raw, err := os.ReadFile("testdata/fips_hybrid_fixture.json")
	if err != nil {
		t.Fatal(err)
	}
	var fx fipsFixture
	if err := json.Unmarshal(raw, &fx); err != nil {
		t.Fatal(err)
	}
	k := mustLoad(t, fx.EdKey)
	if err := k.AttachHybrid(fx.HybridKey); err != nil {
		t.Fatalf("AttachHybrid in FIPS mode: %v", err)
	}
	if k.CanSignHybrid() || CapabilityOf(k) != auditreceipt.AlgEd25519 || k.HybridKeyID() == "" {
		t.Fatalf("a FIPS replica signs or announces hybrid, or lost the pair's kid %q", k.HybridKeyID())
	}
	flip := func(b []byte) []byte { b = append([]byte{}, b...); b[3] ^= 1; return b }
	for name, tc := range map[string]struct {
		sig, sigML []byte
		chain      bool
	}{
		"genuine /3":           {fx.Signature, fx.SignatureMLDSA, true},
		"Ed25519 half altered": {flip(fx.Signature), fx.SignatureMLDSA, false},
		"ML-DSA half altered":  {fx.Signature, flip(fx.SignatureMLDSA), !mldsaAvailable()},
	} {
		st := &fakeStore{}
		st.appendRows(2)
		st.cps = append(st.cps, Checkpoint{SeqLo: 1, SeqHi: 2, Kid: k.HybridKeyID(), Statement: fx.Statement, Signature: tc.sig,
			AlgSet: auditreceipt.AlgHybrid, SignatureMLDSA: tc.sigML})
		s, _ := newTestSigner(t, st)
		s.Key, s.Capability = k, &fakeCapability{all: true}
		st.appendRows(2)
		s.Tick(context.Background())
		if !tc.chain {
			if !s.latched || len(st.cps) != 1 {
				t.Errorf("%s: latched %v, %d checkpoints; want a latch and no new checkpoint", name, s.latched, len(st.cps))
			}
			continue
		}
		if s.latched || len(st.cps) != 2 {
			t.Fatalf("%s: latched %v, %d checkpoints, status %+v; want a chained /2", name, s.latched, len(st.cps), s.Status.Snapshot())
		}
		c := st.cps[1]
		got, err := auditreceipt.ParseStatement(c.Statement)
		if err != nil || got.Format != auditreceipt.CheckpointFormat || c.Kid != k.KeyID() || c.SignatureMLDSA != nil ||
			got.Prev != auditreceipt.StatementHash(fx.Statement) {
			t.Fatalf("%s: the FIPS replica wrote %s under kid %s (Ed25519 kid %s), err %v", name, got.Format, c.Kid, k.KeyID(), err)
		}
	}
	t.Logf("ML-DSA available in this FIPS module: %v", mldsaAvailable())
}
