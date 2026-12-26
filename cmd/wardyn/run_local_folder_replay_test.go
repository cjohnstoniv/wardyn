// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/cjohnstoniv/wardyn/internal/types"
	sdk "github.com/cjohnstoniv/wardyn/pkg/client"
)

// A re-run that gets an earlier attempt's --local-folder run back answers that run's own outcome and never syncs the
// folder: a live run whose first sync is not on the audit trail, as when that row is late, is refused.
func TestRunLocalFolder_Replay(t *testing.T) {
	for name, tc := range map[string]struct {
		states  []types.RunState // one per read of the run; the last repeats
		seeded  bool
		wait    bool
		code    int // the exit error's code, 0 for none
		refused bool
	}{
		"finished":                       {states: []types.RunState{types.RunCompleted}, seeded: true, wait: true},
		"finished, no wait":              {states: []types.RunState{types.RunCompleted}, seeded: true},
		"killed":                         {states: []types.RunState{types.RunKilled}, wait: true, code: 2},
		"killed, no wait":                {states: []types.RunState{types.RunKilled}, code: 2},
		"running, synced":                {states: []types.RunState{types.RunRunning, types.RunCompleted}, seeded: true, wait: true},
		"paused, synced":                 {states: []types.RunState{types.RunPaused}, seeded: true},
		"running, only the hold visible": {states: []types.RunState{types.RunRunning}, wait: true, refused: true},
		"still waiting to start":         {states: []types.RunState{types.RunPending}, refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Setenv("XDG_STATE_HOME", t.TempDir())
			old := waitPollInterval
			waitPollInterval = 10 * time.Millisecond
			defer func() { waitPollInterval = old }()
			id := uuid.New()
			var reads atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				run := types.AgentRun{ID: id, State: tc.states[min(int(reads.Load()), len(tc.states)-1)]}
				if run.State.IsTerminal() {
					run.ExitCode = new(int)
				}
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/api/v1/runs":
					w.Header().Set("Idempotent-Replayed", "true")
					w.WriteHeader(http.StatusCreated)
				case r.URL.Path == "/api/v1/runs/"+id.String():
					reads.Add(1)
				case r.URL.Path == "/api/v1/audit":
					rows := []types.AuditEvent{{RunID: &id, Action: "run.seed.hold", Outcome: "success"}}
					if tc.seeded {
						rows = append(rows, types.AuditEvent{RunID: &id, Action: "run.seed", Outcome: "success"})
					}
					_ = json.NewEncoder(w).Encode(rows)
					return
				default:
					if r.URL.Path == "/healthz" {
						t.Error("a sync was started: it asked for the SSH gateway")
					}
					w.WriteHeader(http.StatusNotFound)
					return
				}
				_ = json.NewEncoder(w).Encode(run)
			}))
			defer srv.Close()
			dir := t.TempDir()
			args := []string{"run", "--url", srv.URL, "--token", "t", "--agent", "claude-code", "--task", "t",
				"--local-folder", dir, "--local-folder-remote-dir", "/home/agent/my project", "--idempotency-key", "build42"}
			if tc.wait {
				args = append(args, "--wait")
			}
			root := rootCmd()
			root.SetArgs(args)
			var stderr strings.Builder
			root.SetOut(&strings.Builder{})
			root.SetErr(&stderr)
			err := root.Execute()
			if tc.refused {
				if err == nil || !strings.Contains(err.Error(), "could not be confirmed") {
					t.Fatalf("err = %v, want the first sync said unconfirmed", err)
				}
				if want := syncCommand(id, dir, "/home/agent/my project"); !strings.HasSuffix(err.Error(), want) {
					t.Errorf("err = %v, want it to end with %q", err, want)
				}
				return
			}
			var ee *exitError
			if (tc.code == 0) != (err == nil) || err != nil && (!errors.As(err, &ee) || ee.code != tc.code) {
				t.Fatalf("err = %v, want exit code %d; stderr:\n%s", err, tc.code, stderr.String())
			}
		})
	}
}

func TestSyncCommandKeepsTheDestination(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX quoting")
	}
	id := uuid.MustParse("6f1c1f0e-0000-4000-8000-000000000001")
	for want, args := range map[string][2]string{
		"wardyn sync " + id.String() + " ./work":                                       {"./work", ""},
		"wardyn sync " + id.String() + " './my work' --remote-dir /home/agent/project": {"./my work", "/home/agent/project"},
		"wardyn sync " + id.String() + ` './it'\''s' --remote-dir '/home/agent/a b'`:   {"./it's", "/home/agent/a b"},
	} {
		if got := syncCommand(id, args[0], args[1]); got != want {
			t.Errorf("syncCommand(%q) = %s, want %s", args, got, want)
		}
	}
}

// --timeout is one deadline: a setup read of the folder's sync that hangs ends at it, with exit 124.
func TestSeedThenWait_TimeoutBoundsTheFolderSync(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	id := uuid.New()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/runs/"+id.String() {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(types.AgentRun{ID: id, State: types.RunRunning})
			return
		}
		select {
		case <-r.Context().Done():
		case <-time.After(10 * time.Second):
		}
	}))
	t.Cleanup(srv.Close)
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	cmd.SetErr(io.Discard)
	start := time.Now()
	err := seedThenWait(cmd, sdk.New(srv.URL, "tok"), sdk.CreateRunResult{AgentRun: types.AgentRun{ID: id}}, t.TempDir(), "", true, 500*time.Millisecond)
	if exitCodeFor(err) != 124 || time.Since(start) > 5*time.Second {
		t.Errorf("after %s: %v (exit %d), want exit 124 at the deadline", time.Since(start), err, exitCodeFor(err))
	}
	if cmd.Context() != t.Context() {
		t.Error("the command's own context was not put back")
	}
}
