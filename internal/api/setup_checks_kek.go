// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"fmt"
	"strings"
)

// kekLocalRowsCheck is the kek_local_rows row: WARDYN_KEK_REQUIRED makes new writes use the key service
// but does not move the stored credential rows and principal keys already wrapped by the local key. Absent at zero; a warning, never blocking.
func kekLocalRowsCheck(n int) (SetupCheck, bool) {
	if n <= 0 {
		return SetupCheck{}, false
	}
	return SetupCheck{
		ID: "kek_local_rows", Label: "Credential key custody", Status: "warn",
		Detail: fmt.Sprintf("%d stored credential rows and principal keys are still wrapped by the local key. WARDYN_KEK_REQUIRED covers new writes only; it does not move existing ones.", n),
		Fix:    "Run `wardynd -rewrap` to move them onto the key service.",
	}, true
}

// kekLocalRows counts the rows still wrapped by the local key when the flag is set and a key service
// wraps new writes, for an operator (handleSetupStatus redacts every check for anyone else). A failed
// count leaves the row out rather than showing a guess.
func (s *Server) kekLocalRows(ctx context.Context) []SetupCheck {
	if !s.cfg.KEKRequired || s.cfg.SecretKeyService == "" || s.cfg.SecretStoreExternal != "" || s.cfg.SecretLocalRows == nil || !s.isOperator(ctx) {
		return nil
	}
	n, err := s.cfg.SecretLocalRows(ctx)
	if err != nil {
		return nil
	}
	if chk, ok := kekLocalRowsCheck(n); ok {
		return []SetupCheck{chk}
	}
	return nil
}

// KEKWrapLink is the observed link to one key service: the key-exchange group
// TLS connections that carried a wrap or unwrap negotiated at their weakest since boot, "" while none is observed.
type KEKWrapLink struct {
	KEKID  string
	Group  string
	Hybrid bool
}

// KEKWrapPosture is what the kek_wrap_quantum_vulnerable row reads. Applies is
// false when no configured key service reports a wrap posture. RSARows counts
// the stored data-key wraps that are RSA, platform, domain and principal wraps
// included. UnknownRows counts the wraps it could not classify (an unreadable
// or newer row, a key version the service did not answer for, a key no
// configured key service claims): neither RSA nor cleared. ReadFailed is set
// when the inventory read failed, so the counts are lower bounds at best.
type KEKWrapPosture struct {
	Applies     bool
	RSARows     int
	UnknownRows int
	ReadFailed  bool
	Links       []KEKWrapLink
}

// kekWrapQuantumCheck is the kek_wrap_quantum_vulnerable row: amber while any
// stored data key is wrapped with RSA, or while the TLS link that carries the
// plaintext data key to a key service is not observed to negotiate a hybrid
// (post-quantum plus classical) key-exchange group. It clears only when no RSA
// wrap remains and every link is observed hybrid. It states what is observed;
// it claims no safety. A warning, never blocking.
func kekWrapQuantumCheck(p KEKWrapPosture) (SetupCheck, bool) {
	var unobserved, classical []string
	for _, l := range p.Links {
		switch {
		case l.Group == "":
			unobserved = append(unobserved, l.KEKID)
		case !l.Hybrid:
			classical = append(classical, l.KEKID+" ("+l.Group+")")
		}
	}
	if !p.Applies || (p.RSARows == 0 && p.UnknownRows == 0 && !p.ReadFailed && len(unobserved) == 0 && len(classical) == 0) {
		return SetupCheck{}, false
	}
	var detail, fix []string
	if p.ReadFailed {
		detail = append(detail, "The stored wraps could not be read just now, so what they hold is unknown; the counts here are lower bounds.")
		fix = append(fix, "Check the database and reload this page.")
	}
	if p.UnknownRows > 0 {
		detail = append(detail, fmt.Sprintf("%d stored data-key wraps could not be classified (a key version the key service did not answer for, a row it cannot read, or a key no configured key service claims). They are not counted as RSA and not counted as clear.", p.UnknownRows))
		fix = append(fix, "Check the key service answers for the key versions the rows name, and that every key a row names is configured (an old pair as WARDYN_AZURE_KEK_KEY_PREVIOUS).")
	}
	if p.RSARows > 0 {
		detail = append(detail, fmt.Sprintf("%d stored data-key wraps are RSA, which a future quantum computer could break; a database backup taken now would then expose them.", p.RSARows))
		fix = append(fix, "Wrap with an oct-HSM key instead (not live-qualified by the project; operator qualifies): set WARDYN_AZURE_KEK_KEY to it, the old pair as WARDYN_AZURE_KEK_KEY_PREVIOUS, and run `wardynd -rewrap`. Backups taken before that stay RSA-wrapped.")
	}
	if len(classical) > 0 {
		detail = append(detail, "The link that carries the plaintext data key to the key service negotiated a classical key exchange: "+strings.Join(classical, ", ")+".")
	}
	if len(unobserved) > 0 {
		detail = append(detail, "No TLS key exchange has been observed on a wrap or unwrap to "+strings.Join(unobserved, ", ")+" (plain http, or none made yet; a read-only previous key that only read key metadata has none).")
	}
	if len(classical) > 0 || len(unobserved) > 0 {
		fix = append(fix, "Reach the key service over a TLS endpoint that negotiates a hybrid group (X25519MLKEM768); wardynd offers it by default.")
	}
	return SetupCheck{
		ID: "kek_wrap_quantum_vulnerable", Label: "Credential key wraps", Status: "warn",
		Detail: strings.Join(detail, " "), Fix: strings.Join(fix, " "),
	}, true
}

// kekWrapQuantum reads the posture for an operator (handleSetupStatus redacts
// every check for anyone else). A failed read keeps the row, amber, saying the
// posture could not be read.
func (s *Server) kekWrapQuantum(ctx context.Context) []SetupCheck {
	if s.cfg.SecretWrapPosture == nil || !s.isOperator(ctx) {
		return nil
	}
	p, err := s.cfg.SecretWrapPosture(ctx)
	if err != nil {
		// A failed inventory read is unknown, not clear: the row stays, amber,
		// when a key service reports a posture at all.
		p.ReadFailed = true
	}
	if chk, ok := kekWrapQuantumCheck(p); ok {
		return []SetupCheck{chk}
	}
	return nil
}
