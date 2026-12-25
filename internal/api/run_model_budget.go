// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"net/http"

	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/modelusage"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The model budget (GovernanceLimits.MaxRunModelTokens and MaxRunModelRequestsPerMinute), outside the
// composer: who is bound, the refusal of a run whose model calls the proxy could not count, the dispatch's
// share of the proxy config, and the tokens a revive carries over.
//
// Who is bound is the effective ceiling's answer and nothing else, as for the allowed-models limit
// (run_allowed_models.go): a run outside governance resolves no profile, so no budget.

// modelBudgetUncheckedMsg is the refusal of a run whose provider makes calls the proxy cannot count; %s is
// the provider's name.
const modelBudgetUncheckedMsg = "Your governance profile sets a model budget, and the run's chosen model provider %s makes calls the run's proxy cannot count (an Amazon Bedrock sign-in the sandbox signs itself)."

// modelBudgetGatewayMsg is the refusal of a Bedrock gateway address under a token budget with no allowed models.
const modelBudgetGatewayMsg = "Your governance profile sets a model token budget, and the run's chosen model provider %s reaches Amazon Bedrock through a gateway address the run's proxy counts only when the profile also lists allowed models."

// modelBudgetUsageOffMsg is the refusal of a token budget on a deployment that stores no model usage.
const modelBudgetUsageOffMsg = "Your governance profile sets a model token budget, and this deployment does not count model tokens (WARDYN_MODEL_USAGE=off)."

// modelBudgetLimit is the budget a run is held to: tokens and calls per minute, each 0 for none. The zero
// value is no budget.
type modelBudgetLimit struct{ tokens, rpm int }

// set reports whether the budget binds the run.
func (l modelBudgetLimit) set() bool { return l.tokens > 0 || l.rpm > 0 }

// modelBudgetOf is the budget ceiling c puts on a run: its assigned profile's two limits, or none for a
// caller with no profile (an operator, or a member with no profile, as modelLimitOf).
func modelBudgetOf(c governanceCeiling) modelBudgetLimit {
	if c.Unit == nil {
		return modelBudgetLimit{}
	}
	return modelBudgetLimit{tokens: c.Limits.MaxRunModelTokens, rpm: c.Limits.MaxRunModelRequestsPerMinute}
}

// proxyConfig is the budget as the run's proxy config carries it: nil, so no key is written, when no budget
// binds the run.
func (l modelBudgetLimit) proxyConfig() *proxy.ModelBudgetConfig {
	if !l.set() {
		return nil
	}
	return &proxy.ModelBudgetConfig{MaxTokens: int64(l.tokens), RequestsPerMinute: l.rpm}
}

// budgetGatewayUncounted reports whether provider p reaches Amazon Bedrock through a gateway address the
// proxy counts only when the profile lists allowed models (listed), under a token budget l. An address the
// route cannot carry is one too.
func budgetGatewayUncounted(p types.ModelProvider, l modelBudgetLimit, listed bool) bool {
	if l.tokens == 0 || listed || !p.Kind.IsBedrock() {
		return false
	}
	host, _, ok := bedrockModelRoute(p)
	return host != "" || !ok
}

// budgetUnmeteredProvider is the one predicate the doors and dispatch share: the refusal sentence for a
// provider p whose calls the run's proxy could not count under budget l, and true when there is one. listed
// is whether the profile also lists allowed models, which carries a gateway's routes to the proxy.
func (s *Server) budgetUnmeteredProvider(p types.ModelProvider, l modelBudgetLimit, listed bool) (string, bool) {
	name := cmp.Or(p.Name, p.ID)
	switch {
	case s.providerModelsUnchecked(p):
		return fmt.Sprintf(modelBudgetUncheckedMsg, name), true
	case budgetGatewayUncounted(p, l, listed):
		return fmt.Sprintf(modelBudgetGatewayMsg, name), true
	}
	return "", false
}

// stepModelBudgetMetered refuses, at every door, a run held to a model budget whose chosen provider's calls
// the proxy could not count (budgetUnmeteredProvider), and a token budget on a deployment that counts no
// tokens. Dispatch refuses the same lane again (refuseUnmeteredBudgetLane).
func (s *Server) stepModelBudgetMetered(f *runFold, _ *foldRecorder) bool {
	if isAdoptedRun(*f.req) {
		return true // no model lane is wired for the pod
	}
	l := modelBudgetOf(f.ceiling)
	if !l.set() {
		return true
	}
	listed := modelLimitOf(f.ceiling).set()
	for _, c := range append([]harnessChoice{{choice: f.mpChoice}}, f.harnessChoices...) {
		if !c.choice.chosen {
			continue
		}
		if msg, refused := s.budgetUnmeteredProvider(c.choice.provider, l, listed); refused {
			writeErrorReason(f.w, http.StatusForbidden, reasonModelBudgetUnmetered, msg)
			return false
		}
	}
	if l.tokens > 0 && s.cfg.ModelUsageOff {
		writeErrorReason(f.w, http.StatusForbidden, reasonModelBudgetUnmetered, modelBudgetUsageOffMsg)
		return false
	}
	return true
}

// refuseUnmeteredBudgetLane fails a run held to a model budget whose lane the proxy could not count, as the
// doors would have refused it, and reports whether it did. ok=true: the run is already FAILED.
func (s *Server) refuseUnmeteredBudgetLane(ctx context.Context, run types.AgentRun, l modelBudgetLimit, listed bool, llms []llmTransport) bool {
	if !l.set() {
		return false
	}
	for _, lane := range llms {
		var msg string
		var refused bool
		var kind types.ModelProviderKind
		switch {
		case lane.provider != nil:
			kind = lane.provider.provider.Kind
			// The lane itself says whether its Bedrock sign-in is one the proxy reads (laneModelsUnchecked).
			if laneModelsUnchecked(lane) {
				msg, refused = fmt.Sprintf(modelBudgetUncheckedMsg, cmp.Or(lane.provider.provider.Name, lane.provider.provider.ID)), true
			} else if budgetGatewayUncounted(lane.provider.provider, l, listed) {
				msg, refused = fmt.Sprintf(modelBudgetGatewayMsg, cmp.Or(lane.provider.provider.Name, lane.provider.provider.ID)), true
			}
		case laneModelsUnchecked(lane):
			msg, refused = fmt.Sprintf(modelBudgetUncheckedMsg, run.ModelProviderID), true
		}
		if !refused {
			continue
		}
		s.refuseProviderDispatch(ctx, run, kind, providerDenial{msg: msg}, map[string]any{"reason": reasonModelBudgetUnmetered})
		return true
	}
	return false
}

// seedModelBudget sets the tokens a revived or moved run's new proxy starts with already spent, so the
// budget the run started with is not refilled: the larger of the stored value and what the run's usage rows
// add up to (modelusage.BudgetTokens). A run with an answer that could not be counted, or a stream cut
// early, has its budget ended, as the proxy ended it; the seed keeps it ended. A rate-only budget has no
// tokens to carry. A refusal is audited here, with the reason it answers.
func (s *Server) seedModelBudget(ctx context.Context, run types.AgentRun, cfg *proxy.Config, actorType types.ActorType, actor string) *reviveError {
	if cfg.ModelBudget == nil || cfg.ModelBudget.MaxTokens == 0 {
		return nil
	}
	refuse := func(status int, reason, msg string) *reviveError {
		s.recordAudit(ctx, s.auditEvent(&run.ID, actorType, actor, "run.revive", run.ID.String(), "denied",
			mustJSON(map[string]any{"subject": run.CreatedBy, "reason": reason})))
		return reviveRefused(status, reason, msg)
	}
	if s.cfg.ModelUsageOff {
		// The store stopped taking rows, so a seed would refund the tokens the run spent.
		return refuse(http.StatusConflict, reasonModelBudgetUnmetered, modelBudgetUsageOffMsg)
	}
	us, ok := s.cfg.Store.(store.ModelUsageStore)
	if !ok {
		return refuse(http.StatusServiceUnavailable, reasonReviveModelBudgetUnread, modelBudgetUnreadMsg)
	}
	sum, err := us.RunModelUsage(ctx, run.ID)
	if err != nil {
		return refuse(http.StatusServiceUnavailable, reasonReviveModelBudgetUnread, modelBudgetUnreadMsg)
	}
	cfg.ModelBudget.SpentTokens = max(cfg.ModelBudget.SpentTokens, spentModelTokens(sum, cfg.ModelBudget.MaxTokens))
	// A run in a tree whose first run's budget is spent starts with its own budget spent: the tree's hold lived in
	// the old proxy alone, and the tree's hold neither pushes to nor kills a run kept with its proxy stopped (holdTree).
	if rt, ok := s.cfg.Store.(store.RunTrees); ok {
		rootID := run.ID
		if run.RootRunID != nil {
			rootID = *run.RootRunID
		}
		_, spent, err := s.treeSpent(ctx, rt, rootID, true)
		if err != nil {
			return refuse(http.StatusServiceUnavailable, reasonReviveModelBudgetUnread, modelBudgetUnreadMsg)
		}
		if spent {
			cfg.ModelBudget.SpentTokens = max(cfg.ModelBudget.SpentTokens, cfg.ModelBudget.MaxTokens)
		}
	}
	return nil
}

// encodeReseededConfig seeds the revived config's budget again and encodes it (encodeRevivedConfig). The old proxy
// may have reported usage since the first seed, during the image pull too, and just before the claim is the last
// point where a refusal leaves the run as it was.
func (s *Server) encodeReseededConfig(ctx context.Context, run types.AgentRun, cfg *proxy.Config, actorType types.ActorType, actor string) ([]byte, *reviveError) {
	if rerr := s.seedModelBudget(ctx, run, cfg, actorType, actor); rerr != nil {
		return nil, rerr
	}
	return encodeRevivedConfig(ctx, cfg)
}

// renewalSpentTokens is the model tokens a renewal tells run's proxy the run has spent: the sum of its stored usage
// rows, or math.MaxInt64 when its budget is over whatever its size, because an answer could not be counted or its
// tree of child runs has used the first run's budget. A proxy that replaced another applies it before it serves, so
// an answer stored while the two were swapped counts. The proxy knows whether the run has a budget, so this reads no
// stored config: a config that cannot be opened must not stop a renewal.
func (s *Server) renewalSpentTokens(ctx context.Context, run types.AgentRun) (int64, error) {
	us, ok := s.cfg.Store.(store.ModelUsageStore)
	if !ok {
		return 0, nil
	}
	sum, err := us.RunModelUsage(ctx, run.ID)
	if err != nil {
		return 0, err
	}
	spent := spentModelTokens(sum, math.MaxInt64)
	rt, ok := s.cfg.Store.(store.RunTrees)
	if !ok {
		return spent, nil
	}
	rootID := run.ID
	if run.RootRunID != nil {
		rootID = *run.RootRunID
	}
	rootMax, err := rt.RunTreeRootMax(ctx, rootID)
	if err != nil || rootMax <= 0 {
		return spent, err
	}
	tokens, exhausted, err := rt.RunTreeLedger(ctx, rootID)
	if err != nil {
		return 0, err
	}
	if exhausted || tokens >= rootMax {
		return math.MaxInt64, nil
	}
	return spent, nil
}

// modelBudgetUnreadMsg is the revive's refusal when the run's usage could not be read.
const modelBudgetUnreadMsg = "The run's model usage could not be read to carry its model budget"

// spentModelTokens is the tokens a run's usage rows charge, saturating at math.MaxInt64, or maxTokens when any
// row is an answer that could not be counted or a stream cut early (UncountedCalls, PartialCalls): those
// ended the budget, and a seed never restores it.
func spentModelTokens(sum store.ModelUsageSummary, maxTokens int64) int64 {
	var spent int64
	for _, g := range sum.Groups {
		if g.UncountedCalls > 0 || g.PartialCalls > 0 {
			return maxTokens
		}
		n := modelusage.BudgetTokens(g.Vendor, modelusage.Usage{Input: g.Input, Output: g.Output, CacheRead: g.CacheRead, CacheWrite: g.CacheWrite})
		if n > math.MaxInt64-spent {
			return math.MaxInt64
		}
		spent += n
	}
	return spent
}

// reviveHoldOrBudgetRefusal is reviveRaisedHoldRefusal, then, when it refuses nothing, the budget's seed
// (seedModelBudget): the seed reads and audits only for a revive that goes on.
func (s *Server) reviveHoldOrBudgetRefusal(ctx context.Context, run types.AgentRun, cfg *proxy.Config, actorType types.ActorType, actor string) *reviveError {
	if rerr := s.reviveRaisedHoldRefusal(run, cfg); rerr != nil {
		return rerr
	}
	return s.seedModelBudget(ctx, run, cfg, actorType, actor)
}
