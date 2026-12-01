// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// scrubResponsesFor is whether a run's proxy config carries scrub_responses: the switch is on and the run's proxy
// may hold a credential the scrub replaces, the only thing it changes (proxy.Config.ScrubResponses: with nothing to
// replace it relays every response as it came). Any other run writes no key, so a runner that predates the setting
// is not refused it (runnerwire.ProxySettingScrubResponses), while a run with a credential still is.
// Fail-closed: any grant row counts, since a grant can reach the proxy after this point (placeholders, resident
// mints), and so does LLM inspection, whose corpus is added at placement.
func scrubResponsesFor(on bool, pc runner.ProxyConfig, grants []types.CredentialGrant) bool {
	return on && (len(grants) != 0 || proxyMayHoldCredential(pc))
}

// proxyMayHoldCredential is whether pc names a credential the run's proxy adds or holds: an injection, a git,
// PAT, Azure DevOps, Azure, GitHub, Kubernetes, AWS or MCP credential, a model provider's headers or identity
// route, a harness credential, an organisation route, a desktop sign-in, an upstream proxy (its URL may carry a
// login), or LLM inspection.
func proxyMayHoldCredential(pc runner.ProxyConfig) bool {
	return len(pc.Injection) != 0 || len(pc.GitGrants) != 0 || len(pc.PATGrants) != 0 || len(pc.BrokeredPATGrantIDs) != 0 ||
		len(pc.ResidentMints) != 0 || pc.ADOGrant != nil || len(pc.AzureGates) != 0 || pc.GitHubAPI != nil ||
		pc.AzureARM != nil || pc.AWSSigV4 != nil || pc.KubeAPI != nil || len(pc.MCPServers) != 0 ||
		len(pc.LLMHeaders) != 0 || len(pc.GatewayIdentity) != 0 || len(pc.HarnessCredentials) != 0 ||
		len(pc.ViaOrgRoutes) != 0 || pc.DesktopSignins || pc.UpstreamProxyURL != "" || pc.Policy.LLMInspection != nil
}
