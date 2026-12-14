// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// The sign-in gate and the owner guard: how a suspended identity is refused at issuance and how
// a credential minted during a suspension is refused at its insert (migration 0113, 0127).
package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// ErrIdentityDeactivated is the refusal of anything that would give a deactivated, purged or
// stale-epoch identity a new session, credential or run.
var ErrIdentityDeactivated = errors.New("store: identity deactivated")

// IdentityGuard names the owner a write acts for and the authority epoch its caller was admitted
// under. Epoch < 0 means the caller carries no epoch (an API token, a request-free caller): only a
// deactivation refuses.
type IdentityGuard struct {
	Principal string
	Epoch     int64
	// CutAfter, above zero, also refuses the write when a session cut or a revocation of Principal, of Email
	// or of everyone drew a revocation sequence above it. A new API token passes the sequence it records:
	// token use never reads a sessions-only cut, so a group removal's cut that lands after the mint's last
	// session check would otherwise leave a token carrying the group the person left.
	CutAfter int64
	// Email is the owner's address, which a cut may be keyed by. Read only with CutAfter.
	Email string
	// ServiceSince, when set, makes the write a service identity's own (Principal is service:<name>), made
	// by a request whose token was admitted while the identity's sponsor_since was ServiceSince. The write
	// is also refused once that identity is suspended or retired, or its sponsor has changed since.
	ServiceSince time.Time
	// ServiceSponsor and ServiceSponsorSince, with ServiceSince, name the sponsor whose request this is and when that
	// person began holding a sponsorship of the identity. The write is also refused once they no longer hold it.
	ServiceSponsor      string
	ServiceSponsorSince time.Time
	// ServiceRequester and ServiceRequesterSince, with ServiceSince, name the person who asked for this write when
	// they reached the identity through their own sponsorship of it, and when they began holding it. The write is
	// also refused once they no longer hold it, whoever the write speaks for.
	ServiceRequester      string
	ServiceRequesterSince time.Time
}

type identityGuardKey struct{}

// WithIdentityGuard makes the insert writers that honour it (CreateRun, CreateRunUnderCap,
// CreateAPIToken, AddSSHKey, MintRunnerRegistrationToken, CreateRunner) read the owner's identity rows FOR SHARE in their own transaction.
// Suspension takes the same rows FOR UPDATE, so a write either commits before the suspension's
// first step, where the sweep after it finds it, or reads the deactivation and is refused.
func WithIdentityGuard(ctx context.Context, g IdentityGuard) context.Context {
	return context.WithValue(ctx, identityGuardKey{}, g)
}

func identityGuardFrom(ctx context.Context) (IdentityGuard, bool) {
	g, ok := ctx.Value(identityGuardKey{}).(IdentityGuard)
	return g, ok && g.Principal != ""
}

// checkIdentityGuard locks every identity row bound to g.Principal FOR SHARE and refuses when one
// is deactivated, purged, past g.Epoch, or when g.Principal was cut after since, the revocation
// sequence (ReadRevocationSeq) read before this transaction began, or, with g.CutAfter, after that.
// With g.ServiceSince it also locks that service identity's row FOR SHARE and refuses when the
// identity is suspended, retired or no longer on the sponsorship it was admitted under; with g.ServiceSponsor or
// g.ServiceRequester, also when that person no longer holds their sponsorship of it.
func checkIdentityGuard(ctx context.Context, tx pgx.Tx, g IdentityGuard, since int64) error {
	rows, err := tx.Query(ctx, `
		SELECT deactivated_at IS NOT NULL OR purged_at IS NOT NULL, authority_epoch
		  FROM principal_identities WHERE principal = $1 FOR SHARE`, g.Principal)
	if err != nil {
		return fmt.Errorf("store: identity guard: %w", err)
	}
	defer rows.Close()
	refused := false
	for rows.Next() {
		var dead bool
		var epoch int64
		if err := rows.Scan(&dead, &epoch); err != nil {
			return fmt.Errorf("store: identity guard: %w", err)
		}
		refused = refused || dead || (g.Epoch >= 0 && epoch > g.Epoch)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("store: identity guard: %w", err)
	}
	if refused {
		return ErrIdentityDeactivated
	}
	// A suspension, a retirement and a sponsor change take the service identity's row FOR UPDATE, so
	// each either waits for this write's commit (a retirement's credential erase runs after its own
	// commit and finds the write) or committed first and refuses it here.
	if !g.ServiceSince.IsZero() {
		var usable bool
		var sponsorSince time.Time
		err := tx.QueryRow(ctx, `SELECT suspended_at IS NULL AND retired_at IS NULL, sponsor_since
			FROM service_identities WHERE name = $1 FOR SHARE`,
			strings.TrimPrefix(g.Principal, types.ServicePrincipalPrefix)).Scan(&usable, &sponsorSince)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return ErrIdentityDeactivated
		case err != nil:
			return fmt.Errorf("store: identity guard: %w", err)
		case !usable || !sponsorSince.Equal(g.ServiceSince):
			return ErrIdentityDeactivated
		}
		// Read after the lock above, as its own statement, so a removal that committed while this guard waited is seen.
		name := strings.TrimPrefix(g.Principal, types.ServicePrincipalPrefix)
		for _, p := range []struct {
			person string
			since  time.Time
		}{{g.ServiceSponsor, g.ServiceSponsorSince}, {g.ServiceRequester, g.ServiceRequesterSince}} {
			if p.person == "" {
				continue
			}
			held, err := holdsServiceSponsorshipQ(ctx, tx, name, p.person, p.since)
			if err != nil {
				return err
			}
			if !held {
				return ErrIdentityDeactivated
			}
		}
	}
	// An unbind releases the principal while this guard waits for its row lock.
	// The row no longer matches, so its revocation cutoff must refuse the queued write.
	// The cutoff is ordered by sequence, not by clock: a step of the clock must not hide it.
	var cut bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM oidc_session_revocations
		WHERE sub = $1 AND seq > $2)`, g.Principal, since).Scan(&cut); err != nil {
		return fmt.Errorf("store: identity guard: %w", err)
	}
	if cut {
		return ErrIdentityDeactivated
	}
	if g.CutAfter <= 0 {
		return nil
	}
	// Ordered against every cut, as CreateCLISession is: the shared revocation-order lock comes after the row
	// locks above and is held to commit, so a cut either committed before the read below, which refuses this
	// write, or waits for this commit, and the sweep that follows the cut finds the row. The read is its own
	// statement, so its snapshot is taken after the lock is granted.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared($1, 0)`, db.RevocationOrderLockClass); err != nil {
		return fmt.Errorf("store: lock revocation order: %w", err)
	}
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM (
			SELECT sub, seq FROM oidc_session_revocations UNION ALL SELECT sub, seq FROM oidc_session_cuts) c
		WHERE (c.sub = $1 OR lower(c.sub) = lower($2) OR c.sub = '') AND c.seq > $3)`,
		g.Principal, g.Email, g.CutAfter).Scan(&cut); err != nil {
		return fmt.Errorf("store: identity guard: %w", err)
	}
	if cut {
		return ErrIdentityDeactivated
	}
	return nil
}

type queryRower interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// guarded runs fn on the pool, or, when ctx carries an IdentityGuard, on a transaction that holds
// the guarded owner's identity rows FOR SHARE until it commits.
func (s PG) guarded(ctx context.Context, fn func(q queryRower) error) error {
	g, ok := identityGuardFrom(ctx)
	if !ok {
		return fn(s.Pool)
	}
	since, err := ReadRevocationSeq(ctx, s.Pool)
	if err != nil {
		return err
	}
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return fmt.Errorf("store: begin guarded write: %w", err)
	}
	defer db.Rollback(ctx, tx)
	if err := checkIdentityGuard(ctx, tx, g, since); err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// WithIdentityShared runs fn while g's identity rows are held FOR SHARE and unchanged: the write a
// sign-in's captured credential makes lands before a suspension takes the rows, or is refused
// with ErrIdentityDeactivated. fn may write through another connection (the secret store).
//
// The rows are held on a connection dialled for this call, outside the pool: fn borrows from the
// pool, and a hold taken from it would wait on itself once the pool is down to that one connection.
// The dials are bounded like the lock connections: at most db.LockPoolMaxConns at once per pool,
// process-wide, and a call that finds them all in use waits db.LockPoolAcquireWait and is then
// refused with db.ErrLockNoCapacity.
func (s PG) WithIdentityShared(ctx context.Context, g IdentityGuard, fn func() error) error {
	sem := guardDialSlots(s.Pool)
	wait := time.NewTimer(db.LockPoolAcquireWait)
	defer wait.Stop()
	select {
	case sem <- struct{}{}:
		defer func() { <-sem }()
	case <-wait.C:
		return fmt.Errorf("store: guarded write: %w (%d in use)", db.ErrLockNoCapacity, cap(sem))
	case <-ctx.Done():
		return ctx.Err()
	}
	conn, err := pgx.ConnectConfig(ctx, s.Pool.Config().ConnConfig)
	if err != nil {
		return fmt.Errorf("store: connect guarded write: %w", err)
	}
	// Closing the session ends an uncommitted transaction, so no rollback is sent: a server that
	// stopped answering cannot hold the connection, or its slot, open past the close budget.
	defer func() {
		bg, cancel := context.WithTimeout(context.Background(), guardCloseBudget)
		defer cancel()
		_ = conn.Close(bg)
	}()
	since, err := ReadRevocationSeq(ctx, conn)
	if err != nil {
		return err
	}
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return fmt.Errorf("store: begin guarded write: %w", err)
	}
	if err := checkIdentityGuard(ctx, tx, g, since); err != nil {
		return err
	}
	if err := fn(); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// guardCloseBudget bounds the close of a WithIdentityShared connection, as lockConn.close does.
const guardCloseBudget = 2 * time.Second

var guardDialSlotsByPool sync.Map // *pgxpool.Pool -> chan struct{}

// guardDialSlots is the process's one slot channel for pool, sized db.LockPoolMaxConns when first
// used: every PG copy over one pool shares it.
func guardDialSlots(pool *pgxpool.Pool) chan struct{} {
	v, _ := guardDialSlotsByPool.LoadOrStore(pool, make(chan struct{}, db.LockPoolMaxConns))
	return v.(chan struct{})
}

// IssueLoginIdentity is the issuance half of the sign-in gate: in one transaction it upserts and
// binds the identity row (a failure refuses the sign-in), re-checks deactivation on every row
// bound to the principal and reads the authority epoch the session cookie will carry. The rows
// stay locked until the commit, so a suspension either precedes it, and the sign-in is refused
// with ErrIdentityDeactivated, or follows it, and bumps the epoch past the one returned. A
// sign-in whose identity is bound to another principal is ErrIdentityBindingMismatch: its
// session would carry neither that identity's deactivation nor its epoch. A refused sign-in
// writes nothing.
func (s PG) IssueLoginIdentity(ctx context.Context, in LoginIdentity, now time.Time) (epoch int64, err error) {
	since, err := ReadRevocationSeq(ctx, s.Pool)
	if err != nil {
		return 0, err
	}
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return 0, fmt.Errorf("store: issue login identity: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	row, err := upsertLoginIdentityTx(ctx, tx, in, now)
	if err != nil {
		return 0, err
	}
	if row.DeactivatedAt != nil || row.PurgedAt != nil {
		return 0, ErrIdentityDeactivated
	}
	if err = checkIdentityGuard(ctx, tx, IdentityGuard{Principal: in.Principal, Epoch: -1}, since); err != nil {
		return 0, err
	}
	epoch = row.AuthorityEpoch
	var top int64
	if err = tx.QueryRow(ctx, `SELECT COALESCE(max(authority_epoch), 0) FROM principal_identities WHERE principal = $1`,
		in.Principal).Scan(&top); err != nil {
		return 0, fmt.Errorf("store: read authority epoch: %w", err)
	}
	if err = tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("store: commit login identity: %w", err)
	}
	return max(epoch, top), nil
}

// IdentityRefused is the admission half of the sign-in gate, read-only: whether the identity a
// sign-in names is deactivated or purged. An Entra sign-in is named by (issuer, tenant, object
// id), and every sign-in by its resolved principal; either match refuses.
func (s PG) IdentityRefused(ctx context.Context, issuer, tenantID, objectID, principal string) (bool, error) {
	var refused bool
	err := s.Pool.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM principal_identities
			 WHERE (deactivated_at IS NOT NULL OR purged_at IS NOT NULL)
			   AND ((object_id <> '' AND issuer = $1 AND tenant_id = $2 AND object_id = $3)
			        OR ($4 <> '' AND principal = $4)))`, issuer, tenantID, objectID, principal).Scan(&refused)
	if err != nil {
		return false, fmt.Errorf("store: identity refused: %w", err)
	}
	return refused, nil
}

// IdentityBlocked reports whether principal's identity rows refuse a credential admitted under
// epoch (epoch < 0: only a deactivation refuses). It is the read the cookie, API-token and SSH-key
// lanes make at authentication, as one statement.
func (s PG) IdentityBlocked(ctx context.Context, principal string, epoch int64) (bool, error) {
	return IdentityBlockedQ(ctx, s.Pool, principal, epoch)
}

// IdentityBlockedQ checks identity admission on q, including an existing transaction.
func IdentityBlockedQ(ctx context.Context, q Querier, principal string, epoch int64) (bool, error) {
	var blocked bool
	err := q.QueryRow(ctx, `
		SELECT EXISTS (
			SELECT 1 FROM principal_identities
			 WHERE principal = $1
			   AND (deactivated_at IS NOT NULL OR purged_at IS NOT NULL OR ($2 >= 0 AND authority_epoch > $2)))`,
		principal, epoch).Scan(&blocked)
	if err != nil {
		return false, fmt.Errorf("store: identity blocked: %w", err)
	}
	return blocked, nil
}
