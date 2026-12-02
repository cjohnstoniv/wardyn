// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/distribution/reference"
	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/audit"
	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// A service identity's prewrapped_prefix (store.ServiceIdentity.PrewrappedPrefix) is the one registry namespace it
// may register prewrapped images under. The identity grant form is the image capability's own prefix form
// (imagePrefixGrant), with one more rule: the prefix names a repository namespace, never a whole registry.

// servicePrewrappedPrefixMsg is the 422 sentence for a prewrapped_prefix that is not such a prefix.
const servicePrewrappedPrefixMsg = `prewrapped_prefix must be "<registry host>/<path>/*": a lowercase registry host, at least one path segment, ` +
	`and one "*" as the whole last segment, with no tag, digest, whitespace, "." or ".." segment, at most 255 characters; "" removes it`

// servicePrewrappedPrefix reads a service identity's prewrapped_prefix as an image prefix grant (imagePrefixGrant)
// that names a repository namespace, never a whole registry: at least one path segment after the host. Nothing is
// trimmed or normalised; the value is compared as stored.
func servicePrewrappedPrefix(grant string) (string, bool) {
	prefix, ok := imagePrefixGrant(grant)
	return prefix, ok && grant == strings.TrimSpace(grant) && len(grant) <= 255 && strings.Contains(prefix, "/")
}

func servicePrewrappedPrefixOK(grant string) bool { _, ok := servicePrewrappedPrefix(grant); return ok }

// servicePrewrappedCovers: image is a canonical, digest-pinnable reference that reference.ParseNamed reads back byte
// for byte (so no percent-escape, upper-case path, implicit Docker Hub name or second ":" reaches a registry spelt
// otherwise than it was matched), whose repository is under prefix (imagePrefixCovers).
func servicePrewrappedCovers(prefix, image string) bool {
	named, err := reference.ParseNamed(image)
	return err == nil && named.String() == image && imagePrefixCovers(prefix, image)
}

// servicePrewrappedChecksMax is how many check attempts one service identity's registrations started may be not yet
// seen gone from the cluster at once: each is a NetworkPolicy and one pod per candidate architecture on this control
// plane's own cluster.
const servicePrewrappedChecksMax = 4

// servicePrewrappedRoute is the target of every refusal this door writes. A refused body is unvalidated caller text,
// so no part of it reaches an audit row: the row says which rule refused it (data.refusal) and, when the identity has
// one, its own prefix (data.prefix).
const servicePrewrappedRoute = "/api/v1/base-images"

// servicePrewrappedDoor sends a service identity's POST /base-images to handleServiceRegisterPrewrapped and every other
// caller, a member's and a delegated one's included, to next unchanged. It runs before requireSecurityOperator:
// handleCreateBaseImage and mayWriteBaseImageKind assume that gate refused everyone below the security tier, so a
// service must never reach them.
func (s *Server) servicePrewrappedDoor(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, _, ok := serviceIdentityFromContext(r.Context()); ok {
			s.handleServiceRegisterPrewrapped(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// servicePrewrappedReceipt is what a service identity's registration answers: the row's id, the image, whether this
// call created the row, and the check's status as served (checking, ready or refused). Nothing else of the row, so an
// image another principal registered discloses no name, registrant, attempt, reason or architectures. Posting the same
// image again is how a pipeline reads the status.
type servicePrewrappedReceipt struct {
	ID      uuid.UUID `json:"id"`
	Image   string    `json:"image"`
	Created bool      `json:"created"`
	Status  string    `json:"status"`
}

// refuseServicePrewrapped writes one of this door's refusals: target servicePrewrappedRoute, data.refusal one of
// no_prefix, kind, outside_prefix, changed or checks_busy, and data.prefix when the identity has a bound prefix.
func (s *Server) refuseServicePrewrapped(w http.ResponseWriter, r *http.Request, reason authz.Reason, refusal, prefix, sentence string) {
	d := authz.Deny(reason, servicePrewrappedRoute, sentence).With("refusal", refusal)
	if prefix != "" {
		d = d.With("prefix", prefix)
	}
	s.refuse(w, r, d)
}

// servicePrewrappedBody is the registration body: the fields of handleCreateBaseImage's, and no others.
type servicePrewrappedBody struct {
	Kind  string   `json:"kind"`
	Name  string   `json:"name"`
	Image string   `json:"image"`
	Steps []string `json:"steps,omitempty"`
}

// servicePrewrappedStores are the two stores the door needs, or false after the fail-closed 403 when either is missing.
func (s *Server) servicePrewrappedStores(w http.ResponseWriter, r *http.Request) (store.ServiceIdentityStore, store.ServicePrewrappedStore, bool) {
	ss, ok1 := s.cfg.Store.(store.ServiceIdentityStore)
	ps, ok2 := s.cfg.Store.(store.ServicePrewrappedStore)
	if !ok1 || !ok2 {
		s.refuse(w, r, authz.Deny(authz.ReasonServiceScope, servicePrewrappedRoute, serviceScopeRefusal))
		return nil, nil, false
	}
	return ss, ps, true
}

// servicePrewrappedRequest reads and checks the request against the identity's own prefix: the strict body, the
// bound prefix, the kind, no steps, and the image's canonical form under the prefix. It answers every refusal itself.
func (s *Server) servicePrewrappedRequest(w http.ResponseWriter, r *http.Request, ss store.ServiceIdentityStore, name string) (body servicePrewrappedBody, img string, si types.ServiceIdentity, ok bool) {
	if !decodeStrict(w, r, &body) {
		return body, "", si, false
	}
	img = strings.TrimSpace(body.Image) // no refusal below puts img or body.Name in an audit row
	si, err := ss.GetServiceIdentity(r.Context(), name)
	if err != nil {
		writeServerError(w, r, "read service identity", err)
		return body, img, si, false
	}
	prefix, granted := servicePrewrappedPrefix(si.PrewrappedPrefix)
	switch {
	case !granted:
		s.refuseServicePrewrapped(w, r, authz.ReasonServiceImagePrefix, "no_prefix", "",
			"This service identity may not register images: it has no prewrapped image prefix.")
	case body.Kind != types.BaseImageKindPrewrapped:
		s.refuseServicePrewrapped(w, r, authz.ReasonServiceImagePrefix, "kind", si.PrewrappedPrefix, "A service identity registers prewrapped images only.")
	case len(body.Steps) > 0:
		writeErrorReason(w, http.StatusBadRequest, reasonBaseImageWriteInvalid, "a prewrapped image runs as is: it takes no steps")
	case !servicePrewrappedCovers(prefix, img):
		s.refuseServicePrewrapped(w, r, authz.ReasonServiceImagePrefix, "outside_prefix", si.PrewrappedPrefix,
			fmt.Sprintf("This service identity registers a prewrapped image only by its full reference under %s/: registry host first, lowercase repository, pinned by digest.", prefix))
	default:
		return body, img, si, true
	}
	return body, img, si, false
}

// servicePrewrappedEntry is the row a registration would insert, validated as the security tier's registration is.
func (s *Server) servicePrewrappedEntry(w http.ResponseWriter, body servicePrewrappedBody, img string) (types.BaseImageEntry, bool) {
	entry := types.BaseImageEntry{
		ID: uuid.New(), Kind: body.Kind, Name: strings.TrimSpace(body.Name), Image: img,
		CreatedAt: s.cfg.Now().UTC(), UpdatedAt: s.cfg.Now().UTC(),
	}
	if entry.Name == "" {
		entry.Name = lastPathSegment(entry.Image, nil)
	}
	if msg := validateBaseImageWrite(entry); msg != "" {
		writeErrorReason(w, http.StatusBadRequest, reasonBaseImageWriteInvalid, msg)
		return entry, false
	}
	if !prewrappedPinned(img) {
		writeErrorReason(w, http.StatusBadRequest, reasonPrewrappedImageNotPinned,
			"a prewrapped image is registered by digest: <repository>[:tag]@sha256:<64 hex>")
		return entry, false
	}
	return entry, true
}

// servicePrewrappedChecker is the fenced substrate that checks the image and the namespace it checks in, or false
// after the 422 the security tier's registration answers.
func (s *Server) servicePrewrappedChecker(w http.ResponseWriter) (runner.FencedPrewrappedImageChecker, string, bool) {
	c, why := s.prewrappedChecker()
	var fenced runner.FencedPrewrappedImageChecker
	if c != nil {
		f, isFenced := c.(runner.FencedPrewrappedImageChecker)
		switch {
		case !isFenced || f.PrewrappedCheckNamespace() == "":
			why = "this substrate cannot clean up an image check"
		default:
			fenced = f
		}
	}
	if fenced == nil {
		writeErrorReason(w, http.StatusUnprocessableEntity, reasonPrewrappedCheckUnavailable,
			"a prewrapped image is checked on this control plane's own Kubernetes cluster, and it cannot check one: "+why)
		return nil, "", false
	}
	return fenced, fenced.PrewrappedCheckNamespace(), true
}

// servicePrewrappedWriteRow is the new row's base_image.write, stamped as every API-written row is and prepared by the
// serving chain, so it can be appended on the registration's own transaction. An error means nothing was prepared.
func (s *Server) servicePrewrappedWriteRow(r *http.Request, entry types.BaseImageEntry, prefix string) (types.AuditEvent, error) {
	ctx := r.Context()
	ev := s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r), "base_image.write", entry.ID.String(), "success", mustJSON(map[string]any{
		"kind": entry.Kind, "image": entry.Image, "steps": 0, "prefix": prefix,
		"token_id": apiTokenIDFromContext(ctx).String(), "created": true, "attempt": entry.Check.Attempt.String(),
	}))
	ev.SourceIP = r.RemoteAddr
	if s.cfg.RunnerAuditPrepare == nil {
		return ev, errors.New("no audit preparation is configured")
	}
	ev = s.stampAuditEvent(ctx, ev)
	ev.Data = audit.StampDryRun(ctx, ev.Data)
	return s.cfg.RunnerAuditPrepare(ctx, ev)
}

// servicePrewrappedRegisterErr answers a registration the store refused.
func (s *Server) servicePrewrappedRegisterErr(w http.ResponseWriter, r *http.Request, prefix string, err error) {
	switch {
	case errors.Is(err, store.ErrServiceIdentityInactive), errors.Is(err, store.ErrNotFound):
		s.refuseServicePrewrapped(w, r, authz.ReasonServiceImagePrefix, "changed", prefix,
			"This service identity's prefix, sponsor or state changed during the request; nothing was registered.")
	case errors.Is(err, store.ErrPrewrappedChecksBusy):
		w.Header().Set("Retry-After", "60")
		s.refuseServicePrewrapped(w, r, authz.ReasonServiceImageChecksBusy, "checks_busy", prefix,
			fmt.Sprintf("This service identity already has %d image checks that may still be running. Retry after one finishes.", servicePrewrappedChecksMax))
	default:
		writeServerError(w, r, "register prewrapped image", err)
	}
}

// handleServiceRegisterPrewrapped registers a prewrapped image for a service identity under its own prefix: the row, its
// audit row and its check's work row commit together, and only then does the check start. An identity hit writes
// nothing and answers the existing row's receipt.
//
//	POST /api/v1/base-images (a service identity's token)
func (s *Server) handleServiceRegisterPrewrapped(w http.ResponseWriter, r *http.Request) {
	name, since, admitted := serviceAdmittedFromContext(r.Context())
	ss, ps, stores := s.servicePrewrappedStores(w, r)
	if !stores {
		return
	}
	if !admitted {
		s.refuse(w, r, authz.Deny(authz.ReasonServiceScope, servicePrewrappedRoute, serviceScopeRefusal))
		return
	}
	body, img, si, ok := s.servicePrewrappedRequest(w, r, ss, name)
	if !ok {
		return
	}
	entry, ok := s.servicePrewrappedEntry(w, body, img)
	if !ok {
		return
	}
	checker, ns, ok := s.servicePrewrappedChecker(w)
	if !ok {
		return
	}
	entry.Check = &types.BaseImageCheck{Attempt: uuid.New()}
	ev, err := s.servicePrewrappedWriteRow(r, entry, si.PrewrappedPrefix)
	if err != nil {
		slog.ErrorContext(r.Context(), "wardynd: a service registration's audit row could not be prepared", slog.Any("err", err))
		writeErrorReason(w, http.StatusServiceUnavailable, reasonAuditUnavailable,
			"This registration's audit row could not be prepared, so nothing was registered. Try again.")
		return
	}
	authority := store.ServicePrewrappedAuthority{Name: name, Since: since, Prefix: si.PrewrappedPrefix}
	created, err := ps.RegisterServicePrewrappedImage(r.Context(), store.ServicePrewrappedRegistration{
		ServicePrewrappedAuthority: authority, MaxChecking: servicePrewrappedChecksMax, Entry: entry, Namespace: ns, Audit: &ev})
	if err != nil {
		s.servicePrewrappedRegisterErr(w, r, si.PrewrappedPrefix, err)
		return
	}
	isNew := created.ID == entry.ID
	status := http.StatusOK
	if isNew {
		s.startServicePrewrappedCheck(r, checker, created, authority, ns)
		status = http.StatusCreated
	} else {
		s.recordAudit(r.Context(), s.servicePrewrappedHitRow(r, created, si.PrewrappedPrefix))
	}
	receipt := servicePrewrappedReceipt{ID: created.ID, Image: created.Image, Created: isNew}
	if v := prewrappedView(created, s.cfg.Now()); v.Check != nil {
		receipt.Status = v.Check.Status
	}
	writeJSON(w, status, receipt)
}

// servicePrewrappedHitRow is the best-effort base_image.write of an identity hit: nothing was written or started.
func (s *Server) servicePrewrappedHitRow(r *http.Request, existing types.BaseImageEntry, prefix string) types.AuditEvent {
	ev := s.auditEvent(nil, actorTypeFromRequest(r), principalFromRequest(r), "base_image.write", existing.ID.String(), "success", mustJSON(map[string]any{
		"kind": existing.Kind, "image": existing.Image, "steps": 0, "prefix": prefix,
		"token_id": apiTokenIDFromContext(r.Context()).String(), "created": false,
	}))
	ev.SourceIP = r.RemoteAddr
	return ev
}
