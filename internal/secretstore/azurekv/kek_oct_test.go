// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package azurekv

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/secretstore/kek"
	"github.com/cjohnstoniv/wardyn/internal/secretstore/kek/kektest"
)

// Not live-qualified by the project: every test here runs against the fake key
// service (fakekeys_test.go), never a real Key Vault Premium or Managed HSM.
// The operator qualifies the feature (docs/operations/secrets-and-keys.md).

// octFake is a fake vault holding an oct-HSM wrapping key and a signing key of
// signKind: "p256" (ES256), or "octsign" for a signing key the binding refuses.
func octFake(t *testing.T, signKind string) *fakeKV {
	t.Helper()
	f := newFakeKV(t)
	f.addKey(fakeWrapKey, "octwrap", nil)
	f.addKey(fakeSignKey, signKind, nil)
	return f
}

// The fake's AES key wrap is RFC 3394 (section 4.6: 256-bit KEK, 256 bits of
// key data), so a fake-only pass is not a pass against a private rule.
func TestFake_AESKeyWrapVector(t *testing.T) {
	key, _ := hex.DecodeString("000102030405060708090A0B0C0D0E0F101112131415161718191A1B1C1D1E1F")
	plain, _ := hex.DecodeString("00112233445566778899AABBCCDDEEFF000102030405060708090A0B0C0D0E0F")
	want := "28C9F404C4B810F4CBCCB35CFB87F8263F5786E2D80ED326CBC7F0E71A99F43BFB988B9B7A02DD21"
	got, err := aesKeyWrap(key, plain)
	if err != nil || !strings.EqualFold(hex.EncodeToString(got), want) {
		t.Fatalf("aesKeyWrap = (%x, %v); want %s", got, err, want)
	}
	back, err := aesKeyUnwrap(key, got)
	if err != nil || hex.EncodeToString(back) != hex.EncodeToString(plain) {
		t.Fatalf("aesKeyUnwrap = (%x, %v)", back, err)
	}
}

// PQ-3: the Key Vault KEK over an oct-HSM wrapping key, held to the KEK
// contract with every hook, under the ES256 binding.
func TestKEKOct_Conformance(t *testing.T) {
	f := octFake(t, "p256")
	kektest.Run(t, func(t *testing.T) kek.KEK { return newFakeKEK(t, f) }, kektest.Hooks{
		Rotate: func(*testing.T) { f.rotateKey(fakeWrapKey); f.rotateKey(fakeSignKey) },
		Retire: func(t *testing.T, keep string) {
			if keep == "" {
				f.enableAll(fakeWrapKey)
				f.enableAll(fakeSignKey)
				return
			}
			wv, sv, ok := strings.Cut(keep, "/")
			if !ok {
				t.Fatalf("Retire(%q): not a Key Vault version pair", keep)
			}
			f.disableAllBut(fakeWrapKey, wv)
			f.disableAllBut(fakeSignKey, sv)
		},
		Unreachable: func(*testing.T) func() {
			f.mu.Lock()
			f.force = slices.Repeat([]int{http.StatusServiceUnavailable}, 100)
			f.mu.Unlock()
			return func() { f.mu.Lock(); f.force = nil; f.mu.Unlock() }
		},
		Disable: func(*testing.T) { f.disableAllBut(fakeWrapKey, ""); f.disableAllBut(fakeSignKey, "") },
	})
}

// The v2 wrap is the same five fields as v1: label, both versions, the 40-byte
// AES key wrap and the 64-byte ES256 signature. A v2 wrap is not RSA only when
// the key service reports its wrapping version as oct-HSM; a v1 wrap, a v2
// label with a malformed envelope, and a blob nobody can read count as RSA.
func TestKEKOct_BlobFormat(t *testing.T) {
	f := octFake(t, "p256")
	k := newFakeKEK(t, f)
	bind := kek.Bind("", "k")
	w := kektest.Wrap(t, k, kektest.DEK(t), bind)
	fs := wrapFields(t, w)
	wv, sv := f.latestKey(fakeWrapKey).id, f.latestKey(fakeSignKey).id
	if fs[0] != blobLabelOct || fs[1] != wv || fs[2] != sv || len(fs[3]) != 40 || len(fs[4]) != 64 {
		t.Fatalf("wrap fields = %q, %q, %q, %d-byte c, %d-byte sig; want %q, %q, %q, 40, 64", fs[0], fs[1], fs[2], len(fs[3]), len(fs[4]), blobLabelOct, wv, sv)
	}
	if got, err := k.WrapVersion(w); err != nil || got != wv+"/"+sv {
		t.Fatalf("WrapVersion = (%q, %v); want %q", got, err, wv+"/"+sv)
	}
	ctx := t.Context()
	if got := k.ClassifyWrap(ctx, w); got != kek.WrapNotRSA {
		t.Errorf("ClassifyWrap(v2 wrap under an oct-HSM key) = %v; want WrapNotRSA", got)
	}
	// RSA only on proof it is RSA; anything unreadable is unknown, neither RSA nor clear.
	for name, tc := range map[string]struct {
		blob []byte
		want kek.WrapClass
	}{
		"a v1 wrap":                    {kek.Encode(blobLabel, strings.Repeat("a", 32), strings.Repeat("b", 32), strings.Repeat("c", 384), strings.Repeat("d", 64)), kek.WrapRSA},
		"garbage":                      {[]byte("garbage"), kek.WrapUnknown},
		"nil":                          {nil, kek.WrapUnknown},
		"a v1 label, malformed":        {kek.Encode(blobLabel, "a", "b", "c", "d"), kek.WrapUnknown},
		"a v2 label and no fields":     {kek.Encode(blobLabelOct), kek.WrapUnknown},
		"a v2 label, short envelope":   {kek.Encode(blobLabelOct, fs[1], fs[2]), kek.WrapUnknown},
		"a v2 label, short ciphertext": {kek.Encode(blobLabelOct, fs[1], fs[2], "x", fs[4]), kek.WrapUnknown},
		"a v2 label naming no key":     {kek.Encode(blobLabelOct, strings.Repeat("0", 32), fs[2], fs[3], fs[4]), kek.WrapUnknown},
		"a newer label":                {kek.Encode("wardyn/kek/azurekv/v3", fs[1], fs[2], fs[3], fs[4]), kek.WrapUnknown},
	} {
		if got := k.ClassifyWrap(ctx, tc.blob); got != tc.want {
			t.Errorf("ClassifyWrap(%s) = %v; want %v", name, got, tc.want)
		}
	}
	// A v2 label over a version the service reports as RSA is RSA, and over a
	// generic oct key is unknown: the label alone is not the proof.
	rsaF := newFakeKV(t)
	rsaF.addKey(fakeWrapKey, "rsa3072", nil)
	rsaF.addKey(fakeSignKey, "p256", nil)
	rk := newFakeKEK(t, rsaF)
	if got := rk.ClassifyWrap(ctx, kek.Encode(blobLabelOct, rsaF.latestKey(fakeWrapKey).id, rsaF.latestKey(fakeSignKey).id, fs[3], fs[4])); got != kek.WrapRSA {
		t.Errorf("ClassifyWrap(a v2 label over an RSA key version) = %v; want WrapRSA", got)
	}
	// A newer label is the newer-wardynd refusal, not proof about the row.
	_, err := k.Unwrap(ctx, kek.Encode("wardyn/kek/azurekv/v3", fs[1], fs[2], fs[3], fs[4]), bind)
	if err == nil || !strings.Contains(err.Error(), "newer wardynd") || errors.Is(err, kek.ErrCorrupt) {
		t.Fatalf("Unwrap of a v3 wrap = %v; want the newer-wardynd refusal, not kek.ErrCorrupt", err)
	}
	// A v1-sized ciphertext under the v2 label is malformed.
	_, err = k.Unwrap(ctx, kek.Encode(blobLabelOct, fs[1], fs[2], strings.Repeat("x", 384), fs[4]), bind)
	if !errors.Is(err, kek.ErrCorrupt) {
		t.Fatalf("Unwrap of a v2 wrap with a 384-byte ciphertext = %v; want kek.ErrCorrupt", err)
	}
	// A 32-byte signature (an HMAC tag) is malformed: the binding is ES256 only.
	_, err = k.Unwrap(ctx, kek.Encode(blobLabelOct, fs[1], fs[2], fs[3], strings.Repeat("s", 32)), bind)
	if !errors.Is(err, kek.ErrCorrupt) {
		t.Fatalf("Unwrap of a v2 wrap with a 32-byte signature = %v; want kek.ErrCorrupt", err)
	}
}

// Only A256KW wraps and unwraps and only ES256 signs are ever sent: never RSA,
// never an HMAC, never an encrypt or decrypt of the data key.
func TestKEKOct_OnlyAES256KWAndES256(t *testing.T) {
	f := octFake(t, "p256")
	k := newFakeKEK(t, f)
	dek, bind := kektest.DEK(t), kek.Bind("alice", "pat")
	w := kektest.Wrap(t, k, dek, bind)
	f.rotateKey(fakeWrapKey)
	kektest.MustUnwrap(t, k, w, dek, bind)
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.keyOps) == 0 {
		t.Fatal("no crypto call was logged")
	}
	for _, c := range f.keyOps {
		if c != "wrapkey A256KW" && c != "unwrapkey A256KW" && c != "sign ES256" {
			t.Errorf("crypto call %q; want only A256KW wrap/unwrap and sign ES256", c)
		}
	}
}

// Wrong-row refusal: a wrap moved onto another row, a forged wrap, and one
// signed by no key are refused before any unwrapkey call. The check is local
// ES256, so a warm signing-key cache makes no call at all, and a cold one
// (a version this process has not seen) costs one GET of that version, never a
// sign and never an unwrapkey.
func TestKEKOct_WrongRowAndForgedWrapsAreRefusedBeforeUnwrap(t *testing.T) {
	f := octFake(t, "p256")
	k := newFakeKEK(t, f)
	w := kektest.Wrap(t, k, kektest.DEK(t), kek.Bind("alice", "pat"))
	fs := wrapFields(t, w)
	cases := map[string]struct {
		wrapped []byte
		bind    map[string]string
	}{
		"moved to another row": {w, kek.Bind("bob", "pat")},
		"zero signature":       {kek.Encode(blobLabelOct, fs[1], fs[2], fs[3], string(make([]byte, len(fs[4])))), kek.Bind("alice", "pat")},
		"another ciphertext":   {kek.Encode(blobLabelOct, fs[1], fs[2], strings.Repeat("c", 40), fs[4]), kek.Bind("alice", "pat")},
	}
	check := func(t *testing.T, k *KEK, what string, wantCalls int) {
		t.Helper()
		for name, blob := range cases {
			f.resetCalls()
			_, err := k.Unwrap(t.Context(), blob.wrapped, blob.bind)
			kektest.Definitive(t, what+" Unwrap "+name, err)
			if !errors.Is(err, kek.ErrCorrupt) || !strings.Contains(err.Error(), "not signed for this row") {
				t.Errorf("%s Unwrap %s = %v; want the signature refusal as kek.ErrCorrupt", what, name, err)
			}
			if f.cryptoCalls("unwrapkey") != 0 || f.cryptoCalls("sign") != 0 {
				t.Errorf("%s Unwrap %s made crypto calls %v; want none", what, name, f.keyOps)
			}
			if len(f.calls) > wantCalls {
				t.Errorf("%s Unwrap %s made calls %v; want at most %d", what, name, f.calls, wantCalls)
			}
		}
	}
	t.Run("warm key cache", func(t *testing.T) { check(t, k, "warm", 0) })
	t.Run("cold key cache", func(t *testing.T) {
		// A fresh KEK has seen only the latest signing version, so after a
		// rotation the old wrap's version is one it must fetch: one GET, once.
		f.rotateKey(fakeSignKey)
		cold, err := openFakeKEK(t, f)
		if err != nil {
			t.Fatal(err)
		}
		f.resetCalls()
		_, err = cold.Unwrap(t.Context(), w, kek.Bind("bob", "pat"))
		if !errors.Is(err, kek.ErrCorrupt) || f.cryptoCalls("unwrapkey") != 0 || f.cryptoCalls("sign") != 0 {
			t.Fatalf("cold Unwrap of a moved wrap = %v with crypto calls %v; want kek.ErrCorrupt and none", err, f.keyOps)
		}
		if len(f.calls) != 1 || !strings.HasPrefix(f.calls[0], "GET ") || !strings.Contains(f.calls[0], fs[2]) {
			t.Fatalf("cold Unwrap made calls %v; want one GET of signing version %s", f.calls, fs[2])
		}
		check(t, cold, "once fetched", 0)
	})
}

// Boot refuses, by name, an oct wrapping key that is not AES-256 (the probe's
// A256KW is refused), one whose key_ops reach decrypt, and an RSA wrapping key
// and an oct signing key: the binding is ES256 only. A generic oct key, which
// attests no HSM custody, is refused for the wrapping key.
func TestKEKOct_BootRefusesUnfitKeys(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		prep       func(f *fakeKV)
	}{
		{"oct key of 128 bits", "BadParameter", func(f *fakeKV) { f.addKey(fakeWrapKey, "octwrap128", nil) }},
		{"wrapping key may decrypt", "key_ops", func(f *fakeKV) { f.addKey(fakeWrapKey, "octwrap", []string{"wrapKey", "unwrapKey", "decrypt"}) }},
		{"wrapping key may sign", "key_ops", func(f *fakeKV) { f.addKey(fakeWrapKey, "octwrap", []string{"wrapKey", "unwrapKey", "sign"}) }},
		{"signing key may wrap", "key_ops", func(f *fakeKV) { f.addKey(fakeSignKey, "octsign", []string{"sign", "verify", "wrapKey"}) }},
		{"exportable", "exportable", func(f *fakeKV) { f.editLatest(fakeWrapKey, func(v *fakeKeyVersion) { v.exportable = true }) }},
		{"oct-HSM signing key (HS256)", "an oct key (HS256) is not accepted", func(f *fakeKV) { f.addKey(fakeSignKey, "octsign", nil) }},
		{"RSA wrapping key beside an oct signing key", "an oct key (HS256) is not accepted", func(f *fakeKV) {
			f.addKey(fakeWrapKey, "rsa3072", nil)
			f.addKey(fakeSignKey, "octsign", nil)
		}},
		{"generic oct wrapping key", "does not attest HSM custody", func(f *fakeKV) { f.addKey(fakeWrapKey, "octgeneric", nil) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := octFake(t, "p256")
			tc.prep(f)
			k, err := openFakeKEK(t, f)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("NewKEK = (%v, %v); want a refusal containing %q", k, err, tc.want)
			}
		})
	}
}

// An RBAC failure is a named error, ErrRoleMissing and kek.ErrAccess, naming
// the data action and the key the custom role lacks: read, wrap and unwrap on
// the oct key, read and sign on the signing key. A disabled key's 403 is not one.
func TestKEKOct_RoleFailureIsNamed(t *testing.T) {
	for _, tc := range []struct {
		deny, action string
		boot         bool
	}{
		{fakeWrapKey + "/get", "keys/read on key " + fakeWrapKey, true},
		{fakeSignKey + "/get", "keys/read on key " + fakeSignKey, true},
		{fakeWrapKey + "/wrapkey", "keys/wrap/action on key " + fakeWrapKey, true},
		{fakeSignKey + "/sign", "keys/sign/action on key " + fakeSignKey, true},
		{fakeWrapKey + "/unwrapkey", "keys/unwrap/action on key " + fakeWrapKey, false},
	} {
		t.Run(tc.deny, func(t *testing.T) {
			f := octFake(t, "p256")
			k := newFakeKEK(t, f)
			dek, bind := kektest.DEK(t), kek.Bind("alice", "pat")
			w := kektest.Wrap(t, k, dek, bind)
			f.mu.Lock()
			f.rbacDeny = map[string]bool{tc.deny: true}
			f.mu.Unlock()
			var err error
			if tc.boot {
				if _, err = openFakeKEK(t, f); err == nil {
					t.Fatal("NewKEK under a role that lacks " + tc.deny + " booted")
				}
			} else {
				_, err = k.Unwrap(t.Context(), w, bind)
			}
			if !errors.Is(err, ErrRoleMissing) || !errors.Is(err, kek.ErrAccess) || !errors.Is(err, kek.ErrService) || errors.Is(err, secretstore.ErrUnavailable) || !strings.Contains(err.Error(), tc.action) {
				t.Fatalf("with %s denied: %v; want ErrRoleMissing, ErrAccess and ErrService naming %q", tc.deny, err, tc.action)
			}
			kektest.Definitive(t, "a role refusal", err)
		})
	}
	t.Run("disabled key", func(t *testing.T) {
		f := octFake(t, "p256")
		k := newFakeKEK(t, f)
		w := kektest.Wrap(t, k, kektest.DEK(t), kek.Bind("a", "b"))
		f.disableAllBut(fakeWrapKey, "")
		_, err := k.Unwrap(t.Context(), w, kek.Bind("a", "b"))
		if err == nil || errors.Is(err, ErrRoleMissing) {
			t.Fatalf("Unwrap on a disabled key = %v; want a refusal that is not ErrRoleMissing", err)
		}
	})
}

// A Managed HSM key id is accepted and asks Entra for Managed HSM's audience,
// not Key Vault's; a Key Vault KEK never sends the HSM scope. The fake is
// loopback, so the audience is forced the way a managedhsm.azure.net host
// selects it.
func TestKEKOct_ManagedHSMAudience(t *testing.T) {
	for _, tc := range []struct {
		name, host string
		want       bool
	}{
		{"vault", "kv.vault.azure.net", false},
		{"hsm", "pool.managedhsm.azure.net", true},
		{"hsm upper-case", "POOL.managedhsm.azure.net", true},
	} {
		c, err := newClient(Config{VaultURL: "https://" + tc.host, Auth: AuthManagedIdentity, Timeout: time.Second})
		if err != nil || c.hsm != tc.want {
			t.Fatalf("%s: client hsm = (%v, %v); want %v", tc.name, c != nil && c.hsm, err, tc.want)
		}
		if (c.scope() == hsmScope) != tc.want || (c.resource() == hsmResource) != tc.want {
			t.Errorf("%s: scope %q, resource %q", tc.name, c.scope(), c.resource())
		}
	}
	if id, err := KeyIdentity("S", "https://Pool.managedhsm.azure.net/keys/Wrap-Key"); err != nil || id != "pool.managedhsm.azure.net/wrap-key" {
		t.Fatalf("KeyIdentity of a Managed HSM key = (%q, %v)", id, err)
	}

	f := octFake(t, "p256")
	f.scope = hsmScope
	k, err := openFakeKEK(t, f, func(c *KEKConfig) { c.hsm = true })
	if err != nil {
		t.Fatalf("NewKEK for Managed HSM's audience = %v", err)
	}
	if f.lastScope != hsmScope || !strings.HasPrefix(k.Describe(), "Managed HSM ") {
		t.Fatalf("scope asked %q, Describe %q; want %q and a Managed HSM name", f.lastScope, k.Describe(), hsmScope)
	}
	if _, err := openFakeKEK(t, f); err == nil {
		t.Fatal("a Key Vault KEK booted against a service that wants Managed HSM's audience")
	}
}

// tlsLink is a TLS server on a key-exchange group of its own. It answers a
// token request with a token and a wrapkey or unwrapkey per mode: "ok" a
// well-formed answer naming the key version asked for, "refused" a 403,
// "malformed" a 200 with no value, "short" a well-formed answer with a 16-byte
// value. Anything else gets `{}`.
type tlsLink struct {
	srv  *httptest.Server
	mode string
	hits atomic.Int32
}

func newTLSLink(t *testing.T, curves []tls.CurveID, mode string) *tlsLink {
	t.Helper()
	l := &tlsLink{mode: mode}
	l.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		l.hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		path := r.URL.Path
		switch {
		case strings.HasSuffix(path, "/oauth2/v2.0/token"):
			_, _ = w.Write([]byte(`{"access_token":"t","token_type":"Bearer","expires_in":3600}`))
		case strings.HasSuffix(path, "/wrapkey") || strings.HasSuffix(path, "/unwrapkey"):
			switch l.mode {
			case "refused":
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"code":"Forbidden","message":"no"}}`))
			case "ok", "short":
				n := 32
				if l.mode == "short" {
					n = 16
				}
				kid := "https://" + r.Host + strings.TrimSuffix(strings.TrimSuffix(path, "/unwrapkey"), "/wrapkey")
				_, _ = w.Write([]byte(`{"kid":"` + kid + `","value":"` + base64.RawURLEncoding.EncodeToString(make([]byte, n)) + `"}`))
			default:
				_, _ = w.Write([]byte(`{}`))
			}
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	l.srv.TLS = &tls.Config{CurvePreferences: curves}
	l.srv.StartTLS()
	t.Cleanup(l.srv.Close)
	return l
}

// The plaintext data key crosses TLS to the key service, so the key-exchange
// group is recorded from the connection that carried a wrapkey or unwrapkey to
// the vault, and from nothing else: not the identity provider's token exchange
// (a separate connection that shares the client), not a key read, not a sign.
// A wrap counts whatever the answer, since the plaintext went out. An unwrap
// counts only once a validated data key came back, except a classical group,
// which only weakens the posture and is kept at once. Unobserved is "" and
// stays so for a refused, malformed or short unwrap over a hybrid link.
func TestKEKOct_LinkGroupIsTheDataKeyConnection(t *testing.T) {
	hybrid, classical := []tls.CurveID(nil), []tls.CurveID{tls.CurveP256}
	for _, tc := range []struct {
		name       string
		vault, idp []tls.CurveID
		mode, op   string
		wantErr    bool
		observed   bool
		wantHybrid bool
	}{
		{"wrap over a hybrid vault, classical identity provider", hybrid, classical, "ok", "wrapkey", false, true, true},
		{"a refused wrap still sent the plaintext", hybrid, classical, "refused", "wrapkey", true, true, true},
		{"a refused wrap over a classical vault", classical, hybrid, "refused", "wrapkey", true, true, false},
		{"unwrap returning a data key over a hybrid vault", hybrid, classical, "ok", "unwrapkey", false, true, true},
		{"unwrap returning a data key over a classical vault, hybrid identity provider", classical, hybrid, "ok", "unwrapkey", false, true, false},
		{"a refused unwrap over a hybrid vault stays unobserved", hybrid, hybrid, "refused", "unwrapkey", true, false, false},
		{"a malformed unwrap over a hybrid vault stays unobserved", hybrid, hybrid, "malformed", "unwrapkey", true, false, false},
		{"a short unwrap over a hybrid vault stays unobserved", hybrid, hybrid, "short", "unwrapkey", true, false, false},
		{"a refused unwrap over a classical vault is kept (weaker)", classical, hybrid, "refused", "unwrapkey", true, true, false},
		{"sign over a hybrid vault records nothing", hybrid, hybrid, "ok", "sign", true, false, false},
		{"sign over a classical vault records nothing", classical, classical, "ok", "sign", true, false, false},
		{"a key read over a hybrid vault records nothing", hybrid, hybrid, "ok", "get", true, false, false},
		{"a key read over a classical vault records nothing", classical, classical, "ok", "get", true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			vault, idp := newTLSLink(t, tc.vault, tc.mode), newTLSLink(t, tc.idp, "ok")
			dir := t.TempDir()
			ca, tok := filepath.Join(dir, "ca.pem"), filepath.Join(dir, "token")
			var pemBytes []byte
			for _, l := range []*tlsLink{vault, idp} {
				pemBytes = append(pemBytes, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: l.srv.Certificate().Raw})...)
			}
			if err := os.WriteFile(ca, pemBytes, 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(tok, []byte("assertion"), 0o600); err != nil {
				t.Fatal(err)
			}
			k, err := newKEK(KEKConfig{
				Key: vault.srv.URL + "/keys/" + fakeWrapKey, SigningKey: vault.srv.URL + "/keys/" + fakeSignKey,
				Auth: AuthWorkloadIdentity, TenantID: "tenant", ClientID: "client", FederatedTokenFile: tok,
				AuthorityHost: idp.srv.URL, CACertFile: ca, Timeout: 5 * time.Second,
			})
			if err != nil {
				t.Fatal(err)
			}
			if g, h := k.LinkGroup(); g != "" || h {
				t.Fatalf("LinkGroup before any call = (%q, %v); want unobserved", g, h)
			}
			version := strings.Repeat("a", 32)
			switch tc.op {
			case "get":
				_, _, err = k.getKey(t.Context(), fakeWrapKey, "")
			default:
				_, err = k.crypt(t.Context(), fakeWrapKey, version, tc.op, "A256KW", []byte("x"))
			}
			if (err != nil) != tc.wantErr {
				t.Fatalf("%s: error = %v; want an error: %v", tc.op, err, tc.wantErr)
			}
			if idp.hits.Load() == 0 || vault.hits.Load() == 0 {
				t.Fatalf("the identity provider saw %d calls and the vault %d; want separate connections to both", idp.hits.Load(), vault.hits.Load())
			}
			g, h := k.LinkGroup()
			if (g != "") != tc.observed || h != tc.wantHybrid {
				t.Fatalf("LinkGroup after %s = (%q, %v); want observed %v, hybrid %v", tc.op, g, h, tc.observed, tc.wantHybrid)
			}
		})
	}
	f := octFake(t, "p256")
	k := newFakeKEK(t, f)
	if g, h := k.LinkGroup(); g != "" || h {
		t.Fatalf("LinkGroup over plain loopback http = (%q, %v); want unobserved", g, h)
	}
}

// vaultOnConns is a TLS vault whose Nth connection negotiates the group
// groups(N), whose wrapkey and unwrapkey drop the connection without answering
// for the first dropFirst attempts, and then answers a well-formed data key.
type vaultOnConns struct {
	srv                  *httptest.Server
	conns, attempts      atomic.Int32
	dropFirst            int32
	http2Seen, proxyHits atomic.Int32
}

func newVaultOnConns(t *testing.T, http2 bool, dropFirst int32, groups func(n int32) []tls.CurveID) *vaultOnConns {
	t.Helper()
	v := &vaultOnConns{dropFirst: dropFirst}
	v.srv = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/oauth2/v2.0/token"):
			_, _ = w.Write([]byte(`{"access_token":"t","token_type":"Bearer","expires_in":3600}`))
		case strings.HasSuffix(r.URL.Path, "/wrapkey") || strings.HasSuffix(r.URL.Path, "/unwrapkey"):
			if r.ProtoMajor == 2 {
				v.http2Seen.Add(1)
			}
			if v.attempts.Add(1) <= v.dropFirst {
				if hj, ok := w.(http.Hijacker); ok {
					c, _, _ := hj.Hijack()
					_ = c.Close()
				} else {
					panic(http.ErrAbortHandler) // HTTP/2: reset the stream and the plaintext is still sent
				}
				return
			}
			n := 32
			if strings.HasSuffix(r.URL.Path, "/wrapkey") {
				n = 40
			}
			kid := "https://" + r.Host + strings.TrimSuffix(strings.TrimSuffix(r.URL.Path, "/unwrapkey"), "/wrapkey")
			_, _ = w.Write([]byte(`{"kid":"` + kid + `","value":"` + base64.RawURLEncoding.EncodeToString(make([]byte, n)) + `"}`))
		default:
			_, _ = w.Write([]byte(`{}`))
		}
	}))
	base := &tls.Config{}
	v.srv.TLS = &tls.Config{GetConfigForClient: func(*tls.ClientHelloInfo) (*tls.Config, error) {
		cfg := base.Clone()
		cfg.Certificates = v.srv.TLS.Certificates
		cfg.CurvePreferences = groups(v.conns.Add(1))
		if http2 {
			cfg.NextProtos = []string{"h2", "http/1.1"}
		} else {
			cfg.NextProtos = []string{"http/1.1"}
		}
		return cfg, nil
	}}
	v.srv.EnableHTTP2 = http2
	v.srv.StartTLS()
	t.Cleanup(v.srv.Close)
	return v
}

// kekAgainst is a KEK for a vault that is the only TLS server it talks to: the
// token is preset, so no identity connection exists at all.
func kekAgainst(t *testing.T, v *vaultOnConns) *KEK {
	t.Helper()
	ca := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: v.srv.Certificate().Raw}), 0o600); err != nil {
		t.Fatal(err)
	}
	k, err := newKEK(KEKConfig{
		Key: v.srv.URL + "/keys/" + fakeWrapKey, SigningKey: v.srv.URL + "/keys/" + fakeSignKey,
		Auth: AuthManagedIdentity, CACertFile: ca, Timeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	k.c.token, k.c.refreshAt = "t", time.Now().Add(time.Hour)
	k.c.backoff = time.Millisecond
	return k
}

func dekCall(k *KEK, op string) error {
	_, err := k.crypt(context.Background(), fakeWrapKey, strings.Repeat("a", 32), op, "A256KW", make([]byte, 32))
	return err
}

// A key-carrying connection is recorded when it is obtained, not when an answer
// arrives. The rule is asymmetric: a classical group sticks at once, for a wrap
// or an unwrap, survives a lost answer and a retry over a better connection,
// and is never overridden by a later hybrid one; a hybrid group counts only once
// the call completed (a wrap answered, an unwrap returned a validated key), so
// a handshake whose call never finished is no evidence.
//
// op x first connection x answers lost x retry connection -> recorded group:
//
//	wrap   classical  1 lost  hybrid     -> classical   (sticks)
//	unwrap classical  1 lost  hybrid     -> classical   (sticks)
//	wrap   classical  all     -         -> classical   (plaintext went out)
//	wrap   hybrid     1 lost  hybrid     -> hybrid      (the retry completed)
//	unwrap hybrid     1 lost  hybrid     -> hybrid      (the retry returned a key)
//	wrap   hybrid     all     -         -> unobserved  (handshake alone)
//	unwrap hybrid     all     -         -> unobserved
func TestKEKOct_LinkGroupSurvivesALostAnswer(t *testing.T) {
	hybrid, classical := []tls.CurveID(nil), []tls.CurveID{tls.CurveP256}
	const all = 1000
	for _, tc := range []struct {
		name       string
		op         string
		first      []tls.CurveID
		dropFirst  int32
		wantErr    bool
		observed   bool
		wantHybrid bool
	}{
		{"wrap, classical then hybrid, first answer lost", "wrapkey", classical, 1, false, true, false},
		{"unwrap, classical then hybrid, first answer lost", "unwrapkey", classical, 1, false, true, false},
		{"wrap, classical, every answer lost", "wrapkey", classical, all, true, true, false},
		{"unwrap, classical, every answer lost", "unwrapkey", classical, all, true, true, false},
		{"wrap, hybrid, first answer lost, retried hybrid", "wrapkey", hybrid, 1, false, true, true},
		{"unwrap, hybrid, first answer lost, retried hybrid", "unwrapkey", hybrid, 1, false, true, true},
		{"wrap, hybrid, every answer lost: a handshake is no evidence", "wrapkey", hybrid, all, true, false, false},
		{"unwrap, hybrid, every answer lost", "unwrapkey", hybrid, all, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			v := newVaultOnConns(t, false, tc.dropFirst, func(n int32) []tls.CurveID {
				if n == 1 {
					return tc.first
				}
				return hybrid
			})
			k := kekAgainst(t, v)
			err := dekCall(k, tc.op)
			if (err != nil) != tc.wantErr {
				t.Fatalf("%s: error = %v; want an error: %v", tc.op, err, tc.wantErr)
			}
			if v.attempts.Load() < 1 || (tc.dropFirst == 1 && v.conns.Load() < 2) {
				t.Fatalf("the vault saw %d attempts on %d connections; want the lost answer retried on a new connection", v.attempts.Load(), v.conns.Load())
			}
			g, h := k.LinkGroup()
			if (g != "") != tc.observed || h != tc.wantHybrid {
				t.Fatalf("LinkGroup = (%q, %v); want observed %v, hybrid %v", g, h, tc.observed, tc.wantHybrid)
			}
			// A classical group is never overridden by a later hybrid one in this process.
			if tc.observed && !tc.wantHybrid {
				v.dropFirst, v.attempts = 0, atomic.Int32{}
				v.conns.Store(10)
				if err := dekCall(k, "wrapkey"); err != nil {
					t.Fatal(err)
				}
				if g2, h2 := k.LinkGroup(); h2 || g2 != g {
					t.Fatalf("after a later hybrid wrap LinkGroup = (%q, %v); want the classical %q to stick", g2, h2, g)
				}
			}
		})
	}
}

// The hook sees the connection through a CONNECT proxy, and on an HTTP/2
// connection that an earlier call (a key read) already opened and the wrap
// reuses.
func TestKEKOct_LinkGroupThroughAProxyAndOnAReusedHTTP2Connection(t *testing.T) {
	classical := []tls.CurveID{tls.CurveP256}
	t.Run("CONNECT proxy", func(t *testing.T) {
		v := newVaultOnConns(t, false, 1, func(int32) []tls.CurveID { return classical })
		k := kekAgainst(t, v)
		var proxied atomic.Int32
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodConnect {
				http.Error(w, "connect only", http.StatusMethodNotAllowed)
				return
			}
			proxied.Add(1)
			up, err := net.Dial("tcp", r.Host)
			if err != nil {
				http.Error(w, err.Error(), http.StatusBadGateway)
				return
			}
			down, _, _ := w.(http.Hijacker).Hijack()
			_, _ = down.Write([]byte("HTTP/1.1 200 Connection established\r\n\r\n"))
			go func() { _, _ = io.Copy(up, down); _ = up.Close() }()
			go func() { _, _ = io.Copy(down, up); _ = down.Close() }()
		}))
		defer proxy.Close()
		pu, _ := url.Parse(proxy.URL)
		k.c.http.Transport.(*http.Transport).Proxy = http.ProxyURL(pu)
		if err := dekCall(k, "wrapkey"); err != nil {
			t.Fatal(err)
		}
		if proxied.Load() == 0 {
			t.Fatal("the call did not go through the proxy")
		}
		if g, h := k.LinkGroup(); g == "" || h {
			t.Fatalf("LinkGroup through a proxy = (%q, %v); want the classical group recorded", g, h)
		}
	})
	t.Run("reused HTTP/2 connection", func(t *testing.T) {
		v := newVaultOnConns(t, true, 0, func(int32) []tls.CurveID { return classical })
		k := kekAgainst(t, v)
		_, _, _ = k.getKey(t.Context(), fakeWrapKey, "") // opens the connection; records nothing
		if g, _ := k.LinkGroup(); g != "" {
			t.Fatalf("LinkGroup after a key read = %q; want unobserved", g)
		}
		if err := dekCall(k, "wrapkey"); err != nil {
			t.Fatal(err)
		}
		if v.http2Seen.Load() == 0 || v.conns.Load() != 1 {
			t.Fatalf("wrapkey arrived over HTTP/2: %d, connections: %d; want HTTP/2 on one reused connection", v.http2Seen.Load(), v.conns.Load())
		}
		if g, h := k.LinkGroup(); g == "" || h {
			t.Fatalf("LinkGroup on a reused connection = (%q, %v); want the classical group recorded", g, h)
		}
	})
}

// A TLS connection that reports no key-exchange group is classical, and a plain
// connection reports nothing.
func TestClient_LinkGroupNoGroupIsClassical(t *testing.T) {
	c := &client{}
	c.noteGroup(tls.X25519MLKEM768)
	c.noteGroup(0)
	if g, h := c.linkGroup(); h || g == "" {
		t.Fatalf("after a hybrid then an unreported group: (%q, %v); want classical, observed", g, h)
	}
	p := &client{}
	p.dekTrace(&dekOp{op: "wrapkey"}).GotConn(httptrace.GotConnInfo{Conn: &net.TCPConn{}})
	if g, h := p.linkGroup(); g != "" || h {
		t.Fatalf("a non-TLS connection recorded (%q, %v); want unobserved", g, h)
	}
}

// A v2 row whose wrapping version is a generic oct key is unknown, not clear:
// the label and even a symmetric key type prove no HSM custody. And the tables
// that remember refusals stay at their bound however many bad versions come.
func TestKEKOct_ClassifyWrapGenericOctAndBoundedMisses(t *testing.T) {
	f := octFake(t, "p256")
	k := newFakeKEK(t, f)
	w := kektest.Wrap(t, k, kektest.DEK(t), kek.Bind("alice", "pat"))
	f.rotateKey(fakeWrapKey)
	fresh := newFakeKEK(t, f)
	f.mu.Lock()
	f.keys[strings.ToLower(fakeWrapKey)].versions[0].kind = "octgeneric"
	f.mu.Unlock()
	if got := fresh.ClassifyWrap(t.Context(), w); got != kek.WrapUnknown {
		t.Fatalf("ClassifyWrap(a v2 row on a generic oct version) = %v; want WrapUnknown", got)
	}
	fs := wrapFields(t, w)
	for i := range maxMisses + 100 {
		bad := kek.Encode(blobLabelOct, fmt.Sprintf("%032x", i+1), fs[2], fs[3], fs[4])
		if got := fresh.ClassifyWrap(t.Context(), bad); got != kek.WrapUnknown {
			t.Fatalf("ClassifyWrap(a version naming no key) = %v; want WrapUnknown", got)
		}
		// The signing-version table: a wrap naming a signing version the vault refuses.
		_, _ = fresh.Unwrap(t.Context(), kek.Encode(blobLabelOct, fs[1], fmt.Sprintf("%032x", i+1), fs[3], fs[4]), kek.Bind("alice", "pat"))
	}
	fresh.mu.Lock()
	defer fresh.mu.Unlock()
	if len(fresh.wvMiss) > maxMisses || len(fresh.misses) > maxMisses {
		t.Fatalf("after %d bad versions the wrapping-version table holds %d and the signing-version table %d; want each at most %d", maxMisses+100, len(fresh.wvMiss), len(fresh.misses), maxMisses)
	}
}

// A read-only previous pair boots under a role that cannot wrap or sign (read
// and unwrap suffice for an ES256 binding), opens a wrap made while it was
// current, and refuses to wrap.
func TestKEKOct_ReadOnlyPreviousNeedsNoWrapRole(t *testing.T) {
	f := octFake(t, "p256")
	cur := newFakeKEK(t, f)
	dek, bind := kektest.DEK(t), kek.Bind("alice", "pat")
	w := kektest.Wrap(t, cur, dek, bind)
	f.mu.Lock()
	f.rbacDeny = map[string]bool{fakeWrapKey + "/wrapkey": true, fakeSignKey + "/sign": true}
	f.mu.Unlock()
	prev, err := openFakeKEK(t, f, func(c *KEKConfig) { c.ReadOnly = true })
	if err != nil {
		t.Fatalf("a read-only KEK under a role with no wrap or sign = %v; want it to boot", err)
	}
	kektest.MustUnwrap(t, prev, w, dek, bind)
	if _, err := prev.Wrap(t.Context(), dek, bind); err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("Wrap on a previous key = %v; want the read-only refusal", err)
	}
	if _, err := openFakeKEK(t, f); !errors.Is(err, ErrRoleMissing) {
		t.Fatalf("a writing KEK under the same role = %v; want ErrRoleMissing at boot", err)
	}
}

// A role refusal on an RSA wrap (the path every existing install is on) is the
// key service's own answer: kek.ErrService stays in the chain, so a reader
// names it as the service's and never as a moved, forged or corrupted row.
func TestKEK_RSARoleFailureIsAServiceAnswer(t *testing.T) {
	f := newFakeKV(t)
	k := newFakeKEK(t, f)
	dek, bind := kektest.DEK(t), kek.Bind("alice", "pat")
	w := kektest.Wrap(t, k, dek, bind)
	f.mu.Lock()
	f.rbacDeny = map[string]bool{fakeWrapKey + "/unwrapkey": true}
	f.mu.Unlock()
	_, err := k.Unwrap(t.Context(), w, bind)
	if !errors.Is(err, ErrRoleMissing) || !errors.Is(err, kek.ErrAccess) || !errors.Is(err, kek.ErrService) || errors.Is(err, kek.ErrCorrupt) || !strings.Contains(err.Error(), "keys/unwrap/action on key "+fakeWrapKey) {
		t.Fatalf("RSA Unwrap under a role without unwrap: %v; want ErrRoleMissing, ErrAccess and ErrService, not ErrCorrupt", err)
	}
	kektest.Definitive(t, "an RSA role refusal", err)
}

// The link reports the weakest group any connection negotiated since boot: a
// hybrid handshake after a classical one does not clear it, and a classical
// one after hybrid ones sets it.
func TestClient_LinkGroupKeepsTheWeakest(t *testing.T) {
	for _, order := range [][]tls.CurveID{
		{tls.CurveP256, tls.X25519MLKEM768},
		{tls.X25519MLKEM768, tls.CurveP256, tls.X25519MLKEM768},
	} {
		c := &client{}
		for _, g := range order {
			c.noteGroup(g)
		}
		if g, h := c.linkGroup(); h || g != tls.CurveP256.String() {
			t.Fatalf("after %v: linkGroup = (%q, %v); want (%q, false)", order, g, h, tls.CurveP256.String())
		}
	}
	c := &client{}
	c.noteGroup(tls.X25519MLKEM768)
	c.noteGroup(tls.SecP256r1MLKEM768)
	if g, h := c.linkGroup(); !h || g == "" {
		t.Fatalf("hybrid only: linkGroup = (%q, %v); want hybrid", g, h)
	}
}

// Several rows naming one wrapping-key version the service will not answer for
// are unknown, not RSA, and cost the vault one GET for that version, not one
// per row, whether the refusal is a role denial or a transient failure; the
// answer is asked again once the miss expires, and a definite one then sticks.
func TestKEKOct_ClassifyWrapUnknownVersionIsOneGetAndNotRSA(t *testing.T) {
	for _, tc := range []struct {
		name   string
		break_ func(f *fakeKV)
		fix    func(f *fakeKV)
	}{
		{"role denial", func(f *fakeKV) { f.mu.Lock(); f.rbacDeny = map[string]bool{fakeWrapKey + "/get": true}; f.mu.Unlock() }, func(f *fakeKV) { f.mu.Lock(); f.rbacDeny = nil; f.mu.Unlock() }},
		{"transient failure", func(f *fakeKV) {
			f.mu.Lock()
			f.force = slices.Repeat([]int{http.StatusServiceUnavailable}, 1000)
			f.mu.Unlock()
		}, func(f *fakeKV) { f.mu.Lock(); f.force = nil; f.mu.Unlock() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := octFake(t, "p256")
			old := newFakeKEK(t, f)
			var rows [][]byte
			for i := range 5 {
				rows = append(rows, kektest.Wrap(t, old, kektest.DEK(t), kek.Bind("alice", "row"+string(rune('a'+i)))))
			}
			oldWV := wrapFields(t, rows[0])[1]
			f.rotateKey(fakeWrapKey)
			fresh := newFakeKEK(t, f) // has seen only the new latest version
			tc.break_(f)
			f.resetCalls()
			gets := func() int {
				n := 0
				f.mu.Lock()
				defer f.mu.Unlock()
				for _, c := range f.calls {
					if strings.HasPrefix(c, "GET ") && strings.Contains(c, "/"+oldWV) {
						n++
					}
				}
				return n
			}
			first := -1
			for i, w := range rows {
				if got := fresh.ClassifyWrap(t.Context(), w); got != kek.WrapUnknown {
					t.Fatalf("row %d: ClassifyWrap = %v; want WrapUnknown (not RSA, not clear)", i, got)
				}
				if i == 0 {
					first = gets() // the client's own retries of the one lookup
				}
			}
			if first < 1 || gets() != first {
				t.Fatalf("the first row made %d GETs of the version and 5 rows %d (%v); want the other four rows to add none", first, gets(), f.calls)
			}
			tc.fix(f)
			if got := fresh.ClassifyWrap(t.Context(), rows[0]); got != kek.WrapUnknown {
				t.Fatalf("inside the miss window = %v; want the remembered unknown", got)
			}
			fresh.now = func() time.Time { return time.Now().Add(missTTL + time.Second) }
			if got := fresh.ClassifyWrap(t.Context(), rows[0]); got != kek.WrapNotRSA {
				t.Fatalf("after the miss expired with the service answering = %v; want WrapNotRSA", got)
			}
		})
	}
}
