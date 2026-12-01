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

// setLLMBaseURL keeps the first lane's route.
func TestLLMBaseURL_FirstLaneKept(t *testing.T) {
	env := map[string]string{}
	setLLMBaseURL(env, "http://p/wardyn/llm/anthropic")
	setLLMBaseURL(env, "http://p/wardyn/llm/openai/v1")
	if env[envLLMBaseURL] != "http://p/wardyn/llm/anthropic" {
		t.Errorf("WARDYN_LLM_BASE_URL = %q, want the first lane's", env[envLLMBaseURL])
	}
}
