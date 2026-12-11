// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// serviceGrantKeyFloor is the first release that signs a private_key_jwt grant's client assertion. A server of an
// earlier release cannot read a key record, so a mint on it sends nothing (unbound); its provider writes are
// refused while a carried key grant fails its validation; it drops the grant's assertion audience and typ when it
// saves any other setting; and its secret write replaces the key with a client secret it then sends with a Basic
// header. None of that can be changed on the older server, so writing a key grant, or changing its method,
// audience or typ, waits until none is connected.
const serviceGrantKeyFloor = "0.12.0-rc.1"

// serviceGrantKeyPeerRefusal refuses a service grant key or private_key_jwt write while a database session may be a
// replica of an earlier release, and while the sessions cannot be read. It sees only the replicas connected at
// that moment, as apiRunsPeerRefusal does. A nil result means the write may go on.
func (s *Server) serviceGrantKeyPeerRefusal(ctx context.Context) *serviceGrantRefusal {
	var (
		sessions []store.DBClientSession
		err      = errors.New("the store cannot list database sessions")
	)
	if rd, ok := s.cfg.Store.(store.DBClientSessionReader); ok {
		sessions, err = rd.DBClientSessions(ctx)
	}
	if err != nil {
		slog.WarnContext(ctx, "api: service grant key write refused: the database sessions could not be read", slog.Any("err", err))
		return &serviceGrantRefusal{http.StatusServiceUnavailable, reasonServiceGrantKeyPeersUnreadable,
			"No service grant key or private_key_jwt setting is written while the releases of the other servers cannot be read; try again"}
	}
	if detail, stale := stalePeerBelow(sessions, serviceGrantKeyFloor); stale {
		slog.WarnContext(ctx, "api: service grant key write refused: "+detail+": a release before "+serviceGrantKeyFloor+
			" cannot read a key record. Finish the upgrade, or close a session that is not a replica")
		return &serviceGrantRefusal{http.StatusServiceUnavailable, reasonServiceGrantKeyPeerTooOld,
			"An older or unidentified server is connected to the database, so no service grant key or private_key_jwt setting is written; finish the upgrade and retry"}
	}
	return nil
}

// addsServiceGrantKeyMethod reports whether block holds a private_key_jwt grant that existing does not: the same
// provider (by uid) had no grant, another client_auth, another assertion audience or another typ.
func addsServiceGrantKeyMethod(existing, block *types.ModelProviders) bool {
	if block == nil {
		return false
	}
	prior := map[string]*types.ProviderServiceGrant{}
	if existing != nil {
		for _, p := range existing.Providers {
			if p.OIDC != nil && p.OIDC.ServiceGrant != nil {
				prior[p.UID] = p.OIDC.ServiceGrant
			}
		}
	}
	for _, p := range block.Providers {
		if p.OIDC == nil || p.OIDC.ServiceGrant == nil || p.OIDC.ServiceGrant.ClientAuth != types.ServiceGrantClientAuthPrivateKeyJWT {
			continue
		}
		g, old := p.OIDC.ServiceGrant, prior[p.UID]
		if old == nil || old.ClientAuth != g.ClientAuth || old.ClientAssertionAudience != g.ClientAssertionAudience ||
			old.ClientAssertionTyp != g.ClientAssertionTyp {
			return true
		}
	}
	return false
}
