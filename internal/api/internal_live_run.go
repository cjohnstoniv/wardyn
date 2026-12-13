// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"slices"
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

// terminalGraceRoutes are the /internal/* doors a TERMINAL run may still use, inside terminalUploadGrace, each as
// "METHOD pattern" as the router registers it (routeMatches). Matched by method and the router's own path, never by text
// inside it, because this runs as middleware before the sub-router has bound a route and a parameter may spell anything.
// The exemption is explicit and short: every entry is an UPLOAD of something only the run produced (the asciicast, the scan
// facts, the captured SSO cache, the egress proxy's last reports of decisions, DNS rows and model token counts). None mints,
// injects or decides anything, so a terminal run cannot obtain a credential through one, which is why the other doors are
// shut. A report from a run that is over (runIsOver) is kept on its trail, even on its revoked token (verifyRunToken), and
// moves no idle or presence clock; one refused past the grace fails a confined replay of the run (runDecisionPostRefused),
// since it may have been a deny. Adding a route here adds a door a dead run may open; the table in internal_live_run_test.go
// keeps that deliberate.
var terminalGraceRoutes = []string{
	"POST " + decisionsDoor,
	"PUT " + InternalPathPrefix + "recordings/{runID}",
	"PUT " + InternalPathPrefix + "recordings/{runID}/parts/{part}",
	"PUT " + InternalPathPrefix + "scan-results/{runID}",
	"PUT " + InternalPathPrefix + "sso-token/{runID}",
	"POST " + InternalPathPrefix + "guest-sensor", // the in-guest kernel sensor's events and silence notices, relayed by the run's proxy
	"POST " + InternalPathPrefix + "guest-sensor/silence",
}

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
var internalSelfGatedRoutes = []string{"POST " + InternalPathPrefix + "token/renew"}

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

// refuseTerminalRun is internalAuth's liveness half: the run whose token authenticated this call must still be non-terminal. It
// writes its own refusal and returns false; otherwise it returns the run it read (nil when none), which the relay binding reuses.
// It lives in the middleware because revokeRunCascade is best-effort (Identity.RevokeRun's error is audited and swallowed,
// Broker.RevokeRun is audit-only), so a run that went terminal while its revocation write failed still presents a token Verify
// accepts. Renew closed that window for itself only; every door that hands out a credential (mint, injection resolve, approvals)
// stayed open for up to tokenTTL after the kill. A run at its lifetime cap is refused as terminal is (pastLifetimeCap).
// No store configured is admitted, deliberately and unlike handleInternalTokenRenew, which answers 503 because a renewal is a
// fresh grant of authority: this gate is asked of every call including pure reports, and a store-less deployment has no run
// lifecycle, so refusing would turn "no store" into "no internal surface". A transient read failure is 503, not 403: a Postgres
// blip must cost a retry, never a run's credentials. Called after Verify and AFTER the claims are on the context: the refusal
// audits against the run the token names.
func (s *Server) refuseTerminalRun(w http.ResponseWriter, r *http.Request, claims *identity.Claims) (*types.AgentRun, bool) {
	if s.cfg.Store == nil || routeMatches(r.Method, requestRoutePath(r), internalSelfGatedRoutes) {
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
		if internalUploadWithinGrace(r.Method, requestRoutePath(r), run, now) {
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
		if routeMatches(r.Method, requestRoutePath(r), terminalGraceRoutes) && uploadGraceOpen(*run.LifetimeCapAt, now) {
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
	if routeMatches(r.Method, requestRoutePath(r), terminalGraceRoutes) {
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

// internalUploadWithinGrace reports whether this is one of the tail-upload doors AND the run's row was written recently enough
// for its own tail to still be arriving.
// UpdatedAt is not a terminal timestamp: every terminal transition bumps it, but so does any LATER non-state write to the row.
// The boot reconciler clearing a dead run's sandbox_ref re-opens this window hours after the run died, for a run whose revocation
// write failed, which is exactly the case this gate exists for. The activity keepalives no longer re-open it (TouchRun refuses a
// terminal run in SQL).
// Accepted rather than closed because the exposure is bounded three ways and closing it needs a schema column this lane does not
// own: (1) all four graced doors are UPLOAD-ONLY, so a re-opened window yields no credential; (2) each upload door re-checks the
// run, the decision door writes only on the token's own run, and the SSO-token door binds the blob to the launch-time scope
// stamp; (3) the caller still holds that run's own token (unrevoked except at the decision door, verifyRunToken), which lapses
// about an hour after its last renewal (identity.RunTokenTTL), and renewal stops with the run.
// Durable fix: a terminal_at column; until then the window is measured from the row's last write.
func internalUploadWithinGrace(method, path string, run types.AgentRun, now time.Time) bool {
	return routeMatches(method, path, terminalGraceRoutes) && uploadGraceOpen(run.UpdatedAt, now)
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

// auditInternalDenied records a REFUSED /internal/* call. A token outliving its run's authority is security-relevant whether it
// is a dead sidecar or a replayed steal, so the refusal is never silent (the shape of auditRenewDenied, which this generalises).
// The reason is a CLOSED value and the run's state rides beside it as its own datum: a SIEM rule is written against the enum
// docs/OPERATIONS.md publishes, and `run_terminal:KILLED` is not a member; `run_terminal` is, with `run_state` saying which
// terminal state was found (and `run_kept` with `lost_reason`). key is "" for reasons with no such datum.
// The decision door's refusal of a run that is over, or of a post off its runner's relay binding, is the one exception to a row
// per refusal: it is written once per run (claimDecisionRefusal), and given back when it could not be written durably.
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

// requestRoutePath is the path the router matches a request on: the escaped one when the request has it, as chi takes it.
// A parameter that holds an encoded slash stays one segment here, as it does for the router.
func requestRoutePath(r *http.Request) string {
	if r.URL.RawPath != "" {
		return r.URL.RawPath
	}
	return r.URL.Path
}

// routeMatches reports whether method and path (as requestRoutePath gives it) are one of routes, each "METHOD pattern"
// as the router registers it, where {name} stands for exactly one non-empty path segment. The whole path must match, so
// text a parameter carries cannot make a different route look like a listed one.
func routeMatches(method, path string, routes []string) bool {
	segs := strings.Split(path, "/")
	return slices.ContainsFunc(routes, func(route string) bool {
		m, pattern, _ := strings.Cut(route, " ")
		want := strings.Split(pattern, "/")
		if m != method || len(want) != len(segs) {
			return false
		}
		for i, w := range want {
			param := strings.HasPrefix(w, "{") && strings.HasSuffix(w, "}")
			if param && segs[i] == "" || !param && w != segs[i] {
				return false
			}
		}
		return true
	})
}
