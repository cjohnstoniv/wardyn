// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package egress

import "sync/atomic"

// The values of a DecisionLog TLS group that are not a negotiated group.
const (
	// TLSGroupUnknown is a leg the proxy cannot see into: an opaque CONNECT tunnel, where the sandbox and the
	// origin negotiate end to end.
	TLSGroupUnknown = "unknown"
	// TLSGroupPlaintext is a leg that carried no TLS.
	TLSGroupPlaintext = "plaintext"
)

// TLSEvidence is one sandbox request's key-exchange evidence: the group its terminated tunnel's agent leg
// negotiated, fixed when the tunnel opened, and the group of the origin connection that answered it, set once
// the answer arrives. Each request on a reused connection carries its own connection's groups.
type TLSEvidence struct {
	Agent  string
	origin atomic.Pointer[string]
}

// SetOrigin records the origin leg's group.
func (e *TLSEvidence) SetOrigin(group string) {
	if e != nil {
		e.origin.Store(&group)
	}
}

// Stamp copies the evidence onto d; a leg not yet seen stays absent.
func (e *TLSEvidence) Stamp(d *DecisionLog) {
	if e == nil {
		return
	}
	if d.AgentTLSGroup == "" {
		d.AgentTLSGroup = e.Agent
	}
	if o := e.origin.Load(); o != nil && d.OriginTLSGroup == "" {
		d.OriginTLSGroup = *o
	}
}

// TLSAuditFields adds the row's TLS groups to an egress.* audit row's data.
func (d *DecisionLog) TLSAuditFields(data map[string]any) {
	if d.AgentTLSGroup != "" {
		data["agent_tls_group"] = d.AgentTLSGroup
	}
	if d.OriginTLSGroup != "" {
		data["origin_tls_group"] = d.OriginTLSGroup
	}
}
