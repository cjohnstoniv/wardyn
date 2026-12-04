// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package pqposture

import "strings"

// Link is one link's post-quantum posture, three things kept apart: what Wardyn configures for its key
// exchange, where the group a connection negotiated is observed (or that it cannot be), and what
// authenticates the link. ID is stable and kebab-case; Link is the plain name of the link. Classical says
// whether the algorithm CertAuth names is classical: true for a classical certificate or signature, false
// for a hybrid one, nil where Wardyn cannot see it. Nothing here probes a peer.
type Link struct {
	ID         string `json:"id"`
	Link       string `json:"link"`
	Configured string `json:"configured"`
	Observed   string `json:"observed"`
	CertAuth   string `json:"cert_auth"`
	Classical  *bool  `json:"classical"`
}

// Posture is the posture endpoint's response: every link, in a fixed order, and the groups this replica has
// itself observed.
type Posture struct {
	Links    []Link          `json:"links"`
	Observed []ObservedGroup `json:"observed_groups"`
}

// ObservedGroup is one key-exchange group this replica saw negotiated. Link is a Link ID, Group is the group
// name or ObservedUnknown, and Source says which connection it was read from.
type ObservedGroup struct {
	Link   string `json:"link"`
	Group  string `json:"group"`
	Source string `json:"source"`
}

func flag(b bool) *bool { return &b }

// Observed values that are not an evidence field.
const (
	ObservedUnknown  = "unknown"
	ObservedEnforced = "enforced at the handshake: a peer without a hybrid group is refused"
	ObservedNone     = "not recorded"
	ObservedRequest  = "the group of the connection that asks, in observed_groups"
)

// Links is the ordered capability list: every termination of the PQ-1 inventory as this deployment runs
// it, then the audit checkpoints and the Azure key wrap, which are static capability facts. egressRequire is
// egress.tls.post_quantum: require; sshMode is WARDYN_SSH_POST_QUANTUM; fipsEnforced is
// crypto/fips140.Enforced(); ingressTerminated is whether the API's TLS ends upstream of wardynd (or is absent).
// hybridGroups is hoptls.HybridGroups as names (this package does not import crypto/tls).
func Links(hybridGroups []string, egressRequire bool, sshMode string, fipsEnforced, ingressTerminated bool) []Link {
	peer := "require hybrid: " + strings.Join(hybridGroups, ", ")
	origin := "report: Go's defaults, hybrids offered first"
	opaque := "allowed: the sandbox and the origin negotiate end to end"
	if egressRequire {
		origin = "require hybrid: a classical or plain-HTTP origin is refused before any request byte"
		opaque = "refused before the dial: only terminated hosts are reachable over CONNECT"
	}
	api, apiObserved := "built-in TLS: Go's defaults, hybrids offered first", ObservedRequest
	if ingressTerminated {
		api, apiObserved = "TLS does not end at wardynd (an ingress terminates it, or there is none): not Wardyn's to configure", ObservedUnknown
	}
	return []Link{
		{"wardyn-peers", "Wardyn-to-Wardyn peers", peer, ObservedEnforced, "ECDSA P-256 (internal CA, the decision sink's pinned key)", flag(true)},
		{"egress-agent-leg", "MITM agent leg", "the sandbox client's choice among the proxy's Go defaults", "agent_tls_group, per connection", "ECDSA P-256 leaf from the run's CA", flag(true)},
		{"egress-origin-leg", "MITM origin leg", origin, "origin_tls_group, per connection", "the origin's WebPKI certificate", flag(true)},
		{"egress-opaque-connect", "Opaque CONNECT", opaque, ObservedUnknown, "the origin's own, unseen", nil},
		{"public-api", "Ingress API", api, apiObserved, "the operator's certificate, unseen", nil},
		{"ssh-gateway", "SSH gateway", strings.Join(SSHKeyExchanges(fipsEnforced, sshMode == SSHRequire), ", "), ObservedNone, "ssh-ed25519 host key", flag(true)},
		auditLink(fipsEnforced),
		{"azure-kek-wrap", "Azure KEK wrap", "opt-in: an oct-HSM AES-256 key wraps data keys with A256KW (WARDYN_AZURE_KEK_KEY); an RSA key otherwise. " +
			"Not live-qualified by the project: the operator qualifies it", "the key-service connection's group, recorded by the Azure client and shown in /setup/status",
			"the row binding is signed with ES256 or an HS256 HMAC, and the key service's TLS certificate is WebPKI", flag(true)},
	}
}

// auditLink is the audit checkpoints' row. A FIPS build signs Ed25519 only; any other build signs the hybrid
// pair once every live replica can, so the row states the capability, not what the latest checkpoint used.
func auditLink(fipsEnforced bool) Link {
	configured := "hybrid: Ed25519 and ML-DSA-87 sign the same bytes once every live replica can"
	if fipsEnforced {
		configured = "Ed25519 only: a FIPS build signs no ML-DSA checkpoint"
	}
	return Link{"audit-checkpoints", "Audit checkpoints", configured, "the algorithm set each checkpoint names in its signed bytes",
		"Ed25519, plus ML-DSA-87 when hybrid; an older checkpoint stays Ed25519 only", flag(fipsEnforced)}
}

// NewPosture is the endpoint's response for links. requestGroup is the key-exchange group of the connection
// that carried the request, "" when that connection did not end at this process (an ingress terminated it, or
// there is no TLS): the one group this replica itself sees, and it reports unknown for the rest.
func NewPosture(links []Link, requestGroup string) Posture {
	og := ObservedGroup{Link: "public-api", Group: requestGroup, Source: "the connection that carried this request"}
	if requestGroup == "" {
		og.Group, og.Source = ObservedUnknown, "TLS does not end at this process"
	}
	return Posture{Links: links, Observed: []ObservedGroup{og}}
}
