// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/auditreceipt"
	"github.com/cjohnstoniv/wardyn/internal/auditsign"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A decrypt failure (any Get error but not-found) never mints a key over the stored one, and a stored row
// that does not parse is never replaced either: both leave signing off with the row untouched.
func TestAuditReceiptKey_DecryptErrorNeverMints(t *testing.T) {
	ctx := context.Background()
	s := &testGatewayKeyStore{getErr: errors.New("age: no identity matched")}
	if k, err := loadOrCreateAuditReceiptKey(ctx, s.boot()); err == nil || k != nil {
		t.Fatalf("decrypt error: key %v, err %v; want a refusal", k, err)
	}
	if s.puts != 0 || s.createLocked != 0 {
		t.Fatalf("decrypt error wrote %d times (create lock taken %d times)", s.puts, s.createLocked)
	}

	s = &testGatewayKeyStore{row: []byte("not the key json")}
	if k, err := loadOrCreateAuditReceiptKey(ctx, s.boot()); err == nil || k != nil {
		t.Fatalf("corrupt row: key %v, err %v; want a refusal", k, err)
	}
	if s.puts != 0 || string(s.row) != "not the key json" {
		t.Fatalf("a corrupt row was written over (%d puts)", s.puts)
	}

	s = &testGatewayKeyStore{}
	first, err := loadOrCreateAuditReceiptKey(ctx, s.boot())
	if err != nil || first == nil || s.puts != 1 {
		t.Fatalf("first boot: key %v, err %v, puts %d", first, err, s.puts)
	}
	again, err := loadOrCreateAuditReceiptKey(ctx, s.boot())
	if err != nil || again.KeyID() != first.KeyID() || s.puts != 1 {
		t.Fatalf("second boot made a new key: %v, %v, puts %d", again, err, s.puts)
	}
	for _, name := range s.touched {
		if name != secretAuditReceiptKey {
			t.Errorf("touched %q, want only %q", name, secretAuditReceiptKey)
		}
	}
}

// Upgrading never makes wardynd refuse to start: a key that cannot be had leaves signing off (no keys for the
// receipt routes) and counts key_unavailable, and the call returns rather than failing the boot.
func TestCheckpointLoop_KeyUnavailableNeverBlocksBoot(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &testGatewayKeyStore{getErr: errors.New("vault: permission denied")}
	keys, status := startAuditCheckpoints(ctx, time.Minute, false, s.boot(), nil, &capturingRecorder{})
	if keys != nil {
		t.Fatal("receipt keys published with no key")
	}
	if status == nil || status.Snapshot().Failures[auditsign.ReasonKeyUnavailable] != 1 {
		t.Fatalf("status = %+v, want key_unavailable 1", status)
	}

	s = &testGatewayKeyStore{}
	keys, status = startAuditCheckpoints(ctx, 0, false, s.boot(), nil, &capturingRecorder{})
	if keys != nil || status != nil || s.gets != 0 {
		t.Fatalf("interval 0 read the key (%d gets) or reported a signer", s.gets)
	}
}

// auditKeyFor reads the stored Ed25519 key and attaches the stored hybrid value, as a boot does.
func auditKeyFor(t *testing.T, m *miscCovMemKeys) *auditsign.Key {
	t.Helper()
	k, err := auditsign.Load(m.vals[secretAuditReceiptKey])
	if err != nil {
		t.Fatal(err)
	}
	if raw, ok := m.vals[secretAuditReceiptHybridKey]; ok {
		if err := k.AttachHybrid(raw); err != nil {
			t.Fatalf("AttachHybrid: %v", err)
		}
	}
	return k
}

// keyByKid is the key file entry with kid, or a failure.
func keyByKid(t *testing.T, keys []auditreceipt.PublicKey, kid string) auditreceipt.PublicKey {
	t.Helper()
	for _, k := range keys {
		if k.Kid == kid {
			return k
		}
	}
	t.Fatalf("no key %s in %+v", kid, keys)
	return auditreceipt.PublicKey{}
}

// A rotation keeps the replaced Ed25519 key's public half, and makes the install's hybrid pair for the new key,
// endorsed by the outgoing key, so the fetched key file extends the one pinned before.
func TestRotateAuditReceiptKey_KeepsPreviousPublic(t *testing.T) {
	ctx := context.Background()
	m := &miscCovMemKeys{}
	rec := &capturingRecorder{}
	if err := miscCovBootKeys(m).rotateAuditReceipt(ctx, rec, false, time.Now()); err == nil || m.puts != 0 {
		t.Fatalf("rotated an install with no key (err %v, puts %d)", err, m.puts)
	}
	first, err := loadOrCreateAuditReceiptKey(ctx, miscCovBootKeys(m))
	if err != nil {
		t.Fatal(err)
	}
	pinned := auditreceipt.KeysFile(first.PublicKeys())
	if err := miscCovBootKeys(m).rotateAuditReceipt(ctx, rec, false, time.Now()); err != nil {
		t.Fatalf("rotate: %v", err)
	}
	next := auditKeyFor(t, m)
	if next.KeyID() == first.KeyID() || !next.CanSignHybrid() {
		t.Fatalf("after rotation: kid %s (was %s), hybrid %v", next.KeyID(), first.KeyID(), next.CanSignHybrid())
	}
	keys := next.PublicKeys()
	if len(keys) != 3 || keyByKid(t, keys, first.KeyID()).Retired {
		t.Fatalf("public keys after rotation = %+v", keys)
	}
	if p := auditreceipt.CheckKeysExtend(pinned, auditreceipt.KeysFile(keys)); len(p) != 0 {
		t.Fatalf("the rotated key file does not extend the pinned one: %v", p)
	}
	if len(rec.got) != 1 {
		t.Fatalf("audit rows = %d, want 1", len(rec.got))
	}
	ev := rec.got[0]
	if ev.Action != "secret.rekey" || ev.Actor != "wardyn/rotate-audit-receipt-key" || ev.Target != secretAuditReceiptKey || ev.ActorType != types.ActorSystem {
		t.Fatalf("rekey row = %+v", ev)
	}
	var data map[string]any
	if err := json.Unmarshal(ev.Data, &data); err != nil {
		t.Fatal(err)
	}
	if data["kid"] != next.KeyID() || data["replaced_kid"] != first.KeyID() || data["retired_previous"] != false || data["hybrid_kid"] != next.HybridKeyID() {
		t.Errorf("rekey data = %v", data)
	}
	if strings.Contains(string(ev.Data), "seed") {
		t.Errorf("rekey row carries key material: %s", ev.Data)
	}
}

// -retire-previous marks the replaced key retired; the new pair is endorsed by the new key, so the key file
// pinned before does not vouch for it.
func TestRotateAuditReceiptKey_RetirePreviousMarksRetired(t *testing.T) {
	ctx := context.Background()
	m := &miscCovMemKeys{}
	rec := &capturingRecorder{}
	first, err := loadOrCreateAuditReceiptKey(ctx, miscCovBootKeys(m))
	if err != nil {
		t.Fatal(err)
	}
	pinned := auditreceipt.KeysFile(first.PublicKeys())
	if err := miscCovBootKeys(m).rotateAuditReceipt(ctx, rec, true, time.Now()); err != nil {
		t.Fatalf("rotate: %v", err)
	}
	next := auditKeyFor(t, m)
	keys := next.PublicKeys()
	if !keyByKid(t, keys, first.KeyID()).Retired || keyByKid(t, keys, next.KeyID()).Retired {
		t.Fatalf("public keys after -retire-previous = %+v", keys)
	}
	if p := auditreceipt.CheckKeysExtend(pinned, auditreceipt.KeysFile(keys)); len(p) == 0 {
		t.Fatal("a pair endorsed after a retire passed the pinned-file check")
	}
	var data map[string]any
	if err := json.Unmarshal(rec.got[0].Data, &data); err != nil || data["retired_previous"] != true {
		t.Fatalf("rekey data = %v (%v)", data, err)
	}
	for name := range m.vals {
		if name != secretAuditReceiptKey && name != secretAuditReceiptHybridKey {
			t.Errorf("touched %q", name)
		}
	}
}

// failHybridPut accepts every write but the hybrid value's.
type failHybridPut struct{ *miscCovMemKeys }

func (f failHybridPut) Put(ctx context.Context, name string, v []byte) error {
	if name == secretAuditReceiptHybridKey {
		return errors.New("secret store: hybrid write refused")
	}
	return f.miscCovMemKeys.Put(ctx, name, v)
}

// A store that takes the Ed25519 write and rejects the hybrid one leaves a rekey row with the old and the new
// key ids, says the hybrid value was not stored, names no hybrid key, and the command still fails.
func TestRotateAuditReceiptKey_HybridWriteFailureStillRecordsTheRotation(t *testing.T) {
	ctx := context.Background()
	m := &miscCovMemKeys{}
	first, err := loadOrCreateAuditReceiptKey(ctx, miscCovBootKeys(m))
	if err != nil {
		t.Fatal(err)
	}
	rec := &capturingRecorder{}
	boot := bootKeyStore{secretKeyStore: failHybridPut{m}, lockCreate: holdsSingleInstanceLock}
	if err := boot.rotateAuditReceipt(ctx, rec, false, time.Now()); err == nil || !strings.Contains(err.Error(), "hybrid key was not stored") {
		t.Fatalf("err = %v, want the hybrid write failure", err)
	}
	stored, err := auditsign.Load(m.vals[secretAuditReceiptKey])
	if err != nil || stored.KeyID() == first.KeyID() {
		t.Fatalf("the Ed25519 rotation was not stored: %v", err)
	}
	if len(rec.got) != 1 {
		t.Fatalf("audit rows = %d, want 1", len(rec.got))
	}
	var data map[string]any
	if err := json.Unmarshal(rec.got[0].Data, &data); err != nil {
		t.Fatal(err)
	}
	if data["kid"] != stored.KeyID() || data["replaced_kid"] != first.KeyID() || data["hybrid"] != "not_stored" {
		t.Errorf("rekey data = %v", data)
	}
	if _, ok := data["hybrid_kid"]; ok {
		t.Errorf("rekey data names a hybrid key that was not stored: %v", data)
	}
}

// A hybrid value that cannot be read is a refusal: nothing is written over either key.
func TestRotateAuditReceiptKey_UnreadableHybridRefuses(t *testing.T) {
	ctx := context.Background()
	m := &miscCovMemKeys{}
	if _, err := loadOrCreateAuditReceiptKey(ctx, miscCovBootKeys(m)); err != nil {
		t.Fatal(err)
	}
	ed := string(m.vals[secretAuditReceiptKey])
	m.vals[secretAuditReceiptHybridKey] = []byte("not the hybrid json")
	puts := m.puts
	if err := miscCovBootKeys(m).rotateAuditReceipt(ctx, &capturingRecorder{}, false, time.Now()); err == nil || m.puts != puts ||
		string(m.vals[secretAuditReceiptKey]) != ed {
		t.Fatalf("rotated over an unreadable hybrid value: err %v, puts %d", err, m.puts-puts)
	}
}

// The first boot makes the hybrid value paired with the Ed25519 key; the next boot reads it back unchanged.
// After an earlier release's rotation (the Ed25519 value alone) the pair is stale: the boot leaves it in place
// and the replica signs Ed25519 only.
func TestAuditReceiptHybridKey_BootMakesThenKeeps(t *testing.T) {
	ctx := context.Background()
	m := &miscCovMemKeys{}
	key, err := loadOrCreateAuditReceiptKey(ctx, miscCovBootKeys(m))
	if err != nil {
		t.Fatal(err)
	}
	attachAuditReceiptHybridKey(ctx, miscCovBootKeys(m), key)
	stored := string(m.vals[secretAuditReceiptHybridKey])
	if !key.CanSignHybrid() || stored == "" || auditsign.CapabilityOf(key) != auditreceipt.AlgHybrid {
		t.Fatalf("first boot: hybrid %v, stored %d bytes", key.CanSignHybrid(), len(stored))
	}
	again, _ := loadOrCreateAuditReceiptKey(ctx, miscCovBootKeys(m))
	attachAuditReceiptHybridKey(ctx, miscCovBootKeys(m), again)
	if again.HybridKeyID() != key.HybridKeyID() || string(m.vals[secretAuditReceiptHybridKey]) != stored {
		t.Fatal("the second boot made another pair")
	}
	rotated, err := auditsign.Rotate(m.vals[secretAuditReceiptKey], false, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	m.vals[secretAuditReceiptKey] = rotated
	stale, _ := loadOrCreateAuditReceiptKey(ctx, miscCovBootKeys(m))
	attachAuditReceiptHybridKey(ctx, miscCovBootKeys(m), stale)
	if stale.CanSignHybrid() || string(m.vals[secretAuditReceiptHybridKey]) != stored {
		t.Fatal("a stale pair signs, or the boot wrote over it")
	}
}

// TestParseBootFlagsRequireHybridRefusedInFIPS: WARDYN_AUDIT_REQUIRE_HYBRID boots where hybrid can be signed
// and is an exit 2 naming the variable in FIPS mode (GODEBUG=fips140=on, as the -fips image runs).
func TestParseBootFlagsRequireHybridRefusedInFIPS(t *testing.T) {
	if os.Getenv("REQUIRE_HYBRID_BOOT_CHILD") == "1" {
		resetFlags(t)
		os.Args = []string{"wardynd-test"}
		parseBootFlags()
		return // not refused: the child exits 0
	}
	run := func(env ...string) (int, string) {
		cmd := exec.Command(os.Args[0], "-test.run=^TestParseBootFlagsRequireHybridRefusedInFIPS$", "-test.timeout=60s")
		cmd.Env = append(os.Environ(), append([]string{"REQUIRE_HYBRID_BOOT_CHILD=1"}, env...)...)
		out, err := cmd.CombinedOutput()
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return ee.ExitCode(), string(out)
		}
		if err != nil {
			t.Fatalf("run child: %v\n%s", err, out)
		}
		return 0, string(out)
	}
	if code, out := run("WARDYN_AUDIT_REQUIRE_HYBRID=true"); code != 0 {
		t.Fatalf("WARDYN_AUDIT_REQUIRE_HYBRID=true outside FIPS mode exits %d, want 0:\n%s", code, out)
	}
	if code, out := run("WARDYN_AUDIT_REQUIRE_HYBRID=true", "GODEBUG=fips140=on"); code != 2 || !strings.Contains(out, "WARDYN_AUDIT_REQUIRE_HYBRID") {
		t.Fatalf("WARDYN_AUDIT_REQUIRE_HYBRID=true in FIPS mode exits %d, want 2 naming the variable:\n%s", code, out)
	}
	if code, out := run("GODEBUG=fips140=on"); code != 0 {
		t.Fatalf("FIPS mode without the setting exits %d, want 0:\n%s", code, out)
	}
}

// Each refusal fires before anything opens.
func TestRotateAuditReceiptKeyModeRefusals(t *testing.T) {
	const unreachable = "postgres://nobody@127.0.0.1:1/nope?connect_timeout=1"
	for name, tt := range map[string]struct {
		set  func(f *bootFlags)
		want string
	}{
		"beside gateway rotate": {func(f *bootFlags) { *f.rotateGatewayIdentityKey = true }, "mode of its own"},
		"beside rewrap":         {func(f *bootFlags) { *f.rewrap = true }, "mode of its own"},
		"no database":           {func(f *bootFlags) { *f.dsn = "" }, "WARDYN_PG_DSN"},
		"unreachable":           {func(*bootFlags) {}, "connect"},
	} {
		t.Run(name, func(t *testing.T) {
			f := testGatewayFlags(unreachable)
			*f.rotateGatewayIdentityKey, *f.rotateAuditReceiptKey = false, true
			tt.set(f)
			err := rotateAuditReceiptKeyMode(f)
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("err = %v, want it to name %q", err, tt.want)
			}
		})
	}
	// -retire-previous alone names both modes it belongs to.
	f := testGatewayFlags(unreachable)
	*f.rotateGatewayIdentityKey, *f.retirePrevious = false, true
	if _, err := f.maintenance(); err == nil || !strings.Contains(err.Error(), "-rotate-audit-receipt-key") {
		t.Errorf("retire alone: err = %v, want it to name -rotate-audit-receipt-key", err)
	}
}
