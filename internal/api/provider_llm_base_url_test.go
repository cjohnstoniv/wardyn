// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"testing"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// dispatchCommandLanes is dispatchLanes for a command workload (task mode exec),
// the shape of an app that brings its own model SDK.
func dispatchCommandLanes(t *testing.T, rows harnessRows) map[string]string {
	t.Helper()
	h, st, _, _, _ := twoKeyLanes(t)
	captured := &laneCaptureStore{}
	h.srv.cfg.Store = captured
	env := map[string]string{}
	_, ok := h.srv.resolveLLMInjections(context.Background(), st.run, dispatchParams{TaskMode: "exec", Harnesses: rows},
		&types.RunPolicySpec{}, env, nil, "http://wardyn-proxy:3128", artifactRedirectPlan{}, false, st.site, true, false, bedrockCredUngraded())
	if !ok {
		t.Fatal("dispatch refused the run")
	}
	return env
}

// A command run that carries harnesses has a model lane, so it gets the
// brokered route base; the run's own agent is first and keeps it
// when a second harness brings its own route. The harness's own base URL name
// is not set, so no harness run changes.
func TestLLMBaseURL_CommandWorkloadWithModelLane(t *testing.T) {
	_, _, _, _, rows := twoKeyLanes(t)
	env := dispatchCommandLanes(t, rows)
	if got, want := env[envLLMBaseURL], "http://wardyn-proxy:3128/wardyn/llm/anthropic"; got != want {
		t.Errorf("WARDYN_LLM_BASE_URL = %q, want %q", got, want)
	}
	if v, set := env[envAnthropicBaseURL]; set {
		t.Errorf("ANTHROPIC_BASE_URL = %q, want it unset", v)
	}
	if env[envAnthropicAPIKey] != "wardyn-proxy-injected" {
		t.Errorf("the key stays the placeholder, got %q", env[envAnthropicAPIKey])
	}
}

// A command run with no harness has no model lane: nothing is set.
func TestLLMBaseURL_CommandWorkloadWithoutModelLane(t *testing.T) {
	env := dispatchCommandLanes(t, nil)
	if v, set := env[envLLMBaseURL]; set {
		t.Errorf("WARDYN_LLM_BASE_URL = %q on a run with no model lane, want it unset", v)
	}
}

// An unserved primary does not mask a live secondary: the secondary's route is
// the only usable one, so the variable holds it.
func TestLLMBaseURL_UnservedPrimaryLiveSecondary(t *testing.T) {
	h, st, _, b, _ := twoKeyLanes(t)
	st.run.ModelProviderID = ""
	rows := harnessRows{{Harness: "claude-code", Starts: true}, {Harness: laneSecondHarness, ModelProviderID: b.ID}}
	_, env, _, ok := dispatchLanes(t, h, st, rows, &types.RunPolicySpec{}, nil)
	if !ok {
		t.Fatal("dispatch refused the run")
	}
	if got, want := env[envLLMBaseURL], "http://wardyn-proxy:3128/wardyn/llm/openai/v1"; got != want {
		t.Errorf("WARDYN_LLM_BASE_URL = %q, want %q", got, want)
	}
}

func testLane(kind types.ModelProviderKind) providerLane {
	return providerLane{chosen: &chosenProvider{provider: types.ModelProvider{Kind: kind}}}
}

// A primary with no brokered route (Bedrock, subscription) contributes nothing,
// so a live secondary's route is kept; with no route at all the variable is unset.
func TestLLMBaseURL_NonBrokeredPrimary(t *testing.T) {
	const proxy = "http://p:3128"
	for _, kind := range []types.ModelProviderKind{types.ModelProviderBedrockBearer, types.ModelProviderAnthropicSubscription, types.ModelProviderAzureFoundry} {
		var c llmBaseChoice
		c.note(testLane(kind), "claude-code", proxy)
		env := map[string]string{}
		c.apply(env)
		if v, set := env[envLLMBaseURL]; set {
			t.Errorf("%s lane alone set WARDYN_LLM_BASE_URL = %q", kind, v)
		}
		c.note(testLane(types.ModelProviderOpenAIAPIKey), "codex-cli", proxy)
		c.apply(env)
		if got, want := env[envLLMBaseURL], proxy+"/wardyn/llm/openai/v1"; got != want {
			t.Errorf("%s primary with a live secondary: WARDYN_LLM_BASE_URL = %q, want %q", kind, got, want)
		}
	}
}

// With every lane unserved, the first one's route stands; a configured lane
// beats an unserved one whatever the order.
func TestLLMBaseURL_UnservedFallbackAndOrder(t *testing.T) {
	var c llmBaseChoice
	c.note(providerLane{}, "claude-code", "http://p:3128")
	env := map[string]string{}
	c.apply(env)
	if got, want := env[envLLMBaseURL], "http://p:3128/wardyn/llm/anthropic"; got != want {
		t.Errorf("all unserved: WARDYN_LLM_BASE_URL = %q, want %q", got, want)
	}
	c.note(testLane(types.ModelProviderOpenAIAPIKey), "codex-cli", "http://p:3128")
	c.note(testLane(types.ModelProviderAnthropicAPIKey), "claude-code", "http://p:3128")
	c.apply(env)
	if got, want := env[envLLMBaseURL], "http://p:3128/wardyn/llm/openai/v1"; got != want {
		t.Errorf("first configured lane: WARDYN_LLM_BASE_URL = %q, want %q", got, want)
	}
}

// A proxy URL that ends in a slash must not make a //wardyn/ route the proxy
// does not match: both families, and the codex base that shares the join.
func TestLLMBaseURL_SlashTerminatedProxyURL(t *testing.T) {
	const proxy = "http://p:3128/"
	for agent, want := range map[string]string{"claude-code": "http://p:3128/wardyn/llm/anthropic", "codex-cli": "http://p:3128/wardyn/llm/openai/v1"} {
		var c llmBaseChoice
		c.note(testLane(types.ModelProviderAnthropicAPIKey), agent, proxy)
		env := map[string]string{}
		c.apply(env)
		if env[envLLMBaseURL] != want {
			t.Errorf("%s: WARDYN_LLM_BASE_URL = %q, want %q", agent, env[envLLMBaseURL], want)
		}
	}
	if got, want := codexBaseURL(proxy, "https://gw.example/openai"), "http://p:3128/wardyn/llm/openai"; got != want {
		t.Errorf("codexBaseURL with an upstream prefix = %q, want %q", got, want)
	}
}
