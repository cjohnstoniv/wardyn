// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package pqposture

import (
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Link, Posture and ObservedGroup are the wire types (internal/types, which pkg/client already imports).
type (
	Link          = types.PostQuantumLink
	Posture       = types.PostQuantumPosture
	ObservedGroup = types.PostQuantumGroup
)

func flag(b bool) *bool { return &b }

// link builds a Link with keyed fields (the type lives in another package, so a positional literal fails vet).
func link(id, name, configured, observed, certAuth string, classical *bool) Link {
	return Link{ID: id, Link: name, Configured: configured, Observed: observed, CertAuth: certAuth, Classical: classical}
}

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
// crypto/fips140.Enforced(); fipsEnabled is crypto/fips140.Enabled(); ingressTerminated is whether the API's TLS ends upstream of wardynd (or is absent).
// hybridGroups is hoptls.HybridGroups as names (this package does not import crypto/tls).
func Links(hybridGroups []string, egressRequire bool, sshMode string, fipsEnforced, fipsEnabled, ingressTerminated bool) []Link {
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
		link("wardyn-peers", "Wardyn-to-Wardyn peers", peer, ObservedEnforced, "ECDSA P-256 (internal CA, the decision sink's pinned key)", flag(true)),
		link("egress-agent-leg", "MITM agent leg", "the sandbox client's choice among the proxy's Go defaults", "agent_tls_group, per connection", "ECDSA P-256 leaf from the run's CA", flag(true)),
		link("egress-origin-leg", "MITM origin leg", origin, "origin_tls_group, per connection", "the origin's WebPKI certificate", flag(true)),
		link("egress-opaque-connect", "Opaque CONNECT", opaque, ObservedUnknown, "the origin's own, unseen", nil),
		link("public-api", "Ingress API", api, apiObserved, "the operator's certificate, unseen", nil),
		link("ssh-gateway", "SSH gateway", strings.Join(SSHKeyExchanges(fipsEnforced, sshMode == SSHRequire), ", "), ObservedNone, "ssh-ed25519 host key", flag(true)),
		auditLink(fipsEnabled),
		link("azure-kek-wrap", "Azure KEK wrap", "opt-in: an oct-HSM AES-256 key wraps data keys with A256KW (WARDYN_AZURE_KEK_KEY); an RSA key otherwise. "+
			"Not live-qualified by the project; operator qualifies", "the weakest group the key-service connection has negotiated since boot, recorded by the Azure client; /setup/status names it only when it is classical",
			"the row binding is signed with ES256 or an HS256 HMAC, and the key service's TLS certificate is WebPKI", flag(true)),
	}
}

// auditLink is the audit checkpoints' row. fipsEnabled is crypto/fips140.Enabled(): a FIPS build signs
// Ed25519 only, so the algorithm is known and classical. Any other build signs the hybrid pair once the
// process and every live replica can, so the row states a capability and its algorithm is not a fact this
// process knows (nil). After the train join it should ask auditsign.HybridCapable() instead of fips140.
func auditLink(fipsEnabled bool) Link {
	if fipsEnabled {
		return link("audit-checkpoints", "Audit checkpoints", "Ed25519 only: a FIPS build signs no ML-DSA checkpoint", "the algorithm set each checkpoint names in its signed bytes",
			"Ed25519", flag(true))
	}
	l := link("audit-checkpoints", "Audit checkpoints", "hybrid: Ed25519 and ML-DSA-87 sign the same bytes once every live replica can", "the algorithm set each checkpoint names in its signed bytes",
		"Ed25519, plus ML-DSA-87 when hybrid; an older checkpoint stays Ed25519 only", nil)
	l.HybridCapable = true
	return l
}

// NewPosture is the endpoint's response for links. requestTLS is whether the request arrived over TLS that
// ends at this process; requestGroup is that connection's key-exchange group, "" when it reported none. The
// one group this replica itself sees is that of the connection that asks; every other link reports unknown.
func NewPosture(links []Link, requestTLS bool, requestGroup string) Posture {
	og := ObservedGroup{Link: "public-api", Group: requestGroup, Source: "the connection that carried this request"}
	switch {
	case !requestTLS:
		og.Group, og.Source = ObservedUnknown, "TLS does not end at this process"
	case requestGroup == "":
		og.Group, og.Source = ObservedUnknown, "the connection that carried this request reported no key-exchange group"
	}
	return Posture{Links: links, Observed: []ObservedGroup{og}}
}
