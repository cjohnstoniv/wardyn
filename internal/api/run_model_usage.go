// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// ModelUsageTokens are token counts exactly as the provider reported them. Anthropic and Bedrock count
// input without the cache tokens; OpenAI counts cached tokens inside input. The fields are kept apart and
// never added together, so a reader who wants one figure chooses it per vendor.
type ModelUsageTokens struct {
	InputTokens      int64 `json:"input_tokens"`
	OutputTokens     int64 `json:"output_tokens"`
	CacheReadTokens  int64 `json:"cache_read_tokens"`
	CacheWriteTokens int64 `json:"cache_write_tokens"`
	ReasoningTokens  int64 `json:"reasoning_tokens"`
	Calls            int64 `json:"calls"`
	UncountedCalls   int64 `json:"uncounted_calls"`
	PartialCalls     int64 `json:"partial_calls"`
}

// ModelUsageModel is one model's line: the provider row the host belongs to (the host itself when none
// matches), the vendor dialect its counts are in, and why its uncounted calls were not counted.
type ModelUsageModel struct {
	Provider         string           `json:"provider"`
	Vendor           string           `json:"vendor"`
	Host             string           `json:"host"`
	Model            string           `json:"model"`
	UncountedReasons map[string]int64 `json:"uncounted_reasons"`
	// UncountedURLTemplates is where the line's unknown_shape calls went, as url templates (at most
	// store.MaxUncountedURLTemplates, the rest under "other"). Omitted when empty.
	UncountedURLTemplates map[string]int64 `json:"uncounted_url_templates,omitempty"`
	ModelUsageTokens
}

// ModelUsageView is GET /api/v1/runs/{id}/model-usage. OpaqueTunnels counts tunnels, not calls: a tunnel to
// a model host that Wardyn could not open can carry many requests, none counted.
type ModelUsageView struct {
	Totals        ModelUsageTokens  `json:"totals"`
	ByModel       []ModelUsageModel `json:"by_model"`
	OpaqueTunnels int64             `json:"opaque_tunnels"`
	UpdatedAt     *time.Time        `json:"updated_at,omitempty"`
}

// handleRunModelUsage serves GET /api/v1/runs/{id}/model-usage to the run's owner or an admin, as
// /resources does: a run the caller may not read answers the same 404 a missing run does. It reads
// stored rows, so it answers for a finished run too.
func (s *Server) handleRunModelUsage(w http.ResponseWriter, r *http.Request) {
	id, ok := parseIDParam(w, r, "id", "run")
	if !ok {
		return
	}
	run, ok := s.getRunForInspectOrStop(w, r, id)
	if !ok {
		return
	}
	us, ok := s.cfg.Store.(store.ModelUsageStore)
	if !ok {
		writeErrorReason(w, http.StatusNotImplemented, reasonModelUsageUnsupported, "this store does not keep model usage")
		return
	}
	sum, err := us.RunModelUsage(r.Context(), run.ID)
	if err != nil {
		writeErrorReason(w, http.StatusInternalServerError, reasonModelUsageReadFailed, "could not read model usage")
		return
	}
	tunnels, err := us.RunOpaqueTunnels(r.Context(), run.ID)
	if err != nil {
		writeErrorReason(w, http.StatusInternalServerError, reasonModelUsageReadFailed, "could not read model usage")
		return
	}
	var providers []types.ModelProvider
	if site, ok := s.siteConfigSnapshot(r.Context()); ok {
		pairs, err := s.runHarnessPairs(r.Context(), run)
		if err != nil {
			writeErrorReason(w, http.StatusInternalServerError, reasonModelUsageReadFailed, "could not read model usage")
			return
		}
		providers = runUsageProviders(site.ModelProviders, pairs)
	}
	writeJSON(w, http.StatusOK, buildModelUsageView(sum, tunnels, providers))
}

// runUsageProviders is the providers a run's harnesses were granted, each once, the run's own first: a usage line
// is named by the first of them whose address its host is. A run launched without a harness set has its own alone.
func runUsageProviders(site *types.ModelProviders, pairs []types.RunHarness) []types.ModelProvider {
	var out []types.ModelProvider
	for _, h := range pairs {
		if h.ModelProviderID == "" || slices.ContainsFunc(out, func(p types.ModelProvider) bool { return p.ID == h.ModelProviderID }) {
			continue
		}
		if p, found := modelProviderByID(site, h.ModelProviderID); found {
			out = append(out, p)
		}
	}
	return out
}

// buildModelUsageView is the view of sum, each line named by the first of providers whose address its host is, or
// by its host when none is.
func buildModelUsageView(sum store.ModelUsageSummary, tunnels int64, providers []types.ModelProvider) ModelUsageView {
	v := ModelUsageView{ByModel: []ModelUsageModel{}, OpaqueTunnels: tunnels, UpdatedAt: sum.UpdatedAt}
	for _, g := range sum.Groups {
		if !fitsTotals(v.Totals, g) {
			g = g.Uncounted()
		}
		t := ModelUsageTokens{
			InputTokens: g.Input, OutputTokens: g.Output, CacheReadTokens: g.CacheRead, CacheWriteTokens: g.CacheWrite,
			ReasoningTokens: g.Reasoning, Calls: g.Calls, UncountedCalls: g.UncountedCalls, PartialCalls: g.PartialCalls,
		}
		reasons := g.UncountedReasons
		if reasons == nil {
			reasons = map[string]int64{}
		}
		v.ByModel = append(v.ByModel, ModelUsageModel{Provider: g.Host, Vendor: g.Vendor, Host: g.Host, Model: g.Model, UncountedReasons: reasons, UncountedURLTemplates: g.UncountedURLTemplates, ModelUsageTokens: t})
		v.Totals.InputTokens += t.InputTokens
		v.Totals.OutputTokens += t.OutputTokens
		v.Totals.CacheReadTokens += t.CacheReadTokens
		v.Totals.CacheWriteTokens += t.CacheWriteTokens
		v.Totals.ReasoningTokens += t.ReasoningTokens
		v.Totals.Calls += t.Calls
		v.Totals.UncountedCalls += t.UncountedCalls
		v.Totals.PartialCalls += t.PartialCalls
	}
	nameUsageProviders(&v, providers)
	return v
}

// fitsTotals reports whether each of g's token counts can be added to tot's without passing an int64. Both are
// never negative. A group that does not fit is shown Uncounted, in its line and in the totals, so a total is
// never wrapped negative and never a cut figure.
func fitsTotals(tot ModelUsageTokens, g store.ModelUsageGroup) bool {
	return g.Input <= math.MaxInt64-tot.InputTokens && g.Output <= math.MaxInt64-tot.OutputTokens &&
		g.CacheRead <= math.MaxInt64-tot.CacheReadTokens && g.CacheWrite <= math.MaxInt64-tot.CacheWriteTokens &&
		g.Reasoning <= math.MaxInt64-tot.ReasoningTokens
}

// providerServesHost reports whether host is an address p's calls go to: its base URL, one of its alias hosts
// (the run proxy meters an alias call under the name the app called), its Bedrock or Azure address, or the
// vendor's own host for a kind that has no address of its own.
func providerServesHost(p types.ModelProvider, host string) bool {
	host = strings.ToLower(host)
	if h := types.NormalizeProviderAliasHost(host); h != "" && slices.ContainsFunc(p.AliasHosts, func(a string) bool {
		return types.NormalizeProviderAliasHost(a) == h
	}) {
		return true
	}
	addrs := []string{gatewayHost(p.BaseURL)}
	if p.Bedrock != nil {
		addrs = append(addrs, gatewayHost(p.Bedrock.BaseURL))
	}
	if p.Azure != nil {
		addrs = append(addrs, gatewayHost(p.Azure.Endpoint))
	}
	for _, a := range addrs {
		if a != "" && strings.EqualFold(a, host) {
			return true
		}
	}
	switch p.Kind {
	case types.ModelProviderAnthropicAPIKey, types.ModelProviderAnthropicSubscription:
		return p.BaseURL == "" && host == "api.anthropic.com"
	case types.ModelProviderOpenAIAPIKey:
		return p.BaseURL == "" && host == "api.openai.com"
	case types.ModelProviderBedrockSSO, types.ModelProviderBedrockBearer:
		return strings.HasPrefix(host, "bedrock-runtime.") && strings.HasSuffix(host, ".amazonaws.com")
	}
	return false
}

// ingestModelUsage handles a decision log that carries a model call's token counts (rule source
// llm:usage). It is a count and not an egress decision, so it writes no egress row and does not touch the
// idle clock. The run id is the token's, never the body's. With the opt-out on, or a store that keeps no
// usage, the record is accepted and dropped: the proxy has nothing to retry. requestPath is the record's
// request path, kept only as a url.template on an unknown_shape row.
func (s *Server) ingestModelUsage(w http.ResponseWriter, r *http.Request, runID uuid.UUID, u *egress.ModelUsage, requestPath string) {
	us, ok := s.cfg.Store.(store.ModelUsageStore)
	if s.cfg.ModelUsageOff || !ok {
		writeJSON(w, http.StatusAccepted, nil)
		return
	}
	if !store.ValidModelUsage(*u) {
		writeErrorReason(w, http.StatusBadRequest, reasonInternalDecisionLogInvalid, "invalid decision log")
		return
	}
	stored, err := us.InsertModelUsage(r.Context(), runID, *u, requestPath, time.Now(), "")
	if err != nil {
		writeErrorReason(w, http.StatusInternalServerError, reasonModelUsageWriteFailed, "could not store model usage")
		return
	}
	if stored {
		s.metrics.modelTokens(*u)
	}
	// A call already stored is a retry whose first store may have ended before its tree's hold was pushed, so the
	// hold is asked again; the metric moves only for the store.
	s.holdTreeIfSpent(runID)
	writeJSON(w, http.StatusAccepted, nil)
}
