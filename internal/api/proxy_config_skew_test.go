// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/adoscope"
	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/ghscope"
	"github.com/cjohnstoniv/wardyn/internal/policyref"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/secretmask"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// previousProxyTag is the last final release a pinned proxy may still run.
// Operators pin the proxy image apart from wardynd (WARDYN_PROXY_IMAGE,
// k8s.proxyImage), so the config this tree writes meets that release's proxy,
// whose strict decoder refuses any key it does not know. Its key set was
// generated at the tag by internal/egress/proxy's configKeyPaths; bump both at
// each release.
const previousProxyTag = "v0.11.2"

// refusedByPreviousProxy returns the first key in a proxy config that the
// previous release's decoder refuses, or "" if that proxy loads it. It walks
// the JSON the way DisallowUnknownFields does: every object key must be a
// known field, except under a map ("*" in the key set) or an opaque value
// (a key with no children, such as a grant's raw scope).
func refusedByPreviousProxy(t *testing.T, raw []byte) string {
	t.Helper()
	b, err := os.ReadFile("../egress/proxy/testdata/config-keys/" + previousProxyTag + ".txt")
	if err != nil {
		t.Fatal(err)
	}
	known := map[string]bool{}
	for k := range strings.FieldsSeq(string(b)) {
		known[k] = true
	}
	under := func(p string) bool {
		return slices.ContainsFunc(slices.Collect(maps.Keys(known)), func(k string) bool { return strings.HasPrefix(k, p) })
	}
	var cfg any
	if err := json.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	var walk func(v any, p string) string
	walk = func(v any, p string) string {
		switch x := v.(type) {
		case []any:
			for _, e := range x {
				if r := walk(e, p); r != "" {
					return r
				}
			}
		case map[string]any:
			if p != "" && !under(p+".") {
				return "" // opaque: nothing under it is checked
			}
			isMap := p != "" && under(p+".*.")
			for _, k := range slices.Sorted(maps.Keys(x)) {
				kp := strings.TrimPrefix(p+"."+k, ".")
				if isMap {
					kp = p + ".*"
				} else if !known[kp] {
					return kp
				}
				if r := walk(x[k], kp); r != "" {
					return r
				}
			}
		}
		return ""
	}
	return walk(cfg, "")
}

// TestPreviousProxyRefusesWhatItCannotHonour: a run whose policy uses a feature
// the previous proxy lacks is refused there naming the key (want), the
// fail-closed half: dispatch hands the policy to the proxy whole, so an older
// proxy stops the run instead of enforcing it without, say, its push rules.
// Every key below reached v0.11.2 except the MCP tool pins and the laptop
// gateway list, which load only while absent; add a case beside each key a
// release adds.
func TestPreviousProxyRefusesWhatItCannotHonour(t *testing.T) {
	base := runner.ProxyConfig{RunToken: "tok", ControlPlaneURL: "https://wardynd:8443", ControlPlaneCAPEM: "ca"}
	pushRules := base
	pushRules.Policy.PushRules = &types.PushRulesSpec{DenyPaths: []string{".github/workflows/"}}
	reviewHold := base
	reviewHold.Policy.PushRules = &types.PushRulesSpec{RequireReviewPaths: []string{"infra/"}, HoldSeconds: 60}
	reviewHold.Unattended = true
	unattended := base
	unattended.Unattended = true
	adoGrant := base
	adoGrant.ADOGrant = &proxy.ADOGrantConfig{Organization: "acme", Capabilities: []adoscope.Capability{adoscope.CapCodeRead}, Hosts: []string{"dev.azure.com"}}
	adoCLI := base
	adoCLI.ADOGrant = &proxy.ADOGrantConfig{Organization: "acme", Capabilities: []adoscope.Capability{adoscope.CapCodeRead}, Hosts: []string{"dev.azure.com"},
		CLITenantID: "11111111-2222-3333-4444-555555555555"}
	attributed := base
	attributed.Attribution = &policyref.Ref{Source: policyref.SourceUnit, Name: "Team A"}
	adoCaps := base
	adoCaps.Policy.AzureDevOpsCapabilities = []adoscope.Capability{adoscope.CapCodeRead}
	ghCaps := base
	ghCaps.Policy.GitHubCapabilities = []ghscope.Capability{ghscope.CapCodeRead}
	sigv4Off := base // WARDYN_AWS_SIGV4_AT_PROXY off sends no aws_sigv4 key
	sigv4On := base
	sigv4On.AWSSigV4 = &proxy.AWSSigV4Config{GrantID: uuid.New(), PortalHost: "portal.sso.us-east-1.amazonaws.com",
		AccountID: "111122223333", RoleName: "Developer", Hosts: []string{"bedrock-runtime.us-east-1.amazonaws.com"}}
	innerWalls := base
	innerWalls.Policy.HarnessInnerWalls = &types.HarnessInnerWalls{Approvals: types.InnerApprovalsWardyn}
	desktop := base
	desktop.Policy.Desktop = &types.DesktopControls{CopyOut: types.TransferAllowed}
	portRuleOn := base
	portRuleOn.PortRule = proxy.PortRuleOn
	portRuleDryRun := base
	portRuleDryRun.PortRule = proxy.PortRuleDryRun
	vmRun := base
	vmRun.VM = true
	// Only a run whose unit has a candidate allowlist carries the key.
	candidateOn := base
	candidateOn.EgressCandidate = &proxy.EgressCandidateConfig{Revision: egress.ListRevision([]string{"a.example"}), AllowedDomains: []string{"a.example"}}
	// Only a provider with path_prefixes narrows its credential rule; any other rule writes neither key.
	ruleOnly := base
	ruleOnly.Injection = []runner.InjectionGrant{{GrantID: uuid.New(), Rule: egress.InjectionRule{Host: "gw.corp.example", SecretName: "k"}}}
	prefixed := base
	prefixed.Injection = []runner.InjectionGrant{{GrantID: uuid.New(), Rule: egress.InjectionRule{Host: "gw.corp.example", SecretName: "k",
		PathPrefixes: []string{"/inference", "/deployments"}, Port: 443}}}
	// Only a provider with alias_hosts lists them on its rule, beside its port and require_tls.
	aliased := base
	aliased.Injection = []runner.InjectionGrant{{GrantID: uuid.New(), Rule: egress.InjectionRule{Host: "gw.corp.example", SecretName: "k",
		RequireTLS: true, Port: 443, AliasHosts: []string{"gw-apps.corp.example"}}}}
	// Only a provider with alias_hosts maps them to its gateway, the grant delivered or withheld.
	aliasOrigins := base
	aliasOrigins.AliasOrigins = map[string]string{"gw-apps.corp.example": "gw.corp.example:443"}
	// Only a run with a provider that lists models carries the key.
	providerModels := base
	providerModels.ProviderModels = map[string][]string{"https://gw.corp.example": {"corp-model-5"}}
	// Only a run with a provider that declares inference paths carries the key.
	inferencePaths := base
	inferencePaths.InferencePaths = map[string][]types.ProviderInferencePath{"https://gw.corp.example": {{Path: "/inference/deployments/{d}/infer", Shape: "anthropic_messages"}}}
	// Only a run whose MCP server an admin pinned carries the key.
	mcpToolPins := base
	mcpToolPins.MCPServers = []proxy.MCPServerConfig{{Key: "k", URL: "https://mcp.example/", ToolPins: map[string]string{"t": "sha256:" + strings.Repeat("0", 64)}}}
	// Only a run with a provider an admin allowed on a person's managed runner carries the key.
	laptopGateways := base
	laptopGateways.LLMLaptopGateways = []string{"https://gw.corp.example"}

	// Only a run whose outage terms differ from the default carries the key (proxyOutage).
	outageTerms := base
	outageTerms.Outage = &proxy.OutageConfig{AllowanceS: 1800, Strict: true}
	// The control plane's own policy keys (outage, local folders, kernel, recording and data_out) never reach the
	// proxy: sidecarPolicy leaves each off, so a policy that sets all of them still loads, and so does one that sets
	// only the outage terms or only the local folder walls.
	outagePolicy := base
	outagePolicy.Policy = sidecarPolicy(types.RunPolicySpec{Outage: &types.OutageControls{AllowanceMinutes: 30, Strict: true}}, dispatchParams{})
	localFoldersPolicy := base
	localFoldersPolicy.Policy = sidecarPolicy(types.RunPolicySpec{LocalFolders: &types.LocalFolderRules{DenyPull: true}}, dispatchParams{})
	controlPlaneKeys := base
	controlPlaneKeys.Policy = sidecarPolicy(types.RunPolicySpec{
		Outage:       &types.OutageControls{AllowanceMinutes: 30, Strict: true},
		LocalFolders: &types.LocalFolderRules{DenyPull: true},
		Kernel:       &types.KernelControls{Enforce: types.KernelEnforceOn},
		Recording:    types.RecordingTerminal, RecordingOutput: types.RecordingOutputOnly, DataOut: types.TransferBlocked,
	}, dispatchParams{})

	for _, tc := range []struct {
		name string
		pc   runner.ProxyConfig
		want string
	}{
		{"required fields only", base, ""},
		{"outage terms that differ from the default", outageTerms, ""},
		{"the policy keys the control plane keeps", controlPlaneKeys, ""},
		{"an outage policy the sidecar is not given", outagePolicy, ""},
		{"local folder walls the sidecar is not given", localFoldersPolicy, ""},
		{"push rules", pushRules, ""},
		{"review hold on an unattended run", reviewHold, ""},
		{"unattended", unattended, ""},
		{"azure devops grant", adoGrant, ""},
		{"an azure devops grant that signs the azure cli in", adoCLI, ""},
		{"a governed run's attribution", attributed, ""},
		{"azure devops capabilities chosen by the policy", adoCaps, ""},
		{"github capabilities chosen by the policy", ghCaps, ""},
		{"aws sigv4 re-signing off", sigv4Off, ""},
		{"aws sigv4 re-signing on", sigv4On, ""},
		// Only a run whose policy chooses inner walls carries the key, which the previous proxy knows.
		{"harness inner walls chosen by the policy", innerWalls, ""},
		// Likewise desktop rules: only a policy that sets one carries the key.
		{"desktop rules chosen by the policy", desktop, ""},
		// wardynd sends the port rule's "off" as no key (cmd/wardynd egressPortRule).
		{"port rule off, sent as no key", base, ""},
		{"port rule on", portRuleOn, ""},
		{"port rule dry run", portRuleDryRun, ""},
		{"a desktop VM run", vmRun, ""},
		{"a unit's candidate allowlist", candidateOn, ""},
		{"a credential rule with no path prefixes", ruleOnly, ""},
		{"a credential rule narrowed to path prefixes", prefixed, ""},
		{"a credential rule with alias hosts", aliased, ""},
		{"a withheld provider grant's alias origins", aliasOrigins, ""},
		{"a provider's model list", providerModels, ""},
		{"a provider's inference paths", inferencePaths, ""},
		{"an MCP server's tool pins", mcpToolPins, "mcp_servers.tool_pins"},
		{"a gateway allowed on a person's managed runner", laptopGateways, "llm_laptop_gateways"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			raw, err := runner.BuildProxyConfig(uuid.New(), tc.pc, runner.ProxyListenPort)
			if err != nil {
				t.Fatal(err)
			}
			if got := refusedByPreviousProxy(t, raw); got != tc.want {
				t.Fatalf("the %s proxy refuses key %q, want %q (\"\" = it loads):\n%s", previousProxyTag, got, tc.want, raw)
			}
		})
	}
}

// TestPreviousProxyKeySetRefusesAnUnknownKey is the walker's own control: a key the release's set lacks is named,
// at the top level and under a nested object, so a case that wants "" proves the key is known and not that nothing
// is checked.
func TestPreviousProxyKeySetRefusesAnUnknownKey(t *testing.T) {
	for raw, want := range map[string]string{
		`{"run_token":"t","not_a_key":1}`:                   "not_a_key",
		`{"run_token":"t","policy":{"not_a_policy_key":1}}`: "policy.not_a_policy_key",
		`{"run_token":"t","policy":{}}`:                     "",
	} {
		if got := refusedByPreviousProxy(t, []byte(raw)); got != want {
			t.Errorf("%s: refused %q, want %q", raw, got, want)
		}
	}
}

// TestDispatchConfigLoadsOnPreviousProxy dispatches one run per model provider
// kind through the real POST /runs door and loads the config the runner was
// handed with the previous release's key set. A key this tree adds for every
// run, rather than only for runs that use it, fails every run on an operator's
// pinned previous-release proxy.
func TestDispatchConfigLoadsOnPreviousProxy(t *testing.T) {
	const claude = `{"agent":"claude-code","repo":"acme/widgets","task":"do the thing"}`
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, srv *Server)
		body  string
		// took proves the run dispatched on the lane under test.
		took func(pc runner.ProxyConfig) bool
	}{
		{
			name: "no model credential",
			body: `{"agent":"claude-code","task":"echo hi","task_mode":"exec"}`,
			took: func(pc runner.ProxyConfig) bool { return len(pc.Injection) == 0 },
		},
		{
			name: "anthropic_api_key",
			setup: func(t *testing.T, srv *Server) {
				p := types.ModelProvider{ID: "anthropic", UID: "uid-skew-anthropic", Kind: types.ModelProviderAnthropicAPIKey,
					Harnesses: []types.ProviderHarness{{Harness: "claude-code"}}}
				srv.cfg.Secrets = skewOwnerSecret(t, providerSecretName(p.UID, providerKeyPart), []byte("sk-ant-test"))
				seedSiteConfig(t, srv, types.SiteConfig{ModelProviders: providerBlock(p)})
			},
			body: claude,
			took: injectsHost("api.anthropic.com"),
		},
		{
			name: "openai_api_key",
			setup: func(t *testing.T, srv *Server) {
				p := types.ModelProvider{ID: "openai", UID: "uid-skew-openai", Kind: types.ModelProviderOpenAIAPIKey,
					Harnesses: []types.ProviderHarness{{Harness: "codex-cli"}}}
				srv.cfg.Secrets = skewOwnerSecret(t, providerSecretName(p.UID, providerKeyPart), []byte("sk-openai-test"))
				seedSiteConfig(t, srv, types.SiteConfig{ModelProviders: providerBlock(p)})
			},
			body: `{"agent":"codex-cli","repo":"acme/widgets","task":"do the thing"}`,
			took: injectsHost("api.openai.com"),
		},
		{
			// A custom endpoint with only settings the previous release already honours (no deployments, no alias_hosts): its refusals name the
			// configured gateway, so the config carries no provider_names key (see runner.ProviderNamesFor).
			name: "custom_endpoint with only pre-existing settings",
			setup: func(t *testing.T, srv *Server) {
				p := types.ModelProvider{ID: "corp", Name: "Corp gateway", UID: "uid-skew-custom", Kind: types.ModelProviderCustomEndpoint, BaseURL: "https://gateway.corp.example/inference",
					Harnesses: []types.ProviderHarness{{Harness: "claude-code", Path: "/anthropic"}}}
				srv.cfg.Secrets = skewOwnerSecret(t, providerSecretName(p.UID, providerKeyPart), []byte("sk-custom-test"))
				seedSiteConfig(t, srv, types.SiteConfig{ModelProviders: providerBlock(p)})
			},
			body: claude,
			took: injectsHost("gateway.corp.example"),
		},
		{
			name: "anthropic_subscription",
			setup: func(t *testing.T, srv *Server) {
				p := types.ModelProvider{ID: "sub", UID: "uid-skew-sub", Kind: types.ModelProviderAnthropicSubscription,
					Harnesses: []types.ProviderHarness{{Harness: "claude-code"}}}
				srv.cfg.Secrets = skewOwnerSecret(t, providerSecretName(p.UID, providerOAuthPart), subBlob("sub-tok"))
				srv.cfg.AgentImages = map[string]string{"claude-code": "wardyn/agent-claude-code:local"}
				seedSiteConfig(t, srv, types.SiteConfig{ModelProviders: providerBlock(p)})
			},
			body: claude,
			took: injectsHost("api.anthropic.com"),
		},
		{
			name: "bedrock_bearer",
			setup: func(t *testing.T, srv *Server) {
				p := types.ModelProvider{ID: "br-key", UID: "uid-skew-br", Kind: types.ModelProviderBedrockBearer,
					Bedrock:   &types.BedrockSettings{Region: "us-east-1"},
					Harnesses: []types.ProviderHarness{{Harness: "claude-code", Model: "us.anthropic.claude-sonnet-4-5-20250929-v1:0"}}}
				srv.cfg.Secrets = skewOwnerSecret(t, providerSecretName(p.UID, providerKeyPart), []byte("ABSK-skew"))
				seedSiteConfig(t, srv, types.SiteConfig{ModelProviders: providerBlock(p)})
			},
			body: claude,
			took: func(pc runner.ProxyConfig) bool { return len(pc.Injection) == 1 && len(pc.MITMHosts) == 1 },
		},
		{
			name: "bedrock_sso",
			setup: func(t *testing.T, srv *Server) {
				p := reauthProvider() // the provider liveSSOBlob was captured for
				raw, err := json.Marshal(liveSSOBlob())
				if err != nil {
					t.Fatal(err)
				}
				srv.cfg.Secrets = skewOwnerSecret(t, providerSecretName(p.UID, providerSSOPart), raw)
				srv.cfg.AWSSSOProxyInject, srv.cfg.MaskRegistry = true, secretmask.NewRegistry()
				seedSiteConfig(t, srv, types.SiteConfig{ModelProviders: providerBlock(p)})
			},
			body: claude,
			took: func(pc runner.ProxyConfig) bool { return len(pc.Injection) == 1 && len(pc.MITMHosts) == 1 },
		},
		{
			// Every routing knob the previous release already honoured, on a
			// key-provider run with a token-bearing artifact redirect.
			name: "key provider behind every site routing setting",
			setup: func(t *testing.T, srv *Server) {
				p := types.ModelProvider{ID: "anthropic", UID: "uid-skew-key", Kind: types.ModelProviderAnthropicAPIKey,
					Harnesses: []types.ProviderHarness{{Harness: "claude-code"}}}
				sec := skewOwnerSecret(t, providerSecretName(p.UID, providerKeyPart), []byte("sk-ant-skew"))
				sec.m["corp-proxy-url"] = []byte("http://proxy.corp:3128")
				sec.m["npm-artifactory-token"] = []byte("s3cr3t-npm-token")
				srv.cfg.Secrets = sec
				srv.cfg.TrustedCAPEM = "corp-ca"
				seedSiteConfig(t, srv, types.SiteConfig{
					ModelProviders:         providerBlock(p),
					UpstreamProxySecretRef: "corp-proxy-url",
					UpstreamProxyNoProxy:   []string{"10.0.0.0/8", ".corp.example"},
					InternalHosts:          []types.InternalHost{{HostSuffix: "artifactory.corp", CIDRs: []string{"10.1.0.0/16"}}},
					EgressRedirects: []types.EgressRedirect{
						{From: "https://registry.npmjs.org/", To: "https://artifactory.corp/npm", TokenSecretRef: "npm-artifactory-token", Ecosystem: "npm"},
					},
				})
			},
			body: `{"agent":"claude-code","repo":"acme/widgets","task":"do the thing","inline_policy":` +
				`{"allowed_domains":["api.anthropic.com","registry.npmjs.org"],"min_confinement_class":"CC2"}}`,
			took: func(pc runner.ProxyConfig) bool {
				return pc.UpstreamProxyURL != "" && len(pc.UpstreamProxyNoProxy) == 2 && len(pc.InternalHosts) == 1 &&
					pc.TrustedCAPEM != "" && injectsHost("api.anthropic.com")(pc) && injectsHost("artifactory.corp")(pc)
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fr := &fakeRunner{}
			// Its own database: seedSiteConfig writes the singleton site config, which another
			// package's test on the shared database would otherwise read mid-window.
			srv := pgHarnessOnPool(t, fr, throwawayBarePGPool(t))
			srv.cfg.ControlPlaneURL, srv.cfg.ControlPlaneCAPEM = "https://wardynd:8443", "internal-ca"
			if tc.setup != nil {
				tc.setup(t, srv)
			}
			w := do(t, srv, http.MethodPost, "/api/v1/runs", adminToken, tc.body)
			if w.Code != http.StatusCreated {
				t.Fatalf("create run: code = %d, want 201; body=%s", w.Code, w.Body.String())
			}
			fr.waitForSandbox(t)
			spec := fr.lastSpec
			if !tc.took(spec.ProxyConfig) {
				t.Fatalf("the run did not dispatch on the %s lane: ProxyConfig = %+v", tc.name, spec.ProxyConfig)
			}
			raw, err := runner.BuildProxyConfig(spec.RunID, spec.ProxyConfig, runner.ProxyListenPort)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(raw), `"provider_names"`) {
				t.Fatalf("the %s run's config carries provider_names without provider_deployments:\n%s", tc.name, raw)
			}
			if k := refusedByPreviousProxy(t, raw); k != "" {
				t.Fatalf("the %s proxy refuses key %q, so every %s run fails at sidecar start on an operator who "+
					"pinned that image. Make the key omitempty and set it only for runs that use its feature.\n%s",
					previousProxyTag, k, tc.name, raw)
			}
		})
	}
}

func injectsHost(host string) func(runner.ProxyConfig) bool {
	return func(pc runner.ProxyConfig) bool {
		return slices.ContainsFunc(pc.Injection, func(g runner.InjectionGrant) bool { return g.Rule.Host == host })
	}
}

// skewOwnerSecret is a secret store holding one value in the admin token's
// own namespace — the run owner of every POST /runs here.
func skewOwnerSecret(t *testing.T, name string, value []byte) *memSecrets {
	t.Helper()
	sec := &memSecrets{m: map[string][]byte{}}
	if err := sec.For(adminTokenPrincipal).Put(context.Background(), name, value); err != nil {
		t.Fatal(err)
	}
	return sec
}

// seedSiteConfig stores sc and restores the empty singleton afterwards, so it
// cannot leak into another test sharing WARDYN_TEST_PG.
func seedSiteConfig(t *testing.T, srv *Server, sc types.SiteConfig) {
	t.Helper()
	if _, err := srv.cfg.Store.PutSiteConfig(context.Background(), sc); err != nil {
		t.Fatalf("seed site config: %v", err)
	}
	t.Cleanup(func() { _, _ = srv.cfg.Store.PutSiteConfig(context.Background(), types.SiteConfig{}) })
}
