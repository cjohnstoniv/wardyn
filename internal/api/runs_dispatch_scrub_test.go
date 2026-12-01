// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/remote"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// With the switch on, a run whose proxy holds no credential writes no scrub key, so a runner that predates the
// setting still starts it; a run whose proxy holds one carries the key, and that runner refuses it.
func TestScrubResponsesOnlyForARunWithACredential(t *testing.T) {
	old := runnerwire.Caps{ProxySettings: slices.DeleteFunc(slices.Clone(runnerwire.ProxySettings),
		func(s string) bool { return s == runnerwire.ProxySettingScrubResponses })}
	none := runner.ProxyConfig{}
	injected := runner.ProxyConfig{Injection: []runner.InjectionGrant{{}}}
	gitPAT := runner.ProxyConfig{GitGrants: map[string]uuid.UUID{"git.example.com": uuid.New()}}
	signed := runner.ProxyConfig{AWSSigV4: &proxy.AWSSigV4Config{}}
	headers := runner.ProxyConfig{LLMHeaders: map[string]map[string]string{"api.example.com": {"x-key": "v"}}}
	upstream := runner.ProxyConfig{UpstreamProxyURL: "http://corp-proxy:3128"}
	grant := []types.CredentialGrant{{ID: uuid.New()}}
	for _, tc := range []struct {
		name   string
		on     bool
		pc     runner.ProxyConfig
		grants []types.CredentialGrant
		want   bool
	}{
		{"no credential", true, none, nil, false},
		{"switch off", false, injected, grant, false},
		{"an injection", true, injected, nil, true},
		{"a git grant", true, gitPAT, nil, true},
		{"AWS re-signing", true, signed, nil, true},
		{"model provider headers", true, headers, nil, true},
		{"an upstream proxy", true, upstream, nil, true},
		{"a grant row only", true, none, grant, true},
	} {
		pc := tc.pc
		pc.ScrubResponses = scrubResponsesFor(tc.on, tc.pc, tc.grants)
		if pc.ScrubResponses != tc.want {
			t.Errorf("%s: ScrubResponses = %v, want %v", tc.name, pc.ScrubResponses, tc.want)
		}
		err := remote.CheckProxySettings(old, pc)
		var pse *remote.ProxySettingError
		switch {
		case tc.want && (!errors.As(err, &pse) || pse.Setting != runnerwire.ProxySettingScrubResponses):
			t.Errorf("%s: an older runner's check = %v, want it refused for %s", tc.name, err, runnerwire.ProxySettingScrubResponses)
		case !tc.want && err != nil && errors.As(err, &pse) && pse.Setting == runnerwire.ProxySettingScrubResponses:
			t.Errorf("%s: an older runner refused the scrub on a run with nothing to scrub: %v", tc.name, err)
		}
	}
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
		Detail: "Runs with a credential, which is most runs since a model credential counts, are REFUSED on old-mac" +
			" while WARDYN_PROXY_RESPONSE_SCRUB is on: its wardyn-runnerd is too old to scrub responses at its proxy.",
		Fix: "Upgrade wardyn-runnerd on that computer to 0.10 or later, or set WARDYN_PROXY_RESPONSE_SCRUB=false."}
	if got := s.scrubRefusedRunnerChecks(capsCtx); len(got) != 1 || got[0] != want {
		t.Fatalf("checks = %+v, want only %+v", got, want)
	}
	s.cfg.ScrubProxyResponses = false
	if got := s.scrubRefusedRunnerChecks(capsCtx); len(got) != 0 {
		t.Fatalf("switch off: checks = %+v, want none", got)
	}
}
