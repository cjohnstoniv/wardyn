// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package pg

import (
	"context"
	"fmt"

	"github.com/cjohnstoniv/wardyn/internal/secretstore/kek"
)

// WrapLink is the observed link to one key service: the key-exchange group its
// TLS connections that carried a wrap or unwrap negotiated at their weakest since boot, "" while none is observed.
type WrapLink struct {
	KEKID  string
	Group  string
	Hybrid bool
}

// WrapPosture is what the kek_wrap_quantum_vulnerable setup row reads: how many
// stored data-key wraps are RSA, and the link to each key service that
// reports one. Applies is false when no configured key service reports
// either, so the row never appears for the local key or another provider.
type WrapPosture struct {
	Applies bool
	// RSARows counts the secrets rows and live principal keys, platform and
	// domain wraps included, whose wrap a key service shows is RSA: v1 Key
	// Vault wraps, and v2 wraps whose version the service reports as RSA.
	RSARows int
	// UnknownRows counts the rows whose wrap could not be classified: an
	// unreadable or newer row, a key version the service did not answer for,
	// and a row under an azurekv key no configured KEK claims. They are
	// neither RSA nor cleared.
	UnknownRows int
	Links       []WrapLink
}

// quantumKEKs are the configured key services that report a wrap posture, by
// kek_id: the credential and platform key services, the declared key domains'
// and the read-only previous ones.
func (s *Store) quantumKEKs() map[string]kek.Quantum {
	out := map[string]kek.Quantum{}
	add := func(k kek.KEK) {
		if q, ok := k.(kek.Quantum); ok {
			out[q.ID()] = q
		}
	}
	add(s.service)
	add(s.platformService)
	for _, k := range s.domains {
		add(k)
	}
	for _, k := range s.previous {
		add(k)
	}
	return out
}

// WrapPosture reads the posture, for an operator's /setup/status. A row under
// an azurekv key none of the configured KEKs claims is unknown: nothing
// shows what wrap it holds. It is not part of the secretstore.Store seam.
func (s *Store) WrapPosture(ctx context.Context) (WrapPosture, error) {
	qs := s.quantumKEKs()
	p := WrapPosture{Applies: len(qs) > 0}
	if !p.Applies {
		return p, nil
	}
	for _, q := range qs {
		g, hybrid := q.LinkGroup()
		p.Links = append(p.Links, WrapLink{KEKID: q.ID(), Group: g, Hybrid: hybrid})
	}
	for _, t := range []struct{ table, col, filter string }{
		{"secrets", "wrapped_dek", fmt.Sprintf("enc_version NOT IN (%d, %d)", extVersion, pkVersion)},
		{"principal_keys", "wrapped_key", "destroyed_at IS NULL"},
	} {
		rows, err := s.pool.Query(ctx, fmt.Sprintf(`SELECT kek_id, %s FROM %s WHERE %s AND kek_id LIKE $1`, t.col, t.table, t.filter), kek.AzureKeyIDPrefix+"%")
		if err != nil {
			return p, fmt.Errorf("pg secretstore: count RSA wraps in %s: %w", t.table, err)
		}
		for rows.Next() {
			var id string
			var wrapped []byte
			if err := rows.Scan(&id, &wrapped); err != nil {
				rows.Close()
				return p, fmt.Errorf("pg secretstore: count RSA wraps in %s: %w", t.table, err)
			}
			class := kek.WrapUnknown
			if q, ok := qs[id]; ok {
				class = q.ClassifyWrap(ctx, wrapped)
			}
			switch class {
			case kek.WrapRSA:
				p.RSARows++
			case kek.WrapUnknown:
				p.UnknownRows++
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return p, fmt.Errorf("pg secretstore: count RSA wraps in %s: %w", t.table, err)
		}
	}
	return p, nil
}
