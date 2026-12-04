// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/auditreceipt"
	"github.com/cjohnstoniv/wardyn/internal/auditsign"
	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/store"
)

// TestAuditReceiptKeys_HybridServesKeys2: once a hybrid key is attached the route serves keys/2, the Ed25519
// key and the hybrid key each naming its set, the hybrid one with both public keys and an endorsement that
// extends a keys/1 file pinned before it.
func TestAuditReceiptKeys_HybridServesKeys2(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	raw, err := auditsign.NewKey(now)
	if err != nil {
		t.Fatal(err)
	}
	key, err := auditsign.Load(raw)
	if err != nil {
		t.Fatal(err)
	}
	pinned := auditreceipt.KeysFile(key.PublicKeys())
	hybrid, err := auditsign.NewHybrid(key, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := key.AttachHybrid(hybrid); err != nil {
		t.Fatal(err)
	}

	w := newReceiptWorld(t, 3)
	h := newHarness(t)
	cfg := baseTestConfig(h, w.fake)
	cfg.OIDC = &oidc.Authenticator{}
	cfg.AuditReceiptKeys = key.PublicKeys
	srv := New(cfg)
	sec := ssoSession(t, "sub-sec", "sec@corp.example", oidc.RoleSecurityAdmin)
	rec := doSSO(t, srv, http.MethodGet, "/api/v1/audit/receipt-keys", sec, "")
	var keys auditreceipt.Keys
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &keys) != nil || keys.Format != auditreceipt.KeysFormatHybrid || len(keys.Keys) != 2 {
		t.Fatalf("keys = %d %s", rec.Code, rec.Body.String())
	}
	ed, hy := keys.Keys[0], keys.Keys[1]
	if ed.AlgSet != auditreceipt.AlgEd25519 || ed.Kid != key.KeyID() || ed.PublicKeyPEM == "" {
		t.Fatalf("Ed25519 entry = %+v", ed)
	}
	if hy.AlgSet != auditreceipt.AlgHybrid || hy.Kid != key.HybridKeyID() || !bytes.Equal(hy.PublicKeyMLDSA, key.HybridPublicKey()) ||
		hy.Endorsement == "" || len(hy.EndorsementSignature) != 64 {
		t.Fatalf("hybrid entry = %+v", hy)
	}
	if p := auditreceipt.CheckKeysExtend(pinned, keys); len(p) != 0 {
		t.Fatalf("the served keys/2 does not extend the pinned keys/1: %v", p)
	}
}

// TestSignedCheckpoints_CarryBothSignatures: the receipt and export bundles carry a /3 checkpoint's ML-DSA-87
// signature beside its Ed25519 one.
func TestSignedCheckpoints_CarryBothSignatures(t *testing.T) {
	out := signedCheckpoints([]store.AuditCheckpoint{{SeqLo: 1, SeqHi: 2, Statement: "s", Signature: []byte{1}, AlgSet: auditreceipt.AlgHybrid, SignatureMLDSA: []byte{2, 3}}})
	b := auditreceipt.CheckpointExport(out)
	if len(b.Checkpoints) != 1 || !bytes.Equal(b.Checkpoints[0].Signature, []byte{1}) || !bytes.Equal(b.Checkpoints[0].SignatureMLDSA, []byte{2, 3}) {
		t.Fatalf("export = %+v", b.Checkpoints)
	}
}
