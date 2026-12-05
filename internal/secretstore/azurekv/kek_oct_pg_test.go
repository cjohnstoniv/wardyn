// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package azurekv

// PQ-3 through the pg store, against the fake key service only (not
// live-qualified by the project): a database that holds RSA-wrapped (v1) and
// oct-HSM-wrapped (v2) rows, the cross-key move from the old pair to the new
// one through the read-only previous slot, and the failures that must move
// nothing.

import (
	"bytes"
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/secretstore/kek"
	secretstorepg "github.com/cjohnstoniv/wardyn/internal/secretstore/pg"
)

// pairKEK boots a KEK over the fake's keys wrapName and signName, which the
// caller created.
func pairKEK(t *testing.T, f *fakeKV, wrapName, signName string, opts ...func(*KEKConfig)) *KEK {
	t.Helper()
	k, err := openFakeKEK(t, f, append([]func(*KEKConfig){func(c *KEKConfig) {
		c.Key, c.SigningKey = f.srv.URL+"/keys/"+wrapName, f.srv.URL+"/keys/"+signName
	}}, opts...)...)
	if err != nil {
		t.Fatalf("NewKEK(%s, %s): %v", wrapName, signName, err)
	}
	return k
}

type migration struct {
	pool     *pgxpool.Pool
	f        *fakeKV
	old, cur *KEK
	// every row, with the owner it is written as
	rows []migRow
}

type migRow struct{ owner, name, value string }

// newMigration makes a database with the old RSA pair's rows: a boot key, an
// operator row, a person's row and a person's principal-key row.
func newMigration(t *testing.T, newSign string) *migration {
	t.Helper()
	m := &migration{pool: throwawayDB(t), f: newFakeKV(t)}
	m.f.addKey("old-wrap", "rsa3072", nil)
	m.f.addKey("old-sig", "p256", nil)
	m.f.addKey("new-wrap", "octwrap", nil)
	m.f.addKey("new-sig", newSign, nil)
	m.old = pairKEK(t, m.f, "old-wrap", "old-sig")
	m.cur = pairKEK(t, m.f, "new-wrap", "new-sig")
	m.rows = []migRow{
		{"", "wardyn-signing-key", "boot-key"},
		{"", "github-app-key", "operator-value"},
		{"alice@example.com", "pat", "alice-value"},
	}
	oldStore := m.open(t, secretstore.Deps{KEK: m.old, KEKWrites: true})
	for _, r := range m.rows {
		if err := oldStore.For(r.owner).Put(t.Context(), r.name, []byte(r.value)); err != nil {
			t.Fatalf("Put(%s/%s) under the old pair: %v", r.owner, r.name, err)
		}
	}
	pk := m.open(t, secretstore.Deps{KEK: m.old, KEKWrites: true, PrincipalKeys: true})
	if err := pk.For("carol@example.com").Put(t.Context(), "pk", []byte("carol-value")); err != nil {
		t.Fatalf("Put under a principal key: %v", err)
	}
	m.rows = append(m.rows, migRow{"carol@example.com", "pk", "carol-value"})
	return m
}

func (m *migration) open(t *testing.T, d secretstore.Deps) *secretstorepg.Store {
	t.Helper()
	d.Pool = m.pool
	s, err := secretstore.New("pg", d)
	if err != nil {
		t.Fatalf("secretstore.New(pg): %v", err)
	}
	return s.(*secretstorepg.Store)
}

// deps is a wardynd on the new pair with the old one read-only.
func (m *migration) deps() secretstore.Deps {
	return secretstore.Deps{Pool: m.pool, KEK: m.cur, KEKWrites: true, PreviousKEKs: []kek.KEK{m.old}, PrincipalKeys: true}
}

func (m *migration) readAll(t *testing.T, s *secretstorepg.Store, when string) {
	t.Helper()
	for _, r := range m.rows {
		if v, err := s.For(r.owner).Get(t.Context(), r.name); err != nil || string(v) != r.value {
			t.Fatalf("%s: Get(%s/%s) = (%q, %v)", when, r.owner, r.name, v, err)
		}
	}
}

// snapshot is every row's kek_id and wrap, and every principal key's.
func (m *migration) snapshot(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, q := range []string{
		`SELECT 's/' || owned_by || '/' || name, kek_id, wrapped_dek FROM secrets WHERE enc_version NOT IN (2, 3)`,
		`SELECT 'p/' || owner || '/' || purpose || '/' || version, kek_id, wrapped_key FROM principal_keys`,
	} {
		rows, err := m.pool.Query(t.Context(), q)
		if err != nil {
			t.Fatal(err)
		}
		for rows.Next() {
			var id, kid string
			var w []byte
			if err := rows.Scan(&id, &kid, &w); err != nil {
				t.Fatal(err)
			}
			out[id] = kid + "|" + string(w)
		}
		rows.Close()
	}
	return out
}

func kekIDs(snap map[string]string) []string {
	seen := map[string]bool{}
	for _, v := range snap {
		id, _, _ := bytes.Cut([]byte(v), []byte("|"))
		seen[string(id)] = true
	}
	var out []string
	for id := range seen {
		out = append(out, id)
	}
	slices.Sort(out)
	return out
}

// PQ-3 "mixed database" and "cross-id move": rows under the old RSA pair beside
// rows under the new oct pair read through the previous slot; the wrap posture
// counts the RSA rows (boot key, operator row, person's row and principal key
// included); `-rewrap` moves exactly the old pair's rows onto the new pair in
// one run; a second pass moves none; and with no RSA row left the count is zero.
func TestKEKOct_PGMixedDatabaseAndCrossKeyMove(t *testing.T) {
	for _, newSign := range []string{"p256"} {
		t.Run(newSign, func(t *testing.T) {
			m := newMigration(t, newSign)
			ctx := t.Context()
			s := m.open(t, m.deps())
			if err := s.For("dave@example.com").Put(ctx, "new-row", []byte("dave-value")); err != nil {
				t.Fatal(err)
			}
			m.rows = append(m.rows, migRow{"dave@example.com", "new-row", "dave-value"})
			m.readAll(t, s, "a mixed database through the previous slot")
			if ids := kekIDs(m.snapshot(t)); !slices.Equal(ids, []string{m.cur.ID(), m.old.ID()}) {
				t.Fatalf("kek ids in the database = %v; want both the old and the new pair", ids)
			}
			// Without the previous slot the old rows are unreachable, by name.
			if _, err := m.open(t, secretstore.Deps{KEK: m.cur, KEKWrites: true}).For("alice@example.com").Get(ctx, "pat"); err == nil || errors.Is(err, secretstore.ErrNotFound) {
				t.Fatalf("a row under the old pair read with no previous slot = %v; want a refusal", err)
			}

			posture, err := s.WrapPosture(ctx)
			if err != nil || !posture.Applies || posture.RSARows != 4 {
				t.Fatalf("WrapPosture = (%+v, %v); want 4 RSA rows (3 rows and the principal key)", posture, err)
			}

			res, err := secretstorepg.RewrapKeys(ctx, m.deps())
			if err != nil || res.Rewrapped != 3 || res.PrincipalKeys != 1 || res.KeyService != m.cur.ID() {
				t.Fatalf("RewrapKeys = (%+v, %v); want 3 rows and 1 principal key moved onto %s", res, err, m.cur.ID())
			}
			if ids := kekIDs(m.snapshot(t)); !slices.Equal(ids, []string{m.cur.ID()}) {
				t.Fatalf("kek ids after the move = %v; want only the new pair", ids)
			}
			if res, err := secretstorepg.RewrapKeys(ctx, m.deps()); err != nil || res.Rewrapped != 0 || res.PrincipalKeys != 0 {
				t.Fatalf("a second RewrapKeys = (%+v, %v); want 0 rows", res, err)
			}
			if posture, err := s.WrapPosture(ctx); err != nil || posture.RSARows != 0 {
				t.Fatalf("WrapPosture after the move = (%+v, %v); want no RSA row", posture, err)
			}
			m.readAll(t, m.open(t, secretstore.Deps{KEK: m.cur, KEKWrites: true, PrincipalKeys: true}), "after the move, with no previous slot")
		})
	}
}

// An interrupted `-rewrap` moves nothing: the key service failing after two
// rows leaves every row, and the principal key, byte for byte as they were;
// the run after it moves all of them.
func TestKEKOct_PGInterruptedRewrapMovesNothing(t *testing.T) {
	m := newMigration(t, "p256")
	ctx := t.Context()
	before := m.snapshot(t)
	unwraps := 0
	m.f.mu.Lock()
	m.f.after = func(r *http.Request) {
		if !bytes.HasSuffix([]byte(r.URL.Path), []byte("/unwrapkey")) {
			return
		}
		m.f.mu.Lock()
		defer m.f.mu.Unlock()
		if unwraps++; unwraps == 2 {
			m.f.force = slices.Repeat([]int{http.StatusServiceUnavailable}, 100)
		}
	}
	m.f.mu.Unlock()
	res, err := secretstorepg.RewrapKeys(ctx, m.deps())
	if err == nil || !errors.Is(err, secretstore.ErrUnavailable) {
		t.Fatalf("RewrapKeys with the key service failing mid-run = (%+v, %v); want an abort", res, err)
	}
	if after := m.snapshot(t); len(after) != len(before) {
		t.Fatalf("rows after the abort = %d, before = %d", len(after), len(before))
	} else {
		for id, v := range before {
			if after[id] != v {
				t.Fatalf("row %s changed in an aborted run", id)
			}
		}
	}
	m.f.mu.Lock()
	m.f.after, m.f.force = nil, nil
	m.f.mu.Unlock()
	if res, err := secretstorepg.RewrapKeys(ctx, m.deps()); err != nil || res.Rewrapped != 3 || res.PrincipalKeys != 1 {
		t.Fatalf("RewrapKeys after the interruption = (%+v, %v); want 3 rows and 1 principal key", res, err)
	}
}

// A role that lacks wrap on the new key, or unwrap on the old, aborts the
// `-rewrap` with the named error and moves nothing.
func TestKEKOct_PGRoleFailureAbortsNamed(t *testing.T) {
	for _, deny := range []string{"new-wrap/wrapkey", "old-wrap/unwrapkey"} {
		t.Run(deny, func(t *testing.T) {
			m := newMigration(t, "p256")
			before := m.snapshot(t)
			m.f.mu.Lock()
			m.f.rbacDeny = map[string]bool{deny: true}
			m.f.mu.Unlock()
			_, err := secretstorepg.RewrapKeys(t.Context(), m.deps())
			if !errors.Is(err, ErrRoleMissing) || !errors.Is(err, kek.ErrAccess) {
				t.Fatalf("RewrapKeys with %s denied = %v; want ErrRoleMissing", deny, err)
			}
			for id, v := range m.snapshot(t) {
				if before[id] != v {
					t.Fatalf("row %s changed in an aborted run", id)
				}
			}
		})
	}
}

// Wrong-row refusal through the store: a wrap copied onto another row in SQL
// is refused without an unwrapkey call, under the old RSA pair and the new
// oct pair alike.
func TestKEKOct_PGWrongRowIsRefused(t *testing.T) {
	m := newMigration(t, "p256")
	ctx := t.Context()
	s := m.open(t, m.deps())
	for _, name := range []string{"erin-source", "erin-target"} { // operator rows, under the new pair
		if err := s.For("").Put(ctx, name, []byte(name+"-value")); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct{ srcOwner, src, dstOwner, dst, what string }{
		{"", "github-app-key", "alice@example.com", "pat", "an RSA wrap (old pair)"},
		{"", "erin-source", "", "erin-target", "an oct wrap (new pair)"},
	} {
		if _, err := m.pool.Exec(ctx, `UPDATE secrets AS b SET wrapped_dek=a.wrapped_dek, kek_id=a.kek_id, ciphertext=a.ciphertext
			FROM secrets AS a WHERE a.owned_by=$1 AND a.name=$2 AND b.owned_by=$3 AND b.name=$4`, c.srcOwner, c.src, c.dstOwner, c.dst); err != nil {
			t.Fatal(err)
		}
		m.f.resetCalls()
		_, err := s.For(c.dstOwner).Get(ctx, c.dst)
		if err == nil || errors.Is(err, secretstore.ErrUnavailable) || errors.Is(err, secretstore.ErrNotFound) {
			t.Fatalf("Get of a row carrying %s from another row = %v; want a definitive refusal", c.what, err)
		}
		if n := m.f.cryptoCalls("unwrapkey"); n != 0 {
			t.Fatalf("%s cost %d unwrapkey calls; want 0", c.what, n)
		}
	}
}

// A wrap the key service will not classify is unknown, not RSA and not clear:
// four rows (three secrets and a principal key) under one wrapping version the
// service refuses to describe cost one GET of it, count as unknown, and clear
// to zero unknown and zero RSA once the service answers again. A failed
// inventory read is an error with the posture still applying, which the setup
// row shows amber.
func TestKEKOct_PGUnknownWrapsAndFailedInventory(t *testing.T) {
	m := newMigration(t, "p256")
	ctx := t.Context()
	if res, err := secretstorepg.RewrapKeys(ctx, m.deps()); err != nil || res.Rewrapped != 3 || res.PrincipalKeys != 1 {
		t.Fatalf("RewrapKeys = (%+v, %v); want 3 rows and 1 principal key moved onto the new pair", res, err)
	}
	// A fresh KEK has seen only the latest wrapping version, so after a rotation
	// the rows' version is one it must ask the service about.
	m.f.rotateKey("new-wrap")
	fresh := pairKEK(t, m.f, "new-wrap", "new-sig")
	m.f.mu.Lock()
	m.f.rbacDeny = map[string]bool{"new-wrap/get": true}
	m.f.mu.Unlock()
	m.f.resetCalls()
	s := m.open(t, secretstore.Deps{KEK: fresh, KEKWrites: true, PrincipalKeys: true})
	posture, err := s.WrapPosture(ctx)
	if err != nil || !posture.Applies || posture.RSARows != 0 || posture.UnknownRows != 4 {
		t.Fatalf("WrapPosture with the version unreadable = (%+v, %v); want 0 RSA and 4 unknown", posture, err)
	}
	m.f.mu.Lock()
	gets := len(m.f.calls)
	m.f.mu.Unlock()
	if gets > 4 { // the client's own retries of the one lookup, not one lookup per row
		t.Fatalf("four rows of one unreadable version made %d calls; want one lookup", gets)
	}
	m.f.mu.Lock()
	m.f.rbacDeny = nil
	m.f.mu.Unlock()
	fresh.now = func() time.Time { return time.Now().Add(missTTL + time.Second) }
	if posture, err = s.WrapPosture(ctx); err != nil || posture.RSARows != 0 || posture.UnknownRows != 0 {
		t.Fatalf("WrapPosture once the service answers = (%+v, %v); want nothing RSA or unknown", posture, err)
	}
	m.pool.Close()
	if posture, err = s.WrapPosture(ctx); err == nil || !posture.Applies {
		t.Fatalf("WrapPosture on a failed inventory read = (%+v, %v); want an error with the posture still applying", posture, err)
	}
}
