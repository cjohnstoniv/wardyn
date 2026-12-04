// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/egress"
)

// rulesetForge answers the three GitHub reads the evidence step makes, on top of the local forge's own
// answers, and records every ruleset path asked.
type rulesetForge struct {
	repo, list, push string
	listStatus       int
	// pushStatus, when set, is the status every ruleset detail answers; link is the list's Link header.
	pushStatus int
	link       string
	mu         sync.Mutex
	asked      []string
}

func (rf *rulesetForge) hook(w http.ResponseWriter, r *http.Request) bool {
	const base = "/repos/octocat/hello-world"
	rest, ok := strings.CutPrefix(r.URL.Path, base)
	if !ok || (rest != "" && !strings.HasPrefix(rest, "/rulesets")) {
		return false
	}
	if rest != "" { // the repository read is the comparison's own too
		rf.mu.Lock()
		rf.asked = append(rf.asked, r.URL.Path)
		rf.mu.Unlock()
	}
	body := ""
	switch {
	case rest == "":
		body = rf.repo
	case rest == "/rulesets":
		if rf.listStatus != 0 {
			w.WriteHeader(rf.listStatus)
			return true
		}
		if rf.link != "" {
			w.Header().Set("Link", rf.link)
		}
		body = rf.list
	case strings.HasPrefix(rest, "/rulesets/") && r.URL.Query().Get("includes_parents") == "true":
		if rf.pushStatus != 0 {
			w.WriteHeader(rf.pushStatus)
			return true
		}
		body = rf.push
	default:
		http.NotFound(w, r)
		return true
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write([]byte(body))
	return true
}

func (rf *rulesetForge) askedCount() int {
	rf.mu.Lock()
	defer rf.mu.Unlock()
	return len(rf.asked)
}

const (
	rfPrivate  = `{"default_branch":"main","private":true,"visibility":"private"}`
	rfPublic   = `{"default_branch":"main","private":false,"visibility":"public"}`
	rfList     = `[{"id":5,"target":"branch","enforcement":"active"},{"id":77,"target":"push","enforcement":"active"}]`
	rfNoPush   = `[{"id":5,"target":"branch","enforcement":"active"}]`
	rfRuleset  = `{"id":77,"name":"paths","target":"push","enforcement":"active","bypass_actors":[%s],"current_user_can_bypass":"never","rules":[{"type":"file_path_restriction","parameters":{"restricted_file_paths":[".github/workflows/**"]}}]}`
	rfBypasser = `{"actor_id":5,"actor_type":"RepositoryRole","bypass_mode":"always"}`
)

// rfHidden is the ruleset as GitHub returns it to a reader without write access: no bypass_actors field.
const rfHidden = `{"id":77,"name":"paths","target":"push","enforcement":"active","current_user_can_bypass":"never","rules":[{"type":"file_path_restriction","parameters":{"restricted_file_paths":[".github/workflows/**"]}}]}`

func rfPushRuleset(bypass string) string { return strings.Replace(rfRuleset, "%s", bypass, 1) }

// rulesetRun is a governed run on the GitHub App lane whose forge answers the ruleset reads.
func rulesetRun(t *testing.T, on bool, rf *rulesetForge) *forgeRun {
	t.Helper()
	if on {
		t.Setenv(envPushForgeRulesets, "on")
	}
	r := newForgeRun(t, ordinaryRepo, nil, ".github/workflows/**")
	r.forge.apiHook = rf.hook
	return r
}

// rulesetRowsOf are the decision rows of one rule source whose cause holds sub.
func rulesetRowsOf(r *forgeRun, source, sub string) (rows []egress.DecisionLog) {
	for _, line := range strings.Split(strings.TrimSpace(r.decisions.String()), "\n") {
		var d egress.DecisionLog
		if json.Unmarshal([]byte(line), &d) == nil && d.RuleSource == source && strings.Contains(d.Cause, sub) {
			rows = append(rows, d)
		}
	}
	return rows
}

// evidenceRows are the policy evidence rows: what a push's ruleset read, or a cached one, observed.
func evidenceRows(r *forgeRun) []egress.DecisionLog {
	return rulesetRowsOf(r, ruleSourceGitForgeRuleset, "")
}

// readRows are the forge-read rows for the GETs a push made to read the rulesets.
func readRows(r *forgeRun) []egress.DecisionLog {
	return rulesetRowsOf(r, ruleSourceGitForgeRead, "push rulesets for this push")
}

// The ruleset id is evidence on the push row, and nothing else changes: the same push the pack parser
// passes still lands, and the one it refuses is still refused with the evidence recorded beside it.
func TestPushForgeRulesetIsEvidenceNotTheDecision(t *testing.T) {
	r := rulesetRun(t, true, &rulesetForge{repo: rfPrivate, list: rfList, push: rfPushRuleset("")})
	r.editMain(t, "allowed")
	out, err := r.push()
	r.wantAllowed(t, out, err)
	rows := evidenceRows(r)
	if len(rows) != 1 {
		t.Fatalf("evidence rows = %d, want one\n%s", len(rows), r.decisions)
	}
	if d := rows[0]; d.Decision != egress.Allow || d.Request.Host != githubAPIHost ||
		!strings.Contains(d.Cause, "ruleset 77 on octocat/hello-world spells") || d.Request.Method != "" || !strings.Contains(d.Cause, ".github/workflows/**") || !strings.Contains(d.Cause, "Wardyn's own push rules still decide") {
		t.Errorf("evidence row = %+v", d)
	}

	// The pack parser stays the enforcing path: a push adding a workflow is refused although GitHub's
	// ruleset (here only a fake) says the same.
	writeFiles(t, r.work, map[string]string{".github/workflows/deploy.yml": "on: push\n"})
	r.commit(t, "add workflow")
	out, err = r.push()
	r.wantRefused(t, out, err, ".github/workflows/deploy.yml")
	if len(evidenceRows(r)) == 0 {
		t.Errorf("a refused push records the evidence too")
	}
}

// Off by default: no read of the forge's rulesets and no evidence row unless opted in.
func TestPushForgeRulesetOffByDefault(t *testing.T) {
	rf := &rulesetForge{repo: rfPrivate, list: rfList, push: rfPushRuleset("")}
	r := rulesetRun(t, false, rf)
	r.editMain(t, "allowed")
	out, err := r.push()
	r.wantAllowed(t, out, err)
	if n := rf.askedCount(); n != 0 || len(evidenceRows(r)) != 0 {
		t.Errorf("reads = %d, evidence rows = %d; want none without %s=on", n, len(evidenceRows(r)), envPushForgeRulesets)
	}
}

// An unrelated contributor, who holds no bypass role, is bound only by a ruleset that lists no bypass
// actor. A ruleset naming one is not evidence, and Wardyn's own decision lands the push either way.
func TestPushForgeRulesetUnrelatedContributor(t *testing.T) {
	for name, tc := range map[string]struct {
		push     string
		wantRows int
	}{
		"no bypass actor":                {rfPushRuleset(""), 1},
		"bypass actor":                   {rfPushRuleset(rfBypasser), 0},
		"bypass_actors absent (unknown)": {rfHidden, 0},
	} {
		t.Run(name, func(t *testing.T) {
			r := rulesetRun(t, true, &rulesetForge{repo: rfPrivate, list: rfList, push: tc.push})
			r.editMain(t, name)
			out, err := r.push()
			r.wantAllowed(t, out, err)
			if got := len(evidenceRows(r)); got != tc.wantRows {
				t.Errorf("evidence rows = %d, want %d\n%s", got, tc.wantRows, r.decisions)
			}
		})
	}
}

// A push ruleset reaches the fork network, so a private fork that lists it is backed; one that lists
// none, and a public repository (which has no push rulesets), are not. Every case still pushes
// through Wardyn's own rules.
func TestPushForgeRulesetFork(t *testing.T) {
	for name, tc := range map[string]struct {
		repo, list string
		wantRows   int
	}{
		"private fork listing the network's ruleset": {rfPrivate, rfList, 1},
		"private fork listing none":                  {rfPrivate, rfNoPush, 0},
		"public repository":                          {rfPublic, rfList, 0},
	} {
		t.Run(name, func(t *testing.T) {
			r := rulesetRun(t, true, &rulesetForge{repo: tc.repo, list: tc.list, push: rfPushRuleset("")})
			r.editMain(t, name)
			out, err := r.push()
			r.wantAllowed(t, out, err)
			if got := len(evidenceRows(r)); got != tc.wantRows {
				t.Errorf("evidence rows = %d, want %d\n%s", got, tc.wantRows, r.decisions)
			}
		})
	}
}

// An API failure leaves Wardyn's decision alone and is never cached as an answer.
func TestPushForgeRulesetAPIFailureLeavesWardynDeciding(t *testing.T) {
	rf := &rulesetForge{repo: rfPrivate, list: rfList, push: rfPushRuleset(""), listStatus: http.StatusInternalServerError}
	r := rulesetRun(t, true, rf)
	r.editMain(t, "allowed")
	out, err := r.push()
	r.wantAllowed(t, out, err)
	if len(evidenceRows(r)) != 0 {
		t.Errorf("a failed read produced evidence\n%s", r.decisions)
	}
	if _, cached := r.p.forgeRulesets.fresh("octocat/hello-world", time.Now()); cached {
		t.Errorf("a failed read was cached")
	}
	writeFiles(t, r.work, map[string]string{".github/workflows/deploy.yml": "on: push\n"})
	r.commit(t, "add workflow")
	out, err = r.push()
	r.wantRefused(t, out, err, ".github/workflows/deploy.yml")
}

// A read is trusted for forgeRulesetFresh only; a stale one is re-read, never reused.
func TestForgeRulesetCacheIsNeverStale(t *testing.T) {
	var c forgeRulesetCache
	at := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	c.put("o/r", forgeRulesetRead{at: at})
	if _, ok := c.fresh("o/r", at.Add(forgeRulesetFresh-time.Second)); !ok {
		t.Errorf("a read inside the window must serve")
	}
	if _, ok := c.fresh("o/r", at.Add(forgeRulesetFresh)); ok {
		t.Errorf("a read at the window's end must not serve")
	}
	if _, ok := c.fresh("o/other", at); ok {
		t.Errorf("another repository's read must not serve")
	}
}

// Evidence never noticeably holds a push: a read past forgeRulesetWait records nothing and the push
// proceeds on Wardyn's own decision.
func TestPushForgeRulesetSlowReadDoesNotHoldThePush(t *testing.T) {
	old := forgeRulesetWait
	forgeRulesetWait = 150 * time.Millisecond
	t.Cleanup(func() { forgeRulesetWait = old })
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	r := rulesetRun(t, true, &rulesetForge{repo: rfPrivate, list: rfList, push: rfPushRuleset("")})
	inner := r.forge.apiHook
	r.forge.apiHook = func(w http.ResponseWriter, req *http.Request) bool {
		if strings.Contains(req.URL.Path, "/rulesets") {
			select {
			case <-req.Context().Done():
			case <-release:
			}
			return true
		}
		return inner(w, req)
	}
	r.editMain(t, "slow")
	start := time.Now()
	out, err := r.push()
	r.wantAllowed(t, out, err)
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("push took %v with the ruleset read stalled; the read is bounded to %v", d, forgeRulesetWait)
	}
	if len(evidenceRows(r)) != 0 {
		t.Errorf("a timed-out read produced evidence\n%s", r.decisions)
	}
}
