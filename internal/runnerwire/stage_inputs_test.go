// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package runnerwire

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/runner"
)

// The call carries a generation, a ref and a count, and no argv and no run id: the runner knows both.
func TestStageInputsArgs_RoundTrip(t *testing.T) {
	in := StageInputsArgs{ExecutionGeneration: uuid.New(), Ref: "ref-1", Count: 3}
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	var out StageInputsArgs
	if err := Unmarshal(b, &out); err != nil || out != in {
		t.Fatalf("round trip = %+v, %v; want %+v", out, err, in)
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(b, &keys); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"execution_generation", "ref", "count"} {
		delete(keys, k)
	}
	if len(keys) != 0 {
		t.Errorf("the args carry extra fields: %v", keys)
	}
	res, _ := json.Marshal(StageInputsResult{ExitCode: 15})
	if string(res) != `{"exit_code":15}` {
		t.Errorf("result = %s", res)
	}
}

// run_inputs is named for exactly a run whose proxy serves its inputs, and sits at its own index in ProxySettings.
func TestProxySettingsSet_RunInputs(t *testing.T) {
	if got := ProxySettingsSet(runner.ProxyConfig{}); len(got) != 0 {
		t.Fatalf("an empty config names %v", got)
	}
	if got := ProxySettingsSet(runner.ProxyConfig{RunInputs: true}); !slices.Equal(got, []string{ProxySettingRunInputs}) {
		t.Fatalf("a run with inputs names %v, want [%s]", got, ProxySettingRunInputs)
	}
	if last := ProxySettings[len(ProxySettings)-1]; last != ProxySettingRunInputs {
		t.Errorf("run_inputs is not the last setting: %s", last)
	}
	if ProxySettingRunInputs != "run_inputs" {
		t.Errorf("the setting's name is %q", ProxySettingRunInputs)
	}
}

// A runner that is not capable sends no key, so the bytes an older organisation reads are what they were.
func TestCaps_StageInputsOmittedWhenFalse(t *testing.T) {
	b, err := json.Marshal(Caps{})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "stage_inputs") {
		t.Errorf("caps without the capability carry the key: %s", b)
	}
	b, _ = json.Marshal(Caps{StageInputs: true})
	if !strings.Contains(string(b), `"stage_inputs":true`) {
		t.Errorf("caps with it omit the key: %s", b)
	}
}
