// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"testing"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// inspectableGateStore is the smallest store enforceInspectableLLM's refusal
// path touches: failAndRevoke CASes the run STARTING -> FAILED.
type inspectableGateStore struct {
	unsupportedRunStore
	failed bool
}

func (s *inspectableGateStore) UpdateRunStateIf(_ context.Context, _ uuid.UUID, _, to types.RunState) (bool, error) {
	if to == types.RunFailed {
		s.failed = true
	}
	return true, nil
}

// TestEnforceInspectableLLM_BedrockBearerIsOpaque. require_inspectable_llm is a
// runtime guarantee (policy.go) and THREAT-MODEL 5.1a promises a strict
// operator that an opaque-transport run fails closed at schedule time, with
// "Bedrock stays opaque regardless". The Bedrock BEARER sub-mode gets no
// exemption for being proxy-injected + MITM'd: MITM only makes the body
// readable. There is no Bedrock extractor (contentscan.Extract covers
// anthropic.messages / openai.chat / generic / mcp.jsonrpc) and channelForHost
// maps a bedrock-runtime host to ChannelGeneric, which classifyLLM treats as
// not prompt-bearing, so admitting such a run as "inspectable" would give it
// zero scan coverage.
func TestEnforceInspectableLLM_BedrockBearerIsOpaque(t *testing.T) {
	strict := &types.RunPolicySpec{LLMInspection: &types.LLMInspectionSpec{
		Mode: "alert", DetectSecrets: true, RequireInspectableLLM: true, InterceptTLS: true,
	}}
	cases := map[string]llmTransport{
		"bedrock bearer": {bedrockReady: true, bedrock: bedrockAuth{ready: true, bearer: true}, injectBedrockBearer: true},
		"bedrock sigv4":  {bedrockReady: true, bedrock: bedrockAuth{ready: true}},
	}
	for name, llm := range cases {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			st := &inspectableGateStore{}
			srv := New(baseTestConfig(h, st))
			run := types.AgentRun{ID: uuid.New(), Agent: "claude-code", State: types.RunStarting}

			if srv.enforceInspectableLLM(context.Background(), run, strict, llm, nil) {
				t.Fatalf("%s: enforceInspectableLLM admitted an opaque Bedrock transport under require_inspectable_llm", name)
			}
			if !st.failed {
				t.Errorf("%s: the run was not failed closed", name)
			}
		})
	}
}

// TestEnforceInspectableLLM_InspectableStillAdmitted keeps the guard honest:
// the api-key path this gate exists to permit is unaffected.
func TestEnforceInspectableLLM_InspectableStillAdmitted(t *testing.T) {
	h := newHarness(t)
	st := &inspectableGateStore{}
	srv := New(baseTestConfig(h, st))
	run := types.AgentRun{ID: uuid.New(), Agent: "claude-code", State: types.RunStarting}
	strict := &types.RunPolicySpec{LLMInspection: &types.LLMInspectionSpec{
		Mode: "alert", DetectSecrets: true, RequireInspectableLLM: true, InterceptTLS: true,
	}}

	if !srv.enforceInspectableLLM(context.Background(), run, strict, llmTransport{}, []types.RunHarness{{Harness: "claude-code"}}) {
		t.Fatal("the inspectable api-key transport must still be admitted")
	}
	if st.failed {
		t.Error("an inspectable transport must not be failed closed")
	}
}

// The validator trims and case-folds llm_inspection.mode, so dispatch must read it the same way: " off" is off
// and provisions no MITM, and a whitespace-only mode is no mode.
func TestLLMInspectionModeIsReadTrimmedAtDispatch(t *testing.T) {
	for _, tc := range []struct {
		mode string
		want bool
	}{{"alert", true}, {" block ", true}, {"off", false}, {" off", false}, {"OFF ", false}, {"  ", false}, {"", false}} {
		spec := &types.RunPolicySpec{LLMInspection: &types.LLMInspectionSpec{InterceptTLS: true, Mode: tc.mode}}
		if got := llmInspectMITMEnabled(spec); got != tc.want {
			t.Errorf("llmInspectMITMEnabled(mode %q) = %v, want %v", tc.mode, got, tc.want)
		}
	}
	st := &inspectableGateStore{}
	srv := New(baseTestConfig(newHarness(t), st))
	spec := &types.RunPolicySpec{LLMInspection: &types.LLMInspectionSpec{Mode: " off", RequireInspectableLLM: true}}
	if !srv.enforceInspectableLLM(context.Background(), types.AgentRun{ID: uuid.New()}, spec, llmTransport{bedrockReady: true}, nil) || st.failed {
		t.Error(`require_inspectable_llm with mode " off" failed a Bedrock run, though inspection is off`)
	}
}

// A harness whose model route has no prompt extractor is refused under require_inspectable_llm, whether it is the
// run's own agent or another harness of the set; an inspectable harness, or the same harness without the policy,
// is admitted. A run that starts no agent is not asked.
func TestEnforceInspectableLLM_ResponsesRouteHarnessIsOpaque(t *testing.T) {
	strict := &types.RunPolicySpec{LLMInspection: &types.LLMInspectionSpec{
		Mode: "alert", DetectSecrets: true, RequireInspectableLLM: true, InterceptTLS: true,
	}}
	lenient := &types.RunPolicySpec{LLMInspection: &types.LLMInspectionSpec{Mode: "alert", InterceptTLS: true}}
	for name, tc := range map[string]struct {
		policy    *types.RunPolicySpec
		harnesses []types.RunHarness
		admitted  bool
	}{
		"primary":                {strict, []types.RunHarness{{Harness: "codex-cli"}}, false},
		"secondary":              {strict, []types.RunHarness{{Harness: "claude-code"}, {Harness: "codex-cli", ModelProviderID: "p"}}, false},
		"inspectable harnesses":  {strict, []types.RunHarness{{Harness: "claude-code"}}, true},
		"policy does not ask":    {lenient, []types.RunHarness{{Harness: "codex-cli"}}, true},
		"no model-calling agent": {strict, nil, true},
	} {
		t.Run(name, func(t *testing.T) {
			st := &inspectableGateStore{}
			srv := New(baseTestConfig(newHarness(t), st))
			run := types.AgentRun{ID: uuid.New(), Agent: "codex-cli", State: types.RunStarting}
			if got := srv.enforceInspectableLLM(context.Background(), run, tc.policy, llmTransport{}, tc.harnesses); got != tc.admitted {
				t.Fatalf("admitted = %v, want %v", got, tc.admitted)
			}
			if st.failed == tc.admitted {
				t.Errorf("run failed = %v, want %v", st.failed, !tc.admitted)
			}
		})
	}
}

// Which harnesses the gate reads: a model run's whole set, none for a plain command, a sign-in task or an adopted pod.
func TestModelCallHarnesses(t *testing.T) {
	pairs := []types.RunHarness{{Harness: "codex-cli"}}
	for name, tc := range map[string]struct {
		run  types.AgentRun
		p    dispatchParams
		want int
	}{
		"agent run":              {types.AgentRun{Agent: "codex-cli"}, dispatchParams{}, 1},
		"plain command":          {types.AgentRun{Agent: "codex-cli"}, dispatchParams{TaskMode: "exec"}, 0},
		"command with harnesses": {types.AgentRun{Agent: "codex-cli"}, dispatchParams{TaskMode: "exec", Harnesses: pairs}, 1},
		"sign-in task":           {types.AgentRun{Agent: "codex-cli", Task: harnessLoginTask}, dispatchParams{}, 0},
		"adopted pod":            {types.AgentRun{Agent: "codex-cli", PodAdoption: &types.RunPodAdoption{}}, dispatchParams{}, 0},
	} {
		if got := modelCallHarnesses(tc.run, tc.p, pairs); len(got) != tc.want {
			t.Errorf("%s: %d harnesses, want %d", name, len(got), tc.want)
		}
	}
}

// The real LLM phase refuses a required-inspection run whose own agent is on the Responses route, before any
// credential is authored, and admits the same policy for claude-code.
func TestResolveLLMInjections_RefusesAResponsesRouteAgentUnderRequiredInspection(t *testing.T) {
	strict := types.RunPolicySpec{LLMInspection: &types.LLMInspectionSpec{
		Mode: "alert", DetectSecrets: true, RequireInspectableLLM: true, InterceptTLS: true,
	}}
	for agent, admitted := range map[string]bool{"codex-cli": false, "claude-code": true} {
		t.Run(agent, func(t *testing.T) {
			h, st, _ := subHarness(t, subProvider("claude"))
			st.run.Agent, st.run.ModelProviderID, st.site = agent, "", types.SiteConfig{}
			policy := strict
			_, ok := h.srv.resolveLLMInjections(context.Background(), st.run, dispatchParams{}, &policy, map[string]string{}, nil, "",
				artifactRedirectPlan{}, false, st.site, true, false, bedrockCredUngraded())
			if ok != admitted || (!admitted && st.failed != inspectableRouteRefusal) {
				t.Errorf("ok = %v, failure hint %q, want ok = %v and, if refused, the route refusal", ok, st.failed, admitted)
			}
		})
	}
}
