// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/hoptls"
	"github.com/cjohnstoniv/wardyn/internal/policyref"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

func TestIsKnownNonVaultRuntime(t *testing.T) {
	nonVault := []string{"runc", "crun", "crun-foo", "sysbox", "sysbox-runc", "runsc", "runsc-kvm"}
	for _, name := range nonVault {
		if !IsKnownNonVaultRuntime(name) {
			t.Errorf("IsKnownNonVaultRuntime(%q) = false, want true", name)
		}
	}
	vault := []string{"kata", "kata-qemu", "krun"}
	for _, name := range vault {
		if IsKnownNonVaultRuntime(name) {
			t.Errorf("IsKnownNonVaultRuntime(%q) = true, want false (must stay CC3-eligible)", name)
		}
	}
}

func TestRecorderArgv(t *testing.T) {
	runID := uuid.MustParse("22222222-2222-2222-2222-222222222222")
	agent := []string{"claude", "code", "--task", "fix bug"}
	const outMount = "/wardyn/recordings"

	// Delivery mount set, no upload => -out-dir flag present with the mount target.
	withOut := RecorderArgv("/var/log/wardyn", outMount, "", runID, agent)
	foundOut := false
	for i, a := range withOut {
		if a == "-out-dir" && i+1 < len(withOut) && withOut[i+1] == outMount {
			foundOut = true
		}
	}
	if !foundOut {
		t.Errorf("want -out-dir %s in argv, got %v", outMount, withOut)
	}

	// Enabled => wrapped, agent argv after the "--" separator, run id present,
	// and the brokered upload route passed via -upload-url (default delivery).
	uploadURL := "http://wardyn-proxy:3128/wardyn/v1/recordings/22222222-2222-2222-2222-222222222222"
	got := RecorderArgv("/var/log/wardyn", "", uploadURL, runID, agent)
	if got[0] != "wardyn-rec" {
		t.Fatalf("want wardyn-rec first, got %v", got)
	}
	foundUp := false
	for i, a := range got {
		if a == "-upload-url" && i+1 < len(got) && got[i+1] == uploadURL {
			foundUp = true
		}
	}
	if !foundUp {
		t.Errorf("want -upload-url %s in argv, got %v", uploadURL, got)
	}
	sep := -1
	for i, a := range got {
		if a == "--" {
			sep = i
			break
		}
	}
	if sep == -1 {
		t.Fatalf("missing -- separator: %v", got)
	}
	if !slices.Equal(got[sep+1:], agent) {
		t.Errorf("agent argv after -- = %v, want %v", got[sep+1:], agent)
	}
	if !slices.Contains(got[:sep], runID.String()) {
		t.Errorf("run id must appear before --, got %v", got[:sep])
	}

	// HIGH-finding: both delivery paths offered => the masked upload wins, the
	// unmasked shared-mount -out-dir is dropped (never both landing at once).
	both := RecorderArgv("/var/log/wardyn", outMount, uploadURL, runID, agent)
	if slices.Contains(both, "-out-dir") {
		t.Errorf("masked upload configured: argv must NOT carry an unmasked -out-dir, got %v", both)
	}
	if !slices.Contains(both, "-upload-url") {
		t.Errorf("masked upload configured: argv must keep -upload-url, got %v", both)
	}
}

func TestBuildProxyConfig(t *testing.T) {
	runID := uuid.MustParse("44444444-4444-4444-4444-444444444444")
	pc := ProxyConfig{
		RunToken:        "tok",
		ControlPlaneURL: "http://cp:8080",
		MITMLLM:         true,
	}
	b, err := BuildProxyConfig(runID, pc, ProxyListenPort)
	if err != nil {
		t.Fatalf("BuildProxyConfig: %v", err)
	}
	var got struct {
		RunID           string `json:"run_id"`
		RunToken        string `json:"run_token"`
		ControlPlaneURL string `json:"control_plane_url"`
		Listen          string `json:"listen"`
		MITMLLM         bool   `json:"mitm_llm"`
	}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatalf("BuildProxyConfig output not valid JSON: %v", err)
	}
	if got.RunID != runID.String() {
		t.Errorf("run_id = %q, want %q", got.RunID, runID.String())
	}
	if got.RunToken != "tok" {
		t.Errorf("run_token = %q, want tok", got.RunToken)
	}
	if got.ControlPlaneURL != "http://cp:8080" {
		t.Errorf("control_plane_url = %q", got.ControlPlaneURL)
	}
	if got.Listen != ":3128" {
		t.Errorf("listen = %q, want :3128", got.Listen)
	}
	if !got.MITMLLM {
		t.Error("mitm_llm = false, want true")
	}
}

// TestBuildProxyConfig_TrustedCAPEM covers the WARDYN_TRUSTED_CA_FILE forward
// leg: ProxyConfig.TrustedCAPEM must reach the marshaled trusted_ca_pem key
// verbatim, and — the negative control — an empty ProxyConfig.TrustedCAPEM
// must leave that key ABSENT (omitempty), never an empty string, so an older
// proxy binary with no field for it round-trips identically.
func TestBuildProxyConfig_TrustedCAPEM(t *testing.T) {
	runID := uuid.MustParse("55555555-5555-5555-5555-555555555555")

	b, err := BuildProxyConfig(runID, ProxyConfig{
		RunToken:        "tok",
		ControlPlaneURL: "http://cp:8080",
		TrustedCAPEM:    "-----BEGIN CERTIFICATE-----\ncorp\n-----END CERTIFICATE-----\n",
	}, ProxyListenPort)
	if err != nil {
		t.Fatalf("BuildProxyConfig: %v", err)
	}
	var got struct {
		TrustedCAPEM string `json:"trusted_ca_pem"`
	}
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatalf("BuildProxyConfig output not valid JSON: %v", err)
	}
	if want := "-----BEGIN CERTIFICATE-----\ncorp\n-----END CERTIFICATE-----\n"; got.TrustedCAPEM != want {
		t.Errorf("trusted_ca_pem = %q, want %q", got.TrustedCAPEM, want)
	}

	// Negative control: empty TrustedCAPEM omits the key entirely.
	b2, err := BuildProxyConfig(runID, ProxyConfig{RunToken: "tok", ControlPlaneURL: "http://cp:8080"}, ProxyListenPort)
	if err != nil {
		t.Fatalf("BuildProxyConfig: %v", err)
	}
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b2, &raw); err != nil {
		t.Fatalf("BuildProxyConfig output not valid JSON: %v", err)
	}
	if _, present := raw["trusted_ca_pem"]; present {
		t.Errorf("trusted_ca_pem key present with an empty ProxyConfig.TrustedCAPEM, want absent (omitempty)")
	}
}

// TestBuildProxyConfig_Unattended: the flag reaches the sidecar's "unattended"
// key, and a false one is omitted so an attended run's config is unchanged.
func TestBuildProxyConfig_Unattended(t *testing.T) {
	for _, want := range []bool{true, false} {
		b, err := BuildProxyConfig(uuid.New(), ProxyConfig{Unattended: want}, ProxyListenPort)
		if err != nil {
			t.Fatalf("BuildProxyConfig: %v", err)
		}
		if got := strings.Contains(string(b), `"unattended":true`); got != want {
			t.Errorf("Unattended=%v marshals to %s", want, b)
		}
		if !want && strings.Contains(string(b), "unattended") {
			t.Errorf("an attended run's config names the key: %s", b)
		}
	}
}

// TestBuildProxyConfig_PushHoldRemovals: the switch reaches the sidecar's
// "push_hold_removals" key, and a false one is omitted so an off run's config is unchanged.
func TestBuildProxyConfig_PushHoldRemovals(t *testing.T) {
	for _, want := range []bool{true, false} {
		b, err := BuildProxyConfig(uuid.New(), ProxyConfig{PushHoldRemovals: want}, ProxyListenPort)
		if err != nil {
			t.Fatalf("BuildProxyConfig: %v", err)
		}
		if got := strings.Contains(string(b), `"push_hold_removals":true`); got != want {
			t.Errorf("PushHoldRemovals=%v marshals to %s", want, b)
		}
		if !want && strings.Contains(string(b), "push_hold_removals") {
			t.Errorf("an off run's config names the key: %s", b)
		}
	}
}

// TestBuildProxyConfig_RunInputs: the switch reaches the sidecar's "run_inputs" key, and a false one is omitted so a
// run without inputs has the config it always had.
func TestBuildProxyConfig_RunInputs(t *testing.T) {
	for _, want := range []bool{true, false} {
		b, err := BuildProxyConfig(uuid.New(), ProxyConfig{RunInputs: want}, ProxyListenPort)
		if err != nil {
			t.Fatalf("BuildProxyConfig: %v", err)
		}
		if got := strings.Contains(string(b), `"run_inputs":true`); got != want {
			t.Errorf("RunInputs=%v marshals to %s", want, b)
		}
		if !want && strings.Contains(string(b), "run_inputs") {
			t.Errorf("a run without inputs names the key: %s", b)
		}
	}
}

// TestBuildProxyConfig_VMAndPortRule: the VM flag and the port rule reach
// the sidecar's config, and a container run with the rule off names neither.
func TestBuildProxyConfig_VMAndPortRule(t *testing.T) {
	b, err := BuildProxyConfig(uuid.New(), ProxyConfig{VM: true, PortRule: "dry_run"}, ProxyListenPort)
	if err != nil || !strings.Contains(string(b), `"vm":true`) || !strings.Contains(string(b), `"port_rule":"dry_run"`) {
		t.Fatalf("BuildProxyConfig = %s, %v", b, err)
	}
	if b, _ = BuildProxyConfig(uuid.New(), ProxyConfig{}, ProxyListenPort); strings.Contains(string(b), `"vm"`) || strings.Contains(string(b), "port_rule") {
		t.Fatalf("an off run's config names the keys: %s", b)
	}
}

// TestBuildProxyConfig_ForgeHosts: the deny_all guard's code hosts reach the
// sidecar's config, and a run without them writes no key an older proxy refuses.
func TestBuildProxyConfig_ForgeHosts(t *testing.T) {
	b, err := BuildProxyConfig(uuid.New(), ProxyConfig{ForgeHosts: []string{"ghe.corp.example"}}, ProxyListenPort)
	if err != nil || !strings.Contains(string(b), `"forge_hosts":["ghe.corp.example"]`) {
		t.Fatalf("BuildProxyConfig = %s, %v", b, err)
	}
	if b, _ = BuildProxyConfig(uuid.New(), ProxyConfig{}, ProxyListenPort); strings.Contains(string(b), "forge_hosts") {
		t.Fatalf("a run without code hosts names the key: %s", b)
	}
}

// TestBuildProxyConfig_ActivityIgnoreHosts: the hosts whose allowed traffic is not activity reach the sidecar's
// config, and a run without them writes no key an older proxy refuses.
func TestBuildProxyConfig_ActivityIgnoreHosts(t *testing.T) {
	b, err := BuildProxyConfig(uuid.New(), ProxyConfig{ActivityIgnoreHosts: []string{"mask.icloud.com"}}, ProxyListenPort)
	if err != nil || !strings.Contains(string(b), `"activity_ignore_hosts":["mask.icloud.com"]`) {
		t.Fatalf("BuildProxyConfig = %s, %v", b, err)
	}
	if b, _ = BuildProxyConfig(uuid.New(), ProxyConfig{}, ProxyListenPort); strings.Contains(string(b), "activity_ignore_hosts") {
		t.Fatalf("a run without them names the key: %s", b)
	}
}

// TestBuildProxyConfig_LocalModels: a local_model run's allowlist reaches the
// sidecar's config, and a run without one writes no key an older proxy refuses.
func TestBuildProxyConfig_LocalModels(t *testing.T) {
	const base = "http://host.docker.internal:11434"
	b, err := BuildProxyConfig(uuid.New(), ProxyConfig{
		LLMUpstreams: map[string]string{"api.anthropic.com": base},
		LocalModels:  map[string]types.LocalModelSettings{base: {Models: []string{"qwen2.5:3b"}}},
	}, ProxyListenPort)
	if err != nil || !strings.Contains(string(b), `"local_models":{"`+base+`":{"models":["qwen2.5:3b"]}}`) {
		t.Fatalf("BuildProxyConfig = %s %v, want the allowlist under local_models", b, err)
	}
	if b, _ = BuildProxyConfig(uuid.New(), ProxyConfig{}, ProxyListenPort); strings.Contains(string(b), "local_models") {
		t.Fatalf("a run with no local model names the key: %s", b)
	}
}

// TestBuildProxyConfig_AllowedModels: a run's governed model list reaches the sidecar's config, so the proxy holds the run to it (and a revive, which replays the stored config, keeps
// it); a run with no limit writes no key an older proxy refuses.
func TestBuildProxyConfig_AllowedModels(t *testing.T) {
	b, err := BuildProxyConfig(uuid.New(), ProxyConfig{ModelLimit: &ModelLimit{Models: []string{"model-a", "small-model-a"},
		BedrockRoutes: map[string]string{"bedrock-gateway.corp.example": "/bedrock"}}}, ProxyListenPort)
	if err != nil || !strings.Contains(string(b), `"allowed_models":["model-a","small-model-a"]`) {
		t.Fatalf("BuildProxyConfig = %s %v, want the list under allowed_models", b, err)
	}
	var cfg proxy.Config
	if err := json.Unmarshal(b, &cfg); err != nil || cfg.AllowedModels == nil || len(*cfg.AllowedModels) != 2 ||
		cfg.BedrockRoutes["bedrock-gateway.corp.example"] != "/bedrock" {
		t.Fatalf("the sidecar read %v %v %v, want the two models and the Bedrock route", cfg.AllowedModels, cfg.BedrockRoutes, err)
	}
	if _, err := proxy.LoadConfigBytes(b); err != nil && strings.Contains(err.Error(), "bedrock_routes") {
		t.Fatalf("the sidecar refused the route: %v", err)
	}
	if b, _ = BuildProxyConfig(uuid.New(), ProxyConfig{}, ProxyListenPort); strings.Contains(string(b), "allowed_models") || strings.Contains(string(b), "bedrock_routes") {
		t.Fatalf("a run with no limit names the key: %s", b)
	}
}

// TestBuildProxyConfig_GatewayIdentity: a run's gateway routes reach the sidecar's config, and
// a run without one writes no key an older proxy refuses.
func TestBuildProxyConfig_GatewayIdentity(t *testing.T) {
	b, err := BuildProxyConfig(uuid.New(), ProxyConfig{
		GatewayIdentity: []proxy.GatewayIdentityRoute{{Host: "gw.corp.example", Port: 443, PathPrefix: "/v1", ProviderID: "p", Audience: "a"}},
	}, ProxyListenPort)
	if err != nil || !strings.Contains(string(b), `"gateway_identity":[{"host":"gw.corp.example","port":443,"path_prefix":"/v1","provider_id":"p","audience":"a"}]`) {
		t.Fatalf("BuildProxyConfig = %s %v, want the route under gateway_identity", b, err)
	}
	if b, _ = BuildProxyConfig(uuid.New(), ProxyConfig{}, ProxyListenPort); strings.Contains(string(b), "gateway_identity") {
		t.Fatalf("a run with no route names the key: %s", b)
	}
}

// TestBuildProxyConfig_MCPApproveEach: the approve_each marker reaches the sidecar's config with
// its windows, and a run without one names no key (an older proxy refuses the key).
func TestBuildProxyConfig_MCPApproveEach(t *testing.T) {
	b, err := BuildProxyConfig(uuid.New(), ProxyConfig{
		MCPApproveEach: &proxy.MCPApproveEachConfig{Windows: map[string]int{"codex-cli": 45}},
	}, ProxyListenPort)
	if err != nil || !strings.Contains(string(b), `"mcp_approve_each":{"windows":{"codex-cli":45}}`) {
		t.Fatalf("BuildProxyConfig = %s %v, want the marker under mcp_approve_each", b, err)
	}
	if b, _ = BuildProxyConfig(uuid.New(), ProxyConfig{}, ProxyListenPort); strings.Contains(string(b), "mcp_approve_each") {
		t.Fatalf("a run with no approve_each rule names the key: %s", b)
	}
}

// TestBuildProxyConfig_Attribution: the attribution round-trips through the
// sidecar's own strict decoder, and an absent one leaves no key behind.
func TestBuildProxyConfig_Attribution(t *testing.T) {
	want := &policyref.Ref{Source: policyref.SourceUnit, Name: "Team A", RequestURL: "https://help.example.com/access"}
	pc := ProxyConfig{RunToken: "tok", ControlPlaneURL: "http://127.0.0.1:1", Attribution: want}
	b, err := BuildProxyConfig(uuid.New(), pc, ProxyListenPort)
	if err != nil {
		t.Fatalf("BuildProxyConfig: %v", err)
	}
	cfg, err := proxy.LoadConfigBytes(b)
	if err != nil {
		t.Fatalf("the sidecar refused the config: %v", err)
	}
	if cfg.Attribution == nil || *cfg.Attribution != *want {
		t.Errorf("attribution = %+v, want %+v", cfg.Attribution, want)
	}
	pc.Attribution = nil
	if b, _ = BuildProxyConfig(uuid.New(), pc, ProxyListenPort); strings.Contains(string(b), "attribution") {
		t.Errorf("a run with none names the key: %s", b)
	}
}

// TestBuildProxyConfig_CarriesTheRunModeDispatchPlan: the per-entry push rule
// sets and the per-harness tool rules reach the sidecar through its strict
// decoder, and a run that carries none leaves no key behind (an older proxy
// image refuses an unknown key).
func TestBuildProxyConfig_CarriesTheRunModeDispatchPlan(t *testing.T) {
	pc := ProxyConfig{
		RunToken: "tok", ControlPlaneURL: "http://127.0.0.1:1",
		PushRuleSets:     []types.PushRuleSet{{Provider: "github", Org: "acme", Rules: types.PushRulesSpec{DenyPaths: []string{"infra/"}}}},
		HarnessToolRules: []types.HarnessToolRules{{Harness: "claude-code", Default: types.ToolHold, Rules: []types.ToolRule{{Tool: "Read", Effect: types.ToolAllow}}}},
	}
	b, err := BuildProxyConfig(uuid.New(), pc, ProxyListenPort)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := proxy.LoadConfigBytes(b)
	if err != nil {
		t.Fatalf("the sidecar refused the config: %v", err)
	}
	if got, ok, err := types.PushRulesForRemote(cfg.PushRuleSets, "github", "https://github.com/ACME/x.git"); err != nil || !ok || got.DenyPaths[0] != "infra/" {
		t.Errorf("push rules did not arrive: %+v", cfg.PushRuleSets)
	}
	if eff, ok := types.ToolEffectForHarness(cfg.HarnessToolRules, "claude-code", "Read"); !ok || eff != types.ToolAllow {
		t.Errorf("tool rules did not arrive: %+v", cfg.HarnessToolRules)
	}
	pc.PushRuleSets, pc.HarnessToolRules = nil, nil
	if b, _ = BuildProxyConfig(uuid.New(), pc, ProxyListenPort); strings.Contains(string(b), "push_rule_sets") || strings.Contains(string(b), "harness_tool_rules") {
		t.Errorf("a run with none names the keys: %s", b)
	}
	// A malformed carrier fails the sidecar's start, never a quiet partial rule set.
	pc.PushRuleSets = []types.PushRuleSet{{Provider: "github", Org: "a"}, {Provider: "github", Org: "A"}}
	b, _ = BuildProxyConfig(uuid.New(), pc, ProxyListenPort)
	if _, err := proxy.LoadConfigBytes(b); err == nil {
		t.Error("two sets for one entry were accepted")
	}
}

// TestBuildProxyConfig_CarriesControlPlaneCA: the ONE sealed config both
// substrates deliver (docker env, k8s Secret) carries wardynd's internal CA, and
// the sidecar's strict decoder accepts it with an https control plane — the
// shape dispatch produces on every non-local install.
func TestBuildProxyConfig_CarriesControlPlaneCA(t *testing.T) {
	blob, err := hoptls.NewCA(time.Now())
	if err != nil {
		t.Fatal(err)
	}
	ca, err := hoptls.ParseCA(blob)
	if err != nil {
		t.Fatal(err)
	}
	b, err := BuildProxyConfig(uuid.New(), ProxyConfig{
		RunToken:          "tok",
		ControlPlaneURL:   "https://wardynd:8443",
		ControlPlaneCAPEM: string(ca.CertPEM),
	}, ProxyListenPort)
	if err != nil {
		t.Fatalf("BuildProxyConfig: %v", err)
	}
	cfg, err := proxy.LoadConfigBytes(b)
	if err != nil {
		t.Fatalf("the sidecar must load dispatch's own config: %v", err)
	}
	if cfg.ControlPlaneCAPEM != string(ca.CertPEM) {
		t.Fatal("control_plane_ca_pem did not reach the sidecar verbatim")
	}
}

// A runner answers an end whose AWS cache wipe failed as the successful end it was, since the
// wire has no code for it; every other answer passes through.
func TestKeptDespiteAWSCacheWipe(t *testing.T) {
	ctx := context.Background()
	if err := KeptDespiteAWSCacheWipe(ctx, "ref", fmt.Errorf("%w: container is paused", ErrAWSCacheWipeFailed)); err != nil {
		t.Fatalf("a wipe failure answered %v, want nil", err)
	}
	if err := KeptDespiteAWSCacheWipe(ctx, "ref", ErrEndUnsupported); !errors.Is(err, ErrEndUnsupported) {
		t.Fatalf("ErrEndUnsupported answered %v", err)
	}
	if err := KeptDespiteAWSCacheWipe(ctx, "ref", nil); err != nil {
		t.Fatalf("nil answered %v", err)
	}
}

// The control plane reads an end whose AWS cache wipe failed as a finished end and keeps the words; an end
// that left more than the wipe (the warning only as words beside it) is a failure with no words.
func TestSplitAWSCacheWipe(t *testing.T) {
	wipe := fmt.Errorf("%w: container is paused", ErrAWSCacheWipeFailed)
	if words, err := SplitAWSCacheWipe(wipe); err != nil || words != wipe.Error() {
		t.Fatalf("a wipe failure = %q, %v; want its words and nil", words, err)
	}
	left := errors.Join(errors.New(wipe.Error()), errors.New("a share would not go"))
	if words, err := SplitAWSCacheWipe(left); words != "" || err != left {
		t.Fatalf("a wipe warning beside a share left = %q, %v; want no words and the error", words, err)
	}
	if words, err := SplitAWSCacheWipe(nil); words != "" || err != nil {
		t.Fatalf("nil = %q, %v", words, err)
	}
}

// Kubernetes rewrites "$$" to "$" (and expands "$(VAR)") in a pod's Command, so the k8s agent's PID 1
// command line would no longer equal AgentIdleScript and computer-folder bring-back would refuse
// the run as unstoppable.
func TestAgentIdleScript_HasNoKubernetesExpandedReference(t *testing.T) {
	for _, s := range []string{"$$", "$("} {
		if strings.Contains(AgentIdleScript, s) {
			t.Errorf("AgentIdleScript contains %q, which Kubernetes rewrites in a pod Command", s)
		}
	}
}
