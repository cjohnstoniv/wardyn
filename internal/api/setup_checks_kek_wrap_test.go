// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"strings"
	"testing"
)

// kek_wrap_quantum_vulnerable warns while any data-key wrap is RSA or any link
// to a key service is not observed hybrid, and clears only when no RSA row
// remains and every link is observed hybrid. It never blocks, never claims a
// safe state, and is absent for a member, without a reader, when the key
// services report none, and when the read fails.
func TestKEKWrapQuantumRow(t *testing.T) {
	hybrid := KEKWrapLink{KEKID: "azurekv-key:v/new/new-sig", Group: "X25519MLKEM768", Hybrid: true}
	posture := func(p KEKWrapPosture) func(context.Context) (KEKWrapPosture, error) {
		return func(context.Context) (KEKWrapPosture, error) { return p, nil }
	}
	rowsFor := func(ctx context.Context, p func(context.Context) (KEKWrapPosture, error)) []SetupCheck {
		return (&Server{cfg: Config{SecretWrapPosture: p}}).kekWrapQuantum(ctx)
	}
	admin := t.Context()
	for _, tc := range []struct {
		name    string
		p       KEKWrapPosture
		want    bool
		details []string
	}{
		{"RSA rows and a hybrid link", KEKWrapPosture{Applies: true, RSARows: 3, Links: []KEKWrapLink{hybrid}}, true, []string{"3 stored data-key wraps are RSA", "WARDYN_AZURE_KEK_KEY_PREVIOUS", "Backups taken before that stay RSA-wrapped", "not live-qualified by the project; operator qualifies"}},
		{"no RSA row, a classical link", KEKWrapPosture{Applies: true, Links: []KEKWrapLink{{KEKID: "azurekv-key:v/a/b", Group: "CurveP256"}}}, true, []string{"classical key exchange", "CurveP256", "X25519MLKEM768"}},
		{"no RSA row, an unobserved link", KEKWrapPosture{Applies: true, Links: []KEKWrapLink{{KEKID: "azurekv-key:v/a/b"}}}, true, []string{"No TLS key exchange has been observed"}},
		{"no RSA row and no link at all", KEKWrapPosture{Applies: true, Links: nil}, false, nil},
		{"no RSA row, every link hybrid", KEKWrapPosture{Applies: true, Links: []KEKWrapLink{hybrid, hybrid}}, false, nil},
		{"RSA rows but nothing reports", KEKWrapPosture{RSARows: 3}, false, nil},
		{"unknown rows only, hybrid links", KEKWrapPosture{Applies: true, UnknownRows: 2, Links: []KEKWrapLink{hybrid}}, true, []string{"2 stored data-key wraps could not be classified", "not counted as RSA and not counted as clear"}},
		{"a failed inventory read, hybrid links", KEKWrapPosture{Applies: true, ReadFailed: true, Links: []KEKWrapLink{hybrid}}, true, []string{"could not be read just now", "unknown"}},
		{"RSA and unknown rows are separate counts", KEKWrapPosture{Applies: true, RSARows: 3, UnknownRows: 5, Links: []KEKWrapLink{hybrid}}, true, []string{"3 stored data-key wraps are RSA", "5 stored data-key wraps could not be classified"}},
	} {
		rows := rowsFor(admin, posture(tc.p))
		if !tc.want {
			if rows != nil {
				t.Errorf("%s: %+v, want no row", tc.name, rows)
			}
			continue
		}
		if len(rows) != 1 || rows[0].ID != "kek_wrap_quantum_vulnerable" || rows[0].Status != "warn" || rows[0].Blocking {
			t.Fatalf("%s: %+v", tc.name, rows)
		}
		assertSetupCheckBlocking(t, rows[0])
		for _, d := range tc.details {
			if !strings.Contains(rows[0].Detail+" "+rows[0].Fix, d) {
				t.Errorf("%s: row %+v lacks %q", tc.name, rows[0], d)
			}
		}
		if strings.Contains(strings.ToLower(rows[0].Detail+rows[0].Fix), "quantum-safe") || strings.Contains(strings.ToLower(rows[0].Detail+rows[0].Fix), "quantum-resistant") {
			t.Errorf("%s: the row claims safety: %+v", tc.name, rows[0])
		}
	}
	// One RSA row is enough even with every link hybrid, and the count never clears on links alone.
	if rows := rowsFor(admin, posture(KEKWrapPosture{Applies: true, RSARows: 1, Links: []KEKWrapLink{hybrid}})); len(rows) != 1 {
		t.Fatalf("one RSA row with a hybrid link: %+v, want the row", rows)
	}
	member := withOIDCRole(withOIDCHuman(admin, "sub-member"), "member")
	if rows := rowsFor(member, posture(KEKWrapPosture{Applies: true, RSARows: 3})); rows != nil {
		t.Fatalf("a member's call read the posture: %+v", rows)
	}
	if rows := rowsFor(admin, nil); rows != nil {
		t.Fatalf("no reader: %+v", rows)
	}
	if rows := rowsFor(admin, func(context.Context) (KEKWrapPosture, error) { return KEKWrapPosture{}, errors.New("down") }); rows != nil {
		t.Fatalf("a failed read where no key service reports: %+v, want no row", rows)
	}
	// Where one does, a failed inventory read is unknown, so the row stays, amber, and names it.
	rows := rowsFor(admin, func(context.Context) (KEKWrapPosture, error) {
		return KEKWrapPosture{Applies: true, Links: []KEKWrapLink{hybrid}}, errors.New("down")
	})
	if len(rows) != 1 || rows[0].Status != "warn" || rows[0].Blocking || !strings.Contains(rows[0].Detail, "could not be read just now") {
		t.Fatalf("a failed inventory read: %+v, want the amber row naming it", rows)
	}
}
