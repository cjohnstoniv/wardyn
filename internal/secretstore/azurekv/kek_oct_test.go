// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package azurekv

import (
	"crypto/tls"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
// signKind: "p256" (ES256) or "octsign" (HS256).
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
// contract with every hook, under either binding: ES256 or HS256.
func TestKEKOct_Conformance(t *testing.T) {
	for _, signKind := range []string{"p256", "octsign"} {
		t.Run(signKind, func(t *testing.T) {
			f := octFake(t, signKind)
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
				// A256KW and HS256 are both deterministic; ES256 is randomised.
				Deterministic: signKind == "octsign",
			})
		})
	}
}

// The v2 wrap is the same five fields as v1: label, both versions, the 40-byte
// AES key wrap and the signature (64 bytes ES256, 32 HS256). A v2 wrap is not
// RSA; a v1 wrap, and a blob nobody can read, count as RSA.
func TestKEKOct_BlobFormat(t *testing.T) {
	for signKind, sigLen := range map[string]int{"p256": 64, "octsign": 32} {
		t.Run(signKind, func(t *testing.T) {
			f := octFake(t, signKind)
			k := newFakeKEK(t, f)
			bind := kek.Bind("", "k")
			w := kektest.Wrap(t, k, kektest.DEK(t), bind)
			fs := wrapFields(t, w)
			wv, sv := f.latestKey(fakeWrapKey).id, f.latestKey(fakeSignKey).id
			if fs[0] != blobLabelOct || fs[1] != wv || fs[2] != sv || len(fs[3]) != 40 || len(fs[4]) != sigLen {
				t.Fatalf("wrap fields = %q, %q, %q, %d-byte c, %d-byte sig; want %q, %q, %q, 40, %d", fs[0], fs[1], fs[2], len(fs[3]), len(fs[4]), blobLabelOct, wv, sv, sigLen)
			}
			if got, err := k.WrapVersion(w); err != nil || got != wv+"/"+sv {
				t.Fatalf("WrapVersion = (%q, %v); want %q", got, err, wv+"/"+sv)
			}
			if k.IsRSAWrap(w) {
				t.Error("IsRSAWrap(v2 wrap) = true; want false")
			}
			if !k.IsRSAWrap(kek.Encode(blobLabel, "a", "b", "c", "d")) || !k.IsRSAWrap([]byte("garbage")) || !k.IsRSAWrap(nil) {
				t.Error("IsRSAWrap of a v1 wrap or an unreadable blob = false; want true (clears only on proof)")
			}
			// A newer label is the newer-wardynd refusal, not proof about the row.
			_, err := k.Unwrap(t.Context(), kek.Encode("wardyn/kek/azurekv/v3", fs[1], fs[2], fs[3], fs[4]), bind)
			if err == nil || !strings.Contains(err.Error(), "newer wardynd") || errors.Is(err, kek.ErrCorrupt) {
				t.Fatalf("Unwrap of a v3 wrap = %v; want the newer-wardynd refusal, not kek.ErrCorrupt", err)
			}
			// A v1-sized ciphertext under the v2 label is malformed.
			_, err = k.Unwrap(t.Context(), kek.Encode(blobLabelOct, fs[1], fs[2], strings.Repeat("x", 384), fs[4]), bind)
			if !errors.Is(err, kek.ErrCorrupt) {
				t.Fatalf("Unwrap of a v2 wrap with a 384-byte ciphertext = %v; want kek.ErrCorrupt", err)
			}
		})
	}
}

// Only A256KW wraps and unwraps and only ES256 or HS256 signs are ever sent:
// never RSA, never an encrypt or decrypt of the data key.
func TestKEKOct_OnlyAES256KWAndTheTwoBindings(t *testing.T) {
	for signKind, sign := range map[string]string{"p256": "sign ES256", "octsign": "sign HS256"} {
		t.Run(signKind, func(t *testing.T) {
			f := octFake(t, signKind)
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
				if c != "wrapkey A256KW" && c != "unwrapkey A256KW" && c != sign {
					t.Errorf("crypto call %q; want only A256KW wrap/unwrap and %s", c, sign)
				}
			}
		})
	}
}

// Wrong-row refusal: a wrap moved onto another row, a forged wrap, and one
// signed by no key are refused before any unwrapkey call, under both bindings.
// With ES256 the check is local; with HS256 it is one sign call, still never
// an unwrapkey.
func TestKEKOct_WrongRowAndForgedWrapsAreRefusedBeforeUnwrap(t *testing.T) {
	for _, signKind := range []string{"p256", "octsign"} {
		t.Run(signKind, func(t *testing.T) {
			f := octFake(t, signKind)
			k := newFakeKEK(t, f)
			w := kektest.Wrap(t, k, kektest.DEK(t), kek.Bind("alice", "pat"))
			fs := wrapFields(t, w)
			forged := make([]byte, len(fs[4]))
			for name, blob := range map[string]struct {
				wrapped []byte
				bind    map[string]string
			}{
				"moved to another row": {w, kek.Bind("bob", "pat")},
				"zero signature":       {kek.Encode(blobLabelOct, fs[1], fs[2], fs[3], string(forged)), kek.Bind("alice", "pat")},
				"another ciphertext":   {kek.Encode(blobLabelOct, fs[1], fs[2], strings.Repeat("c", 40), fs[4]), kek.Bind("alice", "pat")},
			} {
				f.resetCalls()
				_, err := k.Unwrap(t.Context(), blob.wrapped, blob.bind)
				kektest.Definitive(t, "Unwrap "+name, err)
				if !errors.Is(err, kek.ErrCorrupt) || !strings.Contains(err.Error(), "not signed for this row") {
					t.Errorf("Unwrap %s = %v; want the signature refusal as kek.ErrCorrupt", name, err)
				}
				if n := f.cryptoCalls("unwrapkey"); n != 0 {
					t.Errorf("Unwrap %s cost %d unwrapkey calls; want 0", name, n)
				}
				if signKind == "p256" && (f.cryptoCalls("sign") != 0 || len(f.calls) != 0) {
					t.Errorf("Unwrap %s under ES256 made calls %v; want none (a local check)", name, f.calls)
				}
			}
		})
	}
}

// Boot refuses, by name, an oct wrapping key that is not AES-256 (the probe's
// A256KW is refused), one whose key_ops reach decrypt, and an RSA wrapping key
// beside an HS256 signing key (a v1 wrap carries an ES256 signature only).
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
		{"RSA wrapping key beside an HS256 key", "oct key (HS256) beside the RSA wrapping key", func(f *fakeKV) {
			f.addKey(fakeWrapKey, "rsa3072", nil)
			f.addKey(fakeSignKey, "octsign", nil)
		}},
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

// The plaintext data key crosses TLS to the key service, so the link's
// key-exchange group is recorded: hybrid when a post-quantum KEM is negotiated
// beside the classical exchange, not when the server offers only a classical
// curve, and unobserved over plain loopback http.
func TestKEKOct_LinkGroupIsRecorded(t *testing.T) {
	for _, tc := range []struct {
		name   string
		curves []tls.CurveID
		hybrid bool
	}{
		{"hybrid", nil, true},
		{"classical only", []tls.CurveID{tls.CurveP256}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{}`))
			}))
			srv.TLS = &tls.Config{CurvePreferences: tc.curves}
			srv.StartTLS()
			defer srv.Close()
			ca := filepath.Join(t.TempDir(), "ca.pem")
			if err := os.WriteFile(ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw}), 0o600); err != nil {
				t.Fatal(err)
			}
			c, err := newClient(Config{VaultURL: srv.URL, Auth: AuthManagedIdentity, CACertFile: ca, Timeout: 5 * time.Second})
			if err != nil {
				t.Fatal(err)
			}
			if g, h := c.linkGroup(); g != "" || h {
				t.Fatalf("linkGroup before any call = (%q, %v); want unobserved", g, h)
			}
			c.token, c.refreshAt = "t", time.Now().Add(time.Hour)
			if _, err := c.call(t.Context(), http.MethodGet, "keys/x", nil, nil); err != nil {
				t.Fatalf("call: %v", err)
			}
			g, h := c.linkGroup()
			if g == "" || h != tc.hybrid {
				t.Fatalf("linkGroup = (%q, %v); want a named group, hybrid %v", g, h, tc.hybrid)
			}
		})
	}
	f := octFake(t, "p256")
	k := newFakeKEK(t, f)
	if g, h := k.LinkGroup(); g != "" || h {
		t.Fatalf("LinkGroup over plain loopback http = (%q, %v); want unobserved", g, h)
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

// A forged HS256 row costs the vault one sign call, not one per read: the tag
// that failed is remembered for missTTL, and checked again after it.
func TestKEKOct_ForgedHS256TagIsNegativeCached(t *testing.T) {
	f := octFake(t, "octsign")
	k := newFakeKEK(t, f)
	bind := kek.Bind("alice", "pat")
	fs := wrapFields(t, kektest.Wrap(t, k, kektest.DEK(t), bind))
	forged := kek.Encode(blobLabelOct, fs[1], fs[2], fs[3], string(make([]byte, len(fs[4]))))
	f.resetCalls()
	for range 3 {
		_, err := k.Unwrap(t.Context(), forged, bind)
		if !errors.Is(err, kek.ErrCorrupt) {
			t.Fatalf("forged Unwrap = %v; want kek.ErrCorrupt", err)
		}
	}
	if n := f.cryptoCalls("sign"); n != 1 {
		t.Fatalf("three reads of a forged row made %d sign calls; want 1", n)
	}
	if n := f.cryptoCalls("unwrapkey"); n != 0 {
		t.Fatalf("a forged row made %d unwrapkey calls; want 0", n)
	}
	// A genuine row is never held back by the cache.
	if _, err := k.Unwrap(t.Context(), kektest.Wrap(t, k, kektest.DEK(t), bind), bind); err != nil {
		t.Fatalf("a genuine row after a forged one: %v", err)
	}
	k.now = func() time.Time { return time.Now().Add(missTTL + time.Second) }
	_, _ = k.Unwrap(t.Context(), forged, bind)
	if n := f.cryptoCalls("sign"); n < 3 {
		t.Fatalf("after the entry expired, sign calls = %d; want the tag checked again", n)
	}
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

// At maxMisses live remembered tags a new forged tag is neither remembered nor
// evicts one: each read of it is its own sign call, and the table stays at the
// bound with its entries intact.
func TestKEKOct_BadTagTableIsBounded(t *testing.T) {
	f := octFake(t, "octsign")
	k := newFakeKEK(t, f)
	bind := kek.Bind("alice", "pat")
	fs := wrapFields(t, kektest.Wrap(t, k, kektest.DEK(t), bind))
	forged := kek.Encode(blobLabelOct, fs[1], fs[2], fs[3], string(make([]byte, len(fs[4]))))
	until := time.Now().Add(time.Hour)
	k.mu.Lock()
	clear(k.badTags) // boot's own probe may have left a tag
	for i := range maxMisses {
		var h [32]byte
		h[0], h[1] = byte(i), byte(i>>8)
		h[31] = 0xff
		k.badTags[h] = until
	}
	k.mu.Unlock()
	f.resetCalls()
	for range 3 {
		if _, err := k.Unwrap(t.Context(), forged, bind); !errors.Is(err, kek.ErrCorrupt) {
			t.Fatalf("forged Unwrap = %v; want kek.ErrCorrupt", err)
		}
	}
	if n := f.cryptoCalls("sign"); n != 3 {
		t.Fatalf("at the bound, 3 reads of a new forged tag made %d sign calls; want 3 (not remembered)", n)
	}
	k.mu.Lock()
	n := len(k.badTags)
	k.mu.Unlock()
	if n != maxMisses {
		t.Fatalf("the table holds %d tags; want it held at %d with no eviction", n, maxMisses)
	}
}
