// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/types"
)

// completionServer serves a run that is already FAILED. Its run.complete row (exit code 3) appears from the
// rowAt-th read of the completion rows on; rowAt 0 means never.
func completionServer(t *testing.T, runID uuid.UUID, rowAt int32) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var reads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/runs":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(types.AgentRun{ID: runID, State: types.RunPending})
		case r.URL.Path == "/api/v1/runs/"+runID.String():
			_ = json.NewEncoder(w).Encode(types.AgentRun{ID: runID, State: types.RunFailed})
		case r.URL.Path == "/api/v1/audit" && strings.Contains(r.URL.RawQuery, "run.complete"):
			n := reads.Add(1)
			if rowAt > 0 && n >= rowAt {
				_ = json.NewEncoder(w).Encode([]types.AuditEvent{{Action: "run.complete", Data: json.RawMessage(`{"exit_code":3,"state":"FAILED"}`)}})
				return
			}
			_, _ = w.Write([]byte("[]"))
		case r.URL.Path == "/api/v1/audit":
			_, _ = w.Write([]byte("[]"))
		default:
			w.WriteHeader(http.StatusNotFound) // no event feed: run --wait keeps its poll
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &reads
}

// A FAILED run read before its run.complete row is written keeps being read until the row appears, so the exit is
// the task's own code, not the fallback 1.
func TestRunCmd_WaitKeepsReadingForTheCompletionRow(t *testing.T) {
	setWaitPollInterval(t, time.Millisecond)
	completionWait = 10 * time.Second // the row lands well inside it
	srv, reads := completionServer(t, uuid.New(), 5)
	_, err := runWithStderr(t, "run", "--url", srv.URL, "--token", "tok", "--agent", "claude-code", "--wait")
	var ee *exitError
	if !errors.As(err, &ee) || ee.code != 3 {
		t.Fatalf("err = %v, want exit 3 (the task's code, read from the row that landed on read 5; reads %d)", err, reads.Load())
	}
}

// A completion row that never appears ends the wait at completionWait with exit 1 and a sentence that names it.
func TestRunCmd_WaitNamesAMissingCompletionRow(t *testing.T) {
	setWaitPollInterval(t, time.Millisecond)
	completionWait = 50 * time.Millisecond
	srv, reads := completionServer(t, uuid.New(), 0)
	start := time.Now()
	_, err := runWithStderr(t, "run", "--url", srv.URL, "--token", "tok", "--agent", "claude-code", "--wait")
	var ee *exitError
	if !errors.As(err, &ee) || ee.code != 1 || !strings.Contains(err.Error(), "run.complete") {
		t.Fatalf("err = %v, want exit 1 naming the missing run.complete row", err)
	}
	if reads.Load() < 3 || time.Since(start) > 10*time.Second {
		t.Errorf("%d reads in %s, want it to keep reading until completionWait and then stop", reads.Load(), time.Since(start))
	}
}
