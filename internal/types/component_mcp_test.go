// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package types_test

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/adoscope"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/ghscope"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

func mcpDef(url string, hosts ...string) types.ComponentDefinition {
	return types.ComponentDefinition{Hosts: hosts, MCP: &types.ComponentMCP{URL: url, Transport: types.ComponentMCPTransportHTTP}}
}

func mcpHeader(host string) types.ComponentSecret {
	return types.ComponentSecret{SecretName: "linear-key", Delivery: types.ComponentDelivery{Mode: types.ComponentDeliveryHeader, Host: host}}
}

// TestComponentMCP_ValidateHttpsHostInHosts: the URL is https, carries no
// credentials, and its host is one of the component's hosts on the URL's port.
func TestComponentMCP_ValidateHttpsHostInHosts(t *testing.T) {
	ok := []types.ComponentDefinition{
		mcpDef("https://mcp.linear.app/mcp", "mcp.linear.app"),
		mcpDef("https://mcp.linear.app:443/mcp", "mcp.linear.app:443"),
		mcpDef("https://mcp.linear.app/mcp", "mcp.linear.app:443"),
		mcpDef("https://mcp.example.com:8443/mcp?profile=a", "mcp.example.com:8443"),
	}
	for _, d := range ok {
		if err := d.Validate(proxy.ValidDomainEntry, true); err != nil {
			t.Errorf("%s: %v", d.MCP.URL, err)
		}
	}
	bad := map[string]types.ComponentDefinition{
		"plain http":        mcpDef("http://mcp.linear.app/mcp", "mcp.linear.app"),
		"userinfo":          mcpDef("https://u:p@mcp.linear.app/mcp", "mcp.linear.app"),
		"host not listed":   mcpDef("https://mcp.linear.app/mcp", "api.linear.app"),
		"other port":        mcpDef("https://mcp.example.com:8443/mcp", "mcp.example.com"),
		"not a url":         mcpDef("mcp.linear.app/mcp", "mcp.linear.app"),
		"fragment":          mcpDef("https://mcp.linear.app/mcp#x", "mcp.linear.app"),
		"control byte":      mcpDef("https://mcp.linear.app/m\ncp", "mcp.linear.app"),
		"unknown transport": {Hosts: []string{"mcp.linear.app"}, MCP: &types.ComponentMCP{URL: "https://mcp.linear.app/mcp", Transport: "websocket"}},
		"launch on http": {Hosts: []string{"mcp.linear.app"}, MCP: &types.ComponentMCP{URL: "https://mcp.linear.app/mcp", Transport: types.ComponentMCPTransportHTTP,
			Launch: &types.ComponentMCPLaunch{Command: "npx", Args: []string{"@example/mcp@1.0.0"}}}},
	}
	for name, d := range bad {
		if err := d.Validate(proxy.ValidDomainEntry, true); err == nil || !strings.HasPrefix(err.Error(), "mcp.") {
			t.Errorf("%s: want an mcp.* refusal, got %v", name, err)
		}
	}

	// Its secret is a header to the server's own host, over TLS: never env,
	// file, another host or plain HTTP — for an organisation's row too.
	good := mcpDef("https://mcp.linear.app/mcp", "mcp.linear.app")
	good.Secrets = []types.ComponentSecret{mcpHeader("mcp.linear.app")}
	if err := good.Validate(proxy.ValidDomainEntry, true); err != nil {
		t.Fatalf("header secret to the server: %v", err)
	}
	secrets := map[string]types.ComponentSecret{
		"env":        {SecretName: "linear-key", Delivery: types.ComponentDelivery{Mode: types.ComponentDeliveryEnv, Var: "LINEAR_KEY"}},
		"file":       {SecretName: "linear-key", Delivery: types.ComponentDelivery{Mode: types.ComponentDeliveryFile, File: "linear.key"}},
		"other host": mcpHeader("api.linear.app"),
		"plain http": {SecretName: "linear-key", Delivery: types.ComponentDelivery{Mode: types.ComponentDeliveryHeader, Host: "mcp.linear.app", PlainHTTP: true}},
	}
	for name, s := range secrets {
		d := mcpDef("https://mcp.linear.app/mcp", "mcp.linear.app", "api.linear.app")
		d.Secrets = []types.ComponentSecret{s}
		if err := d.Validate(proxy.ValidDomainEntry, false); err == nil || !strings.Contains(err.Error(), "MCP server's secret") {
			t.Errorf("%s: want the MCP secret refusal, got %v", name, err)
		}
	}
}

func localMCP(command string, args ...string) types.ComponentDefinition {
	return types.ComponentDefinition{Hosts: []string{"api.example.com"},
		MCP: &types.ComponentMCP{Transport: types.ComponentMCPTransportStdio, Launch: &types.ComponentMCPLaunch{Command: command, Args: args}}}
}

// TestComponentMCP_StdioLaunch: a server that runs in the sandbox has a launch
// command and no url; the command is npx or an absolute path, and a package
// npx fetches names one exact version. Its secrets follow every component's
// rules: env and file enter the sandbox, a header goes to one of its hosts.
func TestComponentMCP_StdioLaunch(t *testing.T) {
	ok := map[string]types.ComponentDefinition{
		"npx -y scoped":    localMCP("npx", "-y", "@example/mcp-server@1.4.2", "--root", "/work"),
		"npx bare":         localMCP("npx", "mcp-server-x@0.1.0-rc.1"),
		"absolute program": localMCP("/usr/local/bin/mcp-files", "--read-only"),
		"absolute no args": localMCP("/opt/mcp/server"),
	}
	for name, d := range ok {
		for _, person := range []bool{false, true} {
			if err := d.Validate(proxy.ValidDomainEntry, person); err != nil {
				t.Errorf("%s (person %v): %v", name, person, err)
			}
		}
		if !d.LocalMCP() || d.RemoteMCP() {
			t.Errorf("%s: LocalMCP %v RemoteMCP %v", name, d.LocalMCP(), d.RemoteMCP())
		}
	}
	withURL := localMCP("npx", "@example/mcp@1.0.0")
	withURL.MCP.URL = "https://api.example.com/mcp"
	bad := map[string]types.ComponentDefinition{
		"url":            withURL,
		"no launch":      {Hosts: []string{"api.example.com"}, MCP: &types.ComponentMCP{Transport: types.ComponentMCPTransportStdio}},
		"relative":       localMCP("bin/server"),
		"bare name":      localMCP("node", "server.js"),
		"unclean path":   localMCP("/opt/../bin/sh"),
		"npx unpinned":   localMCP("npx", "-y", "@example/mcp-server"),
		"npx latest":     localMCP("npx", "@example/mcp-server@latest"),
		"npx range":      localMCP("npx", "@example/mcp-server@^1.4.2"),
		"npx no package": localMCP("npx", "-y"),
		"npx --package":  localMCP("npx", "--package=@example/mcp-server@1.4.2", "mcp-server"),
		"abs npx":        localMCP("/usr/bin/npx", "@example/mcp-server@1"),
		"control byte":   localMCP("/opt/mcp/server", "a\nb"),
		"too many args":  localMCP("/opt/mcp/server", make([]string, types.MaxComponentMCPArgs+1)...),
	}
	for name, d := range bad {
		if err := d.Validate(proxy.ValidDomainEntry, true); err == nil || !strings.HasPrefix(err.Error(), "mcp.") {
			t.Errorf("%s: want an mcp.* refusal, got %v", name, err)
		}
	}
	d := localMCP("npx", "-y", "@example/mcp-server@1.4.2")
	d.Secrets = []types.ComponentSecret{
		{SecretName: "gh-token", Delivery: types.ComponentDelivery{Mode: types.ComponentDeliveryEnv, Var: "GITHUB_TOKEN"}},
		{SecretName: "api-key", Delivery: types.ComponentDelivery{Mode: types.ComponentDeliveryHeader, Host: "api.example.com"}},
	}
	if err := d.Validate(proxy.ValidDomainEntry, true); err != nil {
		t.Fatalf("env and header secrets on a local server: %v", err)
	}
	if remote := mcpDef("https://mcp.linear.app/mcp", "mcp.linear.app"); !remote.RemoteMCP() || remote.LocalMCP() {
		t.Error("an http server is remote")
	}
}

// TestComponentMCP_SSERefused: an SSE server's endpoint event names a path
// outside the broker route, so the transport is refused when written.
func TestComponentMCP_SSERefused(t *testing.T) {
	d := types.ComponentDefinition{Hosts: []string{"mcp.linear.app"}, MCP: &types.ComponentMCP{URL: "https://mcp.linear.app/sse", Transport: "sse"}}
	err := d.Validate(proxy.ValidDomainEntry, true)
	if err == nil || !strings.Contains(err.Error(), "SSE are not supported yet") {
		t.Fatalf("want the SSE refusal, got %v", err)
	}
}

// TestComponentMCP_CLIExclusive: one component is an MCP server or a CLI
// credential card, never both.
func TestComponentMCP_CLIExclusive(t *testing.T) {
	d := mcpDef("https://mcp.linear.app/mcp", "mcp.linear.app")
	d.CLI = &types.ComponentCLI{Kind: types.CLIKindAWS, AWS: &types.CLIAWS{StartURL: "https://x.awsapps.com/start",
		SSORegion: "us-east-1", AccountID: "123456789012", RoleName: "Dev", Region: "us-east-1"}}
	err := d.Validate(proxy.ValidDomainEntry, false)
	if err == nil || !strings.Contains(err.Error(), "not both") {
		t.Fatalf("want the mcp/cli refusal, got %v", err)
	}
}

// TestComponentRef_MCPHarnessesShape: harness ids, each once, never on a
// built-in.
func TestComponentRef_MCPHarnessesShape(t *testing.T) {
	id := uuid.New()
	inline := mcpDef("https://mcp.linear.app/mcp", "mcp.linear.app")
	ok := []types.ComponentRef{
		{ID: &id, MCPHarnesses: []string{"claude-code", "codex-cli"}},
		{Inline: &inline, MCPHarnesses: []string{"claude-code"}},
	}
	for _, r := range ok {
		if err := r.Validate(proxy.ValidDomainEntry); err != nil {
			t.Errorf("%v: %v", r.MCPHarnesses, err)
		}
	}
	bad := []types.ComponentRef{
		{ID: &id, MCPHarnesses: []string{"claude-code", "claude-code"}},
		{ID: &id, MCPHarnesses: []string{"Claude Code"}},
		{Builtin: types.ComponentBuiltinGitHub, Org: "o", Repos: []string{"o/r"}, MCPHarnesses: []string{"claude-code"}},
	}
	for _, r := range bad {
		if err := r.Validate(proxy.ValidDomainEntry); err == nil {
			t.Errorf("%v: want a refusal", r.MCPHarnesses)
		}
	}
}

// TestComponentMCP_GatewayAudience: the audience is an organisation's remote server's alone, one
// printable line within its bound. A person's own server and a stdio one are refused.
func TestComponentMCP_GatewayAudience(t *testing.T) {
	with := func(aud string) types.ComponentDefinition {
		d := mcpDef("https://mcp.corp.example/mcp", "mcp.corp.example")
		d.MCP.GatewayAudience = aud
		return d
	}
	for _, aud := range []string{"", "https://mcp.corp.example/wardyn", strings.Repeat("a", types.MaxComponentMCPGatewayAudience)} {
		if err := with(aud).Validate(proxy.ValidDomainEntry, false); err != nil {
			t.Errorf("org, audience %.20q: %v", aud, err)
		}
	}
	for name, aud := range map[string]string{
		"padded":    " gw",
		"control":   "gw\nx",
		"too long":  strings.Repeat("a", types.MaxComponentMCPGatewayAudience+1),
		"not UTF-8": "gw\xff",
	} {
		if err := with(aud).Validate(proxy.ValidDomainEntry, false); err == nil || !strings.HasPrefix(err.Error(), "mcp.gateway_audience") {
			t.Errorf("%s: want an mcp.gateway_audience refusal, got %v", name, err)
		}
	}
	if err := with("gw").Validate(proxy.ValidDomainEntry, true); err == nil || !strings.HasPrefix(err.Error(), "mcp.gateway_audience") {
		t.Errorf("a person's own server: want an mcp.gateway_audience refusal, got %v", err)
	}
	local := localMCP("npx", "-y", "@example/mcp@1.0.0")
	local.MCP.GatewayAudience = "gw"
	if err := local.Validate(proxy.ValidDomainEntry, false); err == nil || !strings.HasPrefix(err.Error(), "mcp.gateway_audience") {
		t.Errorf("a stdio server: want an mcp.gateway_audience refusal, got %v", err)
	}
}

// TestComponentMCP_Sandbox: the sandbox block is a stdio server's alone; its mode is one of the three, an
// overlay rides narrower and a spec own; a spec leaves empty what an MCP sandbox cannot have; and neither
// carries a hold rule.
func TestComponentMCP_Sandbox(t *testing.T) {
	with := func(d types.ComponentDefinition, p types.ComponentMCPSandboxPolicy) types.ComponentDefinition {
		d.MCP.Sandbox = &types.ComponentMCPSandbox{Policy: p}
		return d
	}
	stdio := func() types.ComponentDefinition { return localMCP("npx", "@example/mcp-server@1.4.2") }
	hosts := []string{"docs.example.com"}
	hold := []types.HostRuleSet{{Rules: []types.HostRule{{Host: "docs.example.com", Effect: types.HostRuleAllow}, {Host: "x.example.com", Effect: types.HostRuleHold}}}}
	approveEach := []types.HostRuleSet{{Rules: []types.HostRule{{Host: "docs.example.com", Effect: types.HostRuleAllow}, {Host: "x.example.com", Effect: types.HostRuleApproveEach}}}}
	allowDeny := []types.HostRuleSet{{Rules: []types.HostRule{{Host: "docs.example.com", Effect: types.HostRuleAllow}, {Host: "x.example.com", Effect: types.HostRuleDeny}}}}
	ok := map[string]types.ComponentDefinition{
		"no block":                 stdio(),
		"same":                     with(stdio(), types.ComponentMCPSandboxPolicy{Mode: types.ComponentMCPSandboxSame}),
		"narrower, overlay":        with(stdio(), types.ComponentMCPSandboxPolicy{Mode: types.ComponentMCPSandboxNarrower, Overlay: &types.CeilingOverlay{AllowedDomains: &hosts}}),
		"own, egress spec":         with(stdio(), types.ComponentMCPSandboxPolicy{Mode: types.ComponentMCPSandboxOwn, Spec: &types.RunPolicySpec{AllowedDomains: hosts}}),
		"own, allow and deny":      with(stdio(), types.ComponentMCPSandboxPolicy{Mode: types.ComponentMCPSandboxOwn, Spec: &types.RunPolicySpec{HostRules: allowDeny}}),
		"narrower, allow and deny": with(stdio(), types.ComponentMCPSandboxPolicy{Mode: types.ComponentMCPSandboxNarrower, Overlay: &types.CeilingOverlay{HostRules: &allowDeny}}),
	}
	for name, d := range ok {
		if err := d.Validate(proxy.ValidDomainEntry, true); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	bad := map[string]struct {
		def  types.ComponentDefinition
		want string
	}{
		"on a remote server": {with(mcpDef("https://mcp.linear.app/mcp", "mcp.linear.app"), types.ComponentMCPSandboxPolicy{Mode: types.ComponentMCPSandboxSame}), "mcp.sandbox: "},
		"empty mode":         {with(stdio(), types.ComponentMCPSandboxPolicy{}), "mcp.sandbox.policy.mode: "},
		"unknown mode":       {with(stdio(), types.ComponentMCPSandboxPolicy{Mode: "wider"}), "mcp.sandbox.policy.mode: "},
		"overlay on same":    {with(stdio(), types.ComponentMCPSandboxPolicy{Mode: types.ComponentMCPSandboxSame, Overlay: &types.CeilingOverlay{}}), "mcp.sandbox.policy.overlay: "},
		"overlay on own":     {with(stdio(), types.ComponentMCPSandboxPolicy{Mode: types.ComponentMCPSandboxOwn, Overlay: &types.CeilingOverlay{}}), "mcp.sandbox.policy.overlay: "},
		"spec on narrower":   {with(stdio(), types.ComponentMCPSandboxPolicy{Mode: types.ComponentMCPSandboxNarrower, Spec: &types.RunPolicySpec{}}), "mcp.sandbox.policy.spec: "},
		"spec, hold rule": {with(stdio(), types.ComponentMCPSandboxPolicy{Mode: types.ComponentMCPSandboxOwn,
			Spec: &types.RunPolicySpec{HostRules: hold}}), "mcp.sandbox.policy.spec.host_rules[0].rules[1].effect: "},
		"spec, approve_each rule": {with(stdio(), types.ComponentMCPSandboxPolicy{Mode: types.ComponentMCPSandboxOwn,
			Spec: &types.RunPolicySpec{HostRules: approveEach}}), "mcp.sandbox.policy.spec.host_rules[0].rules[1].effect: approve_each is not allowed in an MCP sandbox's policy; use allow or deny"},
		"overlay, approve_each rule": {with(stdio(), types.ComponentMCPSandboxPolicy{Mode: types.ComponentMCPSandboxNarrower,
			Overlay: &types.CeilingOverlay{HostRules: &approveEach}}), "mcp.sandbox.policy.overlay.host_rules[0].rules[1].effect: approve_each is not allowed in an MCP sandbox's policy; use allow or deny"},
		"overlay, hold rule": {with(stdio(), types.ComponentMCPSandboxPolicy{Mode: types.ComponentMCPSandboxNarrower,
			Overlay: &types.CeilingOverlay{HostRules: &hold}}), "mcp.sandbox.policy.overlay.host_rules[0].rules[1].effect: "},
		"overlay, resources": {with(stdio(), types.ComponentMCPSandboxPolicy{Mode: types.ComponentMCPSandboxNarrower,
			Overlay: &types.CeilingOverlay{Resources: &types.ResourcesOverlay{}}}), "mcp.sandbox.policy.overlay.resources: "},
		"overlay, raw secret values": {with(stdio(), types.ComponentMCPSandboxPolicy{Mode: types.ComponentMCPSandboxNarrower,
			Overlay: &types.CeilingOverlay{LLMInspection: &types.LLMInspectionSpec{WorkspaceSecretValues: []string{"s3cr3t-value"}}}}),
			"mcp.sandbox.policy.overlay.llm_inspection.workspace_secret_values may not be set on a policy write "},
	}
	for name, tc := range bad {
		err := tc.def.Validate(proxy.ValidDomainEntry, true)
		if err == nil || !strings.HasPrefix(err.Error(), tc.want) {
			t.Errorf("%s: %v, want an error starting %q", name, err, tc.want)
		}
	}
}

// TestComponentMCP_SandboxSpecAlwaysEmptyKnobs: each of the fourteen knobs an MCP sandbox cannot have (no
// harness, terminal, desktop or repository) is refused in an own spec, by its field path.
func TestComponentMCP_SandboxSpecAlwaysEmptyKnobs(t *testing.T) {
	for knob, set := range map[string]func(*types.RunPolicySpec){
		"workspace_mounts": func(s *types.RunPolicySpec) {
			s.WorkspaceMounts = []types.WorkspaceMount{{Source: "/src", Target: "/work"}}
		},
		"workspace_repos":           func(s *types.RunPolicySpec) { s.WorkspaceRepos = []types.WorkspaceRepo{{Repo: "acme/api"}} },
		"llm_inspection":            func(s *types.RunPolicySpec) { s.LLMInspection = &types.LLMInspectionSpec{} },
		"ui_apps":                   func(s *types.RunPolicySpec) { s.UIApps = []types.UIApp{{Name: "app", Port: 3000}} },
		"tool_rules":                func(s *types.RunPolicySpec) { s.ToolRules = []types.ToolRule{{Tool: "*", Effect: types.ToolDeny}} },
		"git_push_any_branch":       func(s *types.RunPolicySpec) { s.GitPushAnyBranch = true },
		"push_rules":                func(s *types.RunPolicySpec) { s.PushRules = &types.PushRulesSpec{} },
		"azure_devops_capabilities": func(s *types.RunPolicySpec) { s.AzureDevOpsCapabilities = []adoscope.Capability{"code_read"} },
		"github_capabilities":       func(s *types.RunPolicySpec) { s.GitHubCapabilities = []ghscope.Capability{"contents_read"} },
		"harness_inner_walls":       func(s *types.RunPolicySpec) { s.HarnessInnerWalls = &types.HarnessInnerWalls{} },
		"desktop":                   func(s *types.RunPolicySpec) { s.Desktop = &types.DesktopControls{} },
		"recording":                 func(s *types.RunPolicySpec) { s.Recording = "terminal" },
		"recording_output":          func(s *types.RunPolicySpec) { s.RecordingOutput = types.RecordingOutputOnly },
		"tool_arg_rules": func(s *types.RunPolicySpec) {
			s.ToolArgRules = []types.ToolArgRule{{Tool: "mcp__github__create_issue", When: []types.ArgPredicate{{Arg: "/repo", Op: types.ArgOpEq, Value: json.RawMessage(`"org/a"`)}}}}
		},
	} {
		spec := &types.RunPolicySpec{AllowedDomains: []string{"docs.example.com"}}
		set(spec)
		d := localMCP("npx", "@example/mcp-server@1.4.2")
		d.MCP.Sandbox = &types.ComponentMCPSandbox{Policy: types.ComponentMCPSandboxPolicy{Mode: types.ComponentMCPSandboxOwn, Spec: spec}}
		want := "mcp.sandbox.policy.spec." + knob + ": an MCP sandbox has no harness, terminal, desktop or repository, so this stays empty"
		if err := d.Validate(proxy.ValidDomainEntry, true); err == nil || err.Error() != want {
			t.Errorf("%s: %v, want %q", knob, err, want)
		}
	}
}

// TestValidComponentEnvName: the exported rule is the component rule.
func TestValidComponentEnvName(t *testing.T) {
	for name, ok := range map[string]bool{"FILES_ROOT": true, "ANTHROPIC_API_KEY": true, "WARDYN_X": false, "LD_PRELOAD": false, "lower": false} {
		if err := types.ValidComponentEnvName(name); (err == nil) != ok {
			t.Errorf("%s: %v, want ok %v", name, err, ok)
		}
	}
}

// A local server's sandbox reads its config under the upper-case rule, so npm_config_cache, which any other
// component's config may set, is refused for it when the definition is saved; the same config is fine without the
// local server, and other config keys are fine with it.
func TestComponentMCP_LocalServerRefusesNpmCacheConfig(t *testing.T) {
	local := func(cfg map[string]string) types.ComponentDefinition {
		d := localMCP("npx", "@example/mcp-server@1.4.2")
		d.Config = cfg
		return d
	}
	for _, personDefined := range []bool{false, true} {
		err := local(map[string]string{types.NpmCacheEnv: "/data/npm"}).Validate(proxy.ValidDomainEntry, personDefined)
		if err == nil || !strings.Contains(err.Error(), `config: key "npm_config_cache" must match`) {
			t.Errorf("local server with npm_config_cache (person-defined %v): %v, want the must-match refusal", personDefined, err)
		}
		if err := local(map[string]string{"FILES_ROOT": "/data"}).Validate(proxy.ValidDomainEntry, personDefined); err != nil {
			t.Errorf("local server with FILES_ROOT (person-defined %v): %v, want nil", personDefined, err)
		}
		plain := types.ComponentDefinition{Config: map[string]string{types.NpmCacheEnv: "/data/npm"}}
		if err := plain.Validate(proxy.ValidDomainEntry, personDefined); err != nil {
			t.Errorf("non-MCP component with npm_config_cache (person-defined %v): %v, want nil", personDefined, err)
		}
	}
}
