// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/google/uuid"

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

// A revive turns the scrub on, with the switch on, where the run's runner carries it (a move's destination, an
// upgraded runner) or the run is on organisation infrastructure; an old runner, or one unknown here, replays the
// stored bit. With the switch off a revive turns nothing on.
func TestReviveScrubs(t *testing.T) {
	s, old, capable := scrubServer(t)
	unknown := uuid.New()
	for _, tc := range []struct {
		name   string
		on     bool
		runner *uuid.UUID
		want   bool
	}{
		{"organisation infrastructure", true, nil, true},
		{"a capable runner", true, &capable, true},
		{"an old runner", true, &old, false},
		{"a runner unknown here", true, &unknown, false},
		{"switch off", false, &capable, false},
	} {
		s.cfg.ScrubProxyResponses = tc.on
		if got := s.reviveScrubs(types.AgentRun{RunnerID: tc.runner}); got != tc.want {
			t.Errorf("%s: reviveScrubs = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// proxyCredentialFields are the runner.ProxyConfig fields that give the proxy a credential the organisation knows of;
// proxyOtherFields are the rest. Policy is classified on its own: only its LLM inspection corpus counts.
var (
	proxyCredentialFields = []string{"Injection", "GitGrants", "PATGrants", "ADOGrant", "AzureGates", "GitHubAPI", "AzureARM",
		"AWSSigV4", "KubeAPI", "BrokeredPATGrantIDs", "ResidentMints", "UpstreamProxyURL", "HarnessCredentials", "ViaOrgRoutes",
		"MCPServers", "LLMHeaders", "GatewayIdentity", "DesktopSignins"}
	proxyOtherFields = []string{"RunToken", "ControlPlaneURL", "ControlPlaneCAPEM", "ControlPlanePeerID", "MITMCACertPEM",
		"MITMCAKeyPEM", "MITMHosts", "MITMLLM", "GitPushWithheld", "TrustedCAPEM", "InternalHosts", "UpstreamProxyNoProxy",
		"LLMUpstreams", "LLMChannelHosts", "LLMUnavailableDetail", "Unattended", "ScrubResponses", "CanonicalPushRepos",
		"PushHoldRemovals", "Attribution", "PushRuleSets", "PushRuleBase", "HarnessToolRules", "MCPBindings", "VM", "PortRule",
		"EgressCandidate", "ForgeHosts", "LocalModels", "ModelLimit", "MCPApproveEach", "ActivityIgnoreHosts", "NoNetwork", "Outage"}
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
		Fix: "Upgrade wardyn-runnerd on that computer to 0.10 or later, or set WARDYN_PROXY_RESPONSE_SCRUB=false."}
	if got := s.scrubRefusedRunnerChecks(capsCtx); len(got) != 1 || got[0] != want {
		t.Fatalf("checks = %+v, want only %+v", got, want)
	}
	s.cfg.ScrubProxyResponses = false
	if got := s.scrubRefusedRunnerChecks(capsCtx); len(got) != 0 {
		t.Fatalf("switch off: checks = %+v, want none", got)
	}
}
