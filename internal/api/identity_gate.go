// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The owner guard and the sign-in gate adapter: how a deactivated identity is refused when a
// credential, a run or a captured secret is about to be written for it (leaver deprovisioning).

// authFailedIdentityDeactivated is the auth.fail reason of a sign-in refused over a deactivated
// identity (the callback's and a portal exchange's), and of a cookie, token or key refused for the
// same cause at request time.
const authFailedIdentityDeactivated = oidc.DenialIdentityDeactivated

type identityGateStore interface {
	IdentityRefused(ctx context.Context, issuer, tenantID, objectID, principal string) (bool, error)
	IssueLoginIdentity(ctx context.Context, in store.LoginIdentity, now time.Time) (int64, error)
	GetIdentityByObject(ctx context.Context, issuer, tenantID, objectID string) (store.PrincipalIdentity, error)
}

// principalGroupsWriter is the store that keeps the record of each person's last sign-in through each
// door (store.PG.PutPrincipalGroups): portal "" for an SSO sign-in, a portal's id for its token
// exchange. A store without it keeps none.
type principalGroupsWriter interface {
	PutPrincipalGroups(ctx context.Context, principal, portal, email string, groups []string, truncated bool, issuedAt time.Time) error
}

// principalSignInWriter is the store that also keeps the roles claim of an SSO sign-in on its own
// (store.PG.PutPrincipalSignIn): the sign-in gate prefers it to principalGroupsWriter, and a store without
// it records the sign-in as before.
type principalSignInWriter interface {
	PutPrincipalSignIn(ctx context.Context, principal, email string, groups, roles []string, truncated bool) error
}

// principalSignInVerifiedWriter is principalSignInWriter that also keeps whether the sign-in's email_verified
// claim was present and true (store.PG.PutPrincipalSignInVerified); the gate prefers it to principalSignInWriter.
type principalSignInVerifiedWriter interface {
	PutPrincipalSignInVerified(ctx context.Context, principal, email string, groups, roles []string, truncated, emailVerified bool) error
}

// principalGroupsNarrower is the store that can narrow an existing record of a person's last token
// exchange through a portal (store.PG.NarrowPrincipalGroups) for an exchange the portal refused.
type principalGroupsNarrower interface {
	NarrowPrincipalGroups(ctx context.Context, principal, portal string, groups []string, truncated bool, issuedAt time.Time) error
}

// The Postgres store keeps the record, so a deployment never issues a session or a portal token without
// writing it.
var (
	_ principalGroupsWriter         = store.PG{}
	_ principalSignInWriter         = store.PG{}
	_ principalSignInVerifiedWriter = store.PG{}
	_ principalGroupsNarrower       = store.PG{}
)

type storeIdentityGate struct{ st identityGateStore }

// NewIdentityGate is oidc.IdentityGate over the store's identity rows.
func NewIdentityGate(st identityGateStore) oidc.IdentityGate { return storeIdentityGate{st: st} }

func (g storeIdentityGate) Refused(ctx context.Context, ref oidc.IdentityRef) (bool, error) {
	return g.st.IdentityRefused(ctx, ref.Issuer, ref.TenantID, ref.ObjectID, ref.Principal)
}

func (g storeIdentityGate) Issue(ctx context.Context, f oidc.LoginFacts) (int64, error) {
	now := time.Now().UTC()
	epoch, err := g.st.IssueLoginIdentity(ctx, store.LoginIdentity{
		Principal: f.Sub, Issuer: f.Issuer, TenantID: f.TenantID, ObjectID: f.ObjectID, Email: f.Email,
	}, now)
	switch {
	case errors.Is(err, store.ErrIdentityDeactivated):
		return 0, oidc.ErrIdentityDeactivated
	case errors.Is(err, store.ErrConflict):
		return 0, oidc.ErrIdentityConflict
	case errors.Is(err, store.ErrIdentityBindingMismatch):
		return 0, fmt.Errorf("%w: %w", oidc.ErrIdentityBindingMismatch, err)
	}
	if err != nil {
		return epoch, err
	}
	// The sign-in's email and groups go on the record (portal "") before its session is issued, and a
	// failed write refuses the sign-in: no session is issued with groups the record lacks, and the record
	// is what a running run's owner is judged by where no session of theirs is at hand. No issue time is
	// passed, so the record is stamped with the database's time, one clock for every server.
	if err := g.putSignIn(ctx, f); err != nil {
		return 0, err
	}
	return epoch, nil
}

// putSignIn writes the sign-in's record: through PutPrincipalSignIn when the store has it, which also keeps
// the roles claim, else through PutPrincipalGroups as before. A store with neither keeps no record.
func (g storeIdentityGate) putSignIn(ctx context.Context, f oidc.LoginFacts) error {
	if vw, ok := g.st.(principalSignInVerifiedWriter); ok {
		return vw.PutPrincipalSignInVerified(ctx, f.Sub, f.Email, f.Groups, f.Roles, f.GroupsTruncated, f.EmailVerified)
	}
	if sw, ok := g.st.(principalSignInWriter); ok {
		return sw.PutPrincipalSignIn(ctx, f.Sub, f.Email, f.Groups, f.Roles, f.GroupsTruncated)
	}
	if pw, ok := g.st.(principalGroupsWriter); ok {
		return pw.PutPrincipalGroups(ctx, f.Sub, "", f.Email, f.Groups, f.GroupsTruncated, time.Time{})
	}
	return nil
}

func (g storeIdentityGate) Bound(ctx context.Context, ref oidc.IdentityRef) (string, error) {
	row, err := g.st.GetIdentityByObject(ctx, ref.Issuer, ref.TenantID, ref.ObjectID)
	if errors.Is(err, store.ErrNotFound) {
		return "", nil
	}
	return row.Principal, err
}

// ownerGuard is the guard for a write made for owner. The request's own authority epoch counts only
// when the request is the owner's own, or is the sign-in being issued for them (no session yet, the
// epoch from oidc.WithAuthorityEpoch): an admin writing for someone else carries an epoch that says
// nothing about them. A service identity's request writing for itself is held to the identity's row as
// its token was admitted against it (store.IdentityGuard.ServiceSince), to the sponsorship of the person it
// speaks for (ServiceSponsor), and to that of the person who asked for it, when they reached it through one
// (ServiceRequester).
func ownerGuard(ctx context.Context, owner string) store.IdentityGuard {
	g := store.IdentityGuard{Principal: owner, Epoch: -1}
	if e, ok := oidc.AuthorityEpochFromContext(ctx); ok {
		if p := oidc.PrincipalFromContext(ctx); p == "" || p == owner {
			g.Epoch = e
		}
	}
	if name, since, ok := serviceAdmittedFromContext(ctx); ok && owner == types.ServicePrincipalPrefix+name {
		g.ServiceSince = since
		if sponsor, sponsorSince, ok := serviceSponsorshipFromContext(ctx); ok {
			g.ServiceSponsor, g.ServiceSponsorSince = sponsor, sponsorSince
		}
		if person, since, ok := serviceRequesterFromContext(ctx); ok {
			g.ServiceRequester, g.ServiceRequesterSince = person, since
		}
	}
	return g
}

// guardOwner makes the store's insert writers (run, API token, SSH key) refuse a deactivated or
// stale-epoch owner inside their own transaction (store.WithIdentityGuard).
func guardOwner(ctx context.Context, owner string) context.Context {
	return store.WithIdentityGuard(ctx, ownerGuard(ctx, owner))
}

// mintGuard is guardOwner for a new API token t, the self-service mint's and an invitation claim's: the
// insert is also refused when a session cut or a revocation of t's owner drew a revocation sequence above
// the one t records. The late session check before the insert reads cuts and token use does not, so a group
// removal's cut that lands between the two would otherwise leave a live token holding the removed group.
func mintGuard(ctx context.Context, t types.APIToken) context.Context {
	g := ownerGuard(ctx, t.Principal)
	g.CutAfter, g.Email = t.RevSeq, t.Email
	return store.WithIdentityGuard(ctx, g)
}

type identitySharer interface {
	WithIdentityShared(ctx context.Context, g store.IdentityGuard, fn func() error) error
}

// beginCredentialWrite is the first step of every write of a person's stored credential: it fences
// the writes made under the returned context to the owner's erase generation
// (secretstore.BeginWrite), so an erase that lands after this call refuses them. Call it before
// reading anything the write depends on; putOwned begins one itself for a write that did not. A store
// with no generation, or the operator namespace, is returned unfenced.
func (s *Server) beginCredentialWrite(ctx context.Context, owner string) (context.Context, error) {
	if owner == "" || s.cfg.Secrets == nil {
		return ctx, nil
	}
	if _, fenced := secretstore.IfGenerationFrom(ctx, owner); fenced {
		return ctx, nil
	}
	ctx, _, err := secretstore.BeginWrite(ctx, owner, s.cfg.Secrets.For(owner))
	return ctx, err
}

// beginRequestWrite is beginCredentialWrite for a handler: it answers the request itself when the
// generation cannot be read, and returns the request carrying the fenced context.
func (s *Server) beginRequestWrite(w http.ResponseWriter, r *http.Request, owner string) (*http.Request, bool) {
	ctx, err := s.beginCredentialWrite(r.Context(), owner)
	if err != nil {
		writeServerError(w, r, "begin credential write", err)
		return r, false
	}
	return r.WithContext(ctx), true
}

// putOwned runs put, a write of a credential into owner's secret namespace, while the owner's identity rows are held and
// unchanged, so a suspension takes them before it or the write is refused with store.ErrIdentityDeactivated. A store with
// no identity rows writes unguarded.
//
// It is the one path every such write takes: put receives a context fenced to the owner's erase generation, so a write
// that began before an erase is refused with secretstore.ErrGenerationChanged (TestCredentialWritersRouteThroughPutOwned
// pins that no writer bypasses it).
//
// The begin here is the fence for a read-free capture (a sign-in's first store, a provider capture): it reads nothing
// before it writes, so this is the only begin it has. A writer that reads the credential and writes a changed copy back
// must begin BEFORE its read (beginCredentialWrite); a begin made here, after the read, reads the advanced generation and
// lets the stale copy land (TestCredentialWriteBeginsBeforeItsRead_* pin each such writer).
func (s *Server) putOwned(ctx context.Context, owner string, put func(context.Context) error) error {
	ctx, err := s.beginCredentialWrite(ctx, owner)
	if err != nil {
		return err
	}
	sh, ok := s.cfg.Store.(identitySharer)
	if !ok || owner == "" {
		return put(ctx)
	}
	return sh.WithIdentityShared(ctx, ownerGuard(ctx, owner), func() error { return put(ctx) })
}
