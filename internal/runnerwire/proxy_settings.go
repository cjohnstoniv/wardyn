// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runnerwire

import (
	"slices"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// ProxySettings is every run proxy setting this build's runner carries through to its proxy, in the
// order ProxySettingsSet tests them.
var ProxySettings = []string{
	ProxySettingAWSSigV4, ProxySettingScrubResponses, ProxySettingVM, ProxySettingPortRule, ProxySettingLocalModels,
	ProxySettingKubeAPI, ProxySettingCanonicalRepos, ProxySettingGatewayIdentity, ProxySettingGitPushWithheld,
	ProxySettingForgeHosts, ProxySettingAllowedModels, ProxySettingAWSSigV4Gateways, ProxySettingMCPApproveEach,
	ProxySettingMCPSendOnce, ProxySettingLLMHeaders, ProxySettingNoNetwork, ProxySettingRefuseIPLiterals,
	ProxySettingHostRules, ProxySettingPushHoldRemovals, ProxySettingOutage, ProxySettingEgressCandidate,
	ProxySettingProviderModels,
	ProxySettingInjectionPathPrefixes,
	ProxySettingInferencePaths,
	ProxySettingProviderDeployments,
	ProxySettingInjectionAliasHosts,
	ProxySettingAliasOrigins,
	ProxySettingRunInputs,
	ProxySettingTrace,
	ProxySettingADOCLITenant,
	ProxySettingTLSPostQuantum,
	ProxySettingToolArgRules,
	ProxySettingGitReadRefs, ProxySettingMCPToolPins,
	ProxySettingModelBudget,
	ProxySettingLLMSecretHeaders,
}

// ProxySettingsSet names each of ProxySettings that pc sets, in that order; none for an unset config.
// Nothing sets VM yet (the Docker driver will, where the desktop relay starts), so the org leaves it false; its gate stays.
func ProxySettingsSet(pc runner.ProxyConfig) []string {
	var out []string
	for i, on := range []bool{pc.AWSSigV4 != nil, pc.ScrubResponses, pc.VM, pc.PortRule != "", len(pc.LocalModels) != 0, pc.KubeAPI != nil, pc.CanonicalPushRepos, len(pc.GatewayIdentity) != 0, len(pc.GitPushWithheld) != 0, len(pc.ForgeHosts) != 0, pc.ModelLimit != nil,
		pc.AWSSigV4 != nil && len(pc.AWSSigV4.Gateways) != 0,
		pc.MCPApproveEach != nil,
		pc.MCPApproveEach != nil && pc.MCPApproveEach.SendOnce,
		len(pc.LLMHeaders) != 0,
		pc.NoNetwork,
		pc.Policy.RefuseIPLiterals && pc.Policy.AllowAllEgress,
		len(pc.Policy.HostRules) != 0,
		pc.PushHoldRemovals,
		pc.Outage != nil,
		pc.EgressCandidate != nil,
		len(pc.ProviderModels) != 0,
		slices.ContainsFunc(pc.Injection, func(g runner.InjectionGrant) bool { return len(g.Rule.PathPrefixes) != 0 }),
		len(pc.InferencePaths) != 0,
		len(pc.ProviderDeployments) != 0,
		slices.ContainsFunc(pc.Injection, func(g runner.InjectionGrant) bool { return len(g.Rule.AliasHosts) != 0 }),
		len(pc.AliasOrigins) != 0,
		pc.RunInputs,
		pc.Trace != nil,
		pc.ADOGrant.CLITenant() != "",
		pc.TLSPostQuantum != "",
		len(pc.Policy.ToolArgRules) != 0,
		len(pc.GitReadRefs) != 0,
		slices.ContainsFunc(pc.MCPServers, func(s proxy.MCPServerConfig) bool { return len(s.ToolPins) != 0 }),
		pc.ModelBudget != nil,
		len(pc.LLMSecretHeaders) != 0} {
		if on {
			out = append(out, ProxySettings[i])
		}
	}
	return out
}
