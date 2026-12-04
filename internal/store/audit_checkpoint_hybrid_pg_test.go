// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store_test

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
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
// connections are labelled; with user set, it connects as that role (password "p").
func labelledConn(t *testing.T, pool *pgxpool.Pool, user, label string) {
	t.Helper()
	cc := pool.Config().ConnConfig.Copy()
	cc.RuntimeParams["application_name"] = label
	if user != "" {
		cc.User, cc.Password = user, "p"
	}
	conn, err := pgx.ConnectConfig(context.Background(), cc)
	if err != nil {
		t.Fatalf("connect as %s: %v", label, err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })
}

// TestAuditSignerCapabilities_EveryLiveReplica: layout 3 is allowed only when every live server replica (a
// wardynd/<version>/<replica> session) has a fresh row naming the hybrid set or none. No live replica, a live
// replica with no row (an earlier release), one naming Ed25519 (a FIPS replica) and a stale row all say no. A
// live replica with no row and a young session is starting; one with a stale row is not.
func TestAuditSignerCapabilities_EveryLiveReplica(t *testing.T) {
	pool := chainProbeDB(t)
	ctx := context.Background()
	pg := store.NewPG(pool)
	capable := []string{"ed25519+ml-dsa-87", "none"}
	all := func(what string, want, wantStarting bool) {
		t.Helper()
		got, starting, err := pg.AuditSignersAllHybrid(ctx, time.Minute, capable)
		if err != nil || got != want || starting != wantStarting {
			t.Fatalf("%s: AuditSignersAllHybrid = %v, starting %v, %v; want %v, starting %v", what, got, starting, err, want, wantStarting)
		}
	}
	all("no live replica", false, false)

	labelledConn(t, pool, "", "wardynd/0.11.0-rc.13/replica-a")
	all("a live replica with no row yet, just started", false, true)
	time.Sleep(50 * time.Millisecond)
	if got, starting, err := pg.AuditSignersAllHybrid(ctx, 10*time.Millisecond, capable); err != nil || got || starting {
		t.Fatalf("a live replica with no row and a session older than fresh: %v, starting %v, %v; want false, not starting", got, starting, err)
	}
	if err := pg.AnnounceAuditSigner(ctx, "replica-a", "ed25519+ml-dsa-87"); err != nil {
		t.Fatal(err)
	}
	all("the one live replica is hybrid", true, false)

	labelledConn(t, pool, "", "wardynd/0.11.0-rc.12/replica-old")
	all("a just-started replica that has written no row", false, true)
	if err := pg.AnnounceAuditSigner(ctx, "replica-old", "ed25519"); err != nil {
		t.Fatal(err)
	}
	all("a replica that signs Ed25519 only", false, false)
	if err := pg.AnnounceAuditSigner(ctx, "replica-old", "none"); err != nil {
		t.Fatal(err)
	}
	all("a replica that signs nothing", true, false)

	if _, err := pool.Exec(ctx, `UPDATE audit_signer_capabilities SET seen_at = now() - interval '2 minutes' WHERE replica = 'replica-a'`); err != nil {
		t.Fatal(err)
	}
	all("a stale row", false, false)

	labelledConn(t, pool, "", "wardynd-migrate/0.11.0-rc.13")
	if err := pg.AnnounceAuditSigner(ctx, "replica-a", "ed25519+ml-dsa-87"); err != nil {
		t.Fatal(err)
	}
	all("a tool session is not a replica", true, false)
}

// TestAuditSignerCapabilities_SeesAnotherRolesReplica: the capability read run by an ordinary role (no
// superuser, no pg_read_all_stats) still sees a replica whose session belongs to another role, as on an install
// whose replicas connect as different roles: that replica, with no row, holds layout 3 back until its row says
// hybrid.
func TestAuditSignerCapabilities_SeesAnotherRolesReplica(t *testing.T) {
	pool := chainProbeDB(t)
	ctx := context.Background()
	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	reader, other := "wardyn_cap_reader_"+suffix, "wardyn_cap_other_"+suffix
	for _, q := range []string{
		`CREATE ROLE ` + reader + ` LOGIN NOSUPERUSER PASSWORD 'p'`,
		`CREATE ROLE ` + other + ` LOGIN NOSUPERUSER PASSWORD 'p'`,
		`GRANT SELECT ON audit_signer_capabilities TO ` + reader,
	} {
		if _, err := pool.Exec(ctx, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
	}
	// Registered before the sessions below, so they close first.
	t.Cleanup(func() {
		c := context.Background()
		_, _ = pool.Exec(c, `REVOKE ALL ON audit_signer_capabilities FROM `+reader)
		_, _ = pool.Exec(c, `DROP ROLE IF EXISTS `+reader)
		_, _ = pool.Exec(c, `DROP ROLE IF EXISTS `+other)
	})
	if pgScalarBool(t, pool, `SELECT pg_has_role($1::name, 'pg_read_all_stats'::name, 'USAGE')`, reader) {
		t.Fatal("the reader role can read every session's details; the test proves nothing")
	}
	cfg := pool.Config()
	cfg.ConnConfig.User, cfg.ConnConfig.Password = reader, "p"
	cfg.ConnConfig.RuntimeParams["application_name"] = "wardynd/0.11.0-rc.13/replica-reader"
	readerPool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(readerPool.Close)
	pg, rd := store.NewPG(pool), store.NewPG(readerPool)
	if err := pg.AnnounceAuditSigner(ctx, "replica-reader", "ed25519+ml-dsa-87"); err != nil {
		t.Fatal(err)
	}
	// starting is false for another role's replica with no row: its session start time is hidden from the
	// reader, and a replica whose start is not known is not starting.
	read := func(what string, want bool) {
		t.Helper()
		got, starting, err := rd.AuditSignersAllHybrid(ctx, time.Minute, []string{"ed25519+ml-dsa-87", "none"})
		if err != nil || got != want || starting {
			t.Fatalf("%s: AuditSignersAllHybrid as %s = %v, starting %v, %v; want %v, not starting", what, reader, got, starting, err, want)
		}
	}
	read("only the reader's own replica", true)

	labelledConn(t, pool, other, "wardynd/0.11.0-rc.13/replica-other")
	read("another role's replica with no row", false)
	if err := pg.AnnounceAuditSigner(ctx, "replica-other", "ed25519+ml-dsa-87"); err != nil {
		t.Fatal(err)
	}
	read("another role's replica is hybrid", true)
}

func pgScalarBool(t *testing.T, pool *pgxpool.Pool, q string, args ...any) bool {
	t.Helper()
	var b bool
	if err := pool.QueryRow(context.Background(), q, args...).Scan(&b); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return b
}
