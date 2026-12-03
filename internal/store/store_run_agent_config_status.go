// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// The states of a run's agent config status row. requested is dispatch naming drives in the sandbox's
// WARDYN_AGENT_CONFIG_DIRS; reported and not_reported are the one outcome that replaces it.
const (
	AgentConfigStateRequested   = "requested"
	AgentConfigStateReported    = "reported"
	AgentConfigStateNotReported = "not_reported"
)

// What the latest read of a requested row's file found, short of a file that decodes (last_read, empty for none yet).
const (
	AgentConfigReadMissing     = "missing"     // the sandbox answered and had no file at the path read
	AgentConfigReadInvalid     = "invalid"     // a file that is not the installer's
	AgentConfigReadUnreachable = "unreachable" // no answer
)

// AgentConfigStatusRun is a run whose row is still requested, with the paths it asked for: the read checks the
// launcher's file against them before the one write.
type AgentConfigStatusRun struct {
	Run       types.AgentRun
	Requested []string
}

// EndedAgentConfig is a run whose requested row SettleEndedAgentConfigStatus settled: its run ended first. LastRead
// is what the latest read found, ” when none was made; SettledAt is the settle's stored time (observed_at).
type EndedAgentConfig struct {
	RunID     uuid.UUID
	Requested []string
	LastRead  string
	SettledAt time.Time
}

// UnauditedAgentConfig is a settled row whose run.agent_config.load is not yet recorded: what that row records,
// and the settle's stored time, which is the event's time.
type UnauditedAgentConfig struct {
	RunID     uuid.UUID
	State     string
	Requested []string
	Drives    json.RawMessage
	LastRead  string
	SettledAt time.Time
}

// AgentConfigStatus is a run's row as GET /runs/{id} reads it. Drives is the launcher's outcome per drive, a JSON
// array; the api package owns its shape.
type AgentConfigStatus struct {
	State     string
	Requested []string
	Drives    json.RawMessage
	LastRead  string
}

// RunAgentConfigStatusStore is the agent-config-status surface. Optional like RunCloneStatusStore: the api layer
// records no load when a store lacks it.
type RunAgentConfigStatusStore interface {
	RequestAgentConfigStatus(ctx context.Context, runID uuid.UUID, requested []string) error
	ListAgentConfigStatusRuns(ctx context.Context) ([]AgentConfigStatusRun, error)
	NoteAgentConfigRead(ctx context.Context, runID uuid.UUID, lastRead string) error
	GetAgentConfigStatus(ctx context.Context, runID uuid.UUID) (AgentConfigStatus, error)
	SettleAgentConfigStatus(ctx context.Context, runID uuid.UUID, state string, drives json.RawMessage) ([]string, time.Time, bool, error)
	SettleEndedAgentConfigStatus(ctx context.Context, read []uuid.UUID, endedBefore time.Duration) ([]EndedAgentConfig, error)
	ListEndedAgentConfigStatusRuns(ctx context.Context, afterCreated time.Time, afterID uuid.UUID, limit int) ([]AgentConfigStatusRun, error)
	MarkAgentConfigAudited(ctx context.Context, runID uuid.UUID) error
	ListUnauditedAgentConfigStatus(ctx context.Context, settledBefore time.Duration, limit int) ([]UnauditedAgentConfig, error)
}

var _ RunAgentConfigStatusStore = PG{}

// RequestAgentConfigStatus records that dispatch asked runID's launcher for the agent config of requested: the drive
// paths as that launcher is handed them (the guest's on a macOS VM), in the run's drive order. A second call for the
// run changes nothing (ON CONFLICT DO NOTHING).
func (s PG) RequestAgentConfigStatus(ctx context.Context, runID uuid.UUID, requested []string) error {
	if requested == nil {
		requested = []string{}
	}
	raw, err := json.Marshal(requested)
	if err != nil {
		return fmt.Errorf("store: request agent config status: %w", err)
	}
	if _, err := s.Pool.Exec(ctx, `INSERT INTO run_agent_config_status (run_id, state, requested)
		VALUES ($1, 'requested', $2) ON CONFLICT (run_id) DO NOTHING`, runID, raw); err != nil {
		return fmt.Errorf("store: request agent config status: %w", err)
	}
	return nil
}

// ListAgentConfigStatusRuns is the running runs whose row is still requested, with ListCloneStatusRuns' filter:
// RUNNING with a sandbox, neither lost nor paused. No LIMIT: the api pass's budget bounds the reads.
func (s PG) ListAgentConfigStatusRuns(ctx context.Context) ([]AgentConfigStatusRun, error) {
	// Subqueries, not a join: runCols names agent_runs' columns unqualified, and both tables have a state.
	q := `SELECT ` + runCols + `, (SELECT a.requested FROM run_agent_config_status a WHERE a.run_id = r.id) FROM agent_runs r
		WHERE r.state = $1 AND r.sandbox_ref <> '' AND r.lost_at IS NULL AND r.paused_at IS NULL
		  AND EXISTS (SELECT 1 FROM run_agent_config_status a WHERE a.run_id = r.id AND a.state = 'requested')
		ORDER BY r.created_at, r.id`
	return collect(ctx, s.Pool, "list", "agent config status runs", q, []any{string(types.RunRunning)}, func(row pgx.Row) (AgentConfigStatusRun, error) {
		var raw []byte
		run, err := scanRun(withExtra{Row: row, extra: []any{&raw}})
		if err != nil {
			return AgentConfigStatusRun{}, err
		}
		out := AgentConfigStatusRun{Run: run}
		return out, json.Unmarshal(raw, &out.Requested)
	})
}

// NoteAgentConfigRead keeps what the latest read of runID's file found, while its row is requested. It writes only
// a change, so a run read every tick writes once per change. An unreachable read never replaces a missing or invalid
// one: that says more about the file than a read that got no answer.
func (s PG) NoteAgentConfigRead(ctx context.Context, runID uuid.UUID, lastRead string) error {
	if _, err := s.Pool.Exec(ctx, `UPDATE run_agent_config_status SET last_read = $2
		WHERE run_id = $1 AND state = 'requested' AND last_read <> $2
		  AND NOT ($2 = 'unreachable' AND last_read IN ('missing', 'invalid'))`, runID, lastRead); err != nil {
		return fmt.Errorf("store: note agent config read: %w", err)
	}
	return nil
}

// GetAgentConfigStatus reads runID's row; ErrNotFound when the run asked for no agent config.
func (s PG) GetAgentConfigStatus(ctx context.Context, runID uuid.UUID) (AgentConfigStatus, error) {
	var st AgentConfigStatus
	var requested, drives []byte
	err := s.Pool.QueryRow(ctx, `SELECT state, requested, drives, last_read FROM run_agent_config_status WHERE run_id = $1`, runID).
		Scan(&st.State, &requested, &drives, &st.LastRead)
	if errors.Is(err, pgx.ErrNoRows) {
		return AgentConfigStatus{}, ErrNotFound
	}
	if err != nil {
		return AgentConfigStatus{}, fmt.Errorf("store: get agent config status: %w", err)
	}
	st.Drives = drives
	if err := json.Unmarshal(requested, &st.Requested); err != nil {
		return AgentConfigStatus{}, fmt.Errorf("store: get agent config status: %w", err)
	}
	return st, nil
}

// SettleAgentConfigStatus writes runID's one outcome over its requested row and returns the paths it asked for and
// the settle's stored time (observed_at), the time of the row's audit event. ok is false when the row was already
// settled, or never requested, so the caller audits exactly once.
func (s PG) SettleAgentConfigStatus(ctx context.Context, runID uuid.UUID, state string, drives json.RawMessage) ([]string, time.Time, bool, error) {
	if len(drives) == 0 {
		drives = json.RawMessage("[]")
	}
	var raw []byte
	var at time.Time
	err := s.Pool.QueryRow(ctx, `UPDATE run_agent_config_status SET state = $2, drives = $3, observed_at = now()
		WHERE run_id = $1 AND state = 'requested' RETURNING requested, observed_at`, runID, state, []byte(drives)).Scan(&raw, &at)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, time.Time{}, false, nil
	}
	if err != nil {
		return nil, time.Time{}, false, fmt.Errorf("store: settle agent config status: %w", err)
	}
	var requested []string
	if err := json.Unmarshal(raw, &requested); err != nil {
		return nil, time.Time{}, false, fmt.Errorf("store: settle agent config status: %w", err)
	}
	return requested, at, true, nil
}

// SettleEndedAgentConfigStatus marks not_reported the requested rows whose run has ended, by the end time the run
// list reads (runEndTimeR: ended_at, or lost_at for a run lost as ended), and returns each. Only rows the caller may
// settle: a run in read (its replica read it at its end, or tried), a run with no sandbox (no replica can read it),
// or a run that ended more than endedBefore ago, which settles on any replica so no row stays requested for good.
func (s PG) SettleEndedAgentConfigStatus(ctx context.Context, read []uuid.UUID, endedBefore time.Duration) ([]EndedAgentConfig, error) {
	if read == nil {
		read = []uuid.UUID{}
	}
	q := `UPDATE run_agent_config_status a SET state = 'not_reported', drives = '[]', observed_at = now()
		FROM agent_runs r
		WHERE a.run_id = r.id AND a.state = 'requested' AND (` + runEndTimeR + `) IS NOT NULL
		  AND (a.run_id = ANY($1) OR r.sandbox_ref = '' OR (` + runEndTimeR + `) < now() - make_interval(secs => $2))
		RETURNING a.run_id, a.requested, a.last_read, a.observed_at`
	return collect(ctx, s.Pool, "settle", "ended agent config status", q, []any{read, endedBefore.Seconds()}, func(row pgx.Row) (EndedAgentConfig, error) {
		var e EndedAgentConfig
		var raw []byte
		if err := row.Scan(&e.RunID, &raw, &e.LastRead, &e.SettledAt); err != nil {
			return EndedAgentConfig{}, err
		}
		return e, json.Unmarshal(raw, &e.Requested)
	})
}

// ListEndedAgentConfigStatusRuns is one page of at most limit runs that have ended (runEndTimeR) with a sandbox and a
// row still requested, ordered by (created_at, id) and after (afterCreated, afterID) (zero values for the first page):
// the one last read SettleEndedAgentConfigStatus follows, for a run that wrote its file and ended between two passes.
func (s PG) ListEndedAgentConfigStatusRuns(ctx context.Context, afterCreated time.Time, afterID uuid.UUID, limit int) ([]AgentConfigStatusRun, error) {
	q := `SELECT ` + runCols + `, (SELECT a.requested FROM run_agent_config_status a WHERE a.run_id = r.id) FROM agent_runs r
		WHERE (` + runEndTimeR + `) IS NOT NULL AND r.sandbox_ref <> '' AND (r.created_at, r.id) > ($1, $2)
		  AND EXISTS (SELECT 1 FROM run_agent_config_status a WHERE a.run_id = r.id AND a.state = 'requested')
		ORDER BY r.created_at, r.id LIMIT $3`
	return collect(ctx, s.Pool, "list", "ended agent config status runs", q, []any{afterCreated, afterID, limit}, func(row pgx.Row) (AgentConfigStatusRun, error) {
		var raw []byte
		run, err := scanRun(withExtra{Row: row, extra: []any{&raw}})
		if err != nil {
			return AgentConfigStatusRun{}, err
		}
		out := AgentConfigStatusRun{Run: run}
		return out, json.Unmarshal(raw, &out.Requested)
	})
}

// MarkAgentConfigAudited records that runID's settled row has its run.agent_config.load.
func (s PG) MarkAgentConfigAudited(ctx context.Context, runID uuid.UUID) error {
	if _, err := s.Pool.Exec(ctx, `UPDATE run_agent_config_status SET audited = true
		WHERE run_id = $1 AND state <> 'requested'`, runID); err != nil {
		return fmt.Errorf("store: mark agent config audited: %w", err)
	}
	return nil
}

// ListUnauditedAgentConfigStatus is at most limit settled rows, settled more than settledBefore ago, whose
// run.agent_config.load was never marked recorded: a settle whose audit failed, or whose process stopped between
// the two. The age keeps a pass from recording again a row another pass is still recording.
func (s PG) ListUnauditedAgentConfigStatus(ctx context.Context, settledBefore time.Duration, limit int) ([]UnauditedAgentConfig, error) {
	q := `SELECT run_id, state, requested, drives, last_read, observed_at FROM run_agent_config_status
		WHERE state <> 'requested' AND NOT audited AND observed_at < now() - make_interval(secs => $1)
		ORDER BY observed_at, run_id LIMIT $2`
	return collect(ctx, s.Pool, "list", "unaudited agent config status", q, []any{settledBefore.Seconds(), limit}, func(row pgx.Row) (UnauditedAgentConfig, error) {
		var u UnauditedAgentConfig
		var requested, drives []byte
		if err := row.Scan(&u.RunID, &u.State, &requested, &drives, &u.LastRead, &u.SettledAt); err != nil {
			return UnauditedAgentConfig{}, err
		}
		u.Drives = drives
		return u, json.Unmarshal(requested, &u.Requested)
	})
}
