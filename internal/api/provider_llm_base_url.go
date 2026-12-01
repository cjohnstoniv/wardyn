// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// envLLMBaseURL is the one variable an app that brings its own model SDK reads
// to find the brokered model route, whatever workload the run carries. It names
// no vendor, so it is not a harness's own setting and changes no harness run:
// the harness variables (ANTHROPIC_BASE_URL, WARDYN_CODEX_BASE_URL) are set, or
// left to the image, exactly as before. It holds a route base only, never a
// credential: the placeholder key stays a placeholder and the proxy adds the
// real one on the brokered route alone.
var envLLMBaseURL = modelEnvVar("WARDYN_LLM_BASE_URL")

// setLLMBaseURL records base as the run's brokered model route, once: with
// several harness lanes the run's own agent comes first and keeps it. It is
// called only where the key and endpoint arm (and a run no provider serves)
// points a lane at the proxy's /wardyn/llm route. A subscription, Bedrock or
// Azure lane has no such route, so a run on one leaves the variable unset.
func setLLMBaseURL(sandboxEnv map[string]string, base string) {
	if _, set := sandboxEnv[envLLMBaseURL]; !set {
		sandboxEnv[envLLMBaseURL] = base
	}
}
