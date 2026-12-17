// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package vaultkv

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/secretstore/kek"
)

// Transit is the Vault Transit KEK (credential-storage design §2.3,
// WARDYN_KEK=transit): each row's data key is wrapped by Vault's encrypt and
// unwrapped by its decrypt, over the same client, auth and TLS as the KV
// store. The key never leaves Vault; every unwrap is a line in its audit log.
//
// The wrap is bound to its row by associated_data, AAD_kek exactly as the
// local KEK binds it (kek.WrapAAD), so a data key moved to another row does
// not unwrap. Only encrypt/ and decrypt/ are called: never rewrap/ (Vault does
// not document associated_data on it; `wardynd -rewrap` rewraps client-side),
// never keys/, so the policy grants update on those two paths and nothing
// else.
type Transit struct {
	c          *client
	mount, key string
	id         string
}

var _ kek.Versioned = (*Transit)(nil)

// probeName is the row the boot self-test binds its probe wraps to. Nothing
// is stored under it.
const probeName = "wardyn-kek-probe"

// NewTransit logs in and proves the key fit before any row depends on it: a
// probe data key must round-trip, and must NOT unwrap under another row's
// associated data. A key that ignored associated_data would let a database
// writer move a wrapped data key between rows, so boot refuses it (fail
// closed, K6). The token is kept alive until ctx ends.
func NewTransit(ctx context.Context, cfg Config, mount, key string) (*Transit, error) {
	return newTransit(ctx, cfg, mount, key, "WARDYN_VAULT_TRANSIT_KEY", "WARDYN_VAULT_ROLE")
}

// NewPlatformTransit is NewTransit for the key that wraps the boot keys
// (WARDYN_VAULT_TRANSIT_KEY_PLATFORM); cfg.Role is WARDYN_VAULT_ROLE_PLATFORM.
// It differs only in the setting its refusals name.
func NewPlatformTransit(ctx context.Context, cfg Config, mount, key string) (*Transit, error) {
	return newTransit(ctx, cfg, mount, key, "WARDYN_VAULT_TRANSIT_KEY_PLATFORM", "WARDYN_VAULT_ROLE_PLATFORM")
}

// NewDomainTransit is NewTransit for the key of one key domain
// (WARDYN_KEY_DOMAINS_FILE); cfg.Role is the domain's own role, or the
// credential role when the domain names none. It differs only in the setting
// its refusals name.
func NewDomainTransit(ctx context.Context, cfg Config, mount, key, domain string) (*Transit, error) {
	where := fmt.Sprintf("key domain %q in WARDYN_KEY_DOMAINS_FILE", domain)
	return newTransit(ctx, cfg, mount, key, where+" transit key", where+" transit role")
}

func newTransit(ctx context.Context, cfg Config, mount, key, keySetting, roleSetting string) (*Transit, error) {
	if err := validSegments(mount); err != nil {
		return nil, fmt.Errorf("WARDYN_VAULT_TRANSIT_MOUNT: %w", err)
	}
	if err := validSegments(key); err != nil || strings.Contains(key, "/") {
		return nil, fmt.Errorf("%s %q must be one path segment of letters, digits, \".\", \"_\" and \"-\"", keySetting, key)
	}
	if cfg.Auth == AuthKubernetes && cfg.Role == "" {
		return nil, fmt.Errorf("%s is required with WARDYN_VAULT_AUTH=%s", roleSetting, AuthKubernetes)
	}
	c, err := newClient(cfg)
	if err != nil {
		return nil, err
	}
	if err := c.login(ctx); err != nil {
		return nil, fmt.Errorf("vault at %s: %w", c.base.Host, err)
	}
	t := &Transit{c: c, mount: mount, key: key, id: kek.TransitIDPrefix + mount + "/" + key}
	if err := t.selfTest(ctx); err != nil {
		return nil, fmt.Errorf("vault transit key %s at %s: %w", t.id, c.base.Host, err)
	}
	go c.keepAlive(ctx)
	return t, nil
}

func (t *Transit) selfTest(ctx context.Context) error {
	dek := make([]byte, kek.DEKSize)
	if _, err := rand.Read(dek); err != nil {
		return err
	}
	bind := kek.Bind("", probeName)
	w, err := t.Wrap(ctx, dek, bind)
	if err != nil {
		return err
	}
	got, err := t.Unwrap(ctx, w, bind)
	if err != nil {
		return fmt.Errorf("a probe data key did not unwrap: %w", err)
	}
	if !bytes.Equal(got, dek) {
		return errors.New("a probe data key unwrapped to different bytes")
	}
	_, err = t.Unwrap(ctx, w, kek.Bind("", probeName+"-moved"))
	switch {
	case err == nil:
		return errors.New("refusing it: a probe data key unwrapped under associated data it was not wrapped under, so this key does not bind a wrap to its row — use a key of type aes256-gcm96")
	case errors.Is(err, kek.ErrRefused) && vaultSays(err, authFailed):
		return nil
	}
	return fmt.Errorf("the probe under another row's associated data was not refused as a failed authentication, so the key's row binding is unproven: %w", err)
}

// authFailed is what Vault's aes256-gcm96 and chacha20-poly1305 keys say of a
// ciphertext whose associated data is not the one it was sealed under. Any
// other refusal of the moved-row probe (403, a missing key, another 400, a
// decrypt answer that is no data key) proves nothing about the binding.
const authFailed = "message authentication failed"

// ID implements kek.KEK: "transit:<mount>/<key>".
func (t *Transit) ID() string { return t.id }

// Describe names the key service for an operator ("Vault Transit at
// vault.example:8200").
func (t *Transit) Describe() string { return "Vault Transit at " + t.c.base.Host }

// Wrap implements kek.KEK.
func (t *Transit) Wrap(ctx context.Context, dek []byte, bind map[string]string) ([]byte, error) {
	if len(dek) != kek.DEKSize {
		return nil, fmt.Errorf("transit KEK: data key is %d bytes, want %d", len(dek), kek.DEKSize)
	}
	aad, err := kek.WrapAAD(bind, t.id)
	if err != nil {
		return nil, fmt.Errorf("transit KEK: %w", err)
	}
	var r struct {
		Data struct {
			Ciphertext string `json:"ciphertext"`
		} `json:"data"`
	}
	if err := t.post(ctx, "encrypt", map[string]string{
		"plaintext":       base64.StdEncoding.EncodeToString(dek),
		"associated_data": base64.StdEncoding.EncodeToString(aad),
	}, &r); err != nil {
		return nil, err
	}
	w := []byte(r.Data.Ciphertext)
	if _, err := t.WrapVersion(w); err != nil {
		return nil, fmt.Errorf("transit KEK %s: encrypt answered %w", t.id, err)
	}
	return w, nil
}

// Unwrap implements kek.KEK. A wrap that is not a Transit ciphertext, moved to
// another row, made under another key, or under a version min_decryption_version
// has retired is a definitive refusal (kek.ErrRefused); only an unreachable Vault
// is transient.
func (t *Transit) Unwrap(ctx context.Context, wrapped []byte, bind map[string]string) ([]byte, error) {
	if _, err := t.WrapVersion(wrapped); err != nil {
		return nil, fmt.Errorf("transit KEK %s: %w: the row holds %w", t.id, kek.ErrRefused, err)
	}
	aad, err := kek.WrapAAD(bind, t.id)
	if err != nil {
		return nil, fmt.Errorf("transit KEK: %w", err)
	}
	var r struct {
		Data struct {
			Plaintext string `json:"plaintext"`
		} `json:"data"`
	}
	if err := t.post(ctx, "decrypt", map[string]string{
		"ciphertext":      string(wrapped),
		"associated_data": base64.StdEncoding.EncodeToString(aad),
	}, &r); err != nil {
		return nil, err
	}
	dek, err := base64.StdEncoding.DecodeString(r.Data.Plaintext)
	if err != nil || len(dek) != kek.DEKSize {
		return nil, fmt.Errorf("transit KEK %s: %w: decrypt did not answer a %d-byte data key", t.id, kek.ErrService, kek.DEKSize)
	}
	return dek, nil
}

// post calls <mount>/<op>/<key>. An unreachable Vault stays transient
// (secretstore.ErrUnavailable); any answer Vault gives with an error status —
// 400 for a deleted key or a wrap that does not authenticate, 403, 404 — is
// kek.ErrService, carrying Vault's status and message. Any other 400 from a
// decrypt is also kek.ErrRefused: Vault's "too old", "invalid ciphertext" and
// "message authentication failed" cannot tell a corrupted row from a retired
// version or another Vault with this mount and key name (the id names no cluster).
func (t *Transit) post(ctx context.Context, op string, in map[string]string, out any) error {
	path := t.mount + "/" + op + "/" + t.key
	status, err := t.c.call(ctx, http.MethodPost, path, in, out)
	if errors.Is(err, secretstore.ErrUnavailable) {
		return fmt.Errorf("transit KEK %s: %w", t.id, err)
	}
	if s := statusOf(err); s == http.StatusNotFound || (s == http.StatusBadRequest && vaultSays(err, "encryption key not found")) {
		return fmt.Errorf("transit KEK %s: %w: %w: %w", t.id, kek.ErrService, kek.ErrKeyMissing, err)
	}
	if op == "decrypt" && statusOf(err) == http.StatusBadRequest {
		return fmt.Errorf("transit KEK %s: %w: %w: %w", t.id, kek.ErrService, kek.ErrRefused, err)
	}
	if err != nil {
		return fmt.Errorf("transit KEK %s: %w: %w", t.id, kek.ErrService, err)
	}
	if status == http.StatusNotFound {
		return fmt.Errorf("transit KEK %s: %w: %w: vault POST %s: 404 (no such mount or key)", t.id, kek.ErrService, kek.ErrKeyMissing, path)
	}
	return nil
}

func vaultSays(err error, msg string) bool {
	var ve *vaultError
	return errors.As(err, &ve) && slices.ContainsFunc(ve.msgs, func(m string) bool { return strings.Contains(m, msg) })
}

// WrapVersion implements kek.Versioned: the N of a "vault:vN:…" ciphertext.
// Vault always wraps at the latest version, so no row is ever ahead of
// LatestVersion and equality is all -rewrap needs.
func (t *Transit) WrapVersion(wrapped []byte) (string, error) {
	rest, ok := strings.CutPrefix(string(wrapped), "vault:v")
	if ok {
		num, _, found := strings.Cut(rest, ":")
		if n, err := strconv.Atoi(num); found && err == nil && n > 0 {
			return strconv.Itoa(n), nil
		}
	}
	return "", errors.New("no Transit ciphertext (want vault:v<N>:…)")
}

// LatestVersion implements kek.Versioned. It wraps a probe data key, which
// Vault always does under the latest version: no read on keys/ is needed.
func (t *Transit) LatestVersion(ctx context.Context) (string, error) {
	dek := make([]byte, kek.DEKSize)
	if _, err := rand.Read(dek); err != nil {
		return "", err
	}
	w, err := t.Wrap(ctx, dek, kek.Bind("", probeName))
	if err != nil {
		return "", err
	}
	return t.WrapVersion(w)
}
