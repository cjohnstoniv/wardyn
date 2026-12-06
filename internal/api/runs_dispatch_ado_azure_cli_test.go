// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"cmp"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/adoscope"
	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/remote"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const (
	adoCLIReleaseImage = "ghcr.io/cjohnstoniv/wardyn-proxy:0.11.0-rc.12"
	adoCLIEntraHost    = "login.microsoftonline.com"
)

// adoCLICacheTargets is the scopes of the access tokens in the staged ~/.azure token cache, sorted.
func adoCLICacheTargets(t *testing.T, env map[string]string) []string {
	t.Helper()
	var cache struct {
		AccessToken map[string]map[string]string
	}
	if err := json.Unmarshal([]byte(azCLIFiles(t, env)[".azure/msal_token_cache.json"]), &cache); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, tok := range cache.AccessToken {
		out = append(out, tok["target"])
	}
	slices.Sort(out)
	return out
}

// adoCLIProfileNames is the names of the staged profile's entries.
func adoCLIProfileNames(t *testing.T, env map[string]string) []string {
	t.Helper()
	var profile struct {
		Subscriptions []struct{ Name string }
	}
	if err := json.Unmarshal([]byte(azCLIFiles(t, env)[".azure/azureProfile.json"]), &profile); err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, s := range profile.Subscriptions {
		out = append(out, s.Name)
	}
	return out
}

// adoCLIConnectRunner gives srv a connected runner whose last caps name settings.
func adoCLIConnectRunner(t *testing.T, srv *Server, settings []string) *uuid.UUID {
	t.Helper()
	id := uuid.New()
	data, err := json.Marshal(runnerwire.Caps{ProxySettings: settings, ProxyFence: true, Version: "test"})
	if err != nil {
		t.Fatal(err)
	}
	sub := remote.New(id.String(), &capsTransport{online: true}, remote.Options{})
	sub.HandleEvent(runnerwire.Event{Kind: runnerwire.EventCaps, Data: data})
	srv.runnerStreams.subsMu.Lock()
	defer srv.runnerStreams.subsMu.Unlock()
	if srv.runnerStreams.subs == nil {
		srv.runnerStreams.subs = map[uuid.UUID]runnerEndpoint{}
	}
	srv.runnerStreams.subs[id] = runnerEndpoint{sub: sub, link: &remote.Link{}}
	return &id
}

func TestAzureCLIFiles_TenantLevelAccount(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	type profileFile struct {
		Subscriptions []map[string]any `json:"subscriptions"`
	}
	type cacheFile struct {
		Account      map[string]map[string]string `json:"Account"`
		AccessToken  map[string]map[string]string `json:"AccessToken"`
		IdToken      map[string]any               `json:"IdToken"`
		RefreshToken map[string]any               `json:"RefreshToken"`
		AppMetadata  map[string]any               `json:"AppMetadata"`
	}
	read := func(files map[string]string) (profileFile, cacheFile) {
		t.Helper()
		var p profileFile
		var c cacheFile
		if err := json.Unmarshal([]byte(files[".azure/azureProfile.json"]), &p); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(files[".azure/msal_token_cache.json"]), &c); err != nil {
			t.Fatal(err)
		}
		return p, c
	}

	files := azureCLIFiles(adoTestTenant, nil, []string{adoAzureCLIScope}, now)
	if len(files) != 2 {
		t.Fatalf("files = %d, want the profile and the cache", len(files))
	}
	p, c := read(files)
	if len(p.Subscriptions) != 1 {
		t.Fatalf("profile entries = %+v, want one", p.Subscriptions)
	}
	e := p.Subscriptions[0]
	if e["id"] != adoTestTenant || e["tenantId"] != adoTestTenant || e["name"] != azureCLITenantLevelName || e["isDefault"] != true {
		t.Errorf("profile entry = %+v, want the tenant-level account of %s, default", e, adoTestTenant)
	}
	key := strings.ToLower(azureCLIAccountID + "." + adoTestTenant + "-" + proxy.AzureLoginHost + "-accesstoken-" + azureCLIClientID + "-" + adoTestTenant + "-" + adoAzureCLIScope)
	tok, ok := c.AccessToken[key]
	if len(c.Account) != 1 || len(c.AccessToken) != 1 || !ok {
		t.Fatalf("cache accounts %d, access tokens %v; want one of each under %q", len(c.Account), c.AccessToken, key)
	}
	if tok["secret"] != azureCLITokenSentinel || tok["target"] != adoAzureCLIScope || tok["expires_on"] != azureCLICacheExpiry {
		t.Errorf("access token = %+v, want the sentinel for %s expiring %s", tok, adoAzureCLIScope, azureCLICacheExpiry)
	}
	if _, has := tok["refresh_on"]; has {
		t.Error("the access token carries refresh_on, which makes the library renew")
	}
	if len(c.RefreshToken) != 0 || len(c.IdToken) != 0 {
		t.Errorf("refresh tokens %v, id tokens %v; want none", c.RefreshToken, c.IdToken)
	}

	p, c = read(azureCLIFiles(adoTestTenant, []string{"sub-1"}, []string{azureCLICacheScope, adoAzureCLIScope}, now))
	if len(c.AccessToken) != 2 || len(p.Subscriptions) != 1 || p.Subscriptions[0]["id"] != "sub-1" {
		t.Errorf("with a subscription and two scopes: %d access tokens and profile %+v, want two and the subscription's alone", len(c.AccessToken), p.Subscriptions)
	}
}

// signInCase is one dispatch-time decision of signInADOAzureCLI.
type signInCase struct {
	name   string
	image  string // "" is the first release image
	arm    bool   // the Azure CLI door survived
	preARM bool   // the sandbox env already holds the ARM files
	policy types.RunPolicySpec
	w      withholding
	// want is "ado" (tenant-level files, the key), "both" (the ARM files gain the scope, no key), "arm" (the ARM
	// files stay as they were, no key) or "none" (nothing staged, no key).
	want string
	// skipRow is set when the policy reaches the Entra host, which records exactly one run.ado_cli.skip row.
	skipRow bool
}

func TestSignInADOAzureCLI(t *testing.T) {
	const entra = adoCLIEntraHost
	allow := func(extra ...string) []sealLayer {
		a := slices.Concat(adoEntraEgressEntries("contoso"), extra)
		return []sealLayer{{egress: types.CeilingOverlay{AllowedDomains: &a}}}
	}
	var cases []signInCase
	add := func(c ...signInCase) { cases = append(cases, c...) }
	add(
		signInCase{name: "clean in-process", want: "ado"},
		signInCase{name: "arm kept", arm: true, want: "both"},
		signInCase{name: "arm authored then withheld", preARM: true, want: "ado"},
		signInCase{name: "deny of the host", policy: types.RunPolicySpec{DeniedDomains: []string{entra}}, want: "none"},
		signInCase{name: "deny of the host, arm kept", arm: true, policy: types.RunPolicySpec{DeniedDomains: []string{entra}}, want: "none"},
		signInCase{name: "ceiling deny by wildcard", w: withholding{deny: []string{"*.microsoftonline.com"}}, want: "none"},
		signInCase{name: "ceiling deny by wildcard, arm kept", arm: true, w: withholding{deny: []string{"*.microsoftonline.com"}}, want: "none"},
		signInCase{name: "all egress", policy: types.RunPolicySpec{AllowAllEgress: true}, want: "none", skipRow: true},
		signInCase{name: "layer omits the host", w: withholding{layers: allow()}, want: "none"},
		signInCase{name: "layer omits the host, arm files stay", arm: true, preARM: true, w: withholding{layers: allow()}, want: "arm"},
		signInCase{name: "layer lists the host", w: withholding{layers: allow(entra)}, want: "ado"},
		signInCase{name: "layer lists the host, arm kept", arm: true, w: withholding{layers: allow(entra)}, want: "both"},
	)
	for _, entry := range []string{entra, "*.microsoftonline.com", entra + ":443"} {
		add(
			signInCase{name: "policy allows " + entry, policy: types.RunPolicySpec{AllowedDomains: []string{entry}}, want: "none", skipRow: true},
			signInCase{name: "layer allows " + entry, w: withholding{layers: allow(entry)}, want: "ado"},
		)
	}
	for _, entry := range []string{entra + ":8443", "*.microsoftonline.com:8443"} {
		add(signInCase{name: "policy allows " + entry + " on another port only", policy: types.RunPolicySpec{AllowedDomains: []string{entry}}, want: "none"})
	}
	add(signInCase{name: "layer allows the host on another port only", w: withholding{layers: allow(entra + ":8443")}, want: "none"})
	for _, image := range []string{
		"ghcr.io/cjohnstoniv/wardyn-proxy:0.11.0-rc.11",
		"ghcr.io/cjohnstoniv/wardyn-proxy:0.11.0-rc.12@sha256:" + strings.Repeat("a", 64),
		"ghcr.io/acme/wardyn-proxy:0.11.1",
		"registry.example/wardyn-proxy:1",
		"ghcr.io/cjohnstoniv/wardyn-proxy@sha256:" + strings.Repeat("a", 64),
		"-", // the empty image
		"ghcr.io/cjohnstoniv/wardyn-proxy:dev",
	} {
		add(signInCase{name: "image " + image, image: image, want: "none"})
	}
	for _, image := range []string{adoCLIReleaseImage, "ghcr.io/cjohnstoniv/wardyn-proxy:0.11.0"} {
		add(signInCase{name: "image " + image, image: image, want: "ado"})
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			image := cmp.Or(tc.image, adoCLIReleaseImage)
			if image == "-" {
				image = ""
			}
			rec := &recRecorder{}
			srv := &Server{cfg: Config{Now: time.Now, ProxyImage: image, Audit: rec}}
			lane := adoEntraLane{gate: &proxy.ADOGrantConfig{Organization: "contoso", Hosts: adoEntraHosts("contoso")}}
			var arm *proxy.AzureARMGrant
			env := map[string]string{}
			armGrant := &proxy.AzureARMGrant{TenantID: adoTestTenant + "-arm", Subscriptions: []string{"sub-1"}}
			if tc.arm {
				arm = armGrant
			}
			if tc.preARM {
				env[azureCLIConfigEnvVar] = encodeArtifactConfig(azureCLIFiles(armGrant.TenantID, armGrant.Subscriptions, []string{azureCLICacheScope}, time.Now()))
			}
			before := slices.Clone(tc.policy.AllowedDomains)

			run := types.AgentRun{ID: uuid.New()}
			srv.signInADOAzureCLI(context.Background(), run, adoTestRun(t), &lane, arm, tc.policy, tc.w, env)

			rows := rec.snapshot()
			if !tc.skipRow && len(rows) != 0 {
				t.Errorf("audit rows %+v, want none", rows)
			}
			if tc.skipRow {
				var data map[string]string
				if len(rows) != 1 || rows[0].Action != "run.ado_cli.skip" || rows[0].Outcome != "success" ||
					rows[0].Target != run.ID.String() || json.Unmarshal(rows[0].Data, &data) != nil ||
					data["reason"] != "policy_reaches_entra" || data["detail"] != adoCLIPolicyReachesEntra {
					t.Errorf("audit rows %+v, want one run.ado_cli.skip row (policy_reaches_entra) for the run", rows)
				}
			}

			if !slices.Equal(before, tc.policy.AllowedDomains) {
				t.Errorf("the policy's allowlist moved: %v -> %v", before, tc.policy.AllowedDomains)
			}
			targets := func() []string { return adoCLICacheTargets(t, env) }
			switch tc.want {
			case "ado":
				if lane.gate.CLITenantID != adoTestTenant || !slices.Equal(targets(), []string{adoAzureCLIScope}) ||
					!slices.Equal(adoCLIProfileNames(t, env), []string{azureCLITenantLevelName}) || env[envAzureTelemetry] != "0" {
					t.Errorf("key %q, scopes %v, accounts %v, telemetry %q; want the tenant-level sign-in for %s",
						lane.gate.CLITenantID, targets(), adoCLIProfileNames(t, env), env[envAzureTelemetry], adoTestTenant)
				}
			case "both":
				if lane.gate.CLITenantID != "" || !slices.Equal(targets(), []string{adoAzureCLIScope, azureCLICacheScope}) ||
					!slices.Equal(adoCLIProfileNames(t, env), []string{"sub-1"}) {
					t.Errorf("key %q, scopes %v, accounts %v; want the ARM files with both scopes and no key", lane.gate.CLITenantID, targets(), adoCLIProfileNames(t, env))
				}
			case "arm":
				if lane.gate.CLITenantID != "" || !slices.Equal(targets(), []string{azureCLICacheScope}) {
					t.Errorf("key %q, scopes %v; want the ARM files as they were and no key", lane.gate.CLITenantID, targets())
				}
			case "none":
				if lane.gate.CLITenantID != "" || env[azureCLIConfigEnvVar] != "" {
					t.Errorf("key %q, files staged %v; want nothing", lane.gate.CLITenantID, env[azureCLIConfigEnvVar] != "")
				}
			}
			if lane.gate == nil || len(lane.gate.Hosts) != len(adoEntraHosts("contoso")) {
				t.Errorf("the lane's gate changed: %+v", lane.gate)
			}
		})
	}

	t.Run("no lane, a Server lane, no env", func(t *testing.T) {
		srv := &Server{cfg: Config{Now: time.Now, ProxyImage: adoCLIReleaseImage}}
		run := adoTestRun(t)
		srv.signInADOAzureCLI(context.Background(), types.AgentRun{}, run, &adoEntraLane{}, nil, types.RunPolicySpec{}, withholding{}, map[string]string{})
		lane := adoEntraLane{gate: &proxy.ADOGrantConfig{Organization: "contoso"}}
		server := run
		server.serverHost = "ado.corp.example"
		env := map[string]string{}
		srv.signInADOAzureCLI(context.Background(), types.AgentRun{}, server, &lane, nil, types.RunPolicySpec{}, withholding{}, env)
		srv.signInADOAzureCLI(context.Background(), types.AgentRun{}, run, &lane, nil, types.RunPolicySpec{}, withholding{}, nil)
		if lane.gate.CLITenantID != "" || len(env) != 0 {
			t.Errorf("key %q, env %v; want nothing staged", lane.gate.CLITenantID, env)
		}
	})

	t.Run("runner and placement", func(t *testing.T) {
		stage := func(srv *Server, run types.AgentRun) (key string, staged bool) {
			lane := adoEntraLane{gate: &proxy.ADOGrantConfig{Organization: "contoso", Hosts: adoEntraHosts("contoso")}}
			env := map[string]string{}
			srv.signInADOAzureCLI(context.Background(), run, adoTestRun(t), &lane, nil, types.RunPolicySpec{}, withholding{}, env)
			return lane.gate.CLITenantID, env[azureCLIConfigEnvVar] != ""
		}
		viaOrg, ls, _, run := localDispatchFixture(t, types.PlacementLocal)
		viaOrg.cfg.Now = time.Now
		viaOrg.cfg.ProxyImage = adoCLIReleaseImage
		run.RunnerID = adoCLIConnectRunner(t, viaOrg, runnerwire.ProxySettings)
		if key, staged := stage(viaOrg, run); key != adoTestTenant || !staged {
			t.Fatalf("control: a local run on a runner naming the setting got key %q, staged %v", key, staged)
		}
		// (d) the lane delivered via_org
		ls.dispatchTestStore.grants = []types.CredentialGrant{adoViaOrgGrantRow(run.ID, "dev.azure.com")}
		if key, staged := stage(viaOrg, run); key != "" || staged {
			t.Errorf("a via_org lane got key %q, staged %v; want nothing", key, staged)
		}
		// (e) a runner whose caps lack the setting, and one never connected
		without := slices.DeleteFunc(slices.Clone(runnerwire.ProxySettings), func(s string) bool { return s == runnerwire.ProxySettingADOCLITenant })
		srv := &Server{cfg: Config{Now: time.Now, ProxyImage: adoCLIReleaseImage}}
		for name, id := range map[string]*uuid.UUID{"caps lack the setting": adoCLIConnectRunner(t, srv, without), "never connected": ptrTo(uuid.New())} {
			if key, staged := stage(srv, types.AgentRun{ID: uuid.New(), RunnerID: id}); key != "" || staged {
				t.Errorf("%s: key %q, staged %v; want nothing", name, key, staged)
			}
		}
		// A runner naming the setting stages, whatever this server's image.
		srv.cfg.ProxyImage = "ghcr.io/acme/wardyn-proxy:0.11.1"
		if key, staged := stage(srv, types.AgentRun{ID: uuid.New(), RunnerID: adoCLIConnectRunner(t, srv, runnerwire.ProxySettings)}); key != adoTestTenant || !staged {
			t.Errorf("a runner naming the setting got key %q, staged %v", key, staged)
		}
	})
}

func ptrTo[T any](v T) *T { return &v }

func TestLoginDoorWithheld(t *testing.T) {
	layer := func(entries ...string) sealLayer {
		a := slices.Concat(adoEntraEgressEntries("contoso"), entries)
		return sealLayer{egress: types.CeilingOverlay{AllowedDomains: &a}}
	}
	for _, tc := range []struct {
		name string
		w    withholding
		want bool
	}{
		{"no layer", withholding{}, false},
		{"allowlist without the host", withholding{layers: []sealLayer{layer()}}, true},
		{"bare entry", withholding{layers: []sealLayer{layer("login.microsoftonline.com")}}, false},
		{"wildcard entry", withholding{layers: []sealLayer{layer("*.microsoftonline.com")}}, false},
		{"entry on 443", withholding{layers: []sealLayer{layer("login.microsoftonline.com:443")}}, false},
		{"entry on 8443 only", withholding{layers: []sealLayer{layer("login.microsoftonline.com:8443")}}, true},
		{"mixed case and a root dot", withholding{layers: []sealLayer{layer("Login.MicrosoftOnline.com.:443")}}, false},
		{"two layers, one bare and one on 8443 only", withholding{layers: []sealLayer{layer("login.microsoftonline.com"), layer("login.microsoftonline.com:8443")}}, true},
		{"host-wide deny", withholding{deny: []string{"login.microsoftonline.com:8443"}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := loginDoorWithheld(tc.w); got != tc.want {
				t.Errorf("loginDoorWithheld = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestADOLaneGateFor(t *testing.T) {
	rule := func(host string, alias ...string) []runner.InjectionGrant {
		return []runner.InjectionGrant{{GrantID: uuid.New(), Rule: egress.InjectionRule{Host: host, AliasHosts: alias}}}
	}
	newLane := func() *adoEntraLane {
		return &adoEntraLane{gate: &proxy.ADOGrantConfig{Organization: "contoso", Hosts: []string{"dev.azure.com"}, CLITenantID: adoTestTenant}}
	}
	if g := newLane().proxyGate(rule("dev.azure.com")); g == nil || g.CLITenantID != adoTestTenant {
		t.Errorf("a rule on dev.azure.com gave %+v, want the key kept", g)
	}
	for name, ins := range map[string][]runner.InjectionGrant{
		"the host":                  rule("login.microsoftonline.com"),
		"the host's other spelling": rule("Login.MicrosoftOnline.com."),
		"an alias":                  rule("gw.corp.example", "login.microsoftonline.com"),
	} {
		if g := newLane().proxyGate(ins); g == nil || g.CLITenantID != "" || g.Organization != "contoso" {
			t.Errorf("a rule on %s gave %+v, want the key cleared and the gate kept", name, g)
		}
	}
	if g := (&adoEntraLane{}).proxyGate(rule("login.microsoftonline.com")); g != nil {
		t.Errorf("a nil gate gave %+v", g)
	}
}

// dispatchADOSignIn dispatches a run on contoso's Azure DevOps lane under a profile that denies deny, with own as
// the run policy's own allowlist and image as the server's proxy image.
func dispatchADOSignIn(t *testing.T, image string, deny, own []string) runner.SandboxSpec {
	t.Helper()
	fr := &fakeRunner{}
	srv, st, _, run := dispatchTeardownFixture(t, fr, types.RunPending)
	srv.cfg.ProxyImage = image
	srv.cfg.Store = &laneDispatchStore{siteDispatchStore: &siteDispatchStore{dispatchTestStore: st, site: adoSite(adoEntraTestRow())}}
	p := dispatchParams{ADOLaneRepo: adoTestRepo, RunToken: "run-token", Image: "wardyn/claude-code:latest"}
	p.Policy.MinConfinementClass = types.CC1
	p.Policy.AllowedDomains = slices.Concat(own, []string{"api.anthropic.com"})
	gc := governanceCeiling{Spec: types.RunPolicySpec{DeniedDomains: deny}, Unit: &ResolvedUnit{Name: "walled"}}
	srv.dispatchRun(context.Background(), run, ceilingForDispatch(gc, adoEntraUngraded(), bedrockCredUngraded()), p)
	if st.State() == types.RunFailed {
		t.Fatalf("the run failed: %q", st.FailureHint())
	}
	return fr.lastSpec
}

func TestDispatch_ADOAzureCLISignInFollowsTheLane(t *testing.T) {
	const mirror = "ghcr.io/acme/wardyn-proxy:0.11.1"
	for _, tc := range []struct {
		name      string
		image     string
		deny, own []string
		laneKept  bool
		signedIn  bool
	}{
		{"no deny", adoCLIReleaseImage, nil, nil, true, true},
		{"the lane withdrawn", adoCLIReleaseImage, []string{"dev.azure.com"}, nil, false, false},
		{"the Entra host denied", adoCLIReleaseImage, []string{adoCLIEntraHost}, nil, true, false},
		{"an older image", "ghcr.io/cjohnstoniv/wardyn-proxy:0.11.0-rc.11", nil, nil, true, false},
		{"a mirror", mirror, nil, nil, true, false},
		{"the policy's own Entra entry", adoCLIReleaseImage, nil, []string{adoCLIEntraHost}, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spec := dispatchADOSignIn(t, tc.image, tc.deny, tc.own)
			g := spec.ProxyConfig.ADOGrant
			if (g != nil) != tc.laneKept {
				t.Fatalf("ADOGrant = %+v, want the lane kept = %v", g, tc.laneKept)
			}
			if got := g != nil && g.CLITenantID == adoEntraTestRow().Entra.TenantID; got != tc.signedIn {
				t.Errorf("signed in = %v (grant %+v), want %v", got, g, tc.signedIn)
			}
			if set := cmp.Or(spec.Env[azureCLIConfigEnvVar], spec.SecretEnv[azureCLIConfigEnvVar]) != ""; set != tc.signedIn {
				t.Errorf("the ~/.azure files are set = %v, want %v", set, tc.signedIn)
			}
			if got, want := ceilingDenies(spec.ProxyConfig.Policy.AllowedDomains, proxy.AzureLoginHost), slices.Contains(tc.own, adoCLIEntraHost); got != want {
				t.Errorf("an allowlist entry covers the Entra host = %v, want %v: the door has none of its own", got, want)
			}
			cfg := runner.ProxyConfigOf(uuid.Nil, spec.ProxyConfig, runner.ProxyListenPort)
			outside := slices.Contains(cfg.TerminatedOutside(spec.ProxyConfig.Policy.AllowedDomains), adoCLIEntraHost+":443")
			if outside != tc.signedIn {
				t.Errorf("the host is listed as opened outside the allowlist = %v, want %v", outside, tc.signedIn)
			}
		})
	}
}

// A proxy one release back loads the config of a run dispatched with an image that does not carry the key.
func TestADOAzureCLI_PinnedPreviousProxyLoads(t *testing.T) {
	spec := dispatchADOSignIn(t, "ghcr.io/cjohnstoniv/wardyn-proxy:0.10.6", nil, nil)
	if spec.ProxyConfig.ADOGrant == nil {
		t.Fatal("control: the lane was not authored, so the check proves nothing")
	}
	raw, err := runner.BuildProxyConfig(uuid.New(), spec.ProxyConfig, runner.ProxyListenPort)
	if err != nil {
		t.Fatal(err)
	}
	if got := refusedByPreviousProxy(t, raw); got != "" {
		t.Errorf("the previous proxy refuses key %q of a run dispatched on its own image", got)
	}
}

func TestReviveADOSignIn(t *testing.T) {
	const mirror = "ghcr.io/acme/wardyn-proxy:0.11.1"
	run := types.AgentRun{ID: uuid.New()}
	signedIn := func() *proxy.Config {
		cfg := adoFrozenConfig(run, "")
		cfg.ADOGrant.CLITenantID = adoTestTenant
		return cfg
	}
	server := func(image string) *Server { return &Server{cfg: Config{Now: time.Now, ProxyImage: image}} }
	entraAllowed := func(extra ...string) []sealLayer {
		a := slices.Concat(adoEntraEgressEntries("contoso"), extra)
		return []sealLayer{{egress: types.CeilingOverlay{AllowedDomains: &a}}}
	}

	t.Run("1 an image that loads the key keeps it", func(t *testing.T) {
		cfg := signedIn()
		if got := server(adoCLIReleaseImage).reviveADOSignIn(run, cfg); got != cfg || cfg.ADOGrant.CLITenantID != adoTestTenant {
			t.Errorf("returned the same config = %v, key %q; want it kept", got == cfg, cfg.ADOGrant.CLITenantID)
		}
	})
	t.Run("2 an image that does not clears it, the lane stays", func(t *testing.T) {
		for _, image := range []string{"ghcr.io/cjohnstoniv/wardyn-proxy:0.11.0-rc.11", mirror} {
			cfg := signedIn()
			server(image).reviveADOSignIn(run, cfg)
			if cfg.ADOGrant == nil || cfg.ADOGrant.CLITenantID != "" || len(cfg.Injection) != len(adoEntraHosts("contoso")) {
				t.Errorf("%s: gate %+v, %d injections; want the key cleared and the lane whole", image, cfg.ADOGrant, len(cfg.Injection))
			}
		}
	})
	t.Run("3 a runner without the setting clears it, one not connected keeps it", func(t *testing.T) {
		srv := server(adoCLIReleaseImage)
		without := slices.DeleteFunc(slices.Clone(runnerwire.ProxySettings), func(s string) bool { return s == runnerwire.ProxySettingADOCLITenant })
		onRunner := run
		onRunner.RunnerID = adoCLIConnectRunner(t, srv, without)
		cfg := signedIn()
		srv.reviveADOSignIn(onRunner, cfg)
		if cfg.ADOGrant.CLITenantID != "" {
			t.Errorf("a connected runner without the setting kept key %q", cfg.ADOGrant.CLITenantID)
		}
		away := run
		away.RunnerID = ptrTo(uuid.New())
		cfg = signedIn()
		srv.reviveADOSignIn(away, cfg)
		if cfg.ADOGrant.CLITenantID != adoTestTenant {
			t.Errorf("a runner not connected lost the key for the replace call's own check")
		}
	})
	t.Run("4 a withdrawn lane takes the door", func(t *testing.T) {
		cfg := signedIn()
		if _, rerr := reassertProxyCeiling(run, cfg, ownerCeiling{deny: []string{"dev.azure.com"}}, nil); rerr != nil {
			t.Fatalf("refused: %+v", rerr)
		}
		if cfg.ADOGrant != nil || slices.Contains(cfg.TerminatedHosts(), adoCLIEntraHost+":443") {
			t.Errorf("gate %+v, terminated %v; want neither the lane nor the door", cfg.ADOGrant, cfg.TerminatedHosts())
		}
	})
	t.Run("5 a layer that omits the host clears the key, the lane stays", func(t *testing.T) {
		cfg := signedIn()
		if _, rerr := reassertProxyCeiling(run, cfg, ownerCeiling{}, entraAllowed()); rerr != nil {
			t.Fatalf("refused: %+v", rerr)
		}
		if cfg.ADOGrant == nil || cfg.ADOGrant.CLITenantID != "" || len(cfg.Injection) != len(adoEntraHosts("contoso")) {
			t.Errorf("gate %+v, %d injections; want the key cleared and the lane whole", cfg.ADOGrant, len(cfg.Injection))
		}
	})
	t.Run("6 a layer that lists the host keeps the key", func(t *testing.T) {
		cfg := signedIn()
		if _, rerr := reassertProxyCeiling(run, cfg, ownerCeiling{}, entraAllowed(adoCLIEntraHost)); rerr != nil {
			t.Fatalf("refused: %+v", rerr)
		}
		if cfg.ADOGrant == nil || cfg.ADOGrant.CLITenantID != adoTestTenant {
			t.Errorf("gate %+v, want the key kept", cfg.ADOGrant)
		}
	})
	t.Run("7 a live edit that denies the host clears the key", func(t *testing.T) {
		cfg := signedIn()
		if _, rerr := reassertProxyCeiling(run, cfg, ownerCeiling{}, nil, liveEgressEdit{deny: []string{adoCLIEntraHost}}); rerr != nil {
			t.Fatalf("refused: %+v", rerr)
		}
		if cfg.ADOGrant == nil || cfg.ADOGrant.CLITenantID != "" {
			t.Errorf("gate %+v, want the key cleared and the lane kept", cfg.ADOGrant)
		}
	})
	t.Run("8 the Azure CLI door's own rules are unchanged", func(t *testing.T) {
		cfg := adoFrozenConfig(run, "")
		cfg.AzureARM = &proxy.AzureARMGrant{TenantID: adoTestTenant, Subscriptions: []string{"sub-1"}}
		if _, rerr := reassertProxyCeiling(run, cfg, ownerCeiling{}, entraAllowed("management.azure.com")); rerr != nil {
			t.Fatalf("refused: %+v", rerr)
		}
		if cfg.AzureARM == nil || cfg.ADOGrant.CLITenantID != "" {
			t.Errorf("door %+v, key %q; want the door kept and no key", cfg.AzureARM, cfg.ADOGrant.CLITenantID)
		}
		cfg = adoFrozenConfig(run, "")
		cfg.AzureARM = &proxy.AzureARMGrant{TenantID: adoTestTenant, Subscriptions: []string{"sub-1"}}
		if _, rerr := reassertProxyCeiling(run, cfg, ownerCeiling{}, entraAllowed()); rerr == nil || rerr.reason != reasonReviveCeilingDeniesAzureCLI {
			t.Errorf("a layer that omits management.azure.com gave %+v, want %q", rerr, reasonReviveCeilingDeniesAzureCLI)
		}
	})
	t.Run("9 narrowing the host to another port clears the key", func(t *testing.T) {
		cfg := signedIn()
		if _, rerr := reassertProxyCeiling(run, cfg, ownerCeiling{}, entraAllowed(adoCLIEntraHost+":443")); rerr != nil || cfg.ADOGrant.CLITenantID != adoTestTenant {
			t.Errorf("layers on :443: refusal %+v, key %q; want the key kept", rerr, cfg.ADOGrant.CLITenantID)
		}
		cfg = signedIn()
		if _, rerr := reassertProxyCeiling(run, cfg, ownerCeiling{}, entraAllowed(adoCLIEntraHost+":8443")); rerr != nil || cfg.ADOGrant == nil || cfg.ADOGrant.CLITenantID != "" {
			t.Errorf("layers on :8443 only: refusal %+v, gate %+v; want the key cleared and the lane kept", rerr, cfg.ADOGrant)
		}
	})
}

// A live edit that denies the Entra host applies in place: the running proxy keeps the key and its policy's deny
// refuses the door's connection first. An edit that withdraws the lane is still refused.
func TestNarrowOracle_DenyOfEntraAppliesInPlace(t *testing.T) {
	run := types.AgentRun{ID: uuid.New()}
	var injections []runner.InjectionGrant
	for _, in := range adoFrozenConfig(run, "").Injection {
		injections = append(injections, runner.InjectionGrant{GrantID: in.GrantID, Rule: in.InjectionRule})
	}
	raw, err := runner.BuildProxyConfig(run.ID, runner.ProxyConfig{
		RunToken: "tok", ControlPlaneURL: "https://wardynd:8443", ControlPlaneCAPEM: string(testHopCA(t).CertPEM),
		Policy:        types.RunPolicySpec{AllowedDomains: adoEntraEgressEntries("contoso")},
		Injection:     injections,
		MITMCACertPEM: "ca-cert", MITMCAKeyPEM: "ca-key", MITMHosts: adoEntraEgressEntries("contoso"),
		ADOGrant: &proxy.ADOGrantConfig{Organization: "contoso", Capabilities: []adoscope.Capability{adoscope.CapCodeRead},
			Hosts: adoEntraHosts("contoso"), CLITenantID: adoTestTenant},
	}, runner.ProxyListenPort)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := proxy.LoadConfigBytes(raw)
	if err != nil {
		t.Fatalf("the stored config does not load: %v", err)
	}
	policy, rerr := narrowOracle(context.Background(), run, raw, cfg, liveEgressEdit{deny: []string{adoCLIEntraHost}})
	if rerr != nil {
		t.Fatalf("the deny of the Entra host was refused: %+v", rerr)
	}
	if !ceilingDenies(policy.DeniedDomains, adoCLIEntraHost) {
		t.Errorf("the returned policy denies %v, want the Entra host", policy.DeniedDomains)
	}
	if _, rerr := narrowOracle(context.Background(), run, raw, cfg, liveEgressEdit{deny: []string{"dev.azure.com"}}); rerr == nil {
		t.Error("a deny that withdraws the lane was accepted in place")
	}
	// A deny the proxy applies to the door's endpoint narrows in place, whatever its spelling.
	for _, deny := range []string{adoCLIEntraHost + ":443", "*.microsoftonline.com"} {
		if _, rerr := narrowOracle(context.Background(), run, raw, cfg, liveEgressEdit{deny: []string{deny}}); rerr != nil {
			t.Errorf("the deny %q of the door's endpoint was refused: %+v", deny, rerr)
		}
	}
	// A deny of the Entra host on another port clears the key host-wide, but the running proxy would still open the
	// door on 443, so the edit cannot narrow in place.
	for _, deny := range []string{adoCLIEntraHost + ":8443", "*.microsoftonline.com:8443"} {
		if _, rerr := narrowOracle(context.Background(), run, raw, cfg, liveEgressEdit{deny: []string{deny}}); rerr == nil {
			t.Errorf("the deny %q on another port was accepted in place while the running proxy keeps the key", deny)
		}
	}
}

// The key is cleared inside the loader, before both runner checks: a connected runner that lacks the setting gets
// the lane without the door, whether or not the push-hold check also runs.
func TestReviveRun_ADOSignInClearedBeforeTheRunnerChecks(t *testing.T) {
	without := slices.DeleteFunc(slices.Clone(runnerwire.ProxySettings), func(s string) bool { return s == runnerwire.ProxySettingADOCLITenant })
	for _, tc := range []struct {
		name     string
		settings []string
		holdOn   bool
		wantKey  string
	}{
		{"both checks, a runner without the setting", without, true, ""},
		{"both checks, a runner with every setting", runnerwire.ProxySettings, true, adoTestTenant},
		{"the unconditional check alone", without, false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newReviveFixture(t)
			f.srv.cfg.PushHoldRemovals = tc.holdOn
			f.srv.cfg.ProxyImage = adoCLIReleaseImage
			id := adoCLIConnectRunner(t, f.srv, tc.settings)
			f.st.run.RunnerID = id
			f.run = f.st.run

			var stored proxy.Config
			if err := json.Unmarshal(f.rs.cfg, &stored); err != nil {
				t.Fatal(err)
			}
			lane := adoFrozenConfig(f.run, "")
			stored.Policy.PushRules = &reviewRules
			stored.Policy.AllowedDomains = slices.Concat(stored.Policy.AllowedDomains, adoEntraEgressEntries("contoso"))
			stored.ADOGrant = &proxy.ADOGrantConfig{Organization: "contoso", Capabilities: []adoscope.Capability{adoscope.CapCodeRead},
				Hosts: adoEntraHosts("contoso"), CLITenantID: adoTestTenant}
			stored.Injection = slices.Concat(stored.Injection, lane.Injection)
			f.rs.cfg = []byte(jsonOf(t, &stored))

			w := do(t, f.srv, http.MethodPost, "/api/v1/runs/"+f.run.ID.String()+"/revive", adminToken, "")
			if w.Code != http.StatusOK {
				t.Fatalf("revive: code %d %s, want 200", w.Code, w.Body)
			}
			got := f.newConfig(t)
			if got.ADOGrant == nil || got.ADOGrant.CLITenantID != tc.wantKey || !slices.Equal(got.ADOGrant.Hosts, adoEntraHosts("contoso")) {
				t.Errorf("revived gate %+v, want key %q and the lane's hosts", got.ADOGrant, tc.wantKey)
			}
		})
	}
}
