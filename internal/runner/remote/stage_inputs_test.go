// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package remote_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/runner/remote"
	"github.com/cjohnstoniv/wardyn/internal/runner/substrate"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire"
	"github.com/cjohnstoniv/wardyn/internal/runnerwire/runnertest"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

func stageInputsCaps(stage bool) json.RawMessage {
	data, _ := json.Marshal(runnerwire.Caps{Version: "0.11.0", StageInputs: stage,
		Support: substrate.ClassSupport{Classes: []types.ConfinementClass{types.CC1}}})
	return data
}

// A runner that does not advertise staging is refused before anything reaches the wire.
func TestStageInputs_RefusedWithoutCaps(t *testing.T) {
	ref := placement.RunnerRefPrefix(rid) + "ctr-1"
	for name, caps := range map[string]json.RawMessage{"without the capability": stageInputsCaps(false), "no caps": nil} {
		t.Run(name, func(t *testing.T) {
			var calls gatedCalls
			org := gatedOrg(t, rid, caps, &calls, gatedNeverAnswer)
			_, err := org.StageInputs(ctxT(t), ref, uuid.New(), 1)
			if err == nil || !strings.Contains(err.Error(), remote.StageInputsUnsupportedMsg) {
				t.Fatalf("StageInputs = %v, want the upgrade sentence", err)
			}
			if got := calls.all(); len(got) != 0 {
				t.Fatalf("the refused staging reached the runner: %v", got)
			}
		})
	}
}

// A runner that advertises it is sent the count and the ref, and no argv and no run id.
func TestStageInputs_SendsCountAndNoRunID(t *testing.T) {
	ref := placement.RunnerRefPrefix(rid) + "ctr-1"
	var calls gatedCalls
	org := gatedOrg(t, rid, stageInputsCaps(true), &calls, func(context.Context, *runnerwire.Peer, uint32, string, json.RawMessage) (any, error) {
		return runnerwire.StageInputsResult{ExitCode: 15}, nil
	})
	runID := uuid.New()
	code, err := org.StageInputs(ctxT(t), ref, runID, 2)
	if err != nil || code != 15 {
		t.Fatalf("StageInputs = %d, %v; want 15, nil", code, err)
	}
	got := calls.all()
	if len(got) != 1 || got[0].method != runnerwire.MethodStageInputs {
		t.Fatalf("calls = %v, want one %s", got, runnerwire.MethodStageInputs)
	}
	if strings.Contains(string(got[0].args), runID.String()) || strings.Contains(string(got[0].args), "argv") {
		t.Errorf("the call carries the run id or an argv: %s", got[0].args)
	}
	var sent runnerwire.StageInputsArgs
	if err := json.Unmarshal(got[0].args, &sent); err != nil || sent.Count != 2 || sent.Ref != ref {
		t.Errorf("args = %+v (%v), want count 2 for %s", sent, err, ref)
	}
}

// A create that asks for the inputs volume is refused on a runner that would drop the field, and goes to one that
// advertises it; a create without inputs is never refused by this check. A runner that has reported no caps yet is
// refused as offline before anything is sent, as every create is (its caps are never guessed).
func TestCreateSandbox_InputBytesRefusedWithoutCaps(t *testing.T) {
	withInputs := func(s *runner.SandboxSpec) { s.InputBytes = 1 << 20 }
	for name, tc := range map[string]struct {
		caps    json.RawMessage
		mut     func(*runner.SandboxSpec)
		refused bool
	}{
		"older runner, inputs":    {stageInputsCaps(false), withInputs, true},
		"no caps, inputs":         {nil, withInputs, true},
		"older runner, no inputs": {stageInputsCaps(false), nil, false},
		"capable runner, inputs":  {stageInputsCaps(true), withInputs, false},
	} {
		t.Run(name, func(t *testing.T) {
			var calls gatedCalls
			org := gatedOrg(t, rid, tc.caps, &calls, func(context.Context, *runnerwire.Peer, uint32, string, json.RawMessage) (any, error) {
				return runnerwire.CreateSandboxResult{Sandbox: runner.Sandbox{Ref: placement.RunnerRefPrefix(rid) + "ctr-1"}}, nil
			})
			_, err := org.CreateSandbox(ctxT(t), gatedHoldSpec(func(s *runner.SandboxSpec) {
				s.GateAgent = false
				if tc.mut != nil {
					tc.mut(s)
				}
			}))
			if tc.refused {
				want := err != nil && strings.Contains(err.Error(), remote.StageInputsUnsupportedMsg)
				if tc.caps == nil {
					want = errors.Is(err, runner.ErrRunnerOffline)
				}
				if !want || len(calls.all()) != 0 {
					t.Fatalf("create = %v after %d calls, want the upgrade sentence (the runner offline with no caps) and none", err, len(calls.all()))
				}
				return
			}
			if err != nil {
				t.Fatalf("create = %v", err)
			}
		})
	}
}

// An older runner is refused a run whose proxy serves inputs, with the sentence naming the setting.
func TestCheckProxySettings_RunInputs(t *testing.T) {
	pc := runner.ProxyConfig{RunInputs: true}
	old := runnerwire.Caps{ProxySettings: []string{runnerwire.ProxySettingNoNetwork}}
	err := remote.CheckProxySettings(old, pc)
	var pe *remote.ProxySettingError
	if !errors.As(err, &pe) || pe.Setting != runnerwire.ProxySettingRunInputs ||
		err.Error() != "this runner's wardyn-runnerd is too old for run_inputs; upgrade it" {
		t.Fatalf("older runner: %v", err)
	}
	if err := remote.CheckProxySettings(runnerwire.Caps{ProxySettings: runnerwire.ProxySettings}, pc); err != nil {
		t.Errorf("a runner that names run_inputs was refused: %v", err)
	}
	if err := remote.CheckProxySettings(old, runner.ProxyConfig{}); err != nil {
		t.Errorf("a run without inputs was refused: %v", err)
	}
}

// An older runner is refused a run whose Azure DevOps gate signs the Azure CLI in, with the sentence naming the setting.
func TestCheckProxySettings_ADOCLITenant(t *testing.T) {
	pc := runner.ProxyConfig{ADOGrant: &proxy.ADOGrantConfig{Organization: "acme", Hosts: []string{"dev.azure.com"}, CLITenantID: "t"}}
	old := runnerwire.Caps{ProxySettings: []string{runnerwire.ProxySettingNoNetwork}}
	err := remote.CheckProxySettings(old, pc)
	var pe *remote.ProxySettingError
	if !errors.As(err, &pe) || pe.Setting != runnerwire.ProxySettingADOCLITenant ||
		err.Error() != "this runner's wardyn-runnerd is too old for ado_cli_tenant; upgrade it" {
		t.Fatalf("older runner: %v", err)
	}
	if err := remote.CheckProxySettings(runnerwire.Caps{ProxySettings: runnerwire.ProxySettings}, pc); err != nil {
		t.Errorf("a runner that names ado_cli_tenant was refused: %v", err)
	}
	gate := runner.ProxyConfig{ADOGrant: &proxy.ADOGrantConfig{Organization: "acme", Hosts: []string{"dev.azure.com"}}}
	if err := remote.CheckProxySettings(old, gate); err != nil {
		t.Errorf("a gate without the field was refused: %v", err)
	}
}

// A pool member is placeable for inputs only when it advertises both stage_inputs and the run_inputs proxy setting:
// either one alone is a member create would refuse.
func TestAdvertised_StagesInputsNeedsBothBits(t *testing.T) {
	for name, tc := range map[string]struct {
		stage    bool
		settings []string
		want     bool
	}{
		"both":              {true, []string{runnerwire.ProxySettingRunInputs}, true},
		"stage_inputs only": {true, []string{runnerwire.ProxySettingNoNetwork}, false},
		"run_inputs only":   {false, []string{runnerwire.ProxySettingRunInputs}, false},
		"neither":           {false, nil, false},
	} {
		t.Run(name, func(t *testing.T) {
			rig := runnertest.NewRig(t, rid)
			data, _ := json.Marshal(runnerwire.Caps{Version: "0.11.0", StageInputs: tc.stage, ProxySettings: tc.settings,
				Support: substrate.ClassSupport{Classes: []types.ConfinementClass{types.CC1}}})
			rig.Sub.HandleEvent(runnerwire.Event{Kind: runnerwire.EventCaps, Data: data})
			f, ok := rig.Sub.Advertised()
			if !ok || f.StagesInputs != tc.want {
				t.Fatalf("Advertised = %+v, %v; want StagesInputs %v", f, ok, tc.want)
			}
		})
	}
}

// A runner whose proxy image is not its release's withholds run inputs, and its facts say why, with the digest remedy
// only from 0.11.0-rc.12. The caps are built as wardyn-runnerd builds them (production_caps.go, runtime_extras.go): an
// unproven image drops run_inputs, trace and ado_cli_tenant from the settings and clears stage_inputs, so neither bit
// is set; a proven one names them all and sets stage_inputs. A runner that names run_inputs, predates it, or names no
// proxy settings at all (a folders-only runner) says nothing.
func TestAdvertisedInputsWithheldNamesTheProxyImage(t *testing.T) {
	unproven := slices.DeleteFunc(slices.Clone(runnerwire.ProxySettings), func(s string) bool {
		return s == runnerwire.ProxySettingRunInputs || s == runnerwire.ProxySettingTrace || s == runnerwire.ProxySettingADOCLITenant
	})
	proven := func(version string) runnerwire.Caps {
		return runnerwire.Caps{Version: version, StageInputs: true, ProxySettings: slices.Clone(runnerwire.ProxySettings), TraceProxyImage: runner.ReleaseProxyImage(version)}
	}
	for _, c := range []struct {
		name                 string
		caps                 runnerwire.Caps
		withheld, digestHint bool
	}{
		{name: "rc.12 runner, unproven image", caps: runnerwire.Caps{Version: "0.11.0-rc.12", ProxySettings: unproven}, withheld: true, digestHint: true},
		{name: "rc.11 runner, unproven image", caps: runnerwire.Caps{Version: "0.11.0-rc.11", ProxySettings: unproven}, withheld: true},
		{name: "rc.12 runner, proven image", caps: proven("0.11.0-rc.12")},
		{name: "rc.11 runner, proven image", caps: proven("0.11.0-rc.11")},
		{name: "before the setting", caps: runnerwire.Caps{Version: "0.11.0-rc.10", ProxySettings: unproven}},
		{name: "names no proxy settings", caps: runnerwire.Caps{Version: "0.11.0-rc.12"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			rig := runnertest.NewRig(t, rid)
			caps := c.caps
			caps.Support = substrate.ClassSupport{Classes: []types.ConfinementClass{types.CC1}}
			data, _ := json.Marshal(caps)
			rig.Sub.HandleEvent(runnerwire.Event{Kind: runnerwire.EventCaps, Data: data})
			f, ok := rig.Sub.Advertised()
			if !ok || (f.InputsWithheld != "") != c.withheld || f.StagesInputs != caps.StageInputs ||
				strings.Contains(f.InputsWithheld, "by the release digest)") != c.digestHint ||
				(c.withheld && !strings.Contains(f.InputsWithheld, "proxy image cannot carry "+runnerwire.ProxySettingRunInputs)) ||
				f.InputsWithheld != remote.InputsWithheld(caps) {
				t.Fatalf("Advertised = %q (stages %v), %v; want withheld %v with digest remedy %v", f.InputsWithheld, f.StagesInputs, ok, c.withheld, c.digestHint)
			}
		})
	}
}
