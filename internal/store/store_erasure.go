// Copyright 2025 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// PersonErasureStore is what erasing a person reads and writes beyond the
// stores that own a scope: the person's runs, and the identity directory that
// maps the names an audit row carries onto one principal. Optional like
// PrincipalIdentityStore: callers type-assert and refuse a scope the store
// cannot serve rather than report it erased.
type PersonErasureStore interface {
	// RunIDsCreatedBy lists every run created_by createdBy.
	RunIDsCreatedBy(ctx context.Context, createdBy string) ([]uuid.UUID, error)
	// BlankRunTasks empties the task text, title, description, correlation id, client and environment of every run
	// created_by createdBy, overwrites the scope, operation key and call hash of those runs' MCP call
	// send records, and returns how many runs it changed. It never touches updated_at: the idle reaper
	// reads it.
	BlankRunTasks(ctx context.Context, createdBy string) (int, error)
	// PrincipalAliases lists the names the identity directory knows principal
	// by: the emails it signed in with (lowercased) and its entra:<tenant>:<object>
	// form. A row sealed under a name the directory did not yet know is under
	// that name's own key, so an erasure destroys these too.
	// Its email values are the claim text a sign-in sent, never checked for an @, so they can
	// spell another person's principal or entra form: match on them, never destroy by them.
	PrincipalAliases(ctx context.Context, principal string) ([]string, error)
	// PrincipalEntraNames lists the entra:<tenant>:<object> forms of principal's own sign-in
	// rows, built from their tenant and object ids and never from an alias value.
	PrincipalEntraNames(ctx context.Context, principal string) ([]string, error)
	// PrincipalsSharingObject lists the other principals bound to a sign-in with the same tenant and object
	// id as one of principal's own, under another issuer, and those an unbind released from one of
	// principal's own sign-in rows (principal_identity_unbinds): often the same human, never the same
	// principal.
	PrincipalsSharingObject(ctx context.Context, principal string) ([]string, error)
	// EraseGovernanceChangePersonalFields clears the proposer and decider (the decider's reason, and the
	// reason a proposer typed into a runner trust change's payload) of
	// every governance change whose recorded principal is one of principals or whose recorded email is
	// one of emails (case-folded), and moves a pending change whose proposer is one of them to expired.
	// A principal is never matched against the email column, where an email claim can spell it. It
	// also clears the principals from the created_by and updated_by of every egress list source. It
	// returns the change rows it touched.
	EraseGovernanceChangePersonalFields(ctx context.Context, principals, emails []string) (int, error)
	// SubjectKeyDestroyedSince reports whether any generation of owner's key
	// for purpose has a destroyed_at after since.
	SubjectKeyDestroyedSince(ctx context.Context, owner, purpose string, since time.Time) (bool, error)
}

var _ PersonErasureStore = PG{}

// RetainedRunErasureStore is what erasing a person's recordings reads once the run history retention sweep may
// have deleted some of their runs: a recording outlives its run, and the run's tombstone keeps its creator until
// the erasure has reached it.
type RetainedRunErasureStore interface {
	// PersonRunIDs lists the runs created_by createdBy: those still kept, and those the retention sweep deleted
	// (by their tombstones). One statement reads both, so a run the sweep moves meanwhile is in one of the lists.
	PersonRunIDs(ctx context.Context, createdBy string) (kept, deleted []uuid.UUID, err error)
	// BlankRunTombstoneCreators records that runIDs' recordings are gone from the recording store (it deletes their
	// recording_erasure_pending rows), then empties created_by on the tombstones of runIDs that still name
	// createdBy, keeping their unit, and returns how many it changed. Call it only once the store's deletion
	// succeeded. It runs in one transaction under a key-share lock on each run row still kept, as
	// MarkRunRecordingsErased does: a retention batch deleting one of them is waited out, so its tombstone is
	// blanked here, and a later batch writes that run's tombstone with no creator (DeleteExpiredRuns).
	BlankRunTombstoneCreators(ctx context.Context, createdBy string, runIDs []uuid.UUID) (int, error)
	// MarkRunRecordingsErased records, durably, that runIDs' recordings are being erased (recording_erasures, the
	// recording fence) and that their deletion is still owed (recording_erasure_pending), under a no-key-update lock
	// on each run row still kept. While the deletion is owed, a retention batch keeps the creator on the run's
	// tombstone, so a retry of a pass whose deletion failed still finds the run by its creator. A failure hint
	// quoting a run's recording (ModelAccessHintLead) becomes ModelAccessHintErased in the same transaction.
	MarkRunRecordingsErased(ctx context.Context, runIDs []uuid.UUID) error
}

// ModelAccessHintLead begins the failure hint that quotes a line of the run's recording, and
// ModelAccessHintUnquoted is that hint with no recording text, for a reader who cannot open the recording.
// ModelAccessHintErased is the one an erasure of the run's recordings leaves: it points at no recording, and is
// true whether or not the recording store's deletion has happened yet.
const (
	ModelAccessHintLead     = "The agent's last output before it exited reported a model-access problem"
	ModelAccessHintUnquoted = ModelAccessHintLead + ". Wardyn did not see the model's answer itself; " +
		"the run's owner can open its recording for the full output."
	ModelAccessHintErased = ModelAccessHintLead + ". Wardyn did not see the model's answer itself; " +
		"the recording for this run is being erased or has been erased."
)

var _ RetainedRunErasureStore = PG{}

// PrincipalDirectoryStore answers who a name an admin typed is, from every place
// a principal is recorded: the identity directory (principal_identities and its
// aliases), the people an admin pre-created, API tokens and workspace owners.
// Every route that erases, deletes or assigns by a person's name resolves
// through it, and the audit sealer keys rows by it. Optional like
// PersonErasureStore.
type PrincipalDirectoryStore interface {
	// PrincipalsNamed returns the distinct principals name stands for, a person created by
	// object id who has signed in under a pairwise subject counting as that subject. The
	// first of these that matches decides: the exact principal, the
	// entra:<tenant>:<object> form built from tenant and object ids, the principal
	// case-folded, then, for a name with an @ only, an email (case-folded) that a
	// sign-in, an API token or a pre-created person carries. A principal, a people
	// row an admin created included, therefore always wins over an email claim that
	// spells it. The one exception is a typed entra:<tenant>:<object> name that matches
	// only a people row no sign-in follows and no principal carries: the tenant and object id match
	// under any issuer is added to the answer, so a person who signed in under another issuer is ambiguous. More than one is ambiguous; none is a name nobody is recorded under.
	PrincipalsNamed(ctx context.Context, name string) ([]string, error)
}

var _ PrincipalDirectoryStore = PG{}

// signedInAs wraps a query of principals so that a person an admin created by object id
// (a people row entra:<tenant>:<object>) who then signed in under a pairwise subject is the subject,
// the principal their credentials, runs and audit rows carry. The link is the one the sign-in itself
// makes (samePersonKey): the same issuer, tenant and object id. The people row's own namespace is
// empty, and erasing it would report success over a person's data left behind.
// The join's own empty-object-id exclusion on i repeats the one on p, so that it can read the partial
// principal_identities_object_key instead of every identity.
func signedInAs(query string) string {
	return `SELECT DISTINCT COALESCE(i.principal, h.principal) FROM (` + query + `) h(principal)
	  LEFT JOIN people p ON p.principal = h.principal AND p.object_id <> ''
	  LEFT JOIN principal_identities i ON i.issuer = p.issuer AND i.tenant_id = p.tenant_id
	   AND i.object_id = p.object_id AND i.object_id <> '' AND i.principal IS NOT NULL`
}

func (s PG) PrincipalsNamed(ctx context.Context, name string) ([]string, error) {
	if name == "" {
		return nil, nil
	}
	type tier struct {
		query string
		args  []any
	}
	tiers := []tier{
		{`SELECT principal FROM principal_identities WHERE principal = $1
		  UNION SELECT principal FROM people WHERE principal = $1
		  UNION SELECT principal FROM api_tokens WHERE principal = $1
		  UNION SELECT owned_by FROM workspaces WHERE owned_by = $1`, []any{name}},
	}
	// A typed entra:<tenant>:<object> that is only a people row (no sign-in, token or workspace carries
	// it as a principal, and no sign-in of its issuer replaces it) has an empty namespace, so a sign-in of
	// the same tenant and object id under another issuer is read with it: two principals, which is ambiguous,
	// not the people row alone with the sign-in's data left behind. A name that is itself a principal
	// is returned alone, whatever another issuer's sign-in holds.
	var entra *tier
	if rest, ok := strings.CutPrefix(name, "entra:"); ok {
		if tid, oid, ok := strings.Cut(rest, ":"); ok && tid != "" && oid != "" {
			entra = &tier{`SELECT principal FROM principal_identities WHERE tenant_id = $1 AND object_id = $2 AND principal IS NOT NULL
			   UNION SELECT principal FROM people WHERE tenant_id = $1 AND object_id = $2`, []any{tid, oid}}
			tiers = append(tiers, *entra)
		}
	}
	tiers = append(tiers, tier{`SELECT principal FROM principal_identities WHERE lower(principal) = lower($1)
	  UNION SELECT principal FROM people WHERE lower(principal) = lower($1)
	  UNION SELECT principal FROM api_tokens WHERE lower(principal) = lower($1)
	  UNION SELECT owned_by FROM workspaces WHERE lower(owned_by) = lower($1)`, []any{name}})
	if strings.Contains(name, "@") {
		tiers = append(tiers, tier{`SELECT i.principal FROM principal_identity_aliases a
		     JOIN principal_identities i ON i.id = a.identity_id
		    WHERE a.kind = 'email' AND a.value_lower = lower($1) AND i.principal IS NOT NULL
		   UNION SELECT principal FROM principal_identities WHERE email_lower = lower($1) AND principal IS NOT NULL
		   UNION SELECT principal FROM people WHERE email <> '' AND lower(email) = lower($1)
		   UNION SELECT principal FROM api_tokens WHERE principal <> '' AND email <> '' AND lower(email) = lower($1)`, []any{name}})
	}
	named := func(t tier) ([]string, error) {
		rows, err := s.Pool.Query(ctx, signedInAs(t.query)+` ORDER BY 1`, t.args...)
		if err != nil {
			return nil, fmt.Errorf("store: resolve a name to principals: %w", err)
		}
		found, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return nil, fmt.Errorf("store: resolve a name to principals: %w", err)
		}
		return found, nil
	}
	for i, t := range tiers {
		found, err := named(t)
		if err != nil {
			return nil, err
		}
		if i == 0 && entra != nil && len(found) == 1 && found[0] == name {
			var bound bool
			if err := s.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM principal_identities WHERE principal = $1)
			  OR EXISTS (SELECT 1 FROM api_tokens WHERE principal = $1)
			  OR EXISTS (SELECT 1 FROM workspaces WHERE owned_by = $1)`, name).Scan(&bound); err != nil {
				return nil, fmt.Errorf("store: resolve a name to principals: %w", err)
			}
			if !bound {
				more, err := named(*entra)
				if err != nil {
					return nil, err
				}
				found = slices.Compact(slices.Sorted(slices.Values(append(found, more...))))
			}
		}
		if len(found) > 0 {
			return found, nil
		}
	}
	return nil, nil
}

func (s PG) RunIDsCreatedBy(ctx context.Context, createdBy string) ([]uuid.UUID, error) {
	rows, err := s.Pool.Query(ctx, `SELECT id FROM agent_runs WHERE created_by = $1 ORDER BY created_at, id`, createdBy)
	if err != nil {
		return nil, fmt.Errorf("store: list a person's runs: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[uuid.UUID])
	if err != nil {
		return nil, fmt.Errorf("store: list a person's runs: %w", err)
	}
	return ids, nil
}

func (s PG) PersonRunIDs(ctx context.Context, createdBy string) (kept, deleted []uuid.UUID, err error) {
	rows, err := s.Pool.Query(ctx, `SELECT id, false FROM agent_runs WHERE created_by = $1
		UNION ALL SELECT run_id, true FROM run_history_tombstones WHERE created_by = $1 ORDER BY 1`, createdBy)
	if err != nil {
		return nil, nil, fmt.Errorf("store: list a person's kept and deleted runs: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		var gone bool
		if err := rows.Scan(&id, &gone); err != nil {
			return nil, nil, fmt.Errorf("store: list a person's kept and deleted runs: %w", err)
		}
		if gone {
			deleted = append(deleted, id)
		} else {
			kept = append(kept, id)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("store: list a person's kept and deleted runs: %w", err)
	}
	return kept, deleted, nil
}

// MarkRunRecordingsErased — see RetainedRunErasureStore.
func (s PG) MarkRunRecordingsErased(ctx context.Context, runIDs []uuid.UUID) error {
	if len(runIDs) == 0 {
		return nil
	}
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return fmt.Errorf("store: mark recordings erased: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // committed transaction is closed
	// No-key-update, not key-share: a hint write quoting the recording (SetRunFailureHintQuotingRecording) waits
	// for this transaction, then reads the fence, so no quote lands after the strip below has passed its run. It
	// conflicts with itself, so two passes over the same run take turns, in id order, instead of both holding a
	// share lock that each one's strip then waits on.
	if _, err := tx.Exec(ctx, `SELECT id FROM agent_runs WHERE id = ANY($1) ORDER BY id FOR NO KEY UPDATE`, runIDs); err != nil {
		return fmt.Errorf("store: mark recordings erased: lock runs: %w", err)
	}
	keys := make([]string, len(runIDs))
	for i, id := range runIDs {
		keys[i] = id.String()
	}
	if _, err := tx.Exec(ctx, `INSERT INTO recording_erasures (run_id) SELECT unnest($1::text[]) ON CONFLICT DO NOTHING`, keys); err != nil {
		return fmt.Errorf("store: mark recordings erased: %w", err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO recording_erasure_pending (run_id) SELECT unnest($1::uuid[]) ON CONFLICT DO NOTHING`, runIDs); err != nil {
		return fmt.Errorf("store: mark recordings erased: record the deletion owed: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE agent_runs SET failure_hint = $2 WHERE id = ANY($1) AND starts_with(failure_hint, $3)`,
		runIDs, ModelAccessHintErased, ModelAccessHintLead+": "); err != nil {
		return fmt.Errorf("store: mark recordings erased: unquote failure hints: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("store: mark recordings erased: %w", err)
	}
	return nil
}

// SetRunFailureHintQuotingRecording is SetRunFailureHint for a hint that quotes the run's recording: once
// the run's recordings are erased (recording_erasures) it writes ModelAccessHintErased instead. The run
// row is locked before the fence is read, so it waits out a MarkRunRecordingsErased holding that run.
func (s PG) SetRunFailureHintQuotingRecording(ctx context.Context, id uuid.UUID, hint string) error {
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return fmt.Errorf("store: set run failure hint: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // committed transaction is closed
	var one int
	if err := tx.QueryRow(ctx, `SELECT 1 FROM agent_runs WHERE id = $1 FOR NO KEY UPDATE`, id).Scan(&one); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return fmt.Errorf("store: set run failure hint: lock run: %w", err)
	}
	var erased bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM recording_erasures WHERE run_id = $1)`, id.String()).Scan(&erased); err != nil {
		return fmt.Errorf("store: set run failure hint: read the recording fence: %w", err)
	}
	if erased {
		hint = ModelAccessHintErased
	}
	if _, err := tx.Exec(ctx, `UPDATE agent_runs SET failure_hint = $1, updated_at = now() WHERE id = $2`, hint, id); err != nil {
		return fmt.Errorf("store: set run failure hint: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("store: set run failure hint: %w", err)
	}
	return nil
}

func (s PG) BlankRunTombstoneCreators(ctx context.Context, createdBy string, runIDs []uuid.UUID) (int, error) {
	if len(runIDs) == 0 {
		return 0, nil
	}
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return 0, fmt.Errorf("store: blank deleted runs' creator: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // committed transaction is closed
	if _, err := tx.Exec(ctx, `SELECT id FROM agent_runs WHERE id = ANY($1) ORDER BY id FOR KEY SHARE`, runIDs); err != nil {
		return 0, fmt.Errorf("store: blank deleted runs' creator: lock runs: %w", err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM recording_erasure_pending WHERE run_id = ANY($1)`, runIDs); err != nil {
		return 0, fmt.Errorf("store: blank deleted runs' creator: clear the deletion owed: %w", err)
	}
	tag, err := tx.Exec(ctx, `UPDATE run_history_tombstones SET created_by = '' WHERE created_by = $1 AND run_id = ANY($2)`,
		createdBy, runIDs)
	if err != nil {
		return 0, fmt.Errorf("store: blank deleted runs' creator: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("store: blank deleted runs' creator: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

func (s PG) BlankRunTasks(ctx context.Context, createdBy string) (int, error) {
	// Marked before the blank: a promoted start holds the queue row it was promoted with, the task text
	// included, and RequeuePromotedRun puts no marked run back.
	waiting := []string{string(types.RunQueued), string(types.RunPending)}
	if _, err := s.Pool.Exec(ctx, `UPDATE agent_runs SET tasks_erased_at = now()
		WHERE created_by = $1 AND state = ANY($2) AND tasks_erased_at IS NULL`,
		createdBy, waiting); err != nil {
		return 0, fmt.Errorf("store: mark a person's waiting runs erased: %w", err)
	}
	// The blank marks what it blanks: a waiting run created between the mark's snapshot and this one is
	// blanked and marked together, so a promoted start of it cannot put its text back.
	// The same statement overwrites the send records of the person's runs (mcp_call_sends): a scope names
	// the correlation ID and a key is the caller's text, so each row gets a scope no call is ever given, and
	// an empty key and hash. It runs whether or not a run still has text to blank, so a retried erasure
	// finishes it. A send still inside its 24 hours is overwritten too: its call is asked about again.
	tag, err := s.Pool.Exec(ctx, `WITH sends AS (
			UPDATE mcp_call_sends m SET operation_scope = 'erased:' || gen_random_uuid()::text, operation_key = '', call_sha256 = ''
			FROM agent_runs r WHERE r.id = m.run_id AND r.created_by = $1
		)
		UPDATE agent_runs SET task = '', title = '', description = '', correlation_id = '', client = '', environment = '',
			tasks_erased_at = CASE WHEN state = ANY($2) THEN COALESCE(tasks_erased_at, now()) ELSE tasks_erased_at END
		WHERE created_by = $1 AND (task <> '' OR title <> '' OR description <> '' OR correlation_id <> '' OR client <> '' OR environment <> '')`, createdBy, waiting)
	if err != nil {
		return 0, fmt.Errorf("store: blank a person's run tasks: %w", err)
	}
	n := int(tag.RowsAffected())
	// An agent's own task in a run with several agents. Read first, so an install that
	// never ran one (a split-role app role without UPDATE on run_harnesses) never issues the UPDATE.
	var held bool
	if err := s.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM run_harnesses h JOIN agent_runs r ON r.id = h.run_id
		WHERE r.created_by = $1 AND h.task <> '')`, createdBy).Scan(&held); err != nil {
		return 0, fmt.Errorf("store: read a person's agent tasks: %w", err)
	}
	if held {
		if _, err := s.Pool.Exec(ctx, `UPDATE run_harnesses h SET task = '' FROM agent_runs r
			WHERE r.id = h.run_id AND r.created_by = $1 AND h.task <> ''`, createdBy); err != nil {
			return 0, fmt.Errorf("store: blank a person's agent tasks: %w", err)
		}
	}
	// What a helper gave as a reason and the emails a revoke may name, on the grants the person asked for or
	// owns. A blank email only weakens an email-only revoke check on a grant that lasts an hour at most. Read
	// first, as the agent tasks above: a role that cannot read the table fails the erasure loudly, one with
	// nothing to blank never issues the UPDATE, and one with text to blank and no UPDATE fails it too, so the
	// blank is never silently left undone.
	const grantsOf = `(reason <> '' OR helper_email <> '' OR owner_email <> '')
			  AND (helper = $1 OR run_id IN (SELECT id FROM agent_runs WHERE created_by = $1))`
	var granted bool
	if err := s.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM run_support_grants WHERE `+grantsOf+`)`, createdBy).Scan(&granted); err != nil {
		return 0, fmt.Errorf("store: read a person's support grants: %w", err)
	}
	if granted {
		if _, err := s.Pool.Exec(ctx, `UPDATE run_support_grants SET reason = '', helper_email = '', owner_email = ''
			WHERE `+grantsOf, createdBy); err != nil {
			return 0, fmt.Errorf("store: blank a person's support grants: %w", err)
		}
	}
	// The command of each extra container on the person's runs: argv is a paste surface, and this row is the copy
	// of it the scope's other blanks leave. A refused blank fails the erasure: rows another role wrote may be there.
	if _, err := s.Pool.Exec(ctx, `UPDATE run_containers c
		SET containers = (SELECT jsonb_agg(e.v - 'command' ORDER BY e.n) FROM jsonb_array_elements(c.containers) WITH ORDINALITY AS e(v, n))
		FROM agent_runs r
		WHERE r.id = c.run_id AND r.created_by = $1
		  AND EXISTS (SELECT 1 FROM jsonb_array_elements(c.containers) x WHERE x ? 'command')`, createdBy); err != nil {
		return 0, fmt.Errorf("store: blank a person's extra container commands: %w", err)
	}
	return n, nil
}

// BlankRunTaskByID is BlankRunTasks' run blank for one run alone: the task text, title, description,
// correlation id, client and environment of that run, marked erased while it waits so a promoted start cannot put the text back, then
// its agents' own tasks, its extra containers' commands, and its launch intent (the Run again document, which
// the run_tasks step's launch intent erase deletes). A repeating schedule's booking that lands after its schedule
// was deleted, by the owner or by an erasure, is blanked with it; no other run is touched.
func (s PG) BlankRunTaskByID(ctx context.Context, runID uuid.UUID) error {
	waiting := []string{string(types.RunQueued), string(types.RunPending)}
	if _, err := s.Pool.Exec(ctx, `UPDATE agent_runs SET task = '', title = '', description = '', correlation_id = '', client = '', environment = '',
			tasks_erased_at = CASE WHEN state = ANY($2) THEN COALESCE(tasks_erased_at, now()) ELSE tasks_erased_at END
		WHERE id = $1`, runID, waiting); err != nil {
		return fmt.Errorf("store: blank a run's task: %w", err)
	}
	var held bool
	if err := s.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM run_harnesses h WHERE h.run_id = $1 AND h.task <> '')`,
		runID).Scan(&held); err != nil {
		return fmt.Errorf("store: read a run's agent tasks: %w", err)
	}
	if held {
		if _, err := s.Pool.Exec(ctx, `UPDATE run_harnesses h SET task = '' WHERE h.run_id = $1 AND h.task <> ''`, runID); err != nil {
			return fmt.Errorf("store: blank a run's agent tasks: %w", err)
		}
	}
	if _, err := s.Pool.Exec(ctx, `UPDATE run_containers c
		SET containers = (SELECT jsonb_agg(e.v - 'command' ORDER BY e.n) FROM jsonb_array_elements(c.containers) WITH ORDINALITY AS e(v, n))
		WHERE c.run_id = $1 AND `+runContainerHasCommand, runID); err != nil {
		return fmt.Errorf("store: blank a run's extra container commands: %w", err)
	}
	if _, err := s.Pool.Exec(ctx, `DELETE FROM run_launch_intents WHERE run_id = $1`, runID); err != nil {
		return fmt.Errorf("store: delete a run's launch intent: %w", err)
	}
	return nil
}

// runContainerHasCommand is true of a run_containers row c one of whose extras keeps its command.
const runContainerHasCommand = `EXISTS (SELECT 1 FROM jsonb_array_elements(c.containers) x WHERE x ? 'command')`

// RunTasksErased reports whether a run is marked erased (tasks_erased_at): a repeating schedule's booking made after
// its schedule was deleted (CreateQueuedRun marks it), or a run a person's run_tasks erasure reached. The sweep erases
// and cancels a fresh booking whose schedule is gone only on this mark. A run that no longer exists is not marked.
func (s PG) RunTasksErased(ctx context.Context, runID uuid.UUID) (bool, error) {
	var marked bool
	err := s.Pool.QueryRow(ctx, `SELECT tasks_erased_at IS NOT NULL FROM agent_runs WHERE id = $1`, runID).Scan(&marked)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("store: read a run's erasure mark: %w", err)
	}
	return marked, nil
}

// RunOwingErasure is one run RunsOwingErasure lists: its id and when its erasure marked it, its place in the list.
type RunOwingErasure struct {
	ID       uuid.UUID
	MarkedAt time.Time
}

// RunsOwingErasure is up to limit runs an erasure marked (tasks_erased_at) that still owe part of it, oldest mark
// first (tasks_erased_at, then id), only those after (afterAt, afterID) in that order, so a caller pages the list by
// passing the last run of the page before; the zero time and the nil id start from the first. A run owes text in the
// run or one of its agents' tasks, an extra container's command, a launch intent, an answer kept for its create key and
// not erased, or a cancel while it is QUEUED. It reads the run rows, in whatever state, whether or not a queue row is
// left, so a marked run another path ended is listed until its text and answer are gone; a run that owes nothing more
// drops out. A mark is set once, so a run keeps its place.
func (s PG) RunsOwingErasure(ctx context.Context, afterAt time.Time, afterID uuid.UUID, limit int) ([]RunOwingErasure, error) {
	return collect(ctx, s.Pool, "list", "runs owing their erasure",
		`SELECT r.id, r.tasks_erased_at FROM agent_runs r WHERE r.tasks_erased_at IS NOT NULL AND (r.tasks_erased_at, r.id) > ($2, $3) AND (
			r.state = $1 OR r.task <> '' OR r.title <> '' OR r.description <> '' OR r.correlation_id <> '' OR r.client <> '' OR r.environment <> ''
			OR EXISTS (SELECT 1 FROM run_harnesses h WHERE h.run_id = r.id AND h.task <> '')
			OR EXISTS (SELECT 1 FROM run_containers c WHERE c.run_id = r.id AND `+runContainerHasCommand+`)
			OR EXISTS (SELECT 1 FROM run_launch_intents li WHERE li.run_id = r.id)
			OR EXISTS (SELECT 1 FROM run_create_keys k WHERE k.run_id = r.id AND NOT k.response_erased))
		ORDER BY r.tasks_erased_at, r.id LIMIT $4`, []any{string(types.RunQueued), afterAt, afterID, limit},
		func(row pgx.Row) (RunOwingErasure, error) {
			var o RunOwingErasure
			err := row.Scan(&o.ID, &o.MarkedAt)
			return o, err
		})
}

// PrincipalForName maps a name an event carries (a principal, an entra:<tenant>:<object> form, an
// email the person signed in with) to the person's principal through PrincipalsNamed, the one answer
// erasure resolves by. A name that resolves to none, or to more than one, is returned as it is. The
// audit sealer keys rows by it.
func (s PG) PrincipalForName(ctx context.Context, name string) (string, error) {
	found, err := s.PrincipalsNamed(ctx, name)
	if err != nil || len(found) != 1 {
		return name, err
	}
	return found[0], nil
}

func (s PG) PrincipalAliases(ctx context.Context, principal string) ([]string, error) {
	rows, err := s.Pool.Query(ctx, `
		SELECT a.value_lower FROM principal_identity_aliases a
		  JOIN principal_identities i ON i.id = a.identity_id WHERE i.principal = $1
		UNION
		SELECT 'entra:' || tenant_id || ':' || object_id FROM principal_identities WHERE principal = $1 AND object_id <> ''
		ORDER BY 1`, principal)
	if err != nil {
		return nil, fmt.Errorf("store: list a principal's aliases: %w", err)
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("store: list a principal's aliases: %w", err)
	}
	return names, nil
}

func (s PG) PrincipalEntraNames(ctx context.Context, principal string) ([]string, error) {
	rows, err := s.Pool.Query(ctx, `
		SELECT DISTINCT 'entra:' || tenant_id || ':' || object_id FROM principal_identities
		 WHERE principal = $1 AND object_id <> '' ORDER BY 1`, principal)
	if err != nil {
		return nil, fmt.Errorf("store: list a principal's entra names: %w", err)
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("store: list a principal's entra names: %w", err)
	}
	return names, nil
}

func (s PG) PrincipalsSharingObject(ctx context.Context, principal string) ([]string, error) {
	rows, err := s.Pool.Query(ctx, `
		SELECT o.principal FROM principal_identities me
		  JOIN principal_identities o ON o.tenant_id = me.tenant_id AND o.object_id = me.object_id AND o.issuer <> me.issuer
		 WHERE me.principal = $1 AND me.object_id <> '' AND o.principal IS NOT NULL AND o.principal <> $1
		UNION
		SELECT h.principal FROM principal_identities me JOIN principal_identity_unbinds h ON h.identity_id = me.id
		 WHERE me.principal = $1 AND h.principal IS NOT NULL AND h.principal <> $1 ORDER BY 1`, principal)
	if err != nil {
		return nil, fmt.Errorf("store: list principals sharing an object id: %w", err)
	}
	names, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("store: list principals sharing an object id: %w", err)
	}
	return names, nil
}

// EraseBindingHistoryOf clears principals from the binding history (principal_identity_unbinds) and
// returns how many rows it cleared. The caller destroys their audit-seal keys first. It first waits for
// every unbind in flight of an identity row still bound to one of them, by that row's lock: such an unbind
// writes its history row before it commits, so the clear finds it, and an unbind that locks the row after
// this commits reads the destroyed key and writes no name (UnbindIdentity).
func (s PG) EraseBindingHistoryOf(ctx context.Context, principals []string) (int, error) {
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return 0, fmt.Errorf("store: erase binding history: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err = tx.Exec(ctx, `SELECT 1 FROM principal_identities WHERE principal = ANY($1::text[]) ORDER BY id FOR KEY SHARE`,
		principals); err != nil {
		return 0, fmt.Errorf("store: wait for unbinds in flight: %w", err)
	}
	tag, err := tx.Exec(ctx, `UPDATE principal_identity_unbinds SET principal = NULL WHERE principal = ANY($1::text[])`, principals)
	if err != nil {
		return 0, fmt.Errorf("store: erase binding history: %w", err)
	}
	if err = tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("store: commit binding history erasure: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

func (s PG) SubjectKeyDestroyedSince(ctx context.Context, owner, purpose string, since time.Time) (bool, error) {
	var gone bool
	err := s.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM principal_keys WHERE owner = $1 AND purpose = $2 AND destroyed_at > $3)`,
		owner, purpose, since).Scan(&gone)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return false, fmt.Errorf("store: read a subject key's destruction: %w", err)
	}
	return gone, nil
}
