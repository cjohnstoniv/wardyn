// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package azurekv

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/loopback"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/secretstore/kek"
)

// KEKConfig configures the Key Vault KEK (WARDYN_KEK=azurekv, docs/ENV.md).
// The identity settings are the store's (Config).
type KEKConfig struct {
	// Key and SigningKey are versionless key identifiers in one vault,
	// https://<vault>.vault.azure.net/keys/<name> (or a Managed HSM,
	// https://<hsm>.managedhsm.azure.net/keys/<name>): the key that wraps each
	// data key, RSA (3072 or 4096 bits) or oct-HSM (AES-256), and the key that
	// signs each wrap, always EC P-256 (ES256): the binding is checked locally.
	Key, SigningKey                                                         string
	Auth, TenantID, ClientID, FederatedTokenFile, AuthorityHost, CACertFile string
	Timeout                                                                 time.Duration
	// KeySetting and SigningKeySetting name the settings Key and SigningKey
	// came from, for the boot errors; empty = WARDYN_AZURE_KEK_KEY and
	// WARDYN_AZURE_KEK_SIGNING_KEY. The platform pair sets its own.
	KeySetting, SigningKeySetting string
	// ReadOnly is a previous key pair: boot proves it by reading both keys,
	// not by a probe wrap, and nothing is ever wrapped under it, so its role
	// needs read and unwrap, and read on the signing key, but no wrap and no sign.
	ReadOnly bool
	// hsm: see Config.hsm.
	hsm bool
}

// KEK is the Azure Key Vault KEK (WARDYN_KEK=azurekv). Each data key is
// wrapped by the RSA key's wrapkey (RSA-OAEP-256), and the wrap is signed by
// the EC key's sign (ES256) over the row's AAD_kek, both key versions and the
// ciphertext:
//
//	msg         = Encode(sigLabel, AAD_kek, wv, sv, c)
//	wrapped_dek = Encode(blobLabel, wv, sv, c, sig)
//
// RSA alone binds nothing and forges easily: anyone holding the public key
// (Key Vault Reader) can wrap a DEK of their own choosing for any row. The
// signature needs the private EC key, which never leaves Key Vault, so an
// Unwrap verifies it locally first, and a moved or forged wrap is refused
// without a Key Vault call: unwrapkey only ever sees a ciphertext Key Vault
// itself signed for this row. The signature bytes are not an identity, so
// low-s is not enforced. Only the two versioned crypto calls and GET key are
// made; alg is fixed, never read from a row.
type KEK struct {
	c                  *client
	wrapName, signName string // lowercase
	id                 string
	now                func() time.Time
	readOnly           bool

	mu sync.Mutex
	// pubs are the signing-key versions seen enabled and usable, each until
	// enabledTTL after it was last read; misses are versions Key Vault
	// refused, until retry.
	pubs   map[string]*sigKey
	misses map[string]miss
	// wvClass are wrapping-key versions whose type the service has answered
	// for (a key version's type never changes); wvMiss are versions it did not
	// answer for, or answered something this mode cannot classify, until their
	// time. ClassifyWrap reads both, so a pass over many rows of one version
	// costs the vault one GET per missTTL, failures included.
	wvClass map[string]kek.WrapClass
	wvMiss  map[string]time.Time
}

// sigKey is one signing-key version: an EC P-256 public key, checked locally
// (ES256).
type sigKey struct {
	pub     *ecdsa.PublicKey
	checked time.Time // when the vault last showed the version enabled
}

// ErrRoleMissing is a key service refusing a call because the identity's role
// lacks the data action it needs on that key. It also matches kek.ErrAccess.
var ErrRoleMissing = errors.New("the identity's role lacks a data action on this key")

type miss struct {
	until time.Time
	err   error
}

var _ kek.Versioned = (*KEK)(nil)

const (
	// blobLabel is the RSA wrap's format (v1); blobLabelOct is the oct-HSM
	// wrap's (v2): AES-256 key wrap, A256KW (RFC 3394), of the data key, under
	// the same signed row binding. Each format has its own signature label, so
	// a signature made for one never verifies as the other.
	blobLabel    = "wardyn/kek/azurekv/v1"
	sigLabel     = "wardyn/kek/azurekv/sig/v1"
	blobLabelOct = "wardyn/kek/azurekv/v2"
	sigLabelOct  = "wardyn/kek/azurekv/sig/v2"
	// octWrapLen is an AES-KW wrap of a 32-byte data key: 8 bytes longer.
	octWrapLen = kek.DEKSize + 8
	// missTTL is how long a refused signing-key version is not asked for
	// again: a database writer can cost the vault one GET per bad version per
	// missTTL, not one per read.
	missTTL   = time.Minute
	maxMisses = 1024
	// enabledTTL is how long a signing-key version seen enabled is trusted
	// without asking again. The public key never changes; whether the version
	// may still be used does, so a replica that has the key cached refuses a
	// version disabled at the vault within this window, as a replica that has
	// not seen it refuses it at once.
	enabledTTL = time.Minute
	probeName  = "wardyn-kek-probe"
)

var (
	keyNameRE = regexp.MustCompile(`^[0-9a-zA-Z-]{1,127}$`)
	versionRE = regexp.MustCompile(`^[0-9a-f]{32}$`)
)

// NewKEK validates cfg, fetches a first token and proves the keys fit before
// any row depends on them: a probe data key must round-trip, and must not
// unwrap under another row. Any failure, a transient one included, fails
// boot (K6).
func NewKEK(ctx context.Context, cfg KEKConfig) (*KEK, error) {
	k, err := newKEK(cfg)
	if err != nil {
		return nil, err
	}
	return k, k.start(ctx)
}

func newKEK(cfg KEKConfig) (*KEK, error) {
	keySetting, sigSetting := cmp.Or(cfg.KeySetting, "WARDYN_AZURE_KEK_KEY"), cmp.Or(cfg.SigningKeySetting, "WARDYN_AZURE_KEK_SIGNING_KEY")
	wrapURL, wrapName, err := parseKeyID(keySetting, cfg.Key)
	if err != nil {
		return nil, err
	}
	signURL, signName, err := parseKeyID(sigSetting, cfg.SigningKey)
	if err != nil {
		return nil, err
	}
	if !sameOrigin(wrapURL, signURL) {
		return nil, fmt.Errorf("%s is in %s, %s in %s; both keys must be in the same vault", sigSetting, signURL.Host, keySetting, wrapURL.Host)
	}
	if wrapName == signName {
		return nil, fmt.Errorf("%s and %s name the same key; the wrapping key and the signing key are two keys", keySetting, sigSetting)
	}
	c, err := newClient(Config{
		VaultURL: wrapURL.Scheme + "://" + wrapURL.Host, Auth: cfg.Auth, TenantID: cfg.TenantID, ClientID: cfg.ClientID,
		FederatedTokenFile: cfg.FederatedTokenFile, AuthorityHost: cfg.AuthorityHost, CACertFile: cfg.CACertFile, Timeout: cfg.Timeout,
		hsm: cfg.hsm,
	})
	if err != nil {
		return nil, err
	}
	return &KEK{
		c: c, wrapName: wrapName, signName: signName, now: time.Now, readOnly: cfg.ReadOnly,
		id:   pairID(wrapURL, wrapName, signName),
		pubs: map[string]*sigKey{}, misses: map[string]miss{}, wvClass: map[string]kek.WrapClass{}, wvMiss: map[string]time.Time{},
	}, nil
}

// parseKeyID checks a versionless key identifier and returns it with the
// key's lowercase name. The token is scoped to the public cloud's Key Vault
// or Managed HSM audience (by the key's host), so a sovereign cloud's vault is
// refused here by name rather than by a bare 401.
func parseKeyID(setting, raw string) (*url.URL, string, error) {
	u, err := httpsURL(setting, raw)
	if err != nil {
		return nil, "", err
	}
	host := strings.ToLower(u.Hostname())
	switch {
	case !strings.HasSuffix(host, ".vault.azure.net") && !strings.HasSuffix(host, hsmSuffix) && !loopback.Host(host):
		return nil, "", fmt.Errorf("%s %q is not in a public-cloud Key Vault (*.vault.azure.net) or Managed HSM (*.managedhsm.azure.net); sovereign clouds are not supported", setting, raw)
	}
	name, ok := strings.CutPrefix(u.Path, "/keys/")
	switch {
	case !ok || name == "":
		return nil, "", fmt.Errorf("%s %q is not a key identifier; want https://<vault>.vault.azure.net/keys/<name>", setting, raw)
	case strings.Contains(name, "/"):
		return nil, "", fmt.Errorf("%s %q names a key version; give the versionless id: wardynd follows the latest version and `wardynd -rewrap` moves rows onto it", setting, raw)
	case !keyNameRE.MatchString(name):
		return nil, "", fmt.Errorf("%s %q: the key name must be 1-127 letters, digits and \"-\"", setting, raw)
	}
	return u, strings.ToLower(name), nil
}

// KeyIdentity is the normalised identity of a versionless key id: its
// lowercase vault host (the default port left out) and lowercase key name,
// which is how Key Vault tells two keys apart. Two spellings that differ only
// by case or by the default port name one key, so a check that two settings
// name different keys compares these, never the raw strings.
func KeyIdentity(setting, raw string) (string, error) {
	u, name, err := parseKeyID(setting, raw)
	if err != nil {
		return "", err
	}
	return vaultIdentity(u) + "/" + name, nil
}

// pairID is the id a KEK over a key pair carries, and so the kek_id its rows
// record: the vault host as the wrapping key's id spells it (lowercase, a
// spelled-out port kept) and both key names.
func pairID(wrapURL *url.URL, wrapName, signName string) string {
	return kek.AzureKeyIDPrefix + strings.ToLower(wrapURL.Host) + "/" + wrapName + "/" + signName
}

// PairID is the id a KEK over the pair (key, sig) carries, for a check that
// two configured pairs are one pair as their rows see it. Unlike KeyIdentity it
// keeps a spelled-out default port: rows sealed under "v:443" are found only
// by a pair spelled that way.
func PairID(keySetting, key, sigSetting, sig string) (string, error) {
	u, wrapName, err := parseKeyID(keySetting, key)
	if err != nil {
		return "", err
	}
	_, signName, err := parseKeyID(sigSetting, sig)
	if err != nil {
		return "", err
	}
	return pairID(u, wrapName, signName), nil
}

func (k *KEK) start(ctx context.Context) error {
	if _, err := k.c.accessToken(ctx); err != nil {
		return fmt.Errorf("key vault %s: %w", k.c.host, err)
	}
	if k.readOnly {
		// A previous key's latest version may be disabled or expired once it
		// is retired, so only its existence and reachability are proven here.
		for _, name := range []string{k.wrapName, k.signName} {
			if _, _, err := k.getKey(ctx, name, ""); err != nil {
				return fmt.Errorf("key vault KEK %s: %w", k.id, err)
			}
		}
		return nil
	}
	if err := k.selfTest(ctx); err != nil {
		return fmt.Errorf("key vault KEK %s: %w", k.id, err)
	}
	return nil
}

func (k *KEK) selfTest(ctx context.Context) error {
	dek := make([]byte, kek.DEKSize)
	if _, err := rand.Read(dek); err != nil {
		return err
	}
	bind := kek.Bind("", probeName)
	w, err := k.Wrap(ctx, dek, bind)
	if err != nil {
		return err
	}
	got, err := k.Unwrap(ctx, w, bind)
	if err != nil {
		return fmt.Errorf("a probe data key did not unwrap: %w", err)
	}
	if !bytes.Equal(got, dek) {
		return errors.New("a probe data key unwrapped to different bytes")
	}
	_, err = k.Unwrap(ctx, w, kek.Bind("", probeName+"-moved"))
	switch {
	case err == nil:
		return errors.New("refusing it: a probe data key unwrapped under another row, so this KEK does not bind a wrap to its row")
	case errors.Is(err, secretstore.ErrUnavailable):
		return err
	}
	return nil
}

// ID implements kek.KEK: "azurekv-key:<vault-host>/<key>/<signing-key>".
func (k *KEK) ID() string { return k.id }

// Describe names the key service for an operator ("Key Vault myvault"), the
// store's spelling.
func (k *KEK) Describe() string {
	vault, _, _ := strings.Cut(k.c.host, ".")
	if k.c.hsm {
		return "Managed HSM " + vault
	}
	return "Key Vault " + vault
}

// Wrap implements kek.KEK. It reads both keys' latest versions first, so a
// rotation applies at the next write with no restart, and a latest version
// that does not fit refuses writes by name rather than writing weaker rows.
// An RSA wrapping key makes a v1 wrap; an oct-HSM one a v2 wrap.
func (k *KEK) Wrap(ctx context.Context, dek []byte, bind map[string]string) ([]byte, error) {
	if k.readOnly {
		return nil, fmt.Errorf("azurekv KEK %s: a previous key is read-only; nothing is wrapped under it", k.id)
	}
	if len(dek) != kek.DEKSize {
		return nil, fmt.Errorf("azurekv KEK: data key is %d bytes, want %d", len(dek), kek.DEKSize)
	}
	aad, err := kek.WrapAAD(bind, k.id)
	if err != nil {
		return nil, fmt.Errorf("azurekv KEK: %w", err)
	}
	// ponytail: two GETs per wrap; cache them only if writes ever get hot.
	wk, err := k.latestWrapping(ctx)
	if err != nil {
		return nil, err
	}
	sv, sk, err := k.latestSigning(ctx)
	if err != nil {
		return nil, err
	}
	format, label := 1, blobLabel
	var c []byte
	if wk.oct {
		format, label = 2, blobLabelOct
		if c, err = k.crypt(ctx, k.wrapName, wk.version, "wrapkey", "A256KW", dek); err == nil && len(c) != octWrapLen {
			err = k.serviceErr(fmt.Errorf("wrapkey answered %d bytes, want the %d-byte AES-256 key wrap", len(c), octWrapLen))
		}
	} else {
		if c, err = k.crypt(ctx, k.wrapName, wk.version, "wrapkey", "RSA-OAEP-256", dek); err == nil && len(c) != wk.size {
			err = k.serviceErr(fmt.Errorf("wrapkey answered %d bytes, want the %d-byte modulus", len(c), wk.size))
		}
	}
	if err != nil {
		return nil, err
	}
	msg := sigMsg(format, aad, wk.version, sv, c)
	sig, err := k.crypt(ctx, k.signName, sv, "sign", "ES256", digest(msg))
	if err != nil {
		return nil, err
	}
	if !verify(sk.pub, msg, sig) {
		return nil, k.serviceErr(fmt.Errorf("sign answered a signature that does not verify under %s version %s", k.signName, sv))
	}
	return kek.Encode(label, wk.version, sv, string(c), string(sig)), nil
}

// Unwrap implements kek.KEK: parse, verify the signature for this row, and
// only then unwrapkey. A malformed, moved or forged wrap is a definitive
// refusal with no unwrapkey call, and kek.ErrCorrupt: the versions a wrap
// names are globally unique, so it is proof about the row. The check is local
// ES256: a signing-key version not yet seen costs one GET (cached, and a
// refused one remembered for missTTL), so the check precedes every key-service
// call but that GET, on a cold key cache and a warm one alike.
func (k *KEK) Unwrap(ctx context.Context, wrapped []byte, bind map[string]string) ([]byte, error) {
	aad, err := kek.WrapAAD(bind, k.id)
	if err != nil {
		return nil, fmt.Errorf("azurekv KEK: %w", err)
	}
	b, err := parseWrap(wrapped)
	switch {
	case errors.Is(err, errUnknownFormat):
		return nil, fmt.Errorf("azurekv KEK %s: the row holds %w", k.id, err) // not proof about the row: a reader fails closed
	case err != nil:
		return nil, fmt.Errorf("azurekv KEK %s: %w: the row holds %w", k.id, kek.ErrCorrupt, err)
	}
	sk, err := k.signingVersion(ctx, b.sv)
	if err != nil {
		return nil, err
	}
	msg := sigMsg(b.format, aad, b.wv, b.sv, b.c)
	if !verify(sk.pub, msg, b.sig) {
		return nil, fmt.Errorf("azurekv KEK %s: %w: the wrap is not signed for this row: moved, forged or corrupted", k.id, kek.ErrCorrupt)
	}
	alg := "RSA-OAEP-256"
	if b.format == 2 {
		alg = "A256KW"
	}
	dek, err := k.crypt(ctx, k.wrapName, b.wv, "unwrapkey", alg, b.c)
	if err != nil {
		return nil, err
	}
	return dek, nil
}

// ClassifyWrap implements kek.Quantum. A v1 wrap is RSA. A v2 wrap is not RSA
// only when the key service itself reports its wrapping-key version as an
// oct-HSM key, and is RSA when it reports an RSA one; the envelope label alone
// proves neither. Anything else is unknown, never RSA and never cleared: a wrap
// the full parser cannot read (malformed, or a newer format), a version the
// service did not answer for or refused, and a version of another key type.
// The answer per version is remembered (a definite one for good, an unknown one
// for missTTL, bounded), so a pass over many rows of one version asks the vault
// once.
func (k *KEK) ClassifyWrap(ctx context.Context, wrapped []byte) kek.WrapClass {
	b, err := parseWrap(wrapped)
	switch {
	case err != nil:
		return kek.WrapUnknown
	case b.format != 2:
		return kek.WrapRSA
	}
	now := k.now()
	k.mu.Lock()
	c, until := k.wvClass[b.wv], k.wvMiss[b.wv]
	k.mu.Unlock()
	if c != kek.WrapUnknown {
		return c
	}
	if now.Before(until) {
		return kek.WrapUnknown
	}
	c = kek.WrapUnknown
	kb, _, err := k.getKey(ctx, k.wrapName, b.wv)
	if err == nil {
		switch kb.Key.Kty {
		case "oct-HSM":
			c = kek.WrapNotRSA
		case "RSA", "RSA-HSM":
			c = kek.WrapRSA
		}
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	if c != kek.WrapUnknown {
		k.wvClass[b.wv] = c
		return c
	}
	if len(k.wvMiss) >= maxMisses {
		maps.DeleteFunc(k.wvMiss, func(_ string, u time.Time) bool { return !now.Before(u) })
	}
	if len(k.wvMiss) < maxMisses {
		k.wvMiss[b.wv] = now.Add(missTTL)
	}
	return kek.WrapUnknown
}

// LinkGroup implements kek.Quantum: the weakest key-exchange group negotiated on
// a connection that carried a wrapkey or unwrapkey to the key service, the
// operations that move a plaintext data key, and whether it is hybrid. "" until
// one has: a slot that only read key metadata has none, and so does plain
// loopback http. The identity provider's connections never count.
func (k *KEK) LinkGroup() (string, bool) { return k.c.linkGroup() }

// WrapVersion implements kek.Versioned: "<wrapping version>/<signing version>".
func (k *KEK) WrapVersion(wrapped []byte) (string, error) {
	b, err := parseWrap(wrapped)
	if err != nil {
		return "", err
	}
	return b.wv + "/" + b.sv, nil
}

// LatestVersion implements kek.Versioned: both keys' latest versions, as a
// wrap made now would name them.
func (k *KEK) LatestVersion(ctx context.Context) (string, error) {
	wk, err := k.latestWrapping(ctx)
	if err != nil {
		return "", err
	}
	sv, _, err := k.latestSigning(ctx)
	if err != nil {
		return "", err
	}
	return wk.version + "/" + sv, nil
}

type wrap struct {
	format int // 1: RSA-OAEP-256 (blobLabel); 2: A256KW (blobLabelOct)
	wv, sv string
	c, sig []byte
}

var errUnknownFormat = errors.New("a wrap whose format is not " + blobLabel + " or " + blobLabelOct + ": written by a newer wardynd, or not a Key Vault wrap")

func parseWrap(w []byte) (wrap, error) {
	fs, err := decodeFields(w)
	if err != nil {
		return wrap{}, fmt.Errorf("no Key Vault wrap: %w", err)
	}
	if len(fs) == 0 || (fs[0] != blobLabel && fs[0] != blobLabelOct) {
		return wrap{}, errUnknownFormat
	}
	format := 1
	if fs[0] == blobLabelOct {
		format = 2
	}
	switch {
	case len(fs) != 5:
		return wrap{}, fmt.Errorf("a Key Vault wrap of %d fields, want 5", len(fs))
	case !versionRE.MatchString(fs[1]) || !versionRE.MatchString(fs[2]):
		return wrap{}, errors.New("a Key Vault wrap naming a malformed key version")
	case format == 1 && ((len(fs[3]) != 384 && len(fs[3]) != 512) || len(fs[4]) != 64):
		return wrap{}, errors.New("a Key Vault wrap with a malformed ciphertext or signature")
	case format == 2 && (len(fs[3]) != octWrapLen || len(fs[4]) != 64):
		return wrap{}, errors.New("a Key Vault wrap with a malformed ciphertext or signature")
	}
	return wrap{format: format, wv: fs[1], sv: fs[2], c: []byte(fs[3]), sig: []byte(fs[4])}, nil
}

// decodeFields reverses kek.Encode exactly: every byte belongs to a field.
func decodeFields(b []byte) ([]string, error) {
	var out []string
	for len(b) > 0 {
		if len(b) < 4 {
			return nil, errors.New("truncated")
		}
		n := binary.BigEndian.Uint32(b)
		b = b[4:]
		if uint64(n) > uint64(len(b)) {
			return nil, errors.New("truncated")
		}
		out = append(out, string(b[:n]))
		b = b[n:]
	}
	return out, nil
}

func sigMsg(format int, aad []byte, wv, sv string, c []byte) []byte {
	label := sigLabel
	if format == 2 {
		label = sigLabelOct
	}
	return kek.Encode(label, string(aad), wv, sv, string(c))
}

func digest(msg []byte) []byte {
	d := sha256.Sum256(msg)
	return d[:]
}

// verify checks an ES256 signature in its JWS form, r‖s (RFC 7518 §3.4).
func verify(pub *ecdsa.PublicKey, msg, sig []byte) bool {
	if len(sig) != 64 {
		return false
	}
	r, s := new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])
	return ecdsa.Verify(pub, digest(msg), r, s)
}

// keyBundle is GET key's answer: the public JWK and the version's attributes.
type keyBundle struct {
	Key struct {
		Kid    string   `json:"kid"`
		Kty    string   `json:"kty"`
		KeyOps []string `json:"key_ops"`
		N      string   `json:"n"`
		Crv    string   `json:"crv"`
		X      string   `json:"x"`
		Y      string   `json:"y"`
	} `json:"key"`
	Attributes struct {
		Enabled    bool   `json:"enabled"`
		Nbf        *int64 `json:"nbf"`
		Exp        *int64 `json:"exp"`
		Exportable bool   `json:"exportable"`
	} `json:"attributes"`
}

// getKey reads name at version ("" for the latest) and returns the answer
// and the version its kid names.
func (k *KEK) getKey(ctx context.Context, name, version string) (keyBundle, string, error) {
	var kb keyBundle
	path := "keys/" + name
	if version != "" {
		path += "/" + version
	}
	if err := k.call(ctx, http.MethodGet, path, nil, &kb); err != nil {
		return kb, "", err
	}
	v, err := k.kidVersion(kb.Key.Kid, name)
	if err != nil {
		return kb, "", k.serviceErr(fmt.Errorf("GET %s answered %w", path, err))
	}
	if version != "" && v != version {
		return kb, "", k.serviceErr(fmt.Errorf("GET %s answered version %s", path, v))
	}
	return kb, v, nil
}

// kidVersion is the version of a kid that must name key name on this vault.
func (k *KEK) kidVersion(kid, name string) (string, error) {
	u, err := url.Parse(kid)
	if err != nil || !sameOrigin(k.c.base, u) {
		return "", fmt.Errorf("a kid %q off this vault", kid)
	}
	rest, ok := strings.CutPrefix(u.Path, "/keys/")
	n, v, _ := strings.Cut(rest, "/")
	if !ok || !strings.EqualFold(n, name) || !versionRE.MatchString(v) {
		return "", fmt.Errorf("a kid %q that is not a version of %s", kid, name)
	}
	return v, nil
}

// usable refuses a version that is disabled, exportable, or outside its
// nbf/exp window, which Key Vault would refuse wrapkey and sign under.
func (k *KEK) usable(name, v string, kb keyBundle) error {
	a := kb.Attributes
	now := k.now()
	switch {
	case !a.Enabled:
		return fmt.Errorf("%s version %s is disabled; enable it, or rotate the key", name, v)
	case a.Exportable:
		return fmt.Errorf("%s version %s is exportable, so it could leave Key Vault; create the key without --exportable", name, v)
	case a.Nbf != nil && now.Before(time.Unix(*a.Nbf, 0)):
		return fmt.Errorf("%s version %s is not valid until %s", name, v, time.Unix(*a.Nbf, 0).UTC().Format(time.RFC3339))
	case a.Exp != nil && !now.Before(time.Unix(*a.Exp, 0)):
		return fmt.Errorf("%s version %s expired at %s; rotate the key", name, v, time.Unix(*a.Exp, 0).UTC().Format(time.RFC3339))
	}
	return nil
}

// sameOps reports whether ops is exactly want, in any order.
func sameOps(ops []string, want ...string) bool {
	return slices.Equal(slices.Sorted(slices.Values(ops)), slices.Sorted(slices.Values(want)))
}

// wrapKey is the wrapping key's latest version: an RSA key (size is its
// modulus length in bytes) or an oct-HSM key.
type wrapKey struct {
	version string
	oct     bool
	size    int
}

// latestWrapping reads the wrapping key's latest version and checks it fits.
func (k *KEK) latestWrapping(ctx context.Context) (wrapKey, error) {
	kb, v, err := k.getKey(ctx, k.wrapName, "")
	if err != nil {
		return wrapKey{}, err
	}
	refuse := func(format string, a ...any) (wrapKey, error) {
		return wrapKey{}, fmt.Errorf("azurekv KEK %s: refusing the wrapping key: %s", k.id, fmt.Sprintf(format, a...))
	}
	if err := k.usable(k.wrapName, v, kb); err != nil {
		return refuse("%v", err)
	}
	// Microsoft: for RSA, WRAPKEY/UNWRAPKEY are ENCRYPT/DECRYPT, so decrypt on
	// this key would open data keys too; an oct key is the same, with encrypt
	// and decrypt.
	if !sameOps(kb.Key.KeyOps, "wrapKey", "unwrapKey") {
		return refuse("%s version %s has key_ops %v; want exactly wrapKey and unwrapKey", k.wrapName, v, kb.Key.KeyOps)
	}
	switch kb.Key.Kty {
	case "oct-HSM":
		// GET key names no size for a symmetric key: a key that is not 256
		// bits refuses A256KW at the first wrap, which boot's probe makes.
		k.mu.Lock()
		k.wvClass[v] = kek.WrapNotRSA
		k.mu.Unlock()
		return wrapKey{version: v, oct: true}, nil
	case "oct":
		return refuse("%s version %s is a generic oct key, which does not attest HSM custody; this mode needs an oct-HSM key (kty oct-HSM) of 256 bits", k.wrapName, v)
	case "RSA", "RSA-HSM":
	default:
		return refuse("%s version %s has kty %q; want an RSA key of 3072 or 4096 bits, or an oct-HSM key of 256 bits", k.wrapName, v, kb.Key.Kty)
	}
	n, err := b64(kb.Key.N)
	if err != nil {
		return refuse("%s version %s has no readable modulus", k.wrapName, v)
	}
	bits := new(big.Int).SetBytes(n).BitLen()
	if bits != 3072 && bits != 4096 {
		return refuse("%s version %s is a %d-bit RSA key; want 3072 or 4096 bits", k.wrapName, v, bits)
	}
	return wrapKey{version: v, size: bits / 8}, nil
}

// latestSigning reads the signing key's latest version and returns it and
// its checking key, which it caches.
func (k *KEK) latestSigning(ctx context.Context) (string, *sigKey, error) {
	kb, v, err := k.getKey(ctx, k.signName, "")
	if err != nil {
		return "", nil, err
	}
	err = k.usable(k.signName, v, kb)
	if err == nil && !sameOps(kb.Key.KeyOps, "sign", "verify") {
		err = fmt.Errorf("%s version %s has key_ops %v; want exactly sign and verify", k.signName, v, kb.Key.KeyOps)
	}
	var sk *sigKey
	if err == nil {
		sk, err = k.sigKeyOf(v, kb)
	}
	if err != nil {
		return "", nil, fmt.Errorf("azurekv KEK %s: refusing the signing key: %w", k.id, err)
	}
	k.mu.Lock()
	k.pubs[v] = sk
	k.mu.Unlock()
	return v, sk, nil
}

// sigKeyOf is the version's checking key: its public key, for an EC P-256
// key. Anything else, an oct key included (the binding is not an HMAC), is
// refused.
func (k *KEK) sigKeyOf(v string, kb keyBundle) (*sigKey, error) {
	pub, err := k.p256(v, kb)
	if err != nil {
		return nil, err
	}
	return &sigKey{pub: pub, checked: k.now()}, nil
}

// p256 is the version's public key, refused unless an EC P-256 key.
func (k *KEK) p256(v string, kb keyBundle) (*ecdsa.PublicKey, error) {
	if kb.Key.Kty != "EC" && kb.Key.Kty != "EC-HSM" {
		return nil, fmt.Errorf("%s version %s has kty %q; want an EC P-256 key (ES256); an oct key (HS256) is not accepted", k.signName, v, kb.Key.Kty)
	}
	if kb.Key.Crv != "P-256" {
		return nil, fmt.Errorf("%s version %s is on curve %q; want P-256", k.signName, v, kb.Key.Crv)
	}
	x, errX := b64(kb.Key.X)
	y, errY := b64(kb.Key.Y)
	if errX != nil || errY != nil || len(x) != 32 || len(y) != 32 {
		return nil, fmt.Errorf("%s version %s has no readable P-256 point", k.signName, v)
	}
	pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), append(append([]byte{4}, x...), y...))
	if err != nil {
		return nil, fmt.Errorf("%s version %s: %w", k.signName, v, err)
	}
	return pub, nil
}

// signingVersion is the public key of signing-key version sv, from the cache
// or one GET. The cached key is trusted for enabledTTL; after that the version
// is read again, so every replica refuses a version disabled at the vault
// within that window. A version Key Vault refuses, or that is disabled or not
// P-256, is a definitive refusal remembered for missTTL (and dropped from the
// cache); an unreachable vault is transient and not remembered.
func (k *KEK) signingVersion(ctx context.Context, sv string) (*sigKey, error) {
	now := k.now()
	k.mu.Lock()
	sk, m := k.pubs[sv], k.misses[sv]
	k.mu.Unlock()
	if sk != nil && now.Sub(sk.checked) < enabledTTL {
		return sk, nil
	}
	if sk == nil && now.Before(m.until) {
		return nil, m.err
	}
	kb, _, err := k.getKey(ctx, k.signName, sv)
	if err == nil && !kb.Attributes.Enabled {
		err = fmt.Errorf("%w: %s version %s is disabled", kek.ErrKeyMissing, k.signName, sv)
	}
	if err == nil {
		sk, err = k.sigKeyOf(sv, kb)
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	switch {
	case errors.Is(err, secretstore.ErrUnavailable):
		return nil, err
	case err != nil:
		err = fmt.Errorf("azurekv KEK %s: the wrap's signing key: %w", k.id, err)
		delete(k.pubs, sv)
		if len(k.misses) >= maxMisses {
			maps.DeleteFunc(k.misses, func(_ string, m miss) bool { return !now.Before(m.until) })
		}
		if len(k.misses) < maxMisses {
			k.misses[sv] = miss{until: now.Add(missTTL), err: err}
		}
		return nil, err
	}
	k.pubs[sv] = sk
	return sk, nil
}

// crypt calls name/version/op with alg on in and returns Key Vault's answer,
// after checking its kid names that very version.
func (k *KEK) crypt(ctx context.Context, name, version, op, alg string, in []byte) ([]byte, error) {
	var out struct {
		Kid   string `json:"kid"`
		Value string `json:"value"`
	}
	path := "keys/" + name + "/" + version + "/" + op
	var m *dekOp
	if op == "wrapkey" || op == "unwrapkey" {
		m = &dekOp{op: op}
		ctx = context.WithValue(ctx, dekOpKey{}, m)
	}
	if err := k.call(ctx, http.MethodPost, path, map[string]string{"alg": alg, "value": base64.RawURLEncoding.EncodeToString(in)}, &out); err != nil {
		return nil, err
	}
	if v, err := k.kidVersion(out.Kid, name); err != nil || v != version {
		return nil, k.serviceErr(fmt.Errorf("%s answered for %q, not %s version %s", op, out.Kid, name, version))
	}
	b, err := b64(out.Value)
	if err != nil {
		return nil, k.serviceErr(fmt.Errorf("%s answered a value that is not base64", op))
	}
	if op == "unwrapkey" {
		if len(b) != kek.DEKSize {
			return nil, k.serviceErr(fmt.Errorf("unwrapkey did not answer a %d-byte data key", kek.DEKSize))
		}
		// A data key came back over this connection: only now is it the link a
		// plaintext data key crossed.
		k.c.complete(m)
	}
	return b, nil
}

// call is client.call classified: an unreachable vault stays transient
// (secretstore.ErrUnavailable); any answer Key Vault gives with an error
// status, and a 404, is kek.ErrService — never not-found, so a boot key under
// a deleted key fails boot rather than being minted over.
func (k *KEK) call(ctx context.Context, method, path string, in, out any) error {
	status, err := k.c.call(ctx, method, path, in, out)
	switch {
	case errors.Is(err, secretstore.ErrUnavailable):
		return fmt.Errorf("azurekv KEK %s: %w", k.id, err)
	case roleDenied(err):
		return k.roleErr(method, path, err)
	case err != nil:
		return k.serviceErr(err)
	case status == http.StatusNotFound:
		return fmt.Errorf("azurekv KEK %s: %w: %w: key vault %s %s: 404 (no such key or version)", k.id, kek.ErrService, kek.ErrKeyMissing, method, path)
	}
	return nil
}

// roleDenied reports whether err is Key Vault or Managed HSM refusing the
// caller's role (innererror ForbiddenByRbac, ForbiddenByRolePermission). A
// disabled key, a key_ops refusal and a firewall are other 403s and are not.
func roleDenied(err error) bool {
	var ke *kvError
	return errors.As(err, &ke) && ke.status == http.StatusForbidden && (ke.inner == "ForbiddenByRbac" || ke.inner == "ForbiddenByRolePermission")
}

// roleErr names the data action a role refusal is about: ErrRoleMissing and
// kek.ErrAccess, with the key and the action the custom role must grant.
func (k *KEK) roleErr(method, path string, err error) error {
	parts := strings.Split(path, "/")
	name, action := "?", "keys/read"
	if len(parts) > 1 {
		name = parts[1]
	}
	if method == http.MethodPost {
		switch parts[len(parts)-1] {
		case "wrapkey":
			action = "keys/wrap/action"
		case "unwrapkey":
			action = "keys/unwrap/action"
		case "sign":
			action = "keys/sign/action"
		}
	}
	// kek.ErrService stays in the chain, as it does for every other answer the
	// service gives: a reader names a role refusal as the key service's own,
	// never as a moved, forged or corrupted row.
	return fmt.Errorf("azurekv KEK %s: %w: %w: %w: the role is missing %s on key %s (the custom role grants keys/read, keys/wrap/action and keys/unwrap/action on the wrapping key, keys/read and keys/sign/action on the signing key, nothing broader): %w",
		k.id, kek.ErrService, kek.ErrAccess, ErrRoleMissing, action, name, err)
}

func (k *KEK) serviceErr(err error) error {
	return fmt.Errorf("azurekv KEK %s: %w: %w", k.id, kek.ErrService, err)
}

// b64 decodes Key Vault's base64url, padded or not, and tolerates the
// standard alphabet its own samples use.
func b64(s string) ([]byte, error) {
	s = strings.NewReplacer("+", "-", "/", "_").Replace(strings.TrimRight(s, "="))
	return base64.RawURLEncoding.DecodeString(s)
}
