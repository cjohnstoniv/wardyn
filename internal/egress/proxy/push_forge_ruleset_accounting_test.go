// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// rfBranchPage is a rulesets list of n branch-target rulesets (ids 200 up), and the push ruleset 77 as the
// last entry when withPush is set and n leaves room for it.
func rfBranchPage(n int, withPush bool) string {
	items := make([]string, 0, n)
	for i := 0; i < n; i++ {
		items = append(items, fmt.Sprintf(`{"id":%d,"target":"branch","enforcement":"active"}`, 200+i))
	}
	if withPush {
		items[n-1] = `{"id":77,"target":"push","enforcement":"active"}`
	}
	return "[" + strings.Join(items, ",") + "]"
}

// rfManyPush is a rulesets list of n active push rulesets, ids 70 up.
func rfManyPush(n int) string {
	items := make([]string, n)
	for i := range items {
		items[i] = fmt.Sprintf(`{"id":%d,"target":"push","enforcement":"active"}`, 70+i)
	}
	return "[" + strings.Join(items, ",") + "]"
}

// The forge-read row accounts for the GETs a push made. A positive read writes it with the evidence
// row beside it; a push served from the cache made no GET, so it writes an evidence row that says
// which earlier read it came from and no read row.
func TestPushForgeRulesetCachedEvidenceIsNotARead(t *testing.T) {
	rf := &rulesetForge{repo: rfPrivate, list: rfList, push: rfPushRuleset("")}
	r := rulesetRun(t, true, rf)
	r.editMain(t, "first")
	out, err := r.push()
	r.wantAllowed(t, out, err)
	reads, ev := readRows(r), evidenceRows(r)
	if len(reads) != 1 || len(ev) != 1 {
		t.Fatalf("first push: read rows %d, evidence rows %d, want 1 and 1\n%s", len(reads), len(ev), r.decisions)
	}
	if !strings.Contains(reads[0].Cause, "3 GETs sent") || reads[0].Request.Method != http.MethodGet {
		t.Errorf("read row = %+v", reads[0])
	}
	if !strings.Contains(ev[0].Cause, "by this push's read") {
		t.Errorf("a fresh read's evidence says %q", ev[0].Cause)
	}
	asked := rf.askedCount()

	r.editMain(t, "second")
	out, err = r.push()
	r.wantAllowed(t, out, err)
	if n := rf.askedCount(); n != asked {
		t.Fatalf("the second push read the forge again (%d -> %d requests): the cache must serve it", asked, n)
	}
	if got := len(readRows(r)); got != 1 {
		t.Errorf("a cache hit wrote a forge-read row (%d rows): no GET happened for that push\n%s", got, r.decisions)
	}
	ev = evidenceRows(r)
	if len(ev) != 2 || !strings.Contains(ev[1].Cause, "by an earlier push's read, none made for this one") || !strings.Contains(ev[1].Cause, "octocat/hello-world") {
		t.Errorf("cached evidence row = %+v", ev)
	}
	if ev[1].Request.Method != "" {
		t.Errorf("evidence is not a request, but the row carries method %q", ev[1].Request.Method)
	}
}

// A read that found nothing writes the same read row a positive one does, and no evidence row.
func TestPushForgeRulesetNegativeReadIsAccounted(t *testing.T) {
	r := rulesetRun(t, true, &rulesetForge{repo: rfPrivate, list: rfNoPush, push: rfPushRuleset("")})
	r.editMain(t, "negative")
	out, err := r.push()
	r.wantAllowed(t, out, err)
	reads := readRows(r)
	if len(reads) != 1 || !strings.Contains(reads[0].Cause, "2 GETs sent") || strings.Contains(reads[0].Cause, "incomplete") {
		t.Errorf("negative read rows = %+v\n%s", reads, r.decisions)
	}
	if len(evidenceRows(r)) != 0 {
		t.Errorf("a negative read produced evidence\n%s", r.decisions)
	}
}

// A read that fails part way (the list answered, a ruleset's detail did not) still accounts for the
// GETs made, is not cached, and produces no evidence.
func TestPushForgeRulesetPartialFailureIsAccounted(t *testing.T) {
	rf := &rulesetForge{repo: rfPrivate, list: rfList, push: rfPushRuleset(""), pushStatus: http.StatusInternalServerError}
	r := rulesetRun(t, true, rf)
	r.editMain(t, "partial")
	out, err := r.push()
	r.wantAllowed(t, out, err)
	reads := readRows(r)
	if len(reads) != 1 || !strings.Contains(reads[0].Cause, "3 GETs sent") || !strings.Contains(reads[0].Cause, "failed") || !strings.Contains(reads[0].Cause, "ruleset 77") {
		t.Errorf("partial failure read rows = %+v\n%s", reads, r.decisions)
	}
	if len(evidenceRows(r)) != 0 {
		t.Errorf("a failed read produced evidence\n%s", r.decisions)
	}
	if _, cached := r.p.forgeRulesets.fresh("octocat/hello-world", time.Now()); cached {
		t.Errorf("a failed read was cached")
	}
}

// A read that did not cover every ruleset (a list with a next page, or more push rulesets than are
// fetched in full) is graded unknown: the row says no match was observed among the inspected
// rulesets, never that Wardyn's rules alone cover the patterns.
func TestPushForgeRulesetIncompleteReadIsUnknown(t *testing.T) {
	for name, tc := range map[string]struct {
		rf       *rulesetForge
		wantAsk  int
		wantWhy  string
		wantSeen string
	}{
		"list has a next page": {&rulesetForge{repo: rfPrivate, list: rfNoPush, push: rfPushRuleset(""),
			link: `<https://api.github.com/repositories/1/rulesets?page=2>; rel="next"`}, 1, "only the first page of 100 rulesets was read", "0 inspected"},
		"a full page of 100 with no Link header": {&rulesetForge{repo: rfPrivate, list: rfBranchPage(forgeRulesetsPerPage, false), push: rfPushRuleset("")},
			1, "only the first page of 100 rulesets was read", "0 inspected"},
		"more push rulesets than the read cap": {&rulesetForge{repo: rfPrivate, list: rfManyPush(maxForgeRulesets + 1), push: rfPushRuleset(rfBypasser)},
			1 + maxForgeRulesets, "more than 10 active push rulesets exist", "10 inspected"},
	} {
		t.Run(name, func(t *testing.T) {
			logs := captureSlog(t)
			r := rulesetRun(t, true, tc.rf)
			r.editMain(t, name)
			out, err := r.push()
			r.wantAllowed(t, out, err)
			// The operator log says what the audit row says: unknown, not "backed by nothing".
			if l := logs.String(); !strings.Contains(l, "no inspected forge push ruleset was observed to back the deny paths") ||
				!strings.Contains(l, "the rest are unknown") || strings.Contains(l, "no forge push ruleset backs the deny paths") {
				t.Errorf("operator log contradicts the graded evidence:\n%s", l)
			}
			if n := tc.rf.askedCount(); n != tc.wantAsk {
				t.Errorf("ruleset requests = %d, want %d (the cap bounds the reads)", n, tc.wantAsk)
			}
			reads := readRows(r)
			if len(reads) != 1 || !strings.Contains(reads[0].Cause, "incomplete: "+tc.wantWhy) {
				t.Errorf("read rows = %+v\n%s", reads, r.decisions)
			}
			ev := evidenceRows(r)
			if len(ev) != 1 {
				t.Fatalf("evidence rows = %d, want the unknown recorded\n%s", len(ev), r.decisions)
			}
			c := ev[0].Cause
			if !strings.Contains(c, "no observed match among the") || !strings.Contains(c, tc.wantSeen) || !strings.Contains(c, "for the run's 1 deny_paths; they are unknown, not Wardyn's rules alone") || strings.Contains(c, "more are") || strings.Contains(c, "of the run's deny_paths") {
				t.Errorf("an incomplete read must be graded unknown: %q", c)
			}
		})
	}
}

// recordDirect runs the evidence step on its own, with the forge reader the broker lane builds, so a
// refusal that would also stop the push's own comparison can be tested without a push.
func recordDirect(t *testing.T, r *forgeRun) {
	t.Helper()
	forge := &forgeRepo{p: r.p, repo: "octocat/hello-world", token: func(context.Context) (string, error) { return "T", nil }}
	req := httptest.NewRequest(http.MethodPost, "https://"+githubAPIHost+"/octocat/hello-world.git/git-receive-pack", nil)
	r.p.recordForgeRulesets(req, forge, &pushRuleSet{}, []string{".github/workflows/**"}, slog.String("subject", "test"))
}

// A read refused locally before any request goes out (here: the host is a run-identity gateway route, so
// the credentialed read is not sent) submitted nothing upstream, so it writes no GET row, produces no
// evidence and is not cached. The per-operation work budget still counts the attempt; the read count on
// the row is the requests submitted to the transport (sent), 0 here and 3 for the same read unrefused.
func TestPushForgeRulesetLocalRefusalIsNotAGet(t *testing.T) {
	logs := captureSlog(t)
	rf := &rulesetForge{repo: rfPrivate, list: rfList, push: rfPushRuleset("")}
	r := rulesetRun(t, true, rf)
	r.p.gatewayRoutes = []GatewayIdentityRoute{{Host: githubAPIHost, Port: 443, ProviderID: "prov-1", Audience: "aud"}}
	recordDirect(t, r)
	if n := rf.askedCount(); n != 0 {
		t.Fatalf("the forge was asked %d times; the read must be refused before any request", n)
	}
	if rows := readRows(r); len(rows) != 0 {
		t.Errorf("a read refused locally wrote a GET row: %+v", rows)
	}
	if len(evidenceRows(r)) != 0 {
		t.Errorf("a refused read produced evidence\n%s", r.decisions)
	}
	if _, cached := r.p.forgeRulesets.fresh("octocat/hello-world", time.Now()); cached {
		t.Errorf("a refused read was cached")
	}
	if l := logs.String(); !strings.Contains(l, "forge push rulesets not read") || !strings.Contains(l, "sent=0") {
		t.Errorf("the operator log must say the read was not made and sent none:\n%s", l)
	}

	// The same read with no route submits its three requests, and the row counts exactly those.
	r2 := rulesetRun(t, true, &rulesetForge{repo: rfPrivate, list: rfList, push: rfPushRuleset("")})
	recordDirect(t, r2)
	if rows := readRows(r2); len(rows) != 1 || !strings.Contains(rows[0].Cause, "3 GETs sent") {
		t.Errorf("control read rows = %+v", rows)
	}

	// The reader counts on its own copy, so the comparison's read budget is untouched.
	f := &forgeRepo{p: r2.p, repo: "octocat/hello-world", token: func(context.Context) (string, error) { return "T", nil }}
	rd, err := f.readRulesets(context.Background(), time.Now())
	if err != nil || rd.sent != 3 || f.reads != 0 || f.submitted != 0 {
		t.Errorf("a reader's own copy counts apart: sent=%d err=%v, caller reads=%d submitted=%d", rd.sent, err, f.reads, f.submitted)
	}
}

// forgeReadRowCount counts every forge-read row, whatever its cause.
func forgeReadRowCount(r *forgeRun) int {
	return strings.Count(r.decisions.String(), `"rule_source":"`+ruleSourceGitForgeRead+`"`)
}

// The comparison's own forge-read row follows the same rule as the ruleset read's: it is written for
// requests handed to the upstream transport, never for a read refused locally. A force-push back to an
// older commit needs the tip comparison; with the forge's host a run-identity gateway route every read
// is refused before a request is built, so the push is refused unread and writes no GET row, while the
// same push on an ordinary host writes one.
func TestPushTipComparisonLocalRefusalWritesNoGetRow(t *testing.T) {
	for name, refuse := range map[string]bool{"requests are sent": false, "every read is refused locally": true} {
		t.Run(name, func(t *testing.T) {
			r := newForgeRun(t, ordinaryRepo, nil, ".github/workflows/**")
			if refuse {
				r.p.gatewayRoutes = []GatewayIdentityRoute{{Host: githubAPIHost, Port: 443, ProviderID: "prov-1", Audience: "aud"}}
			}
			a := gitOut(t, r.work, "rev-parse", "HEAD")
			branch := strings.TrimPrefix(r.ref, "refs/heads/")
			r.asHuman(t, "main", branch, map[string]string{".github/workflows/ci.yml": "on: reviewed\n"})
			runGit(t, r.work, "fetch", "-q", "origin", branch)
			runGit(t, r.work, "checkout", "-q", "--detach", a)
			if out, err := r.pushRefs("+" + a + ":" + r.ref); err == nil {
				t.Fatalf("the force-push back to an older commit was allowed\n%s", out)
			}
			got := forgeReadRowCount(r)
			if refuse && got != 0 {
				t.Errorf("a push whose every forge read was refused locally wrote %d GET rows\n%s", got, r.decisions)
			}
			if !refuse && got == 0 {
				t.Errorf("a comparison that sent requests wrote no GET row (the control for the refused case)\n%s", r.decisions)
			}
		})
	}
}

// The Azure DevOps lane shares that rule: with its host a run-identity gateway route, the content
// comparison's reads are all refused before a request is built, nothing is sent to the REST API, and no
// GET row is written, where the same push on an ordinary host writes one (see
// TestADOPushReviewPathHoldsOnlyWhatItMatches).
func TestADOPushLocalRefusalWritesNoGetRow(t *testing.T) {
	r := newADOPushRun(t, adoReview(), true)
	r.p.gatewayRoutes = []GatewayIdentityRoute{{Host: "dev.azure.com", Port: 443, ProviderID: "prov-1", Audience: "aud"}}
	body := r.record(t, map[string]string{"lib/b.txt": "b\n"})
	rec := postEntraPush(t, r.p, body)
	if rec.Code < 400 {
		t.Fatalf("a push whose content could not be compared was passed: %d", rec.Code)
	}
	if n := r.rest.reads.Load(); n != 0 {
		t.Errorf("the REST API saw %d requests; every read must be refused before one is sent", n)
	}
	if rows := r.finish(t); strings.Contains(rows, ruleSourceGitForgeRead) {
		t.Errorf("a push whose every read was refused locally wrote a GET row:\n%s", rows)
	}
}

// A page one short of full is the whole list: the read is complete, so what no ruleset spells is
// Wardyn's rules alone (no evidence row) and a ruleset on the page backs its pattern with no unknown.
func TestPushForgeRulesetShortPageIsComplete(t *testing.T) {
	short := forgeRulesetsPerPage - 1
	r := rulesetRun(t, true, &rulesetForge{repo: rfPrivate, list: rfBranchPage(short, false), push: rfPushRuleset("")})
	r.editMain(t, "short negative")
	out, err := r.push()
	r.wantAllowed(t, out, err)
	if reads := readRows(r); len(reads) != 1 || strings.Contains(reads[0].Cause, "incomplete") {
		t.Errorf("a 99-item page read is complete: %+v", reads)
	}
	if len(evidenceRows(r)) != 0 {
		t.Errorf("a complete negative read produced evidence\n%s", r.decisions)
	}

	r = rulesetRun(t, true, &rulesetForge{repo: rfPrivate, list: rfBranchPage(short, true), push: rfPushRuleset("")})
	r.editMain(t, "short positive")
	out, err = r.push()
	r.wantAllowed(t, out, err)
	ev := evidenceRows(r)
	if len(ev) != 1 || !strings.Contains(ev[0].Cause, "ruleset 77 on octocat/hello-world spells") || strings.Contains(ev[0].Cause, "unknown") {
		t.Errorf("a complete 99-item read backs the pattern with nothing unknown: %+v", ev)
	}
}
