// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runner

import "github.com/cjohnstoniv/wardyn/internal/egress/proxy"

// ProviderDeployments is one provider address's deployments as ProxyConfig carries them: each deployment id and
// the listed model it serves, and the gateway's own deployment routes. It is proxy.ProviderDeploymentsConfig on
// the wire.
type ProviderDeployments struct {
	Map    map[string]string `json:"map"`
	Routes []DeploymentRoute `json:"routes,omitempty"`
}

// DeploymentRoute is one declared deployment route: the path template and the usage shape of its answer.
type DeploymentRoute struct {
	Path  string `json:"path"`
	Shape string `json:"shape"`
}

// ProviderDeploymentsOf is a stored proxy config's deployments as ProxyConfig carries them; nil when it has none.
func ProviderDeploymentsOf(in map[string]proxy.ProviderDeploymentsConfig) map[string]ProviderDeployments {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]ProviderDeployments, len(in))
	for addr, cfg := range in {
		set := ProviderDeployments{Map: cfg.Map}
		for _, rt := range cfg.Routes {
			set.Routes = append(set.Routes, DeploymentRoute{Path: rt.Path, Shape: rt.Shape})
		}
		out[addr] = set
	}
	return out
}

// ProviderNamesFor is the provider names a run's proxy config may carry: those of a run that already maps
// deployments, and none otherwise. provider_names only changes a refusal's wording, so it is sent only with a field
// that already needs a proxy of this schema (provider_deployments): wardynd and the proxy image are upgraded
// apart, and a proxy image from before the key refuses a config that has it. Without it a refusal names the
// configured gateway, not the provider. Dispatch and every rebuild of a stored config apply it.
func ProviderNamesFor(names map[string]string, deployments map[string]ProviderDeployments) map[string]string {
	if len(deployments) == 0 {
		return nil
	}
	return names
}

// proxyProviderDeployments is the proxy's form of ProxyConfig's deployments; nil when there are none.
func proxyProviderDeployments(in map[string]ProviderDeployments) map[string]proxy.ProviderDeploymentsConfig {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]proxy.ProviderDeploymentsConfig, len(in))
	for addr, set := range in {
		cfg := proxy.ProviderDeploymentsConfig{Map: set.Map}
		for _, rt := range set.Routes {
			cfg.Routes = append(cfg.Routes, proxy.DeploymentRouteConfig{Path: rt.Path, Shape: rt.Shape})
		}
		out[addr] = cfg
	}
	return out
}
