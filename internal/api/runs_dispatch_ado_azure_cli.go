// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"slices"

	"github.com/cjohnstoniv/wardyn/internal/egress/domainmatch"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/internal/version"
)

// The Azure CLI sign-in of an Azure DevOps Services run: `az` signed in to one tenant-level account in the
// row's tenant, its cache holding the Azure CLI arm's inert sentinel for Azure DevOps (azureCLIFiles). The
// person's credential rides only the lane's own rules on the organisation's hosts, whose host-owned injection
// strips the sentinel. The CLI's token library reads the tenant's OpenID document before its cache, so the
// gate's CLITenantID opens the proxy's Entra door, which answers that one GET and refuses every token request.
// The key is also the door's only allowance: no allowlist entry is written, so whatever drops the gate drops it.

const (
	// adoAzureCLIScope is what `az rest --resource 499b84ac-…` asks the cache for: Azure DevOps' application id
	// with MSAL's /.default suffix.
	adoAzureCLIScope = "499b84ac-1321-427f-aa17-267ca6975798/.default"
	// adoAzureCLIRelease is the first release whose proxy image reads ado_grant.cli_tenant_id; it is the floor for
	// this server's own image. A runner judges its own image (runnerwire.ProxySettingADOCLITenant).
	adoAzureCLIRelease = "0.11.0-rc.12"
	// adoCLIPolicyReachesEntra is the sentence of the run.ado_cli.skip row.
	adoCLIPolicyReachesEntra = "The run's Azure CLI was not signed in to Azure DevOps: the run's policy allows all egress, or allows the Microsoft sign-in host (login.microsoftonline.com) directly (with no port, or port 443), and Wardyn stages no sign-in beside that."
)

// signInADOAzureCLI signs the run's Azure CLI in for Azure DevOps, once every lane's withdrawal is decided, so
// the cache and the door follow the lanes that survived. With the Azure CLI door (arm) kept, its cache gains
// the Azure DevOps entry under its own tenant and its door answers the Entra host. Otherwise the run gets a
// tenant-level profile and the gate's CLITenantID. Nothing is staged when any of these hold:
//   - the lane is gone, or is a Server lane;
//   - the door's endpoint is withheld (loginDoorWithheld) or the run's policy denies the Entra host;
//   - (with no arm) the policy allows all egress or names the Entra host directly (namesLoginDoor), so its own
//     sign-ins keep working; this one is recorded as run.ado_cli.skip. An allowed entry for the host on another
//     port alone also stages nothing, and records nothing;
//   - (with no arm) the lane is delivered via_org;
//   - (with no arm) the proxy the run starts is not known to load the key.
func (s *Server) signInADOAzureCLI(ctx context.Context, run types.AgentRun, ado adoEntraRun, lane *adoEntraLane,
	arm *proxy.AzureARMGrant, policy types.RunPolicySpec, w withholding, sandboxEnv map[string]string,
) {
	if lane.gate == nil || ado.serverHost != "" || ado.tenantID == "" || sandboxEnv == nil ||
		loginDoorWithheld(w) || ceilingDenies(policy.DeniedDomains, proxy.AzureLoginHost) {
		return
	}
	if arm != nil {
		sandboxEnv[azureCLIConfigEnvVar] = encodeArtifactConfig(azureCLIFiles(arm.TenantID, arm.Subscriptions,
			[]string{azureCLICacheScope, adoAzureCLIScope}, s.cfg.Now()))
		return
	}
	if policy.AllowAllEgress || slices.ContainsFunc(policy.AllowedDomains, namesLoginDoor) {
		s.recordAudit(ctx, s.auditEvent(&run.ID, types.ActorSystem, "wardynd", "run.ado_cli.skip", run.ID.String(), "success",
			mustJSON(map[string]string{"reason": "policy_reaches_entra", "detail": adoCLIPolicyReachesEntra})))
		return
	}
	if loads, _ := s.adoCLIDoorLoads(run); !loads || ceilingDenies(policy.AllowedDomains, proxy.AzureLoginHost) ||
		s.adoLaneViaOrg(ctx, run) {
		return
	}
	lane.gate.CLITenantID = ado.tenantID
	sandboxEnv[azureCLIConfigEnvVar] = encodeArtifactConfig(azureCLIFiles(ado.tenantID, nil, []string{adoAzureCLIScope}, s.cfg.Now()))
	sandboxEnv[envAzureTelemetry] = "0"
}

// proxyGate is the lane's gate as the proxy gets it, read once every credential is authored. A later phase (an MCP
// server's header credential, a placed secret) may bind one to the Entra host, which the proxy refuses beside the
// key (validateADOCLISignIn), so the key goes and the CLI's cache in the sandbox stays inert. The lane stays.
func (l *adoEntraLane) proxyGate(injections []runner.InjectionGrant) *proxy.ADOGrantConfig {
	entra := func(h string) bool { return hostEqual(h, proxy.AzureLoginHost) }
	if l.gate != nil && slices.ContainsFunc(injections, func(in runner.InjectionGrant) bool {
		return entra(in.Rule.Host) || slices.ContainsFunc(in.Rule.AliasHosts, entra)
	}) {
		l.gate.CLITenantID = ""
	}
	return l.gate
}

// loginDoorWithheld is w.withheld for the door's one endpoint, login.microsoftonline.com:443. Denies stay
// host-wide, as withheld reads them. An outer layer's allowlist permits the door only by an entry naming that host
// with no port or with 443, read as the proxy reads entries (domainmatch), so one for another port alone withholds it.
func loginDoorWithheld(w withholding) bool {
	return w.withheld(proxy.AzureLoginHost) || slices.ContainsFunc(w.layers, func(l sealLayer) bool {
		return l.egress.AllowedDomains != nil && !slices.ContainsFunc(*l.egress.AllowedDomains, namesLoginDoor)
	})
}

// namesLoginDoor reports whether entry names the door's one endpoint, login.microsoftonline.com:443, as the proxy
// matches an entry per request: that host or a wildcard over it, with no port or with 443.
func namesLoginDoor(entry string) bool {
	exact, wild, port := domainmatch.Classify(entry)
	return (exact == proxy.AzureLoginHost || wild != "" && domainmatch.MatchWild(proxy.AzureLoginHost, []string{wild})) &&
		(port == 0 || port == 443)
}

// adoCLIDoorLoads reports whether the proxy the run starts next is positively known to load
// ado_grant.cli_tenant_id: on a runner, its connected caps name the setting (the runner judges its own image,
// and its driver re-checks the one it starts); here, this server's configured image does (runner.ProxyImageLoads).
// connected is false only for a runner whose caps are not in hand.
func (s *Server) adoCLIDoorLoads(run types.AgentRun) (loads, connected bool) {
	if run.RunnerID != nil {
		caps, connected := s.runnerLastCaps(*run.RunnerID)
		return connected && slices.Contains(caps.ProxySettings, runnerwire.ProxySettingADOCLITenant), connected
	}
	return runner.ProxyImageLoads(version.String(), s.cfg.ProxyImage, adoAzureCLIRelease), true
}

// adoLaneViaOrg reports whether a local run's Azure DevOps lane grant is delivered via_org, or whether that cannot
// be read: such a lane's gate runs in the organisation's engine and the laptop copy keeps none
// (internal/placement enforce.go), so there is no door on the laptop to sign the CLI in with.
func (s *Server) adoLaneViaOrg(ctx context.Context, run types.AgentRun) bool {
	if run.Placement != types.PlacementLocal || run.RunnerID == nil {
		return false
	}
	rows, err := s.cfg.Store.ListGrantsByRun(ctx, run.ID)
	return err != nil || slices.ContainsFunc(rows, viaOrgADOLaneGrant)
}

// reviveADOSignIn drops a revive's Azure CLI sign-in door when the proxy the revive starts is known not to load its
// key. reviveSourceConfig runs it before the runner's setting checks, so a connected runner that lost the setting
// gets the lane without the door rather than a refusal. A runner not connected keeps the key for the replace call,
// which runs the same setting check, as proxySettingRunnerRefusal leaves it. The lane stays; the CLI's cache in the
// running sandbox is inert, and its sign-in fails closed at the Entra host. It returns cfg.
func (s *Server) reviveADOSignIn(run types.AgentRun, cfg *proxy.Config) *proxy.Config {
	if g := cfg.ADOGrant; g != nil && g.CLITenantID != "" {
		if loads, connected := s.adoCLIDoorLoads(run); connected && !loads {
			g.CLITenantID = ""
		}
	}
	return cfg
}
