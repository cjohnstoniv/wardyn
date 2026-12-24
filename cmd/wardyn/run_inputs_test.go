// Copyright 2026 The Wardyn Authors
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/spf13/cobra"

	"github.com/cjohnstoniv/wardyn/internal/types"
	sdk "github.com/cjohnstoniv/wardyn/pkg/client"
)

func TestRunInputFlag_UploadsAndNames(t *testing.T) {
	dir := t.TempDir()
	hist, other := filepath.Join(dir, "history.json"), filepath.Join(dir, "notes.txt")
	for p, b := range map[string]string{hist: `{"turns":[]}`, other: "n"} {
		if err := os.WriteFile(p, []byte(b), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var mu sync.Mutex
	uploads := map[string]string{}
	var created sdk.CreateRunRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/run-inputs":
			b, _ := io.ReadAll(r.Body)
			mu.Lock()
			uploads[r.URL.Query().Get("name")] = string(b)
			mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(sdk.RunInput{ID: uuid.New(), Name: r.URL.Query().Get("name"), Size: int64(len(b))})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/runs":
			_ = json.NewDecoder(r.Body).Decode(&created)
			w.WriteHeader(http.StatusCreated)
			_ = json.NewEncoder(w).Encode(types.AgentRun{ID: uuid.New(), State: types.RunPending})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	root := rootCmd()
	var errOut strings.Builder
	root.SetArgs([]string{"run", "--url", srv.URL, "--token", "t", "--agent", types.AssistantHarness, "--task", "t",
		"--input", hist, "--input", other + "=readme.txt"})
	root.SetOut(&strings.Builder{})
	root.SetErr(&errOut)
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	if uploads["history.json"] != `{"turns":[]}` || uploads["readme.txt"] != "n" || len(uploads) != 2 {
		t.Errorf("uploads = %v, want the base name and the =name given", uploads)
	}
	if len(created.Inputs) != 2 {
		t.Errorf("the create named %d inputs, want 2", len(created.Inputs))
	}
	if lines := strings.Count(errOut.String(), "\n"); lines < 2 || !strings.Contains(errOut.String(), "\treadme.txt\n") {
		t.Errorf("stderr did not list each id and name: %q", errOut.String())
	}
}

func TestRunInputFlag_DryRunRefuses(t *testing.T) {
	srv := newCmdServer(t, http.StatusOK, map[string]any{})
	f := filepath.Join(t.TempDir(), "a")
	if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := execCmd(t, "run", "--url", srv.URL, "--token", "t", "--agent", types.AssistantHarness, "--task", "t", "--dry-run", "--input", f)
	if err == nil || !strings.Contains(err.Error(), "--input is not sent with --dry-run") {
		t.Fatalf("err = %v, want the dry-run refusal", err)
	}
	if got := srv.last(); got.method != "" {
		t.Errorf("a request was sent: %s %s", got.method, got.path)
	}
	if err := execCmd(t, "run", "--url", srv.URL, "--token", "t", "--agent", types.AssistantHarness, "--task", "t",
		"--input", f, "--input", f, "--input", f, "--input", f, "--input", f); err == nil || !strings.Contains(err.Error(), "at most 4") {
		t.Errorf("err = %v, want the at-most-4 refusal", err)
	}
}

// An upload has a fresh id each time, so --input with a caller's key could never replay: refused before any upload.
func TestRunInputFlag_IdempotencyKeyRefuses(t *testing.T) {
	srv := newCmdServer(t, http.StatusOK, map[string]any{})
	f := filepath.Join(t.TempDir(), "a")
	if err := os.WriteFile(f, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := execCmd(t, "run", "--url", srv.URL, "--token", "t", "--agent", types.AssistantHarness, "--task", "t", "--input", f, "--idempotency-key", "build42")
	if err == nil || !strings.Contains(err.Error(), "--input and --idempotency-key are mutually exclusive") {
		t.Fatalf("err = %v, want the refusal of the two flags together", err)
	}
	if got := srv.last(); got.method != "" {
		t.Errorf("a request was sent: %s %s", got.method, got.path)
	}
}

// An upload of the largest file on a slow line takes longer than the 30 s an ordinary call gets.
func TestRunInputFlag_UploadHasItsOwnTimeLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "in.txt")
	if err := os.WriteFile(path, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(50 * time.Millisecond)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"id":"6f1de1f3-6d8f-4f64-9f0f-0d6f7f0e7a11","name":"in.txt"}`))
	}))
	defer srv.Close()
	shared := &http.Client{Timeout: time.Millisecond}
	cmd := &cobra.Command{}
	addInputFlag(cmd)
	cmd.SetErr(io.Discard)
	cmd.SetContext(t.Context())
	if err := cmd.Flags().Set("input", path); err != nil {
		t.Fatal(err)
	}
	var body sdk.CreateRunRequest
	err := applyInputs(cmd, func() *sdk.Client { return &sdk.Client{BaseURL: srv.URL, HTTPClient: shared} }, &body, false)
	if err != nil || len(body.Inputs) != 1 {
		t.Fatalf("upload past the ordinary limit: %v, inputs %v", err, body.Inputs)
	}
	if shared.Timeout != time.Millisecond {
		t.Error("the other calls' limit changed too")
	}
}
