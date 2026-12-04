// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package proxy

// Push CONTENT rules: what a brokered git push may contain, as opposed to
// where it may land (confinePush is the WHERE).
//
// Three outcomes:
//   - the buffered request or an inspectable pack exceeds an inspection/
//     gitpack ceiling, so it's refused rather than waved through unread
//     (brokered:git:push-too-large) — fix: push fewer commits at a time;
//   - the inspector can't answer from the request's own bytes (thin pack,
//     unreadable content-coding, malformed pack) (brokered:git:push-uninspectable);
//   - an introduced path matches a deny rule (brokered:git:push-rules).
//
// A push none of those refuses, but that introduces a path matching
// require_review_paths, is HELD for an admin's decision (push_hold.go) —
// matched the same way as a deny rule, and only once no deny rule matched.
//
// Entered independently of branch-namespace confinement: both brokered lanes
// call this step outside the block that decides whether confinePush runs.
// git_push_any_branch is a WHERE opt-out and must never switch off this WHAT
// control — wiring it inside that block would let a policy with deny_paths
// and git_push_any_branch: true read as governed while enforcing nothing.
//
// SECURITY: a refused push is never forwarded, even though its credential may
// already exist (both lanes run this ahead of their token lookup, so a push
// refused by its own bytes never mints one). Discovery (GET info/refs before
// every push) already minted or reused the credential, so the forge read
// these rules need normally reuses it too — these rules decide what reaches
// the forge, not whether a credential is issued.
//
// Offending paths never ride the decision log's free-text fields (reserved
// for dial-shaped refusals); they go to the structured log and, capped at
// ten, to the refusal body — git drops a receive-pack 403's body, so the
// person reads paths from the run's decision stream and this log, not their
// terminal. A sideband report-status would render but is refused for
// confinePush's reason: it would claim "unpack ok" for a pack never forwarded.
//
// What the rules see (full detail in internal/gitpack's package comment,
// docs/POLICIES.md, threatmodel/THREAT-MODEL.md): a pack omits every object
// the forge already stores, and a governed push lands on the run's own
// branch, so the new tree is enumerated fully — every root file is reported
// whether touched or not, and every directory the pack doesn't carry is one
// OPAQUE entry (symlinks and submodules are opaque the same way, since a
// checkout resolves paths beneath them to content no tree entry here names).
// An opaque entry matches a pattern that could match anything beneath it
// (matchesBeneath).
//
// History the pack re-sends is cleared against the forge first (push_forge.go).
// A matched entry the pack carries is refused from the pack alone; one it
// doesn't carry is compared against the forge's copy at the same path in a
// commit the push builds on — unchanged means dropped. Every other outcome
// (different/absent entry, no vouching commit, unreadable forge) refuses.
//
// max_file_size_mib reads the same change set: a carried file over the limit is
// refused from the pack alone; one whose size the pack doesn't carry is cleared
// against the forge like a matched entry and refused when it can't be.
//
// deny_new_executables reads it too: a file executable in the pushed tree that
// the carried parent tree held not executable, or not at all, is refused from
// the pack alone. One with no carried base, and every directory the pack
// doesn't carry, is cleared only when the forge shows the same path executable
// (a directory: unchanged) in a commit the push builds on, and refused otherwise.

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/gitpack"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

const (
	// ruleSourceGitRules marks a brokered push refused because a path it
	// introduces matched push_rules.deny_paths.
	ruleSourceGitRules = "brokered:git:push-rules"
	// ruleSourceGitPackBig marks a push refused because its body exceeds
	// push_rules.max_inspect_pack_mib, or an inspectable pack costs more than
	// gitpack's own ceilings (gitpack.ErrTooLarge). Refused rather than held —
	// holding would ask someone to approve a push nobody inspected. Fix: push
	// fewer commits at a time.
	ruleSourceGitPackBig = "brokered:git:push-too-large"
	// ruleSourceGitPackBlind marks a push refused because the inspector
	// couldn't answer from the request's own bytes (thin pack, unreadable
	// shape, gitpack.ErrUninspectable) or a control error left the rules
	// unable to run.
	ruleSourceGitPackBlind = "brokered:git:push-uninspectable"
	// ruleSourceGitForgeRead marks the broker's own credentialed reads of
	// api.github.com on a push's behalf — one ALLOW row per push that read
	// the forge, so an egress review sees them.
	ruleSourceGitForgeRead = "brokered:git:forge-read"
	// defaultInspectPackMiB is the default ceiling for push_rules that don't
	// set max_inspect_pack_mib. Kept below the 0..64 range validatePushRules
	// admits, since raising the ceiling is the remedy for a too-large refusal.
	defaultInspectPackMiB = 32
	// maxDeniedPathsInBody caps the offending paths the sandbox is told about.
	maxDeniedPathsInBody = 10
	// maxDeniedPathsLogged caps the offending paths the structured log
	// carries. The count is always exact; the list is a sample (a first push
	// to a new branch can match six figures of paths).
	maxDeniedPathsLogged = 100
	// maxGlobOps bounds the pattern-against-segment comparisons one push may
	// cost. deny_paths has no count cap (a clamp's union can be longer than
	// either side authored), so up to ~131,000 patterns can meet 200,000
	// changed paths inside a sandbox — the matcher bounds its own work and
	// refuses over the ceiling rather than grinding, like gitpack's own tree
	// walk.
	maxGlobOps = 8 << 20
	// maxPatternSegments bounds one compiled pattern's segments, far above any
	// real one: validation caps an entry at 256 bytes and a request body at
	// 1 MiB. It tells code scanning the matcher's allocations cannot overflow.
	maxPatternSegments = 1 << 20
)

// errGlobBudget is the too-much-work refusal, reported like a pack over one
// of gitpack's ceilings: an unevaluated rule must never read as a pass.
var errGlobBudget = errors.New("the push_rules pattern list is too large to evaluate against this push")

// pushRuleSet is a run's push_rules compiled once, at policy-compile time, so
// per-request matching doesn't re-split the policy for every path a push
// carries. Nil means no content rules (types.PushRulesSpec.IsSet).
type pushRuleSet struct {
	// deny holds each deny_paths entry split into segments.
	deny [][]string
	// denyPaths is the same entries as written, for the forge-ruleset evidence (push_forge_ruleset.go).
	denyPaths []string
	// review holds each require_review_paths entry, split the same way.
	review [][]string
	// hold is how long a push a review rule matches waits for its decision.
	hold time.Duration
	// unreadable is the first deny_paths/require_review_paths entry
	// types.DenyPathSegments refused. Write-time validation should already
	// catch this; if a policy bypassed it, every push is refused rather than
	// silently compiling to a pattern that matches nothing.
	unreadable string
	// inspectMax is how many bytes of the request are buffered before the push
	// is refused as too large.
	inspectMax int64
	// maxFileBytes refuses a pushed file larger than this; 0 is off.
	maxFileBytes int64
	// denyNewExec refuses a push that adds an executable file or makes one
	// executable.
	denyNewExec bool
	// denyAll refuses every push before its body is read: content, ref
	// updates and deletes alike.
	denyAll        bool
	holdUnattended bool // push_rules.hold_unattended "hold": a review match on an unattended run holds instead of refusing
}

// compilePushRules builds the compiled form, or nil when the spec carries no
// actual rule. Each entry is read through types.DenyPathSegments, the reading
// write-time validation uses too.
func compilePushRules(s *types.PushRulesSpec) *pushRuleSet {
	if !s.IsSet() {
		return nil
	}
	rs := &pushRuleSet{inspectMax: int64(defaultInspectPackMiB) << 20, hold: defaultPushHold}
	if s.MaxInspectPackMiB > 0 {
		rs.inspectMax = int64(s.MaxInspectPackMiB) << 20
	}
	if s.HoldSeconds > 0 {
		// The sidecar's last door, as configureHold is for first_use_hold_seconds:
		// a policy stored before its bound existed reaches here unvalidated.
		rs.hold = min(time.Duration(s.HoldSeconds)*pushHoldSecond, maxHoldTimeout)
	}
	rs.maxFileBytes = int64(s.MaxFileSizeMiB) << 20
	rs.denyNewExec = s.DenyNewExecutables
	rs.denyAll = s.DenyAll
	rs.holdUnattended = s.HoldUnattended == types.HoldUnattendedHold
	rs.deny = rs.compile(s.DenyPaths)
	rs.denyPaths = s.DenyPaths
	rs.review = rs.compile(s.RequireReviewPaths)
	return rs
}

// compile splits each entry, recording the first one it cannot read.
func (rs *pushRuleSet) compile(pats []string) [][]string {
	var out [][]string
	for _, pat := range pats {
		segs, err := types.DenyPathSegments(pat)
		if err != nil {
			rs.unreadable = cmp.Or(rs.unreadable, pat)
			continue
		}
		out = append(out, segs)
	}
	return out
}

// match reports the entries one of pats claims: those the pack carries come
// back in hits (named as shownPath names them), those it doesn't carry come
// back whole in unknown for the forge to clear or not (push_forge.go). Stops
// at the first pattern that claims an entry — the answer is per path.
//
// An opaque entry (gitpack.Change.Opaque: uncarried directory, symlink,
// submodule) is claimed when a pattern could match anything beneath it, since
// what's beneath is unknown and must be treated as matched.
//
// hits holds references to the Change paths, not copies, and is every
// claimed path (the held-push dedup key needs them all).
func match(pats [][]string, changes []gitpack.Change) (hits []string, unknown []gitpack.Change, err error) {
	budget := maxGlobOps
	for _, c := range changes {
		ok, err := claims(pats, c, &budget)
		switch {
		case err != nil:
			return nil, nil, err
		case !ok:
		case c.Carried():
			hits = append(hits, shownPath(c))
		default:
			unknown = append(unknown, c)
		}
	}
	return hits, unknown, nil
}

// claims reports whether one of pats claims c, as match reads a pattern.
func claims(pats [][]string, c gitpack.Change, budget *int) (bool, error) {
	var segs []string // the root is zero segments, not one empty one
	if c.Path != "" {
		segs = strings.Split(c.Path, "/")
	}
	opaque := c.Opaque()
	for _, pat := range pats {
		ok, err := matchSegments(pat, segs, budget)
		if err == nil && !ok && opaque {
			ok, err = matchesBeneath(pat, segs, budget)
		}
		if err != nil || ok {
			return ok, err
		}
	}
	return false, nil
}

// sampleOf is the capped slice of paths the structured log carries.
func sampleOf(paths []string) []string {
	return paths[:min(len(paths), maxDeniedPathsLogged)]
}

// shownPath is how a claimed entry is named to the person: an uncarried
// directory ends in "/" (the whole tree is "/"), so a refusal naming ".github/"
// reads as the directory it is rather than as a file.
func shownPath(c gitpack.Change) string {
	if c.Mode == gitpack.ModeUncarried {
		return c.Path + "/"
	}
	return c.Path
}

// matchesBeneath reports whether pat could match some path strictly beneath
// name — whether the pattern can consume every segment of name and still
// have a segment left for what lies under it. at[i] is true when pat[:i]
// matches the segments read so far; "**" may match none of them and stays
// in place to consume another.
//
// A remaining segment is assumed to match — the conservative answer for a
// deny rule.
func matchesBeneath(pat, name []string, budget *int) (bool, error) {
	if len(pat) > maxPatternSegments {
		return false, errGlobBudget // refused like an over-budget push, never read as a pass
	}
	at := make([]bool, len(pat)+1)
	at[0] = true
	spreadStars(pat, at)
	for _, seg := range name {
		next := make([]bool, len(pat)+1)
		for i := range pat {
			if !at[i] {
				continue
			}
			if pat[i] == "**" {
				next[i] = true
				continue
			}
			ok, err := matchSegment(pat, i, seg, budget)
			if err != nil {
				return false, err
			}
			next[i+1] = next[i+1] || ok
		}
		at = next
		spreadStars(pat, at)
	}
	return slices.Contains(at[:len(pat)], true), nil
}

// spreadStars lets each reachable "**" match zero segments.
func spreadStars(pat []string, at []bool) {
	for i, p := range pat {
		if at[i] && p == "**" {
			at[i+1] = true
		}
	}
}

// matchSegments matches a pre-split deny pattern against a pre-split path.
// "**" matches zero or more whole segments; wildcards inside one segment are
// path.Match's and never cross a separator. Ordinary backtracking walk —
// worst case the product of the two lengths — charged against budget.
func matchSegments(pat, name []string, budget *int) (bool, error) {
	star, retry := -1, 0
	i, j := 0, 0
	for j < len(name) {
		switch {
		case i < len(pat) && pat[i] == "**":
			star, retry = i, j
			i++
		default:
			ok, err := matchSegment(pat, i, name[j], budget)
			if err != nil {
				return false, err
			}
			if ok {
				i++
				j++
				continue
			}
			if star < 0 {
				return false, nil
			}
			// Let the "**" swallow one more segment and try again.
			retry++
			i, j = star+1, retry
		}
	}
	for i < len(pat) && pat[i] == "**" {
		i++
	}
	return i == len(pat), nil
}

// matchSegment compares one pattern segment against one path segment,
// charging the comparison against budget.
//
// path.Match is used so "*", "?" and character classes mean what they mean
// everywhere else in Go. An unterminated "[" isn't a valid Go pattern; rather
// than let the rule silently match nothing, the segment is compared
// literally, matching what someone who put a bracket in a filename meant.
func matchSegment(pat []string, i int, seg string, budget *int) (bool, error) {
	if i >= len(pat) {
		return false, nil
	}
	if *budget <= 0 {
		return false, errGlobBudget
	}
	*budget--
	ok, err := path.Match(pat[i], seg)
	if err != nil {
		return pat[i] == seg, nil
	}
	return ok, nil
}

// nonIdentityEncoding reports a Content-Encoding this proxy can't read past,
// and the value to name in the refusal. git doesn't compress receive-pack
// bodies, but an encoded body must never be waved through unparsed — that
// would silently bypass every rule that reads the body.
func nonIdentityEncoding(h http.Header) (string, bool) {
	encs := h["Content-Encoding"] // Values' result for a canonical key, indexed so code scanning sees a non-secret header
	if len(encs) > 1 {
		return strings.Join(encs, ","), true
	}
	if len(encs) == 1 && encs[0] != "" && !strings.EqualFold(encs[0], "identity") {
		return encs[0], true
	}
	return "", false
}

// rules and entryErr come from rulesForRemote: rules is the content rules of the
// entry that owns the remote (nil: none), and entryErr, when set, says the entry
// could not be derived and refuses the push.
//
// applyPushRules is the push CONTENT-rules step, shared by both brokered git
// lanes exactly as confinePush is: buffers the request to the run's
// inspection ceiling, reads what the push would change, refuses a push that
// is too large, unreadable, or carries a denied path, and holds one that
// needs review until an admin decides (push_hold.go).
//
// body is what the previous step left to forward; the returned reader
// replays the same bytes on success. On refusal it writes the response
// itself (through deny, so each lane records against its own host) and
// returns ok=false — text lives here so both lanes say the same thing.
//
// A run with no content rules gets its body back untouched, unbuffered.
//
// forge reads what the pack doesn't carry from the lane's own forge; nil
// when the lane can't (keeps the strict reading, push_forge.go). target is
// what a held push's approval names as repository and identity.
//
// The returned release MUST be deferred by the caller (like
// scanBufferedBody's): the buffer stays charged to the retained budget until the
// forwarded request is done with it. Always non-nil, safe to call more than
// once.
func (p *Proxy) applyPushRules(w http.ResponseWriter, r *http.Request, body io.Reader,
	subject slog.Attr, deny func(ruleSource string), forge *forgeRepo, target pushTarget, rules *pushRuleSet, entryErr string) (io.Reader, func(), bool) {
	noRelease := func() {}
	if entryErr != "" {
		p.refusePush(w, r, subject, deny, ruleSourceGitPushEntry, http.StatusForbidden, entryErr)
		return nil, noRelease, false
	}
	if rules == nil {
		return body, noRelease, true
	}
	if rules.denyAll {
		p.refusePush(w, r, subject, deny, ruleSourceGitPushDenyAll, http.StatusForbidden, pushDenyAllRefusal)
		return nil, noRelease, false
	}
	p.recordForgeRulesets(r, forge, rules, rules.denyPaths, subject)
	buf, review, release, ok := p.inspectPush(w, r, rules, body, subject, deny, forge)
	if !ok {
		return nil, noRelease, false
	}
	// Held outside the inspection slot (already released by inspectPush): a
	// hold lasts minutes and the slot belongs to the whole engine.
	if len(review.paths) > 0 {
		if target.writeToGit == nil {
			// git prints a rejected ref's reason but not a 403's body: answer the refusals
			// holdPush writes to git (unattended, or paths not worked out) from the push's own head.
			head := receivePackHead(buf)
			target.writeToGit = func(w http.ResponseWriter, msg string) { writeADOGitRefusal(w, head, msg) }
		}
		if len(buf) > maxHeldPushBytes {
			// Not kept for the hold: the run's LLM inspection shares the budget it is charged to. Given back
			// before the approval is asked for, so no wait on the control plane holds the charge.
			target.dropPush = func() { buf = nil; release() }
		}
		if !p.holdPush(w, r, rules, review, target, subject, deny) {
			release()
			return nil, noRelease, false
		}
	}
	return bytes.NewReader(buf), release, true
}

// inspectPush is applyPushRules' work inside the inspection slot: the buffer,
// the verdict, and — when no deny rule matched — what the review rules match.
func (p *Proxy) inspectPush(w http.ResponseWriter, r *http.Request, rules *pushRuleSet, body io.Reader,
	subject slog.Attr, deny func(ruleSource string), forge *forgeRepo) ([]byte, pushReview, func(), bool) {
	noRelease := func() {}
	if rules.unreadable != "" {
		p.refusePush(w, r, subject, deny, ruleSourceGitPackBlind, http.StatusUnsupportedMediaType,
			fmt.Sprintf("wardyn: cannot enforce push content rules: push_rules entry %q is not a"+
				" pattern the broker can read\nask an operator to correct it", rules.unreadable))
		return nil, pushReview{}, noRelease, false
	}
	if enc, bad := nonIdentityEncoding(r.Header); bad {
		p.refusePush(w, r, subject, deny, ruleSourceGitPackBlind, http.StatusUnsupportedMediaType,
			"wardyn: cannot enforce push content rules on a "+enc+"-encoded push body")
		return nil, pushReview{}, noRelease, false
	}
	// Shares the LLM inspection path's slot and byte budget (scanBufferedBody):
	// the sidecar runs under a hard 256 MiB cgroup cap, and a push is a small
	// body that can inflate to what gitpack's ceilings allow (four compressed
	// 31 MiB blobs is a 34 KB request and 124 MiB of heap; three at once
	// OOM-kill the run's only network path). The body is read before the slot,
	// charged to the byte budget until the caller releases it. A wait that
	// expires fails closed — the push is refused, never forwarded unread.
	busy := func() {
		p.refusePush(w, r, subject, deny, ruleSourceGitPackBlind, http.StatusServiceUnavailable,
			"wardyn: cannot enforce push content rules: timed out waiting to inspect this push\nretry it")
	}
	// One byte past the ceiling is how "over it" is known without reading what
	// is past it.
	buf, release, err := p.scan.readBody(r.Context(), body, r.ContentLength, rules.inspectMax)
	if errors.Is(err, errScanBusy) {
		busy()
		return nil, pushReview{}, noRelease, false
	}
	if err != nil {
		p.refusePush(w, r, subject, deny, ruleSourceGitPackBlind, http.StatusUnsupportedMediaType,
			"wardyn: cannot enforce push content rules: the push body could not be read")
		return nil, pushReview{}, noRelease, false
	}
	kept := false
	defer func() {
		if !kept {
			release()
		}
	}()
	if int64(len(buf)) > rules.inspectMax {
		p.refusePush(w, r, subject, deny, ruleSourceGitPackBig, http.StatusRequestEntityTooLarge,
			fmt.Sprintf("wardyn: this push is larger than the %d MiB its content rules can inspect"+
				"\npush fewer commits, or ask an operator to raise push_rules.max_inspect_pack_mib",
				rules.inspectMax>>20))
		return nil, pushReview{}, noRelease, false
	}
	// The whole scan budget: a pack's heap follows what it inflates to, not its size.
	free, err := p.scan.takeSlot(r.Context(), math.MaxInt64)
	if err != nil {
		busy()
		return nil, pushReview{}, noRelease, false
	}
	defer free()
	res, err := gitpack.Inspect(buf)
	if errors.Is(err, gitpack.ErrTooLarge) {
		remedy := "push fewer commits at a time"
		switch {
		case errors.Is(err, gitpack.ErrTooDeep):
			remedy = "push a tree with fewer levels of nested directories"
		case errors.Is(err, gitpack.ErrTooManyParents):
			remedy = "merge fewer branches in one commit"
		}
		p.refusePush(w, r, subject, deny, ruleSourceGitPackBig, http.StatusRequestEntityTooLarge,
			"wardyn: cannot enforce push content rules on this push: "+err.Error()+"\n"+remedy)
		return nil, pushReview{}, noRelease, false
	}
	var absent *gitpack.MissingObjectError
	if errors.As(err, &absent) && absent.Commands == nil {
		p.refusePush(w, r, subject, deny, ruleSourceGitPackBlind, http.StatusUnsupportedMediaType,
			missingTargetsBody(absent.Refs))
		return nil, pushReview{}, noRelease, false
	}
	if absent != nil {
		// The request carries no object at all: it adds no content exactly when
		// the forge already holds every commit it points a ref at (forgeRepo.held).
		// The branch rules ran before this; the content rules have nothing to read.
		fctx, fcancel := context.WithTimeout(r.Context(), forgeReadWait)
		why := forge.forRule(adoClears.noObjects).held(fctx, absent.Commands)
		fcancel()
		if forge != nil && forge.reads > 0 {
			p.sink.emit(decisionLog(egress.Request{RunID: p.runID, Host: forge.apiHost(), Port: 443,
				Method: http.MethodGet, Time: p.now(), Relayed: p.relayLane(r.Context())}, egress.Allow, ruleSourceGitForgeRead))
		}
		if why != "" {
			p.refusePush(w, r, subject, deny, ruleSourceGitPackBlind, http.StatusUnsupportedMediaType,
				noNewCommitsBody(absent.Refs, why))
			return nil, pushReview{}, noRelease, false
		}
		slog.InfoContext(r.Context(), "wardyn-proxy: git push carries no new content; the forge holds every commit it sets",
			slog.String("run_id", p.runID.String()),
			subject,
			slog.Int("refs", len(absent.Refs)))
		res, err = gitpack.Result{Commands: absent.Commands}, nil
	}
	if err != nil {
		p.refusePush(w, r, subject, deny, ruleSourceGitPackBlind, http.StatusUnsupportedMediaType,
			"wardyn: cannot enforce push content rules on this push: "+err.Error()+
				"\npush from a complete clone (git fetch --unshallow) so the pack carries"+
				" every object it deltifies against")
		return nil, pushReview{}, noRelease, false
	}
	if ref := namedTwice(res.Commands); ref != "" {
		p.refusePush(w, r, subject, deny, ruleSourceGitPackBlind, http.StatusUnsupportedMediaType,
			"wardyn: cannot enforce push content rules on this push: it names "+ref+" more than once"+
				"\nsend one update for each ref")
		return nil, pushReview{}, noRelease, false
	}
	denied, why, err := p.matchedPaths(r, rules.deny, res, forge.forRule(adoClears.denyPaths), subject, false)
	if err != nil {
		p.refusePush(w, r, subject, deny, ruleSourceGitPackBlind, http.StatusUnsupportedMediaType,
			"wardyn: cannot enforce push content rules on this push: "+err.Error()+
				"\nask an operator to shorten push_rules.deny_paths")
		return nil, pushReview{}, noRelease, false
	}
	if len(denied) > 0 {
		deny(ruleSourceGitRules)
		slog.WarnContext(r.Context(), "wardyn-proxy: git push denied by content rules",
			slog.String("run_id", p.runID.String()),
			subject,
			slog.Int("denied_paths", len(denied)),
			slog.Any("paths", sampleOf(denied)),
			slog.String("reason", why))
		p.denyAttributed(w, deniedPathsBody(denied, why), http.StatusForbidden)
		return nil, pushReview{}, noRelease, false
	}
	if rules.maxFileBytes > 0 && !p.refuseLargeFiles(w, r, func(cs []gitpack.Change) ([]string, []gitpack.Change, error) {
		return oversize(rules.maxFileBytes, cs)
	}, res, forge.forRule(adoClears.maxFileSize), subject, deny) {
		return nil, pushReview{}, noRelease, false
	}
	if rules.denyNewExec && !p.refuseNewExecutables(w, r, res, forge.forRule(adoClears.newExecutables), subject, deny) {
		return nil, pushReview{}, noRelease, false
	}
	review := pushReview{cmds: res.Commands}
	if review.paths, review.why, err = p.matchedPaths(r, rules.review, res, forge.forRule(adoClears.reviewPaths), subject, p.pushHoldRemovals); err != nil {
		p.refusePush(w, r, subject, deny, ruleSourceGitPackBlind, http.StatusUnsupportedMediaType,
			"wardyn: cannot enforce push content rules on this push: "+err.Error()+
				"\nask an operator to shorten push_rules.require_review_paths")
		return nil, pushReview{}, noRelease, false
	}
	review.unresolved = review.why != "" && review.why != whyChanged && review.why != whyTipChanged && review.why != whyBranchDeleted
	// The buffer outlives the slot, forwarded or held from here, and stays charged (a large held push gives it
	// back: maxHeldPushBytes).
	kept = true
	return buf, review, release, true
}

// namedTwice is the first ref a push names in two commands, or "". git sends
// one command for each ref; two would let a delete hide the tip a create
// beside it replaces.
func namedTwice(cmds []gitpack.Command) string {
	seen := map[string]bool{}
	for _, c := range cmds {
		if seen[c.Ref] {
			return c.Ref
		}
		seen[c.Ref] = true
	}
	return ""
}

// matchedPaths is the verdict of one pattern list on one inspected push:
// every path it claims, and why when the forge was asked. A push the pack
// alone passes is still asked what the tip of each branch it updates holds
// (tipChanges). With removals, the tip comparison also reports what the push
// removes from a branch (forgeRepo.removedFromTip).
func (p *Proxy) matchedPaths(r *http.Request, pats [][]string, res gitpack.Result, forge *forgeRepo,
	subject slog.Attr, removals bool) (paths []string, why string, err error) {
	if len(pats) == 0 {
		return nil, "", nil
	}
	paths, left, why, err := p.claimedEntries(r, func(cs []gitpack.Change) ([]string, []gitpack.Change, error) {
		return match(pats, cs)
	}, (*forgeRepo).heldAtAny, res, forge, subject)
	// Also when the first comparison found something: a held push must name
	// every path. The first comparison's reason for what it left stands unless
	// this one could not finish, which leaves the push unresolved.
	if err == nil && (why == "" || why == whyChanged) {
		more, tipWhy, err := p.tipChanges(r, pats, res, forge, removals)
		if err != nil {
			return nil, "", err
		}
		first := len(left) > 0
		if left = append(left, more...); len(more) > 0 && (!first || tipWhy != whyTipChanged) {
			why = tipWhy
		}
	}
	named := make(map[string]bool, len(paths))
	for _, pth := range paths {
		named[pth] = true
	}
	for _, c := range left {
		if s := shownPath(c); !named[s] {
			named[s] = true
			paths = append(paths, s)
		}
	}
	return paths, why, err
}

// claimedEntries runs one rule's claim over an inspected push: claim splits
// the changes into those the pack carries (hits, claimed outright) and those
// it doesn't (unknown, for the forge to clear or not). History the pack
// re-sends is cleared first (forgeRepo.settle); an entry the pack still
// carries is claimed outright, and only then does the forge get to clear
// entries the pack doesn't carry, each by clear. left is what no one cleared,
// and why says what the forge could not show.
func (p *Proxy) claimedEntries(r *http.Request, claim func([]gitpack.Change) ([]string, []gitpack.Change, error),
	clear forgeClear, res gitpack.Result, forge *forgeRepo, subject slog.Attr) (hits []string, left []gitpack.Change, why string, err error) {
	hits, unknown, err := claim(res.Changes)
	if err != nil || len(hits) == 0 && len(unknown) == 0 {
		return hits, nil, "", err
	}
	ctx, cancel := context.WithTimeout(r.Context(), forgeReadWait)
	defer cancel()
	left = unknown
	if res, why = forge.settle(ctx, res); why == "" {
		if hits, unknown, err = claim(res.Changes); err != nil {
			return nil, nil, "", err
		}
		// A forge that can be read is asked even when the pack also carries a
		// match: a held push names every path.
		left = nil
		if len(unknown) > 0 && (len(hits) == 0 || forge != nil) {
			if left, why = forge.unchanged(ctx, unknown, res, clear); len(left) == 0 {
				why = ""
			}
		}
	}
	if forge != nil && forge.reads > 0 {
		p.sink.emit(decisionLog(egress.Request{RunID: p.runID, Host: forge.apiHost(), Port: 443,
			Method: http.MethodGet, Time: p.now(), Relayed: p.relayLane(r.Context())}, egress.Allow, ruleSourceGitForgeRead))
		slog.InfoContext(r.Context(), "wardyn-proxy: git push content rules read the forge",
			slog.String("run_id", p.runID.String()),
			subject,
			slog.Int("still_matched", len(hits)+len(left)),
			slog.Int("forge_reads", forge.reads))
	}
	return hits, left, why, nil
}

// modeGitlink is a submodule pointer: a commit id, not a file, so it has no size.
const modeGitlink = "160000"

// oversize is the size rule's claim: a carried file above limit is a hit named
// with its size, rounded up to a whole MiB so the figure is always past the
// limit it is shown against; a file whose size the pack doesn't carry is
// unknown, for the forge to show unchanged.
func oversize(limit int64, changes []gitpack.Change) (hits []string, unknown []gitpack.Change, err error) {
	for _, c := range changes {
		switch n, known := c.Size(); {
		case c.Mode == modeGitlink:
		case !known:
			unknown = append(unknown, c)
		case n > limit:
			hits = append(hits, fmt.Sprintf("%s (%d MiB)", c.Path, (n+1<<20-1)>>20))
		}
	}
	return hits, unknown, nil
}

// refuseLargeFiles applies max_file_size_mib (claim is oversize at that limit)
// to one inspected push and writes the refusal itself (a deny, like a
// deny_paths match), returning false when it refused. A claim that fails is a
// push it could not judge, refused as blind like an uninspectable path rule.
func (p *Proxy) refuseLargeFiles(w http.ResponseWriter, r *http.Request,
	claim func([]gitpack.Change) ([]string, []gitpack.Change, error), res gitpack.Result,
	forge *forgeRepo, subject slog.Attr, deny func(ruleSource string)) bool {
	over, left, why, err := p.claimedEntries(r, claim, (*forgeRepo).heldAtAny, res, forge, subject)
	if err != nil {
		p.refusePush(w, r, subject, deny, ruleSourceGitPackBlind, http.StatusUnsupportedMediaType,
			"wardyn: cannot enforce push content rules on this push: "+err.Error())
		return false
	}
	const headline = "wardyn: this push is refused by the run's push content rules: files over the size limit"
	var body string
	switch {
	case len(over) > 0:
		body = pathsBody(headline, over, "oversize", "",
			"remove or shrink these files, or ask an operator to raise push_rules.max_file_size_mib")
	case len(left) > 0:
		lines := make([]string, len(left))
		for i, pth := range uncarriedPaths(left) {
			lines[i] = pth + ": size not carried by the pack"
		}
		// A complete clone cannot help: git never sends objects the remote
		// already has. The broker has to read the forge.
		remedy := "ask an operator to set push_rules.max_file_size_mib to 0"
		if why == whyNoForgeReader {
			remedy = "ask an operator to set push_rules.max_file_size_mib to 0 on this lane, or push through a GitHub lane"
		}
		body = pathsBody(headline, lines, "unsized", why, remedy)
	default:
		return true
	}
	deny(ruleSourceGitRules)
	slog.WarnContext(r.Context(), "wardyn-proxy: git push denied by content rules",
		slog.String("run_id", p.runID.String()),
		subject,
		slog.Int("denied_paths", len(over)+len(left)),
		slog.Any("paths", sampleOf(append(over, uncarriedPaths(left)...))),
		slog.String("reason", "max_file_size_mib"),
		slog.String("forge", why))
	p.denyAttributed(w, body, http.StatusForbidden)
	return false
}

// newExecutables is deny_new_executables' claim: a file executable in the
// pushed tree whose carried base held no executable there is a hit; one with
// no carried base, and a directory the pack doesn't carry, is unknown, for the
// forge to show it was there already. Symlinks and submodules run nothing.
func newExecutables(changes []gitpack.Change) (hits []string, unknown []gitpack.Change, err error) {
	for _, c := range changes {
		switch {
		case c.Mode == gitpack.ModeUncarried:
			unknown = append(unknown, c)
		case !gitpack.IsExecutable(c.Mode):
		case c.BaseMode == "":
			unknown = append(unknown, c)
		case !gitpack.IsExecutable(c.BaseMode):
			hits = append(hits, c.Path)
		}
	}
	return hits, unknown, nil
}

// refuseNewExecutables applies deny_new_executables to one inspected push and
// writes the refusal itself, as refuseLargeFiles does, returning false when it
// refused.
func (p *Proxy) refuseNewExecutables(w http.ResponseWriter, r *http.Request, res gitpack.Result,
	forge *forgeRepo, subject slog.Attr, deny func(ruleSource string)) bool {
	added, left, why, err := p.claimedEntries(r, newExecutables, (*forgeRepo).executableAtAny, res, forge, subject)
	if err != nil {
		p.refusePush(w, r, subject, deny, ruleSourceGitPackBlind, http.StatusUnsupportedMediaType,
			"wardyn: cannot enforce push content rules on this push: "+err.Error())
		return false
	}
	paths := append(added, uncarriedPaths(left)...)
	if len(paths) == 0 {
		return true
	}
	remedy := "clear the executable bit on these files (git update-index --chmod=-x), " +
		"or ask an operator to set push_rules.deny_new_executables to false"
	if why == whyChanged {
		why = whyNotExecutable
	}
	if why == whyNoForgeReader {
		remedy += ". Wardyn can't read this repository's history here, so it can't tell which files are new."
	}
	body := pathsBody("wardyn: this push is refused by the run's push content rules: new executable files",
		paths, "new executable", why, remedy)
	deny(ruleSourceGitRules)
	slog.WarnContext(r.Context(), "wardyn-proxy: git push denied by content rules",
		slog.String("run_id", p.runID.String()),
		subject,
		slog.Int("denied_paths", len(paths)),
		slog.Any("paths", sampleOf(paths)),
		slog.String("reason", "deny_new_executables"),
		slog.String("forge", why))
	p.denyAttributed(w, body, http.StatusForbidden)
	return false
}

// uncarriedPaths names each entry the way a refusal shows it.
func uncarriedPaths(cs []gitpack.Change) []string {
	out := make([]string, len(cs))
	for i, c := range cs {
		out[i] = shownPath(c)
	}
	return out
}

// refusePush records, logs and answers one content-rule refusal that names no
// path — the too-large and uninspectable outcomes, whose whole cause is in the
// message. The denied-path refusal writes its own, because it carries a list.
func (p *Proxy) refusePush(w http.ResponseWriter, r *http.Request, subject slog.Attr,
	deny func(ruleSource string), ruleSource string, status int, msg string) {
	deny(ruleSource)
	slog.WarnContext(r.Context(), "wardyn-proxy: git push refused by content rules",
		slog.String("run_id", p.runID.String()),
		subject,
		slog.String("rule_source", ruleSource),
		slog.String("reason", msg))
	// An uninspectable push is the inspector's fault (a thin pack, a busy slot, an
	// encoding it cannot read), not a rule the policy decided, so it names no policy.
	if ruleSource == ruleSourceGitPackBlind {
		http.Error(w, msg, status)
		return
	}
	p.denyAttributed(w, msg, status)
}

// deniedPathsBody is the refusal git shows the person: the paths that matched,
// capped, why the forge did not clear them when it was asked, and what to do.
func deniedPathsBody(paths []string, why string) string {
	return pathsBody("wardyn: this push is refused by the run's push content rules", paths, "denied", why,
		cmp.Or(tipRemedy(why), "remove these paths from the push, or ask an operator to widen push_rules.deny_paths"))
}

// pathsBody is the shape every path-naming push refusal shares: a headline, at
// most maxDeniedPathsInBody of paths and the count of the rest, why the forge
// did not clear them when asked, and a remedy.
func pathsBody(headline string, paths []string, noun, why, remedy string) string {
	var b strings.Builder
	b.WriteString(headline + "\n")
	shown := min(len(paths), maxDeniedPathsInBody)
	for _, pth := range paths[:shown] {
		b.WriteString("  " + pth + "\n")
	}
	if len(paths) > shown {
		fmt.Fprintf(&b, "  ... and %d more %s path(s)\n", len(paths)-shown, noun)
	}
	if slices.ContainsFunc(sampleOf(paths), func(s string) bool { return strings.HasSuffix(s, "/") }) {
		b.WriteString("a path ending in / is a directory this push does not carry (/ alone is the whole tree)\n")
	}
	if why != "" {
		b.WriteString(why + "\n")
	}
	b.WriteString(remedy)
	return b.String()
}

// ruleSourceGitPushEntry marks a push refused because the entry that owns its
// remote could not be derived: the push rules cannot be looked up, which is a
// refusal and never "no rules".
const ruleSourceGitPushEntry = "brokered:git:push-entry-underivable"

// ruleSourceGitPushDenyAll marks a push refused because the run's push_rules
// set deny_all: every push to every remote is refused, whatever it carries.
const ruleSourceGitPushDenyAll = "brokered:git:push-deny-all"

// pushDenyAllRefusal is what git shows for a push deny_all refused.
const pushDenyAllRefusal = "wardyn: every push is refused for this run"

// rulesForRemote is the content rules of the SCM entry that owns the remote at
// host and path. With no PushRuleSets the run is on the older run-wide regime
// and the policy's block applies to every remote. Otherwise the set of the
// entry applies, found by the remote's own address and the base path recorded
// for its host, never from the request body. An entry the run reaches but has no
// set for gets the run's base rules (pushBase: the policy's block as the ceiling
// left it), never "no rules": a set only ever adds to that base. A remote whose
// entry cannot be derived returns the refusal sentence.
func (p *Proxy) rulesForRemote(host, path string) (*pushRuleSet, string) {
	if len(p.pushSets) == 0 {
		return p.policy.contentRules(), ""
	}
	// One Azure DevOps Server host can carry several collections, each set under its own base path: the
	// remote is read under each, and the entry it is under decides. Only when it is under none is it refused.
	remote := "https://" + host + "/" + strings.TrimPrefix(path, "/")
	var firstErr error
	derived := false
	for _, set := range p.pushSetsForHost(host) {
		spec, found, err := types.PushRulesForServerRemote(p.pushSets, set.Provider, remote, set.BasePath)
		switch {
		case err != nil:
			if firstErr == nil {
				firstErr = err
			}
		case found:
			return compilePushRules(&spec), ""
		default:
			derived = true
		}
	}
	if firstErr != nil && !derived {
		return nil, "wardyn: cannot tell which source-control entry this push belongs to, so its push rules cannot be applied: " + firstErr.Error()
	}
	return p.pushBase, ""
}

// rulesForADOGrant is rulesForRemote for the Azure DevOps REST gate, whose path
// is not a git remote: the entry is the grant's host and organisation (on a
// Server, the collection, the last segment of the grant's organisation).
func (p *Proxy) rulesForADOGrant(host, org string) (*pushRuleSet, string) {
	if len(p.pushSets) == 0 {
		return p.policy.contentRules(), ""
	}
	if !adoHostedHost(host) {
		org = org[strings.LastIndex(strings.TrimRight(org, "/"), "/")+1:]
	}
	key, err := types.PushRuleKey(string(types.GitProviderAzureDevOps), host, org)
	if err != nil {
		return nil, "wardyn: cannot tell which source-control entry this request belongs to, so its push rules cannot be applied: " + err.Error()
	}
	for _, s := range p.pushSets {
		if s.Key() == key {
			spec := s.Rules
			return compilePushRules(&spec), ""
		}
	}
	return p.pushBase, ""
}

// pushSetsForHost lists the sets whose entry is on host, for their provider and
// base path.
func (p *Proxy) pushSetsForHost(host string) []types.PushRuleSet {
	var out []types.PushRuleSet
	for _, s := range p.pushSets {
		want, werr := types.CanonicalPushHost(s.Provider, s.Host)
		if h, err := types.CanonicalPushHost(s.Provider, host); err == nil && werr == nil && h == want {
			out = append(out, s)
		}
	}
	return out
}

// anyPushRules reports whether this run has content rules anywhere, which is
// what decides whether a receive-pack advertisement is rewritten.
func (p *Proxy) anyPushRules() bool {
	return p.policy.PushRulesSet() || len(p.pushSets) > 0 || p.pushBase != nil
}

// noNewCommitsBody is the refusal for a push that carries no object, when the
// broker could not confirm the forge already holds what its refs point at.
func noNewCommitsBody(refs []string, why string) string {
	return "wardyn: This push adds no new commits; the remote already has them." +
		"\nwardyn could not confirm that, so it cannot enforce push content rules on: " + strings.Join(refs, ", ") +
		"\n" + why
}

// missingTargetsBody is the refusal for refs set to a commit the request does
// not carry (for example a branch created at a commit the forge already has):
// the pack holds nothing about their content, so it cannot be checked. A
// complete clone does not change that, so no clone advice is given; naming
// the refs is what lets the person leave them out of the push.
func missingTargetsBody(refs []string) string {
	const shown = 10
	list := strings.Join(refs[:min(len(refs), shown)], ", ")
	if len(refs) > shown {
		list += fmt.Sprintf(", and %d more", len(refs)-shown)
	}
	return "wardyn: cannot enforce push content rules on this push: the request does not carry" +
		" the commit these refs point to, so their content cannot be checked: " + list +
		"\nleave these refs out of the push, or point them at commits the push carries"
}
