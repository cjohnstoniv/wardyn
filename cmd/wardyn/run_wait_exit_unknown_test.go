// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// TestRunCmd_WaitWithNoRecordedExitSaysSo: `run --wait` prints an agent exit code only when a run.complete
// event carried one. A FAILED run with none still exits 1, and a KILLED run still exits 2, but neither
// claims a code the task never produced.
func TestRunCmd_WaitWithNoRecordedExitSaysSo(t *testing.T) {
	setWaitPollInterval(t, time.Millisecond)
	exit := func(t *testing.T, err error, want int) *exitError {
		t.Helper()
		var ee *exitError
		if !errors.As(err, &ee) || ee.code != want {
			t.Fatalf("err = %v, want exit %d", err, want)
		}
		return ee
	}

	t.Run("a FAILED run with no recorded exit", func(t *testing.T) {
		runID := uuid.New()
		srv := newQueueServer(t, runID, []types.AgentRun{{State: types.RunFailed}})
		stderr, err := runWithStderr(t, "run", "--url", srv.URL, "--token", "tok", "--agent", "claude-code", "--wait")
		exit(t, err, 1)
		if !strings.Contains(stderr, "no agent exit code recorded") {
			t.Errorf("stderr does not say no exit code was recorded:\n%s", stderr)
		}
		for _, bad := range []string{"agent exit code 0", "agent exit code 1"} {
			if strings.Contains(stderr, bad) || strings.Contains(err.Error(), bad) {
				t.Errorf("a made-up %q: stderr=%s err=%v", bad, stderr, err)
			}
		}
	})

	t.Run("a KILLED run", func(t *testing.T) {
		runID := uuid.New()
		srv := newQueueServer(t, runID, []types.AgentRun{{State: types.RunKilled}})
		stderr, err := runWithStderr(t, "run", "--url", srv.URL, "--token", "tok", "--agent", "claude-code", "--wait")
		exit(t, err, 2)
		if strings.Contains(stderr, "agent exit code 0") {
			t.Errorf("a made-up agent exit code 0 for a killed run:\n%s", stderr)
		}
	})

	t.Run("a FAILED run whose agent exited 0", func(t *testing.T) {
		runID := uuid.New()
		srv := waitServer(t, runID, []types.RunState{types.RunFailed}, []types.AuditEvent{
			{Action: "run.complete", Data: json.RawMessage(`{"exit_code":0,"state":"FAILED"}`)},
		})
		_, err := runWithStderr(t, "run", "--url", srv.URL, "--token", "tok", "--agent", "claude-code", "--wait")
		exit(t, err, 1)
		if want := "FAILED (agent exit code 0; exiting 1)"; !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want it to contain %q", err, want)
		}
	})
}
