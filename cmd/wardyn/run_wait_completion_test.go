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

// completionServer serves a run that is already FAILED, with no exit_code of its own (one an older writer ended).
// audit answers each read of the run.complete rows; reads counts them. /healthz answers a current version, which
// nothing may rely on.
func completionServer(t *testing.T, audit func(n int32, w http.ResponseWriter, r *http.Request), shape ...func(*types.AgentRun)) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	runID := uuid.New()
	var reads atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/runs":
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(types.AgentRun{ID: runID, State: types.RunPending})
		case r.URL.Path == "/healthz":
			_ = json.NewEncoder(w).Encode(map[string]string{"version": "0.11.1"})
		case r.URL.Path == "/api/v1/runs/"+runID.String():
			run := types.AgentRun{ID: runID, State: types.RunFailed, FailureHint: "the image could not be pulled"}
			for _, f := range shape {
				f(&run)
			}
			_ = json.NewEncoder(w).Encode(run)
		case r.URL.Path == "/api/v1/audit" && strings.Contains(r.URL.RawQuery, "run.complete"):
			audit(reads.Add(1), w, r)
		case r.URL.Path == "/api/v1/audit":
			_, _ = w.Write([]byte("[]"))
		default:
			w.WriteHeader(http.StatusNotFound) // no event feed: run --wait keeps its poll
		}
	}))
	t.Cleanup(srv.Close)
	return srv, &reads
}

func completionRow(data string) func(int32, http.ResponseWriter, *http.Request) {
	return func(_ int32, w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode([]types.AuditEvent{{Action: "run.complete", Data: json.RawMessage(data)}})
	}
}

func waitOnFailed(t *testing.T, srv *httptest.Server) (stderr string, ee *exitError, err error) {
	t.Helper()
	stderr, err = runWithStderr(t, "run", "--url", srv.URL, "--token", "tok", "--agent", "claude-code", "--wait")
	errors.As(err, &ee)
	return stderr, ee, err
}

// A FAILED run an older writer ended has no exit_code, so the run.complete row is read until it lands, and its code is
// the exit. The server's version changes nothing.
func TestRunCmd_WaitKeepsReadingForADelayedCompletionRow(t *testing.T) {
	setWaitPollInterval(t, time.Millisecond)
	completionWait = 10 * time.Second // the row lands well inside it
	srv, _ := completionServer(t, func(n int32, w http.ResponseWriter, r *http.Request) {
		if n < 5 {
			_, _ = w.Write([]byte("[]"))
			return
		}
		completionRow(`{"exit_code":3,"state":"FAILED"}`)(n, w, r)
	})
	if _, ee, err := waitOnFailed(t, srv); ee == nil || ee.code != 3 {
		t.Fatalf("err = %v, want exit 3, the task's code from the row that landed on read 5", err)
	}
}

// Each kind of run.complete evidence ends the wait as it should: a row that says the agent never started, or has no
// exit of its own, ends it at once; an absent row is read until the window ends; an unreadable trail is not reported as
// an absent row; and a genuine recorded code, 99 included, is the task's own.
func TestRunCmd_WaitClassifiesTheCompletionEvidence(t *testing.T) {
	for _, tc := range []struct {
		name     string
		audit    func(int32, http.ResponseWriter, *http.Request)
		wantExit int
		wantIn   string // in the error
		atOnce   bool   // ends at the first read, however long the window
	}{
		{"the agent never started", completionRow(`{"exec_started":false,"error":"the exec never started"}`), 1, "the agent never started", true},
		{"a row with no exit", completionRow(`{"state":"FAILED"}`), 1, "no agent exit code recorded;", true},
		{"a driver's negative stand-in", completionRow(`{"exit_code":-1,"state":"FAILED"}`), 1, "no agent exit code recorded;", true},
		{"a lost kernel policy", completionRow(`{"exit_code":99,"state":"FAILED","reason":"kernel_enforce_lost"}`), 1, "no agent exit code recorded;", true},
		{"a genuine 99", completionRow(`{"exit_code":99,"state":"FAILED"}`), 99, "agent exit code 99", true},
		{"no row", func(_ int32, w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("[]")) }, 1, "did not appear", false},
		{"an unreadable trail", func(_ int32, w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) }, 1, "could not be read", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setWaitPollInterval(t, time.Millisecond)
			completionWait = 200 * time.Millisecond
			srv, reads := completionServer(t, tc.audit)
			stderr, ee, err := waitOnFailed(t, srv)
			if ee == nil || ee.code != tc.wantExit || !strings.Contains(err.Error(), tc.wantIn) {
				t.Fatalf("err = %v, want exit %d containing %q", err, tc.wantExit, tc.wantIn)
			}
			if tc.wantExit == 1 && strings.Contains(stderr+err.Error(), "agent exit code -1") {
				t.Errorf("a stand-in was reported as the agent's code: %s %v", stderr, err)
			}
			if tc.atOnce != (reads.Load() == 1) {
				t.Errorf("%d reads of the completion rows; ends at the first read = %v, want %v", reads.Load(), reads.Load() == 1, tc.atOnce)
			}
		})
	}
}

// One completion window bounds every read, the first included: an audit response held past it does not run the wait
// to its own, much later, deadline.
func TestRunCmd_WaitCutsAHeldAuditReadAtTheCompletionWindow(t *testing.T) {
	setWaitPollInterval(t, time.Millisecond)
	completionWait = 100 * time.Millisecond
	srv, _ := completionServer(t, func(_ int32, _ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(20 * time.Second):
		}
	})
	start := time.Now()
	_, ee, err := waitOnFailed(t, srv) // --timeout is 30 minutes
	if ee == nil || ee.code != 1 || !strings.Contains(err.Error(), "could not be read") {
		t.Fatalf("err = %v, want exit 1 saying the trail could not be read", err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("took %s, want the held read cut near the %s window", d, completionWait)
	}
}

// A run's own exit_code is the exit, with no audit read at all.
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
	_, ee, err := waitOnFailed(t, srv)
	if ee == nil || ee.code != 3 || audits.Load() != 0 {
		t.Fatalf("err = %v, completion-row reads %d; want exit 3 from the run's exit_code with no read", err, audits.Load())
	}
}

// A create or dispatch failure writes no run.complete row, so a task run whose record shows no exec id ends the wait
// at once, with no read of the trail, whatever the window. A run whose record does not prove it (an exec id, an
// interactive run, no task, a runner's run) is read through the window.
func TestRunCmd_WaitEndsAtOnceForARunWhoseAgentWasNeverExecd(t *testing.T) {
	runner := uuid.New()
	for _, tc := range []struct {
		name   string
		shape  func(*types.AgentRun)
		atOnce bool
	}{
		{"a task run with no exec id", func(r *types.AgentRun) { r.Task = "fix the build" }, true},
		{"a task run that recorded its exec id", func(r *types.AgentRun) { r.Task, r.AgentExecID = "fix the build", "exec-1" }, false},
		{"an interactive run", func(r *types.AgentRun) { r.Task, r.Interactive = "fix the build", true }, false},
		{"a run with no task", func(*types.AgentRun) {}, false},
		{"a run on a runner", func(r *types.AgentRun) { r.Task, r.RunnerID = "fix the build", &runner }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setWaitPollInterval(t, time.Millisecond)
			completionWait = 150 * time.Millisecond
			srv, reads := completionServer(t, func(_ int32, w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("[]")) }, tc.shape)
			_, ee, err := waitOnFailed(t, srv)
			if ee == nil || ee.code != 1 || !strings.Contains(err.Error(), "no agent exit code recorded") {
				t.Fatalf("err = %v, want exit 1 with no agent exit code", err)
			}
			if got := reads.Load() == 0; got != tc.atOnce {
				t.Errorf("%d reads of the completion rows; ended with no read = %v, want %v", reads.Load(), got, tc.atOnce)
			}
			if tc.atOnce && !strings.Contains(err.Error(), "the agent never started") {
				t.Errorf("err = %v, want it to say the agent never started", err)
			}
		})
	}
}
