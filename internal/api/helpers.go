// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/identity"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// sortedKeys returns m's keys in order, never nil. slices.Sorted yields nil for
// an empty map, which marshals to `null` rather than `[]` — use this wherever
// the result reaches a response body or an audit payload.
func sortedKeys[K cmp.Ordered, V any](m map[K]V) []K {
	if len(m) == 0 {
		return []K{}
	}
	return slices.Sorted(maps.Keys(m))
}

// parseIDParam parses the {param} path segment as a UUID, writing a 400
// "invalid <noun> id" and returning ok=false on failure. Callers must return
// immediately when ok is false.
func parseIDParam(w http.ResponseWriter, r *http.Request, param, noun string) (uuid.UUID, bool) {
	id, err := uuid.Parse(chi.URLParam(r, param))
	if err != nil {
		// One reason for every caller (#656 slice 3): a path segment failing to
		// parse as a UUID is the identical cause regardless of which entity's id
		// it names — the human message still says which one (noun).
		writeErrorReason(w, http.StatusBadRequest, reasonInvalidIDParam, "invalid "+noun+" id")
		return uuid.UUID{}, false
	}
	return id, true
}

// notFoundIf writes a 404 "<entity> not found" (with reason, #656 slice 3 —
// one per entity kind, the caller's own to name since notFoundIf itself
// cannot tell one resource kind from another) and reports true when err is
// store.ErrNotFound; any other err (including nil) is left for the caller to
// handle. Callers must return immediately when this reports true.
func notFoundIf(w http.ResponseWriter, err error, entity, reason string) bool {
	if errors.Is(err, store.ErrNotFound) {
		writeErrorReason(w, http.StatusNotFound, reason, entity+" not found")
		return true
	}
	return false
}

// claimsForRunUpload verifies claimsFromContext succeeds and its RunID
// matches the {runID} path param — the cross-run-pollution guard shared by
// every authenticated in-sandbox upload endpoint (scan result, verify
// result, recording). Writes its own error and returns ok=false on failure.
func claimsForRunUpload(w http.ResponseWriter, r *http.Request) (*identity.Claims, bool) {
	claims, err := claimsFromContext(r)
	if err != nil {
		writeErrorReason(w, http.StatusUnauthorized, reasonMissingRunClaims, "missing run claims")
		return nil, false
	}
	if claims.RunID.String() != chi.URLParam(r, "runID") {
		writeErrorReason(w, http.StatusForbidden, reasonRunIDMismatch, "run id mismatch")
		return nil, false
	}
	return claims, true
}

// sandboxUploadRefusal pairs an authSandboxRunUpload refusal's human message
// with its wire reason — each of its 3 call-site-supplied refusals means
// something different at each of its (today, one) callers, so the reason
// travels with the message rather than being guessed from it (#656 slice 3).
type sandboxUploadRefusal struct{ msg, reason string }

// authSandboxRunUpload authenticates a per-run sandbox upload (scan result /
// verify result): the token's claims must match the path run id (via
// claimsForRunUpload), and the TRUSTED run row it names must be a governed
// workspace run whose Task is one of wantTasks. Writes its own error
// response and returns ok=false on any failure. GetWorkspace is
// intentionally left to each caller so the read/unmarshal/GetWorkspace error
// precedence on a malformed body stays exactly what it is today.
func (s *Server) authSandboxRunUpload(w http.ResponseWriter, r *http.Request, notFound, notGoverned, wrongTask sandboxUploadRefusal, wantTasks ...string) (*identity.Claims, types.AgentRun, bool) {
	claims, ok := claimsForRunUpload(w, r)
	if !ok {
		return nil, types.AgentRun{}, false
	}
	run, err := s.cfg.Store.GetRun(r.Context(), claims.RunID)
	if err != nil {
		writeErrorReason(w, http.StatusForbidden, notFound.reason, notFound.msg)
		return nil, types.AgentRun{}, false
	}
	if run.WorkspaceID == nil && run.SourceID == nil {
		// Governed = carries a trusted linkage: a workspace step run OR a
		// per-source scan run (the three-tier retarget).
		writeErrorReason(w, http.StatusForbidden, notGoverned.reason, notGoverned.msg)
		return nil, types.AgentRun{}, false
	}
	if !slices.Contains(wantTasks, run.Task) {
		writeErrorReason(w, http.StatusForbidden, wrongTask.reason, wrongTask.msg)
		return nil, types.AgentRun{}, false
	}
	return claims, run, true
}

// unionDomains appends any of add not already in *dst (deduped, in-place,
// empty entries skipped) and returns what was actually added. Dedupe is
// case/space-insensitive — the same key composer.Clamp and domainAllowedExact
// already use, and what the proxy concludes (CompilePolicy lowercases before
// matching). Keying on raw bytes instead let an operator's `API.Anthropic.com`
// re-add a second, semantically identical entry AND report it to the operator
// as a widening that had not happened. Stored spelling is the operator's own;
// only the equality test is normalized.
//
// Takes *[]string rather than *RunPolicySpec so it can back BOTH
// unionAllowedDomains (spec.AllowedDomains) and unionDeniedDomains
// (spec.DeniedDomains, Phase 4) off one implementation — the two lists share
// the exact same dedupe/append contract, only the target field differs.
func unionDomains(dst *[]string, add []string) []string {
	key := func(d string) string { return strings.ToLower(strings.TrimSpace(d)) }
	have := map[string]bool{}
	for _, d := range *dst {
		have[key(d)] = true
	}
	var added []string
	for _, d := range add {
		if d == "" || have[key(d)] {
			continue
		}
		have[key(d)] = true
		*dst = append(*dst, d)
		added = append(added, d)
	}
	return added
}

// unionAllowedDomains is unionDomains applied to spec.AllowedDomains — see
// unionDomains for the dedupe rule. The production call sites key on this
// exact signature (run_policy_seal_census_test.go lists them); extend behavior
// via unionDomains, never by changing this one's shape.
func unionAllowedDomains(spec *types.RunPolicySpec, add []string) []string {
	return unionDomains(&spec.AllowedDomains, add)
}

// unionDeniedDomains is unionAllowedDomains' Phase-4 twin: unionDomains applied
// to spec.DeniedDomains instead of AllowedDomains. Used by unionWorkspaceEgress
// to fold a workspace's permanent `deny · always` decisions (Workspace.
// DeniedEgress) into a run the same way ApprovedEgress folds into
// AllowedDomains. No production call site reports what this adds the way
// unionAllowedDomains's return is consumed elsewhere — see unionWorkspaceEgress
// for why the denied side stays out of ITS return value too.
func unionDeniedDomains(spec *types.RunPolicySpec, add []string) []string {
	return unionDomains(&spec.DeniedDomains, add)
}

// subsetOf reports whether every element of need is present in have. The
// empty set is a subset of everything by this reading; a caller for whom an
// empty need must fail closed (the Azure DevOps capability lane) guards that
// case itself before calling in.
func subsetOf[T comparable](need, have []T) bool {
	for _, n := range need {
		if !slices.Contains(have, n) {
			return false
		}
	}
	return true
}

// intersect returns the elements of a that are also in b, in a's order.
func intersect[T comparable](a, b []T) []T {
	var out []T
	for _, v := range a {
		if slices.Contains(b, v) {
			out = append(out, v)
		}
	}
	return out
}

// refreshRun re-reads a run after a state-changing step (build failure,
// dispatch) so the caller returns the store's freshest row; on read error the
// pre-step snapshot is returned unchanged.
func (s *Server) refreshRun(ctx context.Context, runID uuid.UUID, fallback types.AgentRun) types.AgentRun {
	if refreshed, err := s.cfg.Store.GetRun(ctx, runID); err == nil {
		return refreshed
	}
	return fallback
}

// getWorkspaceUnchecked loads a workspace, writing a 404 (missing) or 500 (store
// error) and returning ok=false on failure. Callers must return immediately
// when ok is false.
func (s *Server) getWorkspaceUnchecked(w http.ResponseWriter, r *http.Request, id uuid.UUID) (types.Workspace, bool) {
	// A store-less build (this package's own harnesses; wardynd always wires PG)
	// reaches here as a nil interface and would panic into the recoverer's opaque
	// 500. Answer the same 500 explicitly, with the reason — the workspace routes
	// authorize BEFORE they parse a body, so this is now the first store touch on
	// every one of them, and an unexplained panic there reads like an auth bug.
	if s.cfg.Store == nil {
		writeErrorReason(w, http.StatusInternalServerError, reasonWorkspaceStoreUnavailable, "get workspace: no store configured")
		return types.Workspace{}, false
	}
	ws, err := s.cfg.Store.GetWorkspace(r.Context(), id)
	if notFoundIf(w, err, "workspace", reasonWorkspaceNotFound) {
		return types.Workspace{}, false
	}
	if err != nil {
		writeServerError(w, r, "get workspace", err)
		return types.Workspace{}, false
	}
	return ws, true
}

// ownsWorkspaceOrAdmin reports whether the caller of r may ACT ON ws as its
// owner (owned_by matches) or as an admin — the workspace analog of
// ownsRunOrAdmin, and the shared owner-or-admin PREDICATE behind both
// getWorkspaceForWrite (mutating routes) and getWorkspaceForRead (reads).
//
// An OPERATOR-OWNED workspace (owned_by == "", every pre-0048 row and every
// admin-created one) is deliberately NOT owned by any member here: it stays
// member-READABLE via getWorkspaceForRead, but writing it stays an admin act,
// exactly as it is today. The empty-principal guard matters for the same
// reason: a caller whose principal resolves to "" must never match an
// operator-owned row's empty owned_by and inherit admin write.
//
// Deliberately isOperator, unlike its run twin ownsRunOrAdmin below — see the
// three-tier doctrine (internal/auth/oidc's RoleSecurityAdmin): a workspace
// write binds credentials and names host paths, which is the super admin's
// tier. A security admin READS the inventory (handleListWorkspaces) to govern
// it; they do not rewrite it.
func (s *Server) ownsWorkspaceOrAdmin(r *http.Request, ws types.Workspace) bool {
	if s.isOperator(r.Context()) {
		return true
	}
	principal := principalFromRequest(r)
	return ws.OwnedBy != "" && principal != "" && ws.OwnedBy == principal
}

// ownsWorkspaceOrSecurityAdmin is ownsWorkspaceOrAdmin's READ twin: the
// workspace's owner, or EITHER admin tier.
//
// Why the read tier is wider than the write tier, and it is not symmetry for
// its own sake: a security admin may already rewrite a workspace's
// approved/denied egress (securityOps, routes.go — "deciding which hosts a
// workspace's runs may reach is the same authority as deciding an egress
// approval") and already sees every workspace in the inventory
// (handleListWorkspaces). What they could NOT do was READ the workspace whose
// egress they were deciding — GET /workspaces/{id} and, worse,
// GET /workspaces/{id}/observed-egress answered the foreign-workspace 404. So
// the tier could write a denylist but not read the observed traffic that is the
// INPUT to that decision: acting blind on its own stated purpose, and unable to
// check its own work. That is what makes the old state actively harmful rather
// than merely inconsistent.
//
// The run noun already resolved this exact question, the same way. ownsRunOrAdmin
// is isSecurityOperator (inspect-or-stop, over a fleet-wide list the same tier
// gets), and ownsRunOrSuperAdmin exists as its strict twin for the ONE route
// that writes into a live PTY. Two predicates, two names, one per tier. The
// workspace noun had ONE predicate — named for the write tier
// (ownsWorkspaceOrAdmin, "may ACT ON ws as its owner or as an admin") and reused
// for reads by getWorkspaceForRead — so the read answer was never decided, it
// was inherited. Splitting them is what stops it drifting back.
//
// A member is unaffected, and no route changes tier: all four readers stay
// classMember, a foreign member still gets the byte-identical 404, and the WRITE
// getter (getWorkspaceForWrite) keeps isOperator via ownsWorkspaceOrAdmin
// below — a security admin still cannot update, delete, reassign, or bind
// credential material to a workspace they do not own.
func (s *Server) ownsWorkspaceOrSecurityAdmin(r *http.Request, ws types.Workspace) bool {
	if s.isSecurityOperator(r.Context()) {
		return true
	}
	principal := principalFromRequest(r)
	return ws.OwnedBy != "" && principal != "" && ws.OwnedBy == principal
}

// denyForeignWorkspace writes the refusal for a caller who may not act on a
// workspace that GENUINELY EXISTS but belongs to another member: the
// BYTE-IDENTICAL 404 getWorkspaceUnchecked writes for a truly-missing id, never a
// 403 — so probing another member's workspace id learns nothing, there being no
// existence oracle distinguishing "not yours" from "does not exist". Same shape
// (and same reason) as getRunForInspectOrStop's own deny.
//
// The authz.denied audit fires only HERE, i.e. only once the row is positively
// known to exist and to be foreign — a truly-missing workspace stays silent, so
// the audit trail is not a scan log of every 404.
func (s *Server) denyForeignWorkspace(w http.ResponseWriter, r *http.Request, ws types.Workspace) {
	// AsIf: the wire reason must match getWorkspaceUnchecked's own
	// reasonWorkspaceNotFound byte for byte (#656 slice 3) — not_owner stays
	// the audit row's TRUE reason.
	s.refuse(w, r, authz.Deny(authz.ReasonNotOwner, ws.ID.String(), "workspace not found").AsIf(authz.Reason(reasonWorkspaceNotFound)))
}

// getWorkspaceForWrite loads a workspace and authorizes the caller to MUTATE
// it as its owner or an admin (ownsWorkspaceOrAdmin) — the owner-scoped twin of
// getWorkspaceUnchecked, for the workspace routes a member may reach for their OWN
// workspaces (update/delete/scan/build). Callers must return immediately when
// ok is false. Two distinct refusals, and the split is the design:
//
//   - a foreign MEMBER-OWNED workspace gets the byte-identical 404
//     (denyForeignWorkspace) — no existence oracle across members.
//   - an OPERATOR-OWNED workspace gets the 403 requireOperator itself would
//     have written before these routes moved off the operatorOnly group. It is
//     already listable and readable by every member, so there is no existence
//     to hide, and answering 404 for a row the member can see in the list would
//     be a lie about a route that is simply admin-only. This keeps every
//     pre-0048 workspace's behavior BYTE-IDENTICAL to 0.5 for a member.
func (s *Server) getWorkspaceForWrite(w http.ResponseWriter, r *http.Request, id uuid.UUID) (types.Workspace, bool) {
	ws, ok := s.getWorkspaceUnchecked(w, r, id)
	if !ok {
		return types.Workspace{}, false
	}
	if s.ownsWorkspaceOrAdmin(r, ws) {
		return ws, true
	}
	s.refuseWorkspaceWrite(w, r, ws)
	return types.Workspace{}, false
}

// refuseWorkspaceWrite writes getWorkspaceForWrite's refusal for a caller who may not mutate ws: the 403 an
// operator-owned row has always answered, the byte-identical 404 for another member's.
func (s *Server) refuseWorkspaceWrite(w http.ResponseWriter, r *http.Request, ws types.Workspace) {
	if ws.OwnedBy == "" {
		s.refuse(w, r, authz.Deny(authz.ReasonAdminSurface, r.URL.Path, ""))
		return
	}
	s.denyForeignWorkspace(w, r, ws)
}

// The delete's two refusals, returned by workspaceDeleteCheck from inside the store's transaction.
var (
	errWorkspaceDeleteNotOwner = errors.New("the caller may not delete this workspace")
	errWorkspaceDeleteInUse    = errors.New("a run holds this workspace")
)

// workspaceDeleteCheck is the delete's decision, run by the store on the row it holds FOR UPDATE. Ownership is
// judged first, so a row that is no longer the caller's answers as foreign even while a run holds it.
func (s *Server) workspaceDeleteCheck(r *http.Request) func(types.Workspace) error {
	return func(cur types.Workspace) error {
		if !s.ownsWorkspaceOrAdmin(r, cur) {
			return errWorkspaceDeleteNotOwner
		}
		if cur.ActiveRunID != nil {
			return errWorkspaceDeleteInUse
		}
		return nil
	}
}

// getWorkspaceForRead loads a workspace for a member-tier READ (get, build
// status, observed egress, env-as-code). It is getWorkspaceForWrite minus the
// write tier: an OPERATOR-OWNED workspace stays readable by any authenticated
// caller, exactly as it is today, while another MEMBER's owned workspace gets
// the byte-identical 404 — the one thing 0048 adds to these routes.
//
// "minus the write tier" is now literal: this consults
// ownsWorkspaceOrSecurityAdmin (either admin tier) where getWorkspaceForWrite
// consults ownsWorkspaceOrAdmin (super only). They shared one predicate until
// the second admin tier made the read answer wrong — see
// ownsWorkspaceOrSecurityAdmin for why the read is the half that had to widen.
func (s *Server) getWorkspaceForRead(w http.ResponseWriter, r *http.Request, id uuid.UUID) (types.Workspace, bool) {
	ws, ok := s.getWorkspaceUnchecked(w, r, id)
	if !ok {
		return types.Workspace{}, false
	}
	if ws.OwnedBy == "" || s.ownsWorkspaceOrSecurityAdmin(r, ws) {
		return ws, true
	}
	s.denyForeignWorkspace(w, r, ws)
	return types.Workspace{}, false
}

// mayLaunchWorkspace reports whether the caller of r may turn ws's id into
// bound host state inside a sandbox they control — the launch tier, which is
// deliberately NARROWER than the read tier next door.
//
// Operator-owned (OwnedBy == "") is launchable by every authenticated caller:
// that is the ordinary shape of an onboarded deployment and the reason the read
// getter admits it too. A member-owned row is launchable by its OWNER or by a
// SUPER admin, and by nobody else.
//
// Deliberately ownsWorkspaceOrAdmin (super only), NOT the read twin
// ownsWorkspaceOrSecurityAdmin: reading a foreign workspace to decide its egress
// is the security tier's stated purpose, but MOUNTING that workspace's host
// directory into a sandbox the security admin owns is credential material and
// the host — two of the three axes the tier is defined never to reach
// (internal/auth/oidc's RoleSecurityAdmin). The read/launch split is why this is
// a third predicate rather than a reuse of either existing one.
func (s *Server) mayLaunchWorkspace(r *http.Request, ws types.Workspace) bool {
	return ws.OwnedBy == "" || s.ownsWorkspaceOrAdmin(r, ws)
}

// getRunUnchecked loads a run, writing a 404 (missing) or 500 (store error) and
// returning ok=false on failure — the run-noun twin of getWorkspaceUnchecked.
// Callers must return immediately when ok is false.
func (s *Server) getRunUnchecked(w http.ResponseWriter, r *http.Request, id uuid.UUID) (types.AgentRun, bool) {
	run, err := s.cfg.Store.GetRun(r.Context(), id)
	if notFoundIf(w, err, "run", reasonRunNotFound) {
		return types.AgentRun{}, false
	}
	if err != nil {
		writeServerError(w, r, "get run", err)
		return types.AgentRun{}, false
	}
	return run, true
}

// ownsRunOrAdmin reports whether the caller of r may act on run as its owner
// (created_by matches) or as an admin. The shared owner-or-admin PREDICATE
// behind getRunForInspectOrStop (which shapes an HTTP response) and any other call
// site that needs the same decision without getRunForInspectOrStop's specific
// "run not found" wording (e.g. the approval decide path, which owns "approval
// not found" instead).
//
// isSecurityOperator, not isOperator: KILLING a foreign run is incident
// response, the security admin's most time-critical act, and inspecting the run
// behind an approval or an audit line is the evidence a decision rests on.
// INSPECT-OR-STOP is the whole of that arm's warrant — run_files, run_resources,
// grants, kill, the approval/audit evidence reads.
//
// The sandbox sweep's tier note depends on this line, so the two are
// cross-referenced rather than left to drift: routes.go once justified keeping
// POST /admin/sandboxes/sweep on operatorOnly as protecting "the axis the
// security tier does not get", meaning foreign-run termination — which this
// predicate grants on purpose. That note now says what is actually true (host
// reach and fleet-wide blast radius). If kill is ever narrowed to
// ownsRunOrSuperAdmin below, revisit it: TestSecurityAdminCanStopAForeignRun is
// the pin that will say so.
//
// The split, named once: two routes sit under the same owner-or-admin shape and
// are NOT inspect-or-stop, so neither may use this predicate —
//
//   - the attach-ticket mint, which hands out an interactive shell in a foreign
//     sandbox: handleAttachTicket carries its OWN explicit entry check
//     (mayEnterRun, run_entry.go). That guard is load-bearing, not
//     belt-and-braces: without it this one-word change silently grants a PTY.
//   - POST /runs/{id}/attach/takeover, which ENDS another human's live terminal
//     and frees the writer slot on a sandbox holding that run's injected
//     credentials: it loads the run through getRunForEntry (run_entry.go).
func (s *Server) ownsRunOrAdmin(r *http.Request, run types.AgentRun) bool {
	return s.isSecurityOperator(r.Context()) || run.CreatedBy == principalFromRequest(r)
}

// sponsorsRun reports whether the caller of r is the CURRENT sponsor of the service identity that created
// run, whatever that identity's state: a sponsor keeps sight of, and the stop on, a suspended or retired
// service's live runs. A store that cannot answer is no. A portal's delegated token never is: it acts for
// the person but gets no sponsor reach, as portals are refused at the service token mint.
func (s *Server) sponsorsRun(r *http.Request, run types.AgentRun) bool {
	name, ok := strings.CutPrefix(run.CreatedBy, types.ServicePrincipalPrefix)
	principal := principalFromRequest(r)
	if !ok || principal == "" || isServicePrincipal(principal) || delegatedRequest(r.Context()) {
		return false
	}
	si, err := s.serviceRecord(r.Context(), name)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		slog.ErrorContext(r.Context(), "wardynd: service identity lookup failed; the sponsor arm refuses", "run_id", run.ID, "err", err)
	}
	return err == nil && si.Sponsor == principal
}

// delegatedRequest reports whether ctx carries a portal's delegated token.
func delegatedRequest(ctx context.Context) bool {
	_, delegated := audit.DelegationFrom(ctx)
	return delegated
}

// ownsRunOrSponsorOrAdmin is ownsRunOrAdmin plus the sponsor of the service identity that created run (F3):
// read and stop, nothing else. It is wired into exactly GET /runs/{id}, /events, /output and POST
// /runs/{id}/kill (GET /runs lists through the store, runs_policy.go); every other run route keeps
// ownsRunOrAdmin, so a sponsor reaches no hold, file, grant, profile or run token. A census test pins the set.
// An api_runs token reads only a run its own trust created, besides the service's (apiRunsReach).
func (s *Server) ownsRunOrSponsorOrAdmin(r *http.Request, run types.AgentRun) bool {
	if trust, ok := apiRunsTrustFrom(r.Context()); ok {
		return run.CreatedViaTrust != nil && *run.CreatedViaTrust == trust && s.ownsRunOrAdmin(r, run)
	}
	return s.ownsRunOrAdmin(r, run) || s.sponsorsRun(r, run)
}

// ownsRunOrSuperAdmin is ownsRunOrAdmin's strict twin: the run's owner, or a
// SUPER admin (isOperator) — never a security_admin.
//
// Since 0.8.5 (#1476) it is only the first gate on take-over, the one route that
// WRITES into a live PTY: getRunForEntry (run_entry.go) narrows it with
// mayEnterRun, because a super admin is refused a shell in a person's run. Its
// other callers — revive, resume, end-wait — open no shell and re-check the
// owner's capabilities, so super admins keep them (until the owner-consented
// support session). The security tier is refused an attach
// ticket (attach_ticket.go), refused the cookie attach lane (ticketOrHumanAuth →
// requireOperator) and stamped `member` on its SSH keys (sshkeys.go), so a tier
// that can reach no terminal on a foreign run must not be able to END one on it
// either: a take-over is a kick, and a kick is a write.
func (s *Server) ownsRunOrSuperAdmin(r *http.Request, run types.AgentRun) bool {
	return s.isOperator(r.Context()) || run.CreatedBy == principalFromRequest(r)
}

// ownsRun is the strictest of the three: the run's OWNER alone, with NO admin
// bypass at all — not even the super admin ownsRunOrSuperAdmin still grants.
// It exists for the one route that is a display-field write with no security
// or incident-response warrant behind it (PATCH /runs/{id}/title, #1197 L2,
// design.md §3.4 and packet H-5 = A: "Rename on the run page (owner only)").
// An admin or a security_admin on a foreign run gets the byte-identical 404 a
// non-owner gets — the same no-existence-oracle shape ownsRunOrAdmin's own
// callers rely on, just with the bypass removed. `run.CreatedBy == ""` is
// checked explicitly (not merely relying on the string comparison) so a
// caller with no resolvable principal can never match by two empty strings
// comparing equal.
func (s *Server) ownsRun(r *http.Request, run types.AgentRun) bool {
	p := principalFromRequest(r)
	return run.CreatedBy != "" && p != "" && run.CreatedBy == p
}

// getRunForInspectOrStop loads a run and authorizes the caller as its owner or an
// admin (ownsRunOrAdmin) — the owner-scoped twin of getRunUnchecked, for every
// /runs/{id} route a member may reach for their OWN runs (get/kill/profile/
// grants/attach-ticket). A non-owner, non-admin caller gets the BYTE-IDENTICAL
// 404 a truly-missing run would (getRunUnchecked's own status/message) — never a
// 403 — so probing another user's run id learns nothing: there is no existence
// oracle distinguishing "not yours" from "does not exist". Callers must return
// immediately when ok is false.
func (s *Server) getRunForInspectOrStop(w http.ResponseWriter, r *http.Request, id uuid.UUID) (types.AgentRun, bool) {
	return s.getRunForAccess(w, r, id, s.ownsRunOrAdmin)
}

// getRunForAccess is getRunForInspectOrStop with the authorization PREDICATE
// supplied, so the stricter take-over gate (ownsRunOrSuperAdmin) refuses through
// the IDENTICAL response shape — the byte-identical 404 and the one not_owner
// audit — instead of growing a second, subtly different denial path beside it.
// Only the predicate differs between the two; everything a prober can observe is
// the same.
func (s *Server) getRunForAccess(w http.ResponseWriter, r *http.Request, id uuid.UUID,
	allow func(*http.Request, types.AgentRun) bool) (types.AgentRun, bool) {
	run, ok := s.getRunUnchecked(w, r, id)
	if !ok || !s.authorizeLoadedRun(w, r, run, allow) {
		return types.AgentRun{}, false
	}
	return run, true
}

// authorizeLoadedRun is getRunForAccess's authorization of a run already loaded (an issuer portal's event
// stream reads its own, runEventsOpeningRun): the predicate, the pin, and the not-owner refusal, byte-identical
// to a missing run's 404. It reports whether the caller may go on.
func (s *Server) authorizeLoadedRun(w http.ResponseWriter, r *http.Request, run types.AgentRun,
	allow func(*http.Request, types.AgentRun) bool) bool {
	if allow(r, run) {
		// An issuer portal's pin, after the owner predicate has passed (portal_pin.go).
		return !s.portalRunReachable(r.Context(), run).write(s, w, r)
	}
	// Audited AFTER confirming the run genuinely exists — a truly-missing
	// run (the getRunUnchecked branch above) stays silent, so only a POSITIVELY
	// identified foreign run reaches this audit (reason not_owner). The body
	// is byte-identical to getRunUnchecked's either way, including its wire
	// reason (AsIf, #656 slice 3) — not_owner stays the audit row's own.
	s.refuse(w, r, authz.Deny(authz.ReasonNotOwner, run.ID.String(), "run not found").OnRun(run.ID).AsIf(authz.Reason(reasonRunNotFound)))
	return false
}

// scopedWorkspaceWrite is the shared body of the operator-owned single-column
// workspace writes (PUT semantics, full replacement): parse the id, strict-decode
// the body into T, normalize+validate it into the stored value V (a non-empty
// message is a 400), write JUST that column so a concurrently-finishing async
// scan's profile/status is never clobbered, audit, and return the updated
// workspace. Callers supply only what genuinely differs: normalize, the store
// setter, and the audit payload — which stays count/shape-only, never
// value-shaped, for anything that could carry repo content. The echo is
// projected for the caller's tier exactly as a read of the row is.
func scopedWorkspaceWrite[T, V any](s *Server, w http.ResponseWriter, r *http.Request, action string,
	normalize func(T) (V, string, string),
	set func(context.Context, uuid.UUID, V) (types.Workspace, error),
	data func(V) map[string]any,
) {
	id, ok := parseIDParam(w, r, "id", "workspace")
	if !ok {
		return
	}
	var req T
	if !decodeStrict(w, r, &req) {
		return
	}
	val, reason, msg := normalize(req)
	if msg != "" {
		writeErrorReason(w, http.StatusBadRequest, reason, msg)
		return
	}
	updated, err := set(r.Context(), id, val)
	if notFoundIf(w, err, "workspace", reasonWorkspaceNotFound) {
		return
	}
	if errors.Is(err, store.ErrWorkspaceStale) {
		// Only the egress list saves carry a version (If-Match); see workspaceIfMatch.
		writeErrorReason(w, http.StatusPreconditionFailed, reasonWorkspaceUpdateConflict, workspaceUpdateConflictMsg)
		return
	}
	if err != nil {
		writeServerError(w, r, action, err)
		return
	}
	s.recordAudit(r.Context(), s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r),
		action, id.String(), "success", auditWorkspaceData(r, updated.OwnedBy, data(val))))
	writeJSON(w, http.StatusOK, s.workspaceWriteEcho(r, updated))
}

// maxJSONBody caps a control-plane JSON request body. Nothing this package
// decodes as JSON is anywhere near it; the uploads that legitimately are (raw
// recording, scan/verify/compose results, composer input, the ground-truth
// batch) carry their own larger, named cap at their own handler.
const maxJSONBody = 1 << 20 // 1 MiB

// decodeStrictMsg strict-decodes the request body into dst (unknown fields,
// a second value and a key written twice rejected) under maxJSONBody, returning
// a human-readable message on failure and "" on success. This is the package's single JSON-body decode primitive —
// decode somewhere else and the cap is silently lost. An over-cap body surfaces
// as the 400 below ("... request body too large"), not a labeled 413; use
// readCappedBody where the 413 matters.
func decodeStrictMsg(w http.ResponseWriter, r *http.Request, dst any) string {
	// The typed decode keeps the last of a key written twice, also in another letter case, so
	// `"denied_domains":["x"],"Denied_Domains":[]` would save as the empty list.
	if err := types.DecodeOneJSON(http.MaxBytesReader(w, r.Body, maxJSONBody), dst, true); err != nil {
		return "invalid JSON body: " + err.Error()
	}
	return ""
}

// decodeStrictKeys is decodeStrictMsg plus the set of top-level keys the body
// actually carried, for the one thing a decoded struct cannot answer: whether a
// zero value was WRITTEN or merely OMITTED.
//
// It exists because a whole-document PUT and an older client are a data-loss
// pair. A v0.6.x SDK GETs /site-config, decodes into ITS OWN SiteConfig — which
// has no field for anything newer — re-marshals, and PUTs the result: the
// newer fields are simply gone from the body, and a handler that cannot tell
// "absent" from "cleared" writes empty over the operator's stored value. The
// same footgun was already solved twice by hand on this document (Integrations,
// OnboardingCompletedAt), each time for one field.
//
// Same cap, same strictness. The body is read once under maxJSONBody and the
// struct decode runs over those bytes with DisallowUnknownFields exactly as
// decodeStrictMsg does — this is a second QUESTION about the same body, never a
// second, looser decode path.
func decodeStrictKeys(w http.ResponseWriter, r *http.Request, dst any) (present map[string]bool, msg string) {
	body, ok := readCappedBody(w, r, maxJSONBody, "request body")
	if !ok {
		return nil, "" // readCappedBody already answered
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return nil, "invalid JSON body: " + err.Error()
	}
	// The decode keeps the last of a key written twice, which decodeStrictMsg refuses.
	if err := types.RefuseRepeatedJSONKeysFor(body, "the body", dst); err != nil {
		return nil, "invalid JSON body: " + err.Error()
	}
	var keys map[string]json.RawMessage
	if err := json.Unmarshal(body, &keys); err != nil {
		return nil, "invalid JSON body: " + err.Error()
	}
	present = make(map[string]bool, len(keys))
	for k := range keys {
		// By the field the decode read it into: a key in another letter case set that field, and
		// counted as absent it would be carried forward over.
		present[types.JSONFieldName(dst, k)] = true
	}
	return present, ""
}

// decodeStrict is decodeStrictMsg with the 400 written for the caller, for the
// handlers that have no further validation message of their own. Callers must
// return immediately when it reports false.
func decodeStrict(w http.ResponseWriter, r *http.Request, dst any) bool {
	if msg := decodeStrictMsg(w, r, dst); msg != "" {
		// The SAME cause approvals.go's own body-decode check answers
		// (reasonInvalidRequestBody, #656 slice 1) — one reason regardless of
		// which of the package's ~40 callers hit it.
		writeErrorReason(w, http.StatusBadRequest, reasonInvalidRequestBody, msg)
		return false
	}
	return true
}

// readCappedBody reads the request body under capBytes, writing a labeled 413
// (over cap) or 400 (read error) and returning ok=false on failure.
func readCappedBody(w http.ResponseWriter, r *http.Request, capBytes int64, noun string) ([]byte, bool) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, capBytes))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeErrorReason(w, http.StatusRequestEntityTooLarge, reasonRequestBodyTooLarge, noun+" exceeds size limit")
			return nil, false
		}
		writeErrorReason(w, http.StatusBadRequest, reasonRequestBodyUnreadable, "read "+noun+": "+err.Error())
		return nil, false
	}
	return raw, true
}

// workspace read redaction

// workspaceReadTier is how much of a workspace document a reader may see. Three
// values, because the routes already have three answers and were giving all of
// them the same document.
type workspaceReadTier int

const (
	// workspaceReadFull: the workspace's OWNER, or a super admin. The owner
	// authored these paths and the super admin owns the topology; redacting
	// either would be withholding a fact from the person who wrote it.
	workspaceReadFull workspaceReadTier = iota
	// workspaceReadSecurity: a security admin reading a workspace they do not
	// own. The HOST axis goes (paths, image refs, secret NAMES) and the EGRESS
	// axis stays — egress is the input to the decision this tier is widened to
	// make (ownsWorkspaceOrSecurityAdmin's own rationale: it may rewrite a
	// workspace's approved/denied egress and could not read the traffic it was
	// deciding about).
	workspaceReadSecurity
	// workspaceReadMember: any other authenticated caller. The host axis AND the
	// internal egress hosts go — this tier decides nothing about either.
	workspaceReadMember
)

// workspaceReadTierFor answers which tier this request reads at.
func (s *Server) workspaceReadTierFor(r *http.Request, ws types.Workspace) workspaceReadTier {
	if s.isOperator(r.Context()) {
		return workspaceReadFull
	}
	if principal := principalFromRequest(r); principal != "" && ws.OwnedBy == principal {
		return workspaceReadFull
	}
	if s.isSecurityOperator(r.Context()) {
		return workspaceReadSecurity
	}
	return workspaceReadMember
}

// redactWorkspaceForRead projects a workspace document down to what its reader's
// tier may see.
//
// What this closes. GET /site-config, /sources, /sources/{id} and
// /base-images were narrowed to admin-only because those documents carry "an upstream-proxy
// PASSWORD ref, a database-password requirement key, and the /srv NFS path of a
// local_dir source" (routes.go). GET /workspaces{,/{id}} served the SAME class
// of datum — sources[].path=/srv/nfs-prod/payments,
// base_image.image=registry.corp.internal/base:1,
// requirements[secret:acme-prod-db-password], requirements[egress:
// artifacts.corp.internal] — to a plain member, 200 OK, while that identical
// session was 403'd on the other three. One disclosure class, two answers.
//
// Projection rather than narrowing, unlike the four routes above, and the reason
// is that these routes have real member callers: the console's own workspace
// list and detail are how a member picks what to run against. The four narrowed
// routes had none (mountLibraryRoutes' own note: "NOTHING member-facing consumes
// either route"). A tier move here would break the product; a projection does
// not.
//
// Applied at the response, never inside getWorkspaceForRead, and that placement
// is load-bearing: workspace_build.go and workspace_envcode.go take the same
// struct from that getter and do real work with these fields (resolving an
// image, mounting a path). Redacting in the getter would break a build to fix a
// read.
//
// What is deliberately kept, so the next reader does not have to guess:
//   - approved_egress / denied_egress stay. They are what a member's own run
//     against this workspace may reach, and a member who may launch it can
//     observe them from their run's policy anyway.
//   - image_ref stays. It is the workspace's own BUILT image, which the
//     member's run executes; base_image.image is the operator's authored
//     registry coordinate and is the one this class is about.
//   - integration: requirement keys stay. An integration ID is a slug the
//     console renders on the launch card, not a credential ref; the credential
//     it resolves is the integration row's secret_name, which the integrations
//     projection (setup_integrations.go) withholds separately.
//   - profile.git_remotes stays, for the same reason Sources[].Source does for a
//     REPO workspace: a repo coordinate is how a member identifies what they are
//     launching against, and it is not one of the four classes declared
//     member-forbidden. Only the local_dir HOST path is.
//
// The scanned profile is projected too (redactProfileForRead). It travels in
// this same document and republishes every one of these axes under its own keys
// — required_secrets is the stored secret NAME the requirements map was just
// stripped of, secret_files_present and leak_findings[].path are the host path
// Sources[].Path was just blanked for, and egress_domains/suggested_egress are
// the internal hosts the egress: requirement keys were just dropped for.
// Projecting the wrapper and shipping the scan result intact would have made the
// whole redaction cosmetic.
func redactWorkspaceForRead(ws types.Workspace, tier workspaceReadTier) types.Workspace {
	ws = redactWorkspaceRepoURLs(ws) // every tier
	if tier == workspaceReadFull {
		return ws
	}
	// Clone before mutating. The store hands back a freshly scanned struct
	// today, but its slices and maps are still shared with everything else that
	// read it in this request, and a redaction that reached back into a cached
	// row would be a far worse bug than the one it fixes.
	ws.Sources = slices.Clone(ws.Sources)
	for i := range ws.Sources {
		if ws.Sources[i].Type == types.WorkspaceSourceTypeLocalDir {
			ws.Sources[i].Path = ""
		}
	}
	// The derived single-source mirror carries the SAME datum as Sources[0].Path
	// for a local_dir workspace (deriveWorkspaceMirrors), so leaving it would
	// make the redaction cosmetic.
	if ws.Kind == types.WorkspaceKindLocalDir {
		ws.Source = ""
	}
	if ws.BaseImage != nil {
		bi := *ws.BaseImage
		bi.Image = ""
		bi.Steps = nil
		ws.BaseImage = &bi
	}
	ws.Requirements = redactRequirementsForRead(ws.Requirements, tier)
	ws.EffectiveRequirements = redactRequirementsForRead(ws.EffectiveRequirements, tier)
	ws.Profile = redactProfileForRead(ws.Profile, tier)
	ws.RecordResults = redactRecordResultsForRead(ws.RecordResults, tier)
	return ws
}

// profileHostAxisKeys are the scanned-profile keys carrying the HOST axis: a
// stored secret NAME, and host paths. Gone for BOTH non-full tiers, exactly like
// the `secret:` and `write:` requirement keys they duplicate.
var profileHostAxisKeys = []string{"required_secrets", "secret_files_present", "leak_findings"}

// profileEgressAxisKeys are the scanned-profile keys carrying internal egress
// hosts. Gone at the member tier and kept at the security tier, exactly like the
// `egress:` requirement keys they duplicate — the security admin decides this
// workspace's egress and cannot decide blind.
var profileEgressAxisKeys = []string{"egress_domains", "suggested_egress"}

// redactProfileForRead projects the scanned profile (internal/workspacescan's
// WorkspaceProfile, opaque to this package) down to its reader's tier.
//
// It deletes KEYS from the decoded object rather than round-tripping through the
// typed struct: the profile is a versioned scan result this package deliberately
// does not model, and re-marshalling a typed copy would silently drop whatever a
// newer scanner added — turning a redaction into a data-loss bug the moment the
// two definitions drift.
//
// A profile that will not decode FAILS CLOSED (withheld entirely). A blob whose
// fields cannot be inspected cannot be certified free of the axes above, and
// shipping it unread is the exact posture this function exists to end.
func redactProfileForRead(raw json.RawMessage, tier workspaceReadTier) json.RawMessage {
	if tier == workspaceReadFull || len(raw) == 0 {
		return raw
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &doc); err != nil {
		return nil
	}
	for _, k := range profileHostAxisKeys {
		delete(doc, k)
	}
	if tier == workspaceReadMember {
		for _, k := range profileEgressAxisKeys {
			delete(doc, k)
		}
	}
	out, err := json.Marshal(doc)
	if err != nil {
		return nil
	}
	return out
}

// redactRequirementsForRead drops the requirement keys whose KEY is itself the
// disclosure: `secret:<NAME>` names a stored credential, `write:<HOST PATH>` is
// the same host path Sources[].Path was just blanked for, and `egress:<host>` is
// an internal hostname the member tier decides nothing about.
func redactRequirementsForRead(reqs map[string]types.WorkspaceRequirement, tier workspaceReadTier) map[string]types.WorkspaceRequirement {
	if len(reqs) == 0 {
		return reqs
	}
	out := make(map[string]types.WorkspaceRequirement, len(reqs))
	for k, v := range reqs {
		typ, _, ok := types.SplitRequirementKey(k)
		if ok {
			switch typ {
			case "secret", "write":
				continue
			case "egress":
				if tier == workspaceReadMember {
					continue
				}
			}
		}
		out[k] = v
	}
	return out
}

// nonNilStrings returns s, or an empty slice for nil, so it marshals as [].
func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}
