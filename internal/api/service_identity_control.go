// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"errors"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/cjohnstoniv/wardyn/internal/authz"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// An identity controller is a service identity created with controller: true. Its tokens (controllerTokenPrefix)
// reach GET /me and the PATCH and DELETE of /service-identities/{name} and nothing else (controllerAllowed), and those
// two only through identityControlDoor, which gives them a narrower handler than the security tier's: a PATCH may
// carry suspended and no other field, an identity controller is never a target, and a resume undoes only a
// suspension the same controller made.

// identityControlScope is the data.scope of the audit rows an identity controller's writes produce.
const identityControlScope = "identity_control"

// identityControlDoor sends an identity controller's PATCH or DELETE of a service identity to
// handleControlServiceIdentity and every other caller to next unchanged. It runs before requireSecurityOperator, the
// way servicePrewrappedDoor does: the handlers behind that gate assume it refused everyone below the security tier,
// so a service must never reach them.
func (s *Server) identityControlDoor(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if serviceControllerFromContext(r.Context()) {
			s.handleControlServiceIdentity(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// serviceControlReceipt is what an identity controller's suspend, resume and retire answer: the identity's name and
// state, and when it was suspended and retired. Never the full record.
type serviceControlReceipt struct {
	Name        string                     `json:"name"`
	State       types.ServiceIdentityState `json:"state"`
	SuspendedAt *time.Time                 `json:"suspended_at,omitempty"`
	RetiredAt   *time.Time                 `json:"retired_at,omitempty"`
}

// writeServiceIdentityAnswer answers 200 with si, or with its receipt when an identity controller made the call.
func writeServiceIdentityAnswer(w http.ResponseWriter, si types.ServiceIdentity, control bool) {
	if !control {
		writeJSON(w, http.StatusOK, si)
		return
	}
	writeJSON(w, http.StatusOK, serviceControlReceipt{Name: si.Name, State: si.BaseState(), SuspendedAt: si.SuspendedAt, RetiredAt: si.RetiredAt})
}

// refuseControlTarget refuses a suspend, resume or retire of target, an identity controller.
func (s *Server) refuseControlTarget(w http.ResponseWriter, r *http.Request, target string) {
	s.refuse(w, r, authz.Deny(authz.ReasonIdentityControlTarget, r.URL.Path,
		"An identity controller cannot suspend, resume or retire an identity controller").With("target", target))
}

// controlTargetRefused reads the target name and answers, reporting true, when it is missing (404), unreadable (500) or an
// identity controller (403 identity_control_target). The flag never changes, so the answer cannot go stale.
func (s *Server) controlTargetRefused(w http.ResponseWriter, r *http.Request, ss store.ServiceIdentityStore, name string) bool {
	si, err := ss.GetServiceIdentity(r.Context(), name)
	switch {
	case notFoundIf(w, err, "service identity", reasonServiceIdentityNotFound):
	case err != nil:
		writeServerError(w, r, "read service identity", err)
	case si.Controller:
		s.refuseControlTarget(w, r, name)
	default:
		return false
	}
	return true
}

// writeControlError answers an identity controller's store refusal and reports whether it wrote one: an identity
// controller as the target, a suspension the caller did not make, and a caller that is itself no longer usable, which
// is the unknown-token answer.
func (s *Server) writeControlError(w http.ResponseWriter, r *http.Request, target string, err error) bool {
	switch {
	case err == nil:
		return false
	case errors.Is(err, store.ErrServiceIdentityControlTarget):
		s.refuseControlTarget(w, r, target)
	case errors.Is(err, store.ErrServiceSuspensionNotOwn):
		s.refuse(w, r, authz.Deny(authz.ReasonIdentityControlResume, r.URL.Path,
			"An identity controller can resume only a suspension it made").With("target", target))
	case errors.Is(err, store.ErrIdentityDeactivated):
		writeErrorReason(w, http.StatusUnauthorized, reasonTokenRevokedOrUnknown, tokenRevokedOrUnknownMsg)
	default:
		return false
	}
	return true
}

// handleControlServiceIdentity serves an identity controller's PATCH and DELETE of /service-identities/{name}.
func (s *Server) handleControlServiceIdentity(w http.ResponseWriter, r *http.Request) {
	ss, ok := s.serviceStoreOr409(w)
	if !ok {
		return
	}
	self, since, ok := serviceAdmittedFromContext(r.Context())
	if !ok {
		s.refuse(w, r, authz.Deny(authz.ReasonServiceScope, r.URL.Path, serviceScopeRefusal))
		return
	}
	name := chi.URLParam(r, "name")
	if name == self {
		s.refuseControlTarget(w, r, name)
		return
	}
	// The controller's own row is read FOR SHARE by the store write, before the target's row is locked.
	r = r.WithContext(store.WithActingController(r.Context(), self, since))
	if sponsor, sponsorSince, ok := serviceSponsorshipFromContext(r.Context()); ok {
		r = r.WithContext(store.WithActingControllerSponsorship(r.Context(), sponsor, sponsorSince))
	}
	if r.Method == http.MethodDelete {
		if s.controlTargetRefused(w, r, ss, name) {
			return
		}
		s.retireServiceIdentity(w, r, ss, name, true)
		return
	}
	var req updateServiceIdentityRequest
	present, msg := decodeStrictKeys(w, r, &req)
	if present == nil {
		if msg != "" {
			writeErrorReason(w, http.StatusBadRequest, reasonInvalidRequestBody, msg)
		}
		return
	}
	// The first of these the body names, whatever its value, is refused. A new field of the SDK's PATCH body must
	// fail TestControlPatchFieldsPinned until it is named here.
	for _, field := range []string{"sponsor", "sponsor_cap", "prewrapped_prefix", "description"} {
		if present[field] {
			s.refuse(w, r, authz.Deny(authz.ReasonIdentityControlField, r.URL.Path, "An identity controller may change only suspended").With("field", field))
			return
		}
	}
	if req.Suspended == nil {
		writeErrorReason(w, http.StatusBadRequest, reasonServiceIdentityPatchEmpty, "name suspended: an identity controller may change nothing else")
		return
	}
	// The target is read and a controller refused here, before the store's own check, which stays as the backstop.
	if s.controlTargetRefused(w, r, ss, name) {
		return
	}
	// A fresh request, so no field the door did not name reaches the core.
	s.applyServiceIdentityUpdate(w, r, ss, updateServiceIdentityRequest{Suspended: req.Suspended}, govDirect, true)
}
