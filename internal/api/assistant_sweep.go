// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"log/slog"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/store"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// assistantSessionEraser erases a person's assistant sessions (store.PG).
type assistantSessionEraser interface {
	EraseAssistantSessionPersonalFields(ctx context.Context, principals []string) ([]store.ErasedAssistantSession, int, error)
}

// eraseAssistantSessions erases the sessions of names, writes assistant.session.end with reason erased for each
// live one it ended (a row that names no one), stops their runs and reports how many sessions it touched.
func (s *Server) eraseAssistantSessions(ctx context.Context, e assistantSessionEraser, names []string) (int, error) {
	ended, n, err := e.EraseAssistantSessionPersonalFields(ctx, names)
	if err != nil {
		return 0, err
	}
	ss, _ := e.(store.AssistantSessionStore)
	var runs []uuid.UUID
	for _, es := range ended {
		s.assistantChanged(es.ID, es.RunID)
		if ss != nil {
			s.assistantEndAudit(ctx, ss, types.AssistantSession{ID: es.ID, RunID: es.RunID, Principal: types.AssistantErasedPrincipal}, types.AssistantEndErased)
		}
		if es.RunID != nil {
			runs = append(runs, *es.RunID)
		}
	}
	for _, run := range assistantRunsOf(runs) {
		if err := s.stopAssistantRun(ctx, run); err != nil {
			slog.WarnContext(ctx, "wardynd: could not stop an assistant run", slog.String("run_id", run.String()), slog.Any("err", err))
		}
	}
	return n, nil
}

// assistantSweepBatch is how many sessions one read of the sweep takes.
const assistantSweepBatch = 100

// sweepAssistantSessions first ends every live session whose run has ended, as its owner's read would, so the
// window reaches a session nobody reads again; its end time is the run's. It then removes what an ended session
// kept past the run-output retention window: its events, and its draft, letters, groups and e-mail, leaving the
// audit fields. A session's owed suggestion rows are written before its events go, and one whose rows cannot be
// written is kept for a later sweep. A pass reads each session once, in end order past the last one read, so a
// page another transaction holds locked is passed over to the next sweep and never stops the rows behind it. A
// zero window keeps everything, as for run outputs; the caller reads it.
func (s *Server) sweepAssistantSessions(ctx context.Context) error {
	ss, ok := s.cfg.Store.(store.AssistantSessionStore)
	retention := s.cfg.RunOutputRetention
	if !ok || retention <= 0 {
		return nil
	}
	if err := s.endAssistantSessionsOnEndedRuns(ctx, ss); err != nil {
		return err
	}
	before := s.cfg.Now().Add(-retention)
	var cur store.AssistantSweepCursor
	n := 0
	for {
		due, err := ss.AssistantSessionsToSweep(ctx, before, cur, assistantSweepBatch)
		if err != nil {
			return err
		}
		var ids []uuid.UUID
		for _, sess := range due {
			if err := s.assistantSettleSuggestions(ctx, ss, sess); err != nil {
				slog.WarnContext(ctx, "wardynd: kept an assistant session whose suggestion rows are owed", slog.String("session", sess.ID.String()), slog.Any("err", err))
				continue
			}
			ids = append(ids, sess.ID)
		}
		swept, err := ss.SweepAssistantSessions(ctx, before, ids)
		if err != nil {
			return err
		}
		n += swept
		if len(due) < assistantSweepBatch || due[len(due)-1].EndedAt == nil {
			break
		}
		last := due[len(due)-1]
		cur = store.AssistantSweepCursor{EndedAt: *last.EndedAt, ID: last.ID}
	}
	if n > 0 {
		s.recordAudit(ctx, s.auditEvent(nil, types.ActorSystem, "wardyn/run-output-sweeper", "run.output.retention.sweep",
			"assistant_sessions", "success", mustJSON(map[string]any{"swept": n, "retention_days": int(retention.Hours() / 24)})))
	}
	return nil
}

// endAssistantSessionsOnEndedRuns ends each live session whose run the store holds as ended, with the reason an
// owner's read gives it, once a fresh read of the run agrees; a run that is live again is left alone. It stops
// when a batch ends none, so a session whose end keeps failing does not hold the sweep.
func (s *Server) endAssistantSessionsOnEndedRuns(ctx context.Context, ss store.AssistantSessionStore) error {
	for {
		live, err := ss.LiveAssistantSessionsOnEndedRuns(ctx, assistantSweepBatch)
		if err != nil {
			return err
		}
		ended := 0
		for _, sess := range live {
			running, run, err := s.assistantRunState(ctx, *sess.RunID)
			if err != nil {
				return err
			}
			if running {
				continue
			}
			if done, _ := s.endAssistantSession(ctx, ss, sess, assistantRunEndReason(run, s.cfg.Now()), false); done {
				ended++
			}
		}
		if len(live) < assistantSweepBatch || ended == 0 {
			return nil
		}
	}
}
