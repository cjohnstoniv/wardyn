// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/identity"
	"github.com/cjohnstoniv/wardyn/internal/placement"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// terminalUploadGrace is how long after a run goes terminal its own tail
// uploads are still accepted.
//
// It is a GRACE, not a retention window, and it is sized by what actually runs
// in that span: wardyn-rec PUTs the finished cast as the session closes,
// wardyn-scan PUTs its ScanFacts as the scan process exits, and wardyn-aws-sso
// PUTs the captured token cache as the login run finishes, and the egress
// proxy posts its last decisions as it drains at teardown — all of them
// milliseconds-to-seconds after the state flips, all of them racing the
// completion watcher that flips it. Five minutes is generous enough that a slow
// upload over a saturated link still lands and short enough that a stolen run
// token cannot be replayed into the trail an hour later.
const terminalUploadGrace = 5 * time.Minute

// terminalGraceRoutes are the /internal/* doors a TERMINAL run may still use,
// inside terminalUploadGrace. Matched on the path segment rather than on a chi
// route pattern because this runs as middleware, before the sub-router has
// bound one.
//
// The exemption is explicit and short by design. Every one of these is
// an UPLOAD of something the run produced and nothing else can produce: the
// asciicast, the scan facts, the captured SSO cache, and the egress proxy's
// last reports (its decisions, DNS rows and model token counts). None of them
// mints, injects or decides anything, so a terminal run walking through one
// cannot obtain a credential — which is the whole reason the other doors are
// shut. A report from a run that is over (runIsOver) is kept on its trail, even
// on its revoked token (verifyRunToken), and moves no idle or presence clock;
// one refused past the grace fails a confined replay of the run
// (runDecisionPostRefused), since it may have been a deny.
// Adding a route here is adding a door a dead run may open; the test table in
// internal_live_run_test.go exists so that stays a deliberate act.
var terminalGraceRoutes = []string{
	decisionDoorSegment,
	"/internal/recordings/",
	"/internal/scan-results/",
	"/internal/sso-token/",
	"/internal/guest-sensor", // the in-guest kernel sensor's events and silence notices, relayed by the run's proxy
}

// decisionDoorSegment is the egress proxy's decision door (handlePostDecision): its decisions, DNS rows and
// model token counts.
const decisionDoorSegment = "/internal/decisions"

// internalSelfGatedRoutes are the /internal/* doors that run their OWN, STRICTER
// liveness check and therefore skip this one.
//
// There is exactly one, and it is the door this gate was generalised FROM.
// handleInternalTokenRenew re-reads the run, refuses a terminal one and a
// missing one with 403, refuses a store error with 503, refuses a nil store with
// 503 — and audits each refusal as `identity.renew`/denied, naming the retiring
// jti, which is the record an auditor reads for "a token asked to outlive its
// run". Running this gate in front of it would replace that row with a generic
// one and buy nothing, because renew's own check is stricter on every axis.
// Pinned by TestTerminalRunRefusedFailClosed.
var internalSelfGatedRoutes = []string{"/internal/token/renew"}

type liveRunCtxKey struct{}

// contextWithLiveRun carries the run row internalAuth's liveness gate read, so a handler behind it reads the
// run's evidence source and the like from that read instead of a second one. run is nil when the gate read none.
func contextWithLiveRun(ctx context.Context, run *types.AgentRun) context.Context {
	if run == nil {
		return ctx
	}
	return context.WithValue(ctx, liveRunCtxKey{}, *run)
}

func liveRunFromContext(ctx context.Context) (types.AgentRun, bool) {
	run, ok := ctx.Value(liveRunCtxKey{}).(types.AgentRun)
	return run, ok
}

// refuseTerminalRun is internalAuth's liveness half: the run whose token
// authenticated this call must still be non-terminal. It writes its own refusal
// and returns false once it has; otherwise it returns the run it read (nil when
// it read none), which the relay binding reuses rather than reading again.
//
// Why it lives in the middleware and not in the handlers. Exactly one
// /internal/* door re-checked run state — handleInternalTokenRenew — and its own
// doc comment explains why that check is not redundant with token verification:
// revokeRunCascade is best-effort, Identity.RevokeRun's error is audited and
// swallowed and Broker.RevokeRun is audit-only, so a run that went terminal
// while its revocation write failed still presents a token that Verify accepts.
// Renew closed that window for itself and left it open for the mint door, the
// injection resolve door and the approval doors — i.e. for every door that hands
// out a credential, including the operator's live Anthropic OAuth token, for up
// to tokenTTL after the run was killed. One gate in the one place every door
// passes through.
//
// No store configured is admitted, deliberately and the same way
// handleInternalTokenRenew does NOT do it: renew answers 503 there, because a
// renewal is a fresh grant of authority that must never be issued on an
// unverifiable one. This gate is a different question — it is asked of every
// call, including the ones that only report — and a deployment with no run store
// has no run lifecycle at all, so there is no terminal state to be past. Refusing
// would turn "no store" into "no internal surface", which is a behaviour change
// for every test double and every store-less embedding, none of which has a run
// that can die.
//
// A transient read failure is 503, not 403: renew's own reasoning applies
// unchanged — a Postgres blip must cost a retry, never a run's credentials.
//
// CALLED FROM internalAuth, immediately after Verify and AFTER the claims are on
// the context — the refusal audits against the run the token names, so it needs
// them there first. The call site is four lines and carries only a pointer back
// here, deliberately: http.go is at the file-size gate and the reasoning belongs
// with the function that acts on it, not with the middleware that calls it.
//
// A run at its lifetime cap is refused as terminal is, before the lease sweep ends it (pastLifetimeCap).
//
// Liveness is not authenticity. Verify answers "was this token minted by us, for
// this audience, unexpired and unrevoked". It cannot answer "is the run behind
// it still running", and a run that went terminal while its revocation write
// failed is exactly the case where those two answers differ.
func (s *Server) refuseTerminalRun(w http.ResponseWriter, r *http.Request, claims *identity.Claims) (*types.AgentRun, bool) {
	if s.cfg.Store == nil || pathHasAny(r.URL.Path, internalSelfGatedRoutes) {
		return nil, true
	}
	run, err := s.cfg.Store.GetRun(r.Context(), claims.RunID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			// 403, not 404: the caller already authenticated with claims.RunID's
			// own signed token, so a missing run means ITS credential no longer
			// names anything — an authorization failure, not a member guessing at
			// a path a 404 would have to keep silent about.
			s.auditInternalDenied(r, claims, authz.ReasonRunNotFound, "", "")
			writeErrorReason(w, http.StatusForbidden, string(authz.ReasonRunNotFound), "run not found")
			return nil, false
		}
		// The error goes to the LOG, never to the caller. This runs on every
		// /internal/* door, so the caller is the in-sandbox proxy — and raw pgx
		// text carries the database host, port, user and database name from a
		// dial failure. Same rule and same shape as writeServerError
		// (writeservererror.go); the status differs because that helper is the
		// 500 twin and this refusal is RETRYABLE: the sidecar should come back,
		// which is exactly what handleInternalTokenRenew's own 503 says.
		slog.ErrorContext(r.Context(), "api: read run for the /internal liveness gate",
			slog.String("method", r.Method), slog.String("path", r.URL.Path), slog.Any("err", err))
		writeErrorReason(w, http.StatusServiceUnavailable, reasonInternalLivenessReadFailed, "read run failed; retry")
		return nil, false
	}
	// now is the database's time (lifetime_cap_at, ended_at, updated_at and lost_at are its stamps), read only
	// where a time decides: a terminal run, a run with a cap, a kept run. This gate runs on every /internal/*
	// door, and a live run with no cap needs no second round trip. A failed read refuses as retryable.
	var now time.Time
	clockRead := func() bool {
		if !now.IsZero() {
			return true
		}
		at, err := s.dbNow(r.Context())
		if err != nil {
			writeErrorReason(w, http.StatusServiceUnavailable, reasonInternalLivenessReadFailed, "read the database's clock failed; retry")
			return false
		}
		now = at
		return true
	}
	// Terminal first: a kept run keeps its lost mark when it is later killed or
	// torn down, and a terminal run is refused as terminal whatever it was.
	if isTerminalRunState(run.State) {
		if !clockRead() {
			return nil, false
		}
		if internalUploadWithinGrace(r.URL.Path, run, now) {
			return &run, true
		}
		s.auditInternalDenied(r, claims, authz.ReasonRunTerminal, "run_state", string(run.State))
		writeErrorReason(w, http.StatusForbidden, string(authz.ReasonRunTerminal), "run is terminal")
		return nil, false
	}
	// A run waiting in its pool's queue has minted nothing, so no token names it: refuse by state anyway,
	// so a credential that somehow did would not reach a door.
	if run.State == types.RunQueued {
		s.auditInternalDenied(r, claims, authz.ReasonRunNotFound, "run_state", string(run.State))
		writeErrorReason(w, http.StatusForbidden, string(authz.ReasonRunNotFound), "run has not started")
		return nil, false
	}
	// A run at its lifetime cap is over even before the lease sweep kills it: no mint, injection or
	// decision is answered for it. Its tail uploads keep their grace, counted from the cap.
	if run.LifetimeCapAt != nil && !clockRead() {
		return nil, false
	}
	if pastLifetimeCap(run, now) {
		if pathHasAny(r.URL.Path, terminalGraceRoutes) && uploadGraceOpen(*run.LifetimeCapAt, now) {
			return &run, true
		}
		s.auditInternalDenied(r, claims, authz.ReasonRunTerminal, "lifetime_cap_at", run.LifetimeCapAt.UTC().Format(time.RFC3339))
		writeErrorReason(w, http.StatusForbidden, string(authz.ReasonRunTerminal), "run has reached its lifetime cap")
		return nil, false
	}
	if !runIsKept(run) {
		return &run, true
	}
	// A kept run (ended by its lease, or lost to a reboot or an outage) is
	// still RUNNING, but its proxy is stopped on purpose and only a revive
	// gives it a new one, under a token of its own (#1176). The old token is
	// not revoked, so it would verify until its TTL lapses: the stopped
	// proxy's config still holds it. Refuse it here as renew already does, so
	// no mint, injection or decision is answered for it. The tail uploads keep
	// their grace, counted from the mark: the agent stops before its proxy,
	// and its last cast races both.
	if pathHasAny(r.URL.Path, terminalGraceRoutes) {
		if !clockRead() {
			return nil, false
		}
		if uploadGraceOpen(*run.LostAt, now) {
			return &run, true
		}
	}
	s.auditInternalDenied(r, claims, authz.ReasonRunKept, "lost_reason", string(run.LostReason))
	writeErrorReason(w, http.StatusForbidden, string(authz.ReasonRunKept), "run is lost")
	return nil, false
}

// verifyRunToken is internalAuth's Verify, with one door more for a run that is over. The run's identity is
// revoked before its sandbox is stopped (finalizeRunEffects), so the egress proxy's last reports, posted as
// it drains, arrive on a revoked token. At the decision door alone, a token whose only defect is revocation
// (identity.RevokedTokenError) is taken for a run that is over (runIsOverNow, on the
// database's clock), and refuseTerminalRun then holds it to the tail grace like any other: a post inside it is kept as the run's own rows, and a Bedrock data-plane
// refusal on it, or the first clean call after one, can set or clear the run's failure hint, and nothing else
// (handlePostDecision, noteBedrockDataPlaneFault); one past it is refused, with one row on the run's trail per
// replica (claimDecisionRefusal) that fails its confined replay (runDecisionPostRefused).
// Every other door and a run still going (an old token a revive retired) keep the refusal. A run that cannot
// be read keeps it too, as a retryable one noted on the run's trail (runUnreadableError, refuseRunToken), and so does
// a database clock that cannot be read.
func (s *Server) verifyRunToken(r *http.Request, tok string) (*identity.Claims, error) {
	return s.verifyRunTokenFor(r, tok, internalAudience)
}

// verifyRunTokenFor is verifyRunToken for the audience aud: the MCP sandbox's door (mcpSandboxAuth) verifies
// its token with the same revoked-token door at the decisions route.
func (s *Server) verifyRunTokenFor(r *http.Request, tok, aud string) (*identity.Claims, error) {
	claims, err := s.cfg.Identity.Verify(r.Context(), tok, aud)
	var revoked *identity.RevokedTokenError
	// The door's exact path: chi routes on the escaped path, so another door's parameter can spell the segment.
	if err == nil || s.cfg.Store == nil || !errors.As(err, &revoked) || revoked.Claims == nil ||
		r.URL.Path != decisionsDoor {
		return claims, err
	}
	run, rerr := s.cfg.Store.GetRun(r.Context(), revoked.Claims.RunID)
	if rerr != nil && !errors.Is(rerr, store.ErrNotFound) {
		return nil, &runUnreadableError{RunID: revoked.Claims.RunID, Err: rerr}
	}
	if rerr != nil {
		return nil, err
	}
	over, cerr := s.runIsOverNow(r.Context(), run)
	if cerr != nil {
		return nil, &runUnreadableError{RunID: revoked.Claims.RunID, Err: cerr}
	}
	if !over {
		return nil, err
	}
	return revoked.Claims, nil
}

// runIsOver reports whether run is past every arm refuseTerminalRun refuses on (terminal, kept, or at its
// lifetime cap), so a door it still reaches is one of its tail-grace doors.
func runIsOver(run types.AgentRun, now time.Time) bool {
	return isTerminalRunState(run.State) || runIsKept(run) || pastLifetimeCap(run, now)
}

// internalUploadWithinGrace reports whether this is one of the tail-upload doors
// AND the run's row was written recently enough for its own tail to still be
// arriving.
//
// UpdatedAt is not a terminal timestamp, and the distinction is the honest
// caveat here. types.AgentRun carries only CreatedAt and UpdatedAt, and
// every terminal transition does bump UpdatedAt — but so does any LATER
// non-state write to the row. The boot reconciler clearing a dead run's
// sandbox_ref is the real example: it re-opens this window hours after the run
// died, for a run whose revocation write failed, which is exactly the case this
// gate exists for.
//
// What is no longer an example is the activity keepalive. The UI relay,
// both attach pumps and the SSH channel keepalives all called Store.TouchRun
// before the door that refuses a non-RUNNING run, so an authenticated caller
// could re-open this window on a cadence for as long as they liked — the one
// re-opener that was driven by a request rather than by a rare internal write.
// TouchRun now refuses a terminal run in SQL, so the remaining re-openers are
// wardynd's own writes, on the paths named above.
//
// It is accepted rather than closed because the exposure is bounded on three
// sides and closing it needs a schema column this lane does not own:
//
//   - all four graced doors are UPLOAD-ONLY. None mints, injects or decides
//     anything, so a re-opened window cannot yield a credential.
//   - each upload door re-checks the run for itself, and the decision door
//     writes rows on the token's own run alone. The SSO-token door additionally
//     requires the run to be an aws-sso container login AND binds the blob to
//     the launch-time scope stamp, so a dead run cannot write anything the live
//     run could not have written.
//   - the caller still has to hold that run's own unexpired token, unrevoked
//     but at the decision door (verifyRunToken). A run token lapses about an hour
//     after its last renewal (identity.RunTokenTTL), and renewal stops with the
//     run, so a re-opened window takes a revoked token for that hour at most.
//
// The durable fix is a terminal_at column (or having the reconciler skip the
// sandbox_ref bump for already-terminal rows); until then the window is
// measured from the row's last write and says so.
func internalUploadWithinGrace(path string, run types.AgentRun, now time.Time) bool {
	return pathHasAny(path, terminalGraceRoutes) && uploadGraceOpen(run.UpdatedAt, now)
}

// uploadGraceOpen reports whether now is within terminalUploadGrace of since.
// A clock that has not been set (a zero Now, or a zero since) must not
// silently widen the window: Sub on a zero time is a very large positive
// duration, so the comparison is written to fail closed on one rather than
// open. A FUTURE since fails closed for the same reason (the age check is >= 0).
func uploadGraceOpen(since, now time.Time) bool {
	if since.IsZero() {
		return false
	}
	age := now.Sub(since)
	return age >= 0 && age <= terminalUploadGrace
}

// auditInternalDenied records a REFUSED /internal/* call. A token outliving its
// run's authority is security-relevant whether it is a dead sidecar or a
// replayed steal, so the refusal is never silent — the same shape and the same
// reasoning as auditRenewDenied, which this generalises.
// The reason is a CLOSED value and the run's state rides beside it as its own
// datum rather than being concatenated into it: a SIEM rule is written against
// the enum docs/OPERATIONS.md publishes, and `run_terminal:KILLED` is not a
// member of that enum — `run_terminal` is, with `run_state` saying which
// terminal state was found (and `run_kept` with `lost_reason`). key is "" for
// the reasons that have no such datum.
//
// The decision door's refusal of a run that is over, or of a post off its runner's relay binding, is the one
// exception to a row per refusal: it is written once per run (claimDecisionRefusal), and given back when it
// could not be written durably.
func (s *Server) auditInternalDenied(r *http.Request, claims *identity.Claims, reason authz.Reason, key, val string) {
	once := r.URL.Path == decisionsDoor &&
		(reason == authz.ReasonRunTerminal || reason == authz.ReasonRunKept || placement.Reason(reason).Valid())
	if once && !s.claimDecisionRefusal(r.Context(), claims.RunID, authz.AuditAction) {
		return
	}
	d := authz.Deny(reason, r.URL.Path, "").OnRun(claims.RunID).With("actor", internalAuthActor)
	if key != "" {
		d = d.With(key, val)
	}
	ev := s.refusalEvent(r.Context(), types.ActorAgent, claims.SPIFFEID, r.Method, d)
	ev.SourceIP = r.RemoteAddr
	if !once {
		s.recordAudit(r.Context(), ev)
	} else if !s.recordAuditDurably(r.Context(), ev) {
		s.releaseDecisionRefusal(r.Context(), claims.RunID, authz.AuditAction)
	}
}

// doorRefusals holds, per run, per row and per MCP server, until when this replica writes no further row of that
// action for the decision door (claimDecisionRefusal): its refusal (authz.denied) and a post it could not take
// (run.report.drop). The zero value is ready to use.
type doorRefusals struct {
	mu    sync.Mutex
	until map[doorRow]time.Time
}

// doorRow is one run's row of one action at the decision door, for the agent's proxy or for one MCP server's.
type doorRow struct {
	run    uuid.UUID
	action string
	server string // audit.MCPSandboxOf the request; "" for the agent's
}

// claimDecisionRefusal reports whether this refusal of the decision door is the one row of action this replica
// writes on the run's trail. Past the tail grace, a holder of the run's token (revoked, at this door:
// verifyRunToken) is refused on every post until the token lapses; a post off the run's relay binding is
// refused on every post too; and the internal lane has no rate limit. One authz.denied row already fails the
// run's confined replay (runDecisionPostRefused), so the rest write none. A claim holds for
// identity.RunTokenLapseAfter: renewal stops when the run is over, so every token of a run that is over lapses
// inside that span, Verify's leeway included. This replica therefore writes at most one such row per run in
// any RunTokenLapseAfter, a restart at most one more, and a claim whose span is over is dropped at the next
// claim, so the set holds only the runs refused within the last span. A post the door could not take
// (noteDecisionReportLost) is bounded the same way, under its own action. An MCP proxy's request claims apart
// from the agent's, one row per server: the replay leaves the proxy's row out, so it must not hold back the
// agent's, and the agent's claim is the run's as before.
func (s *Server) claimDecisionRefusal(ctx context.Context, runID uuid.UUID, action string) bool {
	g := &s.doorRefusals
	g.mu.Lock()
	defer g.mu.Unlock()
	now, row := s.cfg.Now(), doorRow{runID, action, audit.MCPSandboxOf(ctx)}
	if until, ok := g.until[row]; ok && now.Before(until) {
		return false
	}
	if g.until == nil {
		g.until = map[doorRow]time.Time{}
	}
	for held, until := range g.until {
		if !now.Before(until) {
			delete(g.until, held)
		}
	}
	g.until[row] = now.Add(identity.RunTokenLapseAfter)
	return true
}

// releaseDecisionRefusal gives a run's claim of action back when its row was neither written nor spooled, so
// the next refused post writes it.
func (s *Server) releaseDecisionRefusal(ctx context.Context, runID uuid.UUID, action string) {
	g := &s.doorRefusals
	g.mu.Lock()
	delete(g.until, doorRow{runID, action, audit.MCPSandboxOf(ctx)})
	g.mu.Unlock()
}

// pathHasAny reports whether path contains any of the segments. A substring
// match rather than a chi route pattern because this runs as middleware, before
// the sub-router has bound one; the segments all carry their surrounding
// slashes so "/internal/recordings/" cannot match a suffix of some other route.
// Only the door itself is matched: the via_org route carries the sandbox's own
// request path after its grant id, and no sandbox path may name a door here.
func pathHasAny(path string, segments []string) bool {
	if i := strings.Index(path, viaOrgDoor); i >= 0 {
		path = path[:i+len(viaOrgDoor)]
	}
	for _, seg := range segments {
		if strings.Contains(path, seg) {
			return true
		}
	}
	return false
}
