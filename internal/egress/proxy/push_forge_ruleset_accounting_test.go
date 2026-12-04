// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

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
	if !strings.Contains(reads[0].Cause, "3 GETs attempted") || reads[0].Request.Method != http.MethodGet {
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
	if len(reads) != 1 || !strings.Contains(reads[0].Cause, "2 GETs attempted") || strings.Contains(reads[0].Cause, "incomplete") {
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
	if len(reads) != 1 || !strings.Contains(reads[0].Cause, "3 GETs attempted") || !strings.Contains(reads[0].Cause, "failed") || !strings.Contains(reads[0].Cause, "ruleset 77") {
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
		"more push rulesets than the read cap": {&rulesetForge{repo: rfPrivate, list: rfManyPush(maxForgeRulesets + 1), push: rfPushRuleset(rfBypasser)},
			1 + maxForgeRulesets, "more than 10 active push rulesets exist", "10 inspected"},
	} {
		t.Run(name, func(t *testing.T) {
			r := rulesetRun(t, true, tc.rf)
			r.editMain(t, name)
			out, err := r.push()
			r.wantAllowed(t, out, err)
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
			if !strings.Contains(c, "no observed match among the") || !strings.Contains(c, tc.wantSeen) || !strings.Contains(c, "1 more are unknown") || strings.Contains(c, "more are Wardyn's rules alone") {
				t.Errorf("an incomplete read must be graded unknown: %q", c)
			}
		})
	}
}
