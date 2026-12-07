// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// TestRunPauseCmd: run pause and run resume call their routes, and --stop sends stop: true.
func TestRunPauseCmd(t *testing.T) {
	runID := uuid.New()
	for _, tc := range []struct {
		args     []string
		path     string
		wantStop *bool
	}{
		{[]string{"run", "pause", runID.String()}, "/pause", new(bool)},
		{[]string{"run", "pause", runID.String(), "--stop"}, "/pause", func() *bool { b := true; return &b }()},
		{[]string{"run", "resume", runID.String()}, "/resume", nil},
	} {
		srv := newCmdServer(t, http.StatusOK, map[string]any{"id": runID, "paused": true, "method": "stop", "flush": "ok"})
		if err := execCmd(t, append(tc.args, "--url", srv.URL, "--token", "tok")...); err != nil {
			t.Fatalf("%v: %v", tc.args, err)
		}
		got := srv.last()
		if want := "/api/v1/runs/" + runID.String() + tc.path; got.method != http.MethodPost || got.path != want {
			t.Errorf("%v: got %s %s, want POST %s", tc.args, got.method, got.path, want)
		}
		if tc.wantStop == nil {
			continue
		}
		var body struct {
			Stop *bool `json:"stop"`
		}
		if err := json.Unmarshal(got.body, &body); err != nil || body.Stop == nil || *body.Stop != *tc.wantStop {
			t.Errorf("%v: body %s, want stop=%v", tc.args, got.body, *tc.wantStop)
		}
	}
}

// run resume --json reports the pause the server answered with, so a newer pause is not hidden behind a false.
func TestRunResumeReportsServerPausedFlag(t *testing.T) {
	runID := uuid.New()
	for _, paused := range []bool{false, true} {
		srv := newCmdServer(t, http.StatusOK, map[string]any{"id": runID, "paused": paused})
		out, err := execCmdCapture(t, "run", "resume", runID.String(), "--json", "--url", srv.URL, "--token", "tok")
		if err != nil {
			t.Fatalf("paused=%v: %v", paused, err)
		}
		var got struct {
			Paused bool `json:"paused"`
		}
		if err := json.Unmarshal([]byte(out), &got); err != nil || got.Paused != paused {
			t.Errorf("server paused=%v: --json = %s", paused, out)
		}
		text, err := execCmdCapture(t, "run", "resume", runID.String(), "--url", srv.URL, "--token", "tok")
		if err != nil {
			t.Fatalf("paused=%v: %v", paused, err)
		}
		if again := strings.Contains(text, "paused again"); again != paused {
			t.Errorf("server paused=%v: human line %q", paused, text)
		}
	}
}
