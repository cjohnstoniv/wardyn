// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"

	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/hostcapacity"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/store"
)

const identityDeactivatedMsg = "This account's access has been removed — sign in again, or ask your Wardyn admin"

const credentialErasedDuringWriteMsg = "This person's stored credentials were erased while this was being saved, so nothing was saved — connect again to store it"

const runCapMsg = "This deployment is at its limit of concurrent runs (WARDYN_MAX_CONCURRENT_RUNS) — wait for one to finish, or ask an admin to stop one"

// writeServerError is writeError's 5xx twin: it LOGS the underlying error and
// writes only msg to the caller.
//
// It exists because ~149 sites in this package wrote
// `writeError(w, 500, "<action>: "+err.Error())`, and err there is raw
// pgx/driver text — the DB host, port, user and database name from a dial
// failure, the SQLSTATE plus the table or constraint name from a refused
// statement. The member tier reaches plenty of those sites (a run read, a
// workspace read, the approvals list), so an ordinary member could read the
// deployment's database topology out of one transient store failure. Two files
// already followed this convention by hand (attach_ticket.go, audit.go); this
// is that convention with a name.
//
// The error is not DROPPED — that would trade a disclosure for a blind
// operator. It goes to the log with the method and path, which is where an
// operator diagnosing a 500 is already looking.
//
// The caller keeps writing its own msg rather than a generic one: "get run"
// and "list approvals" failing are different incidents to the human reading
// the console, and the action name discloses nothing the route did not.
//
// One resolver failure is not a 5xx: errUserTypeUnknown is a refusal about the
// caller, raised through the same (bool, error) seams a store failure takes, so
// it is answered 403 with its sentence here rather than at every seam.
func writeServerError(w http.ResponseWriter, r *http.Request, msg string, err error) {
	// A revoked hybrid laptop's run refusal (createRun) is not a fault: it is
	// the one 5xx whose sentence is the remedy, whichever launcher reached it,
	// and the forwarder already logged the revocation once.
	if errors.Is(err, errOrgRevoked) {
		writeErrorReason(w, http.StatusServiceUnavailable, reasonOrgRevoked, orgRevokedMsg)
		return
	}
	// A person list that names a portal person it may not (a role it cannot hold, or an issuer no portal is
	// registered for) is a refusal about the write, whichever store write or held change reached it.
	if writePortalRulingError(w, err) {
		return
	}
	// A write for a deactivated or stale-epoch owner (the owner guard) is a refusal about the
	// caller, not a fault, and gives no sentence that tells a suspension apart from a cut session.
	if errors.Is(err, store.ErrIdentityDeactivated) {
		writeErrorReason(w, http.StatusForbidden, reasonIdentityDeactivated, identityDeactivatedMsg)
		return
	}
	// The deployment run cap is a quota like the per-principal one: 422, no audit
	// (POST /runs refuses before its identity mint, refuseRunCapFull).
	if errors.Is(err, store.ErrRunCapReached) {
		writeErrorReason(w, http.StatusUnprocessableEntity, string(authz.ReasonRunQuota), runCapMsg)
		return
	}
	if writeCapReached(w, err) {
		return
	}
	if writeHostCapacityRefusal(w, r, err) {
		return
	}
	if writeWindowsLicenceRefusal(w, err) {
		return
	}
	// A lock, or the guarded credential write's connection (putOwned), that could not
	// be taken in time is a retry, not a fault: 503 with a Retry-After.
	if db.LockRefused(err) {
		writeLockRefused(w, r, err)
		return
	}
	// A credential write that began before an erase of its owner is refused, not a fault: the
	// person's credentials were erased meanwhile, so nothing was saved and a new attempt lands.
	if errors.Is(err, secretstore.ErrGenerationChanged) {
		writeErrorReason(w, http.StatusConflict, reasonCredentialErasedDuringWrite, credentialErasedDuringWriteMsg)
		return
	}
	var sponsorUnresolved *errServiceSponsorUnresolved
	if errors.As(err, &sponsorUnresolved) {
		writeErrorReason(w, http.StatusForbidden, string(authz.ReasonServiceSponsorUnresolved), serviceSponsorUnresolvedMsg)
		return
	}
	var sponsorConflict *errServiceSponsorCapConflict
	if errors.As(err, &sponsorConflict) {
		writeErrorReason(w, http.StatusConflict, string(authz.ReasonServiceSponsorCapConflict), serviceSponsorCapConflictMsg)
		return
	}
	if errors.Is(err, errUserTypeUnknown) {
		// The SAME registered reason authz's own ReasonUserTypeUnknown names
		// (#656 slice 3) — this resolver failure is exactly that cause,
		// reached through the (bool, error) seam rather than authz.Deny.
		writeErrorReason(w, http.StatusForbidden, string(authz.ReasonUserTypeUnknown), userTypeUnknownMsg)
		return
	}
	slog.ErrorContext(r.Context(), "api: "+msg,
		slog.String("method", r.Method),
		slog.String("path", r.URL.Path),
		slog.Any("err", err),
	)
	// #656 slice 3: every OTHERWISE-unclassified 500 this package writes goes
	// through here, so this is the one place a generic wire reason can cover
	// all of them at once — never the driver text err carries (that stays in
	// the log line above), just a class a caller can at least branch on
	// ("something failed server-side") versus every classified reason above.
	writeErrorReason(w, http.StatusInternalServerError, reasonInternalError, msg)
}

// writeHostCapacityRefusal answers a hostcapacity refusal 503 with a
// Retry-After and logs its reason, reporting whether err was one. Like
// errOrgRevoked above it is not a fault, and every launcher's store-failure path
// already reaches writeServerError, so none needs a branch of its own.
func writeHostCapacityRefusal(w http.ResponseWriter, r *http.Request, err error) bool {
	var refused hostcapacity.ErrRefused
	if !errors.As(err, &refused) {
		return false
	}
	slog.WarnContext(r.Context(), "api: run launch refused: host capacity",
		slog.String("path", r.URL.Path), slog.String("reason", refused.Reason))
	w.Header().Set("Retry-After", "30")
	// error and reason keep the meaning existing clients read (the code, the measured limits);
	// message is the sentence a person is shown.
	writeJSON(w, http.StatusServiceUnavailable, map[string]string{
		"error": reasonHostCapacityRefused, "reason": refused.Reason,
		"message": "this host is too busy to start a run right now (" + refused.Reason + ") — retry in 30 seconds",
	})
	return true
}

// loggedMsg is writeServerError for the few 5xx sites that keep their own
// status code (a 503 from an unreachable runner): it logs err against msg and
// hands back msg alone, so the call site stays one line and its body stays
// free of driver text.
func loggedMsg(ctx context.Context, msg string, err error) string {
	slog.ErrorContext(ctx, "api: "+msg, slog.Any("err", err))
	return msg
}

// writeCapReached writes the quota refusal for a capped insert the store refused at its cap, the
// sentence the route's own pre-check gives, and reports whether err was one. The store's count is
// the one two writers that both passed the pre-check cannot both pass (store.WithAdmissionCap).
func writeCapReached(w http.ResponseWriter, err error) bool {
	switch {
	case errors.Is(err, store.ErrApprovalRunCap):
		writeErrorReason(w, http.StatusTooManyRequests, reasonInternalApprovalCapReached,
			"this run has raised too many approvals; no more will be accepted")
	case errors.Is(err, store.ErrApprovalMCPSandboxCap):
		writeErrorReason(w, http.StatusTooManyRequests, reasonMCPSandboxApprovalCap,
			"this MCP server has asked about too many hosts; no more will be accepted")
	case errors.Is(err, store.ErrAPITokenCap):
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonAPITokenCapReached,
			fmt.Sprintf("too many live API tokens (max %d) — revoke one first", apiTokenMaxPerPrincipal))
	case errors.Is(err, store.ErrSSHKeyCap):
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonSSHKeyCapReached,
			fmt.Sprintf("too many registered keys (max %d) — remove one first", sshMaxKeysPerPrincipal))
	default:
		return false
	}
	return true
}
