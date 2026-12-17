// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/cjohnstoniv/wardyn/internal/recording"
	"github.com/cjohnstoniv/wardyn/internal/runner"
	"github.com/cjohnstoniv/wardyn/internal/types"
)

// exitStatusRunner answers every agent probe with the exit a run's hint is stamped from, so
// stampAgentExitHint gets past the probe to its first store call.
type exitStatusRunner struct{ runner.Runner }

func (exitStatusRunner) AgentStatus(context.Context, string, string) (runner.Status, error) {
	code := 137
	return runner.Status{ExitCode: &code, FailureHint: "the agent was killed"}, nil
}

// A Server built with no Store is a supported configuration: it answers each optional run-store
// read or write as a store that cannot do it (or skips it), and never reaches the nil Store.
// Each case calls the method directly on such a Server and fails on a panic or a wrong answer.
// The panics are what the guard prevents: each case's setup is the least that reaches the
// method's first s.cfg.Store call.
func TestNilStoreServer_AnswersTheBaseBranch(t *testing.T) {
	ctx := context.Background()
	runID := uuid.New()
	past := time.Now().Add(-time.Hour)
	lostOutage := types.AgentRun{ID: runID, LostAt: &past, LostReason: types.LostOutage}

	cases := []struct {
		name string
		// setup, when set, adds the one thing the method needs before it reaches the Store; run then calls it.
		setup func(*Server, *testing.T)
		run   func(*Server, *testing.T)
	}{
		{name: "noteModelAccessFromRecording", // needs a RecordingStore, or it returns before the Store
			setup: func(s *Server, t *testing.T) {
				fs, err := recording.NewFSStore(t.TempDir())
				if err != nil {
					t.Fatalf("recording.NewFSStore: %v", err)
				}
				s.cfg.RecordingStore = fs
			},
			run: func(s *Server, t *testing.T) { s.noteModelAccessFromRecording(ctx, runID) }},
		{name: "noteADOBootFailure",
			run: func(s *Server, t *testing.T) { s.noteADOBootFailure(ctx, runID, "sign-in refused") }},
		{name: "desktopPauseOver", // an outage run, so it would read the stop from the Store
			run: func(s *Server, t *testing.T) {
				if s.desktopPauseOver(ctx, lostOutage) {
					t.Fatal("desktopPauseOver = true, want false")
				}
			}},
		{name: "stampAgentExitHint", // a runner whose probe answers, so it reaches the Store
			setup: func(s *Server, t *testing.T) { s.cfg.Runner = exitStatusRunner{} },
			run:   func(s *Server, t *testing.T) { s.stampAgentExitHint(ctx, runID, "ref", "exec", 137) }},
		{name: "killRunAtLifetime",
			run: func(s *Server, t *testing.T) {
				s.killRunAtLifetime(ctx, types.AgentRun{ID: runID}, types.RunEndMaxLifetimeReached, time.Now())
			}},
		{name: "agentStartOwed",
			run: func(s *Server, t *testing.T) {
				if owed, err := s.agentStartOwed(ctx, runID); !owed || err != nil {
					t.Fatalf("agentStartOwed = (%v, %v), want (true, nil)", owed, err)
				}
			}},
		{name: "keptAgentStopped", // an outage run with no end of its own, so it reads the stop from the Store
			run: func(s *Server, t *testing.T) {
				if s.keptAgentStopped(ctx, lostOutage) {
					t.Fatal("keptAgentStopped = true, want false")
				}
			}},
		{name: "reviveNeedsAgentStart", // the run that was never lost, whose stop mark the Store holds
			run: func(s *Server, t *testing.T) {
				if need, rerr := s.reviveNeedsAgentStart(ctx, types.AgentRun{ID: runID}); need || rerr != nil {
					t.Fatalf("reviveNeedsAgentStart = (%v, %v), want (false, nil)", need, rerr)
				}
			}},
		{name: "noteGoneRunHint",
			run: func(s *Server, t *testing.T) { s.noteGoneRunHint(ctx, runID) }},
		{name: "handleRunCapacity",
			run: func(s *Server, t *testing.T) {
				w := httptest.NewRecorder()
				s.handleRunCapacity(w, httptest.NewRequest(http.MethodGet, "/api/v1/admin/runs/capacity", nil))
				var body errorBody
				_ = json.Unmarshal(w.Body.Bytes(), &body)
				if w.Code != http.StatusNotImplemented || body.Reason != reasonRunCapacityStoreUnavailable {
					t.Fatalf("handleRunCapacity = %d reason %q, want 501 %q", w.Code, body.Reason, reasonRunCapacityStoreUnavailable)
				}
			}},
		{name: "recordMacPrepStage",
			run: func(s *Server, t *testing.T) {
				const want = "the machine's preparation can't be recorded in this store, so the run was not started."
				if got := s.recordMacPrepStage(ctx, runID, "macos: preparing"); got != want {
					t.Fatalf("recordMacPrepStage = %q, want %q", got, want)
				}
			}},
		{name: "stampNeverStartedHint",
			run: func(s *Server, t *testing.T) { s.stampNeverStartedHint(ctx, runID, context.DeadlineExceeded) }},
		{name: "recordRunSizing", // a run on this deployment (no remote runner), so it would write the sizing
			run: func(s *Server, t *testing.T) {
				s.recordRunSizing(ctx, types.AgentRun{ID: runID}, runner.Resources{}, false)
			}},
		{name: "announceImageBuild",
			run: func(s *Server, t *testing.T) {
				announce := s.announceImageBuild(ctx, runID)
				if announce == nil {
					t.Fatal("announceImageBuild = nil, want a func that does nothing")
				}
				announce() // the call is the write a Store would have taken
			}},
		{name: "runStatusDetailWriter",
			run: func(s *Server, t *testing.T) {
				onWaiting, done := s.runStatusDetailWriter(ctx, runID)
				if onWaiting != nil {
					t.Fatal("runStatusDetailWriter onWaiting is set, want nil with no store")
				}
				if done == nil {
					t.Fatal("runStatusDetailWriter done = nil, want a func that does nothing")
				}
				done()
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			if h.srv.cfg.Store != nil {
				t.Fatalf("the harness built a Store (%T); this test is for a Server with none", h.srv.cfg.Store)
			}
			if tc.setup != nil {
				tc.setup(h.srv, t)
			}
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("%s on a Server with no Store panicked: %v", tc.name, r)
				}
			}()
			tc.run(h.srv, t)
		})
	}
}
