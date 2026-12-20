// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/cjohnstoniv/wardyn/internal/types"
	"github.com/cjohnstoniv/wardyn/internal/workspacescan"
)

// store_sources.go — the three-tier split's tier-1 (sources library) and
// tier-2 (base-image catalog) storage, plus the workspace HYDRATE pass
// turning attachments back into the derived read-only view
// (Sources/BaseImage/Profile/Status) and the folded EffectiveRequirements.

// Sources (tier 1)

const sourceCols = `id, kind, locator, ref, name, requirements, profile, status, ` +
	`active_run_id, created_at, updated_at, runner_id`

func scanSource(row pgx.Row) (types.Source, error) {
	var src types.Source
	var kind, status string
	var reqRaw, profileRaw []byte
	err := row.Scan(&src.ID, &kind, &src.Locator, &src.Ref, &src.Name,
		&reqRaw, &profileRaw, &status, &src.ActiveRunID, &src.CreatedAt, &src.UpdatedAt, &src.RunnerID)
	if errors.Is(err, pgx.ErrNoRows) {
		return types.Source{}, ErrNotFound
	}
	if err != nil {
		return types.Source{}, fmt.Errorf("store: scan source: %w", err)
	}
	src.Kind = types.SourceKind(kind)
	src.Status = types.WorkspaceStatus(status)
	if reqRaw != nil {
		_ = json.Unmarshal(reqRaw, &src.Requirements) // fail safe to "no contract"
	}
	src.Profile = profileRaw
	return src, nil
}

// sourceRequirementsParam marshals a requirements map for a jsonb param. nil
// becomes SQL NULL (failed scan / "leave untouched" in the scan-seed CASE
// below); a non-nil-but-empty map marshals to real "{}" so a legitimate
// no-op scan still rebuilds the scan_seeded subset.
func sourceRequirementsParam(m map[string]types.WorkspaceRequirement) []byte {
	b, _ := jsonOrNull(m, m == nil).([]byte)
	return b
}

// UpsertSource inserts a library source or returns the existing row with the
// same identity (kind, locator, ref, runner_id) — ONE statement, no
// read-then-write race: the unique index IS the dedupe rule (0247: a NULL
// runner_id is the nil uuid in it, so an unbound path stays one row). Identity fields must arrive
// CANONICALIZED (the api layer owns that) — the store stores what it is given.
func (s PG) UpsertSource(ctx context.Context, src types.Source) (types.Source, error) {
	q := `
		INSERT INTO sources (` + sourceCols + `)
		VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12)
		ON CONFLICT (kind, locator, ref, (COALESCE(runner_id, '00000000-0000-0000-0000-000000000000'::uuid)))
		DO UPDATE SET updated_at = now()
		RETURNING ` + sourceCols
	return scanSource(s.Pool.QueryRow(ctx, q,
		src.ID, string(src.Kind), src.Locator, src.Ref, src.Name,
		sourceRequirementsParam(src.Requirements), workspaceProfileParam(src.Profile), string(src.Status),
		src.ActiveRunID, src.CreatedAt, src.UpdatedAt, src.RunnerID,
	))
}

// GetSource returns the source for id, or ErrNotFound.
func (s PG) GetSource(ctx context.Context, id uuid.UUID) (types.Source, error) {
	return scanSource(s.Pool.QueryRow(ctx, `SELECT `+sourceCols+` FROM sources WHERE id = $1`, id))
}

// GetSourcesByIDs returns the sources for ids in ONE query, keyed by id — the
// hydrate pass's bulk read. Missing ids are simply absent (a dangling
// attachment contributes nothing; fold and mount-gate each handle it).
func (s PG) GetSourcesByIDs(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]types.Source, error) {
	out := make(map[uuid.UUID]types.Source, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	srcs, err := collect(ctx, s.Pool, "list", "sources by id",
		`SELECT `+sourceCols+` FROM sources WHERE id = ANY($1)`, []any{ids}, scanSource)
	if err != nil {
		return nil, err
	}
	for _, src := range srcs {
		out[src.ID] = src
	}
	return out, nil
}

// ListSources returns the whole library, newest first.
func (s PG) ListSources(ctx context.Context) ([]types.Source, error) {
	return collect(ctx, s.Pool, "list", "sources",
		`SELECT `+sourceCols+` FROM sources ORDER BY created_at DESC, id DESC`, nil, scanSource)
}

// UpdateSourceConfig replaces a source's operator-editable fields (name,
// requirements) — scoped, never touching scan-owned columns.
func (s PG) UpdateSourceConfig(ctx context.Context, id uuid.UUID, name string, reqs map[string]types.WorkspaceRequirement) (types.Source, error) {
	return scanSource(s.Pool.QueryRow(ctx, `
		UPDATE sources SET name=$1, requirements=$2, updated_at=now()
		WHERE id=$3 RETURNING `+sourceCols,
		name, sourceRequirementsParam(reqs), id))
}

// WorkspacesAttaching returns the names of workspaces whose attachments
// reference source id — the loud half of delete-in-use (one GIN probe on
// workspaces_attachments_gin). DELETE refuses with these names rather than
// silently orphaning a workspace to a source that no longer exists.
func (s PG) WorkspacesAttaching(ctx context.Context, id uuid.UUID) ([]string, error) {
	return collect(ctx, s.Pool, "list", "workspaces attaching", `
		SELECT name FROM workspaces
		WHERE attachments @> jsonb_build_array(jsonb_build_object('source_id', $1::text))
		ORDER BY name`, []any{id.String()}, scanName)
}

// scanName scans a single "name" column — the shape of the two
// delete-in-use existence checks (WorkspacesAttaching, WorkspacesUsingBaseImage).
func scanName(row pgx.Row) (string, error) {
	var n string
	err := row.Scan(&n)
	return n, err
}

// workspacesOrphanedBySource returns workspaces whose attachments consist
// ENTIRELY of source id — detaching would empty attachments to '[]', which
// hydrateWorkspace reads as the PRE-SPLIT marker and falls back to the stale
// legacy `sources` column, silently un-deleting the source (STORE-1). A
// workspace with an ephemeral attachment alongside this source is excluded
// (attachments stays non-empty).
func workspacesOrphanedBySource(ctx context.Context, q Querier, id uuid.UUID) ([]string, error) {
	return collect(ctx, q, "list", "workspaces orphaned by source detach", `
		SELECT name FROM workspaces
		WHERE attachments @> jsonb_build_array(jsonb_build_object('source_id', $1::text))
		  AND NOT EXISTS (
		    SELECT 1 FROM jsonb_array_elements(attachments) e
		    WHERE e->>'source_id' IS DISTINCT FROM $1::text
		  )
		ORDER BY name`, []any{id.String()}, scanName)
}

// DeleteSource removes a library source and returns the names of the workspaces it detached,
// sorted. detach=true strips every workspace attachment referencing it (?force=1) UNLESS that would
// leave a workspace with zero attachments (workspacesOrphanedBySource) — '[]' must stay
// unreachable (STORE-1). The check, the detach and the delete are one transaction: the names are
// the rows the detach changed, so an attach that landed after the caller's own listing is named
// too, and a delete that fails leaves every workspace attached. An attach committed after the
// check still narrows, never closes (STORE-2), the race; same residual race as the detach=false
// path below, which detaches nothing and names no workspace.
func (s PG) DeleteSource(ctx context.Context, id uuid.UUID, detach bool) ([]string, error) {
	if detach {
		var detached []string
		err := s.inTx(ctx, func(tx Querier) error {
			orphaned, err := workspacesOrphanedBySource(ctx, tx, id)
			if err != nil {
				return fmt.Errorf("store: check source detach: %w", err)
			}
			if len(orphaned) > 0 {
				return fmt.Errorf("%w: force-deleting would leave workspace(s) with no attachments: %s",
					ErrConflict, strings.Join(orphaned, ", "))
			}
			if detached, err = collect(ctx, tx, "detach", "source", `
				WITH d AS (
					UPDATE workspaces
					SET attachments = COALESCE((
						SELECT jsonb_agg(e) FROM jsonb_array_elements(attachments) e
						WHERE e->>'source_id' IS DISTINCT FROM $1
					), '[]'::jsonb), updated_at = now()
					WHERE attachments @> jsonb_build_array(jsonb_build_object('source_id', $1::text))
					RETURNING name
				)
				SELECT name FROM d ORDER BY name`, []any{id.String()}, scanName); err != nil {
				return err
			}
			tag, err := tx.Exec(ctx, `DELETE FROM sources WHERE id=$1`, id)
			if err != nil {
				return fmt.Errorf("store: delete source: %w", err)
			}
			if tag.RowsAffected() == 0 {
				return ErrNotFound
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		return detached, nil
	}
	// Non-force: NOT EXISTS runs atomically WITH the DELETE, narrowing — not
	// closing (STORE-2) — the race against a concurrent attach still open
	// under READ COMMITTED. Zero rows affected means "still attached" or "no
	// such id"; the follow-up probe only picks which honest error to report.
	tag, err := s.Pool.Exec(ctx, `
		DELETE FROM sources WHERE id=$1 AND NOT EXISTS (
			SELECT 1 FROM workspaces
			WHERE attachments @> jsonb_build_array(jsonb_build_object('source_id', $1::text))
		)`, id)
	if err != nil {
		return nil, fmt.Errorf("store: delete source: %w", err)
	}
	if tag.RowsAffected() == 0 {
		var exists bool
		if perr := s.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM sources WHERE id=$1)`, id).Scan(&exists); perr != nil {
			return nil, fmt.Errorf("store: probe source existence: %w", perr)
		}
		if !exists {
			return nil, ErrNotFound
		}
		return nil, ErrConflict
	}
	return []string{}, nil
}

// ClaimSourceActiveRun fences a source's in-flight scan run, mirroring
// ClaimWorkspaceActiveRun. Returns ErrConflict when another run holds the slot.
func (s PG) ClaimSourceActiveRun(ctx context.Context, id, runID uuid.UUID) error {
	tag, err := s.Pool.Exec(ctx, `
		UPDATE sources SET active_run_id=$2, status='scanning', updated_at=now()
		WHERE id=$1 AND active_run_id IS NULL`, id, runID)
	if err != nil {
		return fmt.Errorf("store: claim source run: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrConflict
	}
	return nil
}

// ClearSourceActiveRun releases the fence (idempotent; only the named run's
// claim is cleared, so a stale clear can't stomp a newer claim).
func (s PG) ClearSourceActiveRun(ctx context.Context, id, runID uuid.UUID) error {
	_, err := s.Pool.Exec(ctx, `
		UPDATE sources SET active_run_id=NULL, updated_at=now()
		WHERE id=$1 AND active_run_id=$2`, id, runID)
	if err != nil {
		return fmt.Errorf("store: clear source run: %w", err)
	}
	return nil
}

// sourceScanRebuild is the provenance-aware requirements REBUILD both writers
// below share ($4 = scan seed): NULL leaves the contract untouched; otherwise
// the seed replaces the scan_seeded subset outright (a name a rescan no
// longer finds is DROPPED) while every non-scan_seeded row an operator set
// survives via jsonb_object_agg concatenated onto the seed's LEFT.
const sourceScanRebuild = `requirements = CASE WHEN $4::jsonb IS NULL THEN requirements ELSE $4::jsonb || COALESCE(
		    (SELECT jsonb_object_agg(k, v) FROM jsonb_each(COALESCE(requirements,'{}'::jsonb)) e(k,v)
		      WHERE e.v->>'provenance' IS DISTINCT FROM 'scan_seeded'), '{}'::jsonb) END`

// The two scan-result writes: ONE static literal per path, selected in Go
// rather than interpolating the fence into SQL (same rule
// qAddApprovedEgressDecision / qAddDeniedEgressDecision keep) — each stays a
// single auditable query. The fence differs TWICE: the fenced write is gated
// on the claim ($5) and releases it, while the unfenced path never claimed a
// slot and must not clear one it never took.
const qSetSourceScanResultFenced = `
		UPDATE sources
		SET profile=$1, status=$2, ` + sourceScanRebuild + `,
		    active_run_id=NULL, updated_at=now()
		WHERE id=$3 AND active_run_id=$5
		RETURNING ` + sourceCols

const qSetSourceScanResultUnfenced = `
		UPDATE sources
		SET profile=$1, status=$2, ` + sourceScanRebuild + `,
		    updated_at=now()
		WHERE id=$3
		RETURNING ` + sourceCols

// SetSourceScanResult persists a scan outcome FENCED on the claiming run: only
// the run holding active_run_id may write, so a stale upload from a
// superseded run can never clobber a fresher result. `seed` rebuilds the
// scan_seeded subset of requirements (provenance-aware, see
// sourceScanRebuild); NULL (failed scan) leaves the contract untouched, while
// a non-nil empty seed still rebuilds — see sourceRequirementsParam.
func (s PG) SetSourceScanResult(ctx context.Context, id uuid.UUID, profile []byte, status types.WorkspaceStatus, runID uuid.UUID, seed map[string]types.WorkspaceRequirement) (types.Source, error) {
	return scanSource(s.Pool.QueryRow(ctx, qSetSourceScanResultFenced,
		profile, string(status), id, sourceRequirementsParam(seed), runID))
}

// SetSourceScanResultUnfenced persists a SYNCHRONOUS (inline local_dir) scan,
// which never claimed a run slot to fence against. Same provenance-aware
// rebuild semantics as the fenced writer (sourceScanRebuild).
func (s PG) SetSourceScanResultUnfenced(ctx context.Context, id uuid.UUID, profile []byte, status types.WorkspaceStatus, seed map[string]types.WorkspaceRequirement) (types.Source, error) {
	return scanSource(s.Pool.QueryRow(ctx, qSetSourceScanResultUnfenced,
		profile, string(status), id, sourceRequirementsParam(seed)))
}

// Base images (tier 2)

const baseImageCols = `id, kind, name, image, steps, created_at, updated_at,
	check_status, check_attempt, check_deadline, check_reason, accepted_arches, checked_at, registered_by`

func scanBaseImage(row pgx.Row) (types.BaseImageEntry, error) {
	var b types.BaseImageEntry
	var stepsRaw []byte
	var (
		status    *string
		attempt   *uuid.UUID
		deadline  *time.Time
		reason    string
		arches    []string
		checkedAt *time.Time
	)
	err := row.Scan(&b.ID, &b.Kind, &b.Name, &b.Image, &stepsRaw, &b.CreatedAt, &b.UpdatedAt,
		&status, &attempt, &deadline, &reason, &arches, &checkedAt, &b.RegisteredBy)
	if errors.Is(err, pgx.ErrNoRows) {
		return types.BaseImageEntry{}, ErrNotFound
	}
	if err != nil {
		return types.BaseImageEntry{}, fmt.Errorf("store: scan base image: %w", err)
	}
	if stepsRaw != nil {
		_ = json.Unmarshal(stepsRaw, &b.Steps)
	}
	if status != nil { // only a prewrapped row has a check (0237's CHECK)
		b.Check = &types.BaseImageCheck{Status: *status, Reason: reason, AcceptedArches: arches, CheckedAt: checkedAt}
		if attempt != nil {
			b.Check.Attempt = *attempt
		}
		if deadline != nil {
			b.Check.Deadline = *deadline
		}
	}
	return b, nil
}

// PrewrappedCheckWindow is how long a prewrapped image's registration check attempt counts: the check pods'
// own cluster deadline (ten minutes) plus time to pull and publish. A checking row past it reads as interrupted.
const PrewrappedCheckWindow = 12 * time.Minute

// UpsertBaseImage inserts a catalog image or returns the row with the same
// identity (kind, image, steps) — the identity index is the dedupe rule, over a
// digest of the steps (0284), so steps of any size fit its key. The
// CHECK constraint refuses 'recommended' structurally: that build is derived
// per-workspace and has no catalog identity.
//
// A new prewrapped row starts its first check: b.Check.Attempt is stored with status checking and a deadline
// PrewrappedCheckWindow from the database's clock. An identity hit returns the existing row and its check
// unchanged (the caller compares Check.Attempt to tell the two apart); a retry goes through ClaimImageCheck.
//
// An identity hit does NOT touch name, deliberately: this upsert is also the
// PASSTHROUGH path a workspace/run resolves its base-image spec through,
// which always derives an auto-placeholder name — applying EXCLUDED.name
// unconditionally would silently rename an operator's custom-named row back
// to that placeholder. See UpdateBaseImageName for the rename path.
func (s PG) UpsertBaseImage(ctx context.Context, b types.BaseImageEntry) (types.BaseImageEntry, error) {
	var steps []byte
	if len(b.Steps) > 0 {
		steps, _ = json.Marshal(b.Steps)
	}
	var attempt *uuid.UUID
	if b.Kind == types.BaseImageKindPrewrapped && b.Check != nil {
		attempt = &b.Check.Attempt
	}
	q := `
		INSERT INTO base_images (id, kind, name, image, steps, created_at, updated_at,
			check_status, check_attempt, check_deadline)
		VALUES ($1,$2,$3,$4,$5,$6,$7,
			CASE WHEN $8::uuid IS NULL THEN NULL ELSE 'checking' END, $8,
			CASE WHEN $8::uuid IS NULL THEN NULL ELSE clock_timestamp() + make_interval(secs => $9) END)
		ON CONFLICT (kind, image, (sha256(jsonb_send(COALESCE(steps, '[]'::jsonb))))) DO UPDATE SET updated_at = now()
		RETURNING ` + baseImageCols
	return scanBaseImage(s.Pool.QueryRow(ctx, q,
		b.ID, b.Kind, b.Name, b.Image, steps, b.CreatedAt, b.UpdatedAt, attempt, PrewrappedCheckWindow.Seconds()))
}

// ClaimImageCheck starts a new check attempt on a prewrapped row, for "Check again". The row is locked and the
// decision is made on it with the database's current time (clock_timestamp(), not the transaction's start):
// it is eligible when refused, or checking past its deadline. Anything else (ready, a live attempt, another
// kind) returns the row with ErrConflict and changes nothing, so two concurrent retries start one attempt.
// The caller starts pods only after this returns nil (the claim is committed).
func (s PG) ClaimImageCheck(ctx context.Context, id, attempt uuid.UUID) (types.BaseImageEntry, error) {
	return s.lockedImageCheck(ctx, id, "claim", func(b types.BaseImageEntry, now time.Time) bool {
		return b.Kind == types.BaseImageKindPrewrapped && b.Check != nil &&
			(b.Check.Status == types.BaseImageCheckRefused ||
				(b.Check.Status == types.BaseImageCheckChecking && !b.Check.Deadline.After(now)))
	}, `UPDATE base_images SET check_status='checking', check_attempt=$2,
			check_deadline=clock_timestamp() + make_interval(secs => $3),
			check_reason='', accepted_arches='{}', checked_at=NULL
		WHERE id=$1 RETURNING `+baseImageCols, attempt, PrewrappedCheckWindow.Seconds())
}

// FinishImageCheck publishes an attempt's one aggregate verdict (ready with the accepted architectures, or
// refused with a reason). It is written only when the locked row still has this image, this attempt, status
// checking and a deadline after the database's current time; otherwise it returns ErrConflict and changes
// nothing, so a stale, late or expired attempt never touches the row or any other.
func (s PG) FinishImageCheck(ctx context.Context, id uuid.UUID, image string, attempt uuid.UUID, status, reason string, arches []string) (types.BaseImageEntry, error) {
	if arches == nil {
		arches = []string{}
	}
	return s.lockedImageCheck(ctx, id, "finish", finishImageCheckEligible(image, attempt), finishImageCheckSQL, status, reason, arches)
}

// finishImageCheckEligible is FinishImageCheck's rule on the locked row: the row still has this image and this
// attempt, is checking, and its deadline is after the database's current time.
func finishImageCheckEligible(image string, attempt uuid.UUID) func(types.BaseImageEntry, time.Time) bool {
	return func(b types.BaseImageEntry, now time.Time) bool {
		return b.Image == image && b.Check != nil && b.Check.Attempt == attempt &&
			b.Check.Status == types.BaseImageCheckChecking && b.Check.Deadline.After(now)
	}
}

const finishImageCheckSQL = `UPDATE base_images SET check_status=$2, check_reason=$3, accepted_arches=$4, checked_at=clock_timestamp()
		WHERE id=$1 RETURNING ` + baseImageCols

// lockedImageCheck is ClaimImageCheck's and FinishImageCheck's one short transaction: lock the row, read the
// database's time after the lock is held, decide, and only then update. No external work runs inside it.
func (s PG) lockedImageCheck(ctx context.Context, id uuid.UUID, what string, eligible func(types.BaseImageEntry, time.Time) bool, update string, args ...any) (types.BaseImageEntry, error) {
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return types.BaseImageEntry{}, fmt.Errorf("store: begin image check %s tx: %w", what, err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // best-effort on the failure path
	out, err := lockedImageCheckQ(ctx, tx, id, what, eligible, update, args...)
	if err != nil {
		return out, err
	}
	if err := tx.Commit(ctx); err != nil {
		return types.BaseImageEntry{}, fmt.Errorf("store: commit image check %s: %w", what, err)
	}
	return out, nil
}

// lockedImageCheckQ is lockedImageCheck's body on tx (a pgx.Tx the caller commits): lock the row, read the clock,
// decide, update. A refusal returns ErrConflict with the row as locked, and wrote nothing.
func lockedImageCheckQ(ctx context.Context, tx Querier, id uuid.UUID, what string, eligible func(types.BaseImageEntry, time.Time) bool, update string, args ...any) (types.BaseImageEntry, error) {
	b, err := scanBaseImage(tx.QueryRow(ctx, `SELECT `+baseImageCols+` FROM base_images WHERE id=$1 FOR UPDATE`, id))
	if err != nil {
		return types.BaseImageEntry{}, err
	}
	var now time.Time
	if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return types.BaseImageEntry{}, fmt.Errorf("store: image check %s clock: %w", what, err)
	}
	if !eligible(b, now) {
		return b, ErrConflict
	}
	out, err := scanBaseImage(tx.QueryRow(ctx, update, append([]any{id}, args...)...))
	if err != nil {
		return types.BaseImageEntry{}, fmt.Errorf("store: image check %s: %w", what, err)
	}
	return out, nil
}

// LiveImageCheckAttempts returns the attempt IDs of prewrapped rows still checking within their deadline, and every
// attempt a service registration's work row still names (whatever its base-image row says now): the orphan sweep
// spares the check pods and policies carrying one of these, and reclaims every other check object. A work row's
// attempt belongs to the service check's own fenced reaper until that reaper releases the row.
func (s PG) LiveImageCheckAttempts(ctx context.Context) (map[uuid.UUID]bool, error) {
	ids, err := collect(ctx, s.Pool, "list", "live image check attempts",
		`SELECT check_attempt FROM base_images WHERE check_status='checking' AND check_deadline > clock_timestamp()
		 UNION SELECT attempt FROM service_image_check_work`,
		nil, func(row pgx.Row) (uuid.UUID, error) {
			var id uuid.UUID
			return id, row.Scan(&id)
		})
	if err != nil {
		return nil, err
	}
	out := make(map[uuid.UUID]bool, len(ids))
	for _, id := range ids {
		out[id] = true
	}
	return out, nil
}

// UpdateBaseImageName renames a catalog base-image row — the explicit, scoped
// rename path, mirroring UpdateSourceConfig above. handleCreateBaseImage is
// the only caller, on an identity hit where the REQUEST carried an explicit
// name (never via UpsertBaseImage's own conflict clause — see its doc).
func (s PG) UpdateBaseImageName(ctx context.Context, id uuid.UUID, name string) (types.BaseImageEntry, error) {
	return scanBaseImage(s.Pool.QueryRow(ctx, `
		UPDATE base_images SET name=$1, updated_at=now()
		WHERE id=$2 RETURNING `+baseImageCols,
		name, id))
}

// GetBaseImage returns the catalog row for id, or ErrNotFound.
func (s PG) GetBaseImage(ctx context.Context, id uuid.UUID) (types.BaseImageEntry, error) {
	return scanBaseImage(s.Pool.QueryRow(ctx, `SELECT `+baseImageCols+` FROM base_images WHERE id=$1`, id))
}

// GetBaseImageByRef returns the catalog row of kind with no steps that image names, or ErrNotFound: a workspace
// naming a prewrapped image by its ref attaches that row, never creates one. An image pinned by digest also names
// a row of the same repository and digest under another tag or none, the row spelled exactly as image first
// (types.PrewrappedRowFor says which of several); any other image names only the row spelled exactly so.
func (s PG) GetBaseImageByRef(ctx context.Context, kind, image string) (types.BaseImageEntry, error) {
	_, digest, pinned := types.DigestIdentity(image)
	if !pinned {
		return scanBaseImage(s.Pool.QueryRow(ctx, `SELECT `+baseImageCols+` FROM base_images
			WHERE kind=$1 AND image=$2 AND COALESCE(steps, '[]'::jsonb) = '[]'::jsonb`, kind, image))
	}
	// A digest is lower-case hex, so it holds no LIKE wildcard.
	rows, err := collect(ctx, s.Pool, "get", "base images by digest", `SELECT `+baseImageCols+` FROM base_images
		WHERE kind=$1 AND image LIKE ('%@' || $2::text) AND COALESCE(steps, '[]'::jsonb) = '[]'::jsonb`,
		[]any{kind, digest}, scanBaseImage)
	if err != nil {
		return types.BaseImageEntry{}, err
	}
	b, ok := types.PrewrappedRowFor(image, rows)
	if !ok {
		return types.BaseImageEntry{}, ErrNotFound
	}
	return b, nil
}

// GetBaseImagesByIDs is hydrateAll's own batched read, not a Store-interface
// method — its only caller is inside this package. Returns the base images
// for ids in ONE query, keyed by id, mirroring GetSourcesByIDs. Missing ids
// are simply absent (hydrateWorkspace leaves BaseImage nil for them).
func (s PG) GetBaseImagesByIDs(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]types.BaseImageEntry, error) {
	out := make(map[uuid.UUID]types.BaseImageEntry, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	imgs, err := collect(ctx, s.Pool, "list", "base images by id",
		`SELECT `+baseImageCols+` FROM base_images WHERE id = ANY($1)`, []any{ids}, scanBaseImage)
	if err != nil {
		return nil, err
	}
	for _, img := range imgs {
		out[img.ID] = img
	}
	return out, nil
}

// ListBaseImages returns the whole catalog, newest first.
func (s PG) ListBaseImages(ctx context.Context) ([]types.BaseImageEntry, error) {
	return collect(ctx, s.Pool, "list", "base images",
		`SELECT `+baseImageCols+` FROM base_images ORDER BY created_at DESC, id DESC`, nil, scanBaseImage)
}

// WorkspacesUsingBaseImage is the catalog's delete-in-use check.
func (s PG) WorkspacesUsingBaseImage(ctx context.Context, id uuid.UUID) ([]string, error) {
	return collect(ctx, s.Pool, "list", "workspaces using base image",
		`SELECT name FROM workspaces WHERE base_image_id=$1 ORDER BY name`, []any{id}, scanName)
}

// DeleteBaseImage removes a catalog row and returns the names of the workspaces it detached,
// sorted; detach=true drops every workspace reference first (falling back to the derived recommended
// build — NULL is the marker, so "detach" is honest, not destructive), in one transaction with the
// delete, so a delete that fails leaves every workspace on the image. detach=false detaches nothing
// and mirrors DeleteSource's residual race (STORE-2): a concurrent commit between the NOT EXISTS
// check and delete is instead caught by the base_image_id FK (0031:61), surfacing as 23503 — mapped
// to ErrConflict below.
func (s PG) DeleteBaseImage(ctx context.Context, id uuid.UUID, detach bool) ([]string, error) {
	if detach {
		var detached []string
		err := s.inTx(ctx, func(tx Querier) error {
			var err error
			if detached, err = collect(ctx, tx, "detach", "base image", `
				WITH d AS (
					UPDATE workspaces SET base_image_id=NULL, updated_at=now() WHERE base_image_id=$1 RETURNING name
				)
				SELECT name FROM d ORDER BY name`, []any{id}, scanName); err != nil {
				return err
			}
			tag, err := tx.Exec(ctx, `DELETE FROM base_images WHERE id=$1`, id)
			if err != nil {
				// A workspace pointed at the image after the detach and committed first: the FK
				// refuses the delete, and the rollback puts the detached workspaces back.
				var pgErr *pgconn.PgError
				if errors.As(err, &pgErr) && pgErr.Code == "23503" {
					return ErrConflict
				}
				return fmt.Errorf("store: delete base image: %w", err)
			}
			if tag.RowsAffected() == 0 {
				return ErrNotFound
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		return detached, nil
	}
	// Non-force: same narrowed-not-closed guarantee as DeleteSource (STORE-2).
	// Zero rows affected means "still in use" or "no such id"; the follow-up
	// probe only picks which honest error to report.
	tag, err := s.Pool.Exec(ctx, `
		DELETE FROM base_images WHERE id=$1 AND NOT EXISTS (
			SELECT 1 FROM workspaces WHERE base_image_id=$1
		)`, id)
	if err != nil {
		// The residual race the doc above admits: caught by the FK (0031:61)
		// instead of NOT EXISTS — map to the same clean 409, not a raw 500.
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23503" {
			return nil, ErrConflict
		}
		return nil, fmt.Errorf("store: delete base image: %w", err)
	}
	if tag.RowsAffected() == 0 {
		var exists bool
		if perr := s.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM base_images WHERE id=$1)`, id).Scan(&exists); perr != nil {
			return nil, fmt.Errorf("store: probe base image existence: %w", perr)
		}
		if !exists {
			return nil, ErrNotFound
		}
		return nil, ErrConflict
	}
	return []string{}, nil
}

// The verify-approve merge writer

// MergeWorkspaceRequirements ADDS rows to a workspace's requirements overlay
// atomically (`jsonb ||`), so a concurrent edit can never be clobbered by
// read-modify-write. The WHERE clause enforces the same key-count cap the PUT
// endpoint does, evaluated on the POST-merge total so a multi-key merge can't
// overshoot it in one jump; at the cap it returns ErrConflict.
func (s PG) MergeWorkspaceRequirements(ctx context.Context, id uuid.UUID, add map[string]types.WorkspaceRequirement) (types.Workspace, error) {
	if len(add) == 0 {
		return s.GetWorkspace(ctx, id)
	}
	patch, err := json.Marshal(add)
	if err != nil {
		return types.Workspace{}, fmt.Errorf("store: marshal requirements patch: %w", err)
	}
	ws, err := scanWorkspace(s.Pool.QueryRow(ctx, `
		UPDATE workspaces
		SET requirements = COALESCE(requirements, '{}'::jsonb) || $2::jsonb, updated_at = now()
		WHERE id = $1
		  AND (SELECT count(*) FROM jsonb_object_keys(COALESCE(requirements, '{}'::jsonb) || $2::jsonb)) <= 256
		RETURNING `+wsReadCols, id, patch))
	if errors.Is(err, ErrNotFound) {
		// Distinguish "no such workspace" from "cap reached" for the caller.
		_, gerr := s.GetWorkspace(ctx, id)
		return types.Workspace{}, missReadErr(gerr, ErrConflict, "workspace after a requirements merge missed")
	}
	if err != nil {
		return types.Workspace{}, err
	}
	return s.hydrated(ctx, ws)
}

// RecordPromoter lands a recorded run's promoted egress hosts and the run's EgressPromoted marker in ONE
// guarded statement, so two promotions racing from the same recording never leave the marker out of step with the
// requirements that landed. A capability interface for the reason Pager gives.
type RecordPromoter interface {
	// PromoteWorkspaceEgress merges add into the requirements overlay (the cap MergeWorkspaceRequirements enforces)
	// and sets egress_promoted on the task's entry, only while that entry is still `recorded` for runID. It returns
	// applied=false (no error) when the entry changed, and ErrConflict when the merge would pass the cap.
	PromoteWorkspaceEgress(ctx context.Context, id uuid.UUID, taskKey string, runID uuid.UUID, add map[string]types.WorkspaceRequirement) (types.Workspace, bool, error)
}

var _ RecordPromoter = PG{}

// PromoteWorkspaceEgress is RecordPromoter.PromoteWorkspaceEgress. The marker is set in place (jsonb_set), never
// rewritten from a copy read earlier, so the statement is the only writer a losing request has and it writes nothing.
func (s PG) PromoteWorkspaceEgress(ctx context.Context, id uuid.UUID, taskKey string, runID uuid.UUID, add map[string]types.WorkspaceRequirement) (types.Workspace, bool, error) {
	patch, err := json.Marshal(add)
	if err != nil {
		return types.Workspace{}, false, fmt.Errorf("store: marshal requirements patch: %w", err)
	}
	const guard = `record_results -> ($2::text) ->> 'status' = 'recorded' AND record_results -> ($2::text) ->> 'run_id' = $3::text`
	ws, err := scanWorkspace(s.Pool.QueryRow(ctx, `
		UPDATE workspaces
		SET requirements = COALESCE(requirements, '{}'::jsonb) || $4::jsonb,
			record_results = jsonb_set(record_results, ARRAY[$2::text, 'egress_promoted'], 'true'::jsonb),
			updated_at = now()
		WHERE id = $1 AND `+guard+`
		  AND (SELECT count(*) FROM jsonb_object_keys(COALESCE(requirements, '{}'::jsonb) || $4::jsonb)) <= 256
		RETURNING `+wsReadCols, id, taskKey, runID.String(), patch))
	if errors.Is(err, ErrNotFound) {
		// A miss is the entry having changed, the cap, or no such workspace: the guard alone tells the first from the cap.
		var held bool
		if perr := s.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM workspaces WHERE id = $1 AND `+guard+`)`,
			id, taskKey, runID.String()).Scan(&held); perr != nil {
			return types.Workspace{}, false, fmt.Errorf("store: probe promoted record entry: %w", perr)
		}
		if held {
			return types.Workspace{}, false, ErrConflict
		}
		ws, gerr := s.GetWorkspace(ctx, id)
		if gerr != nil {
			return types.Workspace{}, false, gerr
		}
		return ws, false, nil
	}
	if err != nil {
		return types.Workspace{}, false, err
	}
	ws, err = s.hydrated(ctx, ws)
	if err != nil {
		return types.Workspace{}, false, err
	}
	return ws, true, nil
}

// missReadErr is the error for a guarded write that matched no row, given the error of the read that
// follows it: no error means the row exists, so the guard refused it (held); a missing row is
// ErrNotFound; any other read failure is returned as itself, so a transient fault is not reported as a
// row that is gone.
func missReadErr(gerr, held error, what string) error {
	switch {
	case gerr == nil:
		return held
	case errors.Is(gerr, ErrNotFound):
		return ErrNotFound
	}
	return fmt.Errorf("store: read %s: %w", what, gerr)
}

// Hydration: attachments → the derived view

// hydrated materializes a workspace's derived read-only view. Post-split rows
// (composition in ATTACHMENTS) get Sources/BaseImage/Profile/Status computed
// from the attached rows and catalog; pre-split rows (attachments empty) pass
// through EXACTLY as stored — the migration's byte-identical guarantee.
// EffectiveRequirements is folded in BOTH cases.
func (s PG) hydrated(ctx context.Context, ws types.Workspace) (types.Workspace, error) {
	out, err := s.hydrateAll(ctx, []types.Workspace{ws})
	if err != nil {
		return types.Workspace{}, err
	}
	return out[0], nil
}

// hydrateAll is the bulk form: ONE sources query and ONE base-images query for
// the union across every workspace, since per-row queries would multiply a
// hot path (run-create/preflight already full-lists workspaces).
// ponytail: recomputed per read; a profile_cache column keyed on source
// versions is the upgrade path if merges ever show hot.
func (s PG) hydrateAll(ctx context.Context, wss []types.Workspace) ([]types.Workspace, error) {
	sourceIDs := map[uuid.UUID]struct{}{}
	imageIDs := map[uuid.UUID]struct{}{}
	for i := range wss {
		for _, att := range wss[i].Attachments {
			if att.SourceID != nil {
				sourceIDs[*att.SourceID] = struct{}{}
			}
		}
		if wss[i].BaseImageID != nil {
			imageIDs[*wss[i].BaseImageID] = struct{}{}
		}
	}
	var sources map[uuid.UUID]types.Source
	if len(sourceIDs) > 0 {
		ids := make([]uuid.UUID, 0, len(sourceIDs))
		for id := range sourceIDs {
			ids = append(ids, id)
		}
		var err error
		if sources, err = s.GetSourcesByIDs(ctx, ids); err != nil {
			return nil, err
		}
	}
	var images map[uuid.UUID]types.BaseImageEntry
	if len(imageIDs) > 0 {
		ids := make([]uuid.UUID, 0, len(imageIDs))
		for id := range imageIDs {
			ids = append(ids, id)
		}
		var err error
		if images, err = s.GetBaseImagesByIDs(ctx, ids); err != nil {
			return nil, err
		}
	}

	for i := range wss {
		hydrateWorkspace(&wss[i], sources, images)
	}
	return wss, nil
}

// hydrateWorkspace derives one workspace's view in place. Pure over its inputs.
func hydrateWorkspace(ws *types.Workspace, sources map[uuid.UUID]types.Source, images map[uuid.UUID]types.BaseImageEntry) {
	// The fold runs for EVERY row: pre-split rows get the overlay identity.
	ws.EffectiveRequirements = types.FoldWorkspaceContract(ws.Attachments, sources, ws.Requirements)

	if len(ws.Attachments) == 0 {
		// Pre-split row: the embedded columns are still the truth; the derived
		// mirrors keep rendering it for single-source consumers.
		deriveWorkspaceMirrors(ws)
		return
	}

	derived := make([]types.WorkspaceSource, 0, len(ws.Attachments))
	profiles := make([]workspacescan.WorkspaceProfile, 0, len(ws.Attachments))
	identities := make([]string, 0, len(ws.Attachments)) // profiles[i]'s source locator, for MergeProfiles attribution
	status := types.WorkspaceScanned                     // ephemeral-only ⇒ scanned (nothing to scan)
	sawSource := false
	for _, att := range ws.Attachments {
		if att.Ephemeral || att.SourceID == nil {
			derived = append(derived, types.WorkspaceSource{
				Type: types.WorkspaceSourceTypeEphemeral, Target: att.Target,
			})
			continue
		}
		src, found := sources[*att.SourceID]
		if !found {
			// Dangling: contributes nothing here; the mount gate surfaces it
			// loudly. Status reads error — a run against it WILL fail.
			status = types.WorkspaceError
			continue
		}
		sawSource = true
		switch src.Kind {
		case types.SourceLocalDir:
			derived = append(derived, types.WorkspaceSource{
				Type: types.WorkspaceSourceTypeLocalDir, Path: src.Locator, RunnerID: src.RunnerID,
				Target: att.Target, Writable: att.Writable, Overrides: att.Overrides,
			})
		case types.SourceRepo:
			derived = append(derived, types.WorkspaceSource{
				Type: types.WorkspaceSourceTypeRepo, Source: src.Locator,
				Ref: src.Ref, Target: att.Target, Overrides: att.Overrides,
			})
		}
		if len(src.Profile) > 0 {
			var p workspacescan.WorkspaceProfile
			if json.Unmarshal(src.Profile, &p) == nil {
				profiles = append(profiles, p)
				identities = append(identities, src.Locator)
			}
		}
		status = worseWorkspaceStatus(status, src.Status)
	}
	ws.Sources = derived

	// primaryIdentity names the source behind ws.Sources[0], derived the same
	// way resolveWorkspaceImage reads "primary", so MergeProfiles attributes
	// HasDevcontainer/HasDockerfile from that exact attachment, not merely the
	// first one that happened to scan. Empty when Sources[0] is ephemeral or
	// there are no sources, read by MergeProfiles as "no devcontainer".
	var primaryIdentity string
	if len(derived) > 0 {
		switch derived[0].Type {
		case types.WorkspaceSourceTypeLocalDir:
			primaryIdentity = derived[0].Path
		case types.WorkspaceSourceTypeRepo:
			primaryIdentity = derived[0].Source
		}
	}

	// Profile: the merge of scanned attached sources, same field/shape as
	// before so list badges and pollers are unaffected. An EPHEMERAL-ONLY
	// composition derives the deterministic empty profile (high confidence —
	// nothing ambiguous about "no source").
	switch {
	case len(profiles) > 0:
		merged := workspacescan.MergeProfiles(profiles, identities, primaryIdentity)
		if b, err := json.Marshal(merged); err == nil {
			ws.Profile = b
		}
	case !sawSource && status != types.WorkspaceError:
		empty := workspacescan.WorkspaceProfile{Confidence: workspacescan.ConfidenceHigh, Source: workspacescan.SourceDeterministic}
		if b, err := json.Marshal(empty); err == nil {
			ws.Profile = b
		}
	default:
		ws.Profile = nil // real sources, none scanned yet
	}
	ws.Status = status

	// Base image: the catalog row when referenced; nil = recommended/derived.
	ws.BaseImage = nil
	if ws.BaseImageID != nil {
		if img, found := images[*ws.BaseImageID]; found {
			ws.BaseImage = &types.WorkspaceBaseImage{Kind: img.Kind, Image: img.Image, Steps: img.Steps}
		}
	}
	deriveWorkspaceMirrors(ws)
}

// statusRank orders the scan lifecycle for worseWorkspaceStatus: error >
// scanning > pending_scan > scanned.
var statusRank = map[types.WorkspaceStatus]int{
	types.WorkspaceError: 3, types.WorkspaceScanning: 2,
	types.WorkspacePendingScan: 1, types.WorkspaceScanned: 0,
}

// worseWorkspaceStatus orders the scan lifecycle; "worse" wins so a workspace
// never reads readier than its least-ready attached source.
func worseWorkspaceStatus(a, b types.WorkspaceStatus) types.WorkspaceStatus {
	if statusRank[b] > statusRank[a] {
		return b
	}
	return a
}
