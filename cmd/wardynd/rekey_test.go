// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

// Unit coverage for the -rotate-age-key maintenance mode's NON-database half:
// the key-file reader/writer and every refusal that fires before a connection is
// ever attempted. Each one is a fail-closed branch guarding the only copy of the
// secret store's master key, so each gets a case here. The transactional rekey
// itself is covered against a real Postgres in
// internal/secretstore/pg/rekey_pg_test.go.

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filippo.io/age"
)

// rekeyFlags builds the minimal bootFlags rotateAgeKeyMode reads, with a valid
// posture by default so each test perturbs exactly one field.
func rekeyFlags(dsn, storeSel, ageKey string) *bootFlags {
	return &bootFlags{
		dsn:                     &dsn,
		secretStoreSel:          &storeSel,
		ageKey:                  &ageKey,
		platformKeyFile:         new(string),
		auditSinks:              new(string),
		approvalNotify:          new(string),
		auditSpool:              new(string),
		auditSource:             new(string),
		trustedCAFile:           new(string),
		recoveryInventory:       new(bool),
		recoveryManifest:        new(bool),
		recoveryVerify:          new(bool),
		recoveryRehearse:        new(bool),
		recoverySet:             new(string),
		vault:                   vaultFlags{awsKMSKey: new(string), kek: new(string), transitKey: new(string), transitKeyPlatform: new(string), keyDomainsFile: new(string)},
		azure:                   azureFlags{kekKey: new(string), kekSigningKey: new(string), kekKeyPlatform: new(string), kekSigningKeyPlatform: new(string), clientIDPlatform: new(string)},
		rewrapRetirePlatformKey: new(bool),
		rewrapAdoptBootKeys:     new(bool),
		migrateTo:               new(string),
	}
}

func newIdentity(t *testing.T) *age.HybridIdentity {
	t.Helper()
	id, err := age.GenerateHybridIdentity()
	if err != nil {
		t.Fatalf("generate age identity: %v", err)
	}
	return id
}

// genX25519 mints an X25519 age key: the only kind releases before hybrid keys
// minted, and the kind every pre-envelope (v0) row was sealed to. Tests of that
// read path, and of an older wardynd reading a key, still need one.
func genX25519() (*age.X25519Identity, error) {
	//lint:ignore SA1019 v0 rows and keys from earlier releases are X25519; their read path is under test
	return age.GenerateX25519Identity()
}

// newX25519Identity is newIdentity for an X25519 key (genX25519).
func newX25519Identity(t *testing.T) *age.X25519Identity {
	t.Helper()
	id, err := genX25519()
	if err != nil {
		t.Fatalf("generate X25519 identity: %v", err)
	}
	return id
}

// TestRotateAgeKeyMode_RefusesBeforeTouchingTheDatabase: every precondition is
// checked before db.Connect, so a misconfigured rotation cannot get as far as
// holding a lock or opening a transaction. Each case uses an unreachable DSN —
// if a refusal ever stopped firing, the test would fail on a connect error
// rather than pass silently.
func TestRotateAgeKeyMode_RefusesBeforeTouchingTheDatabase(t *testing.T) {
	const unreachableDSN = "postgres://nobody@127.0.0.1:1/nope?connect_timeout=1"
	good := newIdentity(t).String()
	other := newIdentity(t).String()

	dir := t.TempDir()
	envFile := filepath.Join(dir, "dotenv")
	if err := os.WriteFile(envFile, []byte("WARDYN_AGE_KEY="+good+"\n"), 0o600); err != nil {
		t.Fatalf("write env fixture: %v", err)
	}
	otherKeyFile := filepath.Join(dir, "other.key")
	if err := os.WriteFile(otherKeyFile, []byte(other+"\n"), 0o600); err != nil {
		t.Fatalf("write other-key fixture: %v", err)
	}

	tests := []struct {
		name    string
		f       *bootFlags
		path    string
		wantSub string
	}{
		{
			name:    "no dsn",
			f:       rekeyFlags("", "pg", good),
			path:    filepath.Join(dir, "unused.key"),
			wantSub: "WARDYN_PG_DSN",
		},
		{
			name:    "non-pg secret store",
			f:       rekeyFlags(unreachableDSN, "openbao", good),
			path:    filepath.Join(dir, "unused.key"),
			wantSub: "-secret-store",
		},
		{
			// The ephemeral-key deployment: nothing durable to rotate FROM.
			name:    "no current key",
			f:       rekeyFlags(unreachableDSN, "pg", ""),
			path:    filepath.Join(dir, "unused.key"),
			wantSub: "no durable key to rotate FROM",
		},
		{
			name:    "unparseable current key",
			f:       rekeyFlags(unreachableDSN, "pg", "not-an-age-key"),
			path:    filepath.Join(dir, "unused.key"),
			wantSub: "parse the current age identity",
		},
		{
			// The footgun this guard exists for: pointing -rotate-age-key at
			// deploy/compose/.env would otherwise REPLACE the whole env file
			// with a bare key line.
			name:    "path is an env file, not a key file",
			f:       rekeyFlags(unreachableDSN, "pg", good),
			path:    envFile,
			wantSub: "is not an age key file",
		},
		{
			// A real key file, but a DIFFERENT deployment's key: replacing it
			// would destroy the only copy of a key still in use elsewhere.
			name:    "key file holds a different identity",
			f:       rekeyFlags(unreachableDSN, "pg", good),
			path:    otherKeyFile,
			wantSub: "does not hold the identity WARDYN_AGE_KEY names",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := rotateAgeKeyMode(tt.f, tt.path)
			if err == nil {
				t.Fatal("rotateAgeKeyMode succeeded; the refusal did not fire")
			}
			if !strings.Contains(err.Error(), tt.wantSub) {
				t.Errorf("error %q does not mention %q", err, tt.wantSub)
			}
		})
	}

	// The env fixture must survive the refusal that protects it — the whole
	// point is that the file is not touched.
	b, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatalf("re-read env fixture: %v", err)
	}
	if !strings.HasPrefix(string(b), "WARDYN_AGE_KEY=") {
		t.Errorf("the refused env file was modified: %q", b)
	}
}

// A re-run after a rotation that committed and died before its rename finds
// <key>.new, which may be the only key that reads the store: it refuses before
// touching the database and leaves that file (or its temp file) as it was.
func TestRotateAgeKeyMode_RefusesWhileAStagedKeyIsOnDisk(t *testing.T) {
	const unreachableDSN = "postgres://nobody@127.0.0.1:1/nope?connect_timeout=1"
	good := newIdentity(t).String()
	for _, suffix := range []string{".new", ".new.tmp"} {
		t.Run(suffix, func(t *testing.T) {
			keyPath := filepath.Join(t.TempDir(), "age.key")
			if err := os.WriteFile(keyPath, []byte(good+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			stagedKey := newIdentity(t).String() + "\n"
			if err := os.WriteFile(keyPath+suffix, []byte(stagedKey), 0o600); err != nil {
				t.Fatal(err)
			}
			err := rotateAgeKeyMode(rekeyFlags(unreachableDSN, "pg", good), keyPath)
			if err == nil || !strings.Contains(err.Error(), "ONLY key") || !strings.Contains(err.Error(), keyPath+suffix) {
				t.Fatalf("err = %v, want the staged-key refusal naming %s", err, keyPath+suffix)
			}
			if b, rerr := os.ReadFile(keyPath + suffix); rerr != nil || string(b) != stagedKey {
				t.Errorf("the staged key was changed or removed: %q, %v", b, rerr)
			}
		})
	}
}

// TestReadAgeKeyFile covers the three shapes the key file can take: absent (a
// first rotation creates it), age-keygen output with leading comments, and a
// bare identity line.
func TestReadAgeKeyFile(t *testing.T) {
	dir := t.TempDir()
	id := newIdentity(t)

	got, err := readAgeKeyFile(filepath.Join(dir, "missing.key"))
	if err != nil || got != "" {
		t.Errorf("readAgeKeyFile(missing) = %q, %v; want \"\", nil", got, err)
	}

	commented := filepath.Join(dir, "keygen.key")
	body := "# created: 2026-08-23T00:00:00Z\n# public key: " + id.Recipient().String() + "\n" + id.String() + "\n"
	if err := os.WriteFile(commented, []byte(body), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	got, err = readAgeKeyFile(commented)
	if err != nil {
		t.Fatalf("readAgeKeyFile(age-keygen output): %v", err)
	}
	if got != id.String() {
		t.Errorf("readAgeKeyFile skipped the wrong line: got %q", got)
	}

	empty := filepath.Join(dir, "empty.key")
	if err := os.WriteFile(empty, []byte("\n\n"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if got, err = readAgeKeyFile(empty); err != nil || got != "" {
		t.Errorf("readAgeKeyFile(blank) = %q, %v; want \"\", nil", got, err)
	}

	// A content line after the identity would be lost when the rotation replaces the file: refused.
	extra := filepath.Join(dir, "two.key")
	if err := os.WriteFile(extra, []byte(body+newIdentity(t).String()+"\n"), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if got, err = readAgeKeyFile(extra); err == nil || got != "" || !strings.Contains(err.Error(), "more than one content line") {
		t.Errorf("readAgeKeyFile(two identities) = %q, %v; want the refusal", got, err)
	}
}

// TestWriteKeyFileIsOwnerOnly pins the mode: this file IS the secret store's
// master key, so a group- or world-readable one hands over every stored secret.
// It must also be 0600 when it REPLACES an existing looser file, which is the
// case a plain os.WriteFile would get wrong (it keeps the existing mode).
func TestWriteKeyFileIsOwnerOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "age.key")
	if err := os.WriteFile(path, []byte("stale\n"), 0o644); err != nil {
		t.Fatalf("seed a world-readable file: %v", err)
	}
	id := newIdentity(t)
	if err := writeKeyFile(path, id.String()); err != nil {
		t.Fatalf("writeKeyFile: %v", err)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := st.Mode().Perm(); perm != 0o600 {
		t.Errorf("key file mode = %o, want 600 — the secret store's master key is readable by others", perm)
	}
	got, err := readAgeKeyFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if got != id.String() {
		t.Errorf("read back %q, want the written identity", got)
	}
	// No temp file left behind holding a copy of the key.
	if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
		t.Errorf("%s.tmp survived the write (stat err = %v)", path, err)
	}
}

// TestWriteKeyFileRefusesAnOccupiedTempName: the temp name is created
// exclusively, so a file or a symlink already there is refused and left with its
// contents, mode and link target as they were, and the key is not published.
func TestWriteKeyFileRefusesAnOccupiedTempName(t *testing.T) {
	t.Run("file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "age.key")
		if err := os.WriteFile(path+".tmp", []byte("occupant\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := writeKeyFile(path, newIdentity(t).String()); err == nil {
			t.Fatal("writeKeyFile wrote over an occupied temp name")
		}
		st, err := os.Stat(path + ".tmp")
		if err != nil || st.Mode().Perm() != 0o644 {
			t.Errorf("the occupant's mode changed or it was removed: %v, %v", st, err)
		}
		if b, _ := os.ReadFile(path + ".tmp"); string(b) != "occupant\n" {
			t.Errorf("the occupant's contents changed: %q", b)
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("the key was published despite the refusal (stat err = %v)", err)
		}
	})
	t.Run("symlink", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "age.key")
		target := filepath.Join(dir, "target")
		if err := os.WriteFile(target, []byte("target\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, path+".tmp"); err != nil {
			t.Fatal(err)
		}
		if err := writeKeyFile(path, newIdentity(t).String()); err == nil {
			t.Fatal("writeKeyFile followed a symlink at the temp name")
		}
		if b, _ := os.ReadFile(target); string(b) != "target\n" {
			t.Errorf("the link target's contents changed: %q", b)
		}
		if st, err := os.Stat(target); err != nil || st.Mode().Perm() != 0o644 {
			t.Errorf("the link target's mode changed: %v, %v", st, err)
		}
		if l, err := os.Readlink(path + ".tmp"); err != nil || l != target {
			t.Errorf("the link was replaced or removed: %q, %v", l, err)
		}
	})
}
