// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"time"

	"filippo.io/age"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/api"
	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/cliutil"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/secretstore/awskms"
	"github.com/cjohnstoniv/wardyn/internal/secretstore/azurekv"
	"github.com/cjohnstoniv/wardyn/internal/secretstore/kek"
	secretstorepg "github.com/cjohnstoniv/wardyn/internal/secretstore/pg"
	"github.com/cjohnstoniv/wardyn/internal/secretstore/vaultkv"
	"github.com/cjohnstoniv/wardyn/internal/store"
)

// openSecretStore builds the configured external store client (if any) and
// the audited secret store over it, as a serving boot does (buildSecretStore's
// work, with the key-domain check between the store and its audit wrapper).
func openSecretStore(ctx context.Context, pool *pgxpool.Pool, f *bootFlags, rec audit.Recorder) (secretstore.Store, error) {
	platform, err := readPlatformKey(*f.platformKeyFile, *f.ageKey)
	if err != nil {
		return nil, err
	}
	c, err := buildStoreClients(ctx, f)
	if err != nil {
		return nil, err
	}
	s, err := newSecretStore(ctx, pool, *f.ageKey, platform, *f.secretStoreSel, c, rec)
	if err != nil {
		return nil, err
	}
	if err := verifyKeyDomains(ctx, s); err != nil {
		return nil, err
	}
	warnUnderivedPointers(ctx, s)
	st := secretstore.Audited(s, rec)
	if err := refuseKEKRequired(*f.vault.kekRequired, st); err != nil {
		return nil, err
	}
	if err := sweepRetiredModelCredentials(ctx, st, rec); err != nil {
		return nil, err
	}
	// The Azure DevOps sweep names its hosts from the provider rows, which
	// migration 0103 has already rewritten (their addresses are kept).
	sc, err := store.NewPG(pool).GetSiteConfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("refusing to start: read the site config for the Azure DevOps credential sweep: %w", err)
	}
	return st, sweepRetiredADOSharedCredentials(ctx, pool, st, sc, rec)
}

// verifyKeyDomains is the serving boot's check of key domains, after migrations
// so principal_keys exists: no live principal key may name a domain the file does
// not declare or a key its domain no longer reaches. -rewrap is the remedy for a
// key a domain no longer reaches, so it runs only its own declared-domains check.
func verifyKeyDomains(ctx context.Context, s secretstore.Store) error {
	ps, ok := s.(*secretstorepg.Store)
	if !ok {
		return nil
	}
	if err := ps.VerifyKeyDomains(ctx); err != nil {
		return fmt.Errorf("refusing to start: %w", err)
	}
	return nil
}

// pointerAuditor is the part of the PG secret store warnUnderivedPointers reads.
type pointerAuditor interface {
	UnderivedPointers(ctx context.Context) (n int, example string, err error)
	ExternalName() string
}

// warnUnderivedPointers warns at a serving boot about pointer rows the
// configured external store does not derive. Its naming settings are fixed once
// rows exist: a changed one makes every read of those rows a refusal that names
// a moved or forged pointer, and this line names the likelier cause.
func warnUnderivedPointers(ctx context.Context, s secretstore.Store) {
	ps, ok := s.(pointerAuditor)
	if !ok {
		return
	}
	n, ref, err := ps.UnderivedPointers(ctx)
	if err != nil {
		// A diagnostic only: the boot goes on, but a scan that cannot run leaves a trace.
		slog.WarnContext(ctx, "wardynd: could not scan for secret pointer rows the external store does not derive", slog.Any("err", err))
		return
	}
	if n == 0 {
		return
	}
	slog.WarnContext(ctx, underivedPointersWarning(ps.ExternalName()), slog.Int("rows", n), slog.String("example_ref", ref))
}

// underivedPointersWarning is warnUnderivedPointers' message for the named store.
func underivedPointersWarning(store string) string {
	settings := "the external store's settings"
	switch store {
	case vaultkv.Name:
		settings = "WARDYN_VAULT_KV_MOUNT or WARDYN_VAULT_KV_PREFIX"
	case azurekv.Name:
		settings = "WARDYN_AZURE_KV_PREFIX or WARDYN_AZURE_KV_URL (its spelling, an explicit port included)"
	}
	return "wardynd: secret rows point to values " + store + " does not derive from them, and every read of them is refused. " +
		"These settings are fixed once rows exist: if " + settings + " changed since the rows were written, set it back"
}

// buildStoreClients builds the configured external store client and key
// service, as both a serving boot and a maintenance mode open them.
func buildStoreClients(ctx context.Context, f *bootFlags) (storeClients, error) {
	ext, err := buildExternalStore(ctx, f.vault, f.azure, *f.trustedCAFile)
	if err != nil {
		return storeClients{}, err
	}
	k, writes, err := buildKEK(ctx, f.vault, f.azure, *f.trustedCAFile)
	if err != nil {
		return storeClients{}, err
	}
	pk, err := buildPlatformKEK(ctx, f.vault, f.azure, *f.trustedCAFile, false)
	if err != nil {
		return storeClients{}, err
	}
	prev, err := buildPreviousKEKs(ctx, f.vault, f.azure, *f.trustedCAFile)
	if err != nil {
		return storeClients{}, err
	}
	principal, err := parsePrincipalKeys(*f.vault.principalKeys)
	if err != nil {
		return storeClients{}, err
	}
	domains, err := buildKeyDomains(ctx, f.vault, f.azure, *f.trustedCAFile)
	if err != nil {
		return storeClients{}, err
	}
	return storeClients{ext: ext, kek: k, kekWrites: writes, platformKEK: pk, previousKEKs: prev, principalKeys: principal, keyDomains: domains, timeout: *f.vault.timeout}, nil
}

// parsePrincipalKeys reads WARDYN_PRINCIPAL_KEYS: "on" or "off" (empty is off).
func parsePrincipalKeys(v string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "", "off":
		return false, nil
	case "on":
		return true, nil
	}
	return false, fmt.Errorf("refusing to start: WARDYN_PRINCIPAL_KEYS is %q; it must be \"on\" or \"off\"", v)
}

// principalKeysOn is WARDYN_PRINCIPAL_KEYS read as parsePrincipalKeys does, after boot has
// accepted it: anything but "on" is off.
func principalKeysOn(v string) bool {
	on, _ := parsePrincipalKeys(v)
	return on
}

// platformKeySeparate reports whether the boot keys have a key of their own. In local mode that is the
// platform key file. Under a key service the file separates nothing (boot-key rows go to the credential
// key service until a platform key service is set), so only the service's second key counts: Transit or
// Key Vault, each of which buildPlatformKEK refuses to accept without its identity. AWS KMS has none yet.
func platformKeySeparate(f *bootFlags, keyService bool) bool {
	if keyService {
		return strings.TrimSpace(*f.vault.transitKeyPlatform) != "" || azurePlatformNamed(f.azure)
	}
	return strings.TrimSpace(*f.platformKeyFile) != ""
}

// storeClients are the configured clients a secret store is built over.
type storeClients struct {
	// ext is the external store client, or nil.
	ext secretstore.External
	// kek is the key service (Vault Transit, Key Vault, AWS KMS), or nil;
	// kekWrites says whether it wraps new rows (WARDYN_KEK=transit, azurekv or
	// awskms) or only reads its own.
	kek       kek.KEK
	kekWrites bool
	// platformKEK is the second key service that wraps the boot keys alone
	// (WARDYN_VAULT_TRANSIT_KEY_PLATFORM or WARDYN_AZURE_KEK_KEY_PLATFORM), or nil.
	platformKEK kek.KEK
	// previousKEKs are the read-only key services of the *_PREVIOUS settings.
	previousKEKs []kek.KEK
	// principalKeys is WARDYN_PRINCIPAL_KEYS=on.
	principalKeys bool
	// keyDomains are the key domains WARDYN_KEY_DOMAINS_FILE declares, each
	// built and proven (buildKeyDomains), or nil.
	keyDomains secretstore.KeyDomains
	// timeout bounds each call to ext.
	timeout time.Duration
}

// readPlatformKey parses WARDYN_PLATFORM_KEY_FILE (design §2.13 c), or returns
// nil when it is unset. It is a second age identity for the boot keys alone,
// so it must be a durable key of its own: it is refused without a
// WARDYN_AGE_KEY (store mode keeps the boot keys in the organisation's store;
// an ephemeral age key would strand the rows beside them), when it is the age
// key itself, or when it is a published one.
func readPlatformKey(path, ageKey string) (age.Identity, error) {
	path = strings.TrimSpace(path)
	if path == "" {
		return nil, nil
	}
	if strings.TrimSpace(ageKey) == "" {
		return nil, fmt.Errorf("refusing to start: WARDYN_PLATFORM_KEY_FILE is set but WARDYN_AGE_KEY is not — the platform key separates the boot keys from a durable age key; in store mode they already live in the organisation's store, so unset it")
	}
	b, err := cliutil.ReadSecretFile("WARDYN_PLATFORM_KEY_FILE", path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("refusing to start: WARDYN_PLATFORM_KEY_FILE: %w", err)
	}
	var key string
	if err == nil {
		if key, err = parseAgeKeyFileContent(path, b); err != nil {
			return nil, fmt.Errorf("refusing to start: WARDYN_PLATFORM_KEY_FILE: %w", err)
		}
	}
	if key == "" {
		return nil, fmt.Errorf("refusing to start: WARDYN_PLATFORM_KEY_FILE %s does not exist or holds no age identity — mint one with `wardynd -gen-age-key`", path)
	}
	if isKnownPublicAgeKey(key) {
		return nil, fmt.Errorf("refusing to start: WARDYN_PLATFORM_KEY_FILE holds a publicly-known key (published in this repo's git history); mint your own with `wardynd -gen-age-key`")
	}
	id, err := kek.ParseAgeKey(key)
	if err != nil {
		return nil, fmt.Errorf("refusing to start: WARDYN_PLATFORM_KEY_FILE: %w", err)
	}
	if ageID, err := kek.ParseAgeKey(strings.TrimSpace(ageKey)); err == nil && sameAgeKey(ageID, id) {
		return nil, fmt.Errorf("refusing to start: WARDYN_PLATFORM_KEY_FILE holds the same key as WARDYN_AGE_KEY, which separates nothing; mint a second one with `wardynd -gen-age-key`")
	}
	return id, nil
}

// sameAgeKey reports whether a and b are the same age key, compared by their
// canonical secret encodings.
func sameAgeKey(a, b age.Identity) bool {
	as, _, aerr := kek.AgeKeyStrings(a)
	bs, _, berr := kek.AgeKeyStrings(b)
	return aerr == nil && berr == nil && as == bs
}

// ageRecipient is id's public recipient, "" with no key.
func ageRecipient(id age.Identity) string {
	_, recipient, err := kek.AgeKeyStrings(id)
	if err != nil {
		return ""
	}
	return recipient
}

// buildSecretStore is newSecretStore wrapped in secretstore.Audited, in every
// store mode, so every read through it is recorded once on rec, whatever the
// backend holding the value.
func buildSecretStore(ctx context.Context, pool *pgxpool.Pool, ageKey string, platform age.Identity, storeName string, c storeClients, rec audit.Recorder) (secretstore.Store, error) {
	s, err := newSecretStore(ctx, pool, ageKey, platform, storeName, c, rec)
	if err != nil {
		return nil, err
	}
	return secretstore.Audited(s, rec), nil
}

// newSecretStore constructs the secret store over the clients c and readies
// its rows (convertSecretStore), whose reads it records on rec. The age
// identity comes from -age-key. In local mode ("pg") an empty key is generated
// and logged (operators MUST persist it across restarts to keep prior
// ciphertext readable). In store mode (an external store selected, design
// §2.3a.7), or with a key service that wraps new rows, no key is generated: a
// missing key only matters while local rows remain, which convertSecretStore
// refuses by name. platform is the separate platform identity
// (readPlatformKey), or nil. The store is returned unwrapped: a serving boot
// reads through buildSecretStore, and only the maintenance modes use it bare,
// for the pg store's Migrate and Reconcile, which never Get
// (secretStoreMaintenance).
func newSecretStore(ctx context.Context, pool *pgxpool.Pool, ageKey string, platform age.Identity, storeName string, c storeClients, rec audit.Recorder) (secretstore.Store, error) {
	s, id, err := unconvertedSecretStore(pool, ageKey, platform, storeName, c)
	if err != nil {
		return nil, err
	}
	storeMode := storeName != "" && storeName != "pg"
	keyService := c.kek != nil && c.kekWrites
	if err := convertSecretStore(ctx, s, id, ageKey == "" && !storeMode && !keyService, rec); err != nil {
		return nil, err
	}
	return s, nil
}

// unconvertedSecretStore builds the store from the key configuration without touching a row: no conversion,
// no write. It returns the age identity it parsed (nil with none). A nil pool is allowed for a caller
// that reads through a connection of its own (secretstorepg.Store.CheckRows).
func unconvertedSecretStore(pool *pgxpool.Pool, ageKey string, platform age.Identity, storeName string, c storeClients) (secretstore.Store, age.Identity, error) {
	storeMode := storeName != "" && storeName != "pg"
	keyService := c.kek != nil && c.kekWrites
	var id age.Identity
	var err error
	switch {
	case ageKey == "" && (storeMode || keyService):
		// No local key at all: nothing to generate, nothing to warn about.
		// Every write goes to the store or is wrapped by the key service.
	case ageKey == "":
		var key *age.HybridIdentity
		if key, err = kek.GenerateAgeKey(); err != nil {
			return nil, nil, fmt.Errorf("generate age identity: %w", err)
		}
		id = key
		// F10: log the PUBLIC recipient as a fingerprint, never the secret identity.
		// The old message printed the full AGE-SECRET-KEY- to a log file created at
		// the default umask (~/.wardyn/host-wardynd.log), leaking the secret-store
		// master key. To persist, mint one with `wardynd -gen-age-key` (prints to
		// stdout by design) and set WARDYN_AGE_KEY — do not copy it out of this log.
		slog.Warn("wardynd: generated ephemeral age identity; secrets are LOST on restart. Persist one with `wardynd -gen-age-key` + set WARDYN_AGE_KEY",
			slog.String("public_recipient", key.Recipient().String()),
		)
	default:
		if isKnownPublicAgeKey(ageKey) {
			return nil, nil, fmt.Errorf("refusing to start: WARDYN_AGE_KEY is a publicly-known key (published in this repo's git history) — secrets encrypted under it are not protected; unset WARDYN_AGE_KEY to generate an ephemeral key, or mint your own with `wardynd -gen-age-key`")
		}
		id, err = kek.ParseAgeKey(ageKey)
		if err != nil {
			return nil, nil, fmt.Errorf("parse age identity: %w", err)
		}
	}
	deps := secretstore.Deps{Pool: pool, External: c.ext, ExternalTimeout: c.timeout, KEK: c.kek, KEKWrites: c.kekWrites, PreviousKEKs: c.previousKEKs, PrincipalKeys: c.principalKeys, KeyDomains: c.keyDomains}
	// Only a platform key that is actually set: a typed nil reads as a key.
	if c.platformKEK != nil {
		deps.PlatformKEK, deps.PlatformKEKWrites = c.platformKEK, true
	}
	// A typed nil in the interface would read as "a key is configured".
	if id != nil {
		deps.AgeIdentity = id
	}
	if platform != nil {
		deps.PlatformIdentity = platform
	}
	s, err := secretstore.New(storeName, deps)
	if err != nil {
		return nil, nil, fmt.Errorf("secret store: %w", err)
	}
	return s, id, nil
}

// ephemeralKeyRecoverySQL is the way out when the age key the local rows were
// written under was ephemeral and is gone. In one transaction it deletes each
// person's credential rows sealed under a principal key a local key wraps,
// destroys those principal keys as subjectkey.Destroy does (wrapped_key and
// handle cleared, the row kept so no version is reused), and deletes every row
// sealed under a local key. Their destroyed_at is the epoch, not now: the audit
// readers compare it with a row's time (store.AuditKeyDestroyedAt for a full
// seal's subjects, SubjectKeyDestroyedSince for a field waiting to be sealed)
// and read a later destruction as an erasure, and nobody was erased. It reaches exactly what LocalRows
// counts, plus the credential rows under those keys: the boot guard counts a
// live principal key under a local key, and the key-domain check refuses one no
// configured key opens. Keys and rows under a key service or a declared key
// domain, and generations already destroyed, are left as they are. Its
// local/platform: rows under a separate WARDYN_PLATFORM_KEY_FILE key are still
// recoverable with that file (docs/OPERATIONS.md says how to keep them). The
// refusal below names it, and docs/OPERATIONS.md carries it verbatim.
const ephemeralKeyRecoverySQL = "BEGIN; " +
	"DELETE FROM secrets WHERE enc_version=3 AND (owned_by, kek_id) IN (SELECT owner, 'pk:v' || version FROM principal_keys " +
	"WHERE purpose='cred' AND destroyed_at IS NULL AND (kek_id LIKE 'local:%' OR kek_id LIKE 'local/%')); " +
	"UPDATE principal_keys SET destroyed_at='epoch', wrapped_key=NULL, handle=NULL " +
	"WHERE destroyed_at IS NULL AND (kek_id LIKE 'local:%' OR kek_id LIKE 'local/%'); " +
	"DELETE FROM secrets WHERE enc_version=0 OR kek_id LIKE 'local:%' OR kek_id LIKE 'local/%'; " +
	"COMMIT;"

// convertSecretStore readies the pg store's rows before anything reads them —
// before loadOrCreateSecret above all, whose boot keys share the table. It
// converts every legacy (v0) row to envelope v1, aborting boot on one that will
// not decrypt; and it refuses an ephemeral age key while rows sealed under an
// age key exist, rather than let a fresh key strand them. In store mode with
// no age key (id nil) it refuses while any local row remains; with a key
// service that wraps every write, it refuses an age key no row is sealed
// under any more (refuseIdleAgeKey). An alternate
// backend keeps its own format and is left alone. Each row the conversion
// opened was a read of its value, recorded as a secret.read with purpose boot
// (outcome failure for every row an aborted conversion opened, including the
// failing row when it decrypted before its seal or update failed).
func convertSecretStore(ctx context.Context, s secretstore.Store, id age.Identity, ephemeral bool, rec audit.Recorder) error {
	ps, ok := s.(*secretstorepg.Store)
	if !ok {
		return nil
	}
	if id == nil {
		n, err := ps.LocalRows(ctx)
		if err != nil {
			return err
		}
		way := "`wardynd -rewrap`"
		if s.Name() != "pg" {
			way = "`wardynd -migrate-secrets -to=" + s.Name() + "`"
		}
		if n > 0 {
			return fmt.Errorf("refusing to start: WARDYN_AGE_KEY is unset, but %d stored secrets are still sealed under it — set it until %s reports none left", n, way)
		}
		return nil
	}
	if ephemeral {
		n, err := ps.LocalRows(ctx)
		if err != nil {
			return err
		}
		if n > 0 {
			return fmt.Errorf("refusing to start: WARDYN_AGE_KEY is unset, but %d stored secrets are sealed under an age key — "+
				"an ephemeral key would make every one unreadable; set WARDYN_AGE_KEY to the key they were written with. "+
				"If they were written under an earlier ephemeral key, no such key exists and they are unrecoverable: "+
				"delete them (%s) and boot with a persistent key from `wardynd -gen-age-key`", n, ephemeralKeyRecoverySQL)
		}
		return nil
	}
	converted, err := ps.ConvertV0(secretstore.WithPurpose(ctx, secretstore.PurposeBoot), id)
	// A failed conversion still opened the rows it returns: each is a read with
	// outcome failure, since the boot refuses to start. Only after a commit
	// error can the conversion itself have landed (ErrCommitOutcomeUnknown).
	for _, row := range converted {
		secretstore.RecordRead(ctx, rec, secretstore.PurposeBoot, row.Owner, row, err)
	}
	if err != nil {
		return fmt.Errorf("refusing to start: %w", err)
	}
	if len(converted) > 0 {
		slog.Info("wardynd: converted stored secrets to envelope v1; an older wardynd can no longer read them", slog.Int("secrets", len(converted)))
	}
	return refuseIdleAgeKey(ctx, ps)
}

// refuseKEKRequired refuses a serving boot when WARDYN_KEK_REQUIRED is set and
// neither a key service wraps new credential writes nor an external store holds
// them, so the local key (set or ephemeral) would. It checks configuration
// only: rows already wrapped by the local key do not refuse a boot (an operator
// mid-migration must be able to start wardynd and run `-rewrap`; /setup/status
// warns with their count). It sits in the serving path, not in newSecretStore,
// so `wardynd -rewrap`, the remedy, still runs.
func refuseKEKRequired(required bool, s secretstore.Store) error {
	if !required || keyService(s) != "" || storesExternally(s) != "" {
		return nil
	}
	return fmt.Errorf("refusing to start: WARDYN_KEK_REQUIRED is set but no key service wraps new credential writes — set WARDYN_KEK=transit|azurekv|awskms, then run `wardynd -rewrap` to move the rows the local key still wraps")
}

// localRowsCounter is the store's count of rows still wrapped by the local key,
// or nil for a store that keeps none. It looks through the audit wrapper main
// hands it, or the kek_local_rows setup row never appears.
func localRowsCounter(s secretstore.Store) func(context.Context) (int, error) {
	for s != nil {
		if ps, ok := s.(*secretstorepg.Store); ok {
			return ps.LocalRows
		}
		u, ok := s.(interface{ Unwrap() secretstore.Store })
		if !ok {
			return nil
		}
		s = u.Unwrap()
	}
	return nil
}

// wrapPostureReader is the store's read of its RSA wraps and key-service links
// for the kek_wrap_quantum_vulnerable setup row, or nil for a store that
// reports none. It looks through the audit wrapper like localRowsCounter.
func wrapPostureReader(s secretstore.Store) func(context.Context) (api.KEKWrapPosture, error) {
	for s != nil {
		if ps, ok := s.(*secretstorepg.Store); ok {
			return func(ctx context.Context) (api.KEKWrapPosture, error) {
				p, err := ps.WrapPosture(ctx)
				out := api.KEKWrapPosture{Applies: p.Applies, RSARows: p.RSARows, UnknownRows: p.UnknownRows}
				for _, l := range p.Links {
					out.Links = append(out.Links, api.KEKWrapLink{KEKID: l.KEKID, Group: l.Group, Hybrid: l.Hybrid})
				}
				return out, err
			}
		}
		u, ok := s.(interface{ Unwrap() secretstore.Store })
		if !ok {
			return nil
		}
		s = u.Unwrap()
	}
	return nil
}

// refuseIdleAgeKey refuses boot when a key service wraps every write
// (WARDYN_KEK=transit, azurekv or awskms) and WARDYN_AGE_KEY is set with no stored row left under
// it: the key then only lets whoever also holds the database forge a row the
// store still reads under it — Wardyn's boot keys among them.
func refuseIdleAgeKey(ctx context.Context, ps *secretstorepg.Store) error {
	if ps.KeyService() == "" {
		return nil
	}
	n, err := ps.LocalRows(ctx)
	if err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("refusing to start: every write is wrapped by %s and no stored secret is sealed under WARDYN_AGE_KEY — unset it; while it is set, whoever holds it and the database can forge Wardyn's boot keys", ps.KeyService())
	}
	return nil
}

// vaultFlags configure the Vault KV v2 external store (docs/ENV.md). Addr
// empty means no Vault client at all. There is deliberately no token-in-env
// setting: the token comes from a projected service-account login or a file
// (design rule 20).
type vaultFlags struct {
	addr, namespace, auth, authMount, role, rolePlatform, k8sTokenFile, tokenFile, caCertFile *string
	kvMount, kvPrefix                                                                         *string
	maxVersions                                                                               *int
	timeout                                                                                   *time.Duration
	// kek is WARDYN_KEK; transitMount and transitKey name the Transit key it
	// selects (or, with kek=local, reads). awsKMSKey is the AWS KMS key ARN
	// kek=awskms selects (or, with kek=local, reads).
	kek, transitMount, transitKey, awsKMSKey *string
	// kekRequired is WARDYN_KEK_REQUIRED: refuse a serving boot on the local key.
	kekRequired *bool
	// principalKeys is WARDYN_PRINCIPAL_KEYS, "off" or "on": whether a person's
	// credential rows are written under that person's principal key.
	principalKeys *string
	// keyDomainsFile is WARDYN_KEY_DOMAINS_FILE: the path of the file that
	// declares the key domains (internal/secretstore/keydomain), a JSON object
	// from domain name to a Transit key or a Key Vault key pair.
	keyDomainsFile *string
	// transitKeyPlatform is the second Transit key the boot keys alone are
	// wrapped under, reached as rolePlatform.
	transitKeyPlatform *string
}

func registerVaultFlags() vaultFlags {
	return vaultFlags{
		addr:               flagEnv("vault-addr", "WARDYN_VAULT_ADDR", "", "Vault (or OpenBao) address for the vaultkv secret store, https://; http:// only to a loopback host. Empty = no Vault client"),
		namespace:          flagEnv("vault-namespace", "WARDYN_VAULT_NAMESPACE", "", "Vault Enterprise/HCP namespace, sent as X-Vault-Namespace; empty = none"),
		auth:               flagEnv("vault-auth", "WARDYN_VAULT_AUTH", vaultkv.AuthKubernetes, `Vault auth method: "kubernetes" (a projected service-account token) or "token-file" (a Vault Agent sink or CSI file)`),
		authMount:          flagEnv("vault-auth-mount", "WARDYN_VAULT_AUTH_MOUNT", "kubernetes", "mount path of Vault's Kubernetes auth method"),
		role:               flagEnv("vault-role", "WARDYN_VAULT_ROLE", "", "Vault Kubernetes-auth role wardynd logs in as"),
		rolePlatform:       flagEnv("vault-role-platform", "WARDYN_VAULT_ROLE_PLATFORM", "", "optional second Kubernetes-auth role wardynd reads and writes its own signing, session and SSH host keys as (the <prefix>/platform/ paths); WARDYN_VAULT_ROLE then serves only the credentials. Empty = one role for both. Recommended; see docs/operations/secrets-and-keys.md"),
		k8sTokenFile:       flagEnv("vault-k8s-token-file", "WARDYN_VAULT_K8S_TOKEN_FILE", "", "path of the projected service-account token (audience vault) for Kubernetes auth; re-read at every login"),
		tokenFile:          flagEnv("vault-token-file", "WARDYN_VAULT_TOKEN_FILE", "", "path of a file holding a Vault token (WARDYN_VAULT_AUTH=token-file); re-read when Vault answers 401 or 403, at most once every 30s"),
		caCertFile:         flagEnv("vault-cacert-file", "WARDYN_VAULT_CACERT_FILE", "", "PEM bundle added to the system roots for the Vault client only; empty = WARDYN_TRUSTED_CA_FILE, else system roots"),
		kvMount:            flagEnv("vault-kv-mount", "WARDYN_VAULT_KV_MOUNT", "wardyn", "Vault KV v2 mount the vaultkv store writes under"),
		kvPrefix:           flagEnv("vault-kv-prefix", "WARDYN_VAULT_KV_PREFIX", "wardyn", "path prefix under the mount for this install (the chart sets the release namespace)"),
		maxVersions:        flagIntEnv("vault-kv-max-versions", "WARDYN_VAULT_KV_MAX_VERSIONS", 1, "max_versions set on each secret the vaultkv store creates (1: a replaced value does not linger)"),
		timeout:            flagDuration("secret-store-timeout", "WARDYN_SECRET_STORE_TIMEOUT", 5*time.Second, "timeout of each call to an external secret store"),
		kek:                flagEnv("kek", "WARDYN_KEK", kekLocal, `key that wraps each stored secret's data key: "local" (derived from WARDYN_AGE_KEY), "transit" (the Vault Transit key WARDYN_VAULT_TRANSIT_KEY names, over the WARDYN_VAULT_* client) or "azurekv" (the Key Vault keys WARDYN_AZURE_KEK_KEY and WARDYN_AZURE_KEK_SIGNING_KEY name, as the WARDYN_AZURE_* identity) or "awskms" (the AWS KMS key WARDYN_AWS_KMS_KEY names, as the AWS SDK's default credential chain)`),
		kekRequired:        flagBool("kek-required", "WARDYN_KEK_REQUIRED", false, "require a key service (WARDYN_KEK=transit|azurekv|awskms) or an external store for new credential writes, and refuse to start without one. Rows already wrapped by the local key do not refuse a boot; `wardynd -rewrap` moves them"),
		principalKeys:      flagEnv("principal-keys", "WARDYN_PRINCIPAL_KEYS", "off", `"on" seals each person's stored credentials under a key of that person's own (envelope enc_version 3), which an erase destroys; "off" (default) keeps writing them under the credential key. Boot keys and the operator namespace never move, and store mode is unaffected. Turning it off still reads every row, but enabling it is one-way across a downgrade below 0.8.6; wardynd -rewrap-principal-keys moves existing rows. See docs/operations/secrets-and-keys.md`),
		keyDomainsFile:     flagEnv("key-domains-file", "WARDYN_KEY_DOMAINS_FILE", "", `path of a JSON file declaring key domains: an object from domain name ("a-z0-9-", never "default") to {"transit": {"key", "role"}} or {"azurekv": {"key", "signingKey", "clientId"}}. A domain's Transit key or Key Vault pair wraps the principal keys of the people assigned to it (PUT /api/v1/key-domains/assignments/{subject_type}/{subject}); each is proven at boot. Empty (default) declares none, and every principal key is under the credential key. See docs/operations/secrets-and-keys.md`),
		transitMount:       flagEnv("vault-transit-mount", "WARDYN_VAULT_TRANSIT_MOUNT", "transit", "mount path of Vault's Transit engine"),
		transitKey:         flagEnv("vault-transit-key", "WARDYN_VAULT_TRANSIT_KEY", "", "Transit key (type aes256-gcm96) that wraps data keys with WARDYN_KEK=transit; set with WARDYN_KEK=local it only reads the rows sealed under it, for `wardynd -rewrap` back to the local key"),
		awsKMSKey:          flagEnv("aws-kms-key", "WARDYN_AWS_KMS_KEY", "", "full ARN (arn:<partition>:kms:<region>:<account>:key/<id>) of the symmetric AWS KMS key that wraps data keys with WARDYN_KEK=awskms; an alias or a bare key id is refused. The identity needs kms:Encrypt and kms:Decrypt on this key only. Reached with the AWS SDK's default credential chain (IRSA, EKS Pod Identity, ...); set with WARDYN_KEK=local it only reads the rows sealed under it, for `wardynd -rewrap` back to the local key"),
		transitKeyPlatform: flagEnv("vault-transit-key-platform", "WARDYN_VAULT_TRANSIT_KEY_PLATFORM", "", "second Transit key (type aes256-gcm96, same mount) that wraps wardynd's own signing, session and SSH host keys, reached as WARDYN_VAULT_ROLE_PLATFORM; WARDYN_VAULT_TRANSIT_KEY then wraps only the credentials. Needs WARDYN_KEK=transit and WARDYN_VAULT_ROLE_PLATFORM; `wardynd -rewrap -rewrap-adopt-boot-keys` moves the boot keys onto it, once; `-rewrap -rewrap-retire-platform-key` moves them back off. Empty = one key for both. See docs/operations/secrets-and-keys.md"),
	}
}

// azureFlags configure the Azure Key Vault external store and the Key Vault
// KEK (docs/ENV.md), which share the identity settings. VaultURL empty means
// no Key Vault store client; kekKey empty, no Key Vault KEK.
type azureFlags struct {
	vaultURL, auth, tenantID, clientID, federatedTokenFile, authorityHost, prefix, purge *string
	maxVersions                                                                          *int
	kekKey, kekSigningKey                                                                *string
	// kekKeyPlatform, kekSigningKeyPlatform and clientIDPlatform are the second
	// key pair the boot keys alone are wrapped and signed under, and the second
	// Entra identity that reaches it.
	kekKeyPlatform, kekSigningKeyPlatform, clientIDPlatform *string
	// kekKeyPrevious, kekSigningKeyPrevious and clientIDPrevious are the key
	// pair an install used before the one kekKey names, read-only, for the
	// rows still sealed under it until `wardynd -rewrap` moves them.
	kekKeyPrevious, kekSigningKeyPrevious, clientIDPrevious *string
}

func registerAzureFlags() azureFlags {
	return azureFlags{
		vaultURL:           flagEnv("azure-kv-url", "WARDYN_AZURE_KV_URL", "", "Azure Key Vault base URL for the azurekv secret store (https://<vault>.vault.azure.net). Empty = no Key Vault client"),
		auth:               flagEnv("azure-auth", "WARDYN_AZURE_AUTH", azurekv.AuthWorkloadIdentity, `how wardynd gets its Entra token: "workload-identity" (a federated projected token) or "managed-identity" (a VM's instance metadata service)`),
		tenantID:           flagEnv("azure-tenant-id", "WARDYN_AZURE_TENANT_ID", "", "Entra tenant id (workload identity)"),
		clientID:           flagEnv("azure-client-id", "WARDYN_AZURE_CLIENT_ID", "", "client id of the app registration or user-assigned identity wardynd runs as"),
		federatedTokenFile: flagEnv("azure-federated-token-file", "WARDYN_AZURE_FEDERATED_TOKEN_FILE", os.Getenv("AZURE_FEDERATED_TOKEN_FILE"), "path of the projected token exchanged for an Entra token; default: AZURE_FEDERATED_TOKEN_FILE, which the workload identity webhook sets. Re-read at every exchange"),
		authorityHost:      flagEnv("azure-authority-host", "WARDYN_AZURE_AUTHORITY_HOST", "https://login.microsoftonline.com", "Entra authority host. The Key Vault client always asks for the public cloud's vault.azure.net resource, so this does not make a sovereign-cloud vault work"),
		prefix:             flagEnv("azure-kv-prefix", "WARDYN_AZURE_KV_PREFIX", "wardyn", "prefix of every secret name this install writes (the chart sets the release namespace)"),
		maxVersions:        flagIntEnv("azure-kv-max-versions", "WARDYN_AZURE_KV_MAX_VERSIONS", 100, "versions a secret holds before the next write starts a new name and deletes the old one"),
		purge:              flagEnv("azure-kv-purge", "WARDYN_AZURE_KV_PURGE", azurekv.PurgeAuto, `"auto": purge a deleted secret when the vault allows it; "never": leave it soft-deleted for the vault's retention`),
		kekKey:             flagEnv("azure-kek-key", "WARDYN_AZURE_KEK_KEY", "", "versionless id (https://<vault>.vault.azure.net/keys/<name>, or a Managed HSM https://<hsm>.managedhsm.azure.net/keys/<name>) of the Key Vault RSA 3072/4096 key, or the opt-in oct-HSM AES-256 key (not live-qualified by the project; the operator qualifies it), key_ops wrapKey and unwrapKey only, not exportable, that wraps data keys with WARDYN_KEK=azurekv; set with WARDYN_KEK=local it only reads the rows sealed under it, for `wardynd -rewrap` back to the local key"),
		kekSigningKey:      flagEnv("azure-kek-signing-key", "WARDYN_AZURE_KEK_SIGNING_KEY", "", "versionless id of the EC P-256 key (ES256 only), sign and verify only, in the same vault, that signs every wrap WARDYN_AZURE_KEK_KEY makes; set together with it"),

		kekKeyPlatform:        flagEnv("azure-kek-key-platform", "WARDYN_AZURE_KEK_KEY_PLATFORM", "", "versionless id of a second RSA 3072/4096 Key Vault key (wrapKey and unwrapKey only; an oct-HSM key is not refused here, but no previous-key move or qualification covers the platform pair) that wraps wardynd's own signing, session and SSH host keys, reached as WARDYN_AZURE_CLIENT_ID_PLATFORM; WARDYN_AZURE_KEK_KEY then wraps only the credentials. Set together with WARDYN_AZURE_KEK_SIGNING_KEY_PLATFORM; needs WARDYN_KEK=azurekv and WARDYN_AZURE_CLIENT_ID_PLATFORM; `wardynd -rewrap -rewrap-adopt-boot-keys` moves the boot keys onto it, once; `-rewrap -rewrap-retire-platform-key` moves them back off. Empty = one key pair for both. See docs/operations/secrets-and-keys.md"),
		kekSigningKeyPlatform: flagEnv("azure-kek-signing-key-platform", "WARDYN_AZURE_KEK_SIGNING_KEY_PLATFORM", "", "versionless id of the EC P-256 key (ES256 only; an oct key is refused; sign and verify only), in the same vault as WARDYN_AZURE_KEK_KEY_PLATFORM, that signs every wrap that key makes; set together with it"),
		kekKeyPrevious:        flagEnv("azure-kek-key-previous", "WARDYN_AZURE_KEK_KEY_PREVIOUS", "", "versionless id of the Key Vault or Managed HSM key (RSA, or oct-HSM) that WARDYN_AZURE_KEK_KEY replaced, read-only: rows sealed under it stay readable and `wardynd -rewrap` moves them onto WARDYN_AZURE_KEK_KEY. Set together with WARDYN_AZURE_KEK_SIGNING_KEY_PREVIOUS; needs WARDYN_AZURE_KEK_KEY, which it differs from. A Managed HSM key asks Entra for the Managed HSM audience. Not live-qualified by the project; the operator qualifies it (docs/operations/secrets-and-keys.md)"),
		kekSigningKeyPrevious: flagEnv("azure-kek-signing-key-previous", "WARDYN_AZURE_KEK_SIGNING_KEY_PREVIOUS", "", "versionless id of the signing key that signed the wraps WARDYN_AZURE_KEK_KEY_PREVIOUS made, in the same vault or Managed HSM; set together with it"),
		clientIDPrevious:      flagEnv("azure-client-id-previous", "WARDYN_AZURE_CLIENT_ID_PREVIOUS", "", "client id of the Entra identity that reaches WARDYN_AZURE_KEK_KEY_PREVIOUS; empty = WARDYN_AZURE_CLIENT_ID"),
		clientIDPlatform:      flagEnv("azure-client-id-platform", "WARDYN_AZURE_CLIENT_ID_PLATFORM", "", "client id of the second Entra identity (app registration or user-assigned identity) wardynd reaches WARDYN_AZURE_KEK_KEY_PLATFORM as; it must differ from WARDYN_AZURE_CLIENT_ID and hold no role on the credential keys"),
	}
}

// KEK providers (WARDYN_KEK).
const (
	kekLocal   = "local"
	kekTransit = "transit"
	kekAzure   = "azurekv"
	kekAWS     = "awskms"
)

// buildKEK returns the configured key service, or nil, and whether it wraps
// new rows. WARDYN_KEK=transit writes under the Vault Transit key,
// WARDYN_KEK=azurekv under the Key Vault keys and WARDYN_KEK=awskms under the
// AWS KMS key; with WARDYN_KEK=local a named key service is built read-only, so
// the rows sealed under it stay readable while `wardynd -rewrap` moves them
// back. One key service at a time: a move between two goes through the local
// key. The key is proven at boot (vaultkv.NewTransit, azurekv.NewKEK,
// awskms.NewKEK): a key service that cannot be reached, or that does not bind a
// wrap to its row, fails boot (design K6).
func buildKEK(ctx context.Context, v vaultFlags, az azureFlags, trustedCAFile string) (kek.KEK, bool, error) {
	sel := strings.TrimSpace(*v.kek)
	key := strings.TrimSpace(*v.transitKey)
	azKey, azSig := strings.TrimSpace(*az.kekKey), strings.TrimSpace(*az.kekSigningKey)
	azureNamed := azKey != "" || azSig != ""
	awsKey := strings.TrimSpace(*v.awsKMSKey)
	if err := checkKEKServices(sel, key, awsKey, azKey, azSig, v, az); err != nil {
		return nil, false, err
	}
	switch sel {
	case "", kekLocal:
		if azureNamed {
			return buildAzureKEK(ctx, v, az, trustedCAFile, false)
		}
		if awsKey != "" {
			return buildAWSKEK(ctx, v, awsKey, trustedCAFile, false)
		}
		if key == "" {
			return nil, false, nil
		}
	case kekTransit:
		if key == "" {
			return nil, false, fmt.Errorf("refusing to start: WARDYN_KEK=transit needs WARDYN_VAULT_TRANSIT_KEY")
		}
	case kekAzure:
		return buildAzureKEK(ctx, v, az, trustedCAFile, true)
	case kekAWS:
		return buildAWSKEK(ctx, v, awsKey, trustedCAFile, true)
	default:
		return nil, false, fmt.Errorf("refusing to start: WARDYN_KEK is %q; want %q, %q, %q or %q", sel, kekLocal, kekTransit, kekAzure, kekAWS)
	}
	if strings.TrimSpace(*v.addr) == "" {
		return nil, false, fmt.Errorf("refusing to start: WARDYN_VAULT_TRANSIT_KEY is set but WARDYN_VAULT_ADDR is not")
	}
	t, err := vaultkv.NewTransit(ctx, vaultConfig(v, trustedCAFile), strings.TrimSpace(*v.transitMount), key)
	if err != nil {
		return nil, false, fmt.Errorf("refusing to start: %w", err)
	}
	return t, sel == kekTransit, nil
}

// checkKEKServices refuses the settings that name more than one key service, or
// a key service with a part it lacks: both Key Vault keys or neither, the key
// WARDYN_KEK selects, and no Transit or Key Vault key (or platform key) beside
// an AWS KMS key. AWS KMS has no platform key yet.
func checkKEKServices(sel, transitKey, awsKey, azKey, azSig string, v vaultFlags, az azureFlags) error {
	azureNamed := azKey != "" || azSig != ""
	transitPlatform := strings.TrimSpace(*v.transitKeyPlatform) != ""
	switch {
	case azureNamed && (transitKey != "" || transitPlatform):
		return fmt.Errorf("refusing to start: WARDYN_AZURE_KEK_KEY and WARDYN_VAULT_TRANSIT_KEY (or WARDYN_VAULT_TRANSIT_KEY_PLATFORM) both name a key service; configure one — a move between Transit and Key Vault goes through the local key (docs/operations/secrets-and-keys.md)")
	case sel == kekAzure && (azKey == "" || azSig == ""):
		return fmt.Errorf("refusing to start: WARDYN_KEK=azurekv needs WARDYN_AZURE_KEK_KEY and WARDYN_AZURE_KEK_SIGNING_KEY")
	case azureNamed && (azKey == "" || azSig == ""):
		return fmt.Errorf("refusing to start: WARDYN_AZURE_KEK_KEY and WARDYN_AZURE_KEK_SIGNING_KEY are set together or not at all")
	case sel == kekAWS && awsKey == "":
		return fmt.Errorf("refusing to start: WARDYN_KEK=awskms needs WARDYN_AWS_KMS_KEY")
	case awsKey != "" && (transitPlatform || azurePlatformNamed(az)):
		return fmt.Errorf("refusing to start: WARDYN_AWS_KMS_KEY with a platform key (WARDYN_VAULT_TRANSIT_KEY_PLATFORM or WARDYN_AZURE_KEK_KEY_PLATFORM): an AWS KMS platform key is not supported yet, so the boot keys stay under the one AWS KMS key; unset the platform key (docs/operations/secrets-and-keys.md)")
	case awsKey != "" && (transitKey != "" || azureNamed):
		return fmt.Errorf("refusing to start: WARDYN_AWS_KMS_KEY and a Vault Transit or Key Vault key (WARDYN_VAULT_TRANSIT_KEY, WARDYN_AZURE_KEK_KEY) both name a key service; configure one — a move between key services goes through the local key (docs/operations/secrets-and-keys.md)")
	}
	return nil
}

// buildAWSKEK builds the AWS KMS KEK. It needs no other setting: the region is
// the key ARN's, and the identity comes from the AWS SDK's default chain.
func buildAWSKEK(ctx context.Context, v vaultFlags, key, trustedCAFile string, writes bool) (kek.KEK, bool, error) {
	k, err := awskms.NewKEK(ctx, awskms.Config{KeyARN: key, Timeout: *v.timeout, CACertFile: strings.TrimSpace(trustedCAFile)})
	if err != nil {
		return nil, false, fmt.Errorf("refusing to start: %w", err)
	}
	return k, writes, nil
}

// buildAzureKEK builds the Key Vault KEK over the store's identity settings.
// It needs no WARDYN_AZURE_KV_URL: the vault is the one the keys name.
func buildAzureKEK(ctx context.Context, v vaultFlags, az azureFlags, trustedCAFile string, writes bool) (kek.KEK, bool, error) {
	k, err := newAzureKEK(ctx, v, az, trustedCAFile, azurekv.KEKConfig{
		Key: strings.TrimSpace(*az.kekKey), SigningKey: strings.TrimSpace(*az.kekSigningKey), ClientID: strings.TrimSpace(*az.clientID),
	})
	return k, writes, err
}

// newAzureKEK completes cfg's keys and client id with the shared identity
// settings and builds the KEK, which proves its keys at boot.
func newAzureKEK(ctx context.Context, v vaultFlags, az azureFlags, trustedCAFile string, cfg azurekv.KEKConfig) (kek.KEK, error) {
	cfg.Auth, cfg.TenantID = strings.TrimSpace(*az.auth), strings.TrimSpace(*az.tenantID)
	cfg.FederatedTokenFile, cfg.AuthorityHost = strings.TrimSpace(*az.federatedTokenFile), strings.TrimSpace(*az.authorityHost)
	cfg.CACertFile, cfg.Timeout = strings.TrimSpace(trustedCAFile), *v.timeout
	k, err := azurekv.NewKEK(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("refusing to start: %w", err)
	}
	return k, nil
}

// buildPlatformKEK returns the key service the boot keys alone are wrapped
// under, or nil when none is named: the Transit key
// WARDYN_VAULT_TRANSIT_KEY_PLATFORM, reached as WARDYN_VAULT_ROLE_PLATFORM, or
// the Key Vault pair WARDYN_AZURE_KEK_KEY_PLATFORM and
// WARDYN_AZURE_KEK_SIGNING_KEY_PLATFORM, reached as
// WARDYN_AZURE_CLIENT_ID_PLATFORM. A token that reaches the credential key
// never reaches it. Like buildKEK it is proven at boot.
//
// retire is `wardynd -rewrap-retire-platform-key` alone: the key is built to be
// read, for the boot keys still under it, so it does not need WARDYN_KEK to
// select its service (the boot keys may be moving back to the local key). A
// normal start and a plain -rewrap never pass it.
func buildPlatformKEK(ctx context.Context, v vaultFlags, az azureFlags, trustedCAFile string, retire bool) (kek.KEK, error) {
	if azurePlatformNamed(az) {
		if strings.TrimSpace(*v.transitKeyPlatform) != "" {
			return nil, fmt.Errorf("refusing to start: WARDYN_VAULT_TRANSIT_KEY_PLATFORM and WARDYN_AZURE_KEK_KEY_PLATFORM both name a platform key; configure one — a move between Transit and Key Vault goes through the local key (docs/operations/secrets-and-keys.md)")
		}
		return buildAzurePlatformKEK(ctx, v, az, trustedCAFile, retire)
	}
	key := strings.TrimSpace(*v.transitKeyPlatform)
	if key == "" {
		return nil, nil
	}
	if sel := strings.TrimSpace(*v.kek); sel != kekTransit && !retire {
		return nil, fmt.Errorf("refusing to start: WARDYN_VAULT_TRANSIT_KEY_PLATFORM needs WARDYN_KEK=transit")
	}
	if strings.TrimSpace(*v.addr) == "" {
		return nil, fmt.Errorf("refusing to start: WARDYN_VAULT_TRANSIT_KEY_PLATFORM is set but WARDYN_VAULT_ADDR is not")
	}
	if strings.TrimSpace(*v.rolePlatform) == "" {
		return nil, fmt.Errorf("refusing to start: WARDYN_VAULT_TRANSIT_KEY_PLATFORM needs WARDYN_VAULT_ROLE_PLATFORM")
	}
	// A token-file login ignores the role: the platform key would be reached
	// with the credential token, which separates nothing.
	if strings.TrimSpace(*v.auth) != vaultkv.AuthKubernetes {
		return nil, fmt.Errorf("refusing to start: WARDYN_VAULT_TRANSIT_KEY_PLATFORM needs WARDYN_VAULT_AUTH=%s", vaultkv.AuthKubernetes)
	}
	if strings.TrimSpace(*v.rolePlatform) == strings.TrimSpace(*v.role) {
		return nil, fmt.Errorf("refusing to start: WARDYN_VAULT_ROLE_PLATFORM is the same role as WARDYN_VAULT_ROLE, which separates nothing; name the second role")
	}
	if key == strings.TrimSpace(*v.transitKey) {
		return nil, fmt.Errorf("refusing to start: WARDYN_VAULT_TRANSIT_KEY_PLATFORM is the same key as WARDYN_VAULT_TRANSIT_KEY, which separates nothing; name a second key")
	}
	cfg := vaultConfig(v, trustedCAFile)
	cfg.Role, cfg.RolePlatform = cfg.RolePlatform, ""
	t, err := vaultkv.NewPlatformTransit(ctx, cfg, strings.TrimSpace(*v.transitMount), key)
	if err != nil {
		return nil, fmt.Errorf("refusing to start: %w", err)
	}
	return t, nil
}

// azurePlatformNamed reports whether any Key Vault platform setting is set.
func azurePlatformNamed(az azureFlags) bool {
	return strings.TrimSpace(*az.kekKeyPlatform) != "" || strings.TrimSpace(*az.kekSigningKeyPlatform) != "" || strings.TrimSpace(*az.clientIDPlatform) != ""
}

// azurePreviousNamed reports whether any previous-key setting is set.
func azurePreviousNamed(az azureFlags) bool {
	return strings.TrimSpace(*az.kekKeyPrevious) != "" || strings.TrimSpace(*az.kekSigningKeyPrevious) != "" || strings.TrimSpace(*az.clientIDPrevious) != ""
}

// buildPreviousKEKs builds the read-only previous key pair, or nil when none is
// named: the pair WARDYN_AZURE_KEK_KEY replaced, whose rows stay readable until
// `wardynd -rewrap` moves them. It must name both keys, sit beside a current
// pair, and be another pair than it; each key is proven at boot like the
// current one, under its own audience (Key Vault or Managed HSM, by host).
func buildPreviousKEKs(ctx context.Context, v vaultFlags, az azureFlags, trustedCAFile string) ([]kek.KEK, error) {
	if !azurePreviousNamed(az) {
		return nil, nil
	}
	const keySetting, sigSetting = "WARDYN_AZURE_KEK_KEY_PREVIOUS", "WARDYN_AZURE_KEK_SIGNING_KEY_PREVIOUS"
	key, sig := strings.TrimSpace(*az.kekKeyPrevious), strings.TrimSpace(*az.kekSigningKeyPrevious)
	cur, curSig := strings.TrimSpace(*az.kekKey), strings.TrimSpace(*az.kekSigningKey)
	switch {
	case key == "" || sig == "":
		return nil, fmt.Errorf("refusing to start: %s and %s are set together or not at all", keySetting, sigSetting)
	case cur == "" || curSig == "":
		return nil, fmt.Errorf("refusing to start: %s needs WARDYN_AZURE_KEK_KEY and WARDYN_AZURE_KEK_SIGNING_KEY, the pair that replaced it", keySetting)
	}
	same, err := previousIsCurrent(keySetting, key, sigSetting, sig, cur, curSig)
	if err != nil {
		return nil, fmt.Errorf("refusing to start: %w", err)
	}
	if same {
		return nil, fmt.Errorf("refusing to start: %s and %s name the current pair; the previous pair is the one WARDYN_AZURE_KEK_KEY replaced", keySetting, sigSetting)
	}
	client := strings.TrimSpace(*az.clientIDPrevious)
	if client == "" {
		client = strings.TrimSpace(*az.clientID)
	}
	k, err := newAzureKEK(ctx, v, az, trustedCAFile, azurekv.KEKConfig{
		Key: key, SigningKey: sig, ClientID: client, KeySetting: keySetting, SigningKeySetting: sigSetting, ReadOnly: true,
	})
	if err != nil {
		return nil, err
	}
	return []kek.KEK{k}, nil
}

// previousIsCurrent reports whether the previous pair is the current one by the
// ids their rows carry (azurekv.PairID), not by key identity: a vault URL that
// spells out the default port and one that does not name one vault but seal
// rows under different ids, and the previous pair is how rows under the old
// spelling stay readable until `wardynd -rewrap` moves them.
func previousIsCurrent(keySetting, key, sigSetting, sig, cur, curSig string) (bool, error) {
	prev, err := azurekv.PairID(keySetting, key, sigSetting, sig)
	if err != nil {
		return false, err
	}
	now, err := azurekv.PairID("WARDYN_AZURE_KEK_KEY", cur, "WARDYN_AZURE_KEK_SIGNING_KEY", curSig)
	if err != nil {
		return false, err
	}
	return prev == now, nil
}

// buildAzurePlatformKEK is buildPlatformKEK's Key Vault arm. The split only
// separates anything when the second pair and the second identity are not the
// first's, so equality is refused here, on the normalised identity: Key Vault
// treats key names and hosts case-insensitively, and a client id is a GUID.
func buildAzurePlatformKEK(ctx context.Context, v vaultFlags, az azureFlags, trustedCAFile string, retire bool) (kek.KEK, error) {
	const keySetting, sigSetting, clientSetting = "WARDYN_AZURE_KEK_KEY_PLATFORM", "WARDYN_AZURE_KEK_SIGNING_KEY_PLATFORM", "WARDYN_AZURE_CLIENT_ID_PLATFORM"
	key, sig, client := strings.TrimSpace(*az.kekKeyPlatform), strings.TrimSpace(*az.kekSigningKeyPlatform), strings.TrimSpace(*az.clientIDPlatform)
	switch {
	case key == "" || sig == "":
		return nil, fmt.Errorf("refusing to start: %s and %s are set together or not at all", keySetting, sigSetting)
	case client == "":
		return nil, fmt.Errorf("refusing to start: %s and %s need %s, the second Entra identity that reaches them", keySetting, sigSetting, clientSetting)
	case strings.TrimSpace(*v.kek) != kekAzure && !retire:
		return nil, fmt.Errorf("refusing to start: %s needs WARDYN_KEK=azurekv", keySetting)
	}
	for _, c := range []struct{ setting, platform, credSetting, cred string }{
		{keySetting, key, "WARDYN_AZURE_KEK_KEY", strings.TrimSpace(*az.kekKey)},
		{sigSetting, sig, "WARDYN_AZURE_KEK_SIGNING_KEY", strings.TrimSpace(*az.kekSigningKey)},
	} {
		p, err := azurekv.KeyIdentity(c.setting, c.platform)
		if err != nil {
			return nil, fmt.Errorf("refusing to start: %w", err)
		}
		if c.cred == "" {
			continue
		}
		cr, err := azurekv.KeyIdentity(c.credSetting, c.cred)
		if err != nil {
			return nil, fmt.Errorf("refusing to start: %w", err)
		}
		if p == cr {
			return nil, fmt.Errorf("refusing to start: %s is the same key as %s, which separates nothing; name a second key", c.setting, c.credSetting)
		}
	}
	if strings.EqualFold(client, strings.TrimSpace(*az.clientID)) {
		return nil, fmt.Errorf("refusing to start: %s is the same identity as WARDYN_AZURE_CLIENT_ID, which separates nothing; name the second identity", clientSetting)
	}
	return newAzureKEK(ctx, v, az, trustedCAFile, azurekv.KEKConfig{
		Key: key, SigningKey: sig, ClientID: client, KeySetting: keySetting, SigningKeySetting: sigSetting,
	})
}

// vaultConfig is the Vault client configuration both the KV store and the
// Transit KEK use.
func vaultConfig(v vaultFlags, trustedCAFile string) vaultkv.Config {
	ca := strings.TrimSpace(*v.caCertFile)
	if ca == "" {
		ca = strings.TrimSpace(trustedCAFile)
	}
	return vaultkv.Config{
		Addr: strings.TrimSpace(*v.addr), Namespace: strings.TrimSpace(*v.namespace),
		Auth: strings.TrimSpace(*v.auth), AuthMount: strings.TrimSpace(*v.authMount), Role: strings.TrimSpace(*v.role),
		RolePlatform: strings.TrimSpace(*v.rolePlatform),
		K8sTokenFile: strings.TrimSpace(*v.k8sTokenFile), TokenFile: strings.TrimSpace(*v.tokenFile), CACertFile: ca,
		Mount: strings.TrimSpace(*v.kvMount), Prefix: strings.TrimSpace(*v.kvPrefix),
		MaxVersions: *v.maxVersions, Timeout: *v.timeout,
	}
}

// buildExternalStore returns the configured external store client, or nil
// when none is configured. Its token is kept alive for the life of ctx. A
// client that cannot log in fails boot (design K11). At most one external
// store is configured: a pointer row names one, and a migration between two
// goes through local.
func buildExternalStore(ctx context.Context, v vaultFlags, az azureFlags, trustedCAFile string) (secretstore.External, error) {
	addr := strings.TrimSpace(*v.addr)
	kvURL := strings.TrimSpace(*az.vaultURL)
	switch {
	case addr != "" && kvURL != "":
		return nil, fmt.Errorf("refusing to start: both WARDYN_VAULT_ADDR and WARDYN_AZURE_KV_URL are set; configure one external secret store")
	case kvURL != "":
		s, err := azurekv.New(ctx, azurekv.Config{
			VaultURL: kvURL, Auth: strings.TrimSpace(*az.auth), TenantID: strings.TrimSpace(*az.tenantID),
			ClientID: strings.TrimSpace(*az.clientID), FederatedTokenFile: strings.TrimSpace(*az.federatedTokenFile),
			AuthorityHost: strings.TrimSpace(*az.authorityHost), CACertFile: strings.TrimSpace(trustedCAFile),
			Prefix: strings.TrimSpace(*az.prefix), MaxVersions: *az.maxVersions, Purge: strings.TrimSpace(*az.purge),
			Timeout: *v.timeout,
		})
		if err != nil {
			return nil, fmt.Errorf("refusing to start: %w", err)
		}
		return s, nil
	case addr == "":
		return nil, nil
	}
	s, err := vaultkv.New(ctx, vaultConfig(v, trustedCAFile))
	if err != nil {
		return nil, fmt.Errorf("refusing to start: %w", err)
	}
	return s, nil
}

// storesExternally describes the external store every write goes to, or ""
// in local mode (the STORE_EXTERNAL setup row). The audited store forwards it.
func storesExternally(s secretstore.Store) string {
	if d, ok := s.(interface{ StoresExternally() string }); ok {
		return d.StoresExternally()
	}
	return ""
}

// keyService describes the key service that wraps every write ("Vault
// Transit at vault.example:8200", "Key Vault myvault"), or "" when the local key does (the
// kek_service setup row). The audited store forwards it.
func keyService(s secretstore.Store) string {
	if d, ok := s.(interface{ KeyService() string }); ok {
		return d.KeyService()
	}
	return ""
}

// keyServiceStaticKey reports whether the key service wrapping every write is
// reached with a long-lived credential (the kek_service_static_key setup row).
func keyServiceStaticKey(s secretstore.Store) bool {
	if d, ok := s.(interface{ KeyServiceStaticKey() bool }); ok {
		return d.KeyServiceStaticKey()
	}
	return false
}

// keyServiceNodeRole reports whether the key service wrapping every write is
// reached with the node's instance role (the same setup row).
func keyServiceNodeRole(s secretstore.Store) bool {
	if d, ok := s.(interface{ KeyServiceNodeRole() bool }); ok {
		return d.KeyServiceNodeRole()
	}
	return false
}

// secretsDurable reports whether stored secrets survive a restart: a supplied
// age key, store mode or a key service, where no local key holds anything.
func secretsDurable(ageKey string, s secretstore.Store) bool {
	return strings.TrimSpace(ageKey) != "" || storesExternally(s) != "" || keyService(s) != ""
}
