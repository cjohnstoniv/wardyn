// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package vaultkv

import (
	"bytes"
	"encoding/base64"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/secretstore/kek"
	"github.com/cjohnstoniv/wardyn/internal/secretstore/kek/kektest"
)

func testDEK() []byte { return bytes.Repeat([]byte{7}, kek.DEKSize) }

// A wrap is bound to its row by associated_data: the same data key does not
// unwrap for another owner or another name, and the refusal is definitive.
func TestTransit_WrapIsBoundToItsRow(t *testing.T) {
	f := newFakeVault(t)
	tr := newFakeTransit(t, f)
	ctx := t.Context()
	if tr.ID() != "transit:transit/wardyn" {
		t.Fatalf("ID = %q", tr.ID())
	}
	// The {host} of SETUP_CHECK.KEK_SERVICE is the Transit address's host.
	if want := "Vault Transit at " + strings.TrimPrefix(f.srv.URL, "http://"); tr.Describe() != want {
		t.Fatalf("Describe = %q, want %q", tr.Describe(), want)
	}
	w, err := tr.Wrap(ctx, testDEK(), kek.Bind("alice", "pat"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(w), "vault:v1:") {
		t.Fatalf("wrap = %q, want a Transit ciphertext", w)
	}
	got, err := tr.Unwrap(ctx, w, kek.Bind("alice", "pat"))
	if err != nil || !bytes.Equal(got, testDEK()) {
		t.Fatalf("Unwrap = (%x, %v)", got, err)
	}
	for _, b := range []map[string]string{kek.Bind("bob", "pat"), kek.Bind("alice", "other"), kek.Bind("", "pat")} {
		_, err := tr.Unwrap(ctx, w, b)
		if err == nil || errors.Is(err, secretstore.ErrUnavailable) {
			t.Fatalf("Unwrap under %v = %v; want a definitive refusal", b, err)
		}
	}
	if _, err := tr.Wrap(ctx, testDEK(), map[string]string{kek.BindOwner: "alice"}); err == nil {
		t.Fatal("Wrap accepted a bind with no name")
	}
}

// Boot refuses a key that does not bind associated_data (a key type that
// ignores it): a database writer could otherwise move a data key between rows.
func TestTransit_BootRefusesAKeyThatIgnoresAssociatedData(t *testing.T) {
	f := newFakeVault(t)
	f.transitKey("wardyn")
	f.transit.ignoreAD = true
	_, err := openFakeTransit(t, f)
	if err == nil || !strings.Contains(err.Error(), "does not bind a wrap to its row") {
		t.Fatalf("NewTransit over a key that ignores associated_data = %v; want a refusal", err)
	}
}

// Boot accepts the moved-row probe only when Vault refuses it as a failed authentication. Any other
// answer (403, a missing key, another 400, a decrypt that is no data key) leaves the row binding unproven.
func TestTransit_BootJudgesTheMovedRowProbeByItsRefusal(t *testing.T) {
	fail400 := func(msg string) func(http.ResponseWriter) {
		return func(w http.ResponseWriter) { fail(w, http.StatusBadRequest, msg) }
	}
	for _, c := range []struct {
		name   string
		answer func(http.ResponseWriter)
		want   string // "" = boot succeeds
	}{
		{"aes-gcm authentication failure", fail400("cipher: message authentication failed"), ""},
		{"chacha authentication failure", fail400("chacha20poly1305: message authentication failed"), ""},
		{"access denied", func(w http.ResponseWriter) { fail(w, http.StatusForbidden, "permission denied") }, "permission denied"},
		{"key not found", fail400("encryption key not found"), "encryption key not found"},
		{"unrelated 400", fail400("invalid ciphertext"), "invalid ciphertext"},
		{"malformed success", func(w http.ResponseWriter) {
			reply(w, http.StatusOK, map[string]any{"data": map[string]any{"plaintext": "not-a-data-key"}})
		}, "did not answer"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFakeVault(t)
			f.transitKey("wardyn")
			f.transit.movedAnswer = c.answer
			_, err := openFakeTransit(t, f)
			if c.want == "" {
				if err != nil {
					t.Fatalf("NewTransit with a genuine authentication refusal = %v; want boot", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), "unproven") || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("NewTransit with the probe answered %q = %v; want a boot refusal naming %q", c.name, err, c.want)
			}
		})
	}
}

// Boot fails closed on a missing key or an unreachable Vault.
func TestTransit_BootFailsClosed(t *testing.T) {
	f := newFakeVault(t)
	if _, err := openFakeTransit(t, f); err == nil || !strings.Contains(err.Error(), "encryption key not found") {
		t.Fatalf("NewTransit with no key = %v", err)
	}
	f.transitKey("wardyn")
	for _, bad := range []struct{ mount, key string }{{"transit", "a/b"}, {"transit", ""}, {"../x", "wardyn"}} {
		if _, err := NewTransit(t.Context(), Config{Addr: f.srv.URL, Auth: AuthTokenFile, TokenFile: writeFile(t, "x")}, bad.mount, bad.key); err == nil {
			t.Errorf("NewTransit(%q, %q) accepted a bad path", bad.mount, bad.key)
		}
	}
	f.srv.Close()
	if _, err := openFakeTransit(t, f); err == nil {
		t.Fatal("NewTransit against a closed server succeeded")
	}
}

// 5xx is transient (the K8 grace applies); 403 and a retired version are
// definitive, so revoking access or retiring a version bites at once.
func TestTransit_Classification(t *testing.T) {
	f := newFakeVault(t)
	tr := newFakeTransit(t, f)
	ctx := t.Context()
	w, err := tr.Wrap(ctx, testDEK(), kek.Bind("", "k"))
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.force = []int{503, 503, 503, 503}
	f.mu.Unlock()
	if _, err := tr.Unwrap(ctx, w, kek.Bind("", "k")); !errors.Is(err, secretstore.ErrUnavailable) {
		t.Fatalf("Unwrap while sealed = %v; want ErrUnavailable", err)
	}
	f.mu.Lock()
	f.revoked = true
	f.mu.Unlock()
	if _, err := tr.Unwrap(ctx, w, kek.Bind("", "k")); err == nil || errors.Is(err, secretstore.ErrUnavailable) || !strings.Contains(err.Error(), "403") || !errors.Is(err, kek.ErrAccess) {
		t.Fatalf("Unwrap with the policy revoked = %v; want a definitive 403 that is kek.ErrAccess", err)
	}
	f.mu.Lock()
	f.revoked = false
	f.transit.minDecrypt = 2
	f.mu.Unlock()
	if _, err := tr.Unwrap(ctx, w, kek.Bind("", "k")); err == nil || errors.Is(err, secretstore.ErrUnavailable) || !strings.Contains(err.Error(), "too old") || errors.Is(err, kek.ErrAccess) || !errors.Is(err, kek.ErrRefused) {
		t.Fatalf("Unwrap of a retired version = %v; want a definitive refusal that is kek.ErrRefused", err)
	}
	// A key or mount the service no longer holds is about the service, not the row.
	f.mu.Lock()
	f.transit.minDecrypt = 0
	f.transit.name = "other"
	f.mu.Unlock()
	if _, err := tr.Unwrap(ctx, w, kek.Bind("", "k")); err == nil || !errors.Is(err, kek.ErrKeyMissing) || errors.Is(err, kek.ErrAccess) || errors.Is(err, secretstore.ErrUnavailable) {
		t.Fatalf("Unwrap under a key Vault does not hold = %v; want kek.ErrKeyMissing and neither ErrAccess nor ErrUnavailable", err)
	}
	// A row that holds no Transit ciphertext never reaches Vault.
	before := f.callCount("POST transit/decrypt")
	if _, err := tr.Unwrap(ctx, []byte("local-wrap-bytes"), kek.Bind("", "k")); err == nil || !errors.Is(err, kek.ErrRefused) {
		t.Fatalf("Unwrap of a non-Transit blob = %v; want kek.ErrRefused, as for any other wrap Transit does not open", err)
	}
	if f.callCount("POST transit/decrypt") != before {
		t.Fatal("Unwrap sent a non-Transit blob to Vault")
	}
}

// Every 400 Vault gives a decrypt is its refusal, not proof about the row: a different Vault with the
// same mount and key name answers "message authentication failed", a version it never had "invalid
// ciphertext". Both are kek.ErrRefused, as a retired version is, so a reader fails closed instead of
// destroying anything.
func TestTransit_DecryptRefusalsAreTheServices(t *testing.T) {
	ctx := t.Context()
	other := newFakeTransit(t, newFakeVault(t))
	f := newFakeVault(t)
	tr := newFakeTransit(t, f)
	elsewhere, err := other.Wrap(ctx, testDEK(), kek.Bind("", "k"))
	if err != nil {
		t.Fatal(err)
	}
	mine, err := tr.Wrap(ctx, testDEK(), kek.Bind("", "k"))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		what, says string
		wrap       []byte
	}{
		{"a wrap another Vault made under the same mount and key name", "message authentication failed", elsewhere},
		{"a wrap naming a version this Vault never had", "invalid ciphertext", []byte("vault:v9:" + strings.SplitN(string(mine), ":", 3)[2])},
	} {
		_, err := tr.Unwrap(ctx, c.wrap, kek.Bind("", "k"))
		if err == nil || !strings.Contains(err.Error(), c.says) || !errors.Is(err, kek.ErrRefused) || !errors.Is(err, kek.ErrService) ||
			errors.Is(err, secretstore.ErrUnavailable) || errors.Is(err, kek.ErrAccess) || errors.Is(err, kek.ErrKeyMissing) {
			t.Errorf("Unwrap of %s = %v; want Vault's %q as kek.ErrRefused and kek.ErrService only", c.what, err, c.says)
		}
	}
	// A key Vault does not hold stays kek.ErrKeyMissing.
	f.mu.Lock()
	f.transit.name = "other"
	f.mu.Unlock()
	if _, err := tr.Unwrap(ctx, mine, kek.Bind("", "k")); !errors.Is(err, kek.ErrKeyMissing) || errors.Is(err, kek.ErrRefused) {
		t.Errorf("Unwrap under a key Vault does not hold = %v; want kek.ErrKeyMissing, not kek.ErrRefused", err)
	}
}

// A decrypt status nothing classifies (a DR secondary's 472, a performance standby's 473, an Enterprise
// 412) is Vault's answer, not proof about the row: never kek.ErrCorrupt, and not transient either.
func TestTransit_UnclassifiedDecryptAnswersAreNotCorrupt(t *testing.T) {
	f := newFakeVault(t)
	tr := newFakeTransit(t, f)
	ctx := t.Context()
	w, err := tr.Wrap(ctx, testDEK(), kek.Bind("", "k"))
	if err != nil {
		t.Fatal(err)
	}
	for _, code := range []int{472, 473, 412} {
		f.mu.Lock()
		f.force = []int{code}
		f.mu.Unlock()
		_, err := tr.Unwrap(ctx, w, kek.Bind("", "k"))
		if err == nil || !errors.Is(err, kek.ErrService) || errors.Is(err, kek.ErrCorrupt) || errors.Is(err, secretstore.ErrUnavailable) {
			t.Errorf("Unwrap answered %d = %v; want kek.ErrService, not kek.ErrCorrupt", code, err)
		}
	}
	for _, c := range []struct {
		what string
		wrap []byte
	}{{"a non-Transit blob", []byte("local-wrap-bytes")}, {"a wrap under another row", w}} {
		if _, err := tr.Unwrap(ctx, c.wrap, kek.Bind("bob", "k")); err == nil || errors.Is(err, kek.ErrCorrupt) {
			t.Errorf("Unwrap of %s = %v; Transit never answers kek.ErrCorrupt", c.what, err)
		}
	}
}

// A rotation moves new wraps to the latest version; older wraps still unwrap
// until min_decryption_version retires them.
func TestTransit_Versions(t *testing.T) {
	f := newFakeVault(t)
	tr := newFakeTransit(t, f)
	ctx := t.Context()
	w1, _ := tr.Wrap(ctx, testDEK(), kek.Bind("", "k"))
	f.rotateTransit()
	if n, err := tr.LatestVersion(ctx); err != nil || n != "2" {
		t.Fatalf("LatestVersion = (%q, %v), want 2", n, err)
	}
	if n, err := tr.WrapVersion(w1); err != nil || n != "1" {
		t.Fatalf("WrapVersion(w1) = (%q, %v), want 1", n, err)
	}
	w2, _ := tr.Wrap(ctx, testDEK(), kek.Bind("", "k"))
	if n, _ := tr.WrapVersion(w2); n != "2" {
		t.Fatalf("a wrap after the rotation names v%s, want v2", n)
	}
	if _, err := tr.Unwrap(ctx, w1, kek.Bind("", "k")); err != nil {
		t.Fatalf("v1 wrap after a rotation: %v", err)
	}
	for _, bad := range []string{"vault:v0:x", "vault:vx:y", "vault:v3", "age-encryption.org/v1"} {
		if _, err := tr.WrapVersion([]byte(bad)); err == nil {
			t.Errorf("WrapVersion(%q) accepted it", bad)
		}
	}
}

// The request carries the row's binding as associated_data: base64 of
// kek.WrapAAD under this key's id.
func TestTransit_SendsAssociatedData(t *testing.T) {
	f := newFakeVault(t)
	tr := newFakeTransit(t, f)
	if _, err := tr.Wrap(t.Context(), testDEK(), kek.Bind("alice", "pat")); err != nil {
		t.Fatal(err)
	}
	want, _ := kek.WrapAAD(kek.Bind("alice", "pat"), tr.ID())
	f.mu.Lock()
	defer f.mu.Unlock()
	ads := f.transit.ads
	if len(ads) == 0 || ads[len(ads)-1] != base64.StdEncoding.EncodeToString(want) {
		t.Fatalf("associated_data sent = %q; want base64 of kek.WrapAAD", ads)
	}
}

// The fake Transit engine held to the KEK contract, with every hook: a
// rotation, min_decryption_version, a sealed Vault and a deleted key.
func TestTransit_KEKConformance(t *testing.T) {
	f := newFakeVault(t)
	f.transitKey("wardyn")
	set := func(fn func()) {
		f.mu.Lock()
		defer f.mu.Unlock()
		fn()
	}
	kektest.Run(t, func(t *testing.T) kek.KEK {
		tr, err := openFakeTransit(t, f)
		if err != nil {
			t.Fatalf("NewTransit: %v", err)
		}
		return tr
	}, kektest.Hooks{
		Rotate: func(*testing.T) { f.rotateTransit() },
		Retire: func(t *testing.T, keep string) { set(func() { f.transit.minDecrypt = minDecryption(t, keep) }) },
		Unreachable: func(*testing.T) func() {
			set(func() { f.force = slices.Repeat([]int{http.StatusServiceUnavailable}, 100) })
			return func() { set(func() { f.force = nil }) }
		},
		Disable: func(*testing.T) { set(func() { f.transit.name = "" }) },
	})
}

// A wrap names its key: the same key material under another key name does not
// unwrap it, because the kek_id is part of the associated data. A boot key
// wrapped under the platform key therefore never opens under the credential
// key, nor a credential's wrap under the platform key.
func TestTransit_WrapIsBoundToItsKeyID(t *testing.T) {
	fc, fp := newFakeVault(t), newFakeVault(t)
	cred := newFakeTransit(t, fc)
	plat := newFakeTransitKey(t, fp, "wardyn-platform")
	// Same key bytes behind both names, so only the kek_id tells them apart.
	fc.mu.Lock()
	fp.mu.Lock()
	fp.transit.versions = fc.transit.versions
	fp.mu.Unlock()
	fc.mu.Unlock()
	ctx := t.Context()
	bind := kek.Bind("", "wardyn-signing-key")
	for _, c := range []struct {
		name           string
		wrapper, other *Transit
	}{{"platform to credential", plat, cred}, {"credential to platform", cred, plat}} {
		w, err := c.wrapper.Wrap(ctx, testDEK(), bind)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := c.wrapper.Unwrap(ctx, w, bind); err != nil || !bytes.Equal(got, testDEK()) {
			t.Fatalf("%s: own Unwrap = (%x, %v)", c.name, got, err)
		}
		if _, err := c.other.Unwrap(ctx, w, bind); err == nil || errors.Is(err, secretstore.ErrUnavailable) {
			t.Fatalf("%s: Unwrap under the other key = %v; want a definitive refusal", c.name, err)
		}
	}
}

// The platform key's refusals name the platform settings, not the credential
// key's.
func TestNewPlatformTransit_RefusalsNameThePlatformSettings(t *testing.T) {
	cfg := Config{Addr: "http://127.0.0.1:1", Auth: AuthKubernetes, AuthMount: "kubernetes", K8sTokenFile: writeFile(t, "x")}
	_, err := NewPlatformTransit(t.Context(), cfg, "transit", "a/b")
	if err == nil || !strings.Contains(err.Error(), "WARDYN_VAULT_TRANSIT_KEY_PLATFORM \"a/b\"") {
		t.Fatalf("a bad platform key = %v", err)
	}
	_, err = NewPlatformTransit(t.Context(), cfg, "transit", "wardyn-platform")
	if err == nil || !strings.Contains(err.Error(), "WARDYN_VAULT_ROLE_PLATFORM is required") {
		t.Fatalf("no platform role = %v", err)
	}
	if _, err = NewTransit(t.Context(), cfg, "transit", "a/b"); err == nil || !strings.Contains(err.Error(), "WARDYN_VAULT_TRANSIT_KEY \"a/b\"") {
		t.Fatalf("a bad credential key = %v", err)
	}
}

// minDecryption is the min_decryption_version that refuses every version but
// keep, the kektest Retire hook's contract: Vault always wraps at the latest
// version, so no newer one exists. keep "" (undo) is 1.
func minDecryption(t *testing.T, keep string) int {
	if keep == "" {
		return 1
	}
	n, err := strconv.Atoi(keep)
	if err != nil {
		t.Fatalf("Retire(%q): not a Transit version", keep)
	}
	return n
}
