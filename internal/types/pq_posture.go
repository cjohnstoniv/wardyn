// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package types

// PostQuantumLink is one link's post-quantum posture, three things kept apart: what Wardyn configures for
// its key exchange, where the group a connection negotiated is observed (or that it cannot be), and what
// authenticates the link. ID is stable and kebab-case; Link is the plain name of the link. Classical says
// whether the algorithm CertAuth names is classical: true for a classical certificate or signature, false
// for a hybrid one, nil where Wardyn cannot see it or where the algorithm depends on a capability, not a
// fact the process knows. HybridCapable is set on a link that signs hybrid where it can (the audit
// checkpoints), which says what the build can do, not what the latest signature used.
type PostQuantumLink struct {
	ID            string `json:"id"`
	Link          string `json:"link"`
	Configured    string `json:"configured"`
	Observed      string `json:"observed"`
	CertAuth      string `json:"cert_auth"`
	Classical     *bool  `json:"classical"`
	HybridCapable bool   `json:"hybrid_capable,omitempty"`
	// Disabled is set on a link this deployment does not run (the SSH gateway when it is off); its other
	// fields then say so and carry no key-exchange class.
	Disabled bool `json:"disabled,omitempty"`
}

// PostQuantumGroup is one key-exchange group this replica saw negotiated. Link is a link ID, Group is the
// group name or "unknown", and Source says which connection it was read from.
type PostQuantumGroup struct {
	Link   string `json:"link"`
	Group  string `json:"group"`
	Source string `json:"source"`
}

// PostQuantumPosture is GET /post-quantum/posture: every link in a fixed order and the groups this replica
// has itself observed.
type PostQuantumPosture struct {
	Links    []PostQuantumLink  `json:"links"`
	Observed []PostQuantumGroup `json:"observed_groups"`
}
