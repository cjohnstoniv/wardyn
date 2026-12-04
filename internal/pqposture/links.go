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

// Deployment is what Links reads: the process's settings and the one request that asked. HybridGroups is
// hoptls.HybridGroups as names (this package does not import crypto/tls); EgressRequire is
// egress.tls.post_quantum: require; SSHMode is WARDYN_SSH_POST_QUANTUM and SSHEnabled whether the gateway
// listens; FIPSEnforced is crypto/fips140.Enforced() and FIPSEnabled crypto/fips140.Enabled().
type Deployment struct {
	HybridGroups  []string
	EgressRequire bool
	SSHMode       string
	SSHEnabled    bool
	FIPSEnforced  bool
	FIPSEnabled   bool
	Request       Request
}

// Request is the connection that carried the posture request, the one connection this replica sees the
// group of. TLS is whether TLS reached this process; Forwarded is whether the request carries a proxy's
// forwarding headers, which means an ingress sits in front and the connection is its hop to wardynd, not the
// client's own; Group is the negotiated group, "" when none was reported.
type Request struct {
	TLS       bool
	Forwarded bool
	Group     string
}

// PublicTLSHere is whether the request's TLS is the client's own connection, ended by wardynd.
func (r Request) PublicTLSHere() bool { return r.TLS && !r.Forwarded }

// Links is the ordered capability list: every termination of the PQ-1 inventory as this deployment runs
// it, then the audit checkpoints and the Azure key wrap, which are static capability facts.
func Links(d Deployment) []Link {
	peer := "require hybrid: " + strings.Join(d.HybridGroups, ", ")
	origin := "report: Go's defaults, hybrids offered first"
	opaque := "allowed: the sandbox and the origin negotiate end to end"
	if d.EgressRequire {
		origin = "require hybrid: a classical or plain-HTTP origin is refused before any request byte"
		opaque = "refused before the dial: only terminated hosts are reachable over CONNECT"
	}
	api, apiObserved := "built-in TLS: Go's defaults, hybrids offered first", ObservedRequest
	if !d.Request.PublicTLSHere() {
		api, apiObserved = "TLS from the client ends at an ingress, or there is none: not Wardyn's to configure", ObservedUnknown
	}
	hopObserved := ObservedUnknown
	if d.Request.TLS && d.Request.Forwarded {
		hopObserved = ObservedRequest
	}
	return []Link{
		link("wardyn-peers", "Wardyn-to-Wardyn peers", peer, ObservedEnforced, "ECDSA P-256 (internal CA, the decision sink's pinned key)", flag(true)),
		link("egress-agent-leg", "MITM agent leg", "the sandbox client's choice among the proxy's Go defaults", "agent_tls_group, per connection", "ECDSA P-256 leaf from the run's CA", flag(true)),
		link("egress-origin-leg", "MITM origin leg", origin, "origin_tls_group, per connection", "the origin's WebPKI certificate", flag(true)),
		link("egress-opaque-connect", "Opaque CONNECT", opaque, ObservedUnknown, "the origin's own, unseen", nil),
		link("public-api", "Public API (client to ingress or wardynd)", api, apiObserved, "the operator's certificate, unseen", nil),
		link("ingress-backend-hop", "Ingress backend hop to wardynd", "wardynd's own listener: Go's defaults when it serves TLS, plain HTTP otherwise; the ingress's settings decide the rest", hopObserved, "the operator's certificate, unseen", nil),
		sshLink(d),
		auditLink(d.FIPSEnabled),
		link("azure-kek-wrap", "Azure KEK wrap", "opt-in: an oct-HSM AES-256 key wraps data keys with A256KW (WARDYN_AZURE_KEK_KEY); an RSA key otherwise. "+
			"Not live-qualified by the project; operator qualifies", "the weakest group the key-service connection has negotiated since boot, recorded by the Azure client; /setup/status names it only when it is classical",
			"the row binding is signed with ES256 or an HS256 HMAC, and the key service's TLS certificate is WebPKI", flag(true)),
	}
}

// sshLink is the SSH gateway's row; a gateway that is off says so instead of naming a key-exchange class.
func sshLink(d Deployment) Link {
	if !d.SSHEnabled {
		l := link("ssh-gateway", "SSH gateway", "disabled: WARDYN_SSH_LISTEN or the host key is not set", "not applicable", "none: the gateway is off", nil)
		l.Disabled = true
		return l
	}
	return link("ssh-gateway", "SSH gateway", strings.Join(SSHKeyExchanges(d.FIPSEnforced, d.SSHMode == SSHRequire), ", "), ObservedNone, "ssh-ed25519 host key", flag(true))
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

// NewPosture is the endpoint's response for links. The one group this replica itself sees is that of the
// connection that asks, and it is attributed to the public API only when wardynd ended the client's own TLS;
// behind an ingress it is the ingress's hop to wardynd, and the client's connection stays unknown.
func NewPosture(links []Link, req Request) Posture {
	og := ObservedGroup{Link: "public-api", Group: req.Group, Source: "the connection that carried this request"}
	if req.Forwarded {
		og.Link = "ingress-backend-hop"
	}
	switch {
	case !req.TLS:
		og.Group, og.Source = ObservedUnknown, "TLS does not end at this process"
	case req.Group == "":
		og.Group, og.Source = ObservedUnknown, "the connection that carried this request reported no key-exchange group"
	case req.Forwarded:
		og.Source = "the ingress's connection to wardynd; the client's connection to the ingress is not seen"
	}
	return Posture{Links: links, Observed: []ObservedGroup{og}}
}
