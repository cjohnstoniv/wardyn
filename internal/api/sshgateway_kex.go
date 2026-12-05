// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"crypto/fips140"

	"github.com/cjohnstoniv/wardyn/internal/pqposture"
)

// sshKeyExchanges is both gateway listeners' key-exchange list: mlkem768x25519-sha256 first, no X25519
// exchange under GODEBUG=fips140=only, and the hybrid alone under WARDYN_SSH_POST_QUANTUM=require.
func (s *Server) sshKeyExchanges() []string {
	return pqposture.SSHKeyExchanges(fips140.Enforced(), s.cfg.SSHPostQuantum == pqposture.SSHRequire)
}
