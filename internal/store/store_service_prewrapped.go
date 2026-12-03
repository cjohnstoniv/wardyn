// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// ErrPrewrappedChecksBusy is RegisterServicePrewrappedImage's refusal while the identity already has the most
// registration checks whose pods are not yet seen gone (service_image_check_work rows).
var ErrPrewrappedChecksBusy = errors.New("store: the service identity has the most prewrapped image checks running")

// ServicePrewrappedAuthority is what a service identity's registration was admitted under.
type ServicePrewrappedAuthority struct {
	Name   string    // the identity's name
	Since  time.Time // the sponsor_since its token was admitted against
	Prefix string    // the bound prewrapped_prefix the API matched the image under
}

// holds reports whether si still grants a: usable, the same sponsorship, and the same bound prefix.
func (a ServicePrewrappedAuthority) holds(si types.ServiceIdentity) bool {
	return si.Usable() && si.SponsorSince.Equal(a.Since) && si.PrewrappedPrefix != "" && si.PrewrappedPrefix == a.Prefix
}

// ServicePrewrappedRegistration is a service identity's registration of one prewrapped image.
type ServicePrewrappedRegistration struct {
	ServicePrewrappedAuthority
	MaxChecking int                  // the most of its attempts that may be running at once
	Entry       types.BaseImageEntry // kind prewrapped, no steps, ID and Check.Attempt set
	Namespace   string               // where the check's pods will be created (the checker's PrewrappedCheckNamespace)
	// Audit is the new row's base_image.write, prepared before the transaction (the preparation may read the pool).
	// It is appended on the registration's transaction only when Entry is inserted.
	Audit *types.AuditEvent
}

// ServiceImageCheck is one check attempt a service identity's registration started, with the authority it was
// admitted under.
type ServiceImageCheck struct {
	ID, Attempt uuid.UUID
	Namespace   string // the work row's namespace: the only place its pods are contained or reaped
	ServicePrewrappedAuthority
}

// StaleServiceImageCheck is a work row no server has renewed for a while, claimed by one reaper pass.
type StaleServiceImageCheck struct {
	Attempt   uuid.UUID
	Namespace string
	// Fenced: the row is older than the creation fence age, so no create its checker issued can still be pending under
	// the stated assumption that the cluster's API server finishes or drops every create within that age. Only a fenced
	// row may be reaped and released; any other is only contained.
	Fenced bool
}

// ServicePrewrappedStore is the service identity's prewrapped registration and its check's fences. Lock order: the
// identity row, then base_images rows. FinishImageCheck, ClaimImageCheck and DeleteBaseImage lock base_images rows only
// and take no identity row, so the order has no cycle.
type ServicePrewrappedStore interface {
	// RegisterServicePrewrappedImage writes reg.Entry and its prepared reg.Audit in one transaction, under the
	// identity's row lock (FOR UPDATE, which orders it against a PATCH, a retire and a token mint). It refuses with
	// ErrServiceIdentityInactive unless reg's authority holds, ErrNotFound for no identity, and ErrPrewrappedChecksBusy
	// while the identity already has reg.MaxChecking service_image_check_work rows. The prewrapped row with exactly
	// reg.Entry.Image and no steps is returned unchanged when it exists, before the cap is counted. A concurrent insert of
	// the same image is returned the same way. Neither writes anything. An insert also writes the attempt's work row in
	// the same transaction. After a commit that inserted, it emits reg.Audit, with its hashes, to the SIEM sink.
	RegisterServicePrewrappedImage(ctx context.Context, reg ServicePrewrappedRegistration) (types.BaseImageEntry, error)
	// ServiceImageCheckLive renews c's work row's heartbeat and reports, in one statement on the database clock,
	// whether that row still exists with c's namespace, c's attempt is still the row's, still checking within its
	// deadline, and c's authority still holds. With startBy > 0 it also requires the work row to be younger than startBy
	// (the start fence). The heartbeat is renewed whatever the answer.
	ServiceImageCheckLive(ctx context.Context, c ServiceImageCheck, startBy time.Duration) (bool, error)
	// ClaimStaleServiceImageCheckWork returns up to limit work rows whose heartbeat is older than stale on the database
	// clock, each marked Fenced when created_at is older than fenceAge, and renews their heartbeat in the same statement,
	// so two servers do not act on one attempt at once (FOR UPDATE SKIP LOCKED). A stale heartbeat proves nothing about the
	// pods: it only says no server is renewing the row.
	ClaimStaleServiceImageCheckWork(ctx context.Context, stale, fenceAge time.Duration, limit int) ([]StaleServiceImageCheck, error)
	// ReleaseServiceImageCheckWork deletes attempt's work row. Call it only after the creation fence has passed and the
	// substrate's reap of attempt in its recorded namespace answered nil. Releasing a row that is already gone is not an error.
	ReleaseServiceImageCheckWork(ctx context.Context, attempt uuid.UUID) error
	// FinishServiceImageCheck is FinishImageCheck for a service registration's attempt, fenced by its authority. In one
	// transaction it holds the identity row FOR SHARE and checks that c's authority holds (ErrServiceIdentityInactive,
	// ErrNotFound). It then applies FinishImageCheck's rule to the locked base image row (ErrConflict) and appends the
	// prepared admit row. The verdict and its row commit together, and the row goes to the SIEM sink after the commit.
	FinishServiceImageCheck(ctx context.Context, c ServiceImageCheck, status, reason string, arches []string, admit *types.AuditEvent) (types.BaseImageEntry, error)
}

var _ ServicePrewrappedStore = PG{}

// servicePrewrappedImageQ reads the prewrapped row with exactly this image and no steps; ErrNotFound when none.
func servicePrewrappedImageQ(ctx context.Context, q Querier, image string) (types.BaseImageEntry, error) {
	return scanBaseImage(q.QueryRow(ctx, `SELECT `+baseImageCols+` FROM base_images
		WHERE kind = 'prewrapped' AND image = $1 AND COALESCE(steps, '[]'::jsonb) = '[]'::jsonb`, image))
}

// servicePrewrappedInsert is the registration's row insert; no row comes back (ErrNotFound) when the same image exists.
const servicePrewrappedInsert = `INSERT INTO base_images (id, kind, name, image, steps, created_at, updated_at,
	check_status, check_attempt, check_deadline, registered_by)
VALUES ($1, 'prewrapped', $2, $3, NULL, $4, $4,
	'checking', $5, clock_timestamp() + make_interval(secs => $6), $7)
ON CONFLICT (kind, image, (sha256(jsonb_send(COALESCE(steps, '[]'::jsonb))))) DO NOTHING
RETURNING ` + baseImageCols

func (s PG) RegisterServicePrewrappedImage(ctx context.Context, reg ServicePrewrappedRegistration) (types.BaseImageEntry, error) {
	if reg.Audit == nil {
		return types.BaseImageEntry{}, errors.New("store: a service registration's base_image.write row is appended on its own transaction")
	}
	if reg.Namespace == "" {
		return types.BaseImageEntry{}, errors.New("store: a service registration's check needs its namespace")
	}
	if reg.Entry.Check == nil {
		return types.BaseImageEntry{}, errors.New("store: a service registration needs its check attempt")
	}
	var out types.BaseImageEntry
	inserted := false
	err := s.inTx(ctx, func(q Querier) error {
		si, err := scanServiceIdentity(q.QueryRow(ctx, `SELECT `+serviceIdentityCols+` FROM service_identities WHERE name = $1 FOR UPDATE`, reg.Name))
		if err != nil {
			return err
		}
		if !reg.holds(si) {
			return ErrServiceIdentityInactive
		}
		switch out, err = servicePrewrappedImageQ(ctx, q, reg.Entry.Image); {
		case err == nil:
			return nil
		case !errors.Is(err, ErrNotFound):
			return err
		}
		registeredBy := types.ServicePrincipalPrefix + reg.Name
		var live int
		if err = q.QueryRow(ctx, `SELECT count(*) FROM service_image_check_work WHERE registered_by = $1`, registeredBy).Scan(&live); err != nil {
			return fmt.Errorf("store: count service image checks: %w", err)
		}
		if live >= reg.MaxChecking {
			return ErrPrewrappedChecksBusy
		}
		e := reg.Entry
		out, err = scanBaseImage(q.QueryRow(ctx, servicePrewrappedInsert,
			e.ID, e.Name, e.Image, e.CreatedAt, e.Check.Attempt, PrewrappedCheckWindow.Seconds(), registeredBy))
		if errors.Is(err, ErrNotFound) {
			// A concurrent writer committed the same image first: under read committed this statement sees it.
			if out, err = servicePrewrappedImageQ(ctx, q, e.Image); errors.Is(err, ErrNotFound) {
				return ErrConflict
			}
			return err
		}
		if err != nil {
			return fmt.Errorf("store: register service prewrapped image: %w", err)
		}
		if _, err = q.Exec(ctx, `INSERT INTO service_image_check_work (attempt, registered_by, base_image_id, namespace)
			VALUES ($1, $2, $3, $4)`, e.Check.Attempt, registeredBy, e.ID, reg.Namespace); err != nil {
			return fmt.Errorf("store: record service image check: %w", err)
		}
		if err = AppendPreparedAuditQ(ctx, q, reg.Audit); err != nil {
			return err
		}
		inserted = true
		return nil
	})
	if err != nil {
		return types.BaseImageEntry{}, err
	}
	if inserted && s.SIEM != nil {
		_ = s.SIEM.Emit(context.WithoutCancel(ctx), *reg.Audit)
	}
	return out, nil
}

func (s PG) ServiceImageCheckLive(ctx context.Context, c ServiceImageCheck, startBy time.Duration) (bool, error) {
	var live bool
	err := s.Pool.QueryRow(ctx, `
WITH beat AS (
	UPDATE service_image_check_work SET heartbeat_at = clock_timestamp() WHERE attempt = $2 RETURNING namespace, created_at)
SELECT EXISTS (SELECT 1 FROM beat WHERE namespace = $6
		AND ($7::float8 = 0 OR created_at > clock_timestamp() - make_interval(secs => $7::float8)))
	AND EXISTS (SELECT 1 FROM base_images b, service_identities si
	WHERE b.id = $1 AND b.check_attempt = $2 AND b.check_status = 'checking' AND b.check_deadline > clock_timestamp()
	  AND si.name = $3 AND si.suspended_at IS NULL AND si.retired_at IS NULL AND si.sponsor_since = $4
	  AND si.prewrapped_prefix_since = si.sponsor_since AND si.prewrapped_prefix = $5 AND $5 <> '')`,
		c.ID, c.Attempt, c.Name, c.Since, c.Prefix, c.Namespace, startBy.Seconds()).Scan(&live)
	if err != nil {
		return false, fmt.Errorf("store: service image check liveness: %w", err)
	}
	return live, nil
}

func (s PG) ClaimStaleServiceImageCheckWork(ctx context.Context, stale, fenceAge time.Duration, limit int) ([]StaleServiceImageCheck, error) {
	return collect(ctx, s.Pool, "claim", "stale service image check work", `
UPDATE service_image_check_work SET heartbeat_at = clock_timestamp()
WHERE attempt IN (SELECT attempt FROM service_image_check_work
	WHERE heartbeat_at < clock_timestamp() - make_interval(secs => $1)
	ORDER BY heartbeat_at LIMIT $3 FOR UPDATE SKIP LOCKED)
RETURNING attempt, namespace, created_at <= clock_timestamp() - make_interval(secs => $2)`,
		[]any{stale.Seconds(), fenceAge.Seconds(), limit}, func(row pgx.Row) (StaleServiceImageCheck, error) {
			var w StaleServiceImageCheck
			err := row.Scan(&w.Attempt, &w.Namespace, &w.Fenced)
			return w, err
		})
}

func (s PG) ReleaseServiceImageCheckWork(ctx context.Context, attempt uuid.UUID) error {
	if _, err := s.Pool.Exec(ctx, `DELETE FROM service_image_check_work WHERE attempt = $1`, attempt); err != nil {
		return fmt.Errorf("store: release service image check work: %w", err)
	}
	return nil
}

func (s PG) FinishServiceImageCheck(ctx context.Context, c ServiceImageCheck, status, reason string, arches []string, admit *types.AuditEvent) (types.BaseImageEntry, error) {
	if admit == nil {
		return types.BaseImageEntry{}, errors.New("store: a service image verdict's base_image.admit row is appended on its own transaction")
	}
	if arches == nil {
		arches = []string{}
	}
	var out types.BaseImageEntry
	err := s.inTx(ctx, func(q Querier) error {
		si, err := scanServiceIdentity(q.QueryRow(ctx, `SELECT `+serviceIdentityCols+` FROM service_identities WHERE name = $1 FOR SHARE`, c.Name))
		if err != nil {
			return err
		}
		if !c.holds(si) {
			return ErrServiceIdentityInactive
		}
		// The locked row's own image is the rule's image: the fence is the attempt.
		eligible := func(b types.BaseImageEntry, now time.Time) bool {
			return finishImageCheckEligible(b.Image, c.Attempt)(b, now)
		}
		if out, err = lockedImageCheckQ(ctx, q, c.ID, "finish", eligible, finishImageCheckSQL, status, reason, arches); err != nil {
			return err
		}
		return AppendPreparedAuditQ(ctx, q, admit)
	})
	if errors.Is(err, ErrConflict) {
		return out, err // the row as locked, as FinishImageCheck answers it
	}
	if err != nil {
		return types.BaseImageEntry{}, err
	}
	if s.SIEM != nil {
		_ = s.SIEM.Emit(context.WithoutCancel(ctx), *admit)
	}
	return out, nil
}
