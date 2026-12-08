// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/cjohnstoniv/wardyn/internal/secretstore"
)

// sharedSecretValidUntilWindow is how long before its advisory date a shared secret starts to warn.
const sharedSecretValidUntilWindow = 14 * 24 * time.Hour

// Setup-row causes of shared_secret_valid_until. A machine key, never prose.
const (
	causeSharedSecretValidUntilSoon   = "valid_until_soon"
	causeSharedSecretValidUntilPassed = "valid_until_passed"
)

// sharedSecretValidUntilRows is /setup/status's rows about the advisory valid-until date of each shared secret:
// a warning within sharedSecretValidUntilWindow of the date, and a failure once it has passed. Operator callers
// only, as the rows name the operator's secrets. Never Blocking, and the secret stays usable either way: the date
// is advice, and nothing here reads or changes the value. A read that fails logs and leaves the rows out, as
// nothing else on the page depends on it.
func (s *Server) sharedSecretValidUntilRows(ctx context.Context) []SetupCheck {
	if s.cfg.Secrets == nil {
		return nil
	}
	m, ok := s.cfg.Secrets.For("").(secretstore.MetaStore)
	if !ok {
		return nil
	}
	names, err := s.listUserSecretNames(ctx)
	if err != nil || len(names) == 0 {
		if err != nil {
			slog.WarnContext(ctx, "wardyn: shared secret valid-until read failed", slog.Any("err", err))
		}
		return nil
	}
	metas, err := m.Metadata(ctx, names)
	if err != nil {
		if !errors.Is(err, secretstore.ErrNoMetadata) {
			slog.WarnContext(ctx, "wardyn: shared secret valid-until read failed", slog.Any("err", err))
		}
		return nil
	}
	return sharedSecretValidUntilChecks(metas, s.cfg.Now())
}

// sharedSecretValidUntilChecks grades each row of metas that carries a date against now, in the order given.
func sharedSecretValidUntilChecks(metas []secretstore.Meta, now time.Time) []SetupCheck {
	var out []SetupCheck
	for _, md := range metas {
		if md.ValidUntil == nil || now.Add(sharedSecretValidUntilWindow).Before(*md.ValidUntil) {
			continue
		}
		chk := SetupCheck{
			ID: "shared_secret_valid_until:" + md.Name, Label: "Shared secret " + md.Name,
			Fix: "Store the renewed credential with `wardyn secret set " + md.Name + " --shared --valid-until <date>`, or without --valid-until to drop the date. The date is advice only: the secret stays usable.",
		}
		at := md.ValidUntil.UTC().Format(time.RFC3339)
		if now.Before(*md.ValidUntil) {
			chk.Status, chk.Cause = "warn", causeSharedSecretValidUntilSoon
			chk.Detail = fmt.Sprintf("The shared secret `%s` is marked valid until %s, within %d days.", md.Name, at, int(sharedSecretValidUntilWindow/(24*time.Hour)))
		} else {
			chk.Status, chk.Cause = "fail", causeSharedSecretValidUntilPassed
			chk.Detail = fmt.Sprintf("The shared secret `%s` was marked valid until %s, which has passed. It is still served; the credential may no longer work at its issuer.", md.Name, at)
		}
		out = append(out, chk)
	}
	return out
}
