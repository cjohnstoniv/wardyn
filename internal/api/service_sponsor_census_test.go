// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"slices"
	"strings"
	"testing"
)

// sponsorReachRoutes are the six routes a service identity's sponsor reaches (F3): the handler that asks
// ownsRunOrSponsorOrAdmin, and the route line that mounts it. GET /runs has no per-run check: its handler
// lists through the store's sponsor-aware pager, which the second test pins.
var sponsorReachRoutes = map[string]string{
	"handleGetRun":    `r.Get("/runs/{id}", s.handleGetRun)`,
	"handleRunEvents": `r.Get("/runs/{id}/events", s.handleRunEvents)`,
	"handleRunOutput": `r.Get("/runs/{id}/output", s.handleRunOutput)`,
	// The output stream opens through the same read gate as the events stream and asks the predicate again at every release.
	"handleRunOutputStream": `r.Get("/runs/{id}/output/stream", s.handleRunOutputStream)`,
	"handleKillRun":         `r.Post("/runs/{id}/kill", s.handleKillRun)`,
	// The containment hold is part of what run detail shows; its pod and node identities stay with security operators.
	"handleGetRunContainment": `r.Get("/runs/{id}/containment", s.handleGetRunContainment)`,
}

// sponsorReachHelpers are the helpers a handler above asks ownsRunOrSponsorOrAdmin through: the handler, its one
// caller, and how many times the helper asks it. runEventsOpeningRun is handleRunEvents' read gate, split out so an
// issuer portal's stream reads its run under its opening's bound; it asks once on each of its two paths, that
// stream's and every other's (getRunForAccess).
var sponsorReachHelpers = map[string]struct {
	handlers []string
	asks     int
}{
	"runEventsOpeningRun": {[]string{"handleRunEvents", "handleRunOutputStream"}, 2},
}

// sponsorReachRechecks ask the predicate again on a stream already open, at each release: the stream's own handler
// opened it through a read gate above, and this only ends it when the reader's access has gone.
var sponsorReachRechecks = map[string]int{"stillAuthorized": 1}

// sponsorReachAssistantChecks are the assistant's checks strip and replay (POST /assistant/checks and
// /assistant/replay), which a sponsor also reaches: the function that asks ownsRunOrSponsorOrAdmin, how many
// times, and the route lines in assistant_routes.go that reach it. assistantPersonTarget reads a run target
// through getRunForAccess, as GET /runs/{id} reads it, for both routes; handleAssistantReplay keeps the runs it
// counts to the ones the same predicate admits. Both answer checks and counts only, never more of a run than GET
// /runs/{id} shows.
var sponsorReachAssistantChecks = map[string]struct {
	asks   int
	routes []string
}{
	"assistantPersonTarget": {1, []string{`r.Post("/assistant/checks", s.handleAssistantChecks)`, `r.Post("/assistant/replay", s.handleAssistantReplay)`}},
	"handleAssistantReplay": {1, []string{`r.Post("/assistant/replay", s.handleAssistantReplay)`}},
}

// TestSponsorReach_RouteCensus: ownsRunOrSponsorOrAdmin is asked by exactly the five per-run handlers above, once
// each (directly or through their helper in sponsorReachHelpers), by the assistant checks in sponsorReachAssistantChecks, and by nothing else; those handlers are mounted where the design says. A new caller is a new route a sponsor
// reaches, and has to be classified here before it merges.
func TestSponsorReach_RouteCensus(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	found, direct, redeem, entry := map[string]int{}, map[string]int{}, map[string]int{}, map[string]int{}
	callers := map[string]map[string]int{}
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(token.NewFileSet(), name, nil, 0)
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if sel, ok := n.(*ast.SelectorExpr); ok {
					switch sel.Sel.Name {
					case "ownsRunOrSponsorOrAdmin":
						found[fn.Name.Name]++
					case "sponsorsRun":
						direct[fn.Name.Name]++
					case "mayEnterRunOrSponsor":
						redeem[fn.Name.Name]++
					case "sponsorEntry":
						entry[fn.Name.Name]++
					default:
						if _, ok := sponsorReachHelpers[sel.Sel.Name]; ok {
							if callers[sel.Sel.Name] == nil {
								callers[sel.Sel.Name] = map[string]int{}
							}
							callers[sel.Sel.Name][fn.Name.Name]++
						}
					}
				}
				return true
			})
		}
	}
	for helper, h := range sponsorReachHelpers {
		if found[helper] != h.asks {
			t.Errorf("%s asks ownsRunOrSponsorOrAdmin %d times, want %d", helper, found[helper], h.asks)
		}
		want := map[string]int{}
		for _, hn := range h.handlers {
			want[hn] = 1
			found[hn]++ // the handler asks it through the helper
		}
		if !maps.Equal(callers[helper], want) {
			t.Errorf("%s is called by %v, want %v: a helper is its handlers' read gate, not a route of its own", helper, callers[helper], want)
		}
		delete(found, helper)
	}
	for fn, asks := range sponsorReachRechecks {
		if found[fn] != asks {
			t.Errorf("%s asks ownsRunOrSponsorOrAdmin %d times, want %d", fn, found[fn], asks)
		}
		delete(found, fn)
	}
	for fn, route := range sponsorReachRoutes {
		if found[fn] != 1 {
			t.Errorf("%s asks ownsRunOrSponsorOrAdmin %d times, want once", fn, found[fn])
		}
		delete(found, fn)
		if src, err := os.ReadFile("routes.go"); err != nil || !strings.Contains(string(src), route) {
			t.Errorf("routes.go does not mount %s (%v)", route, err)
		}
	}
	for fn, c := range sponsorReachAssistantChecks {
		if found[fn] != c.asks {
			t.Errorf("%s asks ownsRunOrSponsorOrAdmin %d times, want %d", fn, found[fn], c.asks)
		}
		delete(found, fn)
		src, err := os.ReadFile("assistant_routes.go")
		for _, route := range c.routes {
			if err != nil || !strings.Contains(string(src), route) {
				t.Errorf("assistant_routes.go does not mount %s (%v)", route, err)
			}
		}
	}
	// sponsorsRun itself is asked only by the predicate above and by the interactive entry rule (admitRunEntry,
	// the ticket mint's and a takeover's), whose load admits a sponsor so that its entry check can refuse by
	// capability. loadTakeover asks it only to send a sponsor on to that rule rather than refuse them as a
	// stranger; it admits nothing itself. Any other caller is a new sponsor door.
	if want := map[string]int{"ownsRunOrSponsorOrAdmin": 1, "admitRunEntry": 1, "loadTakeover": 1, "sponsorMayEnter": 1}; !maps.Equal(direct, want) {
		t.Errorf("sponsorsRun is asked by %v, want %v", direct, want)
	}
	// mayEnterRunOrSponsor admits a sponsor on a redeemed ticket or an open UI session without a delegation
	// check of its own: the portal refusal holds because the one ticket mint refuses. A new redemption site
	// is a new way in, and has to be classified here. uiTicketMayEnter is the gateway enter's redemption
	// (uiEnterCommon's, moved there beside the inbound caller's ticket, which never takes this arm).
	// inboundCaller redeems an inbound token, with no role (superAdmin false); a portal's delegated token
	// cannot mint one (mintGuards' delegation refusal, on both token mints), so the portal refusal holds there too.
	// previewTicketCaller is a preview ticket's mint, which asks the entry rule as an app's ticket does (superAdmin
	// false, never a role) and stamps the ticket member, so uiTicketMayEnter asks the same rule at the enter; a
	// portal's delegated token cannot reach the route (delegationAllowed does not list it), so the portal refusal holds.
	wantRedeem := map[string]int{"refuseAttachEntry": 1, "uiTicketMayEnter": 1, "inboundCaller": 1, "previewTicketCaller": 1}
	if !maps.Equal(redeem, wantRedeem) {
		t.Errorf("mayEnterRunOrSponsor is asked by %v, want %v", redeem, wantRedeem)
	}
	// sponsorEntry is mayEnterRunOrSponsor for a re-check: it returns the sponsor read's error, so an open session
	// rides the session budget on a read that failed. Its callers are the re-checks and the predicate itself.
	// uiSessionArms is the open session's re-check, after its portal's arm (uiSessionAuthority, its one caller).
	// limitWatchCheck asks the same of a relayed request still open, so a sponsorship that ends closes it.
	wantEntry := map[string]int{"mayEnterRunOrSponsor": 1, "attachAuthority": 1, "uiSessionArms": 1, "limitWatchCheck": 1}
	if !maps.Equal(entry, wantEntry) {
		t.Errorf("sponsorEntry is asked by %v, want %v", entry, wantEntry)
	}
	if len(found) != 0 {
		t.Errorf("ownsRunOrSponsorOrAdmin is also asked by %v: a route a sponsor now reaches", slices.Sorted(func(yield func(string) bool) {
			for k := range found {
				if !yield(k) {
					return
				}
			}
		}))
	}
}

// TestSponsorReach_ListIsSponsorAware: GET /runs lists through the sponsor-aware pager on both its paths, and the
// run routes that must stay the owner's or an admin's still ask the unchanged predicate.
func TestSponsorReach_ListIsSponsorAware(t *testing.T) {
	for file, want := range map[string]string{
		"runs_policy.go":         "RunsByCreatorOrSponsorPager",
		"runs_list_filter.go":    "WithSponsored",
		"run_files.go":           "getRunForInspectOrStop(",
		"approvals_decidable.go": "ownsRunOrAdmin(r, run)",
	} {
		src, err := os.ReadFile(file)
		if err != nil || !strings.Contains(string(src), want) {
			t.Errorf("%s no longer contains %q (%v)", file, want, err)
		}
	}
}
