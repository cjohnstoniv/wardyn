// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/broker"
	"github.com/cjohnstoniv/wardyn/internal/egress"
	"github.com/cjohnstoniv/wardyn/internal/identity"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// Continues internal.go's /api/v1/internal/* sidecar surface (see that
// file's own header) — split into a second file only because #656 final
// review round L5 found internal.go sitting exactly at
// scripts/check-file-size.sh's 1000-line threshold, one edit from tripping
// it. This half is the credential-mint door and the token renew door;
// internal.go keeps the decision-log, ground-truth and approval-request
// intake. No behavior changes — a Go function's visibility is package-wide
// regardless of which file declares it.

// handleInternalMint is the broker chokepoint over HTTP. The caller's verified
// claims (run + SPIFFE id) are passed to the broker, which enforces ownership,
// the approval gate, and the no-widening invariant inside a single transaction.
// Responses: 200 minted | 401 unauthorized | 409 {"approval_id"} pending/denied.
func (s *Server) handleInternalMint(w http.ResponseWriter, r *http.Request) {
	claims, err := claimsFromContext(r)
	if err != nil {
		writeErrorReason(w, http.StatusUnauthorized, reasonMissingRunClaims, "missing run claims")
		return
	}
	if s.cfg.Broker == nil {
		writeErrorReason(w, http.StatusServiceUnavailable, reasonBrokerNotConfigured, "broker not configured")
		return
	}
	var body mintRequest
	if err := types.DecodeOneJSON(http.MaxBytesReader(w, r.Body, maxSidecarBody), &body, false); err != nil || body.GrantID == uuid.Nil {
		writeErrorReason(w, http.StatusBadRequest, reasonMintGrantIDRequired, "grant_id is required")
		return
	}
	// Before the single-lane check and MintForGrant: a relayed mint of a grant
	// not delivered `own` opens no transaction and consumes no minted_jti.
	if s.refuseRelayedDelivery(w, r, claims, body.GrantID, false) ||
		s.refuseResidentGitHubOwnToken(w, r, claims.RunID, body.GrantID, claims.SPIFFEID) {
		return
	}

	// Single-lane, at mint time. A run that also holds a github_token grant may
	// not mint an ssh_key OR a git_pat for the brokered forge (see
	// brokeredForgeMintKind). This is the residual half of a rule already enforced
	// three times (policy-write refuses the pair, validateGrantLaneExclusivity;
	// dispatch denies the forge in egress and withholds the grant id from the
	// sandbox env). It covers a policy STORED BEFORE that change whose grant row
	// still exists, minted by a caller who learned its id; for git_pat the
	// proxy's own mint refusal (isBrokeredGitGrant) matches github_token ids only,
	// so this route is where that PAT was handed out. Refusing HERE, before
	// MintForGrant, opens no transaction and burns no approval-gated single-use
	// minted_jti. handleInternalInjection (injection.go) is deliberately NOT
	// guarded: the sandbox has no network path to it and it never returns either.
	if kind, host, refuse := s.brokeredForgeMintKind(r.Context(), claims.RunID, body.GrantID); refuse {
		// kind == "" is the UNVERIFIABLE refusal: the grant list could not be
		// read, so the check could not run at all. It gets its own audit
		// reason and its own status — 503, because nothing about this run is
		// known to be wrong and the caller should retry — rather than the
		// single-lane 403, whose message asserts a github_token grant this
		// request never managed to observe.
		if kind == "" {
			s.recordAudit(r.Context(), s.auditEvent(&claims.RunID, types.ActorAgent, claims.SPIFFEID, "credential.mint",
				body.GrantID.String(), "denied", mustJSON(map[string]any{
					"grant_id": body.GrantID.String(),
					"reason":   reasonBrokeredForgeSingleLaneUnverifiable,
				})))
			writeErrorReason(w, http.StatusServiceUnavailable, reasonBrokeredForgeSingleLaneUnverifiable,
				"wardyn: could not read this run's grants to check the brokered-forge single-lane rule, "+
					"so the mint is refused rather than answered unchecked. Retry.")
			return
		}
		s.recordAudit(r.Context(), s.auditEvent(&claims.RunID, types.ActorAgent, claims.SPIFFEID, "credential.mint",
			body.GrantID.String(), "denied", mustJSON(map[string]any{
				"grant_id": body.GrantID.String(),
				"kind":     string(kind),
				"host":     host,
				"reason":   reasonBrokeredForgeSingleLane,
			})))
		second := "an SSH key gives the same run a second push path SSH makes unparseable"
		alt := "your own key"
		if kind == types.GrantGitPAT {
			second = "a resident PAT gives the same run a second push path that is an opaque CONNECT tunnel no parser can read"
			alt = "your own PAT"
		}
		writeErrorReason(w, http.StatusForbidden, reasonBrokeredForgeSingleLane, "wardyn: this run also holds a github_token grant, and a brokered forge is single-lane — "+
			"the git-broker route is its only route to "+host+" by name, so every push it carries is parsed and confined to "+
			"refs/heads/wardyn/<run-id>/, while "+second+". "+
			"Push through the git broker, or re-run from a policy without the github_token grant to push with "+alt)
		return
	}

	if _, done := s.refuseWithheldGrant(w, r, claims, body.GrantID, mintWithheldUnread(w, r)); done {
		return
	}
	minted, err := s.cfg.Broker.MintForGrant(r.Context(), claims, body.GrantID)
	if err != nil {
		s.writeMintError(w, r, err)
		return
	}
	s.metrics.credentialMinted()
	writeJSON(w, http.StatusOK, mintResponse{
		Kind:       minted.Kind,
		Token:      minted.Token,
		Username:   minted.Username,
		JTI:        minted.JTI,
		ExpiresAt:  minted.ExpiresAt.UTC().Format(time.RFC3339),
		Injection:  s.mintedRule(r.Context(), claims, body.GrantID, minted),
		KnownHosts: minted.KnownHosts,
		Host:       sshKeyHost(minted),
	})
}

// sshKeyHost is an ssh_key mint's SSH host, "" for any other kind.
func sshKeyHost(m broker.Minted) string {
	if m.Kind != types.GrantSSHKey {
		return ""
	}
	return m.Metadata["host"]
}

// mintedRule is the injection rule a mint answers with. The proxy relays this
// answer into the sandbox as it is (its mint route passes status and body
// through), and nothing on that path reads the rule's secret name: the proxy
// takes its rules from its own config and resolves a value by grant id
// (handleInternalInjection). So the rule of a `shared` grant, or of a grant
// whose scope could not be read and may be one, goes out without the name —
// what an organisation's secret is called is the operator's, here as in the
// run's audit rows (sharedRefs).
func (s *Server) mintedRule(ctx context.Context, claims *identity.Claims, grantID uuid.UUID, minted broker.Minted) *egress.InjectionRule {
	if minted.Injection == nil {
		return nil
	}
	if read, _ := s.injectionReadFor(ctx, claims, grantID, minted); !read.shared && !read.unknown {
		return minted.Injection
	}
	rule := *minted.Injection
	rule.SecretName = ""
	return &rule
}

// brokeredForgeMintKind reports whether grantID is an ssh_key or git_pat grant
// for a brokered forge on a run that ALSO holds a github_token grant, returning
// the kind and host for the refusal. It is the mint-time sibling of
// validateGrantLaneExclusivity (policy.go) with the SAME ceiling: GitGrants is
// in-memory on the create path and reaches no store, so "brokered" means only "a
// github_token grant exists on this run". It can OVER-refuse, never under-refuse.
// A nil Store FAILS OPEN on purpose (no grant store means no pre-exclusivity
// policy to exploit; newHarness tests run without one). A LIST ERROR fails
// CLOSED: refuse=true with an EMPTY kind, answered 503 not the single-lane 403,
// since for a policy stored before the rule this check is the only belt. A
// pre-transaction read is as authoritative as one under the broker's FOR UPDATE:
// credential_grants is INSERT-ONLY, so a run's grants are fixed at creation.
func (s *Server) brokeredForgeMintKind(ctx context.Context, runID, grantID uuid.UUID) (kind types.GrantKind, host string, refuse bool) {
	if s.cfg.Store == nil {
		return "", "", false
	}
	grants, err := s.cfg.Store.ListGrantsByRun(ctx, runID)
	if err != nil {
		slog.WarnContext(ctx, "wardynd: could not list run grants for the single-lane mint check; REFUSING the mint (this check is the only belt covering that residual)",
			slog.String("run_id", runID.String()), slog.String("error", err.Error()))
		return "", "", true
	}
	var target *types.GrantSpec
	brokered := false
	for i := range grants {
		if grants[i].ID == grantID {
			target = &grants[i].Spec
		}
		if grants[i].Spec.Kind == types.GrantGitHubToken {
			brokered = true
		}
	}
	// Unknown or another run's grant id: fall through unguarded — MintForGrant
	// answers not-found/ownership (ErrGrantNotFound/ErrRunMismatch) and this check
	// has no business pre-empting it. A malformed scope is likewise not ours.
	if target == nil || !brokered {
		return "", "", false
	}
	// Same per-kind same-forge tests as policy-write and dispatch
	// (brokeredForgeSSHHost / brokeredForgeHost, runs_dispatch.go), so all three
	// seams refuse exactly the same set of hosts.
	switch target.Kind {
	case types.GrantSSHKey:
		if h, _, _, _, derr := sshKeyScopeFields(target.Scope); derr == nil && brokeredForgeSSHHost(h) {
			return types.GrantSSHKey, h, true
		}
	case types.GrantGitPAT:
		if sc, derr := types.DecodeGitPATScope(target.Scope); derr == nil && brokeredForgeHost(sc.Host) {
			return types.GrantGitPAT, sc.Host, true
		}
	}
	return "", "", false
}

// errRunUnread marks a withheld check that could not read the run itself: the injection door answers
// it as the sink's own run_unreadable.
var errRunUnread = errors.New("read the run")

// liveGrant is liveGrantWithheld's reading of one grant: its spec, the run it was judged with (nil
// when the run is not this store's), whether both are this store's and whether the run is kept from it.
type liveGrant struct {
	spec            types.GrantSpec
	run             *types.AgentRun
	found, withheld bool
	// pinned: withheld because a component the run carries is now pinned to a unit it is not in.
	pinned bool
	// withdrawn: the reason a component the run carries no longer stands for its owner, or "".
	withdrawn string
}

// liveGrantWithheld reports whether the run is kept from grantID now (#3238): its captured profile as
// it stands (runUnit: a live run whose profile is gone is an error, which the mint door answers with the
// retryable 503 credential_withheld_unread) or the Wardyn boundary withholds the grant or a host it
// delivers to (withholding.credentialWithheld). A
// credential is judged when it is delivered, so a boundary narrowed after dispatch reaches a running
// run here. found=false: the run or the grant is not this store's, for the broker to refuse.
func (s *Server) liveGrantWithheld(ctx context.Context, runID, grantID uuid.UUID) (lg liveGrant, err error) {
	grants, err := s.cfg.Store.ListGrantsByRun(ctx, runID)
	if err != nil {
		return lg, err
	}
	i := slices.IndexFunc(grants, func(g types.CredentialGrant) bool { return g.ID == grantID })
	if i >= 0 {
		lg.spec = grants[i].Spec
	}
	run, err := s.cfg.Store.GetRun(ctx, runID)
	if errors.Is(err, store.ErrNotFound) {
		return lg, nil
	}
	if err != nil {
		return lg, errors.Join(errRunUnread, err)
	}
	lg.run = &run
	if i < 0 {
		return lg, nil
	}
	w, err := s.liveWithholding(ctx, run)
	if err != nil {
		return lg, err
	}
	lg.found, lg.withheld, lg.pinned, lg.withdrawn = true, w.credentialWithheld(lg.spec), w.pinnedOut != "", w.withdrawn
	return lg, nil
}

// liveWithholding is a running run's withholding: its captured profile's current denies and the
// outer layers as the seal reads them now, the run owner's walls among them.
func (s *Server) liveWithholding(ctx context.Context, run types.AgentRun) (withholding, error) {
	p, err := s.runUnit(ctx, run)
	if err != nil {
		return withholding{}, err
	}
	// An unread boundary is answered 503 here, retried by the caller, rather than the seal's
	// fail-closed layer, whose 403 would say the credential is no longer given.
	if _, err := s.governanceBoundary(ctx); err != nil {
		return withholding{}, err
	}
	// The run owner's walls the same way (personalWallsSealLayer would seal instead).
	if _, err := s.personalWalls(ctx, run.CreatedBy); err != nil {
		return withholding{}, err
	}
	// The agent rules the same way (agentRulesSealLayers would seal instead).
	if s.agentRulesKept() {
		if ids, err := s.runHarnessIDs(ctx, run); err != nil {
			return withholding{}, err
		} else if _, err := s.agentRulesFor(ctx, ids); err != nil {
			return withholding{}, err
		}
	}
	// The walls of the run's runner the same way (runnerWallsSealLayer would seal instead).
	if _, _, err := s.runnerWalls(ctx, run); err != nil {
		return withholding{}, err
	}
	w := withholding{layers: s.outerLayers(ctx, run)}
	if p != nil {
		w.deny = p.Ceiling.DeniedDomains
	}
	comps, err := s.runComponentSnapshot(ctx, run.ID)
	if err != nil {
		return withholding{}, err
	}
	// A component pin moved after launch (a run with no context has nothing to pin), or a component
	// the run carries deleted or no longer its owner's to use since (componentWithdrawn).
	if w.pinnedOut, err = s.componentPinnedOut(ctx, run, comps); err != nil {
		return withholding{}, err
	}
	if w.withdrawn, err = s.componentWithdrawn(ctx, run, comps); err != nil {
		return withholding{}, err
	}
	return w, nil
}

// refuseWithheldGrant answers a mint or a redeem of a grant liveGrantWithheld keeps from the run:
// 403 credential_withheld with a credential.mint denied row, or the door's own 503 (unread) when it
// could not be read (never answered unchecked). Before MintForGrant, so nothing is minted or
// consumed. True when it has answered; otherwise the grant it judged (its run and spec, zero when none was read), for
// the door to use rather than read again.
func (s *Server) refuseWithheldGrant(w http.ResponseWriter, r *http.Request, claims *identity.Claims, grantID uuid.UUID,
	unread func(liveGrant, error),
) (liveGrant, bool) {
	if s.cfg.Store == nil {
		return liveGrant{}, false
	}
	lg, err := s.liveGrantWithheld(r.Context(), claims.RunID, grantID)
	if err != nil {
		unread(lg, err)
		return liveGrant{}, true
	}
	if !lg.found || !lg.withheld {
		return lg, false
	}
	reason, msg := componentCut(lg.pinned, lg.withdrawn)
	if reason == "" {
		reason, msg = reasonGrantWithheld,
			"wardyn: this run is no longer given this credential: the run's governance profile, the Wardyn boundary or the run owner's walls withhold it or a host it reaches"
	}
	s.recordAudit(r.Context(), s.auditEvent(&claims.RunID, types.ActorAgent, claims.SPIFFEID, "credential.mint",
		grantID.String(), "denied", mustJSON(map[string]any{
			"grant_id": grantID.String(),
			"kind":     string(lg.spec.Kind),
			"reason":   reason,
		})))
	writeErrorReason(w, http.StatusForbidden, reason, msg)
	return liveGrant{}, true
}

// withheldUnreadMsg is the logged text of a withheld check that could not be read.
const withheldUnreadMsg = "read the run's grants, profile, Wardyn boundary or owner's walls to check the credential"

// mintWithheldUnread is the mint door's answer to an unread withheld check: 503
// credential_withheld_unread, retried by the caller.
func mintWithheldUnread(w http.ResponseWriter, r *http.Request) func(liveGrant, error) {
	return func(_ liveGrant, err error) {
		writeErrorReason(w, http.StatusServiceUnavailable, reasonGrantWithheldUnread, loggedMsg(r.Context(), withheldUnreadMsg, err))
	}
}

// sinkWithheldUnread is the injection door's: the sink's own audited refusal, a secret.read failure
// row and 503 run_unreadable when the run could not be read (store_unavailable for its grants,
// profile or the boundary), so no delivery is refused unaudited. The row's target is the sink's
// own (injectionRead.auditTarget): the grant for a shared grant or one whose scope was not read.
func (s *Server) sinkWithheldUnread(w http.ResponseWriter, r *http.Request, claims *identity.Claims, grantID uuid.UUID) func(liveGrant, error) {
	return func(lg liveGrant, err error) {
		reason := reasonSinkStoreUnavailable
		if errors.Is(err, errRunUnread) {
			reason = reasonRunUnreadable
		}
		rule, rerr := injectionRuleFromScope(lg.spec.Scope)
		read := injectionRead{shared: apiKeyScopeShared(lg.spec.Scope), unknown: rerr != nil || rule.SecretName == ""}
		s.recordAudit(r.Context(), s.auditEvent(&claims.RunID, types.ActorAgent, claims.SPIFFEID,
			"secret.read", read.auditTarget(rule.SecretName, grantID), "failure", mustJSON(map[string]any{"reason": reason, "grant_id": grantID})))
		writeErrorReason(w, http.StatusServiceUnavailable, reason, loggedMsg(r.Context(), withheldUnreadMsg, err))
	}
}

// Mint 409-conflict "code" values, bound to the ONE home both sides of the wire
// contract read (types.MintConflict*, internal/types/mint_wire.go). These are
// bindings, not a second declaration: the literal strings live in exactly one
// place, so this block and cmd/wardyn-git-helper's cannot drift.
const (
	mintConflictPending       = types.MintConflictPending
	mintConflictDenied        = types.MintConflictDenied
	mintConflictScopeMismatch = types.MintConflictScopeMismatch
	mintConflictAlreadyMinted = types.MintConflictAlreadyMinted
)

// writeMintError maps broker errors to the documented fail-closed HTTP shape.
//
// Every 409 here carries an explicit "code" field
// (mintConflictCode*) alongside the historical shape (approval_id/denied/
// reason kept for the two callers that already read them), so
// cmd/wardyn-git-helper's callMint can tell pending, denied, scope_mismatch,
// and already_minted apart — including the SECOND git operation of an
// approval-gated run, which legitimately 409s with ErrAlreadyMinted.
func (s *Server) writeMintError(w http.ResponseWriter, r *http.Request, err error) {
	var pending broker.ErrApprovalPending
	if errors.As(err, &pending) {
		// Approval still open: 409 with the approval id so the caller can poll.
		writeJSON(w, http.StatusConflict, map[string]any{"code": mintConflictPending, "approval_id": pending.ApprovalID})
		return
	}
	var denied broker.ErrApprovalDenied
	if errors.As(err, &denied) {
		writeJSON(w, http.StatusConflict, map[string]any{
			"code": mintConflictDenied, "approval_id": denied.ApprovalID, "denied": true, "reason": denied.Reason,
		})
		return
	}
	switch {
	case errors.Is(err, broker.ErrRunMismatch):
		writeErrorReason(w, http.StatusForbidden, reasonGrantRunMismatch, "caller run does not own this grant")
	case errors.Is(err, broker.ErrGrantNotFound):
		writeErrorReason(w, http.StatusNotFound, reasonGrantNotFound, "grant not found")
	case errors.Is(err, broker.ErrRequiresSPIRE):
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonGrantRequiresSPIRE, "grant requires the spire identity provider")
	case errors.Is(err, types.ErrApprovalPolicyUnknown):
		// The proxy has not proven it enforces the run's policy: not an error to retry blindly, a start window.
		// Its own proxy reads this reason as "not yet" (the brokered git mint waits it out).
		writeErrorReason(w, http.StatusServiceUnavailable, reasonApprovalPolicyUnknown, approvalPolicyUnknownBody)
	case errors.Is(err, broker.ErrRunRevoked):
		writeErrorReason(w, http.StatusForbidden, reasonGrantRunRevoked, "this run's credentials were revoked, so no credential is minted for it")
	case errors.Is(err, broker.ErrNotApproved):
		writeErrorReason(w, http.StatusForbidden, reasonGrantNotApproved, "this credential's approval is not approved, so no credential is minted for it")
	case errors.Is(err, broker.ErrRefRulesetRequired):
		writeErrorReason(w, http.StatusForbidden, reasonGrantRefRulesetRequired, strings.TrimPrefix(err.Error(), "broker: "))
	case errors.Is(err, broker.ErrUnknownGrantKind):
		writeErrorReason(w, http.StatusNotImplemented, reasonGrantKindUnsupported, "this server cannot mint a credential of this grant's kind")
	case errors.Is(err, broker.ErrScopeMismatch):
		writeJSON(w, http.StatusConflict, map[string]any{"code": mintConflictScopeMismatch, "error": "requested scope does not match grant (no-widening)"})
	case errors.Is(err, broker.ErrAlreadyMinted):
		writeJSON(w, http.StatusConflict, map[string]any{"code": mintConflictAlreadyMinted, "error": "credential already minted (single-use)"})
	case mintUnreachable(err):
		// Transient, like the store's own outage: a run's proxy rides it out
		// on its last-good header (K8) instead of dropping it at once. The
		// SAME reason the credential-injection sinks use for the identical shape.
		writeErrorReason(w, http.StatusServiceUnavailable, reasonSinkStoreUnavailable, sinkStoreUnreachable)
	default:
		writeServerError(w, r, "mint", err)
	}
}

// mintUnreachable reports whether a mint failed because nothing answered: a
// connection that could not be made or was lost, or a timeout. A database
// that answered with an error (a *pgconn.PgError) is not one.
func mintUnreachable(err error) bool {
	var connErr *pgconn.ConnectError
	var netErr net.Error
	return errors.As(err, &connErr) || errors.As(err, &netErr) || pgconn.Timeout(err)
}

// tokenRenewResponse is the POST /api/v1/internal/token/renew success body: a
// FRESH run token carrying the same short TTL, plus its expiry so the caller can
// schedule the next renew before this one lapses. SpentTokens, on the run's own renewal only, is
// renewalSpentTokens; a proxy that predates it ignores it.
type tokenRenewResponse struct {
	Token       string `json:"token"`
	ExpiresAt   string `json:"expires_at"`
	SpentTokens int64  `json:"spent_tokens,omitempty"`
}

// handleInternalTokenRenew issues a FRESH run token to a caller presenting a
// still-valid one for the same run: the producer for the per-run internal token.
// A run token is minted ONCE at dispatch with a 1h TTL, in a sidecar env fixed
// after exec, so without renewal every longer run got 401s on /internal/*. The
// fix is a renew route, not a longer TTL: the short TTL is the security property
// (a re-authorization checkpoint each half-life). No new credential: the CURRENT
// token authenticates it and the sandbox never holds one. Fail closed, twice: (1) internalAuth verified
// signature, expiry, audience AND the run-scoped revocation list, so a revoked
// run never gets here. (2) A TERMINAL run is refused, not redundant: the
// revokeRunCascade write is best-effort, so a run that went terminal with it
// failed would still present a verifiable token. The renewed token is a NEW jti
// and TTL; the old one expires on its own so in-flight requests are not broken.
func (s *Server) handleInternalTokenRenew(w http.ResponseWriter, r *http.Request) {
	claims, err := claimsFromContext(r)
	if err != nil {
		writeErrorReason(w, http.StatusUnauthorized, reasonMissingRunClaims, "missing run claims")
		return
	}
	// Fail closed: with no run store we cannot prove the run is still alive, so
	// we refuse rather than renew on an unverifiable authority.
	if s.cfg.Store == nil {
		writeErrorReason(w, http.StatusServiceUnavailable, reasonRunRenewStoreUnavailable, "run store not configured")
		return
	}
	run, err := s.cfg.Store.GetRun(r.Context(), claims.RunID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			// 403, not 404: same reason as refuseTerminalRun — the caller's own
			// presented token names claims.RunID, so a missing run is that token's
			// authority gone, not a path a member could probe. The SAME wire
			// reason notFoundIf's own "run" case uses, at a different status.
			s.auditRenewDenied(r, claims, reasonRunNotFound)
			writeErrorReason(w, http.StatusForbidden, reasonRunNotFound, "run not found")
			return
		}
		// Transient store failure: refuse (fail closed) but signal retryable, so a
		// Postgres blip costs a renew attempt and not the run's credentials.
		writeErrorReason(w, http.StatusServiceUnavailable, reasonRunRenewReadFailed, loggedMsg(r.Context(), "read run", err))
		return
	}
	if isTerminalRunState(run.State) {
		s.auditRenewDenied(r, claims, "run_terminal:"+string(run.State))
		// The SAME registered reason refuseTerminalRun's own terminal arm writes.
		writeErrorReason(w, http.StatusForbidden, string(authz.ReasonRunTerminal), "run is terminal")
		return
	}
	if run.LifetimeCapAt != nil {
		now, err := s.dbNow(r.Context()) // lifetime_cap_at is the database's stamp
		if err != nil {
			writeErrorReason(w, http.StatusServiceUnavailable, reasonRunRenewReadFailed, loggedMsg(r.Context(), "read the database's clock", err))
			return
		}
		if pastLifetimeCap(run, now) {
			s.auditRenewDenied(r, claims, "run_past_lifetime")
			writeErrorReason(w, http.StatusForbidden, string(authz.ReasonRunTerminal), "run has reached its lifetime cap")
			return
		}
	}
	// A kept run (ended or lost) has no proxy on purpose; only a revive gives
	// it one, with a token of its own. Nothing may carry its identity forward.
	if runIsKept(run) {
		s.auditRenewDenied(r, claims, "run_lost:"+string(run.LostReason))
		// The SAME registered reason refuseTerminalRun's own kept-run arm writes.
		writeErrorReason(w, http.StatusForbidden, string(authz.ReasonRunKept), "run is lost")
		return
	}
	if s.refuseStoppedRenew(w, r, claims, run) {
		return
	}
	if s.refuseRunnerRenew(w, r, claims, run) {
		return
	}

	// A service run renews under its author while they still sponsor the identity, else its current sponsor, not
	// the one its first token named.
	sponsor := claims.Sponsor
	if isServicePrincipal(claims.Sub) {
		var serr error
		sponsor, serr = s.liveRunSponsor(r.Context(), run)
		if audit, msg, refused := serviceRunRefusal(serr); refused {
			s.auditRenewDenied(r, claims, audit)
			writeErrorReason(w, http.StatusForbidden, reasonServiceIdentityInactive, msg)
			return
		}
		if serr != nil {
			writeServerError(w, r, "renew run identity", serr)
			return
		}
	}
	// Read before anything is minted: a replacement proxy opens on this answer, so it must not go out without the
	// count. A failed read is retryable, like the run's own read above.
	spent, err := s.renewalSpentTokens(r.Context(), run)
	if err != nil {
		writeErrorReason(w, http.StatusServiceUnavailable, reasonRunRenewReadFailed, loggedMsg(r.Context(), "read the run's model tokens", err))
		return
	}
	// A run on a runner takes its owner's LEASE-send slot before anything is minted or stamped: a renewal
	// that meets another lease sender answers 503 having changed nothing, and the proxy keeps its current
	// token and retries in a minute (renewRetry); it never tears down on a 5xx.
	releaseLease, busy := s.renewalLeaseSlot(r.Context(), run)
	if busy {
		writeErrorReason(w, http.StatusServiceUnavailable, reasonRunRenewLeaseBusy, "the run's runner lease is being sent; retry the renewal")
		return
	}
	defer releaseLease()
	id, err := s.mintRunIdentity(r.Context(), claims.RunID, runWorkloadOf(claims.SPIFFEID, claims.RunID), claims.Sub, sponsor, claims.OperatorOwned)
	if err != nil {
		writeServerError(w, r, "renew run identity", err)
		return
	}
	// The stamp is what the lapsed-token sweep reads (run_lost.go), so it is
	// written after the mint and the token is handed out only once it lands: a
	// stamp can then never be older than the token the proxy holds. A failed
	// stamp is retryable, like a store blip on the read above; a run marked
	// lost since that read is refused.
	if loser, ok := s.cfg.Store.(store.RunLoser); ok {
		stamped, serr := loser.StampRunTokenRenewed(r.Context(), claims.RunID, id.JTI, claims.JTI)
		var ended store.RunTokenRunEndedError
		if errors.As(serr, &ended) {
			// The run ended after the read above: answer as its terminal arm does, with no token.
			s.auditRenewDenied(r, claims, "run_terminal:"+string(ended.State))
			writeErrorReason(w, http.StatusForbidden, string(authz.ReasonRunTerminal), "run is terminal")
			return
		}
		if errors.Is(serr, store.ErrRunTokenLineage) {
			// A revive replaced this token's proxy: retryable, so a proxy the revive kept renews
			// again once its lineage is handed back, and a replaced one is gone by then.
			// An end that committed while the stamp waited on the run's row reads here as a lineage miss: the
			// stamp's own reads could not see it. A fresh read tells the two apart.
			if cur, rerr := s.cfg.Store.GetRun(r.Context(), claims.RunID); rerr == nil && isTerminalRunState(cur.State) {
				s.auditRenewDenied(r, claims, "run_terminal:"+string(cur.State))
				writeErrorReason(w, http.StatusForbidden, string(authz.ReasonRunTerminal), "run is terminal")
				return
			}
			s.auditRenewDenied(r, claims, "token_lineage_retired")
			writeErrorReason(w, http.StatusServiceUnavailable, reasonRunRenewStampFailed, "the run's token was retired by a revive; retry the renewal")
			return
		}
		if serr != nil {
			writeErrorReason(w, http.StatusServiceUnavailable, reasonRunRenewStampFailed, loggedMsg(r.Context(), "stamp run token renewed", serr))
			return
		}
		if !stamped {
			s.auditRenewDenied(r, claims, "run_lost")
			writeErrorReason(w, http.StatusForbidden, string(authz.ReasonRunKept), "run is lost")
			return
		}
		// A run on a runner is contained there when its lease lapses: the renewed stamp goes to the
		// runner too. A runner that does not get it contains the run at the lapse window, the same
		// outcome the organisation's own sweep reaches, so a failed send is logged, not refused. The
		// run's lock held by another holder (errRunnerLeaseBusy) does not refuse the renewal either:
		// the stamp has landed, so the new token is handed out and the lease is sent once the lock
		// frees (deferRenewedLease).
		switch err := s.sendRenewedLease(r.Context(), run); {
		case errors.Is(err, errRunnerLeaseBusy):
			s.deferRenewedLease(run.ID)
		case err != nil:
			slog.WarnContext(r.Context(), "wardynd: renewing a run's runner lease failed",
				slog.String("run_id", run.ID.String()), slog.Any("err", err))
		}
	}

	// Honest trail: the provider records its own identity.mint for the new token;
	// this SEPARATE identity.renew names the run, the retiring jti and the fresh
	// one, so a long run reads as an explicit chain of re-authorized ~1h segments
	// rather than as an unexplained second mint out of nowhere.
	ev := s.auditEvent(&claims.RunID, types.ActorAgent, claims.SPIFFEID,
		"identity.renew", id.JTI, "success", mustJSON(map[string]any{
			"prev_jti":   claims.JTI,
			"expires_at": id.Expiry.UTC().Format(time.RFC3339),
			"run_state":  run.State,
		}))
	ev.SourceIP = r.RemoteAddr
	s.recordAudit(r.Context(), ev)

	writeJSON(w, http.StatusOK, tokenRenewResponse{
		Token:       id.Token,
		ExpiresAt:   id.Expiry.UTC().Format(time.RFC3339),
		SpentTokens: spent,
	})
}

// refuseRunnerRenew answers a renewal its run's runner standing refuses, and reports whether it did. A run its
// Kubernetes runner holds as containment pending has a relay fence the runner keeps; this is the second layer
// behind it, so a read that fails refuses too. A macOS sandbox's Mac passes the MDM device-certificate check
// again, or no token is given: a refusal is final (403), a check that could not be made now is retried (503).
func (s *Server) refuseRunnerRenew(w http.ResponseWriter, r *http.Request, claims *identity.Claims, run types.AgentRun) bool {
	if pending, perr := s.runContainmentPending(r.Context(), run); pending || perr != nil {
		if perr != nil {
			writeErrorReason(w, http.StatusServiceUnavailable, reasonRunRenewReadFailed, loggedMsg(r.Context(), "read run containment", perr))
			return true
		}
		s.auditRenewDenied(r, claims, reasonRunContainmentPending)
		writeErrorReason(w, http.StatusForbidden, reasonRunContainmentPending, "run is containment pending: its runner deleted it and is waiting for proof that it stopped")
		return true
	}
	reason, sentence := s.mdmRenewalRefusal(r.Context(), run)
	if reason == "" {
		return false
	}
	s.auditRenewDenied(r, claims, reason)
	status := http.StatusForbidden
	if reason == reasonDeviceCertUnchecked {
		status = http.StatusServiceUnavailable
	}
	writeErrorReason(w, status, reason, sentence)
	return true
}

// auditRenewDenied records a REFUSED renew. A token asking to outlive its run's
// authority is security-relevant whether it is a dead sidecar or an attacker
// replaying a stolen token, so the refusal is never silent.
func (s *Server) auditRenewDenied(r *http.Request, claims *identity.Claims, reason string) {
	ev := s.auditEvent(&claims.RunID, types.ActorAgent, claims.SPIFFEID,
		"identity.renew", claims.JTI, "denied", mustJSON(map[string]any{"reason": reason}))
	ev.SourceIP = r.RemoteAddr
	s.recordAudit(r.Context(), ev)
}

// decisionOutcome maps an egress decision to an audit outcome. Only a Deny is a
// refusal: an Allow proceeded, and a Pending is held for a human rather than
// turned away, so both record as a success.
func decisionOutcome(d egress.Decision) string {
	if d == egress.Deny {
		return "denied"
	}
	return "success"
}
