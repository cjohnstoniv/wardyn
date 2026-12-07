// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package pg

import (
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/secretstore"
)

func advisoryDate(t *testing.T, pool *pgxpool.Pool, owner, name string) *time.Time {
	t.Helper()
	var got *time.Time
	if err := pool.QueryRow(t.Context(), `SELECT advisory_valid_until FROM secrets WHERE owned_by=$1 AND name=$2`, owner, name).Scan(&got); err != nil {
		t.Fatal(err)
	}
	return got
}

// A Put under WithValidUntil records the advisory date and Metadata reads it back; a Put without it clears it,
// so a replace always describes the value it wrote. The date is never the delete date: expires_at stays NULL.
func TestPG_PutRecordsAndClearsValidUntil(t *testing.T) {
	s, pool, _ := newPGStore(t)
	ctx := t.Context()
	owner, name := "vu-"+uuid.NewString(), "svc-token"
	t.Cleanup(func() { _ = s.For(owner).Delete(ctx, name) })
	at := time.Now().Add(-48 * time.Hour).UTC().Truncate(time.Second)

	if err := s.For(owner).Put(secretstore.WithValidUntil(ctx, at), name, []byte("value-one")); err != nil {
		t.Fatal(err)
	}
	if got := advisoryDate(t, pool, owner, name); got == nil || !got.Equal(at) {
		t.Fatalf("advisory_valid_until = %v, want %v", got, at)
	}
	metas, err := s.For(owner).(secretstore.MetaStore).Metadata(ctx, []string{name})
	if err != nil || len(metas) != 1 || metas[0].ValidUntil == nil || !metas[0].ValidUntil.Equal(at) || metas[0].ExpiresAt != nil {
		t.Fatalf("Metadata = %+v, %v; want ValidUntil %v and no ExpiresAt", metas, err, at)
	}
	if err := s.For(owner).Put(ctx, name, []byte("value-two")); err != nil {
		t.Fatal(err)
	}
	if got := advisoryDate(t, pool, owner, name); got != nil {
		t.Fatalf("advisory_valid_until after a Put without one = %v, want NULL", got)
	}
}

// The date is advice: the daily sweep keeps a row whose advisory date has passed, and the value still reads.
func TestPG_DeleteExpiredKeepsRowPastItsValidUntil(t *testing.T) {
	s, pool, _ := newPGStore(t)
	ctx := t.Context()
	owner, name := "vu-"+uuid.NewString(), "svc-token"
	t.Cleanup(func() { _ = s.For(owner).Delete(ctx, name) })

	past := time.Now().Add(-72 * time.Hour)
	if err := s.For(owner).Put(secretstore.WithValidUntil(ctx, past), name, []byte("still-usable")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DeleteExpired(ctx); err != nil {
		t.Fatal(err)
	}
	if got := advisoryDate(t, pool, owner, name); got == nil {
		t.Fatal("the sweep deleted a row that was only past its advisory date")
	}
	if v, err := s.For(owner).Get(ctx, name); err != nil || string(v) != "still-usable" {
		t.Fatalf("Get past the advisory date = %q, %v", v, err)
	}
}

// A pointer row of an external store carries the date as a local row does: it lives on the row in this database,
// so no backend needs a date of its own.
func TestPG_ExternalPointerRowCarriesValidUntil(t *testing.T) {
	pool := rekeyDatabase(t)
	s := mixedStore(t, pool, mustIdentity(t), false, newMemExt("vaultkv"), true)
	owner, name := "vu-"+uuid.NewString(), "svc-token"
	at := time.Now().Add(10 * 24 * time.Hour).UTC().Truncate(time.Second)

	if err := s.For(owner).Put(secretstore.WithValidUntil(t.Context(), at), name, []byte("held-in-the-vault")); err != nil {
		t.Fatal(err)
	}
	if v := count(t, pool, `SELECT count(*) FROM secrets WHERE owned_by=$1 AND name=$2 AND enc_version=$3`, owner, name, extVersion); v != 1 {
		t.Fatalf("pointer rows = %d, want 1", v)
	}
	if got := advisoryDate(t, pool, owner, name); got == nil || !got.Equal(at) {
		t.Fatalf("pointer row advisory_valid_until = %v, want %v", got, at)
	}
	if err := s.For(owner).Put(t.Context(), name, []byte("rotated")); err != nil {
		t.Fatal(err)
	}
	if got := advisoryDate(t, pool, owner, name); got != nil {
		t.Fatalf("pointer row advisory_valid_until after a Put without one = %v, want NULL", got)
	}
}

// The expiry sweep deletes on expires_at alone: its source never names the advisory column, so a date can
// never delete or renew a row.
func TestExpirySweepNeverReadsAdvisoryDate(t *testing.T) {
	src, err := os.ReadFile("expiry.go")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(src), "advisory_valid_until") || strings.Contains(string(src), "ValidUntil") {
		t.Fatal("expiry.go reads the advisory valid-until date; the sweep may act on expires_at only")
	}
}
