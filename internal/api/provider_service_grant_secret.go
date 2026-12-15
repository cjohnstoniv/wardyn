// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

// A service grant's client secret record and its masks. The record is one JSON object in the operator namespace
// under serviceGrantSecretName; every read or write of it, and the mask call that follows, is made under that
// name's lock, so the last value this replica applied is the newest one it has read.

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sort"

	"github.com/cjohnstoniv/wardyn/internal/secretstore"
	"github.com/cjohnstoniv/wardyn/internal/store"
)

// serviceGrantMaskGeneration is the masking registry's generation snapshot, taken before a credential is read.
func (s *Server) serviceGrantMaskGeneration(ctx context.Context) int64 {
	gen, err := s.cfg.MaskRegistry.GlobalGeneration(ctx)
	if err != nil {
		return 0
	}
	return gen
}

func (s *Server) noteServiceGrantMasked(name string) {
	s.svcGrant.mu.Lock()
	defer s.svcGrant.mu.Unlock()
	if s.svcGrant.masked == nil {
		s.svcGrant.masked = map[string]bool{}
	}
	s.svcGrant.masked[name] = true
}

// applyServiceGrantSecretMask makes the record's secrets, the current one and any staged one, the current masks
// of the record's name, retiring any other. The caller holds the name's lock.
func (s *Server) applyServiceGrantSecretMask(gen int64, name string, rec serviceGrantRecord) error {
	if err := s.cfg.MaskRegistry.AddGlobal(gen, "", name, s.cfg.Now(), rec.maskValues()...); err != nil {
		return err
	}
	s.noteServiceGrantMasked(name)
	return nil
}

// evictServiceGrantSecretMask retires every value masked under name. The caller holds the name's lock.
func (s *Server) evictServiceGrantSecretMask(name string) {
	if err := s.cfg.MaskRegistry.EvictGlobal("", name, s.cfg.Now()); err != nil {
		slog.Warn("wardynd: could not retire a service grant secret's mask", slog.Any("err", err))
		return
	}
	func() {
		s.svcGrant.mu.Lock()
		defer s.svcGrant.mu.Unlock()
		delete(s.svcGrant.masked, name)
	}()
}

// readServiceGrantRecord reads the record once and applies its client secret as the current mask. A record
// that is gone, not this shape or not maskable is a definitive failure with nothing sent.
func (s *Server) readServiceGrantRecord(ctx context.Context, name string) (serviceGrantRecord, *serviceGrantError) {
	st, ok := s.serviceGrantOperatorSecrets()
	if !ok {
		return serviceGrantRecord{}, svcFail(svcReasonUnavailable, false)
	}
	unlock, locked := s.svcGrant.lockName(ctx, name)
	if !locked {
		return serviceGrantRecord{}, svcFail(svcReasonUnavailable, false) // the try ended waiting: nothing is sent
	}
	defer unlock()
	gen := s.serviceGrantMaskGeneration(ctx)
	raw, err := st.Get(secretstore.WithPurpose(ctx, secretstore.PurposeServiceGrant), name)
	if errors.Is(err, secretstore.ErrNotFound) {
		s.evictServiceGrantSecretMask(name)
		return serviceGrantRecord{}, svcGone() // authoritative absence: no later failed read weakens it
	}
	if err != nil {
		return serviceGrantRecord{}, svcFail(svcReasonUnavailable, false)
	}
	rec, ok := parseServiceGrantRecord(raw)
	if !ok {
		return serviceGrantRecord{}, svcFail(svcReasonUnbound, true)
	}
	if !maskableServiceSecret(rec.credential()) {
		return serviceGrantRecord{}, svcFail(svcReasonSecretUnmaskable, true)
	}
	if err := s.applyServiceGrantSecretMask(gen, name, rec); err != nil {
		return serviceGrantRecord{}, svcFail(svcReasonUnavailable, false)
	}
	return rec, nil
}

// putServiceGrantRecord stores one whole record and applies its secret. After a failed Put it reads the record
// once, still under the name's lock, and applies what is live: a failed write can leave either the old record or the
// new one in use. The caller holds the site-config document lock.
func (s *Server) putServiceGrantRecord(ctx context.Context, name string, rec serviceGrantRecord) error {
	st, ok := s.serviceGrantOperatorSecrets()
	if !ok {
		return errors.New("no secret store")
	}
	unlock, locked := s.svcGrant.lockName(ctx, name)
	if !locked {
		return ctx.Err()
	}
	defer unlock()
	return s.putServiceGrantRecordLocked(ctx, st, name, s.serviceGrantMaskGeneration(ctx), rec)
}

// putServiceGrantRecordLocked is putServiceGrantRecord's write; the caller holds the name's lock and took gen
// before it read anything.
func (s *Server) putServiceGrantRecordLocked(ctx context.Context, st secretstore.Store, name string, gen int64, rec serviceGrantRecord) error {
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	// The record is the operator's, so putOwned's owner is "": no person's erase reaches it, and the write
	// still takes the one credential-write path.
	if perr := s.putOwned(ctx, "", func(wctx context.Context) error { return st.Put(wctx, name, raw) }); perr != nil {
		s.applyLiveServiceGrantRecord(ctx, st, name, gen)
		return perr
	}
	return s.applyServiceGrantSecretMask(gen, name, rec)
}

// errServiceGrantNoRecord and errServiceGrantNothingStaged are editServiceGrantRecord's refusals: no usable
// record is stored, or the edit needs a staged secret and the record holds none. Nothing is written.
var (
	errServiceGrantNoRecord      = errors.New("no usable service grant secret record")
	errServiceGrantNothingStaged = errors.New("no staged service grant secret")
	errServiceGrantAuthMismatch  = errors.New("the stored service grant key is not the credential the grant's client_auth names")
)

// editServiceGrantRecord reads the record, applies edit and stores the result whole, all under the name's lock,
// so a stage, a promotion or a discard never loses another writer's record. A record that is gone or not this
// shape is errServiceGrantNoRecord; edit's own error is returned as it is. The caller holds the site-config
// document lock.
func (s *Server) editServiceGrantRecord(ctx context.Context, name string, edit func(serviceGrantRecord) (serviceGrantRecord, error)) error {
	st, ok := s.serviceGrantOperatorSecrets()
	if !ok {
		return errors.New("no secret store")
	}
	unlock, locked := s.svcGrant.lockName(ctx, name)
	if !locked {
		return ctx.Err()
	}
	defer unlock()
	gen := s.serviceGrantMaskGeneration(ctx)
	raw, err := st.Get(secretstore.WithPurpose(ctx, secretstore.PurposeServiceGrant), name)
	if errors.Is(err, secretstore.ErrNotFound) {
		return errServiceGrantNoRecord
	}
	if err != nil {
		return err
	}
	rec, ok := parseServiceGrantRecord(raw)
	if !ok {
		return errServiceGrantNoRecord
	}
	next, err := edit(rec)
	if err != nil {
		return err
	}
	return s.putServiceGrantRecordLocked(ctx, st, name, gen, next)
}

// applyLiveServiceGrantRecord reads what the store holds and applies it, or retires every value when it holds none.
func (s *Server) applyLiveServiceGrantRecord(ctx context.Context, st secretstore.Store, name string, gen int64) {
	raw, err := st.Get(secretstore.WithPurpose(ctx, secretstore.PurposeServiceGrant), name)
	switch {
	case errors.Is(err, secretstore.ErrNotFound):
		s.evictServiceGrantSecretMask(name)
	case err == nil:
		if rec, ok := parseServiceGrantRecord(raw); ok && maskableServiceSecret(rec.credential()) {
			_ = s.applyServiceGrantSecretMask(gen, name, rec)
		}
	}
}

// deleteServiceGrantRecord deletes the record, with the revision when ifRev is set, retires its masks and clears
// the dates kept beside it.
// A delete that fails leaves the masks as they are: the value may still be stored.
func (s *Server) deleteServiceGrantRecord(ctx context.Context, name string, ifRev *string) error {
	st, ok := s.serviceGrantOperatorSecrets()
	if !ok {
		return errors.New("no secret store")
	}
	unlock, locked := s.svcGrant.lockName(ctx, name)
	if !locked {
		return ctx.Err()
	}
	defer unlock()
	dctx := ctx
	if ifRev != nil {
		dctx = secretstore.WithIfRevision(ctx, *ifRev)
	}
	if err := st.Delete(dctx, name); err != nil && !errors.Is(err, secretstore.ErrNotFound) {
		return err
	}
	s.evictServiceGrantSecretMask(name)
	if uid, ok := serviceGrantSecretUID(name); ok {
		s.dropServiceGrantCache(uid)
		// The dates kept beside the record go with it; a failure leaves them inert until the next write.
		if err := s.putServiceGrantSecretMeta(ctx, uid, store.ServiceGrantSecretMeta{}); err != nil {
			slog.WarnContext(ctx, "wardynd: could not clear a deleted service grant secret's dates", slog.Any("err", err))
		}
	}
	return nil
}

// reconcileServiceGrantMasks retires, on this replica, the mask of every secret name it has registered that no
// configured grant names any more or whose record is gone. It decides each name under that name's lock and
// reads the configured grants again there, so a pass that read the settings before a route added a grant never
// retires the value the route has just applied.
func (s *Server) reconcileServiceGrantMasks(ctx context.Context) {
	s.svcGrant.mu.Lock()
	names := make([]string, 0, len(s.svcGrant.masked))
	for n := range s.svcGrant.masked {
		names = append(names, n)
	}
	s.svcGrant.mu.Unlock()
	sort.Strings(names)
	for _, name := range names {
		s.reconcileServiceGrantMask(ctx, name)
	}
}

func (s *Server) reconcileServiceGrantMask(ctx context.Context, name string) {
	unlock, locked := s.svcGrant.tryLockName(name)
	if !locked {
		return // a read, a write or a delete of this record is in flight and applies its own mask; try the next pass
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(ctx, serviceGrantStatusWriteBound)
	defer cancel()
	uid, _ := serviceGrantSecretUID(name)
	sc, err := s.cfg.Store.GetSiteConfig(ctx)
	if err != nil {
		return
	}
	configured := false
	if sc.ModelProviders != nil {
		for _, p := range sc.ModelProviders.Providers {
			configured = configured || (p.UID == uid && p.OIDC != nil && p.OIDC.ServiceGrant != nil)
		}
	}
	gone := false
	if configured {
		rev, ok, rerr := s.serviceGrantRevision(ctx, name)
		if rerr != nil {
			return
		}
		gone = ok && rev == ""
	}
	if !configured || gone {
		s.evictServiceGrantSecretMask(name)
		s.dropServiceGrantCache(uid)
	}
}
