// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"net/http"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/secretstore"
)

type putSecretRequest struct {
	Value string `json:"value"`
	// ValidUntil is an optional advisory date (RFC 3339) after which the credential is no longer good at its
	// issuer. Only PUT /shared-secrets/{name} takes it; it is advice shown in the list and the setup status, and
	// the secret stays usable past it. A PUT without it clears any date the row held.
	ValidUntil *string `json:"valid_until"`
}

// secretValidUntilSharedOnly and secretValidUntilFormat are the refusals of a body's valid_until.
const (
	secretValidUntilSharedOnly = "The valid_until field is accepted only on PUT /shared-secrets/{name}"
	secretValidUntilFormat     = `The valid_until field must be an RFC 3339 time, for example "2027-03-01T00:00:00Z", or absent`
)

// putValidUntil is the advisory date a PUT body names, as a context for the Put. A body with none returns ctx
// unchanged, which clears the row's date. ok is false after a 400 was written.
func putValidUntil(ctx context.Context, w http.ResponseWriter, body putSecretRequest, scope string) (context.Context, bool) {
	if body.ValidUntil == nil {
		return ctx, true
	}
	if scope != secretScopeShared {
		writeErrorReason(w, http.StatusBadRequest, reasonSecretBodyInvalid, secretValidUntilSharedOnly)
		return ctx, false
	}
	at, err := time.Parse(time.RFC3339, *body.ValidUntil)
	if err != nil {
		writeErrorReason(w, http.StatusBadRequest, reasonSecretBodyInvalid, secretValidUntilFormat)
		return ctx, false
	}
	return secretstore.WithValidUntil(ctx, at.UTC()), true
}
