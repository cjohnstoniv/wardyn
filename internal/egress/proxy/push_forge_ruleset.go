// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

// A GitHub push ruleset as evidence on the push row.
//
// An operator can author a push ruleset (file_path_restriction) that makes GitHub itself refuse the
// paths a run's push_rules.deny_paths names, for every pusher, forks included. Wardyn writes
// nothing to GitHub: with WARDYN_PUSH_FORGE_RULESETS=on the broker READS the repository's
// visibility and push rulesets with the lane's own credential (three kinds of GET, bounded to forgeRulesetWait) and, when a
// ruleset provably backs a deny pattern (internal/forgerules), records its id on the run's
// forge-read row.
//
// The pack parser stays the push decision. This runs before it, changes no outcome and is skipped
// by none of its checks: an unrepresentable pattern, a ruleset with a bypass actor, a public
// repository, a failed or stale read and every push after the read all leave Wardyn's own rules the
// only thing that decides. A read is trusted for forgeRulesetFresh and never reused after that, and
// a failed read is never cached as an answer.

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/forgerules"
)

const (
	// envPushForgeRulesets opts in ("on") to reading the forge's push rulesets for the push row.
	envPushForgeRulesets = "WARDYN_PUSH_FORGE_RULESETS"
	// forgeRulesetFresh is how long one read of a repository's rulesets serves the pushes that follow.
	forgeRulesetFresh = time.Minute
	// maxForgeRulesets bounds the push rulesets read for one repository, one request each.
	maxForgeRulesets = 10
)

// forgeRulesetWait bounds the whole evidence read. Evidence must never noticeably hold a push, so a
// slow GitHub costs the push this much at most and then Wardyn's own rules decide alone. A var for tests.
var forgeRulesetWait = 3 * time.Second

// forgeRulesetRead is one repository's rulesets as read at a time.
type forgeRulesetRead struct {
	at         time.Time
	visibility string
	rulesets   []forgerules.Ruleset
}

// forgeRulesetCache holds the last successful read for each repository.
type forgeRulesetCache struct {
	mu    sync.Mutex
	reads map[string]forgeRulesetRead
}

// fresh is the cached read for repo when it is still inside forgeRulesetFresh at now.
func (c *forgeRulesetCache) fresh(repo string, now time.Time) (forgeRulesetRead, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	rd, ok := c.reads[repo]
	return rd, ok && now.Sub(rd.at) < forgeRulesetFresh
}

func (c *forgeRulesetCache) put(repo string, rd forgeRulesetRead) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.reads == nil {
		c.reads = map[string]forgeRulesetRead{}
	}
	c.reads[repo] = rd
}

// recordForgeRulesets is the evidence step of a GitHub push: nothing unless opted in, the lane has
// a GitHub reader and the run has deny_paths. It never refuses, and a failure is only logged.
func (p *Proxy) recordForgeRulesets(r *http.Request, forge *forgeRepo, rules *pushRuleSet, deny []string, subject slog.Attr) {
	if forge == nil || forge.ado != nil || rules == nil || len(deny) == 0 || os.Getenv(envPushForgeRulesets) != "on" {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), forgeRulesetWait)
	defer cancel()
	rd, ok := p.forgeRulesets.fresh(forge.repo, p.now())
	if !ok {
		var err error
		if rd, err = forge.readRulesets(ctx, p.now()); err != nil {
			slog.InfoContext(r.Context(), "wardyn-proxy: forge push rulesets not read; Wardyn's own push rules decide alone",
				slog.String("run_id", p.runID.String()), subject, slog.String("reason", err.Error()))
			return
		}
		p.forgeRulesets.put(forge.repo, rd)
	}
	ev := forgerules.Grade(rd.visibility, rd.rulesets, deny)
	if !ev.Verified() {
		slog.InfoContext(r.Context(), "wardyn-proxy: no forge push ruleset backs the deny paths; Wardyn's own push rules decide alone",
			slog.String("run_id", p.runID.String()), subject, slog.Any("not_counted", ev.Skipped), slog.Int("unbacked", len(ev.Unbacked)))
		return
	}
	row := decisionLog(egress.Request{RunID: p.runID, Host: githubAPIHost, Port: 443,
		Method: http.MethodGet, Time: p.now(), Relayed: p.relayLane(r.Context())}, egress.Allow, ruleSourceGitForgeRead)
	row.Cause = rulesetCause(ev)
	p.sink.emit(row)
}

// rulesetCause is the row's sentence: which rulesets back which patterns, and that the pack parser
// still decides.
func rulesetCause(ev forgerules.Evidence) string {
	ids := make([]string, len(ev.RulesetIDs))
	for i, id := range ev.RulesetIDs {
		ids[i] = fmt.Sprintf("%d", id)
	}
	s := fmt.Sprintf("GitHub push ruleset %s spells %d of the run's deny_paths (%s) in its file_path_restriction rule", strings.Join(ids, ", "), len(ev.Backed), strings.Join(ev.Backed, ", "))
	if len(ev.Unbacked) > 0 {
		s += fmt.Sprintf("; %d more are Wardyn's rules alone", len(ev.Unbacked))
	}
	return s + "; Wardyn's own push rules still decide this push"
}

// ghRepoVisibility, ghRulesetSummary, ghRulesetFull and ghRulesetRule are the fields read of GitHub's REST bodies.
type (
	ghRepoVisibility struct {
		Private    bool   `json:"private"`
		Visibility string `json:"visibility"`
	}
	ghRulesetSummary struct {
		ID          int64  `json:"id"`
		Target      string `json:"target"`
		Enforcement string `json:"enforcement"`
	}
	ghRulesetFull struct {
		ID                   int64             `json:"id"`
		Name                 string            `json:"name"`
		Target               string            `json:"target"`
		Enforcement          string            `json:"enforcement"`
		BypassActors         *[]map[string]any `json:"bypass_actors"`
		CurrentUserCanBypass string            `json:"current_user_can_bypass"`
		Rules                []ghRulesetRule   `json:"rules"`
	}
	ghRulesetRule struct {
		Type       string `json:"type"`
		Parameters struct {
			RestrictedFilePaths []string `json:"restricted_file_paths"`
		} `json:"parameters"`
	}
)

// readRulesets reads the repository's visibility and every active push-target ruleset: GETs only.
// It counts its reads apart from the forge's own comparison (which decides the forge-read row), so
// an opted-in push that needs no comparison still records none of them. includes_parents is true,
// since organisation-level rulesets 404 without it.
func (f *forgeRepo) readRulesets(ctx context.Context, now time.Time) (forgeRulesetRead, error) {
	own := *f
	own.reads = 0
	base := "/repos/" + f.repo
	var repo ghRepoVisibility
	if status, err := own.get(ctx, base, &repo); err != nil || status != http.StatusOK {
		return forgeRulesetRead{}, readFailure("the repository", status, err)
	}
	vis := repo.Visibility
	if vis == "" && repo.Private {
		vis = "private"
	}
	var list []ghRulesetSummary
	if status, err := own.get(ctx, base+"/rulesets?includes_parents=true&per_page=100", &list); err != nil || status != http.StatusOK {
		return forgeRulesetRead{}, readFailure("the rulesets list", status, err)
	}
	rd := forgeRulesetRead{at: now, visibility: vis}
	for _, s := range list {
		if s.Target != "push" || s.Enforcement != "active" {
			continue
		}
		if len(rd.rulesets) == maxForgeRulesets {
			break
		}
		var full ghRulesetFull
		if status, err := own.get(ctx, fmt.Sprintf("%s/rulesets/%d?includes_parents=true", base, s.ID), &full); err != nil || status != http.StatusOK {
			return forgeRulesetRead{}, readFailure(fmt.Sprintf("ruleset %d", s.ID), status, err)
		}
		g := forgerules.Ruleset{ID: s.ID, Name: full.Name, Target: full.Target, Enforcement: full.Enforcement,
			CanBypass: full.CurrentUserCanBypass}
		if full.BypassActors != nil { // absent or null is unknown, not empty
			g.BypassKnown, g.BypassActors = true, len(*full.BypassActors)
		}
		for _, rule := range full.Rules {
			if rule.Type == "file_path_restriction" {
				g.FilePaths = append(g.FilePaths, rule.Parameters.RestrictedFilePaths...)
			}
		}
		slices.Sort(g.FilePaths)
		rd.rulesets = append(rd.rulesets, g)
	}
	return rd, nil
}

func readFailure(what string, status int, err error) error {
	if err != nil {
		return fmt.Errorf("reading %s: %w", what, err)
	}
	return fmt.Errorf("reading %s: GitHub answered %d", what, status)
}
