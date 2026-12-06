// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// `run --wait` on a FAILED run does not print a "reason:" line that is only the agent's exit code, which the line
// above it and the error below it already say; a reason that says more is still printed.
func TestRunCmd_WaitLeavesOutAReasonThatIsOnlyTheExitCode(t *testing.T) {
	setWaitPollInterval(t, time.Millisecond)
	for _, tc := range []struct {
		name, hint string
		wantReason bool
	}{
		{"the bare exit code", "exit code 3", false},
		{"the exit code with its signal", "exit code 3 (killed by signal 9)", true},
		{"another reason", "the image could not be pulled", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runID := uuid.New()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/api/v1/runs":
					w.WriteHeader(http.StatusCreated)
					_ = json.NewEncoder(w).Encode(types.AgentRun{ID: runID, State: types.RunPending})
				case r.URL.Path == "/api/v1/runs/"+runID.String():
					_ = json.NewEncoder(w).Encode(types.AgentRun{ID: runID, State: types.RunFailed, FailureHint: tc.hint})
				case r.URL.Path == "/api/v1/audit":
					_ = json.NewEncoder(w).Encode([]types.AuditEvent{{Action: "run.complete", Data: json.RawMessage(`{"exit_code":3,"state":"FAILED"}`)}})
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(srv.Close)
			stderr, err := runWithStderr(t, "run", "--url", srv.URL, "--token", "tok", "--agent", "claude-code", "--wait")
			if err == nil || !strings.Contains(err.Error(), "FAILED (agent exit code 3)") {
				t.Fatalf("err = %v, want FAILED (agent exit code 3)", err)
			}
			if got := strings.Contains(stderr, "reason: "); got != tc.wantReason {
				t.Errorf("reason line printed = %v, want %v:\n%s", got, tc.wantReason, stderr)
			}
		})
	}
}
