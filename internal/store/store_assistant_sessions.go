// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// ErrAssistantSessionLive reports a create that met a live session: one per run, and one per person and
// purpose.
var ErrAssistantSessionLive = errors.New("store: a live assistant session already exists")

// ErrAssistantSessionEnded reports an event appended to a session that already ended: a call that passed the
// live check just before a replace or an erasure writes nothing.
var ErrAssistantSessionEnded = errors.New("store: the assistant session has ended")

// ErrAssistantSessionFull reports a run's event refused because its session already holds
// AssistantSessionEventsMax events.
var ErrAssistantSessionFull = errors.New("store: the assistant session holds as many events as it may")

// AssistantSessionEventsMax is the most events a session holds before the run's appends are refused, so a run
// token cannot fill the disk over the session's lifetime.
const AssistantSessionEventsMax = 2000

// AssistantEventsReadMax is the most events one read of a transcript returns, whatever limit it asks for, so
// no request holds a whole transcript.
const AssistantEventsReadMax = 200

// AssistantEventFilter picks events of one session: seq above After and, when Before is above zero, below
// Before; of the given kinds when Kinds is non-empty; at most Limit of them (capped at AssistantEventsReadMax),
// oldest first, or the newest ones when Newest is set, still returned oldest first.
type AssistantEventFilter struct {
	After, Before int64
	Kinds         []string
	Limit         int
	Newest        bool
}

// AssistantEventFind reads the events f picks from one session, oldest first.
type AssistantEventFind func(f AssistantEventFilter) ([]types.AssistantEvent, error)

// ErasedAssistantSession is a live session an erasure ended.
type ErasedAssistantSession struct {
	ID    uuid.UUID
	RunID *uuid.UUID
}

// AssistantSessionStore keeps assistant sessions and their transcripts. Optional like
// UnitModelUsageReader: the api answers 501 from a store without it.
type AssistantSessionStore interface {
	// CreateAssistantSession inserts s in the state it carries, starting with a run id or fetching without
	// one. It returns ErrAssistantSessionLive when the person already has a live session for the purpose or
	// the run already holds one.
	CreateAssistantSession(ctx context.Context, s types.AssistantSession) (types.AssistantSession, error)
	// ReplaceAssistantSession ends the live session old as replaced and creates s, in one transaction. A
	// non-nil reset is written as the new session's first event, numbered after the old session's last, so
	// one run's turns keep one count. ErrNotFound when old is missing or already ended, and nothing is created.
	// It also returns the run old held when it was ended (nil for none), read under its lock: a confirmation may
	// have attached one after the caller read old, and the caller stops the run of the row it replaced.
	ReplaceAssistantSession(ctx context.Context, old uuid.UUID, s types.AssistantSession, reset []byte) (types.AssistantSession, *uuid.UUID, error)
	// AttachAssistantRun moves a fetching session to starting on run.
	AttachAssistantRun(ctx context.Context, session, run uuid.UUID) error
	// GetAssistantSession is the session id when principal owns it, else ErrNotFound. An empty principal
	// owns nothing.
	GetAssistantSession(ctx context.Context, id uuid.UUID, principal string) (types.AssistantSession, error)
	// LiveAssistantSession is the person's live session for the purpose, ErrNotFound when none.
	LiveAssistantSession(ctx context.Context, principal string, purpose types.AssistantPurpose) (types.AssistantSession, error)
	// LiveAssistantSessionForRun is the run's live session, ErrNotFound when none.
	LiveAssistantSessionForRun(ctx context.Context, run uuid.UUID) (types.AssistantSession, error)
	// LatestAssistantSessionForRun is the run's newest session, live or ended, ErrNotFound when none.
	LatestAssistantSessionForRun(ctx context.Context, run uuid.UUID) (types.AssistantSession, error)
	// AssistantRunIDs is those of runs that ever had a session.
	AssistantRunIDs(ctx context.Context, runs []uuid.UUID) ([]uuid.UUID, error)
	// AssistantRunIDsCreated is the ids of every run created in [since, until) that ever had a session.
	AssistantRunIDsCreated(ctx context.Context, since, until time.Time) ([]uuid.UUID, error)
	// AppendAssistantEvent writes an event with the next seq of its session, taken under the session row's
	// lock. ErrNotFound when the session does not exist, ErrAssistantSessionEnded when it has ended.
	AppendAssistantEvent(ctx context.Context, session uuid.UUID, kind string, payload []byte) (types.AssistantEvent, error)
	// AppendAssistantEventBuilt is AppendAssistantEvent with the payload build makes from the session's events,
	// read through find under the same lock: an append that comes while build reads waits and lands after this
	// event, never between the read and the write. An error from build is returned as it is, and nothing is
	// written.
	AppendAssistantEventBuilt(ctx context.Context, session uuid.UUID, kind string, build func(find AssistantEventFind) ([]byte, error)) (types.AssistantEvent, error)
	// AppendAssistantRunEvent is AppendAssistantEvent for an event the run posts: ErrAssistantSessionFull once
	// the session holds AssistantSessionEventsMax events, and nothing is written. Either append places a turn_end
	// by AssistantTurnEndFor: the end of a turn already ended is answered with that end and nothing is written.
	AppendAssistantRunEvent(ctx context.Context, session uuid.UUID, kind string, payload []byte) (types.AssistantEvent, error)
	// ReadAssistantEvents is what the session's reader is handed, from one snapshot and only while principal owns
	// the session: its state, its letters, and up to limit of its events with seq above after, oldest first, at
	// most AssistantEventsReadMax. ErrNotFound when principal does not own it (an empty principal owns nothing); an
	// owned session with nothing new has an empty page. From one snapshot, an ended state's page holds every event
	// stored before the end (an append is refused once the session ended, under its row's lock), and nothing an
	// erasure took or redacted before the read is in it.
	ReadAssistantEvents(ctx context.Context, session uuid.UUID, principal string, after int64, limit int) (AssistantEventsPage, error)
	// FindAssistantEvents is the events f picks, oldest first.
	FindAssistantEvents(ctx context.Context, session uuid.UUID, f AssistantEventFilter) ([]types.AssistantEvent, error)
	// NextAssistantTurn is the first event above after that the relay must act on: a person's message or a
	// reset. first reports that no earlier turn of the session exists, so the turn carries the records.
	// ErrNotFound when there is none, or the session has ended.
	NextAssistantTurn(ctx context.Context, session uuid.UUID, after int64) (ev types.AssistantEvent, first bool, err error)
	// RecordAssistantTurnServed stores, under the session row's lock, that the turn at seq is handed to the run
	// (AssistantEventTurnServed): once per turn, and only past the newest turn on record, so a poll answered again
	// or one a later poll overtook adds nothing and the session holds at most one record per turn. It reports
	// whether it wrote one. ErrNotFound when the session does not exist, ErrAssistantSessionEnded when it ended.
	RecordAssistantTurnServed(ctx context.Context, session uuid.UUID, seq int64) (bool, error)
	// AssistantTurnCount is how many turn_end events the session holds.
	AssistantTurnCount(ctx context.Context, session uuid.UUID) (int, error)
	// SetAssistantDraft replaces the working draft of a live session.
	SetAssistantDraft(ctx context.Context, session uuid.UUID, draft []byte) error
	// TouchAssistantSession sets last_turn_at to now, and moves starting to ready when ready is set.
	TouchAssistantSession(ctx context.Context, session uuid.UUID, ready bool) error
	// EndAssistantSession ends the session with reason; it is idempotent and keeps the first reason. It
	// reports whether this call ended it. The end time is the run's recorded end when the run has ended, so a
	// session ended after its run is retained from when the run ended. When this call ended it, it also returns
	// the run the ended row held (nil for none), so a caller stops that run and not the one of an earlier read.
	EndAssistantSession(ctx context.Context, session uuid.UUID, reason string) (bool, *uuid.UUID, error)
	// ExpireAssistantFetching ends the session as idle and drops its held files, in one statement, only while it is
	// still fetching with no run and was created at or before cutoff. It reports whether this call ended it: false
	// when a confirmation attached a run or replaced the row first, or another end won.
	ExpireAssistantFetching(ctx context.Context, session uuid.UUID, cutoff time.Time) (bool, error)
	// LiveAssistantSessionsOnEndedRuns is up to limit live sessions whose run has ended or no longer exists,
	// oldest first: the ones a sweep ends without waiting for their owner to read them.
	LiveAssistantSessionsOnEndedRuns(ctx context.Context, limit int) ([]types.AssistantSession, error)
	// EraseAssistantSessionPersonalFields ends every live session of principals as erased and returns them
	// so the caller stops their runs; deletes the transcript text of every session of principals; clears
	// the letters, draft, groups and e-mail; blanks the principal; and, in every other session's letters,
	// replaces a name that is one of principals with the erased marker. It returns the sessions of
	// principals it touched.
	EraseAssistantSessionPersonalFields(ctx context.Context, principals []string) (ended []ErasedAssistantSession, sessions int, err error)
	// AssistantSessionsToSweep is up to limit sessions ended before before that still hold events or payload,
	// oldest end first, past after: a pass reads each session once, whatever the one before it left behind.
	AssistantSessionsToSweep(ctx context.Context, before time.Time, after AssistantSweepCursor, limit int) ([]types.AssistantSession, error)
	// SweepAssistantSessions deletes the events and clears the payload of those of ids that ended before
	// before, in one transaction. It returns the sessions cleaned.
	SweepAssistantSessions(ctx context.Context, before time.Time, ids []uuid.UUID) (int, error)
}

var _ AssistantSessionStore = PG{}

// AssistantEventsPage is one read of a session for its reader (ReadAssistantEvents).
type AssistantEventsPage struct {
	State   string
	Letters map[string]string
	Events  []types.AssistantEvent
}

const assistantSessionCols = `id, run_id, principal, email, role, user_type, groups, groups_truncated, purpose, target_kind,
	target_key, workspace_id, repo, provider_id, provider_uid, model, state, draft, person_letters, preview_digest,
	created_at, last_turn_at, ended_at, end_reason`

func scanAssistantSession(r pgx.Row) (types.AssistantSession, error) {
	var s types.AssistantSession
	var purpose string
	var letters []byte
	var endReason *string
	err := r.Scan(&s.ID, &s.RunID, &s.Principal, &s.Email, &s.Role, &s.UserType, &s.Groups, &s.GroupsTruncated, &purpose,
		&s.TargetKind, &s.TargetKey, &s.WorkspaceID, &s.Repo, &s.Binding.ProviderID, &s.Binding.ProviderUID, &s.Binding.Model,
		&s.State, &s.Draft, &letters, &s.PreviewDigest, &s.CreatedAt, &s.LastTurnAt, &s.EndedAt, &endReason)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return s, ErrNotFound
		}
		return s, fmt.Errorf("store: scan assistant session: %w", err)
	}
	s.Purpose = types.AssistantPurpose(purpose)
	if endReason != nil {
		s.EndReason = *endReason
	}
	if len(letters) > 0 {
		if err := json.Unmarshal(letters, &s.PersonLetters); err != nil {
			return s, fmt.Errorf("store: decode assistant letters: %w", err)
		}
	}
	return s, nil
}

func assistantSessionArgs(s types.AssistantSession) ([]any, error) {
	var letters []byte
	if s.PersonLetters != nil {
		b, err := json.Marshal(s.PersonLetters)
		if err != nil {
			return nil, fmt.Errorf("store: encode assistant letters: %w", err)
		}
		letters = b
	}
	groups := s.Groups
	if groups == nil {
		groups = []string{}
	}
	return []any{s.ID, s.RunID, s.Principal, s.Email, s.Role, s.UserType, groups, s.GroupsTruncated, string(s.Purpose),
		s.TargetKind, s.TargetKey, s.WorkspaceID, s.Repo, s.Binding.ProviderID, s.Binding.ProviderUID, s.Binding.Model,
		s.State, nullJSON(s.Draft), nullJSON(letters), s.PreviewDigest}, nil
}

// nullJSON is b as a jsonb argument, NULL when empty.
func nullJSON(b []byte) any {
	if len(b) == 0 {
		return nil
	}
	return b
}

const insertAssistantSessionSQL = `INSERT INTO assistant_sessions (id, run_id, principal, email, role, user_type, groups,
		groups_truncated, purpose, target_kind, target_key, workspace_id, repo, provider_id, provider_uid, model, state, draft,
		person_letters, preview_digest)
	VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20)
	RETURNING ` + assistantSessionCols

func insertAssistantSession(ctx context.Context, q Querier, s types.AssistantSession) (types.AssistantSession, error) {
	if s.ID == uuid.Nil {
		s.ID = uuid.New()
	}
	args, err := assistantSessionArgs(s)
	if err != nil {
		return s, err
	}
	out, err := scanAssistantSession(q.QueryRow(ctx, insertAssistantSessionSQL, args...))
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return s, ErrAssistantSessionLive
	}
	return out, err
}

func (s PG) CreateAssistantSession(ctx context.Context, sess types.AssistantSession) (types.AssistantSession, error) {
	return insertAssistantSession(ctx, s.Pool, sess)
}

func (s PG) ReplaceAssistantSession(ctx context.Context, old uuid.UUID, sess types.AssistantSession, reset []byte) (types.AssistantSession, *uuid.UUID, error) {
	var out types.AssistantSession
	var replacedRun *uuid.UUID
	err := s.inTx(ctx, func(q Querier) error {
		// The lock comes first and the last seq is read after it, in a statement of its own: under read
		// committed a statement sees what was committed when it began, so an append that held the lock while
		// this waited is counted, and the reset is numbered after it.
		if _, err := lockAssistantSession(ctx, q, old); err != nil {
			return err
		}
		var lastSeq int64
		if err := q.QueryRow(ctx, `SELECT coalesce(max(seq), 0) FROM assistant_session_events WHERE session_id = $1`, old).Scan(&lastSeq); err != nil {
			return fmt.Errorf("store: read assistant session's last event: %w", err)
		}
		err := q.QueryRow(ctx, `UPDATE assistant_sessions SET state = 'ended', ended_at = now(), end_reason = $2
			WHERE id = $1 AND state <> 'ended' RETURNING run_id`, old, types.AssistantEndReplaced).Scan(&replacedRun)
		// A DELETE or an erasure that won the race ended it first: the run may be stopping, so no session
		// starts on it.
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return fmt.Errorf("store: end replaced assistant session: %w", err)
		}
		created, err := insertAssistantSession(ctx, q, sess)
		if err != nil {
			return err
		}
		out = created
		if reset == nil {
			return nil
		}
		if _, err := q.Exec(ctx, `INSERT INTO assistant_session_events (session_id, seq, kind, payload) VALUES ($1, $2, $3, $4)`,
			created.ID, lastSeq+1, types.AssistantEventState, reset); err != nil {
			return fmt.Errorf("store: write assistant reset: %w", err)
		}
		return nil
	})
	if err != nil {
		return out, nil, err
	}
	return out, replacedRun, nil
}

func (s PG) AttachAssistantRun(ctx context.Context, session, run uuid.UUID) error {
	tag, err := s.Pool.Exec(ctx, `UPDATE assistant_sessions SET run_id = $2, state = 'starting' WHERE id = $1 AND state = 'fetching'`, session, run)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return ErrAssistantSessionLive
		}
		return fmt.Errorf("store: attach assistant run: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

func (s PG) GetAssistantSession(ctx context.Context, id uuid.UUID, principal string) (types.AssistantSession, error) {
	if principal == "" {
		return types.AssistantSession{}, ErrNotFound
	}
	return scanAssistantSession(s.Pool.QueryRow(ctx, `SELECT `+assistantSessionCols+` FROM assistant_sessions WHERE id = $1 AND principal = $2`, id, principal))
}

func (s PG) LiveAssistantSession(ctx context.Context, principal string, purpose types.AssistantPurpose) (types.AssistantSession, error) {
	if principal == "" {
		return types.AssistantSession{}, ErrNotFound
	}
	return scanAssistantSession(s.Pool.QueryRow(ctx, `SELECT `+assistantSessionCols+` FROM assistant_sessions
		WHERE principal = $1 AND purpose = $2 AND state <> 'ended'`, principal, string(purpose)))
}

func (s PG) LiveAssistantSessionForRun(ctx context.Context, run uuid.UUID) (types.AssistantSession, error) {
	return scanAssistantSession(s.Pool.QueryRow(ctx, `SELECT `+assistantSessionCols+` FROM assistant_sessions
		WHERE run_id = $1 AND state <> 'ended'`, run))
}

func (s PG) LatestAssistantSessionForRun(ctx context.Context, run uuid.UUID) (types.AssistantSession, error) {
	return scanAssistantSession(s.Pool.QueryRow(ctx, `SELECT `+assistantSessionCols+` FROM assistant_sessions
		WHERE run_id = $1 ORDER BY created_at DESC, id LIMIT 1`, run))
}

func scanUUID(r pgx.Row) (uuid.UUID, error) {
	var id uuid.UUID
	err := r.Scan(&id)
	return id, err
}

func (s PG) AssistantRunIDs(ctx context.Context, runs []uuid.UUID) ([]uuid.UUID, error) {
	if len(runs) == 0 {
		return []uuid.UUID{}, nil
	}
	return collect(ctx, s.Pool, "read", "assistant run ids", `SELECT DISTINCT run_id FROM assistant_sessions WHERE run_id = ANY($1)`,
		[]any{runs}, scanUUID)
}

func (s PG) AssistantRunIDsCreated(ctx context.Context, since, until time.Time) ([]uuid.UUID, error) {
	return collect(ctx, s.Pool, "read", "assistant run ids", `SELECT DISTINCT s.run_id FROM assistant_sessions s
		JOIN agent_runs r ON r.id = s.run_id WHERE r.created_at >= $1 AND r.created_at < $2`, []any{since, until}, scanUUID)
}

func scanAssistantEvent(r pgx.Row) (types.AssistantEvent, error) {
	var e types.AssistantEvent
	err := r.Scan(&e.SessionID, &e.Seq, &e.Kind, &e.Payload, &e.CreatedAt)
	return e, err
}

// lockAssistantSession takes the session row's lock and returns its state; ErrNotFound when there is no row.
func lockAssistantSession(ctx context.Context, q Querier, session uuid.UUID) (string, error) {
	var state string
	if err := q.QueryRow(ctx, `SELECT state FROM assistant_sessions WHERE id = $1 FOR UPDATE`, session).Scan(&state); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return "", ErrNotFound
		}
		return "", fmt.Errorf("store: lock assistant session: %w", err)
	}
	return state, nil
}

func (s PG) AppendAssistantEvent(ctx context.Context, session uuid.UUID, kind string, payload []byte) (types.AssistantEvent, error) {
	return s.appendAssistantEvent(ctx, session, kind, payload, 0)
}

func (s PG) AppendAssistantRunEvent(ctx context.Context, session uuid.UUID, kind string, payload []byte) (types.AssistantEvent, error) {
	return s.appendAssistantEvent(ctx, session, kind, payload, AssistantSessionEventsMax)
}

func (s PG) AppendAssistantEventBuilt(ctx context.Context, session uuid.UUID, kind string, build func(find AssistantEventFind) ([]byte, error)) (types.AssistantEvent, error) {
	return s.appendAssistantEventBuilt(ctx, session, kind, 0, build)
}

func (s PG) appendAssistantEvent(ctx context.Context, session uuid.UUID, kind string, payload []byte, limit int) (types.AssistantEvent, error) {
	return s.appendAssistantEventBuilt(ctx, session, kind, limit, func(AssistantEventFind) ([]byte, error) { return payload, nil })
}

// appendAssistantEventBuilt appends under the session row's lock; with limit above zero it refuses once the
// session holds limit events. The count is read under the same lock, so concurrent appends cannot pass it
// together. build reads after the lock, each read a statement of its own, so under read committed it sees every
// append that held the lock before.
func (s PG) appendAssistantEventBuilt(ctx context.Context, session uuid.UUID, kind string, limit int, build func(find AssistantEventFind) ([]byte, error)) (types.AssistantEvent, error) {
	var ev types.AssistantEvent
	err := s.inTx(ctx, func(q Querier) error {
		state, err := lockAssistantSession(ctx, q, session)
		if err != nil {
			return err
		}
		if state == types.AssistantSessionEnded {
			return ErrAssistantSessionEnded
		}
		payload, err := build(func(f AssistantEventFilter) ([]types.AssistantEvent, error) {
			return findAssistantEvents(ctx, q, session, f)
		})
		if err != nil {
			return err
		}
		if len(payload) == 0 {
			payload = []byte("{}")
		}
		if kind == types.AssistantEventTurnEnd {
			turns, err := collect(ctx, q, "read", "assistant turns", `SELECT session_id, seq, kind, payload, created_at
				FROM assistant_session_events WHERE session_id = $1
				AND (kind = ANY($2) OR (kind = 'state' AND payload->>'turn' = 'reset')) ORDER BY seq`,
				[]any{session, []string{types.AssistantEventUserMessage, types.AssistantEventTurnServed, types.AssistantEventTurnEnd}}, scanAssistantEvent)
			if err != nil {
				return err
			}
			var repeat *types.AssistantEvent
			if payload, repeat = AssistantTurnEndFor(turns, payload); repeat != nil {
				ev = *repeat
				return nil
			}
		}
		if limit > 0 {
			var n int
			if err := q.QueryRow(ctx, `SELECT count(*) FROM assistant_session_events WHERE session_id = $1`, session).Scan(&n); err != nil {
				return fmt.Errorf("store: count assistant events: %w", err)
			}
			if n >= limit {
				return ErrAssistantSessionFull
			}
		}
		e, err := scanAssistantEvent(q.QueryRow(ctx, `INSERT INTO assistant_session_events (session_id, seq, kind, payload)
			SELECT $1, coalesce(max(seq), 0) + 1, $2, $3 FROM assistant_session_events WHERE session_id = $1
			RETURNING session_id, seq, kind, payload, created_at`, session, kind, payload))
		if err != nil {
			return fmt.Errorf("store: append assistant event: %w", err)
		}
		ev = e
		return nil
	})
	return ev, err
}

// AssistantTurnEndFor is where a posted turn_end lands among evs, the session's turns, served records and ends,
// oldest first. The turn it ends is the person's message or reset its payload names in turn_seq (the turn the
// relay was served); for a relay that names none, the turn last handed to the run (AssistantEventTurnServed), so
// a post repeated after the person's next message arrived still ends the turn it answered; with no turn handed
// over on record, the oldest turn no end has closed. An end already stored for that turn is the repeat, and nothing
// is written: a retried post counts its turn once. An end stored before ends named their turn closed the oldest
// turn open before it. With no turn left open the newest end is the repeat. Otherwise payload comes back naming
// the turn in turn_seq; a payload that is not a JSON object keeps only that.
func AssistantTurnEndFor(evs []types.AssistantEvent, payload []byte) (stamped []byte, repeat *types.AssistantEvent) {
	var starts, open []int64
	var served int64
	endOf := map[int64]int{}
	newest := -1
	for i, e := range evs {
		switch {
		case e.Kind == types.AssistantEventTurnServed:
			served = AssistantTurnSeq(e.Payload)
		case e.Kind == types.AssistantEventUserMessage || assistantResetEvent(e):
			starts, open = append(starts, e.Seq), append(open, e.Seq)
		case e.Kind == types.AssistantEventTurnEnd:
			newest = i
			t := AssistantTurnSeq(e.Payload)
			if t == 0 && len(open) > 0 {
				t = open[0]
			}
			if _, seen := endOf[t]; !seen && t != 0 {
				endOf[t] = i
			}
			open = slices.DeleteFunc(open, func(x int64) bool { return x == t })
		}
	}
	var turn int64
	switch claimed := AssistantTurnSeq(payload); {
	case claimed != 0 && slices.Contains(starts, claimed):
		turn = claimed
	case served != 0 && slices.Contains(starts, served):
		turn = served
	case len(open) > 0:
		turn = open[0]
	case newest >= 0:
		return nil, &evs[newest]
	default:
		return payload, nil
	}
	if i, ok := endOf[turn]; ok {
		return nil, &evs[i]
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(payload, &obj) != nil || obj == nil {
		obj = map[string]json.RawMessage{} // a payload that is not an object keeps only the turn it ends
	}
	// Readers match the name in any letter case, so no other spelling of it may stay beside the stamp.
	maps.DeleteFunc(obj, func(k string, _ json.RawMessage) bool { return strings.EqualFold(k, "turn_seq") })
	obj["turn_seq"], _ = json.Marshal(turn)
	stamped, _ = json.Marshal(obj)
	return stamped, nil
}

// AssistantTurnSeq is the turn_seq an event's payload names, or 0.
func AssistantTurnSeq(payload []byte) int64 {
	var p struct {
		TurnSeq int64 `json:"turn_seq"`
	}
	_ = json.Unmarshal(payload, &p)
	return p.TurnSeq
}

// assistantResetEvent reports a reset: the state event that starts a turn over.
func assistantResetEvent(e types.AssistantEvent) bool {
	if e.Kind != types.AssistantEventState {
		return false
	}
	var p struct {
		Turn string `json:"turn"`
	}
	return json.Unmarshal(e.Payload, &p) == nil && p.Turn == "reset"
}

func (s PG) ReadAssistantEvents(ctx context.Context, session uuid.UUID, principal string, after int64, limit int) (AssistantEventsPage, error) {
	if principal == "" {
		return AssistantEventsPage{}, ErrNotFound
	}
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return AssistantEventsPage{}, fmt.Errorf("store: begin assistant events read: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck // read-only: nothing to undo
	sess, err := scanAssistantSession(tx.QueryRow(ctx, `SELECT `+assistantSessionCols+` FROM assistant_sessions WHERE id = $1 AND principal = $2`, session, principal))
	if err != nil {
		return AssistantEventsPage{}, err
	}
	evs, err := collect(ctx, tx, "read", "assistant events", `SELECT session_id, seq, kind, payload, created_at
		FROM assistant_session_events WHERE session_id = $1 AND seq > $2 ORDER BY seq LIMIT $3`,
		[]any{session, after, AssistantEventsLimit(limit)}, scanAssistantEvent)
	if err != nil {
		return AssistantEventsPage{}, err
	}
	return AssistantEventsPage{State: sess.State, Letters: sess.PersonLetters, Events: evs}, nil
}

// AssistantEventsLimit is limit within [1, AssistantEventsReadMax].
func AssistantEventsLimit(limit int) int {
	return min(max(limit, 1), AssistantEventsReadMax)
}

func (s PG) FindAssistantEvents(ctx context.Context, session uuid.UUID, f AssistantEventFilter) ([]types.AssistantEvent, error) {
	return findAssistantEvents(ctx, s.Pool, session, f)
}

func findAssistantEvents(ctx context.Context, q Querier, session uuid.UUID, f AssistantEventFilter) ([]types.AssistantEvent, error) {
	order := "ASC"
	if f.Newest {
		order = "DESC"
	}
	kinds := f.Kinds
	if kinds == nil {
		kinds = []string{}
	}
	evs, err := collect(ctx, q, "read", "assistant events", `SELECT session_id, seq, kind, payload, created_at
		FROM assistant_session_events WHERE session_id = $1 AND seq > $2 AND ($3 <= 0 OR seq < $3)
		AND (cardinality($4::text[]) = 0 OR kind = ANY($4)) ORDER BY seq `+order+` LIMIT $5`,
		[]any{session, f.After, f.Before, kinds, AssistantEventsLimit(f.Limit)}, scanAssistantEvent)
	if err != nil || !f.Newest {
		return evs, err
	}
	slices.Reverse(evs)
	return evs, nil
}

func (s PG) NextAssistantTurn(ctx context.Context, session uuid.UUID, after int64) (types.AssistantEvent, bool, error) {
	var e types.AssistantEvent
	var first bool
	err := s.Pool.QueryRow(ctx, `SELECT e.session_id, e.seq, e.kind, e.payload, e.created_at,
			NOT EXISTS (SELECT 1 FROM assistant_session_events p WHERE p.session_id = e.session_id AND p.seq < e.seq
				AND (p.kind = 'user_message' OR (p.kind = 'state' AND p.payload->>'turn' = 'reset')))
		FROM assistant_session_events e
		WHERE e.session_id = $1 AND e.seq > $2 AND (e.kind = 'user_message' OR (e.kind = 'state' AND e.payload->>'turn' = 'reset'))
			AND EXISTS (SELECT 1 FROM assistant_sessions s WHERE s.id = e.session_id AND s.state <> 'ended')
		ORDER BY e.seq LIMIT 1`, session, after).Scan(&e.SessionID, &e.Seq, &e.Kind, &e.Payload, &e.CreatedAt, &first)
	if errors.Is(err, pgx.ErrNoRows) {
		return e, false, ErrNotFound
	}
	if err != nil {
		return e, false, fmt.Errorf("store: read assistant turn: %w", err)
	}
	return e, first, nil
}

func (s PG) RecordAssistantTurnServed(ctx context.Context, session uuid.UUID, seq int64) (bool, error) {
	wrote := false
	err := s.inTx(ctx, func(q Querier) error {
		state, err := lockAssistantSession(ctx, q, session)
		if err != nil {
			return err
		}
		if state == types.AssistantSessionEnded {
			return ErrAssistantSessionEnded
		}
		var newest int64
		if err := q.QueryRow(ctx, `SELECT coalesce(max((payload->>'turn_seq')::bigint), 0) FROM assistant_session_events
			WHERE session_id = $1 AND kind = $2`, session, types.AssistantEventTurnServed).Scan(&newest); err != nil {
			return fmt.Errorf("store: read the served assistant turn: %w", err)
		}
		if seq <= newest {
			return nil
		}
		body, _ := json.Marshal(map[string]int64{"turn_seq": seq})
		if _, err := q.Exec(ctx, `INSERT INTO assistant_session_events (session_id, seq, kind, payload)
			SELECT $1, coalesce(max(seq), 0) + 1, $2, $3 FROM assistant_session_events WHERE session_id = $1`,
			session, types.AssistantEventTurnServed, body); err != nil {
			return fmt.Errorf("store: record the served assistant turn: %w", err)
		}
		wrote = true
		return nil
	})
	return wrote, err
}

func (s PG) AssistantTurnCount(ctx context.Context, session uuid.UUID) (int, error) {
	var n int
	if err := s.Pool.QueryRow(ctx, `SELECT count(*) FROM assistant_session_events WHERE session_id = $1 AND kind = $2`,
		session, types.AssistantEventTurnEnd).Scan(&n); err != nil {
		return 0, fmt.Errorf("store: count assistant turns: %w", err)
	}
	return n, nil
}

func (s PG) SetAssistantDraft(ctx context.Context, session uuid.UUID, draft []byte) error {
	tag, err := s.Pool.Exec(ctx, `UPDATE assistant_sessions SET draft = $2 WHERE id = $1 AND state <> 'ended'`, session, nullJSON(draft))
	if err != nil {
		return fmt.Errorf("store: set assistant draft: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrNotFound
	}
	return nil
}

// BindAssistantSessionTarget moves principal's compose session on a new draft of kind (no key yet, or "new") onto
// key, the id its first save gave the draft. It answers false, and changes nothing, for a session of anyone else,
// another purpose or kind, or one already on a key.
func (s PG) BindAssistantSessionTarget(ctx context.Context, session uuid.UUID, principal, kind, key string) (bool, error) {
	tag, err := s.Pool.Exec(ctx, `UPDATE assistant_sessions SET target_key = $4
		WHERE id = $1 AND principal = $2 AND purpose = 'compose' AND target_kind = $3 AND target_key IN ('', 'new')`,
		session, principal, kind, key)
	if err != nil {
		return false, fmt.Errorf("store: bind assistant session target: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

func (s PG) TouchAssistantSession(ctx context.Context, session uuid.UUID, ready bool) error {
	_, err := s.Pool.Exec(ctx, `UPDATE assistant_sessions SET last_turn_at = now(),
			state = CASE WHEN $2 AND state = 'starting' THEN 'ready' ELSE state END
		WHERE id = $1 AND state <> 'ended'`, session, ready)
	if err != nil {
		return fmt.Errorf("store: touch assistant session: %w", err)
	}
	return nil
}

func (s PG) EndAssistantSession(ctx context.Context, session uuid.UUID, reason string) (bool, *uuid.UUID, error) {
	var run *uuid.UUID
	err := s.Pool.QueryRow(ctx, `UPDATE assistant_sessions s SET state = 'ended', end_reason = $2,
			ended_at = LEAST(now(), coalesce((SELECT r.ended_at FROM agent_runs r WHERE r.id = s.run_id AND r.state = ANY($3)), now()))
		WHERE s.id = $1 AND s.state <> 'ended' RETURNING s.run_id`, session, reason, terminalRunStates).Scan(&run)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil, nil
	}
	if err != nil {
		return false, nil, fmt.Errorf("store: end assistant session: %w", err)
	}
	return true, run, nil
}

func (s PG) ExpireAssistantFetching(ctx context.Context, session uuid.UUID, cutoff time.Time) (bool, error) {
	// Conditional, so an expiry never ends a session whose files a confirmation took in between.
	tag, err := s.Pool.Exec(ctx, `UPDATE assistant_sessions SET state = 'ended', end_reason = $3, ended_at = now(), draft = NULL
		WHERE id = $1 AND state = 'fetching' AND run_id IS NULL AND created_at <= $2`, session, cutoff, types.AssistantEndIdle)
	if err != nil {
		return false, fmt.Errorf("store: expire fetching assistant session: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

func (s PG) LiveAssistantSessionsOnEndedRuns(ctx context.Context, limit int) ([]types.AssistantSession, error) {
	return collect(ctx, s.Pool, "read", "assistant sessions on ended runs", `SELECT `+assistantSessionCols+` FROM assistant_sessions s
		WHERE s.state <> 'ended' AND s.run_id IS NOT NULL
		AND NOT EXISTS (SELECT 1 FROM agent_runs r WHERE r.id = s.run_id AND NOT (r.state = ANY($1)))
		ORDER BY s.created_at, s.id LIMIT $2`, []any{terminalRunStates, max(limit, 1)}, scanAssistantSession)
}

func (s PG) EraseAssistantSessionPersonalFields(ctx context.Context, principals []string) ([]ErasedAssistantSession, int, error) {
	if len(principals) == 0 {
		return nil, 0, nil
	}
	var ended []ErasedAssistantSession
	n := 0
	lowered := make([]string, len(principals))
	for i, p := range principals {
		lowered[i] = strings.ToLower(p)
	}
	err := s.inTx(ctx, func(q Querier) error {
		var err error
		ended, err = collect(ctx, q, "end", "assistant sessions", `UPDATE assistant_sessions SET state = 'ended', ended_at = now(), end_reason = $2
			WHERE principal = ANY($1) AND state <> 'ended' RETURNING id, run_id`, []any{principals, types.AssistantEndErased},
			func(r pgx.Row) (ErasedAssistantSession, error) {
				var e ErasedAssistantSession
				return e, r.Scan(&e.ID, &e.RunID)
			})
		if err != nil {
			return err
		}
		if _, err := q.Exec(ctx, `DELETE FROM assistant_session_events WHERE kind IN ('user_message', 'person_edit', 'text')
			AND session_id IN (SELECT id FROM assistant_sessions WHERE principal = ANY($1))`, principals); err != nil {
			return fmt.Errorf("store: erase assistant transcripts: %w", err)
		}
		tag, err := q.Exec(ctx, `UPDATE assistant_sessions SET person_letters = NULL, draft = NULL, groups = '{}', email = '', principal = $2
			WHERE principal = ANY($1)`, principals, types.AssistantErasedPrincipal)
		if err != nil {
			return fmt.Errorf("store: erase assistant sessions: %w", err)
		}
		n = int(tag.RowsAffected())
		// Other people's sessions may have lettered this person, as a unit admin, a proposer or a run owner:
		// the name a letter stands for becomes the erased marker, matched without case as letters match.
		if _, err := q.Exec(ctx, `UPDATE assistant_sessions s SET person_letters = (
				SELECT jsonb_object_agg(e.key, CASE WHEN lower(e.value) = ANY($1) THEN $2 ELSE e.value END)
				FROM jsonb_each_text(s.person_letters) e)
			WHERE s.person_letters IS NOT NULL
			AND EXISTS (SELECT 1 FROM jsonb_each_text(s.person_letters) e WHERE lower(e.value) = ANY($1))`,
			lowered, types.AssistantErasedPrincipal); err != nil {
			return fmt.Errorf("store: erase assistant letters: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	return ended, n, nil
}

// assistantSweepableSQL is the predicate of a session the retention sweep cleans: ended before $1 and still
// holding events or payload.
const assistantSweepableSQL = `s.state = 'ended' AND s.ended_at < $1
	AND (s.draft IS NOT NULL OR s.person_letters IS NOT NULL OR s.groups <> '{}' OR s.email <> ''
		OR EXISTS (SELECT 1 FROM assistant_session_events e WHERE e.session_id = s.id))`

// AssistantSweepCursor is where a pass of the retention sweep has read to: the end and id of the last session it
// was given, in the order it reads them. The zero cursor starts a pass.
type AssistantSweepCursor struct {
	EndedAt time.Time
	ID      uuid.UUID
}

// After reports whether a session that ended at end with id comes after c in the sweep's order.
func (c AssistantSweepCursor) After(end time.Time, id uuid.UUID) bool {
	if c.EndedAt.IsZero() {
		return true
	}
	if !end.Equal(c.EndedAt) {
		return end.After(c.EndedAt)
	}
	return bytes.Compare(id[:], c.ID[:]) > 0
}

func (s PG) AssistantSessionsToSweep(ctx context.Context, before time.Time, after AssistantSweepCursor, limit int) ([]types.AssistantSession, error) {
	var from *time.Time
	if !after.EndedAt.IsZero() {
		from = &after.EndedAt
	}
	return collect(ctx, s.Pool, "read", "assistant sessions to sweep", `SELECT `+assistantSessionCols+` FROM assistant_sessions s
		WHERE `+assistantSweepableSQL+` AND ($2::timestamptz IS NULL OR (s.ended_at, s.id) > ($2::timestamptz, $3::uuid))
		ORDER BY s.ended_at, s.id LIMIT $4`, []any{before, from, after.ID, max(limit, 1)}, scanAssistantSession)
}

func (s PG) SweepAssistantSessions(ctx context.Context, before time.Time, ids []uuid.UUID) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	n := 0
	err := s.inTx(ctx, func(q Querier) error {
		locked, err := collect(ctx, q, "read", "swept assistant sessions", `SELECT id FROM assistant_sessions s
			WHERE s.id = ANY($2) AND `+assistantSweepableSQL+` FOR UPDATE SKIP LOCKED`, []any{before, ids}, scanUUID)
		if err != nil || len(locked) == 0 {
			return err
		}
		if _, err := q.Exec(ctx, `DELETE FROM assistant_session_events WHERE session_id = ANY($1)`, locked); err != nil {
			return fmt.Errorf("store: sweep assistant events: %w", err)
		}
		if _, err := q.Exec(ctx, `UPDATE assistant_sessions SET draft = NULL, person_letters = NULL, groups = '{}', email = ''
			WHERE id = ANY($1)`, locked); err != nil {
			return fmt.Errorf("store: sweep assistant sessions: %w", err)
		}
		n = len(locked)
		return nil
	})
	return n, err
}
