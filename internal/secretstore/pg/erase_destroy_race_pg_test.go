// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package pg

// The erase's last step, destroying the person's credential key, against a
// credential written after the erase last looked. Guarded by WARDYN_TEST_PG.

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/secretstore/subjectkey"
)

// destroyHookStore runs before once, right before the real DestroyCredentialKey.
type destroyHookStore struct {
	*Store
	before func()
}

func (h *destroyHookStore) DestroyCredentialKey(ctx context.Context, owner string) ([]int, error) {
	if f := h.before; f != nil {
		h.before = nil
		f()
	}
	return h.Store.DestroyCredentialKey(ctx, owner)
}

// A credential written after the erase re-listed and before its key is
// destroyed is sealed under that key: the erase keeps the key and says to run
// again, so the credential stays readable (and is erased by the next run).
func TestEraseOwner_WriteBeforeKeyDestroyKeepsTheKey(t *testing.T) {
	s, _, id := newPGStore(t)
	s.principalKeys = true
	s.initSubjects()
	owner := "erase-key-" + uuid.NewString()
	if secretstore.Kind(owner, "late") != "people" {
		t.Fatalf("%q is not a person's namespace", owner)
	}
	mustPut(t, s, owner, "old", "existing-value-00")
	var lateErr error
	hooked := &destroyHookStore{Store: s, before: func() {
		late, ok, err := secretstore.BeginWrite(t.Context(), owner, s.For(owner))
		if err != nil || !ok {
			t.Errorf("BeginWrite before the key destroy = ok %v, %v", ok, err)
			return
		}
		lateErr = s.For(owner).Put(late, "late", []byte("late-value-00000"))
	}}
	_, err := secretstore.EraseOwner(t.Context(), hooked, owner)
	if err == nil || !strings.Contains(err.Error(), "erase again") {
		t.Fatalf("EraseOwner = %v; want it to keep the key and ask for the erase to run again", err)
	}
	if lateErr != nil {
		t.Fatalf("Put before the key destroy = %v, want it to land", lateErr)
	}
	pool, err := db.Connect(t.Context(), os.Getenv("WARDYN_TEST_PG"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	fresh, err := New(pool, id) // the reconnect: a store with no cached key
	if err != nil {
		t.Fatal(err)
	}
	mustGetOwned(t, fresh, owner, "late", "late-value-00000")
	if n := count(t, pool, `SELECT count(*) FROM principal_keys WHERE owner=$1 AND purpose=$2 AND destroyed_at IS NULL`, owner, subjectkey.PurposeCred); n == 0 {
		t.Fatal("no live credential key generation is left; the erase destroyed the key under a written credential")
	}
}

// A v3 Put sealed under a generation that is destroyed before its row commits
// is refused, never landed as a row nobody can read.
func TestPut_AfterKeyDestroyedIsRefused(t *testing.T) {
	s, pool, _ := newPGStore(t)
	s.principalKeys = true
	s.initSubjects()
	owner := "put-key-" + uuid.NewString()
	ctx := t.Context()
	if _, key, err := s.subjects.Current(ctx, owner, subjectkey.PurposeCred); err != nil {
		t.Fatal(err)
	} else {
		clear(key)
	}
	// The lock-wait poll reads on a pool of its own: this goroutine holds tx's connection, and a
	// second acquire from that pool is the nested acquire the pool guard refuses.
	watch, err := db.Connect(ctx, os.Getenv("WARDYN_TEST_PG"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(watch.Close)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, `SELECT 1 FROM principal_keys WHERE owner=$1 AND purpose=$2 FOR UPDATE`, owner, subjectkey.PurposeCred); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- s.For(owner).Put(ctx, "late", []byte("late-value-00000")) }()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		select {
		case err := <-done:
			t.Fatalf("Put returned %v without waiting for the key generation's lock", err)
		default:
		}
		var n int
		if err := watch.QueryRow(ctx, `SELECT count(*) FROM pg_stat_activity WHERE datname=current_database()
			AND pid <> pg_backend_pid() AND wait_event_type='Lock' AND query LIKE '%principal_keys%'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the Put never waited on the key generation's row")
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE principal_keys SET destroyed_at=now(), wrapped_key=NULL, handle=NULL WHERE owner=$1 AND purpose=$2 AND destroyed_at IS NULL`, owner, subjectkey.PurposeCred); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, secretstore.ErrGenerationChanged) {
		t.Fatalf("Put sealed under a key destroyed before its commit = %v, want ErrGenerationChanged", err)
	}
	if got := listNames(t, s, owner); len(got) != 0 {
		t.Fatalf("namespace after the refused Put = %v, want empty", got)
	}
}
