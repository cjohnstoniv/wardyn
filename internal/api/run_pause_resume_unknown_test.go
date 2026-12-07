// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/auth/oidc"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// failsReadsAfterClear is the pause fixture's store whose reads fail once a ClearRunPaused has completed: every read
// before the clear (the handler's, the thaw's) succeeds, and only the one made after the thaw fails.
type failsReadsAfterClear struct {
	*pauseStore
	cleared atomic.Bool
	failed  atomic.Int32
}

func (s *failsReadsAfterClear) ClearRunPaused(ctx context.Context, id uuid.UUID) (bool, error) {
	cleared, err := s.pauseStore.ClearRunPaused(ctx, id)
	if err == nil {
		s.cleared.Store(true)
	}
	return cleared, err
}

func (s *failsReadsAfterClear) GetRun(ctx context.Context, id uuid.UUID) (types.AgentRun, error) {
	if s.cleared.Load() {
		s.failed.Add(1)
		return types.AgentRun{}, errors.New("injected: the read after the thaw failed")
	}
	return s.pauseStore.GetRun(ctx, id)
}

// TestResumeRun_FrozenAnswersWithoutPausedWhenTheReadBackFails: the thaw of a frozen run has happened when the read of
// its pause state fails, so the answer is 200 for the requested run with no paused key (unknown, not false), and the
// resume is neither refused nor repeated.
func TestResumeRun_FrozenAnswersWithoutPausedWhenTheReadBackFails(t *testing.T) {
	f := newPauseFixture(t, time.Hour)
	paused := time.Now().UTC()
	f.st.run.PausedAt, f.st.run.PausedReason = &paused, types.PauseManual
	hook := &failsReadsAfterClear{pauseStore: f.st}
	f.srv.cfg.Store = hook
	owner := ssoSession(t, pauseOwner, "owner@corp.example", oidc.RoleUser)

	w := doSSO(t, f.srv, http.MethodPost, "/api/v1/runs/"+f.run.ID.String()+"/resume", owner, "")
	if w.Code != http.StatusOK {
		t.Fatalf("resume = %d %s, want 200", w.Code, w.Body.String())
	}
	var body map[string]json.RawMessage
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("the answer is not a JSON object: %v: %s", err, w.Body.String())
	}
	var id uuid.UUID
	if err := json.Unmarshal(body["id"], &id); err != nil || id != f.run.ID {
		t.Errorf("id = %s (%v), want %s", body["id"], err, f.run.ID)
	}
	if _, has := body["paused"]; has {
		t.Errorf("answer %s carries a paused key, want none when the read back failed", w.Body.String())
	}
	if hook.failed.Load() == 0 {
		t.Error("no read failed after the thaw, so the read-back path was not exercised")
	}
	if _, thaws := f.rn.counts(); thaws != 1 {
		t.Errorf("thaws = %d, want the run thawed once", thaws)
	}
}
