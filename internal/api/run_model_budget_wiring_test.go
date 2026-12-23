// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/egress/proxy"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// dispatchRun hands the runner the budget of the ceiling it was given, not of the params the lane built: the
// params carry none here, so only the ceiling can put it on the sandbox's proxy config. A run with no
// budget on its ceiling is handed none.
func TestModelBudgetDispatchRunHandsTheRunnerTheBudget(t *testing.T) {
	for name, tc := range map[string]struct {
		ceiling governanceCeiling
		want    *proxy.ModelBudgetConfig
	}{
		"budget":    {budgetCeiling(1000, 30), &proxy.ModelBudgetConfig{MaxTokens: 1000, RequestsPerMinute: 30}},
		"rate only": {budgetCeiling(0, 30), &proxy.ModelBudgetConfig{RequestsPerMinute: 30}},
		"none":      {budgetCeiling(0, 0), nil},
	} {
		t.Run(name, func(t *testing.T) {
			fr := &fakeRunner{}
			srv, _, audit, run := dispatchTeardownFixture(t, fr, types.RunPending)
			srv.dispatchRun(context.Background(), run, ceilingForDispatch(tc.ceiling, adoEntraUngraded(), bedrockCredUngraded()), dispatchParams{
				RunToken: "run-token", Image: "wardyn/claude-code:latest",
			})
			fr.mu.Lock()
			creates, spec := fr.createCalls, fr.lastSpec
			fr.mu.Unlock()
			if creates != 1 {
				t.Fatalf("creates = %d, want 1; events: %s", creates, auditDump(audit.snapshot(), run.ID))
			}
			got := spec.ProxyConfig.ModelBudget
			if (got == nil) != (tc.want == nil) || (got != nil && *got != *tc.want) {
				t.Errorf("the sandbox's proxy config budget = %+v, want %+v", got, tc.want)
			}
			// A run with a budget, a rate alone included, has its model hosts read: without interception the proxy
			// would refuse every terminated model call.
			if tc.want != nil && !spec.ProxyConfig.MITMLLM {
				t.Errorf("the sandbox's proxy config has LLM interception off for a run with a model budget")
			}
		})
	}
}

// reviveUsageStore is the revive fixture's store holding a run's usage rows.
type reviveUsageStore struct {
	*reviveStore
	sum store.ModelUsageSummary
	err error
}

func (reviveUsageStore) InsertModelUsage(context.Context, uuid.UUID, egress.ModelUsage, string, time.Time, string) (bool, error) {
	return true, nil
}

func (s reviveUsageStore) RunModelUsage(context.Context, uuid.UUID) (store.ModelUsageSummary, error) {
	return s.sum, s.err
}

func (reviveUsageStore) RunOpaqueTunnels(context.Context, uuid.UUID) (int64, error) { return 0, nil }

// A revive re-seeds the budget from the run's stored usage rows, and keeps it ended once a row holds an answer
// the proxy could not count; a revive that cannot read the rows is refused, and its run stays lost. The
// stored config carries no tokens spent, as it is at dispatch.
func TestModelBudgetReviveRunProxySeedsFromStoredUsage(t *testing.T) {
	counted := store.ModelUsageGroup{Vendor: "anthropic", Host: "api.anthropic.com", Model: "m", Input: 300, Output: 100, Calls: 1}
	uncounted := store.ModelUsageGroup{Vendor: "openai", Host: "api.openai.com", Model: "o", Calls: 1, UncountedCalls: 1}
	for name, tc := range map[string]struct {
		st        reviveUsageStore
		wantCode  int
		wantSpent int64
	}{
		"counted rows":   {reviveUsageStore{sum: store.ModelUsageSummary{Groups: []store.ModelUsageGroup{counted}}}, http.StatusOK, 400},
		"uncounted row":  {reviveUsageStore{sum: store.ModelUsageSummary{Groups: []store.ModelUsageGroup{counted, uncounted}}}, http.StatusOK, 1000},
		"unreadable row": {reviveUsageStore{err: context.DeadlineExceeded}, http.StatusServiceUnavailable, 0},
	} {
		t.Run(name, func(t *testing.T) {
			f := newReviveFixture(t)
			var stored map[string]any
			if err := json.Unmarshal(f.rs.cfg, &stored); err != nil {
				t.Fatal(err)
			}
			stored["model_budget"] = map[string]any{"max_tokens": 1000}
			f.rs.cfg, _ = json.Marshal(stored)
			tc.st.reviveStore = f.rs
			f.srv.cfg.Store = tc.st
			w := do(t, f.srv, http.MethodPost, "/api/v1/runs/"+f.run.ID.String()+"/revive", adminToken, "")
			if w.Code != tc.wantCode {
				t.Fatalf("revive: %d %s, want %d", w.Code, w.Body.String(), tc.wantCode)
			}
			if tc.wantCode != http.StatusOK {
				if got := errorReason(w); got != reasonReviveModelBudgetUnread {
					t.Errorf("reason = %q, want %q", got, reasonReviveModelBudgetUnread)
				}
				if lostAt, _ := f.st.lost(); lostAt == nil || len(f.rr.replaced) != 0 {
					t.Errorf("lost_at %v, proxy replacements %d: a refused revive must leave the run lost and its proxy alone", lostAt, len(f.rr.replaced))
				}
				return
			}
			cfg := f.newConfig(t)
			if cfg.ModelBudget == nil || cfg.ModelBudget.MaxTokens != 1000 || cfg.ModelBudget.SpentTokens != tc.wantSpent {
				t.Errorf("the revived proxy's budget = %+v, want 1000 tokens with %d spent", cfg.ModelBudget, tc.wantSpent)
			}
		})
	}
}

// Usage the old proxy reports while the revive prepares its image is in the new proxy's seed, and in the stored
// config too: an in-place edit compares that config with the one the proxy was handed.
func TestModelBudgetReviveSeedsUsageRecordedDuringTheImagePull(t *testing.T) {
	f := newReviveFixture(t)
	var cfg map[string]any
	if err := json.Unmarshal(f.rs.cfg, &cfg); err != nil {
		t.Fatal(err)
	}
	cfg["model_budget"] = map[string]any{"max_tokens": 1000}
	f.rs.cfg, _ = json.Marshal(cfg)
	usage := func(n int64) store.ModelUsageSummary {
		return store.ModelUsageSummary{Groups: []store.ModelUsageGroup{{Vendor: "anthropic", Host: "api.anthropic.com", Model: "m", Input: n, Calls: 1}}}
	}
	st := &reviveUsageStore{reviveStore: f.rs, sum: usage(300)}
	f.srv.cfg.Store = st
	f.rr.onEnsure = func() { st.sum = usage(700) }
	if w := do(t, f.srv, http.MethodPost, "/api/v1/runs/"+f.run.ID.String()+"/revive", adminToken, ""); w.Code != http.StatusOK {
		t.Fatalf("revive: %d %s", w.Code, w.Body.String())
	}
	if got := f.newConfig(t).ModelBudget; got == nil || got.SpentTokens != 700 {
		t.Errorf("the revived proxy's budget = %+v, want 700 tokens spent", got)
	}
	var kept proxy.Config
	if err := json.Unmarshal(f.rs.cfg, &kept); err != nil {
		t.Fatal(err)
	}
	if kept.ModelBudget == nil || kept.ModelBudget.SpentTokens != 700 {
		t.Errorf("the stored config's budget = %+v, want 700 tokens spent", kept.ModelBudget)
	}
}
