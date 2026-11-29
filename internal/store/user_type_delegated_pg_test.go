// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// A live delegated token holds its user type as an API token does, and a mint checks, under the type's lock,
// that the type it was handed is the same making of the row. Guarded by WARDYN_TEST_PG.
package store_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

func consolePortal(t *testing.T, st store.PG, name string) types.Delegate {
	t.Helper()
	d, err := st.CreateDelegate(context.Background(), types.Delegate{ID: uuid.New(), Name: name + "-" + uuid.NewString()[:8],
		IdPClientID: uuid.NewString(), Group: "g"}, "wdp_"+uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func typedToken(d types.Delegate, ut types.UserType) types.DelegatedToken {
	now := time.Now()
	return types.DelegatedToken{ID: uuid.New(), DelegateID: d.ID, Principal: "alice-" + ut.ID, UserType: ut.ID,
		UserTypeIncarnation: ut.Incarnation, CreatedAt: now, ExpiresAt: now.Add(10 * time.Minute)}
}

func getType(t *testing.T, st store.PG, id string) types.UserType {
	t.Helper()
	ut, err := st.GetUserType(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return ut
}

// A live delegated token keeps its type from deletion and its id from being made again; once it expires, or
// its portal is revoked, the type can go.
func TestPG_UserType_LiveDelegatedTokenHoldsTheType(t *testing.T) {
	st := store.NewPG(runsPGPool(t))
	ctx := context.Background()
	for _, end := range []string{"expiry", "portal revocation"} {
		t.Run(end, func(t *testing.T) {
			ut := getType(t, st, seedSubjectUserType(t, st, "deleg"))
			d := consolePortal(t, st, "holds")
			tok, err := st.MintDelegatedToken(ctx, typedToken(d, ut), "wdg_"+uuid.NewString(), time.Now())
			if err != nil {
				t.Fatalf("mint: %v", err)
			}
			if n, err := st.UserTypeTokenStamps(ctx, ut.ID); err != nil || n != 1 {
				t.Fatalf("token stamps = %d, %v; want the delegated token counted", n, err)
			}
			if err := st.DeleteUserType(ctx, ut.ID); !errors.Is(err, store.ErrConflict) {
				t.Fatalf("delete with a live delegated token = %v, want ErrConflict", err)
			}
			if end == "expiry" {
				_, err = st.Pool.Exec(ctx, `UPDATE delegated_tokens SET expires_at = now() - interval '1 second' WHERE id = $1`, tok.ID)
			} else {
				_, _, err = st.RevokeDelegate(ctx, d.ID, time.Now(), false)
			}
			if err != nil {
				t.Fatal(err)
			}
			if n, err := st.UserTypeTokenStamps(ctx, ut.ID); err != nil || n != 0 {
				t.Fatalf("token stamps after %s = %d, %v; want 0", end, n, err)
			}
			if err := st.DeleteUserType(ctx, ut.ID); err != nil {
				t.Fatalf("delete after %s: %v", end, err)
			}
		})
	}

	// While a live token names an id no type holds (one minted before the mint checked), the id cannot be
	// made again.
	id := "deleg-orphan-" + uuid.NewString()[:8]
	d := consolePortal(t, st, "orphan")
	tok := typedToken(d, types.UserType{ID: types.UserTypeStandard})
	if _, err := st.MintDelegatedToken(ctx, tok, "wdg_"+uuid.NewString(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pool.Exec(ctx, `UPDATE delegated_tokens SET user_type = $2 WHERE id = $1`, tok.ID, id); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateUserType(ctx, types.UserType{ID: id, Name: "Orphan " + id}); !errors.Is(err, store.ErrUserTypeIDReferenced) {
		t.Fatalf("create at an id a live delegated token names = %v, want ErrUserTypeIDReferenced", err)
	}
}

// The mint compares the incarnation it was handed: an ordinary edit keeps it, a delete and a remake at the
// same id (even with the same created_at) changes it, and a missing type refuses.
func TestPG_UserType_MintChecksTheIncarnation(t *testing.T) {
	st := store.NewPG(runsPGPool(t))
	ctx := context.Background()
	d := consolePortal(t, st, "incarnation")
	orig := getType(t, st, seedSubjectUserType(t, st, "inc"))
	if orig.Incarnation == uuid.Nil {
		t.Fatal("a new type has no incarnation")
	}

	edited := orig
	edited.Name, edited.Priority = "Renamed "+orig.ID, orig.Priority+3
	if _, err := st.UpdateUserType(ctx, edited); err != nil {
		t.Fatal(err)
	}
	if got := getType(t, st, orig.ID); got.Incarnation != orig.Incarnation {
		t.Fatalf("an edit changed the incarnation: %s -> %s", orig.Incarnation, got.Incarnation)
	}
	tok, err := st.MintDelegatedToken(ctx, typedToken(d, orig), "wdg_"+uuid.NewString(), time.Now())
	if err != nil {
		t.Fatalf("mint after an ordinary edit: %v", err)
	}
	if _, err := st.Pool.Exec(ctx, `DELETE FROM delegated_tokens WHERE id = $1`, tok.ID); err != nil {
		t.Fatal(err)
	}

	if err := st.DeleteUserType(ctx, orig.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := st.MintDelegatedToken(ctx, typedToken(d, orig), "wdg_"+uuid.NewString(), time.Now()); !errors.Is(err, store.ErrUserTypeReplaced) {
		t.Fatalf("mint for a deleted type = %v, want ErrUserTypeReplaced", err)
	}
	if _, err := st.CreateUserType(ctx, types.UserType{ID: orig.ID, Name: "Remade " + orig.ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pool.Exec(ctx, `UPDATE user_types SET created_at = $2, updated_at = $3 WHERE id = $1`, orig.ID, orig.CreatedAt, orig.UpdatedAt); err != nil {
		t.Fatal(err)
	}
	if remade := getType(t, st, orig.ID); remade.Incarnation == orig.Incarnation || !remade.CreatedAt.Equal(orig.CreatedAt) {
		t.Fatalf("remade = %+v, want the original's created_at and a new incarnation", remade)
	}
	if _, err := st.MintDelegatedToken(ctx, typedToken(d, orig), "wdg_"+uuid.NewString(), time.Now()); !errors.Is(err, store.ErrUserTypeReplaced) {
		t.Fatalf("mint for a type remade with the same created_at = %v, want ErrUserTypeReplaced", err)
	}
	if n, err := st.UserTypeTokenStamps(ctx, orig.ID); err != nil || n != 0 {
		t.Fatalf("token stamps = %d, %v; want no token minted", n, err)
	}

	// The built-in type has no row to replace and mints as before.
	if _, err := st.MintDelegatedToken(ctx, typedToken(d, types.UserType{ID: types.UserTypeStandard}), "wdg_"+uuid.NewString(), time.Now()); err != nil {
		t.Fatalf("mint on the built-in type: %v", err)
	}
}

// A mint waiting on the type's lock while a delete holds it is refused; a mint and a delete run together
// leave exactly one winner and never a live token for a missing type.
func TestPG_UserType_MintAndDelete(t *testing.T) {
	pool := runsPGPoolIsolated(t)
	st := store.NewPG(pool)
	ctx := context.Background()
	d := consolePortal(t, st, "race")

	ut := getType(t, st, seedSubjectUserType(t, st, "mint-wait"))
	// Held on a connection outside pool: waitForAdvisoryWaiter polls through pool on this goroutine (WARDYN_TEST_POOL_GUARD).
	tx, err := outsideConn(t, pool).BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended('user_types:' || $1, 0))`, ut.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM user_types WHERE id = $1`, ut.ID); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := st.MintDelegatedToken(ctx, typedToken(d, ut), "wdg_"+uuid.NewString(), time.Now())
		done <- err
	}()
	waitForAdvisoryWaiter(t, st)
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; !errors.Is(err, store.ErrUserTypeReplaced) {
		t.Fatalf("mint after the delete = %v, want ErrUserTypeReplaced", err)
	}

	for range 10 {
		ut := getType(t, st, seedSubjectUserType(t, st, "mint-race"))
		var wg sync.WaitGroup
		var mintErr, deleteErr error
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, mintErr = st.MintDelegatedToken(ctx, typedToken(d, ut), "wdg_"+uuid.NewString(), time.Now())
		}()
		go func() { defer wg.Done(); deleteErr = st.DeleteUserType(ctx, ut.ID) }()
		wg.Wait()
		switch {
		case mintErr == nil && errors.Is(deleteErr, store.ErrConflict):
		case deleteErr == nil && errors.Is(mintErr, store.ErrUserTypeReplaced):
		default:
			t.Fatalf("mint = %v, delete = %v; want exactly one to win", mintErr, deleteErr)
		}
		var orphans int
		if err := st.Pool.QueryRow(ctx, `SELECT count(*) FROM delegated_tokens t WHERE t.user_type = $1
			AND NOT EXISTS (SELECT 1 FROM user_types u WHERE u.id = t.user_type)`, ut.ID).Scan(&orphans); err != nil || orphans != 0 {
			t.Fatalf("%d live tokens name a missing type (%v)", orphans, err)
		}
		if _, err := st.Pool.Exec(ctx, `DELETE FROM delegated_tokens WHERE user_type = $1`, ut.ID); err != nil {
			t.Fatal(err)
		}
	}
}
