// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import "github.com/cjohnstoniv/wardyn/internal/adoscope"

// ADOGrantConfig is the run's per-person Azure DevOps grant as dispatch writes
// it into this sidecar's configuration. The sidecar is a separate process, so
// this — not a live call — is how the REST gate learns what to hold requests to.
//
// For an Azure DevOps Server row, Hosts are the row's Server host(s) and
// Organization is the collection's path as the row's base URL spells it,
// "tfs/DefaultCollection" or "DefaultCollection" (adoServerCollection).
type ADOGrantConfig struct {
	Organization string                `json:"organization"`
	Capabilities []adoscope.Capability `json:"capabilities"`
	Hosts        []string              `json:"hosts"`
	// CLITenantID is the tenant the run's Azure CLI is signed in to for Azure DevOps (internal/api's
	// signInADOAzureCLI). Set, the proxy admits the Entra host by this key alone, with no allowed_domains entry,
	// and the door answers that tenant's OpenID configuration there and refuses every other request
	// (azure_arm_door.go). Omitempty: an older proxy refuses the key.
	CLITenantID string `json:"cli_tenant_id,omitempty"`
}

// CLITenant is g's CLITenantID; nil-safe. The runner drivers read it to check the image they start.
func (g *ADOGrantConfig) CLITenant() string {
	if g == nil {
		return ""
	}
	return g.CLITenantID
}

// adoGrantsByHost is the run's grant indexed by host; nil == no host gated.
type adoGrantsByHost map[string]ADOGrant

// ADOGrantFor reports ok=false when host is not covered. host is keyed as the map is (hostKey), so every
// spelling of a covered address reaches its grant.
func (m adoGrantsByHost) ADOGrantFor(host string) (ADOGrant, bool) {
	g, ok := m[hostKey(host)]
	return g, ok
}

// newADOGrantsByHost returns nil when nothing is configured.
func newADOGrantsByHost(g *ADOGrantConfig) adoGrantsByHost {
	if g == nil || len(g.Hosts) == 0 {
		return nil
	}
	m := adoGrantsByHost{}
	for _, h := range g.Hosts {
		m[hostKey(h)] = ADOGrant{
			Organization: g.Organization,
			Capabilities: append([]adoscope.Capability(nil), g.Capabilities...),
		}
	}
	return m
}
