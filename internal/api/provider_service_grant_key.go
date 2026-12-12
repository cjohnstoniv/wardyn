// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// The key route of a provider's service grant: it generates the key wardynd signs a private_key_jwt grant's token
// requests with, current or staged beside the current one. Promote, discard and delete are the secret routes.

import (
	"errors"
	"net/http"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/cjohnstoniv/wardyn/internal/clientassertion"
	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// serviceGrantKeyDefaultValidity is a key certificate's life when the body names no end date.
const serviceGrantKeyDefaultValidity = 365 * 24 * time.Hour

const (
	mpServiceGrantKeyInvalid  = "The alg must be RS256 or PS256, and valid_until between one day and three years from now"
	mpServiceGrantWantsSecret = "This provider's service grant authenticates with a client secret; set client_auth to private_key_jwt on the provider first"
	mpServiceGrantWantsKey    = "This provider's service grant authenticates with a key; generate one with POST /model-providers/{id}/service-grant/key"
	mpServiceGrantKeyMissing  = "This provider has no key stored for its present token URL, client id and gateway address, so there is nothing to stage beside; generate one without stage first"
)

// postServiceGrantKeyRequest is the key route's body: the destination the writer saw, the algorithm, and the end
// date of the key's certificate (one year ahead when left out). Stage stores the key beside the current one.
type postServiceGrantKeyRequest struct {
	TokenURL   string     `json:"token_url"`
	ClientID   string     `json:"client_id"`
	BaseURL    string     `json:"base_url"`
	Alg        string     `json:"alg"`
	Stage      bool       `json:"stage,omitempty"`
	ValidUntil *time.Time `json:"valid_until,omitempty"`
}

// handlePostServiceGrantKey generates a key and a self-signed certificate for a private_key_jwt grant and answers
// 201 with the key's public half. The private key is stored in the grant's record and never leaves it.
//
//	POST /api/v1/model-providers/{id}/service-grant/key
func (s *Server) handlePostServiceGrantKey(w http.ResponseWriter, r *http.Request) {
	var body postServiceGrantKeyRequest
	if !decodeStrict(w, r, &body) {
		return
	}
	now := s.cfg.Now().UTC()
	notAfter := now.Add(serviceGrantKeyDefaultValidity)
	if body.ValidUntil != nil {
		notAfter = body.ValidUntil.UTC()
	}
	if !clientassertion.ValidAlg(body.Alg) || notAfter.Before(now.Add(clientassertion.MinValidity)) ||
		notAfter.After(now.Add(clientassertion.MaxValidity)) {
		writeErrorReason(w, http.StatusBadRequest, reasonServiceGrantKeyInvalid, mpServiceGrantKeyInvalid)
		return
	}
	id := chi.URLParam(r, "id")
	// RSA-3072 generation takes about a second, so it runs before the document lock is taken.
	key, err := clientassertion.Generate(body.Alg, "Wardyn service grant "+id, now, notAfter)
	if err != nil {
		writeServerError(w, r, "generate the service grant key", err)
		return
	}
	r, unlock, ok := s.lockDoor(w, r, db.SiteConfigLockClass)
	if !ok {
		return
	}
	defer unlock()
	ctx := r.Context()
	if s.serviceGrantKeyPeerRefusal(ctx).write(w) {
		return
	}
	p, doc, ok := s.serviceGrantRouteRow(w, r, id, true)
	if !ok {
		return
	}
	g := p.OIDC.ServiceGrant
	op := serviceGrantSecretOpWrite
	if body.Stage {
		op = serviceGrantSecretOpStage
	}
	_, pending := doc.Cleanups[p.UID]
	switch {
	case body.TokenURL != g.TokenURL || body.ClientID != g.ClientID || body.BaseURL != p.BaseURL:
		s.auditServiceGrantSecret(ctx, r, "model_provider.service_grant.secret_write", p, "failure",
			map[string]any{"operation": op, "credential": serviceGrantCredentialKey, "reason": reasonServiceGrantDestinationChanged,
				"body_token_host": gatewayHost(body.TokenURL), "token_host": gatewayHost(g.TokenURL),
				"body_base_host": gatewayHost(body.BaseURL), "base_host": gatewayHost(p.BaseURL)})
		writeErrorReason(w, http.StatusConflict, reasonServiceGrantDestinationChanged, mpServiceGrantDestination)
		return
	case pending:
		writeErrorReason(w, http.StatusConflict, reasonServiceGrantCleanupPending, serviceGrantCleanupPendingMsg(p.ID))
		return
	case g.ClientAuth != types.ServiceGrantClientAuthPrivateKeyJWT:
		writeErrorReason(w, http.StatusConflict, reasonServiceGrantClientAuthMismatch, mpServiceGrantWantsSecret)
		return
	}
	public := store.ServiceGrantKeyMeta{KeyID: key.KeyID, Alg: key.Alg, X5TS256: key.X5TS256, CertificatePEM: key.CertificatePEM}
	keyNotAfter := key.NotAfter.UTC()
	meta := store.ServiceGrantSecretMeta{ValidUntil: &keyNotAfter, Key: &public}
	stagedDropped := false
	name := serviceGrantSecretName(p.UID)
	if body.Stage {
		err = s.editServiceGrantRecord(ctx, name, func(rec serviceGrantRecord) (serviceGrantRecord, error) {
			if !rec.isKey() || !rec.destinationMatches(p) {
				return rec, errServiceGrantNoRecord
			}
			rec.StagedPrivateKey, rec.StagedCertificatePEM, rec.StagedKeyID = key.PrivatePEM, key.CertificatePEM, key.KeyID
			rec.StagedAlg, rec.StagedX5TS256 = key.Alg, key.X5TS256
			return rec, nil
		})
		switch {
		case errors.Is(err, errServiceGrantNoRecord):
			writeErrorReason(w, http.StatusConflict, reasonServiceGrantSecretMissing, mpServiceGrantKeyMissing)
			return
		case err != nil:
			writeServerError(w, r, "stage the service grant key", err)
			return
		}
		cur := doc.SecretMeta[p.UID]
		staged := s.cfg.Now().UTC()
		meta = store.ServiceGrantSecretMeta{ValidUntil: cur.ValidUntil, Key: cur.Key,
			StagedAt: &staged, StagedValidUntil: &keyNotAfter, StagedKey: &public}
	} else {
		rec := serviceGrantRecord{V: 2, TokenURL: g.TokenURL, ClientID: g.ClientID, BaseURL: p.BaseURL, PrivateKey: key.PrivatePEM,
			CertificatePEM: key.CertificatePEM, KeyID: key.KeyID, Alg: key.Alg, X5TS256: key.X5TS256}
		if err := s.putServiceGrantRecord(ctx, name, rec); err != nil {
			writeServerError(w, r, "store the service grant key", err)
			return
		}
		s.dropServiceGrantCache(p.UID)
		// The record is written whole, so a staged key or secret it held is gone, and so are the replaced dates.
		stagedDropped = doc.SecretMeta[p.UID].StagedAt != nil
	}
	more := serviceGrantKeyWriteAudit(key.KeyID, key.Alg, key.X5TS256, keyNotAfter)
	s.finishServiceGrantSecretWrite(w, r, p, meta, op, nil, stagedDropped, more, serviceGrantKeyView(&public, s.cfg.Now().UTC()))
}

// serviceGrantKeyWriteAudit is the fields the key route adds to its secret_write row: serviceGrantKeyAudit's, and the
// new key's algorithm, certificate thumbprint and end date. keyID is never empty here: the route generated the key.
func serviceGrantKeyWriteAudit(keyID, alg, x5tS256 string, notAfter time.Time) map[string]any {
	more := serviceGrantKeyAudit(keyID)
	more["alg"], more["x5t_s256"], more["key_not_after"] = alg, x5tS256, notAfter.Format(time.RFC3339)
	return more
}

// serviceGrantCredentialKey is the secret_write row's credential value for a key operation. A row with no credential
// is a client secret's.
const serviceGrantCredentialKey = "private_key"

// serviceGrantKeyAudit is the fields a key operation adds to its secret_write row: the credential kind and the
// key's id, never the key. An empty id is a client secret's operation, which adds nothing.
func serviceGrantKeyAudit(keyID string) map[string]any {
	if keyID == "" {
		return nil
	}
	return map[string]any{"credential": serviceGrantCredentialKey, "key_id": keyID}
}

// withServiceGrantFields is base with more merged in.
func withServiceGrantFields(base, more map[string]any) map[string]any {
	for k, v := range more {
		base[k] = v
	}
	return base
}

// settledServiceGrantKeyMeta sets next's key and end date from rec, the key record being settled, and returns the
// id of the staged key the settlement promotes or discards. A promotion takes the staged key's public half and the end of its
// certificate; a discard keeps the current key's. A certificate that does not parse is an error and changes nothing.
func settledServiceGrantKeyMeta(rec serviceGrantRecord, promote bool, next *store.ServiceGrantSecretMeta) (string, error) {
	pub := store.ServiceGrantKeyMeta{KeyID: rec.KeyID, Alg: rec.Alg, X5TS256: rec.X5TS256, CertificatePEM: rec.CertificatePEM}
	if promote {
		pub = store.ServiceGrantKeyMeta{KeyID: rec.StagedKeyID, Alg: rec.StagedAlg, X5TS256: rec.StagedX5TS256, CertificatePEM: rec.StagedCertificatePEM}
	}
	cert, err := clientassertion.ParseCertificate(pub.CertificatePEM)
	if err != nil {
		return "", err
	}
	notAfter := cert.NotAfter.UTC()
	next.Key, next.ValidUntil = &pub, &notAfter
	// The key the row names is the one that changed: the one promoted, or the staged one a discard drops.
	return rec.StagedKeyID, nil
}
