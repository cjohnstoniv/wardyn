// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/internal/version"
)

// Every registry entry is asked about real configuration: each has an estate where it holds and one,
// differing only in the configuration it reads, where it does not. An entry with no fixture here fails.
func TestDefaultChanges_PredicatesReadTheEstate(t *testing.T) {
	sso := types.SiteConfig{ModelProviders: &types.ModelProviders{Providers: []types.ModelProvider{{ID: "aws", Kind: types.ModelProviderBedrockSSO}}}}
	ssoOff := types.SiteConfig{ModelProviders: &types.ModelProviders{Providers: []types.ModelProvider{{ID: "aws", Kind: types.ModelProviderBedrockSSO, Disabled: true}}}}
	hosts := types.SiteConfig{InternalHosts: []types.InternalHost{{HostSuffix: "corp.internal"}}}
	locked := types.SiteConfig{Components: &types.ComponentSettings{DenyResidentDelivery: true, AutonomyCap: "L1"}}
	redirectTo := func(to string) types.SiteConfig {
		return types.SiteConfig{EgressRedirects: []types.EgressRedirect{{From: "https://registry.npmjs.org/", To: to}}}
	}
	fixtures := map[string]struct{ on, off upgradeEstate }{
		"run_components": {
			on:  upgradeEstate{CustomComponentOpen: true},
			off: upgradeEstate{CustomComponentOpen: true, Site: locked},
		},
		"run_max_age_cap": {
			on:  upgradeEstate{RunMaxAge: 72 * time.Hour},
			off: upgradeEstate{},
		},
		"self_host_runner_restricted": {
			on:  upgradeEstate{SelfHostRestricted: true},
			off: upgradeEstate{SelfHostRestricted: true, SelfHostNamed: true},
		},
		"aws_sso_config_env": {
			on:  upgradeEstate{AWSSSOProxyInject: true, Site: sso},
			off: upgradeEstate{AWSSSOProxyInject: true, Site: ssoOff},
		},
		"internal_hosts_on_runners": {
			on:  upgradeEstate{Site: hosts, ClaimedPersonal: 1},
			off: upgradeEstate{Site: hosts},
		},
		"recording_preferred": {
			on:  upgradeEstate{ClaimedPersonal: 2, RecordingStoreOn: true},
			off: upgradeEstate{ClaimedPersonal: 2, RecordingStoreOn: true, OrgRecording: types.RecordingRequired},
		},
		"runner_recording_follows_org": {
			on:  upgradeEstate{ClaimedPersonal: 1},
			off: upgradeEstate{ClaimedPersonal: 1, RecordingStoreOn: true},
		},
		"k8s_run_service": {
			on:  upgradeEstate{K8sRunService: true},
			off: upgradeEstate{},
		},
		"push_hold_removals": {
			on:  upgradeEstate{PushHoldRemovals: true},
			off: upgradeEstate{},
		},
		"identity_narrowing_enforced": {
			on:  upgradeEstate{IdentityNarrowingEnforced: true},
			off: upgradeEstate{},
		},
		"cli_sign_in_require_code": {
			on:  upgradeEstate{CLISignIn: true, CLISignInRequireCode: true},
			off: upgradeEstate{CLISignIn: true},
		},
		"secret_placeholders": {
			on:  upgradeEstate{FileSecretPlaceholders: true},
			off: upgradeEstate{},
		},
		"runner_secret_placeholders": {
			on:  upgradeEstate{RunnerSecretPlaceholders: true, ClaimedRunners: 1},
			off: upgradeEstate{ClaimedRunners: 1},
		},
		"proxy_response_scrub": {
			on:  upgradeEstate{ScrubProxyResponses: true},
			off: upgradeEstate{},
		},
		"git_pat_broker_off_refused": {
			on:  upgradeEstate{GitPATBrokerOff: true, RefuseGitPATBrokerOff: true},
			off: upgradeEstate{GitPATBrokerOff: true},
		},
		"run_usage": {
			on:  upgradeEstate{RunUsageOn: true},
			off: upgradeEstate{},
		},
		"aws_sigv4_at_proxy": {
			on:  upgradeEstate{AWSCLISigV4Lane: true},
			off: upgradeEstate{AWSSSOProxyInject: true, Site: sso},
		},
		"provider_extra_headers_bound": {
			on:  upgradeEstate{Site: extraHeadersSite([]types.ProviderHeader{{Name: "X-Gateway-Team", Value: "team-a"}})},
			off: upgradeEstate{Site: extraHeadersSite(nil)},
		},
		"ui_forwarded_prefix": {
			on:  upgradeEstate{UIGatewayOn: true},
			off: upgradeEstate{},
		},
		"model_usage_unknown_shape": {on: upgradeEstate{ModelUsageOn: true}, off: upgradeEstate{}},
		"otlp_spans_sampled":        {on: upgradeEstate{OTLPSpans: true}, off: upgradeEstate{}},
		"sandbox_java_trust": {
			on:  upgradeEstate{},
			off: upgradeEstate{JavaTrustOff: true},
		},
		"sandbox_java_proxy": {
			on:  upgradeEstate{},
			off: upgradeEstate{JavaTrustOff: true},
		},
		"run_trace_drop": {
			on:  upgradeEstate{Site: traceSite(true), ClaimedRunners: 1},
			off: upgradeEstate{Site: traceSite(true)},
		},
		"k8s_recorded_output_stdout": {
			on:  upgradeEstate{K8sRunners: 1, ClaimedRunners: 1, RecordingStoreOn: true},
			off: upgradeEstate{K8sRunners: 1, ClaimedRunners: 1},
		},
		"run_trace_proxy_image": {
			on:  upgradeEstate{Site: traceSite(true), ClaimedRunners: 1, ClaimedRC11Runners: 1},
			off: upgradeEstate{Site: traceSite(true), ClaimedRunners: 1},
		},
		"secret_patterns_gitleaks_rules": {
			on:  upgradeEstate{SecretPatternPolicies: true},
			off: upgradeEstate{Site: types.SiteConfig{Assistant: &types.AssistantSettings{RunHistoryCounts: true}}},
		},
		"ssh_gateway_no_group14_sha1": {on: upgradeEstate{SSHGatewayOn: true}, off: upgradeEstate{}},
		"revived_task_unattended":     {on: upgradeEstate{UnheldReviewPaths: true}, off: upgradeEstate{}},
		"vm_run_meets_cc3_floor": {
			on:  upgradeEstate{VMRunners: 1},
			off: upgradeEstate{VMRunners: 1, IgnoreVMBoundary: true},
		},
		"component_tool_env_replaces":  {on: upgradeEstate{ToolEnvComponent: true}, off: upgradeEstate{}},
		"ssh_print_proxy_form":         {on: upgradeEstate{SSHTickets: true}, off: upgradeEstate{}},
		"k8s_class_canary_withdraws":   {on: upgradeEstate{K8sRunners: 1}, off: upgradeEstate{UnreportedRunners: 1}},
		"service_token_expiring_audit": {on: upgradeEstate{ServiceTokenWarn: true}, off: upgradeEstate{}},
		"aws_signin_server": {
			on:  upgradeEstate{AWSSignInServer: true, AWSSignInDoor: true},
			off: upgradeEstate{AWSSignInDoor: true},
		},
		"groundtruth_node_counters":         {on: upgradeEstate{GroundtruthSeries: true}, off: upgradeEstate{}},
		"own_mcp_server_keys":               {on: upgradeEstate{OwnPrefixedOrgMCP: true}, off: upgradeEstate{CustomComponentOpen: true}},
		"upstream_proxy_unresolved_refused": {on: upgradeEstate{UpstreamProxyUnresolved: true}, off: upgradeEstate{}},
		"redirect_url_parts_refused": {
			on:  upgradeEstate{Site: redirectTo("https://ci@npm.corp/")},
			off: upgradeEstate{Site: redirectTo("https://npm.corp/")},
		},
	}
	// Entries whose change reaches every deployment: no configuration keeps the old behaviour.
	everywhere := map[string]bool{"maven_proxy_settings": true, "prefixed_token_fields": true, "hybrid_key_exchange_links": true,
		"git_author_from_config": true, "run_state_paused": true}
	for _, d := range defaultChanges {
		if d.Changed == "" || d.Old == "" || !releaseNewer(d.Release, "0.8.8") {
			t.Errorf("%s: entry incomplete or before the registry's window: %+v", d.Name, d)
		}
		if everywhere[d.Name] {
			if !d.Applies(upgradeEstate{}) {
				t.Errorf("%s: an entry that reaches every deployment does not apply to an empty estate", d.Name)
			}
			continue
		}
		// The recovery rehearsal is the operator's own: the server never knows it applies, and always says it may.
		if d.Name == "recovery_rehearsal_incomplete" {
			if d.Applies(upgradeEstate{}) || d.MayApply == nil || d.MayApply(upgradeEstate{}) == "" {
				t.Errorf("%s: want never known to apply, and always shown as one that may", d.Name)
			}
			continue
		}
		f, ok := fixtures[d.Name]
		if !ok {
			t.Errorf("registry entry %s (%s) has no fixture", d.Name, d.Release)
			continue
		}
		if !d.Applies(f.on) {
			t.Errorf("%s: does not apply to the estate it describes", d.Name)
		}
		if d.Applies(f.off) {
			t.Errorf("%s: applies to an estate configured for the old behaviour", d.Name)
		}
	}
	// An assistant purpose turned on reaches the secret-pattern entry too: its runs' own policy scans in block mode.
	composes := upgradeEstate{Site: types.SiteConfig{Assistant: &types.AssistantSettings{Compose: true}}}
	for _, d := range defaultChanges {
		if d.Name == "secret_patterns_gitleaks_rules" && !d.Applies(composes) {
			t.Error("secret_patterns_gitleaks_rules: does not apply where the assistant composes")
		}
	}
	// Each switch alone is not enough: the code is asked only where CLI sign-in is available, and the
	// git PAT refusal only where the broker is off.
	for name, e := range map[string]upgradeEstate{
		"cli_sign_in_require_code":   {CLISignInRequireCode: true},
		"git_pat_broker_off_refused": {RefuseGitPATBrokerOff: true},
	} {
		for _, d := range defaultChanges {
			if d.Name == name && d.Applies(e) {
				t.Errorf("%s: applies without its prerequisite: %+v", name, e)
			}
		}
	}
}

// The recorded-output change reaches an estate that records and runs Kubernetes either as the server's own executor or
// on a claimed Kubernetes runner; recording alone, or a claimed runner that is not Kubernetes, does not reach it.
func TestDefaultChanges_RecordedOutputStdoutReachesEitherKubernetes(t *testing.T) {
	for name, c := range map[string]struct {
		e    upgradeEstate
		want bool
	}{
		"the server's executor and recording":        {upgradeEstate{K8sExecutor: true, RecordingStoreOn: true}, true},
		"a claimed Kubernetes runner and recording":  {upgradeEstate{K8sRunners: 1, ClaimedRunners: 1, RecordingStoreOn: true}, true},
		"the server's executor, recording off":       {upgradeEstate{K8sExecutor: true}, false},
		"a claimed Kubernetes runner, recording off": {upgradeEstate{K8sRunners: 1, ClaimedRunners: 1}, false},
		"a claimed runner that is not Kubernetes":    {upgradeEstate{ClaimedRunners: 1, RecordingStoreOn: true}, false},
		"recording alone":                            {upgradeEstate{RecordingStoreOn: true}, false},
	} {
		found := false
		for _, d := range defaultChanges {
			if d.Name == "k8s_recorded_output_stdout" {
				found = true
				if got := d.Applies(c.e); got != c.want {
					t.Errorf("%s: applies = %v, want %v", name, got, c.want)
				}
			}
		}
		if !found {
			t.Fatal("no k8s_recorded_output_stdout entry")
		}
	}
}

// registryBefore cuts the registry to the entries shipped before release for the rest of t. From 0.11.0-rc.13 some
// entries reach every deployment, with no setting to turn them off; a test that counts the entries of older releases
// leaves them out this way. Tests in this package do not run in parallel.
func registryBefore(t *testing.T, release string) {
	t.Helper()
	saved := defaultChanges
	defaultChanges = slices.DeleteFunc(slices.Clone(saved), func(d defaultChange) bool { return !releaseNewer(release, d.Release) })
	t.Cleanup(func() { defaultChanges = saved })
}

func TestDefaultChanges_ReleaseWindow(t *testing.T) {
	registryBefore(t, "0.11.0-rc.13")
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"0.9.3", "0.9.3-rc.2", true}, {"0.9.3-rc.2", "0.9.3-rc.1", true}, {"0.10.0", "0.9.9", true},
		{"0.9.2", "0.9.2", false}, {"0.9.1", "0.9.2", false}, {"dev", "0.9.2", false}, {"0.9.3", "", false},
	} {
		if got := releaseNewer(c.a, c.b); got != c.want {
			t.Errorf("releaseNewer(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
	for prior, want := range map[string]string{
		"0100_old.sql": "0.8.8", "0137_run_components.sql": "0.8.9", "0150_mid.sql": "0.8.9",
		"0179_runner_arch.sql": "0.9.1", "0180_run_recording.sql": "0.9.3-rc.2", "0188_run_renewed_token_jtis.sql": "0.9.3-rc.2",
	} {
		if got := releaseForMigration(prior); got != want {
			t.Errorf("releaseForMigration(%q) = %q, want %q", prior, got, want)
		}
	}
	for _, c := range []struct {
		name string
		o    store.UpgradeOrigin
		want string
		ok   bool
	}{
		{"no record yet", store.UpgradeOrigin{}, "", false},
		{"fresh database", store.UpgradeOrigin{Recorded: true}, "", false},
		{"the release booted before", store.UpgradeOrigin{Recorded: true, Previous: "0.9.3", PriorMigration: "0100_old.sql"}, "0.9.3", true},
		{"placed by migration", store.UpgradeOrigin{Recorded: true, PriorMigration: "0179_runner_arch.sql"}, "0.9.1", true},
		{"a newer run release wins", store.UpgradeOrigin{Recorded: true, PriorMigration: "0179_runner_arch.sql", LastRunRelease: "0.9.2"}, "0.9.2", true},
		{"an older run release loses", store.UpgradeOrigin{Recorded: true, PriorMigration: "0179_runner_arch.sql", LastRunRelease: "0.9.0"}, "0.9.1", true},
		{"a run release past this one is ignored", store.UpgradeOrigin{Recorded: true, PriorMigration: "0179_runner_arch.sql", LastRunRelease: "9.0.0"}, "0.9.1", true},
	} {
		got, ok := previousRelease(c.o, "0.9.3")
		if got != c.want || ok != c.ok {
			t.Errorf("%s: previousRelease = %q, %v; want %q, %v", c.name, got, ok, c.want, c.ok)
		}
	}
	all := upgradeEstate{
		CustomComponentOpen: true, RunMaxAge: time.Hour, SelfHostRestricted: true, AWSSSOProxyInject: true, ClaimedPersonal: 1, RecordingStoreOn: true,
		JavaTrustOff: true, // the one entry that applies unless switched off; these releases predate it
		Site:         types.SiteConfig{InternalHosts: []types.InternalHost{{HostSuffix: "corp.internal"}}, ModelProviders: &types.ModelProviders{Providers: []types.ModelProvider{{ID: "aws", Kind: types.ModelProviderBedrockSSO}}}},
	}
	names := func(ds []defaultChange) (out []string) {
		for _, d := range ds {
			out = append(out, d.Name)
		}
		return out
	}
	for prev, want := range map[string][]string{
		"0.9.3":      nil,
		"0.9.3-rc.2": nil,
		"0.9.2":      {"recording_preferred"},
		"0.9.1":      {"internal_hosts_on_runners", "recording_preferred"},
		"0.9.0":      {"self_host_runner_restricted", "aws_sso_config_env", "internal_hosts_on_runners", "recording_preferred"},
		"0.8.8":      {"run_components", "run_max_age_cap", "self_host_runner_restricted", "aws_sso_config_env", "internal_hosts_on_runners", "recording_preferred"},
	} {
		if got := names(changedDefaults(defaultChanges, prev, all)); !slices.Equal(got, want) {
			t.Errorf("since %s: %v, want %v", prev, got, want)
		}
	}
}

// upgradeFake is the store setup status reads for the two upgrade rows.
type upgradeFake struct {
	unsupportedRunStore
	store.RunnerStore
	store.RunnerPoolStore
	runners      []types.Runner
	defaults     types.RunnerPoolDefaults
	restricted   map[string]map[string]bool
	grants       []types.CapabilityGrant
	origin       store.UpgradeOrigin
	enforcement  map[string]bool
	siteCfg      types.SiteConfig
	policies     []types.RunPolicy
	policiesErr  error
	units        []types.GovernanceUnit
	versionReads int
}

func (f *upgradeFake) ListRunners(context.Context) ([]types.Runner, error) { return f.runners, nil }
func (f *upgradeFake) GetRunnerPoolOrgDefaults(context.Context) (types.RunnerPoolDefaults, error) {
	return f.defaults, nil
}
func (f *upgradeFake) ListCapabilityRestrictions(context.Context) (map[string]map[string]bool, error) {
	return f.restricted, nil
}
func (f *upgradeFake) GetCapabilityEnforcement(context.Context) (map[string]bool, error) {
	return f.enforcement, nil
}
func (f *upgradeFake) ListCapabilityGrants(context.Context) ([]types.CapabilityGrant, error) {
	return f.grants, nil
}
func (f *upgradeFake) ListPolicies(context.Context) ([]types.RunPolicy, error) {
	return f.policies, f.policiesErr
}
func (f *upgradeFake) ListGovernanceUnits(context.Context) ([]types.GovernanceUnit, error) {
	return f.units, nil
}
func (f *upgradeFake) UpgradeOrigin(_ context.Context, current string) (store.UpgradeOrigin, error) {
	f.versionReads++
	if current != version.Version {
		return store.UpgradeOrigin{}, nil
	}
	return f.origin, nil
}

// upgradeRows runs the two rows through upgradeChecks, as handleSetupStatus does.
func upgradeRows(t *testing.T, f *upgradeFake) map[string]SetupCheck {
	t.Helper()
	// model usage and run usage off: their default changes apply to every estate and would add an entry to every count here.
	s := &Server{cfg: Config{Store: f, ModelUsageOff: true, RunUsageOff: true}}
	out := map[string]SetupCheck{}
	for _, chk := range s.upgradeChecks(context.Background(), f.siteCfg) {
		out[chk.ID] = chk
	}
	return out
}

// The defaults row lists what applies here since the release this deployment ran before, and goes away
// when the operator sets the old behaviour back or the record says there is nothing to compare with.
func TestDefaultsChangedRow_FollowsTheConfiguration(t *testing.T) {
	registryBefore(t, "0.11.0-rc.13")
	// enforce, the default since 0.11.0-rc.8, would add its own entry to every count below.
	t.Setenv(envIdentityNarrowing, identityNarrowingAudit)
	f := &upgradeFake{
		runners:    []types.Runner{{State: types.RunnerClaimed}, {State: types.RunnerRevoked}},
		restricted: map[string]map[string]bool{},
		origin:     store.UpgradeOrigin{Recorded: true, Previous: "0.9.2"},
		siteCfg:    types.SiteConfig{InternalHosts: []types.InternalHost{{HostSuffix: "corp.internal"}}},
	}
	// No recording store on this test server: the runner-follows-the-organisation entry applies.
	chk, ok := upgradeRows(t, f)["defaults_changed"]
	if !ok || chk.Status != "info" || !strings.Contains(chk.Detail, "Since 0.9.2, 1 default changed") ||
		!strings.Contains(chk.Detail, "runner_recording_follows_org") || strings.Contains(chk.Detail, "internal_hosts_on_runners") {
		t.Fatalf("row = %+v, %v; want the one 0.9.3 entry that applies, and not 0.9.2's", chk, ok)
	}
	if !strings.Contains(chk.Fix, "WARDYN_RECORDING_STORE") {
		t.Errorf("fix = %q, want how to get the old behaviour", chk.Fix)
	}
	f.origin.Previous = "0.9.1"
	if chk := upgradeRows(t, f)["defaults_changed"]; !strings.Contains(chk.Detail, "internal_hosts_on_runners") {
		t.Errorf("since 0.9.1 the row = %q, want 0.9.2's internal_hosts entry", chk.Detail)
	}
	f.siteCfg.InternalHosts = nil
	if chk := upgradeRows(t, f)["defaults_changed"]; strings.Contains(chk.Detail, "internal_hosts_on_runners") {
		t.Errorf("with no internal_hosts the row = %q, want no internal_hosts entry", chk.Detail)
	}
	f.origin.Previous = "0.9.2"
	f.runners = []types.Runner{{State: types.RunnerRevoked}}
	if _, ok := upgradeRows(t, f)["defaults_changed"]; ok {
		t.Error("the row stayed with no claimed runner, where no 0.9.3 entry applies")
	}
	f.runners = []types.Runner{{State: types.RunnerClaimed}}
	f.origin = store.UpgradeOrigin{Recorded: true}
	if _, ok := upgradeRows(t, f)["defaults_changed"]; ok {
		t.Error("a fresh database showed the row")
	}
	f.origin = store.UpgradeOrigin{}
	if _, ok := upgradeRows(t, f)["defaults_changed"]; ok || f.versionReads == 0 {
		t.Errorf("a release with no record showed the row (or the record was never read: %d reads)", f.versionReads)
	}
}

// The self_host_runner_grant row: restricted, claimed runners, and no grant row naming the value. An
// allow or a deny naming it, no claimed runner, or no restriction each clear it.
func TestSelfHostRunnerGrantRow(t *testing.T) {
	f := &upgradeFake{
		runners:    []types.Runner{{State: types.RunnerClaimed}, {State: types.RunnerClaimed}, {State: types.RunnerUnclaimed}},
		restricted: map[string]map[string]bool{capFeature: {featureSelfHostRunner: true}},
		grants:     []types.CapabilityGrant{{SubjectType: types.CapabilitySubjectAll, Capability: capFeature, Value: capWildcard, Effect: types.CapabilityAllow}},
	}
	chk, ok := upgradeRows(t, f)["self_host_runner_grant"]
	if !ok || chk.Status != "warn" || chk.Blocking || !strings.Contains(chk.Detail, "cannot mint runner tokens") || !strings.Contains(chk.Detail, "2 claimed person-owned runners keep working") {
		t.Fatalf("row = %+v, %v; want a warn: restricted, two claimed person-owned runners, only a wildcard allow", chk, ok)
	}
	if !strings.Contains(chk.Fix, selfHostGrantBody) || !strings.Contains(chk.Fix, "/api/v1/permissions/explain") {
		t.Errorf("fix = %q, want the exact grant body and the explain door", chk.Fix)
	}
	for _, effect := range []types.CapabilityEffect{types.CapabilityAllow, types.CapabilityDeny} {
		g := f.grants
		f.grants = append(slices.Clone(g), types.CapabilityGrant{SubjectType: types.CapabilitySubjectGroup, Subject: "eng", Capability: capFeature, Value: featureSelfHostRunner, Effect: effect})
		if _, ok := upgradeRows(t, f)["self_host_runner_grant"]; ok {
			t.Errorf("a %s naming self_host_runner left the row", effect)
		}
		f.grants = g
	}
	f.runners = []types.Runner{{State: types.RunnerUnclaimed}}
	if _, ok := upgradeRows(t, f)["self_host_runner_grant"]; ok {
		t.Error("the row showed with no claimed runner")
	}
	f.runners = []types.Runner{{State: types.RunnerClaimed, OwnerKind: types.RunnerOwnerOrg}, {State: types.RunnerClaimed, OwnerKind: types.RunnerOwnerOrg}}
	if chk, ok := upgradeRows(t, f)["self_host_runner_grant"]; ok {
		t.Errorf("an estate whose only claimed runners are the organisation's got the grant row: %+v", chk)
	}
	f.runners = []types.Runner{{State: types.RunnerClaimed}}
	f.restricted = map[string]map[string]bool{}
	if _, ok := upgradeRows(t, f)["self_host_runner_grant"]; ok {
		t.Error("the row showed with the value not restricted")
	}
}

// upgradeStatusFake adds the reads GET /setup/status makes of every store (setupCheckIdsStore's set).
type upgradeStatusFake struct{ *upgradeFake }

func (f upgradeStatusFake) GetSiteConfig(context.Context) (types.SiteConfig, error) {
	return f.siteCfg, nil
}
func (f upgradeStatusFake) ListRuns(context.Context) ([]types.AgentRun, error) { return nil, nil }
func (f upgradeStatusFake) GetCredentialDeliveryPolicy(context.Context) (types.CredentialDeliveryPolicyDoc, error) {
	return types.CredentialDeliveryPolicyDoc{Policy: json.RawMessage(`{"classes":{}}`)}, nil
}

// Both rows reach an operator's GET /setup/status, which `wardyn setup status` and the console's setup
// review print, and leave it when the configuration no longer calls for them.
func TestSetupStatus_ShowsTheUpgradeRows(t *testing.T) {
	registryBefore(t, "0.11.0-rc.13")
	// Under enforce, the default, its entry applies with no claimed runner and the row would stay.
	t.Setenv(envIdentityNarrowing, identityNarrowingAudit)
	f := &upgradeFake{
		runners:    []types.Runner{{State: types.RunnerClaimed}},
		restricted: map[string]map[string]bool{capFeature: {featureSelfHostRunner: true}},
		origin:     store.UpgradeOrigin{Recorded: true, Previous: "0.9.2"},
	}
	ids := func() []string {
		return setupCheckIds(t, New(Config{AdminToken: adminToken, Store: upgradeStatusFake{f}, ModelUsageOff: true, RunUsageOff: true}))
	}
	if got := ids(); !slices.Contains(got, "self_host_runner_grant") || !slices.Contains(got, "defaults_changed") {
		t.Fatalf("setup status ids = %v, want self_host_runner_grant and defaults_changed", got)
	}
	f.runners = nil
	if got := ids(); slices.Contains(got, "self_host_runner_grant") || slices.Contains(got, "defaults_changed") {
		t.Fatalf("with no claimed runner, setup status ids = %v, want neither upgrade row", got)
	}
}

// A registry entry carries the first release that shipped it, a candidate included: the recording
// defaults shipped in 0.9.3-rc.2, so an estate on rc.2 is not told again at rc.3 or at 0.9.3, and one
// coming from 0.9.2 is told both.
func TestDefaultChanges_CandidateLabels(t *testing.T) {
	registryBefore(t, "0.11.0-rc.13")
	storeOn := upgradeEstate{ClaimedPersonal: 1, RecordingStoreOn: true, JavaTrustOff: true} // the Java trust entry applies unless switched off
	storeOff := upgradeEstate{ClaimedPersonal: 1, JavaTrustOff: true}
	shown := func(prev, current string) (out []string) {
		p, ok := previousRelease(store.UpgradeOrigin{Recorded: true, Previous: prev}, current)
		if !ok {
			t.Fatalf("previousRelease(%s, %s) found no previous release", prev, current)
		}
		for _, e := range []upgradeEstate{storeOn, storeOff} {
			for _, d := range changedDefaults(defaultChanges, p, e) {
				out = append(out, d.Name)
			}
		}
		return out
	}
	for _, c := range []struct {
		prev, current string
		want          []string
	}{
		{"0.9.3-rc.2", "0.9.3-rc.3", nil},
		{"0.9.3-rc.2", "0.9.3", nil},
		{"0.9.2", "0.9.3", []string{"recording_preferred", "runner_recording_follows_org"}},
	} {
		if got := shown(c.prev, c.current); !slices.Equal(got, c.want) {
			t.Errorf("%s -> %s: %v, want %v", c.prev, c.current, got, c.want)
		}
	}
}

// Organisation runners (0.9.3) count toward no entry before 0.11.0, nor toward the grant row: no
// earlier default reached them.
func TestDefaultChanges_OrganisationRunnersCountForNothing(t *testing.T) {
	f := &upgradeFake{
		runners:    []types.Runner{{State: types.RunnerClaimed, OwnerKind: types.RunnerOwnerOrg}},
		restricted: map[string]map[string]bool{capFeature: {featureSelfHostRunner: true}},
		origin:     store.UpgradeOrigin{Recorded: true, Previous: "0.9.1"},
		siteCfg:    types.SiteConfig{InternalHosts: []types.InternalHost{{HostSuffix: "corp.internal"}}},
	}
	if rows := upgradeRows(t, f); rows["self_host_runner_grant"].ID != "" || strings.Contains(rows["defaults_changed"].Detail, "internal_hosts_on_runners") ||
		strings.Contains(rows["defaults_changed"].Detail, "recording") {
		t.Fatalf("organisation runners reached an entry or the grant row: %+v", rows)
	}
	f.runners = append(f.runners, types.Runner{State: types.RunnerClaimed, OwnerKind: types.RunnerOwnerPerson})
	if rows := upgradeRows(t, f); rows["self_host_runner_grant"].ID == "" || !strings.Contains(rows["defaults_changed"].Detail, "internal_hosts_on_runners") {
		t.Fatalf("a person's runner beside them did not: %+v", rows)
	}
}

// 0.9.1 -> 0.9.3 by -migrate-only: the record keeps the 0.9.1 tip (0179), which places as 0.9.1, so
// 0.9.2's internal_hosts entry is kept; cmd/wardynd's TestMigrateOnly_RecordsTheReleaseBeforeTheBoot
// pins that the record holds 0179.
func TestDefaultChanges_FromTheOneNineOneTipKeepsTheOneNineTwoEntry(t *testing.T) {
	prev, ok := previousRelease(store.UpgradeOrigin{Recorded: true, PriorMigration: "0179_runner_arch.sql", LastRunRelease: "0.9.1"}, "0.9.3")
	e := upgradeEstate{ClaimedPersonal: 1, Site: types.SiteConfig{InternalHosts: []types.InternalHost{{HostSuffix: "corp.internal"}}}}
	var names []string
	for _, d := range changedDefaults(defaultChanges, prev, e) {
		names = append(names, d.Name)
	}
	if !ok || prev != "0.9.1" || !slices.Contains(names, "internal_hosts_on_runners") {
		t.Fatalf("previous = %q, %v; entries %v; want 0.9.1 and the internal_hosts entry", prev, ok, names)
	}
}

// rowDetail is the defaults_changed row's detail on a server with cfg (cfg.Store set), "" without the row.
func rowDetail(t *testing.T, cfg Config, site types.SiteConfig) string {
	t.Helper()
	s := &Server{cfg: cfg}
	for _, chk := range s.upgradeChecks(context.Background(), site) {
		if chk.ID == "defaults_changed" {
			return chk.Detail
		}
	}
	return ""
}

// rowShows reports whether detail lists the entry name ("<release> <name>: <changed>").
func rowShows(detail, name string) bool { return strings.Contains(detail, " "+name+": ") }

// Each placeholder switch reaches the row on its own, and the runner one needs a claimed registered
// runner of either owner kind: an organisation's runner takes local placement as a person's does.
func TestDefaultsChangedRow_SecretPlaceholderSwitches(t *testing.T) {
	org := types.Runner{State: types.RunnerClaimed, OwnerKind: types.RunnerOwnerOrg}
	person := types.Runner{State: types.RunnerClaimed, OwnerKind: types.RunnerOwnerPerson}
	for _, c := range []struct {
		name          string
		cfg           Config
		runners       []types.Runner
		want, notWant []string
	}{
		{"env only", Config{EnvSecretPlaceholders: true}, nil, []string{"secret_placeholders"}, []string{"runner_secret_placeholders"}},
		{"file only", Config{FileSecretPlaceholders: true}, nil, []string{"secret_placeholders"}, []string{"runner_secret_placeholders"}},
		{"runner switch, no claimed runner", Config{RunnerSecretPlaceholders: true}, []types.Runner{{State: types.RunnerUnclaimed, OwnerKind: types.RunnerOwnerOrg}},
			nil, []string{"secret_placeholders", "runner_secret_placeholders"}},
		{"runner switch, organisation runner only", Config{RunnerSecretPlaceholders: true}, []types.Runner{org},
			[]string{"runner_secret_placeholders"}, []string{"secret_placeholders"}},
		{"runner switch, a person's runner", Config{RunnerSecretPlaceholders: true}, []types.Runner{person},
			[]string{"runner_secret_placeholders"}, []string{"secret_placeholders"}},
		{"runner switch off, organisation runner", Config{EnvSecretPlaceholders: true}, []types.Runner{org},
			[]string{"secret_placeholders"}, []string{"runner_secret_placeholders"}},
	} {
		f := &upgradeFake{runners: c.runners, restricted: map[string]map[string]bool{}, origin: store.UpgradeOrigin{Recorded: true, Previous: "0.11.0-rc.9"}}
		c.cfg.Store = f
		detail := rowDetail(t, c.cfg, types.SiteConfig{})
		for _, n := range c.want {
			if !rowShows(detail, n) {
				t.Errorf("%s: row %q, want %s", c.name, detail, n)
			}
		}
		for _, n := range c.notWant {
			if rowShows(detail, n) {
				t.Errorf("%s: row %q, want no %s", c.name, detail, n)
			}
		}
	}
}

// The recorded-output entry reaches a deployment through a claimed runner whose last caps say it ends its sandbox unkept
// (a Kubernetes substrate), counted by upgradeEstate from the runner's own caps, in the registry's own words; a claimed
// runner this server holds no caps for (offline, or on another replica) may be one, so it is shown under the conditional
// note instead; a claimed runner that keeps its sandbox and a revoked one that ends unkept count for nothing.
func TestDefaultsChangedRow_RecordedOutputReachesAClaimedKubernetesRunner(t *testing.T) {
	kube, plain, revoked, silent := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	var registryText string
	for _, d := range defaultChanges {
		if d.Name == "k8s_recorded_output_stdout" {
			registryText = d.Changed
		}
	}
	for _, c := range []struct {
		name    string
		runners []types.Runner
		want    bool
		note    bool // shown under k8sUnreportedRunnerNote rather than as the known case
	}{
		{"a claimed runner that ends unkept", []types.Runner{{ID: kube, State: types.RunnerClaimed}}, true, false},
		{"beside others that do not", []types.Runner{{ID: plain, State: types.RunnerClaimed}, {ID: kube, State: types.RunnerClaimed}}, true, false},
		{"beside one with no caps held", []types.Runner{{ID: silent, State: types.RunnerClaimed}, {ID: kube, State: types.RunnerClaimed}}, true, false},
		{"only a runner that keeps its sandbox", []types.Runner{{ID: plain, State: types.RunnerClaimed}}, false, false},
		{"only a revoked runner that ends unkept", []types.Runner{{ID: revoked, State: types.RunnerRevoked}}, false, false},
		{"only a runner with no caps held", []types.Runner{{ID: silent, State: types.RunnerClaimed}}, true, true},
	} {
		f := &upgradeFake{
			runners:    c.runners,
			restricted: map[string]map[string]bool{},
			origin:     store.UpgradeOrigin{Recorded: true, Previous: "0.11.0-rc.11"},
		}
		s := &Server{cfg: Config{Store: f, RecordingStore: fsRecordingStore(t)}}
		seedRunnerCaps(t, s, kube, runnerwire.Caps{EndsUnkept: true})
		seedRunnerCaps(t, s, plain, runnerwire.Caps{MachineName: "build-mac"})
		seedRunnerCaps(t, s, revoked, runnerwire.Caps{EndsUnkept: true})
		var detail string
		for _, chk := range s.upgradeChecks(context.Background(), types.SiteConfig{}) {
			if chk.ID == "defaults_changed" {
				detail = chk.Detail
			}
		}
		if got := rowShows(detail, "k8s_recorded_output_stdout"); got != c.want {
			t.Errorf("%s: k8s_recorded_output_stdout shown = %v, want %v (row %q)", c.name, got, c.want, detail)
		}
		if !c.want {
			continue
		}
		known := "k8s_recorded_output_stdout: " + registryText
		conditional := "k8s_recorded_output_stdout: " + k8sUnreportedRunnerNote + " " + registryText
		if c.note && !strings.Contains(detail, conditional) {
			t.Errorf("%s: row %q, want the entry under the conditional note", c.name, detail)
		}
		if !c.note && (!strings.Contains(detail, known) || strings.Contains(detail, k8sUnreportedRunnerNote)) {
			t.Errorf("%s: row %q, want the entry in the registry's own words", c.name, detail)
		}
	}
}

// A claimed runner this server holds no caps for is shown the recorded-output entry under the conditional note only where
// recording is on, and the registry's own text is left as it was.
func TestDefaultChanges_RecordedOutputUnreportedRunnerIsConditional(t *testing.T) {
	var registryText string
	for _, d := range defaultChanges {
		if d.Name == "k8s_recorded_output_stdout" {
			registryText = d.Changed
		}
	}
	for name, c := range map[string]struct {
		e    upgradeEstate
		want string // the entry's Changed, "" for not shown
	}{
		"an unreported runner and recording": {upgradeEstate{UnreportedRunners: 1, ClaimedRunners: 1, RecordingStoreOn: true},
			k8sUnreportedRunnerNote + " " + registryText},
		"an unreported runner, recording off": {upgradeEstate{UnreportedRunners: 1, ClaimedRunners: 1}, ""},
		"an unreported runner beside a Kubernetes one": {upgradeEstate{UnreportedRunners: 1, K8sRunners: 1, ClaimedRunners: 2, RecordingStoreOn: true},
			registryText},
		"the server's executor and an unreported runner": {upgradeEstate{UnreportedRunners: 1, K8sExecutor: true, ClaimedRunners: 1, RecordingStoreOn: true},
			registryText},
	} {
		got := ""
		for _, d := range changedDefaults(defaultChanges, "0.11.0-rc.11", c.e) {
			if d.Name == "k8s_recorded_output_stdout" {
				got = d.Changed
			}
		}
		if got != c.want {
			t.Errorf("%s: entry text = %q, want %q", name, got, c.want)
		}
	}
	for _, d := range defaultChanges {
		if d.Name == "k8s_recorded_output_stdout" && d.Changed != registryText {
			t.Fatalf("the registry's text changed to %q", d.Changed)
		}
	}
}

// The relayed-prefix entry reaches a deployment only where the UI gateway is on: a listen address, a session key of at least
// 32 bytes and a store, as uiGatewayEnabled reads them.
func TestDefaultsChangedRow_UIForwardedPrefixFollowsTheGateway(t *testing.T) {
	key := make([]byte, 32)
	for _, c := range []struct {
		name string
		cfg  Config
		want bool
	}{
		{"gateway on", Config{UIListenAddr: ":8081", UISessionKey: key}, true},
		{"no listen address", Config{UISessionKey: key}, false},
		{"session key too short", Config{UIListenAddr: ":8081", UISessionKey: key[:31]}, false},
		{"gateway unset", Config{}, false},
	} {
		f := &upgradeFake{restricted: map[string]map[string]bool{}, origin: store.UpgradeOrigin{Recorded: true, Previous: "0.11.0-rc.10"}}
		c.cfg.Store = f
		if got := rowShows(rowDetail(t, c.cfg, types.SiteConfig{}), "ui_forwarded_prefix"); got != c.want {
			t.Errorf("%s: ui_forwarded_prefix shown = %v, want %v", c.name, got, c.want)
		}
	}
}

// upgradeExecutor is a server substrate named as configuredExecutors reads it.
type upgradeExecutor struct {
	runner.Runner
	name string
}

func (x upgradeExecutor) Name() string { return x.name }

// The run Service entry reads WARDYN_K8S_RUN_SERVICE only where the server's own executor is k8s.
func TestDefaultsChangedRow_K8sRunServiceFollowsTheExecutor(t *testing.T) {
	// enforce, the default since 0.11.0-rc.8, would add its own entry since rc.3.
	t.Setenv(envIdentityNarrowing, identityNarrowingAudit)
	for _, c := range []struct {
		name, executor, env string
		want                bool
	}{
		{"k8s, unset", "k8s", "", true},
		{"k8s, on", "k8s", "true", true},
		{"k8s, off", "k8s", "off", false},
		{"docker, on", "docker", "true", false},
		{"no executor, on", "", "true", false},
	} {
		t.Setenv("WARDYN_K8S_RUN_SERVICE", c.env)
		f := &upgradeFake{restricted: map[string]map[string]bool{}, origin: store.UpgradeOrigin{Recorded: true, Previous: "0.11.0-rc.3"}}
		cfg := Config{Store: f}
		if c.executor != "" {
			cfg.Runner = upgradeExecutor{name: c.executor}
		}
		if got := rowShows(rowDetail(t, cfg, types.SiteConfig{}), "k8s_run_service"); got != c.want {
			t.Errorf("%s: k8s_run_service shown = %v, want %v", c.name, got, c.want)
		}
	}
}

// upgradeComponentsFake adds component rows; it returns every row whatever owner is asked for, and
// records the owners asked for.
type upgradeComponentsFake struct {
	*upgradeFake
	store.ComponentStore
	rows   []types.Component
	owners []string
}

func (f *upgradeComponentsFake) ListComponents(_ context.Context, owner string) ([]types.Component, error) {
	f.owners = append(f.owners, owner)
	return f.rows, nil
}

// The AWS entry shows only where dispatch would re-sign a lane: an organisation AWS CLI row on its
// own hosts, or a bedrock_sso provider on its hosts with a gateway's signing host in its place. A
// lane that keeps its old path, a person's row, or a switch that is off leaves it out.
func TestDefaultsChangedRow_AWSLanesDispatchWouldReSign(t *testing.T) {
	on := Config{AWSSigV4AtProxy: true, AWSSSOProxyInject: true}
	awsRow := func(owner string, hosts ...string) types.Component {
		return types.Component{ID: uuid.New(), Owner: owner, Name: "aws", Definition: types.ComponentDefinition{Hosts: hosts,
			CLI: &types.ComponentCLI{Kind: types.CLIKindAWS, AWS: &types.CLIAWS{StartURL: "https://example.awsapps.com/start", SSORegion: "us-east-1",
				AccountID: "123456789012", RoleName: "Dev", Region: "us-east-1"}}}}
	}
	plain := types.Component{ID: uuid.New(), Name: "api", Definition: types.ComponentDefinition{Hosts: []string{"sts.amazonaws.com"}}}
	site := func(ps ...types.ModelProvider) types.SiteConfig {
		return types.SiteConfig{ModelProviders: &types.ModelProviders{Providers: ps}}
	}
	gwNoIdentity := ssoGatewayProvider()
	gwNoIdentity.GatewayIdentity = nil
	disabled := awsSSOTestProvider()
	disabled.Disabled = true
	for _, c := range []struct {
		name  string
		cfg   Config
		rows  []types.Component
		site  types.SiteConfig
		want  bool
		reads int
	}{
		{"organisation AWS CLI row", on, []types.Component{awsRow("", "sts.amazonaws.com", "s3.us-east-1.amazonaws.com")}, types.SiteConfig{}, true, 1},
		{"organisation row with no host", on, []types.Component{awsRow("")}, types.SiteConfig{}, false, 1},
		{"organisation row on another port", on, []types.Component{awsRow("", "s3.us-east-1.amazonaws.com:8443")}, types.SiteConfig{}, false, 1},
		{"organisation row on a host the proxy cannot sign", on, []types.Component{awsRow("", "sts.amazonaws.com", "api.example.com")}, types.SiteConfig{}, false, 1},
		{"a person's AWS CLI row", on, []types.Component{awsRow("alice", "sts.amazonaws.com")}, types.SiteConfig{}, false, 1},
		{"an organisation row with no AWS CLI", on, []types.Component{plain}, types.SiteConfig{}, false, 1},
		{"re-signing off", Config{AWSSSOProxyInject: true}, []types.Component{awsRow("", "sts.amazonaws.com")}, site(awsSSOTestProvider()), false, 0},
		{"session in the sandbox", Config{AWSSigV4AtProxy: true}, []types.Component{awsRow("", "sts.amazonaws.com")}, site(awsSSOTestProvider()), false, 0},
		{"test endpoint", Config{AWSSigV4AtProxy: true, AWSSSOProxyInject: true, AWSSSOEndpointOverride: "http://fake:8090"},
			[]types.Component{awsRow("", "sts.amazonaws.com")}, site(awsSSOTestProvider()), false, 0},
		{"bedrock_sso provider", on, nil, site(awsSSOTestProvider()), true, 1},
		{"bedrock_sso provider disabled", on, nil, site(disabled), false, 1},
		{"bedrock_sso through a signing gateway", on, nil, site(ssoGatewayProvider()), true, 1},
		{"bedrock_sso through a gateway with no identity", on, nil, site(gwNoIdentity), false, 1},
	} {
		f := &upgradeComponentsFake{upgradeFake: &upgradeFake{restricted: map[string]map[string]bool{},
			origin: store.UpgradeOrigin{Recorded: true, Previous: "0.11.0-rc.9"}}, rows: c.rows}
		c.cfg.Store = f
		if got := rowShows(rowDetail(t, c.cfg, c.site), "aws_sigv4_at_proxy"); got != c.want {
			t.Errorf("%s: aws_sigv4_at_proxy shown = %v, want %v", c.name, got, c.want)
		}
		if len(f.owners) != c.reads+1 || slices.ContainsFunc(f.owners, func(o string) bool { return o != "" }) {
			t.Errorf("%s: component reads for owners %q, want %d of the organisation's, and one more for the tool-variable entry", c.name, f.owners, c.reads)
		}
	}
}

// extraHeadersSite is a site with one custom_endpoint provider at https://gw.corp.example carrying headers.
func extraHeadersSite(headers []types.ProviderHeader) types.SiteConfig {
	return types.SiteConfig{ModelProviders: &types.ModelProviders{Providers: []types.ModelProvider{{
		ID: "gw", Kind: types.ModelProviderCustomEndpoint, BaseURL: "https://gw.corp.example", ExtraHeaders: headers,
	}}}}
}

// TestUpgradeEstate_JavaTrustOff: the estate reads WARDYN_SANDBOX_JAVA_TRUST from the server's configuration.
func TestUpgradeEstate_JavaTrustOff(t *testing.T) {
	f := &upgradeFake{restricted: map[string]map[string]bool{}, runners: []types.Runner{{State: types.RunnerClaimed}}}
	for _, on := range []bool{true, false} {
		s := &Server{cfg: Config{Store: f, SandboxJavaTrust: on}}
		e, ok := s.upgradeEstate(context.Background(), types.SiteConfig{})
		if !ok || e.JavaTrustOff == on {
			t.Errorf("SandboxJavaTrust=%v: JavaTrustOff=%v ok=%v", on, e.JavaTrustOff, ok)
		}
	}
}

// TestUpgradeEstate_SecretPatternsAndReviewPaths: the estate reads the default policy, the stored policies and the governance
// units for the secret-pattern entry and the restrictions for the review-path entry, and a failed policy or restriction
// read leaves both rows out. A unit's review paths do not count: a revive does not re-seal a unit's walls.
func TestUpgradeEstate_SecretPatternsAndReviewPaths(t *testing.T) {
	li := func(mode string) *types.LLMInspectionSpec {
		return &types.LLMInspectionSpec{Mode: mode, DetectSecretPatterns: true}
	}
	paths := []string{"deploy/**"}
	hold := types.HoldUnattendedHold
	for _, c := range []struct {
		name            string
		def             types.RunPolicySpec
		policies        []types.RunPolicy
		units           []types.GovernanceUnit
		restrictions    []types.Restriction
		patterns, paths bool
	}{
		{name: "nothing stored"},
		{name: "a block-mode policy", policies: []types.RunPolicy{{Spec: types.RunPolicySpec{LLMInspection: li("block")}}}, patterns: true},
		{name: "an off policy", policies: []types.RunPolicy{{Spec: types.RunPolicySpec{LLMInspection: li(" OFF ")}}}},
		{name: "the default policy", def: types.RunPolicySpec{LLMInspection: li("alert")}, patterns: true},
		{name: "a unit ceiling", units: []types.GovernanceUnit{{Ceiling: types.RunPolicySpec{LLMInspection: li("alert"),
			PushRules: &types.PushRulesSpec{RequireReviewPaths: paths}}}}, patterns: true},
		{name: "a unit ceiling that holds", units: []types.GovernanceUnit{{Ceiling: types.RunPolicySpec{
			PushRules: &types.PushRulesSpec{RequireReviewPaths: paths, HoldUnattended: hold}}}}},
		{name: "a unit overlay", units: []types.GovernanceUnit{{Overlay: &types.CeilingOverlay{LLMInspection: li("block"),
			PushRules: &types.PushRulesOverlay{RequireReviewPaths: &paths}}}}, patterns: true},
		{name: "a unit overlay that holds", units: []types.GovernanceUnit{{Overlay: &types.CeilingOverlay{
			PushRules: &types.PushRulesOverlay{RequireReviewPaths: &paths, HoldUnattended: &hold}}}}},
		{name: "a restriction", restrictions: []types.Restriction{{Spec: types.RestrictionSpec{
			PushRules: &types.PushRulesOverlay{RequireReviewPaths: &paths}}}}, paths: true},
		{name: "a restriction that holds", restrictions: []types.Restriction{{Spec: types.RestrictionSpec{
			PushRules: &types.PushRulesOverlay{RequireReviewPaths: &paths, HoldUnattended: &hold}}}}},
	} {
		f := &upgradeRestrictionsFake{upgradeFake: &upgradeFake{restricted: map[string]map[string]bool{}, policies: c.policies,
			units: c.units}, restrictions: c.restrictions}
		s := &Server{cfg: Config{Store: f, DefaultPolicy: c.def}}
		e, ok := s.upgradeEstate(context.Background(), types.SiteConfig{})
		if !ok || e.SecretPatternPolicies != c.patterns || e.UnheldReviewPaths != c.paths {
			t.Errorf("%s: SecretPatternPolicies=%v UnheldReviewPaths=%v ok=%v, want %v %v", c.name, e.SecretPatternPolicies,
				e.UnheldReviewPaths, ok, c.patterns, c.paths)
		}
	}
	f := &upgradeFake{restricted: map[string]map[string]bool{}, policiesErr: errors.New("boom")}
	if _, ok := (&Server{cfg: Config{Store: f}}).upgradeEstate(context.Background(), types.SiteConfig{}); ok {
		t.Error("a failed policy read still gave an estate")
	}
	rf := &upgradeRestrictionsFake{upgradeFake: &upgradeFake{restricted: map[string]map[string]bool{}}, err: errors.New("boom")}
	if _, ok := (&Server{cfg: Config{Store: rf}}).upgradeEstate(context.Background(), types.SiteConfig{}); ok {
		t.Error("a failed restriction read still gave an estate")
	}
}

// upgradeRestrictionsFake adds the restrictions to upgradeFake.
type upgradeRestrictionsFake struct {
	*upgradeFake
	store.RestrictionStore
	restrictions []types.Restriction
	err          error
}

func (f *upgradeRestrictionsFake) ListRestrictions(context.Context) ([]types.Restriction, error) {
	return f.restrictions, f.err
}

// TestUpgradeEstate_SSHGatewayOn: the gateway counts only with both a listen address and a host key.
func TestUpgradeEstate_SSHGatewayOn(t *testing.T) {
	key := ed25519.NewKeyFromSeed(make([]byte, ed25519.SeedSize))
	for _, c := range []struct {
		addr string
		key  ed25519.PrivateKey
		want bool
	}{{":2222", key, true}, {":2222", nil, false}, {"", key, false}} {
		f := &upgradeFake{restricted: map[string]map[string]bool{}}
		s := &Server{cfg: Config{Store: f, SSHListenAddr: c.addr, SSHHostKey: c.key, SSHTickets: true}}
		if e, ok := s.upgradeEstate(context.Background(), types.SiteConfig{}); !ok || e.SSHGatewayOn != c.want {
			t.Errorf("addr %q, key %v: SSHGatewayOn=%v ok=%v, want %v", c.addr, c.key != nil, e.SSHGatewayOn, ok, c.want)
		}
	}
}

// The 0.11.2 entries read their own estate fields: a runner that reports a VM offer, an organisation component's tool variables,
// the SSH ticket switch and the expiry warning switch.
func TestUpgradeEstate_ElevenTwoFields(t *testing.T) {
	mac, linux, plain, silent := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	comp := func(owner string, cfg map[string]string) types.Component {
		return types.Component{ID: uuid.New(), Owner: owner, Name: "c", Definition: types.ComponentDefinition{Hosts: []string{"a.example"}, Config: cfg}}
	}
	for _, c := range []struct {
		name    string
		rows    []types.Component
		days    int
		wantEnv bool
		warn    bool
	}{
		{"organisation GOCACHE", []types.Component{comp("", map[string]string{"GOCACHE": "/x"})}, 14, true, true},
		{"organisation MAVEN_OPTS", []types.Component{comp("", map[string]string{"MAVEN_OPTS": "-Xmx1g"})}, 0, true, false},
		{"a person's GOCACHE", []types.Component{comp("alice", map[string]string{"GOCACHE": "/x"})}, 30, false, true},
		{"an organisation's other variable", []types.Component{comp("", map[string]string{"FOO": "1"})}, 1, false, true},
		{"no component", nil, 14, false, true},
	} {
		f := &upgradeComponentsFake{upgradeFake: &upgradeFake{restricted: map[string]map[string]bool{},
			runners: []types.Runner{{ID: mac, State: types.RunnerClaimed}, {ID: linux, State: types.RunnerClaimed},
				{ID: plain, State: types.RunnerClaimed}, {ID: silent, State: types.RunnerClaimed}, {ID: uuid.New(), State: types.RunnerRevoked}}}, rows: c.rows}
		s := &Server{cfg: Config{Store: f, SSHTickets: true, IgnoreVMBoundary: true, ServiceTokenWarnDays: c.days}}
		seedRunnerCaps(t, s, mac, runnerwire.Caps{MacOSVM: &runnerwire.MacVMCaps{}})
		seedRunnerCaps(t, s, linux, runnerwire.Caps{LinuxVM: &runnerwire.VMCaps{}})
		seedRunnerCaps(t, s, plain, runnerwire.Caps{})
		e, ok := s.upgradeEstate(context.Background(), types.SiteConfig{})
		if !ok || e.ToolEnvComponent != c.wantEnv || e.ServiceTokenWarn != c.warn || e.VMRunners != 2 || e.UnreportedRunners != 1 ||
			!e.SSHTickets || !e.IgnoreVMBoundary {
			t.Errorf("%s: ok=%v ToolEnvComponent=%v ServiceTokenWarn=%v VMRunners=%d UnreportedRunners=%d SSHTickets=%v IgnoreVMBoundary=%v",
				c.name, ok, e.ToolEnvComponent, e.ServiceTokenWarn, e.VMRunners, e.UnreportedRunners, e.SSHTickets, e.IgnoreVMBoundary)
		}
	}
}

// From 0.11.0-rc.13 on, the registry and the CHANGELOG move together: every entry names a release whose section, in
// CHANGELOG.md or in docs/releases once its minor line moves there, has a "Defaults changed by this upgrade" part, or whose
// candidate a later section's part stamps on an item, and
// no release keeps fewer entries than were mapped from that part.
func TestDefaultChanges_MatchTheChangelog(t *testing.T) {
	const from = "0.11.0-rc.13"
	moved, err := filepath.Glob(filepath.Join("..", "..", "docs", "releases", "*.md"))
	if err != nil {
		t.Fatal(err)
	}
	// release -> a non-empty Defaults-changed part is its own, or an item of a later section's part is stamped "(<release>)",
	// as the final release's part stamps the candidates that first shipped each change.
	defaultsPart := map[string]bool{}
	stamp := regexp.MustCompile(`\((0\.\d+\.\d+(?:-rc\.\d+)?)\)`)
	for _, name := range append([]string{filepath.Join("..", "..", "CHANGELOG.md")}, moved...) {
		raw, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		for _, section := range strings.Split(string(raw), "\n## [")[1:] {
			release, body, _ := strings.Cut(section, "]")
			_, part, found := strings.Cut(body, "\n### Defaults changed by this upgrade\n")
			part, _, _ = strings.Cut(part, "\n### ")
			if !found || strings.TrimSpace(part) == "" {
				continue
			}
			defaultsPart[release] = true
			for _, m := range stamp.FindAllStringSubmatch(part, -1) {
				defaultsPart[m[1]] = true
			}
		}
	}
	count := map[string]int{}
	for _, d := range defaultChanges {
		if releaseNewer(from, d.Release) {
			continue
		}
		count[d.Release]++
		if has, ok := defaultsPart[d.Release]; !has {
			t.Errorf("%s names %s, which has no Defaults changed by this upgrade part of its own (section missing: %v) and no item stamped with it",
				d.Name, d.Release, !ok)
		}
	}
	for release, mapped := range map[string]int{"0.11.0-rc.13": 7, "0.11.0-rc.14": 1, "0.11.1": 1, "0.11.2-rc.1": 4, "0.11.2-rc.2": 2, "0.12.0-rc.1": 4} {
		if count[release] < mapped {
			t.Errorf("%s has %d registry entries, want at least the %d mapped from its CHANGELOG section", release, count[release], mapped)
		}
	}
}
