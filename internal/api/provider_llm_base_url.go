// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"cmp"
	"strings"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// envLLMBaseURL is the one variable an app that brings its own model SDK reads
// to find the brokered model route, whatever workload the run carries. It names
// no vendor, so it is not a harness's own setting and changes no harness run:
// the harness variables (ANTHROPIC_BASE_URL, WARDYN_CODEX_BASE_URL) are set, or
// left to the image, exactly as before. It holds a route base only, never a
// credential: the placeholder key stays a placeholder and the proxy adds the
// real one on the brokered route.
var envLLMBaseURL = modelEnvVar("WARDYN_LLM_BASE_URL")

// brokeredRoute is the proxy's local /wardyn/llm/<family> route on proxyURL.
// The proxy matches single-slash prefixes only, so a proxy URL that ends in a
// slash (an accepted override) is trimmed before the path is joined.
func brokeredRoute(proxyURL, family string) string {
	return strings.TrimRight(proxyURL, "/") + "/wardyn/llm/" + family
}

// llmBaseChoice picks the run's one WARDYN_LLM_BASE_URL across its lanes. The
// first lane with a configured provider on a brokered route wins; only when no
// lane has one does the first unserved lane's route stand, so an SDK pointed
// at it gets the proxy's explanatory refusal instead of nothing. A subscription,
// Bedrock or Azure lane has no brokered route and contributes nothing.
type llmBaseChoice struct{ configured, unserved string }

// note considers lane, run as agent, once its env arm has run.
func (c *llmBaseChoice) note(lane providerLane, agent, proxyURL string) {
	if k := lane.chosen; k != nil && (k.provider.Kind == types.ModelProviderAnthropicSubscription || k.provider.Kind.IsBedrock() || k.provider.Kind == types.ModelProviderAzureFoundry) {
		return
	}
	var base string
	switch agent {
	case "claude-code":
		base = brokeredRoute(proxyURL, "anthropic")
	case "codex-cli":
		base = codexBaseURL(proxyURL, lane.key.upstream)
	default:
		return
	}
	switch {
	case lane.chosen != nil && c.configured == "":
		c.configured = base
	case lane.chosen == nil && c.unserved == "":
		c.unserved = base
	}
}

// apply sets the variable from what note saw, and nothing when it saw no route.
func (c llmBaseChoice) apply(sandboxEnv map[string]string) {
	if base := cmp.Or(c.configured, c.unserved); base != "" {
		sandboxEnv[envLLMBaseURL] = base
	}
}
