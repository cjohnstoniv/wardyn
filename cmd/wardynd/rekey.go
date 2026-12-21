// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"filippo.io/age"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/secretmask"
	"github.com/cjohnstoniv/wardyn/internal/secretstore/kek"
	secretstorepg "github.com/cjohnstoniv/wardyn/internal/secretstore/pg"
	"github.com/cjohnstoniv/wardyn/internal/secretstore/subjectkey"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// rekeyActor is the audit `actor` for the maintenance-mode rotation: a
// one-shot process, not the serving daemon, and no human principal is
// authenticated (the operator's proof is shell access to the key file).
const rekeyActor = "wardyn/rotate-age-key"

// rekeyConnectTimeout bounds the Postgres connect. The rekey transaction itself
// runs under the caller's context with no deadline: the whole point is that it
// either finishes or commits nothing, and a store large enough to outrun a
// timeout would then be un-rotatable.
const rekeyConnectTimeout = 30 * time.Second

// beforeLockedStagedKeyCheck runs just before the staged-key check under the
// rekey lock; a test plants there the file a racing run would have left.
var beforeLockedStagedKeyCheck = func() {}

// rekeyStore is the transactional rewrap; a test wraps it to fail after a real
// commit, which is what a COMMIT whose reply was lost looks like here.
var rekeyStore = secretstorepg.Rekey

// rotateAgeKeyMode is wardynd's `-rotate-age-key <path>` MAINTENANCE MODE: mint
// a new age identity, rewrap every stored secret's data key from the old
// identity's local KEK to the new one's in one transaction, replace the key
// file at path, and exit. It never starts a server, never opens a listener and
// never touches the runner — so it also runs
// BEFORE validateConfig, whose TLS/bind posture rules are about serving and
// would otherwise refuse a perfectly good rotation on a compose environment.
//
// The daemon must be OFFLINE. A serving wardynd holds the OLD identity in memory
// for the life of the process: after this returns it would decrypt nothing and
// would write any new secret under the retired key. db.SingleInstanceLockKey
// refuses the rotation while a non-HA daemon is serving, and db.SecretRekeyLockKey
// refuses a second concurrent ROTATION. WARDYN_HA replicas hold no single-instance
// lock, so the operator still stops them first — see the runbook in
// docs/operations/secrets-and-keys.md.
//
// Deliberately NOT migrated on the way in (unlike the serving boot's
// connectAndMigrate): "rotate my key" must not be a disguised schema upgrade. A
// store predating the secrets table fails loudly at the SELECT instead.
func rotateAgeKeyMode(f *bootFlags, keyPath string) error {
	if strings.TrimSpace(*f.dsn) == "" {
		return fmt.Errorf("refusing to rotate: -rotate-age-key needs the secret store's database; set WARDYN_PG_DSN")
	}
	// An alternate secret-store backend keeps its keys in its own system
	// (OpenBao/Vault/KMS rotate there, not here), so silently rekeying the
	// Postgres `secrets` table would rotate a store nobody reads.
	if sel := strings.TrimSpace(*f.secretStoreSel); sel != "" && sel != "pg" {
		return fmt.Errorf("refusing to rotate: -rotate-age-key rotates the age-encrypted Postgres store, but -secret-store is %q; rotate that backend's keys in its own system", sel)
	}
	oldKey := strings.TrimSpace(*f.ageKey)
	if oldKey == "" {
		return fmt.Errorf("refusing to rotate: WARDYN_AGE_KEY (-age-key) is empty, so this deployment has no durable key to rotate FROM — an unset key means wardynd mints an ephemeral one per boot and no stored ciphertext is readable at all")
	}
	// NOTE: buildSecretStore's knownPublicAgeKeys refusal is deliberately NOT
	// applied to oldKey. Rotating OFF a published key is the single most
	// valuable use of this mode; refusing it would leave the one operator who
	// most needs the rotation unable to run it.
	oldID, err := kek.ParseAgeKey(oldKey)
	if err != nil {
		return fmt.Errorf("parse the current age identity (WARDYN_AGE_KEY): %w", err)
	}
	// The boot keys under a separate platform key are not under this age key,
	// and stay where they are.
	platform, err := readPlatformKey(*f.platformKeyFile, oldKey)
	if err != nil {
		return err
	}

	prev, err := readAgeKeyFile(keyPath)
	if err != nil {
		return err
	}
	// Guard against the obvious footgun: -rotate-age-key pointed at an env file
	// (deploy/compose/.env) or at some other deployment's key. The file this
	// replaces must already hold exactly the identity we are rotating FROM,
	// because after the rename it is the only copy of the new one.
	if prev != "" && !sameAgeKeyString(prev, oldID) {
		return fmt.Errorf("refusing to rotate: %s exists but does not hold the identity WARDYN_AGE_KEY names — this mode REPLACES that file with the new key, so it must be the current key file (a bare AGE-SECRET-KEY-… line, `#` comments allowed), not an env file or another deployment's key", keyPath)
	}
	staged := keyPath + ".new"
	if err := refuseStagedKey(staged, keyPath); err != nil {
		return err
	}

	ctx := context.Background()
	connCtx, cancel := context.WithTimeout(ctx, rekeyConnectTimeout)
	defer cancel()
	pool, err := db.Connect(connCtx, *f.dsn, toolDBOption("rekey"))
	if err != nil {
		return fmt.Errorf("connect: %w", err)
	}
	defer pool.Close()

	release, err := takeRotationLocks(ctx, pool)
	if err != nil {
		return err
	}
	defer release()

	maskReg := secretmask.NewRegistry()
	rec, fan, _, _, err := buildAuditChain(ctx, *f.auditSinks, *f.auditSpool, *f.auditSource, pool, maskReg, newAuditSealSource(audit.SealOff))
	if err != nil {
		return err
	}
	if fan != nil {
		defer func() { _ = fan.Close() }()
	}

	// A principal key in a key domain is under that domain's key service, not
	// this age key, so no row of one moves. The domains are still built and
	// every live key's domain checked: a rotation that ran past a key naming a
	// domain the file lost would be one nobody could reverse.
	rotateCtx, stop := context.WithCancel(ctx)
	defer stop()
	domains, err := buildKeyDomains(rotateCtx, f.vault, f.azure, *f.trustedCAFile)
	if err != nil {
		return err
	}
	if err := subjectkey.Verify(ctx, pool, slices.Sorted(maps.Keys(domains)), nil); err != nil {
		return fmt.Errorf("refusing to rotate: %w", err)
	}

	newID, err := kek.GenerateAgeKey()
	if err != nil {
		return fmt.Errorf("generate the new age identity: %w", err)
	}
	// Staged BEFORE the transaction commits, so the new key is already durable
	// on disk (fsynced) by the time any ciphertext depends on it. If anything
	// after the commit fails, this file is the recovery copy the error names.
	// Checked again under the rekey lock: a run that raced the first check may
	// have left one since.
	beforeLockedStagedKeyCheck()
	if err := refuseStagedKey(staged, keyPath); err != nil {
		return err
	}
	// The rollback copy is written after the commit, so its name and temp name
	// are checked now: an occupied one is refused before the store moves. An
	// existing .bak is an earlier rotation's rollback key, which a second
	// rotation would otherwise replace.
	if prev != "" {
		if _, err := os.Lstat(keyPath + ".bak.tmp"); err == nil || !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("refusing to rotate: %s.bak.tmp exists; move it aside and re-run", keyPath)
		}
		if _, err := os.Lstat(keyPath + ".bak"); err == nil || !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("refusing to rotate: %s.bak exists — it is an earlier rotation's rollback key, the only one that reads the dump taken before it; "+
				"move it aside with that dump (or delete it once that rotation is confirmed) and re-run", keyPath)
		}
	}
	if err := writeKeyFile(staged, newID.String()); err != nil {
		return fmt.Errorf("stage the new key file: %w", err)
	}

	n, err := rekeyStore(ctx, pool, oldID, newID, platform)
	if err != nil {
		// Audited like -rewrap's failed run: a COMMIT whose reply was lost may
		// have moved the store to newID (reason unknown).
		actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rewrapAbortAuditTimeout)
		defer cancel()
		emitRekeyAudit(actx, rec, n, newID.Recipient().String(), err)
		// The staged key is kept on every error, never removed: a COMMIT whose
		// reply was lost fails after the store moved to newID, and then this file
		// is the only key that reads it. A row under its kek_id fingerprint proves
		// the rotation landed; no such row proves nothing, so no text here ever
		// says to discard the file.
		return fmt.Errorf("%w — the new key is kept at %s: if the rotation landed, that file is the ONLY key that reads the store. "+
			"If any row of secrets or principal_keys has a kek_id ending in %q, it landed: move the file into place as %s and set WARDYN_AGE_KEY to it. "+
			"Otherwise, or if you cannot check, keep the file: move it aside under another name, keep it at mode 0600, and re-run; "+
			"it decrypts nothing unless the store uses it (docs/operations/secrets-and-keys.md)", err, staged, ":"+kekFingerprint(newID), keyPath)
	}
	// Emitted here, between the commit and the file swap, because THIS is the
	// point the database's truth changed: a swap failure below must still leave
	// an audit row saying which recipient the store is now encrypted to.
	emitRekeyAudit(ctx, rec, n, newID.Recipient().String(), nil)

	if prev != "" {
		// Rollback copy. Kept until the operator deletes it — restoring it is
		// the ONLY undo, and only alongside a restored database dump.
		if err := writeKeyFile(keyPath+".bak", prev); err != nil {
			return fmt.Errorf("the secret store IS rotated (%d rows) but the rollback copy could not be written: %w — the new key is staged at %s; save it before doing anything else", n, err, staged)
		}
	}
	if err := os.Rename(staged, keyPath); err != nil {
		return fmt.Errorf("the secret store IS rotated (%d rows) but %s could not be replaced: %w — the new key is at %s and is now the ONLY key that reads this store; move it into place before restarting wardynd", n, keyPath, err, staged)
	}
	if err := syncDir(keyPath); err != nil {
		return fmt.Errorf("the secret store IS rotated (%d rows) and %s now holds the new key, but the directory could not be fsynced: %w — copy the key out of that file before rebooting the host", n, keyPath, err)
	}

	slog.Info("wardynd: age key rotated; every stored secret's data key is rewrapped under the new identity. Restart wardynd with the new WARDYN_AGE_KEY.",
		slog.Int("secrets", n),
		slog.String("key_file", keyPath),
		slog.String("public_recipient", newID.Recipient().String()),
		slog.String("rollback_copy", backupNote(prev, keyPath)),
	)
	return nil
}

// takeRotationLocks takes the single-instance lock and then the rekey lock, each
// on a session of its own, in the order the boot-key rotation modes take them:
// a serving non-HA daemon refuses the rotation before any key is staged, and a
// second rotation is refused after it.
func takeRotationLocks(ctx context.Context, pool *pgxpool.Pool) (release func(), err error) {
	_, releaseInstance, ok, err := db.TryAdvisoryLockDedicated(ctx, pool, db.SingleInstanceLockKey)
	if err != nil {
		return nil, fmt.Errorf("take the single-instance lock: %w", err)
	}
	if !ok {
		return nil, errors.New("refusing to rotate: a wardynd is serving this database, and it would keep the age identity it loaded; stop it first")
	}
	_, releaseRekey, ok, err := db.TryAdvisoryLockDedicated(ctx, pool, db.SecretRekeyLockKey)
	if err != nil {
		releaseInstance()
		return nil, fmt.Errorf("take the rekey lock: %w", err)
	}
	if !ok {
		releaseInstance()
		return nil, errors.New("refusing to rotate: another maintenance mode (-rotate-age-key, -rewrap, -rewrap-principal-keys or a boot-key rotation) holds the rekey advisory lock on this database; wait for it to finish")
	}
	return func() {
		releaseRekey()
		releaseInstance()
	}, nil
}

// emitRekeyAudit writes the secret.rekey event. Data carries the row COUNT and
// the new PUBLIC recipient, never a secret name: the sibling secret.write /
// secret.delete events each name one secret because each IS one secret, whereas
// a single event listing every name in the store would hand the whole inventory
// to every configured sink at once. The recipient is public by construction (it
// is what ciphertext is encrypted TO) and is what lets an operator confirm which
// key the store now answers to. A failed rotation's event is outcome failure,
// reason aborted or unknown, as failureReason gives it.
func emitRekeyAudit(ctx context.Context, rec audit.Recorder, count int, recipient string, failure error) {
	fields := map[string]any{
		"secrets":          count,
		"public_recipient": recipient,
	}
	outcome := "success"
	if failure != nil {
		outcome, fields["reason"] = "failure", failureReason(failure)
	}
	data, _ := json.Marshal(fields)
	ev := types.AuditEvent{
		ID:        uuid.New(),
		Time:      time.Now().UTC(),
		ActorType: types.ActorSystem,
		Actor:     rekeyActor,
		Action:    "secret.rekey",
		Target:    "pg",
		Outcome:   outcome,
		Data:      json.RawMessage(data),
	}
	if err := rec.Record(ctx, ev); err != nil {
		audit.LogWriteFailure(ctx, ev, err)
	}
}

// readAgeKeyFile returns the age identity held in path, or "" when the file does
// not exist (a first rotation may create it). This is -rotate-age-key's OWN
// target-file check (the file this mode is about to overwrite), read with a
// plain os.ReadFile rather than cliutil.ReadSecretFile: unlike a boot-time
// _FILE setting, a not-yet-existing target is the expected first-rotation
// case, not a refusal. parseAgeKeyFileContent does the shared parsing;
// readPlatformKey (secret_store.go) reads WARDYN_PLATFORM_KEY_FILE itself,
// through the mode-checked cliutil.ReadSecretFile, and calls that directly.
func readAgeKeyFile(path string) (string, error) {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read the age key file %s: %w", path, err)
	}
	key, err := parseAgeKeyFileContent(path, b)
	if err != nil || key == "" {
		return key, err
	}
	// The rotation replaces this file and keeps only key as the rollback copy,
	// so any further content line would be lost: it is refused instead.
	content := 0
	for _, line := range strings.Split(string(b), "\n") {
		if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
			content++
		}
	}
	if content > 1 {
		return "", fmt.Errorf("refusing to rotate: %s holds more than one content line — this mode replaces that file with the new key and keeps only its first identity as the rollback copy; "+
			"leave only the current identity and `#` comments in it and re-run", path)
	}
	return key, nil
}

// parseAgeKeyFileContent extracts the age identity from already-read file
// content: the first line that is not a comment or blank. Comment and blank
// lines are skipped so `age-keygen` output — which leads with `# created:` /
// `# public key:` — is accepted verbatim. A first content line that is not an
// identity is an error rather than a silent overwrite, which is what makes the
// caller's "must match WARDYN_AGE_KEY" guard able to refuse an env file
// instead of destroying it. Lines after it are not read; readAgeKeyFile
// refuses them for the file a rotation replaces.
func parseAgeKeyFileContent(path string, b []byte) (string, error) {
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		id, perr := kek.ParseAgeKey(line)
		if perr != nil {
			return "", fmt.Errorf("%s is not an age key file: its first content line does not parse as an AGE-SECRET-KEY-… identity (%w)", path, perr)
		}
		secret, _, perr := kek.AgeKeyStrings(id)
		return secret, perr
	}
	return "", nil // present but empty — treat like a missing file
}

// sameAgeKeyString reports whether the canonical key string s (as
// parseAgeKeyFileContent returns it) is id's.
func sameAgeKeyString(s string, id age.Identity) bool {
	secret, _, err := kek.AgeKeyStrings(id)
	return err == nil && secret == s
}

// refuseStagedKey refuses a rotation while an earlier one's staged key, or its
// temp file, is still on disk: that run may have committed and died before the
// rename, or lost its commit's reply, so the file can be the only key that
// reads the store, and staging over it would destroy it.
func refuseStagedKey(staged, keyPath string) error {
	for _, p := range []string{staged, staged + ".tmp"} {
		if _, err := os.Lstat(p); err == nil || !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("refusing to rotate: %s exists — an earlier -rotate-age-key may have rewrapped the store and stopped before replacing %s, "+
				"which makes that file the ONLY key that reads it. If any row of secrets or principal_keys has a kek_id ending in that key's fingerprint "+
				"(docs/operations/secrets-and-keys.md shows how to read it), move it into place as %s and set WARDYN_AGE_KEY to it. "+
				"Otherwise, or if you cannot check, keep the file: move it aside under another name, keep it at mode 0600, and re-run; "+
				"it decrypts nothing unless the store uses it", p, keyPath, keyPath)
		}
	}
	return nil
}

// kekFingerprint is what every local kek_id under id ends in after its ":"
// (kek.NewLocalPurpose): the part of a row that names the age key wrapping it.
func kekFingerprint(id age.Identity) string {
	k, err := kek.NewLocalPurpose(id, kek.PurposeCred)
	if err != nil {
		return "(unavailable: " + err.Error() + ")"
	}
	_, fp, _ := strings.Cut(k.ID(), ":")
	return fp
}

// writeKeyFile writes an age identity 0600 via an exclusively created sibling
// temp + rename, so a reader never sees a half-written key and the mode is never
// briefly wider.
// Deliberately not gt_rotator.go's writeTokenFileAtomic: that one deletes its
// temp file unconditionally, which is right for a regenerable token and wrong
// for the only copy of a master key.
func writeKeyFile(path, identity string) error {
	tmp := path + ".tmp"
	// O_EXCL: the temp file is always a fresh 0600 inode of this call's own. An
	// occupied name (a file, or a symlink, which O_EXCL does not follow) is
	// refused and left exactly as it was, so it is never opened, truncated or
	// removed here.
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(identity + "\n"); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	// fsync before the rename: a crash must not leave the rename visible while
	// the key bytes are still only in the page cache.
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return syncDir(path)
}

// syncDir fsyncs the DIRECTORY holding path, making a rename durable. Without
// it the rename can still be lost to a power cut after it returned — which for
// this file means the key file reverts to the old identity while the database
// is already re-encrypted to the new one, i.e. every secret unreadable. A
// regenerable file would not be worth the syscall; the secret store's master
// key is.
func syncDir(path string) error {
	d, err := os.Open(filepath.Dir(path))
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// backupNote names the rollback copy for the success log, or says there is none
// (a first rotation, where the key file did not exist before).
func backupNote(prev, keyPath string) string {
	if prev == "" {
		return "(none — the key file did not exist before)"
	}
	return keyPath + ".bak"
}
