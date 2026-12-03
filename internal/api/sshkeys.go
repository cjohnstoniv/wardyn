// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Self-service SSH key management: GET/POST/DELETE /api/v1/me/ssh-keys[/{fingerprint}].
// This is the REST counterpart to the SSH gateway: the gateway that
// AUTHENTICATES against these rows lives in sshgateway.go. Any authenticated
// human manages their OWN keys
// (scoped by principal, both at the store and here) — this is deliberately
// NOT operator-gated, unlike secret/policy/workspace writes: an SSH key is a
// personal credential binding, not deployment configuration.
package api

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"

	"github.com/go-chi/chi/v5"
	"golang.org/x/crypto/ssh"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// sshMaxKeysPerPrincipal bounds how many keys one human may register — a
// small, generous cap against an accidental (or scripted) unbounded-add loop;
// remove an old key first past this.
const sshMaxKeysPerPrincipal = 20

// addSSHKeyRequest is the POST /api/v1/me/ssh-keys body.
type addSSHKeyRequest struct {
	Name      string `json:"name"`
	PublicKey string `json:"public_key"`
}

// handleListSSHKeys is GET /api/v1/me/ssh-keys: the caller's own registered
// keys, paginated by ?limit=&offset= (see parseListPage). There is no
// admin/operator view of another principal's keys.
func (s *Server) handleListSSHKeys(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	principal := principalFromRequest(r)
	page, ok := parseListPage(w, r, defaultListLimit)
	if !ok {
		return
	}
	// SSHKeysByPrincipalPager, not the plain Pager: the query is already
	// scoped WHERE principal=$1 (ListSSHKeysByPrincipal), so an absent
	// implementation falls back safely to the full fetch + in-Go window.
	var pageFn func(store.Page) ([]types.SSHPublicKey, error)
	if pg, ok := s.cfg.Store.(store.SSHKeysByPrincipalPager); ok {
		pageFn = func(p store.Page) ([]types.SSHPublicKey, error) {
			return pg.ListSSHKeysByPrincipalPage(ctx, principal, p)
		}
	}
	servePage(w, r, page, pageFn, func() ([]types.SSHPublicKey, error) {
		return s.cfg.Store.ListSSHKeysByPrincipal(ctx, principal)
	})
}

// sshKeyFeatureRefusal is the 403 body when the ssh_key feature is not
// available to the caller. The console's Your SSH keys pane shows the same
// sentence (ui/src/app/lib/permissions-copy.ts DENIED.SSH_KEY_FEATURE), byte
// for byte.
const sshKeyFeatureRefusal = "SSH keys aren't available to you. Ask your admin."
const sshTicketFeatureRefusal = "SSH tickets aren't available to you. Ask your admin."

// handleAddSSHKey is POST /api/v1/me/ssh-keys: register a public key against
// the caller's own principal. This endpoint is the gateway's ENTIRE trust
// root (sshgateway.go's PublicKeyCallback authenticates against nothing else),
// so validation here fails closed: unparseable input, private-key material,
// and more-than-one-key input are all refused (422), never stored.
func (s *Server) handleAddSSHKey(w http.ResponseWriter, r *http.Request) {
	// A body held across session revocation must not create a newer credential.
	authorizedAt := s.cfg.Now().UTC()
	if s.refuseDelegated(w, r) {
		return
	}
	// May this person add a key at all (capFeature). Before the body is read,
	// so a refused caller learns nothing about their key's validity. Member
	// mode is not refused here — it CLAMPS the stored role below, same as any
	// other caller who clears this gate.
	if s.denyUserCapability(w, r, capFeature, featureSSHKey, "me.ssh_keys", sshKeyFeatureRefusal) {
		return
	}
	var req addSSHKeyRequest
	if !decodeStrict(w, r, &req) {
		return
	}
	pk, comment, msg := parseSSHAuthorizedKeyLine(req.PublicKey)
	if msg != "" {
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonSSHKeyInvalid, msg)
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = comment
	}
	principal := principalFromRequest(r)
	if principal == adminTokenPrincipal && s.cfg.OIDC != nil {
		// A key registered under the non-human admin-token principal can NEVER
		// authorize an SSO human's run: sshAuth's owner-only gate compares
		// run.CreatedBy (the OIDC sub) against the key's stored Principal, and
		// "admin-token" matches no run a human ever creates. With SSO
		// configured, only a signed-in human's own POST — which
		// principalFromRequest resolves to their OIDC sub — can register a
		// key that will ever work. Reject before writing one that would sit
		// dead in the store forever (docs/SSH.md's admin-token/CI-only note).
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonSSHKeyRequiresHuman,
			"a key registered with the admin token can never authorize an SSO-signed-in human's run — sign in to the console and add the key in Settings instead")
		return
	}

	existing, err := s.cfg.Store.ListSSHKeysByPrincipal(r.Context(), principal)
	if err != nil {
		writeServerError(w, r, "list ssh keys", err)
		return
	}
	if len(existing) >= sshMaxKeysPerPrincipal {
		writeCapReached(w, store.ErrSSHKeyCap)
		return
	}

	// The key's role is stamped HERE, from the registering session's own role,
	// exactly the way handleAttachTicket stamps a ticket at mint time: SSH
	// carries no session cookie, so the gateway has no live requireOperator to
	// consult at connect time and this stamp is its ONLY role source at
	// registration (migration 0043). Ceiling, documented in docs/SSH.md
	// §Bounds: BOUNDED-STALE, not live — a demotion reaches this key only at
	// its owner's next OIDC login (oidc.Config.OnLogin re-stamps role AND
	// role_checked_at for every key the principal owns) or once
	// role_checked_at exceeds WARDYN_SSH_ROLE_TTL (migration 0046), whichever
	// comes first — never instantly, and never without one of those two.
	//
	// Deliberately isOperator, and a security admin's key stamps member. This
	// field means exactly "reaches an operator-owned run its holder does not own"
	// (sshgateway.go's == oidc.RoleAdmin check, and since #1476 only a run with
	// no personal owner), not the registering session's tier — the asymmetry the three-tier model exists to express
	// (internal/auth/oidc's RoleSecurityAdmin). A ladder here would put an
	// interactive shell in every developer's sandbox.
	//
	// A key registered in the user view (member mode) is CAPPED (migration
	// 0070): the mode's clamp already makes isOperator false, and the cap keeps
	// it that way. OnLogin re-stamps every key from the human's REAL role, so
	// without the cap this key would come back admin at the next sign-in and
	// outlive the view that made it. A key registered with a CLI sign-in's access token is capped too: that token
	// publishes the user role whatever the person's role (apitokens.go), so without the cap the person's next
	// sign-in would raise the key past the credential that made it.
	capped := oidc.MemberModeFromContext(r.Context()) || credentialCapsRole(r.Context())
	role := oidc.RoleUser
	if s.isOperator(r.Context()) && !capped {
		role = oidc.RoleAdmin
	}
	// The admission stamp also closes an INSERT that races this last check:
	// SSH auth and new channels compare it against the same session cutoff.
	issue, err := s.mintIssue(r.Context(), principal, authorizedAt)
	if err != nil {
		writeServerError(w, r, "add ssh key", err)
		return
	}
	if s.cfg.SessionRevocations != nil {
		revoked, err := s.admittedRevoked(r.Context(), principal, authorizedAt)
		if err != nil {
			writeServerError(w, r, "add ssh key", err)
			return
		}
		if revoked {
			writeErrorReason(w, http.StatusForbidden, reasonSSHKeyRevokedSession, "sign in again before registering an SSH key")
			return
		}
	}

	k := types.SSHPublicKey{
		// FingerprintSHA256 + MarshalAuthorizedKey are both computed from the
		// PARSED key, never echoing the caller's raw bytes back into storage —
		// whitespace/options noise in the pasted line canonicalizes away.
		Fingerprint:   ssh.FingerprintSHA256(pk),
		Principal:     principal,
		Name:          name,
		PublicKey:     strings.TrimSuffix(string(ssh.MarshalAuthorizedKey(pk)), "\n"),
		Role:          role,
		RoleCheckedAt: &authorizedAt,
		Capped:        capped,
		CreatedAt:     authorizedAt,
		RevSeq:        issue.Seq,
	}
	// The insert counts the owner's keys again under the owner's cap lock.
	added, err := s.cfg.Store.AddSSHKey(store.WithAdmissionCap(guardOwner(r.Context(), principal), sshMaxKeysPerPrincipal), k)
	if errors.Is(err, store.ErrConflict) {
		// Generic on purpose: the fingerprint PK is GLOBAL (correct — a key
		// must map to exactly one principal), so this 409 can legitimately
		// mean "you already added it" OR "someone else holds it". Naming
		// "already registered" would confirm the SECOND case to a caller who
		// does not own it — key-squatting reconnaissance. See docs/SSH.md's
		// remediation section and THREAT-MODEL.md's residual for the
		// operator-side fix (there is no self-service one by design).
		writeErrorReason(w, http.StatusConflict, reasonSSHKeyRegistrationRefused, "unable to register this key")
		return
	}
	if err != nil {
		writeServerError(w, r, "add ssh key", err)
		return
	}
	// capped is a marker, present only on a capped key, so every row a key
	// registered outside the user view writes stays byte-identical.
	datum := map[string]any{"name": added.Name}
	if added.Capped {
		datum["capped"] = true
	}
	s.recordAudit(r.Context(), s.auditEvent(nil, actorTypeFromRequest(r), principal,
		"ssh_key.add", added.Fingerprint, "success", mustJSON(datum)))
	writeJSON(w, http.StatusCreated, added)
}

// credentialCapsRole reports whether the request's credential holds its caller below their own role for good: a
// CLI sign-in's access token, which publishes the user role whatever the person's role. A key it registers is
// capped, as one registered in the user view is.
func credentialCapsRole(ctx context.Context) bool {
	kind, _ := ctx.Value(apiTokenKindCtxKey{}).(string)
	return kind == types.APITokenKindCLIAccess
}

// handleDeleteSSHKey is DELETE /api/v1/me/ssh-keys/{fingerprint}: remove one
// of the caller's own keys. Store.DeleteSSHKey scopes the DELETE to principal,
// so a fingerprint registered by someone else 404s exactly like one that
// never existed — no existence leak across principals.
//
// The fingerprint is ssh.FingerprintSHA256's raw-base64 form, which routinely
// contains '/' — a caller MUST percent-encode it as one path segment
// (encodeURIComponent client-side), and chi correspondingly prefers
// r.URL.RawPath for route MATCHING (so an encoded '/' is never mistaken for
// an extra path segment) but returns the URLParam value RAW, still encoded —
// unescape it here, or a legitimately-encoded fingerprint never matches the
// stored (decoded) one. PathUnescape, not QueryUnescape: this is a path
// segment, where a literal '+' must stay '+', never become a space.
func (s *Server) handleDeleteSSHKey(w http.ResponseWriter, r *http.Request) {
	fp, err := url.PathUnescape(chi.URLParam(r, "fingerprint"))
	if err != nil {
		writeErrorReason(w, http.StatusBadRequest, reasonSSHKeyFingerprintInvalidEncoding, "invalid fingerprint encoding")
		return
	}
	principal := principalFromRequest(r)
	err = s.cfg.Store.DeleteSSHKey(r.Context(), fp, principal)
	if notFoundIf(w, err, "ssh key", reasonSSHKeyNotFoundEntity) {
		return
	}
	if err != nil {
		writeServerError(w, r, "delete ssh key", err)
		return
	}
	s.recordAudit(r.Context(), s.auditEvent(nil, actorTypeFromRequest(r), principal,
		"ssh_key.delete", fp, "success", nil))
	w.WriteHeader(http.StatusNoContent)
}

// parseSSHAuthorizedKeyLine validates raw as ONE SSH public key (an
// authorized_keys line) and returns the parsed key plus its trailing comment,
// or a non-empty, caller-facing msg naming why it was refused. Private-key
// material gets a specific, actionable message rather than the generic parse
// error; trailing content after the one key (a second pasted key, stray text)
// is refused too — this validates the gateway's entire trust root, so a
// caller must be unambiguous about which single key they mean.
func parseSSHAuthorizedKeyLine(raw string) (pk ssh.PublicKey, comment, msg string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, "", "public_key is required"
	}
	if strings.Contains(trimmed, "PRIVATE KEY") || strings.Contains(trimmed, "PuTTY-User-Key-File") {
		return nil, "", "this looks like a PRIVATE key — paste your PUBLIC key instead (e.g. the contents of ~/.ssh/id_ed25519.pub)"
	}
	parsed, cmt, _, rest, err := ssh.ParseAuthorizedKey([]byte(trimmed))
	if err != nil {
		return nil, "", "not a valid SSH public key: " + err.Error()
	}
	if len(bytes.TrimSpace(rest)) > 0 {
		return nil, "", "paste exactly one public key line"
	}
	return parsed, cmt, ""
}
