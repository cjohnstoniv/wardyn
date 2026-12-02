// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// hostReaderRe is every line that reads an injection rule's host by its usual names (in, inj, ic, ig, rule, or
// a .Rule / .InjectionRule selector) or walks a config's injection rules. A bare r.Host is left out: in these
// packages it is almost always an *http.Request's.
var hostReaderRe = regexp.MustCompile(`\b(in|inj|ic|ig|rule)\.(Rule\.|InjectionRule\.)?Hosts?\b|\.(Rule|InjectionRule)\.Hosts?\b|range (c|cfg|pc|cfg\.Proxy)\.Injection\b`)

// classifiedHostReaders is every call site that reads an injection rule's host, keyed by file, function, the
// occurrence of that same line text in the function ("#2" on, when it repeats) and the trimmed line, with its
// decision: "every name" reads the rule's host and its alias hosts (egress.InjectionRule.Hosts, injectionHosts),
// so an alias meets the same check as base_url's host; "rule host only" says why a rule there never carries
// alias hosts; "names the grant" and "no host comparison" decide nothing by host. A new or edited reader goes
// here, with its decision, before the guard passes.
var classifiedHostReaders = map[string]string{
	"internal/egress/proxy/aws_sigv4.go:validateAWSSigV4: for i, inj := range c.Injection {":                 "every name: the loop's collision check iterates injectionHosts",
	"internal/egress/proxy/aws_sigv4_gateway.go:validateAWSSigV4Gateways: for j, inj := range c.Injection {": "every name: the loop's collision check iterates injectionHosts",
	"internal/egress/proxy/azure_arm_door.go:validateAzureARM: for i, inj := range c.Injection {":            "rule host only: the loop's CLI sign-in check, which alias_hosts refuses",
	"internal/egress/proxy/azure_arm_door.go:validateAzureARM: if strings.HasPrefix(inj.SecretName, types.CLISecretPrefix) && !types.CLIKubectlTokenSecret(inj.SecretName) && (g == nil || patAPIHost(strings.TrimSpace(inj.Host)) != armscope.Host) {": "rule host only: the ARM door's own rule or a CLI sign-in, which alias_hosts refuses",
	"internal/egress/proxy/azure_arm_door.go:validateAzureARM#2: for i, inj := range c.Injection {":                                                                                                                                                                     "every name: an alias on the login or ARM host is refused in this loop; the rule checks below are the door's own rule",
	"internal/egress/proxy/azure_arm_door.go:validateAzureARM: switch patAPIHost(strings.TrimSpace(inj.Host)) {":                                                                                                                                                        "rule host only: the ARM door's own rule or a CLI sign-in, which alias_hosts refuses",
	"internal/egress/proxy/azure_gate.go:validateAzureGates: for i, inj := range c.Injection {":                                                                                                                                                                         "every name: an alias on a gate host is refused in this loop; the pin checks are the gate's own rule",
	"internal/egress/proxy/azure_gate.go:validateAzureGates: pins, gated := allowed[azureHostKey(inj.Host)]":                                                                                                                                                            "rule host only: the Azure gate's own rule, whose pins no alias rule carries",
	"internal/egress/proxy/azure_gate.go:validateAzureGates: return fmt.Errorf(\"config: injection[%d]: a rule on the Azure gate host %q must set require_tls and pin_routes (and no pin_path)\", i, inj.Host)":                                                         "rule host only: the Azure gate's own rule, whose pins no alias rule carries",
	"internal/egress/proxy/azure_gate.go:validateAzureGates: return fmt.Errorf(\"config: injection[%d]: pin_routes entry %s %s is outside the Azure gate's allowlist for %q\", i, pin.Method, pin.Path, inj.Host)":                                                      "rule host only: the Azure gate's own rule, whose pins no alias rule carries",
	"internal/egress/proxy/config.go:applyDefaultsAndValidate: for _, inj := range c.Injection {":                                                                                                                                                                       "rule host only: the AWS SSO portal warning; an alias rule's host is an llm_upstreams host",
	"internal/egress/proxy/config.go:applyDefaultsAndValidate: h := strings.ToLower(strings.TrimSpace(inj.Host))":                                                                                                                                                       "rule host only: the AWS SSO portal warning; an alias rule's host is an llm_upstreams host",
	"internal/egress/proxy/config.go:applyDefaultsAndValidate: slog.String(\"host\", inj.Host))":                                                                                                                                                                        "rule host only: the AWS SSO portal warning; an alias rule's host is an llm_upstreams host",
	"internal/egress/proxy/config.go:validateTerminatedGates: for _, inj := range c.Injection {":                                                                                                                                                                        "every name: the loop's collision check iterates injectionHosts",
	"internal/egress/proxy/injection_alias_hosts.go:injectionHosts: func injectionHosts(inj InjectionConfig) []string { return inj.Hosts() }":                                                                                                                           "every name: the helper itself",
	"internal/egress/proxy/injection_alias_hosts.go:validateInjectionAliasHosts: for _, inj := range c.Injection {":                                                                                                                                                     "every name: it validates the alias hosts themselves; the rule's host names the rule or is the gateway they are names of",
	"internal/egress/proxy/injection_alias_hosts.go:validateInjectionAliasHosts: return fmt.Errorf(\"config: injection rule for %q: alias_hosts: %d host names, at most %d\", inj.Host, len(inj.AliasHosts), types.MaxProviderAliasHosts)":                              "every name: it validates the alias hosts themselves; the rule's host names the rule or is the gateway they are names of",
	"internal/egress/proxy/injection_alias_hosts.go:validateInjectionAliasHosts: seen := []string{hostKey(inj.Host)}":                                                                                                                                                   "every name: it validates the alias hosts themselves; the rule's host names the rule or is the gateway they are names of",
	"internal/egress/proxy/injection_alias_hosts.go:validateInjectionAliasHosts: return fmt.Errorf(\"config: injection rule for %q: alias_hosts[%d] %q is not a host name\", inj.Host, i, a)":                                                                           "every name: it validates the alias hosts themselves; the rule's host names the rule or is the gateway they are names of",
	"internal/egress/proxy/injection_alias_hosts.go:validateInjectionAliasHosts: return fmt.Errorf(\"config: injection rule for %q: alias_hosts[%d] %q is its own host or listed twice\", inj.Host, i, a)":                                                              "every name: it validates the alias hosts themselves; the rule's host names the rule or is the gateway they are names of",
	"internal/egress/proxy/injection_alias_hosts.go:validateInjectionAliasHosts: return fmt.Errorf(\"config: injection rule for %q: alias_hosts[%d] %q is an llm_upstreams or model vendor's host; a gateway's own host is no other gateway's alias\", inj.Host, i, a)": "every name: it validates the alias hosts themselves; the rule's host names the rule or is the gateway they are names of",
	"internal/egress/proxy/injection_alias_hosts.go:validateInjectionAliasHosts: if o, ok := c.AliasOrigins[hostKey(a)]; ok && o != net.JoinHostPort(hostKey(inj.Host), strconv.Itoa(inj.Port)) {":                                                                      "every name: it validates the alias hosts themselves; the rule's host names the rule or is the gateway they are names of",
	"internal/egress/proxy/injection_alias_hosts.go:validateInjectionAliasHosts: return fmt.Errorf(\"config: injection rule for %q: alias_hosts[%d] %q has alias_origins %q, not this rule's host and port\", inj.Host, i, a, o)":                                       "every name: it validates the alias hosts themselves; the rule's host names the rule or is the gateway they are names of",
	"internal/egress/proxy/injection_alias_hosts.go:validateInjectionAliasHosts: return fmt.Errorf(\"config: injection rule for %q: alias_hosts needs require_tls and a port from 1 to 65535\", inj.Host)":                                                              "every name: it validates the alias hosts themselves; the rule's host names the rule or is the gateway they are names of",
	"internal/egress/proxy/injection_alias_hosts.go:validateInjectionAliasHosts: case !c.httpsUpstreamAt(inj.Host, inj.Port):":                                                                                                                                          "every name: it validates the alias hosts themselves; the rule's host names the rule or is the gateway they are names of",
	"internal/egress/proxy/injection_alias_hosts.go:validateInjectionAliasHosts: return fmt.Errorf(\"config: injection rule for %q: alias_hosts needs an https llm_upstreams entry on the rule's host and port %d\", inj.Host, inj.Port)":                               "every name: it validates the alias hosts themselves; the rule's host names the rule or is the gateway they are names of",
	"internal/egress/proxy/injection_alias_hosts.go:validateInjectionAliasHosts: return fmt.Errorf(\"config: injection rule for %q: alias_hosts cannot be combined with placeholder, pin_path, pin_query or pin_routes\", inj.Host)":                                    "every name: it validates the alias hosts themselves; the rule's host names the rule or is the gateway they are names of",
	"internal/egress/proxy/injection_alias_hosts.go:validateInjectionAliasHosts: return fmt.Errorf(\"config: injection rule for %q: alias_hosts cannot carry an Azure DevOps or CLI sign-in\", inj.Host)":                                                               "every name: it validates the alias hosts themselves; the rule's host names the rule or is the gateway they are names of",
	"internal/egress/proxy/injection_alias_hosts.go:aliasNameOwners: for i, inj := range c.Injection {":                                                                                                                                                                 "rule host only: a retained alias meets every rule's own host here; a rule's alias hosts are held by the injector's one entry per name",
	"internal/egress/proxy/injection_alias_hosts.go:aliasNameOwners: add(inj.Host, fmt.Sprintf(\"injection[%d]'s host\", i))":                                                                                                                                           "rule host only: a retained alias meets every rule's own host here; a rule's alias hosts are held by the injector's one entry per name",
	"internal/egress/proxy/injection_path_prefixes.go:validateInjectionPathPrefixes: for _, inj := range c.Injection {":                                                                                                                                                 "names the rule in its refusal; no host comparison",
	"internal/egress/proxy/injection_path_prefixes.go:validateInjectionPathPrefixes: return fmt.Errorf(\"config: injection rule for %q: path_prefixes[%d] %q %s\", inj.Host, i, p, why)":                                                                                "names the rule in its refusal; no host comparison",
	"internal/egress/proxy/injection_path_prefixes.go:validateInjectionPathPrefixes: return fmt.Errorf(\"config: injection rule for %q: port %d: path_prefixes or alias_hosts, and a port from 1 to 65535, go together\", inj.Host, inj.Port)":                          "names the rule in its refusal; no host comparison",
	"internal/egress/proxy/ip_spelling_entries.go:configHosts: for i, inj := range c.Injection {":                                                                                                                                                                       "every name: the loop adds the host and each alias host",
	"internal/egress/proxy/ip_spelling_entries.go:configHosts: add(fmt.Sprintf(\"injection[%d].host\", i), inj.Host, inj.Host, false)":                                                                                                                                  "every name: the rule's host here, each alias host on the next line",
	"internal/egress/proxy/kube_api_door.go:validateKubeAPI: for i, inj := range c.Injection {":                                                                                                                                                                         "rule host only: the loop's CLI token check, which alias_hosts refuses",
	"internal/egress/proxy/kube_api_door.go:validateKubeAPI: if types.CLIKubectlTokenSecret(inj.SecretName) && (g == nil || patAPIHost(strings.TrimSpace(inj.Host)) != patAPIHost(g.Host)) {":                                                                           "rule host only: the kubectl door's own rule or its CLI token, which alias_hosts refuses",
	"internal/egress/proxy/kube_api_door.go:validateKubeAPI#2: for i, inj := range c.Injection {":                                                                                                                                                                       "every name: an alias on the kubectl door's host is refused in this loop; the rule checks are the door's own rule",
	"internal/egress/proxy/kube_api_door.go:validateKubeAPI: if patAPIHost(strings.TrimSpace(inj.Host)) != patAPIHost(g.Host) {":                                                                                                                                        "rule host only: the kubectl door's own rule or its CLI token, which alias_hosts refuses",
	"internal/egress/proxy/mcp_broker.go:validateMCP: for _, in := range c.Injection {":                                                                                                                                                                                 "every name: the loop's collision check iterates injectionHosts",
	"internal/egress/proxy/via_org.go:NewViaOrgEngine: for _, in := range cfg.Injection {":                                                                                                                                                                              "rule host only: Azure DevOps routes, which alias_hosts refuses",
	"internal/egress/proxy/via_org.go:NewViaOrgEngine: if _, ok := ado.ADOGrantFor(in.Host); !ok {":                                                                                                                                                                     "rule host only: Azure DevOps routes, which alias_hosts refuses",
	"internal/egress/proxy/via_org.go:NewViaOrgEngine: return nil, fmt.Errorf(\"%w: %s\", ErrViaOrgADOUngated, in.Host)":                                                                                                                                                "rule host only: Azure DevOps routes, which alias_hosts refuses",
	"internal/egress/proxy/vmnet_flows.go:handleVMNetRefusal: req := egress.Request{RunID: p.runID, Host: vmnetName(in.Host), Port: in.Port, Time: p.now()}":                                                                                                            "not an injection rule: a VM flow's host",
	"internal/api/approval_notify_status.go:approvalNotifyStats: ID: in.ID, Type: in.Type, DestinationHost: in.Host,":                                                                                                                                                   "not an injection rule: an approval row's destination",
	"internal/api/cli_kubectl.go:closeWithheld: if slices.ContainsFunc(injections, func(in runner.InjectionGrant) bool { return hostEqual(in.Rule.Host, pl.gate.Host) }) {":                                                                                             "rule host only: a CLI sign-in's rule, which alias_hosts refuses",
	"internal/api/compose_setup.go:setupSecretItemsFor: items = append(items, setupSharedSecretItem(rule.Host, presentSecrets[rule.SecretName]))":                                                                                                                       "rule host only: a policy grant's decoded rule, which never carries alias_hosts (refused at write and at run create)",
	"internal/api/compose_setup.go:setupSecretItemsFor: add(rule.SecretName, rule.Host, \"an api_key grant (\"+rule.Host+\")\", \"proxy_injected\")":                                                                                                                    "rule host only: a policy grant's decoded rule, which never carries alias_hosts (refused at write and at run create)",
	"internal/api/model_provider_alias_hosts.go:pruneWithheldGatewayInterception: gone = append(gone, in.Rule.Hosts()...)":                                                                                                                                              "every name: the withheld rule's names and each kept rule's",
	"internal/api/model_provider_alias_hosts.go:pruneWithheldGatewayInterception: return named(gone, h) && !slices.ContainsFunc(after, func(k runner.InjectionGrant) bool { return named(k.Rule.Hosts(), h) })":                                                         "every name: the withheld rule's names and each kept rule's",
	"internal/api/policy.go:apiKeyRuleFromScope: if herr := proxy.ValidConfigHost(rule.Host); herr != nil {":                                                                                                                                                            "rule host only: a policy grant's decoded rule, which never carries alias_hosts (refused at write and at run create)",
	"internal/api/provider_subscription.go:authorOAuthSentinelGrant: return hostEqual(ig.Rule.Host, g.host) || (g.dropHost != \"\" && hostEqual(ig.Rule.Host, g.dropHost))":                                                                                             "rule host only: a subscription's gateway is another provider's host, which no alias may be",
	"internal/api/run_mcp.go:dispatchMCP: j := slices.IndexFunc(*injections, func(in runner.InjectionGrant) bool { return hostEqual(in.Rule.Host, m.Host) })":                                                                                                           "rule host only: MCP rules never carry alias hosts",
	"internal/api/run_mcp_sandbox.go:takeMCPServerSecrets: if !hostEqual(in.Rule.Host, sec.Delivery.Host) || in.Rule.SecretName != sec.SecretName {":                                                                                                                    "rule host only: MCP rules never carry alias hosts",
	"internal/api/run_mcp_sandbox.go:resolveMCPServerOwn: own.mitm = append(own.mitm, net.JoinHostPort(in.Rule.Host, componentHeaderPort))":                                                                                                                             "rule host only: MCP rules never carry alias hosts",
	"internal/api/run_owner_authority.go:modelCredentialRefusal: for _, in := range cfg.Injection {":                                                                                                                                                                    "names the grant in a refusal; no host comparison",
	"internal/api/run_owner_authority.go:modelCredentialRefusal: gone := fmt.Sprintf(\"the credential this run injects for %s no longer exists; start a new run\", in.Host)":                                                                                            "names the grant in a refusal; no host comparison",
	"internal/api/run_owner_authority.go:modelCredentialRefusal: gone = fmt.Sprintf(\"the credential your organisation provides for %s on this run no longer exists; ask your admin, then start a new run\", in.Host)":                                                  "names the grant in a refusal; no host comparison",
	"internal/api/run_owner_authority.go:modelCredentialRefusal: gone = fmt.Sprintf(\"the credential this run injects for %s (secret %s) no longer exists; start a new run\", in.Host, scope.SecretName)":                                                               "names the grant in a refusal; no host comparison",
	"internal/api/run_owner_authority.go:modelCredentialRefusal: \"the integration %s that supplies this run's credential for %s is disabled; start a new run\", name, in.Host)}, nil":                                                                                  "names the grant in a refusal; no host comparison",
	"internal/api/run_placement_eligibility.go:mcpHeaderGrant: return err == nil && slices.ContainsFunc(mcpHosts, func(h string) bool { return hostEqual(h, rule.Host) })":                                                                                              "rule host only: a policy grant's decoded rule, which never carries alias_hosts (refused at write and at run create)",
	"internal/api/run_placement_revive.go:localStoredSpec: for _, in := range c.Injection {":                                                                                                                                                                            "copies the whole rule; no host comparison",
	"internal/api/run_placement_spec.go:awsSigV4GrantMatches: return e == nil && len(hosts) > 0 && hostEqual(rule.Host, c.PortalHost) &&":                                                                                                                               "rule host only: a policy grant's decoded rule, which never carries alias_hosts (refused at write and at run create)",
	"internal/api/run_revive_config.go:reassertProxyCeiling: for _, in := range cfg.Injection {":                                                                                                                                                                        "every name: the loop's strip reads in.Hosts()",
	"internal/api/run_revive_config.go:reassertProxyCeiling: if slices.ContainsFunc(in.Hosts(), w.withheld) || adoLane && isADOLaneRule(in.InjectionRule) {":                                                                                                            "every name: any name withheld withholds the whole credential",
	"internal/api/run_revive_config.go:reassertProxyCeiling: re.droppedInjection = append(re.droppedInjection, in.Host)":                                                                                                                                                "names the grant in the dropped list",
	"internal/api/run_revive_config.go:withholdUnboundInjections: if !slices.ContainsFunc(in.Hosts(), func(h string) bool { return !bound(strings.TrimSpace(h)) }) {":                                                                                                   "every name: one unbound name withholds the whole credential",
	"internal/api/run_revive_config.go:withholdUnboundInjections: hosts = append(hosts, in.Host)":                                                                                                                                                                       "names the grant in the withheld list",
	"internal/api/run_revive_config.go:pruneUnpairedInterception: return slices.ContainsFunc(in.Hosts(), func(h string) bool { return hostEqual(h, host) }) // any name of the rule":                                                                                    "every name: an entry is kept for any name of the rule",
	"internal/api/runs_dispatch_binding.go:withholdUnboundDispatchInjections: allBound := !slices.ContainsFunc(in.Rule.Hosts(), func(h string) bool { return !bound(strings.TrimSpace(h)) })":                                                                           "every name; the MCP arms are rule host only: an MCP rule never carries alias hosts",
	"internal/api/runs_dispatch_binding.go:withholdUnboundDispatchInjections: if allBound || brokeredMCPRule(p.Components.MCP, in.Rule.Host) || sandboxedMCPRule(p.Components.MCP, in.Rule) {":                                                                          "every name; the MCP arms are rule host only: an MCP rule never carries alias hosts",
	"internal/api/runs_dispatch_binding.go:sandboxedMCPRule: return hostEqual(rule.Host, h.Host) && rule.SecretName == h.SecretName":                                                                                                                                    "rule host only: MCP rules never carry alias hosts",
	"internal/api/runs_dispatch_binding.go:hostsOfInjections: hosts = append(hosts, in.Rule.Host)":                                                                                                                                                                      "names the grant",
	"internal/api/runs_dispatch_ceiling.go:reassertCeilingDenies: if slices.ContainsFunc(in.Rule.Hosts(), w.withheld) || adoLane && isADOLaneRule(in.Rule) { // any name withheld: all of it":                                                                           "every name: any name withheld withholds the whole credential",
	"internal/api/runs_dispatch_ceiling.go:reassertCeilingDenies: droppedInjection = append(droppedInjection, in.Rule.Host)":                                                                                                                                            "names the grant in the dropped list",
	"internal/api/runs_dispatch_ceiling.go:narrowCeilingBedrockLane: if laneHost(in.Rule.Host) {":                                                                                                                                                                       "rule host only: a Bedrock lane's rules, and no alias may be a Bedrock host (VendorModelHost)",
	"internal/api/runs_dispatch_ceiling.go:narrowCeilingBedrockLane: droppedInjection = append(droppedInjection, in.Rule.Host)":                                                                                                                                         "rule host only: a Bedrock lane's rules, and no alias may be a Bedrock host (VendorModelHost)",
	"internal/api/runs_dispatch_cli_azure.go:gateFor: if !slices.ContainsFunc(injections, func(in runner.InjectionGrant) bool { return hostEqual(in.Rule.Host, armscope.Host) }) {":                                                                                     "rule host only: a CLI sign-in's rule, which alias_hosts refuses",
	"internal/api/runs_dispatch_components.go:pruneUnpaired: return hostEqual(in.Rule.Host, componentMITMHost(entry))":                                                                                                                                                  "rule host only: component rules never carry alias hosts",
	"internal/api/runs_dispatch_components.go:credentialHostCollision: for _, h := range in.Rule.Hosts() { // each of a model provider's alias hosts carries its credential too":                                                                                        "every name: one credentialed host per name",
	"internal/api/runs_dispatch_components.go:componentHostCollision: if hostEqual(in.Rule.Host, host) {":                                                                                                                                                               "rule host only: component rules never carry alias hosts",
	"internal/api/runs_dispatch_placeholders.go:authorSecretPlaceholder: return slices.ContainsFunc(in.Rule.Hosts(), func(h string) bool { return hostEqual(h, host) })":                                                                                                "every name: a placeholder may not take a provider's alias host",
	"internal/api/runs_dispatch_placeholders.go:residentFillClass: if row.Delivery != types.GrantDeliveryResident || herr != nil || !hostEqual(host, rule.Host) {":                                                                                                      "rule host only: a policy grant's decoded rule, which never carries alias_hosts (refused at write and at run create)",
	"internal/api/runs_dispatch_provider.go:auditDroppedInjection: data := map[string]any{\"grant_id\": ig.GrantID, \"secret_name\": ig.Rule.SecretName, \"host\": ig.Rule.Host, \"reason\": reason}":                                                                   "names the grant",
	"internal/api/via_org.go:viaOrgGrant: if err == nil && rule.Host != \"\" {":                                                                                                                                                                                         "rule host only: a policy grant's decoded rule, which never carries alias_hosts (refused at write and at run create)",
	"internal/api/via_org.go:viaOrgGrant: return g, viaOrgDestination{host: rule.Host, ado: isADOLaneRule(rule)}, true":                                                                                                                                                 "rule host only: a policy grant's decoded rule, which never carries alias_hosts (refused at write and at run create)",
	"internal/api/via_org.go:viaOrgEngineConfigUsing: if rerr != nil || rule.Host != rt.Host {":                                                                                                                                                                         "rule host only: a policy grant's decoded rule, which never carries alias_hosts (refused at write and at run create)",
	"internal/api/via_org.go:viaOrgEngineConfigUsing: if !viaOrgADOGateCovers(gate, rule.Host) {":                                                                                                                                                                       "rule host only: a policy grant's decoded rule, which never carries alias_hosts (refused at write and at run create)",
	"internal/api/via_org.go:viaOrgEngineConfigUsing: adoHosts = append(adoHosts, rule.Host)":                                                                                                                                                                           "rule host only: a policy grant's decoded rule, which never carries alias_hosts (refused at write and at run create)",
	"internal/api/via_org.go:viaOrgEngineConfigUsing: hosts = append(hosts, rule.Host)":                                                                                                                                                                                 "rule host only: a policy grant's decoded rule, which never carries alias_hosts (refused at write and at run create)",
	"internal/placement/eligibility.go:mixedADODelivery: if onGate(in.Rule.Host) && !viaOrgPath(p, ipath) {":                                                                                                                                                            "rule host only: Azure DevOps, which alias_hosts refuses",
	"internal/placement/enforce.go:strippers: return !slices.ContainsFunc(s.ProxyConfig.Injection, func(in runner.InjectionGrant) bool { return slices.Contains(in.Rule.Hosts(), h) }) && // any name of a rule":                                                        "every name: an alias host's interception entry is kept",
	"internal/placement/enforce.go:stripViaOrg: for i, in := range pc.Injection {":                                                                                                                                                                                      "rule host only: a provider-key injection never routes via_org",
	"internal/placement/enforce.go:stripViaOrg: routes = append(routes, proxy.ViaOrgRoute{GrantID: in.GrantID, Host: in.Rule.Host})":                                                                                                                                    "rule host only: a provider-key injection never routes via_org",
	"internal/placement/enforce.go:viaOrgMITMHosts: host := in.Rule.Host":                                                                                                                                                                                               "rule host only: a provider-key injection never routes via_org",
	"internal/runner/sandbox.go:ProxyConfigOf: for _, g := range pc.Injection {":                                                                                                                                                                                        "copies the whole rule; no host comparison",
	"internal/runner/sandbox.go:ProxySettingsOf: for _, ic := range c.Injection { // for injection_path_prefixes":                                                                                                                                                       "copies the whole rule; no host comparison",
}

var declRe = regexp.MustCompile(`^(?:func (?:\([^)]*\) )?|var )([A-Za-z0-9_]+)`)

// TestInjectionHostReadersAreClassified fails on a call site that reads an injection rule's host and is not in
// the table above, and on a table entry no call site matches any more: a reader that compares the rule's host
// alone would ignore a model provider's alias hosts, so each must say whether it reads every name, or why its
// rules never carry any.
func TestInjectionHostReadersAreClassified(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	var unclassified []string
	seen := map[string]bool{}
	for _, dir := range []string{"internal/egress/proxy", "internal/api", "internal/placement", "internal/runner"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || filepath.Dir(path) != filepath.Join(root, dir) || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, path)
			rel = filepath.ToSlash(rel)
			fn := ""
			count := map[string]int{}
			for i, line := range strings.Split(string(b), "\n") {
				if m := declRe.FindStringSubmatch(line); m != nil {
					fn = m[1]
				}
				text := strings.TrimSpace(line)
				if strings.HasPrefix(text, "//") || !hostReaderRe.MatchString(line) {
					continue
				}
				site := rel + ":" + fn
				count[site+": "+text]++
				if n := count[site+": "+text]; n > 1 {
					site += "#" + strconv.Itoa(n)
				}
				key := site + ": " + text
				seen[key] = true
				if _, ok := classifiedHostReaders[key]; !ok {
					unclassified = append(unclassified, key+" (line "+strconv.Itoa(i+1)+")")
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(unclassified) > 0 {
		t.Errorf("injection host readers with no decision in classifiedHostReaders (every name, or why rule host only):\n%s",
			strings.Join(unclassified, "\n"))
	}
	for key := range classifiedHostReaders {
		if !seen[key] {
			t.Errorf("classifiedHostReaders entry %q matches no call site: drop or update it", key)
		}
	}
}
