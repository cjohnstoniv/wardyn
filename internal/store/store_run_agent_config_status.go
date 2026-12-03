// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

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
// is what the latest read found, ” when none was made.
type EndedAgentConfig struct {
	RunID     uuid.UUID
	Requested []string
	LastRead  string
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
	SettleAgentConfigStatus(ctx context.Context, runID uuid.UUID, state string, drives json.RawMessage) ([]string, bool, error)
	SettleEndedAgentConfigStatus(ctx context.Context) ([]EndedAgentConfig, error)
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
// a change, so a run read every tick writes once per change.
func (s PG) NoteAgentConfigRead(ctx context.Context, runID uuid.UUID, lastRead string) error {
	if _, err := s.Pool.Exec(ctx, `UPDATE run_agent_config_status SET last_read = $2
		WHERE run_id = $1 AND state = 'requested' AND last_read <> $2`, runID, lastRead); err != nil {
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

// SettleAgentConfigStatus writes runID's one outcome over its requested row and returns the paths it asked for.
// ok is false when the row was already settled, or never requested, so the caller audits exactly once.
func (s PG) SettleAgentConfigStatus(ctx context.Context, runID uuid.UUID, state string, drives json.RawMessage) ([]string, bool, error) {
	if len(drives) == 0 {
		drives = json.RawMessage("[]")
	}
	var raw []byte
	err := s.Pool.QueryRow(ctx, `UPDATE run_agent_config_status SET state = $2, drives = $3, observed_at = now()
		WHERE run_id = $1 AND state = 'requested' RETURNING requested`, runID, state, []byte(drives)).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("store: settle agent config status: %w", err)
	}
	var requested []string
	if err := json.Unmarshal(raw, &requested); err != nil {
		return nil, false, fmt.Errorf("store: settle agent config status: %w", err)
	}
	return requested, true, nil
}

// SettleEndedAgentConfigStatus marks not_reported every requested row whose run has ended, by the end time the run
// list reads (runEndTimeR: ended_at, or lost_at for a run lost as ended), and returns each.
func (s PG) SettleEndedAgentConfigStatus(ctx context.Context) ([]EndedAgentConfig, error) {
	q := `UPDATE run_agent_config_status a SET state = 'not_reported', drives = '[]', observed_at = now()
		FROM agent_runs r
		WHERE a.run_id = r.id AND a.state = 'requested' AND (` + runEndTimeR + `) IS NOT NULL
		RETURNING a.run_id, a.requested, a.last_read`
	return collect(ctx, s.Pool, "settle", "ended agent config status", q, nil, func(row pgx.Row) (EndedAgentConfig, error) {
		var e EndedAgentConfig
		var raw []byte
		if err := row.Scan(&e.RunID, &raw, &e.LastRead); err != nil {
			return EndedAgentConfig{}, err
		}
		return e, json.Unmarshal(raw, &e.Requested)
	})
}
