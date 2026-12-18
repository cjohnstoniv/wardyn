// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package maskstore

import (
	"bytes"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/secretmask"
)

// A deleted credential whose token expires after the deletion stays masked until that expiry's grace on the
// replica that deleted it, on a replica that already held it, and on one started after the deletion; past the
// grace none of them masks it.
func TestPG_AnEvictedCredentialIsMaskedAlikeOnEveryReplica(t *testing.T) {
	pool, keys := erasurePG(t)
	ctx := t.Context()
	value := []byte("deleted-credential-expiring-token")
	deleted := time.Now().UTC().Truncate(time.Microsecond)
	until := deleted.Add(2 * time.Hour)

	regA, regB := secretmask.NewRegistry(), secretmask.NewRegistry()
	stA, stB := New(pool, keys, regA), New(pool, keys, regB)
	if err := regA.AddGlobalUntil(erasureGeneration(t, regA), "alice", "token", deleted, until, value); err != nil {
		t.Fatal(err)
	}
	if err := stB.Fresh(ctx, time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := regA.EvictGlobal("alice", "token", deleted); err != nil {
		t.Fatal(err)
	}
	var tomb, sealed bool
	var retired time.Time
	if err := pool.QueryRow(ctx, `SELECT tombstone, sealed IS NOT NULL, retired_at FROM mask_values WHERE name = 'token'`).Scan(&tomb, &sealed, &retired); err != nil {
		t.Fatal(err)
	}
	if tomb || !sealed || !retired.Equal(until) {
		t.Fatalf("evicted row: tombstone=%v sealed=%v retired_at=%v, want a sealed row retired at its expiry %v", tomb, sealed, retired, until)
	}

	regC := secretmask.NewRegistry()
	stC := New(pool, keys, regC)
	replicas := map[string]struct {
		st  *Store
		reg *secretmask.Registry
	}{"the evicting replica": {stA, regA}, "a replica that held it": {stB, regB}, "a replica started after the eviction": {stC, regC}}
	check := func(when string, cutoff time.Time, want bool) {
		t.Helper()
		for name, r := range replicas {
			if err := r.st.Fresh(ctx, time.Now()); err != nil {
				t.Fatal(err)
			}
			r.reg.SweepGlobals(cutoff)
			if got := !bytes.Contains(r.reg.Masker(uuid.Nil).Mask(value), value); got != want {
				t.Errorf("%s, %s: masked = %v, want %v", when, name, got, want)
			}
		}
	}

	before := until.Add(-time.Second)
	if n, err := regA.SweepPersisted(ctx, before); err != nil || n != 0 {
		t.Fatalf("SweepPersisted before the expiry = %d, %v; want nothing due", n, err)
	}
	check("before the expiry's grace ends", before, true)

	after := until.Add(time.Second)
	if n, err := regA.SweepPersisted(ctx, after); err != nil || n != 1 {
		t.Fatalf("SweepPersisted past the expiry = %d, %v; want the evicted value", n, err)
	}
	check("after the expiry's grace ends", after, false)
}
