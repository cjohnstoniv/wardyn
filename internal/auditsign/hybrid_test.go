// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package auditsign

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/auditreceipt"
)

// fakeCapability answers AllHybrid with all (or err) and records the announcements.
type fakeCapability struct {
	all       bool
	err       error
	announced []string
}

func (f *fakeCapability) Announce(_ context.Context, algSet string) error {
	f.announced = append(f.announced, algSet)
	return nil
}

func (f *fakeCapability) AllHybrid(context.Context, time.Duration) (bool, error) { return f.all, f.err }

// hybridKey is a loaded key with a fresh hybrid pair attached, and both stored values.
func mustHybridKey(t *testing.T) (*Key, []byte, []byte) {
	t.Helper()
	edRaw := mustNewKey(t)
	k := mustLoad(t, edRaw)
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

func (c *chanCapability) AllHybrid(context.Context, time.Duration) (bool, error) { return false, nil }

// TestHybridCapable_FIPSMode re-runs this test binary with GODEBUG=fips140=on, holding the stored values a
// standard replica made: a FIPS replica is never hybrid capable and refuses to make a pair; with the shared
// pair attached it announces Ed25519, chains onto the newest /3 a standard replica wrote, and writes /2 under the
// Ed25519 kid even when every replica reports capable.
func TestHybridCapable_FIPSMode(t *testing.T) {
	if os.Getenv("WARDYN_AUDITSIGN_FIPS_CHILD") == "1" {
		fipsChild(t)
		return
	}
	_, edRaw, hRaw := mustHybridKey(t)
	cmd := exec.Command(os.Args[0], "-test.run=^TestHybridCapable_FIPSMode$", "-test.count=1")
	cmd.Env = append(os.Environ(), "WARDYN_AUDITSIGN_FIPS_CHILD=1", "GODEBUG=fips140=on",
		"WARDYN_AUDITSIGN_FIPS_ED="+base64.StdEncoding.EncodeToString(edRaw), "WARDYN_AUDITSIGN_FIPS_HYBRID="+base64.StdEncoding.EncodeToString(hRaw))
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("fips140=on child: %v\n%s", err, out)
	}
}

func fipsChild(t *testing.T) {
	if HybridCapable() {
		t.Fatal("HybridCapable under fips140=on")
	}
	if _, err := NewHybrid(mustLoad(t, mustNewKey(t)), t0); err == nil {
		t.Fatal("NewHybrid made a pair under fips140=on")
	}
	edRaw, _ := base64.StdEncoding.DecodeString(os.Getenv("WARDYN_AUDITSIGN_FIPS_ED"))
	hRaw, _ := base64.StdEncoding.DecodeString(os.Getenv("WARDYN_AUDITSIGN_FIPS_HYBRID"))
	k := mustLoad(t, edRaw)
	if err := k.AttachHybrid(hRaw); err != nil {
		t.Fatalf("AttachHybrid under fips140=on: %v", err)
	}
	if k.CanSignHybrid() || CapabilityOf(k) != auditreceipt.AlgEd25519 {
		t.Fatal("a FIPS replica signs or announces hybrid")
	}

	// The newest stored checkpoint is a /3 a standard replica wrote over seq 1-2.
	ctx := context.Background()
	st := &fakeStore{}
	st.appendRows(2)
	stm := auditreceipt.Statement{Format: auditreceipt.CheckpointFormatHybrid, Kid: k.HybridKeyID(), AlgSet: auditreceipt.AlgHybrid,
		SeqLo: 1, SeqHi: 2, Rows: 2, HeadHash: fakeHash(2), Digest: auditreceipt.Fold("", []string{fakeHash(1), fakeHash(2)}),
		SeqDigest: auditreceipt.SeqDigest([]int64{1, 2}, []string{fakeHash(1), fakeHash(2)}), SignedAt: t0.Format(time.RFC3339Nano)}
	text := stm.Bytes()
	var sigML []byte
	if k.hybrid.sk != nil {
		var err error
		if sigML, err = k.hybrid.sk.Sign(nil, text, nil); err != nil {
			t.Fatal(err)
		}
	}
	st.cps = append(st.cps, Checkpoint{SeqLo: 1, SeqHi: 2, Kid: stm.Kid, Statement: string(text), Signature: k.Sign(text),
		AlgSet: auditreceipt.AlgHybrid, SignatureMLDSA: sigML})

	s, _ := newTestSigner(t, st)
	s.Key, s.Capability = k, &fakeCapability{all: true}
	st.appendRows(2)
	s.Tick(ctx)
	if s.latched || len(st.cps) < 2 {
		t.Fatalf("the FIPS replica did not chain onto the /3: latched %v, %d checkpoints, status %+v", s.latched, len(st.cps), s.Status.Snapshot())
	}
	c := st.cps[1]
	got, err := auditreceipt.ParseStatement(c.Statement)
	if err != nil || got.Format != auditreceipt.CheckpointFormat || c.Kid != k.KeyID() || got.Prev != auditreceipt.StatementHash(string(text)) {
		t.Fatalf("the FIPS replica wrote %s under kid %s (Ed25519 kid %s), err %v", got.Format, c.Kid, k.KeyID(), err)
	}
}
