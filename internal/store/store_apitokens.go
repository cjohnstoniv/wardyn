// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

// Per-user API tokens. Kept out of store.go on purpose (lint size boundary),
// mirroring store_sshkeys.go's split.
//
// SECURITY: the raw token never reaches SQL — every method here hashes it
// with hashToken before touching the table, so token_sha256 is the only form
// that exists at rest.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/cjohnstoniv/wardyn/internal/db"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// CreateAPIToken inserts one token row. raw is the PLAINTEXT credential; only
// its hash is stored, and the caller must return the plaintext to its
// creator exactly once (unrecoverable afterwards). t.Token is ignored —
// passing the secret twice would be the one way to accidentally persist it.
//
// A unique_violation (23505) on token_sha256 is ErrConflict: a raw collision
// in a 256-bit space means the caller reused a token value rather than
// minting a fresh one.
//
// SECURITY: groups_truncated binds as SQL NULL when nil. NULL means "minted
// before anything recorded this", and consumers read that as TRUNCATED, not
// false. A plain bool or DEFAULT FALSE would assert "complete" for every
// legacy row — fail OPEN, the exact thing the marker exists to prevent.
func (s PG) CreateAPIToken(ctx context.Context, t types.APIToken, raw string) (types.APIToken, error) {
	var out types.APIToken
	err := s.guarded(ctx, func(qr queryRower) (e error) {
		out, e = s.insertAPIToken(ctx, qr, t, raw)
		return e
	})
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return types.APIToken{}, ErrConflict
		}
		return types.APIToken{}, err
	}
	return out, nil
}

// insertAPIToken is the row insert CreateAPIToken and ClaimInvitation share, on qr (the pool, or the
// caller's transaction). It freezes the admission timestamp on the database clock. With a cap on ctx
// (WithAdmissionCap) it first counts the owner's live tokens under the owner's cap lock, after any
// revoke the caller's transaction made, so a CLI rotation stays count-neutral.
func (s PG) insertAPIToken(ctx context.Context, qr queryRower, t types.APIToken, raw string) (types.APIToken, error) {
	if err := admitUnderCap(ctx, qr, db.APITokenCapLockClass, t.Principal,
		`SELECT count(*) FROM api_tokens WHERE principal = $1 AND `+apiTokenLive, ErrAPITokenCap); err != nil {
		return types.APIToken{}, err
	}
	groups, err := marshalGroups(t.Groups)
	if err != nil {
		return types.APIToken{}, err
	}
	const q = `
		INSERT INTO api_tokens (id, principal, email, role, user_type, groups, groups_truncated, name, token_sha256, created_at, expires_at, minted_by, identity_stamped_at, rev_seq, kind, cli_session_id, sponsor, sponsor_since)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,
		        CASE WHEN $11::bigint IS NULL THEN NULL ELSE $10::timestamptz + $11::bigint * interval '1 microsecond' END,
		        NULLIF($12, ''), now(), $13, COALESCE(NULLIF($14, ''), 'api'), $15, $16::text, CASE WHEN $16::text = '' THEN NULL ELSE $17::timestamptz END)
		RETURNING ` + apiTokenCols
	anchor, err := db.CaptureAppClock(ctx, qr, s.now)
	if err != nil {
		return types.APIToken{}, err
	}
	createdAt := anchor.DatabaseAt
	if !t.CreatedAt.IsZero() {
		createdAt = anchor.Translate(t.CreatedAt)
	}
	var lifetime *int64
	if t.ExpiresAt != nil {
		from := t.CreatedAt
		if from.IsZero() {
			from = anchor.AppAt
		}
		us := t.ExpiresAt.Sub(from).Microseconds()
		lifetime = &us
	}
	return scanAPIToken(qr.QueryRow(ctx, q,
		t.ID, t.Principal, t.Email, t.Role, t.UserType, groups, t.GroupsTruncated, t.Name, hashToken(raw), createdAt, lifetime, t.MintedBy, t.RevSeq, t.Kind, t.CLISessionID, t.Sponsor, t.SponsorSince))
}

// GetAPITokenByRaw is the auth-time lookup: given a bearer string, resolve
// the LIVE token it stands for. Deliberately UNSCOPED by principal — this
// call is what authenticates the caller.
//
// SECURITY: `revoked_at IS NULL` and the not-expired test (apiTokenLive) are
// in the WHERE, not checked separately — a revoked, expired, unknown, or
// non-matching token all fail IDENTICALLY with ErrNotFound, so the boundary is
// never an oracle for "this token once existed".
func (s PG) GetAPITokenByRaw(ctx context.Context, raw string) (types.APIToken, error) {
	const q = `
		SELECT ` + apiTokenCols + `
		FROM api_tokens WHERE token_sha256 = $1 AND ` + apiTokenLive
	return scanAPIToken(s.Pool.QueryRow(ctx, q, hashToken(raw)))
}

// GetLiveAPITokenQ re-reads one token by id on q (a caller's transaction), and only while it can still
// authenticate: revoked and expired rows are ErrNotFound, as in GetAPITokenByRaw. A decision that must
// still hold the authority of the token it was made with reads it again through this, not through the
// context the request was authenticated with.
func GetLiveAPITokenQ(ctx context.Context, q Querier, id uuid.UUID) (types.APIToken, error) {
	return scanAPIToken(q.QueryRow(ctx, `SELECT `+apiTokenCols+` FROM api_tokens WHERE id = $1 AND `+apiTokenLive, id))
}

// LiveAPITokenReader is the non-transaction read of GetLiveAPITokenQ, for a re-check that holds no transaction.
// A capability interface like APITokensByIdentityLister.
type LiveAPITokenReader interface {
	GetLiveAPIToken(ctx context.Context, id uuid.UUID) (types.APIToken, error)
}

var _ LiveAPITokenReader = PG{}

// GetLiveAPIToken is GetLiveAPITokenQ on the pool: ErrNotFound once the token is revoked, expired, unknown, or
// belongs to a CLI session that has ended.
func (s PG) GetLiveAPIToken(ctx context.Context, id uuid.UUID) (types.APIToken, error) {
	return GetLiveAPITokenQ(ctx, s.Pool, id)
}

// TouchAPIToken records that id was just used. BEST EFFORT: the auth branch
// ignores the error, since failing to record a touch must never fail an
// otherwise-valid request.
//
// ponytail: one UPDATE per authenticated request; add a throttle only if a
// hot token ever makes that write volume a problem.
func (s PG) TouchAPIToken(ctx context.Context, id uuid.UUID, now time.Time) error {
	_, err := s.Pool.Exec(ctx, `UPDATE api_tokens SET last_used_at = $2 WHERE id = $1`, id, now)
	if err != nil {
		return fmt.Errorf("store: touch api token: %w", err)
	}
	return nil
}

// ListAPITokensByPrincipal returns principal's own tokens, newest first
// (self-service GET /me/tokens). Revoked rows are INCLUDED so a human can
// confirm a retired token is retired; the row carries no usable credential
// either way.
func (s PG) ListAPITokensByPrincipal(ctx context.Context, principal string) ([]types.APIToken, error) {
	const q = `
		SELECT ` + apiTokenCols + `
		FROM api_tokens WHERE principal = $1 ORDER BY created_at DESC, id`
	return queryAPITokens(ctx, s, q, principal)
}

// APITokensByIdentityLister is the indexed read behind a per-person revocation: the tokens one name
// owns under either form. An absent implementation falls back to ListAPITokensByPrincipal plus a scan of
// ListAPITokens (see ListAPITokensByIdentity for the one place the two differ).
type APITokensByIdentityLister interface {
	ListAPITokensByIdentity(ctx context.Context, name string) ([]types.APIToken, error)
}

var _ APITokensByIdentityLister = PG{}

// ListAPITokensByIdentity returns the tokens whose principal is name or whose email equals it ignoring
// case (the match IsSessionRevoked's email arm makes), revoked rows included. The principal matches come
// first, newest first, then the rows only the email names. It reads api_tokens_principal_idx and
// api_tokens_lower_email_idx (migration 0176), not the whole table. The email arm follows the session-cut
// rule (lower(sub) = lower($2)), so for non-ASCII case pairs PG lower() can differ from the scan fallback's
// strings.EqualFold. name must not be empty: "" is
// the revoke-all arm, which lists everything.
func (s PG) ListAPITokensByIdentity(ctx context.Context, name string) ([]types.APIToken, error) {
	const q = `
		SELECT ` + apiTokenCols + `
		FROM api_tokens WHERE principal = $1 OR lower(email) = lower($1)
		ORDER BY (principal = $1) DESC, created_at DESC, id`
	return queryAPITokens(ctx, s, q, name)
}

// ServiceTokenSoonestExpiry is the earliest expiry among the live API tokens of service identities, or nil when
// none has one. A token with no expiry never counts. Retiring an identity revokes its tokens, so a retired
// identity's tokens are already outside revoked_at IS NULL.
func (s PG) ServiceTokenSoonestExpiry(ctx context.Context) (*time.Time, error) {
	var soonest *time.Time
	err := s.Pool.QueryRow(ctx, `
		SELECT min(expires_at) FROM api_tokens
		WHERE kind = $1 AND starts_with(principal, $2) AND revoked_at IS NULL AND expires_at > now()`,
		types.APITokenKindAPI, types.ServicePrincipalPrefix).Scan(&soonest)
	if err != nil {
		return nil, fmt.Errorf("store: soonest service token expiry: %w", err)
	}
	return soonest, nil
}

var _ interface {
	ServiceTokenSoonestExpiry(ctx context.Context) (*time.Time, error)
} = PG{}

// ListAPITokens returns every token in the deployment, newest first (admin
// GET /tokens); revoked rows included, same reason as the self-service list.
func (s PG) ListAPITokens(ctx context.Context) ([]types.APIToken, error) {
	const q = `
		SELECT ` + apiTokenCols + `
		FROM api_tokens ORDER BY created_at DESC`
	return queryAPITokens(ctx, s, q)
}

// APITokensMintedForOthersLister is the SQL form of the minted-for-others inventory: only the tokens an
// admin minted for someone else, the filter GET /tokens?minted_for_others=true applies, so the
// deployment's finished tokens are not read to be thrown away. A capability interface like
// APITokensByPrincipalPager.
type APITokensMintedForOthersLister interface {
	ListAPITokensMintedForOthers(ctx context.Context, withFinished bool, now time.Time) ([]types.APIToken, error)
}

var _ APITokensMintedForOthersLister = PG{}

// ListAPITokensMintedForOthers returns, newest first, the tokens whose minter is set and is not their
// owner. A finished token (revoked, or expired at now) is left out unless withFinished.
func (s PG) ListAPITokensMintedForOthers(ctx context.Context, withFinished bool, now time.Time) ([]types.APIToken, error) {
	q, args := mintedForOthersQuery(withFinished, now)
	return queryAPITokens(ctx, s, q+` ORDER BY created_at DESC`, args...)
}

func mintedForOthersQuery(withFinished bool, now time.Time) (string, []any) {
	q := `
		SELECT ` + apiTokenCols + `
		FROM api_tokens WHERE COALESCE(minted_by, '') <> '' AND minted_by <> principal`
	var args []any
	if !withFinished {
		q += ` AND revoked_at IS NULL AND (expires_at IS NULL OR expires_at > $1)`
		args = append(args, now)
	}
	return q, args
}

// APITokensPager is the paged form of the deployment-wide token inventory (GET /tokens): the same two
// reads as ListAPITokens and ListAPITokensMintedForOthers, each bounded by a Page. The order is
// created_at DESC with the id as tie-break, so consecutive pages neither repeat nor skip a row.
type APITokensPager interface {
	ListAPITokensPage(ctx context.Context, p Page) ([]types.APIToken, error)
	ListAPITokensMintedForOthersPage(ctx context.Context, withFinished bool, now time.Time, p Page) ([]types.APIToken, error)
}

var _ APITokensPager = PG{}

// ListAPITokensPage is ListAPITokens bounded by p.
func (s PG) ListAPITokensPage(ctx context.Context, p Page) ([]types.APIToken, error) {
	q, args := p.appendTo(`SELECT `+apiTokenCols+` FROM api_tokens ORDER BY created_at DESC, id`, nil)
	return queryAPITokens(ctx, s, q, args...)
}

// ListAPITokensMintedForOthersPage is ListAPITokensMintedForOthers bounded by p.
func (s PG) ListAPITokensMintedForOthersPage(ctx context.Context, withFinished bool, now time.Time, p Page) ([]types.APIToken, error) {
	q, args := mintedForOthersQuery(withFinished, now)
	q, args = p.appendTo(q+` ORDER BY created_at DESC, id`, args)
	return queryAPITokens(ctx, s, q, args...)
}

// RefreshAPITokenIdentity re-stamps role, user type, and the group snapshot
// (with its completeness bit) on EVERY token principal holds — the api-token
// twin of RefreshSSHKeyRoles; OnLogin fires both so one login bounds both
// frozen credentials.
//
// SECURITY: a token's identity is frozen at mint with nothing else to refresh
// it — without this, demoting an admin leaves their wdn_ tokens authenticating
// AS AN ADMIN until explicitly revoked, and a token keeps authorizing against
// stale group memberships until a fresh mint.
//
// truncated is bound EXACTLY as passed, never defaulted or inferred: it must
// come from the login's own session-completeness signal, the same bit a fresh
// mint stamps. A NULL groups_truncated already reads as TRUNCATED downstream
// (fail closed); silently defaulting this to false would assert "these are
// all their groups" for a snapshot that isn't — the wrong direction for an
// authorization decision.
//
// identity_stamped_at moves with the role in the SAME statement, so a login
// that stamps a token's role stamps its age too, and a failed statement leaves
// that principal's tokens stale rather than half-updated. WARDYN_ROLE_STAMP_TTL
// reads it; `revoked_at IS NULL` stays in the WHERE, so a login never revives a
// revoked token (an expired one keeps its own expiry, which this never writes).
//
// Still bounded-stale, not live: the ceiling is the owner's next login (see
// docs/SSH.md §Bounds for the key lane's equivalent). No error when the
// principal holds no tokens — a zero-row UPDATE is the ordinary case.
//
// SECURITY: a token an admin minted FOR this principal (minted_by set) is
// revoked instead of re-stamped when the login's role differs from its
// stamp — its role was derived before the person's own groups were known and
// the minter saw its plaintext, so re-stamping upward would hand the minter's
// tier to whoever holds that credential. SET reads the row's OLD role, so the
// comparison is against the stamp.
func (s PG) RefreshAPITokenIdentity(ctx context.Context, principal, role, userType string, groups []string, truncated bool) error {
	g, err := marshalGroups(groups)
	if err != nil {
		return err
	}
	// One transaction, the session rows first: a CLI rotation holds its session row from its identity
	// read to its token insert, so the api_tokens UPDATE below either waits for that insert and
	// re-stamps the new token, or runs first and the rotation reads the new identity.
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return fmt.Errorf("store: begin refresh identity: %w", err)
	}
	defer db.Rollback(ctx, tx)
	// A live CLI session is re-stamped the same way: the access tokens a refresh mints carry its stamp,
	// and WARDYN_ROLE_STAMP_TTL reads its identity_stamped_at at every refresh.
	if _, err = tx.Exec(ctx,
		`UPDATE cli_sessions SET role = $1, user_type = $2, groups = $3, groups_truncated = $4, identity_stamped_at = now()
		 WHERE principal = $5 AND ended_at IS NULL`, role, userType, g, truncated, principal); err != nil {
		return fmt.Errorf("store: refresh cli session identity: %w", err)
	}
	if _, err = tx.Exec(ctx,
		`UPDATE api_tokens SET role = $1, user_type = $2, groups = $3, groups_truncated = $4,
		   identity_stamped_at = now(),
		   revoked_at = CASE WHEN minted_by IS NOT NULL AND role <> $1 THEN now() END
		 WHERE principal = $5 AND revoked_at IS NULL`,
		role, userType, g, truncated, principal); err != nil {
		return fmt.Errorf("store: refresh api token identity: %w", err)
	}
	return tx.Commit(ctx)
}

// RevokeAPIToken marks id revoked. principal scopes the UPDATE when non-empty
// (self-service: a human may only revoke their OWN token). SECURITY:
// someone else's id is ErrNotFound, not a distinguishable 403 — no existence
// leak across principals. An EMPTY principal is the ADMIN path and revokes
// anyone's.
//
// Already-revoked is ErrNotFound too (`revoked_at IS NULL` in the WHERE):
// revoke is idempotent, so a second call must not emit a second token.revoke
// audit row for an act that didn't happen.
//
// Revoking a CLI sign-in's access token ends that sign-in (reason "revoked") and revokes all of its
// tokens, through EndCLISession: a revoked access token otherwise left the session able to mint a new one
// at its next refresh, from the identity stamped when it last signed in. The token is read first, and that
// read is the authorization (a live row this principal may revoke); the end then takes the session's row
// lock, so a refresh that replaced the token in between is still ended with its new token, not turned into
// a not-found. Only a session that really has ended answers as already revoked. A cli_admin token's revoke
// ends only itself, since its session goes on.
func (s PG) RevokeAPIToken(ctx context.Context, id uuid.UUID, principal string, now time.Time) (types.APIToken, error) {
	tok, err := scanAPIToken(s.Pool.QueryRow(ctx, `
		SELECT `+apiTokenCols+` FROM api_tokens
		WHERE id = $1 AND revoked_at IS NULL AND ($2 = '' OR principal = $2)`, id, principal))
	if err != nil {
		return types.APIToken{}, err
	}
	if tok.Kind == types.APITokenKindCLIAccess && tok.CLISessionID != nil {
		_, err := s.EndCLISession(ctx, *tok.CLISessionID, "", types.CLISessionEndRevoked, now)
		if err == nil {
			tok.RevokedAt = &now
			return tok, nil
		}
		if !errors.Is(err, ErrNotFound) {
			return types.APIToken{}, err
		}
		// The session had already ended (and revoked its tokens): the plain revoke below answers
		// ErrNotFound for the revoked row, as a second revoke always has.
	}
	const q = `
		UPDATE api_tokens SET revoked_at = $2
		WHERE id = $1 AND revoked_at IS NULL AND ($3 = '' OR principal = $3)
		RETURNING ` + apiTokenCols
	return scanAPIToken(s.Pool.QueryRow(ctx, q, id, now, principal))
}

// queryAPITokens is the two token lists' shared read, via collect's rows
// loop — including the "empty, never nil" contract (the API renders these
// as `[]`, never `null`).
func queryAPITokens(ctx context.Context, s PG, q string, args ...any) ([]types.APIToken, error) {
	return collect(ctx, s.Pool, "list", "api tokens", q, args, scanAPIToken)
}

// marshalGroups encodes the group snapshot for the nullable JSONB column.
// nil marshals to SQL NULL, not 'null' or '[]': nil and empty mean different
// things to the capability resolver, and the round trip must preserve which
// was stamped.
func marshalGroups(groups []string) (any, error) {
	if groups == nil {
		return nil, nil
	}
	b, err := json.Marshal(groups)
	if err != nil {
		return nil, fmt.Errorf("store: marshal api token groups: %w", err)
	}
	return b, nil
}

// apiTokenLive is the predicate for a token that can still authenticate: not
// revoked, either without an expiry or not yet at it, on the database's clock, and, for a CLI token,
// of a CLI session that has not ended: an end that left a token unrevoked still ends it.
const apiTokenLive = `revoked_at IS NULL AND (expires_at IS NULL OR expires_at > now())
	AND (cli_session_id IS NULL OR EXISTS (SELECT 1 FROM cli_sessions cs WHERE cs.id = cli_session_id AND cs.ended_at IS NULL))`

// apiTokenCols is THE api_tokens READ column list, in scanAPIToken's order.
// The INSERT list stays spelled out separately: it names token_sha256 (never
// read back) and omits last_used_at/revoked_at (never inserted) — deriving
// one list from the other would hide that difference.
const apiTokenCols = `id, principal, email, role, user_type, groups, groups_truncated, name, created_at, last_used_at, revoked_at, expires_at, COALESCE(minted_by, ''), identity_stamped_at, rev_seq, kind, cli_session_id, sponsor, sponsor_since`

func scanAPIToken(row pgx.Row) (types.APIToken, error) {
	var t types.APIToken
	var groups []byte
	err := row.Scan(&t.ID, &t.Principal, &t.Email, &t.Role, &t.UserType, &groups, &t.GroupsTruncated, &t.Name,
		&t.CreatedAt, &t.LastUsedAt, &t.RevokedAt, &t.ExpiresAt, &t.MintedBy, &t.IdentityStampedAt, &t.RevSeq, &t.Kind, &t.CLISessionID, &t.Sponsor, &t.SponsorSince)
	if errors.Is(err, pgx.ErrNoRows) {
		return types.APIToken{}, ErrNotFound
	}
	if err != nil {
		return types.APIToken{}, fmt.Errorf("store: scan api token: %w", err)
	}
	t.Inbound = t.Kind == types.APITokenKindInbound
	if groups != nil {
		if err := json.Unmarshal(groups, &t.Groups); err != nil {
			return types.APIToken{}, fmt.Errorf("store: scan api token groups: %w", err)
		}
	}
	return t, nil
}
