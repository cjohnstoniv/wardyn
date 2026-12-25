// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Package azurekv is the Azure Key Vault Secrets external store
// (credential-storage design §2.3a.3): in store mode each credential's value
// lives in the organisation's Key Vault, and the Postgres row is a pointer to
// it. Wardyn does no at-rest cryptography for such a row, and needs no Azure
// SDK: the Entra token exchange and the Key Vault REST calls are plain HTTP.
//
// Key Vault names hold only [0-9a-zA-Z-], so a secret's name is a hash of its
// row, one name per (owner, name) and generation, and a replace is a new
// VERSION of it:
//
//	stem = <prefix>-<kind>-<hex(SHA-256(enc(owner, name)))[:32]>   derived from the row
//	name = <stem>-g<gen>        gen: base36 of max(ms<<20 | r, previous gen + 1): ms the Unix millisecond, r 20 random bits
//	ref  = <vault-host>/<name>#<n>@<version>   n: versions the name held after the write; version: the one it wrote
//
// The row records the exact version a save wrote, and a read fetches that
// version, never the newest (a ref without "@<version>", saved by an earlier
// release, reads the newest). A save appends to the generation its row is
// pinned to; any other save starts a new generation, which no reader reads
// until the row names it. Key Vault cannot delete a previous version, so once
// the row is written the versions a save replaced are disabled, and once the
// name holds WARDYN_AZURE_KV_MAX_VERSIONS versions (the vault's own count; the
// row's n is only a record) the next save starts a new generation and the old
// one is deleted. The binding that replaces local mode's associated data is
// the pair vaultkv uses: the stem is DERIVED from the row and a row naming any
// other is refused; then the value's tags must name the same owner and name.
package azurekv

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/secretstore/httpkv"
)

// Name is the registered store name and the kek_id prefix.
const Name = "azurekv"

// Purge modes (WARDYN_AZURE_KV_PURGE).
const (
	PurgeAuto  = "auto"
	PurgeNever = "never"
)

// maxValue is the largest value Put accepts: 18 KiB of bytes is 24 KiB of
// base64, under Key Vault's 25 KB value limit.
const maxValue = 18 * 1024

// contentType marks a value Wardyn wrote: the base64 of the bytes.
const contentType = "application/octet-stream;base64"

// The tags that bind a value to its row. tagWrite is not part of the binding:
// it names the one write that made a version (see resolveUnconfirmed).
const (
	tagOwner  = "wardyn-owner"
	tagName   = "wardyn-name"
	tagKind   = "wardyn-kind"
	tagFormat = "wardyn-format"
	tagWrite  = "wardyn-write"
)

// Config is the store's configuration (docs/ENV.md, WARDYN_AZURE_*).
type Config struct {
	// VaultURL is the vault's base URL, https://<vault>.vault.azure.net.
	VaultURL string
	// Auth is AuthWorkloadIdentity (TenantID, ClientID, FederatedTokenFile,
	// AuthorityHost) or AuthManagedIdentity (ClientID optional: a
	// user-assigned identity).
	Auth, TenantID, ClientID, FederatedTokenFile, AuthorityHost string
	// CACertFile is added to the system roots for this client only.
	CACertFile string
	// Prefix starts every secret name this install writes.
	Prefix string
	// MaxVersions is how many versions a generation holds before the next Put
	// starts a new one.
	MaxVersions int
	// Purge is PurgeAuto (purge after a delete, when the vault allows it) or
	// PurgeNever.
	Purge string
	// Timeout bounds each HTTP call.
	Timeout time.Duration
	// hsm asks for Managed HSM's audience whatever the host is: a test's
	// loopback fake has no *.managedhsm.azure.net name.
	hsm bool
}

// Store is the Key Vault implementation of secretstore.External.
type Store struct {
	c *client
	// vault is the canonical identity of the vault (vaultIdentity): the host a
	// new ref names it by.
	vault       string
	prefix      string
	ours        *regexp.Regexp // a secret name this install derives
	maxVersions int
	purge       bool
	now         func() time.Time
	// rand gives the random low bits of a new generation (crypto/rand).
	rand func() uint32
	// pollEvery spaces the checks for a soft delete to finish before a purge.
	pollEvery time.Duration
}

var (
	_ secretstore.External  = (*Store)(nil)
	_ secretstore.Versioned = (*Store)(nil)
)

var prefixRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// New validates cfg and fetches a first token. A store that cannot get one
// refuses to be built, so boot fails closed.
func New(ctx context.Context, cfg Config) (*Store, error) {
	s, err := build(cfg)
	if err != nil {
		return nil, err
	}
	if _, err := s.c.accessToken(ctx); err != nil {
		return nil, fmt.Errorf("key vault %s: %w", s.c.host, err)
	}
	return s, nil
}

func build(cfg Config) (*Store, error) {
	prefix := strings.ToLower(cfg.Prefix)
	if !prefixRE.MatchString(prefix) {
		return nil, fmt.Errorf("WARDYN_AZURE_KV_PREFIX %q must be 1-63 letters, digits and inner \"-\"", cfg.Prefix)
	}
	if cfg.MaxVersions < 1 || cfg.MaxVersions > 500 {
		return nil, fmt.Errorf("WARDYN_AZURE_KV_MAX_VERSIONS must be 1-500 (Key Vault cannot back up a secret with more than 500 versions)")
	}
	if cfg.Purge != PurgeAuto && cfg.Purge != PurgeNever {
		return nil, fmt.Errorf("WARDYN_AZURE_KV_PURGE %q is not %q or %q", cfg.Purge, PurgeAuto, PurgeNever)
	}
	c, err := newClient(cfg)
	if err != nil {
		return nil, err
	}
	ours := regexp.MustCompile(`^` + regexp.QuoteMeta(prefix) + `-(platform|operator|people)-[0-9a-f]{32}-g[0-9a-z]+$`)
	return &Store{c: c, vault: vaultIdentity(c.base), prefix: prefix, ours: ours, maxVersions: cfg.MaxVersions, purge: cfg.Purge == PurgeAuto, now: time.Now, rand: randBits, pollEvery: time.Second}, nil
}

// randBits is 32 bits from crypto/rand.
func randBits() uint32 {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return binary.BigEndian.Uint32(b[:])
}

// Name implements secretstore.External.
func (s *Store) Name() string { return Name }

// Describe implements secretstore.External: "Key Vault <vault>".
func (s *Store) Describe() string {
	vault, _, _ := strings.Cut(s.c.base.Hostname(), ".")
	return "Key Vault " + vault
}

// enc is the injective field encoding the envelope uses: for each field, its
// uint32 big-endian length, then its bytes.
func enc(fields ...string) []byte {
	var b []byte
	for _, f := range fields {
		b = binary.BigEndian.AppendUint32(b, uint32(len(f)))
		b = append(b, f...)
	}
	return b
}

// stem is the name stem DERIVED from the row. It is the only way this store
// ever computes where a value lives.
func (s *Store) stem(owner, name string) string {
	h := sha256.Sum256(enc(owner, name))
	return s.prefix + "-" + secretstore.Kind(owner, name) + "-" + hex.EncodeToString(h[:16])
}

func (s *Store) secretName(owner, name string, gen int64) string {
	return s.stem(owner, name) + "-g" + strconv.FormatInt(gen, 36)
}

func (s *Store) ref(secretName string, n int) string {
	return s.vault + "/" + secretName + "#" + strconv.Itoa(n)
}

// vaultIdentity is the one spelling of a vault's host: lowercase, with the
// scheme's default port left out. "v.vault.azure.net" and "v.vault.azure.net:443"
// name one vault, and any other port names another.
func vaultIdentity(u *url.URL) string {
	host := strings.ToLower(u.Hostname())
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	def := "443"
	if u.Scheme == "http" {
		def = "80"
	}
	if p := httpkv.EffectivePort(u); p != def {
		host += ":" + p
	}
	return host
}

// sameVault reports whether host, as a recorded ref spells it, names this
// vault. A ref written with the default port spelled out stays valid.
func (s *Store) sameVault(host string) bool {
	if host == "" || host != strings.ToLower(host) || strings.HasSuffix(host, ":") {
		return false
	}
	u, err := url.Parse(s.c.base.Scheme + "://" + host)
	return err == nil && u.Host == host && vaultIdentity(u) == s.vault
}

// keepSpelling is ref with its vault host spelled as in prev when both name
// the same object, so a save that keeps a row's secret does not change how the
// row's pointer spells the vault: the row store tells a moved pointer from a
// kept one by comparing the text.
func (s *Store) keepSpelling(ref, prev string) string {
	ph, prest, ok := strings.Cut(prev, "/")
	_, rrest, ok2 := strings.Cut(ref, "/")
	if !ok || !ok2 || !s.sameVault(ph) || secretstore.RefObject(prest) != secretstore.RefObject(rrest) {
		return ref
	}
	return ph + "/" + rrest
}

// parse checks a recorded ref against the row and returns the secret name,
// generation and version count it records (design rule 16): the vault must be
// this one and the stem the one the row derives, so a pointer moved or forged
// by a database writer never selects what is read or deleted. A pinned
// version is checked too (parsePinned), and not returned.
func (s *Store) parse(owner, name, ref string) (secretName string, gen int64, n int, err error) {
	secretName, gen, n, _, err = s.parsePinned(owner, name, ref)
	return secretName, gen, n, err
}

// parsePinned is parse that also returns the pinned version, "" for a ref
// without one (saved by an earlier release). A ref that carries an "@" must
// end in exactly "#<n>@<version>", the version a Key Vault version id.
func (s *Store) parsePinned(owner, name, ref string) (secretName string, gen int64, n int, version string, err error) {
	refuse := func(why string) (string, int64, int, string, error) {
		return "", 0, 0, "", fmt.Errorf("refused: the row points to %q, which %s (a moved or forged pointer)", ref, why)
	}
	object, version := secretstore.SplitVersion(ref)
	if strings.Contains(ref, "@") && !versionRE.MatchString(version) {
		return refuse("is not in Wardyn's format")
	}
	host, rest, ok := strings.Cut(object, "/")
	if !ok || !s.sameVault(host) {
		return refuse("is not in this vault (" + s.vault + ")")
	}
	secretName, count, ok := strings.Cut(rest, "#")
	genStr, found := strings.CutPrefix(secretName, s.stem(owner, name)+"-g")
	if !ok || !found {
		return refuse("is not the name its owner and name derive")
	}
	gen, gerr := strconv.ParseInt(genStr, 36, 64)
	n, nerr := strconv.Atoi(count)
	if gerr != nil || gen <= 0 || strconv.FormatInt(gen, 36) != genStr || nerr != nil || n < 1 || strconv.Itoa(n) != count {
		return refuse("is not in Wardyn's format")
	}
	return secretName, gen, n, version, nil
}

// Ref implements secretstore.External: the secret the row's value lives in.
// The stem is DERIVED from (owner, name); only the generation comes from the
// recorded ref, and a ref naming any other stem is refused, so a forged
// pointer claims nothing.
func (s *Store) Ref(owner, name, ref string) (string, error) {
	secretName, _, _, err := s.parse(owner, name, ref)
	if err != nil {
		return "", err
	}
	return s.vault + "/" + secretName, nil
}

// binding is the tag set a value for (owner, name) carries. The operator's
// "" owner is written as no wardyn-owner tag; the kind says which.
func binding(owner, name string) map[string]string {
	m := map[string]string{tagName: name, tagKind: secretstore.Kind(owner, name), tagFormat: "v2"}
	if owner != "" {
		m[tagOwner] = owner
	}
	return m
}

// bound checks the value's own tags against the row, tag by tag (other tags
// the organisation adds are left alone).
func bound(tags map[string]string, owner, name string) error {
	want := binding(owner, name)
	for _, k := range []string{tagOwner, tagName, tagKind, tagFormat} {
		if tags[k] != want[k] {
			return fmt.Errorf("refused: the value's tag %s is %q, but this row needs %q", k, tags[k], want[k])
		}
	}
	return nil
}

type attributes struct {
	Enabled         *bool `json:"enabled,omitempty"`
	Created         int64 `json:"created,omitempty"`
	RecoverableDays int   `json:"recoverableDays,omitempty"`
}

type bundle struct {
	ID          string            `json:"id"`
	Value       string            `json:"value,omitempty"`
	ContentType string            `json:"contentType,omitempty"`
	Tags        map[string]string `json:"tags,omitempty"`
	Attributes  attributes        `json:"attributes"`
	// ScheduledPurgeDate (Unix seconds) is when the vault purges a deleted
	// secret; only the deleted-secrets list carries it.
	ScheduledPurgeDate int64 `json:"scheduledPurgeDate,omitempty"`
}

func (b bundle) enabled() bool { return b.Attributes.Enabled == nil || *b.Attributes.Enabled }

// genRandBits is how many random low bits a fresh generation carries. The
// Unix millisecond above them keeps a generation below 2^63 until 2248.
const genRandBits = 20

// newGen is a generation after old: the Unix millisecond shifted left by
// genRandBits with that many random bits below it, or old+1 when that is
// larger (a clock behind the row's own generation). It is greater than every
// generation an earlier release made from a Unix second, so a row's next name
// always sorts after its last.
func (s *Store) newGen(old int64) int64 {
	g := s.now().UnixMilli()<<genRandBits | int64(s.rand()&(1<<genRandBits-1))
	return max(g, old+1)
}

// Put implements secretstore.External: PutVersion, then Disable of the
// versions the save replaced and of any duplicate of its own write. It returns
// the pinned ref. When the disable fails, the ref comes back with an error
// wrapping ErrRowNotWritten, so a caller that follows the Put contract still
// writes the row: the version the ref pins is the one it reads.
func (s *Store) Put(ctx context.Context, owner, name, prev string, value []byte, createOnly bool) (string, error) {
	w, err := s.PutVersion(ctx, owner, name, prev, value, createOnly)
	if err != nil {
		return "", err
	}
	if err := s.Disable(ctx, owner, name, w.Ref, slices.Concat(w.Superseded, w.Extra)); err != nil {
		return w.Ref, fmt.Errorf("the new value is written to %s, but a version it replaced may still be enabled (a later save to the same Key Vault name retries it): %w: %w", w.Ref, secretstore.ErrRowNotWritten, err)
	}
	return w.Ref, nil
}

// PutVersion implements secretstore.Versioned: it writes value and returns
// the ref pinned to the exact version written, with the versions the save
// replaced (Superseded, listed before the write, so never a version a
// concurrent save wrote after it) and the duplicates a retried write left
// (Extra). It disables nothing: the caller does, once its row is written.
//
// A save appends to the generation prev names only when prev is pinned, is
// this row's own, and createOnly is not set. Every other save, and one whose
// generation holds WARDYN_AZURE_KV_MAX_VERSIONS versions, takes a new
// generation that no row names yet. A name held by a DELETED secret (a 409)
// takes another generation; Wardyn never purges it for reuse, and never
// recovers it. A write whose answer did not confirm a version is looked up by
// its marker tag (resolve); a version is pinned only when this save's own
// write made it.
func (s *Store) PutVersion(ctx context.Context, owner, name, prev string, value []byte, createOnly bool) (secretstore.Written, error) {
	if len(value) > maxValue {
		return secretstore.Written{}, fmt.Errorf("refused: the value is %d bytes; Key Vault holds at most %d", len(value), maxValue)
	}
	var gen int64
	var older []bundle // the versions the new one supersedes, listed before it
	pinned := false
	if prev != "" {
		// A prev that is not this row's own is not reused, and not touched.
		if _, g, _, v, err := s.parsePinned(owner, name, prev); err == nil {
			gen = g
			if v != "" && !createOnly {
				if older, err = s.versions(ctx, s.secretName(owner, name, g)); err != nil {
					return secretstore.Written{}, err
				}
				pinned = true
			}
		}
	}
	if !pinned || len(older) >= s.maxVersions {
		gen, older = s.newGen(gen), nil
	}
	body := map[string]any{
		"value":       base64.StdEncoding.EncodeToString(value),
		"contentType": contentType,
	}
	for attempt := 0; ; attempt++ {
		sn := s.secretName(owner, name, gen)
		marker := writeMarker()
		tags := binding(owner, name)
		tags[tagWrite] = marker
		body["tags"] = tags
		if createOnly {
			if err := s.refuseExisting(ctx, sn); err != nil {
				return secretstore.Written{}, err
			}
		}
		var set bundle
		status, retried, err := s.c.callRetried(ctx, http.MethodPut, "secrets/"+sn, body, &set)
		if err == nil {
			var v string
			if v, err = s.confirmWrite(status, set.ID, sn, older); err == nil && !set.enabled() {
				err = fmt.Errorf("key vault stored the write of %s disabled: the write is not confirmed", sn)
			}
			if err == nil {
				w := s.written(sn, prev, v, older)
				if retried {
					w.Extra = s.duplicates(ctx, owner, name, sn, marker, v)
				}
				return w, nil
			}
		}
		// The write may have landed unseen: a 2xx that did not confirm it, a
		// retried request, or a transport failure or transient answer from the
		// vault. A token failure with nothing retried never sent it.
		var tokenFailed *tokenError
		st := statusOf(err)
		if status/100 == 2 || retried || (!errors.As(err, &tokenFailed) && (st == 0 || httpkv.Transient(st))) {
			if w, found, rerr := s.resolve(ctx, owner, name, sn, marker, prev, older, err); found || rerr != nil {
				return w, rerr
			}
		}
		if st == http.StatusConflict && attempt < 3 {
			// A deleted secret holds the name: move on to another generation.
			gen, older = s.newGen(gen), nil
			continue
		}
		return secretstore.Written{}, err
	}
}

// written is the result of a save that pinned version v of sn: the ref, kept
// in prev's spelling of the vault when the object is the same, and the
// distinct enabled versions the save replaced (listed before the write, so
// never v).
func (s *Store) written(sn, prev, v string, older []bundle) secretstore.Written {
	w := secretstore.Written{Ref: s.keepSpelling(s.ref(sn, len(older)+1), prev) + "@" + v}
	for _, b := range older {
		if bv, ok := s.versionIn(b.ID, sn); ok && b.enabled() && !slices.Contains(w.Superseded, bv) {
			w.Superseded = append(w.Superseded, bv)
		}
	}
	return w
}

// duplicates are the versions of sn other than pin that the same write made:
// a confirmed write that followed a retry may have landed more than once. A
// failed listing leaves such a duplicate enabled, unread by any row.
func (s *Store) duplicates(ctx context.Context, owner, name, sn, marker, pin string) []string {
	all, err := s.versions(ctx, sn)
	if err != nil {
		return nil
	}
	var out []string
	for _, w := range s.ownWrites(all, owner, name, sn, marker) {
		if w.version != pin {
			out = append(out, w.version)
		}
	}
	return out
}

// ownWrite is one version a write made, as a listing reports it.
type ownWrite struct {
	version string
	created int64
}

// ownWrites are the distinct versions in all that one write made: an id that
// names a version of sn in this vault (versionIn), enabled, bound to the row,
// and carrying the write's marker. A version listed twice counts once.
func (s *Store) ownWrites(all []bundle, owner, name, sn, marker string) []ownWrite {
	var out []ownWrite
	for _, b := range all {
		v, ok := s.versionIn(b.ID, sn)
		if !ok || !b.enabled() || b.Tags[tagWrite] != marker || bound(b.Tags, owner, name) != nil ||
			slices.ContainsFunc(out, func(w ownWrite) bool { return w.version == v }) {
			continue
		}
		out = append(out, ownWrite{v, b.Attributes.Created})
	}
	return out
}

// resolve settles a write whose answer did not confirm a version, by listing
// sn for the versions that carry the write's marker. Found: the newest
// (created, then id) is pinned and the rest are Extra. None found: found is
// false and err nil, and the caller returns the write's own error. The listing
// fails: the outcome is unknown, and the error wraps both failures.
func (s *Store) resolve(ctx context.Context, owner, name, sn, marker, prev string, older []bundle, failed error) (w secretstore.Written, found bool, err error) {
	all, err := s.versions(ctx, sn)
	if err != nil {
		return secretstore.Written{}, false, fmt.Errorf("%w; whether the vault stored the new value is unknown, because the versions of %s could not be listed: %w", failed, sn, err)
	}
	mine := s.ownWrites(all, owner, name, sn, marker)
	if len(mine) == 0 {
		return secretstore.Written{}, false, nil
	}
	slices.SortFunc(mine, func(a, b ownWrite) int {
		return cmp.Or(cmp.Compare(b.created, a.created), strings.Compare(b.version, a.version))
	})
	w = s.written(sn, prev, mine[0].version, older)
	for _, m := range mine[1:] { // distinct, so never the pin
		w.Extra = append(w.Extra, m.version)
	}
	return w, true, nil
}

// writeMarker is a fresh random tag value that tells one write's version from
// every other version of the same secret.
func writeMarker() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// confirmWrite checks that a Set Secret answer is the vault's confirmation of
// a new version, and returns that version: a 2xx status and an id naming a
// version of secretName in this vault (versionIn) that was not listed before
// the write (older). call reports a 404 as a plain status, which a write must
// never read as success.
func (s *Store) confirmWrite(status int, id, secretName string, older []bundle) (string, error) {
	if status/100 != 2 {
		return "", fmt.Errorf("key vault answered %d to the write of %s: the write is not confirmed", status, secretName)
	}
	v, ok := s.versionIn(id, secretName)
	if !ok {
		return "", fmt.Errorf("key vault answered %d to the write of %s without an id naming that secret and a version in this vault: the write is not confirmed", status, secretName)
	}
	if slices.ContainsFunc(older, func(b bundle) bool { return s.heldVersion(b.ID, secretName, v) }) {
		return "", fmt.Errorf("key vault answered %d to the write of %s with version %s, which it held before the write: the write is not confirmed", status, secretName, v)
	}
	return v, nil
}

// heldVersion reports whether a listed id may name version v of secretName.
// It errs towards yes: an id versionIn refuses counts when v, which is
// lower-case hex, appears in it in any case, in the id as written or in its
// decoded path, so a trailing slash, upper-case hex, a trailing space, or an
// id that does not parse or is opaque still counts. A wrong yes only sends the
// save to its marker, while a wrong no would pin a version the secret held
// before the write.
func (s *Store) heldVersion(id, secretName, v string) bool {
	if bv, ok := s.versionIn(id, secretName); ok {
		return bv == v
	}
	if strings.Contains(strings.ToLower(id), v) {
		return true
	}
	u, err := url.Parse(id)
	return err == nil && strings.Contains(strings.ToLower(u.Path), v)
}

// versionIn returns the version an id names when the id is exactly this
// vault's absolute /secrets/<secretName>/<version>, spelled without escapes,
// query or fragment, and the version is a Key Vault version id. A version is
// pinned, and listed versions are read, only as this returns it, never as a raw
// suffix; heldVersion alone compares more widely, and only towards refusing.
func (s *Store) versionIn(id, secretName string) (string, bool) {
	u, err := url.Parse(id)
	if err != nil || !u.IsAbs() || !sameOrigin(s.c.base, u) || u.RawPath != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
		return "", false
	}
	seg := strings.Split(u.Path, "/")
	if len(seg) != 4 || seg[0] != "" || seg[1] != "secrets" || !strings.EqualFold(seg[2], secretName) || !versionRE.MatchString(seg[3]) {
		return "", false
	}
	return seg[3], true
}

// refuseExisting refuses a name that already holds a version: the migrator's
// guard against writing into a value it did not put there.
func (s *Store) refuseExisting(ctx context.Context, secretName string) error {
	held, err := s.versions(ctx, secretName)
	if err != nil {
		return err
	}
	if len(held) > 0 {
		return fmt.Errorf("key vault already holds %s, which this row does not point to: a Put landing concurrently (re-run), or an orphan (`wardynd -reconcile` lists it)", secretName)
	}
	return nil
}

type listPage struct {
	Value    []bundle `json:"value"`
	NextLink string   `json:"nextLink"`
}

// list reads every page of a listing from its first path. A page that shows it is not whole (a 2xx other than 200, no
// value array, or a 404 after the first page) fails the listing as unavailable, so nothing acts on part of it. A first
// page's 404 is an empty listing: the vault holds no such name. An item a whole-looking page leaves out cannot be told
// from one the vault does not hold.
func (s *Store) list(ctx context.Context, first string) ([]bundle, error) {
	var all []bundle
	for next := first; next != ""; {
		var page listPage
		status, err := s.c.call(ctx, http.MethodGet, next, nil, &page)
		if err != nil {
			return nil, err
		}
		if status == http.StatusNotFound && next == first {
			return nil, nil
		}
		if status != http.StatusOK || page.Value == nil {
			path, _, _ := strings.Cut(first, "?")
			return nil, fmt.Errorf("key vault GET /%s: an incomplete listing page (status %d, value array present: %t): %w", path, status, page.Value != nil, secretstore.ErrUnavailable)
		}
		all = append(all, page.Value...)
		next = page.NextLink
	}
	return all, nil
}

// versions lists every version of secretName once (metadata only, never a value). A version listed twice is enabled if
// either entry says so. One the vault leaves out unseen (see list) only delays the rollover and stays enabled.
func (s *Store) versions(ctx context.Context, secretName string) ([]bundle, error) {
	listed, err := s.list(ctx, "secrets/"+secretName+"/versions?maxresults=25")
	if err != nil {
		return nil, err
	}
	at := map[string]int{}
	var all []bundle
	for _, b := range listed {
		i, twice := at[b.ID]
		switch {
		case !twice:
			at[b.ID] = len(all)
			all = append(all, b)
		case b.enabled():
			all[i] = b
		}
	}
	return all, nil
}

// Disable implements secretstore.Versioned: it disables each listed version
// of the secret ref names, which must be this row's own in this vault. An id
// that is not a Key Vault version id is skipped, a version already gone (404)
// counts as done, and the failures are joined.
func (s *Store) Disable(ctx context.Context, owner, name, ref string, versions []string) error {
	sn, _, _, err := s.parse(owner, name, ref)
	if err != nil {
		return err
	}
	off := false
	body := map[string]any{"attributes": attributes{Enabled: &off}}
	var errs []error
	for _, v := range versions {
		if !versionRE.MatchString(v) {
			continue
		}
		if _, err := s.c.call(ctx, http.MethodPatch, "secrets/"+sn+"/"+v, body, nil); err != nil {
			errs = append(errs, fmt.Errorf("disable version %s of %s: %w", v, sn, err))
		}
	}
	return errors.Join(errs...)
}

// innerCode is the innererror code of a Key Vault answer (SecretDisabled,
// ForbiddenByRbac), or "".
func innerCode(err error) string {
	var ke *kvError
	if errors.As(err, &ke) {
		return ke.inner
	}
	return ""
}

// Get implements secretstore.External: the version the ref pins, or for a ref
// without one the latest version of the row's generation. It must be enabled,
// tagged for the row, and in Wardyn's format. A version deleted (404) or
// disabled (403 SecretDisabled) is ErrVersionGone, still a definitive
// refusal: the row may already name a newer one.
func (s *Store) Get(ctx context.Context, owner, name, ref string) ([]byte, error) {
	sn, _, _, v, err := s.parsePinned(owner, name, ref)
	if err != nil {
		return nil, err
	}
	var b bundle
	status, err := s.c.call(ctx, http.MethodGet, "secrets/"+sn+"/"+v, nil, &b)
	if err != nil {
		if statusOf(err) == http.StatusForbidden && innerCode(err) == "SecretDisabled" {
			return nil, fmt.Errorf("%w: %w", secretstore.ErrVersionGone, err)
		}
		return nil, err
	}
	if status == http.StatusNotFound {
		return nil, fmt.Errorf("refused: Key Vault no longer holds this credential (%s): %w", sn, secretstore.ErrVersionGone)
	}
	if got, ok := s.versionIn(b.ID, sn); v != "" && (!ok || got != v) {
		return nil, fmt.Errorf("refused: Key Vault answered a read of version %s of %s with another version", v, sn)
	}
	if err := bound(b.Tags, owner, name); err != nil {
		return nil, err
	}
	val, err := base64.StdEncoding.DecodeString(b.Value)
	if b.ContentType != contentType || err != nil {
		return nil, fmt.Errorf("refused: the value of %s is not in Wardyn's format", sn)
	}
	return val, nil
}

// Check implements secretstore.External from the version list alone: the
// version the ref pins, or for a ref without one the newest version, must be
// enabled and tagged for the row.
func (s *Store) Check(ctx context.Context, owner, name, ref string) error {
	sn, _, _, v, err := s.parsePinned(owner, name, ref)
	if err != nil {
		return err
	}
	all, err := s.versions(ctx, sn)
	if err != nil {
		return err
	}
	var latest *bundle
	for i := range all {
		switch {
		case v != "":
			if av, ok := s.versionIn(all[i].ID, sn); ok && av == v {
				latest = &all[i]
			}
		case latest == nil || all[i].Attributes.Created > latest.Attributes.Created ||
			(all[i].Attributes.Created == latest.Attributes.Created && all[i].enabled()):
			latest = &all[i]
		}
	}
	if latest == nil || !latest.enabled() {
		return fmt.Errorf("refused: Key Vault no longer holds this credential (%s)", sn)
	}
	return bound(latest.Tags, owner, name)
}

// Delete implements secretstore.External: a soft delete of the row's
// generation, then, with WARDYN_AZURE_KV_PURGE=auto, a purge. A vault that
// refuses the purge (purge protection, or a role without it) leaves the value
// soft-deleted and recoverable by the organisation; the delete still succeeds
// and says so (secretstore.ReportDelete). Under secretstore.KeepRecoverable
// (the old name a pre-0.12 credential leaves at its first save) it never
// purges, whatever the setting. The name is always one the row derives, never
// one a forged pointer supplies.
func (s *Store) Delete(ctx context.Context, owner, name, ref string) error {
	sn, _, _, err := s.parse(owner, name, ref)
	if err != nil {
		return err
	}
	var deleted bundle
	status, retried, err := s.c.callRetried(ctx, http.MethodDelete, "secrets/"+sn, nil, &deleted)
	if err != nil {
		return err
	}
	rep := secretstore.DeleteReport{Store: Name, RecoverableDays: deleted.Attributes.RecoverableDays}
	switch {
	case secretstore.KeepRecoverable(ctx):
		slog.Info("azurekv: the old name is soft-deleted and kept recoverable, never purged; the vault purges it when its retention ends",
			slog.String("secret", sn), slog.Int("recoverable_days", rep.RecoverableDays))
	case s.purge:
		// A 404 after a retry may be our own first attempt, still being
		// deleted: the purge waits for it instead of reporting nothing to purge.
		if err := s.purgeDeleted(ctx, sn, status != http.StatusNotFound || retried); err != nil {
			slog.Warn("azurekv: the credential is soft-deleted but was not purged; the organisation can recover it until the vault's retention ends",
				slog.String("secret", sn), slog.Int("recoverable_days", rep.RecoverableDays), slog.Any("err", err))
		} else {
			rep.Purged, rep.RecoverableDays = true, 0
		}
	}
	secretstore.ReportDelete(ctx, rep)
	return nil
}

// deletePolls is how many times a Delete's purge re-checks a soft delete
// still in progress.
const deletePolls = 10

// The purge after a Delete: nothing to purge is success. A soft delete
// finishes asynchronously: with pending (the caller has just deleted it) a 404
// or a 409 means "still being deleted", and it waits, up to deletePolls
// re-checks.
func (s *Store) purgeDeleted(ctx context.Context, secretName string, pending bool) error {
	for i := 0; ; i++ {
		status, err := s.c.call(ctx, http.MethodDelete, "deletedsecrets/"+secretName, nil, nil)
		switch {
		case err == nil && (status != http.StatusNotFound || !pending):
			return nil
		case err != nil && statusOf(err) != http.StatusConflict:
			return err
		case i == deletePolls:
			return fmt.Errorf("the vault was still deleting %s after %d checks", secretName, deletePolls)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(s.pollEvery):
		}
	}
}

// Walk implements secretstore.External by listing the vault's secrets, then
// its deleted secrets (metadata only, never a value), and keeping this
// install's: the prefix, and Wardyn's tags. A deleted one is reported
// soft-deleted, with the days left before the vault purges it: a value whose
// purge failed or was withheld stays recoverable by the organisation, and
// -reconcile says so.
func (s *Store) Walk(ctx context.Context) ([]secretstore.ExternalEntry, error) {
	live, err := s.walk(ctx, "secrets?maxresults=25", false)
	if err != nil {
		return nil, err
	}
	deleted, err := s.walk(ctx, "deletedsecrets?maxresults=25", true)
	if err != nil {
		return nil, err
	}
	return append(live, deleted...), nil
}

func (s *Store) walk(ctx context.Context, first string, deleted bool) ([]secretstore.ExternalEntry, error) {
	all, err := s.list(ctx, first)
	if err != nil {
		return nil, err
	}
	var out []secretstore.ExternalEntry
	for _, b := range all {
		sn := b.ID[strings.LastIndex(b.ID, "/")+1:]
		if !s.ours.MatchString(strings.ToLower(sn)) || b.Tags[tagFormat] != "v2" {
			continue
		}
		e := secretstore.ExternalEntry{Owner: b.Tags[tagOwner], Name: b.Tags[tagName], Ref: s.vault + "/" + strings.ToLower(sn), SoftDeleted: deleted}
		if left := time.Unix(b.ScheduledPurgeDate, 0).Sub(s.now()); deleted && b.ScheduledPurgeDate > 0 && left > 0 {
			e.RecoverableDays = int((left + 24*time.Hour - 1) / (24 * time.Hour))
		}
		out = append(out, e)
	}
	return out, nil
}
