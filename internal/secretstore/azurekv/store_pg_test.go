// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package azurekv

// Store mode end to end: the pg store selected as "azurekv", its pointer rows
// in a real Postgres, its values in the in-process fake Key Vault. Guarded by
// WARDYN_TEST_PG; each test gets its own throwaway database.

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"filippo.io/age"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	secretstorepg "github.com/cjohnstoniv/wardyn/internal/secretstore/pg"
	"github.com/cjohnstoniv/wardyn/internal/secretstore/secretstoretest"
)

func throwawayDB(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("WARDYN_TEST_PG")
	if dsn == "" {
		t.Skip("WARDYN_TEST_PG not set; skipping Postgres-backed store-mode test")
	}
	ctx := context.Background()
	admin, err := db.Connect(ctx, dsn)
	if err != nil {
		t.Fatalf("connect admin: %v", err)
	}
	name := "wardyn_akv_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if _, err := admin.Exec(ctx, `CREATE DATABASE `+name); err != nil {
		admin.Close()
		t.Fatalf("create %s: %v", name, err)
	}
	t.Cleanup(func() {
		_, _ = admin.Exec(context.Background(), `SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname=$1 AND pid <> pg_backend_pid()`, name)
		_, _ = admin.Exec(context.Background(), `DROP DATABASE IF EXISTS `+name)
		admin.Close()
	})
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatal(err)
	}
	u.Path = "/" + name
	pool, err := db.Connect(ctx, u.String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := db.Migrate(ctx, pool); err != nil {
		t.Fatalf("migrate: %v", err)
	}
	return pool
}

// storeMode builds the registered "azurekv" store; id may be nil (no age key).
func storeMode(t *testing.T, pool *pgxpool.Pool, ext secretstore.External, id age.Identity) *secretstorepg.Store {
	t.Helper()
	s, err := secretstore.New(Name, secretstore.Deps{Pool: pool, AgeIdentity: id, External: ext})
	if err != nil {
		t.Fatalf("secretstore.New(azurekv): %v", err)
	}
	return s.(*secretstorepg.Store)
}

func kekID(t *testing.T, pool *pgxpool.Pool, owner, name string) string {
	t.Helper()
	var id string
	if err := pool.QueryRow(t.Context(), `SELECT kek_id FROM secrets WHERE owned_by=$1 AND name=$2`, owner, name).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

// pinnedVersion is the version id the row's last save pinned ("" for none).
func pinnedVersion(t *testing.T, pool *pgxpool.Pool, owner, name string) string {
	t.Helper()
	var pin string
	if err := pool.QueryRow(t.Context(), `SELECT COALESCE(pinned_version, '') FROM secrets WHERE owned_by=$1 AND name=$2`, owner, name).Scan(&pin); err != nil {
		t.Fatal(err)
	}
	return pin
}

// kekObject is the ref an older release reads for the row: kek_id without its
// store prefix, which never carries a pin.
func kekObject(t *testing.T, pool *pgxpool.Pool, owner, name string) string {
	t.Helper()
	return strings.TrimPrefix(kekID(t, pool, owner, name), Name+":")
}

// pinnedRef is the ref a reader opens for the row: its object and its pin.
func pinnedRef(t *testing.T, pool *pgxpool.Pool, owner, name string) string {
	t.Helper()
	return kekObject(t, pool, owner, name) + "@" + pinnedVersion(t, pool, owner, name)
}

// secretOf is the Key Vault secret name the row's kek_id names.
func secretOf(t *testing.T, ext *Store, pool *pgxpool.Pool, owner, name string) string {
	t.Helper()
	sn, _, _, err := ext.parse(owner, name, kekObject(t, pool, owner, name))
	if err != nil {
		t.Fatal(err)
	}
	return sn
}

// enabledIDs are the enabled version ids of secret sn, in creation order.
func enabledIDs(f *fakeKV, sn string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var ids []string
	if s := f.secrets[sn]; s != nil {
		for _, v := range s.versions {
			if v.enabled {
				ids = append(ids, v.id)
			}
		}
	}
	return ids
}

// calledWith returns the vault calls ("<METHOD> <path>") that start with prefix.
func calledWith(f *fakeKV, prefix string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			out = append(out, c)
		}
	}
	return out
}

func putOK(t *testing.T, s secretstore.Store, name, value string) {
	t.Helper()
	if err := s.Put(t.Context(), name, []byte(value)); err != nil {
		t.Fatalf("Put %s=%q: %v", name, value, err)
	}
}

func getOK(t *testing.T, s secretstore.Store, name, want string) {
	t.Helper()
	if v, err := s.Get(t.Context(), name); err != nil || string(v) != want {
		t.Fatalf("Get %s = (%q, %v); want %q", name, v, err, want)
	}
}

// holder holds vault calls before the vault acts on them, until release.
type holder struct {
	reached, resume chan struct{}
	first, once     sync.Once
	n               atomic.Int32
	max             int32
}

// holdCalls holds each of the first max vault calls that match accepts (every
// one when max is 0), as the vault receives it. Its release runs at cleanup, so
// a held call never outlives the fake.
func holdCalls(t *testing.T, f *fakeKV, max int, match func(*http.Request) bool) *holder {
	t.Helper()
	h := &holder{reached: make(chan struct{}), resume: make(chan struct{}), max: int32(max)}
	t.Cleanup(h.release)
	f.mu.Lock()
	f.before = func(r *http.Request) {
		if !match(r) {
			return
		}
		if n := h.n.Add(1); h.max > 0 && n > h.max {
			return
		}
		h.first.Do(func() { close(h.reached) })
		<-h.resume
	}
	f.mu.Unlock()
	return h
}

func (h *holder) release() { h.once.Do(func() { close(h.resume) }) }

// wait returns once a call is held.
func (h *holder) wait(t *testing.T) {
	t.Helper()
	select {
	case <-h.reached:
	case <-time.After(10 * time.Second):
		t.Fatal("no vault call reached the hold")
	}
}

// getLatest matches a read of the newest version of secret sn; getVersion, a
// read of one version of it.
func getLatest(sn string) func(*http.Request) bool {
	return func(r *http.Request) bool {
		return r.Method == http.MethodGet && strings.TrimSuffix(r.URL.Path, "/") == "/secrets/"+sn
	}
}

func getVersion(sn, version string) func(*http.Request) bool {
	return func(r *http.Request) bool {
		return r.Method == http.MethodGet && r.URL.Path == "/secrets/"+sn+"/"+version
	}
}

// writeOf matches a write of value (any secret).
func writeOf(value string) func(*http.Request) bool {
	want := `"value":"` + base64.StdEncoding.EncodeToString([]byte(value)) + `"`
	return func(r *http.Request) bool {
		if r.Method != http.MethodPut || !strings.HasPrefix(r.URL.Path, "/secrets/") {
			return false
		}
		b, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(b)) // the vault reads it next
		return strings.Contains(string(b), want)
	}
}

// rowTransactionEnded fails the test when a transaction still holds the row's
// lock: a vault call that comes while one is open could be held up by it.
func rowTransactionEnded(t *testing.T, pool *pgxpool.Pool, owner, name string) {
	t.Helper()
	if _, err := pool.Exec(t.Context(), `SELECT 1 FROM secrets WHERE owned_by=$1 AND name=$2 FOR UPDATE NOWAIT`, owner, name); err != nil {
		t.Errorf("the row %s/%s is locked as the vault call arrives: %v", owner, name, err)
	}
}

// refuseRows makes the database refuse every write of a row whose name matches
// the LIKE pattern, until dropRefusal.
func refuseRows(t *testing.T, pool *pgxpool.Pool, like string) {
	t.Helper()
	if _, err := pool.Exec(t.Context(), `
		CREATE FUNCTION refuse_row() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'row refused'; END $$;
		CREATE TRIGGER refuse_row BEFORE INSERT OR UPDATE ON secrets FOR EACH ROW WHEN (NEW.name LIKE '`+like+`') EXECUTE FUNCTION refuse_row();`); err != nil {
		t.Fatal(err)
	}
}

func dropRefusal(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	if _, err := pool.Exec(t.Context(), `DROP TRIGGER refuse_row ON secrets`); err != nil {
		t.Fatal(err)
	}
}

// olderWriterUpsert is the row write an earlier release made after it wrote a
// version: it points kek_id at ref (no pin) and takes a new revision.
func olderWriterUpsert(t *testing.T, pool *pgxpool.Pool, owner, name, ref string) {
	t.Helper()
	if _, err := pool.Exec(t.Context(), `
		INSERT INTO secrets (owned_by, name, enc_version, kek_id, wrapped_dek, ciphertext) VALUES ($1, $2, 2, $3, ''::bytea, ''::bytea)
		ON CONFLICT (owned_by, name) DO UPDATE
			SET enc_version=2, kek_id=$3, wrapped_dek=''::bytea, ciphertext=''::bytea, updated_at=now(), value_rev=DEFAULT`,
		owner, name, Name+":"+ref); err != nil {
		t.Fatal(err)
	}
}

// holdAdvisory takes an advisory lock on its own connection until release.
// The connection is held by a goroutine of its own, so the test goroutine can
// still use the pool under WARDYN_TEST_POOL_GUARD.
func holdAdvisory(t *testing.T, pool *pgxpool.Pool, class, key int32) (release func()) {
	t.Helper()
	held, done, ended := make(chan error, 1), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(ended)
		conn, err := pool.Acquire(context.Background())
		if err != nil {
			held <- err
			return
		}
		defer conn.Release()
		if _, err := conn.Exec(context.Background(), `SELECT pg_advisory_lock($1, $2)`, class, key); err != nil {
			held <- err
			return
		}
		held <- nil
		<-done
		_, _ = conn.Exec(context.Background(), `SELECT pg_advisory_unlock($1, $2)`, class, key)
	}()
	if err := <-held; err != nil {
		t.Fatal(err)
	}
	release = sync.OnceFunc(func() { close(done); <-ended })
	t.Cleanup(release)
	return release
}

// holdRowLock holds the store-mode row lock of (owner, name), as a Put does.
func holdRowLock(t *testing.T, pool *pgxpool.Pool, owner, name string) (release func()) {
	t.Helper()
	return holdAdvisory(t, pool, db.SecretRowLockClass, int32(crc32.ChecksumIEEE([]byte(owner+"\x00"+name))))
}

// waitAdvisoryHeld waits up to bound for a session to hold the two-key
// advisory lock (class, key). A lock that never shows is logged, not failed:
// the caller then goes on as it would have without the wait.
func waitAdvisoryHeld(t *testing.T, pool *pgxpool.Pool, class, key int32, bound time.Duration) {
	t.Helper()
	for deadline := time.Now().Add(bound); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		var n int
		if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM pg_locks WHERE locktype='advisory' AND granted AND objsubid=2 AND classid::int8=$1 AND objid::int8=$2
			AND database=(SELECT oid FROM pg_database WHERE datname=current_database())`, int64(class), int64(key)).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			return
		}
	}
	t.Logf("no session held the advisory lock (%d, %d) within %v", class, key, bound)
}

// waitRowLockWaiters returns once n sessions wait on row locks.
func waitRowLockWaiters(t *testing.T, pool *pgxpool.Pool, n int) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		var waiting int
		if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM pg_locks WHERE locktype='advisory' AND objsubid=2 AND classid::int8=$1 AND NOT granted
			AND database=(SELECT oid FROM pg_database WHERE datname=current_database())`, int64(db.SecretRowLockClass)).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting >= n {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d sessions wait on row locks; want %d", waiting, n)
		}
	}
}

// versionedExternal is what a store-mode test wraps: an External that is also
// Versioned, so the row store takes its versioned path through the wrapper.
type versionedExternal interface {
	secretstore.External
	secretstore.Versioned
}

func TestAzureKV_Conformance(t *testing.T) {
	pool := throwawayDB(t)
	ext := newFakeStore(t, newFakeKV(t))
	secretstoretest.RunConformance(t, func(t *testing.T) secretstore.Store { return storeMode(t, pool, ext, nil) })
}

// A value removed at Key Vault behind a pointer row is a refusal, never
// not-found, for the operator's row and a person's alike.
func TestAzureKV_TamperConformance(t *testing.T) {
	pool := throwawayDB(t)
	f := newFakeKV(t)
	ext := newFakeStore(t, f)
	secretstoretest.RunTamperConformance(t, func(t *testing.T) secretstore.Store { return storeMode(t, pool, ext, nil) },
		func(t *testing.T, owner, name string) {
			ref := kekID(t, pool, owner, name)
			sn := secretstore.RefObject(ref[strings.LastIndexByte(ref, '/')+1:])
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.secrets[sn] == nil {
				t.Fatalf("no secret %s to remove (row ref %s)", sn, ref)
			}
			delete(f.secrets, sn)
		})
}

// The row is a pointer: kek_id "azurekv:<vault-host>/<stem>-g<gen>#<n>", no
// ciphertext; a replace is a new version of the same name, counted.
func TestStoreMode_RowIsAPointerAndAReplaceIsAVersion(t *testing.T) {
	pool := throwawayDB(t)
	f := newFakeKV(t)
	ext := newFakeStore(t, f)
	s := storeMode(t, pool, ext, nil)
	ctx := t.Context()
	for _, v := range []string{"one", "two", "three"} {
		if err := s.For("alice").Put(ctx, "pat", []byte(v)); err != nil {
			t.Fatal(err)
		}
	}
	var ver int16
	var wrapped, ct []byte
	if err := pool.QueryRow(ctx, `SELECT enc_version, wrapped_dek, ciphertext FROM secrets WHERE owned_by='alice' AND name='pat'`).Scan(&ver, &wrapped, &ct); err != nil {
		t.Fatal(err)
	}
	id := kekID(t, pool, "alice", "pat")
	want := regexp.MustCompile(`^azurekv:` + regexp.QuoteMeta(ext.c.host) + `/ns1-people-[0-9a-f]{32}-g[0-9a-z]+#3$`)
	if ver != 2 || !want.MatchString(id) || len(wrapped) != 0 || len(ct) != 0 {
		t.Fatalf("row = (v%d, %q, %d wrapped, %d ct); want a v2 pointer at count 3", ver, id, len(wrapped), len(ct))
	}
	sn, _, _, _ := ext.parse("alice", "pat", strings.TrimPrefix(id, "azurekv:"))
	if enabled, total := f.liveVersions(sn); enabled != 1 || total != 3 {
		t.Fatalf("versions: %d enabled of %d; want 1 of 3", enabled, total)
	}
	if v, err := s.For("alice").Get(ctx, "pat"); err != nil || string(v) != "three" {
		t.Fatalf("Get = (%q, %v)", v, err)
	}
	if s.Name() != Name || !strings.HasPrefix(s.StoresExternally(), "Key Vault ") {
		t.Fatalf("Name/StoresExternally = %q/%q", s.Name(), s.StoresExternally())
	}
}

// The generation rollover: once the row moves to a new name, the old
// generation is deleted and purged.
func TestStoreMode_RolloverRemovesTheOldGeneration(t *testing.T) {
	pool := throwawayDB(t)
	f := newFakeKV(t)
	ext := newFakeStore(t, f, func(c *Config) { c.MaxVersions = 2 })
	s := storeMode(t, pool, ext, nil)
	ctx := t.Context()
	for _, v := range []string{"a", "b"} {
		if err := s.Put(ctx, "k", []byte(v)); err != nil {
			t.Fatal(err)
		}
	}
	old := kekID(t, pool, "", "k")
	if err := s.Put(ctx, "k", []byte("c")); err != nil {
		t.Fatal(err)
	}
	secretstorepg.WaitForCleanUps(t.Context())
	now := kekID(t, pool, "", "k")
	if secretstore.RefObject(now) == secretstore.RefObject(old) || !strings.HasSuffix(now, "#1") {
		t.Fatalf("kek_id %q after %q; want a new generation", now, old)
	}
	oldName, _, _, _ := ext.parse("", "k", strings.TrimPrefix(old, "azurekv:"))
	f.mu.Lock()
	_, live := f.secrets[oldName]
	_, soft := f.deleted[oldName]
	n := len(f.secrets)
	f.mu.Unlock()
	if live || soft || n != 1 {
		t.Fatalf("old generation live %v, soft-deleted %v, %d names; want it purged and one name left", live, soft, n)
	}
	if v, err := s.Get(ctx, "k"); err != nil || string(v) != "c" {
		t.Fatalf("Get = (%q, %v)", v, err)
	}
}

// Two Puts for one row from two replicas are serialised on the row's lock:
// the second reaches Key Vault only after the first has written its row, so
// their writes and disables never interleave. Afterwards one version is
// enabled, the row's pin.
func TestStoreMode_PutsForOneRowAreSerialised(t *testing.T) {
	pool := throwawayDB(t)
	f := newFakeKV(t)
	ext := newFakeStore(t, f)
	a, b := storeMode(t, pool, ext, nil), storeMode(t, pool, ext, nil)
	ctx := t.Context()
	if err := a.Put(ctx, "k", []byte("v0")); err != nil {
		t.Fatal(err)
	}
	held, release := make(chan struct{}), make(chan struct{})
	var puts atomic.Int32
	f.mu.Lock()
	f.after = func(r *http.Request) {
		if r.Method == http.MethodPut && puts.Add(1) == 1 {
			close(held) // A's version is written; A has not seen the answer
			<-release
		}
	}
	f.mu.Unlock()
	errs := make(chan error, 2)
	go func() { errs <- a.Put(ctx, "k", []byte("a")) }()
	<-held
	calls := f.count("")
	go func() { errs <- b.Put(ctx, "k", []byte("b")) }()
	// B is waiting on the row's lock, not writing.
	for deadline := time.Now().Add(10 * time.Second); ; {
		var waiting int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM pg_locks WHERE locktype='advisory' AND objsubid=2 AND classid::int8=$1 AND NOT granted
			AND database=(SELECT oid FROM pg_database WHERE datname=current_database())`, int64(db.SecretRowLockClass)).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting == 1 {
			break
		}
		if time.Now().After(deadline) {
			close(release)
			t.Fatalf("B never waited on the row lock (%d vault calls made while A was held)", f.count("")-calls)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if n := f.count("") - calls; n != 0 {
		t.Fatalf("B made %d vault calls while A held the row", n)
	}
	close(release)
	for range 2 {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	if v, err := b.Get(ctx, "k"); err != nil || string(v) != "b" {
		t.Fatalf("Get = (%q, %v); want the later Put's value", v, err)
	}
	sn := secretOf(t, ext, pool, "", "k")
	if enabled, total := f.liveVersions(sn); enabled != 1 || total != 3 {
		t.Fatalf("versions: %d enabled of %d; want 1 of 3", enabled, total)
	}
	// The one enabled version is the one the row pins.
	if ids, pin := enabledIDs(f, sn), pinnedVersion(t, pool, "", "k"); !slices.Equal(ids, []string{pin}) {
		t.Fatalf("enabled versions %v; want only the pin %q", ids, pin)
	}
}

// Rule 18 with versions: a save whose row cannot be written disables only the
// version it wrote, never anything the row reads, and deletes nothing: the
// version was never pinned, so no row reads it.
func TestStoreMode_ARowFailureDisablesOnlyItsOwnVersion(t *testing.T) {
	pool := throwawayDB(t)
	f := newFakeKV(t)
	ext := newFakeStore(t, f)
	s := storeMode(t, pool, ext, nil)
	ctx := t.Context()
	putOK(t, s, "boom", "first")
	sn := secretOf(t, ext, pool, "", "boom")
	obj, pin := kekObject(t, pool, "", "boom"), pinnedVersion(t, pool, "", "boom")
	rev0, err := s.Revision(ctx, "boom")
	if err != nil {
		t.Fatal(err)
	}
	refuseRows(t, pool, "boom%")
	err = s.Put(ctx, "boom", []byte("second"))
	if !errors.Is(err, secretstore.ErrRowNotWritten) || !strings.Contains(err.Error(), "not promoted") || !strings.Contains(err.Error(), "it was disabled") {
		t.Fatalf("Put on an existing row with the row refused = %v; want ErrRowNotWritten saying the version was not promoted, and was disabled", err)
	}
	getOK(t, s, "boom", "first")
	if rev1, err := s.Revision(ctx, "boom"); err != nil || rev1 != rev0 {
		t.Fatalf("Revision after the refused save = (%q, %v); want %q", rev1, err, rev0)
	}
	if kekObject(t, pool, "", "boom") != obj || pinnedVersion(t, pool, "", "boom") != pin {
		t.Fatal("the refused save moved the row")
	}
	if enabled, total := f.liveVersions(sn); enabled != 1 || total != 2 || !slices.Equal(enabledIDs(f, sn), []string{pin}) {
		t.Fatalf("versions: %d enabled of %d; want the new one disabled and only the pin %q enabled", enabled, total, pin)
	}

	// A first save has no row to keep: the name it wrote stays, disabled.
	err = s.Put(ctx, "boom-new", []byte("v"))
	if !errors.Is(err, secretstore.ErrRowNotWritten) || !strings.Contains(err.Error(), "not promoted") {
		t.Fatalf("Put of a new row with the row refused = %v; want ErrRowNotWritten saying the version was not promoted", err)
	}
	var rows int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM secrets WHERE name='boom-new'`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("rows named boom-new = (%d, %v); want none", rows, err)
	}
	secretstorepg.WaitForCleanUps(ctx)
	f.mu.Lock()
	var disabled []string
	for name, sec := range f.secrets {
		if strings.HasPrefix(name, ext.stem("", "boom-new")+"-g") && len(sec.versions) == 1 && !sec.versions[0].enabled {
			disabled = append(disabled, name)
		}
	}
	live, soft := len(f.secrets), len(f.deleted)
	f.mu.Unlock()
	if len(disabled) != 1 || live != 2 || soft != 0 {
		t.Fatalf("Key Vault holds %d live names (%d of them boom-new's, disabled), %d deleted; want boom's and one disabled boom-new name, none deleted", live, len(disabled), soft)
	}
	if n := f.count("DELETE"); n != 0 {
		t.Fatalf("%d DELETE calls; want none", n)
	}
}

// Rule 17: a row whose value is gone at the vault is a refusal, never
// ErrNotFound, so loadOrCreateSecret can never mint a boot key over it.
func TestStoreMode_ValueGoneBehindARowIsNotNotFound(t *testing.T) {
	pool := throwawayDB(t)
	f := newFakeKV(t)
	s := storeMode(t, pool, newFakeStore(t, f), nil)
	ctx := t.Context()
	if err := s.Put(ctx, "wardyn-signing-key", []byte("pem")); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.secrets = map[string]*kvSecret{}
	f.mu.Unlock()
	_, err := s.Get(ctx, "wardyn-signing-key")
	if err == nil || errors.Is(err, secretstore.ErrNotFound) || !strings.Contains(err.Error(), "wardyn-signing-key") {
		t.Fatalf("Get with the value gone = %v; want a refusal naming the row that is NOT ErrNotFound", err)
	}
}

// Rule 16 through the database: Alice's row pointed at Bob's value refuses,
// naming Alice's row.
func TestStoreMode_PointerMovedToAnotherOwnerIsRefused(t *testing.T) {
	pool := throwawayDB(t)
	s := storeMode(t, pool, newFakeStore(t, newFakeKV(t)), nil)
	ctx := t.Context()
	if err := s.For("bob").Put(ctx, "pat", []byte("bob-secret")); err != nil {
		t.Fatal(err)
	}
	if err := s.For("alice").Put(ctx, "pat", []byte("alice-secret")); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE secrets SET kek_id=(SELECT kek_id FROM secrets WHERE owned_by='bob' AND name='pat') WHERE owned_by='alice' AND name='pat'`); err != nil {
		t.Fatal(err)
	}
	v, err := s.For("alice").Get(ctx, "pat")
	if err == nil || string(v) == "bob-secret" || !strings.Contains(err.Error(), `owned_by="alice"`) {
		t.Fatalf("alice's moved pointer read (%q, %v); want a refusal naming her row", v, err)
	}
	if err := s.For("alice").Delete(ctx, "pat"); err == nil {
		t.Fatal("Delete followed a moved pointer")
	}
	if v, err := s.For("bob").Get(ctx, "pat"); err != nil || string(v) != "bob-secret" {
		t.Fatalf("bob's value after alice's refused Delete = (%q, %v)", v, err)
	}
}

// The delete report reaches the caller through the pg store.
func TestStoreMode_DeleteReportsWhatTheVaultKept(t *testing.T) {
	pool := throwawayDB(t)
	f := newFakeKV(t)
	f.purgeForbidden = true
	s := storeMode(t, pool, newFakeStore(t, f), nil)
	if err := s.Put(t.Context(), "k", []byte("v")); err != nil {
		t.Fatal(err)
	}
	ctx, rep := secretstore.WithDeleteReport(t.Context())
	if err := s.Delete(ctx, "k"); err != nil {
		t.Fatal(err)
	}
	if *rep != (secretstore.DeleteReport{Store: Name, Purged: false, RecoverableDays: 90}) {
		t.Fatalf("report = %+v", *rep)
	}
	if _, err := s.Get(t.Context(), "k"); !errors.Is(err, secretstore.ErrNotFound) {
		t.Fatalf("Get after Delete = %v; want ErrNotFound (the row is gone)", err)
	}
}

// DeleteEverywhere removes every owner's value from the store, not only the
// rows, and a store failure keeps every row.
func TestStoreMode_DeleteEverywhereRemovesEveryOwnersValue(t *testing.T) {
	pool := throwawayDB(t)
	f := newFakeKV(t)
	s := storeMode(t, pool, newFakeStore(t, f), nil)
	ctx := t.Context()
	for _, owner := range []string{"", "alice", "bob"} {
		if err := s.For(owner).Put(ctx, "k", []byte("v-"+owner)); err != nil {
			t.Fatal(err)
		}
	}
	f.mu.Lock()
	f.force = []int{403}
	f.mu.Unlock()
	if _, err := s.DeleteEverywhere(ctx, []string{"k"}); err == nil {
		t.Fatal("DeleteEverywhere succeeded with Key Vault refusing")
	}
	if v, err := s.For("bob").Get(ctx, "k"); err != nil || string(v) != "v-bob" {
		t.Fatalf("after a failed DeleteEverywhere, Get = (%q, %v); want the value intact", v, err)
	}
	f.mu.Lock()
	f.force = nil
	f.mu.Unlock()
	if n, err := s.DeleteEverywhere(ctx, []string{"k"}); err != nil || n != 3 {
		t.Fatalf("DeleteEverywhere = (%d, %v), want 3 rows removed", n, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.secrets) != 0 {
		t.Fatalf("DeleteEverywhere left %d secrets in Key Vault", len(f.secrets))
	}
}

// The half-way shape: one owner's external delete goes through before a
// second owner's is refused. The call still errors and every row survives —
// including the first owner's, now a dangling pointer — that dangling
// pointer reads as a definitive refusal, never ErrNotFound (rule 17), and a
// retry once the fault clears finishes the job.
func TestStoreMode_DeleteEverywhereHalfway(t *testing.T) {
	pool := throwawayDB(t)
	f := newFakeKV(t)
	ext := newFakeStore(t, f)
	s := storeMode(t, pool, ext, nil)
	ctx := t.Context()
	for _, owner := range []string{"alice", "bob"} {
		if err := s.For(owner).Put(ctx, "k", []byte("v-"+owner)); err != nil {
			t.Fatal(err)
		}
	}

	// Both secret names, computed up front while both rows are guaranteed to
	// still exist: deleteExternalEverywhere's SELECT has no ORDER BY, so which
	// owner survives is not fixed, and reading a row's kek_id after a mutation
	// has already removed it would fail here instead of at the assertion below.
	snAlice, _, _, _ := ext.parse("alice", "k", strings.TrimPrefix(kekID(t, pool, "alice", "k"), "azurekv:"))
	snBob, _, _, _ := ext.parse("bob", "k", strings.TrimPrefix(kekID(t, pool, "bob", "k"), "azurekv:"))

	// Key Vault refuses every call naming bob's secret. Per the ORDER BY note
	// above, this produces the half-way shape (one owner through, one
	// refused) only if Postgres visits alice's row before bob's — true in
	// practice for a freshly inserted 2-row match, though not guaranteed; the
	// assertions below don't assume WHICH owner that is, only that exactly
	// one of them is.
	f.mu.Lock()
	f.denyPath = ext.stem("bob", "k")
	f.mu.Unlock()

	if _, err := s.DeleteEverywhere(ctx, []string{"k"}); err == nil {
		t.Fatal("DeleteEverywhere succeeded with bob's delete refused")
	}
	f.mu.Lock()
	_, aliceLive := f.secrets[snAlice]
	_, bobLive := f.secrets[snBob]
	f.mu.Unlock()
	if aliceLive == bobLive {
		t.Fatalf("alice live=%v, bob live=%v; want exactly one owner's value removed (the half-way shape)", aliceLive, bobLive)
	}
	deletedOwner, keptOwner, keptValue := "alice", "bob", "v-bob"
	if aliceLive {
		deletedOwner, keptOwner, keptValue = "bob", "alice", "v-alice"
	}

	var n int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM secrets WHERE name='k'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("%d rows survive the failed DeleteEverywhere, want 2", n)
	}

	// The fault only ever named bob's delete; clear it before reading back, so
	// the Gets below check the row/value state, not the fault itself.
	f.mu.Lock()
	f.denyPath = ""
	f.mu.Unlock()

	// deletedOwner's row is now a dangling pointer: a definitive refusal,
	// never ErrNotFound, so loadOrCreateSecret can never mint a boot key over it.
	if _, err := s.For(deletedOwner).Get(ctx, "k"); err == nil || errors.Is(err, secretstore.ErrNotFound) {
		t.Fatalf("Get on %s's dangling pointer = %v; want a refusal that is NOT ErrNotFound", deletedOwner, err)
	}
	// keptOwner's value is untouched.
	if v, err := s.For(keptOwner).Get(ctx, "k"); err != nil || string(v) != keptValue {
		t.Fatalf("Get on %s = (%q, %v); want the value intact", keptOwner, v, err)
	}

	// A retry with the fault cleared completes and leaves no rows.
	if n, err := s.DeleteEverywhere(ctx, []string{"k"}); err != nil || n != 2 {
		t.Fatalf("retried DeleteEverywhere = (%d, %v), want (2, nil)", n, err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.secrets) != 0 {
		t.Fatalf("DeleteEverywhere left %d secrets in Key Vault", len(f.secrets))
	}
}

// Rule 22: migrate both ways, idempotent, nothing left behind (not even a
// soft-deleted secret). A move to Key Vault pins each row to the version it
// wrote, and a move back to local clears the pin.
func TestMigrate_BothWaysLeavesNothingBehind(t *testing.T) {
	pool := throwawayDB(t)
	f := newFakeKV(t)
	ext := newFakeStore(t, f)
	id, _ := age.GenerateHybridIdentity()
	ctx := t.Context()
	local, err := secretstore.New("pg", secretstore.Deps{Pool: pool, AgeIdentity: id, External: ext})
	if err != nil {
		t.Fatal(err)
	}
	rows := map[[2]string]string{{"", "wardyn-signing-key"}: "pem", {"", "github-app-key"}: "k", {"alice", "pat"}: "a\x00\xff"}
	for r, v := range rows {
		if err := local.For(r[0]).Put(ctx, r[1], []byte(v)); err != nil {
			t.Fatal(err)
		}
	}
	lps := local.(*secretstorepg.Store)
	reads := 0
	count := func(string, string) { reads++ }
	check := func(wantVersion int16) {
		t.Helper()
		for r, v := range rows {
			if got, err := local.For(r[0]).Get(ctx, r[1]); err != nil || string(got) != v {
				t.Fatalf("Get %v = (%q, %v), want %q", r, got, err, v)
			}
		}
		var n int
		_ = pool.QueryRow(ctx, `SELECT count(*) FROM secrets WHERE enc_version <> $1`, wantVersion).Scan(&n)
		if n != 0 {
			t.Fatalf("%d rows are not at enc_version %d", n, wantVersion)
		}
	}
	if res, err := lps.Migrate(ctx, Name, count); err != nil || res.Moved != 3 || reads != 3 {
		t.Fatalf("Migrate to azurekv = (%d, %v), %d reads; want 3 moved, 3 reads", res.Moved, err, reads)
	}
	check(2)
	var unpinned, pinned int
	if err := pool.QueryRow(ctx, `SELECT count(*) FILTER (WHERE pinned_version IS NULL), count(*) FILTER (WHERE pinned_version ~ '^[0-9a-f]{32}$') FROM secrets`).Scan(&unpinned, &pinned); err != nil || unpinned != 0 || pinned != 3 {
		t.Fatalf("after moving to Key Vault, %d rows have no pin and %d have a version id (%v); want every row pinned", unpinned, pinned, err)
	}
	if res, err := lps.Migrate(ctx, Name, count); err != nil || res.Moved != 0 {
		t.Fatalf("re-run = (%d, %v), want (0, nil)", res.Moved, err)
	}
	if res, err := lps.Migrate(ctx, secretstorepg.MigrateLocal, count); err != nil || res.Moved != 3 || res.SoftDeleted != 0 {
		t.Fatalf("Migrate to local = (%+v, %v), want 3 moved, none left soft-deleted", res, err)
	}
	check(1)
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM secrets WHERE pinned_version IS NOT NULL`).Scan(&pinned); err != nil || pinned != 0 {
		t.Fatalf("after moving back to local, %d rows keep a pin (%v); want none", pinned, err)
	}
	f.mu.Lock()
	live, soft := len(f.secrets), len(f.deleted)
	f.mu.Unlock()
	if live+soft != 0 {
		t.Fatalf("Key Vault still holds %d live and %d deleted secrets after moving back", live, soft)
	}
}

// A save that lands while the migrator opens a row takes the version the
// migrator meant to read: the open finds it gone, and the migrator reads the
// row again and moves the value the row names now.
func TestMigrate_ToLocalFollowsASaveDuringItsOpen(t *testing.T) {
	pool := throwawayDB(t)
	f := newFakeKV(t)
	ext := newFakeStore(t, f)
	id, _ := age.GenerateHybridIdentity()
	st := storeMode(t, pool, ext, id)
	view := st.For("alice")
	ctx := t.Context()
	if err := view.Put(ctx, "pat", []byte("v1")); err != nil {
		t.Fatal(err)
	}
	sn, pin := secretOf(t, ext, pool, "alice", "pat"), pinnedVersion(t, pool, "alice", "pat")
	var fired atomic.Bool
	match := getVersion(sn, pin)
	f.mu.Lock()
	f.before = func(r *http.Request) { // the migrator's read of the first save: another save lands first
		if match(r) && fired.CompareAndSwap(false, true) {
			if err := view.Put(ctx, "pat", []byte("v2")); err != nil {
				t.Errorf("the save during the open: %v", err)
			}
		}
	}
	f.mu.Unlock()
	res, err := st.Migrate(ctx, secretstorepg.MigrateLocal, func(string, string) {})
	if err != nil || res.Moved != 1 || !fired.Load() {
		t.Fatalf("Migrate to local = (%+v, %v), save during the open %v; want 1 moved, no error", res, err, fired.Load())
	}
	var version int16
	if err := pool.QueryRow(ctx, `SELECT enc_version FROM secrets WHERE owned_by='alice' AND name='pat'`).Scan(&version); err != nil || version != 1 {
		t.Fatalf("enc_version = (%d, %v), want 1: the row holds the value locally", version, err)
	}
	if got, err := view.Get(ctx, "pat"); err != nil || string(got) != "v2" {
		t.Fatalf("Get after the migration = (%q, %v); want the value saved during the open", got, err)
	}
}

// A version the migrator wrote for a row that then does not move (the row
// changed under it, or its update failed) is disabled, never read by a row and
// never deleted by name: the write and its duplicates are the only things it
// touches, and the name it leaves is one `wardynd -reconcile` lists.
func TestMigrate_AVersionWrittenForARowThatDoesNotMoveIsDisabled(t *testing.T) {
	setup := func(t *testing.T) (*pgxpool.Pool, *fakeKV, *Store, *secretstorepg.Store) {
		pool := throwawayDB(t)
		f := newFakeKV(t)
		ext := newFakeStore(t, f)
		base, ticks := time.Now().Truncate(time.Millisecond), new(atomic.Int64)
		ext.now = func() time.Time { return base.Add(time.Duration(ticks.Add(1)) * time.Millisecond) } // each new generation is a new name
		ext.rand = func() uint32 { return 0x31337 }
		id, _ := age.GenerateHybridIdentity()
		local, err := secretstore.New("pg", secretstore.Deps{Pool: pool, AgeIdentity: id, External: ext})
		if err != nil {
			t.Fatal(err)
		}
		if err := local.For("alice").Put(t.Context(), "pat", []byte("v1")); err != nil {
			t.Fatal(err)
		}
		return pool, f, ext, local.(*secretstorepg.Store)
	}
	// vault reports each name's enabled and total versions.
	vault := func(f *fakeKV) (names int, enabled []int) {
		f.mu.Lock()
		defer f.mu.Unlock()
		for _, sec := range f.secrets {
			n := 0
			for _, v := range sec.versions {
				if v.enabled {
					n++
				}
			}
			enabled = append(enabled, n)
		}
		return len(f.secrets), enabled
	}
	t.Run("the row changed before the commit", func(t *testing.T) {
		pool, f, ext, st := setup(t)
		var fired, disabled atomic.Bool
		f.mu.Lock()
		f.before = func(r *http.Request) { // the migrator's write: the row changes before its commit
			if r.Method == http.MethodPut && strings.HasPrefix(r.URL.Path, "/secrets/") && fired.CompareAndSwap(false, true) {
				if _, err := pool.Exec(t.Context(), `UPDATE secrets SET value_rev=DEFAULT WHERE owned_by='alice' AND name='pat'`); err != nil {
					t.Errorf("change the row: %v", err)
				}
			}
			if r.Method == http.MethodPatch && disabled.CompareAndSwap(false, true) {
				rowTransactionEnded(t, pool, "alice", "pat")
			}
		}
		f.mu.Unlock()
		res, err := st.Migrate(t.Context(), Name, func(string, string) {})
		if err != nil || res.Moved != 1 || !fired.Load() {
			t.Fatalf("Migrate = (%+v, %v), row changed %v; want the row read again and moved", res, err, fired.Load())
		}
		names, enabled := vault(f)
		slices.Sort(enabled)
		if names != 2 || !slices.Equal(enabled, []int{0, 1}) {
			t.Fatalf("Key Vault holds %d names with %v enabled versions; want the first write's name disabled and the second's live", names, enabled)
		}
		if ids, pin := enabledIDs(f, secretOf(t, ext, pool, "alice", "pat")), pinnedVersion(t, pool, "alice", "pat"); !slices.Equal(ids, []string{pin}) {
			t.Fatalf("enabled versions %v; want only the row's pin %q", ids, pin)
		}
		if n := f.count("DELETE"); n != 0 {
			t.Fatalf("%d DELETE calls; want none", n)
		}
	})
	t.Run("the row's update fails", func(t *testing.T) {
		pool, f, _, st := setup(t)
		refuseRows(t, pool, "pat")
		var disabled atomic.Bool
		f.mu.Lock()
		f.before = func(r *http.Request) {
			if r.Method == http.MethodPatch && disabled.CompareAndSwap(false, true) {
				rowTransactionEnded(t, pool, "alice", "pat")
			}
		}
		f.mu.Unlock()
		if res, err := st.Migrate(t.Context(), Name, func(string, string) {}); err == nil {
			t.Fatalf("Migrate with the row's update refused = (%+v, nil); want an abort", res)
		}
		var version int16
		if err := pool.QueryRow(t.Context(), `SELECT enc_version FROM secrets WHERE owned_by='alice' AND name='pat'`).Scan(&version); err != nil || version != 1 || pinnedVersion(t, pool, "alice", "pat") != "" {
			t.Fatalf("row after the refused move = (version %d, %v); want it local and unpinned", version, err)
		}
		if names, enabled := vault(f); names != 1 || !slices.Equal(enabled, []int{0}) {
			t.Fatalf("Key Vault holds %d names with %v enabled versions; want the one write, disabled", names, enabled)
		}
		if n := f.count("DELETE"); n != 0 {
			t.Fatalf("%d DELETE calls; want none", n)
		}
	})
}

// hidesVersioned shows only External's methods, as a store that does not pin
// versions would, though what it wraps hands back pinned refs.
type hidesVersioned struct{ secretstore.External }

// A store that is not Versioned cannot return a ref that names a version: the
// migrator refuses the write, the row stays where it was, and the value it
// wrote (reached by no row) is removed again.
func TestMigrate_ANonVersionedStoreCannotReturnAPinnedRef(t *testing.T) {
	pool := throwawayDB(t)
	f := newFakeKV(t)
	id, _ := age.GenerateHybridIdentity()
	ctx := t.Context()
	local, err := secretstore.New("pg", secretstore.Deps{Pool: pool, AgeIdentity: id, External: hidesVersioned{newFakeStore(t, f)}})
	if err != nil {
		t.Fatal(err)
	}
	if err := local.For("alice").Put(ctx, "pat", []byte("v1")); err != nil {
		t.Fatal(err)
	}
	res, err := local.(*secretstorepg.Store).Migrate(ctx, Name, func(string, string) {})
	if err == nil || !strings.Contains(err.Error(), "names a version") {
		t.Fatalf("Migrate = (%+v, %v); want an abort saying the store returned a ref that names a version", res, err)
	}
	var version int16
	if err := pool.QueryRow(ctx, `SELECT enc_version FROM secrets WHERE owned_by='alice' AND name='pat'`).Scan(&version); err != nil || version != 1 || pinnedVersion(t, pool, "alice", "pat") != "" {
		t.Fatalf("row after the refusal = (version %d, %v); want it local and unpinned", version, err)
	}
	if got, err := local.For("alice").Get(ctx, "pat"); err != nil || string(got) != "v1" {
		t.Fatalf("Get = (%q, %v); want v1 from the local row", got, err)
	}
	f.mu.Lock()
	live := len(f.secrets)
	f.mu.Unlock()
	if live != 0 {
		t.Fatalf("Key Vault holds %d live names; want the value the refused write left removed again", live)
	}
}

// A write the vault answers 404 is no copy: the migration aborts and the row
// keeps its local ciphertext, its version and its revision.
func TestMigrate_AnUnconfirmedWriteLeavesTheLocalRowAlone(t *testing.T) {
	pool := throwawayDB(t)
	f := newFakeKV(t)
	ext := newFakeStore(t, f)
	id, _ := age.GenerateHybridIdentity()
	ctx := t.Context()
	local, err := secretstore.New("pg", secretstore.Deps{Pool: pool, AgeIdentity: id, External: ext})
	if err != nil {
		t.Fatal(err)
	}
	if err := local.For("alice").Put(ctx, "pat", []byte("v1")); err != nil {
		t.Fatal(err)
	}
	type rowState struct {
		version int16
		rev     int64
		ct      []byte
	}
	state := func() (r rowState) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT enc_version, value_rev, ciphertext FROM secrets WHERE owned_by='alice' AND name='pat'`).Scan(&r.version, &r.rev, &r.ct); err != nil {
			t.Fatal(err)
		}
		return r
	}
	before := state()
	forceNextWrite(f, http.StatusNotFound)
	if res, err := local.(*secretstorepg.Store).Migrate(ctx, Name, func(string, string) {}); err == nil {
		t.Fatalf("Migrate with the write answered 404 = (%+v, nil); want an abort", res)
	}
	if after := state(); after.version != before.version || after.rev != before.rev || !bytes.Equal(after.ct, before.ct) {
		t.Fatalf("row after the unconfirmed write = (version %d, rev %d), was (%d, %d); want it unchanged", after.version, after.rev, before.version, before.rev)
	}
	if got, err := local.For("alice").Get(ctx, "pat"); err != nil || string(got) != "v1" {
		t.Fatalf("Get = (%q, %v), want v1 from the local row", got, err)
	}
}

// On a vault that withholds purge, a migration back to local leaves each old
// copy soft-deleted: the result counts them, and -reconcile lists them.
func TestMigrate_ToLocalWithPurgeWithheldReportsWhatItLeft(t *testing.T) {
	pool := throwawayDB(t)
	f := newFakeKV(t)
	f.purgeForbidden = true
	ext := newFakeStore(t, f)
	id, _ := age.GenerateHybridIdentity()
	ctx := t.Context()
	local, err := secretstore.New("pg", secretstore.Deps{Pool: pool, AgeIdentity: id, External: ext})
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"a", "b"} {
		if err := local.Put(ctx, n, []byte("v-"+n)); err != nil {
			t.Fatal(err)
		}
	}
	lps := local.(*secretstorepg.Store)
	if res, err := lps.Migrate(ctx, Name, func(string, string) {}); err != nil || res.Moved != 2 {
		t.Fatalf("Migrate to azurekv = (%+v, %v)", res, err)
	}
	res, err := lps.Migrate(ctx, secretstorepg.MigrateLocal, func(string, string) {})
	if err != nil || res.Moved != 2 || res.SoftDeleted != 2 {
		t.Fatalf("Migrate to local = (%+v, %v); want 2 moved, 2 left soft-deleted", res, err)
	}
	rep, err := lps.Reconcile(ctx)
	if err != nil || len(rep.Dangling)+len(rep.Orphans) != 0 || len(rep.SoftDeleted) != 2 {
		t.Fatalf("Reconcile = (%+v, %v); want the two soft-deleted copies, no drift", rep, err)
	}
	for _, e := range rep.SoftDeleted {
		if e.RecoverableDays != 90 {
			t.Fatalf("soft-deleted %+v; want 90 recoverable days", e)
		}
	}
}

// A row's claim on a value comes from the stem its owner and name derive, so
// a pointer forged to another row's secret hides nothing from the orphan list.
func TestReconcile_AForgedPointerDoesNotHideAnOrphan(t *testing.T) {
	pool := throwawayDB(t)
	ext := newFakeStore(t, newFakeKV(t))
	s := storeMode(t, pool, ext, nil)
	ctx := t.Context()
	if err := s.For("alice").Put(ctx, "pat", []byte("v")); err != nil {
		t.Fatal(err)
	}
	pinnedBobRef, err := ext.Put(ctx, "bob", "orphan", "", []byte("v"), false)
	if err != nil {
		t.Fatal(err)
	}
	bobRef, _ := secretstore.SplitVersion(pinnedBobRef) // kek_id never carries a pin
	if _, err := pool.Exec(ctx, `UPDATE secrets SET kek_id=$1 WHERE owned_by='alice' AND name='pat'`, Name+":"+bobRef); err != nil {
		t.Fatal(err)
	}
	rep, err := s.Reconcile(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Dangling) != 1 || !strings.Contains(rep.Dangling[0], `owned_by="alice"`) {
		t.Fatalf("dangling = %v; want alice's forged row", rep.Dangling)
	}
	if len(rep.Orphans) != 2 {
		t.Fatalf("orphans = %+v; want bob's value and alice's own, which the forged row no longer names", rep.Orphans)
	}
}

func TestReconcile_ReportsBothSidesAndDeletesNothing(t *testing.T) {
	pool := throwawayDB(t)
	f := newFakeKV(t)
	ext := newFakeStore(t, f)
	s := storeMode(t, pool, ext, nil)
	ctx := t.Context()
	for _, n := range []string{"kept", "dangling"} {
		if err := s.Put(ctx, n, []byte("v")); err != nil {
			t.Fatal(err)
		}
		if err := s.Put(ctx, n, []byte("w")); err != nil { // two versions: counts differ from Walk's refs
			t.Fatal(err)
		}
	}
	if _, err := ext.Put(ctx, "bob", "orphan", "", []byte("v"), false); err != nil {
		t.Fatal(err)
	}
	sn, _, _, _ := ext.parse("", "dangling", strings.TrimPrefix(kekID(t, pool, "", "dangling"), "azurekv:"))
	f.mu.Lock()
	f.secrets[sn].versions[1].enabled = false
	f.mu.Unlock()
	deletes, patches := f.count("DELETE"), f.count("PATCH")
	rep, err := s.Reconcile(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Checked != 2 || len(rep.Dangling) != 1 || !strings.Contains(rep.Dangling[0], "dangling") {
		t.Fatalf("report = %+v; want 2 checked, the one dangling row", rep)
	}
	if len(rep.Orphans) != 1 || rep.Orphans[0].Owner != "bob" || rep.Orphans[0].Name != "orphan" {
		t.Fatalf("orphans = %+v; want bob's orphan only", rep.Orphans)
	}
	if f.count("DELETE") != deletes || f.count("PATCH") != patches {
		t.Fatal("reconcile changed something")
	}
}

// A store-mode write is bounded as a whole, at six times
// WARDYN_SECRET_STORE_TIMEOUT: a stalling vault cannot hold the row's lock and
// a database connection for minutes.
func TestStoreMode_WriteIsBounded(t *testing.T) {
	pool := throwawayDB(t)
	f := newFakeKV(t)
	st, err := secretstore.New(Name, secretstore.Deps{Pool: pool, External: newFakeStore(t, f), ExternalTimeout: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if err := st.Put(ctx, "k", []byte("one")); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.after = func(*http.Request) { time.Sleep(time.Second) } // every vault answer stalls
	f.mu.Unlock()
	start := time.Now()
	err = st.Put(ctx, "k", []byte("two"))
	if took := time.Since(start); err == nil || took > 900*time.Millisecond {
		t.Fatalf("Put against a stalling vault = %v after %v; want a failure within the 300ms budget", err, took)
	}
	f.mu.Lock()
	f.after = nil
	f.mu.Unlock()
}

// CS-5 in Key Vault store mode: the erase says what the vault kept, so the
// erase text can name the recoverable window (§3 ERASE.BODY_AZURE), and the
// expiry sweep removes the value before the row.
func TestStoreMode_EraseAndSweepSayWhatTheVaultKept(t *testing.T) {
	pool := throwawayDB(t)
	f := newFakeKV(t)
	f.purgeForbidden = true
	s := storeMode(t, pool, newFakeStore(t, f), nil)
	ctx := t.Context()
	past := secretstore.WithExpiry(ctx, time.Now().Add(-time.Hour))
	for _, owner := range []string{"alice", "bob"} {
		if err := s.For(owner).Put(past, "sso", []byte("v-"+owner)); err != nil {
			t.Fatal(err)
		}
	}

	rep, err := secretstore.EraseOwner(ctx, s, "alice")
	if err != nil || rep != (secretstore.EraseReport{Count: 1, Store: Name, Purged: false, RecoverableDays: 90, Fenced: true}) {
		t.Fatalf("EraseOwner(alice) = (%+v, %v), want 1 erased, soft-deleted for 90 days", rep, err)
	}
	gone, err := s.DeleteExpired(ctx)
	if err != nil || len(gone) != 1 || gone[0].Owner != "bob" {
		t.Fatalf("DeleteExpired = (%+v, %v), want bob's sso", gone, err)
	}
	rc, err := s.Reconcile(ctx)
	if err != nil || rc.Checked != 0 || len(rc.Dangling) != 0 || len(rc.Orphans) != 0 || len(rc.SoftDeleted) != 2 {
		t.Fatalf("reconcile = (%+v, %v), want no rows, no orphans, and the two soft-deleted values", rc, err)
	}
}

// deleteBarrier holds a store-mode delete right after its external delete
// succeeds, until release: the window a concurrent Put must not land in.
type deleteBarrier struct {
	versionedExternal
	deleted, resume chan struct{}
	hit, once       sync.Once
}

func (b *deleteBarrier) Delete(ctx context.Context, owner, name, ref string) error {
	if err := b.versionedExternal.Delete(ctx, owner, name, ref); err != nil {
		return err
	}
	b.hit.Do(func() { close(b.deleted) })
	select {
	case <-b.resume:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (b *deleteBarrier) release() { b.once.Do(func() { close(b.resume) }) }

// deleteOp removes alice's "review-key" the way op does.
func deleteOp(ctx context.Context, st *secretstorepg.Store, op string) error {
	switch op {
	case "Delete":
		return st.For("alice").Delete(ctx, "review-key")
	case "DeleteEverywhere":
		n, err := st.DeleteEverywhere(ctx, []string{"review-key"})
		if err == nil && n != 1 {
			err = fmt.Errorf("DeleteEverywhere removed %d rows, want 1", n)
		}
		return err
	default:
		rep, err := secretstore.EraseOwner(ctx, st, "alice")
		if rep.Count != 1 {
			err = errors.Join(err, fmt.Errorf("EraseOwner deleted %d rows, want 1", rep.Count))
		}
		return err
	}
}

// waitOnRowLock waits until a session of pool's database is blocked on an
// advisory lock: the row lock a store-mode Put takes.
func waitOnRowLock(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); ; {
		var n int
		if err := pool.QueryRow(t.Context(),
			`SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND wait_event='advisory'`,
		).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the concurrent Put never waited on the row's lock")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// holdBeforeDelete holds an external delete BEFORE it runs, until release: the
// window in which a migration's old copy still exists and its lock is held.
type holdBeforeDelete struct {
	versionedExternal
	reached, resume chan struct{}
	hit, once       sync.Once
}

func (b *holdBeforeDelete) Delete(ctx context.Context, owner, name, ref string) error {
	b.hit.Do(func() { close(b.reached) })
	select {
	case <-b.resume:
	case <-ctx.Done():
		return ctx.Err()
	}
	return b.versionedExternal.Delete(ctx, owner, name, ref)
}

func (b *holdBeforeDelete) release() { b.once.Do(func() { close(b.resume) }) }

// putStaysBlocked waits until the store-mode Put behind putDone is seen waiting
// on a row lock (true), or has finished (false: it landed without waiting).
func putStaysBlocked(t *testing.T, pool *pgxpool.Pool, putDone chan error) bool {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		select {
		case err := <-putDone:
			putDone <- err
			return false
		default:
		}
		var n int
		if err := pool.QueryRow(t.Context(),
			`SELECT count(*) FROM pg_stat_activity WHERE datname=current_database() AND wait_event_type='Lock' AND wait_event='advisory'`,
		).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			return true
		}
	}
	t.Fatal("the concurrent Put neither waited on the row's lock nor finished")
	return false
}

// #1082: a credential re-saved while the migrator removes the row's old
// external copy is never lost. The removal is held before it runs; a store-mode
// Put of the same row must WAIT for it (the removal holds the row's lock),
// then land after it. Without the lock the Put re-points the row at the copy
// being removed and the removal deletes the new value: Get is refused.
func TestMigrate_ToLocalNeverLosesAResavedCredential(t *testing.T) {
	ctx := t.Context()
	pool := throwawayDB(t)
	f := newFakeKV(t)
	barrier := &holdBeforeDelete{versionedExternal: newFakeStore(t, f), reached: make(chan struct{}), resume: make(chan struct{})}
	t.Cleanup(barrier.release)
	id, _ := age.GenerateHybridIdentity()
	st := storeMode(t, pool, barrier, id)
	view := st.For("alice")
	if err := view.Put(ctx, "review-key", []byte("v1")); err != nil {
		t.Fatal(err)
	}

	migDone := make(chan error, 1)
	go func() {
		_, err := st.Migrate(ctx, secretstorepg.MigrateLocal, func(string, string) {})
		migDone <- err
	}()
	select {
	case <-barrier.reached:
	case <-time.After(5 * time.Second):
		t.Fatal("the migrator's external delete did not reach the barrier")
	}
	putDone := make(chan error, 1)
	go func() { putDone <- view.Put(ctx, "review-key", []byte("v2")) }()
	blocked := putStaysBlocked(t, pool, putDone)
	barrier.release()

	for what, ch := range map[string]chan error{"Migrate": migDone, "the concurrent Put": putDone} {
		select {
		case err := <-ch:
			if err != nil {
				t.Fatalf("%s: %v", what, err)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s did not finish", what)
		}
	}
	if !blocked {
		t.Error("the concurrent Put landed while the migrator was removing the old copy")
	}
	if got, err := view.Get(ctx, "review-key"); err != nil || string(got) != "v2" {
		t.Fatalf("Get = (%q, %v), want the re-saved v2", got, err)
	}
	f.mu.Lock()
	live := len(f.secrets)
	f.mu.Unlock()
	if live != 1 {
		t.Fatalf("Key Vault holds %d live secrets, want exactly one", live)
	}
}

// failDelete refuses every external delete.
type failDelete struct{ versionedExternal }

func (failDelete) Delete(context.Context, string, string, string) error {
	return errors.New("delete refused")
}

// #1082: a failed removal of the old copy is an orphan the error names, never
// a row pointing at nothing: the row already holds the value locally.
func TestMigrate_ToLocalLeavesAnOrphanNamedWhenTheOldCopyCannotBeRemoved(t *testing.T) {
	ctx := t.Context()
	pool := throwawayDB(t)
	ext := newFakeStore(t, newFakeKV(t))
	id, _ := age.GenerateHybridIdentity()
	st := storeMode(t, pool, failDelete{ext}, id)
	view := st.For("alice")
	if err := view.Put(ctx, "review-key", []byte("v1")); err != nil {
		t.Fatal(err)
	}
	_, err := st.Migrate(ctx, secretstorepg.MigrateLocal, func(string, string) {})
	for _, want := range []string{"review-key", "delete refused", "-reconcile"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("Migrate = %v, want an abort mentioning %q", err, want)
		}
	}
	var version int16
	if err := pool.QueryRow(ctx, `SELECT enc_version FROM secrets WHERE owned_by='alice' AND name='review-key'`).Scan(&version); err != nil || version != 1 {
		t.Fatalf("enc_version = (%d, %v), want 1: the row holds the value locally", version, err)
	}
	if got, err := view.Get(ctx, "review-key"); err != nil || string(got) != "v1" {
		t.Fatalf("Get = (%q, %v), want v1", got, err)
	}
	if rep, err := st.Reconcile(ctx); err != nil || len(rep.Orphans) != 1 {
		t.Fatalf("Reconcile = (%d orphans, %v), want the one old copy listed", len(rep.Orphans), err)
	}
}

// #1082: a read of a row being migrated is never refused. The removal is held
// right after it succeeded, before its transaction ends: the row must already
// hold the value locally.
func TestMigrate_ToLocalNeverRefusesAReadInFlight(t *testing.T) {
	ctx := t.Context()
	pool := throwawayDB(t)
	barrier := &deleteBarrier{versionedExternal: newFakeStore(t, newFakeKV(t)), deleted: make(chan struct{}), resume: make(chan struct{})}
	t.Cleanup(barrier.release)
	id, _ := age.GenerateHybridIdentity()
	st := storeMode(t, pool, barrier, id)
	view := st.For("alice")
	if err := view.Put(ctx, "review-key", []byte("v1")); err != nil {
		t.Fatal(err)
	}
	migDone := make(chan error, 1)
	go func() {
		_, err := st.Migrate(ctx, secretstorepg.MigrateLocal, func(string, string) {})
		migDone <- err
	}()
	select {
	case <-barrier.deleted:
	case <-time.After(5 * time.Second):
		t.Fatal("the migrator's external delete did not reach the barrier")
	}
	if got, err := view.Get(ctx, "review-key"); err != nil || string(got) != "v1" {
		t.Errorf("Get between the external delete and the end of the migration = (%q, %v), want v1", got, err)
	}
	barrier.release()
	if err := <-migDone; err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	if got, err := view.Get(ctx, "review-key"); err != nil || string(got) != "v1" {
		t.Fatalf("Get after the migration = (%q, %v), want v1", got, err)
	}
}

// #1057: a delete and a concurrent Put of the same row serialise. The delete
// is held right after its external delete (soft delete and purge); a Put of
// the row waits on the row's lock until the delete commits, then lands. The
// end state is one row pointing at the replacement, or no row and no value —
// never a live value with no row. EraseOwner's re-list may see the
// replacement, which it reports.
func TestStoreMode_DeleteRacesPutWithoutOrphan(t *testing.T) {
	for _, op := range []string{"Delete", "DeleteEverywhere", "EraseOwner"} {
		t.Run(op, func(t *testing.T) {
			ctx := t.Context()
			pool := throwawayDB(t)
			ext := newFakeStore(t, newFakeKV(t))
			barrier := &deleteBarrier{versionedExternal: ext, deleted: make(chan struct{}), resume: make(chan struct{})}
			t.Cleanup(barrier.release)
			st := storeMode(t, pool, barrier, nil)
			view := st.For("alice")
			if err := view.Put(ctx, "review-key", []byte("before-delete")); err != nil {
				t.Fatal(err)
			}
			ref := strings.TrimPrefix(kekID(t, pool, "alice", "review-key"), Name+":")

			done := make(chan error, 1)
			go func() { done <- deleteOp(ctx, st, op) }()
			select {
			case <-barrier.deleted:
			case <-time.After(5 * time.Second):
				t.Fatal("the external delete did not reach the barrier")
			}
			putDone := make(chan error, 1)
			go func() { putDone <- view.Put(ctx, "review-key", []byte("concurrent-replacement")) }()
			waitOnRowLock(t, pool)
			barrier.release()

			select {
			case err := <-done:
				if err != nil && (op != "EraseOwner" || !strings.Contains(err.Error(), "written while the erase ran")) {
					t.Fatalf("%s: %v", op, err)
				}
			case <-time.After(10 * time.Second):
				t.Fatalf("%s did not finish", op)
			}
			select {
			case err := <-putDone:
				if err != nil {
					t.Fatalf("the concurrent Put, once the delete committed: %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the concurrent Put did not finish")
			}

			names, err := view.List(ctx)
			if err != nil {
				t.Fatal(err)
			}
			entries, err := ext.Walk(ctx)
			if err != nil {
				t.Fatal(err)
			}
			switch len(names) {
			case 0:
				if len(entries) != 0 {
					t.Fatalf("no row, but Key Vault holds %d values: %+v", len(entries), entries)
				}
				if err := ext.Check(ctx, "alice", "review-key", ref); err == nil {
					t.Fatal("no row, but the value is live in Key Vault")
				}
			case 1:
				if v, err := view.Get(ctx, "review-key"); err != nil || string(v) != "concurrent-replacement" {
					t.Fatalf("Get = (%q, %v), want the concurrent replacement", v, err)
				}
			default:
				t.Fatalf("rows = %v", names)
			}
		})
	}
}

// drift is what -reconcile finds wrong: values no row points to, and rows
// whose value is gone.
func drift(t *testing.T, s *secretstorepg.Store) int {
	t.Helper()
	rep, err := s.Reconcile(t.Context())
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	return len(rep.Orphans) + len(rep.Dangling)
}

// T-18: rule 8's purge by provider UID and CS-5's erase by owner remove the
// value from Key Vault, not just the row.
func TestAzureKV_PurgeConformance(t *testing.T) {
	s := storeMode(t, throwawayDB(t), newFakeStore(t, newFakeKV(t)), nil)
	secretstoretest.RunPurgeConformance(t, func(*testing.T) secretstore.Store { return s }, func(t *testing.T) int { return drift(t, s) })
}

// A save whose clean-up fails is still a save: the row names the new version,
// its revision moves, and the call reports success. The version that stayed
// enabled is never read through the row, and a later save disables it.
func TestStoreMode_ACleanUpFailureLeavesTheSaveDone(t *testing.T) {
	pool := throwawayDB(t)
	f := newFakeKV(t)
	ext := newFakeStore(t, f)
	s := storeMode(t, pool, ext, nil)
	ctx := t.Context()
	putOK(t, s, "k", "old")
	sn := secretOf(t, ext, pool, "", "k")
	oldPin := pinnedVersion(t, pool, "", "k")
	rev0, err := s.Revision(ctx, "k")
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.after = func(r *http.Request) { // the call after the new version is written: the disable
		if r.Method == http.MethodPut {
			f.mu.Lock()
			f.force, f.after = []int{http.StatusForbidden}, nil
			f.mu.Unlock()
		}
	}
	f.mu.Unlock()
	if err := s.Put(ctx, "k", []byte("new")); err != nil {
		t.Fatalf("Put with the disable refused = %v; want nil: the row is written", err)
	}
	newPin := pinnedVersion(t, pool, "", "k")
	if rev1, err := s.Revision(ctx, "k"); err != nil || rev1 == rev0 || newPin == oldPin || newPin == "" {
		t.Fatalf("after the save: Revision (%q, %v) was %q, pin %q was %q; want a new revision and a new pin", rev1, err, rev0, newPin, oldPin)
	}
	getOK(t, s, "k", "new")
	if ids := enabledIDs(f, sn); !slices.Equal(ids, []string{oldPin, newPin}) {
		t.Fatalf("enabled versions %v; want the replaced one left enabled beside the pin", ids)
	}
	if err := s.Delete(secretstore.WithIfRevision(ctx, rev0), "k"); !errors.Is(err, secretstore.ErrRevisionChanged) {
		t.Fatalf("Delete with the old revision = %v; want ErrRevisionChanged", err)
	}
	getOK(t, s, "k", "new")

	putOK(t, s, "k", "newer")
	if ids, pin := enabledIDs(f, sn), pinnedVersion(t, pool, "", "k"); !slices.Equal(ids, []string{pin}) {
		t.Fatalf("after a later save, enabled versions %v; want only the pin %q", ids, pin)
	}
	getOK(t, s, "k", "newer")
}

// A replacement the vault stored but did not confirm (its answer names no
// version of this secret) is found by the tag the save wrote with it and
// pinned: the save succeeds, the row names that exact version, and its
// revision moves, as for any other save.
func TestStoreMode_UnconfirmedAcknowledgmentAdvancesTheRevision(t *testing.T) {
	pool := throwawayDB(t)
	f := newFakeKV(t)
	ext := newFakeStore(t, f)
	s := storeMode(t, pool, ext, nil)
	ctx := t.Context()
	putOK(t, s, "k", "old")
	sn := secretOf(t, ext, pool, "", "k")
	oldPin := pinnedVersion(t, pool, "", "k")
	rev0, err := s.Revision(ctx, "k")
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.setID = func(_, version string) string { return f.id("secrets", "someone-else", version) }
	f.mu.Unlock()
	if err := s.Put(ctx, "k", []byte("new")); err != nil {
		t.Fatalf("Put with an unconfirmed acknowledgment = %v; want nil: the tag finds the version", err)
	}
	newPin := pinnedVersion(t, pool, "", "k")
	if rev1, err := s.Revision(ctx, "k"); err != nil || rev1 == rev0 || newPin == "" || newPin == oldPin {
		t.Fatalf("after the save: Revision (%q, %v) was %q, pin %q was %q; want a new revision and a new pin", rev1, err, rev0, newPin, oldPin)
	}
	if ids := enabledIDs(f, sn); !slices.Equal(ids, []string{newPin}) {
		t.Fatalf("enabled versions %v; want only the version the tag found, %q", ids, newPin)
	}
	getOK(t, s, "k", "new")
	if err := s.Delete(secretstore.WithIfRevision(ctx, rev0), "k"); !errors.Is(err, secretstore.ErrRevisionChanged) {
		t.Fatalf("Delete with the old revision = %v; want ErrRevisionChanged", err)
	}
	getOK(t, s, "k", "new")
}

// cancelAfterPutVersion ends the caller's context as soon as the vault has
// accepted the new version, before the row is written. Set cancel once the
// seed save is done.
type cancelAfterPutVersion struct {
	versionedExternal
	t      *testing.T
	cancel context.CancelFunc
}

func (c *cancelAfterPutVersion) PutVersion(ctx context.Context, owner, name, prev string, value []byte, createOnly bool) (secretstore.Written, error) {
	w, err := c.versionedExternal.PutVersion(ctx, owner, name, prev, value, createOnly)
	if err != nil {
		c.t.Errorf("PutVersion: %v; the vault must accept the write for this test to mean anything", err)
		return w, err
	}
	if c.cancel != nil {
		c.cancel()
	}
	return w, nil
}

// The caller's context ending after the vault accepted the new version, before
// the row is written, must not leave the revision behind: the row write and its
// clean-up run on their own bound.
func TestStoreMode_CancelAfterTheVaultAcceptsStillMovesTheRevision(t *testing.T) {
	pool := throwawayDB(t)
	f := newFakeKV(t)
	ext := newFakeStore(t, f)
	wrap := &cancelAfterPutVersion{versionedExternal: ext, t: t}
	s := storeMode(t, pool, wrap, nil)
	ctx := t.Context()
	putOK(t, s, "k", "old")
	sn := secretOf(t, ext, pool, "", "k")
	rev0, err := s.Revision(ctx, "k")
	if err != nil {
		t.Fatal(err)
	}
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	wrap.cancel = cancel
	_ = s.Put(cctx, "k", []byte("new")) // any outcome: the checks below are on what the row serves
	if cctx.Err() == nil {
		t.Fatal("the caller's context was not cancelled")
	}
	if rev1, err := s.Revision(ctx, "k"); err != nil || rev1 == rev0 {
		t.Fatalf("Revision after the cancelled save = (%q, %v); want one that differs from %q", rev1, err, rev0)
	}
	getOK(t, s, "k", "new")
	if ids, pin := enabledIDs(f, sn), pinnedVersion(t, pool, "", "k"); !slices.Equal(ids, []string{pin}) {
		t.Fatalf("enabled versions %v; want only the pin %q", ids, pin)
	}
	if err := s.Delete(secretstore.WithIfRevision(ctx, rev0), "k"); !errors.Is(err, secretstore.ErrRevisionChanged) {
		t.Fatalf("Delete with the old revision = %v; want ErrRevisionChanged", err)
	}
	getOK(t, s, "k", "new")
}

// A write attempt that reaches the vault after its own save failed, and after
// a later save committed, is never served: the row reads the version the later
// save pinned, not the newest.
func TestStoreMode_ALateAttemptAfterALaterSaveIsNeverServed(t *testing.T) {
	pool := throwawayDB(t)
	f := newFakeKV(t)
	ext := newFakeStore(t, f)
	ext.c.backoff = 10 * time.Millisecond
	s := storeMode(t, pool, ext, nil)
	// Only save A runs on the short bound, so every attempt of it times out;
	// the seed, save B, Check and the reads run on the default one.
	short := newFakeStore(t, f, func(c *Config) { c.Timeout = 100 * time.Millisecond })
	short.c.backoff = 10 * time.Millisecond
	sShort := storeMode(t, pool, short, nil)
	ctx := t.Context()
	putOK(t, s, "k", "seed")
	sn := secretOf(t, ext, pool, "", "k")
	seedPin := pinnedVersion(t, pool, "", "k")
	rev0, err := s.Revision(ctx, "k")
	if err != nil {
		t.Fatal(err)
	}
	h := holdCalls(t, f, 0, writeOf("a")) // every attempt of save A stays at the vault
	if err := sShort.Put(ctx, "k", []byte("a")); err == nil {
		t.Fatal("Put with every write attempt held = nil; want a failure")
	}
	if rev, pin := mustRevision(t, s, "k"), pinnedVersion(t, pool, "", "k"); rev != rev0 || pin != seedPin {
		t.Fatalf("after the failed save: revision %q (was %q), pin %q (was %q); want the row unchanged", rev, rev0, pin, seedPin)
	}
	putOK(t, s, "k", "b")
	revB, pinB := mustRevision(t, s, "k"), pinnedVersion(t, pool, "", "k")
	if pinB == seedPin {
		t.Fatal("the later save did not pin its own version")
	}
	h.release()
	late := int(h.n.Load())
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, total := f.liveVersions(sn); total == 2+late {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the %d held attempts did not all land", late)
		}
	}
	if late == 0 || len(enabledIDs(f, sn)) != 1+late {
		t.Fatalf("%d attempts held, enabled versions %v; want the late attempts enabled beside the later save's version", late, enabledIDs(f, sn))
	}
	getOK(t, s, "k", "b")
	if rev := mustRevision(t, s, "k"); rev != revB {
		t.Fatalf("Revision after the late attempts landed = %q; want the later save's %q", rev, revB)
	}
	if err := ext.Check(ctx, "", "k", pinnedRef(t, pool, "", "k")); err != nil {
		t.Fatalf("Check = %v; want the pinned version to hold", err)
	}
	if got := secretOf(t, ext, pool, "", "k"); got != sn {
		t.Fatalf("Key Vault name %q; want it unchanged, %q (no new generation)", got, sn)
	}
}

func mustRevision(t *testing.T, s secretstore.Store, name string) string {
	t.Helper()
	rev, err := s.(*secretstorepg.Store).Revision(t.Context(), name)
	if err != nil {
		t.Fatal(err)
	}
	return rev
}

// A write whose answer names another secret, and whose resolving listing then
// fails, fails the save: the version it may have stored is not served before a
// row names it, and the row is untouched.
func TestStoreMode_AnUnconfirmedWriteIsNotServedBeforeTheRowNamesIt(t *testing.T) {
	pool := throwawayDB(t)
	f := newFakeKV(t)
	ext := newFakeStore(t, f)
	ext.c.backoff = 10 * time.Millisecond
	s := storeMode(t, pool, ext, nil)
	ctx := t.Context()
	putOK(t, s, "k", "seed")
	sn, seedPin := secretOf(t, ext, pool, "", "k"), pinnedVersion(t, pool, "", "k")
	rev0 := mustRevision(t, s, "k")
	f.mu.Lock()
	f.setID = func(_, version string) string { return f.id("secrets", "someone-else", version) }
	f.after = func(r *http.Request) { // the write is answered; the listing that would resolve it fails on every attempt
		if r.Method == http.MethodPut {
			f.mu.Lock()
			f.force, f.after = []int{503, 503, 503, 503}, nil
			f.mu.Unlock()
		}
	}
	f.mu.Unlock()
	err := s.Put(ctx, "k", []byte("new"))
	f.mu.Lock()
	f.force, f.setID = nil, nil
	f.mu.Unlock()
	if err == nil {
		t.Fatal("Put with an unconfirmed write and a failing listing = nil; want a failure")
	}
	getOK(t, s, "k", "seed")
	if rev := mustRevision(t, s, "k"); rev != rev0 || pinnedVersion(t, pool, "", "k") != seedPin {
		t.Fatalf("the failed save moved the row: revision %q (was %q)", rev, rev0)
	}
	if ids := enabledIDs(f, sn); len(ids) != 2 || ids[0] != seedPin {
		t.Fatalf("enabled versions %v; want the seed and the unconfirmed attempt, which no row names", ids)
	}
}

// A write whose reply is lost is retried; the version the lost attempt stored
// is found by its tag and disabled, so one version is enabled when Put returns:
// the pin.
func TestStoreMode_ALostReplyLeavesOneEnabledVersion(t *testing.T) {
	pool := throwawayDB(t)
	f := newFakeKV(t)
	ext := newFakeStore(t, f)
	ext.c.backoff = 10 * time.Millisecond
	s := storeMode(t, pool, ext, nil)
	putOK(t, s, "k", "seed")
	sn := secretOf(t, ext, pool, "", "k")
	f.mu.Lock()
	f.loseSetReplies = 1
	f.mu.Unlock()
	putOK(t, s, "k", "new")
	if enabled, total := f.liveVersions(sn); enabled != 1 || total != 3 {
		t.Fatalf("versions: %d enabled of %d; want 1 of 3 (the seed, the lost attempt, the retry)", enabled, total)
	}
	if ids, pin := enabledIDs(f, sn), pinnedVersion(t, pool, "", "k"); !slices.Equal(ids, []string{pin}) {
		t.Fatalf("enabled versions %v; want only the pin %q", ids, pin)
	}
	getOK(t, s, "k", "new")
}

// kek_id keeps the form every release parses: the object and its count, no
// pin. A reader of that form reads the newest version, which is the pinned one.
func TestStoreMode_KekIDKeepsTheFormOlderReleasesRead(t *testing.T) {
	pool := throwawayDB(t)
	f := newFakeKV(t)
	ext := newFakeStore(t, f)
	s := storeMode(t, pool, ext, nil)
	ctx := t.Context()
	for _, v := range []string{"one", "two", "three"} {
		if err := s.For("alice").Put(ctx, "pat", []byte(v)); err != nil {
			t.Fatal(err)
		}
	}
	id := kekID(t, pool, "alice", "pat")
	want := regexp.MustCompile(`^azurekv:` + regexp.QuoteMeta(ext.c.host) + `/ns1-people-[0-9a-f]{32}-g[0-9a-z]+#3$`)
	if !want.MatchString(id) || pinnedVersion(t, pool, "alice", "pat") == "" {
		t.Fatalf("kek_id %q, pin %q; want the object and count only, and the pin in its own column", id, pinnedVersion(t, pool, "alice", "pat"))
	}
	if v, err := ext.Get(ctx, "alice", "pat", kekObject(t, pool, "alice", "pat")); err != nil || string(v) != "three" {
		t.Fatalf("a read of the newest version through kek_id = (%q, %v); want the value Get returns", v, err)
	}
	if v, err := s.For("alice").Get(ctx, "pat"); err != nil || string(v) != "three" {
		t.Fatalf("Get = (%q, %v)", v, err)
	}
}

// An earlier release rewrites the row without a pin: the trigger clears it
// (a moved count and a same-text write alike), and the row is read from the
// newest version. The next save under this release moves it to a new
// generation and soft-deletes the old one.
func TestStoreMode_AnOlderWritersRowIsReadFromTheNewest(t *testing.T) {
	pool := throwawayDB(t)
	f := newFakeKV(t)
	ext := newFakeStore(t, f)
	s := storeMode(t, pool, ext, nil)
	ctx := t.Context()

	putOK(t, s, "same", "v1")
	if pinnedVersion(t, pool, "", "same") == "" {
		t.Fatal("the save did not pin")
	}
	olderWriterUpsert(t, pool, "", "same", kekObject(t, pool, "", "same"))
	if pin := pinnedVersion(t, pool, "", "same"); pin != "" {
		t.Fatalf("pin %q after a same-text write by an older release; want it cleared", pin)
	}
	getOK(t, s, "same", "v1")

	putOK(t, s, "next", "v1")
	first := kekObject(t, pool, "", "next") + "@" + pinnedVersion(t, pool, "", "next")
	sn := secretOf(t, ext, pool, "", "next")
	w, err := ext.PutVersion(ctx, "", "next", first, []byte("v2"), false) // the older release's write, then its disable
	if err != nil {
		t.Fatal(err)
	}
	if err := ext.Disable(ctx, "", "next", w.Ref, w.Superseded); err != nil {
		t.Fatal(err)
	}
	object, _ := secretstore.SplitVersion(w.Ref)
	olderWriterUpsert(t, pool, "", "next", object)
	if pin := pinnedVersion(t, pool, "", "next"); pin != "" || !strings.HasSuffix(kekID(t, pool, "", "next"), "#2") {
		t.Fatalf("pin %q, kek_id %q after an older release's save; want no pin and count 2", pin, kekID(t, pool, "", "next"))
	}
	getOK(t, s, "next", "v2")

	putOK(t, s, "next", "v3")
	secretstorepg.WaitForCleanUps(ctx)
	newSN, newPin := secretOf(t, ext, pool, "", "next"), pinnedVersion(t, pool, "", "next")
	f.mu.Lock()
	_, live := f.secrets[sn]
	_, soft := f.deleted[sn]
	f.mu.Unlock()
	if newSN == sn || newPin == "" || live || !soft {
		t.Fatalf("after the save: name %q (was %q), pin %q, old name live %v, soft-deleted %v; want a new generation, pinned, the old name soft-deleted", newSN, sn, newPin, live, soft)
	}
	getOK(t, s, "next", "v3")
}

// An earlier release's failed save disables the version the row pins and leaves
// the row: reads are refused until the next save under this release.
func TestStoreMode_AnOlderWritersFailedSaveIsRefusedUntilTheNextSave(t *testing.T) {
	pool := throwawayDB(t)
	f := newFakeKV(t)
	ext := newFakeStore(t, f)
	s := storeMode(t, pool, ext, nil)
	ctx := t.Context()
	putOK(t, s, "k", "v1")
	putOK(t, s, "k", "v2")
	if err := ext.Disable(ctx, "", "k", kekObject(t, pool, "", "k"), []string{pinnedVersion(t, pool, "", "k")}); err != nil {
		t.Fatal(err)
	}
	if v, err := s.Get(ctx, "k"); !errors.Is(err, secretstore.ErrVersionGone) || errors.Is(err, secretstore.ErrNotFound) {
		t.Fatalf("Get of a row whose pinned version was disabled = (%q, %v); want a refusal that is ErrVersionGone", v, err)
	}
	putOK(t, s, "k", "v3")
	getOK(t, s, "k", "v3")
	sn := secretOf(t, ext, pool, "", "k")
	if ids, pin := enabledIDs(f, sn), pinnedVersion(t, pool, "", "k"); !slices.Equal(ids, []string{pin}) {
		t.Fatalf("enabled versions %v; want only the pin %q", ids, pin)
	}
}

// A credential saved before pins (or last written by an earlier release) has no
// pin. Its first save under this release writes a new generation; the old name
// is soft-deleted after the commit and never purged, even with the purge on, so
// a restored dump can still reach it. A reader that loaded the old pointer
// keeps reading the old name until it is removed, then follows the row.
func TestStoreMode_APre012RowsFirstReplaceIsANewGeneration(t *testing.T) {
	pool := throwawayDB(t)
	f := newFakeKV(t)
	ext := newFakeStore(t, f) // PurgeAuto
	fixClock(ext, time.Now().Truncate(time.Millisecond), 0x5a5a5)
	s := storeMode(t, pool, ext, nil)
	ctx := t.Context()
	putOK(t, s, "k", "old")
	oldSN, oldKek := secretOf(t, ext, pool, "", "k"), kekID(t, pool, "", "k")
	if _, err := pool.Exec(ctx, `UPDATE secrets SET pinned_version=NULL WHERE name='k'`); err != nil { // as an earlier release left it
		t.Fatal(err)
	}
	_, oldGen, _, _, err := ext.parsePinned("", "k", kekObject(t, pool, "", "k"))
	if err != nil {
		t.Fatal(err)
	}
	newSN := ext.secretName("", "k", oldGen+1) // the clock is not ahead of the row, so the next generation is old+1

	// A reader holds its read of the old name across a save whose row write is
	// refused: the old name still serves the old value, and the refused save
	// leaves its new name disabled.
	read := func() chan error {
		done := make(chan error, 1)
		go func() {
			v, err := s.Get(ctx, "k")
			if err == nil && string(v) != "old" && string(v) != "newer" {
				err = fmt.Errorf("read %q", v)
			}
			done <- err
		}()
		return done
	}
	h := holdCalls(t, f, 1, getLatest(oldSN))
	reader := read()
	h.wait(t)
	refuseRows(t, pool, "k")
	if err := s.Put(ctx, "k", []byte("new")); !errors.Is(err, secretstore.ErrRowNotWritten) || !strings.Contains(err.Error(), "not promoted") {
		t.Fatalf("Put with the row refused = %v; want ErrRowNotWritten saying the version was not promoted", err)
	}
	dropRefusal(t, pool)
	h.release()
	if err := <-reader; err != nil {
		t.Fatalf("the held reader = %v; want the old value, which the refused save left in place", err)
	}
	if enabled, total := f.liveVersions(newSN); enabled != 0 || total != 1 {
		t.Fatalf("the refused save's name has %d enabled of %d versions; want it disabled", enabled, total)
	}

	// The save lands; a reader held across it and across the old name's removal
	// follows the row.
	h2 := holdCalls(t, f, 1, getLatest(oldSN))
	reader = read()
	h2.wait(t)
	putOK(t, s, "k", "newer")
	secretstorepg.WaitForCleanUps(ctx)
	f.mu.Lock()
	_, live := f.secrets[oldSN]
	_, soft := f.deleted[oldSN]
	f.mu.Unlock()
	if live || !soft || len(calledWith(f, "DELETE /deletedsecrets/")) != 0 {
		t.Fatalf("old name live %v, soft-deleted %v, purges %v; want it soft-deleted and never purged", live, soft, calledWith(f, "DELETE /deletedsecrets/"))
	}
	if got := secretOf(t, ext, pool, "", "k"); got != newSN || pinnedVersion(t, pool, "", "k") == "" {
		t.Fatalf("row names %q, pin %q; want %q, pinned", got, pinnedVersion(t, pool, "", "k"), newSN)
	}
	h2.release()
	if err := <-reader; err != nil {
		t.Fatalf("the reader held across the removal = %v; want it to follow the row", err)
	}

	// Restoring a dump from before the save: the old name is recovered and the
	// row points at it again, without a pin.
	f.mu.Lock()
	f.secrets[oldSN] = f.deleted[oldSN]
	delete(f.deleted, oldSN)
	f.mu.Unlock()
	if _, err := pool.Exec(ctx, `UPDATE secrets SET kek_id=$1, pinned_version=NULL WHERE name='k'`, oldKek); err != nil {
		t.Fatal(err)
	}
	getOK(t, s, "k", "old")
	rep, err := s.Reconcile(ctx)
	if err != nil || len(rep.Dangling) != 0 || len(rep.Orphans) != 1 || rep.Orphans[0].Ref != ext.vault+"/"+newSN {
		t.Fatalf("Reconcile = (%+v, %v); want the new name listed as an orphan", rep, err)
	}
}

// A reader that loaded the row just before a save changed it, and finds its
// version gone, reads the row once more and follows it. With a rollover (the
// save moves to a new name and removes the old one) the reader's version is
// gone with its name.
func TestStoreMode_AReadRacingASaveFollowsTheRowOnce(t *testing.T) {
	for _, rollover := range []bool{false, true} {
		name := "same generation"
		if rollover {
			name = "rollover"
		}
		t.Run(name, func(t *testing.T) {
			pool := throwawayDB(t)
			f := newFakeKV(t)
			ext := newFakeStore(t, f, func(c *Config) {
				if rollover {
					c.MaxVersions = 1
				}
			})
			s := storeMode(t, pool, ext, nil)
			ctx := t.Context()
			putOK(t, s, "k", "a")
			sn, pin := secretOf(t, ext, pool, "", "k"), pinnedVersion(t, pool, "", "k")
			h := holdCalls(t, f, 1, getVersion(sn, pin))
			type result struct {
				v   []byte
				err error
			}
			read := make(chan result, 1)
			go func() {
				v, err := s.Get(ctx, "k")
				read <- result{v, err}
			}()
			h.wait(t)
			putOK(t, s, "k", "b")
			if rollover {
				secretstorepg.WaitForCleanUps(ctx) // the old name is removed before the reader's call is answered
				if got := secretOf(t, ext, pool, "", "k"); got == sn {
					t.Fatalf("the save stayed in %q; want a new generation", sn)
				}
				f.mu.Lock()
				_, live := f.secrets[sn]
				f.mu.Unlock()
				if live {
					t.Fatal("the old generation is still live")
				}
			}
			h.release()
			if r := <-read; r.err != nil || string(r.v) != "b" {
				t.Fatalf("the held read = (%q, %v); want the row's value, b", r.v, r.err)
			}
			getOK(t, s, "k", "b")
		})
	}
}

// A clean-up runs on the set of versions its own save replaced: held while a
// later save commits, it never disables that save's version.
func TestStoreMode_ACleanUpNeverDisablesALaterSavesVersion(t *testing.T) {
	pool := throwawayDB(t)
	f := newFakeKV(t)
	ext := newFakeStore(t, f)
	s := storeMode(t, pool, ext, nil)
	ctx := t.Context()
	putOK(t, s, "k", "seed")
	sn := secretOf(t, ext, pool, "", "k")
	h := holdCalls(t, f, 1, func(r *http.Request) bool { return r.Method == http.MethodPatch }) // A's disable
	aDone := make(chan error, 1)
	go func() { aDone <- s.Put(ctx, "k", []byte("a")) }()
	h.wait(t) // A's row is committed; its clean-up waits at the vault
	putOK(t, s, "k", "b")
	pinB := pinnedVersion(t, pool, "", "k")
	h.release()
	if err := <-aDone; err != nil {
		t.Fatalf("Put A: %v", err)
	}
	if ids := enabledIDs(f, sn); !slices.Equal(ids, []string{pinB}) {
		t.Fatalf("enabled versions %v; want only B's pin %q", ids, pinB)
	}
	getOK(t, s, "k", "b")
}

// A commit whose outcome is unknown touches nothing: no disable and no delete,
// whether the commit lands or not, and a read gets whatever the row names.
func TestStoreMode_AnUnknownCommitTouchesNothing(t *testing.T) {
	setup := func(t *testing.T) (*pgxpool.Pool, *fakeKV, *Store, *secretstorepg.Store) {
		pool := throwawayDB(t)
		f := newFakeKV(t)
		ext := newFakeStore(t, f, func(c *Config) { c.MaxVersions = 1 }) // a known commit would remove the old generation
		st, err := secretstore.New(Name, secretstore.Deps{Pool: pool, External: ext, ExternalTimeout: 500 * time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		return pool, f, ext, st.(*secretstorepg.Store)
	}
	untouched := func(t *testing.T, f *fakeKV, patches int) {
		t.Helper()
		if p, d := f.count("PATCH"), f.count("DELETE"); p != patches || d != 0 {
			t.Fatalf("%d PATCH calls (was %d) and %d DELETE calls; want none added", p, patches, d)
		}
	}
	t.Run("the commit does not land", func(t *testing.T) {
		pool, f, _, s := setup(t)
		putOK(t, s, "held", "old")
		patches := f.count("PATCH")
		if _, err := pool.Exec(t.Context(), `
			CREATE FUNCTION fail_at_commit() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'commit refused'; END $$;
			CREATE CONSTRAINT TRIGGER fail_at_commit AFTER INSERT OR UPDATE ON secrets DEFERRABLE INITIALLY DEFERRED
				FOR EACH ROW WHEN (NEW.name = 'held') EXECUTE FUNCTION fail_at_commit();`); err != nil {
			t.Fatal(err)
		}
		err := s.Put(t.Context(), "held", []byte("new"))
		if !errors.Is(err, secretstore.ErrRowNotWritten) || !strings.Contains(err.Error(), "unknown") {
			t.Fatalf("Put = %v; want ErrRowNotWritten saying whether the row was written is unknown", err)
		}
		secretstorepg.WaitForCleanUps(t.Context())
		untouched(t, f, patches)
		getOK(t, s, "held", "old")
	})
	t.Run("the commit lands after the Put gave up", func(t *testing.T) {
		pool, f, _, s := setup(t)
		putOK(t, s, "held", "old")
		patches, oldPin := f.count("PATCH"), pinnedVersion(t, pool, "", "held")
		// A deferred trigger holds the COMMIT on the test's lock past the store's
		// bound; it lands once the test lets it, and its reply never arrives. It
		// takes a marker lock once the store's cancel request has reached it, so
		// the test does not release before that request.
		release := holdAdvisory(t, pool, 7357, 1)
		if _, err := pool.Exec(t.Context(), `
			CREATE FUNCTION held_commit() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN
				BEGIN PERFORM pg_advisory_xact_lock(7357, 1); EXCEPTION WHEN query_canceled THEN PERFORM pg_advisory_xact_lock(7357, 2); PERFORM pg_advisory_xact_lock(7357, 1); END;
				RETURN NULL; END $$;
			CREATE CONSTRAINT TRIGGER held_commit AFTER INSERT OR UPDATE ON secrets DEFERRABLE INITIALLY DEFERRED
				FOR EACH ROW WHEN (NEW.name = 'held') EXECUTE FUNCTION held_commit();`); err != nil {
			t.Fatal(err)
		}
		err := s.Put(t.Context(), "held", []byte("new"))
		if !errors.Is(err, secretstore.ErrRowNotWritten) || !strings.Contains(err.Error(), "unknown") {
			t.Fatalf("Put = %v; want ErrRowNotWritten saying whether the row was written is unknown", err)
		}
		waitAdvisoryHeld(t, pool, 7357, 2, 5*time.Second)
		release()
		for deadline := time.Now().Add(10 * time.Second); pinnedVersion(t, pool, "", "held") == oldPin; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(deadline) {
				t.Fatal("the held commit never landed")
			}
		}
		secretstorepg.WaitForCleanUps(t.Context())
		untouched(t, f, patches)
		getOK(t, s, "held", "new")
	})
}

// A rollover whose row write fails leaves the new generation disabled, never
// deleted, and the generation the row names intact. The next save takes the
// same generation again (the clock and the random bits are fixed) and its only
// delete is of the generation it replaced.
func TestStoreMode_AFailedNewGenerationIsDisabledNotDeleted(t *testing.T) {
	pool := throwawayDB(t)
	f := newFakeKV(t)
	ext := newFakeStore(t, f, func(c *Config) { c.MaxVersions = 1 })
	fixClock(ext, time.Now().Truncate(time.Millisecond), 0x12345)
	s := storeMode(t, pool, ext, nil)
	ctx := t.Context()
	putOK(t, s, "k", "a")
	oldSN := secretOf(t, ext, pool, "", "k")
	_, oldGen, _, _, err := ext.parsePinned("", "k", kekObject(t, pool, "", "k"))
	if err != nil {
		t.Fatal(err)
	}
	nextSN := ext.secretName("", "k", oldGen+1) // the clock is not ahead of the row: old+1

	refuseRows(t, pool, "k")
	if err := s.Put(ctx, "k", []byte("b")); !errors.Is(err, secretstore.ErrRowNotWritten) || !strings.Contains(err.Error(), "not promoted") {
		t.Fatalf("Put with the row refused = %v; want ErrRowNotWritten saying the version was not promoted", err)
	}
	dropRefusal(t, pool)
	secretstorepg.WaitForCleanUps(ctx)
	if enabled, total := f.liveVersions(nextSN); enabled != 0 || total != 1 {
		t.Fatalf("the new generation has %d enabled of %d versions; want it written and disabled", enabled, total)
	}
	if n := len(calledWith(f, "DELETE")); n != 0 || secretOf(t, ext, pool, "", "k") != oldSN {
		t.Fatalf("%d DELETE calls, row names %q; want none, and the row still at %q", n, secretOf(t, ext, pool, "", "k"), oldSN)
	}
	getOK(t, s, "k", "a")

	putOK(t, s, "k", "c")
	secretstorepg.WaitForCleanUps(ctx)
	if got, pin := secretOf(t, ext, pool, "", "k"), pinnedVersion(t, pool, "", "k"); got != nextSN || !slices.Equal(enabledIDs(f, nextSN), []string{pin}) {
		t.Fatalf("row names %q (want %q), enabled versions %v, pin %q; want the same generation, one enabled version: the pin", got, nextSN, enabledIDs(f, nextSN), pin)
	}
	deletes := calledWith(f, "DELETE")
	if len(deletes) == 0 {
		t.Fatal("no DELETE: the generation the save replaced was not removed")
	}
	for _, d := range deletes {
		if !strings.HasSuffix(d, "/"+oldSN) {
			t.Fatalf("DELETE call %q; want only the superseded generation %q", d, oldSN)
		}
	}
	getOK(t, s, "k", "c")
}

// Every reply to the first save is lost and the listing that would find its
// write fails: the save fails with no row, and the version it stored is a name
// no row points to. A later save lands under another name; Reconcile lists the
// first.
func TestStoreMode_AnUnresolvedFirstWriteIsAnOrphanReconcileLists(t *testing.T) {
	pool := throwawayDB(t)
	f := newFakeKV(t)
	ext := newFakeStore(t, f)
	ext.c.backoff = 10 * time.Millisecond
	at := time.Now().Truncate(time.Millisecond)
	fixClock(ext, at, 0x77777)
	s := storeMode(t, pool, ext, nil)
	ctx := t.Context()
	first := ext.secretName("", "k", ext.newGen(0))
	f.mu.Lock()
	f.loseSetReplies = 4             // the write and its three retries
	f.denyPath = first + "/versions" // the listing that would find them is refused
	f.mu.Unlock()
	err := s.Put(ctx, "k", []byte("first"))
	f.mu.Lock()
	f.denyPath = ""
	f.mu.Unlock()
	if err == nil {
		t.Fatal("Put with every reply lost and the listing failing = nil; want a failure")
	}
	var rows int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM secrets WHERE name='k'`).Scan(&rows); err != nil || rows != 0 {
		t.Fatalf("rows after the failed first save = (%d, %v); want none", rows, err)
	}
	fixClock(ext, at.Add(time.Millisecond), 0x77777)
	putOK(t, s, "k", "later")
	rep, err := s.Reconcile(ctx)
	if err != nil || len(rep.Dangling) != 0 || len(rep.Orphans) != 1 || rep.Orphans[0].Ref != ext.vault+"/"+first {
		t.Fatalf("Reconcile = (%+v, %v); want the first save's name listed as an orphan", rep, err)
	}
	if got := secretOf(t, ext, pool, "", "k"); got == first {
		t.Fatalf("the later save landed in the orphan %q", first)
	}
	getOK(t, s, "k", "later")
}

// A local overwrite of a pointer row queues the removal of the object the row
// named. A save to Key Vault that takes the same name (the clock and the random
// bits are fixed, and a row that was local has no prior generation) commits
// before the removal runs; the removal's recheck sees the row name that object,
// in either spelling of the vault's host, and leaves it.
func TestStoreMode_ALocalOverwriteThenASaveNeverDeletesTheNewName(t *testing.T) {
	for _, spelled := range []bool{false, true} {
		name := "the same spelling"
		if spelled {
			name = "the default port spelled out"
		}
		t.Run(name, func(t *testing.T) {
			pool := throwawayDB(t)
			f := newFakeKV(t)
			ext := virtualStore(t, f)
			fixClock(ext, time.Now().Truncate(time.Millisecond), 0xabcde)
			id, _ := age.GenerateHybridIdentity()
			st := storeMode(t, pool, ext, id)
			local, err := secretstore.New("pg", secretstore.Deps{Pool: pool, AgeIdentity: id, External: ext})
			if err != nil {
				t.Fatal(err)
			}
			ctx := t.Context()
			putOK(t, st, "k", "one")
			sn := secretOf(t, ext, pool, "", "k")
			if spelled { // as v0.11.3 records a vault whose port was written out
				if _, err := pool.Exec(ctx, `UPDATE secrets SET kek_id=replace(kek_id, $1, $2) WHERE name='k'`, virtualVault+"/", virtualVault+":443/"); err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(kekID(t, pool, "", "k"), ":443/") {
					t.Fatal("the row is not spelled with the port")
				}
			}
			// The local overwrite and the save both wait on the row's lock, in
			// that order; the overwrite's removal queues behind the save.
			release := holdRowLock(t, pool, "", "k")
			errs := make(chan error, 2)
			go func() { errs <- local.Put(ctx, "k", []byte("two")) }()
			waitRowLockWaiters(t, pool, 1)
			go func() { errs <- st.Put(ctx, "k", []byte("three")) }()
			waitRowLockWaiters(t, pool, 2)
			release()
			for range 2 {
				if err := <-errs; err != nil {
					t.Fatal(err)
				}
			}
			secretstorepg.WaitForCleanUps(ctx)
			if got := secretOf(t, ext, pool, "", "k"); got != sn {
				t.Fatalf("the save took %q; want the name the overwrite replaced, %q", got, sn)
			}
			f.mu.Lock()
			_, live := f.secrets[sn]
			_, soft := f.deleted[sn]
			f.mu.Unlock()
			if !live || soft || len(calledWith(f, "DELETE")) != 0 {
				t.Fatalf("the name is live %v, soft-deleted %v, DELETE calls %v; want it live and never removed", live, soft, calledWith(f, "DELETE"))
			}
			getOK(t, st, "k", "three")
		})
	}
}

// Under the purge-on setting a pinned row's rollover removes the old
// generation for good: soft delete, then purge. Only a row without a pin keeps
// its old name recoverable.
func TestStoreMode_APinnedRolloverStillPurgesUnderAuto(t *testing.T) {
	pool := throwawayDB(t)
	f := newFakeKV(t)
	ext := newFakeStore(t, f, func(c *Config) { c.MaxVersions = 1 }) // PurgeAuto
	s := storeMode(t, pool, ext, nil)
	ctx := t.Context()
	putOK(t, s, "k", "a")
	oldSN := secretOf(t, ext, pool, "", "k")
	putOK(t, s, "k", "b")
	secretstorepg.WaitForCleanUps(ctx)
	if got := secretOf(t, ext, pool, "", "k"); got == oldSN {
		t.Fatalf("the save stayed in %q; want a rollover", oldSN)
	}
	f.mu.Lock()
	_, live := f.secrets[oldSN]
	_, soft := f.deleted[oldSN]
	f.mu.Unlock()
	if live || soft || len(calledWith(f, "DELETE /deletedsecrets/"+oldSN)) != 1 {
		t.Fatalf("old generation live %v, soft-deleted %v, purges %v; want it purged", live, soft, calledWith(f, "DELETE /deletedsecrets/"))
	}
	getOK(t, s, "k", "b")
}

// A caller that gives up before the vault answers a write gets a failure and an
// unchanged row. The write may still land afterwards; it is never served,
// before or after.
func TestStoreMode_ACancelBeforeTheReplyIsNotServed(t *testing.T) {
	pool := throwawayDB(t)
	f := newFakeKV(t)
	ext := newFakeStore(t, f)
	s := storeMode(t, pool, ext, nil)
	ctx := t.Context()
	putOK(t, s, "k", "old")
	sn, pin := secretOf(t, ext, pool, "", "k"), pinnedVersion(t, pool, "", "k")
	rev0 := mustRevision(t, s, "k")
	h := holdCalls(t, f, 1, writeOf("new"))
	cctx, cancel := context.WithCancel(ctx)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- s.Put(cctx, "k", []byte("new")) }()
	h.wait(t)
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Put cancelled before the reply = nil; want a failure")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Put did not return once its caller gave up")
	}
	unchanged := func(when string) {
		t.Helper()
		if rev := mustRevision(t, s, "k"); rev != rev0 || pinnedVersion(t, pool, "", "k") != pin {
			t.Fatalf("%s: revision %q (was %q), pin %q (was %q); want the row unchanged", when, rev, rev0, pinnedVersion(t, pool, "", "k"), pin)
		}
		getOK(t, s, "k", "old")
	}
	unchanged("before the attempt lands")
	h.release()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if _, total := f.liveVersions(sn); total == 2 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the held write never landed")
		}
	}
	unchanged("after the attempt is listed")
}
