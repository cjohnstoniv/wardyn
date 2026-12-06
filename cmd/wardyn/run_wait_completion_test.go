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

// completionServer serves a run that is already FAILED, with no exit_code of its own. Its run.complete row (exit
// code 3) appears from the rowAt-th read of the completion rows on; rowAt 0 means never. /healthz answers version, or
// 404 when version is "".
func completionServer(t *testing.T, runID uuid.UUID, rowAt int32, version string) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var reads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/runs":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(types.AgentRun{ID: runID, State: types.RunPending})
		case r.URL.Path == "/healthz" && version != "":
			_ = json.NewEncoder(w).Encode(map[string]string{"version": version})
		case r.URL.Path == "/api/v1/runs/"+runID.String():
			_ = json.NewEncoder(w).Encode(types.AgentRun{ID: runID, State: types.RunFailed, FailureHint: "the image could not be pulled"})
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
	srv, reads := completionServer(t, uuid.New(), 5, "0.10.5")
	_, err := runWithStderr(t, "run", "--url", srv.URL, "--token", "tok", "--agent", "claude-code", "--wait")
	var ee *exitError
	if !errors.As(err, &ee) || ee.code != 3 {
		t.Fatalf("err = %v, want exit 3 (the task's code, read from the row that landed on read 5; reads %d)", err, reads.Load())
	}
}

// A server that sends the run's own exit code does not hold --wait for a run that never started its agent: a FAILED
// run with no exit_code and no run.complete row (an image that cannot be pulled) ends after one re-read, not after
// completionWait. The same run on a server from before exit_code is polled for the row.
func TestRunCmd_WaitDoesNotHoldADispatchFailureOnACurrentServer(t *testing.T) {
	setWaitPollInterval(t, time.Millisecond)
	for version, polled := range map[string]bool{"0.11.0-rc.13": false, "0.11.1": false, "0.11.0": false, "0.11.0-rc.12": true, "0.10.6": true, "": true} {
		t.Run("server "+version, func(t *testing.T) {
			completionWait = 100 * time.Millisecond
			srv, reads := completionServer(t, uuid.New(), 0, version)
			_, err := runWithStderr(t, "run", "--url", srv.URL, "--token", "tok", "--agent", "claude-code", "--wait")
			var ee *exitError
			if !errors.As(err, &ee) || ee.code != 1 || !strings.Contains(err.Error(), "run.complete") {
				t.Fatalf("err = %v, want exit 1 naming the missing run.complete row", err)
			}
			if got := reads.Load() > 3; got != polled {
				t.Errorf("%d reads of the completion rows; polled = %v, want %v", reads.Load(), got, polled)
			}
		})
	}
}

// A run's own exit_code is read without any audit read, and a FAILED run with one never waits.
func TestRunCmd_WaitReadsTheRunsOwnExitCode(t *testing.T) {
	setWaitPollInterval(t, time.Millisecond)
	completionWait = 10 * time.Second
	runID, three := uuid.New(), 3
	var audits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/runs":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(types.AgentRun{ID: runID, State: types.RunPending})
		case r.URL.Path == "/api/v1/runs/"+runID.String():
			_ = json.NewEncoder(w).Encode(types.AgentRun{ID: runID, State: types.RunFailed, ExitCode: &three})
		case strings.HasPrefix(r.URL.Path, "/api/v1/audit"):
			if strings.Contains(r.URL.RawQuery, "run.complete") {
				audits.Add(1)
			}
			_, _ = w.Write([]byte("[]"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	_, err := runWithStderr(t, "run", "--url", srv.URL, "--token", "tok", "--agent", "claude-code", "--wait")
	var ee *exitError
	if !errors.As(err, &ee) || ee.code != 3 || audits.Load() != 0 {
		t.Fatalf("err = %v, completion-row reads %d; want exit 3 from the run's exit_code with no read", err, audits.Load())
	}
}

// releaseAtLeast orders releases and their release candidates, and refuses a version it cannot read.
func TestReleaseAtLeast(t *testing.T) {
	for _, tc := range []struct {
		v    string
		want bool
	}{
		{"0.11.0-rc.13", true}, {"0.11.0-rc.14", true}, {"0.11.0", true}, {"0.11.0+abc", true}, {"0.11.1", true}, {"0.12.0-rc.1", true}, {"1.0.0", true},
		{"0.11.0-rc.12", false}, {"0.10.9", false}, {"0.11.0-dev", false}, {"dev", false}, {"", false},
	} {
		if got := releaseAtLeast(tc.v, "0.11.0-rc.13"); got != tc.want {
			t.Errorf("releaseAtLeast(%q) = %v, want %v", tc.v, got, tc.want)
		}
	}
}

// A completion row that never appears ends the wait at completionWait with exit 1 and a sentence that names it.
func TestRunCmd_WaitNamesAMissingCompletionRow(t *testing.T) {
	setWaitPollInterval(t, time.Millisecond)
	completionWait = 50 * time.Millisecond
	srv, reads := completionServer(t, uuid.New(), 0, "0.10.5")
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
