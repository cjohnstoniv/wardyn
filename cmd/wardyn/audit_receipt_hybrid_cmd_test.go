// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/auditreceipt"
	"github.com/cjohnstoniv/wardyn/internal/auditsign"
)

// writeHybridExport writes a checkpoint export of /2, /3, /2 (seq 1-4, 5-8, 9-12), signed as a standard replica
// signs them, and the keys/2 file that pins both keys; it returns their paths.
func writeHybridExport(t *testing.T) (bundle, keys string) {
	t.Helper()
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	raw, err := auditsign.NewKey(now)
	if err != nil {
		t.Fatal(err)
	}
	key, err := auditsign.Load(raw)
	if err != nil {
		t.Fatal(err)
	}
	hraw, err := auditsign.NewHybrid(key, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := key.AttachHybrid(hraw); err != nil {
		t.Fatal(err)
	}
	b := auditreceipt.Bundle{Format: auditreceipt.CheckpointsFormat}
	prevText, prevHash := "", ""
	for i, hybrid := range []bool{false, true, false} {
		rows := receiptChain(int64(1+4*i), 4, prevHash, "run.start")
		seqs, hashes := make([]int64, 4), make([]string, 4)
		for j, r := range rows {
			seqs[j], hashes[j] = r.Seq, *r.RowHash
		}
		prev := ""
		if prevText != "" {
			prev = auditreceipt.StatementHash(prevText)
		}
		st := auditreceipt.Statement{Format: auditreceipt.CheckpointFormat, Kid: key.KeyID(), SeqLo: seqs[0], SeqHi: seqs[3], Rows: 4,
			HeadHash: hashes[3], Digest: auditreceipt.Fold(prev, hashes), SeqDigest: auditreceipt.SeqDigest(seqs, hashes), Prev: prev,
			SignedAt: "2026-12-01T00:00:00Z"}
		if hybrid {
			st.Format, st.Kid, st.AlgSet = auditreceipt.CheckpointFormatHybrid, key.HybridKeyID(), auditreceipt.AlgHybrid
		}
		c := auditreceipt.Checkpoint{Statement: string(st.Bytes())}
		if hybrid {
			if c.Signature, c.SignatureMLDSA, err = key.SignHybrid([]byte(c.Statement)); err != nil {
				t.Fatal(err)
			}
		} else {
			c.Signature = key.Sign([]byte(c.Statement))
		}
		b.Checkpoints = append(b.Checkpoints, c)
		prevText, prevHash = c.Statement, hashes[3]
	}
	dir := t.TempDir()
	bundle, keys = filepath.Join(dir, "export.json"), filepath.Join(dir, "keys.json")
	for path, v := range map[string]any{bundle: b, keys: auditreceipt.KeysFile(key.PublicKeys())} {
		raw, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return bundle, keys
}

// TestAuditVerify_HybridExportAndRequireHybridFrom: a mixed export verifies against a keys/2 file and names the
// hybrid checkpoint's algorithms; --require-hybrid-from fails the /2 written after the /3 with hybrid_required
// (exit 1); a negative seq is a usage error (exit 2).
func TestAuditVerify_HybridExportAndRequireHybridFrom(t *testing.T) {
	bundle, keys := writeHybridExport(t)
	out, _, code := runAudit(t, "audit", "verify", bundle, "--keys", keys)
	if code != 0 || !strings.Contains(out, "(ed25519+ml-dsa-87)") {
		t.Fatalf("mixed export: exit %d, output %q; want 0 naming the hybrid set", code, out)
	}
	out, _, code = runAudit(t, "audit", "verify", bundle, "--keys", keys, "--require-hybrid-from", "5")
	if code != 1 || !strings.Contains(out, "checkpoint 2 seq 9 hybrid_required") {
		t.Fatalf("--require-hybrid-from 5: exit %d, output %q; want 1 with hybrid_required on checkpoint 2", code, out)
	}
	if _, _, code := runAudit(t, "audit", "verify", bundle, "--keys", keys, "--require-hybrid-from", "-1"); code != 2 {
		t.Fatalf("--require-hybrid-from -1: exit %d, want 2", code)
	}
}
