// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/store"
)

// TestAuditCheckpoints_HybridColumnsRoundTrip: a checkpoint/2 is stored with both hybrid columns NULL and read
// back with neither; a checkpoint/3 keeps its algorithm set and its 4627-byte ML-DSA signature; a /3 whose
// signature has another length is refused by the table, and a stored /3 can be neither updated nor deleted.
func TestAuditCheckpoints_HybridColumnsRoundTrip(t *testing.T) {
	pool := chainProbeDB(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	sig := func(n int, b byte) []byte { return bytes.Repeat([]byte{b}, n) }

	v2 := store.AuditCheckpoint{SeqLo: 1, SeqHi: 10, Kid: "k1", Statement: `{"a":1}`, Signature: sig(64, 1)}
	v3 := store.AuditCheckpoint{SeqLo: 11, SeqHi: 20, Kid: "h1", Statement: `{"a":2}`, Signature: sig(64, 2),
		AlgSet: "ed25519+ml-dsa-87", SignatureMLDSA: sig(4627, 3)}
	for _, c := range []store.AuditCheckpoint{v2, v3} {
		if _, err := pg.InsertAuditCheckpoint(ctx, c); err != nil {
			t.Fatalf("insert %d-%d: %v", c.SeqLo, c.SeqHi, err)
		}
	}
	var nulls int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM audit_checkpoints WHERE seq_lo = 1 AND alg_set IS NULL AND signature_mldsa IS NULL`).Scan(&nulls); err != nil || nulls != 1 {
		t.Fatalf("the /2 row's hybrid columns: %d NULL rows, %v", nulls, err)
	}
	all, err := pg.AuditCheckpoints(ctx, 0, 10)
	if err != nil || len(all) != 2 {
		t.Fatalf("AuditCheckpoints = %+v, %v", all, err)
	}
	if all[0].AlgSet != "" || all[0].SignatureMLDSA != nil {
		t.Fatalf("the /2 read back with hybrid fields: %q %d", all[0].AlgSet, len(all[0].SignatureMLDSA))
	}
	if all[1].AlgSet != v3.AlgSet || !bytes.Equal(all[1].SignatureMLDSA, v3.SignatureMLDSA) {
		t.Fatalf("the /3 read back as %q with %d signature bytes", all[1].AlgSet, len(all[1].SignatureMLDSA))
	}
	short := v3
	short.SeqLo, short.SeqHi, short.SignatureMLDSA = 21, 30, sig(4626, 4)
	if _, err := pg.InsertAuditCheckpoint(ctx, short); err == nil || !strings.Contains(err.Error(), "audit_checkpoints_hybrid_pair") {
		t.Fatalf("a /3 with a 4626-byte ML-DSA signature: %v, want the hybrid pair CHECK", err)
	}
	for name, q := range map[string]string{
		"UPDATE": `UPDATE audit_checkpoints SET signature_mldsa = NULL, alg_set = NULL WHERE seq_lo = 11`,
		"DELETE": `DELETE FROM audit_checkpoints WHERE seq_lo = 11`,
	} {
		if _, err := pool.Exec(ctx, q); err == nil || !strings.Contains(err.Error(), "append-only") {
			t.Errorf("%s of a /3: %v, want the append-only refusal", name, err)
		}
	}
}

// labelledConn opens a connection to pool's database whose application name is label, as a wardynd replica's
// connections are labelled.
func labelledConn(t *testing.T, pool *pgxpool.Pool, label string) {
	t.Helper()
	cc := pool.Config().ConnConfig.Copy()
	cc.RuntimeParams["application_name"] = label
	conn, err := pgx.ConnectConfig(context.Background(), cc)
	if err != nil {
		t.Fatalf("connect as %s: %v", label, err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
}

// TestAuditSignerCapabilities_EveryLiveReplica: layout 3 is allowed only when every live server replica (a
// wardynd/<version>/<replica> session) has a fresh row naming the hybrid set or none. No live replica, a live
// replica with no row (an earlier release), one naming Ed25519 (a FIPS replica) and a stale row all say no.
func TestAuditSignerCapabilities_EveryLiveReplica(t *testing.T) {
	pool := chainProbeDB(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	capable := []string{"ed25519+ml-dsa-87", "none"}
	all := func(what string, want bool) {
		t.Helper()
		got, err := pg.AuditSignersAllHybrid(ctx, time.Minute, capable)
		if err != nil || got != want {
			t.Fatalf("%s: AuditSignersAllHybrid = %v, %v; want %v", what, got, err, want)
		}
	}
	all("no live replica", false)

	labelledConn(t, pool, "wardynd/0.11.0-rc.13/replica-a")
	all("a live replica with no row", false)
	if err := pg.AnnounceAuditSigner(ctx, "replica-a", "ed25519+ml-dsa-87"); err != nil {
		t.Fatal(err)
	}
	all("the one live replica is hybrid", true)

	labelledConn(t, pool, "wardynd/0.11.0-rc.12/replica-old")
	all("an earlier-release replica writes no row", false)
	if err := pg.AnnounceAuditSigner(ctx, "replica-old", "ed25519"); err != nil {
		t.Fatal(err)
	}
	all("a replica that signs Ed25519 only", false)
	if err := pg.AnnounceAuditSigner(ctx, "replica-old", "none"); err != nil {
		t.Fatal(err)
	}
	all("a replica that signs nothing", true)

	if _, err := pool.Exec(ctx, `UPDATE audit_signer_capabilities SET seen_at = now() - interval '2 minutes' WHERE replica = 'replica-a'`); err != nil {
		t.Fatal(err)
	}
	all("a stale row", false)

	labelledConn(t, pool, "wardynd-migrate/0.11.0-rc.13")
	if err := pg.AnnounceAuditSigner(ctx, "replica-a", "ed25519+ml-dsa-87"); err != nil {
		t.Fatal(err)
	}
	all("a tool session is not a replica", true)
}
