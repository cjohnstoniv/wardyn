// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package pqposture

import "strings"

// Link is one termination's post-quantum posture, three things kept apart: what Wardyn configures for its
// key exchange, where the group a connection negotiated is observed (or that it cannot be), and what
// authenticates the link, which is classical everywhere today.
type Link struct {
	Name       string `json:"name"`
	Configured string `json:"configured"`
	Observed   string `json:"observed"`
	CertAuth   string `json:"cert_auth"`
}

// Observed values that are not an evidence field.
const (
	ObservedUnknown  = "unknown"
	ObservedEnforced = "enforced at the handshake: a peer without a hybrid group is refused"
	ObservedNone     = "not recorded"
)

// Links is every termination of the PQ-1 inventory as this deployment runs it. egressRequire is
// egress.tls.post_quantum: require; sshMode is WARDYN_SSH_POST_QUANTUM; fipsEnforced is
// crypto/fips140.Enforced(); ingressTerminated is WARDYN_TLS_TERMINATED. hybridGroups is
// hoptls.HybridGroups as names (this package does not import crypto/tls).
func Links(hybridGroups []string, egressRequire bool, sshMode string, fipsEnforced, ingressTerminated bool) []Link {
	peer := "require hybrid: " + strings.Join(hybridGroups, ", ")
	origin := "report: Go's defaults, hybrids offered first"
	opaque := "allowed: the sandbox and the origin negotiate end to end"
	if egressRequire {
		origin = "require hybrid: a classical or plain-HTTP origin is refused before any request byte"
		opaque = "refused before the dial: only terminated hosts are reachable over CONNECT"
	}
	api := "built-in TLS: Go's defaults, hybrids offered first"
	apiObserved := ObservedNone
	if ingressTerminated {
		api, apiObserved = "terminated by the ingress: not Wardyn's to configure", ObservedUnknown
	}
	return []Link{
		{"wardyn-peers", peer, ObservedEnforced, "classical: ECDSA P-256 (internal CA, the decision sink's pinned key)"},
		{"egress-agent-leg", "the sandbox client's choice among the proxy's Go defaults", "agent_tls_group, per connection", "classical: ECDSA P-256 leaf from the run's CA"},
		{"egress-origin-leg", origin, "origin_tls_group, per connection", "classical: the origin's WebPKI certificate"},
		{"egress-opaque-connect", opaque, ObservedUnknown, "the origin's own, unseen"},
		{"public-api", api, apiObserved, "the operator's certificate"},
		{"ssh-gateway", strings.Join(SSHKeyExchanges(fipsEnforced, sshMode == SSHRequire), ", "), ObservedNone, "classical: ssh-ed25519 host key"},
	}
}
