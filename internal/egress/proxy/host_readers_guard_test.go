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

// hostReaderRe is every line that reads an injection rule's host or walks a config's injection rules.
var hostReaderRe = regexp.MustCompile(`range (c|cfg|pc|cfg\.Proxy)\.Injection|inj\.Host\b|in\.Rule\.Host|g\.Rule\.Host|\.Rule\.Host\b`)

// classifiedHostReaders is every function that reads an injection rule's host, by file and function, with its
// decision: "every name" reads the rule's host and its alias hosts (egress.InjectionRule.Hosts, injectionHosts),
// so an alias meets the same check as base_url's host; "rule host only" says why a rule there never carries
// alias hosts; "names the grant" and "no host comparison" decide nothing by host. A new reader goes here and in
// the decision table together.
var classifiedHostReaders = map[string]string{
	// Every name.
	"internal/egress/proxy/aws_sigv4.go:validateAWSSigV4":                        "every name",
	"internal/egress/proxy/aws_sigv4_gateway.go:validateAWSSigV4Gateways":        "every name",
	"internal/egress/proxy/azure_gate.go:validateAzureGates":                     "every name",
	"internal/egress/proxy/config.go:validateTerminatedGates":                    "every name",
	"internal/egress/proxy/ip_spelling_entries.go:configHosts":                   "every name",
	"internal/egress/proxy/injection_alias_hosts.go:validateInjectionAliasHosts": "every name: it validates the alias hosts themselves",
	"internal/egress/proxy/mcp_broker.go:validateMCP":                            "every name",
	"internal/egress/proxy/kube_api_door.go:validateKubeAPI":                     "every name; its CLI sign-in rule check is rule host only: alias_hosts refuses a wardyn-cli- secret",
	"internal/egress/proxy/azure_arm_door.go:validateAzureARM":                   "every name; its CLI sign-in rule check is rule host only: alias_hosts refuses a wardyn-cli- secret",
	"internal/api/run_revive_config.go:reassertProxyCeiling":                     "every name; the dropped list names the grant",
	"internal/api/runs_dispatch_binding.go:withholdUnboundDispatchInjections":    "every name; the MCP arms are rule host only: an MCP rule never carries alias hosts",
	"internal/api/runs_dispatch_ceiling.go:reassertCeilingDenies":                "every name; the dropped list names the grant",
	"internal/api/runs_dispatch_components.go:credentialHostCollision":           "every name: one credentialed host per name",
	"internal/api/runs_dispatch_placeholders.go:authorSecretPlaceholder":         "every name: a placeholder may not take a provider's alias host",
	"internal/placement/enforce.go:strippers":                                    "every name: an alias host's interception entry is kept",
	// Rule host only.
	"internal/egress/proxy/config.go:applyDefaultsAndValidate":        "rule host only: an AWS SSO portal warning; an alias rule's host is an llm_upstreams host",
	"internal/egress/proxy/via_org.go:NewViaOrgEngine":                "rule host only: Azure DevOps routes, which alias_hosts refuses",
	"internal/api/cli_kubectl.go:closeWithheld":                       "rule host only: a CLI sign-in, which alias_hosts refuses",
	"internal/api/runs_dispatch_cli_azure.go:gateFor":                 "rule host only: a CLI sign-in, which alias_hosts refuses",
	"internal/api/provider_subscription.go:authorOAuthSentinelGrant":  "rule host only: a subscription's gateway is another provider's host, which no alias may be",
	"internal/api/run_mcp.go:dispatchMCP":                             "rule host only: MCP rules never carry alias hosts",
	"internal/api/run_mcp_sandbox.go:takeMCPServerSecrets":            "rule host only: MCP rules never carry alias hosts",
	"internal/api/run_mcp_sandbox.go:resolveMCPServerOwn":             "rule host only: MCP rules never carry alias hosts",
	"internal/api/runs_dispatch_components.go:pruneUnpaired":          "rule host only: component rules never carry alias hosts",
	"internal/api/runs_dispatch_components.go:componentHostCollision": "rule host only: component rules never carry alias hosts",
	"internal/api/runs_dispatch_ceiling.go:narrowCeilingBedrockLane":  "rule host only: a Bedrock lane's rules, and no alias may be a Bedrock host (VendorModelHost)",
	"internal/placement/eligibility.go:mixedADODelivery":              "rule host only: Azure DevOps, which alias_hosts refuses",
	"internal/placement/enforce.go:stripViaOrg":                       "rule host only: a provider-key injection never routes via_org",
	"internal/placement/enforce.go:viaOrgMITMHosts":                   "rule host only: a provider-key injection never routes via_org",
	// Names the grant, or no host comparison.
	"internal/api/runs_dispatch_binding.go:hostsOfInjections":                        "names the grant",
	"internal/api/runs_dispatch_provider.go:auditDroppedInjection":                   "names the grant",
	"internal/egress/proxy/injection_path_prefixes.go:validateInjectionPathPrefixes": "no host comparison",
	"internal/api/run_owner_authority.go:modelCredentialRefusal":                     "no host comparison",
	"internal/api/run_placement_revive.go:localStoredSpec":                           "no host comparison",
	"internal/runner/sandbox.go:ProxyConfigOf":                                       "no host comparison",
	"internal/runner/sandbox.go:ProxySettingsOf":                                     "no host comparison",
}

var declRe = regexp.MustCompile(`^(?:func (?:\([^)]*\) )?|var )([A-Za-z0-9_]+)`)

// TestInjectionHostReadersAreClassified fails on a line that reads an injection rule's host in a function the
// table above does not classify: a reader that compares the rule's host alone would ignore a model provider's
// alias hosts, so each must say whether it reads every name, or why its rules never carry any.
func TestInjectionHostReadersAreClassified(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	var unclassified []string
	for _, dir := range []string{"internal/egress/proxy", "internal/api", "internal/placement", "internal/runner"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(root, path)
			rel = filepath.ToSlash(rel)
			fn := ""
			for i, line := range strings.Split(string(b), "\n") {
				if m := declRe.FindStringSubmatch(line); m != nil {
					fn = m[1]
				}
				if hostReaderRe.MatchString(line) {
					if _, ok := classifiedHostReaders[rel+":"+fn]; !ok {
						unclassified = append(unclassified, rel+":"+fn+" (line "+strconv.Itoa(i+1)+")")
					}
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if len(unclassified) > 0 {
		t.Fatalf("injection host readers with no decision in classifiedHostReaders (every name, or why rule host only):\n%s",
			strings.Join(unclassified, "\n"))
	}
}
