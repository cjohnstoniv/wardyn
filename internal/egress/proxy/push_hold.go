// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

// The HELD push: push_rules.require_review_paths.
//
// A push no deny rule refuses, but which introduces a path a review rule
// matches, is parked on its own connection while an admin decides. The
// question is a push_content approval (types.PushContentScope), raised
// through the same internal route and polled on the same cadence as a
// first-use egress hold (approvals.go); git waits on the open request,
// which it won't abort unless http.lowSpeedLimit/lowSpeedTime are set.
//
// THE KEY. A push is identified by its repository, each ref it updates paired
// with the commit it sets that ref to (a delete included), and a digest of
// every matched path — not by its pack bytes, which a retry repacks. The
// control plane dedupes PENDING rows on the whole scope; pushHolds maps the
// same key to the row's id and outcome, so:
//
//   - an approved push is forwarded, and so is every later push of the same
//     commits to the same repository and branches, each commit to the same
//     branch, without a second question — identical commits are identical
//     content. The same commits to ANOTHER repository or branch, or to the
//     same branches in a different assignment, are held again;
//   - a denied push stays denied for the rest of the run;
//   - a hold that times out leaves its row PENDING; a retry waits on that
//     same row instead of raising a second one;
//   - a row EXPIRED or CANCELLED without a decision is forgotten, so the
//     next push of those commits asks afresh.
//
// UNATTENDED RUNS DO NOT HOLD unless the policy says so. A non-interactive run
// has nobody to ask, so a review match is refused at once
// (brokered:git:push-held-unattended) and no row is raised; the control plane
// refuses such a raise too (internal/api's admitPushContentRaise). With
// push_rules.hold_unattended "hold" the push is held as on an interactive run
// (#3926), and a hold that runs out leaves the row pending for a later push of
// the same commits; its refusals still reach the agent in git's own terms.
//
// BOUNDED. At most maxPushHoldsActive pushes are parked at once, and at most
// maxPushHoldKeys distinct pushes are remembered per run; past either, the
// push is refused, never waved on.
//
// Paths ride the structured log (capped at maxDeniedPathsLogged) and the
// refusal body (capped at maxDeniedPathsInBody), never the decision log. The
// raise carries the complete list beside the scope (types.PushPathList) for
// the control plane to keep with the approval.

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/gitpack"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const (
	// ruleSourceGitPushHeld marks a brokered push refused after it was held
	// for review: denied, not decided in time, or not askable.
	ruleSourceGitPushHeld = "brokered:git:push-held"
	// ruleSourceGitPushHeldUnattended marks a push a review rule matched on a
	// run nobody is driving, refused without raising an approval.
	ruleSourceGitPushHeldUnattended = "brokered:git:push-held-unattended"
	// ruleSourceGitPushHeldResend marks a push an admin approved whose bytes were given back
	// before the approval came, so it is refused to be sent again: no one said no.
	ruleSourceGitPushHeldResend = "brokered:git:push-held-resend"
	// defaultPushHold is hold_seconds unset, matching defaultGitApprovalTimeout.
	defaultPushHold = 120 * time.Second
	// maxPushHoldsActive bounds pushes parked at once; each holds a goroutine,
	// a connection and its buffer.
	maxPushHoldsActive = 16
	// maxPushHoldKeys bounds the distinct pushes one run's sidecar remembers.
	maxPushHoldKeys = 256
	// maxHeldPushBytes is the largest push a hold keeps in memory, charged to the run's
	// inspection budget, so it is forwarded the moment an admin approves it: at most
	// maxPushHoldsActive x 1 MiB of the 64 MiB budget. A larger push gives its bytes back before
	// the hold waits and, once approved, is pushed again (awaitPushDecision).
	maxHeldPushBytes = 1 << 20
)

// pushHoldSecond is what one of push_rules.hold_seconds lasts. A var (not a
// const) purely so a test that waits for a push hold to run out need not wait
// a real second; TestPushHoldSecond_ProductionValueUnchanged pins it, and
// TestPushHoldRefusesOnTimeout still waits the real one.
var pushHoldSecond = time.Second

// pushTarget is what a held push's approval names besides its paths and
// commits: the repository as the run's grant names it, and the credential the
// forwarded push authenticates with.
type pushTarget struct {
	repo, actsAs string
	// writeToGit answers a refusal the agent can act on in git's own terms, because git does not print a
	// 403's body: paths that could not be worked out, and a match on a run with nobody to ask. The Entra
	// lane sets its own; applyPushRules sets one from the buffered push for every other lane.
	writeToGit func(w http.ResponseWriter, msg string)
	// dropPush, set for a push larger than maxHeldPushBytes, gives the buffered push back before
	// the hold asks for its approval.
	dropPush func()
}

// appPushTarget is the GitHub App lane's target.
func appPushTarget(orgRepo string, grantID uuid.UUID) pushTarget {
	return pushTarget{repo: githubHost + "/" + orgRepo, actsAs: string(types.GrantGitHubToken) + ":" + grantID.String()}
}

// patPushTarget is the git_pat lane's: the host and the path git named,
// less the receive-pack verb — "dev.azure.com/org/project/_git/repo" on Azure
// DevOps. With canonical (Config.CanonicalPushRepos) a github.com path drops
// ".git" and is lowercased, as parseGitBrokerPath keys the App lane: GitHub
// resolves every such spelling to one repository. Any other forge's path,
// Azure DevOps' included, stays as git named it; the host is already
// lowercased (parsePATBrokerPath).
func patPushTarget(host, rest string, g PATGrant, canonical bool) pushTarget {
	repo := strings.Trim(strings.TrimSuffix(rest, "/git-receive-pack"), "/")
	if canonical && host == githubHost {
		repo = strings.ToLower(strings.TrimSuffix(repo, ".git"))
	}
	return pushTarget{repo: host + "/" + repo, actsAs: string(types.GrantGitPAT) + ":" + g.GrantID.String()}
}

// adoPushTarget is the Azure DevOps Entra lane's: the repository, keyed
// exactly as the REST door's adoRESTTarget keys it (both via adoscope's
// NameKey), so the same repository reaching either door shares one approval
// key — a sticky deny or approval on one spelling isn't reopened by another.
// actsAs is the person's injected credential grant ("api_key:<id>"); the
// control plane recognises that grant as this lane's and labels it with the
// person (internal/api's pushActsAs).
func (p *Proxy) adoPushTarget(host string, keys []string) pushTarget {
	t := pushTarget{repo: host + "/" + strings.Join(keys, "/")}
	if p.inject != nil {
		if id, ok := p.inject.grantIDFor(host); ok {
			t.actsAs = string(types.GrantAPIKey) + ":" + id.String()
		}
	}
	return t
}

// pushReview is what the review rules matched in one push.
type pushReview struct {
	paths []string // every matched path, in match order
	why   string   // why the forge did not clear some, when it was asked
	cmds  []gitpack.Command
	// unresolved: the forge could not answer, so these paths may be nothing the
	// push changed. A refusal must not say the push touches them.
	unresolved bool
}

func (rv pushReview) headline() string {
	if rv.unresolved {
		return "the paths this push changes could not be worked out on this lane, so a review pattern may apply to them and it needs an admin's review"
	}
	return "this push touches paths that need an admin's review"
}

// fix is what the person can change about the push itself.
func (rv pushReview) fix() string {
	return cmp.Or(tipRemedy(rv.why), "remove these paths from the push")
}

// resentHeadline answers a push approved after its bytes were given back for the hold.
func (rv pushReview) resentHeadline() string {
	return "an admin approved this push while it was held, but a push this large is not kept in memory during a hold"
}

func (rv pushReview) deniedHeadline() string {
	if rv.unresolved {
		return "an admin denied this push, whose changed paths could not be worked out on this lane"
	}
	return "an admin denied this push, which touches paths that need review"
}

// maxRefusalLine keeps a refusal inside one side-band packet of the smaller
// band git may ask for (writeADOGitRefusal), with room for its framing.
const maxRefusalLine = 900

// refusalLine is one report-status line: git's "ng" reason ends at a newline.
// The paths go last, so a long list is what the cap cuts.
func refusalLine(headline, why, remedy string, paths []string) string {
	line := "wardyn: " + headline + ". "
	if why != "" {
		line += why + ". "
	}
	line += remedy + ". Paths: " + strings.Join(sampleOf(paths), ", ")
	line = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, line)
	return strings.ToValidUTF8(line[:min(len(line), maxRefusalLine)], "")
}

// pushHolds is the per-run held-push state. The zero value (plus unattended)
// is ready to use.
type pushHolds struct {
	unattended bool

	mu     sync.Mutex
	byKey  map[string]*heldPush
	active int
}

// heldPush is one push's approval and what it came to.
type heldPush struct {
	id    uuid.UUID
	state approvalState // apPending, apApproved or apDenied
}

// pushScope builds the approval's requested_scope from the sorted matched
// paths, and the key pushHolds files it under.
func pushScope(paths []string, cmds []gitpack.Command, t pushTarget) (types.PushContentScope, string) {
	updates := make([]types.PushRefUpdate, len(cmds))
	var refs, commits, pairs []string
	for i, c := range cmds {
		updates[i] = types.PushRefUpdate{Ref: c.Ref, New: c.New}
		if strings.Trim(c.New, "0") != "" { // a delete sets its ref to nothing
			commits = append(commits, c.New)
		}
	}
	slices.SortFunc(updates, func(a, b types.PushRefUpdate) int {
		return cmp.Or(strings.Compare(a.Ref, b.Ref), strings.Compare(a.New, b.New))
	})
	updates = slices.Compact(updates)
	for _, u := range updates {
		refs = append(refs, u.Ref)
		pairs = append(pairs, u.Ref+" "+u.New)
	}
	slices.Sort(commits)
	s := types.PushContentScope{
		Repo:        t.repo,
		Branch:      strings.Join(refs, ", "),
		ActsAs:      t.actsAs,
		Paths:       paths[:min(len(paths), types.PushContentMaxPaths)],
		PathsTotal:  len(paths),
		Commits:     slices.Compact(commits),
		Updates:     updates,
		PathsDigest: types.PushPathsDigest(paths),
	}
	// The WHOLE question, as the control plane dedups it: an approval of these
	// commits for one repository, each set to its own ref, says nothing about
	// another repository or another assignment of them to refs.
	return s, strings.Join([]string{s.Repo, s.PathsDigest, strings.Join(pairs, ",")}, "\x00")
}

// quotePath is p as git names it with core.quotePath on (quote_c_style):
// unchanged unless it holds a control byte, '"', '\\', DEL or non-ASCII,
// then double-quoted with C escapes. A held push's paths are named this way
// everywhere — card, list, digest, dedup key — because the wire is JSON: a
// non-UTF-8 path would reach the control plane altered and fail its own
// digest. Quoting is one-to-one, so distinct paths stay distinct.
func quotePath(p string) string {
	if !strings.ContainsFunc(p, func(r rune) bool { return r < 0x20 || r == '"' || r == '\\' || r >= 0x7f }) {
		return p
	}
	var b strings.Builder
	b.WriteByte('"')
	for i := 0; i < len(p); i++ {
		switch c := p[i]; {
		case c == '"' || c == '\\':
			b.WriteByte('\\')
			b.WriteByte(c)
		case c >= 0x07 && c <= 0x0d:
			b.WriteByte('\\')
			b.WriteByte("abtnvfr"[c-0x07])
		case c < 0x20 || c >= 0x7f:
			fmt.Fprintf(&b, "\\%03o", c)
		default:
			b.WriteByte(c)
		}
	}
	b.WriteByte('"')
	return b.String()
}

// holdPush decides a push the review rules matched: forwarded (true) once an
// admin approves it, refused otherwise. It writes the refusal itself.
func (p *Proxy) holdPush(w http.ResponseWriter, r *http.Request, rules *pushRuleSet, rv pushReview,
	target pushTarget, subject slog.Attr, deny func(ruleSource string)) bool {
	paths := make([]string, len(rv.paths))
	for i, pth := range rv.paths {
		paths[i] = quotePath(pth)
	}
	paths = slices.Compact(slices.Sorted(slices.Values(paths)))
	scope, key := pushScope(paths, rv.cmds, target)
	slog.WarnContext(r.Context(), "wardyn-proxy: git push touches paths that need review",
		slog.String("run_id", p.runID.String()),
		subject,
		slog.Int("review_paths", len(paths)),
		slog.Any("paths", sampleOf(paths)),
		slog.Any("commits", scope.Commits),
		slog.String("reason", rv.why),
		slog.Bool("unresolved", rv.unresolved),
		slog.Bool("unattended", p.pushHolds.unattended))
	noun := "matched"
	if rv.unresolved {
		noun = "unresolved"
	}
	refuseTo := func(toGit bool, src, headline, remedy string) bool {
		deny(src)
		if target.writeToGit != nil && toGit {
			target.writeToGit(w, refusalLine(headline, rv.why, remedy, paths))
			return false
		}
		http.Error(w, pathsBody("wardyn: "+headline, paths, noun, rv.why, remedy), http.StatusForbidden)
		return false
	}
	refuse := func(src, headline, remedy string) bool {
		return refuseTo(rv.unresolved || p.pushHolds.unattended, src, headline, remedy)
	}
	// Approved after its bytes were given back: said where git prints it, since the push must be sent again.
	resent := func() bool {
		return refuseTo(true, ruleSourceGitPushHeldResend, rv.resentHeadline(), "push the same commits again; the approval lets them through")
	}
	if p.pushHolds.unattended && !rules.holdUnattended {
		remedy := rv.fix() + ", or run the task interactively so an admin can approve it"
		if rv.unresolved && tipRemedy(rv.why) == "" {
			remedy = "retry the push, build it directly on the branch it updates or on the default branch, or run the task interactively so an admin can approve it"
		}
		return refuse(ruleSourceGitPushHeldUnattended, rv.headline()+", and this run is unattended, so nobody can be asked", remedy)
	}
	id, state, why := p.pushHolds.admit(key)
	switch {
	case state == apApproved:
		return true
	case state == apDenied:
		return refuse(ruleSourceGitPushHeld, rv.deniedHeadline(), rv.fix())
	case why != "":
		return refuse(ruleSourceGitPushHeld, why, "retry the push later")
	}
	defer p.pushHolds.leave()
	return p.awaitPushDecision(w, r, rules.hold, id, scope, types.NewPushPathList(paths), key, rv, refuse, target.dropPush, resent)
}

// admit files key and takes an active slot. A push already decided comes back
// with its state and takes none; one that cannot be held comes back with why.
func (h *pushHolds) admit(key string) (uuid.UUID, approvalState, string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	e := h.byKey[key]
	switch {
	case e != nil && e.state != apPending:
		return e.id, e.state, ""
	case e == nil && len(h.byKey) >= maxPushHoldKeys:
		return uuid.Nil, apNone, "this run has held too many different pushes for review; no more will be asked about"
	case h.active >= maxPushHoldsActive:
		return uuid.Nil, apNone, "too many pushes are already waiting for review"
	}
	h.active++
	if e == nil {
		return uuid.Nil, apPending, ""
	}
	return e.id, apPending, ""
}

func (h *pushHolds) leave() {
	h.mu.Lock()
	h.active--
	h.mu.Unlock()
}

// record stores what id came to, unless key has since been filed under a
// different approval (discriminate, then store — approvals.go ResolveWait's
// order).
func (h *pushHolds) record(key string, id uuid.UUID, state approvalState) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.byKey == nil {
		h.byKey = map[string]*heldPush{}
	}
	e := h.byKey[key]
	switch {
	case e == nil && state != apNone:
		h.byKey[key] = &heldPush{id: id, state: state}
	case e == nil, e.id != id:
	case state == apNone:
		delete(h.byKey, key)
	default:
		e.state = state
	}
}

// awaitPushDecision raises (or rejoins) the push's approval and polls it until
// it is decided or the hold runs out. drop (when set) gives the buffered push
// back before the approval is raised or rejoined, and an approval after that is
// answered by resent: the bytes to forward are gone.
func (p *Proxy) awaitPushDecision(w http.ResponseWriter, r *http.Request, hold time.Duration, id uuid.UUID,
	scope types.PushContentScope, list types.PushPathList, key string, rv pushReview, refuse func(src, headline, remedy string) bool,
	drop func(), resent func() bool) bool {
	headline := rv.headline()
	if p.approval == nil {
		return refuse(ruleSourceGitPushHeld, headline+", and this proxy has no way to ask for one", "retry the push")
	}
	if hold = holdFor(r.Context(), hold); hold <= 0 {
		// An engine request with no hold time left is refused now, not left to a reset stream.
		return refuse(ruleSourceGitPushHeld, headline+", and this request has no hold time left to wait for a decision",
			"push the same commits again to ask again")
	}
	ctx, cancel := context.WithTimeout(r.Context(), hold)
	defer cancel()
	// Given back before any approval I/O: raising or rejoining the approval and each poll can take as long as
	// the control plane likes, and the buffer's charge is the run's LLM inspection room for all of it.
	if drop != nil {
		drop()
	}
	if id != uuid.Nil {
		// A retry rejoining the held push: the console reads the row as held for this hold too.
		if body, err := json.Marshal(struct {
			Kind           types.ApprovalKind     `json:"kind"`
			RequestedScope types.PushContentScope `json:"requested_scope"`
			RejoinID       uuid.UUID              `json:"rejoin_id"`
		}{types.ApprovalPushContent, scope, id}); err == nil {
			_, _ = p.approval.raiseBytes(ctx, body)
		}
	}
	if id == uuid.Nil {
		body, err := json.Marshal(struct {
			Kind           types.ApprovalKind     `json:"kind"`
			RequestedScope types.PushContentScope `json:"requested_scope"`
			PathList       types.PushPathList     `json:"path_list"`
		}{types.ApprovalPushContent, scope, list})
		if err == nil {
			id, err = p.approval.raiseBytes(ctx, body)
		}
		var refused *raiseRefusedError
		if errors.As(err, &refused) {
			return refuse(ruleSourceGitPushHeld, fmt.Sprintf("%s, and Wardyn refused the request for one (%d)", headline, refused.status),
				"pushing again will be refused the same way: "+rv.fix()+", or ask an admin")
		}
		if err != nil {
			return refuse(ruleSourceGitPushHeld, headline+", and the request for one could not be raised",
				"retry the push")
		}
		p.pushHolds.record(key, id, apPending)
	}
	tick := time.NewTicker(holdPollInterval)
	defer tick.Stop()
	for {
		// Polled at once as well as on each tick: a retry rejoining a row that
		// was decided while nobody was waiting is answered without a delay.
		if ar, ok := p.approval.fetch(ctx, id); ok {
			switch ar.State {
			case types.ApprovalApproved:
				p.pushHolds.record(key, id, apApproved)
				if drop != nil {
					return resent()
				}
				return true
			case types.ApprovalDenied:
				p.pushHolds.record(key, id, apDenied)
				return refuse(ruleSourceGitPushHeld, rv.deniedHeadline(), rv.fix())
			case types.ApprovalExpired, types.ApprovalCancelled:
				p.pushHolds.record(key, id, apNone)
				return refuse(ruleSourceGitPushHeld, headline+", and the request closed without a decision",
					"push again to ask again")
			}
		}
		select {
		case <-ctx.Done():
			remedy := "the request is still in the console; push the same commits again once it is approved"
			if p.pushHolds.unattended {
				remedy = "the request stays open in the console; once it is approved, push the same commits again"
			}
			return refuse(ruleSourceGitPushHeld,
				fmt.Sprintf("%s, and nobody decided within %s", headline, hold.Round(time.Millisecond)), // a capped hold is not a whole second
				remedy)
		case <-tick.C:
		}
	}
}
