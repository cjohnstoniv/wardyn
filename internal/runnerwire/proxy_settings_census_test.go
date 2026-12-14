// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runnerwire

import (
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The census guard for the proxy-settings gate. A 0.9.x runner rebuilds the
// proxy config from the fields it knows and drops the rest, so a ProxyConfig
// field added since v0.9.8 either names a ProxySetting* (the org then refuses a
// create that sets it on a runner that does not advertise it) or says why a
// runner dropping it fails closed. A new field in neither place fails here.

// proxyConfigFieldsAtV098 is runner.ProxyConfig's field names at tag v0.9.8
// (`git show v0.9.8:internal/runner/runner.go`): every runner older than the
// gate carries these through. Frozen; never add to it.
var proxyConfigFieldsAtV098 = []string{
	"RunToken", "ControlPlaneURL", "ControlPlaneCAPEM", "Policy", "Injection", "MITMCACertPEM", "MITMCAKeyPEM",
	"MITMHosts", "MITMLLM", "GitGrants", "PATGrants", "ADOGrant", "AzureGates", "GitHubAPI", "AzureARM",
	"BrokeredPATGrantIDs", "ResidentMints", "UpstreamProxyURL", "TrustedCAPEM", "InternalHosts",
	"UpstreamProxyNoProxy", "LLMUpstreams", "LLMChannelHosts", "LLMUnavailableDetail", "Unattended",
	"Attribution", "PushRuleSets", "PushRuleBase", "HarnessToolRules", "HarnessCredentials", "ViaOrgRoutes",
	"MCPServers", "MCPBindings",
}

// proxySettingOfField maps each post-v0.9.8 field whose drop by an older runner
// would fail open to the ProxySetting* that gates it.
var proxySettingOfField = map[string]string{
	"AWSSigV4":       ProxySettingAWSSigV4,
	"ScrubResponses": ProxySettingScrubResponses,
	"VM":             ProxySettingVM,
	"PortRule":       ProxySettingPortRule,
	"LocalModels":    ProxySettingLocalModels,
	"KubeAPI":        ProxySettingKubeAPI,
	// Dropped, a held github.com push keys on git's spelling again
	// (proxy.patPushTarget), so an admin's denial of Owner/Repo.git is asked
	// again as owner/repo: the one decision the operator turned it on for is lost.
	"CanonicalPushRepos": ProxySettingCanonicalRepos,
	"PushHoldRemovals":   ProxySettingPushHoldRemovals,
	// Dropped, the proxy attaches no token and forwards the sandbox's own header
	// to the gateway: an older remote executor must refuse the run, not run it
	// unsigned. A person's runner never gets this far (internal/placement enforce.go).
	"GatewayIdentity": ProxySettingGatewayIdentity,
	// Dropped, the broker forwards a push the run's capabilities withhold: a GitHub
	// push meets only its read-only token's forge 403, and an Azure DevOps git_pat
	// push nothing at all.
	"GitPushWithheld": ProxySettingGitPushWithheld,
	// Dropped, the proxy refuses only the public code hosts under deny_all, and a
	// self-hosted one the run reaches plainly is an open tunnel again.
	"ForgeHosts": ProxySettingForgeHosts,
	// Dropped, the run's proxy holds no model list and admits every model the
	// governance profile limits.
	"ModelLimit":     ProxySettingAllowedModels,
	"MCPApproveEach": ProxySettingMCPApproveEach,
	// Dropped, the gateway gets the request without the headers its admin set to route it, and may
	// route it somewhere the admin did not choose: an older remote executor must refuse the run.
	"LLMHeaders": ProxySettingLLMHeaders,
	"NoNetwork":  ProxySettingNoNetwork,
	// Dropped, the run's proxy keeps the default outage terms: a longer allowance than the policy set, or not strict.
	"Outage": ProxySettingOutage,
	// Dropped, the run's proxy labels no allowed request and the unit's candidate counts miss the run.
	"EgressCandidate": ProxySettingEgressCandidate,
	// Dropped, the run's proxy forwards a model call naming any model to a provider that lists its models.
	"ProviderModels": ProxySettingProviderModels,
	// Dropped, the run's proxy does not meter the routes a provider declared, so their calls go uncounted.
	"InferencePaths": ProxySettingInferencePaths,
	// Dropped, the run's proxy reads a deployment id as a model name on a known route, and the run's allowed_models never sees the model the deployment serves.
	"ProviderDeployments": ProxySettingProviderDeployments,
	// Dropped, a provider's alias is an ordinary host once its grant is withheld, outside its gateway's model limits.
	"AliasOrigins": ProxySettingAliasOrigins,
	// Dropped, the run's proxy has no run-inputs route and the task starts without its inputs.
	"RunInputs": ProxySettingRunInputs,
	// Dropped, the run's calls get no trace context and no span id: the run's trace misses them unseen.
	"Trace": ProxySettingTrace,
	// Dropped, the run's proxy forwards to classical and unobservable origins under egress.tls.post_quantum: require.
	"TLSPostQuantum": ProxySettingTLSPostQuantum,
	// Dropped, a ref-scoped repository is fetched unscoped: every ref of it is readable.
	"GitReadRefs": ProxySettingGitReadRefs,
	// Dropped, the run's proxy sends model calls past the run's token and request-rate budget.
	"ModelBudget": ProxySettingModelBudget,
	// Dropped, the gateway gets the call without the secret-backed headers its admin declared, and refuses it or
	// routes it as the admin did not choose: an older remote executor must refuse the run.
	"LLMSecretHeaders": ProxySettingLLMSecretHeaders,
}

// proxyNestedSettings maps each setting that gates a field inside a top-level one to that field.
var proxyNestedSettings = map[string]string{
	// Dropped, a newer proxy serves the gateway through its generic forwarder with calls the sandbox
	// signed with the placeholder: they fail at AWS rather than being refused when placed.
	ProxySettingAWSSigV4Gateways: "AWSSigV4",
	// Dropped, an older proxy gives no approve_each call a key made from the call, and a retry in a
	// new run of the same correlation ID is asked about and sent again.
	ProxySettingMCPSendOnce: "MCPApproveEach",
	// Dropped, an older proxy allows a literal IP host under allow-all.
	ProxySettingRefuseIPLiterals: "Policy",
	// Dropped, an older proxy forwards what the rules deny, with no row.
	ProxySettingHostRules: "Policy",
	// Dropped, an older proxy sends an MCP call the rules refuse, with no row.
	ProxySettingToolArgRules: "Policy",
	// Dropped, an older proxy pins no admin-pinned tool and calls a changed one.
	ProxySettingMCPToolPins: "MCPServers",
	// Dropped, an older proxy adds the credential on every path of a host it terminates TLS for.
	ProxySettingInjectionPathPrefixes: "Injection",
	// Dropped, an older proxy refuses the rule's port without prefixes, or gives the alias hosts no credential.
	ProxySettingInjectionAliasHosts: "Injection",
	// Dropped, an older proxy has no Entra door, and the cached sign-in fails closed.
	ProxySettingADOCLITenant: "ADOGrant",
}

// proxyFieldExemptions maps each post-v0.9.8 field left ungated to why a runner
// dropping it fails closed.
var proxyFieldExemptions = map[string]string{
	"ActivityIgnoreHosts": "advisory: an older runner keeps counting boot-host traffic as activity",
	"ControlPlanePeerID":  "a run's SPIFFE ID; an older runner drops the field, so its proxy presents no SVID and, with the switch on, is refused internal_peer_required: fail closed",
	"ExtraRoutes":         "set only on a run this server's substrate starts (a proxied extra runs only there; remote.Substrate refuses one); a wardyn-runnerd never receives it set",
	"ReserveMustRecord":   "set only on a run this server's substrate starts (serverProxyRun); a wardyn-runnerd never receives it set",
	"LLMLaptopGateways":   "a placement marker the proxy never reads; dropped by an older runner, nothing changes on the runner (the address rides in LLMUpstreams, which the org admits only with it)",
	"ProviderNames":       "a refusal's label and header; dropped, the run's proxy names a gateway by the vendor it fronts, as before",
	"GuestSensorProxyKey": "set and cleared with GuestSensorToken, by the same two gates; never sent to the guest",
	"GuestSensorToken": "a Linux VM run only, sent only where the runner's linux_vm caps name guest_sensor (remote.Substrate drops it otherwise) " +
		"and the effective proxy image carries io.wardyn.proxy.guest-sensor (the Docker driver drops it otherwise): an older proxy gets today's " +
		"config bytes and the run records kernel.guest_sensor.start unsupported, never an unbootable or widened proxy",
	"DesktopSignins": "the org sets it only when signinTarget holds, which is false for a run with a runner or a pool " +
		"(internal/api run_desktop_signin.go signinTarget; remote.Substrate is no runner.SigninExecer either), so a " +
		"wardyn-runnerd never receives it set; dropped, " +
		"BuildProxyConfig writes no signin_listen (internal/runner/sandbox.go) and the proxy opens no sign-in lane " +
		"(internal/egress/proxy server.go ListenAndServe): the run gets no sign-ins, its one egress lane unchanged",
}

// proxyFieldCensus names each field of t newer than v0.9.8 that is in neither
// map or in both, and each map entry that names no field of t.
func proxyFieldCensus(t reflect.Type, mapped, exempt map[string]string) []string {
	var out []string
	fields := map[string]bool{}
	for f := range t.Fields() {
		fields[f.Name] = true
		if slices.Contains(proxyConfigFieldsAtV098, f.Name) {
			continue
		}
		_, m := mapped[f.Name]
		_, e := exempt[f.Name]
		switch {
		case !m && !e:
			out = append(out, fmt.Sprintf("%s.%s is newer than v0.9.8 and in neither proxySettingOfField (gate it with a ProxySetting*) nor proxyFieldExemptions (say why a runner dropping it fails closed)", t.Name(), f.Name))
		case m && e:
			out = append(out, fmt.Sprintf("%s.%s is in both proxySettingOfField and proxyFieldExemptions", t.Name(), f.Name))
		}
	}
	for mapName, m := range map[string]map[string]string{"proxySettingOfField": mapped, "proxyFieldExemptions": exempt} {
		for name := range m {
			if !fields[name] || slices.Contains(proxyConfigFieldsAtV098, name) {
				out = append(out, fmt.Sprintf("%s names %s, which is not a post-v0.9.8 field of %s", mapName, name, t.Name()))
			}
		}
	}
	slices.Sort(out)
	return out
}

func TestProxyConfigFieldsNewerThanV098AreGatedOrExempt(t *testing.T) {
	if got := proxyFieldCensus(reflect.TypeFor[runner.ProxyConfig](), proxySettingOfField, proxyFieldExemptions); len(got) != 0 {
		t.Fatalf("proxy settings census:\n%s", strings.Join(got, "\n"))
	}
	for name, why := range proxyFieldExemptions {
		if strings.TrimSpace(why) == "" {
			t.Errorf("proxyFieldExemptions[%s] gives no reason", name)
		}
	}
	// The mapped settings are exactly the ones ProxySettingsSet reports, and
	// setting a mapped field alone reports its setting alone.
	var settings []string
	for field, setting := range proxySettingOfField {
		settings = append(settings, setting)
		var pc runner.ProxyConfig
		v := reflect.ValueOf(&pc).Elem().FieldByName(field)
		v.Set(nonZero(v.Type()))
		if got := ProxySettingsSet(pc); !slices.Equal(got, []string{setting}) {
			t.Errorf("setting %s alone reports %v, want [%s]", field, got, setting)
		}
	}
	for setting := range proxyNestedSettings {
		settings = append(settings, setting)
	}
	slices.Sort(settings)
	if want := slices.Sorted(slices.Values(ProxySettings)); !slices.Equal(settings, want) {
		t.Errorf("proxySettingOfField settings %v, ProxySettings %v", settings, want)
	}
}

// nonZero is a set value of type t: true, "on", one element, or a new pointee.
func nonZero(t reflect.Type) reflect.Value {
	v := reflect.New(t).Elem()
	switch t.Kind() {
	case reflect.Bool:
		v.SetBool(true)
	case reflect.String:
		v.SetString("on")
	case reflect.Pointer:
		v.Set(reflect.New(t.Elem()))
	case reflect.Map:
		v.Set(reflect.MakeMap(t))
		v.SetMapIndex(reflect.New(t.Key()).Elem(), reflect.New(t.Elem()).Elem())
	case reflect.Slice:
		v.Set(reflect.MakeSlice(t, 1, 1))
	default:
		panic("nonZero: unhandled kind " + t.Kind().String())
	}
	return v
}

// TestProxySettingsCensusFiresOnAPlantedField shows the census is not satisfied
// by being silent: a ProxyConfig twin with one extra field is flagged, by name
// and naming both maps; a field in both maps and a stale entry are flagged too.
func TestProxySettingsCensusFiresOnAPlantedField(t *testing.T) {
	base := reflect.TypeFor[runner.ProxyConfig]()
	fields := slices.Collect(base.Fields())
	planted := reflect.StructOf(append(fields, reflect.StructField{Name: "PlantedDoor", Type: reflect.TypeFor[*int]()}))

	got := proxyFieldCensus(planted, proxySettingOfField, proxyFieldExemptions)
	if len(got) != 1 || !strings.Contains(got[0], "PlantedDoor") || !strings.Contains(got[0], "proxySettingOfField") || !strings.Contains(got[0], "proxyFieldExemptions") {
		t.Fatalf("planted field: census = %q", got)
	}
	both := maps.Clone(proxyFieldExemptions)
	both["KubeAPI"] = "planted"
	if got := proxyFieldCensus(base, proxySettingOfField, both); len(got) != 1 || !strings.Contains(got[0], "KubeAPI is in both") {
		t.Fatalf("doubly classified field: census = %q", got)
	}
	stale := maps.Clone(proxyFieldExemptions)
	stale["RunToken"], stale["Gone"] = "planted", "planted"
	if got := proxyFieldCensus(base, proxySettingOfField, stale); len(got) != 2 {
		t.Fatalf("stale exemptions: census = %q", got)
	}
}

// A re-signing grant with a gateway names the gateway setting beside its own, so a runner that
// does not carry gateways is refused the run; one without a gateway names only its own.
func TestProxySettingAWSSigV4GatewaysNamed(t *testing.T) {
	pc := runner.ProxyConfig{AWSSigV4: &proxy.AWSSigV4Config{}}
	if got := ProxySettingsSet(pc); !slices.Equal(got, []string{ProxySettingAWSSigV4}) {
		t.Errorf("no gateway: %v", got)
	}
	pc.AWSSigV4.Gateways = []proxy.AWSSigV4Gateway{{Host: "ai-gw.corp.example", Port: 443, SigningHost: "bedrock-runtime.us-east-1.amazonaws.com"}}
	if got := ProxySettingsSet(pc); !slices.Equal(got, []string{ProxySettingAWSSigV4, ProxySettingAWSSigV4Gateways}) {
		t.Errorf("a gateway: %v", got)
	}
}

// refuse_ip_literals acts only under allow_all_egress, so only such a run needs a runner that carries it:
// on a default-deny run it is not named, and an older runner is not refused the run for it.
func TestProxySettingsSet_RefuseIPLiteralsUnderAllowAllOnly(t *testing.T) {
	pc := runner.ProxyConfig{}
	pc.Policy.RefuseIPLiterals = true
	if got := ProxySettingsSet(pc); len(got) != 0 {
		t.Errorf("default-deny with refuse_ip_literals names %v, want none", got)
	}
	pc.Policy.AllowAllEgress = true
	if got := ProxySettingsSet(pc); !slices.Equal(got, []string{ProxySettingRefuseIPLiterals}) {
		t.Errorf("allow-all with refuse_ip_literals names %v, want [%s]", got, ProxySettingRefuseIPLiterals)
	}
}

// host_rules is named for any run with a rule set, and for no other.
func TestProxySettingsSet_HostRules(t *testing.T) {
	pc := runner.ProxyConfig{}
	if got := ProxySettingsSet(pc); len(got) != 0 {
		t.Errorf("no rules names %v, want none", got)
	}
	pc.Policy.HostRules = []types.HostRuleSet{{Rules: []types.HostRule{{Host: "api.example.com", Effect: types.HostRuleAllow}}}}
	if got := ProxySettingsSet(pc); !slices.Equal(got, []string{ProxySettingHostRules}) {
		t.Errorf("a rule set names %v, want [%s]", got, ProxySettingHostRules)
	}
}

func TestProxySettingsSet_MCPToolPins(t *testing.T) {
	pc := runner.ProxyConfig{MCPServers: []proxy.MCPServerConfig{{Key: "a", URL: "https://a.example/"}, {Key: "b", URL: "https://b.example/"}}}
	if got := ProxySettingsSet(pc); len(got) != 0 {
		t.Errorf("servers without pins name %v, want none", got)
	}
	pc.MCPServers[1].ToolPins = map[string]string{"t": "sha256:" + strings.Repeat("0", 64)}
	if got := ProxySettingsSet(pc); !slices.Equal(got, []string{ProxySettingMCPToolPins}) {
		t.Errorf("a pinned server names %v, want [%s]", got, ProxySettingMCPToolPins)
	}
}

// A revive reads its runner's caps against runner.ProxySettingsOf of the config it stored. Each run proxy
// setting, set alone, must come back from that config as the same setting, so a setting the revive check
// cannot see is a setting a runner that dropped it would not be refused for.
func TestProxySettingsSurviveTheStoredConfig(t *testing.T) {
	fixtures := map[string]runner.ProxyConfig{}
	for field, setting := range proxySettingOfField {
		var pc runner.ProxyConfig
		if field == "ModelLimit" {
			// A nil list marshals as null and reads back as no limit.
			pc.ModelLimit = &runner.ModelLimit{Models: []string{"m"}}
		} else {
			v := reflect.ValueOf(&pc).Elem().FieldByName(field)
			v.Set(nonZero(v.Type()))
		}
		fixtures[setting] = pc
	}
	fixtures[ProxySettingAWSSigV4Gateways] = runner.ProxyConfig{AWSSigV4: &proxy.AWSSigV4Config{Gateways: make([]proxy.AWSSigV4Gateway, 1)}}
	fixtures[ProxySettingMCPSendOnce] = runner.ProxyConfig{MCPApproveEach: &proxy.MCPApproveEachConfig{SendOnce: true}}
	fixtures[ProxySettingRefuseIPLiterals] = runner.ProxyConfig{Policy: types.RunPolicySpec{AllowAllEgress: true, RefuseIPLiterals: true}}
	var rules runner.ProxyConfig
	hostRules := reflect.ValueOf(&rules.Policy).Elem().FieldByName("HostRules")
	hostRules.Set(nonZero(hostRules.Type()))
	fixtures[ProxySettingHostRules] = rules
	var argRules runner.ProxyConfig
	toolArgRules := reflect.ValueOf(&argRules.Policy).Elem().FieldByName("ToolArgRules")
	toolArgRules.Set(nonZero(toolArgRules.Type()))
	fixtures[ProxySettingToolArgRules] = argRules
	fixtures[ProxySettingMCPToolPins] = runner.ProxyConfig{MCPServers: []proxy.MCPServerConfig{{Key: "k", URL: "https://mcp.example/",
		ToolPins: map[string]string{"t": "sha256:" + strings.Repeat("0", 64)}}}}
	fixtures[ProxySettingInjectionPathPrefixes] = runner.ProxyConfig{Injection: []runner.InjectionGrant{{GrantID: uuid.New(),
		Rule: egress.InjectionRule{Host: "gw.corp.example", SecretName: "k", PathPrefixes: []string{"/inference", "/deployments"}}}}}
	fixtures[ProxySettingInjectionAliasHosts] = runner.ProxyConfig{Injection: []runner.InjectionGrant{{GrantID: uuid.New(),
		Rule: egress.InjectionRule{Host: "gw.corp.example", SecretName: "k", AliasHosts: []string{"gw-apps.corp.example"}, Port: 443, RequireTLS: true}}}}
	fixtures[ProxySettingADOCLITenant] = runner.ProxyConfig{ADOGrant: &proxy.ADOGrantConfig{Organization: "acme", Hosts: []string{"dev.azure.com"}, CLITenantID: "11111111-2222-3333-4444-555555555555"}}
	fixtures[ProxySettingLocalModelRelay] = runner.ProxyConfig{LocalModels: map[string]types.LocalModelSettings{
		"http://host.docker.internal:11434": {Models: []string{"m"}, AllowOnLaptopRunners: true},
	}}

	want := slices.Sorted(slices.Values(append(slices.Clone(ProxySettings), ProxySettingLocalModelRelay)))
	if got := slices.Sorted(maps.Keys(fixtures)); !slices.Equal(got, want) {
		t.Fatalf("fixtures cover %v, want every ProxySettings entry and local_model_relay: %v", got, want)
	}
	for name, pc := range fixtures {
		t.Run(name, func(t *testing.T) {
			raw, err := runner.BuildProxyConfig(uuid.New(), pc, 8080)
			if err != nil {
				t.Fatal(err)
			}
			var stored proxy.Config
			if err := json.Unmarshal(raw, &stored); err != nil {
				t.Fatal(err)
			}
			back := runner.ProxySettingsOf(stored)
			if name == ProxySettingLocalModelRelay {
				if !LocalModelRelayNeeded(back) {
					t.Errorf("the stored config no longer needs the local model relay")
				}
				return
			}
			if !slices.Contains(ProxySettingsSet(pc), name) {
				t.Fatalf("fixture sets %v, want it to set %s", ProxySettingsSet(pc), name)
			}
			if got, want := ProxySettingsSet(back), ProxySettingsSet(pc); !slices.Equal(got, want) {
				t.Errorf("the stored config reads back %v, want %v", got, want)
			}
		})
	}
}

func TestProxySettingsSet_ADOCLITenant(t *testing.T) {
	gate := &proxy.ADOGrantConfig{Organization: "acme", Hosts: []string{"dev.azure.com"}}
	if got := ProxySettingsSet(runner.ProxyConfig{ADOGrant: gate}); len(got) != 0 {
		t.Errorf("a gate without the field names %v, want none", got)
	}
	gate.CLITenantID = "11111111-2222-3333-4444-555555555555"
	if got := ProxySettingsSet(runner.ProxyConfig{ADOGrant: gate}); !slices.Equal(got, []string{ProxySettingADOCLITenant}) {
		t.Errorf("a gate with the field names %v, want [%s]", got, ProxySettingADOCLITenant)
	}
}

func TestProxySettingsSet_Trace(t *testing.T) {
	traced := runner.ProxyConfig{Trace: &proxy.TraceConfig{TraceID: "0af7651916cd43dd8448eb211c80319c"}}
	if got := ProxySettingsSet(traced); !slices.Equal(got, []string{ProxySettingTrace}) {
		t.Errorf("a traced config names %v, want [trace]", got)
	}
	if got := ProxySettingsSet(runner.ProxyConfig{}); len(got) != 0 {
		t.Errorf("an unset config names %v, want none", got)
	}
}
