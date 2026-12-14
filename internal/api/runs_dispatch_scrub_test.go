// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/remote"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// scrubServer is a server with the switch on and two runners connected here: one too old for scrub_responses and
// one that carries it.
func scrubServer(t *testing.T) (s *Server, old, capable uuid.UUID) {
	t.Helper()
	s = &Server{cfg: Config{ScrubProxyResponses: true}}
	s.runnerStreams.subs = map[uuid.UUID]runnerEndpoint{}
	connect := func(settings []string) uuid.UUID {
		id := uuid.New()
		data, err := json.Marshal(runnerwire.Caps{ProxySettings: settings, Version: "test"})
		if err != nil {
			t.Fatal(err)
		}
		sub := remote.New(id.String(), &capsTransport{online: true}, remote.Options{})
		sub.HandleEvent(runnerwire.Event{Kind: runnerwire.EventCaps, Data: data})
		s.runnerStreams.subs[id] = runnerEndpoint{sub: sub, link: &remote.Link{}}
		return id
	}
	return s, connect(slices.DeleteFunc(slices.Clone(runnerwire.ProxySettings),
		func(n string) bool { return n == runnerwire.ProxySettingScrubResponses })), connect(runnerwire.ProxySettings)
}

// With the switch on, a run scrubs unless its runner is too old for the setting and the run holds no credential the
// organisation knows of: that run stores no scrub and starts on the old runner, and a run with a credential stores
// it and is refused there. Organisation infrastructure, a capable runner and a runner unknown here always scrub. With
// the switch off nothing is stamped.
func TestScrubResponsesFor(t *testing.T) {
	s, old, capable := scrubServer(t)
	oldCaps, _ := s.runnerLastCaps(old)
	unknown := uuid.New()
	none := runner.ProxyConfig{}
	injected := runner.ProxyConfig{Injection: []runner.InjectionGrant{{}}}
	grant := []types.CredentialGrant{{ID: uuid.New()}}
	for _, tc := range []struct {
		name   string
		on     bool
		runner *uuid.UUID
		pc     runner.ProxyConfig
		grants []types.CredentialGrant
		want   bool
	}{
		{"organisation infrastructure, no credential", true, nil, none, nil, true},
		{"a capable runner, no credential", true, &capable, none, nil, true},
		{"a runner unknown here, no credential", true, &unknown, none, nil, true},
		{"an old runner, no credential", true, &old, none, nil, false},
		{"an old runner, an injection", true, &old, injected, nil, true},
		{"an old runner, a grant row only", true, &old, none, grant, true},
		{"switch off, a capable runner with an injection", false, &capable, injected, grant, false},
		{"switch off, organisation infrastructure", false, nil, none, nil, false},
	} {
		s.cfg.ScrubProxyResponses = tc.on
		pc := tc.pc
		pc.ScrubResponses = s.scrubResponsesFor(types.AgentRun{RunnerID: tc.runner}, tc.pc, tc.grants)
		if pc.ScrubResponses != tc.want {
			t.Errorf("%s: ScrubResponses = %v, want %v", tc.name, pc.ScrubResponses, tc.want)
		}
		if tc.runner != &old {
			continue
		}
		err := remote.CheckProxySettings(oldCaps, pc)
		var pse *remote.ProxySettingError
		switch {
		case tc.want && (!errors.As(err, &pse) || pse.Setting != runnerwire.ProxySettingScrubResponses):
			t.Errorf("%s: the old runner's check = %v, want it refused for %s", tc.name, err, runnerwire.ProxySettingScrubResponses)
		case !tc.want && err != nil:
			t.Errorf("%s: the old runner refused a run with nothing to scrub: %v", tc.name, err)
		}
	}
}

// A revive whose stored config has the scrub off gets dispatch's rule, then the runner check the revive runs before
// its claim: a credential in the config, or a grant row the config does not show, turns the scrub on and an old runner
// refuses the revive for it; a runner whose caps are unknown here gets the scrub; a truly grantless run on an old runner
// stays without it and starts. A stored scrub is never cleared, and the switch off turns none on.
func TestRaiseRevivedScrub(t *testing.T) {
	s, old, capable := scrubServer(t)
	unknown := uuid.New()
	grant := []types.CredentialGrant{{ID: uuid.New()}}
	injected := proxy.Config{Injection: []proxy.InjectionConfig{{GrantID: uuid.New()}}}
	for _, tc := range []struct {
		name    string
		on      bool
		runner  *uuid.UUID
		cfg     proxy.Config
		grants  []types.CredentialGrant
		want    bool
		refused bool
	}{
		{"old runner, a credential in the config", true, &old, injected, nil, true, true},
		{"old runner, a grant row only", true, &old, proxy.Config{}, grant, true, true},
		{"caps unknown here", true, &unknown, proxy.Config{}, nil, true, false},
		{"old runner, no credential", true, &old, proxy.Config{}, nil, false, false},
		{"capable runner, no credential", true, &capable, proxy.Config{}, nil, true, false},
		{"organisation infrastructure", true, nil, proxy.Config{}, nil, true, false},
		{"switch off, old runner, a credential", false, &old, injected, grant, false, false},
		{"switch off, a stored scrub", false, &capable, proxy.Config{ScrubResponses: true}, nil, true, false},
	} {
		s.cfg.ScrubProxyResponses = tc.on
		run := types.AgentRun{ID: uuid.New(), RunnerID: tc.runner}
		cfg := tc.cfg
		cfg.RunID = run.ID
		s.raiseRevivedScrub(run, &cfg, tc.grants)
		if cfg.ScrubResponses != tc.want {
			t.Errorf("%s: ScrubResponses = %v, want %v", tc.name, cfg.ScrubResponses, tc.want)
		}
		rerr := s.reviveProxySettingRunnerRefusal(run, &cfg)
		switch {
		case tc.refused && (rerr == nil || rerr.reason != reasonRunnerProxySetting || !strings.Contains(rerr.msg, runnerwire.ProxySettingScrubResponses)):
			t.Errorf("%s: runner check = %+v, want a %s refusal naming %s", tc.name, rerr, reasonRunnerProxySetting, runnerwire.ProxySettingScrubResponses)
		case !tc.refused && rerr != nil:
			t.Errorf("%s: runner check refused: %+v", tc.name, rerr)
		}
	}
}

// Dispatch stores the decision with the run's proxy config: with the switch on, a run on a runner whose caps are not
// known here keeps the scrub; with it off, none is stored.
func TestDispatchStoresTheScrub(t *testing.T) {
	for _, on := range []bool{true, false} {
		srv, ls, _, run := localDispatchFixture(t, types.PlacementLocal)
		runnerID := uuid.New()
		run.RunnerID = &runnerID
		ls.dispatchTestStore.run, ls.dispatchTestStore.state = run, types.RunPending
		srv.cfg.Store = siteConfigDispatchStore{localDispatchStore: ls, sc: &types.SiteConfig{}}
		srv.cfg.ControlPlaneURL = "http://127.0.0.1:9"
		srv.cfg.ScrubProxyResponses = on
		ctx := context.Background()
		srv.dispatchRun(ctx, run, ceilingForDispatch(governanceCeiling{}, adoEntraUngraded(), bedrockCredUngraded()), dispatchParams{
			RunToken: "run-token", Image: "busybox:latest", Interactive: true,
			Policy: types.RunPolicySpec{AllowedDomains: []string{"example.com"}, MinConfinementClass: types.CC1},
		})
		raw, err := srv.loadRunProxyConfig(ctx, run.ID)
		if err != nil {
			t.Fatalf("switch %v: the run's proxy config was not stored: %v (%q)", on, err, ls.dispatchTestStore.FailureHint())
		}
		cfg, err := proxy.LoadConfigBytes(raw)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.ScrubResponses != on {
			t.Errorf("switch %v: stored scrub_responses = %v", on, cfg.ScrubResponses)
		}
	}
}

// A revive of a run stored without the scrub applies dispatch's rule before the replacement: the fixture's run holds
// credentials on the organisation's infrastructure, so with the switch on its new proxy scrubs.
func TestReviveRaisesAStoredScrub(t *testing.T) {
	f := newReviveFixture(t)
	f.srv.cfg.ScrubProxyResponses = true
	if code := f.revive(t); code != http.StatusOK {
		t.Fatalf("revive: code %d, want 200", code)
	}
	if !f.newConfig(t).ScrubResponses {
		t.Error("the revived proxy does not scrub")
	}
}

// On a runner too old for the scrub, connected here, a revive of the fixture's credentialed run stored without the
// scrub raises it and is refused by the runner check before the claim, with nothing replaced; an egress edit's
// fallback revive (keepScrub) keeps the stored setting and goes on.
func TestReviveSourceConfigScrubOnAnOldRunner(t *testing.T) {
	f := newReviveFixture(t)
	f.srv.cfg.ScrubProxyResponses = true
	old := uuid.New()
	data, err := json.Marshal(runnerwire.Caps{Version: "test", ProxySettings: slices.DeleteFunc(slices.Clone(runnerwire.ProxySettings),
		func(n string) bool { return n == runnerwire.ProxySettingScrubResponses })})
	if err != nil {
		t.Fatal(err)
	}
	sub := remote.New(old.String(), &capsTransport{online: true}, remote.Options{})
	sub.HandleEvent(runnerwire.Event{Kind: runnerwire.EventCaps, Data: data})
	f.srv.runnerStreams.subs = map[uuid.UUID]runnerEndpoint{old: {sub: sub, link: &remote.Link{}}}
	run := f.run
	run.RunnerID = &old
	_, _, rerr := f.srv.reviveSourceConfig(context.Background(), f.rr, run, types.ActorHuman, "admin", false)
	if rerr == nil || rerr.status != http.StatusConflict || rerr.reason != reasonRunnerProxySetting ||
		!strings.Contains(rerr.msg, runnerwire.ProxySettingScrubResponses) {
		t.Fatalf("revive = %+v, want a 409 %s naming %s", rerr, reasonRunnerProxySetting, runnerwire.ProxySettingScrubResponses)
	}
	if len(f.rr.replaced) != 0 {
		t.Fatal("a refused revive replaced the proxy")
	}
	cfg, _, rerr := f.srv.reviveSourceConfig(context.Background(), f.rr, run, types.ActorHuman, "admin", true)
	if rerr != nil || cfg.ScrubResponses {
		t.Fatalf("fallback revive = %+v, scrub %v; want it admitted with the stored setting", rerr, cfg != nil && cfg.ScrubResponses)
	}
}

// An egress edit that falls back to a revive keeps the run's stored setting, so the fixture's run stored without the
// scrub is narrowed without it although the switch is on.
func TestEgressEditFallbackKeepsTheStoredScrub(t *testing.T) {
	f := newNarrowFixture(t)
	f.srv.cfg.ScrubProxyResponses = true
	f.nr.notOffered = true
	f.confirmEachReplace(t)
	f.edit(t, `{"deny_hosts":["evil.example"]}`, http.StatusOK, "")
	if len(f.rr.replaced) != 1 {
		t.Fatalf("ReplaceProxy calls = %d, want 1", len(f.rr.replaced))
	}
	cfg, err := proxy.LoadConfigBytes(f.rr.replaced[0])
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ScrubResponses {
		t.Error("the edit's fallback revive turned the scrub on")
	}
}

// A revive reads the stored config through localStoredSpec, so every credential field survives the trip a dispatch's
// config takes into storage and back.
func TestRevivedConfigKeepsEveryCredentialField(t *testing.T) {
	ct := reflect.TypeFor[runner.ProxyConfig]()
	for _, name := range proxyCredentialFields {
		f, ok := ct.FieldByName(name)
		if !ok {
			continue // TestProxyMayHoldCredentialClassifiesEveryField names it
		}
		var pc runner.ProxyConfig
		reflect.ValueOf(&pc).Elem().FieldByIndex(f.Index).Set(setValueOf(t, f.Type))
		if !proxyMayHoldCredential(localStoredSpec(runner.ProxyConfigOf(uuid.New(), pc, runner.ProxyListenPort)).ProxyConfig) {
			t.Errorf("runner.ProxyConfig.%s does not survive into a revived config", name)
		}
	}
}

// proxyCredentialFields are the runner.ProxyConfig fields that give the proxy a credential the organisation knows of;
// proxyOtherFields are the rest. Policy is classified on its own: only its LLM inspection corpus counts.
var (
	proxyCredentialFields = []string{"Injection", "GitGrants", "PATGrants", "ADOGrant", "AzureGates", "GitHubAPI", "AzureARM",
		"AWSSigV4", "KubeAPI", "BrokeredPATGrantIDs", "ResidentMints", "UpstreamProxyURL", "HarnessCredentials", "ViaOrgRoutes",
		"MCPServers", "LLMHeaders", "LLMSecretHeaders", "GatewayIdentity", "DesktopSignins"}
	proxyOtherFields = []string{"RunToken", "ControlPlaneURL", "ControlPlaneCAPEM", "ControlPlanePeerID", "MITMCACertPEM",
		"MITMCAKeyPEM", "MITMHosts", "MITMLLM", "GitPushWithheld", "TrustedCAPEM", "InternalHosts", "UpstreamProxyNoProxy",
		"LLMUpstreams", "LLMChannelHosts", "LLMLaptopGateways", "LLMUnavailableDetail", "Unattended", "ScrubResponses", "CanonicalPushRepos",
		"PushHoldRemovals", "Attribution", "PushRuleSets", "PushRuleBase", "HarnessToolRules", "MCPBindings", "VM", "PortRule",
		"EgressCandidate", "ForgeHosts", "LocalModels", "ModelLimit", "ProviderModels", "AliasOrigins", "ProviderDeployments", "ProviderNames", "MCPApproveEach", "ExtraRoutes", "ActivityIgnoreHosts", "NoNetwork", "Outage", "RunInputs",
		"Trace", "InferencePaths", "GuestSensorToken", "GuestSensorProxyKey", "TLSPostQuantum", "GitReadRefs", "ModelBudget", "ReserveMustRecord"}
)

// Every field of runner.ProxyConfig is classified, so a new one cannot be left out of proxyMayHoldCredential unnoticed:
// a credential field set alone makes it true, any other field set alone leaves it false.
func TestProxyMayHoldCredentialClassifiesEveryField(t *testing.T) {
	ct := reflect.TypeFor[runner.ProxyConfig]()
	for i := range ct.NumField() {
		f := ct.Field(i)
		if f.Name == "Policy" {
			continue
		}
		cred, other := slices.Contains(proxyCredentialFields, f.Name), slices.Contains(proxyOtherFields, f.Name)
		if cred == other {
			t.Errorf("runner.ProxyConfig.%s: classify it in proxyCredentialFields or proxyOtherFields", f.Name)
			continue
		}
		var pc runner.ProxyConfig
		reflect.ValueOf(&pc).Elem().Field(i).Set(setValueOf(t, f.Type))
		if got := proxyMayHoldCredential(pc); got != cred {
			t.Errorf("runner.ProxyConfig.%s set alone: proxyMayHoldCredential = %v, want %v", f.Name, got, cred)
		}
	}
	for _, name := range slices.Concat(proxyCredentialFields, proxyOtherFields) {
		if _, ok := ct.FieldByName(name); !ok {
			t.Errorf("%s is listed but runner.ProxyConfig has no such field", name)
		}
	}
	if !proxyMayHoldCredential(runner.ProxyConfig{Policy: types.RunPolicySpec{LLMInspection: &types.LLMInspectionSpec{}}}) ||
		proxyMayHoldCredential(runner.ProxyConfig{Policy: types.RunPolicySpec{AllowedDomains: []string{"example.com"}}}) {
		t.Error("Policy: only LLM inspection counts as a credential")
	}
}

// setValueOf is a value of typ that is not its zero value.
func setValueOf(t *testing.T, typ reflect.Type) reflect.Value {
	t.Helper()
	v := reflect.New(typ).Elem()
	switch typ.Kind() {
	case reflect.String:
		v.SetString("x")
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Pointer:
		v.Set(reflect.New(typ.Elem()))
	case reflect.Slice:
		v.Set(reflect.MakeSlice(typ, 1, 1))
	case reflect.Map:
		v.Set(reflect.MakeMap(typ))
		v.SetMapIndex(reflect.Zero(typ.Key()), reflect.Zero(typ.Elem()))
	default:
		t.Fatalf("setValueOf: no value for %s", typ)
	}
	return v
}

// With WARDYN_PROXY_RESPONSE_SCRUB on, setup names each claimed runner connected here whose caps do not name
// scrub_responses, one row per runner. A runner that names it, an unclaimed one, one not connected here and the
// switch off say nothing.
func TestScrubRefusedRunnerChecks(t *testing.T) {
	rows := map[uuid.UUID]types.Runner{}
	s := &Server{cfg: Config{ScrubProxyResponses: true, Store: listedRunners{ownedRunners: ownedRunners{rows: rows}}}}
	s.runnerStreams.subs = map[uuid.UUID]runnerEndpoint{}
	install := func(name string, state types.RunnerState, settings []string) uuid.UUID {
		id := uuid.New()
		rows[id] = types.Runner{ID: id, Owner: capsOwner, Name: name, State: state}
		data, err := json.Marshal(runnerwire.Caps{ProxySettings: settings, Version: "test"})
		if err != nil {
			t.Fatal(err)
		}
		sub := remote.New(id.String(), &capsTransport{online: true}, remote.Options{})
		sub.HandleEvent(runnerwire.Event{Kind: runnerwire.EventCaps, Data: data})
		s.runnerStreams.subs[id] = runnerEndpoint{sub: sub, link: &remote.Link{}}
		return id
	}
	old := install("old-mac", types.RunnerClaimed, nil)
	install("new-mac", types.RunnerClaimed, runnerwire.ProxySettings)
	install("waiting", types.RunnerUnclaimed, nil)
	away := uuid.New()
	rows[away] = types.Runner{ID: away, Owner: capsOwner, Name: "away", State: types.RunnerClaimed}

	want := SetupCheck{ID: "scrub_refused:" + old.String(), Label: "Response scrub: old-mac", Status: "warn",
		Detail: "Runs with a credential the organisation adds, which is most runs since a model credential counts, are REFUSED on old-mac" +
			" while WARDYN_PROXY_RESPONSE_SCRUB is on: its wardyn-runnerd is too old to scrub responses at its proxy. Other runs start there unscrubbed.",
		Fix: "Upgrade wardyn-runnerd on that computer to 0.10 or later. Setting WARDYN_PROXY_RESPONSE_SCRUB=false helps only new runs and" +
			" revives of runs stored without the scrub; a run already stored with it is still refused there until the upgrade."}
	if got := s.scrubRefusedRunnerChecks(capsCtx); len(got) != 1 || got[0] != want {
		t.Fatalf("checks = %+v, want only %+v", got, want)
	}
	s.cfg.ScrubProxyResponses = false
	if got := s.scrubRefusedRunnerChecks(capsCtx); len(got) != 0 {
		t.Fatalf("switch off: checks = %+v, want none", got)
	}
}
