// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// budgetHoldEnv is a narrowing proxy with budget b and a clock the test moves.
func budgetHoldEnv(t *testing.T, dir string, b *ModelBudgetConfig) (*narrowEnv, *budgetClock) {
	t.Helper()
	e := newNarrowEnv(t, dir)
	clock := &budgetClock{t: time.Unix(1_000_000, 0)}
	e.p.budget = newModelBudget(b, clock.now)
	e.start()
	return e, clock
}

func budgetHoldBody(t *testing.T, cause string, until time.Time) []byte {
	t.Helper()
	b, err := json.Marshal(map[string]any{"deny": []string{}, "budget_hold": BudgetHold{Cause: cause, Until: until}})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// heldModelCall runs the budget's gate on one model POST and returns the recorder, and whether the gate refused.
func heldModelCall(p *Proxy) (*httptest.ResponseRecorder, bool) {
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "https://"+anthropicHost+"/v1/messages", strings.NewReader(budgetMsgBody))
	release, refused := p.modelBudgetRefused(rec, r, anthropicHost, 443, laneTerminated)
	release()
	return rec, refused
}

func TestNarrowBudgetHoldRefusesModelCalls(t *testing.T) {
	e, _ := budgetHoldEnv(t, shortDir(t), &ModelBudgetConfig{MaxTokens: 1000})
	if _, refused := heldModelCall(e.p); refused {
		t.Fatal("a model call was refused before any hold")
	}
	ans := e.mustAsk(budgetHoldBody(t, BudgetHoldTree, time.Time{}))
	if ans.State != "applied" || ans.Changed || !ans.Holds || ans.BudgetHold == nil || ans.BudgetHold.Cause != BudgetHoldTree || !ans.BudgetHold.Until.IsZero() {
		t.Fatalf("answer %+v hold %+v, want applied, holds, a tree hold with a zero Until", ans, ans.BudgetHold)
	}
	rec, refused := heldModelCall(e.p)
	if !refused || rec.Code != http.StatusForbidden || rec.Header().Get(egressHeaderWardynReason) != reasonBudgetExhausted {
		t.Fatalf("held model call: refused %v status %d reason %q, want a 403 %s", refused, rec.Code, rec.Header().Get(egressHeaderWardynReason), reasonBudgetExhausted)
	}
	if done, cause := e.p.budget.exhausted(); !done || cause != budgetTreeCause {
		t.Fatalf("exhausted = %v %q, want the tree cause", done, cause)
	}
	if _, refused := plainCall(e.p, "tls.test"); refused {
		t.Fatal("a request to a host that is not a model host was held")
	}
}

// plainCall runs the gate on a plain GET to host.
func plainCall(p *Proxy, host string) (*httptest.ResponseRecorder, bool) {
	rec := httptest.NewRecorder()
	release, refused := p.modelBudgetRefused(rec, httptest.NewRequest(http.MethodGet, "https://"+host+"/", nil), host, 443, laneTerminated)
	release()
	return rec, refused
}

func TestNarrowBudgetHoldOnlyLengthens(t *testing.T) {
	e, _ := budgetHoldEnv(t, shortDir(t), &ModelBudgetConfig{MaxTokens: 1000})
	t0 := time.Unix(2_000_000, 0).UTC()
	for _, tc := range []struct {
		name  string
		until time.Time
		want  time.Time
	}{
		{"first", t0.Add(time.Hour), t0.Add(time.Hour)},
		{"shorter", t0.Add(10 * time.Minute), t0.Add(time.Hour)},
		{"forever", time.Time{}, time.Time{}},
		{"then a time", t0.Add(time.Hour), time.Time{}},
	} {
		ans := e.mustAsk(budgetHoldBody(t, BudgetHoldTree, tc.until))
		if ans.State != "applied" || ans.BudgetHold == nil || !ans.BudgetHold.Until.Equal(tc.want) {
			t.Fatalf("%s: answer %+v hold %+v, want Until %v", tc.name, ans, ans.BudgetHold, tc.want)
		}
	}
}

func TestNarrowBudgetHoldSurvivesRestart(t *testing.T) {
	dir := shortDir(t)
	e, _ := budgetHoldEnv(t, dir, &ModelBudgetConfig{MaxTokens: 1000})
	e.mustAsk(budgetHoldBody(t, BudgetHoldTree, time.Time{}))
	e2 := newNarrowEnv(t, dir)
	e2.p.budget = newModelBudget(&ModelBudgetConfig{MaxTokens: 1000}, (&budgetClock{t: time.Unix(1_000_000, 0)}).now)
	e2.start()
	if done, cause := e2.p.budget.exhausted(); !done || cause != budgetTreeCause {
		t.Fatalf("after a restart exhausted = %v %q, want the tree cause", done, cause)
	}
	if ans := e2.mustAsk([]byte(`{"deny":[]}`)); ans.State != "current" || !ans.Holds || ans.BudgetHold == nil {
		t.Fatalf("read after a restart: %+v hold %+v, want current with the hold", ans, ans.BudgetHold)
	}
}

func TestNarrowBudgetHoldRefusedWithoutTokenBudget(t *testing.T) {
	for name, b := range map[string]*ModelBudgetConfig{"no budget": nil, "rate only": {RequestsPerMinute: 5}} {
		t.Run(name, func(t *testing.T) {
			dir := shortDir(t)
			e, _ := budgetHoldEnv(t, dir, b)
			ans := e.mustAsk(budgetHoldBody(t, BudgetHoldTree, time.Time{}))
			if ans.State != "refused" || ans.Holds || ans.BudgetHold != nil || ans.Error == "" {
				t.Fatalf("answer %+v, want refused with holds false", ans)
			}
			if _, err := os.Stat(filepath.Join(dir, budgetHoldFile)); !os.IsNotExist(err) {
				t.Fatalf("hold file after a refusal: %v, want none", err)
			}
		})
	}
}

func TestNarrowBudgetHoldUnknownCause(t *testing.T) {
	dir := shortDir(t)
	e, _ := budgetHoldEnv(t, dir, &ModelBudgetConfig{MaxTokens: 1000})
	ans := e.mustAsk(budgetHoldBody(t, "other", time.Time{}))
	if ans.State != "refused" || !strings.Contains(ans.Error, "unknown budget hold cause") {
		t.Fatalf("answer %+v, want refused as an unknown cause", ans)
	}
	if _, err := os.Stat(filepath.Join(dir, budgetHoldFile)); !os.IsNotExist(err) {
		t.Fatalf("hold file after a refusal: %v, want none", err)
	}
	if done, _ := e.p.budget.exhausted(); done {
		t.Fatal("a refused hold ended the budget")
	}
}

func TestNarrowReadReportsHolds(t *testing.T) {
	for name, tc := range map[string]struct {
		b    *ModelBudgetConfig
		want bool
	}{"token budget": {&ModelBudgetConfig{MaxTokens: 1000}, true}, "rate only": {&ModelBudgetConfig{RequestsPerMinute: 5}, false}, "none": {nil, false}} {
		t.Run(name, func(t *testing.T) {
			e, _ := budgetHoldEnv(t, shortDir(t), tc.b)
			ans := e.mustAsk([]byte(`{"deny":[]}`))
			if ans.State != "current" || ans.Holds != tc.want || ans.BudgetHold != nil {
				t.Fatalf("answer %+v, want current, holds %v and no hold", ans, tc.want)
			}
		})
	}
}

func TestNarrowBudgetHoldExpires(t *testing.T) {
	e, clock := budgetHoldEnv(t, shortDir(t), &ModelBudgetConfig{MaxTokens: 1000})
	until := clock.t.Add(time.Hour)
	e.mustAsk(budgetHoldBody(t, BudgetHoldTree, until))
	if _, refused := heldModelCall(e.p); !refused {
		t.Fatal("a model call was admitted under a hold")
	}
	clock.t = until
	if rec, refused := heldModelCall(e.p); refused {
		t.Fatalf("a model call was refused after the hold ended: %d %s", rec.Code, rec.Body.String())
	}
	if ans := e.mustAsk([]byte(`{"deny":[]}`)); ans.BudgetHold != nil {
		t.Fatalf("a read after the end still reports the hold: %+v", ans.BudgetHold)
	}
}

// A hold whose directory sync failed is enforced and left unanswered, like a deny; the same request answers
// once the sync works.
func TestNarrowBudgetHoldDirSyncFailureAnswersNothing(t *testing.T) {
	e, _ := budgetHoldEnv(t, shortDir(t), &ModelBudgetConfig{MaxTokens: 1000})
	var fail atomic.Bool
	fail.Store(true)
	failDirSync(t, &fail)
	body := budgetHoldBody(t, BudgetHoldTree, time.Time{})
	if _, _, ok := ask(t, e.dir, body); ok {
		t.Fatal("an answer came for a hold whose directory sync failed")
	}
	if _, refused := heldModelCall(e.p); !refused {
		t.Fatal("the hold is not enforced after the failed directory sync")
	}
	fail.Store(false)
	if ans := e.mustAsk(body); ans.State != "applied" || ans.BudgetHold == nil {
		t.Fatalf("retry answer %+v, want applied with the hold", ans)
	}
}

// A request whose merged deny list is refused leaves the budget hold as it was.
func TestNarrowRefusedCombinedRequestLeavesHold(t *testing.T) {
	e, _ := budgetHoldEnv(t, shortDir(t), &ModelBudgetConfig{MaxTokens: 1000})
	if ans := e.mustAsk(narrowBody(manyHosts(MaxLiveDenies)...)); ans.State != "applied" {
		t.Fatalf("filling the list: %+v", ans)
	}
	body, err := json.Marshal(map[string]any{"deny": []string{"extra.example"}, "budget_hold": BudgetHold{Cause: BudgetHoldTree}})
	if err != nil {
		t.Fatal(err)
	}
	if ans := e.mustAsk(body); ans.State != "refused" || ans.BudgetHold != nil {
		t.Fatalf("answer %+v hold %+v, want refused with no hold", ans, ans.BudgetHold)
	}
	if _, refused := heldModelCall(e.p); refused {
		t.Fatal("a refused request installed the hold")
	}
	if _, err := os.Stat(filepath.Join(e.dir, budgetHoldFile)); !os.IsNotExist(err) {
		t.Fatalf("hold file after a refusal: %v, want none", err)
	}
}
