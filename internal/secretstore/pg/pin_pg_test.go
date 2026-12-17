// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package pg

// Pinned versions (secrets.pinned_version): the row records the exact version
// a save wrote, a read opens that version, and every rewrite that does not set
// a new pin clears it. Run against a real Postgres and an isolated database,
// with an in-package store that records versions. Guarded by WARDYN_TEST_PG.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/secretstore/kek"
)

// Version ids of 32 lowercase hex characters, the form a Key Vault version has.
const (
	pinV1 = "11111111111111111111111111111111"
	pinV2 = "22222222222222222222222222222222"
	pinV3 = "33333333333333333333333333333333"
	pinV4 = "44444444444444444444444444444444"
)

type pinWrite struct {
	obj, ver   string
	sup, extra []string
}

type pinDisable struct {
	ref      string
	versions []string
}

type pinDelete struct {
	ref  string
	keep bool
}

// pinExt is a Versioned store that keeps each written version apart. A test
// scripts what each PutVersion returns, and hooks the reads and the clean-up.
type pinExt struct {
	mu        sync.Mutex
	vals      map[string][]byte // by version
	objs      map[string]string // the object each version was written under
	off       map[string]bool   // disabled versions
	script    []pinWrite
	prevs     []string
	disables  []pinDisable
	deletes   []pinDelete
	onGet     func() // runs once, in the first Get, before it answers
	seen      func() // runs in every Get, before it answers
	getErr    map[string]error
	onDisable func()
	ignoreRef bool // Ref derives the object from (owner, name) alone, as Vault's does
}

func newPinExt() *pinExt {
	return &pinExt{vals: map[string][]byte{}, objs: map[string]string{}, off: map[string]bool{}, getErr: map[string]error{}}
}

// canon is the one spelling of an object: the explicit default port is dropped.
func canon(obj string) string { return strings.ReplaceAll(obj, ":443", "") }

func (p *pinExt) Name() string     { return "pinkv" }
func (p *pinExt) Describe() string { return "pinkv at test" }

func (p *pinExt) add(obj, ver string, sup, extra []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.script = append(p.script, pinWrite{obj, ver, sup, extra})
}

// put makes a version readable without a save: the value a hook moves a row to.
func (p *pinExt) put(obj, ver, value string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.vals[ver], p.objs[ver] = []byte(value), obj
}

func (p *pinExt) lose(ver string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.vals, ver)
}

func (p *pinExt) Put(context.Context, string, string, string, []byte, bool) (string, error) {
	return "", errors.New("pinExt records versions: PutVersion is the write")
}

func (p *pinExt) PutVersion(_ context.Context, _, _, prev string, value []byte, _ bool) (secretstore.Written, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.prevs = append(p.prevs, prev)
	if len(p.script) == 0 {
		return secretstore.Written{}, errors.New("pinExt: no scripted write")
	}
	w := p.script[0]
	p.script = p.script[1:]
	p.vals[w.ver], p.objs[w.ver] = append([]byte(nil), value...), w.obj
	return secretstore.Written{Ref: w.obj + "@" + w.ver, Superseded: w.sup, Extra: w.extra}, nil
}

func (p *pinExt) Disable(_ context.Context, _, _, ref string, versions []string) error {
	p.mu.Lock()
	p.disables = append(p.disables, pinDisable{ref, slices.Clone(versions)})
	for _, v := range versions {
		p.off[v] = true
	}
	hook := p.onDisable
	p.mu.Unlock()
	if hook != nil {
		hook()
	}
	return nil
}

func (p *pinExt) Get(_ context.Context, _, _, ref string) ([]byte, error) {
	obj, ver := secretstore.SplitVersion(ref)
	p.mu.Lock()
	hook, seen := p.onGet, p.seen
	p.onGet = nil
	p.mu.Unlock()
	if seen != nil {
		seen()
	}
	if hook != nil {
		hook()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if err, ok := p.getErr[ver]; ok {
		return nil, err
	}
	v, ok := p.vals[ver]
	if ver == "" || !ok || p.off[ver] || canon(p.objs[ver]) != canon(obj) {
		return nil, fmt.Errorf("version %q of %s: %w", ver, obj, secretstore.ErrVersionGone)
	}
	return append([]byte(nil), v...), nil
}

func (p *pinExt) Check(ctx context.Context, owner, name, ref string) error {
	_, err := p.Get(ctx, owner, name, ref)
	return err
}

func (p *pinExt) Ref(owner, name, ref string) (string, error) {
	if p.ignoreRef {
		return "kv/" + owner + "/" + name, nil
	}
	obj, _ := secretstore.SplitVersion(ref)
	return canon(obj), nil
}

func (p *pinExt) Delete(ctx context.Context, _, _, ref string) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.deletes = append(p.deletes, pinDelete{ref, secretstore.KeepRecoverable(ctx)})
	return nil
}

func (p *pinExt) Walk(context.Context) ([]secretstore.ExternalEntry, error) { return nil, nil }

func (p *pinExt) disabled() []pinDisable {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.disables)
}

func (p *pinExt) removed() []pinDelete {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.deletes)
}

// plainExt is an External that does not record versions: Versioned is not in
// its method set, whatever the embedded value implements.
type plainExt struct {
	secretstore.External
	put func() (string, error)
}

func (p plainExt) Put(context.Context, string, string, string, []byte, bool) (string, error) {
	return p.put()
}

func pinStore(t *testing.T) (*Store, *pgxpool.Pool, *pinExt) {
	t.Helper()
	pool := rekeyDatabase(t)
	ext := newPinExt()
	return mixedStore(t, pool, mustIdentity(t), false, ext, true), pool, ext
}

func rowPin(t *testing.T, pool *pgxpool.Pool, owner, name string) (kekID, pin string) {
	t.Helper()
	if err := pool.QueryRow(t.Context(), `SELECT kek_id, COALESCE(pinned_version, '') FROM secrets WHERE owned_by=$1 AND name=$2`, owner, name).Scan(&kekID, &pin); err != nil {
		t.Fatalf("row (%q, %q): %v", owner, name, err)
	}
	return kekID, pin
}

func waitClean(t *testing.T) {
	t.Helper()
	if err := WaitForCleanUps(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestPutVersioned_WritesKekIDAndPin(t *testing.T) {
	s, pool, ext := pinStore(t)
	ext.add("kv/alice/tok-g1#1", pinV1, nil, nil)
	mustPut(t, s, "alice", "tok", "one")
	kekID, pin := rowPin(t, pool, "alice", "tok")
	if kekID != "pinkv:kv/alice/tok-g1#1" || pin != pinV1 {
		t.Fatalf("row = (%q, %q); want the object in kek_id and the version in pinned_version", kekID, pin)
	}
	mustGetOwned(t, s, "alice", "tok", "one")

	// The next save of the same object appends: the version moves, kek_id does not,
	// and the save was handed the row's pinned ref.
	ext.add("kv/alice/tok-g1#2", pinV2, nil, nil)
	mustPut(t, s, "alice", "tok", "two")
	if kekID, pin = rowPin(t, pool, "alice", "tok"); kekID != "pinkv:kv/alice/tok-g1#2" || pin != pinV2 {
		t.Fatalf("after a second save the row = (%q, %q); want #2 and %s", kekID, pin, pinV2)
	}
	if want := []string{"", "kv/alice/tok-g1#1@" + pinV1}; !slices.Equal(ext.prevs, want) {
		t.Fatalf("PutVersion was handed prev %q; want %q", ext.prevs, want)
	}
	mustGetOwned(t, s, "alice", "tok", "two")
}

func TestPinnedVersion_AnyRewriteWithoutANewPinClearsIt(t *testing.T) {
	s, pool, ext := pinStore(t)
	local := mixedStore(t, pool, mustIdentity(t), false, ext, false)
	ctx := t.Context()
	seed := func(name string) string {
		t.Helper()
		obj := "kv/alice/" + name + "-g1#1"
		ext.add(obj, pinV1, nil, nil)
		mustPut(t, s, "alice", name, "v")
		if _, pin := rowPin(t, pool, "alice", name); pin != pinV1 {
			t.Fatalf("%s: seeded pin %q, want %s", name, pin, pinV1)
		}
		return "pinkv:" + obj
	}
	cleared := func(name, wantKek string) {
		t.Helper()
		kekID, pin := rowPin(t, pool, "alice", name)
		if pin != "" {
			t.Fatalf("%s: pinned_version = %q after the rewrite; want it cleared", name, pin)
		}
		if wantKek != "" && kekID != wantKek {
			t.Fatalf("%s: kek_id = %q; want %q", name, kekID, wantKek)
		}
	}
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}

	seed("local")
	mustPut(t, local, "alice", "local", "now local")
	cleared("local", "")

	seed("guarded")
	rev, err := s.For("alice").(secretstore.Revisioned).Revision(ctx, "guarded")
	if err != nil {
		t.Fatal(err)
	}
	if err := local.For("alice").Put(secretstore.WithIfRevision(ctx, rev), "guarded", []byte("guarded local")); err != nil {
		t.Fatal(err)
	}
	cleared("guarded", "")

	// An older release's upsert: the same text, a new value_rev, no pin.
	kekID := seed("sametext")
	exec(`INSERT INTO secrets (owned_by, name, enc_version, kek_id, wrapped_dek, ciphertext, expires_at, advisory_valid_until)
		VALUES ('alice', 'sametext', 2, $1, ''::bytea, ''::bytea, NULL, NULL)
		ON CONFLICT (owned_by, name) DO UPDATE
			SET enc_version=2, kek_id=$1, wrapped_dek=''::bytea, ciphertext=''::bytea, expires_at=NULL, advisory_valid_until=NULL, updated_at=now(), value_rev=DEFAULT`, kekID)
	cleared("sametext", kekID)

	// The shapes of -rewrap and of the boot conversion.
	seed("rewrap")
	exec(`UPDATE secrets SET kek_id='pinkv:other', wrapped_dek='\x01'::bytea, updated_at=now() WHERE owned_by='alice' AND name='rewrap'`)
	cleared("rewrap", "pinkv:other")
	seed("convert")
	exec(`UPDATE secrets SET enc_version=1, kek_id='age:x', wrapped_dek='\x01'::bytea, ciphertext='\x02'::bytea WHERE owned_by='alice' AND name='convert'`)
	cleared("convert", "age:x")

	// Each column the trigger watches, changed alone.
	for _, c := range []struct{ name, set string }{
		{"enconly", `enc_version=1`},
		{"cipheronly", `ciphertext='\x02'::bytea`},
		{"kekonly", `kek_id='pinkv:other'`},
		{"revonly", `value_rev=DEFAULT`},
	} {
		seed(c.name)
		exec(`UPDATE secrets SET ` + c.set + ` WHERE owned_by='alice' AND name='` + c.name + `'`)
		cleared(c.name, "")
	}

	// Not a rewrite of the value: the pin stays.
	seed("used")
	exec(`UPDATE secrets SET last_used_at=now() WHERE owned_by='alice' AND name='used'`)
	if _, pin := rowPin(t, pool, "alice", "used"); pin != pinV1 {
		t.Fatalf("a last_used_at update left pinned_version %q; want %s", pin, pinV1)
	}

	// An explicit new pin replaces it, and is not cleared.
	seed("repin")
	exec(`UPDATE secrets SET pinned_version=$1, value_rev=DEFAULT WHERE owned_by='alice' AND name='repin'`, pinV2)
	if _, pin := rowPin(t, pool, "alice", "repin"); pin != pinV2 {
		t.Fatalf("an update that set a new pin left %q; want %s", pin, pinV2)
	}

	// The migrator's move to local, which writes the pin itself.
	exec(`DELETE FROM secrets`)
	seed("moved")
	if _, err := s.Migrate(ctx, MigrateLocal, func(string, string) {}); err != nil {
		t.Fatalf("Migrate to local: %v", err)
	}
	cleared("moved", "")
	if got := rowOf(t, pool, "alice", "moved"); got.version != encVersion {
		t.Fatalf("the moved row is enc_version %d; want %d", got.version, encVersion)
	}
}

func TestPutVersioned_CleanUpByOutcome(t *testing.T) {
	ctx := t.Context()
	t.Run("committed", func(t *testing.T) {
		s, pool, ext := pinStore(t)
		var seen string
		ext.onDisable = func() {
			// Disable runs once the row is committed: another connection sees the new pin.
			_ = pool.QueryRow(ctx, `SELECT COALESCE(pinned_version, '') FROM secrets WHERE owned_by='alice' AND name='tok'`).Scan(&seen)
		}
		ext.add("kv/alice/tok-g1#2", pinV2, []string{pinV1}, []string{pinV3})
		mustPut(t, s, "alice", "tok", "v")
		got := ext.disabled()
		if len(got) != 1 || got[0].ref != "kv/alice/tok-g1#2@"+pinV2 || !slices.Equal(got[0].versions, []string{pinV1, pinV3}) {
			t.Fatalf("Disable calls = %+v; want one, of the superseded and the extra versions, before Put returned", got)
		}
		if seen != pinV2 {
			t.Fatalf("Disable ran with the row's pin %q; want %s (committed)", seen, pinV2)
		}
		ext.add("kv/alice/tok-g1#3", pinV4, nil, nil)
		mustPut(t, s, "alice", "tok", "w")
		if n := len(ext.disabled()); n != 1 {
			t.Fatalf("a save with nothing to disable made %d Disable calls in all; want 1", n)
		}
	})
	t.Run("statement fails", func(t *testing.T) {
		s, pool, ext := pinStore(t)
		for _, q := range []string{
			`CREATE FUNCTION pin_test_refuse() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'pin test: row refused'; END $$`,
			`CREATE TRIGGER pin_test_refuse BEFORE INSERT OR UPDATE ON secrets FOR EACH ROW WHEN (NEW.name = 'refused') EXECUTE FUNCTION pin_test_refuse()`,
		} {
			if _, err := pool.Exec(ctx, q); err != nil {
				t.Fatal(err)
			}
		}
		var lockFree bool
		ext.onDisable = func() {
			// The transaction was rolled back first: its advisory lock on the row is gone.
			conn, err := pool.Acquire(ctx)
			if err != nil {
				return
			}
			defer conn.Release()
			if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1, $2)`, db.SecretRowLockClass, rowLockKey("alice", "refused")).Scan(&lockFree); err == nil && lockFree {
				_, _ = conn.Exec(ctx, `SELECT pg_advisory_unlock($1, $2)`, db.SecretRowLockClass, rowLockKey("alice", "refused"))
			}
		}
		ext.add("kv/alice/refused-g1#1", pinV1, []string{pinV3}, []string{pinV2})
		err := s.For("alice").Put(ctx, "refused", []byte("v"))
		if !errors.Is(err, secretstore.ErrRowNotWritten) || !strings.Contains(err.Error(), "not promoted") {
			t.Fatalf("Put = %v; want ErrRowNotWritten saying the version was not promoted", err)
		}
		got := ext.disabled()
		if len(got) != 1 || !slices.Equal(got[0].versions, []string{pinV1, pinV2}) {
			t.Fatalf("Disable calls = %+v; want one, of the new version and the extra ones (not the superseded)", got)
		}
		if !lockFree {
			t.Fatal("Disable ran while the failed save's transaction still held the row's lock")
		}
		if n := count(t, pool, `SELECT count(*) FROM secrets WHERE name='refused'`); n != 0 {
			t.Fatalf("a refused first save left %d rows", n)
		}
	})
	t.Run("commit fails", func(t *testing.T) {
		s, pool, ext := pinStore(t)
		ext.add("kv/alice/unknown-g1#1", pinV1, nil, nil)
		mustPut(t, s, "alice", "unknown", "v")
		for _, q := range []string{
			`CREATE FUNCTION pin_test_fail_at_commit() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'pin test: commit refused'; END $$`,
			`CREATE CONSTRAINT TRIGGER pin_test_fail_at_commit AFTER INSERT OR UPDATE ON secrets DEFERRABLE INITIALLY DEFERRED FOR EACH ROW WHEN (NEW.name = 'unknown') EXECUTE FUNCTION pin_test_fail_at_commit()`,
		} {
			if _, err := pool.Exec(ctx, q); err != nil {
				t.Fatal(err)
			}
		}
		// A new object, so a known commit would schedule the old one's removal.
		ext.add("kv/alice/unknown-g2#1", pinV2, []string{pinV1}, []string{pinV3})
		err := s.For("alice").Put(ctx, "unknown", []byte("w"))
		if !errors.Is(err, secretstore.ErrRowNotWritten) || !strings.Contains(err.Error(), "unknown") {
			t.Fatalf("Put = %v; want ErrRowNotWritten saying whether the row was written is unknown", err)
		}
		waitClean(t)
		if d, r := ext.disabled(), ext.removed(); len(d) != 0 || len(r) != 0 {
			t.Fatalf("an unknown commit disabled %+v and removed %+v; want nothing touched", d, r)
		}
		if kekID, pin := rowPin(t, pool, "alice", "unknown"); kekID != "pinkv:kv/alice/unknown-g1#1" || pin != pinV1 {
			t.Fatalf("row = (%q, %q); want the first save's", kekID, pin)
		}
	})
}

func TestGet_FollowsAChangedRowOnlyOnVersionGone(t *testing.T) {
	ctx := t.Context()
	tests := []struct {
		name string
		// arrange runs after the first save is made unreadable; it returns
		// the hook that runs inside the first open.
		arrange func(t *testing.T, s *Store, pool *pgxpool.Pool, ext *pinExt) func()
		owner   string // the view reading, "alice" unless set
		wantVal string // "" for a refusal
		wantErr error
		wantRef string // the row NoteRow recorded
		opens   int    // how many times the store was opened
	}{
		{
			name: "a changed row is followed",
			arrange: func(t *testing.T, _ *Store, pool *pgxpool.Pool, ext *pinExt) func() {
				ext.put("kv/alice/tok-g2#1", pinV2, "newer")
				return func() { moveRow(t, pool, "alice", "tok", "kv/alice/tok-g2#1", pinV2) }
			},
			wantVal: "newer",
			wantRef: "pinkv:kv/alice/tok-g2#1@" + pinV2,
			opens:   2,
		},
		{
			name:    "an unchanged row",
			arrange: func(*testing.T, *Store, *pgxpool.Pool, *pinExt) func() { return nil },
			wantErr: secretstore.ErrVersionGone,
			wantRef: "pinkv:kv/alice/tok-g1#1@" + pinV1,
			opens:   1,
		},
		{
			name: "a refusal that is not a gone version",
			arrange: func(t *testing.T, _ *Store, pool *pgxpool.Pool, ext *pinExt) func() {
				ext.put("kv/alice/tok-g2#1", pinV2, "newer")
				ext.getErr[pinV1] = fmt.Errorf("denied: %w", kek.ErrAccess)
				return func() { moveRow(t, pool, "alice", "tok", "kv/alice/tok-g2#1", pinV2) }
			},
			wantErr: kek.ErrAccess,
			wantRef: "pinkv:kv/alice/tok-g1#1@" + pinV1,
			opens:   1,
		},
		{
			name: "the re-read fails",
			arrange: func(*testing.T, *Store, *pgxpool.Pool, *pinExt) func() {
				return nil // the test cancels the caller inside the first open
			},
			wantErr: secretstore.ErrVersionGone,
			wantRef: "pinkv:kv/alice/tok-g1#1@" + pinV1,
			opens:   1,
		},
		{
			name: "the row was deleted",
			arrange: func(t *testing.T, _ *Store, pool *pgxpool.Pool, _ *pinExt) func() {
				return func() {
					if _, err := pool.Exec(ctx, `DELETE FROM secrets WHERE owned_by='alice' AND name='tok'`); err != nil {
						t.Error(err)
					}
				}
			},
			wantErr: secretstore.ErrVersionGone,
			wantRef: "pinkv:kv/alice/tok-g1#1@" + pinV1,
			opens:   1,
		},
		{
			name: "the row now belongs to another owner",
			arrange: func(t *testing.T, s *Store, pool *pgxpool.Pool, ext *pinExt) func() {
				// The operator's row is the one read; the hook gives alice her own.
				ext.put("kv/alice/tok-g2#1", pinV2, "alice's own")
				return func() {
					if _, err := pool.Exec(ctx, `INSERT INTO secrets (owned_by, name, enc_version, kek_id, wrapped_dek, ciphertext, pinned_version)
						VALUES ('alice', 'tok', 2, 'pinkv:kv/alice/tok-g2#1', ''::bytea, ''::bytea, $1)`, pinV2); err != nil {
						t.Error(err)
					}
				}
			},
			owner:   "operator",
			wantErr: secretstore.ErrVersionGone,
			wantRef: "pinkv:kv/operator/tok-g1#1@" + pinV1,
			opens:   1,
		},
		{
			name: "a second gone version",
			arrange: func(t *testing.T, _ *Store, pool *pgxpool.Pool, _ *pinExt) func() {
				return func() { moveRow(t, pool, "alice", "tok", "kv/alice/tok-g2#1", pinV2) }
			},
			wantErr: secretstore.ErrVersionGone,
			wantRef: "pinkv:kv/alice/tok-g1#1@" + pinV1,
			opens:   2,
		},
		{
			name: "the second open is unavailable",
			arrange: func(t *testing.T, _ *Store, pool *pgxpool.Pool, ext *pinExt) func() {
				ext.put("kv/alice/tok-g2#1", pinV2, "newer")
				ext.getErr[pinV2] = fmt.Errorf("busy: %w", secretstore.ErrUnavailable)
				return func() { moveRow(t, pool, "alice", "tok", "kv/alice/tok-g2#1", pinV2) }
			},
			wantErr: secretstore.ErrVersionGone,
			wantRef: "pinkv:kv/alice/tok-g1#1@" + pinV1,
			opens:   2,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			s, pool, ext := pinStore(t)
			owner := "alice"
			if tc.owner == "operator" {
				owner = ""
			}
			object := "kv/" + owner + "/tok-g1#1"
			if owner == "" {
				object = "kv/operator/tok-g1#1"
			}
			ext.add(object, pinV1, nil, nil)
			mustPut(t, s, owner, "tok", "first")
			ext.lose(pinV1)
			hook := tc.arrange(t, s, pool, ext)
			rctx, cancel := context.WithCancel(ctx)
			defer cancel()
			if tc.name == "the re-read fails" {
				hook = cancel
			}
			ext.mu.Lock()
			ext.onGet = hook
			ext.mu.Unlock()
			sctx, row := secretstore.SiteAudited(rctx)
			// NoteRow runs after the open, once, for the row returned: no
			// open of a followed row has seen a noted row.
			var noted []bool
			ext.mu.Lock()
			ext.seen = func() { noted = append(noted, row.Found) }
			ext.mu.Unlock()
			got, err := s.For("alice").Get(sctx, "tok")
			if tc.wantErr == nil {
				if err != nil || string(got) != tc.wantVal {
					t.Fatalf("Get = (%q, %v); want %q", got, err, tc.wantVal)
				}
			} else {
				if !errors.Is(err, tc.wantErr) {
					t.Fatalf("Get = (%q, %v); want an error matching %v", got, err, tc.wantErr)
				}
				if tc.wantErr == secretstore.ErrVersionGone && !strings.Contains(err.Error(), pinV1) {
					t.Fatalf("Get returned %v; want the first open's error, which names %s", err, pinV1)
				}
			}
			if len(noted) != tc.opens || slices.Contains(noted, true) {
				t.Fatalf("Get opened the store %d times, with the row already noted at %v; want %d opens, none after a NoteRow", len(noted), noted, tc.opens)
			}
			if row.Ref != tc.wantRef || !row.Found {
				t.Fatalf("NoteRow recorded %+v; want the row with ref %s, once", row, tc.wantRef)
			}
		})
	}
}

// moveRow points a pointer row at object and version, as a save by another
// replica does between a reader's read of the row and its open.
func moveRow(t *testing.T, pool *pgxpool.Pool, owner, name, object, ver string) {
	t.Helper()
	if _, err := pool.Exec(context.Background(), `UPDATE secrets SET kek_id=$3, pinned_version=$4, value_rev=DEFAULT WHERE owned_by=$1 AND name=$2`, owner, name, "pinkv:"+object, ver); err != nil {
		t.Error(err)
	}
}

func TestRemoveOldExternal_ComparesCanonicalObjects(t *testing.T) {
	s, pool, ext := pinStore(t)
	ctx := t.Context()
	seed := func(name, kekID string) {
		t.Helper()
		if _, err := pool.Exec(ctx, `INSERT INTO secrets (owned_by, name, enc_version, kek_id, wrapped_dek, ciphertext)
			VALUES ('alice', $1, 2, $2, ''::bytea, ''::bytea)`, name, kekID); err != nil {
			t.Fatal(err)
		}
	}
	// A row spelled with the explicit port: the canonical spelling names its object.
	seed("tok", "pinkv:kv:443/alice/tok-g1#1")
	named, _, err := s.removeOldExternal(ctx, "alice", "tok", "pinkv", "kv/alice/tok-g1#1")
	if err != nil || !named || len(ext.removed()) != 0 {
		t.Fatalf("removing the canonical spelling = (named %v, %v), %d deletes; want it skipped", named, err, len(ext.removed()))
	}
	// Another object is removed.
	if named, _, err = s.removeOldExternal(ctx, "alice", "tok", "pinkv", "kv/alice/tok-g0#1"); err != nil || named || len(ext.removed()) != 1 {
		t.Fatalf("removing an older object = (named %v, %v), %d deletes; want one delete", named, err, len(ext.removed()))
	}

	// A store whose Ref ignores the recorded ref (Vault's shape): while the row is
	// that store's pointer, the recheck skips whatever object is asked for.
	ext.ignoreRef = true
	seed("other", "pinkv:kv/alice/anything#1")
	named, _, err = s.removeOldExternal(ctx, "alice", "other", "pinkv", "kv/alice/elsewhere#1")
	if err != nil || !named || len(ext.removed()) != 1 {
		t.Fatalf("a Ref-ignoring store = (named %v, %v), %d deletes; want it skipped while the row is its pointer", named, err, len(ext.removed()))
	}
	// Once the row is local, nothing names the object.
	mustPut(t, mixedStore(t, pool, mustIdentity(t), false, ext, false), "alice", "local", "v")
	if named, _, err = s.removeOldExternal(ctx, "alice", "local", "pinkv", "kv/alice/elsewhere#1"); err != nil || named || len(ext.removed()) != 2 {
		t.Fatalf("a local row = (named %v, %v), %d deletes; want a delete", named, err, len(ext.removed()))
	}
}

func TestPutVersioned_LegacyMoveKeepsTheOldNameRecoverable(t *testing.T) {
	s, pool, ext := pinStore(t)
	ctx := t.Context()
	// A row no release pinned (an earlier release wrote it).
	if _, err := pool.Exec(ctx, `INSERT INTO secrets (owned_by, name, enc_version, kek_id, wrapped_dek, ciphertext)
		VALUES ('alice', 'legacy', 2, 'pinkv:kv/alice/legacy-g0#3', ''::bytea, ''::bytea)`); err != nil {
		t.Fatal(err)
	}
	ext.add("kv/alice/legacy-g1#1", pinV1, nil, nil)
	mustPut(t, s, "alice", "legacy", "v")
	waitClean(t)
	if got := ext.removed(); len(got) != 1 || !got[0].keep || secretstore.RefObject(got[0].ref) != "kv/alice/legacy-g0" {
		t.Fatalf("the move of an unpinned row removed %+v; want its old name, with KeepRecoverable", got)
	}

	// A pinned row's rollover removes the old name as configured.
	ext.add("kv/alice/legacy-g2#1", pinV2, nil, nil)
	mustPut(t, s, "alice", "legacy", "w")
	waitClean(t)
	if got := ext.removed(); len(got) != 2 || got[1].keep || secretstore.RefObject(got[1].ref) != "kv/alice/legacy-g1" {
		t.Fatalf("a pinned rollover removed %+v; want the old generation, without KeepRecoverable", got)
	}

	// The same object removes nothing.
	ext.add("kv/alice/legacy-g2#2", pinV3, nil, nil)
	mustPut(t, s, "alice", "legacy", "x")
	waitClean(t)
	if n := len(ext.removed()); n != 2 {
		t.Fatalf("a save to the same object made %d deletes in all; want 2", n)
	}
}

func TestPutExternal_NonVersionedRefusesAPinnedRef(t *testing.T) {
	pool := rekeyDatabase(t)
	ctx := t.Context()
	inner := newPinExt()
	ext := plainExt{External: inner, put: func() (string, error) { return "kv/alice/tok-g1#1@" + pinV1, nil }}
	if _, ok := any(ext).(secretstore.Versioned); ok {
		t.Fatal("plainExt must not implement Versioned")
	}
	s := mixedStore(t, pool, mustIdentity(t), false, ext, true)
	err := s.For("alice").Put(ctx, "tok", []byte("v"))
	if !errors.Is(err, secretstore.ErrRowNotWritten) {
		t.Fatalf("Put = %v; want ErrRowNotWritten", err)
	}
	if n := count(t, pool, `SELECT count(*) FROM secrets WHERE name='tok'`); n != 0 {
		t.Fatalf("a refused ref left %d rows", n)
	}

	// With a row already there, it is unchanged.
	if _, err := pool.Exec(ctx, `INSERT INTO secrets (owned_by, name, enc_version, kek_id, wrapped_dek, ciphertext)
		VALUES ('alice', 'tok', 2, 'pinkv:kv/alice/tok-g0#1', ''::bytea, ''::bytea)`); err != nil {
		t.Fatal(err)
	}
	var before, after string
	q := `SELECT kek_id || '|' || COALESCE(pinned_version, '') || '|' || value_rev::text FROM secrets WHERE owned_by='alice' AND name='tok'`
	if err := pool.QueryRow(ctx, q).Scan(&before); err != nil {
		t.Fatal(err)
	}
	if err := s.For("alice").Put(ctx, "tok", []byte("v")); !errors.Is(err, secretstore.ErrRowNotWritten) {
		t.Fatalf("Put over a row = %v; want ErrRowNotWritten", err)
	}
	if err := pool.QueryRow(ctx, q).Scan(&after); err != nil || after != before {
		t.Fatalf("row changed from %q to %q (%v)", before, after, err)
	}
}
