// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package remote_test

import (
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/remote"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire/runnertest"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// proxySettingCases sets each run proxy setting on its own.
var proxySettingCases = map[string]func(*runner.ProxyConfig){
	runnerwire.ProxySettingAWSSigV4:       func(pc *runner.ProxyConfig) { pc.AWSSigV4 = &proxy.AWSSigV4Config{} },
	runnerwire.ProxySettingScrubResponses: func(pc *runner.ProxyConfig) { pc.ScrubResponses = true },
	runnerwire.ProxySettingVM:             func(pc *runner.ProxyConfig) { pc.VM = true },
	runnerwire.ProxySettingPortRule:       func(pc *runner.ProxyConfig) { pc.PortRule = "on" },
	runnerwire.ProxySettingLocalModels: func(pc *runner.ProxyConfig) {
		pc.LocalModels = map[string]types.LocalModelSettings{"http://models.internal:11434": {}}
	},
	runnerwire.ProxySettingKubeAPI:          func(pc *runner.ProxyConfig) { pc.KubeAPI = &proxy.KubeAPIGrant{} },
	runnerwire.ProxySettingCanonicalRepos:   func(pc *runner.ProxyConfig) { pc.CanonicalPushRepos = true },
	runnerwire.ProxySettingPushHoldRemovals: func(pc *runner.ProxyConfig) { pc.PushHoldRemovals = true },
	runnerwire.ProxySettingGatewayIdentity: func(pc *runner.ProxyConfig) {
		pc.GatewayIdentity = []proxy.GatewayIdentityRoute{{Host: "gw.corp.example", Port: 443, ProviderID: "p", Audience: "a"}}
	},
	runnerwire.ProxySettingGitPushWithheld: func(pc *runner.ProxyConfig) {
		pc.GitPushWithheld = map[string]string{"github.com": "this run may not push"}
	},
	runnerwire.ProxySettingForgeHosts:     func(pc *runner.ProxyConfig) { pc.ForgeHosts = []string{"ghe.corp.example"} },
	runnerwire.ProxySettingAllowedModels:  func(pc *runner.ProxyConfig) { pc.ModelLimit = &runner.ModelLimit{Models: []string{"model-a"}} },
	runnerwire.ProxySettingMCPApproveEach: func(pc *runner.ProxyConfig) { pc.MCPApproveEach = &proxy.MCPApproveEachConfig{} },
	runnerwire.ProxySettingMCPSendOnce: func(pc *runner.ProxyConfig) {
		pc.MCPApproveEach = &proxy.MCPApproveEachConfig{SendOnce: true}
	},
	runnerwire.ProxySettingNoNetwork: func(pc *runner.ProxyConfig) { pc.NoNetwork = true },
	runnerwire.ProxySettingRunInputs: func(pc *runner.ProxyConfig) { pc.RunInputs = true },
	runnerwire.ProxySettingOutage:    func(pc *runner.ProxyConfig) { pc.Outage = &proxy.OutageConfig{AllowanceS: 1800, Strict: true} },
	runnerwire.ProxySettingEgressCandidate: func(pc *runner.ProxyConfig) {
		pc.EgressCandidate = &proxy.EgressCandidateConfig{Revision: "sha256:00", AllowedDomains: []string{}}
	},
	runnerwire.ProxySettingRefuseIPLiterals: func(pc *runner.ProxyConfig) {
		pc.Policy.RefuseIPLiterals, pc.Policy.AllowAllEgress = true, true
	},
	runnerwire.ProxySettingHostRules: func(pc *runner.ProxyConfig) {
		pc.Policy.HostRules = []types.HostRuleSet{{Rules: []types.HostRule{{Host: "api.example.com", Effect: types.HostRuleDeny}}}}
	},
	runnerwire.ProxySettingToolArgRules: func(pc *runner.ProxyConfig) {
		pc.Policy.ToolArgRules = []types.ToolArgRule{{Tool: "mcp__github__create_issue",
			When: []types.ArgPredicate{{Arg: "/repo", Op: types.ArgOpEq, Value: json.RawMessage(`"org/a"`)}}}}
	},
	runnerwire.ProxySettingLLMHeaders: func(pc *runner.ProxyConfig) {
		pc.LLMHeaders = map[string]map[string]string{"gw.corp.example": {"X-Team": "platform"}}
	},
	runnerwire.ProxySettingLLMSecretHeaders: func(pc *runner.ProxyConfig) {
		pc.LLMSecretHeaders = []proxy.InjectionConfig{{GrantID: uuid.New(), InjectionRule: egress.InjectionRule{
			Host: "gw.corp.example", Header: "X-Upstream-Key", Format: "%s", RequireTLS: true}}}
	},
	runnerwire.ProxySettingProviderModels: func(pc *runner.ProxyConfig) {
		pc.ProviderModels = map[string][]string{"https://gw.corp.example/inference": {"model-a"}}
	},
	runnerwire.ProxySettingInferencePaths: func(pc *runner.ProxyConfig) {
		pc.InferencePaths = map[string][]types.ProviderInferencePath{"https://gw.corp.example/inference": {{Path: "/inference/deployments/{d}/infer", Shape: "anthropic_messages"}}}
	},
	runnerwire.ProxySettingProviderDeployments: func(pc *runner.ProxyConfig) {
		pc.ProviderDeployments = map[string]runner.ProviderDeployments{"https://gw.corp.example/inference": {
			Map: map[string]string{"dep-1": "model-a"}, Routes: []runner.DeploymentRoute{{Path: "/inference/deployments/{id}/infer", Shape: "openai_chat"}}}}
	},
	runnerwire.ProxySettingInjectionPathPrefixes: func(pc *runner.ProxyConfig) {
		pc.Injection = []runner.InjectionGrant{{GrantID: uuid.New(), Rule: egress.InjectionRule{Host: "gw.corp.example", SecretName: "k",
			PathPrefixes: []string{"/inference", "/deployments"}}}}
	},
	runnerwire.ProxySettingInjectionAliasHosts: func(pc *runner.ProxyConfig) {
		pc.Injection = []runner.InjectionGrant{{GrantID: uuid.New(), Rule: egress.InjectionRule{Host: "gw.corp.example", SecretName: "k",
			AliasHosts: []string{"gw-apps.corp.example"}, Port: 443, RequireTLS: true}}}
	},
	runnerwire.ProxySettingAliasOrigins: func(pc *runner.ProxyConfig) {
		pc.AliasOrigins = map[string]string{"gw-apps.corp.example": "gw.corp.example:443"}
	},
	runnerwire.ProxySettingTrace: func(pc *runner.ProxyConfig) {
		pc.Trace = &proxy.TraceConfig{TraceID: "0af7651916cd43dd8448eb211c80319c"}
	},
	runnerwire.ProxySettingADOCLITenant: func(pc *runner.ProxyConfig) {
		pc.ADOGrant = &proxy.ADOGrantConfig{Organization: "acme", Hosts: []string{"dev.azure.com"}, CLITenantID: "11111111-2222-3333-4444-555555555555"}
	},
	runnerwire.ProxySettingAWSSigV4Gateways: func(pc *runner.ProxyConfig) {
		pc.AWSSigV4 = &proxy.AWSSigV4Config{Gateways: []proxy.AWSSigV4Gateway{{Host: "ai-gw.corp.example", Port: 443,
			SigningHost: "bedrock-runtime.us-east-1.amazonaws.com"}}}
	},
	runnerwire.ProxySettingTLSPostQuantum: func(pc *runner.ProxyConfig) { pc.TLSPostQuantum = proxy.PostQuantumRequire },
	runnerwire.ProxySettingGitReadRefs: func(pc *runner.ProxyConfig) {
		pc.GitReadRefs = map[string][]string{"acme/app": {"refs/heads/main"}}
	},
	runnerwire.ProxySettingMCPToolPins: func(pc *runner.ProxyConfig) {
		pc.MCPServers = []proxy.MCPServerConfig{{Key: "k", URL: "https://mcp.example/",
			ToolPins: map[string]string{"t": "sha256:" + strings.Repeat("0", 64)}}}
	},
	runnerwire.ProxySettingModelBudget: func(pc *runner.ProxyConfig) {
		pc.ModelBudget = &proxy.ModelBudgetConfig{MaxTokens: 1000, RequestsPerMinute: 60}
	},
}

// proxySettingsOf is what ProxySettingsSet names for the case name sets: that setting alone, but for
// a gateway, which a re-signing grant carries, and send once, which the approve_each marker carries,
// so the outer setting comes first.
func proxySettingsOf(name string) []string {
	switch name {
	case runnerwire.ProxySettingAWSSigV4Gateways:
		return []string{runnerwire.ProxySettingAWSSigV4, name}
	case runnerwire.ProxySettingMCPSendOnce:
		return []string{runnerwire.ProxySettingMCPApproveEach, name}
	}
	return []string{name}
}

// testTraceImage is the proxy image a test runner's caps say it proved trace on.
const testTraceImage = runnertest.TraceProxyImage

// oldCapsJSON is a 0.9.x runner's caps event as it sends it: no proxy_settings key.
const oldCapsJSON = `{"support":{"Classes":["CC1","CC2"]},"cpu_millis_max":4000,"memory_mib_max":8192,"version":"0.9.8","byoi_selftest":true,"retire":true,"resident":true}`

// publishCaps replaces the runner's advertised caps with raw and waits until the substrate holds them.
func publishCaps(t *testing.T, rig *runnertest.Rig, raw string) {
	t.Helper()
	var want runnerwire.Caps
	if err := json.Unmarshal([]byte(raw), &want); err != nil {
		t.Fatal(err)
	}
	if err := rig.Server.Peer.Event(ctxT(t), runnerwire.Event{Kind: runnerwire.EventCaps, Data: json.RawMessage(raw)}); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		if c, ok := rig.Sub.Caps(); ok && c.Version == want.Version {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the replaced caps never arrived")
		}
	}
}

func TestProxySettingsAllNamed(t *testing.T) {
	if len(proxySettingCases) != len(runnerwire.ProxySettings) {
		t.Fatalf("cases %d, settings %d", len(proxySettingCases), len(runnerwire.ProxySettings))
	}
	if got := runnerwire.ProxySettingsSet(runner.ProxyConfig{}); len(got) != 0 {
		t.Fatalf("an unset config names %v", got)
	}
	for name, set := range proxySettingCases {
		var pc runner.ProxyConfig
		set(&pc)
		if got := runnerwire.ProxySettingsSet(pc); !slices.Equal(got, proxySettingsOf(name)) {
			t.Errorf("%s: ProxySettingsSet = %v, want %v", name, got, proxySettingsOf(name))
		}
	}
}

// An older runner's caps event decodes as carrying no proxy setting.
func TestOldRunnerCapsDecodeAsNoProxySettings(t *testing.T) {
	var c runnerwire.Caps
	if err := runnerwire.Unmarshal([]byte(oldCapsJSON), &c); err != nil {
		t.Fatal(err)
	}
	if len(c.ProxySettings) != 0 || !c.Resident {
		t.Fatalf("old caps = %+v", c)
	}
}

func TestCreateSandboxRefusesAProxySettingAnOldRunnerDropsUnread(t *testing.T) {
	for name, set := range proxySettingCases {
		t.Run(name, func(t *testing.T) {
			rig := runnertest.NewRig(t, rid)
			publishCaps(t, rig, oldCapsJSON)
			spec := runner.SandboxSpec{RunID: uuid.New(), Image: "img", ConfinementClass: types.CC1}
			set(&spec.ProxyConfig)
			_, err := rig.Sub.CreateSandbox(ctxT(t), spec)
			var pe *remote.ProxySettingError
			first := proxySettingsOf(name)[0]
			if !errors.As(err, &pe) || pe.Setting != first {
				t.Fatalf("create = %v, want a ProxySettingError naming %s", err, first)
			}
			if msg := err.Error(); !strings.Contains(msg, "wardyn-runnerd is too old for "+first) || !strings.Contains(msg, "upgrade it") {
				t.Fatalf("message = %q", msg)
			}
			if len(rig.Fake.Created) != 0 {
				t.Fatal("the refused create reached the runner")
			}
		})
	}
}

func TestCreateSandboxAdmitsAProxySettingTheRunnerCarries(t *testing.T) {
	for name, set := range proxySettingCases {
		t.Run(name, func(t *testing.T) {
			rig := runnertest.NewRig(t, rid)
			_, spec := create(t, rig, func(s *runner.SandboxSpec) { set(&s.ProxyConfig) })
			if got := runnerwire.ProxySettingsSet(rig.Fake.Created[0].ProxyConfig); !slices.Equal(got, proxySettingsOf(name)) {
				t.Fatalf("the runner received %v for %s (spec %+v)", got, name, spec.ProxyConfig)
			}
		})
	}
}

// With every proxy setting unset, an older runner is admitted and receives byte for byte the
// CreateSandbox payload that was sent before the settings were checked (testdata, encoded by the
// pre-check code).
func TestUnsetProxySettingsOnAnOldRunnerSendTheSameBytes(t *testing.T) {
	golden, err := os.ReadFile("testdata/create_sandbox_unset_proxy_settings.json")
	if err != nil {
		t.Fatal(err)
	}
	spec := runner.SandboxSpec{RunID: uuid.MustParse("6a2c1f0e-0000-4000-8000-000000000001"), Image: "img", ConfinementClass: types.CC1,
		ProxyConfig: runner.ProxyConfig{ControlPlaneURL: "https://org.example", RunToken: "tok", MITMHosts: []string{"api.example"}, Unattended: true}}
	b, err := runnerwire.Marshal(runnerwire.CreateSandboxArgs{Spec: spec})
	if err != nil || string(b) != string(golden) {
		t.Fatalf("the unset payload changed (%v):\n got %s\nwant %s", err, b, golden)
	}
	rig := runnertest.NewRig(t, rid)
	publishCaps(t, rig, oldCapsJSON)
	if _, err := rig.Sub.CreateSandbox(ctxT(t), spec); err != nil {
		t.Fatalf("an unset spec was refused on an old runner: %v", err)
	}
	if got := marshalSent(t, rig, spec.RunID); got != string(golden) {
		t.Fatalf("the runner received a different payload:\n got %s\nwant %s", got, golden)
	}
}

// A laptop local model (#2957) needs a runner that relays it from its own computer. A runner that
// names every proxy setting but local_model_relay (a 0.10 runner from before the relay, or a
// Kubernetes one) is refused before anything is sent, with the named setting; one that names it is
// sent the run. Unflagged, the same spec goes to the older runner as before.
func TestCreateSandboxRefusesALaptopModelOnARunnerWithoutTheRelay(t *testing.T) {
	laptop := func(allow bool) runner.SandboxSpec {
		return runner.SandboxSpec{RunID: uuid.New(), Image: "img", ConfinementClass: types.CC1, ProxyConfig: runner.ProxyConfig{
			LocalModels: map[string]types.LocalModelSettings{"http://host.docker.internal:11434": {Models: []string{"m"}, AllowOnLaptopRunners: allow}}}}
	}
	rig := runnertest.NewRig(t, rid)
	_, err := rig.Sub.CreateSandbox(ctxT(t), laptop(true))
	var pe *remote.ProxySettingError
	if !errors.As(err, &pe) || pe.Setting != runnerwire.ProxySettingLocalModelRelay || !strings.Contains(err.Error(), "too old for local_model_relay") {
		t.Fatalf("create = %v, want a ProxySettingError naming %s", err, runnerwire.ProxySettingLocalModelRelay)
	}
	if len(rig.Fake.Created) != 0 {
		t.Fatal("the refused create reached the runner")
	}
	if _, err := rig.Sub.CreateSandbox(ctxT(t), laptop(false)); err != nil {
		t.Fatalf("an unflagged local model was refused: %v", err)
	}
	named, err := json.Marshal(append(slices.Clone(runnerwire.ProxySettings), runnerwire.ProxySettingLocalModelRelay))
	if err != nil {
		t.Fatal(err)
	}
	publishCaps(t, rig, `{"support":{"Classes":["CC1","CC2"]},"cpu_millis_max":4000,"memory_mib_max":8192,"version":"relay","proxy_settings":`+string(named)+`,"local_model_ports":[11434]}`)
	if _, err := rig.Sub.CreateSandbox(ctxT(t), laptop(true)); err != nil {
		t.Fatalf("a runner naming %s was refused: %v", runnerwire.ProxySettingLocalModelRelay, err)
	}
}

// A runner that names every other setting but predates host_rules (an rc.17 runnerd) would rebuild the
// run's proxy without the rules and forward what they deny: a run with rules is refused before anything is
// sent, and one without them is admitted.
func TestCreateSandboxRefusesHostRulesOnARunnerWithoutThem(t *testing.T) {
	rig := runnertest.NewRig(t, rid)
	older := slices.DeleteFunc(slices.Clone(runnerwire.ProxySettings), func(s string) bool { return s == runnerwire.ProxySettingHostRules })
	named, err := json.Marshal(older)
	if err != nil {
		t.Fatal(err)
	}
	publishCaps(t, rig, `{"support":{"Classes":["CC1","CC2"]},"cpu_millis_max":4000,"memory_mib_max":8192,"version":"0.10.0-rc.17","proxy_settings":`+string(named)+`}`)
	spec := runner.SandboxSpec{RunID: uuid.New(), Image: "img", ConfinementClass: types.CC1}
	spec.ProxyConfig.Policy.HostRules = []types.HostRuleSet{{Rules: []types.HostRule{{Host: "api.example.com", Methods: []string{"GET"}, Effect: types.HostRuleAllow}}}}
	_, err = rig.Sub.CreateSandbox(ctxT(t), spec)
	var pe *remote.ProxySettingError
	if !errors.As(err, &pe) || pe.Setting != runnerwire.ProxySettingHostRules {
		t.Fatalf("create = %v, want a ProxySettingError naming %s", err, runnerwire.ProxySettingHostRules)
	}
	if len(rig.Fake.Created) != 0 {
		t.Fatal("the refused create reached the runner")
	}
	spec.RunID, spec.ProxyConfig.Policy.HostRules = uuid.New(), nil
	if _, err := rig.Sub.CreateSandbox(ctxT(t), spec); err != nil {
		t.Fatalf("a run without host rules was refused: %v", err)
	}
}

// A runner that names every other setting but predates tool_arg_rules would rebuild the run's proxy without the
// rules and send an MCP call they refuse: a run with rules is refused before anything is sent, and one without
// them is admitted.
func TestCreateSandboxRefusesToolArgRulesOnARunnerWithoutThem(t *testing.T) {
	rig := runnertest.NewRig(t, rid)
	older := slices.DeleteFunc(slices.Clone(runnerwire.ProxySettings), func(s string) bool { return s == runnerwire.ProxySettingToolArgRules })
	named, err := json.Marshal(older)
	if err != nil {
		t.Fatal(err)
	}
	publishCaps(t, rig, `{"support":{"Classes":["CC1","CC2"]},"cpu_millis_max":4000,"memory_mib_max":8192,"version":"0.11.2","proxy_settings":`+string(named)+`}`)
	spec := runner.SandboxSpec{RunID: uuid.New(), Image: "img", ConfinementClass: types.CC1}
	spec.ProxyConfig.Policy.ToolArgRules = []types.ToolArgRule{{Tool: "mcp__github__create_issue",
		When: []types.ArgPredicate{{Arg: "/repo", Op: types.ArgOpIn, Value: json.RawMessage(`["org/a","org/b"]`)}}}}
	_, err = rig.Sub.CreateSandbox(ctxT(t), spec)
	var pe *remote.ProxySettingError
	if !errors.As(err, &pe) || pe.Setting != runnerwire.ProxySettingToolArgRules {
		t.Fatalf("create = %v, want a ProxySettingError naming %s", err, runnerwire.ProxySettingToolArgRules)
	}
	if len(rig.Fake.Created) != 0 {
		t.Fatal("the refused create reached the runner")
	}
	spec.RunID, spec.ProxyConfig.Policy.ToolArgRules = uuid.New(), nil
	if _, err := rig.Sub.CreateSandbox(ctxT(t), spec); err != nil {
		t.Fatalf("a run without tool_arg_rules was refused: %v", err)
	}
}

// A runner that names every other setting but predates mcp_tool_pins would rebuild the run's proxy without the
// pins and call a tool whose description changed: a run with pinned servers is refused before anything is sent,
// and one without pins is admitted.
func TestCreateSandboxRefusesMCPToolPinsOnARunnerWithoutThem(t *testing.T) {
	rig := runnertest.NewRig(t, rid)
	older := slices.DeleteFunc(slices.Clone(runnerwire.ProxySettings), func(s string) bool { return s == runnerwire.ProxySettingMCPToolPins })
	named, err := json.Marshal(older)
	if err != nil {
		t.Fatal(err)
	}
	publishCaps(t, rig, `{"support":{"Classes":["CC1","CC2"]},"cpu_millis_max":4000,"memory_mib_max":8192,"version":"0.11.2","proxy_settings":`+string(named)+`}`)
	spec := runner.SandboxSpec{RunID: uuid.New(), Image: "img", ConfinementClass: types.CC1}
	proxySettingCases[runnerwire.ProxySettingMCPToolPins](&spec.ProxyConfig)
	_, err = rig.Sub.CreateSandbox(ctxT(t), spec)
	var pe *remote.ProxySettingError
	if !errors.As(err, &pe) || pe.Setting != runnerwire.ProxySettingMCPToolPins {
		t.Fatalf("create = %v, want a ProxySettingError naming %s", err, runnerwire.ProxySettingMCPToolPins)
	}
	if len(rig.Fake.Created) != 0 {
		t.Fatal("the refused create reached the runner")
	}
	spec.RunID, spec.ProxyConfig.MCPServers[0].ToolPins = uuid.New(), nil
	if _, err := rig.Sub.CreateSandbox(ctxT(t), spec); err != nil {
		t.Fatalf("a run without tool pins was refused: %v", err)
	}
}

// A runner without the outage setting is refused a run with non-default outage terms, and still gets a default run,
// whose proxy config carries no outage key (nil Outage).
func TestCreateSandboxRefusesOutageTermsOnARunnerWithoutThem(t *testing.T) {
	rig := runnertest.NewRig(t, rid)
	older := slices.DeleteFunc(slices.Clone(runnerwire.ProxySettings), func(s string) bool { return s == runnerwire.ProxySettingOutage })
	named, err := json.Marshal(older)
	if err != nil {
		t.Fatal(err)
	}
	publishCaps(t, rig, `{"support":{"Classes":["CC1","CC2"]},"cpu_millis_max":4000,"memory_mib_max":8192,"version":"0.10.4","proxy_settings":`+string(named)+`}`)
	spec := runner.SandboxSpec{RunID: uuid.New(), Image: "img", ConfinementClass: types.CC1}
	spec.ProxyConfig.Outage = &proxy.OutageConfig{AllowanceS: 1800, Strict: true}
	_, err = rig.Sub.CreateSandbox(ctxT(t), spec)
	var pe *remote.ProxySettingError
	if !errors.As(err, &pe) || pe.Setting != runnerwire.ProxySettingOutage {
		t.Fatalf("create = %v, want a ProxySettingError naming %s", err, runnerwire.ProxySettingOutage)
	}
	if len(rig.Fake.Created) != 0 {
		t.Fatal("the refused create reached the runner")
	}
	spec.RunID, spec.ProxyConfig.Outage = uuid.New(), nil
	if _, err := rig.Sub.CreateSandbox(ctxT(t), spec); err != nil {
		t.Fatalf("a run with the default outage terms was refused: %v", err)
	}
}

// capsWithoutSetting publishes the caps of a runner of the given version that names every proxy setting but setting,
// with the proxy image it proved trace on whenever it names trace.
func capsWithoutSetting(t *testing.T, rig *runnertest.Rig, setting, version string) {
	t.Helper()
	older := slices.DeleteFunc(slices.Clone(runnerwire.ProxySettings), func(s string) bool { return s == setting })
	named, err := json.Marshal(older)
	if err != nil {
		t.Fatal(err)
	}
	image := ""
	if setting != runnerwire.ProxySettingTrace {
		image = `,"trace_proxy_image":"` + testTraceImage + `"`
	}
	publishCaps(t, rig, `{"support":{"Classes":["CC1","CC2"]},"cpu_millis_max":4000,"memory_mib_max":8192,"version":"`+version+`","proxy_settings":`+string(named)+image+`}`)
}

func TestCreateSandboxRefusesTraceOnARunnerWithoutIt(t *testing.T) {
	rig := runnertest.NewRig(t, rid)
	capsWithoutSetting(t, rig, runnerwire.ProxySettingTrace, "0.10.4")
	spec := runner.SandboxSpec{RunID: uuid.New(), Image: "img", ConfinementClass: types.CC1}
	proxySettingCases[runnerwire.ProxySettingTrace](&spec.ProxyConfig)
	_, err := rig.Sub.CreateSandbox(ctxT(t), spec)
	var pe *remote.ProxySettingError
	if !errors.As(err, &pe) || pe.Setting != runnerwire.ProxySettingTrace {
		t.Fatalf("create = %v, want a ProxySettingError naming %s", err, runnerwire.ProxySettingTrace)
	}
	if len(rig.Fake.Created) != 0 {
		t.Fatal("the refused create reached the runner")
	}
	// A run with no trace is admitted by the same runner.
	spec.RunID, spec.ProxyConfig.Trace = uuid.New(), nil
	if _, err := rig.Sub.CreateSandbox(ctxT(t), spec); err != nil {
		t.Fatalf("an untraced run was refused: %v", err)
	}
	// A runner that names trace admits a traced run.
	capsWithoutSetting(t, rig, "", "0.10.5")
	spec.RunID = uuid.New()
	proxySettingCases[runnerwire.ProxySettingTrace](&spec.ProxyConfig)
	if _, err := rig.Sub.CreateSandbox(ctxT(t), spec); err != nil {
		t.Fatalf("a runner naming trace refused a traced run: %v", err)
	}
}

func TestReplaceProxyRefusesTraceOnARunnerWithoutIt(t *testing.T) {
	rig := runnertest.NewRig(t, rid)
	sb, _ := create(t, rig, nil)
	var pc runner.ProxyConfig
	proxySettingCases[runnerwire.ProxySettingTrace](&pc)
	cfg, err := runner.BuildProxyConfig(uuid.New(), pc, 8080)
	if err != nil {
		t.Fatal(err)
	}
	ref := strings.TrimPrefix(sb.Ref, "runner:"+rid+"/")
	capsWithoutSetting(t, rig, runnerwire.ProxySettingTrace, "0.10.4")
	err = rig.Sub.ReplaceProxy(ctxT(t), sb.Ref, cfg)
	var pe *remote.ProxySettingError
	if !errors.As(err, &pe) || pe.Setting != runnerwire.ProxySettingTrace {
		t.Fatalf("replace = %v, want a ProxySettingError naming %s", err, runnerwire.ProxySettingTrace)
	}
	if rig.Fake.Called("replace_proxy "+string(cfg), ref) {
		t.Fatal("the refused replace reached the runner")
	}
	capsWithoutSetting(t, rig, "", "0.10.5")
	if err := rig.Sub.ReplaceProxy(ctxT(t), sb.Ref, cfg); err != nil {
		t.Fatalf("a runner naming trace refused the replace: %v", err)
	}
	if !rig.Fake.Called("replace_proxy "+string(cfg), ref) {
		t.Fatal("the admitted replace never reached the runner")
	}
}

// The person allows a laptop local model's port on their own runner (--local-model-port): a runner that
// relays local models but does not list the port, or lists none, is refused before anything is sent, with
// the port named; one that lists it is sent the run.
func TestCreateSandboxRefusesALaptopModelPortThePersonHasNotAllowed(t *testing.T) {
	spec := func() runner.SandboxSpec {
		return runner.SandboxSpec{RunID: uuid.New(), Image: "img", ConfinementClass: types.CC1, ProxyConfig: runner.ProxyConfig{
			LocalModels: map[string]types.LocalModelSettings{"http://host.docker.internal:11434": {Models: []string{"m"}, AllowOnLaptopRunners: true}}}}
	}
	named, err := json.Marshal(append(slices.Clone(runnerwire.ProxySettings), runnerwire.ProxySettingLocalModelRelay))
	if err != nil {
		t.Fatal(err)
	}
	caps := func(version, ports string) string {
		return `{"support":{"Classes":["CC1","CC2"]},"cpu_millis_max":4000,"memory_mib_max":8192,"version":"` + version + `","proxy_settings":` + string(named) + ports + `}`
	}
	rig := runnertest.NewRig(t, rid)
	for name, ports := range map[string]string{"none set": "", "another port": `,"local_model_ports":[8080]`} {
		publishCaps(t, rig, caps(name, ports))
		_, err := rig.Sub.CreateSandbox(ctxT(t), spec())
		var pe *remote.LocalModelPortError
		if !errors.As(err, &pe) || pe.Port != 11434 || !strings.Contains(err.Error(), "--local-model-port 11434") {
			t.Errorf("%s: create = %v, want a LocalModelPortError naming port 11434", name, err)
		}
	}
	if len(rig.Fake.Created) != 0 {
		t.Fatal("a refused create reached the runner")
	}
	publishCaps(t, rig, caps("allowed", `,"local_model_ports":[8080,11434]`))
	if _, err := rig.Sub.CreateSandbox(ctxT(t), spec()); err != nil {
		t.Fatalf("a runner allowing port 11434 was refused: %v", err)
	}
}

// A run that refuses every push names forge_hosts even with no code host configured or granted
// (the public ones are always on the list), so a runner whose proxy has no deny_all guard, which
// would open github.com as a plain tunnel to a push token kept as a secret, is refused the run
// before anything is sent. The same run without deny_all still goes to that runner.
func TestCreateSandboxRefusesADenyAllRunOnARunnerWithoutTheForgeGuard(t *testing.T) {
	rig := runnertest.NewRig(t, rid)
	publishCaps(t, rig, oldCapsJSON)
	spec := func(denyAll bool) runner.SandboxSpec {
		s := runner.SandboxSpec{RunID: uuid.New(), Image: "img", ConfinementClass: types.CC1, ProxyConfig: runner.ProxyConfig{
			MITMHosts: []string{"api.github.com"}}}
		if denyAll {
			s.ProxyConfig.ForgeHosts = types.DenyAllForgeHosts(types.SiteConfig{}, nil)
		}
		return s
	}
	_, err := rig.Sub.CreateSandbox(ctxT(t), spec(true))
	var pe *remote.ProxySettingError
	if !errors.As(err, &pe) || pe.Setting != runnerwire.ProxySettingForgeHosts || !strings.Contains(err.Error(), "wardyn-runnerd is too old for forge_hosts") {
		t.Fatalf("create = %v, want a ProxySettingError naming %s", err, runnerwire.ProxySettingForgeHosts)
	}
	if len(rig.Fake.Created) != 0 {
		t.Fatal("the refused create reached the runner")
	}
	if _, err := rig.Sub.CreateSandbox(ctxT(t), spec(false)); err != nil {
		t.Fatalf("a run without deny_all was refused on an older runner: %v", err)
	}
}

// capsWithout is a caps event naming every proxy setting but setting.
func capsWithout(t *testing.T, setting string) string {
	t.Helper()
	named, err := json.Marshal(slices.DeleteFunc(slices.Clone(runnerwire.ProxySettings), func(s string) bool { return s == setting }))
	if err != nil {
		t.Fatal(err)
	}
	return `{"support":{"Classes":["CC1","CC2"]},"cpu_millis_max":4000,"memory_mib_max":8192,"version":"0.10.0","resident":true,"proxy_settings":` + string(named) + `}`
}

// A runner that does not carry the governed model list is refused a run that has one, at create and at a
// revive's proxy replacement, before anything is sent; the same runner takes a run with no list.
func TestAllowedModelsNeedARunnerThatCarriesThem(t *testing.T) {
	rig := runnertest.NewRig(t, rid)
	sb, _ := create(t, rig, nil)
	publishCaps(t, rig, capsWithout(t, runnerwire.ProxySettingAllowedModels))
	limited := runner.SandboxSpec{RunID: uuid.New(), Image: "img", ConfinementClass: types.CC1,
		ProxyConfig: runner.ProxyConfig{ModelLimit: &runner.ModelLimit{Models: []string{"model-a"}}}}
	_, err := rig.Sub.CreateSandbox(ctxT(t), limited)
	var pe *remote.ProxySettingError
	if !errors.As(err, &pe) || pe.Setting != runnerwire.ProxySettingAllowedModels || !strings.Contains(err.Error(), "too old for allowed_models") {
		t.Fatalf("limited create = %v, want a ProxySettingError naming %s", err, runnerwire.ProxySettingAllowedModels)
	}
	if len(rig.Fake.Created) != 1 {
		t.Fatal("the refused create reached the runner")
	}
	unlimited := limited
	unlimited.RunID, unlimited.ProxyConfig = uuid.New(), runner.ProxyConfig{}
	if _, err := rig.Sub.CreateSandbox(ctxT(t), unlimited); err != nil {
		t.Fatalf("a run with no list was refused: %v", err)
	}
	local := strings.TrimPrefix(sb.Ref, "runner:"+rid+"/")
	err = rig.Sub.ReplaceProxy(ctxT(t), sb.Ref, []byte(`{"allowed_models":["model-a"]}`))
	if !errors.As(err, &pe) || pe.Setting != runnerwire.ProxySettingAllowedModels {
		t.Fatalf("limited replace = %v, want a ProxySettingError naming %s", err, runnerwire.ProxySettingAllowedModels)
	}
	if rig.Fake.Called(`replace_proxy {"allowed_models":["model-a"]}`, local) {
		t.Fatal("the refused replace reached the runner")
	}
	if err := rig.Sub.ReplaceProxy(ctxT(t), sb.Ref, []byte(`{"stripped":true}`)); err != nil {
		t.Fatalf("a revive with no list was refused: %v", err)
	}
}

// A revive's replacement config is checked against the runner's caps for every run proxy setting, as a create is:
// a runner that restarted as an older build would otherwise rebuild the proxy without a setting it does not know.
func TestReplaceProxyRefusesAProxySettingAnOldRunnerDropsUnread(t *testing.T) {
	for name, set := range proxySettingCases {
		t.Run(name, func(t *testing.T) {
			rig := runnertest.NewRig(t, rid)
			sb, _ := create(t, rig, nil)
			publishCaps(t, rig, oldCapsJSON)
			var pc runner.ProxyConfig
			set(&pc)
			cfg, err := runner.BuildProxyConfig(uuid.New(), pc, 8080)
			if err != nil {
				t.Fatal(err)
			}
			err = rig.Sub.ReplaceProxy(ctxT(t), sb.Ref, cfg)
			var pe *remote.ProxySettingError
			if !errors.As(err, &pe) || pe.Setting != proxySettingsOf(name)[0] {
				t.Fatalf("replace = %v, want a ProxySettingError naming %s", err, proxySettingsOf(name)[0])
			}
			if rig.Fake.Called("replace_proxy "+string(cfg), strings.TrimPrefix(sb.Ref, "runner:"+rid+"/")) {
				t.Fatal("the refused replace reached the runner")
			}
		})
	}
}

// The same configs go through to a runner that carries every setting.
func TestReplaceProxyAdmitsAProxySettingTheRunnerCarries(t *testing.T) {
	for name, set := range proxySettingCases {
		t.Run(name, func(t *testing.T) {
			rig := runnertest.NewRig(t, rid)
			sb, _ := create(t, rig, nil)
			var pc runner.ProxyConfig
			set(&pc)
			cfg, err := runner.BuildProxyConfig(uuid.New(), pc, 8080)
			if err != nil {
				t.Fatal(err)
			}
			if err := rig.Sub.ReplaceProxy(ctxT(t), sb.Ref, cfg); err != nil {
				t.Fatalf("replace = %v, want it admitted", err)
			}
			if !rig.Fake.Called("replace_proxy "+string(cfg), strings.TrimPrefix(sb.Ref, "runner:"+rid+"/")) {
				t.Fatal("the admitted replace never reached the runner")
			}
		})
	}
}

// A replace never sends the organisation's laptop gateway list, which a runner or proxy before 0.12 refuses: the
// runner gets the stored config without that key, and nothing else changes.
func TestReplaceProxyLeavesTheLaptopGatewaysAtTheOrganisation(t *testing.T) {
	rig := runnertest.NewRig(t, rid)
	sb, _ := create(t, rig, nil)
	publishCaps(t, rig, oldCapsJSON)
	cfg, err := runner.BuildProxyConfig(uuid.New(), runner.ProxyConfig{LLMLaptopGateways: []string{"https://gateway.example"}}, 8080)
	if err != nil {
		t.Fatal(err)
	}
	var data map[string]json.RawMessage
	if err := json.Unmarshal(cfg, &data); err != nil {
		t.Fatal(err)
	}
	if _, ok := data["llm_laptop_gateways"]; !ok {
		t.Fatalf("the stored config %s has no llm_laptop_gateways key to leave behind", cfg)
	}
	delete(data, "llm_laptop_gateways")
	want, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	if err := rig.Sub.ReplaceProxy(ctxT(t), sb.Ref, cfg); err != nil {
		t.Fatalf("replace = %v, want it sent", err)
	}
	ref := strings.TrimPrefix(sb.Ref, "runner:"+rid+"/")
	if !rig.Fake.Called("replace_proxy "+string(want), ref) {
		t.Fatal("the runner never got the config without llm_laptop_gateways")
	}
	if rig.Fake.Called("replace_proxy "+string(cfg), ref) {
		t.Fatal("the runner got llm_laptop_gateways")
	}
}

// A revive of a laptop local model meets the same relay and port checks a create does: the relay setting first,
// then the port the person has allowed on their own runner.
func TestReplaceProxyRefusesALaptopModelPortThePersonHasNotAllowed(t *testing.T) {
	pc := runner.ProxyConfig{LocalModels: map[string]types.LocalModelSettings{
		"http://host.docker.internal:11434": {Models: []string{"m"}, AllowOnLaptopRunners: true}}}
	cfg, err := runner.BuildProxyConfig(uuid.New(), pc, 8080)
	if err != nil {
		t.Fatal(err)
	}
	named, err := json.Marshal(append(slices.Clone(runnerwire.ProxySettings), runnerwire.ProxySettingLocalModelRelay))
	if err != nil {
		t.Fatal(err)
	}
	caps := func(version, ports string) string {
		return `{"support":{"Classes":["CC1","CC2"]},"cpu_millis_max":4000,"memory_mib_max":8192,"version":"` + version + `","proxy_settings":` + string(named) + ports + `}`
	}
	rig := runnertest.NewRig(t, rid)
	sb, _ := create(t, rig, nil)
	local := strings.TrimPrefix(sb.Ref, "runner:"+rid+"/")

	// The rig's own caps carry every ProxySettings entry and not the relay.
	var se *remote.ProxySettingError
	if err := rig.Sub.ReplaceProxy(ctxT(t), sb.Ref, cfg); !errors.As(err, &se) || se.Setting != runnerwire.ProxySettingLocalModelRelay {
		t.Fatalf("replace without the relay = %v, want a ProxySettingError naming %s", err, runnerwire.ProxySettingLocalModelRelay)
	}
	publishCaps(t, rig, caps("other port", `,"local_model_ports":[8080]`))
	var pe *remote.LocalModelPortError
	if err := rig.Sub.ReplaceProxy(ctxT(t), sb.Ref, cfg); !errors.As(err, &pe) || pe.Port != 11434 {
		t.Fatalf("replace = %v, want a LocalModelPortError naming port 11434", err)
	}
	if rig.Fake.Called("replace_proxy "+string(cfg), local) {
		t.Fatal("a refused replace reached the runner")
	}
	publishCaps(t, rig, caps("allowed", `,"local_model_ports":[8080,11434]`))
	if err := rig.Sub.ReplaceProxy(ctxT(t), sb.Ref, cfg); err != nil {
		t.Fatalf("a runner allowing port 11434 refused the replace: %v", err)
	}
	if !rig.Fake.Called("replace_proxy "+string(cfg), local) {
		t.Fatal("the admitted replace never reached the runner")
	}
}

// A runner that signs AWS requests at its proxy but predates gateways (it reports aws_sigv4 and not
// aws_sigv4_gateways) would drop the gateway entry unread, so a run with one is refused there before
// anything is sent; a runner that names it is sent the run with the entry.
func TestCreateSandboxRefusesAGatewayOnARunnerWithoutIt(t *testing.T) {
	withGateway := func(s *runner.SandboxSpec) {
		proxySettingCases[runnerwire.ProxySettingAWSSigV4Gateways](&s.ProxyConfig)
	}
	older, err := json.Marshal(slices.DeleteFunc(slices.Clone(runnerwire.ProxySettings), func(s string) bool {
		return s == runnerwire.ProxySettingAWSSigV4Gateways
	}))
	if err != nil {
		t.Fatal(err)
	}
	rig := runnertest.NewRig(t, rid)
	publishCaps(t, rig, `{"support":{"Classes":["CC1","CC2"]},"cpu_millis_max":4000,"memory_mib_max":8192,"version":"0.10.0-rc.13","proxy_settings":`+string(older)+`}`)
	spec := runner.SandboxSpec{RunID: uuid.New(), Image: "img", ConfinementClass: types.CC1}
	withGateway(&spec)
	_, err = rig.Sub.CreateSandbox(ctxT(t), spec)
	var pe *remote.ProxySettingError
	if !errors.As(err, &pe) || pe.Setting != runnerwire.ProxySettingAWSSigV4Gateways {
		t.Fatalf("create = %v, want a ProxySettingError naming %s", err, runnerwire.ProxySettingAWSSigV4Gateways)
	}
	if len(rig.Fake.Created) != 0 {
		t.Fatal("the refused create reached the runner")
	}
	current := runnertest.NewRig(t, rid)
	create(t, current, withGateway)
	if sig := current.Fake.Created[0].ProxyConfig.AWSSigV4; sig == nil || len(sig.Gateways) != 1 {
		t.Fatalf("the runner received aws_sigv4 %+v, want the gateway entry", sig)
	}
}

// A runner that carries the approve_each marker but predates send once (it reports mcp_approve_each and
// not mcp_send_once) would rebuild the marker without it, and its proxy would give no call a key made
// from the call: a run with send once is refused there before anything is sent, a run without it is
// admitted, and a runner that names it is sent the run with send once.
func TestCreateSandboxRefusesSendOnceOnARunnerWithoutIt(t *testing.T) {
	sendOnce := func(s *runner.SandboxSpec) { proxySettingCases[runnerwire.ProxySettingMCPSendOnce](&s.ProxyConfig) }
	rig := runnertest.NewRig(t, rid)
	publishCaps(t, rig, capsWithout(t, runnerwire.ProxySettingMCPSendOnce))
	spec := runner.SandboxSpec{RunID: uuid.New(), Image: "img", ConfinementClass: types.CC1}
	sendOnce(&spec)
	_, err := rig.Sub.CreateSandbox(ctxT(t), spec)
	var pe *remote.ProxySettingError
	if !errors.As(err, &pe) || pe.Setting != runnerwire.ProxySettingMCPSendOnce || !strings.Contains(err.Error(), "too old for mcp_send_once") {
		t.Fatalf("create = %v, want a ProxySettingError naming %s", err, runnerwire.ProxySettingMCPSendOnce)
	}
	if len(rig.Fake.Created) != 0 {
		t.Fatal("the refused create reached the runner")
	}
	spec.RunID, spec.ProxyConfig.MCPApproveEach = uuid.New(), &proxy.MCPApproveEachConfig{}
	if _, err := rig.Sub.CreateSandbox(ctxT(t), spec); err != nil {
		t.Fatalf("a run without send once was refused: %v", err)
	}
	current := runnertest.NewRig(t, rid)
	create(t, current, sendOnce)
	if m := current.Fake.Created[0].ProxyConfig.MCPApproveEach; m == nil || !m.SendOnce {
		t.Fatalf("the runner received mcp_approve_each %+v, want send once", m)
	}
}

// TestProxySettingError_NamesTheProxyImage pins the refusal's cause: a runner whose release names an image-gated
// setting, and that names other settings, withholds it for its proxy image; any other runner is too old. The
// release-digest remedy is offered only to a runner at 0.11.0-rc.12 or later, which carries release digests.
func TestProxySettingError_NamesTheProxyImage(t *testing.T) {
	for _, c := range []struct {
		setting, version string
		none, image      bool
		digest           bool
	}{
		{setting: runnerwire.ProxySettingTrace, version: "0.11.0-rc.12", image: true, digest: true},
		{setting: runnerwire.ProxySettingTrace, version: "0.11.0-rc.11", image: true},
		{setting: runnerwire.ProxySettingRunInputs, version: "0.11.0-rc.11", image: true},
		{setting: runnerwire.ProxySettingRunInputs, version: "0.11.0", image: true, digest: true},
		{setting: runnerwire.ProxySettingADOCLITenant, version: "0.11.0-rc.12", image: true, digest: true},
		{setting: runnerwire.ProxySettingADOCLITenant, version: "0.11.0-rc.11"},
		{setting: runnerwire.ProxySettingTrace, version: "0.11.0-rc.10"},
		{setting: runnerwire.ProxySettingTrace, version: "0.11.0-rc.12+abc123"},
		{setting: runnerwire.ProxySettingTrace, version: "0.11.0-rc.12", none: true},
		{setting: runnerwire.ProxySettingNoNetwork, version: "0.11.0-rc.12"},
		{setting: runnerwire.ProxySettingLLMSecretHeaders, version: "0.12.0-rc.1", image: true, digest: true},
		{setting: runnerwire.ProxySettingLLMSecretHeaders, version: "0.11.3"},
	} {
		caps := runnerwire.Caps{Version: c.version}
		if !c.none {
			caps.ProxySettings = slices.DeleteFunc(slices.Clone(runnerwire.ProxySettings), func(s string) bool { return s == c.setting })
		}
		var pc runner.ProxyConfig
		if c.setting == runnerwire.ProxySettingADOCLITenant {
			pc.ADOGrant = &proxy.ADOGrantConfig{Organization: "acme", Hosts: []string{"dev.azure.com"}, CLITenantID: "t"}
		} else {
			proxySettingCases[c.setting](&pc)
		}
		var pe *remote.ProxySettingError
		err := remote.CheckProxySettings(caps, pc)
		if !errors.As(err, &pe) || pe.Setting != c.setting || pe.ProxyImage != c.image {
			t.Errorf("%s at %s (no settings %v): %#v, want a ProxySettingError with ProxyImage %v", c.setting, c.version, c.none, err, c.image)
			continue
		}
		if got := strings.Contains(err.Error(), "proxy image cannot carry "+c.setting); got != c.image || got == strings.Contains(err.Error(), "too old") {
			t.Errorf("%s at %s: %q, want the proxy image named exactly when ProxyImage %v", c.setting, c.version, err, c.image)
		}
		if c.image {
			offered := strings.Contains(err.Error(), "on a released standalone or macOS runner, a mirror's copy by the release digest")
			upgrade := strings.Contains(err.Error(), "upgrade its wardyn-runnerd to "+remote.ProxyDigestRelease)
			if pe.DigestPin != c.digest || offered != c.digest || upgrade == c.digest || strings.Contains(err.Error(), "wardyn-runnerd is current") != c.digest {
				t.Errorf("%s at %s: %q (DigestPin %v), want the digest remedy exactly when %v, and an upgrade hint otherwise", c.setting, c.version, err, pe.DigestPin, c.digest)
			}
		}
	}
}
