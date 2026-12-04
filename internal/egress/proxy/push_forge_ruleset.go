// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

// A GitHub push ruleset as evidence on the push row.
//
// An operator can author a push ruleset (file_path_restriction) that makes GitHub itself refuse the
// paths a run's push_rules.deny_paths names, for every pusher, forks included. Wardyn writes
// nothing to GitHub: with WARDYN_PUSH_FORGE_RULESETS=on the broker READS the repository's
// visibility and push rulesets with the lane's own credential (three kinds of GET, bounded to forgeRulesetWait) and, when a
// ruleset provably backs a deny pattern (internal/forgerules), records its id on a row of its own
// (brokered:git:forge-ruleset). Two rows are kept apart: the forge-read row accounts for the GETs this
// push actually made (a fresh read, whatever its outcome), and the forge-ruleset row is the policy
// evidence attached to this push, whether it came from that read or from a cached one.
//
// The pack parser stays the push decision. This runs before it, changes no outcome and is skipped
// by none of its checks: an unrepresentable pattern, a ruleset with a bypass actor, a public
// repository, a failed or stale read and every push after the read all leave Wardyn's own rules the
// only thing that decides. A read is trusted for forgeRulesetFresh and never reused after that, and
// a failed read is never cached as an answer. A read that did not cover every ruleset (a full first
// list page, more push rulesets than maxForgeRulesets) grades what no inspected ruleset spells as
// unknown, never as Wardyn's rules alone.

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
	// forgeRulesetsPerPage is the list page size; a full page may not be the whole list.
	forgeRulesetsPerPage = 100
	// ruleSourceGitForgeRuleset marks the push ruleset evidence row: policy evidence attached to a push,
	// not a request. Its cause says whether this push read it or reused an earlier read.
	ruleSourceGitForgeRuleset = "brokered:git:forge-ruleset"
)

// forgeRulesetWait bounds the whole evidence read. Evidence must never noticeably hold a push, so a
// slow GitHub costs the push this much at most and then Wardyn's own rules decide alone. A var for tests.
var forgeRulesetWait = 3 * time.Second

// forgeRulesetRead is one repository's rulesets as read at a time.
type forgeRulesetRead struct {
	at         time.Time
	visibility string
	rulesets   []forgerules.Ruleset
	// incomplete says why the read did not cover every ruleset; "" when it did.
	incomplete string
	// sent is how many GETs were submitted to the upstream transport, counted when the read failed part
	// way too. A read refused locally before any request was built (an unsigned-identity host, a
	// target the proxy will not dial, a credential that could not be had) is not counted.
	sent int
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
	rd, cached := p.forgeRulesets.fresh(forge.repo, p.now())
	if !cached {
		var err error
		rd, err = forge.readRulesets(ctx, p.now())
		// The GETs this push submitted are accounted whatever they found: a positive, a negative or a
		// failure writes the same kind of row. A cached read made none and writes none, and neither
		// does a read refused locally before any request went out (the log line below says so).
		p.emitRulesetRead(r, rd, err)
		if err != nil {
			slog.InfoContext(r.Context(), "wardyn-proxy: forge push rulesets not read; Wardyn's own push rules decide alone",
				slog.String("run_id", p.runID.String()), subject, slog.String("reason", err.Error()), slog.Int("sent", rd.sent))
			return
		}
		p.forgeRulesets.put(forge.repo, rd)
	}
	ev := forgerules.GradeRead(rd.visibility, rd.rulesets, deny, rd.incomplete)
	if !ev.Verified() {
		// The operator log says what the graded evidence says: an incomplete read observed no match among
		// the inspected rulesets and leaves the rest unknown; only a complete one leaves them Wardyn's alone.
		msg := "wardyn-proxy: no forge push ruleset backs the deny paths; Wardyn's own push rules decide alone"
		if ev.Incomplete != "" {
			msg = "wardyn-proxy: no inspected forge push ruleset was observed to back the deny paths and the read was incomplete, so the rest are unknown; Wardyn's own push rules decide alone"
		}
		slog.InfoContext(r.Context(), msg,
			slog.String("run_id", p.runID.String()), subject, slog.Any("not_counted", ev.Skipped), slog.Int("unbacked", len(ev.Unbacked)),
			slog.Int("unknown", len(ev.Unknown)), slog.String("incomplete", ev.Incomplete))
		if ev.Incomplete == "" || len(ev.Unknown) == 0 {
			return
		}
	}
	// Policy evidence for this push: what the read (this push's or a cached one) observed, when, and what is unknown.
	row := decisionLog(egress.Request{RunID: p.runID, Host: githubAPIHost, Port: 443,
		Time: p.now(), Relayed: p.relayLane(r.Context())}, egress.Allow, ruleSourceGitForgeRuleset)
	row.Cause = rulesetCause(forge.repo, ev, rd.at, cached)
	p.sink.emit(row)
}

// emitRulesetRead writes the forge-read row for the GETs one fresh read submitted upstream, on success
// or failure. A read refused locally before any request went out sent none and writes no row.
func (p *Proxy) emitRulesetRead(r *http.Request, rd forgeRulesetRead, err error) {
	if rd.sent == 0 {
		return
	}
	row := decisionLog(egress.Request{RunID: p.runID, Host: githubAPIHost, Port: 443,
		Method: http.MethodGet, Time: p.now(), Relayed: p.relayLane(r.Context())}, egress.Allow, ruleSourceGitForgeRead)
	switch {
	case err != nil:
		row.Cause = fmt.Sprintf("read GitHub's push rulesets for this push (%d GETs sent) and the read failed: %s", rd.sent, err)
	case rd.incomplete != "":
		row.Cause = fmt.Sprintf("read GitHub's push rulesets for this push (%d GETs sent), incomplete: %s", rd.sent, rd.incomplete)
	default:
		row.Cause = fmt.Sprintf("read GitHub's push rulesets for this push (%d GETs sent)", rd.sent)
	}
	p.sink.emit(row)
}

// rulesetCause is the evidence row's sentence: the repository, which rulesets back which patterns (or
// that no inspected ruleset was seen to, and the rest is unknown when the read was incomplete), when the
// rulesets were observed, whether this push read them, and that the pack parser still decides.
func rulesetCause(repo string, ev forgerules.Evidence, observed time.Time, cached bool) string {
	ids := make([]string, len(ev.RulesetIDs))
	for i, id := range ev.RulesetIDs {
		ids[i] = fmt.Sprintf("%d", id)
	}
	var s string
	if len(ev.Backed) > 0 {
		s = fmt.Sprintf("GitHub push ruleset %s on %s spells %d of the run's deny_paths (%s) in its file_path_restriction rule", strings.Join(ids, ", "), repo, len(ev.Backed), strings.Join(ev.Backed, ", "))
	} else {
		s = fmt.Sprintf("no observed match among the %d inspected GitHub push rulesets on %s for the run's %d deny_paths", ev.Inspected, repo, len(ev.Unknown))
	}
	switch {
	case len(ev.Unknown) > 0 && len(ev.Backed) == 0:
		s += fmt.Sprintf("; they are unknown, not Wardyn's rules alone, because the read was incomplete (%s)", ev.Incomplete)
	case len(ev.Unknown) > 0:
		s += fmt.Sprintf("; %d more are unknown, not Wardyn's rules alone, because the read was incomplete (%s)", len(ev.Unknown), ev.Incomplete)
	case len(ev.Unbacked) > 0:
		s += fmt.Sprintf("; %d more are Wardyn's rules alone", len(ev.Unbacked))
	}
	if cached {
		s += "; observed " + observed.UTC().Format(time.RFC3339) + " by an earlier push's read, none made for this one"
	} else {
		s += "; observed " + observed.UTC().Format(time.RFC3339) + " by this push's read"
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
// It counts its reads (and, apart, the requests it submitted) apart from the forge's own comparison (which decides its own forge-read row),
// and returns the count even when it fails part way, so the push's read accounting never depends on
// the outcome. At most 2 + maxForgeRulesets GETs, far inside maxForgeReads. includes_parents is true,
// since organisation-level rulesets 404 without it. Only the first list page is read, and only the
// first maxForgeRulesets push rulesets in full: past either, the read says it is incomplete.
func (f *forgeRepo) readRulesets(ctx context.Context, now time.Time) (rd forgeRulesetRead, err error) {
	own := *f
	own.reads, own.submitted = 0, 0
	defer func() { rd.sent = own.submitted }()
	base := "/repos/" + f.repo
	var repo ghRepoVisibility
	if status, _, err := own.getHeader(ctx, base, &repo); err != nil || status != http.StatusOK {
		return rd, readFailure("the repository", status, err)
	}
	vis := repo.Visibility
	if vis == "" && repo.Private {
		vis = "private"
	}
	var list []ghRulesetSummary
	status, hdr, err := own.getHeader(ctx, fmt.Sprintf("%s/rulesets?includes_parents=true&per_page=%d", base, forgeRulesetsPerPage), &list)
	if err != nil || status != http.StatusOK {
		return rd, readFailure("the rulesets list", status, err)
	}
	rd = forgeRulesetRead{at: now, visibility: vis}
	if len(list) >= forgeRulesetsPerPage || linkHasNext(hdr) {
		rd.incomplete = fmt.Sprintf("only the first page of %d rulesets was read", forgeRulesetsPerPage)
	}
	for _, s := range list {
		if s.Target != "push" || s.Enforcement != "active" {
			continue
		}
		if len(rd.rulesets) == maxForgeRulesets {
			if rd.incomplete != "" {
				rd.incomplete += "; "
			}
			rd.incomplete += fmt.Sprintf("more than %d active push rulesets exist and only the first %d were read", maxForgeRulesets, maxForgeRulesets)
			break
		}
		var full ghRulesetFull
		if status, _, err := own.getHeader(ctx, fmt.Sprintf("%s/rulesets/%d?includes_parents=true", base, s.ID), &full); err != nil || status != http.StatusOK {
			return rd, readFailure(fmt.Sprintf("ruleset %d", s.ID), status, err)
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

// linkHasNext reports whether a response's Link header offers a next page.
func linkHasNext(h http.Header) bool {
	for _, v := range h.Values("Link") {
		for part := range strings.SplitSeq(v, ",") {
			if strings.Contains(part, `rel="next"`) {
				return true
			}
		}
	}
	return false
}

func readFailure(what string, status int, err error) error {
	if err != nil {
		return fmt.Errorf("reading %s: %w", what, err)
	}
	return fmt.Errorf("reading %s: GitHub answered %d", what, status)
}
