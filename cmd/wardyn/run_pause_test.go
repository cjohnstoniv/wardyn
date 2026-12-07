// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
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

// run resume reports the pause the server answered with. An answer that does not establish it (no body, no flag,
// a null, a malformed body or another run's id) is "could not be confirmed", never "resumed", and --json says null.
func TestRunResumeReportsServerPausedFlag(t *testing.T) {
	runID := uuid.New()
	other := uuid.New().String()
	for _, tc := range []struct {
		name, body string
		jsonWant   string // the --json "paused" value
		textWant   string
	}{
		{"false", `{"id":"` + runID.String() + `","paused":false}`, "false", "Resumed run " + runID.String() + "\n"},
		{"true", `{"id":"` + runID.String() + `","paused":true}`, "true", "paused again"},
		{"absent", `{"id":"` + runID.String() + `"}`, "null", "could not be confirmed"},
		{"null", `{"id":"` + runID.String() + `","paused":null}`, "null", "could not be confirmed"},
		{"empty body", ``, "null", "could not be confirmed"},
		{"empty object", `{}`, "null", "could not be confirmed"},
		{"malformed", `{"id":`, "null", "could not be confirmed"},
		{"another run", `{"id":"` + other + `","paused":false}`, "null", "could not be confirmed"},
	} {
		posts := 0
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			posts++
			_, _ = w.Write([]byte(tc.body))
		}))
		out, err := execCmdCapture(t, "run", "resume", runID.String(), "--json", "--url", srv.URL, "--token", "tok")
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		var got map[string]json.RawMessage
		if err := json.Unmarshal([]byte(out), &got); err != nil || string(got["paused"]) != tc.jsonWant {
			t.Errorf("%s: --json = %s, want paused %s", tc.name, out, tc.jsonWant)
		}
		text, err := execCmdCapture(t, "run", "resume", runID.String(), "--url", srv.URL, "--token", "tok")
		srv.Close()
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if !strings.Contains(text, tc.textWant) || (tc.jsonWant != "false" && strings.HasPrefix(text, "Resumed run "+runID.String()+"\n")) {
			t.Errorf("%s: human line %q, want it to contain %q", tc.name, text, tc.textWant)
		}
		if posts != 2 {
			t.Errorf("%s: %d resume posts for two commands, want 2 (never retried)", tc.name, posts)
		}
	}
}
